//go:build linux

package worker

import (
	"golang.org/x/sys/unix"

	"github.com/semistrict/hotbed/internal/unit"
)

func wrapNativeHostCommand(exe string, args []string) (string, []string) {
	return exe, args
}

func lowerNativeHostProcessPriority(pid int) {
	_ = unix.Setpriority(unix.PRIO_PROCESS, pid, nativeHostCommandNice)
	setProcessOOMScoreAdj("/proc", pid, unit.OOMScoreAdjust)
}
