package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tw-hls-proxy/internal/config"
)

// startMockTarget launches a local TCP echo server pretending to be a Twitch manifest endpoint.
func startMockTarget(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock target listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

// startMockHTTPUpstream starts a minimal HTTP CONNECT proxy that forwards any requested host
// to overrideTargetAddr while verifying optional Basic auth credentials.
func startMockHTTPUpstream(t *testing.T, overrideTargetAddr, wantUser, wantPass string) (string, *atomic.Int64, func()) {
	t.Helper()
	var hits atomic.Int64

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "only CONNECT", http.StatusMethodNotAllowed)
				return
			}
			if wantUser != "" {
				wantHdr := "Basic " + base64.StdEncoding.EncodeToString([]byte(wantUser+":"+wantPass))
				if r.Header.Get("Proxy-Authorization") != wantHdr {
					http.Error(w, "Proxy Auth Required", http.StatusProxyAuthRequired)
					return
				}
			}
			hits.Add(1)

			dest, err := net.DialTimeout("tcp", overrideTargetAddr, 3*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				_ = dest.Close()
				return
			}
			client, _, err := hj.Hijack()
			if err != nil {
				_ = dest.Close()
				return
			}
			_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
			go func() {
				_, _ = io.Copy(dest, client)
				_ = dest.Close()
			}()
			go func() {
				_, _ = io.Copy(client, dest)
				_ = client.Close()
			}()
		}),
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock upstream listen: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), &hits, func() { _ = srv.Close() }
}

func sendConnect(t *testing.T, proxyAddr, target string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read CONNECT response: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, conn, br
}

func TestProxyWhitelistConnectRoutingAndStats(t *testing.T) {
	targetAddr, stopTarget := startMockTarget(t)
	defer stopTarget()

	upstreamAddr, upstreamHits, stopUpstream := startMockHTTPUpstream(t, targetAddr, "twuser", "twpass")
	defer stopUpstream()

	// Find free port on localhost
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freeAddr := probeLn.Addr().String()
	_ = probeLn.Close()

	cfg := config.DefaultConfig()
	cfg.ListenAddr = freeAddr
	cfg.Upstream = "http://twuser:twpass@" + upstreamAddr
	cfg.NonWhitelistMode = "reject"

	matcher := config.NewDomainMatcher([]string{"usher.ttvnw.net", "*.usher.ttvnw.net"})
	srv, err := NewServer(cfg, matcher)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
	}()

	// 1. Verify /proxy.pac works on the same local port
	pacResp, err := http.Get("http://" + srv.Addr() + "/proxy.pac")
	if err != nil {
		t.Fatalf("GET /proxy.pac: %v", err)
	}
	pacBody, _ := io.ReadAll(pacResp.Body)
	_ = pacResp.Body.Close()
	if pacResp.StatusCode != http.StatusOK || !strings.Contains(string(pacBody), "usher.ttvnw.net") {
		t.Fatalf("unexpected PAC response: status=%d body=%s", pacResp.StatusCode, string(pacBody))
	}

	// 2. Non-whitelisted CDN domain MUST be rejected with 403 and NEVER hit upstream
	code, blockedConn, _ := sendConnect(t, srv.Addr(), "video-edge-c2c4a8.arn03.abs.hls.ttvnw.net:443")
	_ = blockedConn.Close()
	if code != http.StatusForbidden {
		t.Fatalf("non-whitelisted domain status = %d, want 403", code)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("upstream should NOT be contacted for non-whitelisted domain, hits=%d", upstreamHits.Load())
	}

	// 3. Whitelisted Control Plane domain MUST tunnel through upstream and count bytes
	code, conn, br := sendConnect(t, srv.Addr(), "usher.ttvnw.net:443")
	if code != http.StatusOK {
		_ = conn.Close()
		t.Fatalf("whitelisted domain status = %d, want 200", code)
	}
	payload := "#EXTM3U\n#EXT-X-VERSION:3\nhello-manifest\n"
	if _, err := io.WriteString(conn, payload); err != nil {
		_ = conn.Close()
		t.Fatalf("write through tunnel: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(br, buf); err != nil {
		_ = conn.Close()
		t.Fatalf("read echo through tunnel: %v", err)
	}
	_ = conn.Close()

	if string(buf) != payload {
		t.Fatalf("tunnel echo mismatch: got %q, want %q", string(buf), payload)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", upstreamHits.Load())
	}

	// Give tunnel goroutines a brief moment to finish closing
	time.Sleep(50 * time.Millisecond)

	st := srv.Stats()
	if st.RoutedRequests != 1 {
		t.Errorf("RoutedRequests = %d, want 1", st.RoutedRequests)
	}
	if st.BlockedRequests != 1 {
		t.Errorf("BlockedRequests = %d, want 1", st.BlockedRequests)
	}
	if st.PACFetches != 1 {
		t.Errorf("PACFetches = %d, want 1", st.PACFetches)
	}
	if st.BytesSent != int64(len(payload)) || st.BytesReceived != int64(len(payload)) {
		t.Errorf("byte counters mismatch: TX=%d RX=%d, want %d/%d", st.BytesSent, st.BytesReceived, len(payload), len(payload))
	}
}

