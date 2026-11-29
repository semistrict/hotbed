package worker_test

import (
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/worker"
)

// setupProject is project app at revision rev with steps, each a script
// that appends its line to /work/app/steps.log.
func setupProject(t *testing.T, url string, rev int64, steps ...*pb.Step) *pb.HostedProject {
	t.Helper()
	for _, s := range steps {
		s.Hash = api.StepHash(s.Script)
	}
	return &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: url}}, Steps: steps, SetupRevision: rev}
}

func logStep(name string) *pb.Step {
	return &pb.Step{Name: name, Script: "echo " + name + " >> app/steps.log"}
}

func waitIdle(t *testing.T, eng *worker.Engine, id string) *pb.Workspace {
	t.Helper()
	var ws *pb.Workspace
	eventually(t, "workspace "+id+" to be idle", func() bool {
		var err error
		ws, err = eng.Workspace(id)
		return err == nil && ws.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	return ws
}

func stepsLog(t *testing.T, eng *worker.Engine, ws string) string {
	t.Helper()
	f, err := eng.File(t.Context(), ws, "app/steps.log")
	if err != nil {
		t.Fatal(err)
	}
	return f.Text
}

func setupCommands(eng *worker.Engine, ws string) []*pb.Command {
	var out []*pb.Command
	for _, c := range eng.Commands() {
		if c.WorkspaceId == ws && c.Kind == "setup" {
			out = append(out, c)
		}
	}
	return out
}

func resume(t *testing.T, eng *worker.Engine, p *pb.HostedProject, catchUp ...*pb.Step) *pb.Workspace {
	t.Helper()
	ws, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{
		Id: "ws1", SessionId: "s1", Project: p, Resume: true, CatchUpSteps: catchUp,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

// A workspace has the setup revision of the base it forked. Handed out again
// after steps were added or changed, it runs those (and only those) before it
// is ready, and a command queued meanwhile starts once they are done. A step
// that fails is not run again in it until the project's steps change.
func TestHandedOutWorkspaceRunsTheStepsAddedSinceItsRevision(t *testing.T) {
	eng := engine(t, t.TempDir())
	ctx := t.Context()
	url := origin(t)
	a, b := logStep("a"), logStep("b")
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: setupProject(t, url, 1, a)}); err != nil {
		t.Fatal(err)
	}
	ws := waitIdle(t, eng, "ws1")
	if ws.SetupRevision == nil || *ws.SetupRevision != 1 {
		t.Fatalf("forked workspace's setup revision = %v, want 1 (its base's)", ws.SetupRevision)
	}

	ws = resume(t, eng, setupProject(t, url, 2, a, b), b)
	if setups := setupCommands(eng, "ws1"); ws.State != pb.WorkspaceState_WORKSPACE_STATE_PREPARING || len(setups) != 1 ||
		setups[0].Argv != "setup b" || eng.PreparingCommand("ws1") != setups[0].Id {
		t.Fatalf("resumed workspace = %v %q, setup commands %v; want it preparing for one running step b", ws.State, ws.Reason, setups)
	}
	run, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws1", Repo: "app", Args: []string{"cat", "steps.log"}})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the command queued behind the setup to end", func() bool {
		c, ok := eng.Command(run.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	ws = waitIdle(t, eng, "ws1")
	if ws.GetSetupRevision() != 2 || ws.Reason != "" {
		t.Fatalf("caught-up workspace: revision %v, reason %q; want 2, no reason", ws.SetupRevision, ws.Reason)
	}
	setups := setupCommands(eng, "ws1")
	if len(setups) != 1 || setups[0].State != pb.CommandState_COMMAND_STATE_SUCCEEDED {
		t.Fatalf("setup commands = %v, want one that succeeded", setups)
	}
	ranAfter, _ := eng.Command(run.Id)
	if *ranAfter.StartedAt < *setups[0].EndedAt {
		t.Fatalf("command %s started at %d, before its workspace's setup ended at %d", run.Id, *ranAfter.StartedAt, *setups[0].EndedAt)
	}
	if got := stepsLog(t, eng, "ws1"); got != "a\nb\n" {
		t.Fatalf("steps.log = %q, want a from the base, then b alone", got)
	}

	// The same revision again: nothing to run.
	if ws = resume(t, eng, setupProject(t, url, 2, a, b)); ws.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("workspace at the project's revision resumed as %v, want idle", ws.State)
	}

	// A failing step leaves it at its revision, ready, saying so; the same
	// revision does not run it again.
	broken := &pb.Step{Name: "c", Script: "exit 3"}
	ws = resume(t, eng, setupProject(t, url, 3, a, b, broken), broken)
	if ws.State != pb.WorkspaceState_WORKSPACE_STATE_PREPARING {
		t.Fatalf("resumed for a broken step: %v, want preparing", ws.State)
	}
	ws = waitIdle(t, eng, "ws1")
	if ws.GetSetupRevision() != 2 || !strings.Contains(ws.Reason, "setup step c failed in it") {
		t.Fatalf("after a failed step: revision %v, reason %q; want 2 and the failed step named", ws.SetupRevision, ws.Reason)
	}
	if ws = resume(t, eng, setupProject(t, url, 3, a, b, broken), broken); ws.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("resumed again at the revision that failed: %v, want idle", ws.State)
	}
	if n := len(setupCommands(eng, "ws1")); n != 2 {
		t.Fatalf("%d setup commands, want 2: the revision whose step failed is not tried again", n)
	}

	// Fixed, it runs.
	c := logStep("c")
	resume(t, eng, setupProject(t, url, 4, a, b, c), c)
	ws = waitIdle(t, eng, "ws1")
	if ws.GetSetupRevision() != 4 || ws.Reason != "" {
		t.Fatalf("after the fixed step: revision %v, reason %q; want 4, no reason", ws.SetupRevision, ws.Reason)
	}
	if got := stepsLog(t, eng, "ws1"); got != "a\nb\nc\n" {
		t.Fatalf("steps.log = %q, want a, b, c", got)
	}

	// A revision with no step to run (one that changed hosts or the scratch
	// epoch, or removed a step) is taken as it is.
	if ws = resume(t, eng, setupProject(t, url, 5, a, b, c)); ws.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE || ws.GetSetupRevision() != 5 {
		t.Fatalf("resumed with nothing to run: %v at revision %v, want idle at 5", ws.State, ws.SetupRevision)
	}
}

// A workspace in use is handed out as it is: its steps wait for it to be idle.
func TestBusyWorkspaceCatchesUpOnceIdle(t *testing.T) {
	eng := engine(t, t.TempDir())
	ctx := t.Context()
	url := origin(t)
	a, b := logStep("a"), logStep("b")
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: setupProject(t, url, 1, a)}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws1")
	server, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws1", Repo: "app", Args: []string{"sh", "-c", "mkfifo hold && exec cat hold"}, Kind: "server"}) // blocks: the fifo has no writer
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the server to run", func() bool {
		c, ok := eng.Command(server.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_RUNNING
	})
	if ws := resume(t, eng, setupProject(t, url, 2, a, b), b); ws.State != pb.WorkspaceState_WORKSPACE_STATE_ACTIVE || ws.GetSetupRevision() != 1 {
		t.Fatalf("busy workspace resumed as %v at revision %v, want active at 1", ws.State, ws.SetupRevision)
	}
	if n := len(setupCommands(eng, "ws1")); n != 0 {
		t.Fatalf("%d setup commands in a busy workspace, want none", n)
	}
	if _, err := eng.Stop(ctx, server.Id, "test done"); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws1")
	resume(t, eng, setupProject(t, url, 2, a, b), b)
	if ws := waitIdle(t, eng, "ws1"); ws.GetSetupRevision() != 2 {
		t.Fatalf("idle workspace resumed: revision %v, want 2", ws.SetupRevision)
	}
}

