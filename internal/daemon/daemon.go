package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tw-hls-proxy/internal/applog"
	"tw-hls-proxy/internal/config"
	"tw-hls-proxy/internal/proxy"
	"tw-hls-proxy/internal/sysproxy"
)

// Controller owns the proxy engine, Windows PAC fail-safe, AutoPool/PreWarm dialers,
// privacy-safe logger, and authenticated localhost control API for the Tray Daemon.
type Controller struct {
	version    string
	baseDir    string
	configDir  string
	cfgPath    string
	infoPath   string
	sysMgr     *sysproxy.Manager
	logger     *applog.Logger
	token      string
	pacVersion atomic.Int64

	mu            sync.Mutex
	cfg           config.Config
	matcher       *config.DomainMatcher
	server        *proxy.Server
	pacApplied    bool
	pacURL        string
	lastError     string
	controlLn     net.Listener
	controlSrv    *http.Server
	shuttingDown  bool
	onStateChange func()
	onQuit        func()
}

// NewController initializes the daemon controller, ensures pool_configs/ exists,
// and recovers any stale PAC state left behind by an unclean power loss.
func NewController(version, baseDir string) (*Controller, error) {
	_ = config.MigrateLegacyFiles(baseDir)
	configDir := config.ConfigDir(baseDir)
	if err := config.EnsureFiles(configDir); err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(configDir, config.ConfigFileName)
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("ошибка чтения %s: %w", cfgPath, err)
	}
	matcher, err := config.LoadDomainsForProfile(configDir, cfg.Profile)
	if err != nil {
		return nil, err
	}

	logger := applog.New(filepath.Join(configDir, config.LogFileName))
	sysMgr := sysproxy.NewManager(filepath.Join(configDir, config.StateFileName))

	// Recover leftover PAC state from a previous power cut / hard crash.
	if st, stErr := sysMgr.LoadState(); stErr == nil && st != nil && st.Active {
		_ = sysMgr.Disable()
		logger.Warnf("Обнаружен незавершённый сеанс — системный PAC Windows восстановлен.")
	}

	tok, err := randomHexToken(24)
	if err != nil {
		return nil, err
	}

	c := &Controller{
		version:   version,
		baseDir:   baseDir,
		configDir: configDir,
		cfgPath:   cfgPath,
		infoPath:  filepath.Join(configDir, config.DaemonInfoFileName),
		sysMgr:    sysMgr,
		logger:    logger,
		token:     tok,
		cfg:       cfg,
		matcher:   matcher,
	}
	c.pacVersion.Store(1)
	return c, nil
}

func (c *Controller) SetHooks(onStateChange, onQuit func()) {
	c.mu.Lock()
	c.onStateChange = onStateChange
	c.onQuit = onQuit
	c.mu.Unlock()
}

func (c *Controller) Logger() *applog.Logger {
	return c.logger
}

func (c *Controller) ConfigDir() string {
	return c.configDir
}

func (c *Controller) ControlAddr() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.controlLn != nil {
		return c.controlLn.Addr().String()
	}
	return ""
}

// StartControlServer binds the ephemeral localhost-only control API and writes daemon.json.
func (c *Controller) StartControlServer() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("не удалось запустить локальный API управления: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", c.authMiddleware(c.handleStatus))
	mux.HandleFunc("/api/start", c.authMiddleware(c.handleStart))
	mux.HandleFunc("/api/pause", c.authMiddleware(c.handlePause))
	mux.HandleFunc("/api/profile", c.authMiddleware(c.handleSetProfile))
	mux.HandleFunc("/api/mode", c.authMiddleware(c.handleSetMode))
	mux.HandleFunc("/api/settings", c.authMiddleware(c.handleSetSettings))
	mux.HandleFunc("/api/node/rotate", c.authMiddleware(c.handleRotateNode))
	mux.HandleFunc("/api/node/select", c.authMiddleware(c.handleSelectNode))
	mux.HandleFunc("/api/node/refresh", c.authMiddleware(c.handleRefreshPool))
	mux.HandleFunc("/api/reset-proxy", c.authMiddleware(c.handleEmergencyReset))
	mux.HandleFunc("/api/shutdown", c.authMiddleware(c.handleShutdown))

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	c.mu.Lock()
	c.controlLn = ln
	c.controlSrv = srv
	c.mu.Unlock()

	if err := c.writeDaemonInfo(ln.Addr().String()); err != nil {
		_ = ln.Close()
		return err
	}

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			c.logger.Warnf("Ошибка API управления: %v", err)
		}
	}()

	c.logger.Infof("Фоновый демон tw-hls-proxy v%s запущен.", c.version)
	return nil
}

