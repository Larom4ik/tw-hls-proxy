package tui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tw-hls-proxy/internal/config"
	"tw-hls-proxy/internal/daemon"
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

// App is the interactive single-screen console controller connected to the background Tray Daemon.
// Closing the console window leaves the Tray Daemon running cleanly in the Windows notification area.
type App struct {
	version   string
	baseDir   string
	configDir string
	cfgPath   string
	exePath   string
	client    *daemon.Client
	in        *bufio.Reader
	out       io.Writer

	lastNotice    string
	lastNoticeErr bool
}

// NewApp initializes the console UI and ensures pool_configs/ files are ready.
func NewApp(version, baseDir, exePath string) (*App, error) {
	_ = config.MigrateLegacyFiles(baseDir)
	configDir := config.ConfigDir(baseDir)
	if err := config.EnsureFiles(configDir); err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(configDir, config.ConfigFileName)
	if _, err := config.LoadConfig(cfgPath); err != nil {
		return nil, fmt.Errorf("ошибка чтения %s: %w", cfgPath, err)
	}

	return &App{
		version:   version,
		baseDir:   baseDir,
		configDir: configDir,
		cfgPath:   cfgPath,
		exePath:   exePath,
		client:    daemon.NewClient(configDir),
		in:        bufio.NewReader(os.Stdin),
		out:       os.Stdout,
	}, nil
}

// Run enters the interactive single-screen menu loop.
func (a *App) Run() {
	for {
		st, daemonAlive := a.fetchState()
		a.renderMainMenu(st, daemonAlive)
		fmt.Fprint(a.out, ansiBold+"Выберите пункт [0-9]: "+ansiReset)
		choice, err := a.readLine()
		if err != nil {
			return
		}
		choice = strings.TrimSpace(choice)

		switch choice {
		case "1":
			a.actionEnable()
		case "2":
			a.actionPause()
		case "3":
			a.actionSelectProfile(st, daemonAlive)
		case "4":
			a.actionManageNodes(st, daemonAlive)
		case "5":
			a.actionDiagnostics(st, daemonAlive)
		case "6":
			a.actionStatsAndLogs(st, daemonAlive)
		case "7":
			a.actionSettings(st, daemonAlive)
		case "8":
			a.actionEmergencyReset(daemonAlive)
		case "9":
			a.actionMinimizeToTray(daemonAlive)
			return
		case "0", "q", "Q", "exit":
			a.actionFullExit(daemonAlive)
			return
		default:
			a.setNotice(true, "Неизвестный пункт. Введите цифру от 0 до 9.")
		}
	}
}

func (a *App) fetchState() (*daemon.StatusResponse, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if st, err := a.client.Status(ctx); err == nil && st != nil {
		return st, true
	}
	// Daemon is not running yet: synthesize status from pool_configs/config.toml.
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}
	matcher, _ := config.LoadDomainsForProfile(a.configDir, cfg.Profile)
	st := &daemon.StatusResponse{
		Version:      a.version,
		Running:      false,
		Paused:       true,
		Mode:         cfg.Mode,
		Profile:      cfg.Profile,
		ProfileLabel: config.ProfileLabel(cfg.Profile),
		ListenAddr:   cfg.ListenAddr,
		Patterns:     matcher.Patterns(),
		LogPath:      filepath.Join(a.configDir, config.LogFileName),
		ConfigDir:    a.configDir,
	}
	if cfg.Mode == "custom" && cfg.Upstream != "" {
		st.UpstreamMasked = config.MaskUpstreamURL(cfg.Upstream)
		st.BackendDesc = "Свой прокси (выкл)"
	} else {
		st.BackendDesc = "AutoPool (бесплатно)"
	}
	return st, false
}

func (a *App) clearScreen() {
	sysproxy.ClearConsole()
	fmt.Fprint(a.out, "\x1b[H\x1b[2J\x1b[3J")
}

func (a *App) setNotice(isErr bool, format string, args ...any) {
	a.lastNoticeErr = isErr
	a.lastNotice = fmt.Sprintf(format, args...)
}

func (a *App) consumeNotice() (string, bool) {
	msg, isErr := a.lastNotice, a.lastNoticeErr
	a.lastNotice = ""
	a.lastNoticeErr = false
	return msg, isErr
}

