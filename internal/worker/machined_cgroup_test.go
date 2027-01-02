package worker

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/fake"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/unit"
)

type stubGuestRuntime struct {
	runtime.WorkspaceRuntime
}

func (*stubGuestRuntime) StartCommand(context.Context, string, runtime.CommandSpec) error {
	return nil
}

func (*stubGuestRuntime) StopCommand(context.Context, string, string, time.Duration) error {
	return nil
}

func (*stubGuestRuntime) StatusMany(context.Context, string, []string) (map[string]runtime.CommandStatus, error) {
	return map[string]runtime.CommandStatus{}, nil
}

func (*stubGuestRuntime) StreamLogs(ctx context.Context, _, _ string, _ int64, follow bool, _ io.Writer) (int64, error) {
	if follow {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return 0, nil
}

func TestEnableMachinedSubtreeControllers(t *testing.T) {
	t.Parallel()

	t.Run("enables cpu when missing", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte("memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := enableMachinedSubtreeControllers(dir); err != nil {
			t.Fatalf("enableMachinedSubtreeControllers: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "+cpu" {
			t.Fatalf("cgroup.subtree_control = %q, want %q", string(got), "+cpu")
		}
	})

	t.Run("noop when cpu already enabled", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "cgroup.controllers"), []byte("cpu memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte("cpu memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := enableMachinedSubtreeControllers(dir); err != nil {
			t.Fatalf("enableMachinedSubtreeControllers: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "cpu memory\n" {
			t.Fatalf("cgroup.subtree_control unexpectedly rewritten to %q", string(got))
		}
	})

	t.Run("delegates cpu from parent when absent in base controllers", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		base := filepath.Join(root, "machined-vms")
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte("memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "cgroup.controllers"), []byte("memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "cgroup.subtree_control"), []byte("memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := enableMachinedSubtreeControllers(base); err != nil {
			t.Fatalf("enableMachinedSubtreeControllers: %v", err)
		}
		gotParent, err := os.ReadFile(filepath.Join(root, "cgroup.subtree_control"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotParent) != "+cpu" {
			t.Fatalf("parent cgroup.subtree_control = %q, want %q", string(gotParent), "+cpu")
		}
	})

	t.Run("fails hard if cpu subtree write fails", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "cgroup.controllers"), []byte("cpu memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(dir, "cgroup.subtree_control")
		if err := os.WriteFile(sub, []byte("memory\n"), 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sub, 0o644) })
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0444 file mode")
		}
		if err := enableMachinedSubtreeControllers(dir); err == nil || !strings.Contains(err.Error(), "enable cpu controller") {
			t.Fatalf("err = %v, want enable cpu controller error", err)
		}
	})

	t.Run("noop when cgroup files absent", func(t *testing.T) {
		t.Parallel()
		if err := enableMachinedSubtreeControllers(t.TempDir()); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
	})
}

