package worker

import (
	"strings"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"google.golang.org/protobuf/proto"
)

// A forked workspace has the project's revision when its base has every one
// of the project's steps as the project has it, else the base's, which a
// base built before bases recorded one does not know.
func TestForkedSetupRevision(t *testing.T) {
	t.Parallel()
	p := &pb.HostedProject{SetupRevision: 9, Steps: []*pb.Step{{Name: "a", Hash: "ha"}, {Name: "b", Hash: "hb"}}}
	for _, tc := range []struct {
		name string
		base *int64
		has  map[string]string
		want *int64
	}{
		{"every step, recorded", proto.Int64(4), map[string]string{"a": "ha", "b": "hb"}, proto.Int64(9)},
		{"every step, unrecorded", nil, map[string]string{"a": "ha", "b": "hb", "gone": "hg"}, proto.Int64(9)},
		{"a step missing", proto.Int64(4), map[string]string{"a": "ha"}, proto.Int64(4)},
		{"a step changed", proto.Int64(4), map[string]string{"a": "ha", "b": "old"}, proto.Int64(4)},
		{"a step missing, unrecorded", nil, map[string]string{"a": "ha"}, nil},
		{"the bare OS image", proto.Int64(0), nil, proto.Int64(0)},
	} {
		got := forkedSetupRevision(p, tc.base, tc.has)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: forkedSetupRevision = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := forkedSetupRevision(&pb.HostedProject{SetupRevision: 3}, nil, nil); got == nil || *got != 3 {
		t.Errorf("a project without steps: forkedSetupRevision = %v, want 3", got)
	}
}

// A worker that restarts while a workspace runs its setup steps keeps it
// preparing for as long as the setup command lives, and readies it, its
// revision unchanged, when that command did not survive.
func TestReconcileLoadedKeepsOrEndsAWorkspacesSetup(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)

	e.mu.Lock()
	catchingUp := func(id, cmd string) *workspace {
		w := &workspace{rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{
				Id: id, Project: "app", BaseId: "app-vm-1", NodeId: e.cfg.NodeID, State: preparing,
				Runtime: runtime.KindVM, Reason: "running the setup steps it lacks (b)", SetupRevision: proto.Int64(1),
			},
			Volume: "ws/" + id, SetupCommand: cmd,
		}}
		e.workspaces[id] = w
		return w
	}
	live := catchingUp("ws-live", "setup-live")
	gone := catchingUp("ws-gone", "setup-gone")
	e.commands["setup-live"] = e.newCommand(&pb.CommandRecord{
		Command:       &pb.Command{Id: "setup-live", NodeId: e.cfg.NodeID, WorkspaceId: "ws-live", Kind: "setup", State: running},
		Project:       "app",
		SetupRevision: 2,
	})
	e.mu.Unlock()

	e.reconcileLoaded()

	e.mu.Lock()
	defer e.mu.Unlock()
	if ws := live.ws(); ws.State != preparing || live.rec.SetupCommand != "setup-live" {
		t.Errorf("workspace whose setup still runs: %v, setup command %q; want preparing on setup-live", ws.State, live.rec.SetupCommand)
	}
	if ws := gone.ws(); ws.State != idle || gone.rec.SetupCommand != "" || ws.GetSetupRevision() != 1 ||
		!strings.Contains(ws.Reason, "interrupted by a worker restart") {
		t.Errorf("workspace whose setup command is gone: %v, setup command %q, revision %v, reason %q; want idle at 1, saying why",
			ws.State, gone.rec.SetupCommand, ws.SetupRevision, ws.Reason)
	}
}

