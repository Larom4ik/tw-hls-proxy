package config

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultListenAddr       = "127.0.0.1:1085"
	DefaultMode             = "auto"
	DefaultProfile          = ProfileTurbo
	DefaultNonWhitelistMode = "reject"
	DefaultDialSeconds      = 10
	DefaultIdleSeconds      = 180
	DefaultDiagSeconds      = 5

	ProfileTurbo = "1080p" // usher.ttvnw.net only (~7 KB/stream, zero UI slowdown)
	ProfileFull  = "full"  // usher.ttvnw.net + gql.twitch.tv (~11 KB/stream, unlocks 2K/4K)

	PoolConfigsDirName  = "pool_configs"
	ConfigFileName      = "config.toml"
	DomainsFileName     = "domains.txt"
	UserDomainsFileName = "domains-user.txt"
	StateFileName       = "state.json"
	PoolCacheFileName   = "pool_cache.json"
	DaemonInfoFileName  = "daemon.json"
	LogFileName         = "tw-hls-proxy.log"
)

func ConfigDir(baseDir string) string {
	return filepath.Join(baseDir, PoolConfigsDirName)
}

// MigrateLegacyFiles moves older root-level config/cache files into pool_configs/.
func MigrateLegacyFiles(baseDir string) error {
	cfgDir := ConfigDir(baseDir)
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		return err
	}
	legacy := []string{
		ConfigFileName,
		DomainsFileName,
		UserDomainsFileName,
		StateFileName,
		PoolCacheFileName,
	}
	for _, name := range legacy {
		oldPath := filepath.Join(baseDir, name)
		newPath := filepath.Join(cfgDir, name)
		if _, err := os.Stat(oldPath); err != nil {
			continue
		}
		if _, err := os.Stat(newPath); err == nil {
			continue
		}
		if data, err := os.ReadFile(oldPath); err == nil {
			if writeErr := os.WriteFile(newPath, data, 0o600); writeErr == nil {
				_ = os.Remove(oldPath)
			}
		}
	}
	return nil
}

const DefaultDomainsContent = `# Универсальный список доменов Control Plane Twitch (выдача токенов и HLS-манифестов).
# Видеопоток (CDN video-edge-*.abs.hls.ttvnw.net) и остальной интернет
# намеренно НЕ включены и всегда работают напрямую (DIRECT).
#
# Формат: по одному домену на строку.
#   usher.ttvnw.net     — точное совпадение домена
#   *.usher.ttvnw.net   — любые поддомены указанного домена
# Комментарии начинаются с '#'.
#
# Свои дополнительные домены добавляйте в файл domains-user.txt рядом с программой.

usher.ttvnw.net
*.usher.ttvnw.net
usher.twitch.tv
gql.twitch.tv
`

const DefaultUserDomainsContent = `# Пользовательский список доменов Control Plane.
# Этот файл дополняет domains.txt и не перезаписывается программой.
# Добавляйте по одному домену или маске на строку, например:
#   video-weaver.*.hls.ttvnw.net
`

type Config struct {
	ListenAddr       string
	Mode             string // "auto" | "custom"
	Profile          string // "1080p" | "full"
	Upstream         string
	NonWhitelistMode string
	PACFailOpen      bool
	DialSeconds      int
	IdleSeconds      int
	DiagSeconds      int
}

func DefaultConfig() Config {
	return Config{
		ListenAddr:       DefaultListenAddr,
		Mode:             DefaultMode,
		Profile:          DefaultProfile,
		Upstream:         "",
		NonWhitelistMode: DefaultNonWhitelistMode,
		PACFailOpen:      true,
		DialSeconds:      DefaultDialSeconds,
		IdleSeconds:      DefaultIdleSeconds,
		DiagSeconds:      DefaultDiagSeconds,
	}
}

func NormalizeProfile(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case ProfileFull, "2k", "4k", "2k4k", "2k-4k":
		return ProfileFull
	default:
		return ProfileTurbo
	}
}

