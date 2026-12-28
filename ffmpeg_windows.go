package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"
)

const ffmpegPage = "https://ffmpeg.org/download.html"

// ffmpegPath finds the converter: beside the app, installed with winget, or on the PATH.
func ffmpegPath() (string, error) {
	var places []string
	if exe, err := os.Executable(); err == nil {
		places = append(places, filepath.Join(filepath.Dir(exe), "ffmpeg.exe"))
	}
	if l := os.Getenv("LOCALAPPDATA"); l != "" {
		places = append(places, filepath.Join(l, `Microsoft\WinGet\Links\ffmpeg.exe`))
	}
	for _, p := range places {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	if p, err := exec.LookPath("ffmpeg.exe"); err == nil {
		return p, nil
	}
	return "", errors.New("FFmpeg wasn't found")
}

// Without FFmpeg nothing can be saved as MP4, so say so before anything is recorded.
func init() {
	if _, err := ffmpegPath(); err == nil {
		return
	}
	text, _ := syscall.UTF16PtrFromString("BatchCapture needs FFmpeg.\n\nPut ffmpeg.exe next to BatchCapture.exe, then open the app again.\n\nOpen the download page?")
	title, _ := syscall.UTF16PtrFromString("BatchCapture")
	const yesNo, warning, yes = 0x4, 0x30, 6
	r, _, _ := syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), yesNo|warning)
	if r == yes {
		exec.Command("explorer.exe", ffmpegPage).Start()
	}
	os.Exit(1)
}

// quiet runs without a console window and at below-normal priority.
func quiet(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000 | 0x00004000}
}