// A setup command that ends after its workspace was released, or failed,
// leaves that workspace as it is: only a workspace preparing for it is
// readied.
func TestSetupEndLeavesAReleasedOrFailedWorkspace(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, st := range []pb.WorkspaceState{released, failedWS} {
		w := &workspace{rec: &pb.WorkspaceRecord{
			Workspace:    &pb.Workspace{Id: "ws-gone", Project: "app", State: st, Reason: "gone", SetupRevision: proto.Int64(1)},
			SetupCommand: "setup-1",
		}}
		c := e.newCommand(&pb.CommandRecord{
			Command:       &pb.Command{Id: "setup-1", WorkspaceId: "ws-gone", Kind: "setup", State: cancelled},
			SetupRevision: 2,
		})
		e.setupEndedLocked(w, c, succeeded)
		if ws := w.ws(); ws.State != st || ws.Reason != "gone" || ws.GetSetupRevision() != 1 || w.rec.SetupCommand != "" {
			t.Errorf("%v workspace after its setup ended: %v %q at revision %v, setup command %q; want it as it was, setup command cleared",
				st, ws.State, ws.Reason, ws.SetupRevision, w.rec.SetupCommand)
		}
	}
}

// A worker that restarts after losing a branch-head checkout setup command
// must fail the workspace rather than letting scheduled work run on a stale
// base (#20753).
func TestReconcileLoadedFailsInterruptedCheckoutHead(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)

	e.mu.Lock()
	w := &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id: "ws-sched", Project: "cladefs", BaseId: "cladefs-vm-1", NodeId: e.cfg.NodeID,
			State: preparing, Runtime: runtime.KindVM, Reason: "updating checkout (cladefs) to branch head",
		},
		Volume: "ws/ws-sched", SetupCommand: "setup-gone", SetupCheckoutRequired: true,
	}}
	e.workspaces["ws-sched"] = w
	queuedCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "sched-cmd", NodeId: e.cfg.NodeID, WorkspaceId: "ws-sched", Kind: "run", State: queued},
		Project: "cladefs",
	})
	e.commands["sched-cmd"] = queuedCmd
	e.mu.Unlock()

	e.reconcileLoaded()

	e.mu.Lock()
	defer e.mu.Unlock()
	if w.ws().State != failedWS || w.rec.SetupCommand != "" || w.rec.SetupCheckoutRequired {
		t.Fatalf("interrupted checkout workspace = (%v, cmd=%q, req=%v), want FAILED with setup cleared",
			w.ws().State, w.rec.SetupCommand, w.rec.SetupCheckoutRequired)
	}
	if queuedCmd.cmd().State != failed {
		t.Fatalf("queued scheduled command = %v, want FAILED", queuedCmd.cmd().State)
	}
}

