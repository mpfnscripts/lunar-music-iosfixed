// Lunar Music - a single-file Windows music player.
// Serves the embedded player window on this computer only and streams
// MP3s from the songs folder, with PNG artwork from the icons folder.
package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

//go:embed app.html
var appHTML []byte

var (
	addr   = "127.0.0.1:47800"
	appURL = "http://" + addr + "/"
)

const (
	idleSeconds = 180 // quit this long after the window closes
	version     = "14"
)

// settings are kept in %AppData%\LunarMusic\settings.json and edited from the in-app Settings menu.
type settings struct {
	Songs  string          `json:"songs"`
	Icons  string          `json:"icons"`
	Lyrics string          `json:"lyrics"`
	UI     json.RawMessage `json:"ui,omitempty"` // theme and look, owned by the player window
}

var (
	mu       sync.RWMutex
	cfg      = settings{Songs: `G:\MUSICMAN\SONGS`, Icons: `G:\MUSICMAN\ICONS`, Lyrics: `G:\MUSICMAN\LYRICS`}
	lastPing atomic.Int64
	iconGen  atomic.Int64 // bumps whenever the custom app icon changes
	browsing sync.Mutex
)

func configDir() string {
	d, err := os.UserConfigDir()
	if err != nil {
		exe, _ := os.Executable()
		d = filepath.Dir(exe)
	}
	return filepath.Join(d, "LunarMusic")
}

func loadSettings() {
	data, err := os.ReadFile(filepath.Join(configDir(), "settings.json"))
	if err != nil {
		return
	}
	var s settings
	if json.Unmarshal(data, &s) != nil {
		return
	}
	if s.Songs != "" {
		cfg.Songs = s.Songs
	}
	if s.Icons != "" {
		cfg.Icons = s.Icons
	}
	if s.Lyrics != "" {
		cfg.Lyrics = s.Lyrics
	}
	cfg.UI = s.UI
}

func saveSettings() error { // caller holds mu
	if err := os.MkdirAll(configDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(configDir(), "settings.json"), data, 0o644)
}

func songsDir() string  { mu.RLock(); defer mu.RUnlock(); return cfg.Songs }
func iconsDir() string  { mu.RLock(); defer mu.RUnlock(); return cfg.Icons }
func lyricsDir() string { mu.RLock(); defer mu.RUnlock(); return cfg.Lyrics }

func isDir(p string) bool {
	st, err := os.Stat(p)
	return p != "" && err == nil && st.IsDir()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

// ---------------- library ----------------

type song struct {
	File   string  `json:"file"`
	Name   string  `json:"name"`
	Folder string  `json:"folder"`
	Icon   *string `json:"icon"`
}

// walk returns files under root with the given extension, as paths relative to root.
func walk(root, ext string) []string {
	var out []string
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && strings.EqualFold(filepath.Ext(p), ext) {
			if rel, err := filepath.Rel(root, p); err == nil {
				out = append(out, rel)
			}
		}
		return nil
	})
	return out
}

func baseName(rel string) string {
	b := filepath.Base(rel)
	return b[:len(b)-len(filepath.Ext(b))]
}

func library(w http.ResponseWriter, r *http.Request) {
	songsPath, iconsPath := songsDir(), iconsDir()
	icons := map[string]string{}
	if isDir(iconsPath) {
		for _, rel := range walk(iconsPath, ".png") {
			key := strings.ToLower(strings.TrimSpace(baseName(rel)))
			if _, ok := icons[key]; !ok {
				icons[key] = rel
			}
		}
	}
	songs := []song{}
	found := isDir(songsPath)
	if found {
		for _, rel := range walk(songsPath, ".mp3") {
			s := song{File: rel, Name: baseName(rel)}
			if dir := filepath.Dir(rel); dir != "." {
				s.Folder = dir
			}
			key := strings.ToLower(strings.TrimSpace(s.Name))
			if ic, ok := icons[key]; ok {
				s.Icon = &ic
			} else if ic, ok := icons["default"]; ok {
				s.Icon = &ic
			}
			songs = append(songs, s)
		}
		sort.SliceStable(songs, func(a, b int) bool {
			return strings.ToLower(songs[a].Name) < strings.ToLower(songs[b].Name)
		})
	}
	writeJSON(w, map[string]any{"songs": songs, "songsPath": songsPath, "iconsPath": iconsPath, "songsFound": found})
}

