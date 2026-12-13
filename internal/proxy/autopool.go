package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// TunnelDialer abstracts any upstream backend (AutoPool or custom SOCKS5/HTTP/HTTPS proxy).
type TunnelDialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Describe() string
}

// PoolNode represents a single verified non-restricted proxy in AutoPool.
type PoolNode struct {
	URL     string
	Country string
	Label   string
	RTT     time.Duration
}

// PoolStatus summarizes the active AutoPool state for the UI header and diagnostics.
type PoolStatus struct {
	ActiveNode string
	ActiveRTT  time.Duration
	Healthy    int
	Refreshing bool
	LastError  string
}

// AutoPoolDialer fetches EU-first proxies, verifies usher + gql + exit country,
// and uses a sticky primary node (so gql.twitch.tv and usher.ttvnw.net always share
// the exact same exit IP) with fast failover & automatic promotion on failure.
type AutoPoolDialer struct {
	timeout time.Duration

	mu         sync.RWMutex
	nodes      []PoolNode
	refreshing bool
	lastError  string
}

// NewAutoPoolDialer creates a new self-healing AutoPool dialer.
func NewAutoPoolDialer(timeout time.Duration) *AutoPoolDialer {
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	return &AutoPoolDialer{
		timeout: timeout,
	}
}

var euProxyFeeds = []struct {
	scheme string
	url    string
}{
	// Fast European proxies first (low RTT to Twitch EU PoPs)
	{
		scheme: "http",
		url:    "https://api.proxyscrape.com/v2/?request=displayproxies&protocol=http&timeout=2500&country=DE,NL,FI,SE,PL,GB,FR,AT,CH,CZ,NO,DK,BE,IE&ssl=yes&anonymity=all",
	},
	{
		scheme: "socks5",
		url:    "https://api.proxyscrape.com/v2/?request=displayproxies&protocol=socks5&timeout=2500&country=DE,NL,FI,SE,PL,GB,FR,AT,CH,CZ,NO,DK,BE,IE",
	},
	{
		scheme: "http",
		url:    "https://api.proxyscrape.com/v2/?request=displayproxies&protocol=http&timeout=3500&country=US,CA&ssl=yes&anonymity=all",
	},
}

var fallbackProxyFeeds = []struct {
	scheme string
	url    string
}{
	{
		scheme: "http",
		url:    "https://raw.githubusercontent.com/monosans/proxy-list/main/proxies/http.txt",
	},
	{
		scheme: "socks5",
		url:    "https://raw.githubusercontent.com/monosans/proxy-list/main/proxies/socks5.txt",
	},
}

var restrictedCountries = map[string]bool{
	"RU": true,
	"KR": true,
	"PT": true,
	"RO": true,
	"BY": true,
}

var preferredEUCountries = map[string]bool{
	"DE": true, "NL": true, "FI": true, "SE": true, "PL": true,
	"GB": true, "FR": true, "AT": true, "CH": true, "CZ": true,
	"NO": true, "DK": true, "BE": true, "IE": true, "EE": true,
	"LV": true, "LT": true, "SK": true, "HU": true, "LU": true,
}

// Refresh fetches EU-first proxy lists, verifies clean TLS to both usher.ttvnw.net and
// gql.twitch.tv + exit country, and ranks the fastest low-latency nodes first.
func (p *AutoPoolDialer) Refresh(ctx context.Context, onProgress func(msg string)) error {
	p.mu.Lock()
	if p.refreshing {
		p.mu.Unlock()
		return nil
	}
	p.refreshing = true
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.refreshing = false
		p.mu.Unlock()
	}()

	if onProgress != nil {
		onProgress("Загрузка списков быстрых зарубежных узлов...")
	}

	candidates := fetchCandidateProxies(ctx, euProxyFeeds)
	if len(candidates) < 60 {
		extra := fetchCandidateProxies(ctx, fallbackProxyFeeds)
		candidates = mergeUnique(candidates, extra)
	}
	if len(candidates) == 0 {
		err := errors.New("не удалось загрузить списки узлов (проверьте подключение к интернету)")
		p.mu.Lock()
		p.lastError = err.Error()
		p.mu.Unlock()
		return err
	}

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	rng.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
	if len(candidates) > 200 {
		candidates = candidates[:200]
	}

	if onProgress != nil {
		onProgress(fmt.Sprintf("Проверка скорости %d узлов (usher + gql + регион)...", len(candidates)))
	}

	verified := verifyProxyCandidates(ctx, candidates, 10, 3500*time.Millisecond)
	if len(verified) == 0 {
		// Second attempt with broader global feeds if EU-only batch yielded none
		fb := fetchCandidateProxies(ctx, fallbackProxyFeeds)
		rng.Shuffle(len(fb), func(i, j int) { fb[i], fb[j] = fb[j], fb[i] })
		if len(fb) > 160 {
			fb = fb[:160]
		}
		if len(fb) > 0 {
			verified = verifyProxyCandidates(ctx, fb, 8, 4*time.Second)
		}
	}
	if len(verified) == 0 {
		err := errors.New("не найдено живых узлов для Twitch — попробуйте повторить запуск или укажите свой прокси в [3]")
		p.mu.Lock()
		p.lastError = err.Error()
		p.mu.Unlock()
		return err
	}

	// Sort by effective speed (give EU nodes a small preference bonus for stability to EU Twitch PoPs).
	sort.Slice(verified, func(i, j int) bool {
		scoreI := verified[i].RTT
		if !preferredEUCountries[verified[i].Country] {
			scoreI += 120 * time.Millisecond
		}
		scoreJ := verified[j].RTT
		if !preferredEUCountries[verified[j].Country] {
			scoreJ += 120 * time.Millisecond
		}
		return scoreI < scoreJ
	})

	p.mu.Lock()
	p.nodes = verified
	p.lastError = ""
	p.mu.Unlock()
	return nil
}

