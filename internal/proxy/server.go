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

type DomainStat struct {
	Domain string
	Hits   int64
}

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

func (s StatsSnapshot) TotalBytes() int64 {
	return s.BytesSent + s.BytesReceived
}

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

var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 16*1024)
		return &buf
	},
}

// Server is a localhost-only, whitelist-only HTTP/HTTPS (CONNECT) proxy and PAC server.
type Server struct {
	cfg       config.Config
	pacServer *pac.Server
	stats     *Stats

	stateMu sync.RWMutex
	matcher *config.DomainMatcher
	dialer  TunnelDialer

	mu       sync.Mutex
	listener net.Listener
	httpSrv  *http.Server
	running  bool
}

// NewServer creates a proxy + PAC server backed by a static upstream proxy URL.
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

// NewServerWithDialer creates a proxy + PAC server backed by any TunnelDialer (AutoPool, PreWarm, or custom proxy).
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

func (s *Server) BackendDescription() string {
	s.stateMu.RLock()
	d := s.dialer
	s.stateMu.RUnlock()
	if d == nil {
		return ""
	}
	return d.Describe()
}

// AutoPool returns the underlying AutoPoolDialer when running in AutoPool mode, or nil otherwise.
func (s *Server) AutoPool() *AutoPoolDialer {
	s.stateMu.RLock()
	d := s.dialer
	s.stateMu.RUnlock()
	if pw, ok := d.(*PreWarmDialer); ok {
		d = pw.Base()
	}
	if ap, ok := d.(*AutoPoolDialer); ok {
		return ap
	}
	return nil
}

// UpdateDomains hot-swaps the active Control Plane whitelist and regenerates /proxy.pac without restart.
func (s *Server) UpdateDomains(matcher *config.DomainMatcher) {
	if matcher == nil || len(matcher.Patterns()) == 0 {
		return
	}
	s.stateMu.Lock()
	s.matcher = matcher
	s.stateMu.Unlock()
	s.pacServer.Update(s.cfg.ListenAddr, matcher.Patterns(), s.cfg.PACFailOpen)
}

// UpdateDialer hot-swaps the active upstream dialer safely without restarting the local listener.
func (s *Server) UpdateDialer(dialer TunnelDialer) {
	if dialer == nil {
		return
	}
	s.stateMu.Lock()
	old := s.dialer
	s.dialer = dialer
	s.stateMu.Unlock()
	if old != nil && old != dialer {
		if stopper, ok := old.(interface{ Stop() }); ok {
			stopper.Stop()
		}
	}
}

func (s *Server) Patterns() []string {
	s.stateMu.RLock()
	m := s.matcher
	s.stateMu.RUnlock()
	return m.Patterns()
}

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
		s.stateMu.RLock()
		d := s.dialer
		s.stateMu.RUnlock()
		if stopper, ok := d.(interface{ Stop() }); ok {
			stopper.Stop()
		}
		return err
	}
	s.stateMu.RLock()
	d := s.dialer
	s.stateMu.RUnlock()
	if stopper, ok := d.(interface{ Stop() }); ok {
		stopper.Stop()
	}
	return nil
}

func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.cfg.ListenAddr
}

func (s *Server) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func (s *Server) PACScript() string {
	return s.pacServer.Script()
}

func (s *Server) Stats() StatsSnapshot {
	return s.stats.snapshot(s.pacServer.Fetches())
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemote(r.RemoteAddr) {
		http.Error(w, "Forbidden: localhost only", http.StatusForbidden)
		return
	}

	if r.Method == http.MethodConnect {
		s.handleConnect(w, r)
		return
	}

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
	s.stateMu.RLock()
	matcher := s.matcher
	dialer := s.dialer
	s.stateMu.RUnlock()
	whitelisted := matcher.Match(host)

	var dialFn func(ctx context.Context, network, addr string) (net.Conn, error)
	if whitelisted {
		s.stats.routedRequests.Add(1)
		s.stats.recordDomain(host)
		dialFn = dialer.DialContext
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
		bufPtr := copyBufPool.Get().(*[]byte)
		defer copyBufPool.Put(bufPtr)
		var dst io.Writer = targetConn
		if countTraffic {
			dst = &countingWriter{w: targetConn, counter: &s.stats.bytesSent, connA: clientConn, connB: targetConn, idle: idleTimeout}
		} else if idleTimeout > 0 {
			dst = &deadlineWriter{w: targetConn, connA: clientConn, connB: targetConn, idle: idleTimeout}
		}
		_, _ = io.CopyBuffer(dst, clientReader, *bufPtr)
		closeWrite(targetConn)
	}()

	// Upstream/Target -> Client
	go func() {
		defer wg.Done()
		bufPtr := copyBufPool.Get().(*[]byte)
		defer copyBufPool.Put(bufPtr)
		var dst io.Writer = clientConn
		if countTraffic {
			dst = &countingWriter{w: clientConn, counter: &s.stats.bytesReceived, connA: clientConn, connB: targetConn, idle: idleTimeout}
		} else if idleTimeout > 0 {
			dst = &deadlineWriter{w: clientConn, connA: clientConn, connB: targetConn, idle: idleTimeout}
		}
		_, _ = io.CopyBuffer(dst, targetConn, *bufPtr)
		closeWrite(clientConn)
	}()

	wg.Wait()
}

func (s *Server) handleHTTPProxy(w http.ResponseWriter, r *http.Request) {
	host := config.NormalizeHost(r.URL.Host)
	if host == "" {
		host = config.NormalizeHost(r.Host)
	}
	s.stateMu.RLock()
	matcher := s.matcher
	dialer := s.dialer
	s.stateMu.RUnlock()
	whitelisted := matcher.Match(host)

	var dialFn func(ctx context.Context, network, addr string) (net.Conn, error)
	if whitelisted {
		s.stats.routedRequests.Add(1)
		s.stats.recordDomain(host)
		dialFn = dialer.DialContext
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
	w          io.Writer
	counter    *atomic.Int64
	connA      net.Conn
	connB      net.Conn
	idle       time.Duration
	lastUpdate time.Time
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	if cw.idle > 0 {
		now := time.Now()
		if now.Sub(cw.lastUpdate) >= time.Second {
			dl := now.Add(cw.idle)
			_ = cw.connA.SetDeadline(dl)
			_ = cw.connB.SetDeadline(dl)
			cw.lastUpdate = now
		}
	}
	n, err := cw.w.Write(p)
	if n > 0 {
		cw.counter.Add(int64(n))
	}
	return n, err
}

type deadlineWriter struct {
	w          io.Writer
	connA      net.Conn
	connB      net.Conn
	idle       time.Duration
	lastUpdate time.Time
}

func (dw *deadlineWriter) Write(p []byte) (int, error) {
	if dw.idle > 0 {
		now := time.Now()
		if now.Sub(dw.lastUpdate) >= time.Second {
			dl := now.Add(dw.idle)
			_ = dw.connA.SetDeadline(dl)
			_ = dw.connB.SetDeadline(dl)
			dw.lastUpdate = now
		}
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
