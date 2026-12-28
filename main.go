package main

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed ui/index.html
var indexHTML []byte

//go:embed ui/page.js
var pageJS string

const (
	stallTime = 60 * time.Second
	failsafe  = 5 * time.Minute
)

type Quality struct{ W, H, FPS, Bitrate int }

var qualities = map[string]Quality{
	"high":     {1920, 1080, 30, 3_000_000},
	"standard": {1920, 1080, 15, 1_500_000},
	"720p30":   {1280, 720, 30, 1_200_000},
	"small":    {1280, 720, 15, 700_000},
}

type Video struct {
	ID       int     `json:"id"`
	Link     string  `json:"link"`
	Page     string  `json:"page"`
	Src      string  `json:"src"`
	Title    string  `json:"title"`
	Duration float64 `json:"duration"`
	Status   string  `json:"status"` // "", queued, recording, done, problem
	Note     string  `json:"note"`
}
type State struct {
	Busy       bool    `json:"busy"`
	Running    bool    `json:"running"`
	Recording  bool    `json:"recording"`
	Paused     bool    `json:"paused"`
	Sound      bool    `json:"sound"`
	Message    string  `json:"message"`
	Level      string  `json:"level"`
	Videos     []Video `json:"videos"`
	Current    int     `json:"current"`
	Total      int     `json:"total"`
	Elapsed    float64 `json:"elapsed"`
	Limit      float64 `json:"limit"`
	Position   float64 `json:"position"`
	Duration   float64 `json:"duration"`
	Bytes      int64   `json:"bytes"`
	DefaultDir string  `json:"defaultDir"`
	Area       []Video `json:"area"`
	Box        *Box    `json:"box"`
}
type App struct {
	mu            sync.Mutex
	st            State
	cdp           *CDP
	key           string
	dataDir       string
	control       string // control page target id / session
	controlSess   string
	page, pageSes string
	frames        map[string]string // iframe target id -> session
	file          *os.File
	skip          chan struct{} // ends the current video
	halt          chan struct{} // ends the whole queue
	resume        chan struct{}
	quit          chan struct{}
	quitOnce      sync.Once
}

func (a *App) say(level, format string, v ...any) {
	a.mu.Lock()
	a.st.Level, a.st.Message = level, fmt.Sprintf(format, v...)
	a.mu.Unlock()
}

func (a *App) event(session, method string, p json.RawMessage) {
	switch method {
	case "Target.attachedToTarget":
		var e struct {
			SessionID  string `json:"sessionId"`
			TargetInfo struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
			} `json:"targetInfo"`
		}
		json.Unmarshal(p, &e)
		if e.TargetInfo.Type == "iframe" {
			a.mu.Lock()
			a.frames[e.TargetInfo.TargetID] = e.SessionID
			a.mu.Unlock()
		}
	case "Target.targetDestroyed":
		var e struct {
			TargetID string `json:"targetId"`
		}
		json.Unmarshal(p, &e)
		a.mu.Lock()
		if e.TargetID == a.page {
			a.page, a.pageSes = "", ""
		}
		isControl := e.TargetID == a.control
		a.mu.Unlock()
		if isControl {
			a.quitOnce.Do(func() { close(a.quit) })
		}
	}
}

func (a *App) attach(target string) (string, error) {
	var r struct {
		SessionID string `json:"sessionId"`
	}
	err := a.cdp.Call("", "Target.attachToTarget", M{"targetId": target, "flatten": true}, 10*time.Second, &r)
	return r.SessionID, err
}

func (a *App) pageSession() string { a.mu.Lock(); defer a.mu.Unlock(); return a.pageSes }

func checkLink(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("Not a full link: %s", raw)
	}
	return nil
}