// StartProxy launches the local whitelist proxy server, warms the upstream tunnel, and applies Windows PAC.
func (c *Controller) StartProxy(ctx context.Context) error {
	c.mu.Lock()
	if c.server != nil && c.server.Running() {
		c.mu.Unlock()
		return nil
	}
	cfg := c.cfg
	c.mu.Unlock()

	matcher, err := config.LoadDomainsForProfile(c.configDir, cfg.Profile)
	if err != nil {
		c.setLastError(err.Error())
		return err
	}

	var dialer proxy.TunnelDialer
	switch cfg.Mode {
	case "auto":
		pool := proxy.NewAutoPoolDialer(cfg.DialTimeout())
		pool.SetCachePath(filepath.Join(c.configDir, config.PoolCacheFileName))
		c.logger.Infof("AutoPool: поиск оптимального узла Tier-1...")
		warmCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		err := pool.WarmStart(warmCtx, nil)
		cancel()
		if err != nil {
			c.setLastError(err.Error())
			c.logger.Errorf("AutoPool: %v", err)
			return err
		}
		pw := proxy.NewPreWarmDialer(pool, cfg.DialTimeout())
		pool.SetOnPrimaryChange(func() {
			pw.Invalidate()
			pw.WarmAsync()
			c.notifyState()
		})
		pool.StartWatchdog()
		pw.WarmAsync()
		dialer = pw
		st := pool.Status()
		c.logger.Infof("AutoPool готов: %s (%d мс, резерв: %d)", st.ActiveNode, st.ActiveRTT.Milliseconds(), st.Healthy)
	case "custom":
		if strings.TrimSpace(cfg.Upstream) == "" {
			err := errors.New("не указан адрес своего прокси — выберите режим AutoPool или укажите адрес")
			c.setLastError(err.Error())
			return err
		}
		up, err := proxy.NewUpstreamDialer(cfg.Upstream, cfg.DialTimeout())
		if err != nil {
			c.setLastError(err.Error())
			return err
		}
		pw := proxy.NewPreWarmDialer(up, cfg.DialTimeout())
		pw.WarmAsync()
		dialer = pw
		c.logger.Infof("Подключение через свой прокси (%s)", strings.ToUpper(up.Scheme()))
	default:
		err := fmt.Errorf("неизвестный режим %q", cfg.Mode)
		c.setLastError(err.Error())
		return err
	}

	srv, err := proxy.NewServerWithDialer(cfg, matcher, dialer)
	if err != nil {
		if stopper, ok := dialer.(interface{ Stop() }); ok {
			stopper.Stop()
		}
		c.setLastError(err.Error())
		return err
	}
	if err := srv.Start(); err != nil {
		if stopper, ok := dialer.(interface{ Stop() }); ok {
			stopper.Stop()
		}
		c.setLastError(err.Error())
		c.logger.Errorf("Ошибка запуска прокси-сервера: %v", err)
		return err
	}

	pacURL := c.nextPACURL(srv.Addr())
	if err := c.sysMgr.Enable(pacURL); err != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Stop(stopCtx)
		cancel()
		c.setLastError(err.Error())
		c.logger.Errorf("Ошибка применения системного PAC Windows: %v", err)
		return err
	}

	c.mu.Lock()
	c.matcher = matcher
	c.server = srv
	c.pacApplied = true
	c.pacURL = pacURL
	c.lastError = ""
	c.mu.Unlock()

	c.logger.Infof("Прокси ВКЛ [%s] на %s (профиль: %s)", cfg.Mode, srv.Addr(), config.ProfileLabel(cfg.Profile))
	c.notifyState()
	return nil
}

// PauseProxy stops the local proxy server (freeing the listen port) and restores Windows PAC
// while keeping the Tray Daemon alive.
func (c *Controller) PauseProxy() error {
	c.mu.Lock()
	srv := c.server
	c.server = nil
	wasPAC := c.pacApplied
	c.pacApplied = false
	c.pacURL = ""
	c.mu.Unlock()

	var restoreErr error
	if wasPAC {
		restoreErr = c.sysMgr.Disable()
	} else if st, err := c.sysMgr.LoadState(); err == nil && st != nil && st.Active {
		restoreErr = c.sysMgr.Disable()
	}

	if srv != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Stop(stopCtx)
		cancel()
	}

	if restoreErr != nil {
		c.setLastError(restoreErr.Error())
		c.logger.Warnf("Ошибка восстановления PAC при паузе: %v", restoreErr)
	} else {
		c.logger.Infof("Прокси поставлен на паузу. Настройки Windows восстановлены.")
	}
	c.notifyState()
	return restoreErr
}

