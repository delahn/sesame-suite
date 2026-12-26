//go:build !windows

package main

import "syscall"

// freeBytes reports the free space on the filesystem holding dir, or 0 when it
// cannot be determined (the caller then skips the check).
func freeBytes(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
