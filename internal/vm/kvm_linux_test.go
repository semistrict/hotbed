//go:build linux && systemdtest

// A root test (CI's test-linux-root), as it needs /dev/kvm: go test -tags
// systemdtest -run TestCheckGuestAddressSpace ./internal/vm, as root or in
// the kvm group.

package vm

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A host that boots VMs maps guest memory where Firecracker puts its devices'
// (512 GiB); no host maps it past what any CPU can address (2^52), which
// stands in for a CPU of too few address bits, as a Xeon E-2388G's 39.
func TestCheckGuestAddressSpace(t *testing.T) {
	if err := CheckGuestAddressSpace(); err != nil {
		t.Fatalf("CheckGuestAddressSpace on a host that runs VMs: %v", err)
	}
	err := checkGuestAddress(kvmDevicePath, 1<<52)
	if !errors.Is(err, unix.EINVAL) || !strings.Contains(err.Error(), "no VM can boot here") {
		t.Fatalf("checkGuestAddress past any CPU's reach: %v; want EINVAL saying no VM can boot", err)
	}
}
