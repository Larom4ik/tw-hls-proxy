package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"tw-hls-proxy/internal/config"
)

// UpstreamDialer dials target host:port through an HTTP, HTTPS, or SOCKS5 upstream proxy.
type UpstreamDialer struct {
	rawURL  string
	parsed  *url.URL
	scheme  string
	timeout time.Duration
}

// NewUpstreamDialer validates rawURL and returns an UpstreamDialer.
func NewUpstreamDialer(rawURL string, timeout time.Duration) (*UpstreamDialer, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, errors.New("upstream-узел не задан")
	}
	if err := config.ValidateUpstreamURL(rawURL); err != nil {
		return nil, err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &UpstreamDialer{
		rawURL:  rawURL,
		parsed:  u,
		scheme:  strings.ToLower(u.Scheme),
		timeout: timeout,
	}, nil
}

// Scheme returns the normalized upstream protocol scheme.
func (d *UpstreamDialer) Scheme() string {
	return d.scheme
}

// Host returns the upstream host:port.
func (d *UpstreamDialer) Host() string {
	return d.parsed.Host
}

// Describe returns a masked description of this upstream node.
func (d *UpstreamDialer) Describe() string {
	return config.MaskUpstreamURL(d.rawURL)
}

// DialContext opens a TCP tunnel through the configured upstream proxy to addr (host:port).
func (d *UpstreamDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("неподдерживаемая сеть: %s", network)
	}
	switch d.scheme {
	case "socks5", "socks5h":
		return d.dialSOCKS5(ctx, network, addr)
	case "http":
		return d.dialHTTPConnect(ctx, addr, false)
	case "https":
		return d.dialHTTPConnect(ctx, addr, true)
	default:
		return nil, fmt.Errorf("неподдерживаемая схема upstream: %s", d.scheme)
	}
}

func (d *UpstreamDialer) dialSOCKS5(ctx context.Context, network, addr string) (net.Conn, error) {
	var auth *proxy.Auth
	if d.parsed.User != nil {
		pass, _ := d.parsed.User.Password()
		auth = &proxy.Auth{
			User:     d.parsed.User.Username(),
			Password: pass,
		}
	}
	baseDialer := &net.Dialer{
		Timeout:   d.timeout,
		KeepAlive: 30 * time.Second,
	}
	socksDialer, err := proxy.SOCKS5("tcp", d.parsed.Host, auth, baseDialer)
	if err != nil {
		return nil, fmt.Errorf("ошибка инициализации SOCKS5: %w", err)
	}
	if cd, ok := socksDialer.(proxy.ContextDialer); ok {
		return cd.DialContext(ctx, network, addr)
	}
	// Fallback with context cancellation wrapper.
	type dialResult struct {
		conn net.Conn
		err  error
	}
	ch := make(chan dialResult, 1)
	go func() {
		c, e := socksDialer.Dial(network, addr)
		ch <- dialResult{conn: c, err: e}
	}()
	select {
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.conn != nil {
				_ = r.conn.Close()
			}
		}()
		return nil, ctx.Err()
	case res := <-ch:
		return res.conn, res.err
	}
}

func (d *UpstreamDialer) dialHTTPConnect(ctx context.Context, targetAddr string, useTLS bool) (net.Conn, error) {
	baseDialer := &net.Dialer{
		Timeout:   d.timeout,
		KeepAlive: 30 * time.Second,
	}
	rawConn, err := baseDialer.DialContext(ctx, "tcp", d.parsed.Host)
	if err != nil {
		return nil, fmt.Errorf("не удалось подключиться к upstream %s: %w", d.parsed.Host, err)
	}
	setTCPNoDelay(rawConn)

	conn := rawConn
	if useTLS {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: d.parsed.Hostname(),
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("ошибка TLS-рукопожатия с HTTPS upstream %s: %w", d.parsed.Host, err)
		}
		conn = tlsConn
	}

	deadline := time.Now().Add(d.timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	var reqBuf strings.Builder
	reqBuf.WriteString("CONNECT ")
	reqBuf.WriteString(targetAddr)
	reqBuf.WriteString(" HTTP/1.1\r\n")
	reqBuf.WriteString("Host: ")
	reqBuf.WriteString(targetAddr)
	reqBuf.WriteString("\r\n")
	reqBuf.WriteString("User-Agent: tw-hls-proxy/1.0\r\n")
	reqBuf.WriteString("Proxy-Connection: Keep-Alive\r\n")
	if d.parsed.User != nil {
		user := d.parsed.User.Username()
		pass, _ := d.parsed.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		reqBuf.WriteString("Proxy-Authorization: Basic ")
		reqBuf.WriteString(cred)
		reqBuf.WriteString("\r\n")
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ошибка отправки CONNECT в upstream: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ошибка чтения ответа upstream CONNECT: %w", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("upstream отклонил CONNECT %s: статус %s", targetAddr, resp.Status)
	}

	_ = conn.SetDeadline(time.Time{})

	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

func setTCPNoDelay(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
}

// UpstreamTestResult summarizes a live connectivity check against an upstream node.
type UpstreamTestResult struct {
	Reachable       bool
	TunnelOK        bool
	HandshakeRTT    time.Duration
	ManifestTunnelRTT time.Duration
	Error           string
}

// TestUpstream checks TCP/TLS reachability of the upstream and tests opening a tunnel to targetHostPort.
func TestUpstream(ctx context.Context, rawURL string, targetHostPort string, timeout time.Duration) UpstreamTestResult {
	res := UpstreamTestResult{}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if targetHostPort == "" {
		targetHostPort = "usher.ttvnw.net:443"
	}

	dialer, err := NewUpstreamDialer(rawURL, timeout)
	if err != nil {
		res.Error = err.Error()
		return res
	}

	t0 := time.Now()
	d := &net.Dialer{Timeout: timeout}
	rawConn, err := d.DialContext(ctx, "tcp", dialer.Host())
	if err != nil {
		res.Error = fmt.Sprintf("узел недоступен: %v", err)
		return res
	}
	res.HandshakeRTT = time.Since(t0)
	res.Reachable = true
	_ = rawConn.Close()

	t1 := time.Now()
	tunnelCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tunConn, err := dialer.DialContext(tunnelCtx, "tcp", targetHostPort)
	if err != nil {
		res.Error = fmt.Sprintf("узел отвечает, но туннель к %s не открыт: %v", targetHostPort, err)
		return res
	}
	_ = tunConn.Close()
	res.ManifestTunnelRTT = time.Since(t1)
	res.TunnelOK = true
	return res
}
