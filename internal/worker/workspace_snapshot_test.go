package worker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/httpx"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/unit"
)

func TestEngineSnapshotFromSnapshotAndScratchWorkspace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	// Seed a provisioned base image so scratch workspaces fork without building one.
	vmb.imagesMu.Lock()
	vmb.baseImages[vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	vmb.imagesMu.Unlock()

	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-snap",
		Host:             "vm-snap",
		ControllerNodeID: "ctrl-1",
		Store:            store,
		VM:               vmb,
		Units:            units,
		System:           fake.NewSystem(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	// Worker advertises both snapshots and http-proxy capabilities.
	if !hasCap(eng.resources.GetCapabilities(), "snapshots") || !hasCap(eng.resources.GetCapabilities(), "http-proxy") {
		t.Fatalf("capabilities = %v, want snapshots and http-proxy", eng.resources.GetCapabilities())
	}

	// 1. Repo-less / scratch project workspace fast-paths straight to provisioned base image.
	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-scratch",
		SessionId: "s1",
		Agent:     "agent-1",
		Project:   &pb.HostedProject{Name: "scratch"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace scratch: %v", err)
	}
	ws = waitForWorkspaceIdle(t, eng, ws)

	// 2. Snapshot the scratch workspace (keeping it live).
	snap, err := eng.SnapshotWorkspace(ctx, &pb.SnapshotWorkspaceRequest{
		WorkspaceId:  "ws-scratch",
		SnapshotId:   "snap-one",
		Name:         "checkpoint-1",
		FencingToken: 77,
	})
	if err != nil {
		t.Fatalf("SnapshotWorkspace: %v", err)
	}
	if snap.Id != "snap-one" || snap.Name != "checkpoint-1" || snap.Project != "scratch" || snap.Cell == nil || snap.Cell.Version == 0 || snap.Cell.FencingToken != 77 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// 3. Fork a second workspace directly from the snapshot cell.
	forked, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:               "ws-forked",
		SessionId:        "s2",
		Agent:            "agent-2",
		Project:          &pb.HostedProject{Name: "scratch"},
		FromSnapshot:     snap.Id,
		FromSnapshotCell: snap.Cell,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace from_snapshot: %v", err)
	}
	forked = waitForWorkspaceIdle(t, eng, forked)
	if forked.BaseId != "snap-one" {
		t.Fatalf("forked workspace = %+v, want BaseId=snap-one", forked)
	}
	if forked.CaptureBase {
		t.Fatal("workspace forked from snapshot must never auto-capture as project base")
	}

	// 4. Gone snapshot must fail hard — never fall back to bare OS base image.
	capi.mu.Lock()
	capi.forkHook = func(_ context.Context, req *cladefsdv1.ForkCellRequest) error {
		if req.GetCell() == 55555 {
			return status.Error(codes.NotFound, "snapshot cell deleted")
		}
		return nil
	}
	capi.mu.Unlock()
	goneWS, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:               "ws-gone-snap",
		SessionId:        "s3",
		Agent:            "agent-3",
		Project:          &pb.HostedProject{Name: "scratch"},
		FromSnapshot:     "snap-gone",
		FromSnapshotCell: &pb.CladefsCell{Tenant: 1, Cell: 55555, Version: 1},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace gone snapshot RPC err: %v", err)
	}
	if goneWS.State != pb.WorkspaceState_WORKSPACE_STATE_FAILED || !strings.Contains(goneWS.Reason, "snap-gone") {
		t.Fatalf("expected FAILED workspace naming snap-gone, got state=%v reason=%q", goneWS.State, goneWS.Reason)
	}

	// 5. DeleteWorkspaceSnapshot via Service refuses non-controller callers.
	svc := &Service{E: eng}
	nonCtrlCtx := httpx.WithPeer(ctx, httpx.Peer{NodeID: "other", Login: "someone"})
	if _, err := svc.DeleteWorkspaceSnapshot(nonCtrlCtx, &pb.DeleteWorkspaceSnapshotRequest{Id: snap.Id, Cell: snap.Cell}); api.CodeOf(err) != api.CodeNotAuthorized {
		t.Fatalf("non-controller DeleteWorkspaceSnapshot err = %v, want CodeNotAuthorized", err)
	}
	ctrlCtx := httpx.WithPeer(ctx, httpx.Peer{NodeID: "ctrl-1", Login: "owner"})
	if resp, err := svc.DeleteWorkspaceSnapshot(ctrlCtx, &pb.DeleteWorkspaceSnapshotRequest{Id: snap.Id, Cell: snap.Cell}); err != nil || !resp.Deleted {
		t.Fatalf("controller DeleteWorkspaceSnapshot = %+v, %v", resp, err)
	}

	// 6. Legacy removed-kind (fxfs) snapshot/capture cells must be given up cleanly
	// instead of returning an error that retries forever.
	capi.mu.Lock()
	capi.createHook = func(_ context.Context, req *cladefsdv1.CreateCellRequest) error {
		if req.GetCell() == 77777 {
			return status.Error(codes.AlreadyExists, "EEXIST (errno 17): the cell is of kind fxfs")
		}
		return nil
	}
	capi.mu.Unlock()
	legacyCell := &pb.CladefsCell{Tenant: 1, Cell: 77777, Version: 1}
	if resp, err := svc.DeleteWorkspaceSnapshot(ctrlCtx, &pb.DeleteWorkspaceSnapshotRequest{Id: "snap-legacy-fxfs", Cell: legacyCell}); err != nil || !resp.Deleted {
		t.Fatalf("DeleteWorkspaceSnapshot(legacy fxfs) = %+v, %v; want Deleted=true, nil err", resp, err)
	}
	if resp, err := eng.DeleteWorkspaceCapture(ctx, &pb.DeleteWorkspaceCaptureRequest{Id: "cap-legacy-fxfs", Cell: legacyCell}); err != nil || !resp.Deleted {
		t.Fatalf("DeleteWorkspaceCapture(legacy fxfs) = %+v, %v; want Deleted=true, nil err", resp, err)
	}
}

