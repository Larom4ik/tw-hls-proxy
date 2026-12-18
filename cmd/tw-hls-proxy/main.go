package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"tw-hls-proxy/internal/config"
	"tw-hls-proxy/internal/sysproxy"
	"tw-hls-proxy/internal/tui"
)

const appVersion = "1.1.0"

func main() {
	sysproxy.ConfigureConsole()

	showVersion := flag.Bool("version", false, "Показать версию tw-hls-proxy и выйти")
	resetProxy := flag.Bool("reset-proxy", false, "Аварийно сбросить системный прокси Windows в DIRECT и выйти")
	flag.Parse()

	if *showVersion {
		fmt.Printf("tw-hls-proxy v%s\n", appVersion)
		return
	}

	baseDir := config.ResolveBaseDir()

	if *resetProxy {
		mgr := sysproxy.NewManager(baseDir + string(os.PathSeparator) + config.StateFileName)
		if err := mgr.EmergencyReset(); err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка сброса системного прокси: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("Системные настройки прокси Windows сброшены в DIRECT.")
		return
	}

	app, err := tui.NewApp(appVersion, baseDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка инициализации tw-hls-proxy: %v\n", err)
		os.Exit(1)
	}

	var cleanupOnce sync.Once
	safeCleanup := func() {
		cleanupOnce.Do(func() {
			app.Shutdown()
		})
	}
	defer safeCleanup()

	// Windows-specific console close handler (handles clicking window [X], logoff, shutdown, Ctrl+C).
	sysproxy.InstallConsoleCtrlHandler(safeCleanup)

	// Cross-platform OS signal handler (SIGINT / SIGTERM).
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		safeCleanup()
		os.Exit(0)
	}()

	app.Run()
}
