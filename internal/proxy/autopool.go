package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	poolCacheTTL        = 6 * time.Hour
	watchdogInterval    = 45 * time.Second
	maxConsecutiveFails = 2
)

// TunnelDialer abstracts any upstream backend (AutoPool or custom SOCKS5/HTTP/HTTPS proxy).
type TunnelDialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Describe() string
}

// PoolNode represents a single verified non-restricted proxy in AutoPool.
type PoolNode struct {
	URL       string        `json:"url"`
	Country   string        `json:"country"`
	Label     string        `json:"label"`
	RTT       time.Duration `json:"rtt_ns"`
	CheckedAt time.Time     `json:"checked_at"`
	FailCount int           `json:"-"`
}

// PoolStatus summarizes the active AutoPool state for the UI header and diagnostics.
type PoolStatus struct {
	ActiveNode      string
	ActiveCountry   string
	ActiveRTT       time.Duration
	Healthy         int
	Refreshing      bool
	LoadedFromCache bool
	LastError       string
}

type poolCacheFile struct {
	UpdatedAt time.Time  `json:"updated_at"`
	Nodes     []PoolNode `json:"nodes"`
}

// AutoPoolDialer fetches EU-first proxy lists, verifies real usher HTTP + gql TLS + exit country
// in parallel, caches healthy nodes on disk (pool_cache.json) for instant startup, runs a
// background health watchdog, and uses a sticky primary node so gql.twitch.tv and
// usher.ttvnw.net always share the exact same exit IP.
type AutoPoolDialer struct {
	timeout   time.Duration
	cachePath string

	mu              sync.RWMutex
	nodes           []PoolNode
	refreshing      bool
	loadedFromCache bool
	lastError       string

	watchOnce sync.Once
	stopOnce  sync.Once
	watchCtx  context.Context
	watchStop context.CancelFunc
}

// NewAutoPoolDialer creates a new self-healing AutoPool dialer.
func NewAutoPoolDialer(timeout time.Duration) *AutoPoolDialer {
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	wCtx, wCancel := context.WithCancel(context.Background())
	return &AutoPoolDialer{
		timeout:   timeout,
		watchCtx:  wCtx,
		watchStop: wCancel,
	}
}

// SetCachePath enables persistent caching of verified nodes to pool_cache.json.
func (p *AutoPoolDialer) SetCachePath(path string) {
	p.mu.Lock()
	p.cachePath = path
	p.mu.Unlock()
}

// StartWatchdog launches a lightweight background health monitor that silently checks
// the sticky primary node and refills the pool before a dead node stalls the browser.
func (p *AutoPoolDialer) StartWatchdog() {
	p.watchOnce.Do(func() {
		go p.watchdogLoop()
	})
}

// Stop terminates the background health watchdog cleanly.
func (p *AutoPoolDialer) Stop() {
	p.stopOnce.Do(func() {
		if p.watchStop != nil {
			p.watchStop()
		}
	})
}

func (p *AutoPoolDialer) watchdogLoop() {
	ticker := time.NewTicker(watchdogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.watchCtx.Done():
			return
		case <-ticker.C:
			p.checkPrimaryHealth()
		}
	}
}

func (p *AutoPoolDialer) checkPrimaryHealth() {
	p.mu.RLock()
	if len(p.nodes) == 0 {
		refreshing := p.refreshing
		p.mu.RUnlock()
		if !refreshing {
			ctx, cancel := context.WithTimeout(p.watchCtx, 18*time.Second)
			_ = p.Refresh(ctx, nil)
			cancel()
		}
		return
	}
	primary := p.nodes[0]
	nodeCount := len(p.nodes)
	refreshing := p.refreshing
	p.mu.RUnlock()

	probeCtx, cancel := context.WithTimeout(p.watchCtx, 3*time.Second)
	d, err := NewUpstreamDialer(primary.URL, 3*time.Second)
	var rtt time.Duration
	if err == nil {
		rtt, err = probeUsherHTTP(probeCtx, d)
	}
	cancel()

	if p.watchCtx.Err() != nil {
		return
	}

	if err == nil {
		p.recordSuccess(primary.URL, rtt)
	} else {
		p.recordFailure(primary.URL)
	}

	if nodeCount <= 3 && !refreshing {
		go func() {
			ctx, cancel := context.WithTimeout(p.watchCtx, 18*time.Second)
			defer cancel()
			_ = p.Refresh(ctx, nil)
		}()
	}
}