// SetProfile switches between "1080p" (1080p Turbo) and "full" (2K / 4K Full) live without restart.
func (c *Controller) SetProfile(profile string) error {
	norm := config.NormalizeProfile(profile)
	c.mu.Lock()
	cfg := c.cfg
	cfg.Profile = norm
	srv := c.server
	running := srv != nil && srv.Running()
	c.mu.Unlock()

	if err := config.SaveConfig(c.cfgPath, cfg); err != nil {
		return err
	}
	matcher, err := config.LoadDomainsForProfile(c.configDir, norm)
	if err != nil {
		return err
	}

	c.mu.Lock()
	c.cfg = cfg
	c.matcher = matcher
	c.mu.Unlock()

	if running {
		srv.UpdateDomains(matcher)
		// Bump PAC URL query version so Chrome/Yandex/Edge immediately re-fetch /proxy.pac.
		pacURL := c.nextPACURL(srv.Addr())
		if err := c.sysMgr.Enable(pacURL); err != nil {
			c.logger.Warnf("Не удалось обновить PAC при смене профиля: %v", err)
		} else {
			c.mu.Lock()
			c.pacURL = pacURL
			c.mu.Unlock()
		}
	}

	c.logger.Infof("Активный профиль переключён на: %s", config.ProfileLabel(norm))
	c.notifyState()
	return nil
}

