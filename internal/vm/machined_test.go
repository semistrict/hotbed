package vm

import (
	"slices"
	"testing"
)

// A machined machine's guest is told the vCPUs it boots with, what it asks
// or the default, to check it has them all (issue 38).
func TestMachinedBootArgsSayItsVCPUs(t *testing.T) {
	cfg := Config{DefaultVCPUs: 8}
	if args := machinedBootArgs(cfg, LaunchSpec{}); !slices.Contains(args, "HOTBED_VCPUS=8") {
		t.Fatalf("default machine's boot args = %q, want HOTBED_VCPUS=8", args)
	}
	if args := machinedBootArgs(cfg, LaunchSpec{VCPUs: 3}); !slices.Contains(args, "HOTBED_VCPUS=3") {
		t.Fatalf("3-vCPU machine's boot args = %q, want HOTBED_VCPUS=3", args)
	}
}
