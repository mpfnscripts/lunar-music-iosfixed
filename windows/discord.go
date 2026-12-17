package main

// Discord Rich Presence: shows "Listening to Lunar Music" on the user's Discord profile, with the
// song, the artist, a picture and a progress bar. It talks to the Discord app running on this PC
// through Discord's local connection (a named pipe on Windows), so nothing goes through a server.
//
// The page tells the engine what is playing (POST /api/presence); a single worker keeps Discord
// in step, never more often than Discord allows.

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	moonImage      = "https://raw.githubusercontent.com/mpfnscripts/lunar-music-iosfixed/main/LunarMusic/Assets.xcassets/AppIcon.appiconset/icon.png"
	presenceGap    = 5 * time.Second  // Discord allows about five updates every 20 seconds
	pausedForget   = 5 * time.Minute  // clear the status after this long paused
	windowGoneWait = 70 * time.Second // the window pings every 20 s; after this, it was closed
)

type presenceWant struct {
	On      bool    `json:"on"`
	ID      string  `json:"id"`
	Cover   bool    `json:"cover"`
	File    string  `json:"file"`
	Title   string  `json:"title"`
	Artist  string  `json:"artist"`
	Playing bool    `json:"playing"`
	Pos     float64 `json:"pos"`
	Dur     float64 `json:"dur"`
	at      time.Time
}

var (
	presMu      sync.Mutex
	presWant    presenceWant
	presDirty   bool
	presState   = "off" // off, connecting, connected, no-discord, bad-id
	presUser    = ""
	presStarted bool
	coverMu     sync.Mutex
	coverCache  = map[string]string{}
)

// ---- Discord's local connection ----

type discordConn struct {
	rw io.ReadWriteCloser
}

func (c *discordConn) send(op uint32, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	head := make([]byte, 8)
	binary.LittleEndian.PutUint32(head[0:], op)
	binary.LittleEndian.PutUint32(head[4:], uint32(len(body)))
	_, err = c.rw.Write(append(head, body...))
	return err
}

// read returns the next message, answering Discord's pings on the way.
func (c *discordConn) read() (uint32, map[string]any, error) {
	for {
		head := make([]byte, 8)
		if _, err := io.ReadFull(c.rw, head); err != nil {
			return 0, nil, err
		}
		op := binary.LittleEndian.Uint32(head[0:])
		n := binary.LittleEndian.Uint32(head[4:])
		if n > 1<<20 {
			return 0, nil, errors.New("message too large")
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(c.rw, body); err != nil {
			return 0, nil, err
		}
		var msg map[string]any
		json.Unmarshal(body, &msg)
		if op == 3 { // PING
			c.send(4, msg)
			continue
		}
		return op, msg, nil
	}
}

func (c *discordConn) close() { c.rw.Close() }

func discordConnect(clientID string) (*discordConn, string, error) {
	rw, err := openDiscordPipe()
	if err != nil {
		return nil, "no-discord", err
	}
	c := &discordConn{rw: rw}
	if err := c.send(0, map[string]any{"v": 1, "client_id": clientID}); err != nil {
		c.close()
		return nil, "no-discord", err
	}
	op, msg, err := c.read()
	if err != nil {
		c.close()
		return nil, "bad-id", err // Discord hangs up on an application ID it does not know
	}
	if op == 2 || msg["evt"] != "READY" {
		c.close()
		return nil, "bad-id", errors.New("discord refused")
	}
	if data, ok := msg["data"].(map[string]any); ok {
		if u, ok := data["user"].(map[string]any); ok {
			name, _ := u["global_name"].(string)
			if name == "" {
				name, _ = u["username"].(string)
			}
			presMu.Lock()
			presUser = name
			presMu.Unlock()
		}
	}
	return c, "connected", nil
}

func (c *discordConn) setActivity(activity any) error {
	nonce := strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := c.send(1, map[string]any{"cmd": "SET_ACTIVITY", "args": map[string]any{"pid": os.Getpid(), "activity": activity}, "nonce": nonce}); err != nil {
		return err
	}
	_, msg, err := c.read()
	if err != nil {
		return err
	}
	if msg["evt"] == "ERROR" {
		return errors.New("discord rejected the status")
	}
	return nil
}

// ---- what to show ----

// fit keeps text within Discord's 2 to 128 character limits.
func fit(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 128 {
		r := []rune(s)
		s = string(r[:127]) + "…"
	}
	for utf8.RuneCountInString(s) < 2 {
		s += " "
	}
	return s
}

// coverFor looks up a song's cover art on Apple's public music search, once per song.
func coverFor(title, artist string) string {
	key := strings.ToLower(artist + "\x00" + title)
	coverMu.Lock()
	if v, ok := coverCache[key]; ok {
		coverMu.Unlock()
		return v
	}
	coverMu.Unlock()
	found := ""
	base := "https://itunes.apple.com/search"
	if v := os.Getenv("LUNAR_COVER_API"); v != "" {
		base = v
	}
	q := url.Values{"term": {strings.TrimSpace(artist + " " + title)}, "media": {"music"}, "entity": {"song"}, "limit": {"1"}}
	client := http.Client{Timeout: 8 * time.Second}
	if resp, err := client.Get(base + "?" + q.Encode()); err == nil {
		var r struct {
			Results []struct {
				Art string `json:"artworkUrl100"`
			} `json:"results"`
		}
		if resp.StatusCode == 200 && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r) == nil && len(r.Results) > 0 {
			found = strings.Replace(r.Results[0].Art, "100x100bb", "512x512bb", 1)
		}
		resp.Body.Close()
	} else {
		return "" // offline: try again next time
	}
	coverMu.Lock()
	coverCache[key] = found
	coverMu.Unlock()
	return found
}