func ProfileLabel(p string) string {
	if NormalizeProfile(p) == ProfileFull {
		return "2K / 4K Full"
	}
	return "1080p Turbo"
}

func ProfileDomains(p string) []string {
	if NormalizeProfile(p) == ProfileFull {
		return []string{
			"usher.ttvnw.net",
			"*.usher.ttvnw.net",
			"usher.twitch.tv",
			"gql.twitch.tv",
		}
	}
	return []string{
		"usher.ttvnw.net",
		"*.usher.ttvnw.net",
		"usher.twitch.tv",
	}
}

func (c Config) DialTimeout() time.Duration {
	if c.DialSeconds <= 0 {
		return time.Duration(DefaultDialSeconds) * time.Second
	}
	return time.Duration(c.DialSeconds) * time.Second
}

func (c Config) IdleTimeout() time.Duration {
	if c.IdleSeconds <= 0 {
		return 0
	}
	return time.Duration(c.IdleSeconds) * time.Second
}

func (c Config) DiagTimeout() time.Duration {
	if c.DiagSeconds <= 0 {
		return time.Duration(DefaultDiagSeconds) * time.Second
	}
	return time.Duration(c.DiagSeconds) * time.Second
}

// Validate enforces loopback-only binding, valid routing profile/mode, and safe upstream URLs.
func (c *Config) Validate() error {
	c.ListenAddr = strings.TrimSpace(c.ListenAddr)
	if c.ListenAddr == "" {
		c.ListenAddr = DefaultListenAddr
	}
	host, portStr, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		return fmt.Errorf("некорректный listen_addr %q: %w", c.ListenAddr, err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen_addr %q должен быть адресом localhost (например, 127.0.0.1:1085)", c.ListenAddr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("некорректный порт в listen_addr %q", c.ListenAddr)
	}
	c.ListenAddr = net.JoinHostPort(ip.String(), strconv.Itoa(port))

	c.Mode = strings.ToLower(strings.TrimSpace(c.Mode))
	if c.Mode == "" {
		c.Mode = DefaultMode
	}
	switch c.Mode {
	case "auto", "custom":
	default:
		return fmt.Errorf("неизвестный режим %q (допустимо: auto, custom)", c.Mode)
	}

	c.Profile = strings.ToLower(strings.TrimSpace(c.Profile))
	if c.Profile == "" {
		c.Profile = DefaultProfile
	}
	switch c.Profile {
	case ProfileTurbo, ProfileFull:
	default:
		return fmt.Errorf("неизвестный профиль %q (допустимо: 1080p, full)", c.Profile)
	}

	c.NonWhitelistMode = strings.ToLower(strings.TrimSpace(c.NonWhitelistMode))
	if c.NonWhitelistMode == "" {
		c.NonWhitelistMode = DefaultNonWhitelistMode
	}
	if c.NonWhitelistMode != "reject" && c.NonWhitelistMode != "direct" {
		return fmt.Errorf("неизвестный non_whitelist_mode %q (допустимо: reject, direct)", c.NonWhitelistMode)
	}

	c.Upstream = strings.TrimSpace(c.Upstream)
	if c.Upstream != "" {
		if err := ValidateUpstreamURL(c.Upstream); err != nil {
			return err
		}
	}

	if c.DialSeconds < 1 {
		c.DialSeconds = DefaultDialSeconds
	}
	if c.IdleSeconds < 0 {
		c.IdleSeconds = DefaultIdleSeconds
	}
	if c.DiagSeconds < 1 {
		c.DiagSeconds = DefaultDiagSeconds
	}
	return nil
}

// ValidateUpstreamURL ensures the upstream proxy URL uses a supported scheme with an explicit host and port.
func ValidateUpstreamURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("некорректный URL узла: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("неподдерживаемая схема %q (допустимо: socks5, http, https)", u.Scheme)
	}
	if u.Hostname() == "" {
		return errors.New("в URL узла не указан хост")
	}
	if u.Port() == "" {
		return errors.New("в URL узла не указан порт (например, socks5://host:1080)")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("некорректный порт %q", u.Port())
	}
	return nil
}

