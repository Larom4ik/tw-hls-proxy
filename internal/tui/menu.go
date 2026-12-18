package tui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tw-hls-proxy/internal/config"
	"tw-hls-proxy/internal/diagnostics"
	"tw-hls-proxy/internal/proxy"
	"tw-hls-proxy/internal/sysproxy"
)

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
	ansiWhite  = "\x1b[97m"
)

// App coordinates configuration, transport backend (AutoPool / Worker / Custom),
// local PAC + proxy server, Windows registry fail-safe, and interactive console UI.
type App struct {
	version string
	baseDir string
	cfgPath string
	sysMgr  *sysproxy.Manager
	in      *bufio.Reader
	out     io.Writer

	mu            sync.Mutex
	cfg           config.Config
	matcher       *config.DomainMatcher
	activeDialer  proxy.TunnelDialer
	server        *proxy.Server
	pacApplied    bool
	lastNotice    string
	lastNoticeErr bool
}

// NewApp initializes the application, ensures config files exist, and recovers any leftover crash state.
func NewApp(version, baseDir string) (*App, error) {
	if err := config.EnsureFiles(baseDir); err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(baseDir, config.ConfigFileName)
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("ошибка чтения %s: %w", cfgPath, err)
	}
	matcher, err := config.LoadDomains(baseDir)
	if err != nil {
		return nil, err
	}

	app := &App{
		version: version,
		baseDir: baseDir,
		cfgPath: cfgPath,
		sysMgr:  sysproxy.NewManager(filepath.Join(baseDir, config.StateFileName)),
		in:      bufio.NewReader(os.Stdin),
		out:     os.Stdout,
		cfg:     cfg,
		matcher: matcher,
	}

	if st, stErr := app.sysMgr.LoadState(); stErr == nil && st != nil && st.Active {
		_ = app.sysMgr.Disable()
		app.lastNotice = "После прошлого сбоя системный PAC Windows автоматически восстановлен."
	}

	return app, nil
}

// Run enters the interactive single-screen console menu loop.
func (a *App) Run() {
	for {
		a.renderMainMenu()
		fmt.Fprint(a.out, ansiBold+"Выберите пункт [0-8]: "+ansiReset)
		choice, err := a.readLine()
		if err != nil {
			a.Shutdown()
			return
		}
		choice = strings.TrimSpace(choice)

		switch choice {
		case "1":
			a.actionEnable()
		case "2":
			a.actionDisable()
		case "3":
			a.actionConfigureMode(false)
		case "4":
			a.actionDiagnostics()
		case "5":
			a.actionStats()
		case "6":
			a.actionSettings()
		case "7":
			a.actionOpenConfigDir()
		case "8":
			a.actionEmergencyReset()
		case "0", "q", "Q", "exit":
			a.Shutdown()
			fmt.Fprintln(a.out, ansiGreen+"tw-hls-proxy остановлен. Настройки прокси Windows восстановлены."+ansiReset)
			return
		default:
			a.setNotice(true, "Неизвестный пункт. Введите цифру от 0 до 8.")
		}
	}
}

// Shutdown safely stops the local proxy and restores Windows PAC registry settings.
func (a *App) Shutdown() {
	a.mu.Lock()
	srv := a.server
	a.server = nil
	a.activeDialer = nil
	wasPAC := a.pacApplied
	a.pacApplied = false
	a.mu.Unlock()

	if wasPAC {
		_ = a.sysMgr.Disable()
	} else if st, err := a.sysMgr.LoadState(); err == nil && st != nil && st.Active {
		_ = a.sysMgr.Disable()
	}

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
	}
}

