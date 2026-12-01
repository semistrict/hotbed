package vm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/semistrict/hotbed/internal/guestd"
)

// ErrLiveMigrationUnsupported is returned when a VMM or memory backend cannot
// live-migrate a running VM.
var ErrLiveMigrationUnsupported = errors.New("vm: live migration is not supported by this VMM")

func (f *firecrackerVMM) SupportsLiveMigration(cfg Config) bool {
	if f.memCells == nil {
		return false
	}
	if _, ok := f.memCells.(MemoryCellMigrator); !ok {
		return false
	}
	caps := f.capabilities(cfg.FirecrackerBin)
	// When FirecrackerBin is absent (e.g. unit tests with a fake launcher),
	// allow migration if a MemoryCellMigrator was wired; on real binaries,
	// require the cladefs Mappings backend.
	if _, err := os.Stat(cfg.FirecrackerBin); err == nil {
		return caps.memMode == fcMemBackend
	}
	return true
}

func (f *firecrackerVMM) PreCopySnapshot(ctx context.Context, m Machine, b Booted) (PersistedMemory, error) {
	if b.APISock == "" {
		return PersistedMemory{}, fmt.Errorf("vm %s: Firecracker API socket is unavailable (VM predates --api-sock; restart VM to enable live migration)", m.ID)
	}
	api := newFCAPIClient(b.APISock)
	if err := api.PauseVM(ctx); err != nil {
		return PersistedMemory{}, fmt.Errorf("vm %s: pause for pre-copy: %w", m.ID, err)
	}
	snapPath := filepath.Join(m.Dir, "precopy.state")
	_ = os.Remove(snapPath)
	mem, snapErr := api.CreateMigrationSnapshot(ctx, snapPath)
	_ = os.Remove(snapPath)
	resumeErr := api.ResumeVM(context.WithoutCancel(ctx))
	if snapErr != nil {
		if resumeErr != nil {
			slog.Error("resume VM after failed pre-copy snapshot", "vm", m.ID, "err", resumeErr)
		}
		return PersistedMemory{}, fmt.Errorf("vm %s: pre-copy snapshot: %w", m.ID, snapErr)
	}
	if resumeErr != nil {
		return PersistedMemory{}, fmt.Errorf("vm %s: resume after pre-copy snapshot: %w", m.ID, resumeErr)
	}
	return mem, nil
}

func (f *firecrackerVMM) FreezeForMigration(ctx context.Context, m Machine, b Booted) (FrozenVMState, error) {
	if b.APISock == "" {
		return FrozenVMState{}, fmt.Errorf("vm %s: Firecracker API socket is unavailable (VM predates --api-sock; restart VM to enable live migration)", m.ID)
	}
	api := newFCAPIClient(b.APISock)
	if err := api.PauseVM(ctx); err != nil {
		return FrozenVMState{}, fmt.Errorf("vm %s: pause for migration: %w", m.ID, err)
	}
	snapPath := filepath.Join(m.Dir, "migrate.state")
	_ = os.Remove(snapPath)
	mem, err := api.CreateMigrationSnapshot(ctx, snapPath)
	if err != nil {
		_ = os.Remove(snapPath)
		if rerr := api.ResumeVM(context.WithoutCancel(ctx)); rerr != nil {
			slog.Error("resume VM after failed migration snapshot", "vm", m.ID, "err", rerr)
		}
		return FrozenVMState{}, fmt.Errorf("vm %s: migration snapshot: %w", m.ID, err)
	}
	stateBytes, err := os.ReadFile(snapPath)
	_ = os.Remove(snapPath)
	if err != nil {
		if rerr := api.ResumeVM(context.WithoutCancel(ctx)); rerr != nil {
			slog.Error("resume VM after reading migration state failed", "vm", m.ID, "err", rerr)
		}
		return FrozenVMState{}, fmt.Errorf("vm %s: read migration snapshot state: %w", m.ID, err)
	}
	if err := api.ReleaseCladefs(ctx, "rootfs"); err != nil {
		if rerr := api.ResumeVM(context.WithoutCancel(ctx)); rerr != nil {
			slog.Error("resume VM after ReleaseCladefs failed", "vm", m.ID, "err", rerr)
		}
		return FrozenVMState{}, fmt.Errorf("vm %s: release rootfs cell on paused VM: %w", m.ID, err)
	}
	return FrozenVMState{VMStateBytes: stateBytes, Memory: mem}, nil
}

