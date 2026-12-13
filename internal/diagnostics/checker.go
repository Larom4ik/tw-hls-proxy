package diagnostics

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tw-hls-proxy/internal/config"
	"tw-hls-proxy/internal/proxy"
)

// DNSCompareResult compares System DNS against Cloudflare and Google DoH for a single domain.
type DNSCompareResult struct {
	Domain        string
	SystemIPs     []string
	SystemErr     string
	SystemTCPRTT  time.Duration
	CloudflareIPs []string
	CloudflareErr string
	GoogleIPs     []string
	GoogleErr     string
	DoHTCPRTT     time.Duration
	IPMismatch    bool
}

// TransportProbeResult checks TCP/443 (HTTP/2) vs UDP/443 (QUIC / HTTP/3).
type TransportProbeResult struct {
	Domain       string
	SupportsQUIC bool
	TCP443OK     bool
	TCP443RTT    time.Duration
	ALPN         string
	TCPErr       string
	UDP443OK     bool
	UDP443RTT    time.Duration
	UDPErr       string
}

// ManifestProbeResult checks HTTPS availability of usher.ttvnw.net directly and via active backend.
type ManifestProbeResult struct {
	DirectOK       bool
	DirectStatus   int
	DirectRTT      time.Duration
	DirectErr      string
	BackendTested  bool
	BackendOK      bool
	BackendStatus  int
	BackendRTT     time.Duration
	BackendErr     string
}

// Report aggregates strictly measured network diagnostic results.
type Report struct {
	Timestamp       time.Time
	ListenAddr      string
	OwnProxyRunning bool
	PortConflict    bool
	PortConflictErr string
	Mode            string
	BackendLabel    string
	UpstreamTested  bool
	UpstreamResult  proxy.UpstreamTestResult
	DNSResults      []DNSCompareResult
	Transports      []TransportProbeResult
	Manifest        ManifestProbeResult
	Issues          []string
}

// CheckPortAvailable reports whether listenAddr is free (or already owned by our running proxy).
func CheckPortAvailable(listenAddr string, ownProxyRunning bool) (conflict bool, errMsg string) {
	if ownProxyRunning || listenAddr == "" {
		return false, ""
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return true, err.Error()
	}
	_ = ln.Close()
	return false, ""
}

// RunAll executes factual network diagnostics (port, backend, DNS vs DoH, HTTP/2 vs QUIC, usher).
func RunAll(ctx context.Context, cfg config.Config, ownProxyRunning bool, activeDialer proxy.TunnelDialer) Report {
	timeout := cfg.DiagTimeout()
	conflict, conflictErr := CheckPortAvailable(cfg.ListenAddr, ownProxyRunning)

	rep := Report{
		Timestamp:       time.Now(),
		ListenAddr:      cfg.ListenAddr,
		OwnProxyRunning: ownProxyRunning,
		PortConflict:    conflict,
		PortConflictErr: conflictErr,
		Mode:            cfg.Mode,
	}

	if activeDialer != nil {
		rep.BackendLabel = activeDialer.Describe()
	} else if cfg.Mode == "auto" {
		rep.BackendLabel = "AutoPool (подберёт узел при включении)"
	} else if strings.TrimSpace(cfg.Upstream) != "" {
		rep.BackendLabel = config.MaskUpstreamURL(cfg.Upstream)
	} else {
		rep.BackendLabel = "не задан"
	}

	if cfg.Mode != "auto" && strings.TrimSpace(cfg.Upstream) != "" {
		rep.UpstreamTested = true
		rep.UpstreamResult = proxy.TestUpstream(ctx, cfg.Upstream, "usher.ttvnw.net:443", timeout)
	}

	domains := []string{
		"usher.ttvnw.net",
		"gql.twitch.tv",
		"static-cdn.jtvnw.net",
		"twitch.tv",
	}
	for _, dom := range domains {
		rep.DNSResults = append(rep.DNSResults, compareDNS(ctx, dom, timeout))
	}

	probeHosts := []struct {
		host         string
		supportsQUIC bool
	}{
		{"usher.ttvnw.net", false},
		{"gql.twitch.tv", true},
		{"static-cdn.jtvnw.net", true},
	}
	for _, p := range probeHosts {
		rep.Transports = append(rep.Transports, probeTCPvsQUIC(ctx, p.host, p.supportsQUIC, timeout))
	}

	var backendDial func(context.Context, string, string) (net.Conn, error)
	if activeDialer != nil {
		backendDial = activeDialer.DialContext
	} else if cfg.Mode != "auto" && strings.TrimSpace(cfg.Upstream) != "" {
		if ud, err := proxy.NewUpstreamDialer(cfg.Upstream, timeout); err == nil {
			backendDial = ud.DialContext
		}
	}

	rep.Manifest = probeManifest(ctx, backendDial, timeout)
	rep.Issues = collectMeasuredIssues(rep)
	return rep
}

