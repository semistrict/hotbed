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

// ErrCannotSuspend is a VMM that cannot keep a VM without its process.
var ErrCannotSuspend = errors.New("vm: this VMM cannot suspend a VM")

// CanSuspend reports whether m's VMM can suspend a VM and go on with it.
func (m *Manager) CanSuspend() bool {
	_, err := m.suspender()
	return err == nil
}

// CPUTemplate returns the configured CPU template metadata for new boots.
func (m *Manager) CPUTemplate() string {
	return m.configSnapshot().CPUTemplate
}

func (m *Manager) suspender() (Suspender, error) {
	s, ok := m.vmm.(Suspender)
	if !ok || !s.CanSuspend(m.configSnapshot()) {
		return nil, ErrCannotSuspend
	}
	return s, nil
}

func (m *Manager) toSuspend(id string) (Suspender, *Instance, error) {
	s, err := m.suspender()
	if err != nil {
		return nil, nil, err
	}
	inst := m.Get(id)
	if inst == nil {
		return nil, nil, fmt.Errorf("vm %s: not running", id)
	}
	if inst.NestedKVM {
		// Its saved state would leave out the VMs that run in it.
		return nil, nil, fmt.Errorf("vm %s may run VMs of its own: %w", id, ErrCannotSuspend)
	}
	if inst.MemoryCell == "" {
		return nil, nil, fmt.Errorf("vm %s has no memory cell: %w", id, ErrCannotSuspend)
	}
	return s, inst, nil
}

// SaveMemory writes the memory of VM id to its cell while the VM goes on, but
// for a pause, so that Suspend takes less.
func (m *Manager) SaveMemory(ctx context.Context, id string) error {
	s, inst, err := m.toSuspend(id)
	if err != nil {
		return err
	}
	return s.SaveMemory(ctx, inst.machine())
}

// Suspend ends VM id's process and returns what Resume goes on from. Its cells
// are closed then. The VM runs on if it fails.
func (m *Manager) Suspend(ctx context.Context, id string) (SuspendedVM, error) {
	s, inst, err := m.toSuspend(id)
	if err != nil {
		return SuspendedVM{}, err
	}
	state, err := s.Suspend(ctx, inst.machine())
	if err != nil {
		return SuspendedVM{}, err
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.stopTimeout())
	defer cancel()
	if err := m.forceStopUnit(stopCtx, inst.UnitName); err != nil {
		return SuspendedVM{}, errors.Join(fmt.Errorf("vm %s: end its process: %w", id, err), s.Unsuspend(context.WithoutCancel(ctx), inst.machine()))
	}
	m.forgetSuspended(ctx, inst)
	return SuspendedVM{State: state, MemoryCell: inst.MemoryCell, VCPUs: inst.VCPUs, MemMiB: inst.MemMiB, CPUTemplate: inst.CPUTemplate}, nil
}

// forgetSuspended lets go of all that inst, whose process ended, had here but
// its memory cell.
func (m *Manager) forgetSuspended(ctx context.Context, inst *Instance) {
	m.mu.Lock()
	delete(m.instances, inst.ID)
	delete(m.usedCIDs, inst.GuestCID)
	m.memoryChangedLocked()
	m.mu.Unlock()
	for _, b := range []*gitAuthBridge{inst.gitAuth, inst.cfAuth, inst.progress} {
		if b != nil {
			_ = b.Close()
		}
	}
	m.freeVM(ctx, inst.machine(), withoutMemoryCell(inst.booted()))
	_ = os.RemoveAll(inst.Dir)
}

// withoutMemoryCell is b for freeVM to leave its memory cell be.
func withoutMemoryCell(b Booted) Booted {
	b.MemoryCell = ""
	return b
}

// Resume goes on with a suspended VM, on spec's disk, and waits for its guest
// to answer. If it fails, the memory cell stays, and is good for another try
// unless the guest ran meanwhile, which cladefs refuses to go back from. With
// machined's userspace network stack every VM keeps 10.0.2.2/30 with zero host
// IP or MAC collisions.
func (m *Manager) Resume(ctx context.Context, spec ResumeSpec) (*Instance, error) {
	if spec.ID == "" {
		return nil, errors.New("vm: ResumeSpec.ID is required")
	}
	if spec.CellHostPath == "" {
		return nil, errors.New("vm: ResumeSpec.CellHostPath is required")
	}
	sus, err := m.suspender()
	if err != nil {
		return nil, err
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
	if _, ok := m.instances[spec.ID]; ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("vm %s: already running: %w", spec.ID, ErrVMRunning)
	}
	if _, busy := m.starting[spec.ID]; busy {
		m.mu.Unlock()
		return nil, fmt.Errorf("vm %s: already starting: %w", spec.ID, ErrVMRunning)
	}
	cfg := m.cfg
	m.nonNestedStarts++
	_, m.starting[spec.ID] = cfg.size(LaunchSpec{MemMiB: spec.MemMiB})
	cid := m.allocCIDLocked(spec.ID)
	m.mu.Unlock()

	startedOK := false
	defer func() {
		if !startedOK {
			m.mu.Lock()
			m.nonNestedStarts--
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
		m.freeVM(ctx, mach, withoutMemoryCell(b))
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

	b, err := sus.Resume(ctx, mach, spec, cfg)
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
		return stopOnErr(fmt.Errorf("persist resumed metadata: %w", err))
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
	if _, err := m.waitHealthy(ctx, mach.Unit, mach.ConsoleLog, client); err != nil {
		if gaBridge != nil {
			_ = gaBridge.Close()
		}
		if cfAuthBridge != nil {
			_ = cfAuthBridge.Close()
		}
		if progressBridge != nil {
			_ = progressBridge.Close()
		}
		return stopOnErr(fmt.Errorf("resumed guestd health check: %w", err))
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
		cfAuth:            cfAuthBridge,
		progress:          progressBridge,
	}
	inst.hungScan.init(inst.ConsoleLog, false)
	slog.Info("vm resumed", "vm", spec.ID, "vcpus", b.VCPUs, "mem_mib", b.MemMiB)
	m.mu.Lock()
	m.instances[spec.ID] = inst
	m.nonNestedStarts--
	delete(m.starting, spec.ID)
	m.memoryChangedLocked()
	startedOK = true
	m.mu.Unlock()
	return inst, nil
}
