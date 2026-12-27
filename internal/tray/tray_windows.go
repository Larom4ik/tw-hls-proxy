//go:build windows

package tray

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"tw-hls-proxy/internal/config"
	"tw-hls-proxy/internal/daemon"
)

const (
	wmUser           = 0x0400
	wmTrayIcon       = wmUser + 1
	wmUpdateTray     = wmUser + 2
	wmQuitTray       = wmUser + 3
	wmCommand        = 0x0111
	wmDestroy        = 0x0002
	wmNull           = 0x0000
	wmQueryEndSess   = 0x0011
	wmEndSession     = 0x0016
	wmRButtonUp      = 0x0205
	wmLButtonDblClk  = 0x0203
	nimAdd           = 0x00000000
	nimModify        = 0x00000001
	nimDelete        = 0x00000002
	nifMessage       = 0x00000001
	nifIcon          = 0x00000002
	nifTip           = 0x00000004
	mfString         = 0x00000000
	mfGrayed         = 0x00000001
	mfChecked        = 0x00000008
	mfSeparator      = 0x00000800
	tpmLeftAlign     = 0x0000
	tpmBottomAlign   = 0x0020
	tpmRightButton   = 0x0002
	dibRGBColors     = 0
	biRGB            = 0
	trayIconUID      = 1
)

const (
	cmdStatusHeader = 1001
	cmdToggleRun    = 1002
	cmdProfile1080  = 1003
	cmdProfileFull  = 1004
	cmdRotateNode   = 1005
	cmdOpenConsole  = 1006
	cmdOpenLogs     = 1007
	cmdOpenFolder   = 1008
	cmdQuit         = 1009
)

var (
	modUser32   = windows.NewLazySystemDLL("user32.dll")
	modShell32  = windows.NewLazySystemDLL("shell32.dll")
	modKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	modGdi32    = windows.NewLazySystemDLL("gdi32.dll")

	procRegisterClassExW     = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW      = modUser32.NewProc("CreateWindowExW")
	procDefWindowProcW       = modUser32.NewProc("DefWindowProcW")
	procDestroyWindow        = modUser32.NewProc("DestroyWindow")
	procGetMessageW          = modUser32.NewProc("GetMessageW")
	procTranslateMessage     = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW     = modUser32.NewProc("DispatchMessageW")
	procPostMessageW         = modUser32.NewProc("PostMessageW")
	procPostQuitMessage      = modUser32.NewProc("PostQuitMessage")
	procCreatePopupMenu      = modUser32.NewProc("CreatePopupMenu")
	procAppendMenuW          = modUser32.NewProc("AppendMenuW")
	procDestroyMenu          = modUser32.NewProc("DestroyMenu")
	procTrackPopupMenuEx     = modUser32.NewProc("TrackPopupMenuEx")
	procSetForegroundWindow  = modUser32.NewProc("SetForegroundWindow")
	procGetCursorPos         = modUser32.NewProc("GetCursorPos")
	procRegisterWindowMsgW   = modUser32.NewProc("RegisterWindowMessageW")
	procCreateIconIndirect   = modUser32.NewProc("CreateIconIndirect")
	procDestroyIcon          = modUser32.NewProc("DestroyIcon")
	procShellNotifyIconW     = modShell32.NewProc("Shell_NotifyIconW")
	procGetModuleHandleW     = modKernel32.NewProc("GetModuleHandleW")
	procCreateDIBSection     = modGdi32.NewProc("CreateDIBSection")
	procCreateBitmap         = modGdi32.NewProc("CreateBitmap")
	procDeleteObject         = modGdi32.NewProc("DeleteObject")
)

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     windows.Handle
	HIcon         windows.Handle
	HCursor       windows.Handle
	HbrBackground windows.Handle
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       windows.Handle
}

type point struct {
	X int32
	Y int32
}

type msg struct {
	HWnd     windows.Handle
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       point
	LPrivate uint32
}

type notifyIconDataW struct {
	CbSize           uint32
	HWnd             windows.Handle
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            windows.Handle
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     windows.Handle
}

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type bitmapInfo struct {
	BmiHeader bitmapInfoHeader
	BmiColors [1]uint32
}

type iconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  windows.Handle
	HbmColor windows.Handle
}

