//go:build linux

package vm

import (
	"os"

	"golang.org/x/sys/unix"
)

// pidfsMagic is Linux's PIDFS_MAGIC (include/uapi/linux/magic.h, Linux 6.9+).
// cladefsd's ServeMemory Mappings backend identifies VM processes for DAX
// window registration by their pidfd's pidfs inode and refuses kernels < 6.9.
const pidfsMagic uint64 = 0x50494446

func defaultHostSupportsPidfs() bool {
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return false
	}
	return uint64(st.Type) == pidfsMagic
}
