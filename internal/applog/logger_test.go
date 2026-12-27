package applog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizeHidesExternalIPsAndProxyURLs(t *testing.T) {
	got := Sanitize("dial socks5://user:pass@185.22.33.44:1080 failed via 91.108.4.5:443 on 127.0.0.1:1085")
	if strings.Contains(got, "185.22.33.44") || strings.Contains(got, "user:pass") || strings.Contains(got, "91.108.4.5") {
		t.Fatalf("Sanitize leaked sensitive endpoint: %q", got)
	}
	if !strings.Contains(got, "127.0.0.1:1085") {
		t.Fatalf("Sanitize should preserve loopback address: %q", got)
	}
}

func TestLoggerWritesAndRings(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "tw-hls-proxy.log")
	l := New(logPath)
	l.Infof("Прокси запущен (1080p Turbo)")
	l.Warnf("Сбой http://1.2.3.4:8080")

	recent := l.Recent(5)
	if len(recent) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(recent))
	}
	if strings.Contains(recent[1], "1.2.3.4") {
		t.Fatalf("raw IP leaked in ring log: %q", recent[1])
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if !strings.Contains(string(data), "Прокси запущен") || strings.Contains(string(data), "1.2.3.4") {
		t.Fatalf("unexpected log file content: %q", string(data))
	}
}
