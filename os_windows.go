package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

func findBrowser() string {
	for _, e := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		p := filepath.Join(os.Getenv(e), `Microsoft\Edge\Application\msedge.exe`)
		if _, err := os.Stat(p); err == nil && os.Getenv(e) != "" {
			return p
		}
	}
	return ""
}
func fatalBox(s string) {
	t, _ := syscall.UTF16PtrFromString(s)
	c, _ := syscall.UTF16PtrFromString("BatchCapture")
	syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), 0x10)
}

// stayAwake blocks sleep and display-off until the returned func is called.
func stayAwake() func() {
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		p := syscall.NewLazyDLL("kernel32.dll").NewProc("SetThreadExecutionState")
		p.Call(0x80000003)
		<-done
		p.Call(0x80000000)
	}()
	return func() { close(done) }
}
func openFolder(d string) { exec.Command("explorer.exe", d).Start() }
