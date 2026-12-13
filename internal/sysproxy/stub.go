//go:build !windows

package sysproxy

import (
	"errors"
	"os"
)

var errWindowsOnly = errors.New("управление системным прокси поддерживается только в Windows")

func (m *Manager) CurrentAutoConfigURL() (string, bool, error) {
	return "", false, errWindowsOnly
}

func (m *Manager) Enable(pacURL string) error {
	return errWindowsOnly
}

func (m *Manager) Disable() error {
	m.removeState()
	return nil
}

func (m *Manager) EmergencyReset() error {
	m.removeState()
	return nil
}

func InstallConsoleCtrlHandler(onClose func()) {}

func ConfigureConsole() {}

func OpenFolder(path string) error {
	return errWindowsOnly
}

func ClearConsole() {
	_, _ = os.Stdout.WriteString("\x1b[3J\x1b[2J\x1b[H")
}