// open loads a link in the video window. Going through a blank page forces a real
// reload when two links differ only after the "#".
func (a *App) open(raw string) error {
	if err := checkLink(raw); err != nil {
		return err
	}
	s := a.pageSession()
	if s == "" {
		var t struct {
			TargetID string `json:"targetId"`
		}
		if err := a.cdp.Call("", "Target.createTarget", M{"url": "about:blank", "newWindow": true}, 20*time.Second, &t); err != nil {
			return err
		}
		var err error
		if s, err = a.attach(t.TargetID); err != nil {
			return err
		}
		a.mu.Lock()
		a.page, a.pageSes = t.TargetID, s
		a.mu.Unlock()
		a.cdp.Call(s, "Target.setAutoAttach", M{"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true}, 10*time.Second, nil)
	} else if err := a.cdp.Call(s, "Page.navigate", M{"url": "about:blank"}, 20*time.Second, nil); err != nil {
		return err
	}
	a.mu.Lock()
	a.frames = map[string]string{}
	a.mu.Unlock()
	var r struct {
		ErrorText string `json:"errorText"`
	}
	if err := a.cdp.Call(s, "Page.navigate", M{"url": raw}, 60*time.Second, &r); err != nil {
		return err
	}
	if r.ErrorText != "" {
		return fmt.Errorf("Couldn't load the page: %s", r.ErrorText)
	}
	return nil
}

func (a *App) inject(s string) error {
	host := "player.vimeo.com"
	if h := os.Getenv("VR_TEST_HOST"); h != "" {
		host = h
	}
	return a.cdp.Eval(s, strings.Replace(pageJS, "__PLAYER_HOST__", host, 1), 10*time.Second, nil)
}

func (a *App) halted() bool {
	a.mu.Lock()
	h := a.halt
	a.mu.Unlock()
	select {
	case <-h:
		return true
	default:
		return false
	}
}

// waitPlayers returns the number of players once it has stopped growing.
func (a *App) waitPlayers(wait time.Duration) int {
	s, n, last, stable := a.pageSession(), 0, 0, 0
	for end := time.Now().Add(wait); time.Now().Before(end) && !a.halted(); time.Sleep(500 * time.Millisecond) {
		if a.inject(s) != nil || a.cdp.Eval(s, "__vr.count()", 5*time.Second, &n) != nil {
			n = 0
		}
		if n > 0 && n == last {
			if stable++; stable >= 3 {
				break
			}
		} else {
			stable = 0
		}
		last = n
	}
	return n
}

func (a *App) scan(links []string) error {
	if len(links) == 0 {
		return errors.New("Paste at least one link.")
	}
	for _, l := range links {
		if err := checkLink(l); err != nil {
			return err
		}
	}
	var all []Video
	var empty []string
	seen := map[string]bool{}
	for i, l := range links {
		if a.halted() {
			break
		}
		a.say("", "Looking for videos: link %d of %d", i+1, len(links))
		var found []Video
		page := ""
		if err := a.open(l); err == nil && a.waitPlayers(15*time.Second) > 0 {
			s := a.pageSession()
			a.cdp.Eval(s, "document.title", 5*time.Second, &page)
			a.cdp.Eval(s, "__vr.list()", 60*time.Second, &found)
		}
		if len(found) == 0 {
			empty = append(empty, l)
			continue
		}
		for _, v := range found {
			if seen[v.Src] {
				continue // the same video reached through another link
			}
			seen[v.Src] = true
			v.ID, v.Link, v.Page = len(all), l, page
			all = append(all, v)
		}
		a.mu.Lock()
		a.st.Videos = append([]Video(nil), all...)
		a.mu.Unlock()
	}
	a.mu.Lock()
	a.st.Videos = all
	a.mu.Unlock()
	if len(empty) > 0 {
		a.say("err", "Found %d videos. None found at:\n%s\nCheck that you're signed in and the videos are visible, then try again.", len(all), strings.Join(empty, "\n"))
	} else {
		a.say("", "Found %d videos.", len(all))
	}
	return nil
}

func (a *App) mark(id int, status, note string) {
	a.mu.Lock()
	v := append([]Video(nil), a.st.Videos...)
	v[id].Status, v[id].Note = status, note
	a.st.Videos = v
	a.mu.Unlock()
}

var errPage = errors.New("page")   // the video isn't on the page: probably signed out
var errFatal = errors.New("fatal") // no point continuing the queue

func (a *App) queue(ids []int, dir string, max float64, q Quality) error {
	if !filepath.IsAbs(dir) {
		return errors.New("Enter a full folder path, for example C:\\Videos")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("Can't use that folder: %w", err)
	}
	a.mu.Lock()
	vids := append([]Video(nil), a.st.Videos...)
	a.mu.Unlock()
	var jobs []Video
	for _, id := range ids {
		if id >= 0 && id < len(vids) {
			jobs = append(jobs, vids[id])
			a.mark(id, "queued", "")
		}
	}
	if len(jobs) == 0 {
		return errors.New("Tick at least one video.")
	}
	a.mu.Lock()
	a.st.Running, a.st.Total = true, len(jobs)
	a.mu.Unlock()
	awake := stayAwake()
	defer awake()
	loaded, good, bad := "", 0, 0
	stopNote := ""
	for i := 0; i < len(jobs) && stopNote == ""; i++ {
		v := jobs[i]
		a.mu.Lock()
		a.skip = make(chan struct{})
		a.st.Current = i + 1
		a.mu.Unlock()
		a.mark(v.ID, "recording", "")
		var ok bool
		var note string
		var err error
		for try := 0; try < 2; try++ {
			a.say("", "Preparing %d of %d...", i+1, len(jobs))
			if loaded != v.Link || a.pageSession() == "" || try > 0 {
				if err = a.open(v.Link); err == nil {
					loaded = v.Link
				}
			}
			for err == nil {
				if ok, note, err = a.record(v, dir, max, q); !errors.Is(err, errPage) || a.halted() {
					break
				}
				if !a.pause("The video isn't on the page. If you've been signed out, sign in on the video page, then press Continue.") {
					break
				}
				if a.skipped() {
					break
				}
				err = a.open(v.Link)
			}
			if err == nil || errors.Is(err, errFatal) || errors.Is(err, errPage) || a.halted() || a.skipped() {
				break
			}
		}
		switch {
		case err != nil && (a.halted() || a.skipped()):
			a.mark(v.ID, "problem", "Skipped, nothing recorded.")
			bad++
		case err != nil:
			n := strings.TrimPrefix(strings.TrimPrefix(err.Error(), "fatal: "), "page: ")
			a.mark(v.ID, "problem", n)
			bad++
			if errors.Is(err, errFatal) {
				stopNote = "Queue stopped: " + n
			}
		case ok:
			a.mark(v.ID, "done", note)
			good++
		default:
			a.mark(v.ID, "problem", note)
			bad++
		}
		select {
		case <-a.cdp.Closed:
			stopNote = "The browser was closed."
		default:
		}
		if a.halted() {
			stopNote = "Queue stopped by you."
		}
	}
	a.mu.Lock()
	vs := append([]Video(nil), a.st.Videos...)
	for i := range vs {
		if vs[i].Status == "queued" {
			vs[i].Status = ""
		}
	}
	a.st.Videos = vs
	a.mu.Unlock()
	level := "ok"
	if bad > 0 || stopNote != "" {
		level = "err"
	}
	m := fmt.Sprintf("%d of %d recorded without problems.", good, len(jobs))
	if stopNote != "" {
		m = stopNote + "\n" + m
	}
	a.say(level, "%s", m)
	return nil
}

func (a *App) skipped() bool {
	a.mu.Lock()
	c := a.skip
	a.mu.Unlock()
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// pause waits for Continue; false means the queue or video was stopped instead.
func (a *App) pause(msg string) bool {
	a.say("err", "%s", msg)
	r := make(chan struct{})
	a.mu.Lock()
	a.resume, a.st.Paused = r, true
	skip, halt := a.skip, a.halt
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.resume, a.st.Paused = nil, false; a.mu.Unlock() }()
	select {
	case <-r:
		return true
	case <-skip:
	case <-halt:
	case <-a.cdp.Closed:
	}
	return false
}

var badChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]+`)
var reserved = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com\d|lpt\d)(\.|$)`)