func (f *firecrackerVMM) AbortFrozenMigration(ctx context.Context, m Machine, b Booted) error {
	if b.APISock == "" {
		return fmt.Errorf("vm %s: no Firecracker API socket", m.ID)
	}
	api := newFCAPIClient(b.APISock)
	if err := api.ReopenCladefs(ctx, "rootfs"); err != nil {
		return fmt.Errorf("vm %s: reopen rootfs cell on abort: %w", m.ID, err)
	}
	if err := api.ResumeVM(ctx); err != nil {
		return fmt.Errorf("vm %s: resume VM on abort: %w", m.ID, err)
	}
	return nil
}

func (f *firecrackerVMM) RestoreMigrated(ctx context.Context, m Machine, spec RestoreSpec, cfg Config) (Booted, error) {
	if spec.CladefsVMSock == "" {
		return Booted{}, fmt.Errorf("vm %s: RestoreSpec.CladefsVMSock is required", m.ID)
	}
	if len(spec.VMStateBytes) == 0 {
		return Booted{}, fmt.Errorf("vm %s: RestoreSpec.VMStateBytes is empty", m.ID)
	}
	memMig, ok := f.memCells.(MemoryCellMigrator)
	if !ok {
		return Booted{}, fmt.Errorf("vm %s: %w (no MemoryCellMigrator)", m.ID, ErrLiveMigrationUnsupported)
	}

	_ = chownSockForUser(m.Dir, cfg.VMUser)
	_ = os.Chmod(m.Dir, 0o755)

	b := Booted{
		VsockUDS:       filepath.Join(m.Dir, "vsock.sock"),
		APISock:        filepath.Join(m.Dir, "api.sock"),
		FirecrackerLog: filepath.Join(m.Dir, "firecracker.log"),
		VCPUs:          spec.VCPUs,
		MemMiB:         spec.MemMiB,
		CPUTemplate:    spec.CPUTemplate,
	}
	_ = os.Remove(b.VsockUDS)
	_ = os.Remove(b.APISock)
	caps := f.capabilities(cfg.FirecrackerBin)
	if caps.extentStream {
		_ = os.Remove(fmt.Sprintf("%s_%d", b.VsockUDS, CladefsExtentStreamPort))
	}

	var memSock string
	freeResources := func() {
		if f.net != nil && b.Net.TAPName != "" {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			f.net.ReleaseTAP(cctx, b.Net)
			cancel()
		}
		if memSock != "" {
			if c, err := net.DialTimeout("unix", memSock, 500*time.Millisecond); err == nil {
				_ = c.Close()
			}
			_ = os.Remove(memSock)
		}
		if b.MemoryCell != "" {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			f.deleteMemoryCell(cctx, m.ID, b.MemoryCell)
			cancel()
		}
	}

	if !cfg.DisableNetwork && !spec.DisableNet && f.net != nil {
		var err error
		b.Net, err = f.net.AllocTAPWithPreferredIP(ctx, m.ID, spec.PreferredNet.GuestIP, spec.PreferredNet.GuestMAC)
		if err != nil {
			return Booted{}, fmt.Errorf("vm %s: alloc network for restore: %w", m.ID, err)
		}
	}

	memCell, err := memMig.ForkMemoryVersion(ctx, spec.MemTenant, spec.MemCell, spec.MemVersion)
	if err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: fork memory version %d/%d@%d: %w", m.ID, spec.MemTenant, spec.MemCell, spec.MemVersion, err)
	}
	b.MemoryCell = memCell

	sockPath := memoryBackendSocketPath(spec.CladefsVMSock, m.ID)
	_ = os.Remove(sockPath)
	if err := memMig.ServeMemoryCell(ctx, memCell, sockPath, memoryBackendConnectDeadline); err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: serve forked memory cell %s: %w", m.ID, memCell, err)
	}
	memSock = sockPath

	statePath := filepath.Join(m.Dir, "restore.state")
	if err := os.WriteFile(statePath, spec.VMStateBytes, 0o644); err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: write restore state: %w", m.ID, err)
	}
	_ = chownSockForUser(statePath, cfg.VMUser)

	for _, logPath := range []string{m.ConsoleLog, b.FirecrackerLog} {
		if logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			_ = logF.Close()
			_ = chownSockForUser(logPath, cfg.VMUser)
		}
	}

	if err := f.launcher.Start(ctx, ProcessSpec{
		Name:   m.Unit,
		Slice:  cfg.Slice,
		User:   cfg.VMUser,
		Binary: cfg.FirecrackerBin,
		Args: []string{
			"--id", m.ID,
			"--enable-pci",
			"--api-sock", b.APISock,
			"--log-path", b.FirecrackerLog,
			"--level", "Info",
			"--show-level",
			"--show-log-origin",
		},
		ConsoleLog: m.ConsoleLog,
	}); err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: launch firecracker for restore: %w", m.ID, err)
	}

	stopLaunched := func(cause error) (Booted, error) {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_ = f.Stop(sctx, m.Unit)
		_ = f.Kill(sctx, m.Unit)
		cancel()
		freeResources()
		return Booted{}, cause
	}

	api := newFCAPIClient(b.APISock)
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = api.WaitReady(waitCtx)
	cancel()
	if err != nil {
		return stopLaunched(fmt.Errorf("vm %s: firecracker API ready: %w", m.ID, err))
	}

	cladefsOvr := fcCladefsOverride{
		ID:             "rootfs",
		PathOnHost:     spec.CellHostPath,
		CladefsdSocket: spec.CladefsVMSock,
	}
	if caps.extentStream && b.VsockUDS != "" {
		cladefsOvr.Stream = &fcCladefsStream{
			Port:     CladefsExtentStreamPort,
			Listener: fmt.Sprintf("%s_%d", b.VsockUDS, CladefsExtentStreamPort),
		}
	}
	loadReq := fcLoadSnapshotRequest{
		SnapshotPath:     statePath,
		MemBackend:       fcMemoryBackend{BackendType: "Mappings", BackendPath: memSock},
		ResumeVM:         true,
		ClockRealtime:    true,
		VsockOverride:    &fcVsockOverride{UDSPath: b.VsockUDS},
		CladefsOverrides: []fcCladefsOverride{cladefsOvr},
	}
	if b.Net.TAPName != "" {
		loadReq.NetworkOverrides = []fcNetworkOverride{{
			IfaceID:     "eth0",
			HostDevName: b.Net.TAPName,
		}}
	}
	if err := api.LoadSnapshot(ctx, loadReq); err != nil {
		return stopLaunched(fmt.Errorf("vm %s: load snapshot: %w", m.ID, err))
	}
	_ = os.Remove(statePath)
	return b, nil
}

