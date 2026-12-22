package worker

import (
	"context"
	"fmt"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
)

// newTestCladefsCore is the core of a VMBackend keeping its state in dir and
// reaching cladefsd through api.
func newTestCladefsCore(t *testing.T, kind, dir string, api cladefsdv1.CladefsdClient) *cladefsCore {
	t.Helper()
	store, err := cladefs.NewStore(t.Context(), cladefs.Config{CellRoot: filepath.Join(dir, "cells")}, api, nil, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if kind != runtime.KindVM {
		t.Fatalf("no cladefs backend of kind %q", kind)
	}
	b := newVMBackend(dir, statedir.VMConfig{})
	core := &b.cladefsCore
	core.store.Store(store)
	return core
}

// succeedingFreshen runs every base build's freshen to success at once.
func succeedingFreshen(_ context.Context, s managedFreshenSpec) (*managedFreshenHandle, error) {
	return &managedFreshenHandle{
		baseID: s.BaseID,
		cmdID:  "f-" + s.BaseID,
		stubResult: &managedFreshenResult{
			BaseID: s.BaseID, CommandID: "f-" + s.BaseID, RepoHeads: s.Heads, State: succeeded, Started: true,
		},
	}, nil
}

// A build's cell can still be busy right after what built on it let it go
// (a VM's virtio-extent session): the backend retries making its version
// rather than throw a finished build away.
func TestProjectBaseBuildRetriesABusyMakeVersion(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{runtime.KindVM} {
		t.Run(kind, func(t *testing.T) {
			busy := 2
			api := &fakeRetireCladefsClient{nextCell: 700, nextVersion: 10, makeVersionErr: func(*cladefsdv1.MakeVersionRequest) error {
				if busy > 0 {
					busy--
					return syscall.EBUSY
				}
				return nil
			}}
			core := newTestCladefsCore(t, kind, t.TempDir(), api)
			spec := baseimage.Spec{Image: "debian:trixie-slim", Arch: goruntime.GOARCH}.Normalized()
			core.baseImages[core.peer.baseKey(spec)] = cladefs.CellRef{Cell: 600, Version: 1}
			proj := &pb.HostedProject{Name: "demo", Repos: []*pb.Repo{{Id: "app", Url: "https://example.invalid/app.git", Branch: "main"}}}

			base, err := core.EnsureProjectBase(t.Context(), proj, map[string]string{"app": "abc123"}, nil, spec, nil, nil, nil, succeedingFreshen)
			if err != nil {
				t.Fatalf("EnsureProjectBase: %v", err)
			}
			if busy != 0 || len(api.makeVersionReqs) != 3 {
				t.Fatalf("MakeVersion asked %d times (%d busy answers left), want 3: twice busy, then made", len(api.makeVersionReqs), busy)
			}
			if base.Ref.Version != 11 || base.Ref.Cell == 0 {
				t.Fatalf("base %+v, want the cell built on at version 11", base.Ref)
			}
		})
	}
}

// Regression test: versionAndSyncBusyWait must exceed cladefsd's 20s
// wait_closed EBUSY timeout so slow R2-upload closes on macOS nodes get
// retried instead of discarding a finished base image build after one retry.
func TestVersionAndSyncBusyWaitExceedsSlowCloseTimeout(t *testing.T) {
	t.Parallel()
	if versionAndSyncBusyWait <= 20*time.Second {
		t.Fatalf("versionAndSyncBusyWait = %v, must exceed cladefsd's 20s wait_closed EBUSY timeout", versionAndSyncBusyWait)
	}
	attempts := 0
	ver, err := makeVersionAndSyncAfterStop(t.Context(), func(ctx context.Context) (uint64, error) {
		attempts++
		if attempts <= 3 {
			time.Sleep(25 * time.Millisecond)
			return 0, storage.ErrBusy
		}
		return 42, nil
	}, 250*time.Millisecond, 5*time.Millisecond)
	if err != nil || ver != 42 || attempts != 4 {
		t.Fatalf("makeVersionAndSyncAfterStop = (%d, %v) after %d attempts, want (42, nil) after 4", ver, err, attempts)
	}
}

// Without a freshen runner, neither backend builds a base: there is no
// other way to run a build's freshen (the VM backend once had one, never
// reached).
func TestProjectBaseBuildNeedsAFreshenRunner(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{runtime.KindVM} {
		t.Run(kind, func(t *testing.T) {
			api := &fakeRetireCladefsClient{nextCell: 700, nextVersion: 10}
			core := newTestCladefsCore(t, kind, t.TempDir(), api)
			spec := baseimage.Spec{Image: "debian:trixie-slim", Arch: goruntime.GOARCH}.Normalized()
			core.baseImages[core.peer.baseKey(spec)] = cladefs.CellRef{Cell: 600, Version: 1}
			proj := &pb.HostedProject{Name: "demo", Repos: []*pb.Repo{{Id: "app", Url: "https://example.invalid/app.git", Branch: "main"}}}

			if _, err := core.EnsureProjectBase(t.Context(), proj, map[string]string{"app": "abc123"}, nil, spec, nil, nil, nil, nil); err == nil {
				t.Fatal("EnsureProjectBase built a base without a freshen runner")
			}
			if len(api.forkReqs) != 0 {
				t.Fatalf("forked %d cells for a build that cannot run, want none", len(api.forkReqs))
			}
		})
	}
}

type stubPrepareCladefsBackend struct {
	cladefsBackend
	attempts int
	failN    int
	// fail is what each of the first failN attempts fails with; nil for
	// ResourceExhausted.
	fail error
}

func (s *stubPrepareCladefsBackend) PrepareWorkspace(_ context.Context, _ string, _ cladefs.CellRef, _ uint64, _ bool) (*pb.CladefsCell, error) {
	s.attempts++
	if s.attempts <= s.failN {
		if s.fail != nil {
			return nil, s.fail
		}
		return nil, fmt.Errorf("fork workspace cell: %w", status.Error(codes.ResourceExhausted, "the host's memory is full"))
	}
	return &pb.CladefsCell{Tenant: 1, Cell: 901, Version: 0}, nil
}

// board 14866: a workspace forked while cladefsd restarts (refusing calls
// as it drains, then its socket gone until the next one listens) waits for
// the next cladefsd and forks there, saying why it waits; one that stays
// away past cladefsdRestartWait fails the workspace, saying cladefsd did
// not answer.
func TestPrepareCladefsCellWaitsForARestartingCladefsd(t *testing.T) {
	origBackoff, origWait := cladefsMemoryWaitBackoff, cladefsdRestartWait
	cladefsMemoryWaitBackoff = 5 * time.Millisecond
	t.Cleanup(func() { cladefsMemoryWaitBackoff, cladefsdRestartWait = origBackoff, origWait })

	store := &fake.Store{Root: t.TempDir()}
	e, err := NewEngine(t.Context(), EngineConfig{
		Dir: t.TempDir(), NodeID: "n1", Host: "ubu1", Store: store, BaseImage: fake.BaseImage(store),
		Units: &fake.Units{}, System: fake.NewSystem(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	w := &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{Id: "ws-restart", Project: "cladefs", State: preparing, Reason: "preparing"},
	}}
	e.mu.Lock()
	e.workspaces["ws-restart"] = w
	e.mu.Unlock()
	gone := fmt.Errorf("fork cladefs workspace ws-restart: %w", status.Error(codes.Unavailable, `connection error: desc = "transport: Error while dialing: dial unix /run/cladefsd/control.sock: connect: no such file or directory"`))

	cladefsdRestartWait = 2 * time.Second
	stub := &stubPrepareCladefsBackend{failN: 3, fail: gone}
	cell, err := e.prepareCladefsCell(t.Context(), w, stub, "ws-restart", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 1}, 1, false, unit.VMBoot{}, false)
	if err != nil || stub.attempts != 4 || cell.GetCell() != 901 {
		t.Fatalf("prepareCladefsCell across a restart = %v, %v after %d attempts, want cell 901 after 4", cell, err, stub.attempts)
	}
	if want := "waiting for cladefsd to answer again (it restarts, or is down)"; w.ws().Reason != want {
		t.Errorf("workspace reason = %q, want %q", w.ws().Reason, want)
	}

	cladefsdRestartWait = 50 * time.Millisecond
	stub = &stubPrepareCladefsBackend{failN: 1 << 30, fail: gone}
	_, err = e.prepareCladefsCell(t.Context(), w, stub, "ws-restart", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 1}, 1, false, unit.VMBoot{}, false)
	if !cladefs.IsUnavailable(err) || !strings.HasPrefix(err.Error(), "cladefsd did not answer for ") {
		t.Fatalf("prepareCladefsCell with cladefsd gone = %v, want cladefsd did not answer", err)
	}
}

