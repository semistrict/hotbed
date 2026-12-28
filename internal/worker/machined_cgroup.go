package worker

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