// SupportsLiveMigration reports whether this manager's VMM supports live VM migration.
func (m *Manager) SupportsLiveMigration() bool {
	lm, ok := m.vmm.(LiveMigrator)
	if !ok {
		return false
	}
	return lm.SupportsLiveMigration(m.configSnapshot())
}

// CPUTemplate returns the configured static Firecracker CPU template for new boots.
func (m *Manager) CPUTemplate() string {
	return m.configSnapshot().CPUTemplate
}

func (m *Manager) liveMigrator() (LiveMigrator, error) {
	lm, ok := m.vmm.(LiveMigrator)
	if !ok {
		return nil, ErrLiveMigrationUnsupported
	}
	if !lm.SupportsLiveMigration(m.configSnapshot()) {
		return nil, ErrLiveMigrationUnsupported
	}
	return lm, nil
}

// PromoteMemoryCell promotes VM id's ephemeral memory cell to bucket-backed so
// subsequent migration snapshots create bucket versions for cross-node restore.
func (m *Manager) PromoteMemoryCell(ctx context.Context, id string, token uint64) error {
	inst := m.Get(id)
	if inst == nil {
		return fmt.Errorf("vm %s: not running", id)
	}
	if inst.MemoryCell == "" {
		return fmt.Errorf("vm %s: has no cladefs memory cell", id)
	}
	fc, ok := m.vmm.(*firecrackerVMM)
	if !ok {
		return ErrLiveMigrationUnsupported
	}
	mig, ok := fc.memCells.(MemoryCellMigrator)
	if !ok {
		return ErrLiveMigrationUnsupported
	}
	return mig.PromoteMemoryCell(ctx, inst.MemoryCell, token)
}

// SyncMemoryCell waits until all commits of VM id's memory cell are uploaded to
// the shared bucket.
func (m *Manager) SyncMemoryCell(ctx context.Context, id string) error {
	inst := m.Get(id)
	if inst == nil {
		return fmt.Errorf("vm %s: not running", id)
	}
	if inst.MemoryCell == "" {
		return fmt.Errorf("vm %s: has no cladefs memory cell", id)
	}
	fc, ok := m.vmm.(*firecrackerVMM)
	if !ok {
		return ErrLiveMigrationUnsupported
	}
	mig, ok := fc.memCells.(MemoryCellMigrator)
	if !ok {
		return ErrLiveMigrationUnsupported
	}
	return mig.SyncMemoryCell(ctx, inst.MemoryCell)
}

