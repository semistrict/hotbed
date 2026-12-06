//go:build unix

package guestd

import "syscall"

// readWorkDiskUsage returns the total and unprivileged-available byte counts
// for the filesystem backing dir, or (0, 0) if statfs fails.
func readWorkDiskUsage(dir string) (total, avail uint64) {
	if dir == "" {
		dir = "/"
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil || st.Bsize <= 0 {
		return 0, 0
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, st.Bavail * bsize
}
