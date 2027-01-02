//go:build !darwin

package macworker

func wrapLowPriorityCommand(bin string, args []string) (string, []string) {
	return bin, args
}

func lowerProcessPriority(int) error {
	return nil
}
