//go:build windows

package sysproxy

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	internetSettingsKeyPath = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`
	autoConfigURLValueName  = "AutoConfigURL"
	proxyEnableValueName    = "ProxyEnable"

	internetOptionRefresh         = 37
	internetOptionSettingsChanged = 39

	ctrlCEvent        = 0
	ctrlBreakEvent    = 1
	ctrlCloseEvent    = 2
	ctrlLogoffEvent   = 5
	ctrlShutdownEvent = 6
)

var (
	modWininet            = windows.NewLazySystemDLL("wininet.dll")
	procInternetSetOption = modWininet.NewProc("InternetSetOptionW")

	modKernel32                   = windows.NewLazySystemDLL("kernel32.dll")
	procSetConsoleCtrlHandler     = modKernel32.NewProc("SetConsoleCtrlHandler")
	procSetConsoleOutputCP        = modKernel32.NewProc("SetConsoleOutputCP")
	procSetConsoleCP              = modKernel32.NewProc("SetConsoleCP")
	procFillConsoleOutputCharW    = modKernel32.NewProc("FillConsoleOutputCharacterW")
	procFillConsoleOutputAttr     = modKernel32.NewProc("FillConsoleOutputAttribute")
)

// CurrentAutoConfigURL reads the current HKCU AutoConfigURL value.
func (m *Manager) CurrentAutoConfigURL() (string, bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, internetSettingsKeyPath, registry.QUERY_VALUE)
	if err != nil {
		return "", false, fmt.Errorf("не удалось открыть ключ реестра Internet Settings: %w", err)
	}
	defer k.Close()

	val, _, err := k.GetStringValue(autoConfigURLValueName)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	return val, true, nil
}

// Enable backs up the current AutoConfigURL to state.json, writes pacURL, and notifies WinInet.
func (m *Manager) Enable(pacURL string) error {
	existingState, _ := m.LoadState()

	var state BackupState
	if existingState != nil && existingState.Active {
		// Preserve original user AutoConfigURL from the first activation.
		state = *existingState
		state.PACURL = pacURL
		state.UpdatedAt = time.Now()
	} else {
		curVal, existed, err := m.CurrentAutoConfigURL()
		if err != nil {
			return err
		}
		if existed && IsOwnPACURL(curVal) {
			// Do not treat a leftover tw-hls-proxy PAC URL as the user's original setting.
			existed = false
			curVal = ""
		}
		state = BackupState{
			Active:                true,
			PACURL:                pacURL,
			HadAutoConfigURL:      existed,
			PreviousAutoConfigURL: curVal,
			UpdatedAt:             time.Now(),
		}
	}

	if err := m.saveState(state); err != nil {
		return fmt.Errorf("не удалось сохранить резервную копию %s: %w", m.statePath, err)
	}

	k, err := registry.OpenKey(registry.CURRENT_USER, internetSettingsKeyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("не удалось открыть реестр для записи: %w", err)
	}
	if err := k.SetStringValue(autoConfigURLValueName, pacURL); err != nil {
		_ = k.Close()
		return fmt.Errorf("не удалось записать AutoConfigURL: %w", err)
	}
	_ = k.Close()

	notifyWinInetSettingsChanged()
	return nil
}

// Disable restores the previously backed-up AutoConfigURL (or deletes it if none existed) and notifies WinInet.
func (m *Manager) Disable() error {
	state, err := m.LoadState()
	if err != nil {
		// If state.json is corrupted, still perform safe cleanup of own PAC URL.
		state = nil
	}

	k, err := registry.OpenKey(registry.CURRENT_USER, internetSettingsKeyPath, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("не удалось открыть ключ реестра Internet Settings: %w", err)
	}
	defer k.Close()

	if state != nil && state.HadAutoConfigURL && state.PreviousAutoConfigURL != "" && !IsOwnPACURL(state.PreviousAutoConfigURL) {
		if err := k.SetStringValue(autoConfigURLValueName, state.PreviousAutoConfigURL); err != nil {
			return fmt.Errorf("не удалось восстановить прежний AutoConfigURL: %w", err)
		}
	} else {
		curVal, _, readErr := k.GetStringValue(autoConfigURLValueName)
		if readErr == nil {
			// Delete only if it's our own PAC or we have an active state backup.
			if state != nil || IsOwnPACURL(curVal) {
				if delErr := k.DeleteValue(autoConfigURLValueName); delErr != nil && !errors.Is(delErr, registry.ErrNotExist) {
					return fmt.Errorf("не удалось удалить AutoConfigURL: %w", delErr)
				}
			}
		}
	}

	notifyWinInetSettingsChanged()
	m.removeState()
	return nil
}

// EmergencyReset forcefully clears AutoConfigURL and sets ProxyEnable=0 (DIRECT) and notifies WinInet.
func (m *Manager) EmergencyReset() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, internetSettingsKeyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("не удалось открыть ключ реестра Internet Settings: %w", err)
	}
	defer k.Close()

	if err := k.DeleteValue(autoConfigURLValueName); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("не удалось удалить AutoConfigURL: %w", err)
	}
	if err := k.SetDWordValue(proxyEnableValueName, 0); err != nil {
		return fmt.Errorf("не удалось сбросить ProxyEnable: %w", err)
	}

	notifyWinInetSettingsChanged()
	m.removeState()
	return nil
}

func notifyWinInetSettingsChanged() {
	_, _, _ = procInternetSetOption.Call(0, internetOptionSettingsChanged, 0, 0)
	_, _, _ = procInternetSetOption.Call(0, internetOptionRefresh, 0, 0)
}

var (
	ctrlHandlerOnce sync.Once
	ctrlCallbackPtr uintptr
)

// InstallConsoleCtrlHandler registers a Windows SetConsoleCtrlHandler callback so closing
// the console window ([X]), Ctrl+C, logoff, or shutdown ALWAYS runs cleanup synchronously.
func InstallConsoleCtrlHandler(onClose func()) {
	if onClose == nil {
		return
	}
	ctrlHandlerOnce.Do(func() {
		var runOnce sync.Once
		cb := syscall.NewCallback(func(ctrlType uintptr) uintptr {
			switch ctrlType {
			case ctrlCEvent, ctrlBreakEvent, ctrlCloseEvent, ctrlLogoffEvent, ctrlShutdownEvent:
				runOnce.Do(onClose)
				return 0 // Allow default termination immediately after cleanup completes.
			}
			return 0
		})
		ctrlCallbackPtr = cb
		_, _, _ = procSetConsoleCtrlHandler.Call(ctrlCallbackPtr, 1)
	})
}

// ConfigureConsole enables UTF-8 codepage and ANSI Virtual Terminal processing on Windows.
func ConfigureConsole() {
	_, _, _ = procSetConsoleOutputCP.Call(65001)
	_, _, _ = procSetConsoleCP.Call(65001)

	hOut, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
	if err == nil && hOut != 0 && hOut != windows.InvalidHandle {
		var mode uint32
		if windows.GetConsoleMode(hOut, &mode) == nil {
			_ = windows.SetConsoleMode(hOut, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
		}
	}
}

// OpenFolder opens the specified directory in Windows Explorer.
func OpenFolder(path string) error {
	return exec.Command("explorer.exe", path).Start()
}

// ClearConsole wipes the entire Windows console buffer and resets the cursor to (0, 0)
// so screens refresh in-place without accumulating scrollback history.
func ClearConsole() {
	hOut, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
	if err == nil && hOut != 0 && hOut != windows.InvalidHandle {
		var info windows.ConsoleScreenBufferInfo
		if windows.GetConsoleScreenBufferInfo(hOut, &info) == nil {
			cells := uint32(info.Size.X) * uint32(info.Size.Y)
			var written uint32
			origin := uintptr(0) // COORD{X: 0, Y: 0} packed into uintptr
			_, _, _ = procFillConsoleOutputCharW.Call(
				uintptr(hOut),
				uintptr(' '),
				uintptr(cells),
				origin,
				uintptr(unsafe.Pointer(&written)),
			)
			_, _, _ = procFillConsoleOutputAttr.Call(
				uintptr(hOut),
				uintptr(info.Attributes),
				uintptr(cells),
				origin,
				uintptr(unsafe.Pointer(&written)),
			)
			_ = windows.SetConsoleCursorPosition(hOut, windows.Coord{X: 0, Y: 0})
		}
	}
	// Also emit ANSI scrollback + screen clear for Windows Terminal / VT terminals.
	_, _ = os.Stdout.WriteString("\x1b[3J\x1b[2J\x1b[H")
}
