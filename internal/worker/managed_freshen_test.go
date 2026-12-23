package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
)

func TestManagedFreshenAdmissionHoldProgressAndCompletion(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)

	// Hold admission via memory pressure.
	sys := e.cfg.System.(*fake.System)
	sys.Psi = 30
	e.Sample()

	fuseRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fuseRoot, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	gateFile := filepath.Join(fuseRoot, "work", "go")
	proj := &pb.HostedProject{
		Name:  "cladefs",
		Repos: []*pb.Repo{{Id: "cladefs", Url: "https://example.invalid/cladefs.git", Branch: "main"}},
		Steps: []*pb.Step{
			{Name: "deps", Hash: "h1", Script: "echo deps"},
			{Name: "build", Hash: "h2", Script: "echo build", EveryPull: true},
		},
	}

	// Register a preparing cladefs workspace so we verify workspaceView + PreparingCommand.
	e.mu.Lock()
	e.workspaces["ws-fuse-1"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id: "ws-fuse-1", Project: "cladefs", BaseId: "cladefs-base", NodeId: e.cfg.NodeID,
			State: preparing, Runtime: runtime.KindCladefs, Reason: "preparing cladefs R2 base",
		},
		Volume: "ws/ws-fuse-1", BaseSnapshot: "cladefs-base",
	}}
	e.mu.Unlock()

	baseID := "cladefs-fuse-12345678"
	e.setPreparingWorkspaceBase("ws-fuse-1", baseID)

	script := fmt.Sprintf(`set -euo pipefail
echo "::hotbed-head:: cladefs aaaa1111bbbb2222cccc3333dddd4444eeee5555"
echo "::hotbed:: step 1/2 deps"
echo "::hotbed:: step-done deps 500000"
echo "::hotbed:: step 2/2 build"
echo "   Compiling cladefs v0.1.0 (/work/cladefs)"
while [ ! -f %q ]; do sleep 0.02; done
echo "::hotbed:: step-done build 1500000"
echo "::hotbed:: steps done"
`, "/work/go")

	var beforeStartCalls atomic.Int32
	handle, err := e.startManagedFreshen(t.Context(), managedFreshenSpec{
		Project:    proj,
		BaseID:     baseID,
		Recipe:     "1234567890abcdef",
		Arch:       "arm64",
		Cold:       true,
		StepsToRun: proj.Steps,
		Heads:      map[string]string{"cladefs": "aaaa1111bbbb2222cccc3333dddd4444eeee5555"},
		Script:     script,
		RootDir:    fuseRoot,
		BeforeStart: func(context.Context) error {
			beforeStartCalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("startManagedFreshen: %v", err)
	}
	cmdID := handle.CommandID()
	t.Cleanup(func() {
		_ = os.WriteFile(gateFile, []byte("go"), 0o644)
		_ = e.cfg.Units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+cmdID)
	})
	if !strings.HasPrefix(cmdID, "f-cladefs-fuse-12345678-") {
		t.Fatalf("cmdID = %q, want f-cladefs-fuse-12345678-*", cmdID)
	}
	if cmd, ok := e.Command(cmdID); !ok {
		t.Fatalf("Command(%s) not found", cmdID)
	} else if cmd.Runtime != runtime.KindCladefs {
		t.Fatalf("managed FUSE freshen Runtime = %q, want %q", cmd.Runtime, runtime.KindCladefs)
	}

	// Step while host memory pressure is holding: command MUST remain queued and
	// BeforeStart must NOT be invoked yet.
	e.admit(t.Context())
	if beforeStartCalls.Load() != 0 {
		t.Fatalf("BeforeStart called %d times while admission held, want 0", beforeStartCalls.Load())
	}
	if st := e.state(cmdID); st != queued {
		t.Fatalf("state while held = %v, want QUEUED", st)
	}
	if got := e.PreparingCommand("ws-fuse-1"); got != cmdID {
		t.Fatalf("PreparingCommand = %q, want %q", got, cmdID)
	}
	ws, err := e.Workspace("ws-fuse-1")
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}
	if !strings.Contains(ws.Reason, "queued:") || !strings.Contains(ws.Reason, "memory pressure 30%") {
		t.Fatalf("preparing workspace reason while queued = %q, want queued + memory pressure 30%%", ws.Reason)
	}

	// Clear memory pressure: admission now starts the command.
	sys.Psi = 0
	e.Sample()
	e.admit(t.Context())

	if beforeStartCalls.Load() != 1 {
		t.Fatalf("BeforeStart calls = %d, want 1", beforeStartCalls.Load())
	}
	if st := e.state(cmdID); st != running {
		t.Fatalf("state after admission cleared = %v, want RUNNING", st)
	}
	// Verify tmp dir was created inside fuseRoot, not Store.
	if _, err := os.Stat(filepath.Join(fuseRoot, tmpName, cmdID, "tmp")); err != nil {
		t.Fatalf("expected tmp dir inside fuseRoot: %v", err)
	}

	// Poll e.step until the running bash script reaches step 2/2 build.
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.step(t.Context())
		ws, _ = e.Workspace("ws-fuse-1")
		if strings.Contains(ws.Reason, "step 2/2 build") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for step 2/2 build; workspace reason = %q", ws.Reason)
		}
		time.Sleep(20 * time.Millisecond)
	}

	hb := e.Heartbeat("cluster")
	var foundBase *pb.BaseUsage
	for _, bu := range hb.Bases {
		if bu.Id == baseID {
			foundBase = bu
		}
	}
	if foundBase == nil || foundBase.Progress != 0.5 {
		t.Fatalf("heartbeat base progress = %+v, want 0.5", foundBase)
	}

	// Release the gate file so the freshen finishes cleanly.
	if err := os.WriteFile(gateFile, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}

	waitDone := make(chan managedFreshenResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		res, werr := handle.Wait(t.Context())
		waitErrCh <- werr
		waitDone <- res
	}()

	deadline = time.Now().Add(5 * time.Second)
	var res managedFreshenResult
	for {
		e.step(t.Context())
		select {
		case werr := <-waitErrCh:
			if werr != nil {
				t.Fatalf("handle.Wait: %v", werr)
			}
			res = <-waitDone
			goto waited
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for managed freshen completion; state=%v", e.state(cmdID))
		}
		time.Sleep(20 * time.Millisecond)
	}
