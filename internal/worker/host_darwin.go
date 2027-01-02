package worker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/sysinfo"
)

const darwinWorkerProcessNice = 15

// prepareHost checks a Mac can be the worker it is configured as: every
// command runs in a VM of machined's, which macOS gives its memory and CPU
// as it does any process, so there is no slice to make or bound. It also
// lowers the worker's own nice value so direct subprocesses yield to desktop
// apps even when launched outside macworker.Supervisor.
func prepareHost(_ context.Context, h hostPrep) error {
	if err := unix.Setpriority(unix.PRIO_PROCESS, 0, darwinWorkerProcessNice); err != nil {
		slog.Warn("lower macOS worker process nice", "nice", darwinWorkerProcessNice, "err", err)
	}
	if h.ecfg.VM == nil {
		return api.Errorf(api.CodePlatformNotSupported, "a macOS worker runs every command in a VM of machined's: enable vm with machinedSock in hotbed.json")
	}
	if h.cfg.Bench != nil {
		return api.Errorf(api.CodePlatformNotSupported, "measurements isolate a Linux machine's CPUs, IRQs and disks: a macOS worker takes none").
			WithSuggestion("remove bench from this worker's hotbed.json")
	}
	return nil
}

// hostUnits: a macOS worker runs no command on the host itself, so it has
// no units (its unitExecutor answers errNoHostUnits): every command runs in
// a VM of machined's, through its guestExecutor.
func hostUnits() Units { return nil }

// hostSystem measures the Mac through sysctl(3).
func hostSystem(string) System { return darwinSystem{} }

// darwinSystem measures a Mac. CPU load comes from sysctl vm.loadavg divided
// by logical CPUs (clamped to [0, 1]), and memory pressure comes from macOS's
// kern.memorystatus_vm_pressure_level / kern.memorystatus_level sysctls, so
// placement and admission see host load and memory pressure without cgo.
// CPU PSI and OOM kill counts remain errors.ErrUnsupported.
type darwinSystem struct{}

func (darwinSystem) Resources() (*pb.Resources, error) {
	mem, err := darwinMemory()
	if err != nil {
		return nil, err
	}
	release, err := unix.Sysctl("kern.osrelease")
	if err != nil {
		return nil, fmt.Errorf("sysctl kern.osrelease: %w", err)
	}
	machine, err := unix.Sysctl("machdep.cpu.brand_string")
	if err != nil {
		return nil, fmt.Errorf("sysctl machdep.cpu.brand_string: %w", err)
	}
	return &pb.Resources{
		Os:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		Cpus:        int32(runtime.NumCPU()),
		MemoryBytes: darwinUsableMemory(mem.Total),
		SwapBytes:   mem.SwapTotal,
		Kernel:      "Darwin " + release,
		Machine:     strings.TrimPrefix(machine, "Apple "),
		CpuVendor:   "Apple",
	}, nil
}

func (darwinSystem) Meminfo() (sysinfo.Mem, error) { return darwinMemory() }
func (darwinSystem) Pressure(resource string) (float64, error) {
	if resource == "memory" {
		return darwinMemoryPressure()
	}
	return 0, errors.ErrUnsupported
}
func (darwinSystem) CPU() (sysinfo.CPUShare, error) { return darwinCPU() }
func (darwinSystem) OOMKills() (int64, error)       { return 0, errors.ErrUnsupported }

// darwinMemoryPressure reads macOS's kernel memory-pressure state via sysctl
// and maps it onto the 0..100 percentage scale used by worker admission
// (guestCacheReclaimPressure=5%, memPressureResumeAt=12%, admitPressure=22%).
func darwinMemoryPressure() (float64, error) {
	vmLevel, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return 0, fmt.Errorf("sysctl kern.memorystatus_vm_pressure_level: %w", err)
	}
	memLevel, memErr := unix.SysctlUint32("kern.memorystatus_level")
	return darwinMemoryPressurePercent(vmLevel, memLevel, memErr == nil), nil
}

