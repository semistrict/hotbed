package worker

import (
	"testing"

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

	// 1b. While a live VM is running on a VMM without live-migration support,
	// PrepareWorkspaceMigration must refuse (no silent fallback that kills VM state).
	if _, err := srcEng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 9,
	}); api.CodeOf(err) != api.CodePlatformNotSupported {
		t.Fatalf("PrepareWorkspaceMigration with unsupported live VM = %v, want PLATFORM_NOT_SUPPORTED", err)
	}

	// Stop the VM so ws-mig-1 is a cold (disk-only) workspace.
	if err := srcVMB.StopVM(ctx, "ws-mig-1"); err != nil {
		t.Fatalf("StopVM: %v", err)
	}

	// 2. Prepare -> Freeze -> Abort leaves workspace healthy and usable on source.
	prep1, err := srcEng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId:  "ws-mig-1",
		FencingToken: 10,
	})
	if err != nil {
		t.Fatalf("PrepareWorkspaceMigration (abort test): %v", err)
	}
	if prep1.HasLiveVm {
		t.Fatalf("HasLiveVm = true for idle workspace, want false")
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
}
