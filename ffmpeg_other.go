//go:build !windows

package main

import (
	"os"
	"os/exec"
)

func ffmpegPath() (string, error) { return os.Getenv("VR_FFMPEG"), nil }
func quiet(c *exec.Cmd)           {}
