//go:build linux

package worker

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/semistrict/hotbed/internal/unit"
)

func TestBoundMachinedCgroup(t *testing.T) {
	t.Parallel()
	// Missing directory (non-VM host) is a no-op.
	if err := boundMachinedCgroup(filepath.Join(t.TempDir(), "missing"), unit.Backstop{High: 1 << 30, Max: 2 << 30}); err != nil {
		t.Fatalf("missing cgroup dir returned err: %v", err)
	}

	dir := t.TempDir()
	for _, f := range []string{"memory.high", "memory.max", "memory.swap.max", "cpu.weight", "cpu.idle", "io.weight", "io.prio.class"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("max\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte("memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	bs := unit.Backstop{
		High:    16 << 30,
		Max:     18 << 30,
		SwapMax: 4 << 30,
	}
	if err := boundMachinedCgroup(dir, bs); err != nil {
		t.Fatalf("boundMachinedCgroup: %v", err)
	}
	check := func(file, want string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if string(raw) != want {
			t.Errorf("%s = %q, want %q", file, string(raw), want)
		}
	}
	check("memory.high", strconv.FormatInt(bs.High, 10))
	check("memory.max", strconv.FormatInt(bs.Max, 10))
	check("memory.swap.max", strconv.FormatInt(bs.SwapMax, 10))
	check("cpu.weight", "1")
	check("cpu.idle", "1")
	check("io.weight", "default 1")
	check("io.prio.class", "idle")
	check("cgroup.subtree_control", "+cpu")

	// SwapMax == 0 writes "max" (unbounded swap on non-zram hosts).
	bs.SwapMax = 0
	if err := boundMachinedCgroup(dir, bs); err != nil {
		t.Fatalf("boundMachinedCgroup(SwapMax=0): %v", err)
	}
	check("memory.swap.max", "max")

	// applyCgroupIdleIOPrio sets io.prio.class=idle when present and is a no-op when absent.
	sliceDir := t.TempDir()
	applyCgroupIdleIOPrio(sliceDir) // absent: must not create file or fail
	if _, err := os.Stat(filepath.Join(sliceDir, "io.prio.class")); !os.IsNotExist(err) {
		t.Fatalf("applyCgroupIdleIOPrio created missing file: %v", err)
	}
	ioPrioPath := filepath.Join(sliceDir, "io.prio.class")
	if err := os.WriteFile(ioPrioPath, []byte("no-change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	applyCgroupIdleIOPrio(sliceDir)
	if got, err := os.ReadFile(ioPrioPath); err != nil || string(got) != "idle" {
		t.Fatalf("io.prio.class = (%q, %v), want %q", string(got), err, "idle")
	}
}
