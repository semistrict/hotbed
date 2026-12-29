package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/bench"
	"github.com/semistrict/hotbed/internal/daemonlog"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/guestd"
)

// ErrVMRunning is returned when an operation requires a VM unit to be stopped
// (e.g. preparing or deleting its backing cell) while the VM is still alive.
var ErrVMRunning = errors.New("vm is still running")

// IsEphemeralBuildID reports whether id belongs to a base image provisioning,
// project base build, disk copy, or Falsim rootfs helper VM, which runs on a
// cell of its own rather than a workspace's.
func IsEphemeralBuildID(id string) bool {
	return strings.HasPrefix(id, "base-") || IsProvisioningID(id) || IsCopyID(id) || IsRootfsHelperID(id)
}

// CopyID is the ID of the VM that copies workspace wsID's disk.
func CopyID(wsID string) string { return "copy-" + wsID }

// IsCopyID reports whether id belongs to a VM that copies a workspace's disk.
// One is of no use to a worker but the one that started it: Reconnect leaves
// it to ReconcileOrphans, which says what cells it had.
func IsCopyID(id string) bool { return strings.HasPrefix(id, "copy-") }

// IsRootfsHelperID reports whether id belongs to a short-lived Falsim rootfs
// builder helper VM ("rootfs-*"). Like copy VMs, Reconnect leaves an
// interrupted one to ReconcileOrphans so both its ephemeral root and its
// unregistered target ext4 cell are cleaned up.
func IsRootfsHelperID(id string) bool { return strings.HasPrefix(id, "rootfs-") }

// IsProvisioningID reports whether id belongs to a base image provisioning
// VM: the worker runs its provisioning itself, so one never outlives the
// worker that started it, and Reconnect stops it. A project base build's VM
// is adopted as a workspace's is: its build carries on across the restart,
// and the worker's orphan sweep stops one whose build does not.
func IsProvisioningID(id string) bool {
	return strings.HasPrefix(id, "prov-")
}

// Instance represents one live VM backing a workspace.
type Instance struct {
	ID                string
	UnitName          string
	Dir               string
	CellPath          string
	Disks             []Disk // beside its root cell
	CladefsVMSock     string
	VsockUDS          string
	ConsoleLog        string
	GuestCID          uint32
	Client            *guestd.Client
	StartedAt         time.Time
	MemoryCell        string
	MemoryBackendSock string
	// VCPUs and MemMiB are the size it booted at, as its guest sees it.
	VCPUs            int
	MemMiB           int
	NestedKVM        bool
	DisableNestedKVM bool
	CPUTemplate      string
	// BenchCPUs is the measurement CPUs it booted pinned to, "" for none
	// (LaunchSpec.BenchCPUs).
	BenchCPUs string
	// DisablePauseExits is LaunchSpec's, as it booted.
	DisablePauseExits bool
	// Boot is how long each step of its boot took; zero for a VM
	// reconnected after a worker restart.
	Boot BootTimes

	gitAuth  *gitAuthBridge
	cfAuth   *gitAuthBridge
	progress *gitAuthBridge
	hungScan hungTaskScanner
}

// BootTimes is how long each step of a VM's boot took, from Start's call to
// its guestd answering.
type BootTimes struct {
	// Prepare is its directory and metadata.
	Prepare time.Duration
	// Launch is its VMM's boot (machined's CreateMachine + StartMachine).
	Launch time.Duration
	// Guest is from the process starting to hotbed-guestd answering: the
	// guest kernel's boot, its init, and guestd's start.
	Guest time.Duration
	// HealthChecks is how many times guestd was asked before it answered.
	HealthChecks int
}

// Total is the whole boot.
func (b BootTimes) Total() time.Duration { return b.Prepare + b.Launch + b.Guest }

func (b BootTimes) String() string {
	ms := func(d time.Duration) string { return fmt.Sprintf("%dms", d.Milliseconds()) }
	return fmt.Sprintf("%s: prepare %s, launch %s, guest %s (%d health checks)", ms(b.Total()), ms(b.Prepare), ms(b.Launch), ms(b.Guest), b.HealthChecks)
}

// vmMeta is persisted to <RunDir>/<id>/meta.json so hotbed-worker can reconnect
// to surviving VMs across worker restarts without disrupting them.
type vmMeta struct {
	ID                string    `json:"id"`
	UnitName          string    `json:"unitName"`
	CellPath          string    `json:"cellPath"`
	Disks             []Disk    `json:"disks,omitempty"`
	CladefsVMSock     string    `json:"cladefsVMSock,omitempty"`
	VsockUDS          string    `json:"vsockUDS"`
	ConsoleLog        string    `json:"consoleLog"`
	GuestCID          uint32    `json:"guestCID"`
	StartedAt         time.Time `json:"startedAt"`
	MemoryCell        string    `json:"memoryCell,omitempty"`
	MemoryBackendSock string    `json:"memoryBackendSock,omitempty"`
	VCPUs             int       `json:"vcpus,omitempty"`
	MemMiB            int       `json:"memMiB,omitempty"`
	NestedKVM         bool      `json:"nestedKvm,omitempty"`
	DisableNestedKVM  bool      `json:"disableNestedKvm,omitempty"`
	CPUTemplate       string    `json:"cpuTemplate,omitempty"`
	BenchCPUs         string    `json:"benchCPUs,omitempty"`
	DisablePauseExits bool      `json:"disablePauseExits,omitempty"`
}

const (
	crashedDirName   = "_crashed"
	maxCrashedVMDirs = 50
)

func isReservedRunDirName(name string) bool {
	return name == toolsDirName || name == crashedDirName
}

type stopOp struct {
	done               chan struct{}
	syncFS             bool
	normalizeWorkOwner bool
	repoHeads          []*guestdv1.RepoHead
	err                error
}

// StopOptions configures how Manager.StopWithOptions shuts down a VM.
type StopOptions struct {
	SyncFS             bool
	NormalizeWorkOwner bool
	// Discard skips guest Shutdown/PowerOff and immediately stops the VMM unit.
	// Use only when the VM's underlying storage is about to be deleted
	// (workspace release, failed/cancelled base build) or the VMM process has
	// already exited, so teardown does not flush throwaway dirty pages or wait
	// for guest shutdown. Ignored when SyncFS is true.
	Discard bool
}

// Manager launches, tracks, reconnects, and tears down VMs, which its VMM
// runs. It implements runtime.GuestResolver via ClientFor.
type Manager struct {
	cfg      Config
	vmm      VMM
	dialerFn func(vsockUDS string) guestd.DialFunc

	mu              sync.Mutex
	instances       map[string]*Instance
	nonNestedStarts int
	starting        map[string]int // RAM reserved while booting, in MiB
	reservedMiB     map[string]int // pending worker starts, by guest
	budgetMiB       int
	memoryWaiters   int
	memoryChanged   chan struct{}
	stopping        map[string]*stopOp
	usedCIDs        map[uint32]string
	nextCID         uint32
	beforeStop      func(ctx context.Context, id string)

	listUnitsWarn daemonlog.RepeatLimiter
}

// ManagerOption overrides optional Manager collaborators.
type ManagerOption func(*managerOptions)

type managerOptions struct {
	vmm      VMM
	dialerFn func(vsockUDS string) guestd.DialFunc
}

// WithVMM sets the VMM implementation that runs the manager's VMs (e.g.
// Machined in production, or a fake VMM in tests). Required by NewManager.
func WithVMM(v VMM) ManagerOption {
	return func(o *managerOptions) { o.vmm = v }
}

// WithDialerFactory overrides how a VM's guestd.DialFunc is constructed from its
// vsock UDS path (default: guestd.FirecrackerVsockDialer).
func WithDialerFactory(fn func(vsockUDS string) guestd.DialFunc) ManagerOption {
	return func(o *managerOptions) { o.dialerFn = fn }
}

