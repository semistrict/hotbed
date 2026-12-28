package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/semistrict/hotbed/internal/bench"
	"github.com/semistrict/hotbed/internal/sysinfo"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

// prepareHost readies a Linux machine for the worker's commands: their
// slice, its priority and its memory bound, and the measurements'
// isolation.
func prepareHost(ctx context.Context, h hostPrep) error {
	// Ensure workspace commands (via the command user's kvm supplementary group)
	// can open /dev/userfaultfd read-write on Linux hosts, matching Firecracker
	// guests (cmd/hotbed-guestd/devperms.go) and persisting across reboots.
	if err := EnsureUserfaultfdAccess(ctx, h.effCfg.User); err != nil {
		return fmt.Errorf("configure /dev/userfaultfd access for %s: %w", h.effCfg.User, err)
	}
	// Lower the work slice's CPU and IO priority so normal commands yield to
	// desktop and system processes while still sharing spare CPU among
	// themselves by their per-command CPUWeight=. Measurements run in a
	// sibling slice (*_bench.slice) at normal priority.
	if err := unit.StopLeftExecs(ctx); err != nil {
		return fmt.Errorf("stop the last worker's chroot git: %w", err)
	}
	if err := unit.StartSlice(ctx, h.workSlice); err != nil {
		return fmt.Errorf("start work slice %s: %w", h.workSlice, err)
	}
	if err := unit.SetProperties(ctx, h.workSlice, "CPUWeight=idle", "IOWeight=1"); err != nil {
		return fmt.Errorf("set work slice %s priority: %w", h.workSlice, err)
	}
	// Bound what the commands take together, base builds and work alike,
	// leaving the host room to stay up (board 9128). On zram hosts, swap
	// sits in kernel RAM outside the slice's memcg, so the backstop also
	// caps MemorySwapMax and accounts for zram's RAM footprint (board 9361).
	// The engine measures its memory, and admits and parks by it, within
	// this bound. The measurement slice is its sibling, outside it.
	host, err := sysinfo.Meminfo()
	if err != nil {
		return fmt.Errorf("read the host's memory: %w", err)
	}
	swaps, err := sysinfo.Swaps()
	if err != nil {
		return fmt.Errorf("read the host's swap: %w", err)
	}
	var cladefsFloor int64
	if b := h.ecfg.cladefs(); b != nil {
		if osStats, err := b.SampleObjectStore(ctx); err == nil && osStats != nil {
			cladefsFloor = int64(osStats.GetExtentCacheFloorBytes())
		}
	}
	cladefsReserve := unit.CladefsReserve(host.Total, cladefsFloor)
	backstop := unit.BackstopForWithReserve(host.Total, unit.Swap{Zram: swaps.ZramBytes, Disk: swaps.DiskBytes}, cladefsReserve)
	if static, err := unit.StaticMemoryLimits(ctx, h.workSlice, host.Total); err != nil {
		slog.Warn("read static work slice memory limits", "slice", h.workSlice, "err", err)
	} else {
		backstop = backstop.Clamp(static)
	}
	if err := unit.SetProperties(ctx, h.workSlice, backstop.Properties()...); err != nil {
		return fmt.Errorf("bound work slice %s's memory: %w", h.workSlice, err)
	}
	if err := boundMachinedCgroup(vm.DefaultLinuxMachinedCgroupBase, backstop); err != nil {
		return fmt.Errorf("bound machined VM cgroup %s: %w", vm.DefaultLinuxMachinedCgroupBase, err)
	}
	slog.Info("work slice memory bounded",
		"slice", h.workSlice,
		"high", backstop.High,
		"max", backstop.Max,
		"swapMax", backstop.SwapMax,
		"headroom", backstop.Headroom,
		"reserve", backstop.Reserve,
		"cladefsFloor", cladefsFloor,
		"zram", swaps.ZramBytes,
		"diskSwap", swaps.DiskBytes,
	)
	// Under /run: what an isolation saves of the host lasts as long as the
	// kernel's settings it changed.
	benchOpts := bench.Options{
		State: "/run/hotbed/bench", Slice: BenchSlice(h.effCfg.Slice),
		WorkSlice: h.workSlice, Systemd: Systemd{},
	}
	// A VM's writes go through cladefsd, which no cgroup cap reaches: held
	// back beside a measurement, as its guest says what it wrote.
	if h.ecfg.VM != nil {
		benchOpts.Writes, benchOpts.WritesTo = h.ecfg.VM.VolumeWrites, "the VMs' disks"
	}
	if h.cfg.Bench != nil {
		iso, err := bench.New(*h.cfg.Bench, benchOpts)
		if err != nil {
			return fmt.Errorf("the worker's measurements: %w", err)
		}
		h.ecfg.Bench = iso
	} else if err := bench.GiveBack(ctx, benchOpts); err != nil {
		// A worker that took measurements before its config stopped them.
		slog.Error("give back a measurement's isolation", "err", err)
	}
	return nil
}

// boundMachinedCgroup writes the work-slice memory/swap/CPU/IO backstop onto
// machined's VM cgroup base (/sys/fs/cgroup/machined-vms) so Firecracker VMs
// cannot grow past the host's memory/swap reserve and starve cladefsd or
// trigger global OOM kills of system daemons (board 15777). A missing cgroup
// directory (non-VM host) is a no-op.
func boundMachinedCgroup(cgroupBase string, backstop unit.Backstop) error {
	if _, err := os.Stat(cgroupBase); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	swapMax := "max"
	if backstop.SwapMax > 0 {
		swapMax = strconv.FormatInt(backstop.SwapMax, 10)
	}
	required := [][2]string{
		{"memory.high", strconv.FormatInt(backstop.High, 10)},
		{"memory.max", strconv.FormatInt(backstop.Max, 10)},
		{"memory.swap.max", swapMax},
	}
	for _, kv := range required {
		p := filepath.Join(cgroupBase, kv[0])
		if err := os.WriteFile(p, []byte(kv[1]), 0o644); err != nil {
			if kv[0] == "memory.swap.max" && errors.Is(err, os.ErrNotExist) {
				continue // host without swap accounting
			}
			return fmt.Errorf("write %s=%s: %w", p, kv[1], err)
		}
	}
	// Best-effort low CPU/IO priority matching CPUWeight=idle / IOWeight=1.
	for _, kv := range [][2]string{{"cpu.weight", "1"}, {"io.weight", "default 1"}} {
		p := filepath.Join(cgroupBase, kv[0])
		if err := os.WriteFile(p, []byte(kv[1]), 0o644); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("set machined VM cgroup priority", "path", p, "value", kv[1], "err", err)
		}
	}
	// Delegate cpu (and best-effort io) into machined's per-VM cgroup leaves so
	// competing VMs share CPU fairly by cgroup cpu.weight rather than flatly per
	// vCPU thread (board 20514).
	if err := enableMachinedSubtreeControllers(cgroupBase); err != nil {
		return err
	}
	return nil
}

// hostUnits runs the worker's commands as systemd units.
func hostUnits() Units { return Systemd{} }

// hostSystem measures the machine as commands in slice (and machined's VM
// cgroup tree) get it.
func hostSystem(slice string) System {
	return &Linux{
		Slice:       slice,
		VMCgroupDir: strings.TrimPrefix(vm.DefaultLinuxMachinedCgroupBase, "/sys/fs/cgroup/"),
	}
}