func (a *App) renderMainMenu() {
	a.clearScreen()

	a.mu.Lock()
	running := a.server != nil && a.server.Running()
	listenAddr := a.cfg.ListenAddr
	mode := a.cfg.Mode
	upMasked := config.MaskUpstreamURL(a.cfg.Upstream)
	backendDesc := ""
	if a.server != nil && running {
		backendDesc = a.server.BackendDescription()
	}
	domainCount := 0
	if a.matcher != nil {
		domainCount = len(a.matcher.Patterns())
	}
	notice := a.lastNotice
	noticeErr := a.lastNoticeErr
	a.lastNotice = ""
	a.lastNoticeErr = false
	a.mu.Unlock()

	statusColored := ansiRed + "ВЫКЛ" + ansiReset
	if running {
		statusColored = ansiGreen + ansiBold + "ВКЛ" + ansiReset
	}

	modeColored := ansiCyan + "AutoPool" + ansiReset
	if mode == "custom" {
		modeColored = ansiWhite + "Свой прокси" + ansiReset
	}

	sep := ansiCyan + strings.Repeat("=", 76) + ansiReset
	fmt.Fprintln(a.out, sep)
	fmt.Fprintf(a.out, "  %stw-hls-proxy v%s%s  |  Twitch HLS Control Plane Proxy\n", ansiBold+ansiWhite, a.version, ansiReset)
	fmt.Fprintln(a.out, sep)
	fmt.Fprintf(a.out, "  [Статус: %s] | [Порт: %s%s%s] | [Режим: %s]\n",
		statusColored, ansiWhite, listenAddr, ansiReset, modeColored)
	if backendDesc != "" {
		fmt.Fprintf(a.out, "  %sАктивный канал: %s | Control Plane: %d домен. (CDN: DIRECT)%s\n",
			ansiDim, backendDesc, domainCount, ansiReset)
	} else if mode == "custom" && upMasked != "" {
		fmt.Fprintf(a.out, "  %sУзел: %s | Control Plane: %d домен. (CDN: DIRECT)%s\n",
			ansiDim, upMasked, domainCount, ansiReset)
	} else {
		fmt.Fprintf(a.out, "  %sControl Plane: %d домен. (видео CDN: DIRECT)%s\n",
			ansiDim, domainCount, ansiReset)
	}
	fmt.Fprintln(a.out, sep)

	if notice != "" {
		if noticeErr {
			fmt.Fprintf(a.out, "  %s[ОШИБКА]%s %s\n", ansiRed+ansiBold, ansiReset, notice)
		} else {
			fmt.Fprintf(a.out, "  %s[OK]%s %s\n", ansiGreen+ansiBold, ansiReset, notice)
		}
		fmt.Fprintln(a.out, ansiDim+strings.Repeat("-", 76)+ansiReset)
	}

	fmt.Fprintln(a.out)
	fmt.Fprintf(a.out, "  %s[1]%s Включить прокси\n", ansiGreen+ansiBold, ansiReset)
	fmt.Fprintf(a.out, "  %s[2]%s Выключить прокси\n", ansiYellow+ansiBold, ansiReset)
	fmt.Fprintf(a.out, "  %s[3]%s Режим подключения (AutoPool / Свой прокси)\n", ansiCyan+ansiBold, ansiReset)
	fmt.Fprintf(a.out, "  %s[4]%s Диагностика сети Twitch\n", ansiCyan+ansiBold, ansiReset)
	fmt.Fprintf(a.out, "  %s[5]%s Статистика трафика (КБ)\n", ansiCyan+ansiBold, ansiReset)
	fmt.Fprintf(a.out, "  %s[6]%s Настройки\n", ansiWhite+ansiBold, ansiReset)
	fmt.Fprintf(a.out, "  %s[7]%s Папка конфигов\n", ansiWhite+ansiBold, ansiReset)
	fmt.Fprintf(a.out, "  %s[8]%s Сброс прокси Windows\n", ansiRed+ansiBold, ansiReset)
	fmt.Fprintf(a.out, "  %s[0]%s Выход\n", ansiDim+ansiBold, ansiReset)
	fmt.Fprintln(a.out)
}

func (a *App) actionEnable() {
	if err := a.reloadConfigs(); err != nil {
		a.setNotice(true, err.Error())
		return
	}

	a.mu.Lock()
	if a.server != nil && a.server.Running() {
		a.mu.Unlock()
		a.setNotice(false, "tw-hls-proxy уже запущен.")
		return
	}
	cfg := a.cfg
	matcher := a.matcher
	a.mu.Unlock()

	var dialer proxy.TunnelDialer
	switch cfg.Mode {
	case "auto":
		a.clearScreen()
		sep := ansiCyan + strings.Repeat("=", 76) + ansiReset
		fmt.Fprintln(a.out, sep)
		fmt.Fprintln(a.out, ansiBold+"  Запуск tw-hls-proxy (AutoPool)"+ansiReset)
		fmt.Fprintln(a.out, sep)
		fmt.Fprintln(a.out)

		pool := proxy.NewAutoPoolDialer(cfg.DialTimeout())
		pool.SetCachePath(filepath.Join(a.baseDir, config.PoolCacheFileName))
		ctx, cancel := context.WithTimeout(context.Background(), 28*time.Second)
		err := pool.WarmStart(ctx, func(msg string) {
			fmt.Fprintf(a.out, "  • %s\n", msg)
		})
		cancel()
		if err != nil {
			pool.Stop()
			a.setNotice(true, err.Error())
			return
		}
		pool.StartWatchdog()
		dialer = pool
	case "custom":
		if strings.TrimSpace(cfg.Upstream) == "" {
			if !a.actionConfigureMode(true) {
				return
			}
			_ = a.reloadConfigs()
			a.mu.Lock()
			cfg = a.cfg
			matcher = a.matcher
			a.mu.Unlock()
			if cfg.Mode == "auto" {
				a.actionEnable()
				return
			}
			if strings.TrimSpace(cfg.Upstream) == "" {
				return
			}
		}
		ud, err := proxy.NewUpstreamDialer(cfg.Upstream, cfg.DialTimeout())
		if err != nil {
			a.setNotice(true, err.Error())
			return
		}
		dialer = ud
	}

	srv, err := proxy.NewServerWithDialer(cfg, matcher, dialer)
	if err != nil {
		a.setNotice(true, err.Error())
		return
	}
	if err := srv.Start(); err != nil {
		a.setNotice(true, err.Error())
		return
	}

	pacURL := fmt.Sprintf("http://%s/proxy.pac?v=%d", srv.Addr(), time.Now().Unix())
	if err := a.sysMgr.Enable(pacURL); err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Stop(ctx)
		cancel()
		a.setNotice(true, fmt.Sprintf("Не удалось применить PAC в Windows: %v", err))
		return
	}

	a.mu.Lock()
	a.server = srv
	a.activeDialer = dialer
	a.pacApplied = true
	a.mu.Unlock()

	a.setNotice(false, fmt.Sprintf("Прокси ВКЛЮЧЕН (%s). PAC применён в Windows.", dialer.Describe()))
}