// fileHandler serves one file type from one folder, refusing anything outside it.
func fileHandler(rootOf func() string, ext, mime string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		root := rootOf()
		rel := r.URL.Query().Get("f")
		full := filepath.Join(root, rel)
		back, err := filepath.Rel(root, full)
		if rel == "" || err != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) ||
			filepath.IsAbs(rel) || !strings.EqualFold(filepath.Ext(full), ext) {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(full)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || st.IsDir() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "private, max-age=300")
		http.ServeContent(w, r, "", st.ModTime(), f) // handles seeking (Range requests)
	}
}

// ---------------- lyrics ----------------

// songFile turns the "f" parameter into a real .mp3 path inside the songs folder.
func songFile(r *http.Request) (rel, full string, ok bool) {
	root := songsDir()
	rel = r.URL.Query().Get("f")
	full = filepath.Join(root, rel)
	back, err := filepath.Rel(root, full)
	if rel == "" || err != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) ||
		filepath.IsAbs(rel) || !strings.EqualFold(filepath.Ext(full), ".mp3") {
		return "", "", false
	}
	return rel, full, true
}

// findLyricsFile looks for "<song name>.lrc" or ".txt": first beside the song, then in the lyrics folder.
func findLyricsFile(songFull string) string {
	want := strings.ToLower(strings.TrimSpace(baseName(songFull)))
	for _, ext := range []string{".lrc", ".txt"} {
		entries, _ := os.ReadDir(filepath.Dir(songFull))
		for _, e := range entries {
			if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ext) &&
				strings.ToLower(strings.TrimSpace(baseName(e.Name()))) == want {
				return filepath.Join(filepath.Dir(songFull), e.Name())
			}
		}
	}
	if dir := lyricsDir(); isDir(dir) {
		for _, ext := range []string{".lrc", ".txt"} {
			for _, rel := range walk(dir, ext) {
				if strings.ToLower(strings.TrimSpace(baseName(rel))) == want {
					return filepath.Join(dir, rel)
				}
			}
		}
	}
	return ""
}

// decodeText reads a lyrics file saved as UTF-8, UTF-16 or plain Windows text.
func decodeText(b []byte) string {
	switch {
	case len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF:
		return string(b[3:])
	case len(b) >= 2 && ((b[0] == 0xFF && b[1] == 0xFE) || (b[0] == 0xFE && b[1] == 0xFF)):
		big := b[0] == 0xFE
		units := make([]uint16, 0, len(b)/2)
		for i := 2; i+1 < len(b); i += 2 {
			if big {
				units = append(units, uint16(b[i])<<8|uint16(b[i+1]))
			} else {
				units = append(units, uint16(b[i+1])<<8|uint16(b[i]))
			}
		}
		return string(utf16.Decode(units))
	case utf8.Valid(b):
		return string(b)
	}
	runes := make([]rune, len(b)) // not UTF-8: treat each byte as one Western character
	for i, c := range b {
		runes[i] = rune(c)
	}
	return string(runes)
}

func lyricsHandler(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"text": nil}
	if _, full, ok := songFile(r); ok {
		if p := findLyricsFile(full); p != "" {
			if st, err := os.Stat(p); err == nil && st.Size() <= 2<<20 {
				if b, err := os.ReadFile(p); err == nil {
					out["text"] = decodeText(b)
				}
			}
		}
	}
	writeJSON(w, out)
}

