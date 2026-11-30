//go:build !linux

package vm

// defaultHostSupportsPidfs returns true on non-Linux hosts where Firecracker
// does not run (unit tests inject supportsPidfs to cover both paths).
func defaultHostSupportsPidfs() bool { return true }