// NewManager creates a VM manager rooted at cfg.RunDir, running VMs on the
// VMM provided via WithVMM.
func NewManager(cfg Config, opts ...ManagerOption) (*Manager, error) {
	cfg = cfg.Normalized()
	if cfg.RunDir == "" {
		return nil, errors.New("vm: RunDir is required")
	}
	absRunDir, err := filepath.Abs(cfg.RunDir)
	if err != nil {
		return nil, fmt.Errorf("vm: resolve RunDir: %w", err)
	}
	cfg.RunDir = absRunDir
	if err := os.MkdirAll(cfg.RunDir, 0o755); err != nil {
		return nil, fmt.Errorf("vm: create RunDir %s: %w", cfg.RunDir, err)
	}
	o := managerOptions{
		dialerFn: func(uds string) guestd.DialFunc {
			return guestd.FirecrackerVsockDialer(uds)
		},
	}
	for _, opt := range opts {
		opt(&o)
	}
	if o.vmm == nil {
		return nil, errors.New("vm: WithVMM is required (use vm.NewMachined)")
	}
	return &Manager{
		cfg:       cfg,
		vmm:       o.vmm,
		dialerFn:  o.dialerFn,
		instances: map[string]*Instance{},
		starting:  map[string]int{},
		stopping:  map[string]*stopOp{},
		usedCIDs:  map[uint32]string{},
		nextCID:   3, // CID 0,1,2 are reserved (hypervisor, local, host)
	}, nil
}

// unitName is VM id's unit, its name to the VMM.
func unitName(id string) string { return "hotbed-vm-" + id }

// machine is how m names inst's VM to its VMM.
func (inst *Instance) machine() Machine {
	return Machine{ID: inst.ID, Unit: inst.UnitName, Dir: inst.Dir, ConsoleLog: inst.ConsoleLog, CID: inst.GuestCID}
}

// booted is what inst's boot took.
func (inst *Instance) booted() Booted {
	return Booted{
		VsockUDS:          inst.VsockUDS,
		MemoryCell:        inst.MemoryCell,
		MemoryBackendSock: inst.MemoryBackendSock,
		VCPUs:             inst.VCPUs,
		MemMiB:            inst.MemMiB,
		CPUTemplate:       inst.CPUTemplate,
	}
}

func (meta vmMeta) machine(dir string) Machine {
	return Machine{ID: meta.ID, Unit: meta.UnitName, Dir: dir, ConsoleLog: meta.ConsoleLog, CID: meta.GuestCID}
}

func (meta vmMeta) booted() Booted {
	return Booted{
		VsockUDS:          meta.VsockUDS,
		MemoryCell:        meta.MemoryCell,
		MemoryBackendSock: meta.MemoryBackendSock,
		VCPUs:             meta.VCPUs,
		MemMiB:            meta.MemMiB,
		CPUTemplate:       meta.CPUTemplate,
	}
}

// configSnapshot returns a copy of the manager's current Config under lock.
func (m *Manager) configSnapshot() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// Config returns a snapshot of the manager's current VM launch configuration.
func (m *Manager) Config() Config {
	return m.configSnapshot()
}

// UpdateConfig hot-reloads VM launch settings (kernel, guestd, vCPUs, memory,
// disk, DAX, DNS) for all subsequent VM boots without disrupting running VMs.
// Structural manager fields (RunDir, Slice, BenchSlice, DisableNetwork,
// GitAuthHostSock) are preserved when unset in cfg.
func (m *Manager) UpdateConfig(cfg Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg.RunDir = m.cfg.RunDir
	if cfg.Slice == "" {
		cfg.Slice = m.cfg.Slice
	}
	if cfg.BenchSlice == "" {
		cfg.BenchSlice = m.cfg.BenchSlice
	}
	if cfg.GitAuthHostSock == "" {
		cfg.GitAuthHostSock = m.cfg.GitAuthHostSock
	}
	if cfg.CFAuthHostSock == "" {
		cfg.CFAuthHostSock = m.cfg.CFAuthHostSock
	}
	if cfg.ProgressHostSock == "" {
		cfg.ProgressHostSock = m.cfg.ProgressHostSock
	}
	if cfg.CPUTemplate == "" {
		cfg.CPUTemplate = m.cfg.CPUTemplate
	}
	cfg.DisableNetwork = m.cfg.DisableNetwork
	if cfg.BootTimeout <= 0 {
		cfg.BootTimeout = m.cfg.BootTimeout
	}
	if cfg.BootLimit <= 0 {
		cfg.BootLimit = m.cfg.BootLimit
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = m.cfg.ShutdownTimeout
	}
	if cfg.SyncShutdownTimeout <= 0 {
		cfg.SyncShutdownTimeout = m.cfg.SyncShutdownTimeout
	}
	m.cfg = cfg.Normalized()
	m.memoryChangedLocked()
}

