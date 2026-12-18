package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tw-hls-proxy/internal/config"
	"tw-hls-proxy/internal/pac"
)

// DomainStat holds request counts for a single Control Plane domain.
type DomainStat struct {
	Domain string
	Hits   int64
}

// StatsSnapshot is a point-in-time read-only copy of session statistics.
type StatsSnapshot struct {
	StartedAt       time.Time
	RoutedRequests  int64
	BlockedRequests int64
	DirectRequests  int64
	FailedRequests  int64
	ActiveConns     int64
	PACFetches      int64
	BytesSent       int64
	BytesReceived   int64
	LastDomain      string
	LastError       string
	DomainHits      []DomainStat
}

// TotalBytes returns combined TX + RX bytes tunneled through upstream.
func (s StatsSnapshot) TotalBytes() int64 {
	return s.BytesSent + s.BytesReceived
}

// Stats collects lock-free atomic counters for traffic transparency.
type Stats struct {
	startedAt       time.Time
	routedRequests  atomic.Int64
	blockedRequests atomic.Int64
	directRequests  atomic.Int64
	failedRequests  atomic.Int64
	activeConns     atomic.Int64
	bytesSent       atomic.Int64
	bytesReceived   atomic.Int64

	mu         sync.RWMutex
	lastDomain string
	lastError  string
	domainHits map[string]int64
}

func newStats() *Stats {
	return &Stats{
		startedAt:  time.Now(),
		domainHits: make(map[string]int64),
	}
}

func (s *Stats) recordDomain(host string) {
	s.mu.Lock()
	s.lastDomain = host
	if len(s.domainHits) < 100 || s.domainHits[host] > 0 {
		s.domainHits[host]++
	}
	s.mu.Unlock()
}

func (s *Stats) recordError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.lastError = err.Error()
	s.mu.Unlock()
}

func (s *Stats) snapshot(pacFetches int64) StatsSnapshot {
	s.mu.RLock()
	lastDom := s.lastDomain
	lastErr := s.lastError
	hits := make([]DomainStat, 0, len(s.domainHits))
	for k, v := range s.domainHits {
		hits = append(hits, DomainStat{Domain: k, Hits: v})
	}
	s.mu.RUnlock()

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Hits == hits[j].Hits {
			return hits[i].Domain < hits[j].Domain
		}
		return hits[i].Hits > hits[j].Hits
	})

	return StatsSnapshot{
		StartedAt:       s.startedAt,
		RoutedRequests:  s.routedRequests.Load(),
		BlockedRequests: s.blockedRequests.Load(),
		DirectRequests:  s.directRequests.Load(),
		FailedRequests:  s.failedRequests.Load(),
		ActiveConns:     s.activeConns.Load(),
		PACFetches:      pacFetches,
		BytesSent:       s.bytesSent.Load(),
		BytesReceived:   s.bytesReceived.Load(),
		LastDomain:      lastDom,
		LastError:       lastErr,
		DomainHits:      hits,
	}
}

// Server is a localhost-only, whitelist-only HTTP/HTTPS (CONNECT) proxy and PAC server.
type Server struct {
	cfg       config.Config
	matcher   *config.DomainMatcher
	dialer    TunnelDialer
	pacServer *pac.Server
	stats     *Stats

	mu       sync.Mutex
	listener net.Listener
	httpSrv  *http.Server
	running  bool
}

// NewServer creates a new proxy + PAC server instance using a static upstream URL (worker/custom mode).
func NewServer(cfg config.Config, matcher *config.DomainMatcher) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Upstream) == "" {
		return nil, errors.New("не задан адрес узла (укажите его в пункте [3] меню или используйте режим auto)")
	}
	up, err := NewUpstreamDialer(cfg.Upstream, cfg.DialTimeout())
	if err != nil {
		return nil, err
	}
	return NewServerWithDialer(cfg, matcher, up)
}

// NewServerWithDialer creates a proxy + PAC server backed by any TunnelDialer (AutoPool, wss:// Worker, or custom upstream).
func NewServerWithDialer(cfg config.Config, matcher *config.DomainMatcher, dialer TunnelDialer) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if dialer == nil {
		return nil, errors.New("не задан транспортный бэкенд прокси")
	}
	if matcher == nil || len(matcher.Patterns()) == 0 {
		return nil, errors.New("список доменов Control Plane (domains.txt) пуст")
	}

	pacSrv := pac.NewServer(cfg.ListenAddr, matcher.Patterns(), cfg.PACFailOpen)
	s := &Server{
		cfg:       cfg,
		matcher:   matcher,
		dialer:    dialer,
		pacServer: pacSrv,
		stats:     newStats(),
	}
	return s, nil
}