// SetMode changes connection mode ("auto" or "custom") and optional custom upstream URL.
func (c *Controller) SetMode(ctx context.Context, mode, upstream string) error {
	c.mu.Lock()
	cfg := c.cfg
	wasRunning := c.server != nil && c.server.Running()
	c.mu.Unlock()

	cfg.Mode = strings.ToLower(strings.TrimSpace(mode))
	if cfg.Mode == "custom" {
		cfg.Upstream = strings.TrimSpace(upstream)
		if cfg.Upstream == "" {
			return errors.New("укажите адрес прокси для режима Свой прокси")
		}
	} else if cfg.Mode == "auto" {
		if upstream != "" {
			cfg.Upstream = strings.TrimSpace(upstream)
		}
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := config.SaveConfig(c.cfgPath, cfg); err != nil {
		return err
	}

	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()

	c.logger.Infof("Режим подключения изменён на: %s", cfg.Mode)
	if wasRunning {
		_ = c.PauseProxy()
		return c.StartProxy(ctx)
	}
	c.notifyState()
	return nil
}

// UpdateSettings updates listen address, non-whitelist mode, or PAC fail-open flag.
func (c *Controller) UpdateSettings(ctx context.Context, req SetSettingsRequest) error {
	c.mu.Lock()
	cfg := c.cfg
	wasRunning := c.server != nil && c.server.Running()
	c.mu.Unlock()

	if strings.TrimSpace(req.ListenAddr) != "" {
		cfg.ListenAddr = strings.TrimSpace(req.ListenAddr)
	}
	if strings.TrimSpace(req.NonWhitelistMode) != "" {
		cfg.NonWhitelistMode = strings.TrimSpace(req.NonWhitelistMode)
	}
	if req.PACFailOpen != nil {
		cfg.PACFailOpen = *req.PACFailOpen
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := config.SaveConfig(c.cfgPath, cfg); err != nil {
		return err
	}

	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()

	c.logger.Infof("Настройки обновлены (порт=%s, белый список=%s)", cfg.ListenAddr, cfg.NonWhitelistMode)
	if wasRunning {
		_ = c.PauseProxy()
		return c.StartProxy(ctx)
	}
	c.notifyState()
	return nil
}

// RotateNode rotates AutoPool to the next healthy node immediately.
func (c *Controller) RotateNode() (string, error) {
	c.mu.Lock()
	srv := c.server
	c.mu.Unlock()
	if srv == nil || !srv.Running() {
		return "", errors.New("прокси сейчас на паузе — сначала включите его")
	}
	ap := srv.AutoPool()
	if ap == nil {
		return "", errors.New("смена узла доступна только в режиме AutoPool")
	}
	node, ok := ap.RotateNext()
	if !ok {
		return "", errors.New("в резерве нет другого узла — выполните обновление списка")
	}
	msg := fmt.Sprintf("Активный узел: %s (%d мс)", node.Label, node.RTT.Milliseconds())
	c.logger.Infof("Ручная смена узла → %s (%d мс)", node.Label, node.RTT.Milliseconds())
	c.notifyState()
	return msg, nil
}

// SelectNode pins a specific AutoPool node index as primary.
func (c *Controller) SelectNode(index int) (string, error) {
	c.mu.Lock()
	srv := c.server
	c.mu.Unlock()
	if srv == nil || !srv.Running() {
		return "", errors.New("прокси сейчас на паузе")
	}
	ap := srv.AutoPool()
	if ap == nil {
		return "", errors.New("выбор узла доступен только в режиме AutoPool")
	}
	node, ok := ap.SelectNode(index)
	if !ok {
		return "", fmt.Errorf("узел #%d не найден", index+1)
	}
	msg := fmt.Sprintf("Выбран узел: %s (%d мс)", node.Label, node.RTT.Milliseconds())
	c.logger.Infof("Выбран узел → %s (%d мс)", node.Label, node.RTT.Milliseconds())
	c.notifyState()
	return msg, nil
}

// RefreshPool performs a fresh parallel AutoPool scan and promotes the fastest Tier-1 node.
func (c *Controller) RefreshPool(ctx context.Context) (string, error) {
	c.mu.Lock()
	srv := c.server
	c.mu.Unlock()
	if srv == nil || !srv.Running() {
		return "", errors.New("прокси сейчас на паузе")
	}
	ap := srv.AutoPool()
	if ap == nil {
		return "", errors.New("обновление пула доступно только в режиме AutoPool")
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := ap.Refresh(refreshCtx, nil); err != nil {
		c.logger.Warnf("Обновление AutoPool не удалось: %v", err)
		return "", err
	}
	st := ap.Status()
	msg := fmt.Sprintf("Пул обновлён: %s (%d мс, всего узлов: %d)", st.ActiveNode, st.ActiveRTT.Milliseconds(), st.Healthy)
	c.logger.Infof("%s", msg)
	c.notifyState()
	return msg, nil
}

// EmergencyReset resets Windows system proxy settings directly to DIRECT.
func (c *Controller) EmergencyReset() error {
	_ = c.PauseProxy()
	if err := c.sysMgr.EmergencyReset(); err != nil {
		c.logger.Errorf("Ошибка аварийного сброса прокси Windows: %v", err)
		return err
	}
	c.logger.Warnf("Выполнен аварийный сброс системного прокси Windows в DIRECT.")
	c.notifyState()
	return nil
}

// Shutdown stops the proxy, restores Windows PAC, removes daemon.json, closes the control API,
// and invokes the tray quit callback.
func (c *Controller) Shutdown() {
	c.mu.Lock()
	if c.shuttingDown {
		c.mu.Unlock()
		return
	}
	c.shuttingDown = true
	ctrlSrv := c.controlSrv
	quitFn := c.onQuit
	c.mu.Unlock()

	_ = c.PauseProxy()
	_ = os.Remove(c.infoPath)

	if ctrlSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_ = ctrlSrv.Shutdown(ctx)
		cancel()
	}

	c.logger.Infof("Полный выход: tw-hls-proxy остановлен, настройки Windows восстановлены.")
	if quitFn != nil {
		quitFn()
	}
}

// Status returns a complete privacy-safe snapshot for the console UI and system tray.
func (c *Controller) Status() StatusResponse {
	c.mu.Lock()
	cfg := c.cfg
	srv := c.server
	pacApplied := c.pacApplied
	pacURL := c.pacURL
	lastErr := c.lastError
	matcher := c.matcher
	c.mu.Unlock()

	resp := StatusResponse{
		Version:      c.version,
		PID:          os.Getpid(),
		Running:      srv != nil && srv.Running(),
		Paused:       srv == nil || !srv.Running(),
		Mode:         cfg.Mode,
		Profile:      cfg.Profile,
		ProfileLabel: config.ProfileLabel(cfg.Profile),
		ListenAddr:   cfg.ListenAddr,
		PACURL:       pacURL,
		PACApplied:   pacApplied,
		Patterns:     matcher.Patterns(),
		RecentLogs:   c.logger.Recent(20),
		LogPath:      c.logger.Path(),
		ConfigDir:    c.configDir,
		LastError:    lastErr,
	}
	if cfg.Mode == "custom" && cfg.Upstream != "" {
		resp.UpstreamMasked = config.MaskUpstreamURL(cfg.Upstream)
	}
	if srv != nil && srv.Running() {
		resp.ListenAddr = srv.Addr()
		resp.BackendDesc = srv.BackendDescription()
		resp.Stats = srv.Stats()
		resp.Patterns = srv.Patterns()
		if ap := srv.AutoPool(); ap != nil {
			pst := ap.Status()
			resp.ActiveNode = pst.ActiveNode
			resp.ActiveRTTMs = pst.ActiveRTT.Milliseconds()
			resp.PoolHealthy = pst.Healthy
			resp.PoolRefreshing = pst.Refreshing
			nodes := ap.Nodes()
			resp.PoolNodes = make([]NodeView, 0, len(nodes))
			for i, n := range nodes {
				resp.PoolNodes = append(resp.PoolNodes, NodeView{
					Index:     i,
					Label:     n.Label,
					Country:   n.Country,
					Protocol:  n.Protocol,
					RTTMs:     n.RTT.Milliseconds(),
					Stability: n.StabilityPercent(),
					Active:    i == 0,
				})
			}
		} else {
			resp.ActiveNode = resp.BackendDesc
		}
	} else {
		if cfg.Mode == "auto" {
			resp.BackendDesc = "AutoPool (на паузе)"
		} else {
			resp.BackendDesc = "Свой прокси (на паузе)"
		}
	}
	return resp
}

func (c *Controller) nextPACURL(addr string) string {
	v := c.pacVersion.Add(1)
	return fmt.Sprintf("http://%s/proxy.pac?v=%d", addr, v)
}

func (c *Controller) setLastError(msg string) {
	c.mu.Lock()
	c.lastError = applog.Sanitize(msg)
	c.mu.Unlock()
}

func (c *Controller) notifyState() {
	c.mu.Lock()
	fn := c.onStateChange
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *Controller) writeDaemonInfo(addr string) error {
	info := Info{
		PID:         os.Getpid(),
		ControlAddr: addr,
		Token:       c.token,
		Version:     c.version,
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.infoPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, c.infoPath); err != nil {
		_ = os.Remove(c.infoPath)
		return os.Rename(tmp, c.infoPath)
	}
	return nil
}

func (c *Controller) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Control-Token") != c.token {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (c *Controller) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, c.Status())
}

func (c *Controller) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := c.StartProxy(r.Context()); err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: "Прокси включён и активен в трее.", Status: c.Status()})
}