// PreCopySnapshot takes a brief pre-copy memory snapshot of running VM id and
// resumes it immediately so the bulk of RAM can upload while the guest keeps
// running.
func (m *Manager) PreCopySnapshot(ctx context.Context, id string) (PersistedMemory, error) {
	lm, err := m.liveMigrator()
	if err != nil {
		return PersistedMemory{}, err
	}
	inst := m.Get(id)
	if inst == nil {
		return PersistedMemory{}, fmt.Errorf("vm %s: not running", id)
	}
	return lm.PreCopySnapshot(ctx, inst.machine(), inst.booted())
}

// FreezeForMigration pauses VM id, captures its final migration snapshot and
// memory version, and releases its rootfs cell while keeping the VM paused so
// AbortFrozenMigration can resume it cleanly if the target fails.
func (m *Manager) FreezeForMigration(ctx context.Context, id string) (FrozenVMState, *Instance, error) {
	lm, err := m.liveMigrator()
	if err != nil {
		return FrozenVMState{}, nil, err
	}
	inst := m.Get(id)
	if inst == nil {
		return FrozenVMState{}, nil, fmt.Errorf("vm %s: not running", id)
	}
	frozen, err := lm.FreezeForMigration(ctx, inst.machine(), inst.booted())
	if err != nil {
		return FrozenVMState{}, nil, err
	}
	return frozen, inst, nil
}

// AbortFrozenMigration reopens VM id's rootfs cell and resumes the paused VM on
// the source host after a failed migration attempt.
func (m *Manager) AbortFrozenMigration(ctx context.Context, id string) error {
	lm, err := m.liveMigrator()
	if err != nil {
		return err
	}
	inst := m.Get(id)
	if inst == nil {
		return fmt.Errorf("vm %s: not running", id)
	}
	return lm.AbortFrozenMigration(ctx, inst.machine(), inst.booted())
}

// KillMigratedVM tears down the paused source VM after the target has resumed
// it, freeing its TAP/sockets and deleting its temporary source memory cell.
func (m *Manager) KillMigratedVM(ctx context.Context, id string) error {
	m.mu.Lock()
	inst := m.instances[id]
	delete(m.instances, id)
	if inst != nil {
		delete(m.usedCIDs, inst.GuestCID)
	}
	m.mu.Unlock()
	if inst == nil {
		return nil
	}
	if inst.gitAuth != nil {
		_ = inst.gitAuth.Close()
	}
	stopCtx, cancel := context.WithTimeout(ctx, m.stopTimeout())
	err := m.forceStopUnit(stopCtx, inst.UnitName)
	cancel()
	if err != nil {
		return err
	}
	freeCtx, freeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	m.vmm.Free(freeCtx, inst.machine(), inst.booted())
	freeCancel()
	_ = os.RemoveAll(inst.Dir)
	return nil
}