// DialContext connects through the sticky primary node (ensuring gql.twitch.tv and
// usher.ttvnw.net always share the exact same exit IP for valid Twitch PlaybackAccessTokens).
// If the sticky primary fails within 2.5s, it immediately fails over to the next node and
// promotes that healthy node to become the new sticky primary.
func (p *AutoPoolDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	p.mu.RLock()
	snapshot := make([]PoolNode, len(p.nodes))
	copy(snapshot, p.nodes)
	p.mu.RUnlock()

	if len(snapshot) == 0 {
		refreshCtx, cancel := context.WithTimeout(ctx, 14*time.Second)
		err := p.Refresh(refreshCtx, nil)
		cancel()
		if err != nil {
			return nil, err
		}
		p.mu.RLock()
		snapshot = make([]PoolNode, len(p.nodes))
		copy(snapshot, p.nodes)
		p.mu.RUnlock()
	}

	perNodeTimeout := 2500 * time.Millisecond
	if p.timeout > 0 && p.timeout < perNodeTimeout {
		perNodeTimeout = p.timeout
	}

	var lastErr error
	for idx, node := range snapshot {
		if ctx.Err() != nil {
			break
		}
		d, err := NewUpstreamDialer(node.URL, perNodeTimeout)
		if err != nil {
			p.demoteNode(node.URL)
			continue
		}
		dialCtx, cancel := context.WithTimeout(ctx, perNodeTimeout)
		conn, err := d.DialContext(dialCtx, network, addr)
		cancel()
		if err == nil {
			// If we failed over to a backup node, promote it to sticky primary so all
			// subsequent gql + usher requests consistently use the same exit IP.
			if idx > 0 {
				p.promoteNode(node.URL)
			}
			return conn, nil
		}
		lastErr = err
		p.demoteNode(node.URL)
	}

	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
		defer cancel()
		_ = p.Refresh(bgCtx, nil)
	}()

	if lastErr != nil {
		return nil, fmt.Errorf("все узлы AutoPool не ответили: %w", lastErr)
	}
	return nil, errors.New("AutoPool не содержит активных узлов")
}

func (p *AutoPoolDialer) promoteNode(goodURL string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, n := range p.nodes {
		if n.URL == goodURL && i > 0 {
			p.nodes[0], p.nodes[i] = p.nodes[i], p.nodes[0]
			return
		}
	}
}

func (p *AutoPoolDialer) demoteNode(badURL string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.nodes[:0]
	for _, n := range p.nodes {
		if n.URL != badURL {
			out = append(out, n)
		}
	}
	p.nodes = out
	if len(p.nodes) <= 2 && !p.refreshing {
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
			defer cancel()
			_ = p.Refresh(bgCtx, nil)
		}()
	}
}

// Status returns a thread-safe summary of AutoPool.
func (p *AutoPoolDialer) Status() PoolStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st := PoolStatus{
		Healthy:    len(p.nodes),
		Refreshing: p.refreshing,
		LastError:  p.lastError,
	}
	if len(p.nodes) > 0 {
		st.ActiveNode = p.nodes[0].Label
		st.ActiveRTT = p.nodes[0].RTT
	}
	return st
}

// Describe returns a concise display label for logs/UI.
func (p *AutoPoolDialer) Describe() string {
	st := p.Status()
	if st.Healthy > 0 {
		return fmt.Sprintf("AutoPool: %s (%d мс, резерв: %d)", st.ActiveNode, st.ActiveRTT.Milliseconds(), st.Healthy)
	}
	return "AutoPool (поиск узлов)"
}

