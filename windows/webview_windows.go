package main

// Lunar Music's own window. The player page is shown with WebView2 (the Edge engine built into
// Windows) in a window that belongs to Lunar Music, instead of in an Edge "app" window. Because the
// window is ours we can:
//   - put previous / play-pause / next / mute buttons under its taskbar preview,
//   - hide it when it is closed, so the music keeps playing from the hidden icons,
//   - give it Lunar Music's own taskbar identity directly.
// If WebView2 is missing, Lunar Music falls back to the Edge/Chrome app window as before.

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"image"
	"image/draw"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/webviewloader"
)

var (
	//go:embed thumb/prev.png
	pngPrev []byte
	//go:embed thumb/play.png
	pngPlay []byte
	//go:embed thumb/pause.png
	pngPause []byte
	//go:embed thumb/next.png
	pngNext []byte
	//go:embed thumb/volume.png
	pngVolume []byte
	//go:embed thumb/muted.png
	pngMuted []byte
)

const (
	thumbPrev   = 1
	thumbToggle = 2
	thumbNext   = 3
	thumbMute   = 4

	thbnClicked = 0x1800
	wmSetIcon   = 0x0080
	swHide      = 0
	swShow      = 5
)

var (
	wv        webview2.WebView
	wvHwnd    atomic.Uintptr
	wvOldProc uintptr
	wvProcPtr = syscall.NewCallback(lunarWndProc)

	msgButtonCreated uintptr
	taskbar          uintptr // ITaskbarList3, used on the window's own thread only
	thumbAdded       bool
	thumbMu          sync.Mutex
	thumbPlaying     bool
	thumbMuted       bool
	thumbIcons       = map[string]uintptr{}

	user32w                     = syscall.NewLazyDLL("user32.dll")
	procSetWindowLongPtr        = user32w.NewProc("SetWindowLongPtrW")
	procCallWindowProc          = user32w.NewProc("CallWindowProcW")
	procFindWindow              = user32w.NewProc("FindWindowW")
	procDestroyWindow           = user32w.NewProc("DestroyWindow")
	procGetWindowPlacement      = user32w.NewProc("GetWindowPlacement")
	procSetWindowPlacement      = user32w.NewProc("SetWindowPlacement")
	procMonitorFromRect         = user32w.NewProc("MonitorFromRect")
	procSendMessage             = user32w.NewProc("SendMessageW")
	procChangeWindowMsgFilterEx = user32w.NewProc("ChangeWindowMessageFilterEx")
	procAllowSetForeground      = user32w.NewProc("AllowSetForegroundWindow")
	procSetDpiAwarenessContext  = user32w.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware      = user32w.NewProc("SetProcessDPIAware")
	procGetDpiForSystem         = user32w.NewProc("GetDpiForSystem")
	procCreateIconIndirect      = user32w.NewProc("CreateIconIndirect")
	procDestroyIcon             = user32w.NewProc("DestroyIcon")
	gdi32                       = syscall.NewLazyDLL("gdi32.dll")
	procCreateDIBSection        = gdi32.NewProc("CreateDIBSection")
	procCreateBitmap            = gdi32.NewProc("CreateBitmap")
	procDeleteObject            = gdi32.NewProc("DeleteObject")
	ole32                       = syscall.NewLazyDLL("ole32.dll")
	procCoCreateInstance        = ole32.NewProc("CoCreateInstance")
	procSetAppID                = syscall.NewLazyDLL("shell32.dll").NewProc("SetCurrentProcessExplicitAppUserModelID")

	clsidTaskbarList = guid{0x56FDF344, 0xFD6D, 0x11d0, [8]byte{0x95, 0x8A, 0x00, 0x60, 0x97, 0xC9, 0xA0, 0x90}}
	iidTaskbarList3  = guid{0xEA1AFB91, 0x9E28, 0x4B86, [8]byte{0x90, 0xE9, 0x9E, 0x9F, 0x8A, 0x5E, 0xEF, 0xAF}}
)

// prepareProcess runs first thing: sharp text on high-DPI screens, and Lunar Music's taskbar group.
func prepareProcess() {
	set := uintptr(0)
	if procSetDpiAwarenessContext.Find() == nil { // Windows 10 1703 and later
		set, _, _ = procSetDpiAwarenessContext.Call(^uintptr(3)) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 (-4)
	}
	if set == 0 && procSetProcessDPIAware.Find() == nil {
		procSetProcessDPIAware.Call()
	}
	if p, err := syscall.UTF16PtrFromString(appID); err == nil {
		procSetAppID.Call(uintptr(unsafe.Pointer(p)))
	}
}

