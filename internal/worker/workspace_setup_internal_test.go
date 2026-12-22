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
