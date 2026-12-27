package worker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	machinedv1 "github.com/semistrict/cladefs/go/machined/v1"
	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitauth"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
	"google.golang.org/grpc"
)

// VMBackend is the cladefs backend whose workspaces each run in a microVM on
// their cell through machined (whose embedded cladefs daemon holds the cells),
// on both Linux (Firecracker) and macOS (libmachine/HVF). It builds project
// bases in VMs too, and is the runtime.GuestResolver its GuestRuntime reaches
// each VM's hotbed-guestd by.
type VMBackend struct {
	cladefsCore
	mgr *vm.Manager
	// machined is the gRPC connection to machined (serving both Machined and
	// Cladefsd on the same Unix socket).
	machined *grpc.ClientConn
	rt       *runtime.GuestRuntime

	mu           sync.Mutex
	cfg          statedir.VMConfig
	hostVCPUs    int                        // host-derived default vCPUs when cfg.VCPUs == 0
	hostMemMiB   int                        // host-derived default guest RAM (MiB) when cfg.MemMiB == 0
	wsCells      map[string]cladefs.CellRef // wsID -> forked cell ref
	wsCapture    map[string]bool            // wsID -> true while cell is a bucket-backed uncaptured cell on cladefsd
	wsPreserve         map[string]bool                 // wsID -> true when an uncaptured bucket cell must be dropped locally (never deleted from R2) on release
	wsNormalized       map[string]uint64               // wsID -> cell ID whose /work ownership was normalized on clean StopVMForCapture (cleared on boot/normal stop/cell change)
	wsCaptureRepoHeads map[string][]*guestdv1.RepoHead // wsID -> repo HEADs probed by guestd on clean StopVMForCapture (cleared alongside wsNormalized)
	activeBuilds       map[string]struct{}             // in-flight base-* / prov-* VM IDs owned by this worker
	// noKeep is the VMs that could not be given hotbed-keep (giveKeep), and
	// when each booted.
	noKeep map[string]time.Time
	// writes is what the VMs wrote, for VolumeWrites.
	writes vmWrites
	// boots serializes EnsureVM per VM (ID -> *sync.Mutex): a VM is down
	// between commands, and callers that find it so at once wait for one
	// boot rather than race it.
	boots sync.Map
	// rawImportMu serializes controller-requested ImportOSBaseImage runs so
	// concurrent macOS requests don't fight over temp files or duplicate work.
	rawImportMu sync.Mutex
	// ensureOSBaseImage asks the controller for a bucket-synced unprovisioned
	// XFS OS base cell (built on a Linux worker) when this host cannot format
	// XFS images locally (macOS).
	ensureOSBaseImage func(ctx context.Context, req *pb.EnsureOSBaseImageRequest) (*pb.CladefsCell, error)
}

// SetOSBaseImageFetcher wires the controller RPC used on non-Linux hosts
// (macOS) to fetch or trigger Linux formatting of a raw XFS OS base image cell
// in the shared cladefs bucket.
func (b *VMBackend) SetOSBaseImageFetcher(fn func(ctx context.Context, req *pb.EnsureOSBaseImageRequest) (*pb.CladefsCell, error)) {
	b.mu.Lock()
	b.ensureOSBaseImage = fn
	b.mu.Unlock()
}

// newVMBackend is a VMBackend for cfg keeping its state in workerDir, with
// no store or VM manager yet.
func newVMBackend(workerDir string, cfg statedir.VMConfig) *VMBackend {
	b := &VMBackend{
		cfg:          cfg,
		wsCells:      map[string]cladefs.CellRef{},
		wsCapture:    map[string]bool{},
		wsPreserve:         map[string]bool{},
		wsNormalized:       map[string]uint64{},
		wsCaptureRepoHeads: map[string][]*guestdv1.RepoHead{},
		activeBuilds:       map[string]struct{}{},
		noKeep:             map[string]time.Time{},
	}
	b.cladefsCore = newCladefsCore(vmFlavor, b, workerDir)
	b.rt = runtime.NewGuestRuntime(b)
	return b
}

// machinedStoreConfig is how a worker reaches the cladefs daemon holding its
// VMs' cells: on macOS, CladefsControlSock when set (sharing CladeFS.app's
// ~/.cladefs/cladefsd.sock), else machined's own socket. On Linux, machined
// always embeds cladefsd and serves Cladefsd on MachinedSock (never
// CladefsControlSock, which could hold a stale /run/cladefsd/control.sock from
// a pre-machined controller config). On macOS, image tars for ImportImage are
// staged inside workerDir (machined and CladeFS.app run as the worker's user).
// On Linux, machined.service runs as User=cladefsd with ProtectSystem=strict,
// so image tars are staged under cfg.CellRoot or <machinedImages>/hotbed.
func machinedStoreConfig(workerDir string, cfg statedir.VMConfig, goos string) cladefs.Config {
	cfg = machinedVMConfig(cfg, goos)
	cellRoot := filepath.Join(workerDir, "cells")
	controlSock := cfg.MachinedSock
	if goos == "linux" {
		cellRoot = cmp.Or(cfg.CellRoot, filepath.Join(cfg.MachinedImages, "hotbed"))
	} else if goos == "darwin" && cfg.CladefsControlSock != "" {
		controlSock = cfg.CladefsControlSock
	}
	return cladefs.Config{
		ControlSock: controlSock,
		VMSock:      cfg.MachinedSock,
		CellRoot:    cellRoot,
		TenantID:    cfg.TenantID,
		DefaultCap:  cfg.DiskBytes,
	}
}

// OpenVMBackend connects to machined (and the cladefs daemon it embeds),
// initializes the VM manager, and reconnects to any VMs that survived a prior
// worker process, on both Linux (Firecracker) and macOS (libmachine/HVF).
func OpenVMBackend(ctx context.Context, workerDir string, cfg statedir.VMConfig, slice, gitAuthHostSock string) (*VMBackend, error) {
	return openVMBackendForOS(ctx, workerDir, cfg, slice, gitAuthHostSock, goruntime.GOOS)
}

func openVMBackendForOS(ctx context.Context, workerDir string, cfg statedir.VMConfig, slice, gitAuthHostSock, goos string) (*VMBackend, error) {
	var metricsURL string
	switch goos {
	case "darwin":
		if cfg.MachinedSock == "" {
			return nil, api.Errorf(api.CodePlatformNotSupported, "macOS VMs require vm.machinedSock to run on machined")
		}
		if cfg.MachinedImages == "" {
			return nil, api.Errorf(api.CodeInvalidArgs, "vm.machinedSock is set without vm.machinedImages, machined's --images")
		}
		if cfg.MachinedBucket == "" {
			return nil, api.Errorf(api.CodeNotInitialized, "machined runs without the bucket every node keeps its cells in (vm.machinedBucket): its cells would be in a bucket of its own, which no other node reads and no collector sweeps").
				WithSuggestion("hotbed's daemon starts machined on the cluster's bucket, and the worker beside it: upgrade hotbed (hotbed upgrade), or restart the daemon")
		}
	case "linux":
		cfg.MachinedSock = cmp.Or(cfg.MachinedSock, vm.DefaultLinuxMachinedSock)
		cfg.MachinedImages = cmp.Or(cfg.MachinedImages, vm.DefaultLinuxMachinedImages)
		metricsURL = hostCladefsdMetricsURL
	default:
		return nil, api.Errorf(api.CodePlatformNotSupported, "VMs require Linux or macOS; this is %s", goos)
	}
	cfg = machinedVMConfig(cfg, goos)
	conn, err := vm.DialMachined(cfg.MachinedSock)
	if err != nil {
		return nil, err
	}
	cladefsCfg := machinedStoreConfig(workerDir, cfg, goos)
	cstore, err := cladefs.Open(ctx, cladefsCfg)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("open cladefs store: %w", err)
	}
	inc, err := cstore.Incarnation(ctx)
	if err != nil {
		slog.Warn("read cladefsd incarnation failed; continuing without ephemeral incarnation", "err", err)
	}
	_ = ensureDirTraversable(workerDir)
	b := newVMBackend(workerDir, cfg)
	b.machined = conn
	b.link = cladefsdLink{incarnation: inc}
	b.metricsURL = metricsURL
	b.store.Store(cstore)
	var machinedOpts []vm.MachinedOption
	var cpuTemplate string
	if goos == "linux" {
		machinedOpts = append(machinedOpts, vm.WithMachinedMemoryCells(vmMemoryCellStore{b: b}, filepath.Dir(cfg.MachinedSock)))
		cpuTemplate = vm.DefaultPortableCPUTemplate(goruntime.GOARCH)
	}
	vmm := vm.NewMachined(machinedv1.NewMachinedClient(conn), cfg.MachinedImages, machinedOpts...)
	mgr, err := vm.NewManager(vm.Config{
		KernelPath:       cfg.KernelPath,
		GuestdBin:        cfg.GuestdBin,
		RunDir:           filepath.Join(workerDir, "vms"),
		Slice:            slice,
		BenchSlice:       BenchSlice(slice),
		VMUser:           cfg.VMUser,
		DefaultVCPUs:     cfg.VCPUs,
		DefaultMemMiB:    cfg.MemMiB,
		DefaultDiskBytes: cfg.DiskBytes,
		NestedKVM:        cfg.NestedKVM,
		DAXWindowBytes:   cfg.DAXWindowBytes,
		DisableDAX:       cfg.DisableDAX,
		DNSServers:       cfg.DNSServers,
		Nofile:           cfg.Nofile,
		GitAuthHostSock:  gitAuthHostSock,
		CPUTemplate:      cpuTemplate,
	}, vm.WithVMM(vmm))
	if err != nil {
		_ = cstore.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("create VM manager: %w", err)
	}
	b.mgr = mgr
	n, err := mgr.Reconnect(ctx)
	if err != nil {
		slog.Warn("vm reconnect failed", "err", err)
	} else if n > 0 {
		slog.Info("reconnected surviving VMs", "count", n)
	}

	b.loadCachedBases()
	return b, nil
}

// vmMemoryCellStore backs Firecracker's per-boot ephemeral memory cells via
// VMBackend's live cladefs Store (following ReconnectCladefs across upgrades).
type vmMemoryCellStore struct {
	b *VMBackend
}

// Only a refusal here proves that the guest never started. A later RPC
// can also report ResourceExhausted after guest work has begun (#13382).
var errBootMemoryFull = errors.New("VM memory allocation refused")

func (s vmMemoryCellStore) CreateMemoryCell(ctx context.Context, memBytes uint64) (string, error) {
	st := s.b.currentStore()
	if st == nil {
		return "", errors.New("cladefs store unavailable")
	}
	ref, err := st.CreateEphemeralMemoryCell(ctx, memBytes)
	if cladefs.IsResourceExhausted(err) {
		return "", fmt.Errorf("%w: %w", errBootMemoryFull, err)
	}
	if err != nil {
		return "", err
	}
	return ref.CellID(), nil
}

func (s vmMemoryCellStore) ServeMemoryCell(ctx context.Context, cellID, socketPath string, connectDeadline time.Duration) error {
	st := s.b.currentStore()
	if st == nil {
		return errors.New("cladefs store unavailable")
	}
	tenant, cell, ok := cladefs.ParseCellID(cellID)
	if !ok || cell == 0 {
		return fmt.Errorf("invalid memory cell ID %q", cellID)
	}
	return st.ServeMemory(ctx, tenant, cell, socketPath, connectDeadline)
}

func (s vmMemoryCellStore) DeleteMemoryCell(ctx context.Context, cellID string) error {
	st := s.b.currentStore()
	if st == nil {
		return errors.New("cladefs store unavailable")
	}
	tenant, cell, ok := cladefs.ParseCellID(cellID)
	if !ok || cell == 0 {
		return nil
	}
	return st.DeleteCell(ctx, tenant, cell)
}

func (s vmMemoryCellStore) PromoteMemoryCell(ctx context.Context, cellID string, token uint64) error {
	st := s.b.currentStore()
	if st == nil {
		return errors.New("cladefs store unavailable")
	}
	tenant, cell, ok := cladefs.ParseCellID(cellID)
	if !ok || cell == 0 {
		return fmt.Errorf("invalid memory cell ID %q", cellID)
	}
	_, err := st.PromoteEphemeralCell(ctx, tenant, cell, token)
	return err
}

