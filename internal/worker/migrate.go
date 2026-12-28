package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

// PrepareWorkspaceMigration has workspace req.WorkspaceId start nothing new, as
// it is to move from this worker to another, if it can, and stops its VM if
// that is idle. A workspace that moved here, but whose VM could not go on here,
// can move on at once.
func (e *Engine) PrepareWorkspaceMigration(ctx context.Context, req *pb.PrepareWorkspaceMigrationRequest) (*pb.PrepareWorkspaceMigrationResponse, error) {
	wsID := req.GetWorkspaceId()
	b := e.cfg.VM
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace migration requires a cladefs VM backend on this worker")
	}

	e.mu.Lock()
	var (
		w              *workspace
		liveCmds       int32
		residentBytes  int64
		cpuVendor      string
		cpuFingerprint string
	)
	for {
		if e.restarting {
			e.mu.Unlock()
			err := api.Errorf(api.CodeWorkerUnreachable, "worker is restarting; retry shortly")
			err.Retryable = true
			return nil, err
		}
		var ok bool
		w, ok = e.workspaces[wsID]
		if !ok {
			e.mu.Unlock()
			return nil, notFound("workspace", wsID)
		}
		ws := w.ws()
		switch {
		case !e.isVMWorkspace(wsID):
			e.mu.Unlock()
			return nil, api.Errorf(api.CodePlatformNotSupported, "workspace %s runs on %q, not vm; only VM workspaces support migration", wsID, ws.Runtime)
		case ws.State == released || ws.State == failedWS:
			e.mu.Unlock()
			return nil, api.Errorf(api.CodeConflict, "workspace %s is %s and cannot be migrated", wsID, ws.State)
		case ws.State == preparing || w.forking || w.releasing || w.capturing || w.promoteChecking || w.snapshotting || w.isSyncingLocked():
			e.mu.Unlock()
			return nil, api.Errorf(api.CodeConflict, "workspace %s is busy (preparing, syncing, releasing, capturing, or snapshotting)", wsID)
		case w.vmRetiring:
			// An idle VM retirement is already stopping the VM this cold
			// migration needs stopped. Wait for it instead of failing with a
			// conflict that forces the controller to keep the workspace on an
			// overloaded source node.
			done := w.vmRetireDone
			if done == nil {
				e.mu.Unlock()
				err := api.Errorf(api.CodeConflict, "workspace %s is stopping its idle VM; retry shortly", wsID)
				err.Retryable = true
				return nil, err
			}
			w.migrationWaiters++
			e.mu.Unlock()
			select {
			case <-done:
				e.mu.Lock()
				w.migrationWaiters--
				continue
			case <-ctx.Done():
				e.mu.Lock()
				w.migrationWaiters--
				if w.migrationWaiters == 0 && !w.migrating {
					e.maybeStartCaptureLocked(w)
				}
				e.mu.Unlock()
				return nil, ctx.Err()
			}
		case w.migrating && (w.migrationOps > 0 || !w.stranded()):
			e.mu.Unlock()
			return nil, api.Errorf(api.CodeConflict, "workspace %s is already migrating", wsID)
		}
		// Its shell's connection ends here and cannot follow it, and holds the
		// VM the cutover needs (useVM). beginShell opens none from here on.
		if shells := e.shellsInLocked(wsID); len(shells) > 0 {
			e.mu.Unlock()
			return nil, api.Errorf(api.CodeConflict, "workspace %s has a shell open (%s), which cannot move to another node with it", wsID, shells[0].id()).
				WithSuggestion("close it, or stop it: " + sessionScopedCmd("stop", ws.SessionId, shells[0].id()))
		}
		liveCmds = 0
		residentBytes = 0
		for _, c := range e.commands {
			if c.cmd().WorkspaceId != wsID || !api.Live(c.cmd().State) {
				continue
			}
			if c.cmd().Bench && started(c.cmd().State) {
				e.mu.Unlock()
				return nil, api.Errorf(api.CodeConflict, "workspace %s is running an active measurement (%s); wait for it to finish or stop it before migrating", wsID, c.cmd().Id)
			}
			liveCmds++
			residentBytes += max(c.cmd().MemoryBytes, c.rec.PeakHeldBytes)
		}
		if req.GetColdOnly() && liveCmds > 0 {
			e.mu.Unlock()
			err := api.Errorf(api.CodeConflict, "workspace %s is busy (%d live command(s)); cold-only migration refused", wsID, liveCmds)
			err.Retryable = true
			return nil, err
		}
		w.migrating = true
		w.migrationColdOnly = req.GetColdOnly()
		w.migrationOps++
		w.migratingSince = e.now()
		cpuVendor = e.resources.GetCpuVendor()
		cpuFingerprint = e.resources.GetCpuFingerprint()
		e.mu.Unlock()
		break
	}
	defer e.endMoveStep(w)
	e.mu.Lock()
	suspended := w.rec.GetSuspended()
	e.mu.Unlock()
	if suspended != nil {
		return e.prepared(ctx, w, &pb.PrepareWorkspaceMigrationResponse{
			HasLiveVm: true, VmVcpus: suspended.Vcpus, VmMemMib: suspended.MemMib, CpuTemplate: suspended.CpuTemplate,
			CpuVendor: cpuVendor, CpuFingerprint: cpuFingerprint, ResidentMemoryBytes: residentBytes, LiveCommands: liveCmds,
		}), nil
	}
	prepared := false
	defer func() {
		if !prepared {
			e.endMove(w)
		}
	}()

	// When no command is using the workspace, stop any warm idle VM cleanly so
	// the workspace cold-migrates disk-only across any same-arch node without
	// uploading idle RAM or requiring matching CPUs.
	if liveCmds == 0 {
		w.vm.Lock()
		e.mu.Lock()
		for _, c := range e.commands {
			if c.cmd().WorkspaceId != wsID || !api.Live(c.cmd().State) {
				continue
			}
			if c.cmd().Bench && started(c.cmd().State) {
				e.mu.Unlock()
				w.vm.Unlock()
				return nil, api.Errorf(api.CodeConflict, "workspace %s is running an active measurement (%s); wait for it to finish or stop it before migrating", wsID, c.cmd().Id)
			}
			liveCmds++
			residentBytes += max(c.cmd().MemoryBytes, c.rec.PeakHeldBytes)
		}
		e.mu.Unlock()
		if req.GetColdOnly() && liveCmds > 0 {
			w.vm.Unlock()
			err := api.Errorf(api.CodeConflict, "workspace %s became busy (%d live command(s)); cold-only migration refused", wsID, liveCmds)
			err.Retryable = true
			return nil, err
		}
		if liveCmds == 0 {
			if mgr := b.Manager(); mgr != nil && mgr.Get(wsID) != nil {
				if err := mgr.Stop(ctx, wsID, true); err != nil {
					w.vm.Unlock()
					return nil, fmt.Errorf("stop idle VM %s before cold migration: %w", wsID, err)
				}
				e.mu.Lock()
				w.vmUsed = false
				w.vmMeasured = false
				w.vmBoot = unit.VMBoot{}
				e.mu.Unlock()
			}
		}
		w.vm.Unlock()
	}

	hasLiveVM := false
	var vmVCPUs, vmMemMiB int32
	var cpuTemplate string
	if mgr := b.Manager(); mgr != nil {
		if inst := mgr.Get(wsID); inst != nil {
			st, serr := mgr.Status(ctx, wsID)
			if serr == nil && st.Running {
				if req.GetColdOnly() {
					err := api.Errorf(api.CodeConflict, "workspace %s still has a running VM; cold-only migration refused", wsID)
					err.Retryable = true
					return nil, err
				}
				// Firecracker snapshots omit nested vCPU state. Even an idle
				// workspace may still have an L2 guest running.
				if inst.NestedKVM {
					return nil, api.Errorf(api.CodePlatformNotSupported, "cannot live-migrate nested VM %s; wait for VM shutdown and migrate the disk", wsID)
				}
				hasLiveVM = true
				vmVCPUs = int32(inst.VCPUs)
				vmMemMiB = int32(inst.MemMiB)
				cpuTemplate = inst.CPUTemplate
				if st.CPUFingerprint != "" {
					cpuFingerprint = st.CPUFingerprint
				}
			}
		}
	}

	if hasLiveVM && !b.CanSuspend() {
		return nil, api.Errorf(api.CodePlatformNotSupported, "worker %s cannot suspend the running VM of workspace %s, to move it", e.cfg.NodeID, wsID).
			WithSuggestion("stop the running jobs in this workspace, to move its disk alone")
	}
	prepared = true
	return e.prepared(ctx, w, &pb.PrepareWorkspaceMigrationResponse{
		HasLiveVm:           hasLiveVM,
		VmVcpus:             vmVCPUs,
		VmMemMib:            vmMemMiB,
		CpuVendor:           cpuVendor,
		CpuTemplate:         cpuTemplate,
		CpuFingerprint:      cpuFingerprint,
		ResidentMemoryBytes: residentBytes,
		LiveCommands:        liveCmds,
	}), nil
}