func BuildUpstreamURL(scheme, hostPort, user, pass string) (string, error) {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	hostPort = strings.TrimSpace(hostPort)
	for _, pfx := range []string{"socks5h://", "socks5://", "https://", "http://"} {
		if strings.HasPrefix(strings.ToLower(hostPort), pfx) {
			hostPort = hostPort[len(pfx):]
			break
		}
	}
	hostPort = strings.TrimRight(hostPort, "/")
	u := &url.URL{
		Scheme: scheme,
		Host:   hostPort,
	}
	if strings.TrimSpace(user) != "" {
		if pass != "" {
			u.User = url.UserPassword(strings.TrimSpace(user), pass)
		} else {
			u.User = url.User(strings.TrimSpace(user))
		}
	}
	built := u.String()
	if err := ValidateUpstreamURL(built); err != nil {
		return "", err
	}
	return built, nil
}

// MaskUpstreamURL redacts credentials and secret tokens before displaying a URL.
func MaskUpstreamURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.User != nil {
		user := u.User.Username()
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(user, "***")
		}
	}
	q := u.Query()
	if q.Get("token") != "" {
		q.Set("token", "***")
		u.RawQuery = q.Encode()
	}
	return strings.ReplaceAll(u.String(), "%2A%2A%2A", "***")
}

// ResolveBaseDir returns the directory next to the executable (or CWD when running via `go run`).
func ResolveBaseDir() string {
	exe, err := os.Executable()
	if err == nil {
		dir := filepath.Dir(exe)
		low := strings.ToLower(dir)
		if !strings.Contains(low, "go-build") {
			return dir
		}
	}
	cwd, err := os.Getwd()
	if err == nil {
		return cwd
	}
	return "."
}

// EnsureFiles guarantees config.toml, domains.txt, and domains-user.txt exist in targetDir
// (normally pool_configs/). If configs/ templates exist next to the executable, they seed new files.
func EnsureFiles(targetDir string) error {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("не удалось создать каталог %s: %w", targetDir, err)
	}

	parentDir := filepath.Dir(targetDir)
	findSeed := func(name string) []byte {
		for _, candidate := range []string{
			filepath.Join(targetDir, "configs", name),
			filepath.Join(parentDir, "configs", name),
		} {
			if data, err := os.ReadFile(candidate); err == nil {
				return data
			}
		}
		return nil
	}

	cfgPath := filepath.Join(targetDir, ConfigFileName)
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		if data := findSeed(ConfigFileName); data != nil {
			if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
				return err
			}
		} else {
			if err := SaveConfig(cfgPath, DefaultConfig()); err != nil {
				return err
			}
		}
	}

	domainsPath := filepath.Join(targetDir, DomainsFileName)
	if _, err := os.Stat(domainsPath); os.IsNotExist(err) {
		if data := findSeed(DomainsFileName); data != nil {
			if err := os.WriteFile(domainsPath, data, 0o644); err != nil {
				return err
			}
		} else {
			if err := os.WriteFile(domainsPath, []byte(DefaultDomainsContent), 0o644); err != nil {
				return err
			}
		}
	}

	userDomainsPath := filepath.Join(targetDir, UserDomainsFileName)
	if _, err := os.Stat(userDomainsPath); os.IsNotExist(err) {
		if err := os.WriteFile(userDomainsPath, []byte(DefaultUserDomainsContent), 0o644); err != nil {
			return err
		}
	}

	return nil
}

func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("не удалось прочитать %s: %w", path, err)
	}
	return ParseConfigTOML(string(data))
}