func (s vmMemoryCellStore) SyncMemoryCell(ctx context.Context, cellID string) error {
	st := s.b.currentStore()
	if st == nil {
		return errors.New("cladefs store unavailable")
	}
	tenant, cell, ok := cladefs.ParseCellID(cellID)
	if !ok || cell == 0 {
		return fmt.Errorf("invalid memory cell ID %q", cellID)
	}
	return st.SyncCell(ctx, tenant, cell)
}

func (s vmMemoryCellStore) ForkMemoryVersion(ctx context.Context, tenant, cell, version uint64) (string, error) {
	st := s.b.currentStore()
	if st == nil {
		return "", errors.New("cladefs store unavailable")
	}
	ref, err := st.ForkVersion(ctx, cladefs.CellRef{Tenant: tenant, Cell: cell, Version: version}, true)
	if err != nil {
		return "", err
	}
	return ref.CellID(), nil
}

// machinedVMConfig normalizes cfg for machined: machined answers its guests'
// DNS on their gateway (10.0.2.1), Linux defaults its socket and images paths
// to machined.service's standard locations (so controller config hot-reloads
// without local machined fields never fall back to /run/cladefsd/control.sock),
// and on macOS its Hypervisor.framework VMs keep DAX disabled until a fault in
// one stops hanging the guest (cladefs board 14210). On Linux, DAX remains
// enabled.
func machinedVMConfig(cfg statedir.VMConfig, goos string) statedir.VMConfig {
	cfg.DNSServers = []string{vm.MachinedGateway}
	if maxDisk := vm.MaxMachinedDiskBytesForOS(goos); cfg.DiskBytes > maxDisk {
		cfg.DiskBytes = maxDisk
	}
	switch goos {
	case "darwin":
		cfg.DisableDAX = true
	case "linux":
		cfg.MachinedSock = cmp.Or(cfg.MachinedSock, vm.DefaultLinuxMachinedSock)
		cfg.MachinedImages = cmp.Or(cfg.MachinedImages, vm.DefaultLinuxMachinedImages)
	}
	return cfg
}

func (b *VMBackend) configSnapshot() statedir.VMConfig {
	b.mu.Lock()
	defer b.mu.Unlock()
	cfg := b.cfg
	if cfg.DNSServers != nil {
		cfg.DNSServers = slices.Clone(cfg.DNSServers)
	}
	return cfg
}

func (b *VMBackend) settings() cladefsSettings {
	cfg := b.configSnapshot()
	return cladefsSettings{tenant: cfg.TenantID, peerAddr: cfg.CladefsPeerAddr, peerSite: cfg.CladefsPeerSite}
}

// SetHostDefaults records the host's default vCPU count and guest RAM (MiB)
// for newly booted VMs whenever no explicit per-node override (vm.vcpus /
// vm.mem_mib) is configured.
func (b *VMBackend) SetHostDefaults(vcpus, memMiB int) {
	b.mu.Lock()
	b.hostVCPUs = vcpus
	b.hostMemMiB = memMiB
	cfg := b.cfg
	if cfg.DNSServers != nil {
		cfg.DNSServers = slices.Clone(cfg.DNSServers)
	}
	effVCPUs := cmp.Or(cfg.VCPUs, b.hostVCPUs)
	effMemMiB := cmp.Or(cfg.MemMiB, b.hostMemMiB)
	b.mu.Unlock()
	if goruntime.GOOS == "darwin" && b.mgr != nil {
		b.mgr.SetMemoryBudget(memMiB)
	}
	b.pushManagerConfig(cfg, effVCPUs, effMemMiB)
}

// SetMemoryBudget updates the total concurrent guest RAM budget (MiB) enforced
// by the VM manager across all booted VMs (used on macOS HVF so the host's
// full usable RAM budget remains available for scaled-up or --vm-mem guests
// even when defaultVMSize caps single-VM defaults at 32 GiB).
func (b *VMBackend) SetMemoryBudget(budgetMiB int) {
	if b.mgr != nil && budgetMiB > 0 {
		b.mgr.SetMemoryBudget(budgetMiB)
	}
}

// EffectiveMemMiB returns the default guest RAM (MiB) for new VMs: an explicit
// per-node vm.mem_mib override if set, else the host's default VM memory (up
// to defaultVMMaxMemMiB).
func (b *VMBackend) EffectiveMemMiB() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return cmp.Or(b.cfg.MemMiB, b.hostMemMiB)
}

// EffectiveVCPUs returns the default vCPU count for new VMs: an explicit
// per-node vm.vcpus override if set, else the host's usable CPUs.
func (b *VMBackend) EffectiveVCPUs() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return cmp.Or(b.cfg.VCPUs, b.hostVCPUs)
}

// buildVMSize returns the vCPU count and guest RAM (MiB) for temporary base
// build VMs, bounded by defaultFreshenMaxVCPUs and defaultFreshenMaxMemoryBytes
// so large hosts do not hand the whole node to a single background freshen.
func (b *VMBackend) buildVMSize() (vcpus, memMiB int) {
	vcpus = b.EffectiveVCPUs()
	memMiB = b.EffectiveMemMiB()
	if b.mgr != nil {
		mc := b.mgr.Config()
		if vcpus <= 0 {
			vcpus = mc.DefaultVCPUs
		}
		if memMiB <= 0 {
			memMiB = mc.DefaultMemMiB
		}
	}
	if vcpus > defaultFreshenMaxVCPUs {
		vcpus = defaultFreshenMaxVCPUs
	}
	maxMiB := int(defaultFreshenMaxMemoryBytes >> 20)
	if memMiB > maxMiB {
		memMiB = maxMiB
	}
	return vcpus, memMiB
}

func (b *VMBackend) pushManagerConfig(cfg statedir.VMConfig, vcpus, memMiB int) {
	if b.mgr == nil {
		return
	}
	b.mgr.UpdateConfig(vm.Config{
		KernelPath:       cfg.KernelPath,
		GuestdBin:        cfg.GuestdBin,
		VMUser:           cfg.VMUser,
		DefaultVCPUs:     vcpus,
		DefaultMemMiB:    memMiB,
		DefaultDiskBytes: cfg.DiskBytes,
		NestedKVM:        cfg.NestedKVM,
		DAXWindowBytes:   cfg.DAXWindowBytes,
		DisableDAX:       cfg.DisableDAX,
		DNSServers:       cfg.DNSServers,
		Nofile:           cfg.Nofile,
	})
}

// UpdateConfig hot-reloads VM tuning, kernel path, guestd binary path, DNS,
// peer address, and default-runtime flag for all subsequent VM boots and base
// builds without disrupting running VMs. Node-local machined paths and bucket
// are preserved when omitted from remote controller config updates.
func (b *VMBackend) UpdateConfig(cfg statedir.VMConfig) {
	b.mu.Lock()
	cfg.CladefsControlSock = cmp.Or(cfg.CladefsControlSock, b.cfg.CladefsControlSock)
	cfg.MachinedSock = cmp.Or(cfg.MachinedSock, b.cfg.MachinedSock)
	cfg.MachinedImages = cmp.Or(cfg.MachinedImages, b.cfg.MachinedImages)
	cfg.MachinedBucket = cmp.Or(cfg.MachinedBucket, b.cfg.MachinedBucket)
	if cfg.MachinedSecrets == nil {
		cfg.MachinedSecrets = b.cfg.MachinedSecrets
	}
	if b.machined != nil {
		cfg = machinedVMConfig(cfg, goruntime.GOOS)
	} else if maxDisk := vm.MaxMachinedDiskBytesForOS(goruntime.GOOS); cfg.DiskBytes > maxDisk {
		cfg.DiskBytes = maxDisk
	}
	if cfg.DNSServers != nil {
		cfg.DNSServers = slices.Clone(cfg.DNSServers)
	}
	b.cfg = cfg
	effVCPUs := cmp.Or(cfg.VCPUs, b.hostVCPUs)
	effMemMiB := cmp.Or(cfg.MemMiB, b.hostMemMiB)
	b.mu.Unlock()
	b.pushManagerConfig(cfg, effVCPUs, effMemMiB)
}

// darwinUsableMemory deducts macOS OS, WindowServer, cladefsd, and machined
// headroom (max(total/4, 4 GiB), capped at total/2) from physical RAM so
// admission (admitLimit) and default VM sizing do not overcommit Macs (e.g.
// leaving 4.5 GiB for the host on an 18 GiB MacBook -> 13.5 GiB usable).
func darwinUsableMemory(total int64) int64 {
	if total <= 0 {
		return 0
	}
	room := min(max(total/4, 4<<30), total/2)
	return max(total-room, minVMMemory)
}

const (
	// defaultVMMaxMemMiB caps default guest RAM for workspace VMs on large
	// hosts at 32 GiB so idle/typical VMs do not each reserve ~3 GiB of guest
	// kernel struct page + dentry/inode hash tables or add ~2-3s of boot
	// latency for 168+ GiB of guest RAM they never use. Commands with larger
	// --mem / historical estimates automatically scale their VM above this
	// default up to usable host RAM.
	defaultVMMaxMemMiB = 32 * 1024

	// scaledVMMemStepMiB quantizes automatically scaled-up guest RAM sizes to
	// 8 GiB buckets so consecutive large commands with slightly different
	// historical estimates reuse the same warm VM instead of rebooting.
	scaledVMMemStepMiB = 8 * 1024

	// scaledVMMinHeadroomBytes leaves room inside a scaled-up guest for the
	// guest kernel, DAX struct page array (~4 GiB for a 256 GiB cell), and
	// modest estimate overshoot.
	scaledVMMinHeadroomBytes int64 = 8 << 30
)

// hostVMMemoryBudgetMiB returns the maximum usable guest RAM (MiB) supported on
// a host: all usable host memory (clamped to Firecracker's 64-bit MMIO limit on
// Linux).
func hostVMMemoryBudgetMiB(res *pb.Resources, isDarwin bool) int {
	if res == nil {
		return 0
	}
	memBytes := res.GetMemoryBytes()
	if memBytes <= 0 {
		return 0
	}
	memMiB := max(int(memBytes>>20), int(minVMMemory>>20))
	if !isDarwin {
		memMiB = min(memMiB, vm.MaxFirecrackerMemMiB)
	}
	return memMiB
}

// defaultVMSize computes the default VM size from the host's reported
// resources: all usable CPUs (capped at Firecracker's 64-vCPU KVM limit on
// Linux) and usable host memory capped at defaultVMMaxMemMiB (32 GiB). On
// Linux, res.MemoryBytes is already backstop.High after deducting OS headroom,
// cladefsd reserve, and zram footprint; on macOS, darwinSystem.Resources
// already deducts OS/daemon headroom via darwinUsableMemory. Commands with
// larger --mem / historical estimates scale up dynamically in vmBoot up to
// hostVMMemoryBudgetMiB.
func defaultVMSize(res *pb.Resources, isDarwin bool) (vcpus, memMiB int) {
	if res == nil {
		return 0, 0
	}
	if cpus := int(res.GetCpus()); cpus > 0 {
		vcpus = cpus
		if !isDarwin {
			vcpus = min(vcpus, vm.MaxFirecrackerVCPUs)
		}
	}
	if budgetMiB := hostVMMemoryBudgetMiB(res, isDarwin); budgetMiB > 0 {
		memMiB = min(budgetMiB, defaultVMMaxMemMiB)
	}
	return vcpus, memMiB
}

func (b *VMBackend) applyConfig(cfg statedir.WorkerConfig) {
	if cfg.VM != nil {
		b.UpdateConfig(*cfg.VM)
	}
}

// Close closes the cladefsd gRPC connection. Surviving Firecracker VMs remain
// running in systemd units so worker upgrades/restarts do not disrupt them.
// The store pointer stays non-nil (closed) so any racing goroutine receives a
// clean gRPC error rather than panicking on a nil pointer.
func (b *VMBackend) Close() error {
	var err error
	if b.mgr != nil {
		err = errors.Join(err, b.mgr.Close())
	}
	if st := b.currentStore(); st != nil {
		err = errors.Join(err, st.Close())
	}
	if b.machined != nil {
		err = errors.Join(err, b.machined.Close())
	}
	return err
}

// OnMachined reports whether machined runs the VMs, and the cladefs daemon
// it embeds holds their cells.
func (b *VMBackend) OnMachined() bool { return b != nil && b.machined != nil }

// DaemonManagedMachined reports whether hotbed's own macOS daemon (macworker)
// owns machined's lifecycle, secrets, and upgrades (indicated by
// vm.machinedBucket), rather than a Linux host's systemd-managed
// machined.service.
func (b *VMBackend) DaemonManagedMachined() bool {
	return b != nil && b.machined != nil && b.configSnapshot().MachinedBucket != ""
}