func TestProxyDirectModeForNonWhitelist(t *testing.T) {
	targetAddr, stopTarget := startMockTarget(t)
	defer stopTarget()

	// Upstream points to an unreachable port to prove direct mode does NOT use upstream.
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freeAddr := probeLn.Addr().String()
	_ = probeLn.Close()

	cfg := config.DefaultConfig()
	cfg.ListenAddr = freeAddr
	cfg.Upstream = "http://127.0.0.1:1"
	cfg.NonWhitelistMode = "direct"

	matcher := config.NewDomainMatcher([]string{"usher.ttvnw.net"})
	srv, err := NewServer(cfg, matcher)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
	}()

	// Target is 127.0.0.1:<port> (not in whitelist) -> should connect directly without upstream
	code, conn, br := sendConnect(t, srv.Addr(), targetAddr)
	if code != http.StatusOK {
		_ = conn.Close()
		t.Fatalf("direct mode status = %d, want 200", code)
	}
	msg := "direct-cdn-video-chunk"
	if _, err := io.WriteString(conn, msg); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(br, buf); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	_ = conn.Close()

	if string(buf) != msg {
		t.Fatalf("direct echo mismatch: got %q, want %q", string(buf), msg)
	}

	time.Sleep(30 * time.Millisecond)
	st := srv.Stats()
	if st.DirectRequests != 1 {
		t.Errorf("DirectRequests = %d, want 1", st.DirectRequests)
	}
	if st.TotalBytes() != 0 {
		t.Errorf("direct mode traffic should not inflate upstream bytes, got %d", st.TotalBytes())
	}
}

func TestIsLoopbackRemote(t *testing.T) {
	if !isLoopbackRemote("127.0.0.1:54321") || !isLoopbackRemote("[::1]:54321") {
		t.Fatal("expected loopback addresses to be allowed")
	}
	if isLoopbackRemote("192.168.1.50:54321") || isLoopbackRemote("10.0.0.2:1234") {
		t.Fatal("expected non-loopback addresses to be rejected")
	}
}

func TestAutoPoolStickyFailoverAndPromotion(t *testing.T) {
	targetAddr, stopTarget := startMockTarget(t)
	defer stopTarget()

	goodUpstream, _, stopGood := startMockHTTPUpstream(t, targetAddr, "", "")
	defer stopGood()

	// Node 1 is unreachable; Node 2 is healthy. DialContext should fail over quickly and promote Node 2 to sticky primary.
	pool := NewAutoPoolDialer(2 * time.Second)
	pool.nodes = []PoolNode{
		{URL: "http://127.0.0.1:1", Country: "DE", Label: "[DE] dead", RTT: 10 * time.Millisecond},
		{URL: "http://" + goodUpstream, Country: "NL", Label: "[NL] good", RTT: 50 * time.Millisecond},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	t0 := time.Now()
	conn, err := pool.DialContext(ctx, "tcp", "gql.twitch.tv:443")
	if err != nil {
		t.Fatalf("Sticky failover failed: %v", err)
	}
	defer conn.Close()

	if elapsed := time.Since(t0); elapsed > 1*time.Second {
		t.Fatalf("expected fast failover (<1s), took %v", elapsed)
	}
	if st := pool.Status(); st.ActiveNode != "[NL] good" {
		t.Fatalf("expected healthy node to be promoted to sticky primary, got %q", st.ActiveNode)
	}

	payload := "ping-gql"
	_, _ = io.WriteString(conn, payload)
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(buf) != payload {
		t.Fatalf("got %q, want %q", string(buf), payload)
	}
}