// App manages the native Win32 system tray icon and context menu for the background daemon.
type App struct {
	ctrl    *daemon.Controller
	exePath string

	mu          sync.Mutex
	hwnd        windows.Handle
	iconActive  windows.Handle
	iconPaused  windows.Handle
	taskbarMsg  uint32
	closed      bool
}

var (
	activeTrayMu sync.Mutex
	activeTray   *App
)

func New(ctrl *daemon.Controller, exePath string) *App {
	return &App{
		ctrl:    ctrl,
		exePath: exePath,
	}
}

func (a *App) NotifyUpdate() {
	a.mu.Lock()
	hwnd := a.hwnd
	closed := a.closed
	a.mu.Unlock()
	if hwnd != 0 && !closed {
		_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmUpdateTray, 0, 0)
	}
}

func (a *App) RequestQuit() {
	a.mu.Lock()
	hwnd := a.hwnd
	closed := a.closed
	a.mu.Unlock()
	if hwnd != 0 && !closed {
		_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmQuitTray, 0, 0)
	}
}

// Run creates the hidden message window, registers the tray icon, and runs the Win32 loop until exit.
func (a *App) Run() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	activeTrayMu.Lock()
	activeTray = a
	activeTrayMu.Unlock()
	defer func() {
		activeTrayMu.Lock()
		if activeTray == a {
			activeTray = nil
		}
		activeTrayMu.Unlock()
	}()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := windows.UTF16PtrFromString("TwHlsProxyTrayWindowClass")
	winTitle, _ := windows.UTF16PtrFromString("tw-hls-proxy")

	tbName, _ := windows.UTF16PtrFromString("TaskbarCreated")
	tbMsg, _, _ := procRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(tbName)))
	a.taskbarMsg = uint32(tbMsg)

	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   syscall.NewCallback(trayWndProc),
		HInstance:     windows.Handle(hInst),
		LpszClassName: className,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwndRaw, _, err := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(winTitle)),
		0,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwndRaw == 0 {
		return fmt.Errorf("CreateWindowExW failed: %w", err)
	}

	a.iconActive = createStatusIcon(true)
	a.iconPaused = createStatusIcon(false)

	a.mu.Lock()
	a.hwnd = windows.Handle(hwndRaw)
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		a.closed = true
		h := a.hwnd
		a.hwnd = 0
		a.mu.Unlock()

		a.removeIcon(h)
		if a.iconActive != 0 {
			_, _, _ = procDestroyIcon.Call(uintptr(a.iconActive))
		}
		if a.iconPaused != 0 {
			_, _, _ = procDestroyIcon.Call(uintptr(a.iconPaused))
		}
		if h != 0 {
			_, _, _ = procDestroyWindow.Call(uintptr(h))
		}
	}()

	a.addOrUpdateIcon(nimAdd)

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}

func trayWndProc(hwnd windows.Handle, message uint32, wParam, lParam uintptr) uintptr {
	activeTrayMu.Lock()
	app := activeTray
	activeTrayMu.Unlock()

	if app == nil {
		r, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(message), wParam, lParam)
		return r
	}

	if app.taskbarMsg != 0 && message == app.taskbarMsg {
		app.addOrUpdateIcon(nimAdd)
		return 0
	}

	switch message {
	case wmTrayIcon:
		switch uint32(lParam) {
		case wmRButtonUp:
			app.showContextMenu(hwnd)
		case wmLButtonDblClk:
			_ = daemon.OpenConsole(app.exePath)
		}
		return 0
	case wmUpdateTray:
		app.addOrUpdateIcon(nimModify)
		return 0
	case wmQuitTray:
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	case wmCommand:
		app.handleMenuCommand(uint32(wParam & 0xffff))
		return 0
	case wmQueryEndSess:
		// Windows is shutting down or logging off: immediately restore PAC settings.
		_ = app.ctrl.PauseProxy()
		return 1
	case wmEndSession:
		if wParam != 0 {
			app.ctrl.Shutdown()
		}
		return 0
	case wmDestroy:
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(message), wParam, lParam)
	return r
}