// prepared is res of w, with how much its disk holds.
func (e *Engine) prepared(ctx context.Context, w *workspace, res *pb.PrepareWorkspaceMigrationResponse) *pb.PrepareWorkspaceMigrationResponse {
	b := e.cfg.VM
	res.WorkspaceId = w.ws().Id
	if ref, _, ok := b.WorkspaceCell(res.WorkspaceId); ok {
		if n, err := b.CellDiskBytes(ctx, &pb.CladefsCell{Tenant: ref.Tenant, Cell: ref.Cell}); err == nil {
			res.DiskBytes = n
		}
	}
	return res
}

// moving refuses to start work in w (a run, a sync, a shell, a capture) while
// it moves to another node, from the move's preparation until it is finalized
// or aborted. Nothing refused was done: the controller sends it again, to the
// node w is on once the move is over (refusedByMove in cf-controller's
// workspaces.ts, which knows it by "migrating"). Call with e.mu held.
func (w *workspace) moving() error {
	if !w.migrating {
		return nil
	}
	return &api.Error{Code: api.CodeConflict, Message: "workspace " + w.ws().Id + " is migrating to another node; retry shortly", Retryable: true}
}

// cutOver refuses, as moving does, what would change w's files, but only once
// the move is cut over, from the freeze of it here: until then they are still
// carried along, and from then on they would be lost. Call with e.mu held.
func (w *workspace) cutOver() error {
	if !w.migrationFrozen {
		return nil
	}
	return w.moving()
}