// When cladefsd rejects a fork with ResourceExhausted ("the host's memory is full"),
// prepareCladefsCell waits with backoff and updates the workspace reason instead of
// failing the workspace immediately.
func TestPrepareCladefsCellRetriesOnResourceExhausted(t *testing.T) {
	origBackoff, origMaxWait := cladefsMemoryWaitBackoff, cladefsMemoryWaitMaxWait
	cladefsMemoryWaitBackoff = 5 * time.Millisecond
	cladefsMemoryWaitMaxWait = 2 * time.Second
	t.Cleanup(func() {
		cladefsMemoryWaitBackoff, cladefsMemoryWaitMaxWait = origBackoff, origMaxWait
	})

	store := &fake.Store{Root: t.TempDir()}
	e, err := NewEngine(t.Context(), EngineConfig{
		Dir: t.TempDir(), NodeID: "n1", Host: "ubu1", Store: store, BaseImage: fake.BaseImage(store),
		Units: &fake.Units{}, System: fake.NewSystem(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })

	w := &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{Id: "ws-mem", Project: "cladefs", State: preparing, Reason: "preparing"},
	}}
	e.mu.Lock()
	e.workspaces["ws-mem"] = w
	e.mu.Unlock()

	stub := &stubPrepareCladefsBackend{failN: 2}
	cell, err := e.prepareCladefsCell(t.Context(), w, stub, "ws-mem", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 1}, 1, false, unit.VMBoot{}, false)
	if err != nil {
		t.Fatalf("prepareCladefsCell: %v", err)
	}
	if stub.attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (2 ResourceExhausted + 1 success)", stub.attempts)
	}
	if cell.GetCell() != 901 {
		t.Fatalf("cell = %+v, want cell 901", cell)
	}
	if !strings.Contains(w.ws().Reason, "cladefsd host memory headroom") {
		t.Fatalf("workspace reason = %q, want waiting message for cladefsd memory headroom", w.ws().Reason)
	}
}

