package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// openWindow shows the player in its own chromeless window (Edge or Chrome "app mode").
func openWindow(url string) {
	pf, pf86, local := os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData")
	candidates := []string{
		filepath.Join(pf86, `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(pf, `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(pf, `Google\Chrome\Application\chrome.exe`),
		filepath.Join(pf86, `Google\Chrome\Application\chrome.exe`),
		filepath.Join(local, `Google\Chrome\Application\chrome.exe`),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			if exec.Command(c, "--app="+url, "--window-size=1240,820").Start() == nil {
				return
			}
		}
	}
	// No Edge/Chrome found: fall back to the default browser.
	verb, _ := syscall.UTF16PtrFromString("open")
	target, _ := syscall.UTF16PtrFromString(url)
	procShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(target)), 0, 0, 1)
}

func showError(msg string) {
	t, _ := syscall.UTF16PtrFromString("Lunar Music")
	m, _ := syscall.UTF16PtrFromString(msg)
	syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x10)
}

// ---- Taskbar identity -------------------------------------------------------
// The player window is drawn by Edge/Chrome, so Windows would treat it as part of
// the browser: pinning it would give a browser logo and a pin that starts the browser.
// brandWindows finds the Lunar Music window and tells Windows it belongs to this
// program instead: its own taskbar group, this exe's moon icon, and a pin that
// starts this exe.

type guid struct {
	d1     uint32
	d2, d3 uint16
	d4     [8]byte
}
type propertyKey struct {
	fmtid guid
	pid   uint32
}
type propVariant struct { // VT_LPWSTR layout on 64-bit Windows (24 bytes)
	vt         uint16
	r1, r2, r3 uint16
	ptr        *uint16
	pad        uintptr
}

var (
	appModel          = guid{0x9F4C2855, 0x9F79, 0x4B39, [8]byte{0xA8, 0xD0, 0xE1, 0xD4, 0x2D, 0xE1, 0xD5, 0xF3}}
	iidPropertyStore  = guid{0x886D8EEB, 0x8CF2, 0x4446, [8]byte{0x8D, 0x02, 0xCD, 0xBA, 0x1D, 0xBD, 0xCF, 0x99}}
	user32            = syscall.NewLazyDLL("user32.dll")
	procFindWindowEx  = user32.NewProc("FindWindowExW")
	procGetWindowText = user32.NewProc("GetWindowTextW")
	procGetPropStore  = syscall.NewLazyDLL("shell32.dll").NewProc("SHGetPropertyStoreForWindow")
	procCoInitialize  = syscall.NewLazyDLL("ole32.dll").NewProc("CoInitializeEx")

	shell32             = syscall.NewLazyDLL("shell32.dll")
	procShellExecute    = shell32.NewProc("ShellExecuteW")
	procBrowseForFolder = shell32.NewProc("SHBrowseForFolderW")
	procPathFromIDList  = shell32.NewProc("SHGetPathFromIDListW")
	procCoUninitialize  = syscall.NewLazyDLL("ole32.dll").NewProc("CoUninitialize")
	procCoTaskMemFree   = syscall.NewLazyDLL("ole32.dll").NewProc("CoTaskMemFree")
)

const (
	pidRelaunchCommand = 2
	pidRelaunchIcon    = 3
	pidRelaunchName    = 4
	pidAppID           = 5
	appID              = "LunarMusic.Player"
)

func isLunarTitle(t string) bool {
	return t == "Lunar Music" || strings.HasSuffix(t, " — Lunar Music")
}

func setWindowString(store uintptr, pid uint32, value string) {
	p, err := syscall.UTF16PtrFromString(value)
	if err != nil {
		return
	}
	key := propertyKey{appModel, pid}
	pv := propVariant{vt: 31, ptr: p} // VT_LPWSTR
	vtbl := *(**[8]uintptr)(unsafe.Pointer(store))
	syscall.SyscallN(vtbl[6], store, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&pv))) // IPropertyStore::SetValue
	runtime.KeepAlive(p)
}

func brandWindows() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	runtime.LockOSThread()
	procCoInitialize.Call(0, 2) // apartment-threaded COM on this thread
	class, _ := syscall.UTF16PtrFromString("Chrome_WidgetWin_1")
	done := map[uintptr]bool{}
	buf := make([]uint16, 512)
	gen := iconGen.Load()
	for {
		if g := iconGen.Load(); g != gen { // app icon changed in Settings: re-label the window
			gen, done = g, map[uintptr]bool{}
		}
		icon := exe + ",0"
		if c := customIconICO(); c != "" {
			icon = c
		}
		var hwnd uintptr
		for {
			hwnd, _, _ = procFindWindowEx.Call(0, hwnd, uintptr(unsafe.Pointer(class)), 0)
			if hwnd == 0 {
				break
			}
			if done[hwnd] {
				continue
			}
			n, _, _ := procGetWindowText.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
			if n == 0 || !isLunarTitle(syscall.UTF16ToString(buf[:n])) {
				continue
			}
			var store uintptr
			hr, _, _ := procGetPropStore.Call(hwnd, uintptr(unsafe.Pointer(&iidPropertyStore)), uintptr(unsafe.Pointer(&store)))
			if int32(hr) < 0 || store == 0 {
				continue
			}
			setWindowString(store, pidRelaunchCommand, `"`+exe+`"`)
			setWindowString(store, pidRelaunchName, "Lunar Music")
			setWindowString(store, pidRelaunchIcon, icon)
			setWindowString(store, pidAppID, appID)
			vtbl := *(**[8]uintptr)(unsafe.Pointer(store))
			syscall.SyscallN(vtbl[7], store) // Commit
			syscall.SyscallN(vtbl[2], store) // Release
			done[hwnd] = true
		}
		time.Sleep(time.Second)
	}
}

