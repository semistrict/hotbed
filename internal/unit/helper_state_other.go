//go:build !darwin && !linux

package unit

// HelperProcessState is unavailable on other platforms.
func HelperProcessState(int) (string, bool) { return "", false }
