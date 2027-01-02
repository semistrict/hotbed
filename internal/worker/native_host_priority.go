package worker

import "os"

const (
	nativeHostCommandNice = 19
	macOSTaskpolicyBin    = "/usr/sbin/taskpolicy"
)

func wrapNativeHostWithTaskpolicy(taskpolicy, exe string, args []string) (string, []string) {
	if taskpolicy == "" {
		return exe, args
	}
	fi, err := os.Stat(taskpolicy)
	if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		return exe, args
	}
	wrapped := make([]string, 0, len(args)+6)
	wrapped = append(wrapped, "-c", "utility", "-d", "utility", "--", exe)
	wrapped = append(wrapped, args...)
	return taskpolicy, wrapped
}