func TestMaybeStartCheckoutHeadAndFailureHandling(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	e.freshenBudget.recordHeld("cladefs", 24<<30, true)

	e.mu.Lock()
	defer e.mu.Unlock()

	everyPull := &pb.Step{Name: "cladefs/160-bazel-build", Script: "bazel build //...", Hash: "h-bazel", EveryPull: true}
	newStep := &pb.Step{Name: "cladefs/170-new-tool", Script: "echo new", Hash: "h-new"}
	proj := &pb.HostedProject{
		Name:          "cladefs",
		Repos:         []*pb.Repo{{Id: "cladefs", Url: "https://example.com/cladefs.git"}},
		Steps:         []*pb.Step{everyPull, newStep},
		SetupRevision: 2,
	}

	// 1. Already at target head with all steps -> no checkout command started.
	freshW := &workspace{rec: &pb.WorkspaceRecord{
		Workspace:  &pb.Workspace{Id: "ws-fresh", Project: "cladefs", State: idle, Runtime: runtime.KindVM, Repos: []*pb.WorkspaceRepo{{Repo: "cladefs", Head: "head2"}}},
		StepHashes: map[string]string{everyPull.Name: everyPull.Hash, newStep.Name: newStep.Hash},
	}}
	e.workspaces["ws-fresh"] = freshW
	if started := e.maybeStartCheckoutHeadLocked(freshW, proj, heads{"cladefs": "head2"}, nil); started {
		t.Fatal("fresh workspace unexpectedly started checkout command")
	}

	// 2. Stale repo only (all steps already present, including every-pull):
	// starts pure checkout command without reserving the 24 GiB freshen peak.
	stalePure := &workspace{rec: &pb.WorkspaceRecord{
		Workspace:  &pb.Workspace{Id: "ws-pure", Project: "cladefs", State: preparing, Runtime: runtime.KindVM, Repos: []*pb.WorkspaceRepo{{Repo: "cladefs", Head: "head1"}}},
		StepHashes: map[string]string{everyPull.Name: everyPull.Hash, newStep.Name: newStep.Hash},
	}}
	e.workspaces["ws-pure"] = stalePure
	if !e.maybeStartCheckoutHeadLocked(stalePure, proj, heads{"cladefs": "head2"}, nil) {
		t.Fatal("stale workspace did not start checkout command")
	}
	pureCmd := e.commands[stalePure.rec.SetupCommand]
	if pureCmd == nil || !pureCmd.rec.NoCapture || pureCmd.rec.SetupCheckoutHeads["cladefs"] != "head2" || len(pureCmd.rec.SetupStepHashes) != 0 {
		t.Fatalf("pure checkout cmd = %+v, want NoCapture=true checkout head2 and 0 setup steps", pureCmd.rec)
	}
	if pureCmd.cmd().Limits.GetMemoryLowBytes() >= 24<<30 {
		t.Fatalf("pure git checkout reserved %d bytes, must not inherit 24 GiB freshen peak", pureCmd.cmd().Limits.GetMemoryLowBytes())
	}

	// Completing the checkout updates ws.Repos head/base/anchor/time and readies ws.
	pureCmd.out.add([]byte("::hotbed-head:: cladefs head2"))
	pureCmd.out.add([]byte("::hotbed-head-time:: cladefs 1798470000"))
	pureCmd.cmd().State = succeeded
	e.setupEndedLocked(stalePure, pureCmd, succeeded)
	if stalePure.ws().State != idle || stalePure.ws().Repos[0].Head != "head2" ||
		stalePure.ws().Repos[0].BaseCommit != "head2" || stalePure.ws().Repos[0].AnchorCommit != "head2" ||
		stalePure.ws().Repos[0].BaseCommitTime != 1798470000 {
		t.Fatalf("after checkout success: state=%v repo=%+v", stalePure.ws().State, stalePure.ws().Repos[0])
	}

	// 3. Stale repo + new step (while unchanged every-pull step is already in base):
	// runs checkout + ONLY the new step, and failing the checkout fails the
	// workspace and any queued scheduled command.
	staleStep := &workspace{rec: &pb.WorkspaceRecord{
		Workspace:  &pb.Workspace{Id: "ws-fail", Project: "cladefs", State: preparing, Runtime: runtime.KindVM, Repos: []*pb.WorkspaceRepo{{Repo: "cladefs", Head: "head1"}}},
		StepHashes: map[string]string{everyPull.Name: everyPull.Hash},
	}}
	e.workspaces["ws-fail"] = staleStep
	if !e.maybeStartCheckoutHeadLocked(staleStep, proj, heads{"cladefs": "head2"}, nil) {
		t.Fatal("stale workspace with new step did not start checkout command")
	}
	failCmd := e.commands[staleStep.rec.SetupCommand]
	if _, hasBazel := failCmd.rec.SetupStepHashes[everyPull.Name]; hasBazel {
		t.Fatal("unchanged every-pull step must not be re-run during checkout_head")
	}
	if failCmd.rec.SetupStepHashes[newStep.Name] != newStep.Hash {
		t.Fatalf("missing new step in SetupStepHashes: %+v", failCmd.rec.SetupStepHashes)
	}
	schedCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "sched-2", NodeId: e.cfg.NodeID, WorkspaceId: "ws-fail", Kind: "run", State: queued},
		Project: "cladefs",
	})
	e.commands["sched-2"] = schedCmd
	failCmd.cmd().Reason = "git fetch failed: exit 128"
	e.setupEndedLocked(staleStep, failCmd, failed)
	if staleStep.ws().State != failedWS || schedCmd.cmd().State != failed {
		t.Fatalf("after failed checkout: ws=%v cmd=%v, want FAILED/FAILED", staleStep.ws().State, schedCmd.cmd().State)
	}
}
