//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// hideConsole haelt das Fenster eines gestarteten Dienstprogramms im Hintergrund.
func hideConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
