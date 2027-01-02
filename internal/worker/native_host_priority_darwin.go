//go:build darwin

package worker

import "golang.org/x/sys/unix"

func wrapNativeHostCommand(exe string, args []string) (string, []string) {
	return wrapNativeHostWithTaskpolicy(macOSTaskpolicyBin, exe, args)
}

func lowerNativeHostProcessPriority(pid int) {
	_ = unix.Setpriority(unix.PRIO_PROCESS, pid, nativeHostCommandNice)
}
