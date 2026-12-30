//go:build !linux

package vm

// CheckGuestAddressSpace is Linux's: Firecracker runs nowhere else.
func CheckGuestAddressSpace() error { return nil }

// CheckFalsimL0CPUModel is Linux's: L0 KVM Falsim runs only on Linux.
func CheckFalsimL0CPUModel() (bool, error) { return true, nil }

// CheckFalsimL0CPU is Linux's: L0 KVM Falsim runs only on Linux.
func CheckFalsimL0CPU() error { return nil }