// Start boots a VM for spec on the manager's VMM, waits for hotbed-guestd to
// report healthy over its vsock, and registers the live Instance.
func (m *Manager) Start(ctx context.Context, spec LaunchSpec) (*Instance, error) {
	if spec.ID == "" {
		return nil, errors.New("vm: LaunchSpec.ID is required")
	}
	if spec.CellHostPath == "" {
		return nil, errors.New("vm: LaunchSpec.CellHostPath is required")
	}

	m.mu.Lock()
	if err := m.waitForMemoryLocked(ctx, spec.ID, spec.MemMiB); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if _, busy := m.stopping[spec.ID]; busy {
		m.mu.Unlock()
		return nil, fmt.Errorf("vm %s: currently stopping: %w", spec.ID, ErrVMRunning)
	}
	if existing, ok := m.instances[spec.ID]; ok {
		m.mu.Unlock()
		return existing, nil
	}
	if _, busy := m.starting[spec.ID]; busy {
		m.mu.Unlock()
		return nil, fmt.Errorf("vm %s: already starting: %w", spec.ID, ErrVMRunning)
	}
	cfg := m.cfg
	pin, err := m.benchPin(spec, cfg)
	if err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("vm %s: %w", spec.ID, err)
	}
	_, m.starting[spec.ID] = cfg.size(LaunchSpec{MemMiB: spec.MemMiB})
	nested := !spec.DisableNestedKVM && m.vmmRequiresNested(cfg)
	countNonNested := !nested && !spec.DisableNestedKVM
	if countNonNested {
		m.nonNestedStarts++
	}
	cid := m.allocCIDLocked(spec.ID)
	m.mu.Unlock()

	began := time.Now()
	var boot BootTimes
	startedOK := false
	defer func() {
		if !startedOK {
			m.mu.Lock()
			if countNonNested {
				m.nonNestedStarts--
			}
			delete(m.starting, spec.ID)
			m.memoryChangedLocked()
			m.mu.Unlock()
		}
	}()

	mach := Machine{ID: spec.ID, Unit: unitName(spec.ID), Dir: filepath.Join(cfg.RunDir, spec.ID), CID: cid}
	mach.ConsoleLog = filepath.Join(mach.Dir, "console.log")
	if err := os.MkdirAll(mach.Dir, 0o755); err != nil {
		m.releaseCID(spec.ID, cid)
		return nil, fmt.Errorf("vm: create dir %s: %w", mach.Dir, err)
	}
	cleanupOnErr := func(b Booted) {
		m.freeVM(ctx, mach, b)
		m.releaseCID(spec.ID, cid)
		_ = os.RemoveAll(mach.Dir)
	}

	now := time.Now().UTC()
	meta := vmMeta{
		NestedKVM:         nested,
		DisableNestedKVM:  spec.DisableNestedKVM,
		ID:                spec.ID,
		UnitName:          mach.Unit,
		CellPath:          spec.CellHostPath,
		Disks:             spec.Disks,
		CladefsVMSock:     spec.CladefsVMSock,
		ConsoleLog:        mach.ConsoleLog,
		GuestCID:          cid,
		StartedAt:         now,
		BenchCPUs:         spec.BenchCPUs,
		DisablePauseExits: spec.DisablePauseExits,
	}
	// Written before the boot too, so a worker that dies during it leaves
	// the orphan reaper what to stop.
	if err := writeMeta(mach.Dir, meta); err != nil {
		cleanupOnErr(Booted{})
		return nil, fmt.Errorf("vm %s: persist metadata: %w", spec.ID, err)
	}

	launching := time.Now()
	boot.Prepare = launching.Sub(began)
	b, err := m.vmm.Boot(ctx, mach, spec, cfg)
	if err != nil {
		cleanupOnErr(Booted{})
		return nil, err
	}
	launched := time.Now()
	boot.Launch = launched.Sub(launching)
	meta.VsockUDS, meta.MemoryCell, meta.MemoryBackendSock, meta.VCPUs, meta.MemMiB, meta.CPUTemplate =
		b.VsockUDS, b.MemoryCell, b.MemoryBackendSock, b.VCPUs, b.MemMiB, b.CPUTemplate

	// Until the VM is confirmed gone, keep its metadata for the orphan
	// reaper: stop it on any failure from here on.
	stopOnErr := func(err error) (*Instance, error) {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.stopTimeout())
		preSt, _ := m.vmm.Status(stopCtx, mach.Unit)
		stopErr := m.forceStopUnit(stopCtx, mach.Unit)
		cancel()
		if stopErr != nil {
			slog.Error("vm start failed and its VM failed to stop; preserving metadata for orphan reaper",
				"vm", spec.ID, "unit", mach.Unit, "startErr", err, "stopErr", stopErr)
			return nil, fmt.Errorf("vm %s: %w (cleanup stop failed: %v)", spec.ID, err, stopErr)
		}
		if preSt.DiedAbnormally() {
			m.preserveCrashedLogs(spec.ID, mach.Unit, mach.Dir, preSt, "start failed", err)
		}
		cleanupOnErr(b)
		return nil, fmt.Errorf("vm %s: %w", spec.ID, err)
	}
	if err := writeMeta(mach.Dir, meta); err != nil {
		return stopOnErr(fmt.Errorf("persist metadata: %w", err))
	}
	var gaBridge *gitAuthBridge
	if cfg.GitAuthHostSock != "" {
		gaBridge, err = startGitAuthBridge(b.VsockUDS, cfg.GitAuthHostSock, cfg.VMUser)
		if err != nil {
			return stopOnErr(fmt.Errorf("start git-auth bridge: %w", err))
		}
	}
	var cfAuthBridge *gitAuthBridge
	if cfg.CFAuthHostSock != "" {
		cfAuthBridge, err = startCFAuthBridge(b.VsockUDS, cfg.CFAuthHostSock, cfg.VMUser)
		if err != nil {
			if gaBridge != nil {
				_ = gaBridge.Close()
			}
			return stopOnErr(fmt.Errorf("start cf-auth bridge: %w", err))
		}
	}
	var progressBridge *gitAuthBridge
	if cfg.ProgressHostSock != "" {
		progressBridge, err = startProgressBridge(b.VsockUDS, cfg.ProgressHostSock, cfg.VMUser)
		if err != nil {
			if gaBridge != nil {
				_ = gaBridge.Close()
			}
			if cfAuthBridge != nil {
				_ = cfAuthBridge.Close()
			}
			return stopOnErr(fmt.Errorf("start progress bridge: %w", err))
		}
	}

	client := guestd.NewClient(m.dialerFn(b.VsockUDS))
	checks, err := m.waitHealthy(ctx, mach.Unit, mach.ConsoleLog, client)
	boot.Guest, boot.HealthChecks = time.Since(launched), checks
	if err != nil {
		if gaBridge != nil {
			_ = gaBridge.Close()
		}
		if cfAuthBridge != nil {
			_ = cfAuthBridge.Close()
		}
		if progressBridge != nil {
			_ = progressBridge.Close()
		}
		return stopOnErr(err)
	}
	if pin != nil {
		// Its vCPUs run by now: its guest answered.
		if err := pin(ctx, mach.Unit, b.VCPUs); err != nil {
			if gaBridge != nil {
				_ = gaBridge.Close()
			}
			if cfAuthBridge != nil {
				_ = cfAuthBridge.Close()
			}
			if progressBridge != nil {
				_ = progressBridge.Close()
			}
			return stopOnErr(fmt.Errorf("pin its vCPUs to measurement CPUs %s: %w", spec.BenchCPUs, err))
		}
	}

	inst := &Instance{
		NestedKVM:         nested,
		DisableNestedKVM:  spec.DisableNestedKVM,
		ID:                spec.ID,
		UnitName:          mach.Unit,
		Dir:               mach.Dir,
		CellPath:          spec.CellHostPath,
		Disks:             spec.Disks,
		CladefsVMSock:     spec.CladefsVMSock,
		VsockUDS:          b.VsockUDS,
		ConsoleLog:        mach.ConsoleLog,
		GuestCID:          cid,
		Client:            client,
		StartedAt:         now,
		MemoryCell:        b.MemoryCell,
		MemoryBackendSock: b.MemoryBackendSock,
		VCPUs:             b.VCPUs,
		MemMiB:            b.MemMiB,
		CPUTemplate:       b.CPUTemplate,
		BenchCPUs:         spec.BenchCPUs,
		DisablePauseExits: spec.DisablePauseExits,
		Boot:              boot,
		gitAuth:           gaBridge,
		cfAuth:            cfAuthBridge,
		progress:          progressBridge,
	}
	inst.hungScan.init(inst.ConsoleLog, false)
	slog.Info("vm booted", "vm", spec.ID, "vcpus", b.VCPUs, "mem_mib", b.MemMiB, "total", boot.Total(),
		"prepare", boot.Prepare, "launch", boot.Launch, "guest", boot.Guest, "health_checks", boot.HealthChecks)
	m.mu.Lock()
	m.instances[spec.ID] = inst
	if countNonNested {
		m.nonNestedStarts--
	}
	delete(m.starting, spec.ID)
	m.memoryChangedLocked()
	startedOK = true
	m.mu.Unlock()
	return inst, nil
}

// benchPin checks a measurement's VM can boot as spec asks, before
// anything of it starts, and says how to pin its vCPUs once its guest runs:
// nil for a VM that is no measurement's. A measurement's VM is moved into
// cfg.BenchSlice (whose isolation makes it a cpuset partition of spec's CPUs,
// with swap disabled), and each vCPU is pinned to one of them, so the guest's
// CPU i is the same host CPU from run to run.
func (m *Manager) benchPin(spec LaunchSpec, cfg Config) (func(ctx context.Context, unit string, vcpus int) error, error) {
	if spec.BenchCPUs == "" {
		return nil, nil
	}
	cpus, err := bench.ParseCPUs(spec.BenchCPUs)
	if err != nil {
		return nil, err
	}
	if len(cpus) == 0 {
		return nil, fmt.Errorf("measurement CPUs %q name none", spec.BenchCPUs)
	}
	if cfg.BenchSlice == "" {
		return nil, errors.New("a measurement's VM needs the measurement slice, which the VM manager's config names none of")
	}
	if vcpus, _ := cfg.size(spec); vcpus > len(cpus) {
		return nil, fmt.Errorf("a measurement's VM of %d vCPUs is more than its %d measurement CPUs (%s)", vcpus, len(cpus), cpus)
	}
	p, ok := m.vmm.(VCPUPinner)
	if !ok || !p.CanPinVCPUs() {
		return nil, errors.New("its VMM cannot pin vCPUs, which a measurement's VM needs")
	}
	return func(ctx context.Context, unit string, vcpus int) error {
		return p.PinVCPUs(ctx, unit, cfg.BenchSlice, cpus[:vcpus])
	}, nil
}