func hasCap(caps []string, want string) bool {
	for _, c := range caps {
		if c == want {
			return true
		}
	}
	return false
}

func TestEnginePutAndDeleteFileHostConfined(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	eng, err := NewEngine(ctx, EngineConfig{
		Dir:       t.TempDir(),
		NodeID:    "n-files",
		Host:      "host-files",
		Store:     store,
		BaseImage: fake.BaseImage(store),
		Units:     units,
		System:    fake.NewSystem(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	// Create a fake idle workspace backed by a real volume directory.
	vol := wsVolume("ws-files")
	volPath := eng.volPath(vol)
	if err := os.MkdirAll(filepath.Join(volPath, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.workspaces["ws-files"] = &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{Id: "ws-files", Project: "p", State: idle, Runtime: runtime.KindCladefs},
			Volume:    vol,
		},
	}
	eng.mu.Unlock()

	// Relative path resolves under /work.
	putResp, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId:  "ws-files",
		Path:         "sub/data.bin",
		Data:         []byte{0x00, 0xde, 0xad, 0xbe, 0xef},
		Mode:         0o640,
		MkdirParents: true,
	})
	if err != nil {
		t.Fatalf("PutFile relative: %v", err)
	}
	if putResp.Path != "/work/sub/data.bin" || putResp.SizeBytes != 5 {
		t.Fatalf("PutFile resp = %+v", putResp)
	}
	got, err := os.ReadFile(filepath.Join(volPath, "work", "sub", "data.bin"))
	if err != nil || !bytes.Equal(got, []byte{0x00, 0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("read back = %x, %v", got, err)
	}

	// Append works.
	appResp, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-files",
		Path:        "/work/sub/data.bin",
		Data:        []byte{0x01, 0x02},
		Append:      true,
	})
	if err != nil || appResp.SizeBytes != 7 || !appResp.SupportsStagedPut {
		t.Fatalf("PutFile append = %+v, %v", appResp, err)
	}

	// Offset-based staged write, idempotent retry, and atomic rename_to commit.
	off0 := int64(0)
	if r, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-files",
		Path:        "sub/.stage.tmp",
		Data:        []byte("hello "),
		Mode:        0o644,
		Offset:      &off0,
	}); err != nil || r.SizeBytes != 6 || !r.SupportsStagedPut {
		t.Fatalf("PutFile offset 0 = %+v, %v", r, err)
	}
	off1 := int64(6)
	for attempt := range 2 {
		if r, err := eng.PutFile(ctx, &pb.PutFileRequest{
			WorkspaceId: "ws-files",
			Path:        "sub/.stage.tmp",
			Data:        []byte("world!"),
			Mode:        0o644,
			Offset:      &off1,
		}); err != nil || r.SizeBytes != 12 {
			t.Fatalf("PutFile offset 6 attempt %d = %+v, %v", attempt, r, err)
		}
	}
	offFar := int64(99)
	if _, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-files",
		Path:        "sub/.stage.tmp",
		Data:        []byte("x"),
		Offset:      &offFar,
	}); api.CodeOf(err) != api.CodeConflict {
		t.Fatalf("PutFile offset past EOF = %v, want CodeConflict", err)
	}
	offCommit := int64(12)
	if _, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-files",
		Path:        "sub/.stage.tmp",
		Offset:      &offCommit,
		RenameTo:    "other/data.bin",
	}); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("PutFile cross-dir rename_to = %v, want CodeInvalidArgs", err)
	}
	commitResp, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-files",
		Path:        "sub/.stage.tmp",
		Mode:        0o600,
		Offset:      &offCommit,
		RenameTo:    "sub/data.bin",
	})
	if err != nil || commitResp.Path != "/work/sub/data.bin" || commitResp.SizeBytes != 12 {
		t.Fatalf("PutFile commit = %+v, %v", commitResp, err)
	}
	if got, err := os.ReadFile(filepath.Join(volPath, "work", "sub", "data.bin")); err != nil || string(got) != "hello world!" {
		t.Fatalf("committed data = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(volPath, "work", "sub", ".stage.tmp")); !os.IsNotExist(err) {
		t.Fatalf("staging file survived commit: %v", err)
	}

	// Symlink escape outside volume must be refused by os.OpenRoot.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(volPath, "work", "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-files",
		Path:        "escape/pwned.txt",
		Data:        []byte("nope"),
	}); err == nil {
		t.Fatal("expected symlink escape PutFile to fail")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatal("symlink escape wrote outside workspace volume!")
	}

	// Delete file & recursive directory & force missing.
	if resp, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{WorkspaceId: "ws-files", Path: "sub/data.bin"}); err != nil || !resp.Deleted {
		t.Fatalf("DeleteFile = %+v, %v", resp, err)
	}
	if resp, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{WorkspaceId: "ws-files", Path: "sub/data.bin", Force: true}); err != nil || resp.Deleted {
		t.Fatalf("DeleteFile force missing = %+v, %v", resp, err)
	}
	if _, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{WorkspaceId: "ws-files", Path: "sub"}); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("DeleteFile dir without recursive = %v, want CodeInvalidArgs", err)
	}
	if resp, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{WorkspaceId: "ws-files", Path: "sub", Recursive: true}); err != nil || !resp.Deleted {
		t.Fatalf("DeleteFile dir recursive = %+v, %v", resp, err)
	}
}

