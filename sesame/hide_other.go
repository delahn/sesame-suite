//go:build !windows

package main

import "os/exec"

// hideConsole: auf anderen Plattformen gibt es kein Konsolenfenster zu verstecken.
func hideConsole(cmd *exec.Cmd) {}
