package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var isH264 = regexp.MustCompile(`Video: h264`)
var hasAudio = regexp.MustCompile(`Stream #.*Audio: `)
var errNoAudio = errors.New("no audio track")

// probe returns the converter's description of a file.
func probe(ff, file string) []byte {
	c := exec.Command(ff, "-hide_banner", "-nostdin", "-i", file)
	quiet(c)
	b, _ := c.CombinedOutput() // always exits non-zero: no output file given
	return b
}

// toMP4 writes a standard MP4 (H.264 + AAC) with its full length stored up front.
// keep trims the file to that many seconds; 0 keeps everything.
// errNoAudio means it worked but the source had no sound track.
// H.264 picture is copied untouched; anything else is re-encoded.
func (a *App) toMP4(in, out, label string, keep float64, cancel ...<-chan struct{}) error {
	ff, err := ffmpegPath()
	if err != nil {
		return err
	}
	info := probe(ff, in)
	video := []string{"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2", "-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p"}
	if isH264.Match(info) {
		video = []string{"-c:v", "copy"}
	}
	tmp := out + ".converting"
	if tmp == in {
		return errors.New("input and output are the same file")
	}
	args := append([]string{"-hide_banner", "-nostdin", "-v", "error", "-y", "-i", in, "-map", "0:v:0"}, video...)
	sound := hasAudio.Match(info)
	if sound {
		args = append(args, "-map", "0:a:0")
	}
	if keep > 0 {
		args = append(args, "-t", strconv.FormatFloat(keep, 'f', 2, 64))
	}
	args = append(args, "-fps_mode", "vfr", "-af", "aresample=async=1", "-c:a", "aac", "-b:a", "128k",
		"-movflags", "+faststart", "-progress", "pipe:1", "-f", "mp4", tmp)
	cmd := exec.Command(ff, args...)
	quiet(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	finished := make(chan struct{})
	for _, c := range cancel {
		go func() {
			select {
			case <-c:
				cmd.Process.Kill()
			case <-finished:
			}
		}()
	}
	for sc := bufio.NewScanner(pipe); sc.Scan(); {
		if v, ok := strings.CutPrefix(sc.Text(), "out_time_us="); ok {
			if us, e := strconv.ParseInt(v, 10, 64); e == nil && us > 0 {
				a.say("", "%s: %s done", label, (time.Duration(us) * time.Microsecond).Round(time.Second))
			}
		}
	}
	err = cmd.Wait()
	close(finished)
	if st, e := os.Stat(tmp); err == nil && (e != nil || st.Size() < 5000) {
		err = errors.New("empty output")
	}
	if err == nil && sound && !hasAudio.Match(probe(ff, tmp)) {
		err = errors.New("the sound was lost while converting")
	}
	if err != nil {
		os.Remove(tmp)
		if m := strings.TrimSpace(stderr.String()); m != "" {
			return errors.New(strings.SplitN(m, "\n", 2)[0])
		}
		return err
	}
	if err := os.Rename(tmp, out); err != nil {
		return err
	}
	if !sound {
		return errNoAudio // the MP4 is fine, but picture only
	}
	return nil
}

// convertFolder makes an MP4 of every WebM in the folder. Originals are kept.
func (a *App) convertFolder(dir string) error {
	es, err := os.ReadDir(dir)
	if err != nil {
		return errors.New("That folder doesn't exist yet.")
	}
	var files []string
	skipped := 0
	for _, e := range es {
		n := e.Name()
		if e.IsDir() || !strings.EqualFold(filepath.Ext(n), ".webm") {
			continue
		}
		base := n[:len(n)-5]
		src, err := e.Info()
		if err != nil {
			continue
		}
		done := false
		for i := 1; i < 10 && !done; i++ {
			m := base + ".mp4"
			if i > 1 {
				m = fmt.Sprintf("%s (%d).mp4", base, i)
			}
			st, err := os.Stat(filepath.Join(dir, m))
			done = err == nil && st.ModTime().After(src.ModTime())
		}
		if done {
			skipped++
		} else {
			files = append(files, n)
		}
	}
	if len(files) == 0 {
		a.say("", "No WebM files left to convert in that folder.")
		return nil
	}
	good := 0
	var bad []string
	for i, n := range files {
		if a.halted() {
			break
		}
		label := fmt.Sprintf("Converting %d of %d", i+1, len(files))
		a.say("", "%s...", label)
		if err := a.toMP4(filepath.Join(dir, n), freePath(dir, n[:len(n)-5], ".mp4"), label, 0, a.halt, a.quit); err == errNoAudio {
			good++
			bad = append(bad, n+": converted, but it has no sound track")
		} else if err != nil && !a.halted() {
			bad = append(bad, n+": "+err.Error())
		} else if err == nil {
			good++
		}
	}
	m := fmt.Sprintf("Converted %d of %d to MP4. The WebM originals are still there.", good, len(files))
	if skipped > 0 {
		m += fmt.Sprintf("\nSkipped %d that already had a newer MP4.", skipped)
	}
	if len(bad) > 0 {
		a.say("err", "%s\nProblems:\n%s", m, strings.Join(bad, "\n"))
	} else {
		a.say("ok", "%s", m)
	}
	return nil
}