// BackendDescription returns a short live status string for the active upstream/pool.
func (s *Server) BackendDescription() string {
	if s.dialer == nil {
		return ""
	}
	return s.dialer.Describe()
}

// AutoPool returns the underlying AutoPoolDialer when running in AutoPool mode, or nil otherwise.
func (s *Server) AutoPool() *AutoPoolDialer {
	if ap, ok := s.dialer.(*AutoPoolDialer); ok {
		return ap
	}
	return nil
}

// Start binds the localhost port and starts serving PAC and proxy requests.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return nil
	}

	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("не удалось занять порт %s: %w", s.cfg.ListenAddr, err)
	}

	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.listener = ln
	s.httpSrv = srv
	s.running = true

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.stats.recordError(err)
		}
	}()

	return nil
}

// Stop shuts down the server gracefully.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	srv := s.httpSrv
	s.running = false
	s.listener = nil
	s.httpSrv = nil
	s.mu.Unlock()

	if srv != nil {
		err := srv.Shutdown(ctx)
		if err != nil {
			_ = srv.Close()
		}
		if stopper, ok := s.dialer.(interface{ Stop() }); ok {
			stopper.Stop()
		}
		return err
	}
	if stopper, ok := s.dialer.(interface{ Stop() }); ok {
		stopper.Stop()
	}
	return nil
}

// Addr returns the actual bound address (useful when listening on :0 in tests).
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.cfg.ListenAddr
}

// Running reports whether the server is currently accepting connections.
func (s *Server) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// PACScript returns the active PAC JavaScript content.
func (s *Server) PACScript() string {
	return s.pacServer.Script()
}

// Stats returns a thread-safe snapshot of session metrics.
func (s *Server) Stats() StatsSnapshot {
	return s.stats.snapshot(s.pacServer.Fetches())
}

// ServeHTTP dispatches local PAC endpoints, HTTPS CONNECT tunnels, and plain HTTP proxy requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemote(r.RemoteAddr) {
		http.Error(w, "Forbidden: localhost only", http.StatusForbidden)
		return
	}

	// Pure HTTPS CONNECT tunneling (no MITM, no TLS decryption).
	if r.Method == http.MethodConnect {
		s.handleConnect(w, r)
		return
	}

	// Origin-form request directly to our local server (PAC script or health check).
	if !r.URL.IsAbs() {
		switch r.URL.Path {
		case "/proxy.pac", "/wpad.dat":
			s.pacServer.ServeHTTP(w, r)
			return
		case "/health":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("tw-hls-proxy ok\n"))
			return
		default:
			http.Error(w, "tw-hls-proxy: use /proxy.pac or HTTP CONNECT for whitelisted domains", http.StatusNotFound)
			return
		}
	}

	// Absolute-URI plain HTTP proxy request.
	s.handleHTTPProxy(w, r)
}

func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(r.Host)
	if target == "" {
		target = strings.TrimSpace(r.URL.Host)
	}
	if target == "" {
		http.Error(w, "Bad Request: missing target host", http.StatusBadRequest)
		return
	}
	if _, _, err := net.SplitHostPort(target); err != nil {
		target = net.JoinHostPort(target, "443")
	}

	host := config.NormalizeHost(target)
	whitelisted := s.matcher.Match(host)

	var dialFn func(ctx context.Context, network, addr string) (net.Conn, error)
	if whitelisted {
		s.stats.routedRequests.Add(1)
		s.stats.recordDomain(host)
		dialFn = s.dialer.DialContext
	} else {
		if s.cfg.NonWhitelistMode == "direct" {
			s.stats.directRequests.Add(1)
			d := &net.Dialer{Timeout: s.cfg.DialTimeout(), KeepAlive: 30 * time.Second}
			dialFn = d.DialContext
		} else {
			s.stats.blockedRequests.Add(1)
			http.Error(w, "Forbidden: domain is not in tw-hls-proxy whitelist", http.StatusForbidden)
			return
		}
	}

	dialCtx, cancel := context.WithTimeout(r.Context(), s.cfg.DialTimeout())
	defer cancel()

	targetConn, err := dialFn(dialCtx, "tcp", target)
	if err != nil {
		s.stats.failedRequests.Add(1)
		s.stats.recordError(fmt.Errorf("CONNECT %s: %w", target, err))
		http.Error(w, fmt.Sprintf("Bad Gateway: %v", err), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = targetConn.Close()
		http.Error(w, "Internal Server Error: hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientBuf, err := hijacker.Hijack()
	if err != nil {
		_ = targetConn.Close()
		return
	}
	setTCPNoDelay(clientConn)
	setTCPNoDelay(targetConn)

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = targetConn.Close()
		return
	}

	s.stats.activeConns.Add(1)
	defer s.stats.activeConns.Add(-1)

	var clientReader io.Reader = clientConn
	if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
		clientReader = clientBuf.Reader
	}

	s.tunnelBidirectional(clientConn, clientReader, targetConn, whitelisted)
}

