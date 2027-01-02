//go:build darwin

package macworker

import "golang.org/x/sys/unix"

var taskpolicyBin = defaultTaskpolicyBin

func wrapLowPriorityCommand(bin string, args []string) (string, []string) {
	return wrapWithTaskpolicy(taskpolicyBin, bin, args)
}

func lowerProcessPriority(pid int) error {
	return unix.Setpriority(unix.PRIO_PROCESS, pid, workerProcessNice)
}