func cleanName(s string) string {
	s = strings.Trim(badChars.ReplaceAllString(s, " "), " .")
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 100 {
		s = strings.TrimSpace(string(r[:100]))
	}
	if reserved.MatchString(s) {
		s = "_" + s
	}
	return s
}

func freePath(dir, name, ext string) string {
	p := filepath.Join(dir, name+ext)
	for i := 2; ; i++ {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return p
		}
		p = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", name, i, ext))
	}
}

type playerInfo struct {
	Protected, Muted, HasAudio, Paused bool
	Volume, Time                       float64
}

// videoAt names the wanted video from inside its own frame: the largest one there.
const largestVideo = `[...document.querySelectorAll("video")].sort((a, b) => b.clientWidth * b.clientHeight - a.clientWidth * a.clientHeight)[0]`

// frameOf returns the session of the embedded player that a page expression points at.
func (a *App) frameOf(s, expr string) string {
	var r struct {
		Result struct{ ObjectID string }
	}
	if a.cdp.Call(s, "Runtime.evaluate", M{"expression": expr}, 5*time.Second, &r) != nil || r.Result.ObjectID == "" {
		return ""
	}
	var n struct {
		Node struct{ FrameID string }
	}
	a.cdp.Call(s, "DOM.describeNode", M{"objectId": r.Result.ObjectID}, 5*time.Second, &n)
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.frames[n.Node.FrameID]
}