// id3Handler returns the tag block at the start of an MP3 (where embedded lyrics live); the page reads it.
func id3Handler(w http.ResponseWriter, r *http.Request) {
	_, full, ok := songFile(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	head := make([]byte, 10)
	if _, err := io.ReadFull(f, head); err != nil || string(head[:3]) != "ID3" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	size := int(head[6]&0x7f)<<21 | int(head[7]&0x7f)<<14 | int(head[8]&0x7f)<<7 | int(head[9]&0x7f)
	if size <= 0 || size > 32<<20 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body := make([]byte, size)
	n, _ := io.ReadFull(f, body)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(head)
	w.Write(body[:n])
}

// ---------------- settings ----------------

func settingsReply(w http.ResponseWriter) {
	mu.RLock()
	var ui any
	if len(cfg.UI) > 0 {
		ui = cfg.UI
	}
	out := map[string]any{
		"songs": cfg.Songs, "icons": cfg.Icons, "lyrics": cfg.Lyrics, "ui": ui,
		"songsFound": isDir(cfg.Songs), "iconsFound": isDir(cfg.Icons),
		"customIcon": customIconPNG() != "", "iconVersion": iconGen.Load(),
		"caps": []string{"sync", "ipa", "discord"}, // what this engine can do for the page
	}
	mu.RUnlock()
	if thumbAvailable() {
		out["caps"] = []string{"sync", "ipa", "discord", "thumb"}
	}
	writeJSON(w, out)
}

func settingsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var in struct {
			Songs  *string         `json:"songs"`
			Icons  *string         `json:"icons"`
			Lyrics *string         `json:"lyrics"`
			UI     json.RawMessage `json:"ui"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad settings", http.StatusBadRequest)
			return
		}
		clean := func(p string) string { return strings.Trim(strings.TrimSpace(p), `"`) }
		mu.Lock()
		if in.Songs != nil && clean(*in.Songs) != "" {
			cfg.Songs = clean(*in.Songs)
		}
		if in.Icons != nil && clean(*in.Icons) != "" {
			cfg.Icons = clean(*in.Icons)
		}
		if in.Lyrics != nil && clean(*in.Lyrics) != "" {
			cfg.Lyrics = clean(*in.Lyrics)
		}
		if len(in.UI) > 0 {
			if string(in.UI) == "null" {
				cfg.UI = nil
			} else {
				cfg.UI = in.UI
			}
		}
		err := saveSettings()
		mu.Unlock()
		if err != nil {
			http.Error(w, "could not save settings: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	settingsReply(w)
}

func browseHandler(w http.ResponseWriter, r *http.Request) {
	if !browsing.TryLock() {
		writeJSON(w, map[string]any{"path": "", "busy": true})
		return
	}
	defer browsing.Unlock()
	writeJSON(w, map[string]any{"path": browseFolder(r.URL.Query().Get("start"))})
}

// ---------------- custom app icon ----------------

func customIconPNG() string {
	p := filepath.Join(configDir(), "appicon.png")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

func customIconICO() string {
	m, _ := filepath.Glob(filepath.Join(configDir(), "appicon-*.ico"))
	if len(m) > 0 {
		return m[len(m)-1]
	}
	return ""
}

func removeCustomIcon() {
	os.Remove(filepath.Join(configDir(), "appicon.png"))
	m, _ := filepath.Glob(filepath.Join(configDir(), "appicon-*.ico"))
	for _, f := range m {
		os.Remove(f)
	}
}

// fit256 scales any picture to fit a transparent 256x256 square.
func fit256(src image.Image) *image.RGBA {
	const S = 256
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	scale := math.Min(float64(S)/float64(w), float64(S)/float64(h))
	dw, dh := max(1, int(math.Round(float64(w)*scale))), max(1, int(math.Round(float64(h)*scale)))
	ox, oy := (S-dw)/2, (S-dh)/2
	dst := image.NewRGBA(image.Rect(0, 0, S, S))
	for y := 0; y < dh; y++ {
		sy0 := y * h / dh
		sy1 := max(sy0+1, (y+1)*h/dh)
		for x := 0; x < dw; x++ {
			sx0 := x * w / dw
			sx1 := max(sx0+1, (x+1)*w/dw)
			var sum [4]int
			for sy := sy0; sy < sy1; sy++ {
				i := sy*rgba.Stride + sx0*4
				for sx := sx0; sx < sx1; sx++ {
					sum[0] += int(rgba.Pix[i])
					sum[1] += int(rgba.Pix[i+1])
					sum[2] += int(rgba.Pix[i+2])
					sum[3] += int(rgba.Pix[i+3])
					i += 4
				}
			}
			n := (sy1 - sy0) * (sx1 - sx0)
			o := (oy+y)*dst.Stride + (ox+x)*4
			for c := 0; c < 4; c++ {
				dst.Pix[o+c] = uint8(sum[c] / n)
			}
		}
	}
	return dst
}

func appIconHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		raw, err := io.ReadAll(io.LimitReader(r.Body, 12<<20))
		if err != nil {
			http.Error(w, "upload failed", http.StatusBadRequest)
			return
		}
		conf, _, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || conf.Width*conf.Height > 40_000_000 || conf.Width == 0 || conf.Height == 0 {
			http.Error(w, "That file is not a PNG or JPEG picture Lunar Music can read.", http.StatusBadRequest)
			return
		}
		img, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			http.Error(w, "That picture could not be read.", http.StatusBadRequest)
			return
		}
		var pngBuf bytes.Buffer
		if err := png.Encode(&pngBuf, fit256(img)); err != nil {
			http.Error(w, "could not convert the picture", http.StatusInternalServerError)
			return
		}
		// A Windows .ico can simply wrap one PNG.
		var ico bytes.Buffer
		binary.Write(&ico, binary.LittleEndian, []uint16{0, 1, 1})
		ico.Write([]byte{0, 0, 0, 0}) // 0 width/height means 256
		binary.Write(&ico, binary.LittleEndian, []uint16{1, 32})
		binary.Write(&ico, binary.LittleEndian, []uint32{uint32(pngBuf.Len()), 22})
		ico.Write(pngBuf.Bytes())

		removeCustomIcon()
		os.MkdirAll(configDir(), 0o755)
		icoName := "appicon-" + strconv.FormatInt(time.Now().Unix(), 10) + ".ico" // new name defeats Windows' icon cache
		if err := os.WriteFile(filepath.Join(configDir(), "appicon.png"), pngBuf.Bytes(), 0o644); err != nil {
			http.Error(w, "could not save the icon: "+err.Error(), http.StatusInternalServerError)
			return
		}
		os.WriteFile(filepath.Join(configDir(), icoName), ico.Bytes(), 0o644)
		iconGen.Add(1)
	case http.MethodDelete:
		removeCustomIcon()
		iconGen.Add(1)
	}
	settingsReply(w)
}

// ---------------- sync helpers ----------------
//
// Syncing with Google Drive is run by the page. The page cannot read files or talk to Google
// directly, so the engine does a few simple jobs for it: list the music files, make a web request
// to Google, send one file up, bring one file down, delete one synced file.

type hostReq struct {
	Op      string            `json:"op"`
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Root    string            `json:"root"`
	File    string            `json:"file"`
}

// allowedURL: the page may only reach Google's sign-in and Drive servers.
func allowedURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme == "https" && (u.Host == "oauth2.googleapis.com" || u.Host == "www.googleapis.com") {
		return true
	}
	for _, h := range strings.Split(os.Getenv("LUNAR_SYNC_ALLOW"), ",") { // stand-in server, for testing
		if h != "" && u.Host == h {
			return true
		}
	}
	return false
}