func compareDNS(ctx context.Context, domain string, timeout time.Duration) DNSCompareResult {
	res := DNSCompareResult{Domain: domain}

	sysCtx, cancelSys := context.WithTimeout(ctx, timeout)
	ips, err := net.DefaultResolver.LookupIP(sysCtx, "ip4", domain)
	cancelSys()
	if err != nil {
		res.SystemErr = err.Error()
	} else {
		for _, ip := range ips {
			res.SystemIPs = append(res.SystemIPs, ip.String())
		}
	}

	cfIPs, cfErr := queryDoH(ctx, "https://1.1.1.1/dns-query", domain, timeout)
	if cfErr != nil {
		res.CloudflareErr = cfErr.Error()
	} else {
		res.CloudflareIPs = cfIPs
	}

	gIPs, gErr := queryDoH(ctx, "https://dns.google/resolve", domain, timeout)
	if gErr != nil {
		res.GoogleErr = gErr.Error()
	} else {
		res.GoogleIPs = gIPs
	}

	if len(res.SystemIPs) > 0 {
		res.SystemTCPRTT = measureTCPRTT(ctx, net.JoinHostPort(res.SystemIPs[0], "443"), timeout)
	}

	dohIP := firstIP(res.CloudflareIPs, res.GoogleIPs)
	if dohIP != "" {
		res.DoHTCPRTT = measureTCPRTT(ctx, net.JoinHostPort(dohIP, "443"), timeout)
	}

	if len(res.SystemIPs) > 0 && dohIP != "" {
		if !hasOverlap(res.SystemIPs, res.CloudflareIPs) && !hasOverlap(res.SystemIPs, res.GoogleIPs) {
			res.IPMismatch = true
		}
	}

	return res
}

type dohResponse struct {
	Status int `json:"Status"`
	Answer []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

func queryDoH(ctx context.Context, endpoint, domain string, timeout time.Duration) ([]string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	u := fmt.Sprintf("%s?name=%s&type=A", endpoint, url.QueryEscape(domain))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")

	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return nil, err
	}

	var parsed dohResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}

	var ips []string
	for _, ans := range parsed.Answer {
		if ans.Type == 1 && net.ParseIP(ans.Data) != nil {
			ips = append(ips, ans.Data)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("нет A-записей (статус %d)", parsed.Status)
	}
	return ips, nil
}

func measureTCPRTT(ctx context.Context, addr string, timeout time.Duration) time.Duration {
	t0 := time.Now()
	d := &net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0
	}
	_ = conn.Close()
	return time.Since(t0)
}

func probeTCPvsQUIC(ctx context.Context, host string, supportsQUIC bool, timeout time.Duration) TransportProbeResult {
	res := TransportProbeResult{
		Domain:       host,
		SupportsQUIC: supportsQUIC,
	}
	addr := net.JoinHostPort(host, "443")

	t0 := time.Now()
	dialer := &net.Dialer{Timeout: timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		res.TCPErr = err.Error()
	} else {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: host,
			NextProtos: []string{"h2", "http/1.1"},
			MinVersion: tls.VersionTLS12,
		})
		hsCtx, cancel := context.WithTimeout(ctx, timeout)
		hsErr := tlsConn.HandshakeContext(hsCtx)
		cancel()
		if hsErr != nil {
			res.TCPErr = fmt.Sprintf("TLS: %v", hsErr)
		} else {
			res.TCP443OK = true
			res.TCP443RTT = time.Since(t0)
			res.ALPN = tlsConn.ConnectionState().NegotiatedProtocol
			if res.ALPN == "" {
				res.ALPN = "http/1.1"
			}
		}
		_ = tlsConn.Close()
	}

	if supportsQUIC {
		udpRTT, udpErr := probeQUICUDP(ctx, addr, timeout)
		if udpErr != nil {
			res.UDPErr = udpErr.Error()
		} else {
			res.UDP443OK = true
			res.UDP443RTT = udpRTT
		}
	}

	return res
}

