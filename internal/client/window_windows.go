//go:build windows

package client

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

// HideWindow keeps a command from opening a console window, so the tray app
// doesn't flash one for each git call.
func HideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