func (a *App) renderMainMenu(st *daemon.StatusResponse, daemonAlive bool) {
	a.clearScreen()

	statusBadge := ansiYellow + "ВЫКЛ" + ansiReset
	if st.Running {
		statusBadge = ansiGreen + ansiBold + "ВКЛ" + ansiReset
	} else if daemonAlive {
		statusBadge = ansiYellow + "НА ПАУЗЕ" + ansiReset
	}

	trayBadge := ansiDim + "не запущен" + ansiReset
	if daemonAlive {
		trayBadge = ansiGreen + "активен у часов" + ansiReset
	}

	nodeBadge := ansiDim + st.BackendDesc + ansiReset
	if st.Running {
		if st.ActiveNode != "" && st.ActiveRTTMs > 0 {
			nodeBadge = fmt.Sprintf("%s%s%s (%d мс, резерв: %d)", ansiGreen, st.ActiveNode, ansiReset, st.ActiveRTTMs, st.PoolHealthy)
		} else if st.ActiveNode != "" {
			nodeBadge = ansiGreen + st.ActiveNode + ansiReset
		}
	}

	totalKB := float64(st.Stats.TotalBytes()) / 1024.0

	fmt.Fprintln(a.out, ansiCyan+ansiBold+"══════════════════════════════════════════════════════════════════════"+ansiReset)
	fmt.Fprintf(a.out, ansiWhite+ansiBold+"  tw-hls-proxy v%s"+ansiReset+"  %s— Twitch Control Plane Proxy (Zero-MITM)%s\n", a.version, ansiDim, ansiReset)
	fmt.Fprintln(a.out, ansiCyan+ansiBold+"══════════════════════════════════════════════════════════════════════"+ansiReset)
	fmt.Fprintf(a.out, "  Статус:   [%s]   Трей: [%s]   Порт: %s%s%s\n", statusBadge, trayBadge, ansiWhite, st.ListenAddr, ansiReset)
	fmt.Fprintf(a.out, "  Профиль:  [%s%s%s]   Трафик: %s%.2f КБ%s (%d запросов)\n",
		ansiCyan, st.ProfileLabel, ansiReset, ansiWhite, totalKB, ansiReset, st.Stats.RoutedRequests)
	fmt.Fprintf(a.out, "  Узел:     [%s]\n", nodeBadge)
	fmt.Fprintln(a.out, ansiCyan+"──────────────────────────────────────────────────────────────────────"+ansiReset)

	if notice, isErr := a.consumeNotice(); notice != "" {
		if isErr {
			fmt.Fprintf(a.out, "  %s✖ %s%s\n", ansiRed, notice, ansiReset)
		} else {
			fmt.Fprintf(a.out, "  %s✔ %s%s\n", ansiGreen, notice, ansiReset)
		}
		fmt.Fprintln(a.out, ansiCyan+"──────────────────────────────────────────────────────────────────────"+ansiReset)
	}

	fmt.Fprintln(a.out, "  "+ansiBold+"[1]"+ansiReset+" Включить / Продолжить прокси     "+ansiDim+"(запуск в трее + PAC Windows)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[2]"+ansiReset+" Поставить на паузу               "+ansiDim+"(выкл. прокси, иконка в трее)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[3]"+ansiReset+" Профиль качества                 "+ansiDim+"(1080p Turbo / 2K-4K Full)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[4]"+ansiReset+" Источник узла / Смена узла       "+ansiDim+"(бесплатный AutoPool / свой)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[5]"+ansiReset+" Диагностика Twitch               "+ansiDim+"(живой тест 720p/1080p + сеть)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[6]"+ansiReset+" Статистика трафика и логи        "+ansiDim+"(КБ по доменам + лог-файл)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[7]"+ansiReset+" Настройки и папка pool_configs   "+ansiDim+"(порт, белый список, папка)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[8]"+ansiReset+" Аварийный сброс прокси Windows   "+ansiDim+"(вернуть DIRECT)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[9]"+ansiReset+" Свернуть в трей                  "+ansiDim+"(закрыть окно, прокси работает)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[0]"+ansiReset+" Полный выход                     "+ansiDim+"(выкл. прокси и закрыть трей)"+ansiReset)
	fmt.Fprintln(a.out, ansiCyan+"──────────────────────────────────────────────────────────────────────"+ansiReset)
	fmt.Fprintln(a.out, ansiDim+"  Закрытие окна [X] оставит прокси работать в трее у часов · [0] — полный выход"+ansiReset)
	fmt.Fprintln(a.out)
}