waited:

	// While base is still BUILDING after steps done (syncing to R2), workspaceView
	// must report syncing to R2.
	ws, _ = e.Workspace("ws-fuse-1")
	if ws.Reason != "syncing base "+baseID+" to R2" {
		t.Fatalf("workspace reason during R2 sync = %q, want syncing base %s to R2", ws.Reason, baseID)
	}
	if res.State != succeeded {
		t.Fatalf("res.State = %v, want SUCCEEDED (reason=%q)", res.State, res.Reason)
	}
	if res.RepoHeads["cladefs"] != "aaaa1111bbbb2222cccc3333dddd4444eeee5555" {
		t.Fatalf("RepoHeads = %+v", res.RepoHeads)
	}
	if res.Units != 1 {
		t.Fatalf("Units = %d, want 1", res.Units)
	}
	// dropTmp must have completed before Wait returned so MountDetach never sees busy .tmp.
	if _, err := os.Stat(filepath.Join(fuseRoot, tmpName, cmdID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .tmp/%s removed before Wait returned, err=%v", cmdID, err)
	}

	handle.Finish(true, res, cladefs.CellRef{Tenant: 1, Cell: 42, Version: 99}, "")

	e.mu.Lock()
	b := e.bases[baseID]
	e.mu.Unlock()
	if b == nil || b.State != warm || b.CladefsCell == nil || b.CladefsCell.Cell != 42 || b.CladefsCell.Version != 99 {
		t.Fatalf("final base = %+v, want WARM with cell 42/99", b)
	}
	if len(b.Baked) != 2 || b.Units != 1 {
		t.Fatalf("final base baked=%v units=%d, want 2 steps & 1 unit", b.Baked, b.Units)
	}

	// Chroot disk/tmp/base GC helpers must never choke on the R2 base record.
	e.MeasureDisk(t.Context())
	e.sweepTmp()
	e.collectBases(t.Context())
}