func (a *App) actionDisable() {
	a.mu.Lock()
	srv := a.server
	a.server = nil
	a.activeDialer = nil
	a.pacApplied = false
	a.mu.Unlock()

	var errs []string
	if err := a.sysMgr.Disable(); err != nil {
		errs = append(errs, "реестр Windows: "+err.Error())
	}
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := srv.Stop(ctx)
		cancel()
		if err != nil {
			errs = append(errs, "остановка сервера: "+err.Error())
		}
	}

	if len(errs) > 0 {
		a.setNotice(true, strings.Join(errs, "; "))
		return
	}
	a.setNotice(false, "Прокси ВЫКЛЮЧЕН. Настройки прокси Windows восстановлены.")
}

func (a *App) actionConfigureMode(forImmediateStart bool) bool {
	a.clearScreen()
	sep := ansiCyan + strings.Repeat("=", 76) + ansiReset
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out, ansiBold+"  Режим подключения"+ansiReset)
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out)

	a.mu.Lock()
	curMode := a.cfg.Mode
	curUp := config.MaskUpstreamURL(a.cfg.Upstream)
	wasRunning := a.server != nil && a.server.Running()
	var activePool *proxy.AutoPoolDialer
	if a.server != nil && wasRunning {
		activePool = a.server.AutoPool()
	}
	a.mu.Unlock()

	curLabel := "AutoPool"
	if curMode == "custom" {
		curLabel = "Свой прокси"
	}
	fmt.Fprintf(a.out, "  Текущий режим: %s%s%s", ansiWhite, curLabel, ansiReset)
	if curUp != "" && curMode == "custom" {
		fmt.Fprintf(a.out, " (%s)", curUp)
	}
	fmt.Fprintln(a.out)
	if activePool != nil {
		pst := activePool.Status()
		cacheTag := ""
		if pst.LoadedFromCache {
			cacheTag = ", из кэша"
		}
		fmt.Fprintf(a.out, "  %sАктивный узел: %s (%d мс, резерв: %d%s)%s\n",
			ansiDim, pst.ActiveNode, pst.ActiveRTT.Milliseconds(), pst.Healthy, cacheTag, ansiReset)
	}
	fmt.Fprintln(a.out)

	fmt.Fprintf(a.out, "    %s[1]%s AutoPool      %s— автоподбор EU-узлов, кэш и фоновый контроль%s\n", ansiGreen+ansiBold, ansiReset, ansiDim, ansiReset)
	fmt.Fprintf(a.out, "    %s[2]%s Свой прокси   %s— подключение своего SOCKS5 / HTTP / HTTPS сервера%s\n", ansiCyan+ansiBold, ansiReset, ansiDim, ansiReset)
	maxChoice := 2
	if activePool != nil {
		fmt.Fprintf(a.out, "    %s[3]%s Сменить узел AutoPool   %s— выбрать из проверенного пула без перезапуска%s\n", ansiCyan+ansiBold, ansiReset, ansiDim, ansiReset)
		fmt.Fprintf(a.out, "    %s[4]%s Обновить пул узлов      %s— заново найти и замерить быстрые EU-узлы%s\n", ansiYellow+ansiBold, ansiReset, ansiDim, ansiReset)
		maxChoice = 4
	}
	fmt.Fprintf(a.out, "    %s[0]%s Назад\n\n", ansiDim+ansiBold, ansiReset)

	fmt.Fprintf(a.out, ansiBold+"Выберите пункт [0-%d]: "+ansiReset, maxChoice)
	choice, err := a.readLine()
	if err != nil {
		return false
	}

	switch strings.TrimSpace(choice) {
	case "0", "":
		return false
	case "3":
		if activePool == nil {
			return false
		}
		a.actionSelectPoolNode(activePool)
		return true
	case "4":
		if activePool == nil {
			return false
		}
		a.actionRefreshPool(activePool)
		return true
	case "1":
		a.mu.Lock()
		newCfg := a.cfg
		newCfg.Mode = "auto"
		a.mu.Unlock()
		if err := config.SaveConfig(a.cfgPath, newCfg); err != nil {
			a.setNotice(true, err.Error())
			return false
		}
		_ = a.reloadConfigs()
		if !forImmediateStart && wasRunning {
			a.actionDisable()
			a.actionEnable()
		} else if !forImmediateStart {
			a.setNotice(false, "Выбран режим AutoPool. Нажмите [1] для запуска.")
		}
		return true

	case "2":
		a.clearScreen()
		fmt.Fprintln(a.out, sep)
		fmt.Fprintln(a.out, ansiBold+"  Подключение своего прокси (SOCKS5 / HTTP / HTTPS)"+ansiReset)
		fmt.Fprintln(a.out, sep)
		fmt.Fprintln(a.out)
		fmt.Fprintf(a.out, "  %sЧерез этот узел идут только манифесты (~3-15 КБ), видео CDN — DIRECT.%s\n", ansiDim, ansiReset)
		fmt.Fprintf(a.out, "  %sРекомендуемые регионы узла для 1080p60: NL, DE, FI, SE, PL, UK, US.%s\n\n", ansiDim, ansiReset)
		fmt.Fprintf(a.out, "    %s[1]%s SOCKS5   %s[2]%s HTTP   %s[3]%s HTTPS   %s[4]%s URL вручную   %s[0]%s Назад\n\n",
			ansiCyan+ansiBold, ansiReset, ansiCyan+ansiBold, ansiReset, ansiCyan+ansiBold, ansiReset, ansiWhite+ansiBold, ansiReset, ansiDim+ansiBold, ansiReset)
		fmt.Fprint(a.out, ansiBold+"Протокол [0-4]: "+ansiReset)
		pMode, err := a.readLine()
		if err != nil {
			return false
		}
		pMode = strings.TrimSpace(pMode)
		var raw string
		switch pMode {
		case "0", "":
			return false
		case "1", "2", "3":
			scheme := "socks5"
			if pMode == "2" {
				scheme = "http"
			} else if pMode == "3" {
				scheme = "https"
			}
			fmt.Fprint(a.out, "\n  Адрес и порт (host:port): ")
			hp, _ := a.readLine()
			hp = strings.TrimSpace(hp)
			if hp == "" {
				return false
			}
			fmt.Fprint(a.out, "  Логин (Enter — если без авторизации): ")
			user, _ := a.readLine()
			var pass string
			if strings.TrimSpace(user) != "" {
				fmt.Fprint(a.out, "  Пароль: ")
				pass, _ = a.readLine()
			}
			built, buildErr := config.BuildUpstreamURL(scheme, hp, user, pass)
			if buildErr != nil {
				fmt.Fprintf(a.out, "\n  %sОшибка: %v%s\n", ansiRed, buildErr, ansiReset)
				a.waitEnter()
				return false
			}
			raw = built
		case "4":
			fmt.Fprint(a.out, "\n  URL (socks5://... / http://... / https://...): ")
			uStr, _ := a.readLine()
			raw = strings.TrimSpace(uStr)
			if raw == "" {
				return false
			}
			if err := config.ValidateUpstreamURL(raw); err != nil {
				fmt.Fprintf(a.out, "\n  %sОшибка: %v%s\n", ansiRed, err, ansiReset)
				a.waitEnter()
				return false
			}
		default:
			return false
		}
		return a.testAndSaveUpstream("custom", raw, forImmediateStart, wasRunning)
	default:
		return false
	}
}

