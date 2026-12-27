package proxy

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseProxyFeedLine(t *testing.T) {
	cases := []struct {
		defScheme string
		line      string
		wantURL   string
		wantOK    bool
	}{
		{"auto", "socks5://141.148.8.171:1081", "socks5://141.148.8.171:1081", true},
		{"auto", "http://103.155.169.62:8299", "http://103.155.169.62:8299", true},
		{"auto", "https://1.2.3.4:443/path", "https://1.2.3.4:443", true},
		{"socks5", "45.128.184.25:1080", "socks5://45.128.184.25:1080", true},
		{"http", "  194.49.106.50:8080  ", "http://194.49.106.50:8080", true},
		{"auto", "socks4://1.2.3.4:1080", "", false},
		{"auto", "not-an-ip:1080", "", false},
		{"http", "# comment line", "", false},
		{"http", "   ", "", false},
		{"http", "1.2.3.4", "", false},
	}

	for _, tc := range cases {
		got, ok := parseProxyFeedLine(tc.defScheme, tc.line)
		if ok != tc.wantOK || got != tc.wantURL {
			t.Errorf("parseProxyFeedLine(%q, %q) = (%q, %v), want (%q, %v)",
				tc.defScheme, tc.line, got, ok, tc.wantURL, tc.wantOK)
		}
	}
}

func TestAutoPoolCacheRoundTripAndFiltering(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "pool_cache.json")

	p := NewAutoPoolDialer(2 * time.Second)
	defer p.Stop()
	p.SetCachePath(cachePath)
	p.nodes = []PoolNode{
		{URL: "socks5://1.1.1.1:1080", Country: "DE", Label: "[DE/SOCKS5] 1.1.1.1:1080", RTT: 120 * time.Millisecond, CheckedAt: time.Now()},
		{URL: "http://2.2.2.2:8080", Country: "RU", Label: "[RU/HTTP] 2.2.2.2:8080", RTT: 30 * time.Millisecond, CheckedAt: time.Now()},
		{URL: "http://3.3.3.3:8080", Country: "NL", Label: "[NL/HTTP] 3.3.3.3:8080", RTT: 90 * time.Millisecond, CheckedAt: time.Now().Add(-poolCacheTTL - time.Minute)},
	}
	p.saveCache()

	p2 := NewAutoPoolDialer(2 * time.Second)
	defer p2.Stop()
	p2.SetCachePath(cachePath)
	loaded := p2.loadCache()
	if len(loaded) != 1 || loaded[0].Country != "DE" {
		t.Fatalf("expected only fresh non-restricted DE node, got: %+v", loaded)
	}

	// Expired file timestamp should return nil
	expired := `{"updated_at":"2020-01-01T00:00:00Z","nodes":[{"url":"http://1.1.1.1:8080","country":"DE"}]}`
	if err := os.WriteFile(cachePath, []byte(expired), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := p2.loadCache(); len(got) != 0 {
		t.Fatalf("expected empty cache for expired file, got: %+v", got)
	}
}

func TestAutoPoolCircuitBreakerAndRotation(t *testing.T) {
	p := NewAutoPoolDialer(2 * time.Second)
	defer p.Stop()
	p.nodes = []PoolNode{
		{URL: "http://1.1.1.1:8080", Country: "DE", Label: "[DE] 1", RTT: 100 * time.Millisecond},
		{URL: "http://2.2.2.2:8080", Country: "NL", Label: "[NL] 2", RTT: 120 * time.Millisecond},
		{URL: "http://3.3.3.3:8080", Country: "FI", Label: "[FI] 3", RTT: 150 * time.Millisecond},
	}

	// Strike 1: demotes node 1 to tail instead of dropping immediately.
	p.recordFailure("http://1.1.1.1:8080")
	nodes := p.Nodes()
	if len(nodes) != 3 || nodes[0].URL != "http://2.2.2.2:8080" || nodes[2].URL != "http://1.1.1.1:8080" {
		t.Fatalf("strike 1 should demote to tail, got: %+v", nodes)
	}

	// Success on node 1 resets fail count.
	p.recordSuccess("http://1.1.1.1:8080", 80*time.Millisecond)
	p.recordFailure("http://1.1.1.1:8080") // strike 1 again -> stays in pool
	if len(p.Nodes()) != 3 {
		t.Fatalf("success should have reset FailCount; pool len = %d, want 3", len(p.Nodes()))
	}

	// Strike 2 consecutive -> evicts node 1.
	p.recordFailure("http://1.1.1.1:8080")
	if len(p.Nodes()) != 2 {
		t.Fatalf("2nd consecutive failure should evict node; pool len = %d, want 2", len(p.Nodes()))
	}

	// RotateNext swaps active primary cleanly.
	cur := p.Status().ActiveNode
	next, ok := p.RotateNext()
	if !ok || next.Label == cur {
		t.Fatalf("RotateNext failed: prev=%q next=%q ok=%v", cur, next.Label, ok)
	}

	// SelectNode pins chosen node.
	pinned, ok := p.SelectNode(1)
	if !ok || pinned.Label != cur {
		t.Fatalf("SelectNode(1) = (%q, %v), want %q", pinned.Label, ok, cur)
	}
}

