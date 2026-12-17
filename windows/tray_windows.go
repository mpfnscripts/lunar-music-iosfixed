package main

// Lunar Music's icon in the Windows notification area ("hidden icons").
// Closing the player window leaves Lunar Music running here; clicking the icon
// opens the player again, and its menu can quit Lunar Music completely.

import (
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

type notifyIconData struct { // NOTIFYICONDATAW, 976 bytes on 64-bit Windows
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

type wndClassEx struct { // WNDCLASSEXW
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type winMsg struct { // MSG
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
	private uint32
}

const (
	nimAdd       = 0
	nimModify    = 1
	nimDelete    = 2
	nifMessage   = 0x1
	nifIcon      = 0x2
	nifTip       = 0x4
	nifInfo      = 0x10
	wmTrayIcon   = 0x8000 + 1 // WM_APP + 1
	wmCommand    = 0x0111
	wmTimer      = 0x0113
	wmClose      = 0x0010
	wmNull       = 0x0000
	wmLButtonUp  = 0x0202
	wmLButtonDbl = 0x0203
	wmRButtonUp  = 0x0205
	wmContext    = 0x007B
	menuOpen     = 1
	menuQuit     = 2
	swRestore    = 9
)

var (
	shell32Tray          = syscall.NewLazyDLL("shell32.dll")
	procShellNotifyIcon  = shell32Tray.NewProc("Shell_NotifyIconW")
	procRegisterClassEx  = user32.NewProc("RegisterClassExW")
	procCreateWindowEx   = user32.NewProc("CreateWindowExW")
	procDefWindowProc    = user32.NewProc("DefWindowProcW")
	procGetMessage       = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessage  = user32.NewProc("DispatchMessageW")
	procRegisterWinMsg   = user32.NewProc("RegisterWindowMessageW")
	procCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	procAppendMenu       = user32.NewProc("AppendMenuW")
	procSetMenuDefault   = user32.NewProc("SetMenuDefaultItem")
	procTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	procDestroyMenu      = user32.NewProc("DestroyMenu")
	procGetCursorPos     = user32.NewProc("GetCursorPos")
	procSetForeground    = user32.NewProc("SetForegroundWindow")
	procShowWindow       = user32.NewProc("ShowWindow")
	procIsIconic         = user32.NewProc("IsIconic")
	procPostMessage      = user32.NewProc("PostMessageW")
	procSetTimer         = user32.NewProc("SetTimer")
	procLoadImage        = user32.NewProc("LoadImageW")
	procGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	procGetModuleHandle  = syscall.NewLazyDLL("kernel32.dll").NewProc("GetModuleHandleW")

	trayOK          atomic.Bool // true once the icon is showing; the engine then stays running until Quit
	trayWnd         uintptr
	trayData        notifyIconData
	trayIconGen     int64 = -1
	taskbarCreated  uintptr
	trayHadWindow   bool
	trayProcPointer = syscall.NewCallback(trayProc)
)

func setText(dst []uint16, s string) {
	u, _ := syscall.UTF16FromString(s)
	if len(u) > len(dst) {
		u = u[:len(dst)-1]
		u = append(u, 0)
	}
	copy(dst, u)
}

// trayIcon loads the custom app icon if one was picked in Settings, otherwise the moon built into the exe.
func trayIcon() uintptr {
	cx, _, _ := procGetSystemMetrics.Call(49) // SM_CXSMICON
	cy, _, _ := procGetSystemMetrics.Call(50) // SM_CYSMICON
	if c := customIconICO(); c != "" {
		if p, err := syscall.UTF16PtrFromString(c); err == nil {
			if h, _, _ := procLoadImage.Call(0, uintptr(unsafe.Pointer(p)), 1, cx, cy, 0x10); h != 0 { // IMAGE_ICON, LR_LOADFROMFILE
				return h
			}
		}
	}
	inst, _, _ := procGetModuleHandle.Call(0)
	h, _, _ := procLoadImage.Call(inst, 1, 1, cx, cy, 0) // icon group 1 inside the exe
	return h
}

func trayAdd() bool {
	trayData = notifyIconData{hWnd: trayWnd, uID: 1, uFlags: nifMessage | nifIcon | nifTip, uCallbackMessage: wmTrayIcon}
	trayData.cbSize = uint32(unsafe.Sizeof(trayData))
	trayData.hIcon = trayIcon()
	trayIconGen = iconGen.Load()
	setText(trayData.szTip[:], "Lunar Music")
	ok, _, _ := procShellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&trayData)))
	return ok != 0
}

func trayBalloon(title, text string) {
	d := trayData
	d.uFlags = nifInfo
	setText(d.szInfoTitle[:], title)
	setText(d.szInfo[:], text)
	d.dwInfoFlags = 0x4 // NIIF_USER: show Lunar Music's own icon
	d.hBalloonIcon = trayData.hIcon
	procShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&d)))
}