type proxyFeed struct {
	scheme string
	url    string
}

// Primary feeds: country-filtered fast European pools served over jsDelivr CDN.
var euProxyFeeds = []proxyFeed{
	{scheme: "auto", url: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/countries/DE/data.txt"},
	{scheme: "auto", url: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/countries/NL/data.txt"},
	{scheme: "auto", url: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/countries/GB/data.txt"},
	{scheme: "auto", url: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/countries/FR/data.txt"},
	{scheme: "auto", url: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/countries/PL/data.txt"},
	{scheme: "auto", url: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/countries/FI/data.txt"},
	{scheme: "auto", url: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/countries/SE/data.txt"},
	{scheme: "http", url: "https://api.proxyscrape.com/v2/?request=displayproxies&protocol=http&timeout=2500&country=DE,NL,FI,SE,PL,GB,FR,AT,CH,CZ,NO,DK,BE,IE&ssl=yes&anonymity=all"},
	{scheme: "socks5", url: "https://api.proxyscrape.com/v2/?request=displayproxies&protocol=socks5&timeout=2500&country=DE,NL,FI,SE,PL,GB,FR,AT,CH,CZ,NO,DK,BE,IE"},
}

// Secondary feeds: broader global pools if EU-only feeds are temporarily insufficient.
var fallbackProxyFeeds = []proxyFeed{
	{scheme: "auto", url: "https://cdn.jsdelivr.net/gh/proxifly/free-proxy-list@main/proxies/protocols/http/data.txt"},
	{scheme: "http", url: "https://raw.githubusercontent.com/monosans/proxy-list/main/proxies/http.txt"},
	{scheme: "socks5", url: "https://raw.githubusercontent.com/monosans/proxy-list/main/proxies/socks5.txt"},
	{scheme: "http", url: "https://api.proxyscrape.com/v2/?request=displayproxies&protocol=http&timeout=3500&country=US,CA&ssl=yes&anonymity=all"},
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

// WarmStart attempts to start immediately from cached healthy nodes (pool_cache.json).
// If cache is valid and responds quickly, startup completes in under a second and any
// reserve refill runs silently in the background. Otherwise it performs a full EU-first Refresh.
func (p *AutoPoolDialer) WarmStart(ctx context.Context, onProgress func(msg string)) error {
	cached := p.loadCache()
	if len(cached) > 0 {
		if onProgress != nil {
			onProgress(fmt.Sprintf("Быстрая проверка кэша (%d сохранённых узлов)...", len(cached)))
		}
		urls := make([]string, 0, len(cached))
		for _, n := range cached {
			urls = append(urls, n.URL)
		}
		verified := verifyProxyCandidates(ctx, urls, 6, 2500*time.Millisecond)
		if len(verified) > 0 {
			sortPoolNodes(verified)
			p.mu.Lock()
			p.nodes = verified
			p.loadedFromCache = true
			p.lastError = ""
			p.mu.Unlock()
			p.saveCache()

			if len(verified) < 5 {
				go func() {
					bgCtx, cancel := context.WithTimeout(p.watchCtx, 20*time.Second)
					defer cancel()
					_ = p.Refresh(bgCtx, nil)
				}()
			}
			return nil
		}
	}

	return p.Refresh(ctx, onProgress)
}

// Refresh fetches EU-first proxy lists, verifies real usher HTTP + gql TLS + exit country
// in parallel, ranks the fastest balanced EU nodes first, and persists them to pool_cache.json.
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
		onProgress("Загрузка списков быстрых EU-узлов...")
	}

	candidates := fetchCandidateProxies(ctx, euProxyFeeds)
	if len(candidates) < 80 {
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
		onProgress(fmt.Sprintf("Параллельная проверка %d узлов (usher HTTP + gql TLS + регион)...", len(candidates)))
	}

	verified := verifyProxyCandidates(ctx, candidates, 6, 2800*time.Millisecond)
	if len(verified) == 0 {
		if onProgress != nil {
			onProgress("Расширение поиска по резервным спискам...")
		}
		fb := fetchCandidateProxies(ctx, fallbackProxyFeeds)
		rng.Shuffle(len(fb), func(i, j int) { fb[i], fb[j] = fb[j], fb[i] })
		if len(fb) > 200 {
			fb = fb[:200]
		}
		if len(fb) > 0 {
			verified = verifyProxyCandidates(ctx, fb, 6, 3000*time.Millisecond)
		}
	}
	if len(verified) == 0 {
		err := errors.New("не найдено живых узлов для Twitch — повторите запуск или укажите свой прокси в [3]")
		p.mu.Lock()
		p.lastError = err.Error()
		p.mu.Unlock()
		return err
	}

	sortPoolNodes(verified)

	p.mu.Lock()
	p.nodes = verified
	p.loadedFromCache = false
	p.lastError = ""
	p.mu.Unlock()

	p.saveCache()
	return nil
}

func sortPoolNodes(nodes []PoolNode) {
	sort.Slice(nodes, func(i, j int) bool {
		scoreI := nodes[i].RTT
		if !preferredEUCountries[nodes[i].Country] {
			scoreI += 120 * time.Millisecond
		}
		scoreJ := nodes[j].RTT
		if !preferredEUCountries[nodes[j].Country] {
			scoreJ += 120 * time.Millisecond
		}
		return scoreI < scoreJ
	})
}

// DialContext connects through the sticky primary node so gql.twitch.tv and usher.ttvnw.net
// always share the same exit IP. On failure, the circuit breaker moves to the next healthy node
// and promotes it immediately.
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

	perNodeTimeout := 2200 * time.Millisecond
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
			p.recordFailure(node.URL)
			continue
		}
		t0 := time.Now()
		dialCtx, cancel := context.WithTimeout(ctx, perNodeTimeout)
		conn, err := d.DialContext(dialCtx, network, addr)
		cancel()
		if err == nil {
			p.recordSuccess(node.URL, time.Since(t0))
			if idx > 0 {
				p.promoteNode(node.URL)
			}
			return conn, nil
		}
		lastErr = err
		p.recordFailure(node.URL)
	}

	go func() {
		bgCtx, cancel := context.WithTimeout(p.watchCtx, 18*time.Second)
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

func (p *AutoPoolDialer) recordSuccess(nodeURL string, sampleRTT time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.nodes {
		if p.nodes[i].URL == nodeURL {
			p.nodes[i].FailCount = 0
			p.nodes[i].CheckedAt = time.Now()
			if sampleRTT > 0 && p.nodes[i].RTT > 0 {
				// Exponential moving average so RTT stays realistic without jittering wildly.
				p.nodes[i].RTT = (p.nodes[i].RTT*3 + sampleRTT) / 4
			}
			return
		}
	}
}

// recordFailure implements a 2-strike circuit breaker:
//  - 1st failure: moves the node to the tail so the next request avoids it immediately.
//  - 2nd consecutive failure: evicts the node and triggers background refill when reserve is low.
func (p *AutoPoolDialer) recordFailure(badURL string) {
	p.mu.Lock()
	idx := -1
	for i := range p.nodes {
		if p.nodes[i].URL == badURL {
			idx = i
			break
		}
	}
	if idx < 0 {
		p.mu.Unlock()
		return
	}

	p.nodes[idx].FailCount++
	evicted := false
	if p.nodes[idx].FailCount >= maxConsecutiveFails {
		p.nodes = append(p.nodes[:idx], p.nodes[idx+1:]...)
		evicted = true
	} else if len(p.nodes) > 1 {
		node := p.nodes[idx]
		p.nodes = append(p.nodes[:idx], p.nodes[idx+1:]...)
		p.nodes = append(p.nodes, node)
	}
	needRefill := len(p.nodes) <= 2 && !p.refreshing
	p.mu.Unlock()

	if evicted {
		p.saveCache()
	}
	if needRefill {
		go func() {
			bgCtx, cancel := context.WithTimeout(p.watchCtx, 18*time.Second)
			defer cancel()
			_ = p.Refresh(bgCtx, nil)
		}()
	}
}

// Nodes returns a read-only snapshot of the currently ranked healthy nodes.
func (p *AutoPoolDialer) Nodes() []PoolNode {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]PoolNode, len(p.nodes))
	copy(out, p.nodes)
	return out
}

// SelectNode pins the node at index as the sticky primary node immediately.
func (p *AutoPoolDialer) SelectNode(index int) (PoolNode, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.nodes) {
		return PoolNode{}, false
	}
	if index > 0 {
		node := p.nodes[index]
		p.nodes = append(p.nodes[:index], p.nodes[index+1:]...)
		p.nodes = append([]PoolNode{node}, p.nodes...)
	}
	p.nodes[0].FailCount = 0
	return p.nodes[0], true
}

// RotateNext rotates the current sticky primary to the back and activates the next healthy node.
func (p *AutoPoolDialer) RotateNext() (PoolNode, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.nodes) < 2 {
		if len(p.nodes) == 1 {
			return p.nodes[0], false
		}
		return PoolNode{}, false
	}
	first := p.nodes[0]
	p.nodes = append(p.nodes[1:], first)
	p.nodes[0].FailCount = 0
	return p.nodes[0], true
}

// Status returns a thread-safe summary of AutoPool.
func (p *AutoPoolDialer) Status() PoolStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st := PoolStatus{
		Healthy:         len(p.nodes),
		Refreshing:      p.refreshing,
		LoadedFromCache: p.loadedFromCache,
		LastError:       p.lastError,
	}
	if len(p.nodes) > 0 {
		st.ActiveNode = p.nodes[0].Label
		st.ActiveCountry = p.nodes[0].Country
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

func (p *AutoPoolDialer) loadCache() []PoolNode {
	p.mu.RLock()
	path := p.cachePath
	p.mu.RUnlock()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cf poolCacheFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return nil
	}
	if time.Since(cf.UpdatedAt) > poolCacheTTL {
		return nil
	}
	now := time.Now()
	var fresh []PoolNode
	for _, n := range cf.Nodes {
		if n.URL == "" || restrictedCountries[n.Country] {
			continue
		}
		if !n.CheckedAt.IsZero() && now.Sub(n.CheckedAt) > poolCacheTTL {
			continue
		}
		fresh = append(fresh, n)
	}
	return fresh
}

func (p *AutoPoolDialer) saveCache() {
	p.mu.RLock()
	path := p.cachePath
	snapshot := make([]PoolNode, len(p.nodes))
	copy(snapshot, p.nodes)
	p.mu.RUnlock()
	if path == "" || len(snapshot) == 0 {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	cf := poolCacheFile{
		UpdatedAt: time.Now(),
		Nodes:     snapshot,
	}
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(path)
		_ = os.Rename(tmp, path)
	}
}

func fetchCandidateProxies(ctx context.Context, feeds []proxyFeed) []string {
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
		go func(feed proxyFeed) {
			defer wg.Done()
			reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, feed.url, nil)
			if err != nil {
				return
			}
			req.Header.Set("User-Agent", "tw-hls-proxy/1.1")
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}

			var httpItems []string
			var socksItems []string
			sc := bufio.NewScanner(io.LimitReader(resp.Body, 1024*1024))
			for sc.Scan() {
				if u, ok := parseProxyFeedLine(feed.scheme, sc.Text()); ok {
					if strings.HasPrefix(u, "socks5://") {
						socksItems = append(socksItems, u)
					} else {
						httpItems = append(httpItems, u)
					}
				}
			}
			// Shuffle each protocol separately so we always sample a balanced mix of
			// HTTP CONNECT and SOCKS5 proxies instead of taking only the first 80 lines.
			rng := rand.New(rand.NewSource(time.Now().UnixNano()))
			rng.Shuffle(len(httpItems), func(i, j int) { httpItems[i], httpItems[j] = httpItems[j], httpItems[i] })
			rng.Shuffle(len(socksItems), func(i, j int) { socksItems[i], socksItems[j] = socksItems[j], socksItems[i] })
			if len(httpItems) > 60 {
				httpItems = httpItems[:60]
			}
			if len(socksItems) > 30 {
				socksItems = socksItems[:30]
			}
			items := append(httpItems, socksItems...)
			ch <- feedRes{urls: items}
		}(f)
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

