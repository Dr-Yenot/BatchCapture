package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed ui/area.js
var areaJS string

const (
	idleStop    = 60 * time.Second // frozen picture and silence for this long means the video is over
	areaMaxTime = 3 * time.Hour    // used when no stop time is set
)

// Box is the capture area and play-button position in page pixels, as seen in the browser window.
type Box struct {
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
	W  float64 `json:"w"`
	H  float64 `json:"h"`
	PX float64 `json:"px"`
	PY float64 `json:"py"`
	VW float64 `json:"vw"`
}

func (a *App) boxFile() string { return filepath.Join(a.dataDir, "area.json") }

func (a *App) loadBox() {
	var b Box
	if d, err := os.ReadFile(a.boxFile()); err == nil && json.Unmarshal(d, &b) == nil && b.W > 0 {
		a.st.Box = &b
	}
}

// maximize keeps the page layout identical between setting the area and recording.
func (a *App) maximize() {
	a.mu.Lock()
	page := a.page
	a.mu.Unlock()
	var w struct{ WindowID int }
	if a.cdp.Call("", "Browser.getWindowForTarget", M{"targetId": page}, 5*time.Second, &w) == nil {
		a.cdp.Call("", "Browser.setWindowBounds", M{"windowId": w.WindowID, "bounds": M{"windowState": "maximized"}}, 5*time.Second, nil)
	}
}

// settle waits until the page has loaded and stopped scrolling.
func (a *App) settle() {
	s := a.pageSession()
	last, stable := "", 0
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end) && stable < 5 && !a.halted(); time.Sleep(500 * time.Millisecond) {
		var now string
		if a.cdp.Eval(s, `document.readyState+"|"+Math.round(scrollX)+"|"+Math.round(scrollY)+"|"+document.documentElement.scrollHeight`, 5*time.Second, &now) != nil {
			now = ""
		}
		if strings.HasPrefix(now, "complete") && now == last {
			stable++
		} else {
			stable = 0
		}
		last = now
	}
}

func (a *App) setArea(links []string) error {
	if len(links) == 0 {
		return errors.New("Paste at least one link.")
	}
	if err := a.open(links[0]); err != nil {
		return err
	}
	a.maximize()
	a.settle()
	a.mu.Lock()
	page := a.page
	a.mu.Unlock()
	a.cdp.Call("", "Target.activateTarget", M{"targetId": page}, 5*time.Second, nil)
	a.say("", "Choose the area on the video page.")
	var b *Box
	err := a.cdp.Eval(a.pageSession(), areaJS, 10*time.Minute, &b)
	a.cdp.Call("", "Target.activateTarget", M{"targetId": a.control}, 5*time.Second, nil)
	if err != nil {
		return errors.New("The page changed before the area was set. If it asked you to sign in, do that first, then try again.")
	}
	if b == nil {
		a.say("", "Area not changed.")
		return nil
	}
	a.mu.Lock()
	a.st.Box = b
	a.mu.Unlock()
	a.say("ok", "Area set.")
	return nil
}

func (a *App) markArea(i int, status, note string) {
	a.mu.Lock()
	v := append([]Video(nil), a.st.Area...)
	v[i].Status, v[i].Note = status, note
	a.st.Area = v
	a.mu.Unlock()
}

func (a *App) queueArea(links []string, b Box, dir string, max float64, q Quality) error {
	if len(links) == 0 {
		return errors.New("Paste at least one link.")
	}
	for _, l := range links {
		if err := checkLink(l); err != nil {
			return err
		}
	}
	if b.W < 16 || b.H < 16 || b.X < 0 || b.Y < 0 || b.PX < 0 || b.PY < 0 {
		return errors.New("Set the area first.")
	}
	if !filepath.IsAbs(dir) {
		return errors.New("Enter a full folder path, for example C:\\Videos")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("Can't use that folder: %w", err)
	}
	if d, err := json.Marshal(b); err == nil {
		os.WriteFile(a.boxFile(), d, 0o600)
	}
	rows := make([]Video, len(links))
	for i, l := range links {
		rows[i] = Video{ID: i, Link: l, Src: l, Title: l, Status: "queued"}
	}
	a.mu.Lock()
	a.st.Area, a.st.Box, a.st.Running, a.st.Total = rows, &b, true, len(links)
	a.mu.Unlock()
	defer stayAwake()()
	good, stopNote := 0, ""
	for i, l := range links {
		a.mu.Lock()
		a.skip = make(chan struct{})
		a.st.Current = i + 1
		a.mu.Unlock()
		a.markArea(i, "recording", "")
		a.say("", "Opening link %d of %d...", i+1, len(links))
		ok, note, err := a.recordArea(i, l, b, dir, max, q)
		if err != nil {
			ok, note = false, strings.TrimPrefix(err.Error(), "fatal: ")
			if errors.Is(err, errFatal) {
				stopNote = "Queue stopped: " + note
			}
		}
		if ok {
			good++
			a.markArea(i, "done", note)
		} else {
			a.markArea(i, "problem", note)
		}
		select {
		case <-a.cdp.Closed:
			stopNote = "The browser was closed."
		default:
		}
		if a.halted() {
			stopNote = "Queue stopped by you."
		}
		if stopNote != "" {
			break
		}
	}
	a.mu.Lock()
	vs := append([]Video(nil), a.st.Area...)
	for i := range vs {
		if vs[i].Status == "queued" {
			vs[i].Status = ""
		}
	}
	a.st.Area = vs
	a.mu.Unlock()
	m, level := fmt.Sprintf("%d of %d recorded without problems.", good, len(links)), "ok"
	if stopNote != "" {
		m = stopNote + "\n" + m
	}
	if good < len(links) {
		level = "err"
	}
	a.say(level, "%s", m)
	return nil
}

