package main

// "Get the newest iPhone app": fetch the latest LunarMusic.ipa from GitHub into the folder that
// holds the songs folder (for example G:\MUSICMAN), then show it in Explorer and open Sideloadly,
// so installing it is a drag and a click.

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	ipaInfoURL = "https://api.github.com/repos/mpfnscripts/lunar-music-iosfixed/releases/tags/latest"
	ipaName    = "LunarMusic.ipa"
)

type ipaRelease struct {
	Updated string `json:"updated"` // when GitHub built it
	Size    int64  `json:"size"`
	URL     string `json:"-"`
}

type ipaHave struct {
	Updated string `json:"updated"`
	Version string `json:"version"` // the player version at the time it was fetched
	Path    string `json:"path"`
}

var (
	ipaMu      sync.Mutex
	ipaLatest  *ipaRelease
	ipaChecked time.Time
	ipaBusy    bool
)

func ipaInfoAddress() string {
	if v := os.Getenv("LUNAR_IPA_API"); v != "" { // stand-in server, for testing
		return v
	}
	return ipaInfoURL
}

// ipaTarget is <folder above the songs folder>\LunarMusic.ipa.
func ipaTarget() (string, bool) {
	songs := songsDir()
	if !isDir(songs) {
		return "", false
	}
	parent := filepath.Dir(filepath.Clean(songs))
	if parent == "" || parent == "." {
		return "", false
	}
	return filepath.Join(parent, ipaName), true
}

func ipaHaveFile() string { return filepath.Join(configDir(), "ipa.json") }

func loadIpaHave() ipaHave {
	var h ipaHave
	if b, err := os.ReadFile(ipaHaveFile()); err == nil {
		json.Unmarshal(b, &h)
	}
	return h
}

// latestIpa asks GitHub about the newest build, at most every ten minutes.
func latestIpa(force bool) *ipaRelease {
	ipaMu.Lock()
	defer ipaMu.Unlock()
	if !force && time.Since(ipaChecked) < 10*time.Minute {
		return ipaLatest
	}
	ipaChecked = time.Now()
	req, err := http.NewRequest(http.MethodGet, ipaInfoAddress(), nil)
	if err != nil {
		return ipaLatest
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "LunarMusic")
	client := http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ipaLatest
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ipaLatest
	}
	var rel struct {
		Assets []struct {
			Name    string `json:"name"`
			Size    int64  `json:"size"`
			Updated string `json:"updated_at"`
			URL     string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel) != nil {
		return ipaLatest
	}
	for _, a := range rel.Assets {
		if a.Name == ipaName && a.URL != "" {
			ipaLatest = &ipaRelease{Updated: a.Updated, Size: a.Size, URL: a.URL}
			break
		}
	}
	return ipaLatest
}

func ipaStatus(force bool) map[string]any {
	target, ok := ipaTarget()
	have := loadIpaHave()
	exists := false
	if have.Path != "" {
		if st, err := os.Stat(have.Path); err == nil && !st.IsDir() {
			exists = true
		}
	}
	out := map[string]any{
		"target": target, "targetOK": ok, "have": have, "haveExists": exists,
		"sideloadly": findSideloadly() != "", "latest": nil,
	}
	if l := latestIpa(force); l != nil {
		out["latest"] = l
	}
	return out
}

func downloadIpa(version string) error {
	target, ok := ipaTarget()
	if !ok {
		return errText("Your songs folder was not found, so there is nowhere to put the iPhone app. Check the folder in Settings.")
	}
	l := latestIpa(true)
	if l == nil {
		return errText("Could not reach GitHub to find the newest iPhone app. Check your internet connection.")
	}
	client := http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(l.URL)
	if err != nil {
		return errText("The download did not start: " + err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errText("GitHub answered " + resp.Status + " instead of the file.")
	}
	tmp := target + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return errText("Could not write to " + filepath.Dir(target) + ".")
	}
	n, err := io.Copy(out, io.LimitReader(resp.Body, 500<<20))
	out.Close()
	if err != nil || n < 1000 || (l.Size > 0 && n != l.Size) {
		os.Remove(tmp)
		return errText("The download was cut off. Try again.")
	}
	os.Remove(target)
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return errText("Could not save " + target + ". Is it open in another program?")
	}
	have := ipaHave{Updated: l.Updated, Version: version, Path: target}
	if b, err := json.Marshal(have); err == nil {
		os.MkdirAll(configDir(), 0o755)
		os.WriteFile(ipaHaveFile(), b, 0o644)
	}
	return nil
}

type errText string

func (e errText) Error() string { return string(e) }

func ipaHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, ipaStatus(r.URL.Query().Get("fresh") == "1"))
		return
	}
	var in struct {
		Action  string `json:"action"`
		Version string `json:"version"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in)
	switch in.Action {
	case "download":
		ipaMu.Lock()
		busy := ipaBusy
		ipaBusy = true
		ipaMu.Unlock()
		if busy {
			writeJSON(w, map[string]any{"ok": false, "error": "Already downloading."})
			return
		}
		err := downloadIpa(in.Version)
		ipaMu.Lock()
		ipaBusy = false
		ipaMu.Unlock()
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "status": ipaStatus(false)})
	case "open":
		have := loadIpaHave()
		if have.Path == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "Download the iPhone app first."})
			return
		}
		if _, err := os.Stat(have.Path); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "LunarMusic.ipa is no longer in " + filepath.Dir(have.Path) + ". Download it again."})
			return
		}
		showInFolder(have.Path)
		launched := false
		if s := findSideloadly(); s != "" {
			launched = launchFile(s)
		}
		writeJSON(w, map[string]any{"ok": true, "sideloadly": launched})
	default:
		writeJSON(w, map[string]any{"ok": false, "error": "unknown request"})
	}
}