func (a *App) actionEnable() {
	a.clearScreen()
	fmt.Fprintln(a.out, ansiCyan+ansiBold+"=== Включение tw-hls-proxy ==="+ansiReset)
	fmt.Fprintln(a.out, "  → Запуск фонового Трей-демона и подбор быстрого узла Tier-1...")

	if err := a.client.EnsureRunning(a.exePath); err != nil {
		a.setNotice(true, "Ошибка запуска фонового демона: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := a.client.Start(ctx)
	if err != nil {
		a.setNotice(true, "Не удалось включить прокси: %v", err)
		return
	}
	if !resp.OK {
		a.setNotice(true, "%s", resp.Error)
		return
	}
	st := resp.Status
	if st.ActiveNode != "" && st.ActiveRTTMs > 0 {
		a.setNotice(false, "Прокси ВКЛ (%s) · %s (%d мс) · значок в трее у часов.", st.ProfileLabel, st.ActiveNode, st.ActiveRTTMs)
	} else {
		a.setNotice(false, "Прокси ВКЛ (%s) · значок в трее у часов.", st.ProfileLabel)
	}
}

func (a *App) actionPause() {
	if !a.client.Alive() {
		a.setNotice(false, "Прокси уже выключен.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := a.client.Pause(ctx)
	if err != nil {
		a.setNotice(true, "Ошибка паузы: %v", err)
		return
	}
	if !resp.OK {
		a.setNotice(true, "%s", resp.Error)
		return
	}
	a.setNotice(false, "Прокси на паузе. Настройки Windows восстановлены (иконка осталась в трее).")
}

func (a *App) actionSelectProfile(st *daemon.StatusResponse, daemonAlive bool) {
	a.clearScreen()
	fmt.Fprintln(a.out, ansiCyan+ansiBold+"=== Выбор профиля маршрутизации ==="+ansiReset)
	fmt.Fprintf(a.out, "  Текущий профиль: %s%s%s\n\n", ansiGreen, st.ProfileLabel, ansiReset)

	fmt.Fprintln(a.out, "  "+ansiBold+"[1] 1080p Turbo"+ansiReset+" "+ansiGreen+"(рекомендуется по умолчанию)"+ansiReset)
	fmt.Fprintln(a.out, "      Через прокси идёт ТОЛЬКО usher.ttvnw.net (~6.8 КБ при открытии стрима).")
	fmt.Fprintln(a.out, "      Весь интерфейс Twitch, чат и видеопоток идут 100% DIRECT — ноль лагов UI.")
	fmt.Fprintln(a.out)
	fmt.Fprintln(a.out, "  "+ansiBold+"[2] 2K / 4K Full"+ansiReset)
	fmt.Fprintln(a.out, "      Через прокси идут usher.ttvnw.net + gql.twitch.tv (~11 КБ при старте).")
	fmt.Fprintln(a.out, "      Снимает гео-флаг AUTHZ_GEO для 1440p60 (2K) и 4K (нужен вход в аккаунт Twitch).")
	fmt.Fprintln(a.out)
	fmt.Fprintln(a.out, "  "+ansiBold+"[0]"+ansiReset+" Назад")
	fmt.Fprint(a.out, "\nВыберите профиль [0-2]: ")

	ch, err := a.readLine()
	if err != nil {
		return
	}
	var target string
	switch strings.TrimSpace(ch) {
	case "1":
		target = config.ProfileTurbo
	case "2":
		target = config.ProfileFull
	case "0", "":
		return
	default:
		a.setNotice(true, "Некорректный выбор профиля.")
		return
	}

	if daemonAlive {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := a.client.SetProfile(ctx, target)
		if err != nil {
			a.setNotice(true, "Ошибка смены профиля: %v", err)
			return
		}
		if !resp.OK {
			a.setNotice(true, "%s", resp.Error)
			return
		}
		a.setNotice(false, "Профиль переключён на %s (применено мгновенно).", config.ProfileLabel(target))
		return
	}

	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		a.setNotice(true, "Ошибка чтения конфига: %v", err)
		return
	}
	cfg.Profile = target
	if err := config.SaveConfig(a.cfgPath, cfg); err != nil {
		a.setNotice(true, "Ошибка сохранения конфига: %v", err)
		return
	}
	a.setNotice(false, "Профиль сохранён: %s.", config.ProfileLabel(target))
}

func (a *App) actionManageNodes(st *daemon.StatusResponse, daemonAlive bool) {
	a.clearScreen()
	fmt.Fprintln(a.out, ansiCyan+ansiBold+"=== Источник узла (100% бесплатно / свой прокси) ==="+ansiReset)
	fmt.Fprintf(a.out, "  Текущий режим: %s%s%s\n\n", ansiWhite, st.BackendDesc, ansiReset)

	if st.Running && st.Mode == "auto" && len(st.PoolNodes) > 0 {
		fmt.Fprintln(a.out, ansiBold+"  Доступные узлы AutoPool (адреса скрыты для приватности):"+ansiReset)
		for _, n := range st.PoolNodes {
			mark := "  "
			if n.Active {
				mark = ansiGreen + "● " + ansiReset
			}
			fmt.Fprintf(a.out, "    %s[%d] %-14s · %4d мс · стабильность %d%%\n", mark, n.Index+1, n.Label, n.RTTMs, n.Stability)
		}
		fmt.Fprintln(a.out)
		fmt.Fprintln(a.out, "  "+ansiBold+"[1]"+ansiReset+" Выбрать узел из списка по номеру / переключить на следующий")
		fmt.Fprintln(a.out, "  "+ansiBold+"[2]"+ansiReset+" Обновить список узлов AutoPool заново (скан Tier-1)")
		fmt.Fprintln(a.out, "  "+ansiBold+"[3]"+ansiReset+" Указать свой внешний прокси (SOCKS5 / HTTP / HTTPS)")
		fmt.Fprintln(a.out, "  "+ansiBold+"[0]"+ansiReset+" Назад")
		fmt.Fprint(a.out, "\nВаш выбор [0-3]: ")

		ch, err := a.readLine()
		if err != nil {
			return
		}
		switch strings.TrimSpace(ch) {
		case "1":
			fmt.Fprintf(a.out, "Введите номер узла [1-%d] или Enter для следующего: ", len(st.PoolNodes))
			raw, _ := a.readLine()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if strings.TrimSpace(raw) == "" {
				resp, err := a.client.RotateNode(ctx)
				if err != nil || !resp.OK {
					a.setNotice(true, "Не удалось сменить узел.")
					return
				}
				a.setNotice(false, "%s", resp.Message)
				return
			}
			idx, err := strconv.Atoi(strings.TrimSpace(raw))
			if err != nil || idx < 1 || idx > len(st.PoolNodes) {
				a.setNotice(true, "Некорректный номер узла.")
				return
			}
			resp, err := a.client.SelectNode(ctx, idx-1)
			if err != nil || !resp.OK {
				a.setNotice(true, "Ошибка выбора узла.")
				return
			}
			a.setNotice(false, "%s", resp.Message)
		case "2":
			fmt.Fprintln(a.out, "\n  → Идёт параллельный поиск свежих Tier-1 узлов...")
			ctx, cancel := context.WithTimeout(context.Background(), 28*time.Second)
			defer cancel()
			resp, err := a.client.RefreshPool(ctx)
			if err != nil {
				a.setNotice(true, "Ошибка обновления: %v", err)
				return
			}
			if !resp.OK {
				a.setNotice(true, "%s", resp.Error)
				return
			}
			a.setNotice(false, "%s", resp.Message)
		case "3":
			a.configureCustomProxy(st, daemonAlive)
		}
		return
	}

	fmt.Fprintln(a.out, "  "+ansiBold+"[1] AutoPool"+ansiReset+" "+ansiGreen+"(бесплатный автоподбор Tier-1 узлов)"+ansiReset)
	fmt.Fprintln(a.out, "  "+ansiBold+"[2] Свой прокси"+ansiReset+" (SOCKS5 / HTTP / HTTPS)")
	if st.UpstreamMasked != "" {
		fmt.Fprintf(a.out, "      Текущий сохранённый адрес: %s%s%s\n", ansiDim, st.UpstreamMasked, ansiReset)
	}
	fmt.Fprintln(a.out, "  "+ansiBold+"[0]"+ansiReset+" Назад")
	fmt.Fprint(a.out, "\nВаш выбор [0-2]: ")

	ch, err := a.readLine()
	if err != nil {
		return
	}
	switch strings.TrimSpace(ch) {
	case "1":
		a.applyMode(daemonAlive, "auto", "")
	case "2":
		a.configureCustomProxy(st, daemonAlive)
	}
}

func (a *App) configureCustomProxy(st *daemon.StatusResponse, daemonAlive bool) {
	fmt.Fprintln(a.out)
	if st.UpstreamMasked != "" {
		fmt.Fprintf(a.out, "  Текущий адрес: %s%s%s\n", ansiDim, st.UpstreamMasked, ansiReset)
	}
	fmt.Fprintln(a.out, "  Протокол: [1] SOCKS5   [2] HTTP   [3] HTTPS")
	fmt.Fprint(a.out, "  Выберите [1-3]: ")
	pChoice, err := a.readLine()
	if err != nil {
		return
	}
	var scheme string
	switch strings.TrimSpace(pChoice) {
	case "1":
		scheme = "socks5"
	case "2":
		scheme = "http"
	case "3":
		scheme = "https"
	default:
		a.setNotice(true, "Выбор протокола отменён.")
		return
	}

	fmt.Fprint(a.out, "  Адрес и порт (host:port): ")
	hostPort, err := a.readLine()
	if err != nil || strings.TrimSpace(hostPort) == "" {
		return
	}
	fmt.Fprint(a.out, "  Логин (Enter — без авторизации): ")
	user, _ := a.readLine()
	pass := ""
	if strings.TrimSpace(user) != "" {
		fmt.Fprint(a.out, "  Пароль: ")
		pass, _ = a.readLine()
	}

	built, err := config.BuildUpstreamURL(scheme, hostPort, user, pass)
	if err != nil {
		a.setNotice(true, "Ошибка формата адреса: %v", err)
		return
	}

	fmt.Fprintln(a.out, "  → Проверка доступности узла до usher.ttvnw.net:443...")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	res := proxy.TestUpstream(ctx, built, "usher.ttvnw.net:443", 7*time.Second)
	cancel()
	if !res.TunnelOK {
		a.setNotice(true, "Узел не ответил: %s", res.Error)
		return
	}
	a.applyMode(daemonAlive, "custom", built)
}

func (a *App) applyMode(daemonAlive bool, mode, upstream string) {
	if daemonAlive {
		ctx, cancel := context.WithTimeout(context.Background(), 28*time.Second)
		defer cancel()
		resp, err := a.client.SetMode(ctx, mode, upstream)
		if err != nil {
			a.setNotice(true, "Ошибка смены режима: %v", err)
			return
		}
		if !resp.OK {
			a.setNotice(true, "%s", resp.Error)
			return
		}
		a.setNotice(false, "Режим подключения обновлён.")
		return
	}
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		a.setNotice(true, "Ошибка чтения конфига: %v", err)
		return
	}
	cfg.Mode = mode
	if mode == "custom" {
		cfg.Upstream = upstream
	}
	if err := config.SaveConfig(a.cfgPath, cfg); err != nil {
		a.setNotice(true, "Ошибка сохранения конфига: %v", err)
		return
	}
	a.setNotice(false, "Режим сохранён (%s).", mode)
}

func (a *App) actionDiagnostics(st *daemon.StatusResponse, daemonAlive bool) {
	a.clearScreen()
	fmt.Fprintln(a.out, ansiCyan+ansiBold+"=== Диагностика Twitch и сети ==="+ansiReset)
	fmt.Fprintln(a.out, "  → Выполнение живой проверки качества манифеста и сетевых узлов...")

	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	localProxy := ""
	if st.Running {
		localProxy = st.ListenAddr
	}
	qRes := diagnostics.ProbeTwitchQuality(ctx, localProxy, st.Profile, 8*time.Second)
	rep := diagnostics.RunAll(ctx, cfg, st.Running, nil)

	a.clearScreen()
	fmt.Fprintln(a.out, ansiCyan+ansiBold+"=== Результаты диагностики Twitch ==="+ansiReset)
	fmt.Fprintf(a.out, "  Порт %s: ", rep.ListenAddr)
	if rep.OwnProxyRunning {
		fmt.Fprintln(a.out, ansiGreen+"занят tw-hls-proxy (активен)"+ansiReset)
	} else if rep.PortConflict {
		fmt.Fprintf(a.out, "%sЗАНЯТ другим процессом%s\n", ansiRed, ansiReset)
	} else {
		fmt.Fprintln(a.out, ansiGreen+"свободен"+ansiReset)
	}

	fmt.Fprintln(a.out)
	fmt.Fprintln(a.out, ansiBold+"  1. Живой тест качества HLS-манифеста (канал: "+qRes.Channel+"):"+ansiReset)
	if qRes.DirectErr != "" {
		fmt.Fprintf(a.out, "     • Напрямую (провайдер):  %sОШИБКА (%s)%s\n", ansiRed, qRes.DirectErr, ansiReset)
	} else {
		geoTag := "2K/4K разрешён"
		if qRes.DirectGeoBlock {
			geoTag = "2K/4K: AUTHZ_GEO"
		}
		fmt.Fprintf(a.out, "     • Напрямую (провайдер):  %s (%d мс, %s)\n", qRes.DirectTop, qRes.DirectRTT.Milliseconds(), geoTag)
	}
	if qRes.ProxyTested {
		if qRes.ProxyErr != "" {
			fmt.Fprintf(a.out, "     • Через tw-hls-proxy:    %sОШИБКА (%s)%s\n", ansiRed, qRes.ProxyErr, ansiReset)
		} else {
			geoTag := ansiGreen + "AUTHZ_GEO снят" + ansiReset
			if qRes.ProxyGeoBlock {
				geoTag = ansiDim + "режим 1080p Turbo (GQL напрямую)" + ansiReset
			}
			badge := ansiGreen + qRes.ProxyTop + ansiReset
			if qRes.Unlocked1080 {
				badge = ansiGreen + ansiBold + qRes.ProxyTop + " [1080p РАЗБЛОКИРОВАН]" + ansiReset
			}
			fmt.Fprintf(a.out, "     • Через tw-hls-proxy:    %s (%d мс, %s)\n", badge, qRes.ProxyRTT.Milliseconds(), geoTag)
		}
	} else {
		fmt.Fprintln(a.out, ansiDim+"     • Через tw-hls-proxy:    прокси выключен (включите [1] для сравнения)"+ansiReset)
	}

	fmt.Fprintln(a.out)
	fmt.Fprintln(a.out, ansiBold+"  2. Транспорт (TCP/443 HTTP/2 vs UDP/443 QUIC):"+ansiReset)
	for _, tr := range rep.Transports {
		tcpStr := ansiRed + "СБОЙ" + ansiReset
		if tr.TCP443OK {
			tcpStr = fmt.Sprintf("%sOK%s (%s, %d мс)", ansiGreen, ansiReset, tr.ALPN, tr.TCP443RTT.Milliseconds())
		}
		udpStr := ansiDim + "не используется" + ansiReset
		if tr.SupportsQUIC {
			if tr.UDP443OK {
				udpStr = fmt.Sprintf("%sOK%s (%d мс)", ansiGreen, ansiReset, tr.UDP443RTT.Milliseconds())
			} else {
				udpStr = ansiYellow + "нет ответа" + ansiReset
			}
		}
		fmt.Fprintf(a.out, "     • %-22s TCP/443: %-26s  QUIC: %s\n", tr.Domain, tcpStr, udpStr)
	}

	fmt.Fprintln(a.out)
	fmt.Fprintln(a.out, ansiBold+"  3. DNS (Системный vs DoH):"+ansiReset)
	for _, d := range rep.DNSResults {
		sysState := ansiGreen + "OK" + ansiReset
		if d.SystemErr != "" {
			sysState = ansiRed + "СБОЙ" + ansiReset
		}
		diff := ansiGreen + "совпадает" + ansiReset
		if d.IPMismatch {
			diff = ansiYellow + "разные CDN-узлы" + ansiReset
		}
		fmt.Fprintf(a.out, "     • %-22s DNS: %-12s (%d мс)   DoH: %d мс   [%s]\n",
			d.Domain, sysState, d.SystemTCPRTT.Milliseconds(), d.DoHTCPRTT.Milliseconds(), diff)
	}

	if len(rep.Issues) > 0 {
		fmt.Fprintln(a.out)
		fmt.Fprintln(a.out, ansiYellow+ansiBold+"  Обнаруженные сетевые проблемы:"+ansiReset)
		for _, iss := range rep.Issues {
			fmt.Fprintf(a.out, "     • %s\n", iss)
		}
	}

	fmt.Fprint(a.out, "\nНажмите Enter для возврата в меню...")
	_, _ = a.readLine()
}

func (a *App) actionStatsAndLogs(st *daemon.StatusResponse, daemonAlive bool) {
	a.clearScreen()
	fmt.Fprintln(a.out, ansiCyan+ansiBold+"=== Статистика сессии и логи ==="+ansiReset)

	s := st.Stats
	totalKB := float64(s.TotalBytes()) / 1024.0
	txKB := float64(s.BytesSent) / 1024.0
	rxKB := float64(s.BytesReceived) / 1024.0

	fmt.Fprintf(a.out, "  Запросов Control Plane:  %s%d%s (ошибок: %d, заблокировано вне белого списка: %d)\n",
		ansiWhite, s.RoutedRequests, ansiReset, s.FailedRequests, s.BlockedRequests)
	fmt.Fprintf(a.out, "  Трафик через прокси:     %s%.2f КБ%s (TX: %.2f КБ · RX: %.2f КБ · PAC: %d)\n",
		ansiGreen, totalKB, ansiReset, txKB, rxKB, s.PACFetches)
	fmt.Fprintf(a.out, "  Активные домены профиля: %s%s%s\n", ansiCyan, strings.Join(st.Patterns, ", "), ansiReset)

	if len(s.DomainHits) > 0 {
		fmt.Fprintln(a.out, "\n  "+ansiBold+"Счётчик обращений по доменам:"+ansiReset)
		for _, dh := range s.DomainHits {
			fmt.Fprintf(a.out, "     • %-28s %d\n", dh.Domain, dh.Hits)
		}
	}

	fmt.Fprintln(a.out, "\n  "+ansiBold+"Последние события лога (адреса прокси скрыты):"+ansiReset)
	if len(st.RecentLogs) == 0 {
		fmt.Fprintln(a.out, ansiDim+"     (пока пусто)"+ansiReset)
	} else {
		start := 0
		if len(st.RecentLogs) > 10 {
			start = len(st.RecentLogs) - 10
		}
		for _, line := range st.RecentLogs[start:] {
			fmt.Fprintf(a.out, "     %s%s%s\n", ansiDim, line, ansiReset)
		}
	}

	fmt.Fprintln(a.out)
	fmt.Fprintln(a.out, "  "+ansiBold+"[1]"+ansiReset+" Открыть полный файл лога в Блокноте ("+config.LogFileName+")")
	fmt.Fprintln(a.out, "  "+ansiBold+"[0]"+ansiReset+" Назад")
	fmt.Fprint(a.out, "\nВыбор [0-1]: ")
	ch, _ := a.readLine()
	if strings.TrimSpace(ch) == "1" {
		if st.LogPath != "" {
			if _, err := os.Stat(st.LogPath); os.IsNotExist(err) {
				_ = os.WriteFile(st.LogPath, []byte(""), 0o600)
			}
			_ = daemon.OpenLogFile(st.LogPath)
			a.setNotice(false, "Открыт файл логов %s.", config.LogFileName)
		}
	}
}

func (a *App) actionSettings(st *daemon.StatusResponse, daemonAlive bool) {
	a.clearScreen()
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		cfg = config.DefaultConfig()
	}
	fmt.Fprintln(a.out, ansiCyan+ansiBold+"=== Настройки и папка pool_configs ==="+ansiReset)
	fmt.Fprintf(a.out, "  Папка конфигов:       %s%s%s\n", ansiWhite, a.configDir, ansiReset)
	fmt.Fprintf(a.out, "  Локальный адрес:      %s%s%s\n", ansiWhite, cfg.ListenAddr, ansiReset)
	fmt.Fprintf(a.out, "  Вне белого списка:    %s%s%s (reject = строгий 403)\n", ansiWhite, cfg.NonWhitelistMode, ansiReset)
	fmt.Fprintf(a.out, "  PAC Fail-Open:        %v\n\n", cfg.PACFailOpen)

	fmt.Fprintln(a.out, "  "+ansiBold+"[1]"+ansiReset+" Открыть папку pool_configs в Проводнике")
	fmt.Fprintln(a.out, "  "+ansiBold+"[2]"+ansiReset+" Сменить локальный порт (по умолчанию 1085)")
	fmt.Fprintln(a.out, "  "+ansiBold+"[3]"+ansiReset+" Переключить строгий белый список (reject ↔ direct)")
	fmt.Fprintln(a.out, "  "+ansiBold+"[0]"+ansiReset+" Назад")
	fmt.Fprint(a.out, "\nВыбор [0-3]: ")

	ch, _ := a.readLine()
	switch strings.TrimSpace(ch) {
	case "1":
		_ = daemon.OpenFolder(a.configDir)
		a.setNotice(false, "Открыта папка pool_configs.")
	case "2":
		fmt.Fprint(a.out, "  Новый локальный порт (1024-65535): ")
		raw, _ := a.readLine()
		p, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || p < 1024 || p > 65535 {
			a.setNotice(true, "Некорректный порт.")
			return
		}
		addr := fmt.Sprintf("127.0.0.1:%d", p)
		a.applySettings(daemonAlive, daemon.SetSettingsRequest{ListenAddr: addr})
	case "3":
		nextMode := "direct"
		if cfg.NonWhitelistMode == "direct" {
			nextMode = "reject"
		}
		a.applySettings(daemonAlive, daemon.SetSettingsRequest{NonWhitelistMode: nextMode})
	}
}

func (a *App) applySettings(daemonAlive bool, req daemon.SetSettingsRequest) {
	if daemonAlive {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		resp, err := a.client.SetSettings(ctx, req)
		if err != nil || !resp.OK {
			a.setNotice(true, "Ошибка сохранения настроек.")
			return
		}
		a.setNotice(false, "Настройки обновлены.")
		return
	}
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		a.setNotice(true, "Ошибка чтения конфига.")
		return
	}
	if req.ListenAddr != "" {
		cfg.ListenAddr = req.ListenAddr
	}
	if req.NonWhitelistMode != "" {
		cfg.NonWhitelistMode = req.NonWhitelistMode
	}
	if err := config.SaveConfig(a.cfgPath, cfg); err != nil {
		a.setNotice(true, "Ошибка сохранения конфига: %v", err)
		return
	}
	a.setNotice(false, "Настройки сохранены.")
}