// removeTray takes the icon away so no ghost icon is left behind when Lunar Music ends.
func removeTray() {
	if trayOK.Load() {
		procShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&trayData)))
		trayOK.Store(false)
	}
}

// showPlayer brings an open player window to the front, or opens a new one.
func showPlayer() {
	if showOwnWindow() {
		return
	}
	if hwnd := lunarWindow(); hwnd != 0 {
		if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
			procShowWindow.Call(hwnd, swRestore)
		}
		procSetForeground.Call(hwnd)
		return
	}
	openWindow(appURL)
}

// quitAll closes any player windows and ends Lunar Music.
func quitAll() {
	for i := 0; i < 8; i++ {
		hwnd := lunarWindow()
		if hwnd == 0 {
			break
		}
		procPostMessage.Call(hwnd, wmClose, 0, 0)
		if hwnd == lunarWindow() { // still listed: give it a moment rather than spinning
			time.Sleep(150 * time.Millisecond)
		}
	}
	shutdown()
}

func trayMenu() {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	open, _ := syscall.UTF16PtrFromString("Open Lunar Music")
	quit, _ := syscall.UTF16PtrFromString("Quit Lunar Music")
	procAppendMenu.Call(menu, 0, menuOpen, uintptr(unsafe.Pointer(open)))
	procAppendMenu.Call(menu, 0x800, 0, 0) // separator
	procAppendMenu.Call(menu, 0, menuQuit, uintptr(unsafe.Pointer(quit)))
	procSetMenuDefault.Call(menu, menuOpen, 0)
	var pt struct{ x, y int32 }
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForeground.Call(trayWnd)                                                           // so the menu closes when you click elsewhere
	procTrackPopupMenu.Call(menu, 0x0002|0x0020, uintptr(pt.x), uintptr(pt.y), 0, trayWnd, 0) // TPM_RIGHTBUTTON | TPM_BOTTOMALIGN
	procPostMessage.Call(trayWnd, wmNull, 0, 0)
	procDestroyMenu.Call(menu)
	runtime.KeepAlive(open)
	runtime.KeepAlive(quit)
}

// trayTick runs every couple of seconds: keeps the icon in step with Settings and, the first time
// the player window is closed, explains where Lunar Music went.
func trayTick() {
	if g := iconGen.Load(); g != trayIconGen {
		trayIconGen = g
		trayData.hIcon = trayIcon()
		d := trayData
		d.uFlags = nifIcon
		procShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&d)))
	}
	open := lunarWindow() != 0
	if trayHadWindow && !open {
		mark := filepath.Join(configDir(), "tray-tip-shown")
		if _, err := os.Stat(mark); err != nil {
			text := "It is in the hidden icons on the taskbar. Click it to open the player, or right-click it to quit."
			if thumbAvailable() { // its own window: closing only hid it
				text = "The music keeps playing. Click the moon in the hidden icons to open the player, or right-click it to quit."
			}
			trayBalloon("Lunar Music is still running", text)
			os.MkdirAll(configDir(), 0o755)
			os.WriteFile(mark, []byte("1"), 0o644)
		}
	}
	trayHadWindow = open
}

func trayProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch {
	case msg == wmTrayIcon:
		switch lParam & 0xffff {
		case wmLButtonUp, wmLButtonDbl:
			go showPlayer()
		case wmRButtonUp, wmContext:
			trayMenu()
		}
		return 0
	case msg == wmCommand:
		switch wParam & 0xffff {
		case menuOpen:
			go showPlayer()
		case menuQuit:
			go quitAll()
		}
		return 0
	case msg == wmTimer:
		trayTick()
		return 0
	case taskbarCreated != 0 && msg == taskbarCreated: // Explorer restarted: put the icon back
		trayAdd()
		return 0
	}
	r, _, _ := procDefWindowProc.Call(hwnd, msg, wParam, lParam)
	return r
}

// runTray shows the icon and handles its clicks. It returns only if the icon could not be created,
// in which case Lunar Music falls back to quitting a few minutes after the window closes.
func runTray() {
	runtime.LockOSThread()
	inst, _, _ := procGetModuleHandle.Call(0)
	cls, _ := syscall.UTF16PtrFromString("LunarMusicTray")
	wc := wndClassEx{lpfnWndProc: trayProcPointer, hInstance: inst, lpszClassName: cls}
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	if atom, _, _ := procRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 {
		return
	}
	title, _ := syscall.UTF16PtrFromString("Lunar Music")
	trayWnd, _, _ = procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title)), 0, 0, 0, 0, 0, 0, 0, inst, 0)
	if trayWnd == 0 {
		return
	}
	tc, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	taskbarCreated, _, _ = procRegisterWinMsg.Call(uintptr(unsafe.Pointer(tc)))
	if !trayAdd() {
		return
	}
	trayOK.Store(true)
	procSetTimer.Call(trayWnd, 1, 2000, 0)
	var m winMsg
	for {
		r, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	removeTray()
}

func trayActive() bool { return trayOK.Load() }
