package worker

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/unit"
)

func waitWorkspaceIdle(t *testing.T, ctx context.Context, eng *Engine, wsID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		eng.step(ctx)
		ws, err := eng.Workspace(wsID)
		if err == nil && ws.GetState() == pb.WorkspaceState_WORKSPACE_STATE_IDLE && eng.restartHold().none() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("workspace %s never became idle (restartHold=%+v)", wsID, eng.restartHold())
}

func waitCommandDone(t *testing.T, ctx context.Context, eng *Engine, cmdID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		eng.step(ctx)
		c, ok := eng.Command(cmdID)
		if ok {
			switch c.GetState() {
			case pb.CommandState_COMMAND_STATE_SUCCEEDED,
				pb.CommandState_COMMAND_STATE_FAILED,
				pb.CommandState_COMMAND_STATE_CANCELLED:
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	c, _ := eng.Command(cmdID)
	t.Fatalf("command %s never reached terminal state (state=%v)", cmdID, c.GetState())
}

type cancelOnStartUnits struct {
	fake.Units
	starts   atomic.Int32
	onStart  func(ctx context.Context) error
}

func (u *cancelOnStartUnits) Start(ctx context.Context, s unit.Spec) error {
	u.starts.Add(1)
	if u.onStart != nil {
		if err := u.onStart(ctx); err != nil {
			return err
		}
	}
	return u.Units.Start(ctx, s)
}

// Regression test for board #16091: if the worker's lifecycle context cancels
// while admit() is inside Start() (e.g. during an upgrade restart or SIGTERM),
// the command must stay queued for the next worker process rather than being
// marked permanently FAILED with "could not start: context canceled".
func TestAdmitLeavesCommandQueuedOnWorkerShutdown(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}

	admitCtx, cancelAdmit := context.WithCancel(ctx)
	units := &cancelOnStartUnits{}

	eng, err := NewEngine(ctx, EngineConfig{
		Dir:       dir,
		Host:      "test-restart",
		NodeID:    "node-restart",
		System:    fake.NewSystem(),
		Store:     store,
		Units:     units,
		BaseImage: fake.BaseImage(store),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-r1",
		SessionId: "sess-r1",
		Agent:     "ci",
		Project:   &pb.HostedProject{Name: "scratch"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	waitWorkspaceIdle(t, ctx, eng, ws.GetId())

	units.starts.Store(0)
	units.onStart = func(startCtx context.Context) error {
		cancelAdmit()
		return startCtx.Err()
	}
	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.GetId(),
		Args:        []string{"echo", "hello"},
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}

	eng.admit(admitCtx)

	if units.starts.Load() != 1 {
		t.Fatalf("Start calls = %d, want 1", units.starts.Load())
	}
	got, ok := eng.Command(cmd.GetId())
	if !ok {
		t.Fatalf("Command(%s) missing", cmd.GetId())
	}
	if got.GetState() != pb.CommandState_COMMAND_STATE_QUEUED {
		t.Fatalf("state after shutdown cancel = %v (reason=%q), want QUEUED", got.GetState(), got.GetReason())
	}

	// Next admission pass (simulating restarted worker) starts the queued command cleanly.
	units.onStart = nil
	eng.admit(ctx)
	got, _ = eng.Command(cmd.GetId())
	if got.GetState() != pb.CommandState_COMMAND_STATE_RUNNING {
		t.Fatalf("state after retry admit = %v (reason=%q), want RUNNING", got.GetState(), got.GetReason())
	}
	// Let the detached fake unit finish writing its log before TempDir cleanup.
	waitCommandDone(t, ctx, eng, cmd.GetId())
}

// Regression test for board #16091: once tryBeginRestart commits to restarting,
// admit() must not start any newly queued command in the TOCTOU window before
// ctx is canceled; cancelRestart re-enables admission if the swap fails.
func TestBeginRestartBlocksNewAdmitAtomically(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}
	units := &cancelOnStartUnits{}

	eng, err := NewEngine(ctx, EngineConfig{
		Dir:       dir,
		Host:      "test-restart-2",
		NodeID:    "node-restart-2",
		System:    fake.NewSystem(),
		Store:     store,
		Units:     units,
		BaseImage: fake.BaseImage(store),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-r2",
		SessionId: "sess-r2",
		Agent:     "ci",
		Project:   &pb.HostedProject{Name: "scratch"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	waitWorkspaceIdle(t, ctx, eng, ws.GetId())
	units.starts.Store(0)

	if _, ok := eng.tryBeginRestart(); !ok {
		t.Fatal("tryBeginRestart() = false on idle engine, want true")
	}

	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.GetId(),
		Args:        []string{"echo", "after-commit"},
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}

	eng.admit(ctx)
	if units.starts.Load() != 0 {
		t.Fatalf("Start calls while restarting = %d, want 0", units.starts.Load())
	}
	got, _ := eng.Command(cmd.GetId())
	if got.GetState() != pb.CommandState_COMMAND_STATE_QUEUED {
		t.Fatalf("state while restarting = %v, want QUEUED", got.GetState())
	}

	eng.cancelRestart()
	eng.admit(ctx)
	if units.starts.Load() != 1 {
		t.Fatalf("Start calls after cancelRestart = %d, want 1", units.starts.Load())
	}
	got, _ = eng.Command(cmd.GetId())
	if got.GetState() != pb.CommandState_COMMAND_STATE_RUNNING {
		t.Fatalf("state after cancelRestart = %v, want RUNNING", got.GetState())
	}
	// Let the detached fake unit finish writing its log before TempDir cleanup.
	waitCommandDone(t, ctx, eng, cmd.GetId())
}

func TestRestartHoldCoversSnapshotsAndShellTickets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	eng, err := NewEngine(ctx, EngineConfig{
		Dir:       dir,
		Host:      "test-hold",
		NodeID:    "node-hold",
		System:    fake.NewSystem(),
		Store:     store,
		Units:     units,
		BaseImage: fake.BaseImage(store),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	eng.SetShellServer(NewShellServer(eng))

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-hold",
		SessionId: "sess-hold",
		Agent:     "agent",
		Project:   &pb.HostedProject{Name: "scratch"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	waitWorkspaceIdle(t, ctx, eng, ws.GetId())

	// 1. In-flight workspace snapshot holds worker restarts.
	eng.mu.Lock()
	eng.workspaces[ws.GetId()].snapshotting = true
	eng.mu.Unlock()
	if h, ok := eng.tryBeginRestart(); ok || h.snapshots != 1 {
		t.Fatalf("tryBeginRestart during snapshot = (%+v, %v), want snapshots=1, false", h, ok)
	}
	eng.mu.Lock()
	eng.workspaces[ws.GetId()].snapshotting = false
	eng.mu.Unlock()

	// 2. Unexpired OpenShell ticket holds worker restarts until claimed or expired.
	_, pubStr, err := newShellHostKey()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := eng.OpenShell(ctx, &pb.OpenShellRequest{
		WorkspaceId: ws.GetId(),
		PublicKey:   pubStr,
	})
	if err != nil {
		t.Fatalf("OpenShell: %v", err)
	}
	if h, ok := eng.tryBeginRestart(); ok || h.shells != 1 {
		t.Fatalf("tryBeginRestart with pending shell ticket = (%+v, %v), want shells=1, false", h, ok)
	}

	// Clearing the ticket lets tryBeginRestart succeed, after which OpenShell
	// refuses new shells with retryable WORKER_UNREACHABLE.
	eng.mu.Lock()
	delete(eng.shellTickets, resp.User)
	eng.mu.Unlock()
	if _, ok := eng.tryBeginRestart(); !ok {
		t.Fatal("tryBeginRestart() = false after clearing ticket, want true")
	}
	_, err = eng.OpenShell(ctx, &pb.OpenShellRequest{
		WorkspaceId: ws.GetId(),
		PublicKey:   pubStr,
	})
	if api.CodeOf(err) != api.CodeWorkerUnreachable {
		t.Fatalf("OpenShell while restarting = %v, want WORKER_UNREACHABLE", err)
	}
	eng.cancelRestart()
}
