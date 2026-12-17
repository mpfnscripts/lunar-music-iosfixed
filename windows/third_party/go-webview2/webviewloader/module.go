package webviewloader

// Lunar Music's copy: the WebView2 loader DLL (Microsoft's, signed) is written next to Lunar
// Music's settings and loaded from there by full path. The original library could also load it
// straight from memory; that path is removed here because antivirus tools distrust it.

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Dir is where the loader DLL is saved (set by the app before creating a web view).
var Dir string

var (
	once                                               sync.Once
	nativeModule                                       *windows.LazyDLL
	nativeCreate                                       *windows.LazyProc
	nativeCompareBrowserVersions                       *windows.LazyProc
	nativeGetAvailableCoreWebView2BrowserVersionString *windows.LazyProc
	prepErr                                            error
)

func prepare() error {
	once.Do(func() {
		dir := Dir
		if dir == "" {
			dir = os.TempDir()
		}
		path := filepath.Join(dir, "WebView2Loader.dll")
		if old, err := os.ReadFile(path); err != nil || len(old) != len(WebView2Loader) || string(old) != string(WebView2Loader) {
			os.MkdirAll(dir, 0o755)
			tmp := path + ".tmp"
			if err := os.WriteFile(tmp, WebView2Loader, 0o644); err != nil {
				prepErr = err
				return
			}
			os.Remove(path)
			if err := os.Rename(tmp, path); err != nil {
				prepErr = err
				return
			}
		}
		nativeModule = windows.NewLazyDLL(path)
		nativeCreate = nativeModule.NewProc("CreateCoreWebView2EnvironmentWithOptions")
		nativeCompareBrowserVersions = nativeModule.NewProc("CompareBrowserVersions")
		nativeGetAvailableCoreWebView2BrowserVersionString = nativeModule.NewProc("GetAvailableCoreWebView2BrowserVersionString")
		if err := nativeModule.Load(); err != nil {
			prepErr = err
		}
	})
	return prepErr
}

// CompareBrowserVersions will compare the 2 given versions and return:
//
//	-1 = v1 < v2
//	 0 = v1 == v2
//	 1 = v1 > v2
func CompareBrowserVersions(v1 string, v2 string) (int, error) {
	if err := prepare(); err != nil {
		return 0, err
	}
	_v1, err := windows.UTF16PtrFromString(v1)
	if err != nil {
		return 0, err
	}
	_v2, err := windows.UTF16PtrFromString(v2)
	if err != nil {
		return 0, err
	}
	var result int32
	hr, _, _ := nativeCompareBrowserVersions.Call(uintptr(unsafe.Pointer(_v1)), uintptr(unsafe.Pointer(_v2)), uintptr(unsafe.Pointer(&result)))
	if hr != uintptr(windows.S_OK) {
		return 0, fmt.Errorf("CompareBrowserVersions returned HRESULT 0x%X", hr)
	}
	return int(result), nil
}

// GetInstalledVersion returns the installed WebView2 runtime version, or "" if there is none.
func GetInstalledVersion() (string, error) {
	if err := prepare(); err != nil {
		return "", err
	}
	var result *uint16
	hr, _, _ := nativeGetAvailableCoreWebView2BrowserVersionString.Call(0, uintptr(unsafe.Pointer(&result)))
	defer windows.CoTaskMemFree(unsafe.Pointer(result))
	if hr != uintptr(windows.S_OK) {
		if hr&0xFFFF == uintptr(windows.ERROR_FILE_NOT_FOUND) {
			return "", nil
		}
		return "", fmt.Errorf("GetAvailableCoreWebView2BrowserVersionString returned HRESULT 0x%X", hr)
	}
	return windows.UTF16PtrToString(result), nil
}

// CreateCoreWebView2EnvironmentWithOptions calls the loader's routine of the same name.
func CreateCoreWebView2EnvironmentWithOptions(browserExecutableFolder, userDataFolder *uint16, environmentOptions uintptr, environmentCompletedHandle uintptr) (uintptr, error) {
	if err := prepare(); err != nil {
		return 0, err
	}
	res, _, _ := nativeCreate.Call(
		uintptr(unsafe.Pointer(browserExecutableFolder)),
		uintptr(unsafe.Pointer(userDataFolder)),
		environmentOptions,
		environmentCompletedHandle,
	)
	return res, nil
}
