package worker

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/settle"
)

// PreCopyWorkspace copies what the cells of a workspace that is to move here
// have so far (AllowWorkspacePreCopy), so that little is left to copy once its
// VM is suspended.
func (e *Engine) PreCopyWorkspace(ctx context.Context, req *pb.PreCopyWorkspaceRequest) (*pb.PreCopyWorkspaceResponse, error) {
	if e.cfg.VM == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "target worker has no cladefs VM backend")
	}
	var copied atomic.Uint64
	err := eachCell(req.GetCells(), func(m *pb.CellMove) error {
		n, err := e.cfg.VM.currentStore().PreCopyHandover(ctx, handoverOf(m), req.GetSourcePeerAddr(), preCopyRounds, preCopyEnough)
		copied.Add(n)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &pb.PreCopyWorkspaceResponse{CopiedBytes: int64(copied.Load())}, nil
}

// ImportWorkspaceMigration takes over a workspace that another node froze: its
// cells first, whereupon it is this node's, and then its VM goes on here.
// Asked again, it goes on with what is left to do.
func (e *Engine) ImportWorkspaceMigration(ctx context.Context, req *pb.ImportWorkspaceMigrationRequest) (*pb.ImportWorkspaceMigrationResponse, error) {
	payload := req.GetPayload()
	wsID, cells := payload.GetWorkspace().GetId(), payload.GetCells()
	if want := 1 + min(1, len(payload.GetVm().GetState())); wsID == "" || len(cells) != want {
		return nil, api.Errorf(api.CodeInvalidArgs, "migration payload has %d cells, want %d, of a workspace", len(cells), want)
	}
	b := e.cfg.VM
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "target worker has no cladefs VM backend")
	}
	if payload.GetVm() != nil && (!b.CanSuspend() || b.Manager().Config().NestedKVM) {
		return nil, api.Errorf(api.CodePlatformNotSupported, "worker %s cannot go on with a suspended VM", e.cfg.NodeID).
			WithSuggestion("move the workspace once nothing runs in it")
	}
	start := e.now()

	e.mu.Lock()
	w := e.workspaces[wsID]
	switch {
	case e.importing[wsID]:
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "workspace " + wsID + " is being imported already", Retryable: true}
	case w != nil && len(w.rec.GetMove()) > 0:
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s is still moving away from node %s", wsID, e.cfg.NodeID)
	case w == nil && e.systemUpgrading:
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "target node is upgrading cladefs; try again shortly", Retryable: true}
	}
	e.importing[wsID] = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.importing, wsID)
		e.mu.Unlock()
	}()

	if w == nil {
		// First, so that a failure leaves the source the one to go on. Left
		// behind by a later one, they are pruned as leftovers.
		if err := e.importLogs(payload.GetCommands()); err != nil {
			return nil, err
		}
		if err := receiveCells(ctx, b.currentStore(), cells, req.GetSourcePeerAddr()); err != nil {
			return nil, fmt.Errorf("receive the cells of workspace %s: %w", wsID, err)
		}
		var err error
		if w, err = e.adopt(payload); err != nil {
			return nil, err
		}
	}
	res := &pb.ImportWorkspaceMigrationResponse{}
	if err := e.arrive(ctx, w); err != nil {
		slog.Error("a workspace moved here, but its VM cannot go on here", "workspace", wsID, "err", err)
		res.ResumeError = err.Error()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	res.Workspace = clone(w.ws())
	for _, c := range e.commands {
		if c.cmd().WorkspaceId == wsID {
			res.Commands = append(res.Commands, clone(c.cmd()))
		}
	}
	res.RestoreMillis = e.now().Sub(start).Milliseconds()
	slog.Info("imported migrated workspace", "workspace", wsID, "live", payload.GetVm() != nil, "commands", len(res.Commands))
	return res, nil
}

// arrive has w, which is this node's, go on here, if it does not yet.
func (e *Engine) arrive(ctx context.Context, w *workspace) error {
	w.vm.Lock()
	defer w.vm.Unlock()
	e.mu.Lock()
	arriving := w.migrating
	if arriving {
		w.migrationOps++
	}
	e.mu.Unlock()
	if !arriving {
		return nil
	}
	defer e.endMoveStep(w)
	if err := e.resumeSuspended(ctx, w); err != nil {
		return err
	}
	e.endMove(w)
	return nil
}