func TestManagedFreshenCancelWhileQueuedSkipsBeforeStartAndRollsBackOnStartFail(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)

	proj := &pb.HostedProject{Name: "hotbed"}

	// Case 1: Stop while queued -> BeforeStart never runs, Wait unblocks with CANCELLED.
	e.cfg.System.(*fake.System).Psi = 30
	e.Sample()
	var beforeCalls atomic.Int32
	h1, err := e.startManagedFreshen(t.Context(), managedFreshenSpec{
		Project: proj,
		BaseID:  "hotbed-vm-11111111",
		Recipe:  "11111111aaaaaaaa",
		Arch:    "amd64",
		Cold:    true,
		Script:  "echo hi",
		VMID:    "base-hotbed-vm-11111111",
		BeforeStart: func(context.Context) error {
			beforeCalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.admit(t.Context())
	if _, err := e.Stop(t.Context(), h1.CommandID(), "cancelled by test"); err != nil {
		t.Fatal(err)
	}
	res1, err := h1.Wait(t.Context())
	if err != nil {
		t.Fatalf("Wait after stop: %v", err)
	}
	if res1.State != cancelled {
		t.Fatalf("res1.State = %v, want CANCELLED", res1.State)
	}
	if beforeCalls.Load() != 0 {
		t.Fatalf("BeforeStart ran %d times for queued-cancelled build, want 0", beforeCalls.Load())
	}
	h1.Finish(false, res1, cladefs.CellRef{}, "cancelled")

	// Case 2: the guest fails to start it after BeforeStart booted its VM ->
	// OnStartFail cleans up the VM.
	store2 := &fake.Store{Root: t.TempDir()}
	baseImg2 := fake.BaseImage(store2)
	e2, err := NewEngine(t.Context(), EngineConfig{
		Dir:       t.TempDir(),
		NodeID:    "n-failstart",
		Host:      "n-failstart",
		BaseImage: baseImg2,
		Store:     store2,
		Units:     &fake.Units{},
		Runtime: &stubWorkspaceRuntime{onStart: func(string, runtime.CommandSpec) error {
			return errors.New("guestd start failed")
		}},
		RuntimeFor: func(string) bool { return false },
		System:     fake.NewSystem(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e2.Close() })
	e2.Sample()
	var startFailCalls atomic.Int32
	h2, err := e2.startManagedFreshen(t.Context(), managedFreshenSpec{
		Project: proj,
		BaseID:  "hotbed-vm-22222222",
		Recipe:  "22222222bbbbbbbb",
		Arch:    "amd64",
		Cold:    true,
		Script:  "echo hi",
		VMID:    "base-hotbed-vm-22222222",
		BeforeStart: func(context.Context) error {
			return nil
		},
		OnStartFail: func() {
			startFailCalls.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e2.admit(t.Context())
	res2, err := h2.Wait(t.Context())
	if err != nil {
		t.Fatalf("Wait after start failure: %v", err)
	}
	if res2.State != failed {
		t.Fatalf("res2.State = %v, want FAILED", res2.State)
	}
	if startFailCalls.Load() != 1 {
		t.Fatalf("OnStartFail calls = %d, want 1", startFailCalls.Load())
	}
	h2.Finish(false, res2, cladefs.CellRef{}, res2.Reason)
}

func TestReconcileLoadedEndsInterruptedCladefsBasesAndWorkspaces(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)

	e.mu.Lock()
	b := &pb.Base{
		Id:          "cladefs-fuse-deadbeef",
		Project:     "cladefs",
		NodeId:      e.cfg.NodeID,
		Generation:  1,
		State:       building,
		Command:     "f-cladefs-fuse-deadbeef-abc123",
		CladefsCell: &pb.CladefsCell{BaseId: "cladefs-fuse-deadbeef", Project: "cladefs", Arch: "arm64"},
	}
	c := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id: b.Command, NodeId: e.cfg.NodeID, Kind: "freshen", State: running,
			Argv: "freshen " + b.Id, Project: "cladefs", QueuedAt: now.UnixMilli(),
		},
		Project: "cladefs", BaseId: b.Id,
	})
	w := &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id: "ws-interrupted", Project: "cladefs", BaseId: b.Id, NodeId: e.cfg.NodeID,
			State: preparing, Runtime: runtime.KindCladefs, Reason: "preparing cladefs R2 base",
		},
		Volume: "ws/ws-interrupted",
	}}
	e.bases[b.Id] = b
	e.commands[c.cmd().Id] = c
	e.workspaces[w.ws().Id] = w
	e.mu.Unlock()

	e.reconcileLoaded()

	e.mu.Lock()
	defer e.mu.Unlock()
	// Stopped part way by the restart, it is unbuilt, not failed (issue 49).
	if got := e.bases[b.Id]; got.State != stale || got.GetBuiltAt() != 0 ||
		got.FailureReason != "stopped before it finished (interrupted by worker restart); the next run freshens it again" {
		t.Fatalf("interrupted cladefs base = (%v, built at %d, %q), want stale and unbuilt, stopped by the restart", got.State, got.GetBuiltAt(), got.FailureReason)
	}
	if e.commands[b.Command].cmd().State != cancelled {
		t.Fatalf("interrupted cladefs freshen command state = %v, want CANCELLED", e.commands[b.Command].cmd().State)
	}
	if e.workspaces["ws-interrupted"].ws().State != failedWS {
		t.Fatalf("interrupted preparing cladefs workspace state = %v, want FAILED", e.workspaces["ws-interrupted"].ws().State)
	}
}