func syncRoot(name string) (dir string, exts []string) {
	switch name {
	case "songs":
		return songsDir(), []string{".mp3"}
	case "icons":
		return iconsDir(), []string{".png"}
	case "lyrics":
		return lyricsDir(), []string{".lrc", ".txt"}
	}
	return "", nil
}

// syncPath turns (root, "sub/file.mp3") into a real path, refusing anything outside the folder
// or of the wrong type.
func syncPath(root, rel string) (string, bool) {
	dir, exts := syncRoot(root)
	if dir == "" || rel == "" {
		return "", false
	}
	rel = filepath.FromSlash(rel)
	full := filepath.Join(dir, rel)
	back, err := filepath.Rel(dir, full)
	if err != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	for _, e := range exts {
		if strings.EqualFold(filepath.Ext(full), e) {
			return full, true
		}
	}
	return "", false
}

func syncFiles() map[string]any {
	out := map[string]any{}
	for _, root := range []string{"songs", "icons", "lyrics"} {
		dir, exts := syncRoot(root)
		files := []map[string]any{}
		found := isDir(dir)
		if found {
			for _, ext := range exts {
				for _, rel := range walk(dir, ext) {
					if st, err := os.Stat(filepath.Join(dir, rel)); err == nil {
						files = append(files, map[string]any{"file": filepath.ToSlash(rel), "size": st.Size(), "mtime": st.ModTime().Unix()})
					}
				}
			}
		}
		out[root] = map[string]any{"found": found, "files": files}
	}
	return out
}

