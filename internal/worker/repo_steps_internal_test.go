package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// What a node read of a project's setup (its config repo's and repos'
// steps, its base image) stands for knownFor: the paths that read no remote
// go by it, and past it, or never read, read again.
func TestNodeKnowsAProjectsSetupForAWhile(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	e.cfg.AllowLocalRepos = true
	dir := t.TempDir()
	for path, content := range map[string]string{".hotbed/steps/10-a.sh": "true\n"} {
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
	p := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: dir}}}
	if _, _, ok := e.repoSteps.known("app", now); ok {
		t.Fatal("known before it was read")
	}
	if _, err := e.projectAt(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	k, fresh, ok := e.repoSteps.known("app", now.Add(knownFor))
	if !ok || !fresh || len(k.Steps) != 1 || k.Steps[0].Name != "app/10-a" || k.Spec != e.cfg.BaseSpec {
		t.Fatalf("known %v (fresh %v) after it was read: %+v", ok, fresh, k)
	}
	if _, fresh, ok := e.repoSteps.known("app", now.Add(knownFor+time.Second)); !ok || fresh {
		t.Fatalf("past knownFor: known %v, fresh %v; want known, not fresh", ok, fresh)
	}

	// A restart keeps it.
	e.repoSteps = repoStepsCache{}
	if err := e.loadKnown(); err != nil {
		t.Fatal(err)
	}
	k2, fresh, ok := e.repoSteps.known("app", now)
	if !ok || !fresh || len(k2.Steps) != 1 || k2.Steps[0].Hash != k.Steps[0].Hash || k2.Steps[0].Script != k.Steps[0].Script || k2.Spec != k.Spec {
		t.Fatalf("known after a restart = %+v (fresh %v, ok %v), want %+v", k2, fresh, ok, k)
	}
}

// A cache repo a killed fetch left locked is made again: it holds nothing
// that cannot be fetched again.
func TestRepoStepsCacheLeftLockedIsMadeAgain(t *testing.T) {
	t.Parallel()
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
	if _, err := e.projectAt(t.Context(), p); err != nil {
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
	setup, err := e.projectAt(t.Context(), p)
	if err != nil {
		t.Fatalf("reading steps through a locked cache: %v", err)
	}
	at := setup.project
	if len(at.Steps) != 1 || at.Steps[0].Script != "cd 'app'\necho two\n" {
		t.Fatalf("steps = %v, want the new commit's", at.Steps)
	}
	if _, err := os.Stat(filepath.Join(e.stepsCacheDir("file://"+dir), "shallow.lock")); !os.IsNotExist(err) {
		t.Fatalf("the cache's shallow.lock: %v, want it gone with the cache made again", err)
	}
}

// The base image every project's bases build from is the node's own, as the
// cluster's config repo says to change it: base/image replaces the image,
// base/provision.sh runs after hotbed's provisioning; a project without a
// config repo goes back to the node's own.
func TestConfigRepoSetsTheBaseImage(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	e.cfg.AllowLocalRepos = true
	commit := func(dir string, files map[string]string) {
		t.Helper()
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
	}
	app, config := t.TempDir(), t.TempDir()
	commit(app, map[string]string{"main.go": "package main\n"})
	commit(config, map[string]string{"base/image": "example.org/debian@sha256:abc\n", "base/provision.sh": "apt-get install -y ripgrep\n"})
	own := e.cfg.BaseSpec
	p := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: app}}, ConfigRepo: &pb.Repo{Id: ".hotbed", Url: config}}
	setup, err := e.projectAt(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	got := setup.spec
	if got.Image != "example.org/debian@sha256:abc" || got.Extra != "apt-get install -y ripgrep\n" || got.Key() == own.Key() || !setup.configBase {
		t.Fatalf("base spec after the config repo = image %q, extra %q (key %s, own %s), config base %v", got.Image, got.Extra, got.Key(), own.Key(), setup.configBase)
	}
	if k, _, _ := e.repoSteps.known("app", now); k.Spec != got {
		t.Fatalf("known spec = %+v, want the one read", k.Spec)
	}
	p.ConfigRepo = nil
	if setup, err = e.projectAt(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if setup.spec != own || setup.configBase {
		t.Fatalf("base spec with no config repo = %+v, want the node's own", setup.spec)
	}
}
