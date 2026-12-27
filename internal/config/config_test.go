package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseAndSaveConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFileName)

	orig := Config{
		ListenAddr:       "127.0.0.1:1085",
		Mode:             "custom",
		Profile:          ProfileTurbo,
		Upstream:         "socks5://user:secret@relay.example.com:1080",
		NonWhitelistMode: "reject",
		PACFailOpen:      false,
		DialSeconds:      12,
		IdleSeconds:      180,
		DiagSeconds:      7,
	}

	if err := SaveConfig(path, orig); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}

	loaded, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if loaded != orig {
		t.Fatalf("roundtrip mismatch:\ngot:  %+v\nwant: %+v", loaded, orig)
	}
}

func TestConfigValidation(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantErr bool
	}{
		{
			name: "valid defaults",
			toml: `
[proxy]
listen_addr = "127.0.0.1:1085"
upstream = "http://127.0.0.1:8080"
non_whitelist_mode = "reject"
pac_fail_open = true
`,
			wantErr: false,
		},
		{
			name: "reject non-loopback listen_addr",
			toml: `
[proxy]
listen_addr = "0.0.0.0:1085"
`,
			wantErr: true,
		},
		{
			name: "reject unsupported upstream scheme",
			toml: `
[proxy]
upstream = "ftp://example.com:21"
`,
			wantErr: true,
		},
		{
			name: "reject upstream without port",
			toml: `
[proxy]
upstream = "socks5://example.com"
`,
			wantErr: true,
		},
		{
			name: "reject invalid non_whitelist_mode",
			toml: `
[proxy]
non_whitelist_mode = "allow_all"
`,
			wantErr: true,
		},
		{
			name: "allow auto mode with empty upstream",
			toml: `
[proxy]
mode = "auto"
upstream = ""
`,
			wantErr: false,
		},
		{
			name: "allow trailing comment after quoted upstream",
			toml: `
[proxy]
upstream = "socks5://user:p%23ss@127.0.0.1:1080" # trailing comment
`,
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfigTOML(tc.toml)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseConfigTOML() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestStripTOMLCommentPreservesHashInsideQuotes(t *testing.T) {
	got := stripTOMLComment(`key = "abc#def" # trailing comment`)
	want := `key = "abc#def" `
	if got != want {
		t.Fatalf("stripTOMLComment() = %q, want %q", got, want)
	}
}

func TestMaskUpstreamURL(t *testing.T) {
	got := MaskUpstreamURL("socks5://alice:supersecret@relay.example.com:1080")
	want := "socks5://alice:***@relay.example.com:1080"
	if got != want {
		t.Fatalf("MaskUpstreamURL() = %q, want %q", got, want)
	}
}

func TestDomainMatcher(t *testing.T) {
	m := NewDomainMatcher([]string{
		"# comment",
		"usher.ttvnw.net",
		"*.usher.ttvnw.net",
		"video-weaver.*.hls.ttvnw.net # inline comment",
		"https://usher.twitch.tv/path",
	})

	shouldMatch := []string{
		"usher.ttvnw.net",
		"USHER.TTVNW.NET:443",
		"usher.ttvnw.net.",
		"edge.usher.ttvnw.net:443",
		"a.b.usher.ttvnw.net",
		"video-weaver.arn03.hls.ttvnw.net:443",
		"usher.twitch.tv",
	}
	for _, host := range shouldMatch {
		if !m.Match(host) {
			t.Errorf("expected %q to MATCH whitelist, but it did not", host)
		}
	}

	shouldNotMatch := []string{
		"evil-usher.ttvnw.net",
		"video-edge-c2c4a8.arn03.abs.hls.ttvnw.net:443",
		"static-cdn.jtvnw.net",
		"twitch.tv",
		"google.com",
		"ttvnw.net",
		"",
	}
	for _, host := range shouldNotMatch {
		if m.Match(host) {
			t.Errorf("expected %q NOT to match whitelist, but it matched", host)
		}
	}
}

func TestLoadDomainsCombinesBaseAndUserFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, DomainsFileName), []byte("usher.ttvnw.net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, UserDomainsFileName), []byte("# user custom\ngql.twitch.tv\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := LoadDomains(dir)
	if err != nil {
		t.Fatalf("LoadDomains failed: %v", err)
	}
	if !m.Match("usher.ttvnw.net") || !m.Match("gql.twitch.tv") {
		t.Fatalf("expected domains from both files to match; patterns=%v", m.Patterns())
	}
	if m.Match("video-edge.hls.ttvnw.net") {
		t.Fatalf("CDN domain should not match")
	}
}

func TestParseConfigTOMLWithUTF8BOM(t *testing.T) {
	raw := "\ufeff[proxy]\nlisten_addr = \"127.0.0.1:1085\"\nmode = \"auto\"\n"
	cfg, err := ParseConfigTOML(raw)
	if err != nil {
		t.Fatalf("ParseConfigTOML with BOM failed: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:1085" || cfg.Mode != "auto" {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
}

func TestBuildUpstreamURL(t *testing.T) {
	u, err := BuildUpstreamURL("socks5", "relay.example.com:1080", "alice", "p#ss@1")
	if err != nil {
		t.Fatalf("BuildUpstreamURL failed: %v", err)
	}
	want := "socks5://alice:p%23ss%401@relay.example.com:1080"
	if u != want {
		t.Fatalf("BuildUpstreamURL() = %q, want %q", u, want)
	}

	u2, err := BuildUpstreamURL("http", "http://127.0.0.1:8080/", "", "")
	if err != nil {
		t.Fatalf("BuildUpstreamURL strip prefix failed: %v", err)
	}
	if u2 != "http://127.0.0.1:8080" {
		t.Fatalf("got %q, want http://127.0.0.1:8080", u2)
	}
}

func TestMigrateLegacyFiles(t *testing.T) {
	base := t.TempDir()
	oldCfg := filepath.Join(base, ConfigFileName)
	oldCache := filepath.Join(base, PoolCacheFileName)
	if err := os.WriteFile(oldCfg, []byte("[proxy]\nmode = \"auto\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldCache, []byte(`{"nodes":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := MigrateLegacyFiles(base); err != nil {
		t.Fatalf("MigrateLegacyFiles failed: %v", err)
	}

	if _, err := os.Stat(oldCfg); !os.IsNotExist(err) {
		t.Fatalf("expected legacy config.toml to be moved out of root")
	}
	if _, err := os.Stat(filepath.Join(ConfigDir(base), ConfigFileName)); err != nil {
		t.Fatalf("expected config.toml inside pool_configs/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ConfigDir(base), PoolCacheFileName)); err != nil {
		t.Fatalf("expected pool_cache.json inside pool_configs/: %v", err)
	}
}

func TestProfileDomainsAndConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ConfigFileName)

	cfg := DefaultConfig()
	if cfg.Profile != ProfileTurbo {
		t.Fatalf("expected default profile %q, got %q", ProfileTurbo, cfg.Profile)
	}
	cfg.Profile = ProfileFull
	if err := SaveConfig(cfgPath, cfg); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if loaded.Profile != ProfileFull {
		t.Fatalf("expected loaded profile %q, got %q", ProfileFull, loaded.Profile)
	}

	mTurbo, err := LoadDomainsForProfile(dir, ProfileTurbo)
	if err != nil {
		t.Fatalf("LoadDomainsForProfile(1080p) failed: %v", err)
	}
	if !mTurbo.Match("usher.ttvnw.net") || mTurbo.Match("gql.twitch.tv") {
		t.Fatalf("1080p Turbo must match usher and NOT gql; patterns=%v", mTurbo.Patterns())
	}

	mFull, err := LoadDomainsForProfile(dir, ProfileFull)
	if err != nil {
		t.Fatalf("LoadDomainsForProfile(full) failed: %v", err)
	}
	if !mFull.Match("usher.ttvnw.net") || !mFull.Match("gql.twitch.tv") {
		t.Fatalf("2K/4K Full must match both usher and gql; patterns=%v", mFull.Patterns())
	}
}