// waitHealthySchedule returns the per-attempt RPC deadline and inter-probe
// delay for a VM boot that has been waiting for elapsed. Early in boot,
// Firecracker holds host-initiated vsock CONNECTs for ~1s before timing out
// when guestd is not listening yet, so short initial deadlines avoid
// quantizing readiness to 1s steps. Widening progressively across 1.5s–5s
// prevents loaded hosts from repeatedly cancelling a valid first Health RPC
// at 100ms until the 5s mark.
func waitHealthySchedule(elapsed time.Duration) (attemptTimeout, pollInterval time.Duration) {
	switch {
	case elapsed < 1500*time.Millisecond:
		return 150 * time.Millisecond, 20 * time.Millisecond
	case elapsed < 3*time.Second:
		return 300 * time.Millisecond, 30 * time.Millisecond
	case elapsed < 5*time.Second:
		return 600 * time.Millisecond, 50 * time.Millisecond
	default:
		return 2 * time.Second, 100 * time.Millisecond
	}
}

// waitHealthy waits for the guestd of the VM unitName runs to answer, and
// says how many times it asked. A guest still booting writes to its console
// as it goes, slowly on a loaded host (a cold base's boot once took 35 s
// there, past a flat 30 s: issue 39), so it waits as long as the console
// advances, up to BootLimit, and gives up once the console has been silent
// for BootTimeout: a guest that hangs, whose console's last lines say where.
func (m *Manager) waitHealthy(ctx context.Context, unitName, consoleLog string, client *guestd.Client) (int, error) {
	start := time.Now()
	limit := start.Add(m.cfg.BootLimit)
	console := consoleProgress{path: consoleLog, at: start}
	console.advanced(start)
	var lastErr error
	checks := 0
	for {
		if ctx.Err() != nil {
			return checks, ctx.Err()
		}
		attemptTimeout, pollInterval := waitHealthySchedule(time.Since(start))
		hctx, cancel := context.WithTimeout(ctx, attemptTimeout)
		_, err := client.ProbeHealth(hctx)
		cancel()
		checks++
		if err == nil {
			return checks, nil
		}
		lastErr = err

		// Fail fast if the VM already exited.
		if st, serr := m.vmm.Status(ctx, unitName); serr == nil {
			if st.Loaded && st.Exited {
				return checks, formatBootFailure(st.Why(), consoleLog)
			}
			if !st.Loaded {
				return checks, formatBootFailure("VM exited before hotbed-guestd became ready (unit unloaded)", consoleLog)
			}
		}

		now := time.Now()
		console.advanced(now)
		switch {
		case now.After(limit):
			if consoleInFSRecovery(consoleLog) {
				return checks, formatBootFailureErr(fmt.Errorf("%w after %s during filesystem recovery (last err: %v)",
					ErrGuestdBootTimeout, m.cfg.BootLimit, lastErr), consoleLog)
			}
			return checks, formatBootFailureErr(fmt.Errorf("%w after %s, while the guest's console still advanced (last err: %v)",
				ErrGuestdBootTimeout, m.cfg.BootLimit, lastErr), consoleLog)
		case console.silent(now, m.cfg.BootTimeout):
			return checks, formatBootFailureErr(fmt.Errorf("%w: the guest's console has been silent for %s, %s into its boot (last err: %v)",
				ErrGuestdBootTimeout, now.Sub(console.at).Round(time.Second), now.Sub(start).Round(time.Second), lastErr), consoleLog)
		}
		select {
		case <-ctx.Done():
			return checks, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// consoleProgress follows a guest's console log: how much it has written,
// and when it last wrote more.
type consoleProgress struct {
	path string
	size int64
	at   time.Time
}

// advanced notes, at now, whether the console wrote more since it last looked.
func (c *consoleProgress) advanced(now time.Time) {
	st, err := os.Stat(c.path)
	if err != nil {
		return
	}
	if st.Size() != c.size {
		c.size, c.at = st.Size(), now
	}
}

func (c *consoleProgress) silent(now time.Time, timeout time.Duration) bool {
	if now.Sub(c.at) < timeout || consoleInFSRecovery(c.path) {
		return false
	}
	// The tail may include "Ending recovery" written after our size poll.
	// Confirm silence against at least that same console before giving up.
	c.advanced(now)
	return now.Sub(c.at) >= timeout
}

// consoleInFSRecovery reports whether the guest console shows XFS actively
// replaying a dirty journal ("Starting recovery" without a subsequent
// "Ending recovery"). XFS produces no console output during recovery, which
// can exceed BootTimeout (30s) after an ungraceful stop of a busy workspace,
// so waitHealthy lets recovery run up to BootLimit (#17313).
//
// Read a 64 KiB tail rather than 2 KiB: long XFS recoveries trigger Linux's
// hung_task detector (~2-3 KiB stack traces), which otherwise push "Starting
// recovery" out of a 2 KiB tail and cause waitHealthy to kill the VM 30s
// after the trace (#17390).
func consoleInFSRecovery(consoleLog string) bool {
	tail := readTail(consoleLog, 64*1024)
	startIdx := strings.LastIndex(tail, "Starting recovery")
	if startIdx < 0 {
		return false
	}
	return strings.LastIndex(tail, "Ending recovery") < startIdx
}

// ErrGuestdBootTimeout is wrapped by waitForGuestd when a VM fails to bring
// hotbed-guestd up before the boot timeout or limit expires (e.g. a wedged
// guest XFS log recovery). Callers can match it with errors.Is to retire a
// workspace that repeatedly fails to boot.
var ErrGuestdBootTimeout = errors.New("timed out waiting for hotbed-guestd")

func formatBootFailure(base, consoleLog string) error {
	return formatBootFailureErr(errors.New(base), consoleLog)
}

func formatBootFailureErr(base error, consoleLog string) error {
	if tail := readTail(consoleLog, 2048); tail != "" {
		return fmt.Errorf("%w\nconsole tail:\n%s", base, tail)
	}
	return base
}

// Reconnect scans cfg.RunDir for VMs that survived a hotbed-worker
// restart, re-attaches their git-auth vsock bridges and guestd clients, stops
// any provisioning VMs from a prior worker incarnation, and cleans up stale
// directories whose VMs are verified dead.
func (m *Manager) Reconnect(ctx context.Context) (int, error) {
	entries, err := os.ReadDir(m.cfg.RunDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("vm reconnect: read %s: %w", m.cfg.RunDir, err)
	}
	reconnected := 0
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		id := ent.Name()
		if isReservedRunDirName(id) {
			continue
		}
		vmDir := filepath.Join(m.cfg.RunDir, id)
		meta, err := readMeta(vmDir)
		if err != nil {
			// Only remove a corrupt/incomplete dir if its unit is confirmed dead.
			if st, serr := m.vmm.Status(ctx, unitName(id)); serr == nil && !st.Alive() {
				m.freeVM(ctx, Machine{ID: id, Unit: unitName(id), Dir: vmDir}, Booted{})
				_ = os.RemoveAll(vmDir)
			}
			continue
		}
		if IsCopyID(meta.ID) || IsRootfsHelperID(meta.ID) {
			continue
		}
		mach, booted := meta.machine(vmDir), meta.booted()
		st, err := m.vmm.Status(ctx, meta.UnitName)
		if IsProvisioningID(meta.ID) {
			// A provisioning VM belongs to a single worker incarnation.
			if err != nil || st.Alive() {
				stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.stopTimeout())
				stopErr := m.forceStopUnit(stopCtx, meta.UnitName)
				cancel()
				if stopErr != nil {
					slog.Warn("vm reconnect: stop leftover build VM failed; preserving dir for reaper",
						"vm", meta.ID, "unit", meta.UnitName, "err", stopErr)
					continue
				}
			}
			m.freeVM(ctx, mach, booted)
			_ = os.RemoveAll(vmDir)
			slog.Info("vm reconnect: reaped leftover provisioning VM", "vm", meta.ID, "unit", meta.UnitName)
			continue
		}
		if err != nil {
			slog.Warn("vm reconnect: status check failed; preserving dir", "vm", meta.ID, "unit", meta.UnitName, "err", err)
			continue
		}
		if st.Deactivating {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.stopTimeout())
			stopErr := m.forceStopUnit(stopCtx, meta.UnitName)
			cancel()
			if stopErr != nil {
				slog.Warn("vm reconnect: finish stopping deactivating VM failed", "vm", meta.ID, "err", stopErr)
				continue
			}
			m.freeVM(ctx, mach, booted)
			_ = os.RemoveAll(vmDir)
			continue
		}
		if !st.Running {
			if st.DiedAbnormally() {
				m.preserveCrashedLogs(meta.ID, meta.UnitName, vmDir, st, "dead on reconnect", nil)
			}
			m.freeVM(ctx, mach, booted)
			_ = os.RemoveAll(vmDir)
			continue
		}

		var gaBridge *gitAuthBridge
		if m.cfg.GitAuthHostSock != "" {
			if b, berr := startGitAuthBridge(meta.VsockUDS, m.cfg.GitAuthHostSock, m.cfg.VMUser); berr == nil {
				gaBridge = b
			} else {
				slog.Warn("vm reconnect: git-auth bridge failed", "vm", meta.ID, "err", berr)
			}
		}
		var cfAuthBridge *gitAuthBridge
		if m.cfg.CFAuthHostSock != "" {
			if b, berr := startCFAuthBridge(meta.VsockUDS, m.cfg.CFAuthHostSock, m.cfg.VMUser); berr == nil {
				cfAuthBridge = b
			} else {
				slog.Warn("vm reconnect: cf-auth bridge failed", "vm", meta.ID, "err", berr)
			}
		}
		var progressBridge *gitAuthBridge
		if m.cfg.ProgressHostSock != "" {
			if b, berr := startProgressBridge(meta.VsockUDS, m.cfg.ProgressHostSock, m.cfg.VMUser); berr == nil {
				progressBridge = b
			} else {
				slog.Warn("vm reconnect: progress bridge failed", "vm", meta.ID, "err", berr)
			}
		}

		client := guestd.NewClient(m.dialerFn(meta.VsockUDS))
		hctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, herr := client.Health(hctx)
		cancel()
		if herr != nil {
			slog.Warn("vm reconnect: running VM failed health check", "vm", meta.ID, "err", herr)
		}

		inst := &Instance{
			NestedKVM:         meta.NestedKVM,
			DisableNestedKVM:  meta.DisableNestedKVM,
			ID:                meta.ID,
			UnitName:          meta.UnitName,
			Dir:               vmDir,
			CellPath:          meta.CellPath,
			Disks:             meta.Disks,
			CladefsVMSock:     meta.CladefsVMSock,
			VsockUDS:          meta.VsockUDS,
			ConsoleLog:        meta.ConsoleLog,
			GuestCID:          meta.GuestCID,
			Client:            client,
			StartedAt:         meta.StartedAt,
			MemoryCell:        meta.MemoryCell,
			MemoryBackendSock: meta.MemoryBackendSock,
			VCPUs:             meta.VCPUs,
			MemMiB:            meta.MemMiB,
			CPUTemplate:       meta.CPUTemplate,
			BenchCPUs:         meta.BenchCPUs,
			DisablePauseExits: meta.DisablePauseExits,
			gitAuth:           gaBridge,
			cfAuth:            cfAuthBridge,
			progress:          progressBridge,
		}
		inst.hungScan.init(inst.ConsoleLog, true)
		m.mu.Lock()
		m.instances[meta.ID] = inst
		if meta.GuestCID >= 3 {
			m.usedCIDs[meta.GuestCID] = meta.ID
			if meta.GuestCID >= m.nextCID {
				m.nextCID = meta.GuestCID + 1
			}
		}
		m.mu.Unlock()
		m.vmm.Adopt(mach, booted)
		reconnected++
	}
	return reconnected, nil
}