func (s *Server) tunnelBidirectional(clientConn net.Conn, clientReader io.Reader, targetConn net.Conn, countTraffic bool) {
	defer clientConn.Close()
	defer targetConn.Close()

	idleTimeout := s.cfg.IdleTimeout()

	var wg sync.WaitGroup
	wg.Add(2)

	// Client -> Upstream/Target
	go func() {
		defer wg.Done()
		var dst io.Writer = targetConn
		if countTraffic {
			dst = &countingWriter{w: targetConn, counter: &s.stats.bytesSent, connA: clientConn, connB: targetConn, idle: idleTimeout}
		} else if idleTimeout > 0 {
			dst = &deadlineWriter{w: targetConn, connA: clientConn, connB: targetConn, idle: idleTimeout}
		}
		_, _ = io.Copy(dst, clientReader)
		closeWrite(targetConn)
	}()

	// Upstream/Target -> Client
	go func() {
		defer wg.Done()
		var dst io.Writer = clientConn
		if countTraffic {
			dst = &countingWriter{w: clientConn, counter: &s.stats.bytesReceived, connA: clientConn, connB: targetConn, idle: idleTimeout}
		} else if idleTimeout > 0 {
			dst = &deadlineWriter{w: clientConn, connA: clientConn, connB: targetConn, idle: idleTimeout}
		}
		_, _ = io.Copy(dst, targetConn)
		closeWrite(clientConn)
	}()

	wg.Wait()
}

func (s *Server) handleHTTPProxy(w http.ResponseWriter, r *http.Request) {
	host := config.NormalizeHost(r.URL.Host)
	if host == "" {
		host = config.NormalizeHost(r.Host)
	}
	whitelisted := s.matcher.Match(host)

	var dialFn func(ctx context.Context, network, addr string) (net.Conn, error)
	if whitelisted {
		s.stats.routedRequests.Add(1)
		s.stats.recordDomain(host)
		dialFn = s.dialer.DialContext
	} else {
		if s.cfg.NonWhitelistMode == "direct" {
			s.stats.directRequests.Add(1)
			d := &net.Dialer{Timeout: s.cfg.DialTimeout()}
			dialFn = d.DialContext
		} else {
			s.stats.blockedRequests.Add(1)
			http.Error(w, "Forbidden: domain is not in tw-hls-proxy whitelist", http.StatusForbidden)
			return
		}
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	removeHopByHopHeaders(outReq.Header)

	tr := &http.Transport{
		DialContext:           dialFn,
		ResponseHeaderTimeout: s.cfg.DialTimeout(),
		DisableKeepAlives:     true,
	}
	defer tr.CloseIdleConnections()

	s.stats.activeConns.Add(1)
	defer s.stats.activeConns.Add(-1)

	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		s.stats.failedRequests.Add(1)
		s.stats.recordError(fmt.Errorf("HTTP %s: %w", host, err))
		http.Error(w, fmt.Sprintf("Bad Gateway: %v", err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	removeHopByHopHeaders(resp.Header)
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	n, _ := io.Copy(w, resp.Body)
	if whitelisted && n > 0 {
		s.stats.bytesReceived.Add(n)
	}
}

type countingWriter struct {
	w       io.Writer
	counter *atomic.Int64
	connA   net.Conn
	connB   net.Conn
	idle    time.Duration
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	if cw.idle > 0 {
		dl := time.Now().Add(cw.idle)
		_ = cw.connA.SetDeadline(dl)
		_ = cw.connB.SetDeadline(dl)
	}
	n, err := cw.w.Write(p)
	if n > 0 {
		cw.counter.Add(int64(n))
	}
	return n, err
}

type deadlineWriter struct {
	w     io.Writer
	connA net.Conn
	connB net.Conn
	idle  time.Duration
}

func (dw *deadlineWriter) Write(p []byte) (int, error) {
	if dw.idle > 0 {
		dl := time.Now().Add(dw.idle)
		_ = dw.connA.SetDeadline(dl)
		_ = dw.connB.SetDeadline(dl)
	}
	return dw.w.Write(p)
}

func closeWrite(c net.Conn) {
	type closeWriter interface {
		CloseWrite() error
	}
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
	} else {
		_ = c.Close()
	}
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailers",
	"Transfer-Encoding",
	"Upgrade",
}

func removeHopByHopHeaders(h http.Header) {
	for _, f := range h["Connection"] {
		for _, sf := range strings.Split(f, ",") {
			if sf = strings.TrimSpace(sf); sf != "" {
				h.Del(sf)
			}
		}
	}
	for _, hdr := range hopByHopHeaders {
		h.Del(hdr)
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}