func (a *App) addOrUpdateIcon(action uint32) {
	a.mu.Lock()
	hwnd := a.hwnd
	iconAct := a.iconActive
	iconPau := a.iconPaused
	a.mu.Unlock()
	if hwnd == 0 {
		return
	}

	st := a.ctrl.Status()
	icon := iconPau
	tip := "tw-hls-proxy — На паузе"
	if st.Running {
		icon = iconAct
		kb := float64(st.Stats.TotalBytes()) / 1024.0
		if st.ActiveNode != "" && st.ActiveRTTMs > 0 {
			tip = fmt.Sprintf("tw-hls-proxy — ВКЛ (%s) · %s · %d мс · %.1f КБ", st.ProfileLabel, st.ActiveNode, st.ActiveRTTMs, kb)
		} else {
			tip = fmt.Sprintf("tw-hls-proxy — ВКЛ (%s) · %.1f КБ", st.ProfileLabel, kb)
		}
	}

	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = hwnd
	nid.UID = trayIconUID
	nid.UFlags = nifMessage | nifIcon | nifTip
	nid.UCallbackMessage = wmTrayIcon
	nid.HIcon = icon
	copyUTF16(nid.SzTip[:], tip)

	_, _, _ = procShellNotifyIconW.Call(uintptr(action), uintptr(unsafe.Pointer(&nid)))
}

func (a *App) removeIcon(hwnd windows.Handle) {
	if hwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = hwnd
	nid.UID = trayIconUID
	_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
}

func (a *App) showContextMenu(hwnd windows.Handle) {
	hMenuRaw, _, _ := procCreatePopupMenu.Call()
	if hMenuRaw == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenuRaw)

	st := a.ctrl.Status()
	kb := float64(st.Stats.TotalBytes()) / 1024.0

	header := fmt.Sprintf("○ На паузе · %s", st.ProfileLabel)
	toggleLabel := "Запустить прокси"
	if st.Running {
		if st.ActiveNode != "" && st.ActiveRTTMs > 0 {
			header = fmt.Sprintf("● Активен · %s · %s (%d мс) · %.1f КБ", st.ProfileLabel, st.ActiveNode, st.ActiveRTTMs, kb)
		} else {
			header = fmt.Sprintf("● Активен · %s · %.1f КБ", st.ProfileLabel, kb)
		}
		toggleLabel = "Поставить на паузу (отключить)"
	}

	appendMenuItem(hMenuRaw, mfString|mfGrayed, cmdStatusHeader, header)
	appendMenuSep(hMenuRaw)
	appendMenuItem(hMenuRaw, mfString, cmdToggleRun, toggleLabel)
	appendMenuSep(hMenuRaw)

	flags1080 := uint32(mfString)
	flagsFull := uint32(mfString)
	if st.Profile == config.ProfileFull {
		flagsFull |= mfChecked
	} else {
		flags1080 |= mfChecked
	}
	appendMenuItem(hMenuRaw, flags1080, cmdProfile1080, "Профиль: 1080p Turbo (быстрый UI)")
	appendMenuItem(hMenuRaw, flagsFull, cmdProfileFull, "Профиль: 2K / 4K Full (1440p/4K)")

	if st.Running && st.Mode == "auto" {
		appendMenuItem(hMenuRaw, mfString, cmdRotateNode, "Сменить узел (AutoPool)")
	}
	appendMenuSep(hMenuRaw)
	appendMenuItem(hMenuRaw, mfString, cmdOpenConsole, "Открыть консоль настроек")
	appendMenuItem(hMenuRaw, mfString, cmdOpenLogs, "Открыть логи")
	appendMenuItem(hMenuRaw, mfString, cmdOpenFolder, "Открыть папку pool_configs")
	appendMenuSep(hMenuRaw)
	appendMenuItem(hMenuRaw, mfString, cmdQuit, "Полный выход")

	var pt point
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(uintptr(hwnd))
	_, _, _ = procTrackPopupMenuEx.Call(
		hMenuRaw,
		tpmLeftAlign|tpmBottomAlign|tpmRightButton,
		uintptr(pt.X),
		uintptr(pt.Y),
		uintptr(hwnd),
		0,
	)
	_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmNull, 0, 0)
}

