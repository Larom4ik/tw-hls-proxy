package pac

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGenerateScript(t *testing.T) {
	patterns := []string{
		"usher.ttvnw.net",
		"*.usher.ttvnw.net",
		"video-weaver.*.hls.ttvnw.net",
	}

	script := GenerateScript("127.0.0.1:1085", patterns, true)

	checks := []string{
		`function FindProxyForURL(url, host)`,
		`if (h === "usher.ttvnw.net") { return "PROXY 127.0.0.1:1085; DIRECT"; }`,
		`h.slice(-16) === ".usher.ttvnw.net"`,
		`shExpMatch(h, "video-weaver.*.hls.ttvnw.net")`,
		`return "DIRECT";`,
	}
	for _, want := range checks {
		if !strings.Contains(script, want) {
			t.Errorf("PAC script missing expected snippet %q\nfull script:\n%s", want, script)
		}
	}

	strict := GenerateScript("127.0.0.1:1085", []string{"usher.ttvnw.net"}, false)
	if strings.Contains(strict, "PROXY 127.0.0.1:1085; DIRECT") {
		t.Errorf("strict PAC should not contain fail-open DIRECT fallback:\n%s", strict)
	}
	if !strings.Contains(strict, `return "PROXY 127.0.0.1:1085";`) {
		t.Errorf("strict PAC missing exact PROXY directive:\n%s", strict)
	}
}

func TestPACServerHTTP(t *testing.T) {
	srv := NewServer("127.0.0.1:1085", []string{"usher.ttvnw.net"}, true)

	req := httptest.NewRequest(http.MethodGet, "/proxy.pac", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /proxy.pac status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/x-ns-proxy-autoconfig") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("expected no-store Cache-Control, got %q", cc)
	}
	if srv.Fetches() != 1 {
		t.Fatalf("Fetches() = %d, want 1", srv.Fetches())
	}

	postReq := httptest.NewRequest(http.MethodPost, "/proxy.pac", nil)
	postRec := httptest.NewRecorder()
	srv.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /proxy.pac status = %d, want 405", postRec.Code)
	}
}
