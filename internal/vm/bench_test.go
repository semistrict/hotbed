package vm

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/unit"
)

type benchVMHost struct {
	mgr    *Manager
	vmm    *Machined
	client *fakeMachinedClient
	root   string
	pins   map[int]int // thread -> CPU
}

func newBenchVMHost(t *testing.T, benchSlice, goos string) *benchVMHost {
	t.Helper()
	root := t.TempDir()
	images := t.TempDir()
	kernelPath := filepath.Join(images, "vmlinux")
	guestdPath := filepath.Join(images, "hotbed-guestd")
	writeTestFile(t, kernelPath, "fake-kernel")
	writeTestFile(t, guestdPath, "fake-guestd")

	if benchSlice != "" {
		sliceDir := filepath.Join(root, "sys/fs/cgroup", unit.SliceDir(benchSlice))
		if err := os.MkdirAll(sliceDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	fc := newFakeMachinedClient()
	// Populate /proc/<pid>/task/<tid>/comm for the PID StartMachine assigns (4201).
	const expectedPID = 4201
	threads := map[int]string{900: "firecracker", 901: "fc_vcpu 0", 902: "fc_vcpu 1", 903: "fc_extent_q0"}
	for tid, comm := range threads {
		writeTestFile(t, filepath.Join(root, "proc", strconv.Itoa(expectedPID), "task", strconv.Itoa(tid), "comm"), comm+"\n")
	}

	h := &benchVMHost{client: fc, root: root, pins: map[int]int{}}
	vmm := NewMachined(fc, images, WithMachinedGOOS(goos))
	vmm.fsRoot = root
	vmm.setAffinity = func(tid, cpu int) error {
		h.pins[tid] = cpu
		return nil
	}
	h.vmm = vmm

	mgr, err := NewManager(Config{
		RunDir:          shortSockDir(t),
		KernelPath:      kernelPath,
		GuestdBin:       guestdPath,
		Slice:           "user-1000-hotbed.slice",
		BenchSlice:      benchSlice,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 2 * time.Second,
	}, WithVMM(vmm), WithDialerFactory(startTestGuestd(t)))
	if err != nil {
		t.Fatal(err)
	}
	h.mgr = mgr
	return h
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A measurement's VM on Linux machined is placed in a leaf cgroup under the
// measurement slice and each of its vCPU threads is pinned to a measurement
// CPU in order; reconnecting preserves BenchCPUs.
func TestManagerBootsAMeasurementsVMPinned(t *testing.T) {
	ctx := context.Background()
	h := newBenchVMHost(t, "user-1000-hotbed_bench.slice", "linux")
	inst, err := h.mgr.Start(ctx, LaunchSpec{ID: "ws-m", CellHostPath: "5/40", VCPUs: 2, BenchCPUs: "4-7,12-15"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if want := map[int]int{901: 4, 902: 5}; !maps.Equal(h.pins, want) {
		t.Errorf("pinned threads to CPUs %v, want %v", h.pins, want)
	}
	if inst.BenchCPUs != "4-7,12-15" {
		t.Errorf("instance BenchCPUs = %q", inst.BenchCPUs)
	}
	procsPath := filepath.Join(h.root, "sys/fs/cgroup", unit.SliceDir("user-1000-hotbed_bench.slice"), "hotbed-vm-ws-m", "cgroup.procs")
	gotProcs, err := os.ReadFile(procsPath)
	if err != nil || strings.TrimSpace(string(gotProcs)) != "4201" {
		t.Errorf("bench leaf cgroup.procs = (%q, %v), want 4201", strings.TrimSpace(string(gotProcs)), err)
	}

	again, err := NewManager(h.mgr.configSnapshot(), WithVMM(h.vmm), WithDialerFactory(h.mgr.dialerFn))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := again.Reconnect(ctx); err != nil || n != 1 {
		t.Fatalf("Reconnect = %d, %v", n, err)
	}
	if got := again.Get("ws-m").BenchCPUs; got != "4-7,12-15" {
		t.Errorf("reconnected BenchCPUs = %q", got)
	}
}

// A measurement's VM that can't be booted as one fails before anything of
// it runs: more vCPUs than measurement CPUs, no measurement slice, or macOS
// machined (which cannot pin vCPUs).
func TestManagerRefusesAMeasurementsVMItCannotIsolate(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, slice, goos string
		vcpus             int
		want              string
	}{
		{"more vCPUs than CPUs", "hotbed_bench.slice", "linux", 5, "vm ws-m: a measurement's VM of 5 vCPUs is more than its 4 measurement CPUs (4-7)"},
		{"no measurement slice", "", "linux", 2, "vm ws-m: a measurement's VM needs the measurement slice, which the VM manager's config names none of"},
		{"darwin machined cannot pin", "hotbed_bench.slice", "darwin", 2, "vm ws-m: its VMM cannot pin vCPUs, which a measurement's VM needs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBenchVMHost(t, tc.slice, tc.goos)
			_, err := h.mgr.Start(ctx, LaunchSpec{ID: "ws-m", CellHostPath: "5/40", VCPUs: tc.vcpus, BenchCPUs: "4-7"})
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Start = %v, want %q", err, tc.want)
			}
			if len(h.client.createReqs) != 0 {
				t.Errorf("created %d machines, want 0", len(h.client.createReqs))
			}
		})
	}
}

// A VM whose vCPU threads aren't all there to pin fails, rather than run a
// measurement unpinned.
func TestPinVCPUsFailsWithoutEveryVCPUThread(t *testing.T) {
	h := newBenchVMHost(t, "hotbed_bench.slice", "linux")
	_, _ = h.client.CreateMachine(t.Context(), nil) // seed nothing; call StartMachine directly below
	// Start a machine so GetMachine returns pid 4201 (which has 2 fc_vcpu threads).
	_, err := h.mgr.Start(t.Context(), LaunchSpec{ID: "ws-m", CellHostPath: "5/40", VCPUs: 2})
	if err != nil {
		t.Fatal(err)
	}
	err = h.vmm.PinVCPUs(context.Background(), "hotbed-vm-ws-m", "hotbed_bench.slice", []int{4, 5, 6})
	if want := "hotbed-vm-ws-m runs 2 vCPU threads, not the 3 it booted with"; err == nil || err.Error() != want {
		t.Fatalf("PinVCPUs = %v, want %q", err, want)
	}
}