func activityFor(w presenceWant) map[string]any {
	state := "Lunar Music"
	if w.Artist != "" {
		state = "by " + w.Artist
	}
	if !w.Playing {
		state = "Paused · " + state
	}
	assets := map[string]any{"large_image": moonImage, "large_text": "Lunar Music"}
	if w.Cover {
		if art := coverFor(w.Title, w.Artist); art != "" {
			assets = map[string]any{"large_image": art, "large_text": fit(w.Title), "small_image": moonImage, "small_text": "Lunar Music"}
		}
	}
	a := map[string]any{
		"type":                2, // "Listening to"
		"status_display_type": 2, // the status line shows the song rather than the app's name
		"details":             fit(w.Title),
		"state":               fit(state),
		"assets":              assets,
		"instance":            false,
	}
	if w.Playing && w.Dur > 0 {
		pos := math.Min(w.Pos+time.Since(w.at).Seconds(), w.Dur)
		start := time.Now().Add(-time.Duration(pos * float64(time.Second)))
		a["timestamps"] = map[string]any{"start": start.UnixMilli(), "end": start.Add(time.Duration(w.Dur * float64(time.Second))).UnixMilli()}
	}
	return a
}

// ---- the worker ----

func presenceWorker() {
	var conn *discordConn
	connID := ""
	var lastSend, lastTry time.Time
	triedID := ""
	showing := false
	tick := time.Second
	if os.Getenv("LUNAR_DISCORD_FAST") != "" { // for testing
		tick = 100 * time.Millisecond
	}
	setState := func(s string) { presMu.Lock(); presState = s; presMu.Unlock() }
	drop := func() {
		if conn != nil {
			conn.close()
			conn = nil
		}
		showing = false
	}
	for {
		time.Sleep(tick)
		presMu.Lock()
		w, dirty := presWant, presDirty
		presMu.Unlock()

		gone := time.Now().Unix()-lastPing.Load() > int64(windowGoneWait/time.Second)
		pausedLong := !w.Playing && !w.at.IsZero() && time.Since(w.at) > pausedForget
		want := w.On && w.ID != "" && w.Title != "" && !gone && !pausedLong

		if !w.On || w.ID == "" {
			if conn != nil {
				conn.setActivity(nil)
			}
			drop()
			setState("off")
			continue
		}
		if conn != nil && connID != w.ID { // a different application ID was entered
			drop()
		}
		if conn == nil {
			if !want || (time.Since(lastTry) < 15*time.Second && triedID == w.ID) { // a new ID is tried straight away
				continue
			}
			lastTry, triedID = time.Now(), w.ID
			setState("connecting")
			c, st, err := discordConnect(w.ID)
			setState(st)
			if err != nil {
				continue
			}
			conn, connID, dirty = c, w.ID, true
		}
		if !want {
			if showing {
				if conn.setActivity(nil) != nil {
					drop()
					setState("no-discord")
					continue
				}
				showing = false
			}
			continue
		}
		if !dirty && showing {
			continue
		}
		if time.Since(lastSend) < presenceGap {
			continue
		}
		presMu.Lock()
		presDirty = false
		presMu.Unlock()
		lastSend = time.Now()
		if err := conn.setActivity(activityFor(w)); err != nil {
			drop()
			setState("no-discord")
			presMu.Lock()
			presDirty = true
			presMu.Unlock()
			continue
		}
		showing = true
		setState("connected")
	}
}

func presenceHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var in presenceWant
		if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in) == nil {
			in.ID = strings.TrimSpace(in.ID)
			in.at = time.Now()
			presMu.Lock()
			presWant = in
			presDirty = true
			if !presStarted {
				presStarted = true
				go presenceWorker()
			}
			presMu.Unlock()
		}
	}
	presMu.Lock()
	out := map[string]any{"state": presState, "user": presUser}
	presMu.Unlock()
	writeJSON(w, out)
}