func (c *Controller) handlePause(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := c.PauseProxy(); err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: "Прокси поставлен на паузу. Настройки Windows восстановлены.", Status: c.Status()})
}

func (c *Controller) handleSetProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req SetProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ActionResponse{OK: false, Error: err.Error(), Status: c.Status()})
		return
	}
	if err := c.SetProfile(req.Profile); err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	st := c.Status()
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: "Профиль переключён: " + st.ProfileLabel, Status: st})
}

func (c *Controller) handleSetMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req SetModeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ActionResponse{OK: false, Error: err.Error(), Status: c.Status()})
		return
	}
	if err := c.SetMode(r.Context(), req.Mode, req.Upstream); err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: "Режим подключения обновлён.", Status: c.Status()})
}

func (c *Controller) handleSetSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req SetSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ActionResponse{OK: false, Error: err.Error(), Status: c.Status()})
		return
	}
	if err := c.UpdateSettings(r.Context(), req); err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: "Настройки сохранены.", Status: c.Status()})
}

func (c *Controller) handleRotateNode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	msg, err := c.RotateNode()
	if err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: msg, Status: c.Status()})
}

func (c *Controller) handleSelectNode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req SelectNodeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ActionResponse{OK: false, Error: err.Error(), Status: c.Status()})
		return
	}
	msg, err := c.SelectNode(req.Index)
	if err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: msg, Status: c.Status()})
}

func (c *Controller) handleRefreshPool(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	msg, err := c.RefreshPool(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: msg, Status: c.Status()})
}

func (c *Controller) handleEmergencyReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := c.EmergencyReset(); err != nil {
		writeJSON(w, http.StatusOK, ActionResponse{OK: false, Error: applog.Sanitize(err.Error()), Status: c.Status()})
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: "Системные настройки прокси Windows сброшены в DIRECT.", Status: c.Status()})
}

func (c *Controller) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, ActionResponse{OK: true, Message: "Выполняется полный выход..."})
	go func() {
		time.Sleep(120 * time.Millisecond)
		c.Shutdown()
	}()
}

func randomHexToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