func (a *App) actionSelectPoolNode(pool *proxy.AutoPoolDialer) {
	a.clearScreen()
	sep := ansiCyan + strings.Repeat("=", 76) + ansiReset
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out, ansiBold+"  Выбор узла AutoPool"+ansiReset)
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out)

	nodes := pool.Nodes()
	if len(nodes) == 0 {
		fmt.Fprintln(a.out, ansiYellow+"  В пуле пока нет проверенных узлов. Используйте обновление пула."+ansiReset)
		a.waitEnter()
		return
	}

	for i, n := range nodes {
		mark := "  "
		color := ansiWhite
		if i == 0 {
			mark = "► "
			color = ansiGreen + ansiBold
		}
		fmt.Fprintf(a.out, "  %s%s[%d]%s %-38s %s%d мс%s\n", mark, color, i+1, ansiReset, n.Label, ansiDim, n.RTT.Milliseconds(), ansiReset)
	}

	fmt.Fprintln(a.out)
	fmt.Fprintf(a.out, "  %s[R]%s Следующий узел  |  %s[1-%d]%s Закрепить  |  %s[0]%s Назад: ",
		ansiCyan+ansiBold, ansiReset, ansiGreen+ansiBold, len(nodes), ansiReset, ansiDim+ansiBold, ansiReset)
	ch, err := a.readLine()
	if err != nil {
		return
	}
	ch = strings.ToLower(strings.TrimSpace(ch))
	if ch == "0" || ch == "" {
		return
	}
	if ch == "r" || ch == "к" {
		if node, ok := pool.RotateNext(); ok {
			a.setNotice(false, fmt.Sprintf("Активный узел переключён на %s (%d мс).", node.Label, node.RTT.Milliseconds()))
		} else {
			a.setNotice(true, "В пуле недостаточно узлов для переключения.")
		}
		return
	}
	if idx, err := strconv.Atoi(ch); err == nil && idx >= 1 && idx <= len(nodes) {
		if node, ok := pool.SelectNode(idx - 1); ok {
			a.setNotice(false, fmt.Sprintf("Закреплён узел %s (%d мс).", node.Label, node.RTT.Milliseconds()))
		}
	}
}