// stranded reports whether w moved here with a VM that could not go on here: it
// is this node's, and can move on. Call with e.mu held.
func (w *workspace) stranded() bool { return w.rec.GetSuspended() != nil && len(w.rec.GetMove()) == 0 }

// moveStep begins a step of the move that workspace wsID was prepared for, of
// which there is one at a time, and which ends with endMoveStep.
func (e *Engine) moveStep(wsID string) (*workspace, error) {
	if e.cfg.VM == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace migration requires a cladefs VM backend")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.workspaces[wsID]
	switch {
	case !ok:
		return nil, notFound("workspace", wsID)
	case !w.migrating:
		return nil, api.Errorf(api.CodeConflict, "workspace %s is not prepared for migration", wsID)
	case w.migrationOps > 0:
		return nil, api.Errorf(api.CodeConflict, "workspace %s has another migration step in progress", wsID)
	}
	w.migrationOps++
	w.migratingSince = e.now()
	return w, nil
}

func (e *Engine) endMoveStep(w *workspace) {
	e.mu.Lock()
	defer e.mu.Unlock()
	w.migrationOps--
	if w.migrating {
		w.migratingSince = e.now()
	}
}

// endMove has w, whose cells are all here, start work again: it did not move,
// or has arrived.
func (e *Engine) endMove(w *workspace) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := w.rec.GetSuspended(); s != nil {
		w.vmUsed = s.Used
		w.vmBoot = unit.VMBoot{VCPUs: int(s.BootVcpus), MemMiB: int(s.BootMemMib)}
	}
	if w.rec.Suspended != nil || w.rec.Move != nil {
		w.rec.Suspended, w.rec.Move = nil, nil
		e.saveWorkspace(w, change{what: "moving", detail: "over"})
	}
	if w.migrationCut && e.guest != nil {
		for _, c := range e.commands {
			if c.cmd().WorkspaceId != w.ws().Id || !started(c.cmd().State) {
				continue
			}
			if lp, err := e.logPath(c.cmd().Id); err == nil {
				e.guest.register(e.ref(c), lp)
			}
		}
	}
	w.migrating, w.migrationColdOnly, w.migrationFrozen, w.migrationCut, w.migrationCopying = false, false, false, false, false
	w.migratingSince = time.Time{}
	if w.migrationWaiters == 0 {
		e.maybeStartCaptureLocked(w)
	}
	e.notify()
	e.changed()
	e.stepSoon()
}

