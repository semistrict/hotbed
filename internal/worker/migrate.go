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

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/settle"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
	"google.golang.org/protobuf/proto"
)

// PrepareWorkspaceMigration marks workspace req.WorkspaceId as migrating on
// this source worker, verifies preconditions, kicks off background pre-copy of
// its ephemeral disk cell, and — when a VM is running — promotes its memory
// cell and runs a pre-copy RAM pass while the guest keeps executing.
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
		case w.migrating:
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
		w.migrationOp = true
		w.migratingSince = e.now()
		cpuVendor = e.resources.GetCpuVendor()
		cpuFingerprint = e.resources.GetCpuFingerprint()
		e.mu.Unlock()
		break
	}
	defer func() {
		e.mu.Lock()
		w.migrationOp = false
		if w.migrating {
			w.migratingSince = e.now()
		}
		e.mu.Unlock()
	}()

	rollbackFlag := func() {
		e.mu.Lock()
		w.migrating = false
		w.migrationColdOnly = false
		w.migrationFrozen = false
		w.migrationVMFrozen = false
		w.migratingSince = time.Time{}
		if w.migrationWaiters == 0 {
			e.maybeStartCaptureLocked(w)
		}
		e.mu.Unlock()
	}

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
				rollbackFlag()
				return nil, api.Errorf(api.CodeConflict, "workspace %s is running an active measurement (%s); wait for it to finish or stop it before migrating", wsID, c.cmd().Id)
			}
			liveCmds++
			residentBytes += max(c.cmd().MemoryBytes, c.rec.PeakHeldBytes)
		}
		e.mu.Unlock()
		if req.GetColdOnly() && liveCmds > 0 {
			w.vm.Unlock()
			rollbackFlag()
			err := api.Errorf(api.CodeConflict, "workspace %s became busy (%d live command(s)); cold-only migration refused", wsID, liveCmds)
			err.Retryable = true
			return nil, err
		}
		if liveCmds == 0 {
			if mgr := b.Manager(); mgr != nil && mgr.Get(wsID) != nil {
				if err := mgr.Stop(ctx, wsID, true); err != nil {
					w.vm.Unlock()
					rollbackFlag()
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
					rollbackFlag()
					err := api.Errorf(api.CodeConflict, "workspace %s still has a running VM; cold-only migration refused", wsID)
					err.Retryable = true
					return nil, err
				}
				// Firecracker snapshots omit nested vCPU state. Even an idle
				// workspace may still have an L2 guest running.
				if inst.NestedKVM {
					rollbackFlag()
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

	if hasLiveVM && !b.SupportsLiveMigration() {
		rollbackFlag()
		return nil, api.Errorf(api.CodePlatformNotSupported, "worker %s cannot live-migrate running VM %s (VMM does not support live migration yet)", e.cfg.NodeID, wsID).
			WithSuggestion("stop the running jobs in this workspace for a cold migration, or wait for VMM live-migration support on this platform")
	}

	precopyStart := e.now()
	if hasLiveVM {
		// Start background disk pre-copy while the live guest continues running.
		if err := b.PrepareWorkspaceDiskPromotion(ctx, wsID, req.GetFencingToken()); err != nil {
			rollbackFlag()
			return nil, fmt.Errorf("prepare disk pre-copy for workspace %s: %w", wsID, err)
		}
		// Promote the VM's ephemeral memory cell to bucket-backed so persist()
		// writes a shared-bucket version (requires cladefsd memory-cell promotion).
		if err := b.Manager().PromoteMemoryCell(ctx, wsID, req.GetFencingToken()); err != nil {
			_ = b.AbortWorkspaceDiskPromotion(context.WithoutCancel(ctx), wsID, 0)
			rollbackFlag()
			return nil, api.Errorf(api.CodePlatformNotSupported, "promote memory cell for live migration of %s: %v", wsID, err).
				WithSuggestion("upgrade cladefsd on this node to a build supporting ephemeral memory-cell promotion")
		}
		// Pre-copy RAM pass: brief pause -> persist v1 -> resume immediately,
		// then upload v1 to the shared bucket while the guest keeps executing.
		mem, err := b.Manager().PreCopySnapshot(ctx, wsID)
		if err != nil {
			_ = b.AbortWorkspaceDiskPromotion(context.WithoutCancel(ctx), wsID, 0)
			rollbackFlag()
			return nil, fmt.Errorf("pre-copy RAM snapshot for workspace %s: %w", wsID, err)
		}
		if mem.Ephemeral || mem.Version == 0 {
			_ = b.AbortWorkspaceDiskPromotion(context.WithoutCancel(ctx), wsID, 0)
			rollbackFlag()
			return nil, api.Errorf(api.CodePlatformNotSupported, "memory cell for workspace %s remained ephemeral after promotion (version=%d)", wsID, mem.Version).
				WithSuggestion("upgrade cladefsd on this node to a build supporting live promotion of ServeMemory cells")
		}
		if err := b.Manager().SyncMemoryCell(ctx, wsID); err != nil {
			_ = b.AbortWorkspaceDiskPromotion(context.WithoutCancel(ctx), wsID, 0)
			rollbackFlag()
			return nil, fmt.Errorf("upload pre-copy RAM for workspace %s: %w", wsID, err)
		}
	} else {
		// Cold migration: the VM is already stopped, so promote and upload the
		// ephemeral disk cell during Prepare (under the 5m pre-copy timeout,
		// before the controller holds the cutover gate). PromoteWorkspaceDiskCell
		// uses promoteAfterStop (which retries transient EBUSY right after VM
		// stop), leaving FreezeWorkspaceMigration to flush only a fast SyncCell.
		w.sync.Lock()
		w.vm.Lock()
		_, err := b.PromoteWorkspaceDiskCell(ctx, wsID, req.GetFencingToken())
		w.vm.Unlock()
		w.sync.Unlock()
		if err != nil {
			rollbackFlag()
			return nil, fmt.Errorf("prepare cold disk upload for workspace %s: %w", wsID, err)
		}
	}

	var diskBytes int64
	if ref, _, ok := b.WorkspaceCell(wsID); ok && ref.Cell > 0 {
		if n, err := b.CellDiskBytes(ctx, &pb.CladefsCell{Tenant: ref.Tenant, Cell: ref.Cell}); err == nil {
			diskBytes = n
		}
	}

	return &pb.PrepareWorkspaceMigrationResponse{
		WorkspaceId:         wsID,
		HasLiveVm:           hasLiveVM,
		VmVcpus:             vmVCPUs,
		VmMemMib:            vmMemMiB,
		CpuVendor:           cpuVendor,
		CpuTemplate:         cpuTemplate,
		CpuFingerprint:      cpuFingerprint,
		ResidentMemoryBytes: residentBytes,
		DiskBytes:           diskBytes,
		PrecopyMillis:       e.now().Sub(precopyStart).Milliseconds(),
		LiveCommands:        liveCmds,
	}, nil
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

// FreezeWorkspaceMigration executes the cutover pause on the source worker:
// pauses the VM (if running), captures its final delta snapshot and memory
// version, releases its rootfs cell while keeping Firecracker paused for abort
// safety, promotes/syncs disk + memory deltas to the bucket, and returns the
// full MigrationPayload for ImportWorkspaceMigration on the target node.
func (e *Engine) FreezeWorkspaceMigration(ctx context.Context, req *pb.FreezeWorkspaceMigrationRequest) (*pb.FreezeWorkspaceMigrationResponse, error) {
	wsID := req.GetWorkspaceId()
	b := e.cfg.VM
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace migration requires a cladefs VM backend")
	}

	e.mu.Lock()
	w, ok := e.workspaces[wsID]
	if !ok {
		e.mu.Unlock()
		return nil, notFound("workspace", wsID)
	}
	if !w.migrating {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s is not prepared for migration", wsID)
	}
	if w.migrationOp {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s has another migration step in progress", wsID)
	}
	w.migrationOp = true
	w.migratingSince = e.now()
	// From here nothing changes the workspace (cutOver), so what the payload
	// holds is all there is; then what was taken before is let finish.
	// Waking the waiting QueryOutput callers makes the controller's retries
	// follow their commands to the target node.
	w.migrationFrozen = true
	e.notify()
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		w.migrationOp = false
		if w.migrating {
			w.migratingSince = e.now()
		}
		e.mu.Unlock()
	}()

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
	var cmds []*pb.MigratedCommand
	var startedUnits []string
	for _, c := range e.commands {
		if c.cmd().WorkspaceId != wsID || !api.Live(c.cmd().State) {
			continue
		}
		if started(c.cmd().State) {
			startedUnits = append(startedUnits, c.unitName())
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
	wsSnap := proto.Clone(w.ws()).(*pb.Workspace)
	recSnap := proto.Clone(w.rec).(*pb.WorkspaceRecord)
	vmUsed := w.vmUsed
	vmBoot := w.vmBoot
	coldOnly := req.GetColdOnly() || w.migrationColdOnly
	if coldOnly && len(cmds) > 0 {
		e.mu.Unlock()
		err := api.Errorf(api.CodeConflict, "workspace %s became busy (%d live command(s)) before cold-only migration cutover", wsID, len(cmds))
		err.Retryable = true
		return nil, err
	}
	e.mu.Unlock()
	e.changed()

	if e.guest != nil {
		for _, u := range startedUnits {
			e.guest.unregister(u)
		}
	}

	var migratedVM *pb.MigratedVM
	hasLiveVM := false
	if mgr := b.Manager(); mgr != nil {
		if inst := mgr.Get(wsID); inst != nil {
			if st, serr := mgr.Status(ctx, wsID); serr == nil && st.Running {
				if coldOnly {
					err := api.Errorf(api.CodeConflict, "workspace %s has a running VM before cold-only migration cutover", wsID)
					err.Retryable = true
					return nil, err
				}
				// A nested-KVM VM may have booted between Prepare and Freeze;
				// Firecracker cannot snapshot nested vCPU state, so refuse
				// before pausing without leaving the VM suspended.
				if inst.NestedKVM {
					return nil, api.Errorf(api.CodePlatformNotSupported, "cannot live-migrate nested VM %s; wait for VM shutdown and migrate the disk", wsID)
				}
				hasLiveVM = true
			}
		}
	}

	if hasLiveVM {
		frozen, inst, err := b.Manager().FreezeForMigration(ctx, wsID)
		if err != nil {
			return nil, fmt.Errorf("freeze VM %s for migration: %w", wsID, err)
		}
		e.mu.Lock()
		w.migrationVMFrozen = true
		e.mu.Unlock()
		if frozen.Memory.Ephemeral || frozen.Memory.Version == 0 {
			if aerr := b.Manager().AbortFrozenMigration(context.WithoutCancel(ctx), wsID); aerr == nil {
				e.mu.Lock()
				w.migrationVMFrozen = false
				e.mu.Unlock()
			}
			return nil, api.Errorf(api.CodePlatformNotSupported, "frozen VM %s memory snapshot remained ephemeral (version=%d)", wsID, frozen.Memory.Version)
		}
		if err := b.Manager().SyncMemoryCell(ctx, wsID); err != nil {
			return nil, fmt.Errorf("sync final RAM delta for workspace %s: %w", wsID, err)
		}
		migratedVM = &pb.MigratedVM{
			VmState: frozen.VMStateBytes,
			MemoryCell: &pb.CladefsCell{
				Tenant:  frozen.Memory.Tenant,
				Cell:    frozen.Memory.Cell,
				Version: frozen.Memory.Version,
				Arch:    e.resources.GetArch(),
			},
			Vcpus:       int32(inst.VCPUs),
			MemMib:      int32(inst.MemMiB),
			CpuTemplate: inst.CPUTemplate,
			VmUsed:      vmUsed,
			BootVcpus:   int32(vmBoot.VCPUs),
			BootMemMib:  int32(vmBoot.MemMiB),
		}
	}

	diskRef, err := b.PromoteWorkspaceDiskCell(ctx, wsID, req.GetFencingToken())
	if err != nil {
		return nil, fmt.Errorf("promote and sync disk cell for workspace %s: %w", wsID, err)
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

	payload := &pb.MigrationPayload{
		Workspace:         wsSnap,
		Commands:          cmds,
		DiskCell:          &pb.CladefsCell{Tenant: diskRef.Tenant, Cell: diskRef.Cell, Arch: e.resources.GetArch()},
		DiskCapacityBytes: b.DiskCapacityBytes(),
		DiskReserveBytes:  recSnap.DiskReserveBytes,
		BaseKey:           recSnap.BaseKey,
		ScratchEpoch:      recSnap.ScratchEpoch,
		StepHashes:        maps.Clone(recSnap.StepHashes),
		SetupHash:         recSnap.SetupHash,
		FailedStepHashes:  maps.Clone(recSnap.FailedStepHashes),
		Note:              recSnap.Note,
		ThrowawayCommand:  recSnap.ThrowawayCommand,
		BaseSnapshot:      recSnap.BaseSnapshot,
		Vm:                migratedVM,
	}

	return &pb.FreezeWorkspaceMigrationResponse{
		Payload:      payload,
		FreezeMillis: e.now().Sub(freezeStart).Milliseconds(),
	}, nil
}

// ImportWorkspaceMigration receives a frozen MigrationPayload on this target
// worker, takes and fences the shared-bucket disk cell, restores and resumes
// the Firecracker VM (if live), adopts the workspace and all live/queued
// commands into worker.db, and restarts guest log pumping immediately.
func (e *Engine) ImportWorkspaceMigration(ctx context.Context, req *pb.ImportWorkspaceMigrationRequest) (*pb.ImportWorkspaceMigrationResponse, error) {
	payload := req.GetPayload()
	if payload == nil || payload.GetWorkspace() == nil || payload.GetDiskCell() == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "migration payload, workspace, and disk_cell are required")
	}
	wsID := payload.GetWorkspace().GetId()
	b := e.cfg.VM
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "target worker has no cladefs VM backend")
	}
	if payload.GetVm() != nil && b.Manager() != nil && b.Manager().Config().NestedKVM {
		return nil, api.Errorf(api.CodePlatformNotSupported, "cannot restore a live VM without nested KVM on worker %s; migrate the disk after VM shutdown", e.cfg.NodeID)
	}
	if payload.GetVm() != nil && !b.SupportsLiveMigration() {
		return nil, api.Errorf(api.CodePlatformNotSupported, "target worker %s does not support live VM migration", e.cfg.NodeID)
	}

	e.mu.Lock()
	if e.systemUpgrading {
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "target node is upgrading cladefs; try again shortly", Retryable: true}
	}
	if _, exists := e.workspaces[wsID]; exists {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s already exists on target node %s", wsID, e.cfg.NodeID)
	}
	e.mu.Unlock()

	// The records its log keeps beside it on the source node, whose log
	// goes on here: queries read a command's filter and terminal width from
	// them once the engine forgets it. Written before anything else, so a
	// failure leaves nothing to undo (the VM not yet resumed here, its
	// source still the one to resume); left behind by a later failure, they
	// are pruned as leftovers.
	for _, mc := range payload.GetCommands() {
		cmd := mc.GetCommand()
		if cmd == nil || (cmd.Filter == nil && !cmd.Tty) {
			continue
		}
		lp, err := e.logPath(cmd.Id)
		if err != nil {
			return nil, err
		}
		if err := cmdlog.WriteFilter(lp, cmd.Filter); err != nil {
			return nil, fmt.Errorf("record migrated command %s's output filter: %w", cmd.Id, err)
		}
		if cmd.Tty {
			if err := cmdlog.WriteTTYCols(lp, settle.ScreenCols); err != nil {
				return nil, fmt.Errorf("record migrated command %s's terminal width: %w", cmd.Id, err)
			}
		}
	}
	for _, mc := range payload.GetCommands() {
		lp, err := e.logPath(mc.GetCommand().GetId())
		if err != nil {
			return nil, err
		}
		if size, err := keptLogSize(lp); err != nil {
			return nil, err
		} else if size != mc.GetKeptLogSize() {
			return nil, api.Errorf(api.CodeConflict, "migrated command %s's kept log is %d bytes, and %d of it were copied here (WriteKeptLog)", mc.GetCommand().GetId(), mc.GetKeptLogSize(), size)
		}
	}

	start := e.now()
	disk := payload.GetDiskCell()
	diskRef, err := b.ImportWorkspaceCell(ctx, wsID, disk.GetTenant(), disk.GetCell(), payload.GetDiskCapacityBytes(), req.GetFencingToken())
	if err != nil {
		return nil, fmt.Errorf("import disk cell for workspace %s: %w", wsID, err)
	}

	dropImportedDisk := func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_ = b.DropWorkspaceCell(dctx, wsID)
		cancel()
	}

	if mvm := payload.GetVm(); mvm != nil {
		mem := mvm.GetMemoryCell()
		if mem == nil || mem.GetCell() == 0 || mem.GetVersion() == 0 {
			dropImportedDisk()
			return nil, api.Errorf(api.CodeInvalidArgs, "migrated VM payload for %s lacks memory cell version", wsID)
		}
		// A restored VM can resume commands before we persist its records.
		ids := migratedLaunches(payload.GetCommands())
		if err := e.recordLaunch(ids...); err != nil {
			dropImportedDisk()
			return nil, err
		}
		_, err := b.Manager().RestoreMigratedVM(ctx, vm.RestoreSpec{
			ID:            wsID,
			CellHostPath:  diskRef.CellID(),
			CladefsVMSock: b.currentStore().VMSock(),
			VMStateBytes:  mvm.GetVmState(),
			MemTenant:     mem.GetTenant(),
			MemCell:       mem.GetCell(),
			MemVersion:    mem.GetVersion(),
			VCPUs:         int(mvm.GetVcpus()),
			MemMiB:        int(mvm.GetMemMib()),
			CPUTemplate:   mvm.GetCpuTemplate(),
		})
		if err != nil {
			e.mu.Lock()
			for _, id := range ids {
				e.forgetLaunchLocked(id)
			}
			e.mu.Unlock()
			dropImportedDisk()
			return nil, fmt.Errorf("restore live-migrated VM %s: %w", wsID, err)
		}
	}

	ws := proto.Clone(payload.GetWorkspace()).(*pb.Workspace)
	ws.NodeId = e.cfg.NodeID
	ws.Runtime = runtime.KindVM
	ws.CladefsCell = &pb.CladefsCell{
		Tenant:     diskRef.Tenant,
		Cell:       diskRef.Cell,
		Arch:       e.resources.GetArch(),
		ForkedFrom: payload.GetWorkspace().GetCladefsCell().GetForkedFrom(),
	}
	ws.LastActiveAt = e.nowMs()

	w := &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace:        ws,
			Volume:           wsVolume(wsID),
			BaseSnapshot:     payload.GetBaseSnapshot(),
			Note:             payload.GetNote(),
			ThrowawayCommand: payload.GetThrowawayCommand(),
			CaptureBase:      true, // bucket-backed cell; DeleteWorkspace deletes it cleanly on release
			NoCapture:        true,
			BaseKey:          payload.GetBaseKey(),
			ScratchEpoch:     payload.GetScratchEpoch(),
			DiskReserveBytes: payload.GetDiskReserveBytes(),
			StepHashes:       maps.Clone(payload.GetStepHashes()),
			SetupHash:        payload.GetSetupHash(),
			FailedStepHashes: maps.Clone(payload.GetFailedStepHashes()),
		},
	}
	if mvm := payload.GetVm(); mvm != nil {
		w.vmUsed = mvm.GetVmUsed()
		w.vmBoot = unit.VMBoot{
			VCPUs:  int(mvm.GetBootVcpus()),
			MemMiB: int(mvm.GetBootMemMib()),
		}
	}

	importedCmds := make([]*pb.Command, 0, len(payload.GetCommands()))
	type pumpTarget struct {
		ref     cmdRef
		logPath string
	}
	var pumps []pumpTarget

	e.mu.Lock()
	e.workspaces[wsID] = w
	e.vmWorkspaces.Store(wsID, struct{}{})
	e.saveWorkspace(w, change{what: "migrated", detail: "imported workspace from live migration"})

	for _, mc := range payload.GetCommands() {
		if mc.GetCommand() == nil {
			continue
		}
		cmd := proto.Clone(mc.GetCommand()).(*pb.Command)
		cmd.NodeId = e.cfg.NodeID
		cmd.Runtime = runtime.KindVM
		c := &command{
			rec: &pb.CommandRecord{
				Command:            cmd,
				RepoId:             mc.GetRepoId(),
				Project:            mc.GetProject(),
				Agent:              mc.GetAgent(),
				Volume:             wsVolume(wsID),
				Dir:                mc.GetDir(),
				Env:                slices.Clone(mc.GetEnv()),
				PeakMemoryBytes:    mc.GetPeakMemoryBytes(),
				PeakHeldBytes:      mc.GetPeakHeldBytes(),
				SyncedAtOffset:     mc.GetSyncedAtOffset(),
				NoCapture:          mc.GetNoCapture(),
				SetupRevision:      mc.GetSetupRevision(),
				SetupStepHashes:    maps.Clone(mc.GetSetupStepHashes()),
				WaitedAt:           mc.GetWaitedAt(),
				UncountedWaitMs:    mc.GetUncountedWaitMs(),
				UncountedWaitSince: mc.GetUncountedWaitSince(),
				ProgressToken:      mc.GetProgressToken(),
				KeptState:          clone(mc.GetKeptState()),
			},
		}
		if e.progress != nil && c.rec.ProgressToken != "" {
			e.registerProgress(c)
		}
		e.commands[cmd.Id] = c
		e.saveCommand(c, change{what: "migrated", detail: "adopted command from live migration"})
		importedCmds = append(importedCmds, proto.Clone(cmd).(*pb.Command))
		if started(cmd.State) && e.guest != nil {
			if lp, lerr := e.logPath(cmd.Id); lerr == nil {
				pumps = append(pumps, pumpTarget{ref: e.ref(c), logPath: lp})
			}
		}
	}
	e.mu.Unlock()

	for _, pt := range pumps {
		e.guest.register(pt.ref, pt.logPath)
	}
	e.stepSoon()

	slog.Info("imported migrated workspace", "workspace", wsID, "live", payload.GetVm() != nil, "commands", len(importedCmds))
	return &pb.ImportWorkspaceMigrationResponse{
		Workspace:     proto.Clone(ws).(*pb.Workspace),
		Commands:      importedCmds,
		RestoreMillis: e.now().Sub(start).Milliseconds(),
	}, nil
}