// A base build's freshen launches in its build VM, named to the guest
// executor as what it runs in: nothing smuggles the VM into its
// environment.
func TestManagedVMFreshenLaunchesInItsBuildVM(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	c := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "f-cladefs-vm-12345678-abc123", Kind: "freshen", Args: []string{"/bin/bash", "-c", "echo ok"}, Limits: &pb.CommandLimits{CpuWeight: 100}},
		Dir:     "/work",
		Env:     []string{"FOO=bar"},
	})
	c.managedFreshen = &managedFreshen{vmID: "base-cladefs-vm-12345678"}
	runInVMs(t, e)
	e.mu.Lock()
	inGuest := e.runsInGuest(c)
	l, err := e.launch(c)
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	if !inGuest || l.ref.target != "base-cladefs-vm-12345678" || l.ref.id != c.cmd().Id || l.ref.unit != c.unitName() {
		t.Fatalf("launch ref = %+v (in guest %v), want the build VM base-cladefs-vm-12345678", l.ref, inGuest)
	}

	var gotWSID string
	var gotSpec runtime.CommandSpec
	rt := &stubWorkspaceRuntime{
		onStart: func(wsID string, spec runtime.CommandSpec) error {
			gotWSID, gotSpec = wsID, spec
			return nil
		},
	}
	g := newGuestExecutor(t.Context(), rt, nil, 1000, 1000)
	t.Cleanup(g.Close)
	if err := g.Start(t.Context(), l); err != nil {
		t.Fatalf("guestExecutor.Start: %v", err)
	}
	if gotWSID != "base-cladefs-vm-12345678" || gotSpec.UID != 1000 || gotSpec.GID != 1000 {
		t.Fatalf("started in %q as %d:%d, want base-cladefs-vm-12345678 as 1000:1000", gotWSID, gotSpec.UID, gotSpec.GID)
	}
	if !slices.Contains(gotSpec.Env, "FOO=bar") || !slices.Contains(gotSpec.Env, "HOTBED_COMMAND=f-cladefs-vm-12345678-abc123") {
		t.Fatalf("guest env = %v, want the command's own and HOTBED_COMMAND", gotSpec.Env)
	}
	for _, kv := range gotSpec.Env {
		if strings.HasPrefix(kv, "HOTBED_RUNTIME_TARGET=") || strings.HasPrefix(kv, "HOME=") {
			t.Fatalf("guest env = %v: a freshen brings its own HOME, and nothing names its VM", gotSpec.Env)
		}
	}
}

func TestCommandRuntimeSetForWorkspacesAndFreshens(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	e.mu.Lock()
	for _, tc := range []struct {
		id string
		rt string
	}{
		{id: "ws-rt-vm", rt: runtime.KindVM},
		{id: "ws-rt-cladefs", rt: runtime.KindCladefs},
		{id: "ws-rt-legacy", rt: ""},
	} {
		e.workspaces[tc.id] = &workspace{rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{
				Id: tc.id, Project: "cladefs", NodeId: e.cfg.NodeID,
				State: idle, Runtime: tc.rt,
			},
			Volume: "ws/" + tc.id,
		}}
	}
	e.mu.Unlock()

	for _, tc := range []struct {
		wsID string
		want string
	}{
		{wsID: "ws-rt-vm", want: runtime.KindVM},
		{wsID: "ws-rt-cladefs", want: runtime.KindCladefs},
		{wsID: "ws-rt-legacy", want: ""},
	} {
		cmd, err := e.Exec(t.Context(), &pb.RunCommandRequest{
			WorkspaceId: tc.wsID,
			Args:        []string{"true"},
			Kind:        "shell",
		})
		if err != nil {
			t.Fatalf("Exec(%s): %v", tc.wsID, err)
		}
		if cmd.Runtime != tc.want {
			t.Fatalf("live command for %s: Runtime = %q, want %q", tc.wsID, cmd.Runtime, tc.want)
		}
		e.mu.Lock()
		c := e.commands[cmd.Id]
		e.endBy(c, succeeded, int32Ptr(0), "", nil)
		e.mu.Unlock()
	}

	evs, err := e.db.events(0, 100)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	gotFinished := map[string]string{}
	for _, ev := range evs {
		if fc := ev.GetCommand().GetFinished(); fc != nil {
			gotFinished[fc.WorkspaceId] = fc.Runtime
		}
	}
	for wsID, want := range map[string]string{
		"ws-rt-vm":      runtime.KindVM,
		"ws-rt-cladefs": runtime.KindCladefs,
		"ws-rt-legacy":  "",
	} {
		if gotFinished[wsID] != want {
			t.Fatalf("finished command for %s: Runtime = %q, want %q", wsID, gotFinished[wsID], want)
		}
	}

	vmHandle, err := e.startManagedFreshen(t.Context(), managedFreshenSpec{
		Project: &pb.HostedProject{Name: "cladefs"},
		BaseID:  "cladefs-vm-99999999",
		VMID:    "base-cladefs-vm-99999999",
		Script:  "true",
	})
	if err != nil {
		t.Fatalf("startManagedFreshen(vm): %v", err)
	}
	vmCmd, ok := e.Command(vmHandle.CommandID())
	if !ok {
		t.Fatalf("Command(%s) not found", vmHandle.CommandID())
	}
	if vmCmd.Runtime != runtime.KindVM {
		t.Fatalf("managed VM freshen Runtime = %q, want %q", vmCmd.Runtime, runtime.KindVM)
	}
}