// linkName prefers the part after "#", since links to one page share the same page title.
func linkName(link, title string) string {
	if u, err := url.Parse(link); err == nil {
		if n := cleanName(strings.NewReplacer("-", " ", "_", " ").Replace(u.Fragment)); n != "" {
			return n
		}
	}
	if n := cleanName(title); n != "" {
		return n
	}
	return "Video"
}

func (a *App) click(s string, x, y float64) {
	ev := func(t string, x, y float64, b string, n int) {
		a.cdp.Call(s, "Input.dispatchMouseEvent", M{"type": t, "x": x, "y": y, "button": b, "clickCount": n}, 5*time.Second, nil)
	}
	ev("mouseMoved", x, y, "none", 0)
	time.Sleep(150 * time.Millisecond)
	ev("mousePressed", x, y, "left", 1)
	ev("mouseReleased", x, y, "left", 1)
	time.Sleep(150 * time.Millisecond)
	ev("mouseMoved", 0, 0, "none", 0) // off the video, so its controls fade
}

func (a *App) recordArea(i int, link string, b Box, dir string, max float64, q Quality) (bool, string, error) {
	fail := func(f string, v ...any) (bool, string, error) { return false, "", fmt.Errorf(f, v...) }
	if err := a.open(link); err != nil {
		return false, "", err
	}
	a.maximize()
	a.settle()
	s := a.pageSession()
	a.mu.Lock()
	page, skip, halt := a.page, a.skip, a.halt
	a.mu.Unlock()
	var info struct {
		Title, Host, Path string
	}
	a.cdp.Eval(s, `({Title:document.title,Host:location.host,Path:location.pathname})`, 5*time.Second, &info)
	moved := ""
	if u, err := url.Parse(link); err == nil && (strings.TrimPrefix(u.Host, "www.") != strings.TrimPrefix(info.Host, "www.") || strings.TrimSuffix(u.Path, "/") != strings.TrimSuffix(info.Path, "/")) {
		moved = " The link redirected to another page, so you may be signed out."
	}
	mime, err := a.startCapture(s, q, &b)
	if err != nil {
		return false, "", err
	}
	// Find the video under the play spot: directly on the page, or inside an embedded player.
	at := fmt.Sprintf(`document.elementsFromPoint(%f,%f)`, b.PX, b.PY)
	target, video := s, at+`.find(e => e.tagName === "VIDEO")`
	if a.inspect(s, video, false) == nil {
		target, video = a.frameOf(s, at+`.find(e => e.tagName === "IFRAME")`), largestVideo
	}
	a.quietOthers(s, target, video)
	rolling := false
	defer func() {
		if !rolling {
			a.cdp.Eval(a.controlSess, "capStop()", 10*time.Second, nil)
		}
		a.cdp.Call(s, "Page.navigate", M{"url": "about:blank"}, 10*time.Second, nil) // silences the page
	}()
	time.Sleep(time.Second)
	// Already playing? Then a click would pause it. Rewind and start it directly instead.
	autoplayed, unseen := false, false
	if p := a.inspect(target, video, false); p != nil {
		if autoplayed = !p.Paused; autoplayed {
			a.cdp.Eval(target, fmt.Sprintf(`(() => { const v = %s; v.pause(); v.currentTime = 0 })()`, video), 5*time.Second, nil)
			time.Sleep(700 * time.Millisecond)
		}
	} else {
		// The player can't be read, so go by whether the picture or sound is already active.
		busy := 0
		for n := 0; n < 5; n++ {
			var c struct{ Idle float64 }
			if a.cdp.Eval(a.controlSess, "capState()", 5*time.Second, &c) == nil && c.Idle < 1000 {
				busy++
			}
			time.Sleep(500 * time.Millisecond)
		}
		unseen = busy >= 4
	}
	play := func() {
		a.cdp.Eval(target, fmt.Sprintf(`(() => { const v = %s; v.play() })()`, video), 5*time.Second, nil)
	}
	var view struct{ W, H float64 }
	if err := a.cdp.Eval(s, "({W:innerWidth,H:innerHeight})", 5*time.Second, &view); err != nil {
		return false, "", err
	}
	if b.VW > 0 && (view.W-b.VW > 20 || b.VW-view.W > 20) {
		return fail("%w: The window is a different width (%.0f) from when the area was set (%.0f). Set the area again.", errFatal, view.W, b.VW)
	}
	if b.X+b.W > view.W+1 || b.Y+b.H > view.H+1 || b.PX > view.W || b.PY > view.H {
		return fail("%w: The area doesn't fit in the window (%.0f x %.0f). Set the area again.", errFatal, view.W, view.H)
	}

	name := fmt.Sprintf("%02d %s", i+1, linkName(link, info.Title))
	ext := ".webm"
	if strings.HasPrefix(mime, "video/mp4") {
		ext = ".mp4"
	}
	part := freePath(dir, name, ext+".recording")
	f, err := os.Create(part)
	if err != nil {
		return fail("%w: Can't write to that folder: %v", errFatal, err)
	}
	limit := max
	if limit <= 0 {
		limit = areaMaxTime.Seconds()
	}
	rolling = true
	a.mu.Lock()
	a.file = f
	a.st.Bytes, a.st.Elapsed, a.st.Position, a.st.Duration, a.st.Limit = 0, 0, 0, 0, limit
	a.st.Recording, a.st.Sound = true, false
	a.mu.Unlock()

	reason, atMax, finished := "", false, false
	if e := a.cdp.Eval(a.controlSess, "capRoll()", 10*time.Second, nil); e != nil {
		reason = "Recorder failed: " + e.Error()
	}
	start := time.Now()
	switch {
	case autoplayed:
		play()
	case !unseen:
		a.click(s, b.PX, b.PY)
	}
	clicked := time.Since(start).Seconds()
	next, checks, nextQuiet, cut := time.Now().Add(1500*time.Millisecond), 0, time.Now(), false
	var cs struct {
		Live, Heard bool
		Failed      string
		Active      float64 // recording time of the last movement or sound
	}
	for reason == "" {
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
			atMax, reason = max > 0, "Stopped at your maximum duration."
			if !atMax {
				reason = "Stopped at the 3-hour safety limit."
			}
			continue
		}
		if time.Now().Before(next) {
			continue
		}
		next = time.Now().Add(400 * time.Millisecond)
		if checks < 6 { // first few seconds: make sure it's playing, with sound
			checks++
			if p := a.inspect(target, video, true); p != nil {
				if p.Protected {
					reason = "This video is copy-protected, so it can't be recorded."
					continue
				}
				if checks >= 3 && p.Paused && p.Time < 5 { // the click missed, or met a late autoplay
					play()
				}
			}
		}
		if time.Now().After(nextQuiet) {
			nextQuiet = time.Now().Add(5 * time.Second)
			a.quietOthers(s, target, video)
		}
		if a.cdp.Eval(s, "({W:innerWidth,H:innerHeight})", 5*time.Second, &view) == nil && b.Y+b.H > view.H+1 {
			cut = true
		}
		if a.cdp.Eval(a.controlSess, "capState()", 5*time.Second, &cs) != nil {
			continue
		}
		a.mu.Lock()
		a.st.Sound = cs.Heard
		a.mu.Unlock()
		switch {
		case cs.Failed != "":
			reason = "Couldn't save: " + strings.TrimSpace(cs.Failed)
		case !cs.Live:
			reason = "Screen capture was stopped."
		case cs.Active < clicked+3 && el > clicked+30:
			reason = "nothing"
		case cs.Active >= clicked+3 && el-cs.Active > idleStop.Seconds():
			reason, finished = "Complete.", true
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
	if reason == "nothing" {
		os.Remove(part)
		return fail("Nothing played after clicking the play spot, so nothing was saved. The video may be in a different place on this page.%s", moved)
	}
	if size < 5000 || strings.HasPrefix(reason, "This video is copy") {
		os.Remove(part)
		return fail("Nothing was recorded. %s", reason)
	}
	keep := 0.0
	if finished {
		keep = cs.Active + 1
		elapsed = keep
	}
	ok := finished || atMax
	if !ok {
		name += " (incomplete)"
	}
	final := freePath(dir, name, ".mp4")
	convErr := a.toMP4(part, final, "Saving as MP4", keep, a.quit)
	noTrack := convErr == errNoAudio
	if noTrack {
		convErr = nil
	}
	if convErr == nil {
		os.Remove(part)
		if st, e := os.Stat(final); e == nil {
			size = st.Size()
		}
	} else {
		final = freePath(dir, name, ext)
		if e := os.Rename(part, final); e != nil {
			final = part
		}
	}
	note := fmt.Sprintf("%s %s, %d x %d, %.1f MB", reason, (time.Duration(elapsed) * time.Second).String(), res.W, res.H, float64(size)/1e6)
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
		note += ". SILENT: no sound was captured"
	}
	if unseen {
		note += ". It was already playing, so the first few seconds may be missing"
	}
	if cut {
		ok = false
		note += ". A browser bar cut off the bottom of the picture for a while"
	}
	if strings.HasPrefix(reason, "Couldn't save") {
		return fail("%w: %s Partial file: %s", errFatal, reason, final)
	}
	return ok, note, nil
}
