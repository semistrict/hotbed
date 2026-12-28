// Package vm manages one microVM per hotbed workspace through cladefs's
// machined daemon (Firecracker on Linux, libmachine/HVF on macOS), backed by
// cladefs cells and controlled over AF_VSOCK via hotbed-guestd.
package vm

import (
	"fmt"
	"runtime"
	"time"
)

const (
	DefaultFirecrackerBin          = "/usr/local/bin/firecracker"
	DefaultKernelPath              = "/var/lib/cladefs/vmlinux"
	DefaultGuestdBin               = "/usr/local/bin/hotbed-guestd"
	DefaultSlice                   = "hotbed.slice"
	DefaultVMUser                  = "cladefsd"
	DefaultLinuxMachinedSock       = "/run/machined/machined.sock"
	DefaultLinuxMachinedImages     = "/var/lib/machined/images"
	DefaultLinuxMachinedState      = "/run/machined/state"
	DefaultLinuxMachinedCgroupBase = "/sys/fs/cgroup/machined-vms"
	DefaultDiskBytes               = 32 << 30
	// DefaultMemMiB is the fallback guest RAM when neither the host's usable
	// memory nor an explicit per-node override was supplied.
	DefaultMemMiB              = 4096
	DefaultNofile              = 65536
	DefaultBootTimeout         = 30 * time.Second
	DefaultBootLimit           = 5 * time.Minute
	DefaultShutdownTimeout     = 5 * time.Second
	DefaultSyncShutdownTimeout = 3 * time.Minute

	// MaxFirecrackerVCPUs is the most vCPUs a Linux Firecracker VM takes
	// (MAX_SUPPORTED_KVM_VCPUS): one asking for more fails validation.
	MaxFirecrackerVCPUs = 64

	// MaxFirecrackerMemMiB keeps Linux Firecracker guest RAM below its 64-bit
	// MMIO window on amd64 (256 GiB minus the 1 GiB 32-bit MMIO hole and
	// device window headroom).
	MaxFirecrackerMemMiB = 252 * 1024

	// Firecracker exit codes defined by cladefs's Firecracker build.
	ExitCodeCladefsdLost = 158
	ExitCodeDAXFault     = 159
)

// Config configures the host VM manager.
type Config struct {
	KernelPath          string        // path to cladefs guest kernel
	GuestdBin           string        // path to static Linux hotbed-guestd binary (packed into initramfs)
	RunDir              string        // directory for per-VM state (meta.json, console.log)
	Slice               string        // systemd slice for work accounting (default hotbed.slice)
	BenchSlice          string        // systemd slice for measurements' VMs (LaunchSpec.BenchCPUs); "" takes none
	VMUser              string        // host user running machined/Firecracker (for vsock git-auth bridge socket perms)
	DefaultVCPUs        int           // vCPUs per workspace VM
	DefaultMemMiB       int           // guest RAM in MiB per workspace VM
	DefaultDiskBytes    uint64        // rootfs capacity in bytes
	NestedKVM           bool          // Linux amd64 only, after upgrading machined for bounded nesting
	DAXWindowBytes      uint64        // optional root DAX window override (0 = machined auto-sizes pmem to cell capacity)
	DisableDAX          bool          // disable guest DAX mount option (required on macOS until cladefs board 14210)
	DNSServers          []string      // nameservers written to guest /etc/resolv.conf
	Nofile              uint64        // RLIMIT_NOFILE soft/hard limit inside guest VMs (0 = guestd default 65536)
	GitAuthHostSock     string        // host path to hotbed gitAuthServer Unix socket (bridged via vsock port 5002)
	CFAuthHostSock      string        // host path to hotbed Cloudflare API proxy Unix socket (bridged via vsock port 5005)
	ProgressHostSock    string        // host path to hotbed command progress HTTP Unix socket (bridged via vsock port 5006)
	BootTimeout         time.Duration // max wait for hotbed-guestd Health RPC after VM launch while the guest's console is silent
	BootLimit           time.Duration // max wait for hotbed-guestd Health RPC after VM launch while the guest's console advances
	ShutdownTimeout     time.Duration // max wait for clean VM exit after Shutdown RPC
	SyncShutdownTimeout time.Duration // max wait for guestd Shutdown(SyncFs=true) flush before killing VM
	DisableNetwork      bool          // omit guest network device (for isolated tests)
	CPUTemplate         string        // portable machined Firecracker CPU template (e.g. "x86-64-v3", "armv8.0")
}

// DefaultPortableCPUTemplate returns machined's canonical portable Firecracker
// CPU template for a Linux architecture.
//
// Keep the native address width on amd64. An empty template no longer
// implies nested KVM. Machined masks VMX/SVM independently (#18721).
func DefaultPortableCPUTemplate(goarch string) string {
	switch goarch {
	case "arm64":
		return "armv8.0"
	default:
		return ""
	}
}