// A base this node builds is the node's, building, from the moment its build
// begins to prepare, before its freshen command queues: a workspace waiting
// for it waits on a base the node lists, under the ID its command then has,
// and says which part of the preparation runs (issue 47: a new node spent
// 15 minutes provisioning its base image while its workspace said it waited
// for a freshen no freshen ls listed). Its fork waits out a cladefsd that
// restarts (issue 56); a preparation that fails fails the base, saying why.
func TestProjectBaseIsTheNodesWhileItPrepares(t *testing.T) {
	origBackoff, origWait := cladefsMemoryWaitBackoff, cladefsdRestartWait
	cladefsMemoryWaitBackoff, cladefsdRestartWait = 5*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { cladefsMemoryWaitBackoff, cladefsdRestartWait = origBackoff, origWait })
	for _, kind := range []string{runtime.KindVM} {
		t.Run(kind, func(t *testing.T) {
			eng, _, _, now := newLifecycleTestEngine(t)
			eng.mu.Lock()
			eng.workspaces["ws-wait"] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{
				Id: "ws-wait", Project: "demo", State: preparing, Runtime: kind, LastActiveAt: now.UnixMilli(),
			}}}
			eng.mu.Unlock()
			api := &fakeRetireCladefsClient{nextCell: 700, nextVersion: 10}
			core := newTestCladefsCore(t, kind, t.TempDir(), api)
			spec := baseimage.Spec{Image: "debian:trixie-slim", Arch: goruntime.GOARCH}.Normalized()
			core.baseImages[core.peer.baseKey(spec)] = cladefs.CellRef{Cell: 600, Version: 1}
			proj := &pb.HostedProject{Name: "demo", Repos: []*pb.Repo{{Id: "app", Url: "https://example.invalid/app.git", Branch: "main"}}}
			opts := ensureBaseOpts{BeginBase: eng.beginManagedBase}
			onTarget := func(id string) { eng.setPreparingWorkspaceBase("ws-wait", id) }

			var queued bool
			runFreshen := func(ctx context.Context, s managedFreshenSpec) (*managedFreshenHandle, error) {
				queued = true
				eng.mu.Lock()
				b, ok := eng.bases[s.BaseID]
				var phases []string
				for _, ph := range b.GetPhases() {
					phases = append(phases, ph.Name)
				}
				ws := eng.workspaceView(eng.workspaces["ws-wait"])
				eng.mu.Unlock()
				if !ok || b.State != building || s.CommandID == "" || b.Command != s.CommandID {
					t.Errorf("as its command queues, base %s = %v (command %q), want building under command %q", s.BaseID, b, b.GetCommand(), s.CommandID)
				}
				if want := []string{"base_image", "fork", core.openPhase}; strings.Join(phases, ",") != strings.Join(want, ",") {
					t.Errorf("phases recorded as it prepared = %v, want %v", phases, want)
				}
				if want := fmt.Sprintf("preparing base %s to freshen: readying its fork", s.BaseID); ws.BaseId != s.BaseID || ws.Reason != want {
					t.Errorf("waiting workspace on %q says %q, want %q", ws.BaseId, ws.Reason, want)
				}
				return succeedingFreshen(ctx, s)
			}
			// cladefsd restarts as the build forks: its first two forks find
			// it away; the third, the next cladefsd.
			away := 0
			api.forkErr = func(*cladefsdv1.ForkCellRequest) error {
				if away++; away <= 2 {
					return status.Error(codes.Unavailable, `connection error: desc = "transport: Error while dialing: dial unix /run/cladefsd/control.sock: connect: no such file or directory"`)
				}
				return nil
			}
			if _, err := core.ensureProjectBase(t.Context(), proj, map[string]string{"app": "abc123"}, nil, spec, nil, nil, onTarget, runFreshen, opts); err != nil {
				t.Fatalf("ensureProjectBase: %v", err)
			}
			if !queued || away != 3 {
				t.Fatalf("freshen queued %v after %d forks, want queued after 3", queued, away)
			}

			// The next build's preparation fails, on the base built before and
			// then from the base image: its base fails, saying why.
			api.forkErr = func(*cladefsdv1.ForkCellRequest) error { return status.Error(codes.Unavailable, "cladefsd is gone") }
			res, err := core.ensureProjectBase(t.Context(), proj, map[string]string{"app": "def456"}, nil, spec, nil, nil, onTarget, runFreshen, opts)
			if err == nil || !strings.Contains(err.Error(), "cladefsd did not answer for ") || !strings.Contains(err.Error(), "cladefsd is gone") {
				t.Fatalf("after a failed preparation: %+v, %v; want its fork's error", res, err)
			}
			eng.mu.Lock()
			defer eng.mu.Unlock()
			var broke []string
			for _, b := range eng.bases {
				if b.State == broken {
					broke = append(broke, b.Id+": "+b.FailureReason)
				}
			}
			if len(broke) != 1 || !strings.Contains(broke[0], "cladefsd is gone") {
				t.Fatalf("bases broken = %v, want the one whose fork failed, saying why", broke)
			}
		})
	}
}