func int32Ptr(v int32) *int32 { return &v }

type stubWorkspaceRuntime struct {
	runtime.WorkspaceRuntime
	onStart func(wsID string, spec runtime.CommandSpec) error
}

func (s *stubWorkspaceRuntime) Kind() string { return runtime.KindVM }

func (s *stubWorkspaceRuntime) StartCommand(_ context.Context, wsID string, spec runtime.CommandSpec) error {
	if s.onStart != nil {
		return s.onStart(wsID, spec)
	}
	return nil
}

func (s *stubWorkspaceRuntime) StreamLogs(_ context.Context, _, _ string, _ int64, _ bool, _ io.Writer) (int64, error) {
	return 0, nil
}

func TestOutputParsesGitPhaseAndLiveStepSnapshot(t *testing.T) {
	t.Parallel()
	out := newOutput("")
	out.add([]byte("::hotbed:: phase-done git 1250000"))
	out.add([]byte("::hotbed:: step 1/2 deps"))
	out.add([]byte("::hotbed:: step-done deps 4500000"))
	out.add([]byte("::hotbed:: step 2/2 build"))

	step, steps, name, startMs, done, gitSec, gitDone := out.freshenLive()
	if !gitDone || gitSec != 1.25 {
		t.Fatalf("git = (%v, %v), want (true, 1.25)", gitDone, gitSec)
	}
	if step != 2 || steps != 2 || name != "build" || startMs == 0 || done {
		t.Fatalf("freshenLive = (%d/%d %q start=%d done=%v)", step, steps, name, startMs, done)
	}

	planned := []*pb.AppliedStep{
		{Name: "deps", Hash: "aaa", Ran: true},
		{Name: "build", Hash: "bbb", Ran: true},
		{Name: "cached", Hash: "ccc", Ran: false, Ok: true, Seconds: 3.0},
	}
	live := out.snapshotLive(planned)
	if len(live) != 3 {
		t.Fatalf("snapshotLive len = %d, want 3", len(live))
	}
	if !live[0].Ok || live[0].Seconds != 4.5 {
		t.Fatalf("live[0] (deps) = %+v, want ok=true seconds=4.5", live[0])
	}
	if live[1].Ok || live[1].Seconds != 0 {
		t.Fatalf("live[1] (build) = %+v, want ok=false seconds=0 while running", live[1])
	}
	if !live[2].Ok || live[2].Seconds != 3.0 {
		t.Fatalf("live[2] (cached) = %+v, want inherited ok=true seconds=3.0", live[2])
	}
}

// followingRuntime streams a guest command's log until its context ends, as
// guestd does for a command that runs on.
type followingRuntime struct {
	stubWorkspaceRuntime
	streaming chan struct{}
}

func (f *followingRuntime) StreamLogs(ctx context.Context, _, _ string, _ int64, _ bool, _ io.Writer) (int64, error) {
	f.streaming <- struct{}{}
	<-ctx.Done()
	return 0, ctx.Err()
}