// importLogs readies the logs of the commands that move here, of which the
// controller has copied the kept ones.
func (e *Engine) importLogs(commands []*pb.MigratedCommand) error {
	// The records its log keeps beside it on the source node, whose log
	// goes on here: queries read a command's filter and terminal width from
	// them once the engine forgets it.
	for _, mc := range commands {
		cmd := mc.GetCommand()
		if cmd == nil || (cmd.Filter == nil && !cmd.Tty) {
			continue
		}
		lp, err := e.logPath(cmd.Id)
		if err != nil {
			return err
		}
		if err := cmdlog.WriteFilter(lp, cmd.Filter); err != nil {
			return fmt.Errorf("record migrated command %s's output filter: %w", cmd.Id, err)
		}
		if cmd.Tty {
			if err := cmdlog.WriteTTYCols(lp, settle.ScreenCols); err != nil {
				return fmt.Errorf("record migrated command %s's terminal width: %w", cmd.Id, err)
			}
		}
	}
	for _, mc := range commands {
		lp, err := e.logPath(mc.GetCommand().GetId())
		if err != nil {
			return err
		}
		if size, err := keptLogSize(lp); err != nil {
			return err
		} else if size != mc.GetKeptLogSize() {
			return api.Errorf(api.CodeConflict, "migrated command %s's kept log is %d bytes, and %d of it were copied here (WriteKeptLog)", mc.GetCommand().GetId(), mc.GetKeptLogSize(), size)
		}
	}
	return nil
}

// adopt makes the workspace that payload holds, whose cells are here, this
// node's, frozen as it is.
func (e *Engine) adopt(payload *pb.MigrationPayload) (*workspace, error) {
	wsID, disk := payload.GetWorkspace().GetId(), payload.GetCells()[0]
	ws := clone(payload.GetWorkspace())
	ws.NodeId = e.cfg.NodeID
	ws.Runtime = runtime.KindVM
	ws.CladefsCell = &pb.CladefsCell{
		Tenant:       disk.GetTenant(),
		Cell:         disk.GetCell(),
		FencingToken: disk.GetTargetToken(),
		Arch:         e.resources.GetArch(),
		ForkedFrom:   payload.GetWorkspace().GetCladefsCell().GetForkedFrom(),
	}
	ws.LastActiveAt = e.nowMs()
	w := &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace:           ws,
			Volume:              wsVolume(wsID),
			BaseSnapshot:        payload.GetBaseSnapshot(),
			Note:                payload.GetNote(),
			ThrowawayCommand:    payload.GetThrowawayCommand(),
			CaptureBase:         payload.GetCaptureBase(),
			PreserveCaptureCell: payload.GetPreserveCaptureCell(),
			NoCapture:           payload.GetNoCapture(),
			BaseKey:             payload.GetBaseKey(),
			ScratchEpoch:        payload.GetScratchEpoch(),
			DiskReserveBytes:    payload.GetDiskReserveBytes(),
			StepHashes:          maps.Clone(payload.GetStepHashes()),
			SetupHash:           payload.GetSetupHash(),
			FailedStepHashes:    maps.Clone(payload.GetFailedStepHashes()),
			Suspended:           clone(payload.GetVm()),
		},
	}
	w.freezeLocked(e.now())
	e.cfg.VM.RestoreWorkspaceCell(wsID, ws.CladefsCell, disk.GetTargetToken() != 0, w.rec.PreserveCaptureCell)
	// Its VM can run commands on before their records are saved.
	if err := e.recordLaunch(migratedLaunches(payload.GetCommands())...); err != nil {
		return nil, err
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.saveWorkspace(w, change{what: "migrated", detail: "imported workspace from live migration"}) {
		e.cfg.VM.takeDisk(wsID)
		return nil, api.Errorf(api.CodeInternal, "could not record workspace %s on this node", wsID)
	}
	e.workspaces[wsID] = w
	e.vmWorkspaces.Store(wsID, struct{}{})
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
	}
	return w, nil
}

// freezeLocked has w start nothing, and its commands not be looked at, until
// endMove. Call with e.mu held, or before others know of w.
func (w *workspace) freezeLocked(now time.Time) {
	w.migrating, w.migrationFrozen, w.migrationCut = true, true, true
	w.migratingSince = now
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