type ctxCheckRuntime struct {
	*runtime.GuestRuntime
	called        bool
	discardCalled bool
	ctxErr        error
	hasDeadline   bool
}

func (r *ctxCheckRuntime) Teardown(ctx context.Context, _ string) error {
	r.called = true
	r.ctxErr = ctx.Err()
	_, r.hasDeadline = ctx.Deadline()
	return nil
}

func (r *ctxCheckRuntime) TeardownForDiscard(ctx context.Context, wsID string) error {
	r.discardCalled = true
	return r.Teardown(ctx, wsID)
}

type ctxCheckDropBackend struct {
	cladefsBackend
	called      bool
	ctxErr      error
	hasDeadline bool
}

func (b *ctxCheckDropBackend) DeleteWorkspace(ctx context.Context, _ string) error {
	b.called = true
	b.ctxErr = ctx.Err()
	_, b.hasDeadline = ctx.Deadline()
	return nil
}

// Regression test: a canceled ReleaseWorkspace RPC context (e.g. tunnel
// reconnect or caller timeout) must not abort VM teardown or skip deleting
// the workspace's cladefs cell and orphan it on disk.
func TestDropCladefsWorkspaceDetachesFromCallerCancel(t *testing.T) {
	t.Parallel()
	eng, _, _, now := newLifecycleTestEngine(t)
	rt := &ctxCheckRuntime{GuestRuntime: runtime.NewGuestRuntime(nil)}
	eng.cfg.Runtime = rt
	eng.mu.Lock()
	eng.workspaces["ws-drop"] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{
		Id: "ws-drop", Project: "demo", State: idle, Runtime: runtime.KindVM, LastActiveAt: now.UnixMilli(),
	}}}
	eng.mu.Unlock()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	backend := &ctxCheckDropBackend{}
	eng.dropCladefsWorkspace(canceledCtx, backend, "ws-drop")

	if !rt.called || !rt.discardCalled || rt.ctxErr != nil || !rt.hasDeadline {
		t.Fatalf("TeardownForDiscard(called=%v, discardCalled=%v, ctxErr=%v, hasDeadline=%v), want called via discard path with live bounded ctx", rt.called, rt.discardCalled, rt.ctxErr, rt.hasDeadline)
	}
	if !backend.called || backend.ctxErr != nil || !backend.hasDeadline {
		t.Fatalf("DeleteWorkspace(called=%v, ctxErr=%v, hasDeadline=%v), want called with live bounded ctx", backend.called, backend.ctxErr, backend.hasDeadline)
	}
}