// darwinMemoryPressurePercent maps macOS kern.memorystatus_vm_pressure_level
// (1=normal, 2=warn, 4=critical) and kern.memorystatus_level (0..100 free %)
// into the worker's memory-pressure percentage:
//   - CRITICAL (>=4): 80% (holds admission & triggers guest cache reclaim)
//   - WARN     (>=2): 30% (holds admission & triggers guest cache reclaim)
//   - NORMAL   (1):   0% while free level >= 35%; ramps 1..10% as free level
//     drops from 34%..25% so proactive guest page-cache reclaim (>=5%) fires
//     before macOS enters WARN, without holding admission (<12%).
func darwinMemoryPressurePercent(vmLevel, memLevel uint32, hasMemLevel bool) float64 {
	switch {
	case vmLevel >= 4:
		return 80
	case vmLevel >= 2:
		return 30
	case hasMemLevel && memLevel < 35:
		return min(10, float64(35-memLevel))
	default:
		return 0
	}
}

// darwinCPU estimates host CPU utilization from the 1-minute load average
// (sysctl vm.loadavg) divided by logical CPU count, clamped to [0, 1].
func darwinCPU() (sysinfo.CPUShare, error) {
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil {
		return sysinfo.CPUShare{}, fmt.Errorf("sysctl vm.loadavg: %w", err)
	}
	busy, err := parseDarwinLoadavg(raw, runtime.NumCPU())
	if err != nil {
		return sysinfo.CPUShare{}, err
	}
	return sysinfo.CPUShare{Busy: busy}, nil
}

// parseDarwinLoadavg parses macOS struct loadavg ({ uint32 ldavg[3]; uint32 pad;
// int64 fscale; } on 64-bit darwin) and returns ldavg[0] / fscale / cpus,
// clamped to [0, 1].
func parseDarwinLoadavg(raw []byte, cpus int) (float64, error) {
	if len(raw) < 24 {
		return 0, fmt.Errorf("sysctl vm.loadavg: short payload (%d bytes)", len(raw))
	}
	ld0 := binary.LittleEndian.Uint32(raw[0:4])
	fscale := int64(binary.LittleEndian.Uint64(raw[16:24]))
	if fscale <= 0 {
		return 0, fmt.Errorf("sysctl vm.loadavg: invalid fscale %d", fscale)
	}
	if cpus <= 0 {
		cpus = 1
	}
	busy := (float64(ld0) / float64(fscale)) / float64(cpus)
	if busy < 0 {
		busy = 0
	} else if busy > 1 {
		busy = 1
	}
	return busy, nil
}

// darwinMemory is the Mac's memory as Activity Monitor counts it: used is
// apps' memory (anonymous pages, less purgeable ones), wired memory, and
// what the compressor holds; the rest is available.
func darwinMemory() (sysinfo.Mem, error) {
	var m sysinfo.Mem
	read := func(name string) (uint64, error) {
		if v, err := unix.SysctlUint64(name); err == nil {
			return v, nil
		}
		v, err := unix.SysctlUint32(name)
		if err != nil {
			return 0, fmt.Errorf("sysctl %s: %w", name, err)
		}
		return uint64(v), nil
	}
	var total, page, internal, purgeable, wired, compressed uint64
	for _, f := range []struct {
		name string
		dst  *uint64
	}{
		{"hw.memsize", &total},
		{"vm.pagesize", &page},
		{"vm.page_pageable_internal_count", &internal},
		{"vm.page_purgeable_count", &purgeable},
		{"vm.page_wired_count", &wired},
		{"vm.compressor_bytes_used", &compressed},
	} {
		v, err := read(f.name)
		if err != nil {
			return m, err
		}
		*f.dst = v
	}
	used := (internal-min(purgeable, internal)+wired)*page + compressed
	m.Total = int64(total)
	m.Available = int64(total - min(used, total))
	// struct xsw_usage: total, avail, used (uint64s), page size, encrypted.
	// macOS grows swapfiles dynamically on demand (keeping xsu_avail small
	// relative to xsu_total even with abundant free disk), so SwapTotal is
	// not a fixed swap partition limit.
	if raw, err := unix.SysctlRaw("vm.swapusage"); err == nil && len(raw) >= 16 {
		m.SwapTotal = int64(binary.LittleEndian.Uint64(raw[0:8]))
		m.SwapFree = int64(binary.LittleEndian.Uint64(raw[8:16]))
		m.SwapDynamic = true
	} else if err != nil {
		return m, fmt.Errorf("sysctl vm.swapusage: %w", err)
	}
	return m, nil
}