// parseProxyFeedLine normalizes lines from either scheme://ip:port feeds or bare ip:port lists.
// Unsupported protocols (e.g. socks4://) and invalid entries are safely rejected.
func parseProxyFeedLine(defaultScheme, rawLine string) (string, bool) {
	line := strings.TrimSpace(rawLine)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", false
	}

	scheme := defaultScheme
	hostPort := line
	if idx := strings.Index(line, "://"); idx > 0 {
		scheme = strings.ToLower(strings.TrimSpace(line[:idx]))
		hostPort = strings.TrimSpace(line[idx+3:])
	}

	switch scheme {
	case "http", "https", "socks5":
	default:
		return "", false
	}

	if slash := strings.IndexByte(hostPort, '/'); slash >= 0 {
		hostPort = hostPort[:slash]
	}
	h, port, err := net.SplitHostPort(hostPort)
	if err != nil || net.ParseIP(h) == nil || port == "" {
		return "", false
	}
	return fmt.Sprintf("%s://%s:%s", scheme, h, port), true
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

	workers := 96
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

				hostLabel := rawURL
				for _, pfx := range []string{"http://", "https://", "socks5://"} {
					hostLabel = strings.TrimPrefix(hostLabel, pfx)
				}
				protoTag := "HTTP"
				if strings.HasPrefix(rawURL, "socks5://") {
					protoTag = "SOCKS5"
				} else if strings.HasPrefix(rawURL, "https://") {
					protoTag = "HTTPS"
				}
				label := fmt.Sprintf("[%s/%s] %s", country, protoTag, hostLabel)
				mu.Lock()
				verified = append(verified, PoolNode{
					URL:       rawURL,
					Country:   country,
					Label:     label,
					RTT:       rtt,
					CheckedAt: time.Now(),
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

// probeTwitchProxyCandidate verifies in parallel that a proxy:
//  1. Opens a real HTTPS connection to usher.ttvnw.net and gets an authentic HTTP response (zero MITM).
//  2. Opens a clean TLS tunnel to gql.twitch.tv:443.
//  3. Exits from a non-restricted country (excludes RU, KR, PT, RO, BY).
// Returns the balanced average RTT across usher + gql.
func probeTwitchProxyCandidate(ctx context.Context, rawURL string, timeout time.Duration) (string, time.Duration, bool) {
	dialer, err := NewUpstreamDialer(rawURL, timeout)
	if err != nil {
		return "", 0, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Step 1: fast gate on real usher.ttvnw.net HTTPS response
	usherRTT, err := probeUsherHTTP(probeCtx, dialer)
	if err != nil {
		return "", 0, false
	}

	// Step 2: run gql TLS check and exit-country check concurrently to halve probe latency
	var (
		gqlRTT  time.Duration
		gqlErr  error
		country string
		ccOK    bool
		wg      sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		t0 := time.Now()
		gqlErr = probeTLSThroughDialer(probeCtx, dialer, "gql.twitch.tv")
		gqlRTT = time.Since(t0)
	}()
	go func() {
		defer wg.Done()
		country, ccOK = checkProxyExitCountry(probeCtx, dialer, timeout)
	}()
	wg.Wait()

	if gqlErr != nil || !ccOK || restrictedCountries[country] {
		return "", 0, false
	}
	avgRTT := (usherRTT + gqlRTT) / 2
	return country, avgRTT, true
}

func probeUsherHTTP(ctx context.Context, dialer *UpstreamDialer) (time.Duration, error) {
	t0 := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", "usher.ttvnw.net:443")
	if err != nil {
		return 0, err
	}
	tlsConn := tls.Client(conn, &tls.Config{
		ServerName: "usher.ttvnw.net",
		MinVersion: tls.VersionTLS12,
	})
	defer tlsConn.Close()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return 0, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = tlsConn.SetDeadline(dl)
	}
	if _, err := io.WriteString(tlsConn, "HEAD / HTTP/1.1\r\nHost: usher.ttvnw.net\r\nUser-Agent: tw-hls-proxy/1.1\r\nConnection: close\r\n\r\n"); err != nil {
		return 0, err
	}
	br := bufio.NewReader(tlsConn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodHead})
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	// Twitch edge responds with 403/404/200/400 on bare root; 407/502/503 indicates proxy failure.
	if resp.StatusCode == http.StatusProxyAuthRequired || resp.StatusCode >= 500 {
		return 0, fmt.Errorf("usher unexpected status %d", resp.StatusCode)
	}
	return time.Since(t0), nil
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