func hostHandler(w http.ResponseWriter, r *http.Request) {
	reply := func(result any, err string) {
		if err != "" {
			writeJSON(w, map[string]any{"ok": false, "error": err})
		} else {
			writeJSON(w, map[string]any{"ok": true, "result": result})
		}
	}
	var in hostReq
	if r.Method != http.MethodPost || json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&in) != nil {
		reply(nil, "bad request")
		return
	}
	newRequest := func(body io.Reader) (*http.Request, bool) {
		if !allowedURL(in.URL) {
			return nil, false
		}
		method := in.Method
		if method == "" {
			method = http.MethodGet
		}
		req, err := http.NewRequest(method, in.URL, body)
		if err != nil {
			return nil, false
		}
		for k, v := range in.Headers {
			req.Header.Set(k, v)
		}
		return req, true
	}
	snippet := func(body io.Reader, max int64) string {
		b, _ := io.ReadAll(io.LimitReader(body, max))
		return string(b)
	}

	switch in.Op {
	case "files":
		reply(syncFiles(), "")

	case "http":
		var body io.Reader
		if in.Body != "" {
			body = strings.NewReader(in.Body)
		}
		req, ok := newRequest(body)
		if !ok {
			reply(nil, "address not allowed")
			return
		}
		client := http.Client{Timeout: 60 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			reply(nil, "no connection: "+err.Error())
			return
		}
		defer resp.Body.Close()
		reply(map[string]any{"status": resp.StatusCode, "body": snippet(resp.Body, 16<<20), "location": resp.Header.Get("Location")}, "")

	case "upload":
		full, ok := syncPath(in.Root, in.File)
		if !ok {
			reply(nil, "bad file")
			return
		}
		f, err := os.Open(full)
		if err != nil {
			reply(nil, "cannot read file")
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			reply(nil, "cannot read file")
			return
		}
		req, ok := newRequest(f)
		if !ok {
			reply(nil, "address not allowed")
			return
		}
		req.ContentLength = st.Size()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			reply(nil, "no connection: "+err.Error())
			return
		}
		defer resp.Body.Close()
		reply(map[string]any{"status": resp.StatusCode, "body": snippet(resp.Body, 1<<20)}, "")

	case "download":
		full, ok := syncPath(in.Root, in.File)
		if !ok {
			reply(nil, "bad file")
			return
		}
		req, ok := newRequest(nil)
		if !ok {
			reply(nil, "address not allowed")
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			reply(nil, "no connection: "+err.Error())
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			reply(map[string]any{"status": resp.StatusCode, "body": snippet(resp.Body, 1<<16)}, "")
			return
		}
		if os.MkdirAll(filepath.Dir(full), 0o755) != nil {
			reply(nil, "cannot create folder")
			return
		}
		tmp := full + ".part"
		out, err := os.Create(tmp)
		if err != nil {
			reply(nil, "cannot write file")
			return
		}
		n, err := io.Copy(out, resp.Body)
		out.Close()
		if err != nil || os.Rename(tmp, full) != nil {
			os.Remove(tmp)
			reply(nil, "download was cut off")
			return
		}
		reply(map[string]any{"status": 200, "size": n}, "")

	case "delete":
		full, ok := syncPath(in.Root, in.File)
		if !ok {
			reply(nil, "bad file")
			return
		}
		os.Remove(full)
		reply(map[string]any{}, "")

	default:
		reply(nil, "unknown request")
	}
}

// ---------------- auto-update ----------------
//
// Almost all of Lunar Music is one page (app.html). The exe carries a copy and also downloads
// the newest copy from the GitHub repository, so new features arrive without a new exe.
// A page that needs a newer engine than this one (see "lunar-engine" in app.html) is skipped.

