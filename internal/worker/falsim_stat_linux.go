//go:build linux

package worker

import (
	"os"
	"syscall"
	"time"
)

// fileLatestUseTime returns the later of a file's modification time and access
// time so LRU pruning reflects recent cache hits rather than creation time only (#8238).
func fileLatestUseTime(info os.FileInfo) time.Time {
	t := info.ModTime()
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		atime := time.Unix(st.Atim.Sec, st.Atim.Nsec)
		if atime.After(t) {
			return atime
		}
	}
	return t
}