// AllowWorkspacePreCopy plans the move of workspace req.WorkspaceId's cells to
// req.Target and lets that copy them as they are used. Asked again, it lets it
// copy what changed since.
func (e *Engine) AllowWorkspacePreCopy(ctx context.Context, req *pb.AllowWorkspacePreCopyRequest) (*pb.AllowWorkspacePreCopyResponse, error) {
	w, err := e.moveStep(req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	defer e.endMoveStep(w)
	b := e.cfg.VM
	if b.Manager().Get(w.ws().Id) != nil {
		if err := b.Manager().SaveMemory(ctx, w.ws().Id); err != nil {
			return nil, err
		}
	}
	cells, err := e.planMove(w, req.GetTarget())
	if err != nil {
		return nil, err
	}
	if err := eachCell(cells, func(m *pb.CellMove) error { return b.currentStore().AllowPreCopy(ctx, handoverOf(m)) }); err != nil {
		return nil, err
	}
	e.mu.Lock()
	w.migrationCopying = true
	e.mu.Unlock()
	return &pb.AllowWorkspacePreCopyResponse{Cells: cells}, nil
}

// FreezeWorkspaceMigration cuts the move of a workspace over: its VM is
// suspended, and its cells are closed and offered to req.Target. It goes on
// from there only by ImportWorkspaceMigration of what this returns, on the
// target, or by AbortWorkspaceMigration. Asked again after an abort that found
// it moved in part, it offers the rest.
func (e *Engine) FreezeWorkspaceMigration(ctx context.Context, req *pb.FreezeWorkspaceMigrationRequest) (*pb.FreezeWorkspaceMigrationResponse, error) {
	wsID := req.GetWorkspaceId()
	w, err := e.moveStep(wsID)
	if err != nil {
		return nil, err
	}
	defer e.endMoveStep(w)
	b := e.cfg.VM

	// From here nothing changes the workspace (cutOver), so what the payload
	// holds is all there is; then what was taken before is let finish.
	// Waking the waiting QueryOutput callers makes the controller's retries
	// follow their commands to the target node.
	e.mu.Lock()
	w.migrationFrozen = true
	e.notify()
	e.mu.Unlock()

	freezeStart := e.now()
	w.sync.Lock()
	defer w.sync.Unlock()
	w.vm.Lock()
	defer w.vm.Unlock()

	e.mu.Lock()
	// So the records below have all that hotbed-keep was told is kept.
	_ = e.waitKept(ctx, wsID)
	if ctx.Err() != nil || !w.migrating || !w.migrationFrozen {
		e.mu.Unlock()
		return nil, cmp.Or(ctx.Err(), error(api.Errorf(api.CodeConflict, "the migration of workspace %s was aborted as it waited for a sync or file transfer", wsID)))
	}
	coldOnly := req.GetColdOnly() || w.migrationColdOnly
	cmds, units := e.movingCommandsLocked(wsID)
	if coldOnly && len(cmds) > 0 {
		e.mu.Unlock()
		err := api.Errorf(api.CodeConflict, "workspace %s became busy (%d live command(s)) before cold-only migration cutover", wsID, len(cmds))
		err.Retryable = true
		return nil, err
	}
	w.migrationCut = true
	e.mu.Unlock()
	e.changed()
	if e.guest != nil {
		for _, u := range units {
			e.guest.unregister(u)
		}
	}

	if err := e.suspendForMove(ctx, w, coldOnly, len(units) > 0); err != nil {
		return nil, err
	}
	cells, err := e.planMove(w, req.GetTarget())
	if err != nil {
		return nil, err
	}
	if err := offerCells(ctx, b.currentStore(), cells); err != nil {
		return nil, fmt.Errorf("offer the cells of workspace %s: %w", wsID, err)
	}

	for _, mc := range cmds {
		path, err := e.logPath(mc.Command.Id)
		if err != nil {
			return nil, err
		}
		if mc.KeptLogSize, err = keptLogSize(path); err != nil {
			return nil, fmt.Errorf("size of command %s's kept log: %w", mc.Command.Id, err)
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.saveMoveLocked(w, cells); err != nil {
		return nil, err
	}
	rec := clone(w.rec)
	return &pb.FreezeWorkspaceMigrationResponse{
		Payload: &pb.MigrationPayload{
			Workspace:           rec.Workspace,
			Commands:            cmds,
			Cells:               cells,
			Vm:                  rec.Suspended,
			DiskReserveBytes:    rec.DiskReserveBytes,
			BaseKey:             rec.BaseKey,
			ScratchEpoch:        rec.ScratchEpoch,
			StepHashes:          rec.StepHashes,
			SetupHash:           rec.SetupHash,
			FailedStepHashes:    rec.FailedStepHashes,
			Note:                rec.Note,
			ThrowawayCommand:    rec.ThrowawayCommand,
			BaseSnapshot:        rec.BaseSnapshot,
			CaptureBase:         rec.CaptureBase,
			PreserveCaptureCell: rec.PreserveCaptureCell,
			NoCapture:           rec.NoCapture,
		},
		FreezeMillis: e.now().Sub(freezeStart).Milliseconds(),
	}, nil
}

// movingCommandsLocked are the live commands of workspace wsID, as they are to
// move, and the units of those that were started. Call with e.mu held.
func (e *Engine) movingCommandsLocked(wsID string) (cmds []*pb.MigratedCommand, units []string) {
	for _, c := range e.commands {
		if c.cmd().WorkspaceId != wsID || !api.Live(c.cmd().State) {
			continue
		}
		if started(c.cmd().State) {
			units = append(units, c.unitName())
		}
		c.noteKept()
		cmds = append(cmds, &pb.MigratedCommand{
			Command:            proto.Clone(c.cmd()).(*pb.Command),
			RepoId:             c.rec.RepoId,
			Project:            c.rec.Project,
			Agent:              c.rec.Agent,
			Dir:                c.rec.Dir,
			Env:                slices.Clone(c.rec.Env),
			PeakMemoryBytes:    c.rec.PeakMemoryBytes,
			PeakHeldBytes:      c.rec.PeakHeldBytes,
			SyncedAtOffset:     c.rec.SyncedAtOffset,
			NoCapture:          c.rec.NoCapture,
			SetupRevision:      c.rec.SetupRevision,
			SetupStepHashes:    maps.Clone(c.rec.SetupStepHashes),
			WaitedAt:           c.rec.WaitedAt,
			UncountedWaitMs:    c.rec.UncountedWaitMs,
			UncountedWaitSince: c.rec.UncountedWaitSince,
			ProgressToken:      c.rec.ProgressToken,
			KeptState:          clone(c.rec.KeptState),
		})
	}
	return cmds, units
}

// suspendForMove leaves w's VM without a process, if it has one, and records
// what it can go on from. Call with w.vm held.
func (e *Engine) suspendForMove(ctx context.Context, w *workspace, coldOnly, commands bool) error {
	wsID, mgr := w.ws().Id, e.cfg.VM.Manager()
	inst := mgr.Get(wsID)
	if inst == nil {
		if commands && w.rec.GetSuspended() == nil {
			return api.Errorf(api.CodeConflict, "workspace %s's VM ended before its migration", wsID)
		}
		return nil
	}
	if coldOnly {
		err := api.Errorf(api.CodeConflict, "workspace %s has a running VM before cold-only migration cutover", wsID)
		err.Retryable = true
		return err
	}
	s, err := mgr.Suspend(ctx, wsID)
	if err != nil {
		return fmt.Errorf("suspend VM %s for migration: %w", wsID, err)
	}
	tenant, cell, _ := cladefs.ParseCellID(s.MemoryCell)
	e.mu.Lock()
	defer e.mu.Unlock()
	w.rec.Suspended = &pb.SuspendedVM{
		State: s.State, MemoryCell: &pb.CladefsCell{Tenant: tenant, Cell: cell},
		Vcpus: int32(s.VCPUs), MemMib: int32(s.MemMiB), CpuTemplate: s.CPUTemplate,
		Used: w.vmUsed, BootVcpus: int32(w.vmBoot.VCPUs), BootMemMib: int32(w.vmBoot.MemMiB),
	}
	w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{}
	if !e.saveWorkspace(w, change{what: "suspended"}) {
		return api.Errorf(api.CodeInternal, "could not record workspace %s's suspended VM on this node", wsID)
	}
	return nil
}

// resumeSuspended has w's suspended VM, if it has one, go on here. If that
// fails it is suspended still. Call with w.vm held.
func (e *Engine) resumeSuspended(ctx context.Context, w *workspace) error {
	e.mu.Lock()
	s, wsID := clone(w.rec.GetSuspended()), w.ws().Id
	e.mu.Unlock()
	if s == nil {
		return nil
	}
	b := e.cfg.VM
	ref, _, ok := b.WorkspaceCell(wsID)
	if !ok {
		return fmt.Errorf("workspace %s: %w", wsID, errNoWorkspaceCell)
	}
	_, err := b.Manager().Resume(ctx, vm.ResumeSpec{
		SuspendedVM: vm.SuspendedVM{
			State: s.State, MemoryCell: cladefs.FormatCellID(s.MemoryCell.GetTenant(), s.MemoryCell.GetCell()),
			VCPUs: int(s.Vcpus), MemMiB: int(s.MemMib), CPUTemplate: s.CpuTemplate,
		},
		ID: wsID, CellHostPath: ref.CellID(), CladefsVMSock: b.currentStore().VMSock(),
	})
	return err
}

// FinalizeWorkspaceMigration forgets a workspace that moved to another node,
// and removes what is left here of its cells.
func (e *Engine) FinalizeWorkspaceMigration(ctx context.Context, req *pb.FinalizeWorkspaceMigrationRequest) (*pb.FinalizeWorkspaceMigrationResponse, error) {
	wsID := req.GetWorkspaceId()
	e.mu.Lock()
	_, ok := e.workspaces[wsID]
	e.mu.Unlock()
	if !ok {
		return &pb.FinalizeWorkspaceMigrationResponse{}, nil
	}
	w, err := e.moveStep(wsID)
	if err != nil {
		return nil, err
	}
	defer e.endMoveStep(w)
	w.vm.Lock()
	defer w.vm.Unlock()
	e.mu.Lock()
	cells := cloneAll(w.rec.GetMove())
	e.mu.Unlock()
	if len(cells) == 0 || slices.ContainsFunc(cells, func(m *pb.CellMove) bool { return len(m.Secret) == 0 }) {
		return nil, api.Errorf(api.CodeConflict, "workspace %s has not moved to another node", wsID)
	}
	b := e.cfg.VM
	if err := finishCells(ctx, b.currentStore(), cells); err != nil {
		return nil, fmt.Errorf("finish the move of workspace %s: %w", wsID, err)
	}
	b.takeDisk(wsID)
	e.forgetMoved(wsID)
	return &pb.FinalizeWorkspaceMigrationResponse{}, nil
}

// forgetMoved forgets workspace wsID, now another node's, and its commands.
func (e *Engine) forgetMoved(wsID string) {
	if e.guest != nil {
		e.guest.forgetVMCgroup(wsID)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	gone := 0
	for id, c := range e.commands {
		if c.cmd().WorkspaceId == wsID {
			delete(e.commands, id)
			e.deleteCommand(c)
			e.forgetLaunchLocked(id)
			gone++
		}
	}
	if w, ok := e.workspaces[wsID]; ok {
		delete(e.workspaces, wsID)
		e.vmWorkspaces.Delete(wsID)
		e.deleteWorkspace(w)
	}
	e.stepSoon()
	slog.Info("finalized migrated workspace on source", "workspace", wsID, "commands", gone)
}

// AbortWorkspaceMigration has a workspace whose move failed, or that it is not
// known what became of, go on here: its cells are taken back and its VM goes on
// from where it was suspended. If the target has some of the cells already, the
// workspace can only go on there, and nothing but that is noted. An error
// leaves open which it is: ask again.
func (e *Engine) AbortWorkspaceMigration(ctx context.Context, req *pb.AbortWorkspaceMigrationRequest) (*pb.AbortWorkspaceMigrationResponse, error) {
	wsID := req.GetWorkspaceId()
	e.mu.Lock()
	w, ok := e.workspaces[wsID]
	if !ok || !w.migrating {
		e.mu.Unlock()
		return &pb.AbortWorkspaceMigrationResponse{}, nil
	}
	w.migrationOps++
	cut := w.migrationCut
	e.mu.Unlock()
	defer e.endMoveStep(w)
	if !cut {
		// No cell was offered yet, and the freeze, if it waits, finds this.
		e.endMove(w)
		return &pb.AbortWorkspaceMigrationResponse{}, nil
	}

	w.vm.Lock() // the freeze has ended then
	defer w.vm.Unlock()
	e.mu.Lock()
	over := !w.migrating || e.workspaces[wsID] != w
	cells := cloneAll(w.rec.GetMove())
	e.mu.Unlock()
	if over {
		return &pb.AbortWorkspaceMigrationResponse{}, nil
	}
	b := e.cfg.VM
	takeErr := takeBackCells(ctx, b.currentStore(), cells)
	e.mu.Lock()
	saveErr := e.saveMoveLocked(w, cells)
	moved := w.movedAway()
	e.mu.Unlock()
	if err := errors.Join(takeErr, saveErr); err != nil {
		return nil, fmt.Errorf("abort migration of workspace %s: %w", wsID, err)
	}
	if moved {
		slog.Warn("workspace moved in part, and goes on on its target", "workspace", wsID)
		return &pb.AbortWorkspaceMigrationResponse{Moved: true}, nil
	}

	if err := e.resumeSuspended(ctx, w); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		// What ran in it is lost, and its commands end so. Its disk is whole.
		slog.Error("the suspended VM of a workspace could not go on: what ran in it is lost", "workspace", wsID, "err", err)
		e.mu.Lock()
		mem := w.rec.GetSuspended().GetMemoryCell()
		e.mu.Unlock()
		if err := b.deleteWorkspaceCell(ctx, mem.GetTenant(), mem.GetCell()); err != nil {
			slog.Warn("delete the memory of a VM that was lost", "workspace", wsID, "err", err)
		}
	}
	e.endMove(w)
	slog.Info("aborted workspace migration; goes on here", "workspace", wsID)
	return &pb.AbortWorkspaceMigrationResponse{}, nil
}

// reapStaleMigrations aborts the moves that their controller, having restarted
// or lost touch, asks nothing more of, so that they hold up neither their
// workspace nor this worker's restart for good.
func (e *Engine) reapStaleMigrations() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	for wsID, w := range e.workspaces {
		if !w.migrating || w.migrationOps > 0 {
			continue
		}
		limit := stalePreparedMigrationAfter
		switch {
		case w.migrationFrozen:
			limit = staleFrozenMigrationAfter
		case w.migrationCopying:
			limit = stalePreCopyAfter
		}
		if now.Sub(w.migratingSince) <= limit {
			continue
		}
		w.migrationOps++ // for the next step not to abort it too
		started := e.startBgLocked(func(ctx context.Context) {
			defer e.endMoveStep(w)
			res, err := e.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: wsID})
			slog.Warn("aborted stale workspace migration after controller inactivity", "workspace", wsID, "moved", res.GetMoved(), "err", err)
		})
		if !started {
			w.migrationOps--
		}
	}
}
