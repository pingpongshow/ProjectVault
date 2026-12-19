//go:build !windows

package client

import "os/exec"

// HideWindow keeps a command from opening a console window (Windows only).
func HideWindow(*exec.Cmd) {}