func (a *App) actionRefreshPool(pool *proxy.AutoPoolDialer) {
	a.clearScreen()
	sep := ansiCyan + strings.Repeat("=", 76) + ansiReset
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out, ansiBold+"  Обновление и замер пула узлов AutoPool"+ansiReset)
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out)

	ctx, cancel := context.WithTimeout(context.Background(), 28*time.Second)
	err := pool.Refresh(ctx, func(msg string) {
		fmt.Fprintf(a.out, "  • %s\n", msg)
	})
	cancel()

	if err != nil {
		a.setNotice(true, err.Error())
		return
	}
	a.setNotice(false, fmt.Sprintf("Пул обновлён: %s.", pool.Describe()))
}

func (a *App) testAndSaveUpstream(mode, raw string, forImmediateStart, wasRunning bool) bool {
	fmt.Fprintf(a.out, "\n  Проверка %s -> usher.ttvnw.net:443...\n", config.MaskUpstreamURL(raw))
	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.DialTimeout())
	res := proxy.TestUpstream(ctx, raw, "usher.ttvnw.net:443", a.cfg.DialTimeout())
	cancel()

	if res.TunnelOK {
		fmt.Fprintf(a.out, "  %s[OK]%s Туннель к usher.ttvnw.net:443 открыт (%s).\n",
			ansiGreen+ansiBold, ansiReset, fmtMs(res.ManifestTunnelRTT))
	} else {
		fmt.Fprintf(a.out, "  %s[ОШИБКА]%s %s\n", ansiRed+ansiBold, ansiReset, res.Error)
	}

	fmt.Fprint(a.out, "\n  Сохранить настройки? [Д/н]: ")
	confirm, _ := a.readLine()
	confirm = strings.ToLower(strings.TrimSpace(confirm))
	if confirm != "" && confirm != "y" && confirm != "yes" && confirm != "д" && confirm != "да" {
		return false
	}

	a.mu.Lock()
	newCfg := a.cfg
	newCfg.Mode = mode
	newCfg.Upstream = raw
	a.mu.Unlock()

	if err := config.SaveConfig(a.cfgPath, newCfg); err != nil {
		a.setNotice(true, err.Error())
		return false
	}
	_ = a.reloadConfigs()

	if !forImmediateStart {
		if wasRunning {
			a.actionDisable()
			a.actionEnable()
		} else {
			a.setNotice(false, "Узел сохранён. Нажмите [1] для запуска.")
		}
	}
	return true
}

