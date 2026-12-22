package worker_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/reposteps"
	"github.com/semistrict/hotbed/internal/worker"
)

// commitFiles writes files (path: content, "" to remove) in the checkout
// at dir and commits them.
func commitFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		full := filepath.Join(dir, path)
		if content == "" {
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-qm", "change"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

// repoLogStep is a step file that appends line to steps.log in its repo.
func repoLogStep(line string) string { return "echo " + line + " >> steps.log\n" }

// A base runs the project's own steps, then the ones each repo carries in
// .hotbed/steps at the commit it checks out, in the repo, in file name
// order. A commit that changes or adds a step file has the next base run
// just those, as it would a changed project step.
func TestBaseRunsTheStepsItsReposCarryAtTheirHead(t *testing.T) {
	t.Parallel()
	eng := engine(t, t.TempDir())
	url := origin(t)
	commitFiles(t, url, map[string]string{
		".hotbed/steps/20-b.sh": repoLogStep("b"),
		".hotbed/steps/10-a.sh": repoLogStep("a"),
	})
	p := setupProject(t, url, 1, logStep("p"))
	if _, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: p}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws1")
	if got := stepsLog(t, eng, "ws1"); got != "p\na\nb\n" {
		t.Fatalf("steps.log = %q, want the project's step p, then the repo's a and b", got)
	}
	base := newestBase(t, eng, "app")
	if got := appliedNames(base); got != "p app/10-a app/20-b" {
		t.Fatalf("base %s's steps = %q", base.Id, got)
	}

	commitFiles(t, url, map[string]string{
		".hotbed/steps/10-a.sh": repoLogStep("a2"),
		".hotbed/steps/30-c.sh": repoLogStep("c"),
	})
	if _, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws2", Repo: "app", SessionId: "s2", Agent: "a", Project: p}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws2")
	if got := stepsLog(t, eng, "ws2"); got != "p\na\nb\na2\nc\n" {
		t.Fatalf("steps.log = %q, want the first base's, then the changed a and the new c alone", got)
	}
}

// A step file a base cannot run is a step that fails, saying which file and
// why: workspaces get the newest warm base meanwhile, as with any broken
// step, and fail only when there is none.
func TestBaseFailsAtARepoStepFileItCannotRun(t *testing.T) {
	t.Parallel()
	eng := engine(t, t.TempDir())
	url := origin(t)
	commitFiles(t, url, map[string]string{".hotbed/steps/10-a.sh": repoLogStep("a")})
	if _, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: setupProject(t, url, 1)}); err != nil {
		t.Fatal(err)
	}
	warm := waitIdle(t, eng, "ws1").BaseId

	commitFiles(t, url, map[string]string{".hotbed/steps/Build.sh": "make\n"})
	if _, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws2", Repo: "app", SessionId: "s2", Agent: "a", Project: setupProject(t, url, 1)}); err != nil {
		t.Fatal(err)
	}
	ws := waitIdle(t, eng, "ws2")
	if ws.BaseId != warm || !strings.Contains(ws.Reason, "failed at step app/invalid-steps") {
		t.Fatalf("workspace after a bad step file: on %s, reason %q; want %s, the warm base, and the failed step named", ws.BaseId, ws.Reason, warm)
	}
	freshen := newestBase(t, eng, "app").Command
	out, err := eng.QueryOutput(t.Context(), &pb.QueryOutputRequest{Id: freshen})
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	for _, l := range out.Lines {
		log.WriteString(l.Text + "\n")
	}
	if !strings.Contains(log.String(), "app's .hotbed/steps/Build.sh is not a step file") {
		t.Fatalf("freshen %s's log does not say why:\n%s", freshen, log.String())
	}
}