// SupportsLiveMigration reports whether this VMBackend's VMM supports live
// cross-node VM migration (Firecracker Mappings backend on Linux).
func (b *VMBackend) SupportsLiveMigration() bool {
	return b != nil && b.mgr != nil && b.mgr.SupportsLiveMigration()
}

// CPUTemplate returns the static Firecracker CPU template configured for new VMs.
func (b *VMBackend) CPUTemplate() string {
	if b == nil || b.mgr == nil {
		return ""
	}
	return b.mgr.CPUTemplate()
}

// Manager returns the underlying VM manager.
func (b *VMBackend) Manager() *vm.Manager { return b.mgr }

// WorkspaceCell returns the recorded cladefs disk cell for wsID and whether it
// is already bucket-backed (true) vs host-local ephemeral (false).
func (b *VMBackend) WorkspaceCell(wsID string) (ref cladefs.CellRef, isBucket, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ref, ok = b.wsCells[wsID]
	isBucket = b.wsCapture[wsID]
	return ref, isBucket, ok
}

// DiskCapacityBytes returns the configured default Fxfs disk cell capacity.
func (b *VMBackend) DiskCapacityBytes() uint64 {
	if capBytes := b.configSnapshot().DiskBytes; capBytes > 0 {
		return capBytes
	}
	return cladefs.DefaultCapacityBytes
}

// PromoteWorkspaceDiskCell promotes wsID's ephemeral disk cell to bucket-backed
// (no-op if already bucket-backed) and syncs all commits to the shared bucket.
func (b *VMBackend) PromoteWorkspaceDiskCell(ctx context.Context, wsID string, token uint64) (cladefs.CellRef, error) {
	ref, isBucket, ok := b.WorkspaceCell(wsID)
	if !ok || ref.Cell == 0 {
		return cladefs.CellRef{}, fmt.Errorf("workspace %s: no cladefs cell recorded", wsID)
	}
	if !isBucket {
		if _, err := b.promoteAfterStop(ctx, ref.Tenant, ref.Cell, token); err != nil {
			return cladefs.CellRef{}, fmt.Errorf("promote ephemeral disk cell %d/%d: %w", ref.Tenant, ref.Cell, err)
		}
		b.mu.Lock()
		if b.wsCapture == nil {
			b.wsCapture = map[string]bool{}
		}
		b.wsCapture[wsID] = true
		b.mu.Unlock()
	}
	if err := b.currentStore().SyncCell(ctx, ref.Tenant, ref.Cell); err != nil {
		return cladefs.CellRef{}, fmt.Errorf("sync disk cell %d/%d: %w", ref.Tenant, ref.Cell, err)
	}
	return ref, nil
}

// AbortWorkspaceDiskPromotion cancels an in-progress PrepareEphemeralPromotion
// on wsID's disk cell if it is still ephemeral, and optionally re-fences a
// bucket-backed disk cell with token before reopening it on the source VM.
func (b *VMBackend) AbortWorkspaceDiskPromotion(ctx context.Context, wsID string, reFenceToken uint64) error {
	ref, isBucket, ok := b.WorkspaceCell(wsID)
	if !ok || ref.Cell == 0 {
		return nil
	}
	if isBucket {
		if reFenceToken > 0 {
			return b.currentStore().PlaceCell(ctx, ref.Tenant, ref.Cell, reFenceToken)
		}
		return nil
	}
	if b.takePreparedPromotion(ref.Tenant, ref.Cell) {
		if err := b.currentStore().AbortEphemeralPromotion(ctx, ref.Tenant, ref.Cell); err != nil && !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, storage.ErrExists) {
			return err
		}
	}
	return nil
}

// DropWorkspaceCell drops only this host's local copy of wsID's bucket-backed
// disk cell after a target node has taken ownership of it.
func (b *VMBackend) DropWorkspaceCell(ctx context.Context, wsID string) error {
	b.mu.Lock()
	ref, ok := b.wsCells[wsID]
	delete(b.wsCells, wsID)
	delete(b.wsCapture, wsID)
	b.mu.Unlock()
	if !ok || ref.Cell == 0 {
		return nil
	}
	return b.currentStore().DropCell(ctx, ref.Tenant, ref.Cell)
}

// ImportWorkspaceCell takes an existing bucket-backed disk cell on this target
// host and fences it at token so the source host cannot write to it again.
func (b *VMBackend) ImportWorkspaceCell(ctx context.Context, wsID string, tenant, cell, capBytes, token uint64) (cladefs.CellRef, error) {
	if cell == 0 {
		return cladefs.CellRef{}, fmt.Errorf("import workspace %s: disk cell ID is required", wsID)
	}
	st := b.currentStore()
	if st == nil {
		return cladefs.CellRef{}, errors.New("cladefs store unavailable")
	}
	var tokPtr *uint64
	if token > 0 {
		t := token
		tokPtr = &t
	}
	ref, err := st.TakeCell(ctx, tenant, cell, capBytes, tokPtr, 0)
	if err != nil {
		return cladefs.CellRef{}, fmt.Errorf("take disk cell %d/%d: %w", tenant, cell, err)
	}
	if token > 0 {
		if err := st.PlaceCell(ctx, ref.Tenant, ref.Cell, token); err != nil {
			_ = st.DropCell(context.WithoutCancel(ctx), ref.Tenant, ref.Cell)
			return cladefs.CellRef{}, fmt.Errorf("place disk cell %d/%d at token %d: %w", ref.Tenant, ref.Cell, token, err)
		}
	}
	b.mu.Lock()
	if b.wsCells == nil {
		b.wsCells = map[string]cladefs.CellRef{}
	}
	if b.wsCapture == nil {
		b.wsCapture = map[string]bool{}
	}
	b.wsCells[wsID] = ref
	b.wsCapture[wsID] = true
	b.mu.Unlock()
	return ref, nil
}

// StoreBucket is the bucket machined's daemon keeps the cells in, as hotbed's
// macOS daemon configured it; "" on Linux where machined.service's bucket is
// read from /etc/cladefs/cladefsd.env.
func (b *VMBackend) StoreBucket() string {
	return b.configSnapshot().MachinedBucket
}

// secretsFiles are the files machined's cladefs daemon's secrets are kept
// in: MachinedSecrets when hotbed's macOS daemon wrote them, or the host's
// /etc/cladefs/{cladefsd.env,master-key} on Linux systemd-managed machined.
func (b *VMBackend) secretsFiles() (cladefsconf.Files, bool) {
	if f := b.configSnapshot().MachinedSecrets; f != nil {
		return *f, true
	}
	if !b.DaemonManagedMachined() {
		return b.cladefsCore.secretsFiles()
	}
	return cladefsconf.Files{}, false
}

// Runtime returns the GuestRuntime implementing runtime.WorkspaceRuntime.
func (b *VMBackend) Runtime() runtime.WorkspaceRuntime { return b.rt }