func (a *App) actionSettings() {
	for {
		a.clearScreen()
		a.mu.Lock()
		cfg := a.cfg
		wasRunning := a.server != nil && a.server.Running()
		a.mu.Unlock()

		sep := ansiCyan + strings.Repeat("=", 76) + ansiReset
		fmt.Fprintln(a.out, sep)
		fmt.Fprintln(a.out, ansiBold+"  Настройки"+ansiReset)
		fmt.Fprintln(a.out, sep)
		fmt.Fprintln(a.out)

		strictTxt := ansiGreen + "ДА (403 для посторонних доменов)" + ansiReset
		if cfg.NonWhitelistMode == "direct" {
			strictTxt = ansiYellow + "НЕТ (DIRECT)" + ansiReset
		}
		failOpenTxt := ansiGreen + "ДА (fail-open DIRECT)" + ansiReset
		if !cfg.PACFailOpen {
			failOpenTxt = ansiYellow + "НЕТ (строгий PROXY)" + ansiReset
		}

		fmt.Fprintf(a.out, "  %s[1]%s Строгий белый список (403): %s\n", ansiCyan+ansiBold, ansiReset, strictTxt)
		fmt.Fprintf(a.out, "  %s[2]%s Отказоустойчивый PAC:       %s\n", ansiCyan+ansiBold, ansiReset, failOpenTxt)
		fmt.Fprintf(a.out, "  %s[3]%s Локальный порт:             %s%s%s\n", ansiCyan+ansiBold, ansiReset, ansiWhite, cfg.ListenAddr, ansiReset)
		fmt.Fprintf(a.out, "  %s[0]%s Назад\n\n", ansiDim+ansiBold, ansiReset)

		fmt.Fprint(a.out, ansiBold+"Выберите параметр [0-3]: "+ansiReset)
		ch, err := a.readLine()
		if err != nil {
			return
		}

		changed := false
		switch strings.TrimSpace(ch) {
		case "0", "q", "Q", "":
			return
		case "1":
			if cfg.NonWhitelistMode == "reject" {
				cfg.NonWhitelistMode = "direct"
			} else {
				cfg.NonWhitelistMode = "reject"
			}
			changed = true
		case "2":
			cfg.PACFailOpen = !cfg.PACFailOpen
			changed = true
		case "3":
			fmt.Fprint(a.out, "\n  Введите новый порт (например, 1085 или 1086): ")
			pStr, _ := a.readLine()
			if pNum, err := strconv.Atoi(strings.TrimSpace(pStr)); err == nil && pNum >= 1 && pNum <= 65535 {
				cfg.ListenAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(pNum))
				changed = true
			} else {
				fmt.Fprintf(a.out, "  %sНекорректный порт.%s\n", ansiRed, ansiReset)
				a.waitEnter()
			}
		}

		if changed {
			if err := config.SaveConfig(a.cfgPath, cfg); err != nil {
				fmt.Fprintf(a.out, "  %sОшибка сохранения: %v%s\n", ansiRed, err, ansiReset)
				a.waitEnter()
				continue
			}
			_ = a.reloadConfigs()
			if wasRunning {
				a.actionDisable()
				a.actionEnable()
			}
		}
	}
}