// Regression test: transient EBUSY right after a VM stops (while cladefsd
// finishes closing the cell session) must be retried instead of leaking the cell.
func TestDeleteWorkspaceCellRetriesTransientBusy(t *testing.T) {
	t.Parallel()
	attempts := 0
	api := &fakeRetireCladefsClient{
		deleteErr: func(*cladefsdv1.DeleteCellRequest) error {
			attempts++
			if attempts <= 2 {
				return syscall.EBUSY
			}
			return nil
		},
	}
	core := newTestCladefsCore(t, runtime.KindVM, t.TempDir(), api)
	if err := core.deleteWorkspaceCell(t.Context(), 0, 42); err != nil {
		t.Fatalf("deleteWorkspaceCell: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("DeleteCell attempts = %d, want 3 (2 EBUSY + 1 success)", attempts)
	}
}

// Regression test: when a managed VM/cladefs base freshen fails inside a setup
// step with no separate command reason (e.g. a build step exiting 1), the error
// returned to the waiting workspace and the stored Base.FailureReason must name
// the failing step and exit code rather than falling back to "freshen failed".
func TestProjectBaseBuildFailureNamesFailedStep(t *testing.T) {
	t.Parallel()
	exit1 := int32(1)
	exit2 := int32(2)
	cases := []struct {
		name       string
		res        managedFreshenResult
		wantSubstr string
	}{
		{
			name: "step exit with empty reason",
			res: managedFreshenResult{
				State:      failed,
				ExitCode:   &exit1,
				StepFailed: true,
				Steps: []*pb.AppliedStep{
					{Name: "cladefs/010-host-packages", Ran: true, Ok: true},
					{Name: "cladefs/160-bazel-build", Ran: true, Ok: false},
				},
			},
			wantSubstr: "step cladefs/160-bazel-build exited 1",
		},
		{
			name: "step timeout preserves step and reason",
			res: managedFreshenResult{
				State:      failed,
				Reason:     "its hard time limit of 30m0s passed",
				StepFailed: true,
				Steps: []*pb.AppliedStep{
					{Name: "cladefs/160-bazel-build", Ran: true, Ok: false},
				},
			},
			wantSubstr: "step cladefs/160-bazel-build: its hard time limit of 30m0s passed",
		},
		{
			name: "no failed step falls back to exit code",
			res: managedFreshenResult{
				State:    failed,
				ExitCode: &exit2,
			},
			wantSubstr: "freshen failed (exit 2)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeRetireCladefsClient{nextCell: 700, nextVersion: 10}
			core := newTestCladefsCore(t, runtime.KindVM, t.TempDir(), api)
			spec := baseimage.Spec{Image: "debian:trixie-slim", Arch: goruntime.GOARCH}.Normalized()
			core.baseImages[core.peer.baseKey(spec)] = cladefs.CellRef{Cell: 600, Version: 1}
			proj := &pb.HostedProject{
				Name:  "cladefs",
				Repos: []*pb.Repo{{Id: "cladefs", Url: "https://example.invalid/cladefs.git", Branch: "main"}},
				Steps: []*pb.Step{{Name: "cladefs/160-bazel-build", Hash: "h1", Script: "bazel build //..."}},
			}

			runner := func(_ context.Context, s managedFreshenSpec) (*managedFreshenHandle, error) {
				res := tc.res
				res.BaseID = s.BaseID
				res.CommandID = "f-" + s.BaseID
				res.RepoHeads = s.Heads
				res.Started = true
				return &managedFreshenHandle{
					baseID:     s.BaseID,
					cmdID:      "f-" + s.BaseID,
					stubResult: &res,
				}, nil
			}

			_, err := core.EnsureProjectBase(t.Context(), proj, map[string]string{"cladefs": "abc123"}, nil, spec, nil, nil, nil, runner)
			if err == nil {
				t.Fatal("EnsureProjectBase succeeded, want error")
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("EnsureProjectBase err = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}
