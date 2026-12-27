package worker

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/unit"
	"google.golang.org/protobuf/proto"
)

type wedgedTestRuntime struct {
	runtime.WorkspaceRuntime
	mu             sync.Mutex
	statusErr      error
	stopErr        error
	running        map[string]bool
	teardownWedged []string
}

func (r *wedgedTestRuntime) Kind() string { return runtime.KindVM }

func (r *wedgedTestRuntime) StartCommand(_ context.Context, _ string, spec runtime.CommandSpec) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running == nil {
		r.running = map[string]bool{}
	}
	r.running[spec.ID] = true
	return nil
}

func (r *wedgedTestRuntime) StatusMany(_ context.Context, _ string, ids []string) (map[string]runtime.CommandStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.statusErr != nil {
		return nil, r.statusErr
	}
	out := make(map[string]runtime.CommandStatus, len(ids))
	for _, id := range ids {
		if r.running[id] {
			out[id] = runtime.CommandStatus{ID: id, Running: true}
		}
	}
	return out, nil
}

func (r *wedgedTestRuntime) StopCommand(_ context.Context, _ string, cmdID string, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopErr != nil {
		return r.stopErr
	}
	delete(r.running, cmdID)
	return nil
}

func (r *wedgedTestRuntime) StreamLogs(ctx context.Context, _, _ string, offset int64, _ bool, _ io.Writer) (int64, error) {
	<-ctx.Done()
	return offset, ctx.Err()
}

func (r *wedgedTestRuntime) TeardownWedged(_ context.Context, wsID string) error {
	r.mu.Lock()
	r.teardownWedged = append(r.teardownWedged, wsID)
	r.running = map[string]bool{}
	r.mu.Unlock()
	return nil
}

func (r *wedgedTestRuntime) Teardown(_ context.Context, _ string) error { return nil }

func TestCheckWedgedVMsKillsUnresponsiveVMAndFailsCommands(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rt := &wedgedTestRuntime{}
	var nowMu sync.Mutex
	now := time.Unix(1_798_200_000, 0)
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	units := &fake.Units{}
	t.Cleanup(units.Close)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:       dir,
		NodeID:    "node-1",
		Host:      "node-1",
		Store:     store,
		BaseImage: fake.BaseImage(store),
		Units:     units,
		System:    fake.NewSystem(),
		Runtime:   rt,
		Now:       clock,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	eng.wedgedVMTimeout = 2 * time.Minute

	const wsID = "dcn2eq6k"
	eng.mu.Lock()
	eng.workspaces[wsID] = &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{
				Id:           wsID,
				Project:      "cladefs",
				SessionId:    "novel-possum",
				Runtime:      runtime.KindVM,
				State:        idle,
				LastActiveAt: clock().UnixMilli(),
				Repos:        []*pb.WorkspaceRepo{{Repo: "cladefs", Tree: "tree-abc"}},
			},
			Volume: "ws/" + wsID,
		},
	}
	eng.mu.Unlock()

	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsID,
		Args:        []string{"bash", "-c", "sleep 60"},
		Kind:        "test",
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	eng.step(ctx)
	got, ok := eng.Command(cmd.Id)
	if !ok || got.State != running {
		t.Fatalf("command state after start = %v (ok=%v), want RUNNING", got, ok)
	}

	// Simulate prior hung-task warning annotation on the running command.
	eng.mu.Lock()
	eng.commands[cmd.Id].cmd().Reason = guestHungTaskPrefix + "cladefs bucket:14428 blocked >483s in kvm_async_pf_task_wait_schedule"
	eng.mu.Unlock()

	eofErr := connect.NewError(connect.CodeUnavailable, "unexpected EOF")

	// 1. Transient failure below threshold followed by a healthy poll resets the timer.
	rt.mu.Lock()
	rt.statusErr = eofErr
	rt.mu.Unlock()
	eng.step(ctx)
	advance(90 * time.Second)
	eng.step(ctx)
	if got, _ := eng.Command(cmd.Id); got.State != running {
		t.Fatalf("command failed prematurely after 90s: state=%v reason=%q", got.State, got.Reason)
	}
	rt.mu.Lock()
	rt.statusErr = nil
	rt.mu.Unlock()
	eng.step(ctx)

	// 2. Continuous failure across the full 2m threshold kills the wedged VM
	// (preserving disk) and transitions the command to FAILED.
	rt.mu.Lock()
	rt.statusErr = eofErr
	rt.mu.Unlock()
	eng.step(ctx)
	advance(2*time.Minute + time.Second)
	eng.step(ctx)

	got, ok = eng.Command(cmd.Id)
	if !ok || got.State != failed {
		t.Fatalf("command after 2m wedged guestd = (%v, %v), want FAILED", got.State, ok)
	}
	if !strings.Contains(got.Reason, "VM wedged") || !strings.Contains(got.Reason, "workspace disk preserved") || !strings.Contains(got.Reason, "kvm_async_pf_task_wait_schedule") {
		t.Fatalf("wedged failure reason = %q, want wedged + disk preserved + prior hung-task warning", got.Reason)
	}
	rt.mu.Lock()
	killed := append([]string(nil), rt.teardownWedged...)
	rt.mu.Unlock()
	if len(killed) != 1 || killed[0] != wsID {
		t.Fatalf("TeardownWedged calls = %v, want [%s]", killed, wsID)
	}
	eng.mu.Lock()
	w := eng.workspaces[wsID]
	vmUsed := w.vmUsed
	tree := w.ws().Repos[0].Tree
	eng.mu.Unlock()
	if vmUsed {
		t.Fatal("expected w.vmUsed cleared after wedged VM kill")
	}
	if tree != "" {
		t.Fatalf("expected workspace sync tree invalidated after wedged VM kill, got %q", tree)
	}
}