// startWebView opens the player in Lunar Music's own window. It returns false straight away if
// that is not possible on this PC (then the caller uses the Edge/Chrome window instead).
func startWebView(url string) bool {
	ready := make(chan bool, 1)
	go func() {
		runtime.LockOSThread()
		procCoInitialize.Call(0, 2) // apartment-threaded COM, which WebView2 and the taskbar buttons need
		defer func() {
			if recover() != nil {
				select {
				case ready <- false:
				default:
				}
			}
		}()
		webviewloader.Dir = configDir()
		if v, err := webviewloader.GetInstalledVersion(); err != nil || v == "" {
			ready <- false
			return
		}
		scale := uint(96)
		if procGetDpiForSystem.Find() == nil {
			if d, _, _ := procGetDpiForSystem.Call(); d >= 96 {
				scale = uint(d)
			}
		}
		w := webview2.NewWithOptions(webview2.WebViewOptions{
			DataPath:  filepath.Join(configDir(), "WebView2"),
			AutoFocus: true,
			WindowOptions: webview2.WindowOptions{
				Title: "Lunar Music", Width: 1240 * scale / 96, Height: 820 * scale / 96, IconId: 1, Center: true,
			},
		})
		if w == nil {
			removeEmptyWindow()
			ready <- false
			return
		}
		hwnd := uintptr(w.Window())
		restorePlacement(hwnd)
		name, _ := syscall.UTF16PtrFromString("TaskbarButtonCreated")
		msgButtonCreated, _, _ = procRegisterWinMsg.Call(uintptr(unsafe.Pointer(name)))
		procChangeWindowMsgFilterEx.Call(hwnd, msgButtonCreated, 1, 0) // in case Lunar Music runs as administrator
		procChangeWindowMsgFilterEx.Call(hwnd, wmCommand, 1, 0)
		wvOldProc, _, _ = procSetWindowLongPtr.Call(hwnd, ^uintptr(3), wvProcPtr) // GWLP_WNDPROC (-4)
		brandOwnWindow(hwnd)
		wv = w
		wvHwnd.Store(hwnd)
		setThumbButtons(hwnd) // the taskbar button may already exist; if not, TaskbarButtonCreated adds them
		w.Navigate(url)
		ready <- true
		go watchIcon(hwnd)
		w.Run() // runs until the window is really destroyed (closing only hides it)
		shutdown()
	}()
	return <-ready
}

// removeEmptyWindow closes the blank window left behind when WebView2 could not start.
func removeEmptyWindow() {
	cls, _ := syscall.UTF16PtrFromString("webview")
	title, _ := syscall.UTF16PtrFromString("Lunar Music")
	if h, _, _ := procFindWindow.Call(uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title))); h != 0 {
		procDestroyWindow.Call(h)
	}
}

func lunarWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch {
	case msg == wmClose:
		savePlacement(hwnd)
		if !trayActive() { // no tray icon to come back from: closing really quits
			go shutdown()
			return 0
		}
		procShowWindow.Call(hwnd, swHide) // keep playing from the hidden icons
		return 0
	case msg == wmCommand && (wParam>>16)&0xffff == thbnClicked:
		cmd := map[uintptr]string{thumbPrev: "prev", thumbToggle: "toggle", thumbNext: "next", thumbMute: "mute"}[wParam&0xffff]
		if cmd != "" && wv != nil {
			wv.Eval("window.lunarThumb && window.lunarThumb('" + cmd + "')")
		}
		return 0
	case msgButtonCreated != 0 && msg == msgButtonCreated:
		thumbAdded = false // a new taskbar (first start, or Explorer restarted): add the buttons again
		setThumbButtons(hwnd)
	}
	r, _, _ := procCallWindowProc.Call(wvOldProc, hwnd, msg, wParam, lParam)
	return r
}

// ---- taskbar preview buttons ------------------------------------------------

type thumbButton struct { // THUMBBUTTON
	mask   uint32
	id     uint32
	bitmap uint32
	icon   uintptr
	tip    [260]uint16
	flags  uint32
}