type mockCloseWriteConn struct {
	net.Conn
	closeWriteCalled bool
}

func (m *mockCloseWriteConn) CloseWrite() error {
	m.closeWriteCalled = true
	return nil
}

func TestBufferedConnDelegatesCloseWrite(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	mw := &mockCloseWriteConn{Conn: c1}
	bc := &bufferedConn{Conn: mw, reader: bufio.NewReader(strings.NewReader("abc"))}

	closeWrite(bc)
	if !mw.closeWriteCalled {
		t.Fatal("expected closeWrite to delegate to underlying CloseWrite() on bufferedConn")
	}
}

func TestPrivacySafeDescriptionsAndLabels(t *testing.T) {
	ud, err := NewUpstreamDialer("socks5://user:secret@203.0.113.42:1080", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	desc := ud.Describe()
	if strings.Contains(desc, "203.0.113.42") || strings.Contains(desc, "1080") || strings.Contains(desc, "secret") {
		t.Fatalf("UpstreamDialer.Describe() leaked private details: %q", desc)
	}

	dir := t.TempDir()
	cachePath := filepath.Join(dir, "pool_cache.json")
	raw := `{"updated_at":"` + time.Now().Format(time.RFC3339) + `","nodes":[{"url":"http://198.51.100.7:8080","country":"NL","label":"[NL/HTTP] 198.51.100.7:8080","rtt_ns":150000000}]}`
	if err := os.WriteFile(cachePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	p := NewAutoPoolDialer(2 * time.Second)
	defer p.Stop()
	p.SetCachePath(cachePath)
	loaded := p.loadCache()
	if len(loaded) != 1 {
		t.Fatalf("expected 1 cached node, got %d", len(loaded))
	}
	if strings.Contains(loaded[0].Label, "198.51.100.7") || strings.Contains(loaded[0].Label, "8080") {
		t.Fatalf("cached legacy label was not sanitized: %q", loaded[0].Label)
	}
	if loaded[0].Label != "NL · HTTP" {
		t.Fatalf("unexpected sanitized label: %q", loaded[0].Label)
	}
}

func TestDynamicScoreAndHysteresisPromotion(t *testing.T) {
	euFast := PoolNode{Country: "NL", RTT: 140 * time.Millisecond, SuccessCount: 10}
	usSame := PoolNode{Country: "US", RTT: 140 * time.Millisecond, SuccessCount: 10}
	tier3Same := PoolNode{Country: "IN", RTT: 140 * time.Millisecond, SuccessCount: 10}
	flakyEU := PoolNode{Country: "NL", RTT: 140 * time.Millisecond, SuccessCount: 2, TotalFails: 4, FailCount: 1}

	if DynamicScore(euFast) >= DynamicScore(usSame) {
		t.Fatalf("expected Tier 1 EU to beat Tier 2 US at equal RTT")
	}
	if DynamicScore(usSame) >= DynamicScore(tier3Same) {
		t.Fatalf("expected Tier 2 US to beat Tier 3 IN at equal RTT")
	}
	if DynamicScore(euFast) >= DynamicScore(flakyEU) {
		t.Fatalf("expected reliable node to beat flaky node")
	}

	p := NewAutoPoolDialer(2 * time.Second)
	defer p.Stop()
	p.nodes = []PoolNode{
		{URL: "http://slow.example:8080", Country: "US", Label: "US · HTTP", RTT: 550 * time.Millisecond, SuccessCount: 5},
		{URL: "http://similar.example:8080", Country: "US", Label: "US · HTTP", RTT: 500 * time.Millisecond, SuccessCount: 5},
		{URL: "http://fast.example:8080", Country: "DE", Label: "DE · HTTP", RTT: 160 * time.Millisecond, SuccessCount: 5},
	}

	// Slightly faster backup should NOT trigger flapping.
	p.maybePromoteFasterBackup("http://similar.example:8080")
	if p.nodes[0].URL != "http://slow.example:8080" {
		t.Fatalf("hysteresis should prevent switching for small RTT gain, got %s", p.nodes[0].URL)
	}

	// Clearly faster EU backup SHOULD be promoted automatically.
	p.maybePromoteFasterBackup("http://fast.example:8080")
	if p.nodes[0].URL != "http://fast.example:8080" {
		t.Fatalf("expected clearly faster EU node to be promoted, got %s", p.nodes[0].URL)
	}
}