func (m *Manager) stopTimeout() time.Duration {
	cfg := m.configSnapshot()
	return max(cfg.ShutdownTimeout*3, 15*time.Second)
}

func (m *Manager) killWaitTimeout() time.Duration {
	cfg := m.configSnapshot()
	return min(max(cfg.ShutdownTimeout, time.Second), 5*time.Second)
}

// forceStopUnit stops unitName, escalates to the VMM's Kill (SIGKILL) if it
// stays alive or Stop errors, and only returns nil once the VMM's Status
// confirms the unit is no longer alive.
func (m *Manager) forceStopUnit(ctx context.Context, unitName string) error {
	stopErr := m.vmm.Stop(ctx, unitName)
	// When Stop hung until ctx expired (e.g. a wedged DeleteMachine RPC on a
	// panicked macOS machined-vm helper), ctx is already DeadlineExceeded; give
	// Status/Kill/verify a fresh bounded budget so escalation actually runs.
	verifyCtx := ctx
	if verifyCtx.Err() != nil {
		var cancel context.CancelFunc
		verifyCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), m.killWaitTimeout()+2*time.Second)
		defer cancel()
	}
	st, stErr := m.vmm.Status(verifyCtx, unitName)
	if stErr == nil && !st.Alive() {
		return nil
	}

	killErr := m.vmm.Kill(verifyCtx, unitName)
	if !errors.Is(killErr, ErrNoKill) {
		deadline := time.Now().Add(m.killWaitTimeout())
	waitDead:
		for time.Now().Before(deadline) {
			st, stErr = m.vmm.Status(verifyCtx, unitName)
			if stErr == nil && !st.Alive() {
				_ = m.vmm.Stop(verifyCtx, unitName)
				return nil
			}
			select {
			case <-verifyCtx.Done():
				break waitDead
			case <-time.After(25 * time.Millisecond):
			}
		}
		st, stErr = m.vmm.Status(verifyCtx, unitName)
		if stErr == nil && !st.Alive() {
			_ = m.vmm.Stop(verifyCtx, unitName)
			return nil
		}
	}

	if stErr != nil {
		return fmt.Errorf("verify unit %s stopped: %w (stop=%v, kill=%v)", unitName, stErr, stopErr, killErr)
	}
	var detail string
	if d, ok := m.vmm.(*Machined); ok && st.helperPID > 0 {
		if state, _ := d.helperState(st.helperPID); state != "" {
			detail = fmt.Sprintf(" (helper pid=%d process=%s)", st.helperPID, state)
		}
	}
	return fmt.Errorf("unit %s still reported alive after stop/kill%s (stop=%v, kill=%v)", unitName, detail, stopErr, killErr)
}

