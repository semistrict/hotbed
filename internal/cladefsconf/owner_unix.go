package cladefsconf

import (
	"io/fs"
	"syscall"
)

// owner is the uid and gid of the file st describes; -1, -1 if it cannot
// tell.
func owner(st fs.FileInfo) (int, int) {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return int(s.Uid), int(s.Gid)
	}
	return -1, -1
}