// iconFromPNG turns one of the embedded button pictures into a Windows icon.
func iconFromPNG(name string, data []byte) uintptr {
	if h, ok := thumbIcons[name]; ok {
		return h
	}
	src, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return 0
	}
	b := src.Bounds()
	img := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(img, img.Bounds(), src, b.Min, draw.Src)
	w, h := b.Dx(), b.Dy()
	type bitmapInfoHeader struct {
		size                                 uint32
		width, height                        int32
		planes, bitCount                     uint16
		compression, sizeImage               uint32
		xPels, yPels, clrUsed, clrImportant  int32
	}
	bi := bitmapInfoHeader{width: int32(w), height: -int32(h), planes: 1, bitCount: 32}
	bi.size = uint32(unsafe.Sizeof(bi))
	var bits unsafe.Pointer
	color, _, _ := procCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if color == 0 || bits == nil {
		return 0
	}
	dst := unsafe.Slice((*byte)(bits), w*h*4)
	for i := 0; i < w*h; i++ { // RGBA -> BGRA
		dst[i*4+0] = img.Pix[i*4+2]
		dst[i*4+1] = img.Pix[i*4+1]
		dst[i*4+2] = img.Pix[i*4+0]
		dst[i*4+3] = img.Pix[i*4+3]
	}
	maskBits := make([]byte, ((w+15)/16)*2*h) // all clear: the picture's own transparency decides
	mask, _, _ := procCreateBitmap.Call(uintptr(w), uintptr(h), 1, 1, uintptr(unsafe.Pointer(&maskBits[0])))
	info := struct {
		fIcon            uint32
		xHotspot, yHotsp uint32
		hbmMask, hbmColor uintptr
	}{fIcon: 1, hbmMask: mask, hbmColor: color}
	icon, _, _ := procCreateIconIndirect.Call(uintptr(unsafe.Pointer(&info)))
	procDeleteObject.Call(color)
	procDeleteObject.Call(mask)
	if icon != 0 {
		thumbIcons[name] = icon
	}
	return icon
}

func thumbButtons() []thumbButton {
	thumbMu.Lock()
	playing, muted := thumbPlaying, thumbMuted
	thumbMu.Unlock()
	mk := func(id uint32, name string, data []byte, tip string) thumbButton {
		b := thumbButton{mask: 0x2 | 0x4 | 0x8, id: id, icon: iconFromPNG(name, data)} // THB_ICON | THB_TOOLTIP | THB_FLAGS
		setText(b.tip[:], tip)
		return b
	}
	toggle := mk(thumbToggle, "play", pngPlay, "Play")
	if playing {
		toggle = mk(thumbToggle, "pause", pngPause, "Pause")
	}
	mute := mk(thumbMute, "volume", pngVolume, "Mute")
	if muted {
		mute = mk(thumbMute, "muted", pngMuted, "Unmute")
	}
	return []thumbButton{mk(thumbPrev, "prev", pngPrev, "Previous"), toggle, mk(thumbNext, "next", pngNext, "Next"), mute}
}

// setThumbButtons adds the buttons, or updates their pictures (on the window's own thread).
func setThumbButtons(hwnd uintptr) {
	if taskbar == 0 {
		var p uintptr
		hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidTaskbarList)), 0, 1, uintptr(unsafe.Pointer(&iidTaskbarList3)), uintptr(unsafe.Pointer(&p)))
		if int32(hr) < 0 || p == 0 {
			return
		}
		vt := *(**[21]uintptr)(unsafe.Pointer(p))
		if hr, _, _ := syscall.SyscallN(vt[3], p); int32(hr) < 0 { // HrInit
			syscall.SyscallN(vt[2], p)
			return
		}
		taskbar = p
	}
	vt := *(**[21]uintptr)(unsafe.Pointer(taskbar))
	btns := thumbButtons()
	if !thumbAdded {
		hr, _, _ := syscall.SyscallN(vt[15], taskbar, hwnd, uintptr(len(btns)), uintptr(unsafe.Pointer(&btns[0]))) // ThumbBarAddButtons
		if int32(hr) >= 0 {
			thumbAdded = true
			return
		}
	}
	hr, _, _ := syscall.SyscallN(vt[16], taskbar, hwnd, uintptr(len(btns)), uintptr(unsafe.Pointer(&btns[0]))) // ThumbBarUpdateButtons
	if int32(hr) >= 0 {
		thumbAdded = true
	}
	runtime.KeepAlive(btns)
}

func thumbAvailable() bool { return wvHwnd.Load() != 0 }

// thumbHandler receives what the page is doing, so the buttons show Play or Pause, Mute or Unmute.
func thumbHandler(w http.ResponseWriter, r *http.Request) {
	var st struct {
		Playing bool   `json:"playing"`
		Muted   bool   `json:"muted"`
		Song    string `json:"song"`
	}
	if r.Method != http.MethodPost || json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&st) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	thumbMu.Lock()
	thumbPlaying, thumbMuted = st.Playing, st.Muted
	thumbMu.Unlock()
	if hwnd := wvHwnd.Load(); hwnd != 0 && wv != nil {
		title := "Lunar Music"
		if st.Song != "" {
			title = st.Song + " — Lunar Music"
		}
		wv.Dispatch(func() {
			wv.SetTitle(title)
			if thumbAdded {
				setThumbButtons(hwnd)
			}
		})
	}
	w.Write([]byte("ok"))
}

// ---- showing, hiding, size and position ---------------------------------------