// FinalizeWorkspaceMigration tears down the paused source VM, drops the local
// copy of the handed-over disk cell (preserving the bucket copy now owned by
// the target), deletes the temporary source memory cell, and forgets the
// workspace and its migrated commands on this source worker.
func (e *Engine) FinalizeWorkspaceMigration(ctx context.Context, req *pb.FinalizeWorkspaceMigrationRequest) (*pb.FinalizeWorkspaceMigrationResponse, error) {
	wsID := req.GetWorkspaceId()
	b := e.cfg.VM

	e.mu.Lock()
	w, ok := e.workspaces[wsID]
	if !ok {
		e.mu.Unlock()
		return &pb.FinalizeWorkspaceMigrationResponse{}, nil
	}
	var toForget []*command
	for _, c := range e.commands {
		if c.cmd().WorkspaceId == wsID {
			toForget = append(toForget, c)
		}
	}
	e.mu.Unlock()

	if e.guest != nil {
		for _, c := range toForget {
			e.guest.unregister(c.unitName())
		}
		e.guest.forgetVMCgroup(wsID)
	}

	if b != nil {
		if mgr := b.Manager(); mgr != nil && mgr.Get(wsID) != nil {
			if err := mgr.KillMigratedVM(ctx, wsID); err != nil {
				slog.Warn("kill paused source VM after migration finalize", "workspace", wsID, "err", err)
			}
		}
		if err := b.DropWorkspaceCell(ctx, wsID); err != nil {
			slog.Warn("drop local disk cell after migration finalize", "workspace", wsID, "err", err)
		}
	}

	e.mu.Lock()
	for _, c := range toForget {
		if cur, exists := e.commands[c.cmd().Id]; exists && cur == c {
			delete(e.commands, c.cmd().Id)
			e.deleteCommand(c)
			e.forgetLaunchLocked(c.cmd().Id)
		}
	}
	if cur, exists := e.workspaces[wsID]; exists && cur == w {
		delete(e.workspaces, wsID)
		e.vmWorkspaces.Delete(wsID)
		e.deleteWorkspace(w)
	}
	e.mu.Unlock()
	e.stepSoon()

	slog.Info("finalized migrated workspace on source", "workspace", wsID, "commands", len(toForget))
	return &pb.FinalizeWorkspaceMigrationResponse{}, nil
}

