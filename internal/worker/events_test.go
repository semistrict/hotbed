package worker_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/worker"
)

// newEngine is a worker engine on fakes, with its state in dir.
func newEngine(t *testing.T, dir string) *worker.Engine {
	t.Helper()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	eng, err := worker.NewEngine(t.Context(), worker.EngineConfig{
		Dir: dir, NodeID: "nAsahi", Host: "asahimbp",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		AllowLocalRepos: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

// engine is a running engine, stopped and closed when the test ends.
func engine(t *testing.T, dir string) *worker.Engine {
	t.Helper()
	eng := newEngine(t, dir)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { eng.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		eng.Close()
	})
	return eng
}

// origin is a repo with one commit.
func origin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-qm", "First"}} {
		if args[0] == "add" {
			if err := os.WriteFile(filepath.Join(dir, "lib.txt"), []byte("base\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return dir
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Every change to a worker's bases, workspaces and commands is an event,
// numbered in order, and folding the events gives exactly the state the
// worker keeps: what a checkpoint holds.
func TestEveryChangeIsAnEvent(t *testing.T) {
	t.Parallel()
	eng := engine(t, t.TempDir())
	project := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: origin(t)}}, Steps: []*pb.Step{{Name: "build", Script: "true", EveryPull: true, Hash: "h1"}}}
	ctx := t.Context()
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: project}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the workspace to be ready", func() bool {
		ws, err := eng.Workspace("ws1")
		return err == nil && ws.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws1", Args: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Id) != 10 {
		t.Errorf("a command run without an ID got %q, want ten characters the worker picked", cmd.Id)
	}
	eventually(t, "the command to end", func() bool {
		c, ok := eng.Command(cmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	if err := eng.ReleaseWorkspace(ctx, "ws1"); err != nil {
		t.Fatal(err)
	}

	events, err := eng.Events(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	whats := map[string][]string{} // entity -> what happened to it, in order
	var freshen string
	for i, ev := range events {
		if i > 0 && ev.Seq <= events[i-1].Seq {
			t.Fatalf("event %d has seq %d after %d", i, ev.Seq, events[i-1].Seq)
		}
		switch c := ev.Change.(type) {
		case *pb.Event_Base:
			if c.Base.What == "progress" {
				continue // timing-dependent mid-run progress updates
			}
			whats["base "+c.Base.Base.Id] = append(whats["base "+c.Base.Base.Id], c.Base.What)
		case *pb.Event_Workspace:
			whats["workspace "+c.Workspace.Workspace.Id] = append(whats["workspace "+c.Workspace.Workspace.Id], c.Workspace.What)
		case *pb.Event_Command:
			id := c.Command.Command.Id
			if c.Command.Command.Kind == "freshen" {
				freshen, id = id, "freshen"
				// Slow git fetches publish intermediate progress and a clear.
				// Both must be inside the admitted command's lifetime.
				if c.Command.What == "progress" {
					if !slices.Equal(whats["command freshen"], []string{"queued", "admitted"}) || c.Command.Finished != nil {
						t.Fatalf("freshen progress outside execution: %v after %v", c.Command, whats)
					}
					continue
				}
			}
			whats["command "+id] = append(whats["command "+id], c.Command.What)
			ended := c.Command.What == "exited" || c.Command.What == "cancelled"
			if ended != (c.Command.Finished != nil) && c.Command.Command.Kind != "freshen" {
				t.Errorf("%s %s carries history %v", c.Command.What, id, c.Command.Finished)
			}
		default:
			t.Fatalf("event %d changes nothing: %v", ev.Seq, ev)
		}
	}
	want := map[string][]string{
		"base app-g1":       {"building", "finalizing", "warm"},
		"command freshen":   {"queued", "admitted", "exited"},
		"workspace ws1":     {"created", "ready", "active", "idle", "released"},
		"command " + cmd.Id: {"queued", "admitted", "exited"},
	}
	if diff := cmp.Diff(want, whats); diff != "" {
		t.Errorf("events per entity (-want +got):\n%s", diff)
	}
	if freshen == "" {
		t.Fatal("no freshen command")
	}

	cp, err := eng.Checkpoint()
	if err != nil {
		t.Fatal(err)
	}
	if cp.Seq != events[len(events)-1].Seq {
		t.Errorf("checkpoint at seq %d, want the last event's %d", cp.Seq, events[len(events)-1].Seq)
	}
	if diff := cmp.Diff(sorted(cp), sorted(fold(events)), protocmp.Transform()); diff != "" {
		t.Errorf("checkpoint against the folded events (-checkpoint +fold):\n%s", diff)
	}
}

// fold is the state the events leave: each entity as its last event has it,
// without those the worker deleted.
func fold(events []*pb.Event) *pb.Checkpoint {
	bases, workspaces, commands := map[string]*pb.Base{}, map[string]*pb.Workspace{}, map[string]*pb.Command{}
	projectSteps := map[string]*pb.ProjectSteps{}
	cp := &pb.Checkpoint{}
	for _, ev := range events {
		cp.Seq = ev.Seq
		switch c := ev.Change.(type) {
		case *pb.Event_Base:
			if c.Base.What == "collected" {
				delete(bases, c.Base.Base.Id)
			} else {
				bases[c.Base.Base.Id] = c.Base.Base
			}
		case *pb.Event_Workspace:
			if c.Workspace.What == "forgotten" {
				delete(workspaces, c.Workspace.Workspace.Id)
			} else {
				workspaces[c.Workspace.Workspace.Id] = c.Workspace.Workspace
			}
		case *pb.Event_Command:
			if c.Command.What == "forgotten" {
				delete(commands, c.Command.Command.Id)
			} else {
				commands[c.Command.Command.Id] = c.Command.Command
			}
		case *pb.Event_ProjectSteps:
			projectSteps[c.ProjectSteps.Project] = c.ProjectSteps
		}
	}
	for _, b := range bases {
		cp.Bases = append(cp.Bases, b)
	}
	for _, w := range workspaces {
		cp.Workspaces = append(cp.Workspaces, w)
	}
	for _, c := range commands {
		cp.Commands = append(cp.Commands, c)
	}
	for _, ps := range projectSteps {
		cp.ProjectSteps = append(cp.ProjectSteps, ps)
	}
	return cp
}

func sorted(cp *pb.Checkpoint) *pb.Checkpoint {
	cp = proto.Clone(cp).(*pb.Checkpoint)
	slices.SortFunc(cp.Bases, func(a, b *pb.Base) int { return strings.Compare(a.Id, b.Id) })
	slices.SortFunc(cp.Workspaces, func(a, b *pb.Workspace) int { return strings.Compare(a.Id, b.Id) })
	slices.SortFunc(cp.Commands, func(a, b *pb.Command) int { return strings.Compare(a.Id, b.Id) })
	slices.SortFunc(cp.ProjectSteps, func(a, b *pb.ProjectSteps) int { return strings.Compare(a.Project, b.Project) })
	return cp
}

// A queued command's wait is an event when its kind changes, not each time
// its numbers do: those go in heartbeats.
func TestWaitingIsAnEventWhenItsKindChanges(t *testing.T) {
	t.Parallel()
	eng := engine(t, t.TempDir())
	project := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: origin(t)}}, Steps: []*pb.Step{{Name: "build", Script: "true", EveryPull: true, Hash: "h1"}}}
	ctx := t.Context()
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Project: project}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the workspace to be ready", func() bool {
		ws, err := eng.Workspace("ws1")
		return err == nil && ws.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	holder, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws1", Args: []string{"sleep", "60"}, Estimate: &pb.CommandEstimate{MemoryBytes: 12 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = eng.Stop(context.WithoutCancel(ctx), holder.Id, "done") })
	eventually(t, "the holder command to start", func() bool {
		c, ok := eng.Command(holder.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_RUNNING
	})
	big, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws1", Args: []string{"true"}, Estimate: &pb.CommandEstimate{MemoryBytes: 15 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	// Another command running and ending changes how much memory is reserved while big waits.
	small, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws1", Args: []string{"sleep", "1"}, Estimate: &pb.CommandEstimate{MemoryBytes: 2 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the small command to end", func() bool {
		c, ok := eng.Command(small.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	events, err := eng.Events(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var waits []string
	for _, ev := range events {
		if c := ev.GetCommand(); c != nil && c.Command.Id == big.Id && c.What == "waiting" {
			waits = append(waits, c.Detail)
		}
	}
	if len(waits) != 1 || !strings.HasPrefix(waits[0], "waiting for memory") {
		t.Errorf("waiting events of the big command = %q, want one, for memory", waits)
	}
	var bigInHB *pb.CommandUsage
	for _, c := range eng.Heartbeat("c").Commands {
		if c.Id == big.Id {
			bigInHB = c
		}
	}
	if bigInHB == nil || !strings.HasPrefix(bigInHB.Reason, "waiting for memory: needs 15.0 GiB") {
		t.Errorf("heartbeat's big command = %v, want waiting for memory: needs 15.0 GiB", bigInHB)
	}
}

// When systemd marks a unit Result=oom-kill and stops its main process with
// SIGTERM (DefaultOOMPolicy=stop), the worker reports the OOM kill in the
// command's reason, its timeline, its session event detail, and its history
// failure kind (board 7232).
func TestOOMKillReportsReasonInCommandTimelineAndHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	units := &fake.Units{}
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	eng, err := worker.NewEngine(t.Context(), worker.EngineConfig{
		Dir: dir, NodeID: "nAsahi", Host: "asahimbp",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: fake.NewSystem(),
		AllowLocalRepos: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { eng.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		eng.Close()
	})

	project := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: origin(t)}}, Steps: []*pb.Step{{Name: "build", Script: "true", EveryPull: true, Hash: "h1"}}}
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: project}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the workspace to be ready", func() bool {
		ws, err := eng.Workspace("ws1")
		return err == nil && ws.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws1", Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the command to start running", func() bool {
		c, ok := eng.Command(cmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_RUNNING
	})
	if err := units.OOMKill("hotbed-"+cmd.Id, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the command to end as failed", func() bool {
		c, ok := eng.Command(cmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_FAILED
	})

	got, ok := eng.Command(cmd.Id)
	if !ok {
		t.Fatalf("command %s disappeared", cmd.Id)
	}
	if !strings.Contains(got.Reason, "killed by the OOM killer") || !strings.Contains(got.Reason, "signal 15") {
		t.Errorf("command reason = %q, want OOM killer + signal 15", got.Reason)
	}
	last := got.Timeline[len(got.Timeline)-1]
	if last.What != "exited" || !strings.Contains(last.Detail, "killed by the OOM killer") {
		t.Errorf("timeline last event = %+v, want exited with OOM killer detail (not %q)", last, "exit signal")
	}

	events, err := eng.Events(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var exited *pb.CommandChange
	for _, ev := range events {
		if c := ev.GetCommand(); c != nil && c.Command.Id == cmd.Id && c.What == "exited" {
			exited = c
		}
	}
	if exited == nil {
		t.Fatalf("no exited event for %s", cmd.Id)
	}
	if !strings.Contains(exited.Detail, "killed by the OOM killer") {
		t.Errorf("exited event detail = %q, want OOM killer reason", exited.Detail)
	}
	if exited.Finished == nil || exited.Finished.Failure != "oom" || exited.Finished.Reason != got.Reason {
		t.Errorf("finished = %+v, want failure=oom and reason=%q", exited.Finished, got.Reason)
	}
}

// CreateWorkspace must return the worker's event-stream (NodeEpoch, CreatedSeq)
// strictly greater than any checkpoint built before CreateWorkspace ran, so the
// controller's applyCheckpoint does not drop or release a newly created
// workspace when a stale checkpoint arrives after unmarkCreatingWS (board #17430).
func TestCreateWorkspaceReportsCreationEpochAndSeq(t *testing.T) {
	t.Parallel()
	eng := engine(t, t.TempDir())
	project := &pb.HostedProject{
		Name:  "app",
		Repos: []*pb.Repo{{Id: "app", Url: origin(t)}},
		Steps: []*pb.Step{{Name: "build", Script: "true", EveryPull: true, Hash: "h1"}},
	}
	cpBefore, err := eng.Checkpoint()
	if err != nil {
		t.Fatal(err)
	}
	ws, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{
		Id:        "ws-seq",
		Repo:      "app",
		SessionId: "s1",
		Project:   project,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ws.NodeEpoch == "" || ws.NodeEpoch != eng.Epoch() {
		t.Fatalf("ws.NodeEpoch = %q, want %q", ws.NodeEpoch, eng.Epoch())
	}
	if ws.CreatedSeq <= cpBefore.Seq {
		t.Fatalf("ws.CreatedSeq = %d, want > pre-create checkpoint seq %d", ws.CreatedSeq, cpBefore.Seq)
	}
	cpAfter, err := eng.Checkpoint()
	if err != nil {
		t.Fatal(err)
	}
	if cpAfter.Seq < ws.CreatedSeq {
		t.Fatalf("post-create checkpoint seq = %d, want >= ws.CreatedSeq %d", cpAfter.Seq, ws.CreatedSeq)
	}
	// Its every-pull setup step runs on after CreateWorkspace returns: let it
	// finish before t.TempDir's cleanup, which otherwise races its writes
	// into the checkout ("unlinkat .../.git/hooks: directory not empty").
	eventually(t, "the workspace to be ready", func() bool {
		w, err := eng.Workspace("ws-seq")
		return err == nil && w.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
}
