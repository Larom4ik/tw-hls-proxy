//go:build !windows

package daemon

import "os/exec"

// SpawnDaemon launches the binary in background daemon mode on non-Windows platforms.
func SpawnDaemon(exePath string) error {
	return exec.Command(exePath, "--daemon").Start()
}

// OpenConsole is a no-op stub on non-Windows platforms.
func OpenConsole(exePath string) error {
	return nil
}

// OpenLogFile is a no-op stub on non-Windows platforms.
func OpenLogFile(path string) error {
	return nil
}

// OpenFolder is a no-op stub on non-Windows platforms.
func OpenFolder(path string) error {
	return nil
}