// Stop gracefully shuts down the VM for id (syncing Fxfs inside the
// guest if syncFS is true), verifies the Firecracker unit actually exited
// (escalating to SIGKILL on failure/timeout), and ONLY THEN cleans up
// tracking, TAP, CID, and inst.Dir. If the unit cannot be confirmed dead,
// metadata and tracking are preserved for retry/reconciliation and an error is
// returned. When syncFS is true, Stop gives guestd SyncShutdownTimeout to flush
// dirty page cache synchronously and returns an error (after still stopping and
// cleaning up Firecracker) if the guest sync could not complete — preventing
// callers from snapshotting a half-flushed cell to R2. Idempotent if not tracked.
func (m *Manager) Stop(ctx context.Context, id string, syncFS bool) error {
	return m.StopWithOptions(ctx, id, StopOptions{SyncFS: syncFS})
}

// StopForCapture stops id's VM with both filesystem sync and /work ownership
// normalization so shared bases captured from workspaces where commands or
// setup steps ran sudo never publish root-owned files under /work (board 16212).
func (m *Manager) StopForCapture(ctx context.Context, id string) error {
	_, err := m.StopForCaptureWithRepos(ctx, id)
	return err
}

// StopForCaptureWithRepos is StopForCapture, also returning the actual git
// HEAD/anchor commits probed under /work by hotbed-guestd before quiesce (#19823).
func (m *Manager) StopForCaptureWithRepos(ctx context.Context, id string) ([]*guestdv1.RepoHead, error) {
	return m.stopWithOptions(ctx, id, StopOptions{SyncFS: true, NormalizeWorkOwner: true})
}

// StopForDiscard immediately terminates id's VM without syncing guest
// filesystems or waiting for a graceful guest power-off. Callers must use this
// only when the VM's underlying cell/volume will be deleted immediately or the
// VMM process has already exited.
func (m *Manager) StopForDiscard(ctx context.Context, id string) error {
	return m.StopWithOptions(ctx, id, StopOptions{Discard: true})
}

func (m *Manager) StopWithOptions(ctx context.Context, id string, opts StopOptions) error {
	_, err := m.stopWithOptions(ctx, id, opts)
	return err
}

// beforeStopTimeout bounds what SetBeforeStop's function may take of a stop.
const beforeStopTimeout = time.Second

// SetBeforeStop has fn called with each VM about to stop, while its guest
// still answers, to read what is lost with it. A VM stopped because its guest
// is wedged is not waited for.
func (m *Manager) SetBeforeStop(fn func(ctx context.Context, id string)) {
	m.mu.Lock()
	m.beforeStop = fn
	m.mu.Unlock()
}