// inspect reports on a video and, if asked, turns its sound on. nil means it couldn't be read.
func (a *App) inspect(sess, video string, unmute bool) *playerInfo {
	if sess == "" {
		return nil
	}
	var p *playerInfo
	a.cdp.Eval(sess, fmt.Sprintf(`(() => { const v = %s; if (!v) return null;
		if (%t) { v.muted = false; v.volume = 1 }
		return { Protected: !!v.mediaKeys, Muted: v.muted, Volume: v.volume, HasAudio: v.webkitAudioDecodedByteCount > 0,
			Paused: v.paused, Time: v.currentTime } })()`, video, unmute), 2*time.Second, &p)
	return p
}

// quietOthers pauses every video except the wanted one, so autoplaying neighbours aren't heard.
func (a *App) quietOthers(page, target, video string) {
	a.mu.Lock()
	ss := []string{page}
	for _, f := range a.frames {
		ss = append(ss, f)
	}
	a.mu.Unlock()
	for _, x := range ss {
		keep := "null"
		if x == target {
			keep = video
		}
		a.cdp.Eval(x, fmt.Sprintf(`(() => { const k = %s; document.querySelectorAll("video,audio").forEach(v => { if (v !== k && !v.paused) v.pause() }) })()`, keep), 2*time.Second, nil)
	}
}

type playState struct {
	Gone, Paused, Ended bool
	Time                float64
}

// startCapture picks the video's tab by giving it a temporary unique title.
// With a box, only that part of the tab is recorded.
func (a *App) startCapture(s string, q Quality, box *Box) (string, error) {
	js := func(expr string, out any) { a.cdp.Eval(s, expr, 30*time.Second, out) }
	var oldTitle string
	var vw float64
	js("document.title", &oldTitle)
	js("innerWidth", &vw)
	js("document.title='VR-CAPTURE-TARGET'", nil)
	time.Sleep(500 * time.Millisecond)
	crop := "null"
	if box != nil {
		b, _ := json.Marshal(M{"x": box.X, "y": box.Y, "w": box.W, "h": box.H, "vw": vw})
		crop = string(b)
	}
	var c struct{ Mime string }
	err := a.cdp.Eval(a.controlSess, fmt.Sprintf("capStart(%d,%d,%d,%d,%s)", q.W, q.H, q.FPS, q.Bitrate, crop), 60*time.Second, &c)
	t, _ := json.Marshal(oldTitle)
	js("document.title="+string(t), nil)
	if err != nil {
		return "", fmt.Errorf("Couldn't start capture: %w", err)
	}
	return c.Mime, nil
}