// Closing the guest executor ends the log pumps of guest commands that run
// on, started or re-attached, and waits for them: none outlives the engine.
func TestGuestExecutorCloseEndsEveryLogPump(t *testing.T) {
	t.Parallel()
	rt := &followingRuntime{streaming: make(chan struct{}, 2)}
	ru := newGuestExecutor(t.Context(), rt, &fake.Units{}, 0, 0)
	if err := ru.Start(t.Context(), launch{
		ref:   cmdRef{unit: "hotbed-c1", target: "ws1", id: "c1"},
		guest: runtime.CommandSpec{ID: "c1", Argv: []string{"true"}},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ru.register(cmdRef{unit: "hotbed-c2", target: "ws1", id: "c2"}, "")
	<-rt.streaming
	<-rt.streaming
	started := []*rtCmd{ru.lookup("hotbed-c1"), ru.lookup("hotbed-c2")}
	ru.Close()
	for _, rc := range started {
		select {
		case <-rc.done:
		default:
			t.Fatalf("%s's log pump still runs after Close", rc.cmdID)
		}
	}
	// After Close no pump starts: the command is tracked, its pump done.
	ru.register(cmdRef{unit: "hotbed-c3", target: "ws1", id: "c3"}, "")
	select {
	case <-ru.lookup("hotbed-c3").done:
	default:
		t.Fatal("a log pump started after Close")
	}
}

// The freshen command a prepared base queues is the base's beginManagedBase
// named, of the same generation: the cluster sees one freshen from its
// preparation to its end, and the preparation tracks it no more once it has
// queued (issue 47).
func TestManagedFreshenKeepsThePreparedBasesCommandAndGeneration(t *testing.T) {
	t.Parallel()
	e, _, _, _ := newLifecycleTestEngine(t)
	proj := &pb.HostedProject{Name: "demo", Repos: []*pb.Repo{{Id: "app"}}}
	spec := managedFreshenSpec{Project: proj, BaseID: "demo-vm-12345678", Recipe: "12345678abcdef", Runtime: runtime.KindVM, Cold: true}
	prep := e.beginManagedBase(spec)
	prep.phase("forking it")
	e.mu.Lock()
	gen, doing := e.bases[spec.BaseID].Generation, e.preparingBases[spec.BaseID]
	e.mu.Unlock()
	if prep.commandID() == "" || doing != "forking it" {
		t.Fatalf("prepared base: command %q, doing %q; want a command and %q", prep.commandID(), doing, "forking it")
	}

	spec.CommandID, spec.Script, spec.VMID = prep.commandID(), "true", "base-"+spec.BaseID
	h, err := e.startManagedFreshen(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	prep.phase("too late")
	prep.fail("too late")
	e.mu.Lock()
	b := e.bases[spec.BaseID]
	_, stillDoing := e.preparingBases[spec.BaseID]
	e.mu.Unlock()
	if h.CommandID() != prep.commandID() || b.Command != prep.commandID() || b.Generation != gen || b.State != building || stillDoing {
		t.Fatalf("queued: command %q (base's %q), generation %d, %v, still preparing %v; want %q, %d, building, not preparing",
			h.CommandID(), b.Command, b.Generation, b.State, stillDoing, prep.commandID(), gen)
	}
}

// A base whose build is cancelled while it prepares is unbuilt, not failed,
// as one stopped while its command ran is (issue 49): nothing holds it
// against the project's steps.
func TestPreparedBaseCancelledIsUnbuiltNotFailed(t *testing.T) {
	t.Parallel()
	e, _, _, _ := newLifecycleTestEngine(t)
	spec := managedFreshenSpec{Project: &pb.HostedProject{Name: "demo"}, BaseID: "demo-vm-87654321", Runtime: runtime.KindVM}
	prep := e.beginManagedBase(spec)
	prep.phase("provisioning the base image k")
	prep.interrupt("context canceled")
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.bases[spec.BaseID]
	_, stillDoing := e.preparingBases[spec.BaseID]
	if !unbuilt(b) || b.State != stale || stillDoing {
		t.Fatalf("cancelled while preparing: %v, unbuilt %v, still preparing %v; want stale, unbuilt, not preparing", b.State, unbuilt(b), stillDoing)
	}
	if want := "stopped before it finished (context canceled); the next run freshens it again"; b.FailureReason != want {
		t.Fatalf("its reason %q, want %q", b.FailureReason, want)
	}
}

// An adopted base records the steps it ran, as its metadata says: those of
// the project it lists in the project's order, then the others (a repo's,
// which the unresolved project does not list), never one it did not run.
func TestAdoptedBaseRecordsTheStepsItRan(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	proj := &pb.HostedProject{
		Name:  "app",
		Repos: []*pb.Repo{{Id: "app", Url: "https://example.invalid/app.git"}},
		Steps: []*pb.Step{{Name: "deps", Hash: "h1"}, {Name: "lint", Hash: "h3"}},
	}
	e.recordWarmCladefsBase(proj, &projectBase{
		BaseID: "app-vm-12345678", Ref: cladefs.CellRef{Tenant: 1, Cell: 2, Version: 3},
		StepHashes: map[string]string{"app/20-b": "hb", "deps": "h1", "app/10-a": "ha"},
	}, "amd64")
	e.mu.Lock()
	b := clone(e.bases["app-vm-12345678"])
	e.mu.Unlock()
	var got []string
	for _, s := range b.Steps {
		got = append(got, s.Name+"="+s.Hash)
	}
	if want := []string{"deps=h1", "app/10-a=ha", "app/20-b=hb"}; !slices.Equal(got, want) {
		t.Fatalf("adopted base's steps = %v, want %v", got, want)
	}
}

// Regression test for board 16942: auto-capture calls recordWarmCladefsBase
// with a minimal HostedProject{Name, ScratchEpoch} whose Repos slice is empty.
// recordWarmCladefsBase must still populate b.Repos from pbBase.Repos so
// `hotbed project bases` shows repo@commit instead of a blank commit field.
func TestRecordWarmCladefsBasePreservesCapturedRepoCommits(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	e.recordWarmCladefsBase(&pb.HostedProject{Name: "cladefs", ScratchEpoch: 1}, &projectBase{
		BaseID: "cladefs-vm-cap-h5ouajkg",
		Ref:    cladefs.CellRef{Tenant: 1, Cell: 9, Version: 4},
		Repos:  map[string]string{"cladefs": "9569084abcdef1234567890abcdef1234567890a"},
	}, "amd64")
	e.mu.Lock()
	b := clone(e.bases["cladefs-vm-cap-h5ouajkg"])
	e.mu.Unlock()
	if b == nil {
		t.Fatal("base not recorded")
	}
	if len(b.Repos) != 1 || b.Repos[0].Repo != "cladefs" || b.Repos[0].Commit != "9569084abcdef1234567890abcdef1234567890a" {
		t.Fatalf("captured base repos = %+v, want [cladefs@9569084...]", b.Repos)
	}
}

// A capture replaces the local base but never measures a local build (#14974).
func TestFreshenGuaranteeSurvivesCaptureAndRestart(t *testing.T) {
	t.Parallel()
	e, _, _, _ := parkEngine(t)
	p := &pb.HostedProject{Name: "app"}
	b := &pb.Base{Id: "app-vm-local", Project: p.Name, Command: "f-local", State: building}
	e.bases[b.Id] = b
	h := &managedFreshenHandle{e: e, baseID: b.Id, cmdID: b.Command}
	h.Finish(true, managedFreshenResult{PeakMemory: 22 << 30}, cladefs.CellRef{Cell: 1, Version: 1}, "")
	e.recordWarmCladefsBase(p, &projectBase{BaseID: "app-vm-cap-new", Ref: cladefs.CellRef{Cell: 2, Version: 2}}, "amd64")
	e.collectBases(t.Context())
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.bases[b.Id] != nil || e.bases["app-vm-cap-new"] == nil {
		t.Fatal("expected the capture to replace the locally built base")
	}
	if got := e.freshenGuarantee(p.Name); got != e.admitLimit() {
		t.Fatalf("after capture reserved %d, want full node budget %d", got, e.admitLimit())
	}
	raw, err := e.db.loadFreshenBudget()
	if err != nil {
		t.Fatal(err)
	}
	restarted := &Engine{freshenBudget: newFreshenBudget(nil, nil)}
	if err := restarted.freshenBudget.load(raw); err != nil {
		t.Fatal(err)
	}
	if got := restarted.freshenGuarantee(p.Name); got != 22<<30 {
		t.Fatalf("reloaded peak = %d, want uncapped 22 GiB", got)
	}
	if got := restarted.freshenGuarantee("other"); got != 0 {
		t.Fatalf("another project inherited %d bytes", got)
	}
}

func TestCollectBasesPrunesSupersededFailedCladefsBases(t *testing.T) {
	t.Parallel()
	e, _, _, _ := parkEngine(t)
	p := &pb.HostedProject{Name: "cladefs"}
	e.mu.Lock()
	e.projects = map[string]*pb.HostedProject{p.Name: p}
	e.bases["cladefs-vm-fail1"] = &pb.Base{
		Id:          "cladefs-vm-fail1",
		Project:     p.Name,
		Generation:  1,
		State:       broken,
		Runtime:     "vm",
		CladefsCell: &pb.CladefsCell{BaseId: "cladefs-vm-fail1", Project: p.Name, Runtime: "vm"},
	}
	e.bases["cladefs-vm-fail2"] = &pb.Base{
		Id:          "cladefs-vm-fail2",
		Project:     p.Name,
		Generation:  2,
		State:       broken,
		Runtime:     "vm",
		CladefsCell: &pb.CladefsCell{BaseId: "cladefs-vm-fail2", Project: p.Name, Runtime: "vm"},
	}
	e.bases["cladefs-fuse-fail1"] = &pb.Base{
		Id:          "cladefs-fuse-fail1",
		Project:     p.Name,
		Generation:  1,
		State:       broken,
		Runtime:     "cladefs",
		CladefsCell: &pb.CladefsCell{BaseId: "cladefs-fuse-fail1", Project: p.Name, Runtime: "cladefs"},
	}
	e.mu.Unlock()

	// While gen 2 is the newest VM generation, gen 1 is pruned and gen 2 stays
	// visible alongside the separate cladefs-FUSE runtime kind's newest failure.
	e.collectBases(t.Context())
	e.mu.Lock()
	if e.bases["cladefs-vm-fail1"] != nil {
		e.mu.Unlock()
		t.Fatal("expected superseded failed VM base gen 1 to be collected")
	}
	if e.bases["cladefs-vm-fail2"] == nil {
		e.mu.Unlock()
		t.Fatal("expected newest failed VM base gen 2 to stay visible until superseded")
	}
	if e.bases["cladefs-fuse-fail1"] == nil {
		e.mu.Unlock()
		t.Fatal("expected failed cladefs-FUSE base not to be pruned by a different runtime kind")
	}
	e.mu.Unlock()

	// Once a newer warm VM base arrives (gen 3), gen 2's failed VM base is collected
	// while the unrelated cladefs-FUSE failure stays untouched.
	e.recordWarmCladefsBase(p, &projectBase{BaseID: "cladefs-vm-warm3", Ref: cladefs.CellRef{Cell: 3, Version: 1}}, "amd64")
	e.collectBases(t.Context())
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.bases["cladefs-vm-fail2"] != nil {
		t.Fatal("expected failed VM base gen 2 to be collected once superseded by warm gen 3")
	}
	if e.bases["cladefs-vm-warm3"] == nil {
		t.Fatal("expected warm VM base gen 3 to remain")
	}
	if e.bases["cladefs-fuse-fail1"] == nil {
		t.Fatal("expected unrelated cladefs-FUSE base to remain untouched")
	}
}

func TestCollectBasesPrunesForgottenCladefsBasesAndLegacyChrootBasesOnVMOnlyNode(t *testing.T) {
	t.Parallel()
	e, _, _, _ := parkEngine(t)
	e.mu.Lock()
	e.projects = map[string]*pb.HostedProject{
		"hotbed":  {Name: "hotbed"},
		"cladefs": {Name: "cladefs"},
		"bouncer": {Name: "bouncer"},
	}
	// Stale VM and cladefs-FUSE bases whose CladefsCell was cleared (e.g. by
	// forgetCladefsCells on a bucket wipe/switch) must still be recognized as
	// cladefs bases and collected without requiring a newer generation.
	e.bases["bouncer-vm-cap-73jtvqya"] = &pb.Base{
		Id:         "bouncer-vm-cap-73jtvqya",
		Project:    "bouncer",
		Generation: 1,
		State:      stale,
		Runtime:    runtime.KindVM,
	}
	e.bases["cladefs-fuse-old"] = &pb.Base{
		Id:         "cladefs-fuse-old",
		Project:    "cladefs",
		Generation: 2,
		State:      stale,
		Runtime:    runtime.KindCladefs,
	}
	// Legacy local chroot warm bases (empty runtime or "chroot").
	e.bases["hotbed-g70"] = &pb.Base{
		Id:         "hotbed-g70",
		Project:    "hotbed",
		Generation: 70,
		State:      warm,
		Runtime:    "",
	}
	e.bases["cladefs-g80"] = &pb.Base{
		Id:         "cladefs-g80",
		Project:    "cladefs",
		Generation: 80,
		State:      warm,
		Runtime:    "chroot",
	}
	// On a non-VM-only (chroot) worker, warm chroot bases stay untouched while
	// stale cell-less VM/FUSE bases are collected.
	e.mu.Unlock()

	e.collectBases(t.Context())
	e.mu.Lock()
	if e.bases["bouncer-vm-cap-73jtvqya"] != nil {
		e.mu.Unlock()
		t.Fatal("expected stale VM base with nil CladefsCell to be collected")
	}
	if e.bases["cladefs-fuse-old"] != nil {
		e.mu.Unlock()
		t.Fatal("expected stale cladefs-FUSE base with nil CladefsCell to be collected")
	}
	if e.bases["hotbed-g70"] == nil || e.bases["cladefs-g80"] == nil {
		e.mu.Unlock()
		t.Fatal("expected warm local chroot bases to remain on a non-VM-only worker")
	}

	// Switch the engine to a VM-only cladefs worker (no local base image,
	// runtimes=["vm"]): warm legacy chroot bases can never be used or
	// superseded and must be collected once unused.
	vmb := newVMBackend(t.TempDir(), statedir.VMConfig{Enabled: true})
	e.cfg.VM = vmb
	e.cfg.BaseImage = nil
	e.resources.Runtimes = []string{runtime.KindVM}
	// Keep one warm VM base to ensure it is NOT touched.
	e.bases["hotbed-vm-cap-live"] = &pb.Base{
		Id:          "hotbed-vm-cap-live",
		Project:     "hotbed",
		Generation:  1,
		State:       warm,
		Runtime:     runtime.KindVM,
		CladefsCell: &pb.CladefsCell{Tenant: 0, Cell: 42, Version: 1, BaseId: "hotbed-vm-cap-live", Project: "hotbed", Runtime: runtime.KindVM},
	}
	e.mu.Unlock()

	e.collectBases(t.Context())
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.bases["hotbed-g70"] != nil {
		t.Fatal("expected orphaned legacy chroot base hotbed-g70 to be collected on VM-only worker")
	}
	if e.bases["cladefs-g80"] != nil {
		t.Fatal("expected orphaned legacy chroot base cladefs-g80 to be collected on VM-only worker")
	}
	if e.bases["hotbed-vm-cap-live"] == nil {
		t.Fatal("expected warm VM base to remain on VM-only worker")
	}
}
