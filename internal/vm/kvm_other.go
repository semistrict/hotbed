//go:build !linux

package vm

// CheckGuestAddressSpace is Linux's: Firecracker runs nowhere else.
func CheckGuestAddressSpace() error { return nil }
