package proxy

import (
	"context"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	preWarmTargetAddr = "usher.ttvnw.net:443"
	preWarmMaxAge     = 25 * time.Second
)

// PreWarmDialer wraps any TunnelDialer and keeps at most one pre-established TCP tunnel
// to usher.ttvnw.net:443 ready in advance. When the browser initiates CONNECT to usher,
// the already-connected tunnel is handed off immediately (saving 100-400 ms of proxy
// handshake latency), and a single replacement tunnel is warmed asynchronously.
type PreWarmDialer struct {
	base    TunnelDialer
	timeout time.Duration

	mu       sync.Mutex
	warmConn net.Conn
	warmedAt time.Time
	warming  bool
	stopped  bool
}

func NewPreWarmDialer(base TunnelDialer, timeout time.Duration) *PreWarmDialer {
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	return &PreWarmDialer{
		base:    base,
		timeout: timeout,
	}
}

func (p *PreWarmDialer) Base() TunnelDialer {
	return p.base
}

func (p *PreWarmDialer) Describe() string {
	return p.base.Describe()
}

func (p *PreWarmDialer) WarmAsync() {
	p.mu.Lock()
	if p.stopped || p.warming {
		p.mu.Unlock()
		return
	}
	if p.warmConn != nil {
		if time.Since(p.warmedAt) < preWarmMaxAge {
			p.mu.Unlock()
			return
		}
		_ = p.warmConn.Close()
		p.warmConn = nil
	}
	p.warming = true
	p.mu.Unlock()

	go p.fillSlot()
}

func (p *PreWarmDialer) fillSlot() {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	conn, err := p.base.DialContext(ctx, "tcp", preWarmTargetAddr)
	cancel()

	p.mu.Lock()
	defer p.mu.Unlock()
	p.warming = false
	if err != nil {
		return
	}
	if p.stopped {
		_ = conn.Close()
		return
	}
	if p.warmConn != nil {
		_ = p.warmConn.Close()
	}
	p.warmConn = conn
	p.warmedAt = time.Now()
}

// Invalidate closes the cached pre-warmed socket when the upstream node changes.
func (p *PreWarmDialer) Invalidate() {
	p.mu.Lock()
	c := p.warmConn
	p.warmConn = nil
	p.warmedAt = time.Time{}
	p.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (p *PreWarmDialer) Stop() {
	p.mu.Lock()
	p.stopped = true
	c := p.warmConn
	p.warmConn = nil
	p.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	if stopper, ok := p.base.(interface{ Stop() }); ok {
		stopper.Stop()
	}
}

// DialContext returns the pre-warmed socket for usher.ttvnw.net:443 when fresh,
// otherwise dials directly through the underlying TunnelDialer.
func (p *PreWarmDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if strings.EqualFold(addr, preWarmTargetAddr) {
		p.mu.Lock()
		c := p.warmConn
		age := time.Since(p.warmedAt)
		p.warmConn = nil
		p.warmedAt = time.Time{}
		stopped := p.stopped
		p.mu.Unlock()

		if c != nil {
			if age < preWarmMaxAge && !stopped {
				go p.WarmAsync()
				return c, nil
			}
			_ = c.Close()
		}
		conn, err := p.base.DialContext(ctx, network, addr)
		if err == nil && !stopped {
			go p.WarmAsync()
		}
		return conn, err
	}
	return p.base.DialContext(ctx, network, addr)
}