func (m *Manager) stopWithOptions(ctx context.Context, id string, opts StopOptions) (repoHeads []*guestdv1.RepoHead, retErr error) {
	syncFS := opts.SyncFS
	discard := opts.Discard && !syncFS
	m.mu.Lock()
	if op, ok := m.stopping[id]; ok {
		m.mu.Unlock()
		select {
		case <-op.done:
			if op.err != nil {
				return nil, op.err
			}
			if syncFS && !op.syncFS {
				return nil, fmt.Errorf("vm %s: stopped without guest sync by concurrent stop", id)
			}
			if opts.NormalizeWorkOwner && !op.normalizeWorkOwner {
				return nil, fmt.Errorf("vm %s: stopped without /work ownership normalization by concurrent stop", id)
			}
			return op.repoHeads, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	inst, ok := m.instances[id]
	if !ok {
		m.mu.Unlock()
		return nil, nil
	}
	op := &stopOp{done: make(chan struct{}), syncFS: syncFS, normalizeWorkOwner: opts.NormalizeWorkOwner}
	m.stopping[id] = op
	beforeStop := m.beforeStop
	m.mu.Unlock()
	defer func() {
		op.repoHeads = repoHeads
		op.err = retErr
		m.mu.Lock()
		if m.stopping[id] == op {
			delete(m.stopping, id)
		}
		m.mu.Unlock()
		close(op.done)
	}()

	if beforeStop != nil && (syncFS || discard) && inst.Client != nil && ctx.Err() == nil {
		bctx, cancel := context.WithTimeout(ctx, beforeStopTimeout)
		beforeStop(bctx, id)
		cancel()
	}

	var syncErr error
	if syncFS {
		switch {
		case ctx.Err() != nil:
			syncErr = fmt.Errorf("guest sync skipped: %w", ctx.Err())
		case inst.Client == nil:
			syncErr = errors.New("guest sync skipped: no guestd client")
		default:
			rpcTimeout := max(m.cfg.SyncShutdownTimeout, m.cfg.ShutdownTimeout)
			syncStart := time.Now()
			effectiveTimeout := rpcTimeout
			if deadline, ok := ctx.Deadline(); ok {
				if rem := time.Until(deadline); rem < effectiveTimeout {
					effectiveTimeout = max(rem, 0)
				}
			}
			sctx, cancel := context.WithTimeout(ctx, rpcTimeout)
			resp, err := inst.Client.ShutdownWithResponse(sctx, &guestdv1.ShutdownRequest{
				SyncFs:             true,
				StopCommands:       true,
				PowerOff:           true,
				NormalizeWorkOwner: opts.NormalizeWorkOwner,
			})
			if err != nil {
				syncErr = fmt.Errorf("guest shutdown/sync failed: %w", err)
				slog.Error("vm guest sync/shutdown failed before stop",
					"vm", id, "normalizeWorkOwner", opts.NormalizeWorkOwner,
					"timeout", effectiveTimeout, "elapsed", time.Since(syncStart), "err", err)
			} else if resp != nil {
				repoHeads = resp.GetRepoHeads()
			}
			cancel()
		}
	} else if !discard && inst.Client != nil && ctx.Err() == nil {
		sctx, cancel := context.WithTimeout(ctx, m.cfg.ShutdownTimeout)
		_ = inst.Client.Shutdown(sctx, &guestdv1.ShutdownRequest{
			SyncFs:       false,
			StopCommands: true,
			PowerOff:     true,
		})
		cancel()
	}

	if !discard && syncErr == nil && inst.Client != nil && ctx.Err() == nil {
		// Wait briefly for the VM to exit cleanly on its own after PowerOff.
		deadline := time.Now().Add(m.cfg.ShutdownTimeout)
	waitLoop:
		for time.Now().Before(deadline) {
			st, err := m.vmm.Status(ctx, inst.UnitName)
			if err != nil || !st.Alive() {
				break
			}
			select {
			case <-ctx.Done():
				break waitLoop
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

	// Always execute the stop/kill verification on a bounded non-cancelled
	// context so a cancelled caller context never skips stopping Firecracker or
	// strands a zombie VM without metadata.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.stopTimeout())
	defer cancel()

	// Capture exit status before forceStopUnit runs `systemctl reset-failed`,
	// which clears systemd's Result / ExecMainCode / ExecMainStatus fields.
	preSt, _ := m.vmm.Status(stopCtx, inst.UnitName)

	if err := m.forceStopUnit(stopCtx, inst.UnitName); err != nil {
		slog.Error("vm stop failed; preserving instance tracking and metadata",
			"vm", id, "unit", inst.UnitName, "dir", inst.Dir, "err", err)
		return nil, fmt.Errorf("vm %s: stop failed: %w", id, err)
	}

	if preSt.DiedAbnormally() || syncErr != nil {
		m.preserveCrashedLogs(id, inst.UnitName, inst.Dir, preSt, "stop", syncErr)
	}

	m.mu.Lock()
	if cur := m.instances[id]; cur == inst {
		delete(m.instances, id)
		m.memoryChangedLocked()
	}
	m.mu.Unlock()

	if inst.gitAuth != nil {
		_ = inst.gitAuth.Close()
	}
	if inst.cfAuth != nil {
		_ = inst.cfAuth.Close()
	}
	if inst.progress != nil {
		_ = inst.progress.Close()
	}
	m.freeVM(ctx, inst.machine(), inst.booted())
	m.releaseCID(inst.ID, inst.GuestCID)
	_ = os.RemoveAll(inst.Dir)
	if syncErr != nil {
		return nil, fmt.Errorf("vm %s: %w", id, syncErr)
	}
	return repoHeads, nil
}

// freeVM releases driver resources (such as ephemeral cladefs memory cells)
// with a fresh, uncancelled deleteMemCellTimeout budget so a slow VM stop or
// cancelled caller context never starves cell cleanup.
func (m *Manager) freeVM(ctx context.Context, mach Machine, b Booted) {
	freeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteMemCellTimeout)
	defer cancel()
	m.vmm.Free(freeCtx, mach, b)
}

// EnsureNotRunning verifies no live VM or in-flight launch or stop holds
// id. If a tracked instance already exited, its stale state is cleaned up.
func (m *Manager) EnsureNotRunning(ctx context.Context, id string) error {
	m.mu.Lock()
	_, starting := m.starting[id]
	_, stopping := m.stopping[id]
	tracked := m.instances[id] != nil
	m.mu.Unlock()
	if starting {
		return fmt.Errorf("vm %s is currently starting: %w", id, ErrVMRunning)
	}
	if stopping {
		return fmt.Errorf("vm %s is currently stopping: %w", id, ErrVMRunning)
	}
	unit := unitName(id)
	if st, err := m.vmm.Status(ctx, unit); err == nil && st.Alive() {
		return fmt.Errorf("vm %s (%s): %w", id, unit, ErrVMRunning)
	}
	if tracked {
		return m.StopForDiscard(ctx, id)
	}
	return nil
}

// ReapedVM is an orphan ReconcileOrphans stopped, and the cells it had: its
// root's path is empty when unknown.
type ReapedVM struct {
	ID       string
	CellPath string
	Disks    []Disk
}

// ReconcileOrphans discovers every hotbed-vm-* unit its VMM runs, every
// tracked instance, and every RunDir entry not in ownedIDs (or currently
// starting), force-stops it, releases its TAP (even when RunDir/meta.json was
// already deleted), removes its RunDir, and sweeps orphaned TAPs on the bridge.
func (m *Manager) ReconcileOrphans(ctx context.Context, ownedIDs map[string]bool) (reaped []ReapedVM) {
	cfg := m.configSnapshot()
	candidates := map[string]struct{}{}

	var listedAny, listFailed bool
	for _, slice := range []string{cfg.Slice, cfg.BenchSlice} {
		if slice == "" {
			continue
		}
		units, err := m.vmm.List(ctx, slice)
		if err != nil {
			listFailed = true
			if ctx.Err() == nil {
				m.listUnitsWarn.Warn("vm reconcile orphans: list units failed", err, "slice", slice)
			}
			continue
		}
		listedAny = true
		for _, u := range units {
			if id, ok := strings.CutPrefix(u, "hotbed-vm-"); ok && id != "" {
				candidates[id] = struct{}{}
			}
		}
	}
	if listedAny && !listFailed {
		m.listUnitsWarn.Recover("vm reconcile orphans: list units recovered")
	}

	m.mu.Lock()
	for id := range m.instances {
		candidates[id] = struct{}{}
	}
	m.mu.Unlock()

	if entries, err := os.ReadDir(cfg.RunDir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() && ent.Name() != "" && !isReservedRunDirName(ent.Name()) {
				candidates[ent.Name()] = struct{}{}
			}
		}
	}

	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	stillAlive := map[string]bool{}
	for _, id := range ids {
		if ownedIDs[id] {
			continue
		}
		m.mu.Lock()
		if _, starting := m.starting[id]; starting {
			m.mu.Unlock()
			continue
		}
		if _, stopping := m.stopping[id]; stopping {
			m.mu.Unlock()
			continue
		}
		inst := m.instances[id]
		m.mu.Unlock()

		vmDir := filepath.Join(cfg.RunDir, id)
		meta, metaErr := readMeta(vmDir)
		gone := ReapedVM{ID: id}
		if inst != nil && inst.CellPath != "" {
			gone.CellPath, gone.Disks = inst.CellPath, inst.Disks
		} else if metaErr == nil {
			gone.CellPath, gone.Disks = meta.CellPath, meta.Disks
		}

		if inst != nil {
			if err := m.Stop(ctx, id, false); err != nil {
				slog.Warn("reap tracked orphan VM failed", "vm", id, "err", err)
				stillAlive[id] = true
				continue
			}
		} else {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.stopTimeout())
			preSt, _ := m.vmm.Status(stopCtx, unitName(id))
			err := m.forceStopUnit(stopCtx, unitName(id))
			if err != nil {
				cancel()
				slog.Warn("reap untracked orphan VM failed", "vm", id, "unit", unitName(id), "err", err)
				stillAlive[id] = true
				continue
			}
			if preSt.DiedAbnormally() {
				m.preserveCrashedLogs(id, unitName(id), vmDir, preSt, "orphan reap", nil)
			}
			var booted Booted
			if metaErr == nil {
				booted = meta.booted()
			}
			cancel()
			m.freeVM(ctx, Machine{ID: id, Unit: unitName(id), Dir: vmDir}, booted)
			_ = os.RemoveAll(vmDir)
		}

		reaped = append(reaped, gone)
		slog.Info("reaped orphan VM", "vm", id, "unit", unitName(id))
	}

	liveIDs := make(map[string]bool, len(ownedIDs)+len(stillAlive))
	for id := range ownedIDs {
		liveIDs[id] = true
	}
	for id := range stillAlive {
		liveIDs[id] = true
	}
	m.mu.Lock()
	for id := range m.instances {
		liveIDs[id] = true
	}
	for id := range m.starting {
		liveIDs[id] = true
	}
	for id := range m.stopping {
		liveIDs[id] = true
	}
	m.mu.Unlock()
	m.vmm.Sweep(ctx, liveIDs)
	return reaped
}

// SetGitAuthHostSock sets the host Unix socket path for git-auth vsock
// bridging (port 5002) for subsequently launched VMs, and attaches bridges to
// any already-running VMs (such as VMs reconnected before git-auth started).
func (m *Manager) SetGitAuthHostSock(sock string) {
	m.mu.Lock()
	m.cfg.GitAuthHostSock = sock
	vmUser := m.cfg.VMUser
	var attach []*Instance
	if sock != "" {
		for _, inst := range m.instances {
			if inst != nil && inst.gitAuth == nil && inst.VsockUDS != "" {
				attach = append(attach, inst)
			}
		}
	}
	m.mu.Unlock()
	for _, inst := range attach {
		b, err := startGitAuthBridge(inst.VsockUDS, sock, vmUser)
		if err != nil {
			slog.Warn("vm attach git-auth bridge failed", "vm", inst.ID, "err", err)
			continue
		}
		m.mu.Lock()
		if cur := m.instances[inst.ID]; cur == inst && cur.gitAuth == nil {
			cur.gitAuth = b
		} else {
			_ = b.Close()
		}
		m.mu.Unlock()
	}
}

// SetCFAuthHostSock sets the host Unix socket path for Cloudflare API proxy
// vsock bridging (port 5005) for subsequently launched VMs, and attaches
// bridges to any already-running VMs (such as VMs reconnected during a worker
// upgrade before cf-auth started).
func (m *Manager) SetCFAuthHostSock(sock string) {
	m.mu.Lock()
	m.cfg.CFAuthHostSock = sock
	vmUser := m.cfg.VMUser
	var attach []*Instance
	if sock != "" {
		for _, inst := range m.instances {
			if inst != nil && inst.cfAuth == nil && inst.VsockUDS != "" {
				attach = append(attach, inst)
			}
		}
	}
	m.mu.Unlock()
	for _, inst := range attach {
		b, err := startCFAuthBridge(inst.VsockUDS, sock, vmUser)
		if err != nil {
			slog.Warn("vm attach cf-auth bridge failed", "vm", inst.ID, "err", err)
			continue
		}
		m.mu.Lock()
		if cur := m.instances[inst.ID]; cur == inst && cur.cfAuth == nil {
			cur.cfAuth = b
		} else {
			_ = b.Close()
		}
		m.mu.Unlock()
	}
}

// SetProgressHostSock sets the host Unix socket path for command progress
// vsock bridging (port 5006) for subsequently launched VMs, and attaches
// bridges to any already-running VMs (such as VMs reconnected during a worker
// upgrade before cmdprogress started).
func (m *Manager) SetProgressHostSock(sock string) {
	m.mu.Lock()
	m.cfg.ProgressHostSock = sock
	vmUser := m.cfg.VMUser
	var attach []*Instance
	if sock != "" {
		for _, inst := range m.instances {
			if inst != nil && inst.progress == nil && inst.VsockUDS != "" {
				attach = append(attach, inst)
			}
		}
	}
	m.mu.Unlock()
	for _, inst := range attach {
		b, err := startProgressBridge(inst.VsockUDS, sock, vmUser)
		if err != nil {
			slog.Warn("vm attach progress bridge failed", "vm", inst.ID, "err", err)
			continue
		}
		m.mu.Lock()
		if cur := m.instances[inst.ID]; cur == inst && cur.progress == nil {
			cur.progress = b
		} else {
			_ = b.Close()
		}
		m.mu.Unlock()
	}
}

// Get returns the live Instance for id, or nil if none is running.
func (m *Manager) Get(id string) *Instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.instances[id]
}

// ClientFor implements runtime.GuestResolver.
func (m *Manager) ClientFor(workspaceID string) (*guestd.Client, error) {
	m.mu.Lock()
	inst, ok := m.instances[workspaceID]
	m.mu.Unlock()
	if !ok || inst.Client == nil {
		return nil, fmt.Errorf("vm: no running VM for workspace %s", workspaceID)
	}
	return inst.Client, nil
}

// StopVM implements runtime.GuestResolver.
func (m *Manager) StopVM(ctx context.Context, workspaceID string) error {
	return m.Stop(ctx, workspaceID, true)
}

// Status reports the status of id's VM, as its VMM has it.
func (m *Manager) Status(ctx context.Context, id string) (ProcessStatus, error) {
	m.mu.Lock()
	inst, ok := m.instances[id]
	m.mu.Unlock()
	if !ok {
		return ProcessStatus{}, nil
	}
	return m.vmm.Status(ctx, inst.UnitName)
}

// List returns IDs of all tracked running VMs.
func (m *Manager) List() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.instances))
	for id := range m.instances {
		ids = append(ids, id)
	}
	return ids
}

