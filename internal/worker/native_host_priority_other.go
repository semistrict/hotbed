//go:build !darwin && !linux

package worker

func wrapNativeHostCommand(exe string, args []string) (string, []string) {
	return exe, args
}

func lowerNativeHostProcessPriority(int) {}
