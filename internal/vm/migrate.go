package vm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/semistrict/hotbed/internal/guestd"
)

// ErrLiveMigrationUnsupported is returned when a VMM or memory backend cannot
// live-migrate a running VM.
var ErrLiveMigrationUnsupported = errors.New("vm: live migration is not supported by this VMM")

// SupportsLiveMigration reports whether this manager's VMM supports live VM migration.
func (m *Manager) SupportsLiveMigration() bool {
	lm, ok := m.vmm.(LiveMigrator)
	if !ok {
		return false
	}
	return lm.SupportsLiveMigration(m.configSnapshot())
}

// CPUTemplate returns the configured CPU template metadata for new boots.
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
	lm, err := m.liveMigrator()
	if err != nil {
		return err
	}
	inst := m.Get(id)
	if inst == nil {
		return fmt.Errorf("vm %s: not running", id)
	}
	if inst.MemoryCell == "" {
		return fmt.Errorf("vm %s: has no cladefs memory cell", id)
	}
	return lm.PromoteMemoryCell(ctx, inst.MemoryCell, token)
}

// SyncMemoryCell waits until all commits of VM id's memory cell are uploaded to
// the shared bucket.
func (m *Manager) SyncMemoryCell(ctx context.Context, id string) error {
	lm, err := m.liveMigrator()
	if err != nil {
		return err
	}
	inst := m.Get(id)
	if inst == nil {
		return fmt.Errorf("vm %s: not running", id)
	}
	if inst.MemoryCell == "" {
		return fmt.Errorf("vm %s: has no cladefs memory cell", id)
	}
	return lm.SyncMemoryCell(ctx, inst.MemoryCell)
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
// memory version, and releases its root cell while keeping the VM paused so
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

// AbortFrozenMigration reopens VM id's root cell and resumes the paused VM on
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
// it, freeing its sockets and deleting its temporary source memory cell.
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
	if inst.reapi != nil {
		_ = inst.reapi.Close()
	}
	if inst.cfAuth != nil {
		_ = inst.cfAuth.Close()
	}
	if inst.progress != nil {
		_ = inst.progress.Close()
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
// host, registers its live Instance, and waits for hotbed-guestd health over
// the new vsock. With machined's userspace network stack every VM keeps
// 10.0.2.2/30 with zero host IP or MAC collisions.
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
	meta.VsockUDS, meta.MemoryCell, meta.MemoryBackendSock, meta.VCPUs, meta.MemMiB, meta.CPUTemplate =
		b.VsockUDS, b.MemoryCell, b.MemoryBackendSock, b.VCPUs, b.MemMiB, b.CPUTemplate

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
	var reapiBridge *gitAuthBridge
	if cfg.REAPIHostSock != "" {
		reapiBridge, err = startREAPIBridge(b.VsockUDS, cfg.REAPIHostSock, cfg.VMUser)
		if err != nil {
			if gaBridge != nil {
				_ = gaBridge.Close()
			}
			return stopOnErr(fmt.Errorf("start reapi bridge: %w", err))
		}
	}
	var cfAuthBridge *gitAuthBridge
	if cfg.CFAuthHostSock != "" {
		cfAuthBridge, err = startCFAuthBridge(b.VsockUDS, cfg.CFAuthHostSock, cfg.VMUser)
		if err != nil {
			if gaBridge != nil {
				_ = gaBridge.Close()
			}
			if reapiBridge != nil {
				_ = reapiBridge.Close()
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
			if reapiBridge != nil {
				_ = reapiBridge.Close()
			}
			if cfAuthBridge != nil {
				_ = cfAuthBridge.Close()
			}
			return stopOnErr(fmt.Errorf("start progress bridge: %w", err))
		}
	}

	client := guestd.NewClient(m.dialerFn(b.VsockUDS))
	if _, err := m.waitHealthy(ctx, mach.Unit, mach.ConsoleLog, client); err != nil {
		if gaBridge != nil {
			_ = gaBridge.Close()
		}
		if reapiBridge != nil {
			_ = reapiBridge.Close()
		}
		if cfAuthBridge != nil {
			_ = cfAuthBridge.Close()
		}
		if progressBridge != nil {
			_ = progressBridge.Close()
		}
		return stopOnErr(fmt.Errorf("restored guestd health check: %w", err))
	}

	inst := &Instance{
		ID:                spec.ID,
		UnitName:          mach.Unit,
		Dir:               mach.Dir,
		CellPath:          spec.CellHostPath,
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
		gitAuth:           gaBridge,
		reapi:             reapiBridge,
		cfAuth:            cfAuthBridge,
		progress:          progressBridge,
	}
	slog.Info("vm live-migrated and resumed", "vm", spec.ID, "vcpus", b.VCPUs, "mem_mib", b.MemMiB)
	m.mu.Lock()
	m.instances[spec.ID] = inst
	delete(m.starting, spec.ID)
	startedOK = true
	m.mu.Unlock()
	return inst, nil
}
