//go:build darwin

package worker

import (
	"os"
	"syscall"
	"time"
)

func fileLatestUseTime(info os.FileInfo) time.Time {
	t := info.ModTime()
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		atime := time.Unix(st.Atimespec.Sec, st.Atimespec.Nsec)
		if atime.After(t) {
			return atime
		}
	}
	return t
}
