package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Whether a project's repos carry steps decides a workspace's fast path
// (cladefs_backend.go): until this node read them, they may, so the node
// reads them (projectAt) rather than fork the bare OS image; once read, it
// knows. The capture guard goes by what it knows only.
func TestNodeLearnsWhetherAProjectsReposCarrySteps(t *testing.T) {
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	e.cfg.AllowLocalRepos = true
	repo := func(files map[string]string) string {
		dir := t.TempDir()
		for path, content := range files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-qm", "c"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		return dir
	}
	plain := &pb.HostedProject{Name: "plain", Repos: []*pb.Repo{{Id: "plain", Url: repo(map[string]string{"main.go": "package main\n"})}}}
	stepped := &pb.HostedProject{Name: "stepped", Repos: []*pb.Repo{{Id: "stepped", Url: repo(map[string]string{".hotbed/steps/10-a.sh": "true\n"})}}}
	for _, p := range []*pb.HostedProject{plain, stepped} {
		if !e.repoSteps.mayHaveSteps(p.Name) || e.repoSteps.knownStepped(p.Name) {
			t.Fatalf("%s before its repos were read: may have steps %v, known stepped %v; want true, false", p.Name, e.repoSteps.mayHaveSteps(p.Name), e.repoSteps.knownStepped(p.Name))
		}
		if _, _, err := e.projectAt(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	if e.repoSteps.mayHaveSteps("plain") || e.repoSteps.knownStepped("plain") {
		t.Errorf("plain, read: may have steps %v, known stepped %v; want false, false", e.repoSteps.mayHaveSteps("plain"), e.repoSteps.knownStepped("plain"))
	}
	if !e.repoSteps.mayHaveSteps("stepped") || !e.repoSteps.knownStepped("stepped") {
		t.Errorf("stepped, read: may have steps %v, known stepped %v; want true, true", e.repoSteps.mayHaveSteps("stepped"), e.repoSteps.knownStepped("stepped"))
	}
}

// A cache repo a killed fetch left locked is made again: it holds nothing
// that cannot be fetched again.
func TestRepoStepsCacheLeftLockedIsMadeAgain(t *testing.T) {
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	e.cfg.AllowLocalRepos = true
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	step := func(script string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, ".hotbed/steps"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".hotbed/steps/10-a.sh"), []byte(script), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-qm", "step")
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "root") // so the cache's depth-1 fetches are shallow
	step("echo one\n")
	// file://, not a path: git ignores --depth, and so shallow.lock, for a path.
	p := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: "file://" + dir}}}
	if _, _, err := e.projectAt(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	// It holds the head alone: no commit before it, as asking a partial
	// clone for a commit it lacks fetches every one before it too.
	cache := e.stepsCacheDir("file://" + dir)
	if out, err := exec.Command("git", "-C", cache, "rev-list", "--all", "--count").CombinedOutput(); err != nil || string(out) != "1\n" {
		t.Fatalf("commits in the cache: %q, %v; want 1, the head", out, err)
	}
	if err := os.WriteFile(filepath.Join(cache, "shallow.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	step("echo two\n")
	at, _, err := e.projectAt(t.Context(), p)
	if err != nil {
		t.Fatalf("reading steps through a locked cache: %v", err)
	}
	if len(at.Steps) != 1 || at.Steps[0].Script != "cd 'app'\necho two\n" {
		t.Fatalf("steps = %v, want the new commit's", at.Steps)
	}
	if _, err := os.Stat(filepath.Join(e.stepsCacheDir("file://"+dir), "shallow.lock")); !os.IsNotExist(err) {
		t.Fatalf("the cache's shallow.lock: %v, want it gone with the cache made again", err)
	}
}