func (a *App) actionEmergencyReset(daemonAlive bool) {
	if daemonAlive {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := a.client.EmergencyReset(ctx)
		if err == nil && resp.OK {
			a.setNotice(false, "%s", resp.Message)
			return
		}
	}
	mgr := sysproxy.NewManager(filepath.Join(a.configDir, config.StateFileName))
	if err := mgr.EmergencyReset(); err != nil {
		a.setNotice(true, "Ошибка сброса прокси Windows: %v", err)
		return
	}
	a.setNotice(false, "Системные настройки прокси Windows сброшены в DIRECT.")
}

func (a *App) actionMinimizeToTray(daemonAlive bool) {
	if !daemonAlive {
		_ = a.client.EnsureRunning(a.exePath)
	}
	fmt.Fprintln(a.out, ansiGreen+"Окно консоли закрывается — tw-hls-proxy продолжает работать в трее у часов."+ansiReset)
}

func (a *App) actionFullExit(daemonAlive bool) {
	if daemonAlive {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = a.client.Shutdown(ctx)
		time.Sleep(250 * time.Millisecond)
	}
	fmt.Fprintln(a.out, ansiGreen+"tw-hls-proxy полностью остановлен. Настройки Windows восстановлены."+ansiReset)
}

func (a *App) readLine() (string, error) {
	line, err := a.in.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	line = strings.TrimPrefix(line, "\ufeff")
	return strings.TrimRight(line, "\r\n"), nil
}
