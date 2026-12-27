package proxy

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"tw-hls-proxy/internal/config"
)

type countingDialer struct {
	dials atomic.Int32
	addr  string
}

func (c *countingDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c.dials.Add(1)
	var d net.Dialer
	return d.DialContext(ctx, "tcp", c.addr)
}

func (c *countingDialer) Describe() string { return "test-dialer" }

func TestPreWarmDialerHandsOffAndInvalidates(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 32)
				_, _ = conn.Read(buf)
			}(c)
		}
	}()

	cd := &countingDialer{addr: ln.Addr().String()}
	pw := NewPreWarmDialer(cd, 2*time.Second)
	defer pw.Stop()

	pw.WarmAsync()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && cd.dials.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if cd.dials.Load() < 1 {
		t.Fatal("expected PreWarmDialer to pre-connect asynchronously")
	}

	// Consume the pre-warmed socket.
	conn, err := pw.DialContext(context.Background(), "tcp", "usher.ttvnw.net:443")
	if err != nil {
		t.Fatalf("DialContext failed: %v", err)
	}
	_ = conn.Close()

	// Invalidate must safely close any newly warmed socket without panicking.
	time.Sleep(40 * time.Millisecond)
	pw.Invalidate()

	// Non-usher target must dial directly without touching the warm slot.
	c2, err := pw.DialContext(context.Background(), "tcp", "gql.twitch.tv:443")
	if err != nil {
		t.Fatalf("DialContext for gql failed: %v", err)
	}
	_ = c2.Close()
}

func TestServerUpdateDomainsHotSwapsPAC(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:1085"
	m1 := config.NewDomainMatcher(config.ProfileDomains(config.ProfileTurbo))
	d := &countingDialer{addr: "127.0.0.1:1"}

	srv, err := NewServerWithDialer(cfg, m1, d)
	if err != nil {
		t.Fatalf("NewServerWithDialer failed: %v", err)
	}
	if stringsContains(srv.PACScript(), "gql.twitch.tv") {
		t.Fatal("1080p Turbo PAC must not include gql.twitch.tv")
	}

	m2 := config.NewDomainMatcher(config.ProfileDomains(config.ProfileFull))
	srv.UpdateDomains(m2)
	if !stringsContains(srv.PACScript(), "gql.twitch.tv") {
		t.Fatal("2K/4K Full PAC must include gql.twitch.tv after hot-swap")
	}
}

func stringsContains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexStr(s, sub) >= 0)
}

func indexStr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