// runGuestCommand runs a command inside a booted VM, streams its output, and
// returns its combined output and error if exit code != 0.
func (b *VMBackend) runGuestCommand(ctx context.Context, vmID, cmdID, dir string, argv, env []string, uid, gid int) (string, error) {
	if err := b.rt.StartCommand(ctx, vmID, runtime.CommandSpec{
		ID:   cmdID,
		Argv: argv,
		Dir:  dir,
		Env:  env,
		UID:  uid,
		GID:  gid,
	}); err != nil {
		return "", err
	}
	var out bytes.Buffer
	if _, err := b.rt.StreamLogs(ctx, vmID, cmdID, 0, true, &out); err != nil {
		return out.String(), err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		stMap, err := b.rt.StatusMany(ctx, vmID, []string{cmdID})
		if err != nil {
			return out.String(), err
		}
		if st, ok := stMap[cmdID]; ok && st.Exited {
			if st.VMExit != nil {
				return out.String(), fmt.Errorf("guest command %s: %s", cmdID, vmExitReason(*st.VMExit))
			}
			if st.ExitCode != 0 {
				tail := out.String()
				if len(tail) > 2048 {
					tail = tail[len(tail)-2048:]
				}
				return out.String(), fmt.Errorf("guest command %s exited %d:\n%s", cmdID, st.ExitCode, strings.TrimSpace(tail))
			}
			return out.String(), nil
		}
		if time.Now().After(deadline) {
			return out.String(), fmt.Errorf("timed out waiting for guest command %s status", cmdID)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// baseKey identifies the OS-level VM rootfs base cell. hotbed-guestd is
// attached at VM boot time via an initramfs, so guestd upgrades never
// invalidate OS or project VM bases. Both Linux and macOS machined boot XFS
// disk cells (F_DISK), tagged separately from legacy Fxfs base cells.
func (b *VMBackend) baseKey(spec baseimage.Spec) string {
	cfg := b.configSnapshot()
	h := sha256.New()
	fmt.Fprintf(h, "disk=%d\ndns=%s\nfs=xfs\n", cfg.DiskBytes, strings.Join(cfg.DNSServers, ","))
	return spec.Key() + "-" + hex.EncodeToString(h.Sum(nil))[:8]
}

// trackBuild marks build VM vmID as this worker's, so ReconcileOrphans
// leaves it be, until the returned untrack.
func (b *VMBackend) trackBuild(vmID string) (untrack func()) {
	b.mu.Lock()
	if b.activeBuilds == nil {
		b.activeBuilds = map[string]struct{}{}
	}
	b.activeBuilds[vmID] = struct{}{}
	b.mu.Unlock()
	return sync.OnceFunc(func() {
		b.mu.Lock()
		delete(b.activeBuilds, vmID)
		b.mu.Unlock()
	})
}

func (b *VMBackend) stopBuildVM(ctx context.Context, vmID string, syncFS bool) error {
	timeout := 20 * time.Second
	if syncFS {
		// Allow full guest /work ownership normalization + syscall.Sync()
		// (SyncShutdownTimeout = 3m) plus poweroff and systemd unit cleanup.
		timeout = vm.DefaultSyncShutdownTimeout + 30*time.Second
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if syncFS {
		return b.mgr.StopForCapture(sctx, vmID)
	}
	return b.mgr.StopForDiscard(sctx, vmID)
}

// startBuildVM boots build VM vmID on cell.
func (b *VMBackend) startBuildVM(ctx context.Context, vmID string, cell cladefs.CellRef) error {
	vcpus, memMiB := b.buildVMSize()
	_, err := b.mgr.Start(ctx, vm.LaunchSpec{
		ID:            vmID,
		CellHostPath:  cell.CellID(),
		CladefsVMSock: b.currentStore().VMSock(),
		VCPUs:         vcpus,
		MemMiB:        memMiB,
	})
	return err
}

// takeWithUploadInterval re-opens cell, synced to the bucket, with
// uploadInterval so cladefsd uploads committed segments incrementally to the
// bucket (question 534). It deletes the cell should that fail.
func (b *VMBackend) takeWithUploadInterval(ctx context.Context, cell cladefs.CellRef, fencingToken uint64, uploadInterval time.Duration) (cladefs.CellRef, error) {
	st := b.currentStore()
	if err := st.DropCell(ctx, cell.Tenant, cell.Cell); err != nil {
		b.cleanupCell(ctx, cell.Tenant, cell.Cell)
		return cladefs.CellRef{}, fmt.Errorf("drop cell %d before take: %w", cell.Cell, err)
	}
	var tokPtr *uint64
	if fencingToken > 0 {
		t := fencingToken
		tokPtr = &t
	}
	taken, err := st.TakeCell(ctx, cell.Tenant, cell.Cell, b.configSnapshot().DiskBytes, tokPtr, uploadInterval)
	if err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if derr := st.DeleteBucketCell(cctx, cell.Tenant, cell.Cell, fencingToken); derr != nil {
			slog.Warn("delete a cell that could not be taken for a build", "cell", cell.Cell, "err", derr)
		}
		cancel()
		return cladefs.CellRef{}, fmt.Errorf("re-open cell %d with upload interval: %w", cell.Cell, err)
	}
	return taken, nil
}

func (b *VMBackend) takeForBuild(ctx context.Context, cell cladefs.CellRef) (cladefs.CellRef, error) {
	return b.takeWithUploadInterval(ctx, cell, 0, baseBuildUploadInterval)
}

// rawOSBaseKey hashes the inputs of an unprovisioned XFS OS disk cell (image,
// arch, DNS, disk size, fs=xfs) independently of user/provisioning script so
// one raw cell in the shared bucket can be forked by any matching worker.
func rawOSBaseKey(imageRef, arch string, dns []string, diskBytes uint64) string {
	h := sha256.New()
	fmt.Fprintf(h, "image=%s\narch=%s\ndisk=%d\ndns=%s\nfs=xfs\n", imageRef, arch, diskBytes, strings.Join(dns, ","))
	return "raw-" + arch + "-" + hex.EncodeToString(h.Sum(nil))[:16]
}

// importLocalXFSImage pulls imageRef for arch, builds an XFS disk image (as
// root via loopback mount + IMPORT_FILESYSTEM_RAW on Linux, else ImportImage),
// and returns the newly imported cladefs cell.
func (b *VMBackend) importLocalXFSImage(ctx context.Context, key, imageRef, arch string, dns []string, diskBytes uint64) (cladefs.CellRef, error) {
	st := b.currentStore()
	if st == nil {
		return cladefs.CellRef{}, errors.New("cladefs store unavailable")
	}
	diskBytes = st.CapacityOrDefault(diskBytes)
	tarPath := filepath.Join(st.PickRoot(), "vm-"+key+".tar")
	defer os.Remove(tarPath)
	if err := vm.BuildGuestTar(ctx, vm.GuestImageOptions{
		ImageRef:   imageRef,
		Arch:       arch,
		DNSServers: dns,
		OutTar:     tarPath,
	}); err != nil {
		return cladefs.CellRef{}, fmt.Errorf("build VM guest base tar: %w", err)
	}
	var ref cladefs.CellRef
	var err error
	if goruntime.GOOS == "linux" && os.Geteuid() == 0 {
		// machined.service runs unprivileged as User=cladefsd, so its own
		// IMPORT_FILESYSTEM_XFS falls back to mkfs.xfs -p (which rejects
		// hardlinks and security.capability xattrs with ENOTSUP). Format the
		// sparse XFS image here as root in a private mount namespace and stream
		// it into machined via IMPORT_FILESYSTEM_RAW.
		imgPath := filepath.Join(st.PickRoot(), "vm-"+key+".xfs")
		defer os.Remove(imgPath)
		if err := vm.BuildGuestXFSImage(ctx, tarPath, imgPath, diskBytes); err != nil {
			return cladefs.CellRef{}, fmt.Errorf("build VM guest XFS image: %w", err)
		}
		_ = os.Remove(tarPath)
		ref, err = st.ImportRawImage(ctx, imgPath, diskBytes)
		_ = os.Remove(imgPath)
	} else {
		ref, err = st.ImportImage(ctx, tarPath, diskBytes)
		_ = os.Remove(tarPath)
	}
	if err != nil {
		return cladefs.CellRef{}, fmt.Errorf("import VM base image into cladefsd: %w", err)
	}
	return ref, nil
}

// ImportOSBaseImage handles a controller-dispatched request to format and
// import an unprovisioned XFS OS base image into the shared cladefs bucket on
// behalf of a host that cannot format XFS locally (macOS).
func (b *VMBackend) ImportOSBaseImage(ctx context.Context, req *pb.ImportOSBaseImageRequest) (*pb.CladefsCell, error) {
	if goruntime.GOOS != "linux" {
		return nil, api.Errorf(api.CodePlatformNotSupported, "XFS OS base image import requires a Linux worker (this is %s)", goruntime.GOOS)
	}
	imageRef := strings.TrimSpace(req.GetImageRef())
	arch := strings.TrimSpace(req.GetArch())
	if imageRef == "" || (arch != "amd64" && arch != "arm64") {
		return nil, api.Errorf(api.CodeInvalidArgs, "image_ref and arch (amd64|arm64) are required")
	}
	if req.GetTenant() != b.tenantID() {
		return nil, api.Errorf(api.CodeInvalidArgs, "requested tenant %d does not match this worker's tenant %d", req.GetTenant(), b.tenantID())
	}
	st := b.currentStore()
	if st == nil {
		return nil, api.Errorf(api.CodeNotInitialized, "cladefs store unavailable")
	}
	diskBytes := st.CapacityOrDefault(req.GetDiskBytes())
	if diskBytes > vm.MaxLinuxMachinedDiskBytes {
		diskBytes = vm.MaxLinuxMachinedDiskBytes
	}
	key := strings.TrimSpace(req.GetKey())
	if key == "" {
		key = rawOSBaseKey(imageRef, arch, req.GetDnsServers(), diskBytes)
	}

	b.rawImportMu.Lock()
	defer b.rawImportMu.Unlock()

	slog.Info("importing unprovisioned XFS OS base image for cluster",
		"key", key, "image", imageRef, "arch", arch, "diskBytes", diskBytes)
	ref, err := b.importLocalXFSImage(ctx, key, imageRef, arch, req.GetDnsServers(), diskBytes)
	if err != nil {
		return nil, err
	}
	ver := ref.Version
	if ver == 0 {
		ver, err = b.versionAndSync(ctx, ref)
		if err != nil {
			b.cleanupCell(ctx, ref.Tenant, ref.Cell)
			return nil, fmt.Errorf("version & sync raw OS base image %s to R2: %w", key, err)
		}
	}
	if err := st.DropCell(ctx, ref.Tenant, ref.Cell); err != nil {
		slog.Warn("drop local copy of raw OS base image synced to R2", "key", key, "cell", ref.Cell, "err", err)
	}
	slog.Info("imported unprovisioned XFS OS base image to shared bucket",
		"key", key, "arch", arch, "tenant", ref.Tenant, "cell", ref.Cell, "version", ver)
	return &pb.CladefsCell{
		Tenant:  ref.Tenant,
		Cell:    ref.Cell,
		Version: ver,
		Arch:    arch,
		Runtime: "vm",
	}, nil
}

// forkRemoteOSBase asks the controller for a Linux-formatted XFS OS base cell
// in the shared bucket and forks a writable local copy of it, retrying once
// with force_rebuild if the cached bucket cell was deleted.
func (b *VMBackend) forkRemoteOSBase(ctx context.Context, fetch func(context.Context, *pb.EnsureOSBaseImageRequest) (*pb.CladefsCell, error), spec baseimage.Spec, dns []string, diskBytes uint64) (cladefs.CellRef, error) {
	st := b.currentStore()
	if st == nil {
		return cladefs.CellRef{}, errors.New("cladefs store unavailable")
	}
	diskBytes = st.CapacityOrDefault(diskBytes)
	rawKey := rawOSBaseKey(spec.Image, spec.Arch, dns, diskBytes)
	for attempt := range 2 {
		cell, err := fetch(ctx, &pb.EnsureOSBaseImageRequest{
			Key:          rawKey,
			ImageRef:     spec.Image,
			Arch:         spec.Arch,
			DnsServers:   dns,
			DiskBytes:    diskBytes,
			Tenant:       b.tenantID(),
			ForceRebuild: attempt > 0,
		})
		if err != nil {
			return cladefs.CellRef{}, fmt.Errorf("fetch Linux-formatted XFS OS base image (%s): %w", rawKey, err)
		}
		if cell == nil || cell.GetCell() == 0 || cell.GetVersion() == 0 {
			return cladefs.CellRef{}, fmt.Errorf("controller returned empty XFS OS base image cell for %s", rawKey)
		}
		rawRef := cladefs.CellRef{
			Tenant:  cell.GetTenant(),
			Cell:    cell.GetCell(),
			Version: cell.GetVersion(),
		}
		fork, err := st.ForkVersion(ctx, rawRef, false)
		if err != nil {
			if attempt == 0 && cladefs.IsGone(err) {
				slog.Warn("cached raw XFS OS base cell gone from bucket; requesting rebuild",
					"key", rawKey, "tenant", rawRef.Tenant, "cell", rawRef.Cell, "version", rawRef.Version, "err", err)
				continue
			}
			return cladefs.CellRef{}, fmt.Errorf("fork raw XFS OS base cell %d/%d@%d: %w", rawRef.Tenant, rawRef.Cell, rawRef.Version, err)
		}
		// Sync the freshly forked head to R2 before takeForBuild drops and
		// re-takes the cell with an upload interval (matching openBaseBuild).
		if err := st.SyncCell(ctx, fork.Tenant, fork.Cell); err != nil {
			b.cleanupCell(ctx, fork.Tenant, fork.Cell)
			return cladefs.CellRef{}, fmt.Errorf("sync forked raw XFS OS base cell %d: %w", fork.Cell, err)
		}
		return fork, nil
	}
	return cladefs.CellRef{}, fmt.Errorf("fetch Linux-formatted XFS OS base image (%s): exhausted retries", rawKey)
}

const sharedBaseImageRPCTimeout = 10 * time.Second

func (b *VMBackend) lookupSharedBaseImage(ctx context.Context, key string, spec baseimage.Spec) (cladefs.CellRef, bool) {
	b.mu.Lock()
	fetcher := b.ensureOSBaseImage
	b.mu.Unlock()
	if fetcher == nil || key == "" || spec.Arch == "" {
		return cladefs.CellRef{}, false
	}
	rpcCtx, cancel := context.WithTimeout(ctx, sharedBaseImageRPCTimeout)
	defer cancel()
	cell, err := fetcher(rpcCtx, &pb.EnsureOSBaseImageRequest{
		Key:        key,
		ImageRef:   spec.Image,
		Arch:       spec.Arch,
		Tenant:     b.tenantID(),
		LookupOnly: true,
	})
	if err != nil {
		slog.Warn("look up shared provisioned base image from controller", "key", key, "arch", spec.Arch, "err", err)
		return cladefs.CellRef{}, false
	}
	if cell == nil || cell.GetCell() == 0 || cell.GetVersion() == 0 {
		return cladefs.CellRef{}, false
	}
	if cell.GetTenant() != b.tenantID() {
		return cladefs.CellRef{}, false
	}
	return cladefs.CellRef{
		Tenant:  cell.GetTenant(),
		Cell:    cell.GetCell(),
		Version: cell.GetVersion(),
	}, true
}

func (b *VMBackend) publishSharedBaseImage(ctx context.Context, key string, spec baseimage.Spec, ref cladefs.CellRef, forceReplace bool) (cladefs.CellRef, bool) {
	b.mu.Lock()
	fetcher := b.ensureOSBaseImage
	b.mu.Unlock()
	if fetcher == nil || key == "" || spec.Arch == "" || ref.Cell == 0 || ref.Version == 0 {
		return cladefs.CellRef{}, false
	}
	rpcCtx, cancel := context.WithTimeout(ctx, sharedBaseImageRPCTimeout)
	defer cancel()
	cell, err := fetcher(rpcCtx, &pb.EnsureOSBaseImageRequest{
		Key:          key,
		ImageRef:     spec.Image,
		Arch:         spec.Arch,
		Tenant:       b.tenantID(),
		ForceRebuild: forceReplace,
		PublishCell: &pb.CladefsCell{
			Tenant:  ref.Tenant,
			Cell:    ref.Cell,
			Version: ref.Version,
			Arch:    spec.Arch,
			Runtime: "vm",
		},
	})
	if err != nil {
		slog.Warn("publish provisioned base image to controller", "key", key, "arch", spec.Arch, "cell", ref.Cell, "err", err)
		return cladefs.CellRef{}, false
	}
	if cell == nil || cell.GetCell() == 0 || cell.GetVersion() == 0 || cell.GetTenant() != b.tenantID() {
		return cladefs.CellRef{}, false
	}
	return cladefs.CellRef{
		Tenant:  cell.GetTenant(),
		Cell:    cell.GetCell(),
		Version: cell.GetVersion(),
	}, true
}

// provisionBaseImage imports spec's OS image into a new cell and, when spec
// has a provisioning script, runs it (installing git, gh, build-essential,
// rustup/cargo, tracers and the non-root user) in a VM booted on the cell.
func (b *VMBackend) provisionBaseImage(ctx context.Context, key string, spec baseimage.Spec, prov baseimage.Provisioner) (cladefs.CellRef, error) {
	return b.provisionBaseImageForOS(ctx, key, spec, prov, goruntime.GOOS)
}

func (b *VMBackend) provisionBaseImageForOS(ctx context.Context, key string, spec baseimage.Spec, _ baseimage.Provisioner, goos string) (cladefs.CellRef, error) {
	cfg := b.configSnapshot()
	provID := "prov-" + key
	if b.mgr != nil {
		if err := b.mgr.EnsureNotRunning(ctx, provID); err != nil {
			return cladefs.CellRef{}, fmt.Errorf("prepare VM base image %s: %w", key, err)
		}
	}

	b.mu.Lock()
	fetcher := b.ensureOSBaseImage
	b.mu.Unlock()

	var ref cladefs.CellRef
	var err error
	if goos == "darwin" && fetcher != nil {
		// macOS machined cannot format XFS images locally (cladefs returns
		// ENOTSUP for non-raw imports outside Linux). Fetch a Linux-formatted
		// raw XFS cell from the shared bucket via the controller and fork it.
		ref, err = b.forkRemoteOSBase(ctx, fetcher, spec, cfg.DNSServers, cfg.DiskBytes)
	} else {
		ref, err = b.importLocalXFSImage(ctx, key, spec.Image, spec.Arch, cfg.DNSServers, cfg.DiskBytes)
	}
	if err != nil {
		return cladefs.CellRef{}, err
	}
	if spec.Script == "" {
		return ref, nil
	}

	if ref, err = b.takeForBuild(ctx, ref); err != nil {
		return cladefs.CellRef{}, fmt.Errorf("provision VM base image %s: %w", key, err)
	}
	untrack := b.trackBuild(provID)
	defer untrack()
	if err := b.startBuildVM(ctx, provID, ref); err != nil {
		b.cleanupCell(ctx, ref.Tenant, ref.Cell)
		return cladefs.CellRef{}, fmt.Errorf("boot provisioning VM %s: %w", provID, err)
	}
	_, runErr := b.runGuestCommand(ctx, provID, "provision", "/", []string{"/bin/bash", "-c", spec.Script}, []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
	}, 0, 0)
	stopErr := b.stopBuildVM(ctx, provID, runErr == nil)
	if runErr != nil {
		if stopErr == nil {
			b.cleanupCell(ctx, ref.Tenant, ref.Cell)
		}
		return cladefs.CellRef{}, fmt.Errorf("provision VM base image %s: %w", key, runErr)
	}
	if stopErr != nil {
		return cladefs.CellRef{}, fmt.Errorf("stop provisioning VM %s: %w", provID, stopErr)
	}
	return ref, nil
}

func buildVMID(baseID string) string { return "base-" + baseID }

func (b *VMBackend) prepareBaseBuild(ctx context.Context, baseID string) error {
	if b.mgr == nil {
		return nil
	}
	return b.mgr.EnsureNotRunning(ctx, buildVMID(baseID))
}

// openBaseBuild syncs fork's head, takes it with baseBuildUploadInterval and
// readies a VM to boot on it once the build's freshen is admitted.
func (b *VMBackend) openBaseBuild(ctx context.Context, fork cladefs.CellRef, t baseBuildTarget) (baseBuildCell, error) {
	if err := b.currentStore().SyncCell(ctx, fork.Tenant, fork.Cell); err != nil {
		b.cleanupCell(ctx, fork.Tenant, fork.Cell)
		return nil, fmt.Errorf("sync forked cell %d: %w", fork.Cell, err)
	}
	taken, err := b.takeForBuild(ctx, fork)
	if err != nil {
		return nil, err
	}
	vmID := buildVMID(t.baseID)
	return &vmBaseBuild{b: b, cell: taken, vmID: vmID, home: t.spec.Home, untrack: b.trackBuild(vmID)}, nil
}

// reopenBaseBuild takes up the build rec records again, which the worker
// ran when it last stopped: its cell, and its VM, running if it ran on
// through the restart (vm.Manager.Reconnect adopted it). A VM Reconnect
// could not adopt that may run still keeps the cell from being discarded.
func (b *VMBackend) reopenBaseBuild(ctx context.Context, rec *pb.BaseBuildRecord) (baseBuildCell, bool, error) {
	c := rec.GetCell()
	if c.GetCell() == 0 || rec.GetVmId() == "" {
		return nil, false, fmt.Errorf("base build %s records no cell or VM", rec.GetBaseId())
	}
	v := &vmBaseBuild{
		b:       b,
		cell:    cladefs.CellRef{HostPath: cladefs.FormatCellID(c.GetTenant(), c.GetCell()), Tenant: c.GetTenant(), Cell: c.GetCell()},
		vmID:    rec.GetVmId(),
		home:    rec.GetHome(),
		untrack: b.trackBuild(rec.GetVmId()),
	}
	running := b.mgr != nil && b.mgr.Get(v.vmID) != nil
	if !running && b.mgr != nil {
		v.stopErr = b.mgr.EnsureNotRunning(ctx, v.vmID)
	}
	v.started.Store(running)
	return v, running, nil
}

// vmBaseBuild is a project base build in a VM booted on its cell when its
// freshen is admitted.
type vmBaseBuild struct {
	b       *VMBackend
	cell    cladefs.CellRef
	vmID    string
	home    string
	untrack func()
	started atomic.Bool // the VM is up

	mu               sync.Mutex
	startFailStopErr error // stopping the VM after its freshen failed to start
	bootStartMs      int64
	bootEndMs        int64
	bootSecs         float64

	// stopErr is how stopping the VM failed in finish: it may hold the cell
	// still, which then cannot be deleted.
	stopErr error
}

func (v *vmBaseBuild) ref() cladefs.CellRef { return v.cell }

func (v *vmBaseBuild) freshen(spec *managedFreshenSpec) {
	spec.Env = append(spec.Env,
		"HOME="+v.home,
		"HOTBED_GIT_CRED_SOCK="+gitauth.ChrootDir+"/git-cred.sock",
	)
	spec.VMID, spec.Home = v.vmID, v.home
	spec.BeforeStart = func(ctx context.Context) error {
		t0 := time.Now()
		if err := v.b.startBuildVM(ctx, v.vmID, v.cell); err != nil {
			return fmt.Errorf("boot project base VM %s: %w", v.vmID, err)
		}
		v.mu.Lock()
		v.bootStartMs, v.bootEndMs, v.bootSecs = t0.UnixMilli(), time.Now().UnixMilli(), time.Since(t0).Seconds()
		v.mu.Unlock()
		v.started.Store(true)
		return nil
	}
	spec.OnStartFail = func() {
		if v.started.Swap(false) {
			err := v.b.stopBuildVM(context.Background(), v.vmID, false)
			v.mu.Lock()
			v.startFailStopErr = err
			v.mu.Unlock()
		}
	}
}

// finish stops the build VM, its guest's filesystem synced when ran.
func (v *vmBaseBuild) finish(ctx context.Context, h *managedFreshenHandle, ran bool) (float64, error) {
	defer v.untrack()
	v.mu.Lock()
	bootStartMs, bootEndMs, bootSecs, stopErr := v.bootStartMs, v.bootEndMs, v.bootSecs, v.startFailStopErr
	v.mu.Unlock()
	if bootStartMs > 0 {
		h.RecordPhase("vm_boot", bootStartMs, bootEndMs, bootSecs, v.vmID)
	}
	var finalizeSecs float64
	if v.started.Swap(false) {
		if ran {
			h.SetFinalizing("vm_stop")
		}
		stopStart := time.Now()
		stopErr = v.b.stopBuildVM(ctx, v.vmID, ran)
		stopSecs := time.Since(stopStart).Seconds()
		h.RecordPhase("vm_stop", stopStart.UnixMilli(), time.Now().UnixMilli(), stopSecs, "")
		if ran {
			finalizeSecs = stopSecs
		}
	}
	v.stopErr = stopErr
	if stopErr != nil {
		return finalizeSecs, fmt.Errorf("stop project base VM %s: %w", v.vmID, stopErr)
	}
	return finalizeSecs, nil
}

// discard deletes the cell, unless its VM may not have let it go.
func (v *vmBaseBuild) discard(ctx context.Context) {
	v.untrack()
	if v.stopErr == nil {
		v.b.cleanupCell(ctx, v.cell.Tenant, v.cell.Cell)
	}
}

// abandonPreparedVM stops the VM a workspace's preparation booted before
// the worker restarted, its preparation not yet done, and deletes the cell
// it ran on, so that the preparation starts again clean.
func (b *VMBackend) abandonPreparedVM(ctx context.Context, wsID string) error {
	if b.mgr == nil {
		return nil
	}
	inst := b.mgr.Get(wsID)
	if inst == nil {
		return nil
	}
	if err := b.mgr.StopForDiscard(ctx, wsID); err != nil {
		return fmt.Errorf("stop the VM workspace %s booted before the restart: %w", wsID, err)
	}
	tenant, cell, ok := cladefs.ParseCellID(inst.CellPath)
	if !ok || cell == 0 {
		return nil
	}
	if err := b.currentStore().DeleteCell(ctx, tenant, cell); err != nil {
		return fmt.Errorf("delete the cell workspace %s ran on before the restart: %w", wsID, err)
	}
	return nil
}

// Only a missing fork source invalidates a project base. A later ENOENT
// during boot or capture setup says nothing about the source version.
type workspaceForkError struct{ error }

func (e *workspaceForkError) Unwrap() error { return e.error }

func missingWorkspaceBase(err error) bool {
	var fork *workspaceForkError
	return errors.As(err, &fork) && cladefs.IsGone(fork.error)
}

// PrepareWorkspace forks a workspace cell from baseRef and boots its microVM.
// Unless captureBase is true, the fork is ephemeral: reads come from the
// bucket through the local part cache while writes stay strictly local (0
// bucket bytes). When captureBase is true, the fork is bucket-backed from the
// start with captureUploadInterval (15s) so writes upload incrementally to the
// bucket and can be resumed on crash or failure.
func (b *VMBackend) PrepareWorkspace(ctx context.Context, wsID string, baseRef cladefs.CellRef, fencingToken uint64, captureBase bool) (*pb.CladefsCell, error) {
	return b.PrepareWorkspaceWithBoot(ctx, wsID, baseRef, fencingToken, captureBase, unit.VMBoot{}, false)
}

// PrepareWorkspaceWithBoot is like PrepareWorkspace, booting the VM directly at
// initBoot (so custom --vm-cpus / --vm-mem runs do not double-boot) or skipping
// eager VM boot when skipBoot is true (e.g. unsynced --bench runs).
// cladefsForkTimeout bounds a single metadata-only cladefsd ForkVersion RPC
// during workspace creation so a wedged/swapping cladefsd never leaves a
// workspace stuck in "preparing" indefinitely (#16912). Overridden in tests.
var cladefsForkTimeout = 60 * time.Second

func (b *VMBackend) PrepareWorkspaceWithBoot(ctx context.Context, wsID string, baseRef cladefs.CellRef, fencingToken uint64, captureBase bool, initBoot unit.VMBoot, skipBoot bool) (*pb.CladefsCell, error) {
	if b.mgr != nil {
		if err := b.mgr.EnsureNotRunning(ctx, wsID); err != nil {
			return nil, fmt.Errorf("prepare ephemeral cladefs workspace %s: %w: %v", wsID, storage.ErrBusy, err)
		}
	}
	b.mu.Lock()
	staleRef, hadStale := b.wsCells[wsID]
	stalePreserve := b.wsPreserve[wsID]
	if hadStale {
		delete(b.wsCells, wsID)
		delete(b.wsCapture, wsID)
		delete(b.wsPreserve, wsID)
	}
	b.mu.Unlock()
	if hadStale && staleRef.Cell > 0 {
		if stalePreserve {
			if err := b.dropPreservedCell(ctx, wsID, staleRef); err != nil {
				return nil, fmt.Errorf("clear stale preserved cladefs workspace cell %s: %w", wsID, err)
			}
		} else if err := b.deleteWorkspaceCell(ctx, staleRef.Tenant, staleRef.Cell); err != nil {
			return nil, fmt.Errorf("clear stale cladefs workspace cell %s: %w", wsID, err)
		}
	}
	// An ephemeral cell is one the daemon never uploads to the bucket, kept
	// in its ephemeral cell directory; a workspace that may be captured runs
	// on a bucket-backed one with incremental uploads.
	forkCtx, forkCancel := context.WithTimeout(ctx, cladefsForkTimeout)
	wsRef, err := b.currentStore().ForkVersion(forkCtx, baseRef, !captureBase)
	forkCancel()
	if err != nil {
		return nil, &workspaceForkError{fmt.Errorf("fork cladefs workspace %s: %w", wsID, err)}
	}
	if captureBase {
		if err := b.currentStore().SyncCell(ctx, wsRef.Tenant, wsRef.Cell); err != nil {
			b.cleanupCell(ctx, wsRef.Tenant, wsRef.Cell)
			return nil, fmt.Errorf("sync capture workspace cell %s: %w", wsID, err)
		}
		wsRef, err = b.takeWithUploadInterval(ctx, wsRef, fencingToken, captureUploadInterval)
		if err != nil {
			return nil, fmt.Errorf("open capture workspace cell %s: %w", wsID, err)
		}
	}
	b.mu.Lock()
	if b.wsCells == nil {
		b.wsCells = map[string]cladefs.CellRef{}
	}
	if b.wsCapture == nil {
		b.wsCapture = map[string]bool{}
	}
	b.wsCells[wsID] = wsRef
	if captureBase {
		b.wsCapture[wsID] = true
	}
	b.mu.Unlock()

	if !skipBoot {
		if _, err := b.EnsureVM(ctx, wsID, initBoot); err != nil {
			b.cleanupCell(ctx, wsRef.Tenant, wsRef.Cell)
			b.mu.Lock()
			delete(b.wsCells, wsID)
			delete(b.wsCapture, wsID)
			delete(b.wsPreserve, wsID)
			b.mu.Unlock()
			return nil, err
		}
	}
	return &pb.CladefsCell{
		Tenant:       wsRef.Tenant,
		Cell:         wsRef.Cell,
		Version:      wsRef.Version,
		FencingToken: fencingToken,
		Arch:         goruntime.GOARCH,
	}, nil
}

// SetPreserveCaptureCell marks whether wsID's uncaptured bucket-backed cell
// must be preserved in R2 (synced + dropped locally, never deleted) on release.
func (b *VMBackend) SetPreserveCaptureCell(wsID string, preserve bool) {
	b.mu.Lock()
	if preserve {
		if b.wsPreserve == nil {
			b.wsPreserve = map[string]bool{}
		}
		b.wsPreserve[wsID] = true
	} else {
		delete(b.wsPreserve, wsID)
	}
	b.mu.Unlock()
}

// dropPreservedCell flushes any remaining local writes of a resumable capture
// cell to R2 (best-effort) and drops only the host-local directory so the
// persistent cell survives in R2 for resuming on any node.
func (b *VMBackend) dropPreservedCell(ctx context.Context, wsID string, ref cladefs.CellRef) error {
	st := b.currentStore()
	if st == nil || ref.Cell == 0 {
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	if err := st.SyncCell(sctx, ref.Tenant, ref.Cell); err != nil && !cladefs.IsGone(err) {
		slog.Warn("sync preserved capture cell before drop", "workspace", wsID, "tenant", ref.Tenant, "cell", ref.Cell, "err", err)
	}
	cancel()
	return st.DropCell(ctx, ref.Tenant, ref.Cell)
}

// ResumeCaptureWorkspace takes over an existing persistent bucket-backed
// capture cell on this host with a fresh fencing token and incremental upload
// interval, then boots its VM.
func (b *VMBackend) ResumeCaptureWorkspace(ctx context.Context, wsID string, cellRef cladefs.CellRef, fencingToken uint64) (*pb.CladefsCell, error) {
	return b.ResumeCaptureWorkspaceWithBoot(ctx, wsID, cellRef, fencingToken, unit.VMBoot{}, false)
}

// ResumeCaptureWorkspaceWithBoot is like ResumeCaptureWorkspace, honoring
// initBoot and skipBoot.
func (b *VMBackend) ResumeCaptureWorkspaceWithBoot(ctx context.Context, wsID string, cellRef cladefs.CellRef, fencingToken uint64, initBoot unit.VMBoot, skipBoot bool) (*pb.CladefsCell, error) {
	if cellRef.Cell == 0 {
		return nil, fmt.Errorf("resume capture workspace %s: cell ID is required", wsID)
	}
	if b.mgr != nil {
		if err := b.mgr.EnsureNotRunning(ctx, wsID); err != nil {
			return nil, fmt.Errorf("resume capture workspace %s: %w: %v", wsID, storage.ErrBusy, err)
		}
	}
	st := b.currentStore()
	if st == nil {
		return nil, errors.New("cladefs store unavailable")
	}
	// If this host still holds a local directory for the cell, flush any local
	// writes best-effort and drop the local directory before re-opening at the
	// new fencing token.
	sctx, scancel := context.WithTimeout(ctx, 15*time.Second)
	_ = st.SyncCell(sctx, cellRef.Tenant, cellRef.Cell)
	scancel()
	if err := st.DropCell(ctx, cellRef.Tenant, cellRef.Cell); err != nil {
		return nil, fmt.Errorf("drop local copy of capture cell %d/%d before resume: %w", cellRef.Tenant, cellRef.Cell, err)
	}
	var tokPtr *uint64
	if fencingToken > 0 {
		t := fencingToken
		tokPtr = &t
	}
	ref, err := st.TakeCell(ctx, cellRef.Tenant, cellRef.Cell, b.configSnapshot().DiskBytes, tokPtr, captureUploadInterval)
	if err != nil {
		return nil, fmt.Errorf("take capture cell %d/%d: %w", cellRef.Tenant, cellRef.Cell, err)
	}
	if fencingToken > 0 {
		if err := st.PlaceCell(ctx, ref.Tenant, ref.Cell, fencingToken); err != nil {
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = st.DropCell(dctx, ref.Tenant, ref.Cell)
			dcancel()
			return nil, fmt.Errorf("place capture cell %d/%d at token %d: %w", ref.Tenant, ref.Cell, fencingToken, err)
		}
	}
	b.mu.Lock()
	if b.wsCells == nil {
		b.wsCells = map[string]cladefs.CellRef{}
	}
	if b.wsCapture == nil {
		b.wsCapture = map[string]bool{}
	}
	if b.wsPreserve == nil {
		b.wsPreserve = map[string]bool{}
	}
	b.wsCells[wsID] = ref
	b.wsCapture[wsID] = true
	b.wsPreserve[wsID] = true
	b.mu.Unlock()

	if !skipBoot {
		if _, err := b.EnsureVM(ctx, wsID, initBoot); err != nil {
			// Preserve the bucket cell on VM boot failure: drop local copy only.
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = st.DropCell(dctx, ref.Tenant, ref.Cell)
			dcancel()
			b.mu.Lock()
			delete(b.wsCells, wsID)
			delete(b.wsCapture, wsID)
			delete(b.wsPreserve, wsID)
			b.mu.Unlock()
			return nil, err
		}
	}
	return &pb.CladefsCell{
		Tenant:       ref.Tenant,
		Cell:         ref.Cell,
		FencingToken: fencingToken,
		Arch:         goruntime.GOARCH,
	}, nil
}

// CaptureWorkspaceBase quiesces wsID's VM (if running), promotes its ephemeral
// cell into its home bucket if needed, versions and syncs it as project's new
// warm base, holds it on this node, drops the local bucket-backed copy, and
// swaps wsID onto an ephemeral fork of the new version so subsequent commands
// in wsID incur zero bucket traffic.
func (b *VMBackend) CaptureWorkspaceBase(ctx context.Context, wsID, project string, fencingToken uint64, meta *projectBase) (*projectBase, *pb.CladefsCell, error) {
	b.mu.Lock()
	cellRef, ok := b.wsCells[wsID]
	isBucket := b.wsCapture[wsID]
	normalized := cellRef.Cell != 0 && b.wsNormalized[wsID] == cellRef.Cell
	var probedHeads []*guestdv1.RepoHead
	if normalized {
		probedHeads = b.wsCaptureRepoHeads[wsID]
	}
	b.mu.Unlock()
	if !ok || cellRef.Cell == 0 {
		return nil, nil, fmt.Errorf("capture workspace %s: no cladefs cell recorded", wsID)
	}
	if b.mgr != nil {
		if b.mgr.Get(wsID) == nil && !normalized {
			// The VM was stopped without /work ownership normalization (e.g.
			// normal idle retirement, worker restart, or explicit capture after
			// a non-capturing command). Briefly boot it so StopForCapture can
			// normalize root-owned /work entries and sync XFS cleanly before
			// publishing a shared warm base (board 16443).
			if _, err := b.EnsureVM(ctx, wsID, unit.VMBoot{}); err != nil {
				return nil, nil, fmt.Errorf("boot VM %s to normalize /work ownership before capture: %w", wsID, err)
			}
		}
		if b.mgr.Get(wsID) != nil {
			heads, err := b.mgr.StopForCaptureWithRepos(ctx, wsID)
			if err != nil {
				return nil, nil, fmt.Errorf("stop VM %s before capture: %w", wsID, err)
			}
			probedHeads = heads
		}
	}
	b.mu.Lock()
	delete(b.wsNormalized, wsID)
	delete(b.wsCaptureRepoHeads, wsID)
	b.mu.Unlock()
	if meta != nil && meta.RejectDirty {
		if dirty := dirtyProbedRepos(probedHeads); len(dirty) > 0 {
			return nil, nil, fmt.Errorf("%w: %s", errDirtyWorkspaceCapture, strings.Join(dirty, ", "))
		}
	}
	if !isBucket {
		if _, err := b.promoteAfterStop(ctx, cellRef.Tenant, cellRef.Cell, fencingToken); err != nil {
			return nil, nil, fmt.Errorf("promote ephemeral cell %d/%d for workspace %s: %w", cellRef.Tenant, cellRef.Cell, wsID, err)
		}
		// Cell is now bucket-backed even if versionAndSync fails below.
		b.mu.Lock()
		if b.wsCapture == nil {
			b.wsCapture = map[string]bool{}
		}
		b.wsCapture[wsID] = true
		b.mu.Unlock()
	}
	ver, err := b.versionAndSync(ctx, cellRef)
	if err != nil {
		return nil, nil, fmt.Errorf("version & sync workspace %s: %w", wsID, err)
	}
	baseRef := cellRef
	baseRef.Version = ver
	baseID := fmt.Sprintf("%s-%s-cap-%s", project, b.baseIDTag, wsID)
	capt := meta.clone()
	applyCaptureRepoHeads(capt, probedHeads)
	capt.Ref, capt.BaseID, capt.AutoCaptured = baseRef, baseID, true
	if fencingToken > 0 {
		capt.FencingToken = fencingToken
	}
	held := b.heldBases().hold(project, capt, true, true)

	// Free the local bucket-backed copy now that its version is durable in
	// the bucket, and fork wsID onto an ephemeral child cell so subsequent
	// commands in wsID upload nothing and releasing wsID later deletes only
	// its child cell, never the held base cell.
	if err := b.currentStore().DropCell(ctx, baseRef.Tenant, baseRef.Cell); err != nil {
		slog.Warn("drop local copy of captured workspace base", "workspace", wsID, "cell", baseRef.Cell, "err", err)
	}
	ephemRef, err := b.currentStore().ForkVersion(ctx, baseRef, true)
	if err != nil {
		b.mu.Lock()
		delete(b.wsCapture, wsID)
		delete(b.wsPreserve, wsID)
		// Never leave wsCells[wsID] pointing at the held base cell, or
		// DeleteWorkspace would delete the newly captured base on release.
		delete(b.wsCells, wsID)
		b.mu.Unlock()
		return held, nil, fmt.Errorf("fork workspace %s after base capture: %w", wsID, err)
	}
	b.mu.Lock()
	b.wsCells[wsID] = ephemRef
	delete(b.wsCapture, wsID)
	delete(b.wsPreserve, wsID)
	b.mu.Unlock()
	return held, &pb.CladefsCell{
		Tenant:  ephemRef.Tenant,
		Cell:    ephemRef.Cell,
		Version: ephemRef.Version,
		Arch:    goruntime.GOARCH,
	}, nil
}

// PrepareWorkspaceSnapshot pre-copies sealed extents of wsID's ephemeral cell
// to its home bucket while the VM remains live.
func (b *VMBackend) PrepareWorkspaceSnapshot(ctx context.Context, wsID string, fencingToken uint64) (uint64, uint64, error) {
	b.mu.Lock()
	cellRef, ok := b.wsCells[wsID]
	isBucket := b.wsCapture[wsID]
	b.mu.Unlock()
	if !ok || cellRef.Cell == 0 {
		return 0, 0, fmt.Errorf("prepare snapshot for workspace %s: no cladefs cell recorded", wsID)
	}
	if !isBucket {
		if err := b.prepareEphemeralPromotion(ctx, cellRef.Tenant, cellRef.Cell, fencingToken); err != nil {
			return 0, 0, err
		}
	}
	return cellRef.Tenant, cellRef.Cell, nil
}

// SnapshotWorkspace stops wsID's VM cleanly (syncing its guest filesystem),
// promotes its ephemeral cell into its home bucket if needed, versions and
// syncs it durably (keepLast=0), drops the local bucket copy, and either
// detaches wsID (release=true) or swaps wsID onto a fresh ephemeral child cell.
func (b *VMBackend) SnapshotWorkspace(ctx context.Context, wsID string, fencingToken uint64, release bool) (*workspaceSnapshotResult, error) {
	b.mu.Lock()
	cellRef, ok := b.wsCells[wsID]
	isBucket := b.wsCapture[wsID]
	b.mu.Unlock()
	if !ok || cellRef.Cell == 0 {
		return nil, fmt.Errorf("snapshot workspace %s: no cladefs cell recorded", wsID)
	}
	if b.mgr != nil && b.mgr.Get(wsID) != nil {
		if err := b.mgr.Stop(ctx, wsID, true); err != nil {
			return nil, fmt.Errorf("stop VM %s before snapshot: %w", wsID, err)
		}
	}
	res := &workspaceSnapshotResult{}
	if !isBucket {
		promo, err := b.promoteAfterStop(ctx, cellRef.Tenant, cellRef.Cell, fencingToken)
		if err != nil {
			return nil, fmt.Errorf("promote ephemeral cell %d/%d for workspace %s: %w", cellRef.Tenant, cellRef.Cell, wsID, err)
		}
		if promo != nil {
			res.SegmentsUploaded = promo.GetSegmentsUploaded()
			res.ExtentsUploaded = promo.GetExtentsUploaded()
			res.BytesUploaded = promo.GetBytesUploaded()
		}
		// Cell is now bucket-backed even if versionAndSyncSnapshot fails below.
		b.mu.Lock()
		if b.wsCapture == nil {
			b.wsCapture = map[string]bool{}
		}
		b.wsCapture[wsID] = true
		b.mu.Unlock()
	}
	ver, err := b.versionAndSyncSnapshot(ctx, cellRef)
	if err != nil {
		return nil, fmt.Errorf("version & sync snapshot for workspace %s: %w", wsID, err)
	}
	snapRef := cellRef
	snapRef.Version = ver
	res.SnapCell = &pb.CladefsCell{
		Tenant:       snapRef.Tenant,
		Cell:         snapRef.Cell,
		Version:      snapRef.Version,
		FencingToken: fencingToken,
		Arch:         goruntime.GOARCH,
	}
	if err := b.currentStore().DropCell(ctx, snapRef.Tenant, snapRef.Cell); err != nil {
		slog.Warn("drop local copy of workspace snapshot", "workspace", wsID, "cell", snapRef.Cell, "err", err)
	}
	if release {
		b.mu.Lock()
		delete(b.wsCells, wsID)
		delete(b.wsCapture, wsID)
		delete(b.wsPreserve, wsID)
		b.mu.Unlock()
		return res, nil
	}
	ephemRef, err := b.currentStore().ForkVersion(ctx, snapRef, true)
	if err != nil {
		b.mu.Lock()
		// Never leave wsCells[wsID] pointing at the durable snapshot cell.
		delete(b.wsCells, wsID)
		delete(b.wsCapture, wsID)
		delete(b.wsPreserve, wsID)
		b.mu.Unlock()
		return res, fmt.Errorf("fork ephemeral child for workspace %s after snapshot: %w", wsID, err)
	}
	b.mu.Lock()
	b.wsCells[wsID] = ephemRef
	delete(b.wsCapture, wsID)
	delete(b.wsPreserve, wsID)
	b.mu.Unlock()
	res.NewCell = &pb.CladefsCell{
		Tenant:  ephemRef.Tenant,
		Cell:    ephemRef.Cell,
		Version: ephemRef.Version,
		Arch:    goruntime.GOARCH,
	}
	return res, nil
}

// RestoreWorkspaceCell records the cladefs cell a workspace's saved record
// names, so a worker that restarted can boot that workspace's VM again. The
// record is the lasting copy; wsCells only caches it for this incarnation.
func (b *VMBackend) RestoreWorkspaceCell(wsID string, cell *pb.CladefsCell, captureBase, preserveCapture bool) {
	if cell.GetCell() == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.wsCells[wsID] = cladefs.CellRef{
		HostPath: cladefs.FormatCellID(cell.GetTenant(), cell.GetCell()),
		Tenant:   cell.GetTenant(),
		Cell:     cell.GetCell(),
		Version:  cell.GetVersion(),
	}
	if captureBase {
		if b.wsCapture == nil {
			b.wsCapture = map[string]bool{}
		}
		b.wsCapture[wsID] = true
	}
	if preserveCapture {
		if b.wsPreserve == nil {
			b.wsPreserve = map[string]bool{}
		}
		b.wsPreserve[wsID] = true
	}
}

// ReconcileOrphans stops orphaned Firecracker VMs (including prior worker
// incarnations' base/prov build VMs and zombie units whose RunDir was lost),
// releases orphaned TAPs, and cleans up orphaned local cladefs cells.
func (b *VMBackend) ReconcileOrphans(ctx context.Context, liveWorkspaces map[string]bool, startup bool) {
	if b.mgr == nil {
		return
	}
	owned := make(map[string]bool, len(liveWorkspaces))
	for id := range liveWorkspaces {
		owned[id] = true
	}
	if !startup {
		b.mu.Lock()
		for id := range b.activeBuilds {
			owned[id] = true
		}
		b.mu.Unlock()
	}

	reapedIDs, reapedCellPaths := b.mgr.ReconcileOrphans(ctx, owned)
	st := b.currentStore()
	if st == nil {
		return
	}

	handledCells := make(map[[2]uint64]bool)
	for _, id := range reapedIDs {
		if !vm.IsEphemeralBuildID(id) {
			b.mu.Lock()
			ref, ok := b.wsCells[id]
			preserve := b.wsPreserve[id]
			delete(b.wsCells, id)
			delete(b.wsCapture, id)
			delete(b.wsPreserve, id)
			b.mu.Unlock()
			if ok && ref.Cell > 0 {
				handledCells[[2]uint64{ref.Tenant, ref.Cell}] = true
				if preserve {
					if err := b.dropPreservedCell(ctx, id, ref); err != nil {
						slog.Warn("drop preserved cladefs capture cell for reaped orphan VM failed", "vm", id, "tenant", ref.Tenant, "cell", ref.Cell, "err", err)
					}
				} else if err := b.deleteWorkspaceCell(ctx, ref.Tenant, ref.Cell); err != nil {
					slog.Warn("delete cladefs cell for reaped orphan VM failed", "vm", id, "tenant", ref.Tenant, "cell", ref.Cell, "err", err)
				}
			}
		}
	}
	for _, cellPath := range reapedCellPaths {
		if cellPath == "" {
			continue
		}
		tenant, cell, ok := cladefs.ParseCellID(cellPath)
		if !ok || cell == 0 || handledCells[[2]uint64{tenant, cell}] {
			continue
		}
		handledCells[[2]uint64{tenant, cell}] = true
		// Drop local state (safe for both interrupted base builds and bucket cells);
		// for host-local ephemeral cells where DropCell is unsupported, delete them.
		if err := st.DropCell(ctx, tenant, cell); err != nil {
			if derr := b.deleteWorkspaceCell(ctx, tenant, cell); derr != nil {
				slog.Warn("clean up cladefs cell for reaped orphan VM failed", "cell", cellPath, "dropErr", err, "deleteErr", derr)
			}
		}
	}
}

// DeleteWorkspace deletes the cladefsd rootfs cell backing wsID after its
// VM stops, or syncs & drops only the local copy when wsID holds a preserved
// resumable capture cell.
func (b *VMBackend) DeleteWorkspace(ctx context.Context, wsID string) error {
	b.mu.Lock()
	ref, ok := b.wsCells[wsID]
	preserve := b.wsPreserve[wsID]
	delete(b.wsCells, wsID)
	delete(b.wsCapture, wsID)
	delete(b.wsPreserve, wsID)
	delete(b.wsNormalized, wsID)
	delete(b.wsCaptureRepoHeads, wsID)
	delete(b.noKeep, wsID)
	b.mu.Unlock()
	if !ok || ref.Cell == 0 {
		if b.mgr != nil {
			if inst := b.mgr.Get(wsID); inst != nil {
				if t, c, parsed := cladefs.ParseCellID(inst.CellPath); parsed && c > 0 {
					ref.Tenant, ref.Cell = t, c
				}
			}
		}
	}
	if ref.Cell == 0 {
		return nil
	}
	if preserve {
		return b.dropPreservedCell(ctx, wsID, ref)
	}
	return b.deleteWorkspaceCell(ctx, ref.Tenant, ref.Cell)
}

// errNoWorkspaceCell is EnsureVM's error for a workspace this node knows no
// cell of: nothing can boot it again, and it fails for a new one.
var errNoWorkspaceCell = errors.New("no cladefs cell recorded for workspace")

func fileBootBusy(id, reason string) *api.Error {
	err := api.Errorf(api.CodeNodesBusy, "workspace %s: %s; retry when the node has room to boot the workspace", id, reason)
	err.Retryable = true
	return err
}

// EnsureVM implements runtime.GuestResolver.
func (b *VMBackend) EnsureVM(ctx context.Context, wsID string, want unit.VMBoot) (*guestd.Client, error) {
	boot, _ := b.boots.LoadOrStore(wsID, &sync.Mutex{})
	// A sync for this same workspace can already be waiting for RAM
	// with the boot lock held. File RPCs have no visible queue (#17837).
	noWait := want.NoWait && b.mgr.HasMemoryBudget()
	if noWait {
		if !boot.(*sync.Mutex).TryLock() {
			return nil, fileBootBusy(wsID, "another request is preparing the VM")
		}
	} else {
		boot.(*sync.Mutex).Lock()
	}
	defer boot.(*sync.Mutex).Unlock()
	if c, err := b.mgr.ClientFor(wsID); err == nil {
		st, serr := b.mgr.Status(ctx, wsID)
		var health *guestdv1.HealthResponse
		var healthErr error
		if serr == nil && st.Running {
			hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			health, healthErr = c.Health(hctx)
			cancel()
		}
		switch {
		case serr == nil && !st.Running:
			// Tracked Firecracker process already exited (e.g. exit 158 after
			// cladefsd restart): clean up its stale state and boot a fresh VM
			// on the cell.
			_ = b.mgr.StopForDiscard(ctx, wsID)
		case healthErr != nil && ctx.Err() == nil:
			// Firecracker is still alive, but hotbed-guestd inside it stopped
			// answering (e.g. wedged guest kernel / vsock EOF). Kill the wedged
			// VM without waiting for SyncFS while preserving the workspace disk
			// cell, then boot a fresh VM cleanly on it.
			slog.Warn("warm VM guestd unreachable on EnsureVM; killing wedged VM and rebooting (disk preserved)",
				"workspace", wsID, "err", healthErr)
			_ = b.mgr.Stop(ctx, wsID, false)
		case b.bootDiffers(wsID, want):
			// Booted otherwise before anything ran in it (to sync a
			// checkout, say): boot it again as asked.
			if err := b.mgr.Stop(ctx, wsID, true); err != nil {
				return nil, fmt.Errorf("stop VM %s to boot it at %d vCPUs, %d MiB%s: %w", wsID, want.VCPUs, want.MemMiB, benchSuffix(want), err)
			}
		default:
			b.mu.Lock()
			delete(b.wsNormalized, wsID)
			delete(b.wsCaptureRepoHeads, wsID)
			b.mu.Unlock()
			if !want.NoWait && healthErr == nil && !health.GetHotbedKeep() {
				b.giveKeep(ctx, b.mgr.Get(wsID))
			}
			return c, nil
		}
	}
	b.mu.Lock()
	ref, ok := b.wsCells[wsID]
	delete(b.wsNormalized, wsID)
	delete(b.wsCaptureRepoHeads, wsID)
	b.mu.Unlock()
	cellPath := ""
	if ok {
		cellPath = ref.CellID()
	}
	if cellPath == "" {
		if inst := b.mgr.Get(wsID); inst != nil {
			cellPath = inst.CellPath
		}
	}
	if cellPath == "" {
		return nil, fmt.Errorf("vm %s: %w", wsID, errNoWorkspaceCell)
	}
	if noWait {
		release, wait, _ := b.mgr.TryReserveBoot(wsID, want.MemMiB)
		if wait != "" {
			return nil, fileBootBusy(wsID, wait)
		}
		if release != nil {
			defer release()
		}
	}
	inst, err := b.mgr.Start(ctx, vm.LaunchSpec{
		ID:            wsID,
		CellHostPath:  cellPath,
		CladefsVMSock: b.currentStore().VMSock(),
		VCPUs:         want.VCPUs,
		MemMiB:        want.MemMiB,
		BenchCPUs:     want.BenchCPUs,

		DisablePauseExits: want.DisablePauseExits,
	})
	if err != nil {
		return nil, err
	}
	return inst.Client, nil
}

// BootSince is how the VM of workspace wsID booted, when it booted at or
// after since: a command's start that booted it says how long that took.
func (b *VMBackend) BootSince(wsID string, since time.Time) (vm.BootTimes, bool) {
	inst := b.mgr.Get(wsID)
	if inst == nil || inst.StartedAt.Before(since) || inst.Boot.Total() == 0 {
		return vm.BootTimes{}, false
	}
	return inst.Boot, true
}

// MeasuredVM says whether wsID's VM, if it runs, was booted for a
// measurement (unit.VMBoot.BenchCPUs).
func (b *VMBackend) MeasuredVM(wsID string) bool {
	if b.mgr == nil {
		return false
	}
	inst := b.mgr.Get(wsID)
	return inst != nil && inst.BenchCPUs != ""
}

// bootDiffers reports whether wsID's running VM booted otherwise than a
// non-zero field of boot asks: another size, not on its measurement CPUs, or
// not for VMs of its own.
func (b *VMBackend) bootDiffers(wsID string, boot unit.VMBoot) bool {
	inst := b.mgr.Get(wsID)
	if inst == nil {
		return false
	}
	return (boot.VCPUs > 0 && inst.VCPUs != boot.VCPUs) || (boot.MemMiB > 0 && inst.MemMiB != boot.MemMiB) ||
		(boot.BenchCPUs != "" && inst.BenchCPUs != boot.BenchCPUs) ||
		(boot.DisablePauseExits && !inst.DisablePauseExits)
}

// disablePauseExits says whether the VM of a run placed as pl asks boots
// without exits at its PAUSEs (vm.LaunchSpec): one that runs VMs of its own
// (--kvm). Only amd64 has them.
func disablePauseExits(pl *pb.Placement) bool {
	return pl.GetKvm() && goruntime.GOARCH == "amd64"
}

// benchSuffix is how boot's measurement CPUs read after its size: "" for
// none.
func benchSuffix(boot unit.VMBoot) string {
	if boot.BenchCPUs == "" {
		return ""
	}
	return " on measurement CPUs " + boot.BenchCPUs
}

// ClientFor implements runtime.GuestResolver.
func (b *VMBackend) ClientFor(wsID string) (*guestd.Client, error) {
	return b.mgr.ClientFor(wsID)
}

// VMExit implements runtime.VMExitReporter: how wsID's Firecracker process
// ended, as systemd saw it, or false while it runs (or its state cannot be
// read).
func (b *VMBackend) VMExit(ctx context.Context, wsID string) (unit.VMExit, bool) {
	if b.mgr.Get(wsID) == nil {
		return unit.VMExit{Gone: true}, true
	}
	st, err := b.mgr.Status(ctx, wsID)
	if err != nil {
		slog.Warn("read a VM's state", "workspace", wsID, "err", err)
		return unit.VMExit{}, false
	}
	if st.Running {
		return unit.VMExit{}, false
	}
	return unit.VMExit{ExitCode: st.ExitCode, Signal: st.Signal, Result: st.Result, OOMKilled: st.OOMKilled, Detail: st.Detail}, true
}

// StopVM implements runtime.GuestResolver.
func (b *VMBackend) StopVM(ctx context.Context, wsID string) error {
	b.mu.Lock()
	delete(b.wsNormalized, wsID)
	delete(b.wsCaptureRepoHeads, wsID)
	b.mu.Unlock()
	return b.mgr.StopVM(ctx, wsID)
}

// StopVMNoSync kills wsID's Firecracker VM without waiting for guest SyncFS
// while keeping its cladefs disk cell intact (used when guestd is wedged).
func (b *VMBackend) StopVMNoSync(ctx context.Context, wsID string) error {
	b.mu.Lock()
	delete(b.wsNormalized, wsID)
	delete(b.wsCaptureRepoHeads, wsID)
	b.mu.Unlock()
	return b.mgr.Stop(ctx, wsID, false)
}

// StopVMForDiscard stops wsID's VM right before workspace deletion. For a
// normal ephemeral workspace whose cell is about to be deleted, it skips guest
// filesystem sync and graceful power-off so teardown does not flush throwaway
// dirty pages. For a preserved resumable capture cell (wsPreserve[wsID]), it
// still performs a clean SyncFS stop so the preserved filesystem stays intact
// in R2 for future resume.
func (b *VMBackend) StopVMForDiscard(ctx context.Context, wsID string) error {
	b.mu.Lock()
	preserve := b.wsPreserve[wsID]
	delete(b.wsNormalized, wsID)
	delete(b.wsCaptureRepoHeads, wsID)
	b.mu.Unlock()
	if preserve {
		return b.mgr.StopVM(ctx, wsID)
	}
	return b.mgr.StopForDiscard(ctx, wsID)
}

// StopVMForCapture stops wsID's VM with /work ownership normalization before
// syncing filesystems (board 16212) and records the normalized cell ID so
// CaptureWorkspaceBase can skip an extra boot only when this cell was cleanly
// normalized on shutdown (board 16443).
func (b *VMBackend) StopVMForCapture(ctx context.Context, wsID string) error {
	hadVM := b.mgr != nil && b.mgr.Get(wsID) != nil
	heads, err := b.mgr.StopForCaptureWithRepos(ctx, wsID)
	if err != nil {
		b.mu.Lock()
		delete(b.wsNormalized, wsID)
		delete(b.wsCaptureRepoHeads, wsID)
		b.mu.Unlock()
		return err
	}
	b.mu.Lock()
	if hadVM {
		if ref, ok := b.wsCells[wsID]; ok && ref.Cell != 0 {
			if b.wsNormalized == nil {
				b.wsNormalized = map[string]uint64{}
			}
			b.wsNormalized[wsID] = ref.Cell
			if len(heads) > 0 {
				if b.wsCaptureRepoHeads == nil {
					b.wsCaptureRepoHeads = map[string][]*guestdv1.RepoHead{}
				}
				b.wsCaptureRepoHeads[wsID] = heads
			} else {
				delete(b.wsCaptureRepoHeads, wsID)
			}
		}
	}
	b.mu.Unlock()
	return nil
}

// errDirtyWorkspaceCapture is returned by CaptureWorkspaceBase when an
// automatic project-base capture finds uncommitted edits (or a synthetic
// "hotbed sync" dirty-worktree snapshot) in any repo under /work (#20218).
var errDirtyWorkspaceCapture = errors.New("workspace has uncommitted edits")

func dirtyProbedRepos(heads []*guestdv1.RepoHead) []string {
	var dirty []string
	for _, rh := range heads {
		if rh.GetDirty() && rh.GetRepo() != "" {
			dirty = append(dirty, rh.GetRepo())
		}
	}
	return dirty
}

// applyCaptureRepoHeads merges repo HEADs probed inside the guest right before
// capture into capt (#19823). When a repo's checked-out HEAD moved away from
// the workspace's last forked/synced Head (e.g. a command ran git fetch && git
// checkout inside the VM), capt.Repos and capt.BaseCommitTime are updated to
// reflect the actual commit on disk. When guest HEAD still matches SyncedHeads,
// capt.Repos is preserved so a dirty synced workspace keeps its caller-derived
// upstream anchor commit rather than regressing to an older in-VM remote ref.
func applyCaptureRepoHeads(capt *projectBase, heads []*guestdv1.RepoHead) {
	if capt == nil || len(heads) == 0 {
		return
	}
	for _, rh := range heads {
		repo := rh.GetRepo()
		head := rh.GetHead()
		if repo == "" || head == "" {
			continue
		}
		if prev := capt.SyncedHeads[repo]; prev != "" && strings.EqualFold(prev, head) {
			continue
		}
		commit := head
		if anchor := rh.GetAnchorCommit(); anchor != "" &&
			(strings.EqualFold(anchor, head) || !strings.EqualFold(anchor, capt.Repos[repo])) {
			commit = anchor
		}
		if capt.Repos == nil {
			capt.Repos = map[string]string{}
		}
		capt.Repos[repo] = commit
		if rh.GetCommitTime() > capt.BaseCommitTime {
			capt.BaseCommitTime = rh.GetCommitTime()
		}
	}
}

// ConsoleTail returns the last maxBytes of wsID's VM console log (trimmed to
// whole lines), or "" when unavailable. Used to attach host-side kernel/hang
// context when guestd inside the VM stops answering.
func (b *VMBackend) ConsoleTail(wsID string, maxBytes int) string {
	if b == nil || wsID == "" || maxBytes <= 0 {
		return ""
	}
	var logPath string
	if b.mgr != nil {
		if inst := b.mgr.Get(wsID); inst != nil {
			logPath = inst.ConsoleLog
		}
	}
	if logPath == "" && b.workerDir != "" {
		logPath = filepath.Join(b.workerDir, "vms", wsID, "console.log")
	}
	if logPath == "" {
		return ""
	}
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= 0 {
		return ""
	}
	start := max(int64(0), st.Size()-int64(maxBytes))
	buf := make([]byte, st.Size()-start)
	n, err := f.ReadAt(buf, start)
	if n == 0 {
		return ""
	}
	s := strings.ReplaceAll(string(buf[:n]), "\r\n", "\n")
	if start > 0 {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
	}
	return strings.TrimSpace(s)
}

// CurrentKernelPath returns the active guest kernel path for new VM boots.
func (b *VMBackend) CurrentKernelPath() string {
	return cmp.Or(b.configSnapshot().KernelPath, vm.DefaultKernelPath)
}

// SetKernelPath hot-reloads the guest kernel path for all subsequent VM boots.
func (b *VMBackend) SetKernelPath(p string) {
	cfg := b.configSnapshot()
	cfg.KernelPath = p
	b.UpdateConfig(cfg)
}

// StopAllForUpgrade gracefully stops and syncs every tracked Firecracker VM
// prior to a disruptive cladefsd restart. It keeps the cladefsd connection
// open: gRPC dials the restarted daemon again by itself, so the worker keeps
// working even when ReconnectCladefs gives up before the daemon answers.
func (b *VMBackend) StopAllForUpgrade(ctx context.Context) error {
	var firstErr error
	if b.mgr != nil {
		for _, id := range b.mgr.List() {
			if err := b.mgr.Stop(ctx, id, true); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		// Also reap any untracked zombie Firecracker units so cladefsd restarts cleanly.
		b.mgr.ReconcileOrphans(ctx, nil)
	}
	b.mu.Lock()
	b.wsCells = map[string]cladefs.CellRef{}
	b.wsNormalized = map[string]uint64{}
	b.wsCaptureRepoHeads = map[string][]*guestdv1.RepoHead{}
	b.mu.Unlock()
	return firstErr
}

// ReconnectCladefs waits for machined's embedded cladefs daemon to come back
// online after a restart and swaps in a fresh gRPC client, noting the new
// incarnation; the next heartbeat applies the peer mesh to it.
func (b *VMBackend) ReconnectCladefs(ctx context.Context) (uint64, error) {
	return b.reconnectStore(ctx, machinedStoreConfig(b.workerDir, b.configSnapshot(), goruntime.GOOS), func(ctx context.Context, s *cladefs.Store) (uint64, error) {
		return s.Incarnation(ctx)
	}, nil)
}

// SetGitAuthHostSock wires the worker's live git-auth Unix socket into the
// Firecracker VM manager for guest->host vsock port 5002 bridging.
func (b *VMBackend) SetGitAuthHostSock(sock string) {
	if b.mgr != nil {
		b.mgr.SetGitAuthHostSock(sock)
	}
}

// SetCFAuthHostSock wires the worker's live Cloudflare API proxy Unix socket
// into the VM manager for guest->host vsock port 5005 bridging.
func (b *VMBackend) SetCFAuthHostSock(sock string) {
	if b.mgr != nil {
		b.mgr.SetCFAuthHostSock(sock)
	}
}

// SetProgressHostSock wires the worker's live command progress HTTP Unix socket
// into the VM manager for guest->host vsock port 5006 bridging.
func (b *VMBackend) SetProgressHostSock(sock string) {
	if b.mgr != nil {
		b.mgr.SetProgressHostSock(sock)
	}
}

// SetBeforeVMStop has fn called with each VM about to stop, while its guest
// still answers.
func (b *VMBackend) SetBeforeVMStop(fn func(ctx context.Context, vmID string)) {
	if b.mgr != nil {
		b.mgr.SetBeforeStop(fn)
	}
}
