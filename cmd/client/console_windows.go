package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// The Windows build is a GUI program (no console window). Command line
// subcommands attach to the console they were started from so their output
// is visible.
func init() {
	if len(os.Args) < 2 {
		return
	}
	const attachParentProcess = ^uint32(0) // ATTACH_PARENT_PROCESS
	attach := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole")
	if r, _, _ := attach.Call(uintptr(attachParentProcess)); r == 0 {
		return // not started from a console
	}
	if f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
		if fi, _ := os.Stdout.Stat(); fi == nil || fi.Mode()&os.ModeNamedPipe == 0 {
			os.Stdout = f
		}
		if fi, _ := os.Stderr.Stat(); fi == nil || fi.Mode()&os.ModeNamedPipe == 0 {
			os.Stderr = f
		}
	}
	if f, err := os.OpenFile("CONIN$", os.O_RDWR, 0); err == nil {
		if fi, _ := os.Stdin.Stat(); fi == nil || fi.Mode()&os.ModeNamedPipe == 0 {
			os.Stdin = f
		}
	}
}