// RestoreMigratedVM launches and resumes a live-migrated VM on this target
// host, registers its live Instance, waits for hotbed-guestd health over the
// new vsock, and reconfigures guest eth0 if the preferred IP collided locally.
func (m *Manager) RestoreMigratedVM(ctx context.Context, spec RestoreSpec) (*Instance, error) {
	if spec.ID == "" {
		return nil, errors.New("vm: RestoreSpec.ID is required")
	}
	if spec.CellHostPath == "" {
		return nil, errors.New("vm: RestoreSpec.CellHostPath is required")
	}
	lm, err := m.liveMigrator()
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if _, busy := m.stopping[spec.ID]; busy {
		m.mu.Unlock()
		return nil, fmt.Errorf("vm %s: currently stopping: %w", spec.ID, ErrVMRunning)
	}
	if _, ok := m.instances[spec.ID]; ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("vm %s: already running on target: %w", spec.ID, ErrVMRunning)
	}
	if _, busy := m.starting[spec.ID]; busy {
		m.mu.Unlock()
		return nil, fmt.Errorf("vm %s: already starting: %w", spec.ID, ErrVMRunning)
	}
	cfg := m.cfg
	m.starting[spec.ID] = struct{}{}
	cid := m.allocCIDLocked(spec.ID)
	m.mu.Unlock()

	startedOK := false
	defer func() {
		if !startedOK {
			m.mu.Lock()
			delete(m.starting, spec.ID)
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
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		m.vmm.Free(cctx, mach, b)
		cancel()
		m.releaseCID(spec.ID, cid)
		_ = os.RemoveAll(mach.Dir)
	}

	now := time.Now().UTC()
	meta := vmMeta{
		ID:            spec.ID,
		UnitName:      mach.Unit,
		CellPath:      spec.CellHostPath,
		CladefsVMSock: spec.CladefsVMSock,
		ConsoleLog:    mach.ConsoleLog,
		GuestCID:      cid,
		StartedAt:     now,
	}
	if err := writeMeta(mach.Dir, meta); err != nil {
		cleanupOnErr(Booted{})
		return nil, fmt.Errorf("vm %s: persist metadata: %w", spec.ID, err)
	}

	b, err := lm.RestoreMigrated(ctx, mach, spec, cfg)
	if err != nil {
		cleanupOnErr(Booted{})
		return nil, err
	}
	meta.VsockUDS, meta.APISock, meta.Net, meta.FirecrackerLog, meta.MemoryCell, meta.VCPUs, meta.MemMiB, meta.CPUTemplate =
		b.VsockUDS, b.APISock, b.Net, b.FirecrackerLog, b.MemoryCell, b.VCPUs, b.MemMiB, b.CPUTemplate

	stopOnErr := func(cause error) (*Instance, error) {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.stopTimeout())
		_ = m.forceStopUnit(stopCtx, mach.Unit)
		cancel()
		cleanupOnErr(b)
		return nil, fmt.Errorf("vm %s: %w", spec.ID, cause)
	}

	if err := writeMeta(mach.Dir, meta); err != nil {
		return stopOnErr(fmt.Errorf("persist restored metadata: %w", err))
	}
	var gaBridge *gitAuthBridge
	if cfg.GitAuthHostSock != "" {
		gaBridge, err = startGitAuthBridge(b.VsockUDS, cfg.GitAuthHostSock, cfg.VMUser)
		if err != nil {
			return stopOnErr(fmt.Errorf("start git-auth bridge: %w", err))
		}
	}

	client := guestd.NewClient(m.dialerFn(b.VsockUDS))
	if _, err := m.waitHealthy(ctx, mach.Unit, mach.ConsoleLog, b.FirecrackerLog, client); err != nil {
		if gaBridge != nil {
			_ = gaBridge.Close()
		}
		return stopOnErr(fmt.Errorf("restored guestd health check: %w", err))
	}

	// If the target bridge had an IP collision with the VM's previous guest IP,
	// reconfigure eth0 inside the resumed guest immediately over vsock.
	if b.Net.GuestIP != "" && spec.PreferredNet.GuestIP != "" && b.Net.GuestIP != spec.PreferredNet.GuestIP {
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		err := client.ReconfigureNetwork(rctx, b.Net.GuestIP, b.Net.Netmask, b.Net.GatewayIP)
		rcancel()
		if err != nil {
			slog.Warn("reconfigure guest eth0 after IP collision on live migration",
				"vm", spec.ID, "old_ip", spec.PreferredNet.GuestIP, "new_ip", b.Net.GuestIP, "err", err)
		}
	}

	inst := &Instance{
		ID:             spec.ID,
		UnitName:       mach.Unit,
		Dir:            mach.Dir,
		CellPath:       spec.CellHostPath,
		CladefsVMSock:  spec.CladefsVMSock,
		VsockUDS:       b.VsockUDS,
		APISock:        b.APISock,
		ConsoleLog:     mach.ConsoleLog,
		FirecrackerLog: b.FirecrackerLog,
		GuestCID:       cid,
		Net:            b.Net,
		Client:         client,
		StartedAt:      now,
		MemoryCell:     b.MemoryCell,
		VCPUs:          b.VCPUs,
		MemMiB:         b.MemMiB,
		CPUTemplate:    b.CPUTemplate,
		gitAuth:        gaBridge,
	}
	slog.Info("vm live-migrated and resumed", "vm", spec.ID, "vcpus", b.VCPUs, "mem_mib", b.MemMiB, "ip", b.Net.GuestIP)
	m.mu.Lock()
	m.instances[spec.ID] = inst
	delete(m.starting, spec.ID)
	startedOK = true
	m.mu.Unlock()
	return inst, nil
}