// Resume is only for the session's own workspace.
func TestResumeRefusesAnotherSessionsWorkspace(t *testing.T) {
	eng := engine(t, t.TempDir())
	url := origin(t)
	p := setupProject(t, url, 1)
	if _, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: p}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws1")
	_, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws1", SessionId: "s2", Project: p, Resume: true})
	if api.CodeOf(err) != api.CodeConflict {
		t.Fatalf("resuming another session's workspace: %v, want CONFLICT", err)
	}
	_, err = eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "nope", SessionId: "s1", Project: p, Resume: true})
	if api.CodeOf(err) != api.CodeNotFound {
		t.Fatalf("resuming a workspace the node lacks: %v, want NOT_FOUND", err)
	}
}

// A workspace released while it runs its setup steps stays released.
func TestReleaseDuringSetupStaysReleased(t *testing.T) {
	eng := engine(t, t.TempDir())
	ctx := t.Context()
	url := origin(t)
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: setupProject(t, url, 1)}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws1")
	stuck := &pb.Step{Name: "stuck", Script: "mkfifo hold && cat hold"} // blocks: the fifo has no writer
	resume(t, eng, setupProject(t, url, 2, stuck), stuck)
	eventually(t, "the setup command to run", func() bool {
		s := setupCommands(eng, "ws1")
		return len(s) == 1 && s[0].State == pb.CommandState_COMMAND_STATE_RUNNING
	})
	if err := eng.ReleaseWorkspace(ctx, "ws1"); err != nil {
		t.Fatal(err)
	}
	ws, err := eng.Workspace("ws1")
	if err != nil {
		t.Fatal(err)
	}
	if ws.State != pb.WorkspaceState_WORKSPACE_STATE_RELEASED {
		t.Fatalf("workspace released during its setup: %v %q, want released", ws.State, ws.Reason)
	}
	if s := setupCommands(eng, "ws1"); len(s) != 1 || s[0].State != pb.CommandState_COMMAND_STATE_CANCELLED {
		t.Fatalf("setup commands after release = %v, want one cancelled", s)
	}
}
