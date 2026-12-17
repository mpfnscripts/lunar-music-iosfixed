//go:build !windows

package main

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
)

func openWindow(url string)            { log.Println("open", url) }
func showError(msg string)             { log.Println(msg) }
func brandWindows()                    {}
func browseFolder(start string) string { return "" }

func prepareProcess()                {}
func startWebView(url string) bool   { return false }
func thumbAvailable() bool           { return false }
func allowForeground()               {}
func closeBrowserWindows()           {}
func thumbHandler(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }

func runTray()         {}
func removeTray()      {}
func showPlayer()      { openWindow(appURL) }
func trayActive() bool { return false }

func showInFolder(path string)    {}
func launchFile(path string) bool { return false }
func findSideloadly() string {
	if v := os.Getenv("LUNAR_FAKE_SIDELOADLY"); v != "" { // for testing
		return v
	}
	return ""
}

// openDiscordPipe connects to Discord's local socket.
func openDiscordPipe() (io.ReadWriteCloser, error) {
	dirs := []string{os.Getenv("LUNAR_DISCORD_DIR"), os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("TMPDIR"), "/tmp"}
	var last error = errors.New("discord is not running")
	for _, d := range dirs {
		if d == "" {
			continue
		}
		for i := 0; i < 10; i++ {
			c, err := net.Dial("unix", filepath.Join(d, "discord-ipc-"+strconv.Itoa(i)))
			if err == nil {
				return c, nil
			}
			last = err
		}
	}
	return nil, last
}