func (a *App) handleMenuCommand(id uint32) {
	switch id {
	case cmdToggleRun:
		st := a.ctrl.Status()
		if st.Running {
			go func() {
				_ = a.ctrl.PauseProxy()
			}()
		} else {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 28*time.Second)
				defer cancel()
				_ = a.ctrl.StartProxy(ctx)
			}()
		}
	case cmdProfile1080:
		go func() {
			_ = a.ctrl.SetProfile(config.ProfileTurbo)
		}()
	case cmdProfileFull:
		go func() {
			_ = a.ctrl.SetProfile(config.ProfileFull)
		}()
	case cmdRotateNode:
		go func() {
			_, _ = a.ctrl.RotateNode()
		}()
	case cmdOpenConsole:
		_ = daemon.OpenConsole(a.exePath)
	case cmdOpenLogs:
		st := a.ctrl.Status()
		if st.LogPath != "" {
			_ = daemon.OpenLogFile(st.LogPath)
		}
	case cmdOpenFolder:
		st := a.ctrl.Status()
		if st.ConfigDir != "" {
			_ = daemon.OpenFolder(st.ConfigDir)
		}
	case cmdQuit:
		go func() {
			a.ctrl.Shutdown()
		}()
	}
}

func appendMenuItem(hMenu uintptr, flags, id uint32, text string) {
	p, _ := windows.UTF16PtrFromString(text)
	_, _, _ = procAppendMenuW.Call(hMenu, uintptr(flags), uintptr(id), uintptr(unsafe.Pointer(p)))
}

func appendMenuSep(hMenu uintptr) {
	_, _, _ = procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
}

func copyUTF16(dst []uint16, s string) {
	u, err := windows.UTF16FromString(s)
	if err != nil {
		return
	}
	n := len(dst) - 1
	if len(u)-1 < n {
		n = len(u) - 1
	}
	copy(dst[:n], u[:n])
	dst[n] = 0
}

// createStatusIcon builds a crisp 16x16 32-bit ARGB tray icon directly in memory (zero external files).
// Active = rich violet rounded badge with bright green status core; Paused = clean slate gray with pause bars.
func createStatusIcon(active bool) windows.Handle {
	const size = 16
	bi := bitmapInfo{
		BmiHeader: bitmapInfoHeader{
			BiSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
			BiWidth:       size,
			BiHeight:      -size, // top-down DIB
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: biRGB,
		},
	}

	var bits unsafe.Pointer
	hColor, _, _ := procCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bi)), dibRGBColors, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hColor == 0 || bits == nil {
		return 0
	}
	defer procDeleteObject.Call(hColor)

	pixels := unsafe.Slice((*uint32)(bits), size*size)

	// Colors in 0xAARRGGBB format (Win32 BGRA in little-endian uint32).
	bgColor := uint32(0xFF5B6472)     // slate gray (paused)
	borderColor := uint32(0xFF3A424E) // darker slate border
	glyphColor := uint32(0xFFF1F5F9)  // crisp off-white pause bars
	if active {
		bgColor = uint32(0xFF7C3AED)     // violet badge
		borderColor = uint32(0xFF4C1D95) // deep violet border
		glyphColor = uint32(0xFF22C55E)  // bright emerald active indicator
	}

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			// Rounded 16x16 badge (cut 2px corners)
			corner := (x <= 1 || x >= size-2) && (y <= 1 || y >= size-2)
			if corner {
				pixels[y*size+x] = 0x00000000
				continue
			}
			isBorder := x == 0 || x == size-1 || y == 0 || y == size-1 ||
				((x == 1 || x == size-2) && (y == 2 || y == size-3)) ||
				((y == 1 || y == size-2) && (x == 2 || x == size-3))
			col := bgColor
			if isBorder {
				col = borderColor
			}

			if active {
				// Crisp emerald center dot + subtle white inner play triangle accent
				dx := float64(x) - 7.5
				dy := float64(y) - 7.5
				if dx*dx+dy*dy <= 14.5 {
					col = glyphColor
				}
				if dx*dx+dy*dy <= 4.0 {
					col = 0xFFFFFFFF
				}
			} else {
				// Two clean vertical pause bars
				if y >= 4 && y <= 11 && ((x >= 5 && x <= 6) || (x >= 9 && x <= 10)) {
					col = glyphColor
				}
			}
			pixels[y*size+x] = col
		}
	}

	// Empty monochrome AND mask (alpha channel controls transparency on Windows Vista+/10/11).
	maskBytes := make([]byte, size*2)
	hMask, _, _ := procCreateBitmap.Call(size, size, 1, 1, uintptr(unsafe.Pointer(&maskBytes[0])))
	if hMask == 0 {
		return 0
	}
	defer procDeleteObject.Call(hMask)

	ii := iconInfo{
		FIcon:    1,
		HbmMask:  windows.Handle(hMask),
		HbmColor: windows.Handle(hColor),
	}
	hIcon, _, _ := procCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	return windows.Handle(hIcon)
}