func (m *Manager) allocCIDLocked(id string) uint32 {
	for {
		cid := m.nextCID
		m.nextCID++
		if m.nextCID < 3 {
			m.nextCID = 3
		}
		if _, used := m.usedCIDs[cid]; !used {
			m.usedCIDs[cid] = id
			return cid
		}
	}
}

func (m *Manager) releaseCID(id string, cid uint32) {
	if cid < 3 {
		return
	}
	m.mu.Lock()
	if m.usedCIDs[cid] == id {
		delete(m.usedCIDs, cid)
	}
	m.mu.Unlock()
}

func writeMeta(vmDir string, meta vmMeta) error {
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(vmDir, "meta.json.tmp")
	dst := filepath.Join(vmDir, "meta.json")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func readMeta(vmDir string) (vmMeta, error) {
	b, err := os.ReadFile(filepath.Join(vmDir, "meta.json"))
	if err != nil {
		return vmMeta{}, err
	}
	var meta vmMeta
	if err := json.Unmarshal(b, &meta); err != nil {
		return vmMeta{}, err
	}
	if meta.ID == "" || meta.UnitName == "" {
		return vmMeta{}, errors.New("incomplete vm metadata")
	}
	return meta, nil
}

func readTail(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return ""
	}
	start := st.Size() - maxBytes
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(f, maxBytes))
	return strings.TrimSpace(string(b))
}

type crashedVMRecord struct {
	VMID       string        `json:"vmId"`
	UnitName   string        `json:"unitName"`
	CapturedAt time.Time     `json:"capturedAt"`
	Why        string        `json:"why"`
	SyncErr    string        `json:"syncErr,omitempty"`
	Status     ProcessStatus `json:"status"`
}

// preserveCrashedLogs copies its VMM's log (Firecracker's), console output, and metadata
// from vmDir into <RunDir>/_crashed/<timestamp>-<id>/ before vmDir is removed,
// keeping at most maxCrashedVMDirs entries.
func (m *Manager) preserveCrashedLogs(id, unitName, vmDir string, st ProcessStatus, why string, syncErr error) string {
	cfg := m.configSnapshot()
	if cfg.RunDir == "" {
		return ""
	}
	crashRoot := filepath.Join(cfg.RunDir, crashedDirName)
	now := time.Now().UTC()
	dstDir := filepath.Join(crashRoot, fmt.Sprintf("%s-%s", now.Format("20060102T150405.000Z"), id))
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		slog.Warn("preserve crashed VM logs: mkdir failed", "vm", id, "dir", dstDir, "err", err)
		return ""
	}

	for _, name := range []string{"firecracker.log", "console.log", "vm.json", "meta.json"} {
		_ = copyCrashFile(filepath.Join(vmDir, name), filepath.Join(dstDir, name))
	}

	rec := crashedVMRecord{
		VMID:       id,
		UnitName:   unitName,
		CapturedAt: now,
		Why:        why,
		Status:     st,
	}
	if syncErr != nil {
		rec.SyncErr = syncErr.Error()
	}
	if b, err := json.MarshalIndent(rec, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(dstDir, "exit.json"), b, 0o644)
	}

	pruneCrashedDirs(crashRoot, maxCrashedVMDirs)
	slog.Warn("preserved crashed VM logs",
		"vm", id, "unit", unitName, "dir", dstDir, "why", why,
		"signal", st.Signal, "exitCode", st.ExitCode, "result", st.Result, "oomKilled", st.OOMKilled)
	return dstDir
}

func copyCrashFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(out, in)
	closeErr := out.Close()
	if cpErr != nil {
		return cpErr
	}
	return closeErr
}

func pruneCrashedDirs(crashRoot string, keep int) {
	if keep <= 0 {
		return
	}
	entries, err := os.ReadDir(crashRoot)
	if err != nil || len(entries) <= keep {
		return
	}
	names := make([]string, 0, len(entries))
	for _, ent := range entries {
		if ent.IsDir() {
			names = append(names, ent.Name())
		}
	}
	slices.Sort(names)
	if len(names) <= keep {
		return
	}
	for _, old := range names[:len(names)-keep] {
		_ = os.RemoveAll(filepath.Join(crashRoot, old))
	}
}

// DrainProgress runs after the worker's progress HTTP server shuts down.
func (m *Manager) DrainProgress(ctx context.Context) error {
	m.mu.Lock()
	var bridges []*gitAuthBridge
	for _, inst := range m.instances {
		if inst != nil && inst.progress != nil {
			bridges = append(bridges, inst.progress)
		}
	}
	m.mu.Unlock()
	for _, b := range bridges {
		_ = b.Close()
	}
	if len(bridges) == 0 {
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, b := range bridges {
			b.responses.Wait()
		}
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close releases background VMM resources (such as active machined console
// stream goroutines) without stopping surviving VMs.
func (m *Manager) Close() error {
	if c, ok := m.vmm.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
