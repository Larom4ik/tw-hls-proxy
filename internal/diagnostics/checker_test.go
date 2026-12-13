package diagnostics

import (
	"strings"
	"testing"
)

func TestBuildQUICProbePacket(t *testing.T) {
	pkt := buildQUICProbePacket()
	if len(pkt) < 1200 {
		t.Fatalf("QUIC Initial probe length = %d, want >= 1200", len(pkt))
	}
	if pkt[0]&0xc0 != 0xc0 {
		t.Fatalf("expected QUIC Long Header + Fixed bit (0xc0), got 0x%02x", pkt[0])
	}
	if pkt[1] != 0x0a || pkt[2] != 0x0a || pkt[3] != 0x0a || pkt[4] != 0x0a {
		t.Fatalf("expected GREASE version 0x0a0a0a0a, got %x", pkt[1:5])
	}
}

func TestCollectMeasuredIssuesOnlyRealFailures(t *testing.T) {
	healthy := Report{
		ListenAddr: "127.0.0.1:1085",
		DNSResults: []DNSCompareResult{
			{Domain: "usher.ttvnw.net", SystemIPs: []string{"1.2.3.4"}, IPMismatch: true},
		},
		Transports: []TransportProbeResult{
			{Domain: "usher.ttvnw.net", SupportsQUIC: false, TCP443OK: true, UDP443OK: false},
			{Domain: "gql.twitch.tv", SupportsQUIC: true, TCP443OK: true, UDP443OK: true},
		},
		Manifest: ManifestProbeResult{DirectOK: true},
	}
	if issues := collectMeasuredIssues(healthy); len(issues) != 0 {
		t.Fatalf("expected 0 issues for healthy report, got: %v", issues)
	}

	broken := Report{
		ListenAddr: "127.0.0.1:1085",
		Transports: []TransportProbeResult{
			{Domain: "gql.twitch.tv", SupportsQUIC: true, TCP443OK: true, UDP443OK: false},
		},
		Manifest: ManifestProbeResult{DirectOK: true},
	}
	issues := strings.Join(collectMeasuredIssues(broken), "\n")
	if !strings.Contains(issues, "UDP/443 (QUIC)") {
		t.Fatalf("expected measured QUIC failure issue, got: %q", issues)
	}
}
