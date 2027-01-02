package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/semistrict/hotbed/internal/unit"
)

const (
	defaultVMCPUWeight = 100
	minVMCPUWeight     = 1
	maxVMCPUWeight     = 10000
)

func normalizeVMCPUWeight(w int) int {
	if w <= 0 {
		return defaultVMCPUWeight
	}
	return min(max(w, minVMCPUWeight), maxVMCPUWeight)
}

// writeExistingCgroupFile writes value to an existing cgroup control file
// without O_CREAT so missing kernel attributes (e.g. cpu.idle or io.prio.class
// on older kernels, or in synthetic test dirs) return os.ErrNotExist instead
// of creating a file.
func writeExistingCgroupFile(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(value)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// setProcessOOMScoreAdj writes score to <procRoot>/<pid>/oom_score_adj without
// O_CREAT so missing or already-exited PIDs are silently ignored.
func setProcessOOMScoreAdj(procRoot string, pid, score int) {
	if procRoot == "" || pid <= 0 {
		return
	}
	p := filepath.Join(procRoot, strconv.Itoa(pid), "oom_score_adj")
	if err := writeExistingCgroupFile(p, strconv.Itoa(score)); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
		slog.Warn("set process oom_score_adj", "pid", pid, "score", score, "err", err)
	}
}

// setCgroupTreeOOMScoreAdj sets oom_score_adj on every live PID in cgroupDir
// and its descendant cgroups (best-effort).
func setCgroupTreeOOMScoreAdj(procRoot, cgroupDir string, score int) {
	if procRoot == "" || cgroupDir == "" {
		return
	}
	_ = filepath.WalkDir(cgroupDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "cgroup.procs" {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, field := range strings.Fields(string(b)) {
			if pid, perr := strconv.Atoi(field); perr == nil && pid > 0 {
				setProcessOOMScoreAdj(procRoot, pid, score)
			}
		}
		return nil
	})
}

// applyMachinedCgroupPriority lowers CPU and I/O priority on machined's VM
// cgroup base (/sys/fs/cgroup/machined-vms) so Firecracker VMs yield to desktop
// apps and system services on both CPU (cpu.idle=1 SCHED_IDLE + cpu.weight=1)
// and block I/O (io.weight=default 1 + io.prio.class=idle), while still sharing
// spare CPU fairly among competing VMs by each leaf's cpu.weight, and ensures
// every live Firecracker VM has oom_score_adj=1000 so VMs are always OOM-killed
// before desktop apps.
func applyMachinedCgroupPriority(cgroupBase string) {
	applyMachinedCgroupPriorityWithProc(cgroupBase, "/proc")
}

func applyMachinedCgroupPriorityWithProc(cgroupBase, procRoot string) {
	for _, kv := range [][2]string{
		{"cpu.weight", "1"},
		{"cpu.idle", "1"},
		{"io.weight", "default 1"},
		{"io.prio.class", "idle"},
	} {
		p := filepath.Join(cgroupBase, kv[0])
		if err := writeExistingCgroupFile(p, kv[1]); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("set machined VM cgroup priority", "path", p, "value", kv[1], "err", err)
		}
	}
	setCgroupTreeOOMScoreAdj(procRoot, cgroupBase, unit.OOMScoreAdjust)
}

// applyCgroupIdleIOPrio sets io.prio.class=idle on a cgroup directory when the
// kernel exposes blk-ioprio so direct I/O from units in that slice yields to
// desktop and system best-effort I/O even on schedulers without io.weight.
func applyCgroupIdleIOPrio(cgroupDir string) {
	p := filepath.Join(cgroupDir, "io.prio.class")
	if err := writeExistingCgroupFile(p, "idle"); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("set cgroup idle io.prio.class", "path", p, "err", err)
	}
}

// enableMachinedSubtreeControllers delegates cpu (required when available) and
// io (best-effort) down through machined's VM cgroup base
// (/sys/fs/cgroup/machined-vms/cgroup.subtree_control). machined itself only
// enables +memory, which leaves every Firecracker VM leaf without a cpu
// controller so all vCPU threads across all VMs compete flatly per thread
// instead of per VM by cpu.weight (board 20514).
func enableMachinedSubtreeControllers(cgroupBase string) error {
	avail, ok, err := readCgroupWordList(filepath.Join(cgroupBase, "cgroup.controllers"))
	if err != nil || !ok {
		return err
	}
	// If cpu is not yet delegated into cgroupBase from its parent (e.g. root
	// /sys/fs/cgroup on a fresh host), try delegating it from the parent first.
	if !slices.Contains(avail, "cpu") {
		parent := filepath.Dir(filepath.Clean(cgroupBase))
		if parent != cgroupBase {
			if pAvail, pok, _ := readCgroupWordList(filepath.Join(parent, "cgroup.controllers")); pok && slices.Contains(pAvail, "cpu") {
				if pSub, sok, _ := readCgroupWordList(filepath.Join(parent, "cgroup.subtree_control")); sok && !slices.Contains(pSub, "cpu") {
					_ = os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+cpu"), 0o644)
					if refreshed, rok, rerr := readCgroupWordList(filepath.Join(cgroupBase, "cgroup.controllers")); rerr == nil && rok {
						avail = refreshed
					}
				}
			}
		}
	}

	subPath := filepath.Join(cgroupBase, "cgroup.subtree_control")
	enabled, ok, err := readCgroupWordList(subPath)
	if err != nil || !ok {
		return err
	}
	if slices.Contains(avail, "cpu") && !slices.Contains(enabled, "cpu") {
		if err := os.WriteFile(subPath, []byte("+cpu"), 0o644); err != nil {
			return fmt.Errorf("enable cpu controller in %s: %w", subPath, err)
		}
	}
	if slices.Contains(avail, "io") && !slices.Contains(enabled, "io") {
		if err := os.WriteFile(subPath, []byte("+io"), 0o644); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("enable io controller on machined VM cgroup", "path", subPath, "err", err)
		}
	}
	return nil
}

func readCgroupWordList(path string) ([]string, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return strings.Fields(string(b)), true, nil
}
