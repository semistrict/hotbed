package vm

import (
	"slices"
	"testing"
)

// A guest samples its threads' waits, which costs it a little at every switch,
// unless its VM is for a measurement.
func TestMeasuredVMsAreTold(t *testing.T) {
	const told = "HOTBED_MEASURED=1"
	if got := guestdBootParams(Config{}, LaunchSpec{BenchCPUs: "4-7"}, 4); !slices.Contains(got, told) {
		t.Errorf("a benchmark's VM boots with %q, want %s", got, told)
	}
	if got := guestdBootParams(Config{}, LaunchSpec{}, 4); slices.Contains(got, told) {
		t.Errorf("a common VM boots with %q, want no %s", got, told)
	}
}