func ParseConfigTOML(content string) (Config, error) {
	cfg := DefaultConfig()
	section := ""
	content = strings.TrimPrefix(content, "\ufeff")

	scanner := bufio.NewScanner(strings.NewReader(content))
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(stripTOMLComment(scanner.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return Config{}, fmt.Errorf("строка %d: ожидалось выражение ключ = значение", lineNum)
		}
		key := strings.ToLower(strings.TrimSpace(line[:eq]))
		valRaw := strings.TrimSpace(line[eq+1:])

		fullKey := key
		if section != "" {
			fullKey = section + "." + key
		}

		switch fullKey {
		case "proxy.listen_addr", "listen_addr":
			v, err := parseTOMLString(valRaw)
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (listen_addr): %w", lineNum, err)
			}
			cfg.ListenAddr = v
		case "proxy.mode", "mode":
			v, err := parseTOMLString(valRaw)
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (mode): %w", lineNum, err)
			}
			cfg.Mode = v
		case "proxy.profile", "profile":
			v, err := parseTOMLString(valRaw)
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (profile): %w", lineNum, err)
			}
			cfg.Profile = v
		case "proxy.upstream", "upstream":
			v, err := parseTOMLString(valRaw)
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (upstream): %w", lineNum, err)
			}
			cfg.Upstream = v
		case "proxy.strategy", "strategy":
			// Ignored for backward compatibility with older config.toml files.
		case "proxy.non_whitelist_mode", "non_whitelist_mode":
			v, err := parseTOMLString(valRaw)
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (non_whitelist_mode): %w", lineNum, err)
			}
			cfg.NonWhitelistMode = v
		case "proxy.pac_fail_open", "pac_fail_open":
			v, err := strconv.ParseBool(strings.ToLower(valRaw))
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (pac_fail_open): %w", lineNum, err)
			}
			cfg.PACFailOpen = v
		case "timeouts.dial_seconds", "dial_seconds":
			v, err := strconv.Atoi(valRaw)
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (dial_seconds): %w", lineNum, err)
			}
			cfg.DialSeconds = v
		case "timeouts.idle_seconds", "idle_seconds":
			v, err := strconv.Atoi(valRaw)
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (idle_seconds): %w", lineNum, err)
			}
			cfg.IdleSeconds = v
		case "timeouts.diag_seconds", "diag_seconds":
			v, err := strconv.Atoi(valRaw)
			if err != nil {
				return Config{}, fmt.Errorf("строка %d (diag_seconds): %w", lineNum, err)
			}
			cfg.DiagSeconds = v
		}
	}
	if err := scanner.Err(); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func stripTOMLComment(line string) string {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i]
		}
	}
	return line
}

func parseTOMLString(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return strconv.Unquote(raw)
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1], nil
	}
	return "", fmt.Errorf("строковое значение должно быть в кавычках: %s", raw)
}

func SaveConfig(path string, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	content := fmt.Sprintf(`# Конфигурация tw-hls-proxy
# Изменения применяются после перезапуска прокси.

[proxy]
# Локальный адрес и порт (строго localhost)
listen_addr = %s

# Режим подключения Control Plane:
#   "auto"   — AutoPool (бесплатный автоматический подбор узлов Tier-1)
#   "custom" — свой внешний прокси (socks5://, http://, https://)
mode = %s

# Профиль маршрутизации Control Plane:
#   "1080p"  — 1080p Turbo (только usher.ttvnw.net, ~7 КБ/стрим, сайт Twitch 100%% DIRECT)
#   "full"   — 2K / 4K Full (usher.ttvnw.net + gql.twitch.tv, снимает гео-ограничение 1440p/4K)
profile = %s

# Адрес узла для режима "custom" (для "auto" оставьте пустым)
upstream = %s

# Действие для доменов вне белого списка:
#   "reject" — строгий белый список: отклонять запросы (HTTP 403)
#   "direct" — пропускать напрямую
non_whitelist_mode = %s

# Добавлять "; DIRECT" в PAC-скрипт для отказоустойчивости при остановке прокси
pac_fail_open = %t

[timeouts]
# Таймаут подключения (секунды)
dial_seconds = %d

# Таймаут неактивного соединения (секунды, 0 = без ограничения)
idle_seconds = %d

# Таймаут диагностических проверок (секунды)
diag_seconds = %d
`,
		strconv.Quote(cfg.ListenAddr),
		strconv.Quote(cfg.Mode),
		strconv.Quote(cfg.Profile),
		strconv.Quote(cfg.Upstream),
		strconv.Quote(cfg.NonWhitelistMode),
		cfg.PACFailOpen,
		cfg.DialSeconds,
		cfg.IdleSeconds,
		cfg.DiagSeconds,
	)
	return os.WriteFile(path, []byte(content), 0o600)
}

