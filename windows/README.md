# Lunar Music for Windows (the exe)

One Go program, no installer. It serves the player page (`../LunarMusic/app.html`, shared with the
iPhone and Quest apps) on 127.0.0.1:47800 and shows it in its own window with WebView2, the Edge
engine built into Windows. That window has previous / play-pause / next / mute buttons under its
taskbar preview, and closing it only hides it to the tray (hidden icons), so the music keeps
playing. On a PC without WebView2 it falls back to an Edge or Chrome app window.

Build (from this folder, Go 1.21+):

    cp ../LunarMusic/app.html app.html
    git clone --depth 1 --branch v0.30.0 https://github.com/golang/sys third_party/sys
    python mkicon.py            # icon and version info (needs Pillow); the .syso is also checked in
    GOOS=windows GOARCH=amd64 go build -ldflags "-H windowsgui" -o "Lunar Music.exe" .

`third_party/go-webview2` is jchv/go-webview2 (MIT) with one change: the WebView2 loader DLL
(Microsoft's, signed) is saved to %AppData%\LunarMusic and loaded from there, instead of being
loaded straight from memory, which antivirus tools distrust.