// AbortWorkspaceMigration rolls back an in-flight migration on the source
// worker: re-fences the disk cell if needed, reopens rootfs and resumes the
// paused VM, restarts guest log pumping, and clears the migrating flag so the
// workload continues running on the source node.
func (e *Engine) AbortWorkspaceMigration(ctx context.Context, req *pb.AbortWorkspaceMigrationRequest) (*pb.AbortWorkspaceMigrationResponse, error) {
	wsID := req.GetWorkspaceId()
	b := e.cfg.VM

	e.mu.Lock()
	w, ok := e.workspaces[wsID]
	if !ok || !w.migrating {
		e.mu.Unlock()
		return &pb.AbortWorkspaceMigrationResponse{}, nil
	}
	w.migrationOp = true
	frozen := w.migrationFrozen
	vmFrozen := w.migrationVMFrozen
	var startedCmds []*command
	for _, c := range e.commands {
		if c.cmd().WorkspaceId == wsID && started(c.cmd().State) {
			startedCmds = append(startedCmds, c)
		}
	}
	e.mu.Unlock()

	var firstErr error
	var diskAbortErr error
	if b != nil {
		if err := b.AbortWorkspaceDiskPromotion(ctx, wsID, req.GetFencingToken()); err != nil {
			diskAbortErr = err
			if firstErr == nil {
				firstErr = err
			}
		}
		// Only reopen rootfs & resume a VM that FreezeForMigration actually
		// suspended (vmFrozen), when disk ownership was not lost to the target
		// node (or controller explicitly provided a re-fencing token). Calling
		// AbortFrozenMigration on a VM that failed before suspending (e.g.
		// nested KVM) or was already resumed returns FailedPrecondition
		// ("MACHINE_STATE_RUNNING, not SUSPENDED").
		canResumeVM := diskAbortErr == nil || req.GetFencingToken() > 0
		if vmFrozen && canResumeVM && b.Manager() != nil && b.Manager().Get(wsID) != nil {
			if err := b.Manager().AbortFrozenMigration(ctx, wsID); err != nil {
				if firstErr == nil {
					firstErr = err
				} else {
					firstErr = errors.Join(firstErr, err)
				}
			}
		}
	}

	if e.guest != nil && frozen && (diskAbortErr == nil || req.GetFencingToken() > 0) {
		for _, c := range startedCmds {
			if lp, lerr := e.logPath(c.cmd().Id); lerr == nil {
				e.guest.register(e.ref(c), lp)
			}
		}
	}

	e.mu.Lock()
	w.migrating = false
	w.migrationColdOnly = false
	w.migrationFrozen = false
	w.migrationVMFrozen = false
	w.migrationOp = false
	w.migratingSince = time.Time{}
	e.notify()
	e.mu.Unlock()
	e.changed()
	e.stepSoon()

	if firstErr != nil {
		return nil, fmt.Errorf("abort migration of workspace %s: %w", wsID, firstErr)
	}
	slog.Info("aborted workspace migration; resumed on source", "workspace", wsID)
	return &pb.AbortWorkspaceMigrationResponse{}, nil
}

