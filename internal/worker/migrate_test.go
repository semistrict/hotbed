package worker

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/settle"
)

func TestEngineColdWorkspaceMigrationAndAbort(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	// Shared fake CladeFS server across source and target engines so TakeCell /
	// PlaceCell / PromoteEphemeralCell operate on the same cell registry.
	capi := newStrictVMCladefsClient()
	srcVMB, _ := newTestVMBackend(t, capi, newFakeVMLauncher())
	dstVMB, _ := newTestVMBackend(t, capi, newFakeVMLauncher())

	// Seed a provisioned base image so scratch workspaces fork cleanly.
	srcVMB.imagesMu.Lock()
	srcVMB.baseImages[srcVMB.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	srcVMB.imagesMu.Unlock()

	srcUnits := &fake.Units{}
	dstUnits := &fake.Units{}
	t.Cleanup(srcUnits.Close)
	t.Cleanup(dstUnits.Close)

	srcEng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-src",
		Host:             "vm-src",
		ControllerNodeID: "ctrl-1",
		Store:            &fake.Store{Root: t.TempDir()},
		VM:               srcVMB,
		Units:            srcUnits,
		System:           fake.NewSystem(),
	})
	if err != nil {
		t.Fatalf("NewEngine src: %v", err)
	}
	t.Cleanup(func() { srcEng.Close() })

	dstEng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-dst",
		Host:             "vm-dst",
		ControllerNodeID: "ctrl-1",
		Store:            &fake.Store{Root: t.TempDir()},
		VM:               dstVMB,
		Units:            dstUnits,
		System:           fake.NewSystem(),
	})
	if err != nil {
		t.Fatalf("NewEngine dst: %v", err)
	}
	t.Cleanup(func() { dstEng.Close() })

	// 1. Create a scratch workspace on source (idle, no live VM yet).
	ws, err := srcEng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-mig-1",
		SessionId: "s-mig",
		Agent:     "agent-1",
		Project:   &pb.HostedProject{Name: "scratch"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if ws.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("state = %v, want IDLE", ws.State)
	}

	// 1b. While a live command is running in a VM on a VMM without live-migration
	// support, PrepareWorkspaceMigration must refuse (no silent fallback that kills live state).
	srcEng.mu.Lock()
	srcEng.commands["cmd-live"] = &command{rec: &pb.CommandRecord{Command: &pb.Command{
		Id: "cmd-live", WorkspaceId: "ws-mig-1", SessionId: "s-mig", State: running,
	}}}
	srcEng.mu.Unlock()
	if _, err := srcEng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 9,
	}); api.CodeOf(err) != api.CodePlatformNotSupported {
		t.Fatalf("PrepareWorkspaceMigration with live command on unsupported VMM = %v, want PLATFORM_NOT_SUPPORTED", err)
	}
	srcEng.mu.Lock()
	delete(srcEng.commands, "cmd-live")
	srcEng.mu.Unlock()

	// 1b-2. While promoteChecking is active (background auto-capture checking
	// cell own bytes), PrepareWorkspaceMigration returns Conflict instead of
	// racing promotion.
	srcEng.mu.Lock()
	srcEng.workspaces["ws-mig-1"].promoteChecking = true
	srcEng.mu.Unlock()
	if _, err := srcEng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 9,
	}); api.CodeOf(err) != api.CodeConflict {
		t.Fatalf("PrepareWorkspaceMigration while promoteChecking = %v, want CONFLICT", err)
	}
	srcEng.mu.Lock()
	srcEng.workspaces["ws-mig-1"].promoteChecking = false
	srcEng.mu.Unlock()

	// 1c. Once idle (no live command or open shell), PrepareWorkspaceMigration cleanly
	// stops any warm idle VM and cold-migrates disk-only without live-migration VMM support.
	prep1, err := srcEng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 10,
	})
	if err != nil {
		t.Fatalf("PrepareWorkspaceMigration (idle warm VM -> cold abort test): %v", err)
	}
	if prep1.HasLiveVm {
		t.Fatalf("HasLiveVm = true for idle workspace, want false")
	}
	if srcVMB.Manager().Get("ws-mig-1") != nil {
		t.Fatalf("expected idle warm VM to be stopped during cold migration prepare")
	}
	if _, err := srcEng.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 11,
	}); err != nil {
		t.Fatalf("FreezeWorkspaceMigration (abort test): %v", err)
	}
	if _, err := srcEng.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 12,
	}); err != nil {
		t.Fatalf("AbortWorkspaceMigration: %v", err)
	}
	gotSrc, err := srcEng.Workspace("ws-mig-1")
	if err != nil || gotSrc.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("after abort Workspace = (%+v, %v), want IDLE", gotSrc, err)
	}

	// 3. Full cold migration: Prepare -> Freeze -> Import -> Finalize.
	if _, err := srcEng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 20,
	}); err != nil {
		t.Fatalf("PrepareWorkspaceMigration: %v", err)
	}
	frozen, err := srcEng.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 21,
	})
	if err != nil {
		t.Fatalf("FreezeWorkspaceMigration: %v", err)
	}
	if frozen.Payload == nil || frozen.Payload.DiskCell == nil || frozen.Payload.DiskCell.Cell == 0 {
		t.Fatalf("FreezeWorkspaceMigration payload missing DiskCell: %+v", frozen.Payload)
	}

	// A command it ran with a filter, in a terminal: what its log kept
	// beside it on the source must be kept beside it on the target, where
	// queries read it once the engine forgets the command.
	filter := &pb.OutputFilter{Grep: []string{"FAIL"}, Tail: 5}
	frozen.Payload.Commands = append(frozen.Payload.Commands, &pb.MigratedCommand{Command: &pb.Command{
		Id: "c-mig-f", WorkspaceId: "ws-mig-1", State: succeeded, Tty: true, Filter: filter,
	}})

	imported, err := dstEng.ImportWorkspaceMigration(ctx, &pb.ImportWorkspaceMigrationRequest{
		Payload:      frozen.Payload,
		FencingToken: 22,
	})
	if err != nil {
		t.Fatalf("ImportWorkspaceMigration: %v", err)
	}
	if lp, err := dstEng.logPath("c-mig-f"); err != nil {
		t.Fatal(err)
	} else if got, err := cmdlog.ReadFilter(lp); err != nil || !proto.Equal(got, filter) {
		t.Errorf("migrated command's filter on the target = %v (%v), want %v", got, err, filter)
	} else if cols := cmdlog.ReadTTYCols(lp); cols != settle.ScreenCols {
		t.Errorf("migrated command's terminal width on the target = %d, want %d", cols, settle.ScreenCols)
	}
	if imported.Workspace == nil || imported.Workspace.Id != "ws-mig-1" {
		t.Fatalf("imported workspace = %+v, want ws-mig-1", imported.Workspace)
	}

	if _, err := srcEng.FinalizeWorkspaceMigration(ctx, &pb.FinalizeWorkspaceMigrationRequest{
		WorkspaceId: "ws-mig-1",
	}); err != nil {
		t.Fatalf("FinalizeWorkspaceMigration: %v", err)
	}

	// Source no longer has ws-mig-1, and bucket cell was NOT deleted!
	if _, err := srcEng.Workspace("ws-mig-1"); err == nil {
		t.Fatal("source still has ws-mig-1 after FinalizeWorkspaceMigration")
	}
	capi.mu.Lock()
	for _, delID := range capi.deleted {
		if delID == frozen.Payload.DiskCell.Cell {
			t.Fatalf("FinalizeWorkspaceMigration deleted migrated disk cell %d!", delID)
		}
	}
	capi.mu.Unlock()

	// Target owns ws-mig-1 cleanly.
	gotDst, err := dstEng.Workspace("ws-mig-1")
	if err != nil {
		t.Fatalf("target Workspace: %v", err)
	}
	if gotDst.SessionId != "s-mig" {
		t.Fatalf("target SessionId = %q, want s-mig", gotDst.SessionId)
	}

	// 4. Repeated cold migration back (dst -> src) works seamlessly on the
	// already-promoted bucket-backed cell.
	prep2, err := dstEng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 30,
	})
	if err != nil || prep2.HasLiveVm {
		t.Fatalf("second PrepareWorkspaceMigration = (%+v, %v), want cold success", prep2, err)
	}
	frozen2, err := dstEng.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 31,
	})
	if err != nil {
		t.Fatalf("second FreezeWorkspaceMigration: %v", err)
	}
	if _, err := srcEng.ImportWorkspaceMigration(ctx, &pb.ImportWorkspaceMigrationRequest{
		Payload:      frozen2.Payload,
		FencingToken: 32,
	}); err != nil {
		t.Fatalf("second ImportWorkspaceMigration: %v", err)
	}
	if _, err := dstEng.FinalizeWorkspaceMigration(ctx, &pb.FinalizeWorkspaceMigrationRequest{
		WorkspaceId: "ws-mig-1",
	}); err != nil {
		t.Fatalf("second FinalizeWorkspaceMigration: %v", err)
	}
	if gotBack, err := srcEng.Workspace("ws-mig-1"); err != nil || gotBack.SessionId != "s-mig" {
		t.Fatalf("after round-trip srcEng.Workspace = (%+v, %v), want s-mig", gotBack, err)
	}
}

