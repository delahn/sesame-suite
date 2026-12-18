//go:build windows

package main

// freeBytes is not implemented for the Windows build of the hub; the quota and
// per-file limit still apply.
func freeBytes(string) int64 { return 0 }