const (
	engineLevel = 1 // raise this, and the matching number in app.html, when the page starts needing new engine code
	updateURL   = "https://raw.githubusercontent.com/mpfnscripts/lunar-music-iosfixed/main/LunarMusic/app.html"
)

var (
	pageMu    sync.RWMutex
	page      []byte // the page being served
	pageSum   string
	pageStale atomic.Bool // a newer page exists but needs a newer exe
)

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// requiredLevel is the engine level a page asks for; ok is false if it is not a Lunar Music page.
func requiredLevel(b []byte) (level int, ok bool) {
	marker := []byte(`name="lunar-engine" content="`)
	i := bytes.Index(b, marker)
	if len(b) < 20000 || !utf8.Valid(b) || !bytes.Contains(b, []byte("<title>Lunar Music</title>")) || i < 0 {
		return 0, false
	}
	rest := b[i+len(marker):]
	n := 0
	for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
		level = level*10 + int(rest[n]-'0')
		n++
	}
	return level, n > 0
}

// loadPage picks a downloaded page if it was fetched while this same exe was in use,
// otherwise the built-in one (so replacing the exe with a newer one always wins).
// pageVersion reads the version a page says it is (lunar-version, like "2.8") as a number.
// Pages from before the version mark count as 0, so they are never newer than one that has it.
func pageVersion(b []byte) int {
	marker := []byte(`name="lunar-version" content="`)
	i := bytes.Index(b, marker)
	if i < 0 {
		return 0
	}
	rest := b[i+len(marker):]
	if j := bytes.IndexByte(rest, '"'); j > 0 && j < 16 {
		parts := strings.SplitN(string(rest[:j]), ".", 2)
		major, _ := strconv.Atoi(parts[0])
		minor := 0
		if len(parts) == 2 {
			minor, _ = strconv.Atoi(parts[1])
		}
		return major*1000 + minor
	}
	return 0
}

func loadPage() {
	p := appHTML
	if build, err := os.ReadFile(filepath.Join(configDir(), "page.build")); err == nil && strings.TrimSpace(string(build)) == sum(appHTML) {
		if cached, err := os.ReadFile(filepath.Join(configDir(), "page.html")); err == nil {
			if level, ok := requiredLevel(cached); ok && level <= engineLevel && pageVersion(cached) >= pageVersion(appHTML) {
				p = cached
			}
		}
	}
	pageMu.Lock()
	page, pageSum = p, sum(p)
	pageMu.Unlock()
}

func checkForUpdate() {
	url := updateURL
	if v := os.Getenv("LUNAR_UPDATE_URL"); v != "" {
		url = v
	}
	client := http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return
	}
	level, ok := requiredLevel(data)
	pageMu.RLock()
	same := sum(data) == pageSum
	older := pageVersion(data) <= pageVersion(page) // GitHub can briefly serve an old copy; never go backwards
	pageMu.RUnlock()
	if !same && older {
		return
	}
	if !ok || same {
		if same {
			pageStale.Store(false)
		}
		return
	}
	if level > engineLevel {
		pageStale.Store(true)
		return
	}
	dir := configDir()
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	tmp := filepath.Join(dir, "page.html.tmp")
	if os.WriteFile(tmp, data, 0o644) != nil || os.Rename(tmp, filepath.Join(dir, "page.html")) != nil {
		return
	}
	if os.WriteFile(filepath.Join(dir, "page.build"), []byte(sum(appHTML)), 0o644) != nil {
		return
	}
	pageMu.Lock()
	page, pageSum = data, sum(data)
	pageMu.Unlock()
	pageStale.Store(false)
}

// shutdown ends Lunar Music, taking its tray icon away first.
func shutdown() {
	removeTray()
	os.Exit(0)
}

// ---------------- startup ----------------

func runningVersion() string {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(appURL + "api/version")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ""
	}
	buf := make([]byte, 32)
	n, _ := resp.Body.Read(buf)
	return string(buf[:n])
}