func TestGuestExecutorAppliesVMCPUWeight(t *testing.T) {
	t.Parallel()

	cgRoot := t.TempDir()
	machinedBase := filepath.Join(cgRoot, "machined-vms")
	wsLeaf := filepath.Join(machinedBase, "machined-vm-hotbed-vm-ws-fair-1234-1")
	if err := os.MkdirAll(wsLeaf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(machinedBase, "cgroup.controllers"), []byte("cpu memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(machinedBase, "cgroup.subtree_control"), []byte("cpu memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsLeaf, "cgroup.procs"), []byte("4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	weightFile := filepath.Join(wsLeaf, "cpu.weight")
	if err := os.WriteFile(weightFile, []byte("100\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	readWeight := func(t *testing.T) string {
		t.Helper()
		b, err := os.ReadFile(weightFile)
		if err != nil {
			t.Fatalf("read cpu.weight: %v", err)
		}
		return strings.TrimSpace(string(b))
	}

	ru := newGuestExecutor(t.Context(), &stubGuestRuntime{}, &fake.Units{}, 0, 0)
	ru.cgroupRoot = cgRoot
	ru.machinedCgroupBase = machinedBase
	t.Cleanup(ru.Close)

	// Optional freshen (weight 20) sets host VM cpu.weight to 20.
	if err := ru.Start(t.Context(), launch{
		ref:   cmdRef{unit: "hotbed-f1", target: "ws-fair", id: "f1", cpuWeight: int(optionalFreshenCPUWeight)},
		guest: runtime.CommandSpec{ID: "f1", Argv: []string{"true"}, CPUWeight: int(optionalFreshenCPUWeight)},
	}); err != nil {
		t.Fatalf("Start freshen: %v", err)
	}
	if got := readWeight(t); got != "20" {
		t.Fatalf("cpu.weight after optional freshen = %q, want 20", got)
	}

	// A concurrent normal command (CPUWeight=0 -> default 100) raises the VM's
	// host cpu.weight to the max (100).
	if err := ru.Start(t.Context(), launch{
		ref:   cmdRef{unit: "hotbed-c1", target: "ws-fair", id: "c1"},
		guest: runtime.CommandSpec{ID: "c1", Argv: []string{"true"}},
	}); err != nil {
		t.Fatalf("Start normal: %v", err)
	}
	if got := readWeight(t); got != "100" {
		t.Fatalf("cpu.weight with normal+freshen = %q, want 100", got)
	}

	// Stopping the normal command leaves only the optional freshen -> 20.
	if err := ru.Stop(t.Context(), cmdRef{unit: "hotbed-c1", target: "ws-fair", id: "c1"}); err != nil {
		t.Fatalf("Stop c1: %v", err)
	}
	if got := readWeight(t); got != "20" {
		t.Fatalf("cpu.weight after normal stopped = %q, want 20", got)
	}

	// Stopping the freshen leaves the warm VM idle -> resets to default 100.
	if err := ru.Stop(t.Context(), cmdRef{unit: "hotbed-f1", target: "ws-fair", id: "f1"}); err != nil {
		t.Fatalf("Stop f1: %v", err)
	}
	if got := readWeight(t); got != "100" {
		t.Fatalf("cpu.weight after freshen stopped = %q, want 100", got)
	}

	// register (adoption after worker restart / migration) restores cpuWeight.
	ru.register(cmdRef{unit: "hotbed-f2", target: "ws-fair", id: "f2", cpuWeight: 20}, "")
	if got := readWeight(t); got != "20" {
		t.Fatalf("cpu.weight after register(20) = %q, want 20", got)
	}
	ru.unregister("hotbed-f2")
	if got := readWeight(t); got != "100" {
		t.Fatalf("cpu.weight after unregister = %q, want 100", got)
	}

	// Bench VMs run in benchSlice, not machined-vms: must not overwrite leaf weight.
	if err := os.WriteFile(weightFile, []byte("77\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ru.Start(t.Context(), launch{
		ref:   cmdRef{unit: "hotbed-b1", target: "ws-fair", id: "b1"},
		guest: runtime.CommandSpec{ID: "b1", Argv: []string{"true"}, VM: unit.VMBoot{BenchCPUs: "4-5"}},
	}); err != nil {
		t.Fatalf("Start bench: %v", err)
	}
	if got := readWeight(t); got != "77" {
		t.Fatalf("bench command overwrote machined-vms cpu.weight to %q, want untouched 77", got)
	}
}

func TestGuestExecutorSelfHealsMissingCPUSubtreeControl(t *testing.T) {
	t.Parallel()
	cgRoot := t.TempDir()
	machinedBase := filepath.Join(cgRoot, "machined-vms")
	wsLeaf := filepath.Join(machinedBase, "machined-vm-hotbed-vm-ws-heal-1234-1")
	if err := os.MkdirAll(wsLeaf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(machinedBase, "cgroup.controllers"), []byte("cpu memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate machined starting with only +memory delegated (missing +cpu) and
	// default priority files on machined-vms.
	if err := os.WriteFile(filepath.Join(machinedBase, "cgroup.subtree_control"), []byte("memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][2]string{
		{"cpu.weight", "100\n"},
		{"cpu.idle", "0\n"},
		{"io.weight", "default 100\n"},
		{"io.prio.class", "no-change\n"},
	} {
		if err := os.WriteFile(filepath.Join(machinedBase, kv[0]), []byte(kv[1]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsLeaf, "cgroup.procs"), []byte("9999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	procRoot := t.TempDir()
	procOOM := filepath.Join(procRoot, "9999", "oom_score_adj")
	if err := os.MkdirAll(filepath.Dir(procOOM), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(procOOM, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Notice cpu.weight does NOT exist yet in wsLeaf.
	ru := newGuestExecutor(t.Context(), &stubGuestRuntime{}, &fake.Units{}, 0, 0)
	ru.cgroupRoot = cgRoot
	ru.machinedCgroupBase = machinedBase
	ru.procRoot = procRoot
	t.Cleanup(ru.Close)

	if err := ru.Start(t.Context(), launch{
		ref:   cmdRef{unit: "hotbed-h1", target: "ws-heal", id: "h1"},
		guest: runtime.CommandSpec{ID: "h1", Argv: []string{"true"}},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	gotSub, err := os.ReadFile(filepath.Join(machinedBase, "cgroup.subtree_control"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotSub) != "+cpu" {
		t.Fatalf("cgroup.subtree_control = %q, want %q", string(gotSub), "+cpu")
	}
	if gotOOM, err := os.ReadFile(procOOM); err != nil || string(gotOOM) != "1000" {
		t.Fatalf("VM oom_score_adj = (%q, %v), want 1000", string(gotOOM), err)
	}
	for _, kv := range [][2]string{
		{"cpu.weight", "1"},
		{"cpu.idle", "1"},
		{"io.weight", "default 1"},
		{"io.prio.class", "idle"},
	} {
		got, err := os.ReadFile(filepath.Join(machinedBase, kv[0]))
		if err != nil {
			t.Fatalf("read %s: %v", kv[0], err)
		}
		if string(got) != kv[1] {
			t.Errorf("%s = %q, want %q", kv[0], string(got), kv[1])
		}
	}
}