type DomainMatcher struct {
	patterns []string
}

func NewDomainMatcher(rawPatterns []string) *DomainMatcher {
	seen := make(map[string]struct{}, len(rawPatterns))
	out := make([]string, 0, len(rawPatterns))
	for _, raw := range rawPatterns {
		p := cleanDomainPattern(raw)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return &DomainMatcher{patterns: out}
}

// LoadDomains loads domains.txt and optional domains-user.txt from baseDir.
func LoadDomains(baseDir string) (*DomainMatcher, error) {
	var raw []string
	basePath := filepath.Join(baseDir, DomainsFileName)
	baseLines, err := readDomainFile(basePath)
	if err != nil {
		return nil, fmt.Errorf("не удалось прочитать %s: %w", basePath, err)
	}
	raw = append(raw, baseLines...)

	userPath := filepath.Join(baseDir, UserDomainsFileName)
	if userLines, err := readDomainFile(userPath); err == nil {
		raw = append(raw, userLines...)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("не удалось прочитать %s: %w", userPath, err)
	}

	return NewDomainMatcher(raw), nil
}

// LoadDomainsForProfile builds the active Control Plane whitelist for the selected
// routing profile ("1080p" or "full") plus any custom entries from domains-user.txt.
func LoadDomainsForProfile(baseDir, profile string) (*DomainMatcher, error) {
	raw := ProfileDomains(profile)

	userPath := filepath.Join(baseDir, UserDomainsFileName)
	if userLines, err := readDomainFile(userPath); err == nil {
		raw = append(raw, userLines...)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("не удалось прочитать %s: %w", userPath, err)
	}

	return NewDomainMatcher(raw), nil
}

func readDomainFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []string
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			line = strings.TrimPrefix(line, "\ufeff")
			first = false
		}
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out, sc.Err()
}

func cleanDomainPattern(raw string) string {
	if idx := strings.IndexByte(raw, '#'); idx >= 0 {
		raw = raw[:idx]
	}
	p := strings.ToLower(strings.TrimSpace(raw))
	p = strings.TrimPrefix(p, "https://")
	p = strings.TrimPrefix(p, "http://")
	if slash := strings.IndexByte(p, '/'); slash >= 0 {
		p = p[:slash]
	}
	p = strings.TrimSuffix(p, ".")
	if p == "" || p == "*" || strings.ContainsAny(p, " \t\r\n'\"\\;") {
		return ""
	}
	return p
}

func (m *DomainMatcher) Patterns() []string {
	if m == nil {
		return nil
	}
	res := make([]string, len(m.patterns))
	copy(res, m.patterns)
	return res
}

func NormalizeHost(hostport string) string {
	h := strings.TrimSpace(hostport)
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	return h
}

func (m *DomainMatcher) Match(hostOrHostPort string) bool {
	if m == nil || len(m.patterns) == 0 {
		return false
	}
	host := NormalizeHost(hostOrHostPort)
	if host == "" {
		return false
	}
	for _, pat := range m.patterns {
		if matchPattern(pat, host) {
			return true
		}
	}
	return false
}

func matchPattern(pattern, host string) bool {
	if !strings.ContainsRune(pattern, '*') {
		return host == pattern
	}
	if strings.HasPrefix(pattern, "*.") && strings.Count(pattern, "*") == 1 {
		suffix := pattern[1:]
		return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
	}
	return wildcardMatch(pattern, host)
}

func wildcardMatch(pattern, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pattern) && pattern[pi] == s[si] {
			pi++
			si++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}