// reapStaleMigrations aborts workspace migrations orphaned by a controller
// restart or disconnect: a prepared migration that sees no Freeze/Abort within
// stalePreparedMigrationAfter (30s), or a frozen one that sees no
// Finalize/Abort within staleFrozenMigrationAfter (3m), is aborted without
// re-fencing so the workspace and worker restart holds never wedge forever.
func (e *Engine) reapStaleMigrations(ctx context.Context) {
	type stale struct {
		wsID   string
		frozen bool
	}
	e.mu.Lock()
	now := e.now()
	var list []stale
	for wsID, w := range e.workspaces {
		if !w.migrating || w.migrationOp || w.migratingSince.IsZero() {
			continue
		}
		limit := stalePreparedMigrationAfter
		if w.migrationFrozen {
			limit = staleFrozenMigrationAfter
		}
		if now.Sub(w.migratingSince) > limit {
			list = append(list, stale{wsID: wsID, frozen: w.migrationFrozen})
		}
	}
	e.mu.Unlock()
	for _, s := range list {
		_, err := e.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: s.wsID})
		slog.Warn("aborted stale workspace migration after controller inactivity", "workspace", s.wsID, "frozen", s.frozen, "err", err)
	}
}

func migratedLaunches(commands []*pb.MigratedCommand) []string {
	var ids []string
	for _, mc := range commands {
		if cmd := mc.GetCommand(); cmd != nil && started(cmd.State) {
			ids = append(ids, cmd.Id)
		}
	}
	return ids
}