func TestStopCommandOnWedgedVMKillsVMAndSucceeds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rt := &wedgedTestRuntime{}
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	units := &fake.Units{}
	t.Cleanup(units.Close)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:       dir,
		NodeID:    "node-1",
		Host:      "node-1",
		Store:     store,
		BaseImage: fake.BaseImage(store),
		Units:     units,
		System:    fake.NewSystem(),
		Runtime:   rt,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	const wsID = "dcn2eq6k"
	eng.mu.Lock()
	eng.workspaces[wsID] = &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{
				Id:           wsID,
				Project:      "cladefs",
				SessionId:    "novel-possum",
				Runtime:      runtime.KindVM,
				State:        idle,
				LastActiveAt: eng.nowMs(),
				Repos:        []*pb.WorkspaceRepo{{Repo: "cladefs"}},
			},
			Volume: "ws/" + wsID,
		},
	}
	eng.mu.Unlock()

	cmd1, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsID,
		Args:        []string{"bash", "-c", "sleep 60"},
		Kind:        "server",
	})
	if err != nil {
		t.Fatalf("Exec cmd1: %v", err)
	}
	eng.step(ctx)
	cmd2, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsID,
		Args:        []string{"bash", "-c", "sleep 60"},
		Kind:        "test",
	})
	if err != nil {
		t.Fatalf("Exec cmd2: %v", err)
	}
	eng.step(ctx)
	if got1, ok := eng.Command(cmd1.Id); !ok || got1.State != running {
		t.Fatalf("cmd1 = (%+v, ok=%v), want RUNNING", got1, ok)
	}
	if got2, ok := eng.Command(cmd2.Id); !ok || got2.State != running {
		t.Fatalf("cmd2 = (%+v, ok=%v), want RUNNING", got2, ok)
	}

	rt.mu.Lock()
	rt.stopErr = connect.NewError(connect.CodeUnavailable, "unexpected EOF")
	rt.mu.Unlock()

	stopped, err := eng.Stop(ctx, cmd1.Id, "stopped by user")
	if err != nil {
		t.Fatalf("Stop on wedged VM failed: %v (want clean cancel after killing wedged VM)", err)
	}
	if stopped.State != cancelled {
		t.Fatalf("stopped cmd1 state = %v, want CANCELLED", stopped.State)
	}
	got2, ok := eng.Command(cmd2.Id)
	if !ok || got2.State != failed || !strings.Contains(got2.Reason, "VM wedged") {
		t.Fatalf("sibling cmd2 = (%+v, ok=%v), want FAILED with VM wedged reason", got2, ok)
	}
	rt.mu.Lock()
	killed := append([]string(nil), rt.teardownWedged...)
	rt.mu.Unlock()
	if len(killed) != 1 || killed[0] != wsID {
		t.Fatalf("TeardownWedged calls = %v, want [%s]", killed, wsID)
	}
}

func TestVMBackendEnsureVMRebootsWarmVMWhenGuestdUnreachable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()

	var healthFail atomic.Bool

	sockDir, err := os.MkdirTemp("/tmp", "hb-wedge-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "guestd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/guestd.v1.GuestService/Health", func(w http.ResponseWriter, r *http.Request) {
		if healthFail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		b, _ := proto.Marshal(&guestdv1.HealthResponse{})
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/guestd.v1.GuestService/Shutdown", func(w http.ResponseWriter, r *http.Request) {
		// Once EnsureVM starts tearing down the wedged VM, re-enable Health so
		// the freshly booted replacement VM passes WaitReady cleanly.
		healthFail.Store(false)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	dialer := func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: sock})
	}

	runDir, err := os.MkdirTemp("/tmp", "hb-wedgerun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	b := newTestVMBackendAt(t, capi, fl, t.TempDir(), runDir, dialer)
	baseRef := cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}
	cell, err := b.PrepareWorkspace(ctx, "ws-wedge", baseRef, 1, false)
	if err != nil {
		t.Fatalf("PrepareWorkspace: %v", err)
	}
	if _, err := b.EnsureVM(ctx, "ws-wedge", unit.VMBoot{}); err != nil {
		t.Fatalf("initial EnsureVM: %v", err)
	}
	firstBoot := b.mgr.Get("ws-wedge").StartedAt

	// Wedge guestd: EnsureVM's Health probe must fail, kill the wedged VM
	// without deleting the workspace disk cell, and boot a fresh VM cleanly.
	healthFail.Store(true)
	time.Sleep(5 * time.Millisecond)
	if _, err := b.EnsureVM(ctx, "ws-wedge", unit.VMBoot{}); err != nil {
		t.Fatalf("EnsureVM recovery on wedged warm VM: %v", err)
	}
	secondInst := b.mgr.Get("ws-wedge")
	if secondInst == nil || !secondInst.StartedAt.After(firstBoot) {
		t.Fatalf("EnsureVM did not reboot wedged warm VM: firstBoot=%v second=%+v", firstBoot, secondInst)
	}
	b.mu.Lock()
	gotCell := b.disks["ws-wedge"].ref
	b.mu.Unlock()
	if gotCell.Cell != cell.GetCell() {
		t.Fatalf("workspace disk cell changed across wedged VM reboot: got %d, want %d", gotCell.Cell, cell.GetCell())
	}
}