// Normalized returns a copy of c with defaults applied.
func (c Config) Normalized() Config {
	if c.KernelPath == "" {
		c.KernelPath = DefaultKernelPath
	}
	if c.GuestdBin == "" {
		c.GuestdBin = DefaultGuestdBin
	}
	if c.Slice == "" {
		c.Slice = DefaultSlice
	}
	if c.VMUser == "" {
		c.VMUser = DefaultVMUser
	}
	if c.DefaultVCPUs <= 0 {
		c.DefaultVCPUs = max(runtime.NumCPU(), 1)
	}
	if c.DefaultMemMiB <= 0 {
		c.DefaultMemMiB = DefaultMemMiB
	}
	if c.DefaultDiskBytes == 0 {
		c.DefaultDiskBytes = DefaultDiskBytes
	}
	if c.DisableDAX {
		c.DAXWindowBytes = 0
	}
	if len(c.DNSServers) == 0 {
		c.DNSServers = []string{MachinedGateway}
	}
	if c.BootTimeout <= 0 {
		c.BootTimeout = DefaultBootTimeout
	}
	if c.BootLimit <= 0 {
		c.BootLimit = DefaultBootLimit
	}
	c.BootLimit = max(c.BootLimit, c.BootTimeout)
	if c.ShutdownTimeout <= 0 {
		c.ShutdownTimeout = DefaultShutdownTimeout
	}
	if c.SyncShutdownTimeout <= 0 {
		c.SyncShutdownTimeout = DefaultSyncShutdownTimeout
	}
	return c
}

// LaunchSpec describes one microVM to boot for a workspace or base build.
type LaunchSpec struct {
	ID            string // workspace or build ID (e.g. ws-3f2a01)
	CellHostPath  string // canonical TENANT/CELL identifier of the root cell
	CladefsVMSock string // optional cladefsd/machined socket (used by tests)
	VCPUs         int    // 0 -> Config.DefaultVCPUs
	MemMiB        int    // 0 -> Config.DefaultMemMiB
	DiskBytes     uint64 // 0 -> Config.DefaultDiskBytes
	ExtraBootArgs string // optional extra kernel cmdline tokens
	DisableNet    bool   // omit guest network device for this VM
	// Disks are attached beside the root cell, for the guest to mount.
	Disks []Disk
	// BenchCPUs, a cpulist, boots a measurement's VM (unit.VMBoot): moved into
	// Config.BenchSlice with MemorySwapMax=0, its vCPU i pinned to the i-th CPU.
	BenchCPUs string
	// DisablePauseExits stops the host's KVM from exiting at the VM's PAUSEs
	// (Linux amd64). On AMD, KVM before Linux 7.1 otherwise lifts some of the
	// exits a VM inside this one asked for at its own PAUSEs, which a
	// deterministic simulator counts as steps. It is not every VM's: on a busy
	// host those exits let another vCPU run where one spins on a lock whose
	// holder is not running.
	DisablePauseExits bool
	// DisableNestedKVM boots this VM without nested virtualization even on
	// hosts where Config.NestedKVM is enabled. Used for internal helper VMs
	// (such as copyInVM, which attaches three cladefs disks whose combined DAX
	// windows exceed Linux machined's 512 GiB nested-virtualization cap) and
	// does not suppress Manager.GuestKVM advertising for workspace VMs (#20683).
	DisableNestedKVM bool
}

// Disk is a cell attached to a VM beside its root.
type Disk struct {
	Tag          string `json:"tag"`  // the guest's name for it, in /sys/block/vextN/tag
	CellHostPath string `json:"cell"` // TENANT/CELL, of the root cell's tenant
	ReadOnly     bool   `json:"readOnly,omitempty"`
}

// size is the vCPUs and memory (MiB) a VM for spec boots with: what spec
// asks, else the defaults.
func (c Config) size(spec LaunchSpec) (vcpus, memMiB int) {
	vcpus, memMiB = spec.VCPUs, spec.MemMiB
	if vcpus <= 0 {
		vcpus = c.DefaultVCPUs
	}
	if memMiB <= 0 {
		memMiB = c.DefaultMemMiB
	}
	return vcpus, memMiB
}

// guestdBootParams is what hotbed-guestd's PID 1 takes from the kernel
// command line of a VM of vcpus vCPUs under cfg, whichever VMM boots it: the
// vCPUs it must find online (HOTBED_VCPUS, which it stops the VM without:
// issue 38's VMM brought up only one), whether the VM is for a measurement,
// which guestd then keeps its waits' sampling out of (HOTBED_MEASURED), its
// RLIMIT_NOFILE, the host's clock.
func guestdBootParams(cfg Config, spec LaunchSpec, vcpus int) []string {
	params := []string{fmt.Sprintf("HOTBED_VCPUS=%d", vcpus)}
	if spec.BenchCPUs != "" {
		params = append(params, "HOTBED_MEASURED=1")
	}
	if cfg.Nofile > 0 {
		params = append(params, fmt.Sprintf("HOTBED_NOFILE=%d", cfg.Nofile))
	}
	return append(params, fmt.Sprintf("HOTBED_NOW=%d", time.Now().Unix()))
}

// ExitReason returns a human-readable explanation for a Firecracker exit code.
func ExitReason(code int) string {
	switch code {
	case 0:
		return "clean shutdown"
	case ExitCodeCladefsdLost:
		return fmt.Sprintf("firecracker exited %d: lost connection to cladefsd (or VM process was frozen past quarantine deadline)", code)
	case ExitCodeDAXFault:
		return fmt.Sprintf("firecracker exited %d: cladefs DAX fault", code)
	default:
		return fmt.Sprintf("firecracker exited with code %d", code)
	}
}
