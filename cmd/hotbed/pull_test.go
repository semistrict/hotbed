package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestRunSyncBackAndPull(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "sync-back-fox"
	c.ok(nil, "session", "start", S)

	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	write(t, filepath.Join(agent, ".gitignore"), "node_modules/\ndist/\n")
	write(t, filepath.Join(agent, "src/mod.txt"), "before\n")
	write(t, filepath.Join(agent, "src/drop.txt"), "remove me\n")
	gitIn(t, agent, "add", "-A")
	gitIn(t, agent, "commit", "--quiet", "-m", "seed files")
	c.chdir(agent)

	// 1. `hotbed run --sync-back` pulls modified, untracked non-ignored, mode-changed,
	// symlink, and deleted files back into the local checkout while ignoring
	// node_modules/ and dist/.
	script := strings.Join([]string{
		"printf 'after\\n' > src/mod.txt",
		"mkdir -p gen/sub",
		"printf 'generated\\n' > gen/sub/out.txt",
		"printf '#!/bin/sh\\necho ok\\n' > gen/run.sh && chmod 0755 gen/run.sh",
		"ln -s sub/out.txt gen/link.txt",
		"rm src/drop.txt",
		"mkdir -p node_modules/pkg dist",
		"printf 'ignored\\n' > node_modules/pkg/index.js",
		"printf 'bundle\\n' > dist/bundle.js",
	}, " && ")
	code, _, stderr := c.hotbed("run", "-s", S, "-r", "app", "--sync-back", "-d", "mutate and sync back", "-c", script)
	if code != exitOK {
		t.Fatalf("run --sync-back: exit %d stderr=%q", code, stderr)
	}
	if !strings.Contains(stderr, "synced back") {
		t.Errorf("expected synced back summary on stderr, got %q", stderr)
	}
	if got, err := os.ReadFile(filepath.Join(agent, "src/mod.txt")); err != nil || string(got) != "after\n" {
		t.Fatalf("src/mod.txt = %q (%v), want after\\n", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(agent, "gen/sub/out.txt")); err != nil || string(got) != "generated\n" {
		t.Fatalf("gen/sub/out.txt = %q (%v), want generated\\n", got, err)
	}
	if fi, err := os.Lstat(filepath.Join(agent, "gen/run.sh")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("gen/run.sh mode = %v (%v), want 0755", fi, err)
	}
	if target, err := os.Readlink(filepath.Join(agent, "gen/link.txt")); err != nil || target != "sub/out.txt" {
		t.Fatalf("gen/link.txt -> %q (%v), want sub/out.txt", target, err)
	}
	if _, err := os.Lstat(filepath.Join(agent, "src/drop.txt")); !os.IsNotExist(err) {
		t.Fatalf("src/drop.txt still exists after deletion sync-back (err=%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(agent, "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("gitignored node_modules/ must not be pulled by --sync-back (err=%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(agent, "dist")); !os.IsNotExist(err) {
		t.Fatalf("gitignored dist/ must not be pulled by --sync-back (err=%v)", err)
	}

	// 2. Idempotent standalone `hotbed pull` succeeds without false conflict.
	var rePull pullResult
	c.ok(&rePull, "pull", "-s", S)
	if rePull.Files != 0 || rePull.Deleted != 0 {
		t.Errorf("idempotent re-pull applied unexpected changes: %+v", rePull)
	}

	// 3. Explicit path on `hotbed pull` can pull a gitignored generated file.
	var distPull pullResult
	c.ok(&distPull, "pull", "-s", S, "dist/bundle.js")
	if distPull.Files != 1 || !slices.Equal(distPull.Changed, []string{"dist/bundle.js"}) {
		t.Fatalf("pull dist/bundle.js = %+v", distPull)
	}
	if got, err := os.ReadFile(filepath.Join(agent, "dist/bundle.js")); err != nil || string(got) != "bundle\n" {
		t.Fatalf("dist/bundle.js = %q (%v), want bundle\\n", got, err)
	}

	// 4. Local edits made since the last sync are never silently clobbered unless --force.
	write(t, filepath.Join(agent, "src/mod.txt"), "local-edit\n")
	if _, e := c.fails("pull", "-s", S); e.Code != api.CodeConflict || !strings.Contains(e.Message, "src/mod.txt") {
		t.Fatalf("pull over conflicting local edit = %+v, want CONFLICT naming src/mod.txt", e)
	}
	// --dry-run with --force reports the change without modifying disk.
	var dry pullResult
	c.ok(&dry, "pull", "-s", S, "--force", "--dry-run", "src/mod.txt")
	if !dry.DryRun || dry.Files != 1 {
		t.Fatalf("pull --dry-run = %+v", dry)
	}
	if got, _ := os.ReadFile(filepath.Join(agent, "src/mod.txt")); string(got) != "local-edit\n" {
		t.Fatalf("dry-run modified src/mod.txt to %q", got)
	}
	// --force overwrites the conflicting local edit cleanly.
	var forced pullResult
	c.ok(&forced, "pull", "-s", S, "--force", "src/mod.txt")
	if forced.Files != 1 {
		t.Fatalf("pull --force = %+v", forced)
	}
	if got, _ := os.ReadFile(filepath.Join(agent, "src/mod.txt")); string(got) != "after\n" {
		t.Fatalf("src/mod.txt after --force = %q, want after\\n", got)
	}

	// A new file can be in the sync snapshot without being in the user's
	// index. A formatter may change that file, but a later local edit wins.
	style := filepath.Join(agent, "site/src/style.css")
	write(t, style, "a{}\n")
	code, _, stderr = c.hotbed("run", "-s", S, "-r", "app", "--sync-back-path", "site", "-d", "format new file", "-c", "echo 'a { }' > site/src/style.css")
	if code != exitOK {
		t.Fatalf("format new file: exit %d stderr=%q", code, stderr)
	}
	if got, err := os.ReadFile(style); err != nil || string(got) != "a { }\n" {
		t.Fatalf("formatted style = %q, %v", got, err)
	}
	if got := gitIn(t, agent, "ls-files", "--", "site/src/style.css"); got != "" {
		t.Fatalf("sync-back staged untracked file: %q", got)
	}
	write(t, style, "local edit\n")
	if _, e := c.fails("pull", "-s", S, "site"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "site/src/style.css") {
		t.Fatalf("pull over new local edit = %+v, want conflict", e)
	}

	// 5. Invalid flag combinations with --sync-back fail fast.
	for _, badArgs := range [][]string{
		{"run", "-s", S, "--sync-back", "--detach", "-d", "bad", "--mem", "1G", "--", "true"},
		{"run", "-s", S, "--sync-back", "--fork", "--", "true"},
		{"run", "-s", S, "--sync-back", "--no-sync", "--", "true"},
	} {
		if _, e := c.fails(badArgs...); e.Code != api.CodeInvalidArgs {
			t.Errorf("%v = %+v, want INVALID_ARGS", badArgs, e)
		}
	}
}

func TestSyncExpectedHeadDetectsDriftAndResyncs(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "sync-verify-owl"
	c.ok(nil, "session", "start", S)

	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	write(t, filepath.Join(agent, "src/lib.txt"), "synced-v1\n")
	c.chdir(agent)

	// First run syncs synced-v1 into the workspace.
	code, out, stderr := c.hotbed("run", "-s", S, "--", "cat", "src/lib.txt")
	if code != exitOK || out != "synced-v1\n" {
		t.Fatalf("initial run: exit %d out=%q stderr=%q", code, out, stderr)
	}

	// Simulate board #12637: workspace disk HEAD rolls back to base (HEAD~1)
	// out from under the worker's cached repo.Tree while local checkout is unchanged.
	ws := &pb.Workspace{}
	c.ok(ws, "workspace", "show", "-s", S)
	wsRepoDir := filepath.Join(c.nodes[0].store.Path("ws/"+ws.Id), "work", "app")
	gitIn(t, wsRepoDir, "checkout", "--quiet", "--force", "HEAD~1")
	if got, _ := os.ReadFile(filepath.Join(wsRepoDir, "src/lib.txt")); string(got) == "synced-v1\n" {
		t.Fatalf("expected workspace disk to be reset to base, still got %q", got)
	}

	// Next run has unchanged local tree (so initial Sync skips), but ExpectedHead
	// verification catches the on-disk HEAD mismatch, re-syncs automatically, and
	// runs against synced-v1 instead of silently testing the stale base!
	code, out, stderr = c.hotbed("run", "-s", S, "--", "cat", "src/lib.txt")
	if code != exitOK || out != "synced-v1\n" {
		t.Fatalf("run after HEAD drift: exit %d out=%q stderr=%q, want synced-v1\\n", code, out, stderr)
	}
	if !strings.Contains(stderr, "drifted from synced commit") {
		t.Errorf("expected drift re-sync notice on stderr, got %q", stderr)
	}
}

func TestWorkspaceEnvFilesLoadedAutomatically(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "workenv-elk"
	c.ok(nil, "session", "start", S)
	c.workspace(S, nil)

	// Step/command writes workspace-wide env vars to $HOTBED_ENV_DIR/20-app.env.
	setupCmd := `mkdir -p "$HOTBED_ENV_DIR" && printf 'CUSTOM_KERNEL=kernel-v1\nCUSTOM_INITRD=initrd-v1\n' > "$HOTBED_ENV_DIR/20-app.env"`
	if code, out, stderr := c.hotbed("run", "-s", S, "-r", "app", "-d", "write workspace env", "-c", setupCmd); code != exitOK {
		t.Fatalf("write env: exit %d out=%q stderr=%q", code, out, stderr)
	}

	// Subsequent run inherits CUSTOM_KERNEL and CUSTOM_INITRD automatically.
	code, out, stderr := c.hotbed("run", "-s", S, "-r", "app", "-d", "read workspace env", "-c", `echo "$CUSTOM_KERNEL|$CUSTOM_INITRD"`)
	if code != exitOK || out != "kernel-v1|initrd-v1\n" {
		t.Fatalf("read env: exit %d out=%q stderr=%q", code, out, stderr)
	}

	// Explicit --env overrides workspace env file.
	code, out, stderr = c.hotbed("run", "-s", S, "-r", "app", "-d", "override workspace env", "--env", "CUSTOM_KERNEL=override-v2", "-c", `echo "$CUSTOM_KERNEL|$CUSTOM_INITRD"`)
	if code != exitOK || out != "override-v2|initrd-v1\n" {
		t.Fatalf("override env: exit %d out=%q stderr=%q", code, out, stderr)
	}
}

func TestPullEntryValidation(t *testing.T) {
	t.Parallel()
	open := func() *os.Root {
		r, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	root, stage := open(), open()
	for _, p := range []string{".git", ".GiT/config", "sub/.git/HEAD", ".gitmodules", ".", "dir/../file"} {
		if validatePullEntries(root, stage, []string{p}, nil) == nil || validatePullEntries(root, stage, nil, []string{p}) == nil {
			t.Errorf("accepted protected path %q", p)
		}
	}
	for _, r := range []*os.Root{root, stage} {
		if err := r.Symlink("other", "alias"); err != nil {
			t.Fatal(err)
		}
		if err := checkPullParents(r, "alias/sub/file"); err == nil {
			t.Error("accepted symlink parent")
		}
	}
	if err := stage.Symlink(t.TempDir(), "external"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"external", "external/file"} {
		if err := validatePullEntries(root, stage, []string{p}, nil); err == nil {
			t.Errorf("accepted external stage path %q", p)
		}
	}
	if err := stage.Symlink("ordinary", "link"); err != nil {
		t.Fatal(err)
	}
	if err := validatePullEntries(root, stage, []string{"link", "src/file"}, []string{"old"}); err != nil {
		t.Fatal(err)
	}
}