// showOwnWindow brings the player window back (from the tray, or a second start). False if there is none.
func showOwnWindow() bool {
	hwnd := wvHwnd.Load()
	if hwnd == 0 {
		return false
	}
	procShowWindow.Call(hwnd, swShow)
	if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
		procShowWindow.Call(hwnd, swRestore)
	}
	procSetForeground.Call(hwnd)
	return true
}

// allowForeground lets the running Lunar Music bring its window to the front when started again.
func allowForeground() { procAllowSetForeground.Call(^uintptr(0)) } // ASFW_ANY

type windowPlacement struct { // WINDOWPLACEMENT
	length, flags, showCmd uint32
	minX, minY, maxX, maxY int32
	left, top, right, bot  int32
}

func placementFile() string { return filepath.Join(configDir(), "window.json") }

func savePlacement(hwnd uintptr) {
	p := windowPlacement{}
	p.length = uint32(unsafe.Sizeof(p))
	if ok, _, _ := procGetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&p))); ok == 0 {
		return
	}
	data, _ := json.Marshal(map[string]int32{"l": p.left, "t": p.top, "r": p.right, "b": p.bot, "max": map[bool]int32{true: 1}[p.showCmd == 3]})
	os.MkdirAll(configDir(), 0o755)
	os.WriteFile(placementFile(), data, 0o644)
}

func restorePlacement(hwnd uintptr) {
	data, err := os.ReadFile(placementFile())
	if err != nil {
		return
	}
	var s map[string]int32
	if json.Unmarshal(data, &s) != nil || s["r"]-s["l"] < 300 || s["b"]-s["t"] < 200 {
		return
	}
	rc := [4]int32{s["l"], s["t"], s["r"], s["b"]}
	if m, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&rc)), 0); m == 0 { // that screen is gone: keep the centred window
		return
	}
	p := windowPlacement{showCmd: 1, left: s["l"], top: s["t"], right: s["r"], bot: s["b"]}
	if s["max"] == 1 {
		p.showCmd = 3
	}
	p.length = uint32(unsafe.Sizeof(p))
	procSetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&p)))
}

// ---- taskbar identity --------------------------------------------------------

func brandOwnWindow(hwnd uintptr) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	icon := exe + ",0"
	if c := customIconICO(); c != "" {
		icon = c
	}
	var store uintptr
	hr, _, _ := procGetPropStore.Call(hwnd, uintptr(unsafe.Pointer(&iidPropertyStore)), uintptr(unsafe.Pointer(&store)))
	if int32(hr) < 0 || store == 0 {
		return
	}
	setWindowString(store, pidRelaunchCommand, `"`+exe+`"`)
	setWindowString(store, pidRelaunchName, "Lunar Music")
	setWindowString(store, pidRelaunchIcon, icon)
	setWindowString(store, pidAppID, appID)
	vtbl := *(**[8]uintptr)(unsafe.Pointer(store))
	syscall.SyscallN(vtbl[7], store) // Commit
	syscall.SyscallN(vtbl[2], store) // Release
}

// watchIcon swaps the window's icon when a custom app icon is picked in Settings.
func watchIcon(hwnd uintptr) {
	gen := iconGen.Load()
	for {
		time.Sleep(2 * time.Second)
		g := iconGen.Load()
		if g == gen {
			continue
		}
		gen = g
		var big, small uintptr
		if c := customIconICO(); c != "" {
			if p, err := syscall.UTF16PtrFromString(c); err == nil {
				big, _, _ = procLoadImage.Call(0, uintptr(unsafe.Pointer(p)), 1, 0, 0, 0x10|0x40) // LR_LOADFROMFILE | LR_DEFAULTSIZE
				small, _, _ = procLoadImage.Call(0, uintptr(unsafe.Pointer(p)), 1, 16, 16, 0x10)
			}
		} else {
			inst, _, _ := procGetModuleHandle.Call(0)
			big, _, _ = procLoadImage.Call(inst, 1, 1, 0, 0, 0x40)
			small, _, _ = procLoadImage.Call(inst, 1, 1, 16, 16, 0)
		}
		if big != 0 {
			procSendMessage.Call(hwnd, wmSetIcon, 1, big)
		}
		if small != 0 {
			procSendMessage.Call(hwnd, wmSetIcon, 0, small)
		}
		wv.Dispatch(func() { brandOwnWindow(hwnd) })
	}
}

// closeBrowserWindows closes Lunar Music windows left open in Edge/Chrome by an older version.
func closeBrowserWindows() {
	for i := 0; i < 8; i++ {
		hwnd := browserLunarWindow()
		if hwnd == 0 {
			return
		}
		procPostMessage.Call(hwnd, wmClose, 0, 0)
		time.Sleep(150 * time.Millisecond)
	}
}