// PrepareWorkspaceMigration waits for an in-flight idle VM retirement
// (w.vmRetiring) instead of failing with a retryable conflict that forces the
// controller to skip automatic migration and keep the workspace on a busy node.
// It also holds off background auto-capture during the handoff so retireOneVM
// cannot race ahead into capture before migration claims the workspace.
func TestPrepareWorkspaceMigrationWaitsForRetiringVM(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, capi, newFakeVMLauncher())
	vmb.imagesMu.Lock()
	vmb.baseImages[vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	vmb.imagesMu.Unlock()

	units := &fake.Units{}
	t.Cleanup(units.Close)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-retire",
		Host:             "vm-retire",
		ControllerNodeID: "ctrl-1",
		Store:            &fake.Store{Root: t.TempDir()},
		VM:               vmb,
		Units:            units,
		System:           fake.NewSystem(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-retire",
		SessionId: "s-retire",
		Agent:     "agent-1",
		Project:   &pb.HostedProject{Name: "scratch"},
	}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	// Simulate an in-flight retireOneVM holding w.vm exclusively.
	eng.mu.Lock()
	w := eng.workspaces["ws-retire"]
	w.vm.Lock()
	w.vmRetiring = true
	w.vmRetireDone = make(chan struct{})
	w.capturePending = true
	w.rec.CaptureBase = true
	eng.mu.Unlock()

	type res struct {
		prep *pb.PrepareWorkspaceMigrationResponse
		err  error
	}
	done := make(chan res, 1)
	go func() {
		prep, err := eng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
			WorkspaceId:  "ws-retire",
			FencingToken: 42,
		})
		done <- res{prep, err}
	}()

	// Wait until PrepareWorkspaceMigration is parked on w.vmRetireDone.
	deadline := time.Now().Add(2 * time.Second)
	for {
		eng.mu.Lock()
		waiters := w.migrationWaiters
		eng.mu.Unlock()
		if waiters == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("PrepareWorkspaceMigration did not wait on vmRetireDone")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Finish retirement and call maybeStartCaptureLocked just as retireOneVM
	// does: auto-capture must defer to the waiting migration.
	eng.mu.Lock()
	w.finishRetirementLocked()
	eng.maybeStartCaptureLocked(w)
	capturing := w.capturing
	eng.mu.Unlock()
	if capturing {
		t.Fatal("maybeStartCaptureLocked started capture while migrationWaiters > 0")
	}

	got := <-done
	if got.err != nil {
		t.Fatalf("PrepareWorkspaceMigration after vmRetiring finished: %v", got.err)
	}
	if got.prep.GetHasLiveVm() {
		t.Fatalf("PrepareWorkspaceMigration HasLiveVm = true, want false")
	}

	// Abort so we can also verify context cancellation while waiting.
	if _, err := eng.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: "ws-retire"}); err != nil {
		t.Fatalf("AbortWorkspaceMigration: %v", err)
	}
	eng.mu.Lock()
	w.vm.Lock()
	w.vmRetiring = true
	w.vmRetireDone = make(chan struct{})
	eng.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if _, err := eng.PrepareWorkspaceMigration(cctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId:  "ws-retire",
		FencingToken: 43,
	}); err == nil {
		t.Fatal("PrepareWorkspaceMigration with canceled ctx succeeded, want error")
	}
	eng.mu.Lock()
	waitersAfterCancel := w.migrationWaiters
	w.finishRetirementLocked()
	eng.mu.Unlock()
	if waitersAfterCancel != 0 {
		t.Fatalf("migrationWaiters after cancel = %d, want 0", waitersAfterCancel)
	}
}