func (a *App) actionDiagnostics() {
	a.clearScreen()
	sep := ansiCyan + strings.Repeat("=", 76) + ansiReset
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out, ansiBold+"  Диагностика сети Twitch"+ansiReset)
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out, "\n  Выполняются сетевые замеры DNS / DoH / HTTP2 / QUIC / usher...")

	_ = a.reloadConfigs()
	a.mu.Lock()
	cfg := a.cfg
	running := a.server != nil && a.server.Running()
	activeDialer := a.activeDialer
	a.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	rep := diagnostics.RunAll(ctx, cfg, running, activeDialer)
	cancel()

	a.clearScreen()
	fmt.Fprintln(a.out, sep)
	fmt.Fprintln(a.out, ansiBold+"  Диагностика сети Twitch (результаты замеров)"+ansiReset)
	fmt.Fprintln(a.out, sep)

	portTxt := ansiGreen + "свободен" + ansiReset
	if rep.OwnProxyRunning {
		portTxt = ansiGreen + "активен (tw-hls-proxy)" + ansiReset
	} else if rep.PortConflict {
		portTxt = ansiRed + "ЗАНЯТ" + ansiReset
	}
	fmt.Fprintf(a.out, "  Порт %-15s: %s\n", rep.ListenAddr, portTxt)
	fmt.Fprintf(a.out, "  Режим / канал       : %s (%s)\n", rep.Mode, rep.BackendLabel)

	fmt.Fprintln(a.out, ansiDim+strings.Repeat("-", 76)+ansiReset)
	fmt.Fprintf(a.out, "  %s%-21s | %-21s | %-21s | %s%s\n", ansiBold, "DNS vs DoH", "Системный IP (RTT)", "DoH IP (RTT)", "Совп.", ansiReset)
	for _, d := range rep.DNSResults {
		sysCell := formatCompactIPCell(d.SystemIPs, d.SystemErr, d.SystemTCPRTT)
		dohIPs := d.CloudflareIPs
		dohErr := d.CloudflareErr
		if len(dohIPs) == 0 {
			dohIPs = d.GoogleIPs
			dohErr = d.GoogleErr
		}
		dohCell := formatCompactIPCell(dohIPs, dohErr, d.DoHTCPRTT)
		stCell := ansiGreen + "OK" + ansiReset
		if d.SystemErr != "" {
			stCell = ansiRed + "ОШИБКА" + ansiReset
		} else if d.IPMismatch {
			stCell = ansiDim + "разные" + ansiReset
		}
		fmt.Fprintf(a.out, "  %-21s | %-21s | %-21s | %s\n", d.Domain, sysCell, dohCell, stCell)
	}

	fmt.Fprintln(a.out, ansiDim+strings.Repeat("-", 76)+ansiReset)
	fmt.Fprintf(a.out, "  %s%-21s | %-21s | %s%s\n", ansiBold, "Транспорт", "TCP/443 (HTTP/2)", "UDP/443 (QUIC / HTTP/3)", ansiReset)
	for _, tr := range rep.Transports {
		tcpTxt := ansiRed + "ОШИБКА" + ansiReset
		tcpPlain := "ОШИБКА"
		if tr.TCP443OK {
			tcpPlain = fmt.Sprintf("OK (%s, %s)", tr.ALPN, fmtMs(tr.TCP443RTT))
			tcpTxt = ansiGreen + "OK" + ansiReset + fmt.Sprintf(" (%s, %s)", tr.ALPN, fmtMs(tr.TCP443RTT))
		}
		pad := 21 - len([]rune(tcpPlain))
		if pad < 1 {
			pad = 1
		}
		var udpTxt string
		if !tr.SupportsQUIC {
			udpTxt = ansiDim + "— (только TCP)" + ansiReset
		} else if tr.UDP443OK {
			udpTxt = ansiGreen + "OK" + ansiReset + fmt.Sprintf(" (%s)", fmtMs(tr.UDP443RTT))
		} else {
			udpTxt = ansiYellow + "НЕТ ОТВЕТА" + ansiReset
		}
		fmt.Fprintf(a.out, "  %-21s | %s%s| %s\n", tr.Domain, tcpTxt, strings.Repeat(" ", pad), udpTxt)
	}

	fmt.Fprintln(a.out, ansiDim+strings.Repeat("-", 76)+ansiReset)
	dirTxt := ansiRed + "НЕДОСТУПЕН" + ansiReset
	if rep.Manifest.DirectOK {
		dirTxt = fmt.Sprintf("%sOK%s (HTTP %d, %s)", ansiGreen, ansiReset, rep.Manifest.DirectStatus, fmtMs(rep.Manifest.DirectRTT))
	}
	fmt.Fprintf(a.out, "  Манифест (usher):     DIRECT: %s", dirTxt)
	if rep.Manifest.BackendTested {
		if rep.Manifest.BackendOK {
			fmt.Fprintf(a.out, "  |  Канал: %sOK%s (%s)", ansiGreen, ansiReset, fmtMs(rep.Manifest.BackendRTT))
		} else {
			fmt.Fprintf(a.out, "  |  Канал: %sОШИБКА%s", ansiRed, ansiReset)
		}
	}
	fmt.Fprintln(a.out)

	fmt.Fprintln(a.out, ansiDim+strings.Repeat("-", 76)+ansiReset)
	if len(rep.Issues) == 0 {
		fmt.Fprintf(a.out, "  %sИтог: сетевых ошибок не обнаружено.%s\n", ansiGreen, ansiReset)
	} else {
		fmt.Fprintln(a.out, ansiYellow+ansiBold+"  Обнаруженные проблемы:"+ansiReset)
		for _, iss := range rep.Issues {
			fmt.Fprintf(a.out, "  • %s\n", iss)
		}
	}

	a.waitEnter()
}

func formatCompactIPCell(ips []string, errStr string, rtt time.Duration) string {
	if errStr != "" || len(ips) == 0 {
		return "ошибка"
	}
	ip := ips[0]
	if rtt > 0 {
		return fmt.Sprintf("%s (%dмс)", ip, rtt.Milliseconds())
	}
	return ip
}

