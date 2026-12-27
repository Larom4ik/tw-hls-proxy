package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"tw-hls-proxy/internal/config"
	"tw-hls-proxy/internal/daemon"
	"tw-hls-proxy/internal/sysproxy"
	"tw-hls-proxy/internal/tray"
	"tw-hls-proxy/internal/tui"
)

const appVersion = "2.0.0"

func main() {
	// Tune Go runtime for ultra-low memory and CPU footprint in background tray operation.
	debug.SetMemoryLimit(16 << 20) // 16 MiB soft cap
	debug.SetGCPercent(25)
	runtime.GOMAXPROCS(2)

	showVersion := flag.Bool("version", false, "Показать версию tw-hls-proxy и выйти")
	resetProxy := flag.Bool("reset-proxy", false, "Аварийно сбросить системный прокси Windows в DIRECT и выйти")
	runDaemon := flag.Bool("daemon", false, "Запустить фоновый Трей-демон без окна консоли")
	runTray := flag.Bool("tray", false, "Запустить прокси сразу в системном трее и выйти")
	_ = flag.Bool("console", false, "Открыть консольное меню управления")
	flag.Parse()

	if *showVersion {
		fmt.Printf("tw-hls-proxy v%s\n", appVersion)
		return
	}

	baseDir := config.ResolveBaseDir()
	exePath, _ := os.Executable()

	if *resetProxy {
		_ = config.MigrateLegacyFiles(baseDir)
		mgr := sysproxy.NewManager(filepath.Join(config.ConfigDir(baseDir), config.StateFileName))
		if err := mgr.EmergencyReset(); err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка сброса системного прокси: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("Системные настройки прокси Windows сброшены в DIRECT.")
		return
	}

	if *runDaemon {
		runBackgroundTrayDaemon(baseDir, exePath)
		return
	}

	if *runTray {
		_ = config.MigrateLegacyFiles(baseDir)
		cfgDir := config.ConfigDir(baseDir)
		_ = config.EnsureFiles(cfgDir)
		cli := daemon.NewClient(cfgDir)
		if err := cli.EnsureRunning(exePath); err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка запуска в трее: %v\n", err)
			os.Exit(1)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, _ = cli.Start(ctx)
		cancel()
		return
	}

	// Default interactive Console UI mode (connected to background Tray Daemon).
	sysproxy.ConfigureConsole()
	app, err := tui.NewApp(appVersion, baseDir, exePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка инициализации tw-hls-proxy: %v\n", err)
		os.Exit(1)
	}
	app.Run()
}

func runBackgroundTrayDaemon(baseDir, exePath string) {
	// Prevent duplicate daemon instances: if one is already alive, exit silently.
	_ = config.MigrateLegacyFiles(baseDir)
	cfgDir := config.ConfigDir(baseDir)
	if daemon.NewClient(cfgDir).Alive() {
		return
	}

	ctrl, err := daemon.NewController(appVersion, baseDir)
	if err != nil {
		os.Exit(1)
	}

	trayApp := tray.New(ctrl, exePath)
	ctrl.SetHooks(
		func() { trayApp.NotifyUpdate() },
		func() { trayApp.RequestQuit() },
	)

	if err := ctrl.StartControlServer(); err != nil {
		os.Exit(1)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		ctrl.Shutdown()
	}()
	sysproxy.InstallConsoleCtrlHandler(func() {
		ctrl.Shutdown()
	})

	defer ctrl.Shutdown()
	_ = trayApp.Run()
}