// record captures one video. ok is false if the file is incomplete or silent.
func (a *App) record(v Video, dir string, max float64, q Quality) (ok bool, note string, err error) {
	s := a.pageSession()
	a.mu.Lock()
	page, skip, halt := a.page, a.skip, a.halt
	a.mu.Unlock()
	title := v.Title
	idx := -1
	for try := 0; try < 2 && idx < 0; try++ {
		if a.waitPlayers(20*time.Second) > 0 {
			b, _ := json.Marshal(v.Src)
			a.cdp.Eval(s, "__vr.find("+string(b)+")", 5*time.Second, &idx)
		}
	}
	if idx < 0 {
		return false, "", fmt.Errorf("%w: The video wasn't found on the page.", errPage)
	}
	js := func(expr string, out any) error { return a.cdp.Eval(s, expr, 30*time.Second, out) }
	var dur float64
	if err := js(fmt.Sprintf("__vr.ready(%d)", idx), &dur); err != nil {
		return false, "", err
	}
	if dur <= 0 {
		return false, "", errors.New("The Vimeo player didn't respond. Reopen the page and try again.")
	}
	if title == "" {
		js(fmt.Sprintf("__vr.call(%d,'getVideoTitle')", idx), &title)
	}
	limit, limitIsMax := dur+failsafe.Seconds(), false
	if max > 0 {
		limit, limitIsMax = max, true
	}

	call := func(m, v string) { js(fmt.Sprintf("__vr.call(%d,'%s'%s)", idx, m, v), nil) }
	rolling := false
	defer func() {
		call("pause", "")
		js("__vr.restore()", nil)
		if !rolling {
			a.cdp.Eval(a.controlSess, "capStop()", 10*time.Second, nil)
		}
	}()

	target := a.frameOf(s, fmt.Sprintf("__vr.frame(%d)", idx))
	a.quietOthers(s, target, largestVideo)
	mime, err := a.startCapture(s, q, nil)
	if err != nil {
		return false, "", err
	}
	var box struct{ Hidden bool }
	if err := js(fmt.Sprintf("__vr.fill(%d)", idx), &box); err != nil {
		return false, "", fmt.Errorf("Couldn't make the video fullscreen: %w", err)
	}
	if box.Hidden {
		return false, "", errors.New("That video is hidden on the page. Open its section on the page, then try again.")
	}
	// Pre-roll so buffering and the first-play delay aren't recorded.
	unmute := func() { call("setMuted", ",false"); call("setVolume", ",1") }
	unmute()
	call("play", "")
	var ps playState
	state := func() error { return js(fmt.Sprintf("__vr.state(%d)", idx), &ps) }
	started := false
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		if state() == nil && !ps.Paused && ps.Time > 0.2 {
			started = true
			break
		}
	}
	if !started {
		return false, "", errors.New("The video didn't start playing. Press play on it once yourself, then try again.")
	}
	// The capture must match the fullscreen view exactly, or the picture would be cropped.
	var view struct {
		W, H float64
		Full bool
	}
	var got struct{ W, H float64 }
	fits := false
	for i := 0; i < 20 && !fits; i++ {
		time.Sleep(250 * time.Millisecond)
		js("__vr.size()", &view)
		a.cdp.Eval(a.controlSess, "capState()", 5*time.Second, &got)
		fits = view.Full && math.Abs(got.W/got.H-view.W/view.H) < 0.02 && math.Abs(view.W-got.W) < 0.05*got.W
	}
	if !fits {
		return false, "", fmt.Errorf("Capture size is wrong (page %.0f x %.0f, capture %.0f x %.0f), so nothing was recorded.", view.W, view.H, got.W, got.H)
	}
	// Players can ignore these until playback has begun, so set them again now.
	unmute()
	info := a.inspect(target, largestVideo, true)
	if info != nil && info.Protected {
		return false, "", errors.New("This video is copy-protected, so it can't be recorded.")
	}
	call("pause", "")
	call("setCurrentTime", ",0")
	time.Sleep(700 * time.Millisecond)
	js(fmt.Sprintf("__vr.clearEnded(%d)", idx), nil)

	ext := ".webm"
	if strings.HasPrefix(mime, "video/mp4") {
		ext = ".mp4"
	}
	name := cleanName(title)
	if name == "" {
		name = "Video"
	}
	name = fmt.Sprintf("%02d %s", v.ID+1, name)
	part := freePath(dir, name, ext+".recording")
	f, err := os.Create(part)
	if err != nil {
		return false, "", fmt.Errorf("%w: Can't write to that folder: %v", errFatal, err)
	}
	rolling = true
	a.mu.Lock()
	a.file = f
	a.st.Bytes, a.st.Elapsed, a.st.Position, a.st.Duration, a.st.Limit = 0, 0, 0, dur, limit
	a.st.Recording, a.st.Sound = true, false
	a.mu.Unlock()

	time.Sleep(300 * time.Millisecond)
	reason := ""
	if e := a.cdp.Eval(a.controlSess, "capRoll()", 10*time.Second, nil); e != nil {
		reason = "Recorder failed: " + e.Error()
	}
	call("play", "")
	unmute()
	soundChecked := false
	start, lastMove, lastPos := time.Now(), time.Now(), -1.0
	nextState, nextQuiet := time.Now(), time.Now()
	complete := false
	for reason == "" && !complete {
		select {
		case <-skip:
			reason = "Stopped by you."
			continue
		case <-halt:
			reason = "Stopped by you."
			continue
		case <-a.cdp.Closed:
			reason = "The browser was closed."
			continue
		case <-time.After(50 * time.Millisecond):
		}
		el := time.Since(start).Seconds()
		a.mu.Lock()
		a.st.Elapsed = el
		gone := a.page != page
		a.mu.Unlock()
		if gone {
			reason = "The video tab was closed."
			continue
		}
		if el >= limit {
			if limitIsMax {
				reason = "Stopped at your maximum duration."
			} else {
				reason = "Stopped by the failsafe: it ran 5 minutes past the video's length."
			}
			continue
		}
		if time.Now().Before(nextState) {
			continue
		}
		nextState = time.Now().Add(400 * time.Millisecond)
		if time.Now().After(nextQuiet) {
			nextQuiet = time.Now().Add(5 * time.Second)
			a.quietOthers(s, target, largestVideo)
		}
		var cs struct {
			Live   bool
			Failed string
			Heard  bool
		}
		if e := a.cdp.Eval(a.controlSess, "capState()", 5*time.Second, &cs); e == nil {
			if cs.Failed != "" {
				reason = "Couldn't save: " + strings.TrimSpace(cs.Failed)
				continue
			}
			a.mu.Lock()
			a.st.Sound = cs.Heard
			a.mu.Unlock()
			if !cs.Heard && !soundChecked && el > 3 {
				soundChecked = true
				unmute()
				if p := a.inspect(target, largestVideo, true); p != nil {
					info = p
				}
			}
			if !cs.Live {
				reason = "Screen capture was stopped."
				continue
			}
		}
		if js("__vr.size()", &view) == nil && !view.Full {
			reason = "The video left fullscreen."
			continue
		}
		if state() != nil {
			ps = playState{Time: lastPos}
		}
		if ps.Gone {
			reason = "The video disappeared from the page."
			continue
		}
		if ps.Time >= 0 && ps.Time != lastPos {
			lastPos, lastMove = ps.Time, time.Now()
			a.mu.Lock()
			a.st.Position = ps.Time
			a.mu.Unlock()
		}
		// Some players report "paused at the end" instead of "ended".
		if ps.Ended || (ps.Paused && ps.Time > 1 && ps.Time >= dur-0.3) {
			complete = true
		} else if time.Since(lastMove) > stallTime {
			reason = "Playback froze for 60 seconds."
		}
	}
	elapsed := time.Since(start).Seconds()
	var res struct {
		Failed string
		Heard  bool
		W, H   int
	}
	stopErr := a.cdp.Eval(a.controlSess, "capStop()", 60*time.Second, &res)
	a.mu.Lock()
	a.file = nil
	a.st.Recording = false
	size := a.st.Bytes
	a.mu.Unlock()
	closeErr := f.Close()
	if size < 5000 { // headers only
		os.Remove(part)
		return false, "", fmt.Errorf("Nothing was recorded. %s", reason)
	}
	if !complete {
		if limitIsMax && strings.HasPrefix(reason, "Stopped at your") {
		} else {
			name += " (incomplete)"
		}
	}
	final := freePath(dir, name, ".mp4")
	convErr := a.toMP4(part, final, "Saving as MP4", 0, a.quit)
	noTrack := convErr == errNoAudio
	if noTrack {
		convErr = nil
	}
	if convErr == nil {
		os.Remove(part)
		if st, e := os.Stat(final); e == nil {
			size = st.Size()
		}
	} else { // keep the raw recording
		final = freePath(dir, name, ext)
		if e := os.Rename(part, final); e != nil {
			final = part
		}
	}
	atMax := limitIsMax && strings.HasPrefix(reason, "Stopped at your")
	ok = complete || atMax
	head := "Complete."
	if !complete {
		head = reason
	}
	note = fmt.Sprintf("%s %s, %d x %d, %.1f MB", head, (time.Duration(elapsed) * time.Second).String(), res.W, res.H, float64(size)/1e6)
	if noTrack {
		ok = false
		note += ". NO SOUND TRACK in the file: record it again"
	}
	if convErr != nil {
		ok = false
		note += ". Couldn't make the MP4 (" + convErr.Error() + "), kept as " + filepath.Base(final)
	}
	if stopErr != nil || closeErr != nil || res.Failed != "" {
		ok = false
		note += ". The end of the file may be missing"
	}
	if !res.Heard {
		ok = false
		switch p := a.inspect(target, largestVideo, true); {
		case p != nil && !p.HasAudio, p == nil && info != nil && !info.HasAudio:
			note += ". SILENT: this video has no audio of its own"
		case info != nil && (info.Muted || info.Volume == 0):
			note += ". SILENT: the player stayed muted"
		case info != nil:
			note += ". SILENT: the player had sound, but Edge didn't pass it on"
		default:
			note += ". SILENT: cause unknown, the player couldn't be inspected"
		}
	}
	if res.Failed != "" && strings.HasPrefix(reason, "Couldn't save") {
		return false, "", fmt.Errorf("%w: %s Partial file: %s", errFatal, reason, final)
	}
	return ok, note, nil
}