func fetchCandidateProxies(ctx context.Context, feeds []struct {
	scheme string
	url    string
}) []string {
	type feedRes struct {
		urls []string
	}
	ch := make(chan feedRes, len(feeds))
	var wg sync.WaitGroup

	client := &http.Client{
		Timeout: 4 * time.Second,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}

	for _, f := range feeds {
		wg.Add(1)
		go func(scheme, feedURL string) {
			defer wg.Done()
			reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, feedURL, nil)
			if err != nil {
				return
			}
			req.Header.Set("User-Agent", "tw-hls-proxy/1.0")
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}

			var items []string
			sc := bufio.NewScanner(io.LimitReader(resp.Body, 256*1024))
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				h, port, err := net.SplitHostPort(line)
				if err != nil || net.ParseIP(h) == nil || port == "" {
					continue
				}
				items = append(items, fmt.Sprintf("%s://%s:%s", scheme, h, port))
				if len(items) >= 100 {
					break
				}
			}
			ch <- feedRes{urls: items}
		}(f.scheme, f.url)
	}

	go func() {
		wg.Wait()
		close(ch)
	}()

	var all []string
	seen := make(map[string]struct{})
	for r := range ch {
		for _, u := range r.urls {
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			all = append(all, u)
		}
	}
	return all
}

func mergeUnique(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range b {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func verifyProxyCandidates(parentCtx context.Context, candidates []string, targetCount int, perNodeTimeout time.Duration) []PoolNode {
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	jobs := make(chan string, len(candidates))
	for _, c := range candidates {
		jobs <- c
	}
	close(jobs)

	var (
		mu       sync.Mutex
		verified []PoolNode
		wg       sync.WaitGroup
	)

	workers := 56
	if len(candidates) < workers {
		workers = len(candidates)
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rawURL := range jobs {
				select {
				case <-ctx.Done():
					return
				default:
				}

				country, rtt, ok := probeTwitchProxyCandidate(ctx, rawURL, perNodeTimeout)
				if !ok {
					continue
				}

				hostLabel := strings.TrimPrefix(strings.TrimPrefix(rawURL, "http://"), "socks5://")
				label := fmt.Sprintf("[%s] %s", country, hostLabel)
				mu.Lock()
				verified = append(verified, PoolNode{
					URL:     rawURL,
					Country: country,
					Label:   label,
					RTT:     rtt,
				})
				done := len(verified) >= targetCount
				mu.Unlock()
				if done {
					cancel()
					return
				}
			}
		}()
	}

	wg.Wait()
	return verified
}

// probeTwitchProxyCandidate verifies that a proxy:
//  1. Opens a clean TLS tunnel to usher.ttvnw.net:443 without MITM.
//  2. Opens a clean TLS tunnel to gql.twitch.tv:443 without MITM.
//  3. Exits from a non-restricted country (excludes RU, KR, PT, RO, BY).
func probeTwitchProxyCandidate(ctx context.Context, rawURL string, timeout time.Duration) (string, time.Duration, bool) {
	dialer, err := NewUpstreamDialer(rawURL, timeout)
	if err != nil {
		return "", 0, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	t0 := time.Now()
	if err := probeTLSThroughDialer(probeCtx, dialer, "usher.ttvnw.net"); err != nil {
		return "", 0, false
	}
	rtt := time.Since(t0)

	if err := probeTLSThroughDialer(probeCtx, dialer, "gql.twitch.tv"); err != nil {
		return "", 0, false
	}

	country, ok := checkProxyExitCountry(probeCtx, dialer, timeout)
	if !ok || restrictedCountries[country] {
		return "", 0, false
	}
	return country, rtt, true
}

func probeTLSThroughDialer(ctx context.Context, dialer *UpstreamDialer, host string) error {
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
	if err != nil {
		return err
	}
	tlsConn := tls.Client(conn, &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	})
	err = tlsConn.HandshakeContext(ctx)
	_ = tlsConn.Close()
	return err
}

func checkProxyExitCountry(ctx context.Context, dialer *UpstreamDialer, timeout time.Duration) (string, bool) {
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.cloudflare.com/cdn-cgi/trace", nil)
	if err != nil {
		return "", false
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}

	sc := bufio.NewScanner(io.LimitReader(resp.Body, 4096))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "loc=") {
			cc := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(line, "loc=")))
			if len(cc) == 2 && cc != "XX" {
				return cc, true
			}
		}
	}
	return "", false
}
