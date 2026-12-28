//go:build !windows

package main

import (
	"fmt"
	"os"
)

func findBrowser() string { return os.Getenv("VR_BROWSER") }
func fatalBox(s string)   { fmt.Fprintln(os.Stderr, s) }
func stayAwake() func()   { return func() {} }
func openFolder(d string) {}
