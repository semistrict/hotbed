package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	machinedv1 "github.com/semistrict/cladefs/go/machined/v1"

	"github.com/semistrict/hotbed/internal/unit"
)

// vcpuThreadPrefix is how Firecracker names a vCPU's thread: "fc_vcpu 3"
// runs vCPU 3.
const vcpuThreadPrefix = "fc_vcpu "

// CanPinVCPUs reports whether this Machined instance can pin vCPU threads
// (Linux Firecracker supports it via Machine.Pid; macOS HVF does not).
func (d *Machined) CanPinVCPUs() bool {
	return d.goos() == "linux"
}

// PinVCPUs implements VCPUPinner on Linux: it looks up unit's Firecracker PID
// via machined's GetMachine RPC, places it into a no-swap leaf cgroup under
// benchSlice (whose exclusive cpuset partition holds cpus), finds every
// "fc_vcpu N" thread in /proc/<pid>/task, and pins vCPU i to cpus[i].
func (d *Machined) PinVCPUs(ctx context.Context, unitName, benchSlice string, cpus []int) error {
	if !d.CanPinVCPUs() {
		return errors.New("vCPU pinning is only supported on Linux machined (Firecracker)")
	}
	got, err := d.client.GetMachine(ctx, &machinedv1.GetMachineRequest{Name: unitName})
	if err != nil {
		return fmt.Errorf("inspect machine %s for vCPU pinning: %w", unitName, err)
	}
	pid := got.GetMachine().GetPid()
	if pid == 0 {
		return fmt.Errorf("%s has no running VM process (pid 0) to pin vCPUs of", unitName)
	}
	if benchSlice != "" {
		leaf, err := placePIDInBenchSlice(d.root(), benchSlice, unitName, pid)
		if err != nil {
			return err
		}
		d.mu.Lock()
		d.benchLeaves[unitName] = leaf
		d.mu.Unlock()
	}
	threads, err := vcpuThreadsOfPID(d.root(), pid)
	if err != nil {
		return err
	}
	if len(threads) != len(cpus) {
		return fmt.Errorf("%s runs %d vCPU threads, not the %d it booted with", unitName, len(threads), len(cpus))
	}
	pin := d.setAffinity
	if pin == nil {
		pin = setThreadAffinity
	}
	for vcpu, cpu := range cpus {
		tid, ok := threads[vcpu]
		if !ok {
			return fmt.Errorf("%s runs no thread for vCPU %d", unitName, vcpu)
		}
		if err := pin(tid, cpu); err != nil {
			return fmt.Errorf("pin vCPU %d (thread %d) to CPU %d: %w", vcpu, tid, cpu, err)
		}
	}
	return nil
}

// root is where d finds /sys and /proc.
func (d *Machined) root() string {
	if d.fsRoot == "" {
		return "/"
	}
	return d.fsRoot
}

func (d *Machined) cleanupBenchLeaf(unitName string) {
	d.mu.Lock()
	leaf := d.benchLeaves[unitName]
	delete(d.benchLeaves, unitName)
	d.mu.Unlock()
	if leaf != "" {
		_ = os.Remove(leaf)
	}
}

// placePIDInBenchSlice creates a leaf cgroup directory under benchSlice's
// cgroup with memory.swap.max=0 and moves pid into it so all of Firecracker's
// threads inherit benchSlice's exclusive cpuset partition and never swap.
func placePIDInBenchSlice(root, benchSlice, unitName string, pid uint32) (string, error) {
	slicePath := filepath.Join(root, "sys/fs/cgroup", unit.SliceDir(benchSlice))
	if _, err := os.Stat(slicePath); err != nil {
		return "", fmt.Errorf("measurement slice cgroup %s: %w", slicePath, err)
	}
	leaf := filepath.Join(slicePath, unitName)
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		return "", fmt.Errorf("create measurement VM cgroup %s: %w", leaf, err)
	}
	// Disable swap for the measurement VM (best-effort if memory controller
	// files are absent in a synthetic test hierarchy).
	swapMax := filepath.Join(leaf, "memory.swap.max")
	if _, err := os.Stat(swapMax); err == nil {
		if err := os.WriteFile(swapMax, []byte("0\n"), 0o644); err != nil {
			_ = os.Remove(leaf)
			return "", fmt.Errorf("disable swap on %s: %w", leaf, err)
		}
	}
	procs := filepath.Join(leaf, "cgroup.procs")
	if err := os.WriteFile(procs, []byte(strconv.FormatUint(uint64(pid), 10)+"\n"), 0o644); err != nil {
		_ = os.Remove(leaf)
		return "", fmt.Errorf("move VM pid %d into measurement cgroup %s: %w", pid, leaf, err)
	}
	return leaf, nil
}

// vcpuThreadsOfPID finds every "fc_vcpu N" thread of pid by reading
// <root>/proc/<pid>/task/<tid>/comm.
func vcpuThreadsOfPID(root string, pid uint32) (map[int]int, error) {
	taskDir := filepath.Join(root, "proc", strconv.FormatUint(uint64(pid), 10), "task")
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return nil, fmt.Errorf("list threads of VM pid %d: %w", pid, err)
	}
	out := map[int]int{}
	for _, ent := range entries {
		tid, err := strconv.Atoi(ent.Name())
		if err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(taskDir, ent.Name(), "comm"))
		if errors.Is(err, fs.ErrNotExist) {
			continue // a thread that ended meanwhile
		}
		if err != nil {
			return nil, err
		}
		n, ok := strings.CutPrefix(strings.TrimSpace(string(comm)), vcpuThreadPrefix)
		if !ok {
			continue
		}
		vcpu, err := strconv.Atoi(n)
		if err != nil {
			return nil, fmt.Errorf("thread %d is named %q, not a vCPU's", tid, strings.TrimSpace(string(comm)))
		}
		out[vcpu] = tid
	}
	return out, nil
}