// A sync carries the steps the synced tree has: the workspace runs those it
// lacks before its next command, as a base would. A step that failed in it
// is not run again until its script changes.
func TestSyncRunsTheStepsItsTreeCarriesThatTheWorkspaceLacks(t *testing.T) {
	t.Parallel()
	eng := engine(t, t.TempDir())
	ctx := t.Context()
	url := origin(t)
	commitFiles(t, url, map[string]string{".hotbed/steps/10-a.sh": repoLogStep("a")})
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: setupProject(t, url, 1)}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws1")

	sync := func(content string, files map[string]string) *pb.Workspace {
		t.Helper()
		var stepFiles []reposteps.File
		for name, script := range files {
			stepFiles = append(stepFiles, reposteps.File{Name: name, Script: script})
		}
		steps, err := reposteps.Steps("app", stepFiles)
		if err != nil {
			t.Fatal(err)
		}
		commit, tree, bundle := syncBundle(t, url, "lib.txt", content)
		if _, err := eng.Sync(ctx, &pb.SyncHeader{WorkspaceId: "ws1", Repo: "app", Commit: commit, Tree: tree, Steps: steps}, bytes.NewReader(bundle)); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		ws, err := eng.Workspace("ws1")
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}

	// The steps it has already: nothing runs.
	if ws := sync("one\n", map[string]string{"10-a.sh": repoLogStep("a")}); ws.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("synced with the base's steps: %v %q, want idle", ws.State, ws.Reason)
	}
	// A new and a changed step run, before a command queued meanwhile.
	ws := sync("two\n", map[string]string{"10-a.sh": repoLogStep("a2"), "20-b.sh": repoLogStep("b")})
	setups := setupCommands(eng, "ws1")
	if ws.State != pb.WorkspaceState_WORKSPACE_STATE_PREPARING || len(setups) != 1 || setups[0].Argv != "setup app/10-a app/20-b" {
		t.Fatalf("synced with new steps: %v %q, setups %v; want preparing for app/10-a and app/20-b", ws.State, ws.Reason, setups)
	}
	run, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws1", Repo: "app", Args: []string{"cat", "steps.log"}})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the command queued behind the steps to end", func() bool {
		c, ok := eng.Command(run.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	if ws := waitIdle(t, eng, "ws1"); ws.Reason != "" {
		t.Fatalf("after its steps: reason %q, want none", ws.Reason)
	}
	if got := stepsLog(t, eng, "ws1"); got != "a\na2\nb\n" {
		t.Fatalf("steps.log = %q, want the base's a, then a2 and b", got)
	}

	// A failing step leaves it ready, saying so, and is not tried again.
	broken := map[string]string{"10-a.sh": repoLogStep("a2"), "20-b.sh": repoLogStep("b"), "30-c.sh": "exit 3\n"}
	if ws := sync("three\n", broken); ws.State != pb.WorkspaceState_WORKSPACE_STATE_PREPARING {
		t.Fatalf("synced with a broken step: %v, want preparing", ws.State)
	}
	if ws := waitIdle(t, eng, "ws1"); !strings.Contains(ws.Reason, "setup step app/30-c failed in it") {
		t.Fatalf("after a failed step: reason %q, want it named", ws.Reason)
	}
	if ws := sync("four\n", broken); ws.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("synced again with the step that failed: %v, want idle", ws.State)
	}
	if n := len(setupCommands(eng, "ws1")); n != 2 {
		t.Fatalf("%d setup commands, want 2: a step that failed is not tried again", n)
	}

	// Nor are the steps after it: they may need it.
	broken["40-d.sh"] = repoLogStep("d")
	if ws := sync("four and a half\n", broken); ws.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("synced with a step after the one that failed: %v %q, want idle", ws.State, ws.Reason)
	}
	delete(broken, "40-d.sh")

	// Fixed, it runs.
	broken["30-c.sh"] = repoLogStep("c")
	sync("five\n", broken)
	if ws := waitIdle(t, eng, "ws1"); ws.Reason != "" {
		t.Fatalf("after the fixed step: reason %q, want none", ws.Reason)
	}
	if got := stepsLog(t, eng, "ws1"); got != "a\na2\nb\nc\n" {
		t.Fatalf("steps.log = %q, want c appended", got)
	}
}

func newestBase(t *testing.T, eng *worker.Engine, project string) *pb.Base {
	t.Helper()
	cp, err := eng.Checkpoint()
	if err != nil {
		t.Fatal(err)
	}
	var newest *pb.Base
	for _, b := range cp.Bases {
		if b.Project == project && (newest == nil || b.Generation > newest.Generation) {
			newest = b
		}
	}
	if newest == nil {
		t.Fatalf("no base of %s", project)
	}
	return newest
}

func appliedNames(b *pb.Base) string {
	var names []string
	for _, s := range b.Steps {
		names = append(names, s.Name)
	}
	return strings.Join(names, " ")
}

func waitState(t *testing.T, eng *worker.Engine, id string, state pb.WorkspaceState) *pb.Workspace {
	t.Helper()
	var ws *pb.Workspace
	eventually(t, "workspace "+id+" to be "+state.String(), func() bool {
		var err error
		ws, err = eng.Workspace(id)
		return err == nil && ws.State == state
	})
	return ws
}

