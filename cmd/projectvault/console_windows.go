//go:build windows

package main

import "syscall"

// hideConsole lets go of the console window Windows gives this program, so the
// tray doesn't keep one open.
func hideConsole() {
	_, _, _ = syscall.NewLazyDLL("kernel32.dll").NewProc("FreeConsole").Call()
}
