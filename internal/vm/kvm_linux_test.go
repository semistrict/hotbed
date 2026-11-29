//go:build linux && amd64 && systemdtest

// A root test (CI's test-linux-root), as it needs /dev/kvm; amd64 only, the
// layout CheckGuestAddressSpace knows: go test -tags systemdtest -run
// TestCheckGuestAddressSpace ./internal/vm, as root or in the kvm group.

package vm

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A host that boots VMs maps guest memory at the top of Firecracker's 64-bit
// MMIO window; no host maps it past what any CPU can address (2^52), which
// stands in for a CPU of too few address bits.
func TestCheckGuestAddressSpace(t *testing.T) {
	if err := CheckGuestAddressSpace(); err != nil {
		t.Fatalf("CheckGuestAddressSpace on a host that runs VMs: %v", err)
	}
	err := checkGuestAddress(kvmDevicePath, 1<<52)
	if !errors.Is(err, unix.EINVAL) || !strings.Contains(err.Error(), "no VM can boot here") {
		t.Fatalf("checkGuestAddress past any CPU's reach: %v; want EINVAL saying no VM can boot", err)
	}
}