func (a *App) actionStats() {
	for {
		a.clearScreen()
		sep := ansiCyan + strings.Repeat("=", 76) + ansiReset
		fmt.Fprintln(a.out, sep)
		fmt.Fprintln(a.out, ansiBold+"  Статистика сессии tw-hls-proxy (Control Plane трафик)"+ansiReset)
		fmt.Fprintln(a.out, sep)
		fmt.Fprintln(a.out)

		a.mu.Lock()
		srv := a.server
		a.mu.Unlock()

		if srv == nil || !srv.Running() {
			fmt.Fprintln(a.out, ansiYellow+"  Прокси выключен. Нажмите [1] в главном меню для запуска."+ansiReset)
			a.waitEnter()
			return
		}

		st := srv.Stats()
		uptime := time.Since(st.StartedAt).Round(time.Second)

		fmt.Fprintf(a.out, "  Активный канал:               %s%s%s\n", ansiCyan, srv.BackendDescription(), ansiReset)
		fmt.Fprintf(a.out, "  Время работы сессии:          %s%s%s\n", ansiWhite, uptime, ansiReset)
		fmt.Fprintf(a.out, "  Загрузок proxy.pac браузером: %s%d%s\n", ansiCyan, st.PACFetches, ansiReset)
		fmt.Fprintf(a.out, "  Активных туннелей сейчас:     %s%d%s\n", ansiWhite, st.ActiveConns, ansiReset)
		fmt.Fprintln(a.out, ansiDim+"  "+strings.Repeat("-", 72)+ansiReset)
		fmt.Fprintf(a.out, "  Запросов Control Plane:       %s%d%s\n", ansiGreen+ansiBold, st.RoutedRequests, ansiReset)
		fmt.Fprintf(a.out, "  Отклонённых вне списка (403): %d\n", st.BlockedRequests)
		if st.DirectRequests > 0 {
			fmt.Fprintf(a.out, "  Пропущенных напрямую:         %d\n", st.DirectRequests)
		}
		fmt.Fprintf(a.out, "  Ошибок подключения:           %d\n", st.FailedRequests)
		fmt.Fprintln(a.out, ansiDim+"  "+strings.Repeat("-", 72)+ansiReset)
		fmt.Fprintf(a.out, "  Отправлено (TX):              %s\n", formatBytesKB(st.BytesSent))
		fmt.Fprintf(a.out, "  Получено (RX):                %s\n", formatBytesKB(st.BytesReceived))
		fmt.Fprintf(a.out, "  %sВСЕГО через прокси:           %s%s\n", ansiGreen+ansiBold, formatBytesKB(st.TotalBytes()), ansiReset)

		if len(st.DomainHits) > 0 {
			fmt.Fprintln(a.out)
			fmt.Fprintln(a.out, ansiBold+"  Обработанные домены:"+ansiReset)
			limit := len(st.DomainHits)
			if limit > 10 {
				limit = 10
			}
			for i := 0; i < limit; i++ {
				fmt.Fprintf(a.out, "    • %-36s %d запрос(ов)\n", st.DomainHits[i].Domain, st.DomainHits[i].Hits)
			}
		}

		if st.LastError != "" {
			fmt.Fprintf(a.out, "\n  %sПоследняя ошибка: %s%s\n", ansiRed, st.LastError, ansiReset)
		}

		fmt.Fprint(a.out, "\n  [Enter / R] Обновить  |  [0] Назад: ")
		cmd, err := a.readLine()
		if err != nil {
			return
		}
		cmd = strings.ToLower(strings.TrimSpace(cmd))
		if cmd == "0" || cmd == "q" || cmd == "b" {
			return
		}
	}
}

func (a *App) actionOpenConfigDir() {
	if err := sysproxy.OpenFolder(a.baseDir); err != nil {
		a.setNotice(true, fmt.Sprintf("Не удалось открыть проводник (%v). Путь: %s", err, a.baseDir))
		return
	}
	a.setNotice(false, fmt.Sprintf("Открыта папка конфигов: %s", a.baseDir))
}

func (a *App) actionEmergencyReset() {
	a.mu.Lock()
	srv := a.server
	a.server = nil
	a.activeDialer = nil
	a.pacApplied = false
	a.mu.Unlock()

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Stop(ctx)
		cancel()
	}

	if err := a.sysMgr.EmergencyReset(); err != nil {
		a.setNotice(true, fmt.Sprintf("Ошибка аварийного сброса: %v", err))
		return
	}
	a.setNotice(false, "Сброс выполнен: AutoConfigURL удалён, ProxyEnable=0 (DIRECT).")
}

func (a *App) reloadConfigs() error {
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		return err
	}
	matcher, err := config.LoadDomains(a.baseDir)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.cfg = cfg
	a.matcher = matcher
	a.mu.Unlock()
	return nil
}

func (a *App) setNotice(isErr bool, msg string) {
	a.mu.Lock()
	a.lastNoticeErr = isErr
	a.lastNotice = msg
	a.mu.Unlock()
}

func (a *App) readLine() (string, error) {
	line, err := a.in.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	line = strings.TrimPrefix(line, "\ufeff")
	return strings.TrimRight(line, "\r\n"), nil
}

func (a *App) waitEnter() {
	fmt.Fprint(a.out, "\n  Нажмите Enter для возврата в меню...")
	_, _ = a.readLine()
}

func (a *App) clearScreen() {
	sysproxy.ClearConsole()
}

func formatBytesKB(b int64) string {
	kb := float64(b) / 1024.0
	if kb >= 1024.0 {
		return fmt.Sprintf("%.2f КБ (%.2f МБ)", kb, kb/1024.0)
	}
	return fmt.Sprintf("%.2f КБ (%d байт)", kb, b)
}

func fmtMs(d time.Duration) string {
	return fmt.Sprintf("%d мс", d.Milliseconds())
}