// A setup a sync started that did not finish runs again at the next sync,
// though the tree is the same: the steps go alone (steps_only), and the
// workspace runs those still lacking. One whose tree is another is refused,
// and so are steps not as the CLI makes them.
func TestStepsOnlySyncRunsStepsThatDidNotFinish(t *testing.T) {
	t.Parallel()
	eng := engine(t, t.TempDir())
	ctx := t.Context()
	url := origin(t)
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: setupProject(t, url, 1)}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws1")
	steps, err := reposteps.Steps("app", []reposteps.File{
		{Name: "10-a.sh", Script: repoLogStep("a")},
		{Name: "20-hold.sh", Script: "test -f done || { touch done; sleep 600; }\n" + repoLogStep("hold")},
	})
	if err != nil {
		t.Fatal(err)
	}
	commit, tree, bundle := syncBundle(t, url, "lib.txt", "one\n")
	res, err := eng.Sync(ctx, &pb.SyncHeader{WorkspaceId: "ws1", Repo: "app", Commit: commit, Tree: tree, Steps: steps}, bytes.NewReader(bundle))
	if err != nil || res.SetupCommand == "" {
		t.Fatalf("Sync = %v, %v; want a setup command", res, err)
	}
	eventually(t, "step 20-hold to start", func() bool {
		f, err := eng.File(ctx, "ws1", "app/steps.log")
		if err != nil || f.Text != "a\n" {
			return false
		}
		_, err = eng.File(ctx, "ws1", "app/done")
		return err == nil
	})
	if _, err := eng.Stop(ctx, res.SetupCommand, "test"); err != nil {
		t.Fatal(err)
	}
	if ws := waitIdle(t, eng, "ws1"); !strings.Contains(ws.Reason, "the rest run at its next sync") {
		t.Fatalf("after its setup was stopped: reason %q", ws.Reason)
	}

	if _, err := eng.Sync(ctx, &pb.SyncHeader{WorkspaceId: "ws1", Repo: "app", Tree: "0000000000000000000000000000000000000000", Steps: steps, StepsOnly: true}, bytes.NewReader(nil)); api.CodeOf(err) != api.CodeConflict {
		t.Fatalf("steps-only sync of another tree: %v, want CONFLICT", err)
	}
	res, err = eng.Sync(ctx, &pb.SyncHeader{WorkspaceId: "ws1", Repo: "app", Tree: tree, Steps: steps, StepsOnly: true}, bytes.NewReader(nil))
	if err != nil || !res.Skipped || res.SetupCommand == "" {
		t.Fatalf("steps-only sync = %v, %v; want it skipped, with a setup command", res, err)
	}
	if setups := setupCommands(eng, "ws1"); len(setups) != 2 || setups[1].Argv != "setup app/20-hold" {
		t.Fatalf("setup commands = %v, want the second running app/20-hold alone", setups)
	}
	waitIdle(t, eng, "ws1")
	if got := stepsLog(t, eng, "ws1"); got != "a\nhold\n" {
		t.Fatalf("steps.log = %q, want a once, then hold", got)
	}

	forged := []*pb.Step{{Name: "app/10-a", Script: "true", Hash: "000000000000"}}
	if _, err := eng.Sync(ctx, &pb.SyncHeader{WorkspaceId: "ws1", Repo: "app", Tree: tree, Steps: forged, StepsOnly: true}, bytes.NewReader(nil)); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("a step whose hash is not its script's: %v, want INVALID_ARGS", err)
	}
	other := []*pb.Step{{Name: "go-toolchain", Script: "true", Hash: api.StepHash("true")}}
	if _, err := eng.Sync(ctx, &pb.SyncHeader{WorkspaceId: "ws1", Repo: "app", Tree: tree, Steps: other, StepsOnly: true}, bytes.NewReader(nil)); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("a step of no repo's: %v, want INVALID_ARGS", err)
	}
}

// The cluster's config repo keeps steps of a project whose repos cannot
// hold them (projects/<project>/steps): a base runs them after the
// project's own and before the repos', in /work, named .hotbed/<name>.
func TestBaseRunsTheStepsTheConfigRepoKeepsForItsProject(t *testing.T) {
	t.Parallel()
	eng := engine(t, t.TempDir())
	url := origin(t)
	commitFiles(t, url, map[string]string{".hotbed/steps/10-a.sh": repoLogStep("a")})
	config := origin(t)
	commitFiles(t, config, map[string]string{
		"projects/app/steps/10-central.sh": "echo central >> app/steps.log\n",
		"projects/other/steps/10-nope.sh":  "echo nope >> app/steps.log\n",
	})
	p := setupProject(t, url, 1, logStep("p"))
	p.ConfigRepo = &pb.Repo{Id: reposteps.ConfigRepo, Url: config}
	if _, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws1", Repo: "app", SessionId: "s1", Agent: "a", Project: p}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, eng, "ws1")
	if got := stepsLog(t, eng, "ws1"); got != "p\ncentral\na\n" {
		t.Fatalf("steps.log = %q, want the project's, the config repo's for app, then the repo's", got)
	}
	if got := appliedNames(newestBase(t, eng, "app")); got != "p .hotbed/10-central app/10-a" {
		t.Fatalf("base steps = %q", got)
	}

	// A base image in the config repo is for vm workspaces: a chroot node
	// says so rather than build without it.
	commitFiles(t, config, map[string]string{"base/image": "debian:trixie-slim\n"})
	_, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws2", Repo: "app", SessionId: "s2", Agent: "a", Project: p})
	if api.CodeOf(err) != api.CodeInvalidArgs || !strings.Contains(api.FromConnect(err).Message, "chroot workspaces cannot") {
		t.Fatalf("a chroot base with a config repo base image: %v, want INVALID_ARGS", err)
	}
}
