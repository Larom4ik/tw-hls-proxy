//go:build windows

package daemon

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// SpawnDaemon launches the same binary in detached background tray mode (--daemon)
// with no console window, so closing the user's console never interrupts the proxy.
func SpawnDaemon(exePath string) error {
	cmd := exec.Command(exePath, "--daemon")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW | windows.DETACHED_PROCESS,
	}
	return cmd.Start()
}

// OpenConsole launches the interactive console UI attached to the running daemon.
func OpenConsole(exePath string) error {
	cmd := exec.Command(exePath, "--console")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_CONSOLE,
	}
	return cmd.Start()
}

// OpenLogFile opens the privacy-safe log file in Notepad.
func OpenLogFile(path string) error {
	cmd := exec.Command("notepad.exe", path)
	return cmd.Start()
}

// OpenFolder opens a folder in Windows Explorer.
func OpenFolder(path string) error {
	cmd := exec.Command("explorer.exe", path)
	return cmd.Start()
}
