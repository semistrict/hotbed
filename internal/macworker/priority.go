package macworker

import "os"

const (
	// workerProcessNice lowers machined (and its Virtualization.framework VMs)
	// and hotbed serve below interactive macOS desktop apps (nice 0).
	workerProcessNice = 15

	defaultTaskpolicyBin = "/usr/sbin/taskpolicy"
)

// wrapWithTaskpolicy prefixes bin and args with macOS taskpolicy's utility QoS
// clamp (-c utility) and utility disk I/O policy (-d utility) when taskpolicy
// exists. Unlike -b / -c background, utility QoS still allows P-cores when the
// Mac is idle while yielding CPU and disk I/O to interactive desktop apps.
// taskpolicy replaces itself in-place via POSIX_SPAWN_SETEXEC so the child PID
// and `ps -o args=` stay unchanged.
func wrapWithTaskpolicy(taskpolicy, bin string, args []string) (string, []string) {
	if taskpolicy == "" {
		return bin, args
	}
	fi, err := os.Stat(taskpolicy)
	if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		return bin, args
	}
	wrapped := make([]string, 0, len(args)+6)
	wrapped = append(wrapped, "-c", "utility", "-d", "utility", "--", bin)
	wrapped = append(wrapped, args...)
	return taskpolicy, wrapped
}