// signal closes a control channel once.
func (a *App) signal(c *chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if *c != nil {
		select {
		case <-*c:
		default:
			close(*c)
		}
	}
}

// run executes one job at a time in the background.
func (a *App) run(msg string, f func() error) {
	a.mu.Lock()
	if a.st.Busy {
		a.mu.Unlock()
		return
	}
	a.st.Busy, a.st.Level, a.st.Message, a.halt = true, "", msg, make(chan struct{})
	a.mu.Unlock()
	go func() {
		err := f()
		if err != nil {
			a.say("err", "%s", err.Error())
		}
		a.mu.Lock()
		a.st.Busy, a.st.Recording, a.st.Running = false, false, false
		a.mu.Unlock()
	}()
}

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := r.Header.Get("X-Key")
	if r.URL.Path == "/" {
		k = r.URL.Query().Get("k")
	}
	if subtle.ConstantTimeCompare([]byte(k), []byte(a.key)) != 1 {
		http.Error(w, "forbidden", 403)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.URL.Path {
	case "/":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
		return
	case "/api/state":
		a.mu.Lock()
		b, _ := json.Marshal(a.st)
		a.mu.Unlock()
		w.Write(b)
		return
	case "/api/chunk":
		a.mu.Lock()
		f := a.file
		a.mu.Unlock()
		if f == nil {
			http.Error(w, "no file open", 409)
			return
		}
		n, err := io.Copy(f, r.Body)
		a.mu.Lock()
		a.st.Bytes += n
		a.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), 500)
		}
		return
	}
	var q struct {
		Links   []string
		IDs     []int
		Dir     string
		Quality string
		Max     float64
		Box     Box
	}
	json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&q)
	switch r.URL.Path {
	case "/api/open":
		a.run("Opening...", func() error {
			if len(q.Links) == 0 {
				return errors.New("Paste at least one link.")
			}
			if err := a.open(q.Links[0]); err != nil {
				return err
			}
			a.say("", "Page opened. Sign in there, then come back here.")
			return nil
		})
	case "/api/scan":
		a.run("Looking for videos...", func() error { return a.scan(q.Links) })
	case "/api/record":
		ql, ok := qualities[q.Quality]
		if !ok {
			ql = qualities["720p30"]
		}
		a.run("Starting...", func() error { return a.queue(q.IDs, q.Dir, q.Max, ql) })
	case "/api/setarea":
		a.run("Opening the first link...", func() error { return a.setArea(q.Links) })
	case "/api/recordarea":
		ql, ok := qualities[q.Quality]
		if !ok {
			ql = qualities["720p30"]
		}
		a.run("Starting...", func() error { return a.queueArea(q.Links, q.Box, q.Dir, q.Max, ql) })
	case "/api/skip":
		a.signal(&a.skip)
	case "/api/stop":
		a.signal(&a.halt)
	case "/api/continue":
		a.signal(&a.resume)
	case "/api/convert":
		a.run("Converting...", func() error { return a.convertFolder(q.Dir) })
	case "/api/folder":
		if st, err := os.Stat(q.Dir); err == nil && st.IsDir() {
			openFolder(q.Dir)
		} else {
			a.say("err", "That folder doesn't exist yet.")
		}
	}
	w.Write([]byte("{}"))
}