func probeQUICUDP(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error) {
	if timeout > 3*time.Second {
		timeout = 3 * time.Second
	}
	d := &net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "udp4", addr)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	pkt := buildQUICProbePacket()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	t0 := time.Now()
	if _, err := conn.Write(pkt); err != nil {
		return 0, err
	}

	buf := make([]byte, 1500)
	n, err := conn.Read(buf)
	if err != nil {
		return 0, fmt.Errorf("нет ответа UDP/443")
	}
	if n < 5 {
		return 0, fmt.Errorf("некорректный ответ (%d байт)", n)
	}
	return time.Since(t0), nil
}

func buildQUICProbePacket() []byte {
	pkt := make([]byte, 1200)
	pkt[0] = 0xc0
	pkt[1] = 0x0a
	pkt[2] = 0x0a
	pkt[3] = 0x0a
	pkt[4] = 0x0a
	pkt[5] = 8
	_, _ = rand.Read(pkt[6:14])
	pkt[14] = 8
	_, _ = rand.Read(pkt[15:23])
	return pkt
}

func probeManifest(ctx context.Context, backendDial func(context.Context, string, string) (net.Conn, error), timeout time.Duration) ManifestProbeResult {
	res := ManifestProbeResult{}

	t0 := time.Now()
	status, err := fetchUsherHead(ctx, nil, timeout)
	if err != nil {
		res.DirectErr = err.Error()
	} else {
		res.DirectOK = true
		res.DirectStatus = status
		res.DirectRTT = time.Since(t0)
	}

	if backendDial != nil {
		res.BackendTested = true
		t1 := time.Now()
		st, berr := fetchUsherHead(ctx, backendDial, timeout)
		if berr != nil {
			res.BackendErr = berr.Error()
		} else {
			res.BackendOK = true
			res.BackendStatus = st
			res.BackendRTT = time.Since(t1)
		}
	}

	return res
}

func fetchUsherHead(ctx context.Context, dialFn func(context.Context, string, string) (net.Conn, error), timeout time.Duration) (int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tr := &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
	}
	if dialFn != nil {
		tr.DialContext = dialFn
	} else {
		d := &net.Dialer{Timeout: timeout}
		tr.DialContext = d.DialContext
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: timeout}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "https://usher.ttvnw.net/", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "tw-hls-proxy/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, nil
}

// collectMeasuredIssues reports ONLY actual failed checks from this diagnostic run.
func collectMeasuredIssues(rep Report) []string {
	var issues []string

	if rep.PortConflict {
		issues = append(issues, fmt.Sprintf("Локальный порт %s занят другим процессом (%s).", rep.ListenAddr, rep.PortConflictErr))
	}
	if rep.UpstreamTested && !rep.UpstreamResult.TunnelOK {
		issues = append(issues, fmt.Sprintf("Узел %s не открыл туннель к usher.ttvnw.net: %s", rep.BackendLabel, rep.UpstreamResult.Error))
	}
	for _, d := range rep.DNSResults {
		if d.SystemErr != "" {
			issues = append(issues, fmt.Sprintf("Системный DNS не разрешил %s (%s).", d.Domain, d.SystemErr))
		}
	}
	for _, tr := range rep.Transports {
		if !tr.TCP443OK {
			issues = append(issues, fmt.Sprintf("TCP/443 до %s недоступен (%s).", tr.Domain, tr.TCPErr))
		} else if tr.SupportsQUIC && !tr.UDP443OK {
			issues = append(issues, fmt.Sprintf("UDP/443 (QUIC) до %s не отвечает (TCP/443 работает).", tr.Domain))
		}
	}
	if !rep.Manifest.DirectOK {
		issues = append(issues, fmt.Sprintf("Прямой HTTPS-доступ к usher.ttvnw.net не прошёл (%s).", rep.Manifest.DirectErr))
	}
	if rep.Manifest.BackendTested && !rep.Manifest.BackendOK {
		issues = append(issues, fmt.Sprintf("HTTPS через активный узел к usher.ttvnw.net не прошёл (%s).", rep.Manifest.BackendErr))
	}

	return issues
}

func firstIP(lists ...[]string) string {
	for _, l := range lists {
		if len(l) > 0 {
			return l[0]
		}
	}
	return ""
}

func hasOverlap(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, ip := range a {
		set[ip] = struct{}{}
	}
	for _, ip := range b {
		if _, ok := set[ip]; ok {
			return true
		}
	}
	return false
}