func TestConcurrentExecBesideLiveServerVM(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	now := time.Unix(1_700_000_000, 0)
	rt := &stubWorkspaceRuntime{}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:       t.TempDir(),
		NodeID:    "n-srv",
		Host:      "vm-srv",
		Store:     store,
		BaseImage: fake.BaseImage(store),
		Units:     units,
		Runtime:   rt,
		System:    fake.NewSystem(),
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	w := &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{Id: "ws-srv", Project: "p", State: activeWS, Runtime: runtime.KindVM, LastActiveAt: now.UnixMilli()},
			Volume:    wsVolume("ws-srv"),
		},
		vmUsed: true,
		vmBoot: unit.VMBoot{VCPUs: 2, MemMiB: 2048},
	}
	serverCmd := eng.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "cmd-srv", WorkspaceId: "ws-srv", Kind: "server", State: running},
	})
	helperCmd := eng.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "cmd-help", WorkspaceId: "ws-srv", Kind: "shell", State: queued},
	})
	sameSizeHelper := eng.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "cmd-same", WorkspaceId: "ws-srv", Kind: "shell", State: queued, VmCpus: 2, VmMemoryBytes: 2048 << 20},
	})
	diffSizeHelper := eng.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "cmd-diff", WorkspaceId: "ws-srv", Kind: "shell", State: queued, VmCpus: 4},
	})
	benchCmd := eng.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "cmd-bench", WorkspaceId: "ws-srv", Kind: "test", State: queued, Bench: true},
	})

	eng.mu.Lock()
	eng.workspaces["ws-srv"] = w
	eng.commands["cmd-srv"] = serverCmd
	eng.commands["cmd-help"] = helperCmd
	eng.commands["cmd-same"] = sameSizeHelper
	eng.commands["cmd-diff"] = diffSizeHelper
	eng.commands["cmd-bench"] = benchCmd

	// 1. Default-sized helper and matching-size helper are NOT blocked beside a live server.
	if blocker := eng.vmBlockerLocked(helperCmd, w); blocker != "" {
		t.Fatalf("helper beside live server blocked: %q", blocker)
	}
	if blocker := eng.vmBlockerLocked(sameSizeHelper, w); blocker != "" {
		t.Fatalf("same-size helper beside live server blocked: %q", blocker)
	}
	// 2. Different VM size and bench commands ARE still blocked.
	if blocker := eng.vmBlockerLocked(diffSizeHelper, w); blocker == "" {
		t.Fatal("different-size helper beside live server must be blocked")
	}
	if blocker := eng.vmBlockerLocked(benchCmd, w); blocker == "" {
		t.Fatal("bench command beside live server must be blocked")
	}
	// 3. While server runs (even after helper exits), VM must NOT be retired.
	helperCmd.cmd().State = pb.CommandState_COMMAND_STATE_SUCCEEDED
	if why := eng.retireReasonLocked(w); why != "" {
		t.Fatalf("VM retired while server still running: %q", why)
	}
	// 4. Once server is stopping, a new helper must wait (not race VM teardown).
	serverCmd.stopping = true
	if blocker := eng.vmBlockerLocked(sameSizeHelper, w); blocker == "" {
		t.Fatal("helper must wait while server is stopping")
	}
	// 5. Once server finishes, VM is eligible for retirement.
	serverCmd.stopping = false
	serverCmd.cmd().State = pb.CommandState_COMMAND_STATE_CANCELLED
	if why := eng.retireReasonLocked(w); why == "" {
		t.Fatal("expected VM retirement once server stopped")
	}
	eng.mu.Unlock()
}