func main() {
	if err := start(); err != nil {
		fatalBox(err.Error())
		os.Exit(1)
	}
}

func start() error {
	br := findBrowser()
	if br == "" {
		return errors.New("Microsoft Edge wasn't found on this PC.")
	}
	cfg, err := os.UserConfigDir()
	if l := os.Getenv("LOCALAPPDATA"); l != "" {
		cfg, err = l, nil
	}
	if err != nil {
		return err
	}
	profile := filepath.Join(cfg, "VideoRecorder", "profile")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return err
	}
	portFile := filepath.Join(profile, "DevToolsActivePort")
	os.Remove(portFile)
	home, _ := os.UserHomeDir()
	kb := make([]byte, 24)
	rand.Read(kb)
	a := &App{key: hex.EncodeToString(kb), frames: map[string]string{}, quit: make(chan struct{}), halt: make(chan struct{}), skip: make(chan struct{})}
	a.st.DefaultDir = filepath.Join(home, "Videos", "BatchCapture")
	a.dataDir = filepath.Join(cfg, "VideoRecorder")
	a.loadBox()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go http.Serve(ln, a)
	ui := fmt.Sprintf("http://%s/?k=%s", ln.Addr(), a.key)
	args := []string{"--remote-debugging-port=0", "--user-data-dir=" + profile, "--no-first-run",
		"--no-default-browser-check", "--disable-background-mode", "--autoplay-policy=no-user-gesture-required",
		"--auto-select-tab-capture-source-by-title=VR-CAPTURE-TARGET",
		"--disable-backgrounding-occluded-windows", "--disable-renderer-backgrounding",
		"--disable-background-timer-throttling", "--disable-features=CalculateNativeWinOcclusion,Translate",
		"--disable-notifications",
		"--hide-crash-restore-bubble", "--window-size=800,980"}
	args = append(args, strings.Fields(os.Getenv("VR_FLAGS"))...)
	if err := exec.Command(br, append(args, "--app="+ui)...).Start(); err != nil {
		return fmt.Errorf("Couldn't start Edge: %w", err)
	}
	var lines []string
	for i := 0; i < 100; i++ {
		b, _ := os.ReadFile(portFile)
		if lines = strings.Fields(string(b)); len(lines) >= 2 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(lines) < 2 {
		return errors.New("Edge didn't respond. Close any other BatchCapture window and try again. If this keeps happening, a policy on this PC may block browser automation.")
	}
	a.cdp, err = dialCDP("ws://127.0.0.1:"+lines[0]+lines[1], a.event)
	if err != nil {
		return fmt.Errorf("Couldn't connect to Edge: %w", err)
	}
	for i := 0; i < 50 && a.control == ""; i++ {
		var t struct {
			TargetInfos []struct{ TargetID, Type, URL string }
		}
		a.cdp.Call("", "Target.getTargets", nil, 5*time.Second, &t)
		for _, x := range t.TargetInfos {
			if x.Type == "page" && x.URL == ui {
				a.control = x.TargetID
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if a.control == "" {
		return errors.New("The recorder window didn't open.")
	}
	if a.controlSess, err = a.attach(a.control); err != nil {
		return err
	}
	a.cdp.Call("", "Target.setDiscoverTargets", M{"discover": true}, 5*time.Second, nil)
	select {
	case <-a.quit:
	case <-a.cdp.Closed:
	}
	// Let a recording in progress close its file before exiting.
	for i := 0; i < 100; i++ {
		a.signal(&a.halt)
		a.mu.Lock()
		busy := a.st.Busy
		a.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	a.cdp.Call("", "Browser.close", nil, 3*time.Second, nil)
	return nil
}