// lunarWindow finds the player window if it is showing, so dialogs can open in front of it.
func lunarWindow() uintptr {
	if h := wvHwnd.Load(); h != 0 { // Lunar Music's own window
		if vis, _, _ := procIsWindowVisible.Call(h); vis != 0 {
			return h
		}
		return 0
	}
	return browserLunarWindow()
}

// browserLunarWindow finds a Lunar Music window drawn by Edge/Chrome.
func browserLunarWindow() uintptr {
	class, _ := syscall.UTF16PtrFromString("Chrome_WidgetWin_1")
	buf := make([]uint16, 512)
	var hwnd uintptr
	for {
		hwnd, _, _ = procFindWindowEx.Call(0, hwnd, uintptr(unsafe.Pointer(class)), 0)
		if hwnd == 0 {
			return 0
		}
		if vis, _, _ := procIsWindowVisible.Call(hwnd); vis == 0 { // Edge keeps hidden windows around; only real ones count
			continue
		}
		n, _, _ := procGetWindowText.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n > 0 && isLunarTitle(syscall.UTF16ToString(buf[:n])) {
			return hwnd
		}
	}
}

var procIsWindowVisible = user32.NewProc("IsWindowVisible")

type browseInfo struct { // BROWSEINFOW
	owner       uintptr
	root        uintptr
	displayName *uint16
	title       *uint16
	flags       uint32
	callback    uintptr
	lParam      uintptr
	image       int32
}

// browseFolder shows the standard Windows "choose a folder" dialog and returns the pick ("" if cancelled).
func browseFolder(start string) string {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := procCoInitialize.Call(0, 2); hr == 0 || hr == 1 {
		defer procCoUninitialize.Call()
	}
	title, _ := syscall.UTF16PtrFromString("Choose a folder for Lunar Music")
	name := make([]uint16, 260)
	info := browseInfo{owner: lunarWindow(), displayName: &name[0], title: title, flags: 0x0001 | 0x0040} // folders only, modern dialog
	pidl, _, _ := procBrowseForFolder.Call(uintptr(unsafe.Pointer(&info)))
	runtime.KeepAlive(title)
	if pidl == 0 {
		return ""
	}
	defer procCoTaskMemFree.Call(pidl)
	path := make([]uint16, 1024)
	if ok, _, _ := procPathFromIDList.Call(pidl, uintptr(unsafe.Pointer(&path[0]))); ok == 0 {
		return ""
	}
	return syscall.UTF16ToString(path)
}

// ---- iPhone app helpers -----------------------------------------------------

var (
	procILCreateFromPath = shell32.NewProc("ILCreateFromPathW")
	procILFree           = shell32.NewProc("ILFree")
	procOpenFolderSelect = shell32.NewProc("SHOpenFolderAndSelectItems")
)

// showInFolder opens the file's folder in Explorer with the file selected.
func showInFolder(path string) {
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if hr, _, _ := procCoInitialize.Call(0, 2); hr == 0 || hr == 1 {
			defer procCoUninitialize.Call()
		}
		p, err := syscall.UTF16PtrFromString(path)
		if err != nil {
			return
		}
		pidl, _, _ := procILCreateFromPath.Call(uintptr(unsafe.Pointer(p)))
		if pidl == 0 {
			launchFile(filepath.Dir(path))
			return
		}
		defer procILFree.Call(pidl)
		if hr, _, _ := procOpenFolderSelect.Call(pidl, 0, 0, 0); int32(hr) < 0 {
			launchFile(filepath.Dir(path))
		}
	}()
}

// launchFile opens a program, shortcut or folder the way double-clicking it would.
func launchFile(path string) bool {
	verb, _ := syscall.UTF16PtrFromString("open")
	target, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	r, _, _ := procShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(target)), 0, 0, 1)
	return r > 32
}

// findSideloadly looks in the usual install places, then for a Start menu shortcut.
func findSideloadly() string {
	pf, pf86, local, appdata, progdata := os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData"), os.Getenv("AppData"), os.Getenv("ProgramData")
	for _, c := range []string{
		filepath.Join(pf, `Sideloadly\sideloadly.exe`),
		filepath.Join(pf86, `Sideloadly\sideloadly.exe`),
		filepath.Join(local, `Sideloadly\sideloadly.exe`),
		filepath.Join(local, `Programs\Sideloadly\sideloadly.exe`),
	} {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	for _, menu := range []string{
		filepath.Join(appdata, `Microsoft\Windows\Start Menu\Programs`),
		filepath.Join(progdata, `Microsoft\Windows\Start Menu\Programs`),
		filepath.Join(os.Getenv("UserProfile"), "Desktop"),
		filepath.Join(os.Getenv("Public"), "Desktop"),
	} {
		found := ""
		filepath.WalkDir(menu, func(p string, d os.DirEntry, err error) error {
			if err != nil || found != "" {
				return filepath.SkipDir
			}
			name := strings.ToLower(d.Name())
			if !d.IsDir() && strings.HasPrefix(name, "sideloadly") && strings.HasSuffix(name, ".lnk") {
				found = p
				return filepath.SkipAll
			}
			return nil
		})
		if found != "" {
			return found
		}
	}
	return ""
}

// openDiscordPipe connects to the Discord app's local pipe (Discord uses the first free of 0 to 9).
func openDiscordPipe() (io.ReadWriteCloser, error) {
	var last error
	for i := 0; i < 10; i++ {
		f, err := os.OpenFile(`\\.\pipe\discord-ipc-`+strconv.Itoa(i), os.O_RDWR, 0)
		if err == nil {
			return f, nil
		}
		last = err
	}
	return nil, last
}