// TestSnapshotPreservesSetupStepHashesAndRepoTrees verifies that taking a
// durable workspace snapshot records the workspace's completed setup step
// hashes, setup metadata, and repo heads/trees, and that forking a new
// workspace with --from-snapshot restores them so unchanged setup steps are
// NOT re-run while changed steps ARE run.
func TestSnapshotPreservesSetupStepHashesAndRepoTrees(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	vmb.imagesMu.Lock()
	vmb.baseImages[vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	vmb.imagesMu.Unlock()
	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-snap-steps",
		Host:             "vm-snap-steps",
		ControllerNodeID: "ctrl-1",
		Store:            store,
		VM:               vmb,
		Units:            units,
		System:           fake.NewSystem(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	proj := &pb.HostedProject{
		Name:          "cladefs",
		ScratchEpoch:  3,
		SetupRevision: 12,
		Repos:         []*pb.Repo{{Id: "cladefs", Url: "https://github.com/semistrict/cladefs.git"}},
	}
	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-orig",
		SessionId: "s1",
		Agent:     "agent-1",
		Project:   proj,
		Fresh:     true,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace orig: %v", err)
	}
	_ = waitForWorkspaceIdle(t, eng, ws)

	// Simulate completed setup steps + synced checkout state on ws-orig.
	eng.mu.Lock()
	origW := eng.workspaces["ws-orig"]
	origW.rec.SetupHash = "setup-hash-12"
	origW.rec.ScratchEpoch = 3
	origW.rec.StepHashes = map[string]string{
		"cladefs/010-host-packages": "h-pkg",
		"cladefs/160-bazel-build":   "h-bazel",
	}
	rev := int64(12)
	origW.ws().SetupRevision = &rev
	origW.ws().Repos[0].Head = "deadbeef1111"
	origW.ws().Repos[0].AnchorCommit = "deadbeef1111"
	origW.ws().Repos[0].Tree = "treeaaaa2222"
	origW.ws().Repos[0].BaseCommitTime = 1798000000
	eng.mu.Unlock()

	snap, err := eng.SnapshotWorkspace(ctx, &pb.SnapshotWorkspaceRequest{
		WorkspaceId:  "ws-orig",
		SnapshotId:   "snap-steps",
		FencingToken: 88,
	})
	if err != nil {
		t.Fatalf("SnapshotWorkspace: %v", err)
	}
	if snap.GetMeta() == nil {
		t.Fatal("SnapshotWorkspace returned nil Meta")
	}
	if got := snap.GetMeta().GetStepHashes(); got["cladefs/010-host-packages"] != "h-pkg" || got["cladefs/160-bazel-build"] != "h-bazel" {
		t.Fatalf("snapshot Meta.StepHashes = %v, want both completed steps", got)
	}
	if got := snap.GetMeta().GetRepoTrees()["cladefs"]; got != "treeaaaa2222" {
		t.Fatalf("snapshot Meta.RepoTrees[cladefs] = %q, want treeaaaa2222", got)
	}

	// Fork a new workspace from the snapshot, forwarding snap.Meta as the controller does.
	forked, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:               "ws-from-snap",
		SessionId:        "s2",
		Agent:            "agent-2",
		Project:          proj,
		FromSnapshot:     snap.Id,
		FromSnapshotCell: snap.Cell,
		FromSnapshotMeta: snap.Meta,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace from_snapshot: %v", err)
	}
	forked = waitForWorkspaceIdle(t, eng, forked)
	if len(forked.Repos) != 1 || forked.Repos[0].Head != "deadbeef1111" || forked.Repos[0].Tree != "treeaaaa2222" {
		t.Fatalf("forked repos = %+v, want head=deadbeef1111 tree=treeaaaa2222", forked.Repos)
	}
	if forked.GetSetupRevision() != 12 {
		t.Fatalf("forked SetupRevision = %d, want 12", forked.GetSetupRevision())
	}

	// Syncing the same unchanged steps must start ZERO setup commands.
	eng.mu.Lock()
	forkedW := eng.workspaces["ws-from-snap"]
	setupID, waiting := eng.syncedStepsLocked(forkedW, &pb.SyncHeader{
		WorkspaceId: "ws-from-snap",
		Repo:        "cladefs",
		Steps: []*pb.Step{
			{Name: "cladefs/010-host-packages", Hash: "h-pkg", Script: "true"},
			{Name: "cladefs/160-bazel-build", Hash: "h-bazel", Script: "true"},
		},
	})
	if setupID != "" || len(waiting) != 0 {
		eng.mu.Unlock()
		t.Fatalf("unchanged steps on snapshot fork started setup=%q waiting=%v, want none", setupID, waiting)
	}

	// Changing one step's hash runs ONLY that changed step.
	setupID, waiting = eng.syncedStepsLocked(forkedW, &pb.SyncHeader{
		WorkspaceId: "ws-from-snap",
		Repo:        "cladefs",
		Steps: []*pb.Step{
			{Name: "cladefs/010-host-packages", Hash: "h-pkg", Script: "true"},
			{Name: "cladefs/160-bazel-build", Hash: "h-bazel-v2", Script: "true"},
		},
	})
	if setupID == "" || len(waiting) != 0 {
		eng.mu.Unlock()
		t.Fatalf("changed step on snapshot fork = (setup=%q, waiting=%v), want setup command", setupID, waiting)
	}
	setupCmd := eng.commands[setupID]
	eng.mu.Unlock()
	if setupCmd == nil || setupCmd.cmd().Argv != "setup cladefs/160-bazel-build" {
		t.Fatalf("setup command = %+v, want only cladefs/160-bazel-build", setupCmd)
	}
}

// waitForWorkspaceIdle waits for an asynchronously prepared workspace to reach
// IDLE, failing immediately if it enters FAILED or RELEASED (#20280).
func waitForWorkspaceIdle(t *testing.T, eng *Engine, ws *pb.Workspace) *pb.Workspace {
	t.Helper()
	if ws.GetState() == pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		return ws
	}
	var got *pb.Workspace
	eventuallyTrue(t, "workspace "+ws.GetId()+" to reach IDLE", func() bool {
		cur, err := eng.Workspace(ws.GetId())
		if err != nil {
			return false
		}
		got = cur
		if cur.State == pb.WorkspaceState_WORKSPACE_STATE_FAILED || cur.State == pb.WorkspaceState_WORKSPACE_STATE_RELEASED {
			t.Fatalf("workspace %s entered %v (%s), want IDLE", ws.GetId(), cur.State, cur.Reason)
		}
		return cur.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	return got
}
