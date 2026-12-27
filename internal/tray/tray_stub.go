//go:build !windows

package tray

import (
	"tw-hls-proxy/internal/daemon"
)

// App is a non-Windows stub allowing cross-platform builds and unit tests.
type App struct {
	ctrl *daemon.Controller
	done chan struct{}
}

func New(ctrl *daemon.Controller, exePath string) *App {
	return &App{ctrl: ctrl, done: make(chan struct{})}
}

func (a *App) NotifyUpdate() {}

func (a *App) RequestQuit() {
	select {
	case <-a.done:
	default:
		close(a.done)
	}
}

func (a *App) Run() error {
	<-a.done
	return nil
}