func main() {
	if p := os.Getenv("LUNAR_PORT"); p != "" { // for testing two copies side by side
		addr = "127.0.0.1:" + p
		appURL = "http://" + addr + "/"
	}
	prepareProcess()
	loadSettings()
	loadPage()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// Something already holds the port. If it is this same version, just show a window;
		// if it is an older Lunar Music, ask it to quit and take over.
		if runningVersion() != version {
			if resp, e := http.Get(appURL + "api/quit"); e == nil {
				resp.Body.Close()
			}
			for i := 0; i < 10 && err != nil; i++ {
				time.Sleep(300 * time.Millisecond)
				ln, err = net.Listen("tcp", addr)
			}
		}
		if err != nil {
			// Lunar Music is already running: ask it to bring its window forward (or open one).
			allowForeground()
			c := http.Client{Timeout: 3 * time.Second}
			if resp, e := c.Get(appURL + "api/show"); e == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return
				}
			}
			showPlayer()
			return
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		pageMu.RLock()
		p, s := page, pageSum
		pageMu.RUnlock()
		w.Write(p)
		fmt.Fprintf(w, "\n<script>window.LUNAR_PAGE=%q</script>\n", s) // lets the page notice when a newer one is ready
	})
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		pageMu.RLock()
		s := pageSum
		pageMu.RUnlock()
		if pageStale.Load() {
			s += ";stale"
		}
		w.Write([]byte("page:" + s))
	})
	mux.HandleFunc("/api/library", library)
	mux.HandleFunc("/api/settings", settingsHandler)
	mux.HandleFunc("/api/lyrics", lyricsHandler)
	mux.HandleFunc("/api/host", hostHandler)
	mux.HandleFunc("/api/ipa", ipaHandler)
	mux.HandleFunc("/api/presence", presenceHandler)
	mux.HandleFunc("/id3", id3Handler)
	mux.HandleFunc("/api/browse", browseHandler)
	mux.HandleFunc("/api/appicon", appIconHandler)
	mux.HandleFunc("/appicon.png", func(w http.ResponseWriter, r *http.Request) {
		p := customIconPNG()
		if p == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, p)
	})
	mux.HandleFunc("/api/thumb", thumbHandler)
	mux.HandleFunc("/api/show", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
		go showPlayer()
	})
	mux.HandleFunc("/api/version", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(version)) })
	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("bye"))
		go func() { time.Sleep(200 * time.Millisecond); shutdown() }()
	})
	mux.HandleFunc("/song", fileHandler(songsDir, ".mp3", "audio/mpeg"))
	mux.HandleFunc("/icon", fileHandler(iconsDir, ".png", "image/png"))

	lastPing.Store(time.Now().Unix())
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only answer this computer's own browser, and only let the player page change things.
		if h, _, _ := net.SplitHostPort(r.Host); h != "127.0.0.1" && h != "localhost" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); r.Method != http.MethodGet && o != "" &&
			o != "http://"+addr && o != "http://localhost"+addr[strings.LastIndex(addr, ":"):] {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		lastPing.Store(time.Now().Unix())
		mux.ServeHTTP(w, r)
	})

	go func() {
		for range time.Tick(5 * time.Second) {
			// With the tray icon showing, Lunar Music keeps running until Quit is chosen there.
			// Without it (if the icon could not be created), it ends a while after the window closes.
			if !trayActive() && time.Now().Unix()-lastPing.Load() > idleSeconds {
				shutdown()
			}
		}
	}()

	go func() { // look for a newer page now, then every half hour
		for {
			checkForUpdate()
			wait := 30 * time.Minute
			if v, err := strconv.Atoi(os.Getenv("LUNAR_UPDATE_EVERY")); err == nil && v > 0 {
				wait = time.Duration(v) * time.Second // for testing
			}
			time.Sleep(wait)
		}
	}()

	go runTray()
	if startWebView(appURL) {
		go closeBrowserWindows() // a window an older version opened in Edge
	} else {
		openWindow(appURL) // no WebView2 on this PC: use an Edge/Chrome app window as before
		go brandWindows()
	}
	if err := http.Serve(ln, handler); err != nil {
		showError("Lunar Music stopped unexpectedly.\n\n" + err.Error())
	}
}
