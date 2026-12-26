package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
)

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := Git{Dir: dir, Env: identity}.Run(t.Context(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// agentRepo is an agent's checkout of a repo whose main is the base.
func agentRepo(t *testing.T) (dir, base string) {
	dir = t.TempDir()
	git(t, dir, "init", "--quiet", "-b", "main")
	write(t, filepath.Join(dir, ".gitignore"), "target/\n")
	write(t, filepath.Join(dir, "src/lib.rs"), "pub fn a() {}\n")
	write(t, filepath.Join(dir, "src/keep.rs"), "pub fn keep() {}\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "--quiet", "-m", "base")
	return dir, git(t, dir, "rev-parse", "HEAD")
}

func TestSnapshotCarriesDirtyAndUntrackedNotIgnored(t *testing.T) {
	dir, base := agentRepo(t)
	write(t, filepath.Join(dir, "src/lib.rs"), "pub fn a() { b() }\n")
	write(t, filepath.Join(dir, "src/new.rs"), "pub fn b() {}\n")
	write(t, filepath.Join(dir, "target/debug/big"), "artifact")
	indexBefore := git(t, dir, "ls-files", "--stage")

	snap, err := Snapshot(t.Context(), filepath.Join(dir, "src"))
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "ls-tree", "-r", "--name-only", snap.Tree); got != ".gitignore\nsrc/keep.rs\nsrc/lib.rs\nsrc/new.rs" {
		t.Errorf("snapshot tree:\n%s", got)
	}
	if got := git(t, dir, "rev-parse", snap.Commit+"^"); got != base {
		t.Errorf("snapshot parent %s, want HEAD %s", got, base)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != base {
		t.Errorf("HEAD moved to %s", got)
	}
	if got := git(t, dir, "ls-files", "--stage"); got != indexBefore {
		t.Errorf("index changed:\n%s", got)
	}
	if got := git(t, dir, "status", "--porcelain"); got != "M src/lib.rs\n?? src/new.rs" {
		t.Errorf("status after snapshot:\n%s", got)
	}
}

// A snapshot sees an edit that leaves a file's size and mtime as the index
// recorded them, as an edit in the same second as the index was written
// does: git takes a file whose mtime is not older than the index file's as
// racily clean and hashes it again, so the copy of the index a snapshot
// works on must keep the index's mtime, not take the time it was copied.
func TestSnapshotSeesARacilyCleanEdit(t *testing.T) {
	dir, base := agentRepo(t)
	// Stat data alone must not give the edit away: ctime moves with any
	// write, and git compares it unless told not to.
	git(t, dir, "config", "core.trustctime", "false")
	then := time.Now().Add(-time.Minute).Truncate(time.Second)
	lib := filepath.Join(dir, "src/lib.rs")
	if err := os.Chtimes(lib, then, then); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "update-index", "--refresh") // the index records lib.rs at then
	if err := os.Chtimes(filepath.Join(dir, ".git", "index"), then, then); err != nil {
		t.Fatal(err)
	}
	write(t, lib, "pub fn z() {}\n") // the same size as before
	if err := os.Chtimes(lib, then, then); err != nil {
		t.Fatal(err)
	}

	snap, err := Snapshot(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Tree == git(t, dir, "rev-parse", base+"^{tree}") {
		t.Fatal("the snapshot's tree is HEAD's: it missed the edit to src/lib.rs")
	}
	if got := git(t, dir, "show", snap.Commit+":src/lib.rs"); got != "pub fn z() {}" {
		t.Errorf("snapshot src/lib.rs = %q, want the edit", got)
	}
}

func TestSnapshotRefusesHiddenEdits(t *testing.T) {
	dir, _ := agentRepo(t)
	git(t, dir, "update-index", "--skip-worktree", "src/keep.rs")
	_, err := Snapshot(t.Context(), dir)
	var e *api.Error
	if !errors.As(err, &e) || e.Code != api.CodeSyncRefused {
		t.Errorf("Snapshot = %v, want SYNC_REFUSED", err)
	}
}

func TestBundleAppliesOnlyChangedFiles(t *testing.T) {
	dir, base := agentRepo(t)
	// The workspace: a clone at the base, as a fork of the base volume is.
	ws := filepath.Join(t.TempDir(), "ws")
	git(t, filepath.Dir(ws), "clone", "--quiet", dir, ws)
	old := time.Now().Add(-time.Hour)
	for _, f := range []string{"src/lib.rs", "src/keep.rs"} {
		if err := os.Chtimes(filepath.Join(ws, f), old, old); err != nil {
			t.Fatal(err)
		}
	}

	write(t, filepath.Join(dir, "src/lib.rs"), "pub fn a() { b() }\n")
	write(t, filepath.Join(dir, "src/new.rs"), "pub fn b() {}\n")
	snap, err := Snapshot(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var bundle bytes.Buffer
	if subs, err := Bundle(t.Context(), snap, base, &bundle); err != nil || len(subs) != 0 {
		t.Fatalf("Bundle = %v, %v", subs, err)
	}
	if bundle.Len() > 2000 {
		t.Errorf("bundle is %d bytes; it should carry only the change", bundle.Len())
	}
	if out := git(t, dir, "for-each-ref", "refs/hotbed"); out != "" {
		t.Errorf("Bundle left a ref behind: %s", out)
	}
	path := filepath.Join(t.TempDir(), "sync.bundle")
	if err := os.WriteFile(path, bundle.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	n, err := Apply(t.Context(), Git{Dir: ws, Env: identity}, path, snap.Commit, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("Apply changed %d files, want 2", n)
	}
	b, err := os.ReadFile(filepath.Join(ws, "src/lib.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "pub fn a() { b() }\n" {
		t.Errorf("lib.rs = %q", b)
	}
	if _, err := os.Stat(filepath.Join(ws, "src/new.rs")); err != nil {
		t.Errorf("new.rs: %v", err)
	}
	keep, err := os.Stat(filepath.Join(ws, "src/keep.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if !keep.ModTime().Equal(old) {
		t.Errorf("keep.rs mtime %v, want untouched %v", keep.ModTime(), old)
	}
	lib, err := os.Stat(filepath.Join(ws, "src/lib.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if !lib.ModTime().After(old) {
		t.Errorf("lib.rs mtime %v, want newer than the base's", lib.ModTime())
	}
}

func TestBundleNeedsBaseCommit(t *testing.T) {
	dir, _ := agentRepo(t)
	snap, err := Snapshot(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var e *api.Error
	_, err = Bundle(t.Context(), snap, "0123456789abcdef0123456789abcdef01234567", &bytes.Buffer{})
	if !errors.As(err, &e) || e.Code != api.CodeSyncRefused {
		t.Errorf("Bundle = %v, want SYNC_REFUSED", err)
	}
}

// Concurrent syncs from one repo (two agents in linked worktrees, which
// share its refs, or two runs in one checkout) each bundle their own
// snapshot: a bundle never carries another sync's commit (board 9224).
func TestConcurrentBundlesCarryTheirOwnCommit(t *testing.T) {
	dir, base := agentRepo(t)
	other := filepath.Join(t.TempDir(), "other")
	git(t, dir, "worktree", "add", "--quiet", "--detach", other, base)
	write(t, filepath.Join(dir, "src/lib.rs"), "pub fn a() { 1 }\n")
	write(t, filepath.Join(other, "src/lib.rs"), "pub fn a() { 2 }\n")
	var snaps [2]Snap
	for i, root := range []string{dir, other} {
		var err error
		if snaps[i], err = Snapshot(t.Context(), root); err != nil {
			t.Fatal(err)
		}
	}
	if snaps[0].Commit == snaps[1].Commit {
		t.Fatal("the two worktrees snapshot the same commit")
	}

	const rounds = 20
	errs := make(chan error, 2*rounds)
	var wg sync.WaitGroup
	bundles := t.TempDir()
	for i := range rounds {
		for j, snap := range snaps {
			wg.Go(func() {
				var b bytes.Buffer
				if _, err := Bundle(t.Context(), snap, base, &b); err != nil {
					errs <- err
					return
				}
				path := filepath.Join(bundles, fmt.Sprintf("%d-%d.bundle", i, j))
				if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
					errs <- err
					return
				}
				heads, err := (Git{Dir: dir}).Run(t.Context(), "bundle", "list-heads", path)
				if err != nil {
					errs <- err
					return
				}
				if want := snap.Commit + " " + SyncRef; heads != want {
					errs <- fmt.Errorf("bundle of %s lists %q, want %q", snap.Root, heads, want)
				}
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if out := git(t, dir, "for-each-ref", "refs/hotbed"); out != "" {
		t.Errorf("Bundle left a ref behind: %s", out)
	}
}

// A shallow checkout bundles too, against a base or whole (as a new
// submodule's snapshot goes): the bundle's walk stops where the checkout's
// history does.
func TestBundleFromShallowCheckout(t *testing.T) {
	origin, _ := agentRepo(t)
	write(t, filepath.Join(origin, "src/lib.rs"), "pub fn a() { 1 }\n")
	git(t, origin, "commit", "--quiet", "-am", "second")
	base := git(t, origin, "rev-parse", "HEAD")
	dir := filepath.Join(t.TempDir(), "shallow")
	git(t, filepath.Dir(dir), "clone", "--quiet", "--depth=1", "file://"+origin, dir)
	write(t, filepath.Join(dir, "src/lib.rs"), "pub fn a() { 2 }\n")
	snap, err := Snapshot(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, against := range []string{base, ""} {
		var b bytes.Buffer
		if err := bundle(t.Context(), Git{Dir: dir}, snap.Commit, against, &b); err != nil {
			t.Fatalf("bundle against %q: %v", against, err)
		}
		path := filepath.Join(t.TempDir(), "sync.bundle")
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if heads := git(t, dir, "bundle", "list-heads", path); heads != snap.Commit+" "+SyncRef {
			t.Errorf("bundle against %q lists %q, want %q", against, heads, snap.Commit+" "+SyncRef)
		}
	}
}

// board 9337: worker base checkouts are blobless partial clones
// (--filter=blob:none) checked out at base, and Apply runs with no network or
// credentials. Bundles must never omit or thin-delta against blobs from older
// ancestors of base that are absent from base's HEAD tree.
func TestBundleAndApplyOnOfflinePartialClone(t *testing.T) {
	// setup builds an origin with commit E -> base (modifying/deleting E's
	// files), a full agent clone, and an offline blobless worker clone at base
	// whose origin is removed and whose transfer.unpackLimit=1 forces
	// index-pack (reproducing production's `error: index-pack died` path).
	setup := func(t *testing.T) (agent, ws, ancestorE, base string, wsGit Git) {
		t.Helper()
		origin := t.TempDir()
		git(t, origin, "init", "--quiet", "-b", "main")
		git(t, origin, "config", "uploadpack.allowFilter", "true")
		git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

		repeated := strings.Repeat("shared content line for delta compression\n", 80)
		write(t, filepath.Join(origin, "shared.txt"), repeated+"version E\n")
		write(t, filepath.Join(origin, "kept_from_e.txt"), "kept from E\n")
		write(t, filepath.Join(origin, "deleted_in_base.txt"), "only in E\n")
		write(t, filepath.Join(origin, "nested/sub.txt"), "nested E\n")
		write(t, filepath.Join(origin, "nested/run.sh"), "#!/bin/sh\necho E\n")
		if err := os.Chmod(filepath.Join(origin, "nested/run.sh"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("shared.txt", filepath.Join(origin, "link.txt")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(origin, "unchanged.txt"), "same everywhere\n")
		git(t, origin, "add", "-A")
		git(t, origin, "commit", "--quiet", "-m", "ancestor E")
		ancestorE = git(t, origin, "rev-parse", "HEAD")
		eSharedBlob := git(t, origin, "rev-parse", ancestorE+":shared.txt")
		eKeptBlob := git(t, origin, "rev-parse", ancestorE+":kept_from_e.txt")

		// base modifies shared.txt, kept_from_e.txt, nested/*, link.txt, and
		// removes deleted_in_base.txt so none of E's old blobs live in base's tree.
		write(t, filepath.Join(origin, "shared.txt"), repeated+"version base\n")
		write(t, filepath.Join(origin, "kept_from_e.txt"), "changed in base\n")
		if err := os.Remove(filepath.Join(origin, "deleted_in_base.txt")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(origin, "nested/sub.txt"), "nested base\n")
		write(t, filepath.Join(origin, "nested/run.sh"), "#!/bin/sh\necho base\n")
		if err := os.Remove(filepath.Join(origin, "link.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("unchanged.txt", filepath.Join(origin, "link.txt")); err != nil {
			t.Fatal(err)
		}
		git(t, origin, "add", "-A")
		git(t, origin, "commit", "--quiet", "-m", "base")
		base = git(t, origin, "rev-parse", "HEAD")

		// Worker: blobless partial clone at base, matching freshenScript.
		ws = filepath.Join(t.TempDir(), "ws")
		git(t, filepath.Dir(ws), "clone", "--quiet", "--filter=blob:none", "--no-checkout", "file://"+origin, ws)
		git(t, ws, "checkout", "--quiet", "--detach", "--force", base)

		// Agent: full clone of origin.
		agent = filepath.Join(t.TempDir(), "agent")
		git(t, filepath.Dir(agent), "clone", "--quiet", "file://"+origin, agent)

		// Cut off origin so any promisor lazy fetch fails hard.
		if err := os.Rename(origin, origin+".gone"); err != nil {
			t.Fatal(err)
		}

		wsEnv := append(slices.Clone(identity),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=transfer.unpackLimit",
			"GIT_CONFIG_VALUE_0=1",
		)
		wsGit = Git{Dir: ws, Env: wsEnv}

		// Verify E's older blobs are genuinely missing in ws (confirming a real
		// partial clone, not a full clone).
		for name, blob := range map[string]string{"shared.txt": eSharedBlob, "kept_from_e.txt": eKeptBlob} {
			if _, err := wsGit.Run(t.Context(), "cat-file", "-e", blob); err == nil {
				t.Fatalf("worker partial clone unexpectedly already has E's blob for %s (%s)", name, blob)
			}
		}
		return agent, ws, ancestorE, base, wsGit
	}

	syncAndVerify := func(t *testing.T, agent, ws, base string, wsGit Git) Snap {
		t.Helper()
		snap, err := Snapshot(t.Context(), agent)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		var b bytes.Buffer
		subs, err := Bundle(t.Context(), snap, base, &b)
		if err != nil {
			t.Fatalf("Bundle: %v", err)
		}
		if len(subs) != 0 {
			t.Fatalf("unexpected submodule bundles: %v", subs)
		}
		bundlePath := filepath.Join(t.TempDir(), "sync.bundle")
		if err := os.WriteFile(bundlePath, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		n, err := Apply(t.Context(), wsGit, bundlePath, snap.Commit, base, nil)
		if err != nil {
			t.Fatalf("Apply on offline partial clone failed: %v", err)
		}
		if got := git(t, ws, "rev-parse", "HEAD"); got != snap.Commit {
			t.Errorf("ws HEAD = %s, want %s", got, snap.Commit)
		}
		wantDiff, err := (Git{Dir: agent}).Lines(t.Context(), "diff-tree", "-r", "--no-commit-id", "--no-renames", "--name-only", base, snap.Commit, "--")
		if err != nil {
			t.Fatal(err)
		}
		if n != len(wantDiff) {
			t.Errorf("Apply FilesChanged = %d, want %d (%v)", n, len(wantDiff), wantDiff)
		}
		mirror, err := Snapshot(t.Context(), ws)
		if err != nil {
			t.Fatalf("Snapshot(ws): %v", err)
		}
		if mirror.Tree != snap.Tree {
			t.Errorf("ws tree = %s, want agent tree %s", mirror.Tree, snap.Tree)
		}
		return snap
	}

	t.Run("merge_from_older_ancestor", func(t *testing.T) {
		agent, ws, ancestorE, base, wsGit := setup(t)
		// Feature branch off E edits shared.txt slightly from E's version
		// (delta candidate against E's missing blob), keeps E's kept_from_e.txt,
		// nested/*, link.txt, deleted_in_base.txt, and merges base using -s ours
		// so the merge commit still references E's blobs while having base as a parent.
		git(t, agent, "checkout", "--quiet", "-b", "feat", ancestorE)
		repeated := strings.Repeat("shared content line for delta compression\n", 80)
		write(t, filepath.Join(agent, "shared.txt"), repeated+"version E feat\n")
		write(t, filepath.Join(agent, "feat.txt"), "feature only\n")
		git(t, agent, "add", "-A")
		git(t, agent, "commit", "--quiet", "-m", "feat off E")
		git(t, agent, "merge", "--quiet", "-s", "ours", "--no-edit", base)

		syncAndVerify(t, agent, ws, base, wsGit)

		if got := readFile(t, filepath.Join(ws, "kept_from_e.txt")); got != "kept from E\n" {
			t.Errorf("kept_from_e.txt = %q", got)
		}
		if got := readFile(t, filepath.Join(ws, "deleted_in_base.txt")); got != "only in E\n" {
			t.Errorf("deleted_in_base.txt = %q", got)
		}
		if got, err := os.Readlink(filepath.Join(ws, "link.txt")); err != nil || got != "shared.txt" {
			t.Errorf("link.txt = %q, %v; want shared.txt", got, err)
		}
		runPath := filepath.Join(ws, "nested/run.sh")
		fi, err := os.Stat(runPath)
		if err != nil {
			t.Fatalf("stat %s: %v", runPath, err)
		}
		if fi.Mode()&0o111 == 0 {
			t.Errorf("%s mode = %v; want executable", runPath, fi.Mode())
		}

		// Subsequent sync on the same offline partial clone must also succeed.
		write(t, filepath.Join(agent, "feat.txt"), "feature edited again\n")
		syncAndVerify(t, agent, ws, base, wsGit)
	})

	t.Run("uncommitted_merge_in_progress", func(t *testing.T) {
		agent, ws, ancestorE, base, wsGit := setup(t)
		git(t, agent, "checkout", "--quiet", "-b", "feat", ancestorE)
		write(t, filepath.Join(agent, "feat.txt"), "feature only\n")
		git(t, agent, "add", "feat.txt")
		git(t, agent, "commit", "--quiet", "-m", "feat off E")
		// Start a merge with base without committing (keeps MERGE_HEAD and E's files).
		git(t, agent, "merge", "--quiet", "--no-commit", "-s", "ours", base)
		write(t, filepath.Join(agent, "feat.txt"), "edited during merge\n")

		syncAndVerify(t, agent, ws, base, wsGit)
	})

	t.Run("divergent_branch_from_older_ancestor", func(t *testing.T) {
		agent, ws, ancestorE, base, wsGit := setup(t)
		git(t, agent, "checkout", "--quiet", "-b", "div", ancestorE)
		repeated := strings.Repeat("shared content line for delta compression\n", 80)
		write(t, filepath.Join(agent, "shared.txt"), repeated+"version E div\n")
		git(t, agent, "commit", "--quiet", "-am", "div commit")
		write(t, filepath.Join(agent, "uncommitted.txt"), "dirty on div\n")

		syncAndVerify(t, agent, ws, base, wsGit)
	})

	t.Run("linear_revert_with_reachability_bitmap", func(t *testing.T) {
		agent, ws, ancestorE, base, wsGit := setup(t)
		// Linear history on base, reverting files back to E's exact blobs, with
		// a reachability bitmap built on the agent repo (which without
		// pack.useBitmaps=false would exclude E's blobs as reachable from base).
		git(t, agent, "checkout", ancestorE, "--", "shared.txt", "kept_from_e.txt", "deleted_in_base.txt")
		git(t, agent, "commit", "--quiet", "-m", "revert to E")
		git(t, agent, "repack", "-adb", "--quiet")

		syncAndVerify(t, agent, ws, base, wsGit)
	})

	t.Run("orphan_branch", func(t *testing.T) {
		agent, ws, _, base, wsGit := setup(t)
		git(t, agent, "checkout", "--quiet", "--orphan", "standalone")
		git(t, agent, "rm", "-rf", "--quiet", ".")
		write(t, filepath.Join(agent, "fresh.txt"), "unrelated history\n")
		git(t, agent, "add", "fresh.txt")
		git(t, agent, "commit", "--quiet", "-m", "orphan root")

		syncAndVerify(t, agent, ws, base, wsGit)
	})

	t.Run("captured_base_missing_anchor_blobs", func(t *testing.T) {
		// Simulate an auto-captured workspace base: the partial clone was
		// checked out at an earlier commit (ancestorE) and then had an agent's
		// commit built on `base` synced into it (so `base` is present as a
		// commit object, while `base`'s own version of `shared.txt` was never
		// checked out and is missing from the partial clone). A linear commit
		// on `base` that edits `shared.txt` slightly must still unbundle and
		// apply completely offline without thin-delta promisor fetches.
		orig := t.TempDir()
		git(t, orig, "init", "--quiet", "-b", "main")
		git(t, orig, "config", "uploadpack.allowFilter", "true")
		git(t, orig, "config", "uploadpack.allowAnySHA1InWant", "true")
		repeated := strings.Repeat("shared content line for delta compression\n", 80)
		write(t, filepath.Join(orig, "shared.txt"), repeated+"version E\n")
		git(t, orig, "add", "-A")
		git(t, orig, "commit", "--quiet", "-m", "E")
		ancestorE := git(t, orig, "rev-parse", "HEAD")

		write(t, filepath.Join(orig, "shared.txt"), repeated+"version base\n")
		git(t, orig, "commit", "--quiet", "-am", "base")
		base := git(t, orig, "rev-parse", "HEAD")
		baseSharedBlob := git(t, orig, "rev-parse", base+":shared.txt")

		agent := t.TempDir()
		git(t, "", "clone", "--quiet", "file://"+orig, agent)

		// Worker starts as a partial clone at E, then receives commit object
		// `base` via a blobless fetch without checking out `base` (so
		// base:shared.txt is absent, matching a workspace synced at a modified
		// child of `base` and auto-captured with anchor=`base`).
		ws := t.TempDir()
		git(t, "", "clone", "--quiet", "--filter=blob:none", "--no-checkout", "file://"+orig, ws)
		git(t, ws, "checkout", "--quiet", "--detach", ancestorE)
		if err := os.RemoveAll(orig); err != nil {
			t.Fatal(err)
		}
		wsGit := Git{Dir: ws, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}
		if _, err := wsGit.Run(t.Context(), "cat-file", "-e", baseSharedBlob); err == nil {
			t.Fatalf("worker partial clone unexpectedly already has base:shared.txt (%s)", baseSharedBlob)
		}

		// Agent makes a linear commit on top of base editing shared.txt slightly
		// (a prime thin-delta candidate against base:shared.txt).
		write(t, filepath.Join(agent, "shared.txt"), repeated+"version base edited slightly\n")
		git(t, agent, "commit", "--quiet", "-am", "edit on base")

		syncAndVerify(t, agent, ws, base, wsGit)
	})
}

func TestBundleSubmoduleOnOfflinePartialClone(t *testing.T) {
	subOrigin := t.TempDir()
	subGit(t, subOrigin, "init", "--quiet", "-b", "main")
	subGit(t, subOrigin, "config", "uploadpack.allowFilter", "true")
	subGit(t, subOrigin, "config", "uploadpack.allowAnySHA1InWant", "true")
	repeated := strings.Repeat("submodule delta line\n", 80)
	write(t, filepath.Join(subOrigin, "s1.txt"), repeated+"sub E\n")
	write(t, filepath.Join(subOrigin, "s2.txt"), "sub kept from E\n")
	subGit(t, subOrigin, "add", "-A")
	subGit(t, subOrigin, "commit", "--quiet", "-m", "sub E")
	subE := subGit(t, subOrigin, "rev-parse", "HEAD")
	subEBlob := subGit(t, subOrigin, "rev-parse", subE+":s2.txt")

	write(t, filepath.Join(subOrigin, "s1.txt"), repeated+"sub base\n")
	write(t, filepath.Join(subOrigin, "s2.txt"), "sub base\n")
	subGit(t, subOrigin, "commit", "--quiet", "-am", "sub base")
	subBase := subGit(t, subOrigin, "rev-parse", "HEAD")

	appOrigin := origin(t, map[string]string{"app.txt": "app\n"})
	subGit(t, appOrigin, "config", "uploadpack.allowFilter", "true")
	subGit(t, appOrigin, "config", "uploadpack.allowAnySHA1InWant", "true")
	addSubmodule(t, appOrigin, "file://"+subOrigin, "lib")
	appBase := subGit(t, appOrigin, "rev-parse", "HEAD")

	agent := clone(t, "file://"+appOrigin)

	// Worker: blobless clone of both top-level and submodule lib at base.
	ws := filepath.Join(t.TempDir(), "ws")
	subGit(t, filepath.Dir(ws), "clone", "--quiet", "--filter=blob:none", "--no-checkout", "file://"+appOrigin, ws)
	subGit(t, ws, "checkout", "--quiet", "--detach", "--force", appBase)
	subGit(t, ws, "submodule", "update", "--quiet", "--init", "--filter=blob:none", "--", "lib")
	if got := subGit(t, filepath.Join(ws, "lib"), "rev-parse", "HEAD"); got != subBase {
		t.Fatalf("ws lib HEAD = %s, want %s", got, subBase)
	}

	// Cut off both origins.
	if err := os.Rename(appOrigin, appOrigin+".gone"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(subOrigin, subOrigin+".gone"); err != nil {
		t.Fatal(err)
	}

	wsEnv := append(slices.Clone(identity),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=transfer.unpackLimit",
		"GIT_CONFIG_VALUE_0=1",
	)
	wsGit := Git{Dir: ws, Env: wsEnv}
	if _, err := (Git{Dir: filepath.Join(ws, "lib"), Env: wsEnv}).Run(t.Context(), "cat-file", "-e", subEBlob); err == nil {
		t.Fatalf("worker submodule partial clone unexpectedly has subE's blob %s", subEBlob)
	}

	// Agent branches submodule lib off subE and edits s1.txt.
	agentLib := filepath.Join(agent, "lib")
	subGit(t, agentLib, "checkout", "--quiet", "-b", "div", subE)
	write(t, filepath.Join(agentLib, "s1.txt"), repeated+"sub E edited\n")
	subGit(t, agentLib, "commit", "--quiet", "-am", "sub div")

	snap, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var top bytes.Buffer
	subs, err := Bundle(t.Context(), snap, appBase, &top)
	if err != nil {
		t.Fatalf("Bundle: %v", err)
	}
	paths, checkouts := fileBundles(t, subs)
	if paths != "lib" {
		t.Fatalf("bundled submodules = %q, want lib", paths)
	}
	if _, err := Apply(t.Context(), wsGit, writeBundle(t, top.Bytes()), snap.Commit, appBase, checkouts); err != nil {
		t.Fatalf("Apply with partial submodule failed: %v", err)
	}
	if got := readFile(t, filepath.Join(ws, "lib/s1.txt")); got != repeated+"sub E edited\n" {
		t.Errorf("lib/s1.txt = %q", got)
	}
	if got := readFile(t, filepath.Join(ws, "lib/s2.txt")); got != "sub kept from E\n" {
		t.Errorf("lib/s2.txt = %q", got)
	}
}

// Rewinding a clean submodule to an ancestor of the workspace's base submodule
// commit must still bundle its missing tree objects so an offline
// --filter=blob:none partial clone can check it out without fetching from the
// promisor remote.
func TestBundleCleanSubmoduleRewindOnOfflinePartialClone(t *testing.T) {
	deepOrigin := t.TempDir()
	subGit(t, deepOrigin, "init", "--quiet", "-b", "main")
	subGit(t, deepOrigin, "config", "uploadpack.allowFilter", "true")
	subGit(t, deepOrigin, "config", "uploadpack.allowAnySHA1InWant", "true")
	write(t, filepath.Join(deepOrigin, "d.txt"), "deep E\n")
	subGit(t, deepOrigin, "add", "-A")
	subGit(t, deepOrigin, "commit", "--quiet", "-m", "deep E")
	deepE := subGit(t, deepOrigin, "rev-parse", "HEAD")
	deepEBlob := subGit(t, deepOrigin, "rev-parse", deepE+":d.txt")

	write(t, filepath.Join(deepOrigin, "d.txt"), "deep base\n")
	subGit(t, deepOrigin, "commit", "--quiet", "-am", "deep base")

	subOrigin := t.TempDir()
	subGit(t, subOrigin, "init", "--quiet", "-b", "main")
	subGit(t, subOrigin, "config", "uploadpack.allowFilter", "true")
	subGit(t, subOrigin, "config", "uploadpack.allowAnySHA1InWant", "true")
	write(t, filepath.Join(subOrigin, "s1.txt"), "sub E v1\n")
	write(t, filepath.Join(subOrigin, "s2.txt"), "sub only in E\n")
	subGit(t, subOrigin, "add", "-A")
	subGit(t, subOrigin, "commit", "--quiet", "-m", "sub E init")
	addSubmodule(t, subOrigin, "file://"+deepOrigin, "deep")
	subGit(t, filepath.Join(subOrigin, "deep"), "checkout", "--quiet", "--detach", deepE)
	subGit(t, subOrigin, "commit", "--quiet", "-am", "sub E with deep E")
	subE := subGit(t, subOrigin, "rev-parse", "HEAD")
	subEBlob := subGit(t, subOrigin, "rev-parse", subE+":s2.txt")

	write(t, filepath.Join(subOrigin, "s1.txt"), "sub base v2\n")
	if err := os.Remove(filepath.Join(subOrigin, "s2.txt")); err != nil {
		t.Fatal(err)
	}
	subGit(t, filepath.Join(subOrigin, "deep"), "checkout", "--quiet", "main")
	subGit(t, subOrigin, "add", "-A")
	subGit(t, subOrigin, "commit", "--quiet", "-m", "sub base")
	subBase := subGit(t, subOrigin, "rev-parse", "HEAD")

	appOrigin := origin(t, map[string]string{"app.txt": "app\n"})
	subGit(t, appOrigin, "config", "uploadpack.allowFilter", "true")
	subGit(t, appOrigin, "config", "uploadpack.allowAnySHA1InWant", "true")
	addSubmodule(t, appOrigin, "file://"+subOrigin, "lib")
	appBase := subGit(t, appOrigin, "rev-parse", "HEAD")

	agent := clone(t, "file://"+appOrigin)

	// Worker: blobless partial clone of top-level, lib, and lib/deep at base.
	ws := filepath.Join(t.TempDir(), "ws")
	subGit(t, filepath.Dir(ws), "clone", "--quiet", "--filter=blob:none", "--no-checkout", "file://"+appOrigin, ws)
	subGit(t, ws, "checkout", "--quiet", "--detach", "--force", appBase)
	subGit(t, ws, "submodule", "update", "--quiet", "--init", "--recursive", "--filter=blob:none")
	if got := subGit(t, filepath.Join(ws, "lib"), "rev-parse", "HEAD"); got != subBase {
		t.Fatalf("ws lib HEAD = %s, want %s", got, subBase)
	}

	// Cut off every origin so any promisor lazy fetch fails hard.
	for _, o := range []string{appOrigin, subOrigin, deepOrigin} {
		if err := os.Rename(o, o+".gone"); err != nil {
			t.Fatal(err)
		}
	}

	wsEnv := append(slices.Clone(identity),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=transfer.unpackLimit",
		"GIT_CONFIG_VALUE_0=1",
	)
	wsGit := Git{Dir: ws, Env: wsEnv}

	// Verify both historical blobs are absent on the worker partial clone,
	// while the ancestor commits themselves are present.
	if _, err := (Git{Dir: filepath.Join(ws, "lib"), Env: wsEnv}).Run(t.Context(), "cat-file", "-e", subE+"^{commit}"); err != nil {
		t.Fatalf("ws lib missing ancestor commit %s: %v", subE, err)
	}
	if _, err := (Git{Dir: filepath.Join(ws, "lib"), Env: wsEnv}).Run(t.Context(), "cat-file", "-e", subEBlob); err == nil {
		t.Fatalf("ws lib unexpectedly already has subE blob %s", subEBlob)
	}
	if _, err := (Git{Dir: filepath.Join(ws, "lib/deep"), Env: wsEnv}).Run(t.Context(), "cat-file", "-e", deepEBlob); err == nil {
		t.Fatalf("ws lib/deep unexpectedly already has deepE blob %s", deepEBlob)
	}

	// Cleanly rewind agent's lib (and its nested deep) to ancestor subE / deepE.
	agentLib := filepath.Join(agent, "lib")
	subGit(t, agentLib, "checkout", "--quiet", "--detach", subE)
	subGit(t, agentLib, "submodule", "update", "--quiet", "--recursive", "--force")
	if status := subGit(t, agentLib, "status", "--porcelain"); status != "" {
		t.Fatalf("agent lib should be clean, got status %q", status)
	}

	snap, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Subs) != 1 || snap.Subs[0].Commit != subE {
		t.Fatalf("snap.Subs = %+v, want clean lib at %s", snap.Subs, subE)
	}

	var top bytes.Buffer
	subs, err := Bundle(t.Context(), snap, appBase, &top)
	if err != nil {
		t.Fatalf("Bundle: %v", err)
	}
	paths, checkouts := fileBundles(t, subs)
	if paths != "lib lib/deep" {
		t.Fatalf("bundled submodules = %q, want %q", paths, "lib lib/deep")
	}

	if _, err := Apply(t.Context(), wsGit, writeBundle(t, top.Bytes()), snap.Commit, appBase, checkouts); err != nil {
		t.Fatalf("Apply clean submodule rewind on offline partial clone failed: %v", err)
	}
	if got := subGit(t, filepath.Join(ws, "lib"), "rev-parse", "HEAD"); got != subE {
		t.Errorf("ws lib HEAD = %s, want %s", got, subE)
	}
	if got := readFile(t, filepath.Join(ws, "lib/s1.txt")); got != "sub E v1\n" {
		t.Errorf("lib/s1.txt = %q, want %q", got, "sub E v1\n")
	}
	if got := readFile(t, filepath.Join(ws, "lib/s2.txt")); got != "sub only in E\n" {
		t.Errorf("lib/s2.txt = %q, want %q", got, "sub only in E\n")
	}
	if got := subGit(t, filepath.Join(ws, "lib/deep"), "rev-parse", "HEAD"); got != deepE {
		t.Errorf("ws lib/deep HEAD = %s, want %s", got, deepE)
	}
	if got := readFile(t, filepath.Join(ws, "lib/deep/d.txt")); got != "deep E\n" {
		t.Errorf("lib/deep/d.txt = %q, want %q", got, "deep E\n")
	}
	mirror, err := Snapshot(t.Context(), ws)
	if err != nil {
		t.Fatalf("Snapshot(ws): %v", err)
	}
	if mirror.Tree != snap.Tree {
		t.Errorf("ws tree = %s, want agent tree %s", mirror.Tree, snap.Tree)
	}

	// Moving lib back to subBase on the same offline workspace must also work.
	subGit(t, agentLib, "checkout", "--quiet", "--detach", subBase)
	subGit(t, agentLib, "submodule", "update", "--quiet", "--recursive", "--force")
	snapBack, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot back to base: %v", err)
	}
	var topBack bytes.Buffer
	subsBack, err := Bundle(t.Context(), snapBack, appBase, &topBack)
	if err != nil {
		t.Fatalf("Bundle back to base: %v", err)
	}
	if len(subsBack) != 0 {
		t.Fatalf("subsBack = %v, want no submodule bundles when back at base", subsBack)
	}
	if _, err := Apply(t.Context(), wsGit, writeBundle(t, topBack.Bytes()), snapBack.Commit, appBase, nil); err != nil {
		t.Fatalf("Apply back to base failed: %v", err)
	}
	if got := readFile(t, filepath.Join(ws, "lib/s1.txt")); got != "sub base v2\n" {
		t.Errorf("lib/s1.txt after return to base = %q", got)
	}
}

// Verify streaming writeSelfContainedBundle and treeObjects work cleanly on
// SHA-256 (64-hex OID) repositories as well as SHA-1.
func TestBundleAndApplySHA256OfflinePartialClone(t *testing.T) {
	origin := t.TempDir()
	git(t, origin, "init", "--quiet", "--object-format=sha256", "-b", "main")
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

	repeated := strings.Repeat("sha256 shared content line\n", 80)
	write(t, filepath.Join(origin, "shared.txt"), repeated+"version E\n")
	write(t, filepath.Join(origin, "only_e.txt"), "only in E\n")
	git(t, origin, "add", "-A")
	git(t, origin, "commit", "--quiet", "-m", "ancestor E")
	ancestorE := git(t, origin, "rev-parse", "HEAD")
	if len(ancestorE) != 64 {
		t.Fatalf("expected 64-char SHA-256 commit, got %q (len %d)", ancestorE, len(ancestorE))
	}
	eOnlyBlob := git(t, origin, "rev-parse", ancestorE+":only_e.txt")

	write(t, filepath.Join(origin, "shared.txt"), repeated+"version base\n")
	if err := os.Remove(filepath.Join(origin, "only_e.txt")); err != nil {
		t.Fatal(err)
	}
	git(t, origin, "add", "-A")
	git(t, origin, "commit", "--quiet", "-m", "base")
	base := git(t, origin, "rev-parse", "HEAD")

	ws := filepath.Join(t.TempDir(), "ws")
	git(t, filepath.Dir(ws), "clone", "--quiet", "--filter=blob:none", "--no-checkout", "file://"+origin, ws)
	git(t, ws, "checkout", "--quiet", "--detach", "--force", base)

	agent := filepath.Join(t.TempDir(), "agent")
	git(t, filepath.Dir(agent), "clone", "--quiet", "file://"+origin, agent)

	if err := os.Rename(origin, origin+".gone"); err != nil {
		t.Fatal(err)
	}

	wsEnv := append(slices.Clone(identity),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=transfer.unpackLimit",
		"GIT_CONFIG_VALUE_0=1",
	)
	wsGit := Git{Dir: ws, Env: wsEnv}
	if _, err := wsGit.Run(t.Context(), "cat-file", "-e", eOnlyBlob); err == nil {
		t.Fatalf("worker SHA-256 partial clone unexpectedly has E's blob %s", eOnlyBlob)
	}

	// Diverge off ancestor E to exercise streaming writeSelfContainedBundle + treeObjects.
	git(t, agent, "checkout", "--quiet", "-b", "div", ancestorE)
	write(t, filepath.Join(agent, "shared.txt"), repeated+"version E div\n")
	git(t, agent, "commit", "--quiet", "-am", "div commit")

	snap, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var b bytes.Buffer
	if subs, err := Bundle(t.Context(), snap, base, &b); err != nil || len(subs) != 0 {
		t.Fatalf("Bundle = %v, %v", subs, err)
	}
	if !bytes.HasPrefix(b.Bytes(), []byte("# v3 git bundle\n@object-format=sha256\n")) {
		t.Errorf("expected v3 sha256 bundle header, got %q", string(b.Bytes()[:min(64, b.Len())]))
	}
	bundlePath := writeBundle(t, b.Bytes())
	if _, err := Apply(t.Context(), wsGit, bundlePath, snap.Commit, base, nil); err != nil {
		t.Fatalf("Apply SHA-256 bundle failed: %v", err)
	}
	if got := readFile(t, filepath.Join(ws, "only_e.txt")); got != "only in E\n" {
		t.Errorf("only_e.txt = %q, want %q", got, "only in E\n")
	}
	if got := readFile(t, filepath.Join(ws, "shared.txt")); got != repeated+"version E div\n" {
		t.Errorf("shared.txt mismatch")
	}
}

// Verify streamTreeDiffObjects streams diff-tree -r -t --raw -z output without
// buffering paths or failing on paths exceeding bufio.Reader buffer sizes, for
// both SHA-1 and SHA-256 object formats, while skipping deletions, submodule
// gitlinks (160000), and mode-only changes whose blob OID did not change.
func TestStreamTreeDiffObjectsArbitraryPathLengths(t *testing.T) {
	for _, tc := range []struct {
		name      string
		zeroHex   string
		anchorHex string
		rootHex   string
		treeHex   string
		blobHex   string
		oldHex    string
		sameHex   string
		commitHex string
	}{
		{
			name:      "sha1",
			zeroHex:   strings.Repeat("0", 40),
			anchorHex: strings.Repeat("9", 40),
			rootHex:   strings.Repeat("a", 40),
			treeHex:   strings.Repeat("b", 40),
			blobHex:   strings.Repeat("c", 40),
			oldHex:    strings.Repeat("e", 40),
			sameHex:   strings.Repeat("f", 40),
			commitHex: strings.Repeat("d", 40),
		},
		{
			name:      "sha256",
			zeroHex:   strings.Repeat("0", 64),
			anchorHex: strings.Repeat("9", 64),
			rootHex:   strings.Repeat("1", 64),
			treeHex:   strings.Repeat("2", 64),
			blobHex:   strings.Repeat("3", 64),
			oldHex:    strings.Repeat("5", 64),
			sameHex:   strings.Repeat("6", 64),
			commitHex: strings.Repeat("4", 64),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Emit paths > 128 KiB (exceeding the 64 KiB bufio.Reader buffer)
			// including tabs and newlines in the path portion.
			longPath := strings.Repeat("dir/", 35000) + "file\twith\nweird.txt"
			payload := fmt.Sprintf(
				":000000 040000 %s %s A\x00%s\x00"+
					":100644 100644 %s %s M\x00%s\x00"+
					":100644 000000 %s %s D\x00deleted.txt\x00"+
					":100644 100755 %s %s M\x00chmod.sh\x00"+
					":000000 160000 %s %s A\x00sub\x00",
				tc.zeroHex, tc.treeHex, longPath,
				tc.oldHex, tc.blobHex, longPath,
				tc.oldHex, tc.zeroHex,
				tc.sameHex, tc.sameHex,
				tc.zeroHex, tc.commitHex,
			)
			payloadFile := filepath.Join(t.TempDir(), "difftree.bin")
			if err := os.WriteFile(payloadFile, []byte(payload), 0o644); err != nil {
				t.Fatal(err)
			}
			g := Git{
				Dir: t.TempDir(),
				Command: func(ctx context.Context, _ string, _ []string) (*exec.Cmd, error) {
					return exec.CommandContext(ctx, "cat", payloadFile), nil
				},
			}
			objs := make(map[oid]struct{})
			err := streamTreeDiffObjects(t.Context(), g, tc.anchorHex, tc.rootHex, func(id oid, _ []byte) error {
				objs[id] = struct{}{}
				return nil
			})
			if err != nil {
				t.Fatalf("streamTreeDiffObjects: %v", err)
			}
			if len(objs) != 3 {
				t.Fatalf("len(objs) = %d, want 3 (root, tree, blob; skipping deleted, chmod-only, gitlink)", len(objs))
			}
			for _, wantHex := range []string{tc.rootHex, tc.treeHex, tc.blobHex} {
				id, err := parseOID([]byte(wantHex), len(wantHex))
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := objs[id]; !ok {
					t.Errorf("missing expected OID %s", wantHex)
				}
			}
			for _, skipHex := range []string{tc.zeroHex, tc.oldHex, tc.sameHex, tc.commitHex} {
				id, err := parseOID([]byte(skipHex), len(skipHex))
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := objs[id]; ok {
					t.Errorf("unexpected OID %s should have been skipped", skipHex)
				}
			}
		})
	}
}

// Verify writeSelfContainedBundle uses diff-tree (never full-repo ls-tree),
// excludes large unchanged blobs already present in a sibling `have` snapshot
// via ^anchorTree, and stays self-contained across file<->dir swaps and rewinds
// on an offline --filter=blob:none partial clone.
func TestWriteSelfContainedBundleUsesDiffTreeAndExcludesSiblingBlobs(t *testing.T) {
	origin := t.TempDir()
	git(t, origin, "init", "--quiet", "-b", "main")
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

	write(t, filepath.Join(origin, "a.txt"), "base a\n")
	write(t, filepath.Join(origin, "swap"), "file before swap\n")
	write(t, filepath.Join(origin, "keep/sub/unchanged.txt"), "stay\n")
	git(t, origin, "add", "-A")
	git(t, origin, "commit", "--quiet", "-m", "base")
	base := git(t, origin, "rev-parse", "HEAD")

	ws := filepath.Join(t.TempDir(), "ws")
	git(t, filepath.Dir(ws), "clone", "--quiet", "--filter=blob:none", "--no-checkout", "file://"+origin, ws)
	git(t, ws, "checkout", "--quiet", "--detach", "--force", base)

	agent := filepath.Join(t.TempDir(), "agent")
	git(t, filepath.Dir(agent), "clone", "--quiet", "file://"+origin, agent)
	if err := os.Rename(origin, origin+".gone"); err != nil {
		t.Fatal(err)
	}

	wsEnv := append(slices.Clone(identity),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=transfer.unpackLimit",
		"GIT_CONFIG_VALUE_0=1",
	)
	wsGit := Git{Dir: ws, Env: wsEnv}

	// Build a deterministic incompressible 128 KiB blob in sync 1.
	big := make([]byte, 128<<10)
	var x uint32 = 0x12345678
	for i := range big {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		big[i] = byte(x)
	}
	if err := os.WriteFile(filepath.Join(agent, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	snap1, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot 1: %v", err)
	}
	var b1 bytes.Buffer
	res1, err := BundleForSyncWithHave(t.Context(), snap1, base, "", &b1)
	if err != nil {
		t.Fatalf("BundleForSyncWithHave 1: %v", err)
	}
	if _, err := Apply(t.Context(), wsGit, writeBundle(t, b1.Bytes()), res1.Commit, base, nil); err != nil {
		t.Fatalf("Apply 1: %v", err)
	}

	// Sync 2: keep big.bin unchanged, edit a.txt, and swap file -> nested dir.
	write(t, filepath.Join(agent, "a.txt"), "edited a\n")
	if err := os.Remove(filepath.Join(agent, "swap")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agent, "swap/nested/deep.txt"), "now a dir\n")
	snap2, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot 2: %v", err)
	}

	var calls [][]string
	agentGit := Git{
		Dir: agent,
		Command: func(ctx context.Context, dir string, args []string) (*exec.Cmd, error) {
			calls = append(calls, slices.Clone(args))
			c := exec.CommandContext(ctx, "git", args...)
			c.Dir = dir
			return c, nil
		},
	}
	var b2 bytes.Buffer
	if err := bundleWithHave(t.Context(), agentGit, snap2.Commit, base, res1.Commit, nil, &b2); err != nil {
		t.Fatalf("bundleWithHave 2: %v", err)
	}
	var sawDiffTree bool
	for _, args := range calls {
		if slices.Contains(args, "ls-tree") {
			t.Errorf("unexpected full-tree ls-tree fork during bundleWithHave: %v", args)
		}
		if slices.Contains(args, "diff-tree") {
			sawDiffTree = true
		}
	}
	if !sawDiffTree {
		t.Errorf("expected diff-tree fork during bundleWithHave, calls = %v", calls)
	}
	// Sibling have commit already has big.bin (128 KiB incompressible); bundle 2 must not re-pack it.
	if b2.Len() >= 16<<10 {
		t.Fatalf("incremental sync 2 bundle too large (%d bytes); sibling big.bin was re-packed", b2.Len())
	}
	if _, err := Apply(t.Context(), wsGit, writeBundle(t, b2.Bytes()), snap2.Commit, base, nil); err != nil {
		t.Fatalf("Apply 2: %v", err)
	}
	if got := readFile(t, filepath.Join(ws, "a.txt")); got != "edited a\n" {
		t.Errorf("a.txt = %q", got)
	}
	if got := readFile(t, filepath.Join(ws, "swap/nested/deep.txt")); got != "now a dir\n" {
		t.Errorf("swap/nested/deep.txt = %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "big.bin")); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("big.bin mismatch after sync 2: err=%v len=%d", err, len(got))
	}
}

func TestApplyCompactsAccumulatedPacksOnOfflinePartialClone(t *testing.T) {
	prevThreshold := CompactPackThreshold
	CompactPackThreshold = 4
	t.Cleanup(func() { CompactPackThreshold = prevThreshold })

	origin := filepath.Join(t.TempDir(), "origin.git")
	git(t, "", "init", "--bare", "-q", "-b", "main", origin)
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

	seed := t.TempDir()
	git(t, "", "clone", "-q", origin, seed)
	write(t, filepath.Join(seed, "a.txt"), "v1\n")
	write(t, filepath.Join(seed, "old.txt"), "older blob\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "initial")
	write(t, filepath.Join(seed, "a.txt"), "v2\n")
	if err := os.Remove(filepath.Join(seed, "old.txt")); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-q", "-m", "base")
	base := git(t, seed, "rev-parse", "HEAD")
	git(t, seed, "push", "-q", "origin", "main")

	agent := t.TempDir()
	git(t, "", "clone", "-q", origin, agent)
	ws := t.TempDir()
	git(t, "", "clone", "-q", "--filter=blob:none", "file://"+origin, ws)
	// Disconnect origin so any lazy promisor fetch during Apply or git gc fails hard.
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}
	wsGit := Git{Dir: ws, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}
	headLogPath := filepath.Join(ws, ".git", "logs", "HEAD")
	headLogBefore, _ := os.ReadFile(headLogPath)

	var compacted bool
	for i := 1; i <= 5; i++ {
		write(t, filepath.Join(agent, "a.txt"), fmt.Sprintf("iter-%d\n", i))
		snap, err := Snapshot(t.Context(), agent)
		if err != nil {
			t.Fatalf("iter %d Snapshot: %v", i, err)
		}
		var b bytes.Buffer
		if _, err := Bundle(t.Context(), snap, base, &b); err != nil {
			t.Fatalf("iter %d Bundle: %v", i, err)
		}
		bundlePath := filepath.Join(t.TempDir(), fmt.Sprintf("sync-%d.bundle", i))
		if err := os.WriteFile(bundlePath, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		changed, timings, err := ApplyWithTimings(t.Context(), wsGit, bundlePath, snap.Commit, base, nil)
		if err != nil {
			t.Fatalf("iter %d ApplyWithTimings: %v", i, err)
		}
		if changed != 1 {
			t.Fatalf("iter %d FilesChanged = %d, want 1", i, changed)
		}
		if timings.Compact > 0 {
			compacted = true
			_, nonProm := countPackFiles(filepath.Join(ws, ".git"))
			if nonProm > 1 {
				t.Fatalf("iter %d nonPromisorPacks = %d after compaction, want <= 1 (total=%d)", i, nonProm, timings.PacksAfter)
			}
		}
	}
	if !compacted {
		t.Fatalf("expected packfile compaction to trigger within 5 syncs (threshold=%d)", CompactPackThreshold)
	}
	// Compaction must expire reflogs and remove empty .git/logs/HEAD so
	// subsequent sync checkouts do not recreate/append sync reflog entries.
	headLogAfter, _ := os.ReadFile(headLogPath)
	if len(headLogAfter) != 0 {
		t.Fatalf(".git/logs/HEAD has %d bytes after compaction+sync (was %d), want 0:\n%s", len(headLogAfter), len(headLogBefore), headLogAfter)
	}
	// Base commit must remain pinned and usable for subsequent offline bundles.
	if got := git(t, ws, "rev-parse", "--verify", "--quiet", BaseRef); got != base {
		t.Fatalf("%s = %q, want %s", BaseRef, got, base)
	}
	write(t, filepath.Join(agent, "a.txt"), "after-gc\n")
	snap, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("post-gc Snapshot: %v", err)
	}
	var b bytes.Buffer
	if _, err := Bundle(t.Context(), snap, base, &b); err != nil {
		t.Fatalf("post-gc Bundle: %v", err)
	}
	bundlePath := filepath.Join(t.TempDir(), "post-gc.bundle")
	if err := os.WriteFile(bundlePath, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ApplyWithTimings(t.Context(), wsGit, bundlePath, snap.Commit, base, nil); err != nil {
		t.Fatalf("post-gc ApplyWithTimings on offline partial clone failed: %v", err)
	}
	// A second compaction cycle with BaseRef already pinned and no non-empty
	// reflogs must also consolidate cleanly without touching origin.
	var compactedAgain bool
	for i := 1; i <= 5; i++ {
		write(t, filepath.Join(agent, "a.txt"), fmt.Sprintf("iter2-%d\n", i))
		snap2, err := Snapshot(t.Context(), agent)
		if err != nil {
			t.Fatalf("iter2 %d Snapshot: %v", i, err)
		}
		var b2 bytes.Buffer
		if _, err := Bundle(t.Context(), snap2, base, &b2); err != nil {
			t.Fatalf("iter2 %d Bundle: %v", i, err)
		}
		bp := filepath.Join(t.TempDir(), fmt.Sprintf("sync2-%d.bundle", i))
		if err := os.WriteFile(bp, b2.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		_, timings2, err := ApplyWithTimings(t.Context(), wsGit, bp, snap2.Commit, base, nil)
		if err != nil {
			t.Fatalf("iter2 %d ApplyWithTimings: %v", i, err)
		}
		if timings2.Compact > 0 {
			compactedAgain = true
			_, nonProm := countPackFiles(filepath.Join(ws, ".git"))
			if nonProm > 1 {
				t.Fatalf("iter2 %d nonPromisorPacks = %d, want <= 1 (total=%d)", i, nonProm, timings2.PacksAfter)
			}
		}
	}
	if !compactedAgain {
		t.Fatalf("expected second packfile compaction cycle to trigger (threshold=%d)", CompactPackThreshold)
	}
}

func TestApplyCompactsAccumulatedPacksOnFullClone(t *testing.T) {
	prevThreshold := CompactPackThreshold
	CompactPackThreshold = 4
	t.Cleanup(func() { CompactPackThreshold = prevThreshold })

	origin := filepath.Join(t.TempDir(), "origin.git")
	git(t, "", "init", "--bare", "-q", "-b", "main", origin)
	seed := t.TempDir()
	git(t, "", "clone", "-q", origin, seed)
	write(t, filepath.Join(seed, "a.txt"), "v1\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "base")
	base := git(t, seed, "rev-parse", "HEAD")
	git(t, seed, "push", "-q", "origin", "main")

	agent := t.TempDir()
	git(t, "", "clone", "-q", origin, agent)
	ws := t.TempDir()
	git(t, "", "clone", "-q", "file://"+origin, ws)
	wsGit := Git{Dir: ws, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}

	var compacted bool
	for i := 1; i <= 5; i++ {
		write(t, filepath.Join(agent, "a.txt"), fmt.Sprintf("full-%d\n", i))
		snap, err := Snapshot(t.Context(), agent)
		if err != nil {
			t.Fatalf("iter %d Snapshot: %v", i, err)
		}
		var b bytes.Buffer
		if _, err := Bundle(t.Context(), snap, base, &b); err != nil {
			t.Fatalf("iter %d Bundle: %v", i, err)
		}
		bp := filepath.Join(t.TempDir(), fmt.Sprintf("full-%d.bundle", i))
		if err := os.WriteFile(bp, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		_, timings, err := ApplyWithTimings(t.Context(), wsGit, bp, snap.Commit, base, nil)
		if err != nil {
			t.Fatalf("iter %d ApplyWithTimings: %v", i, err)
		}
		if timings.Compact > 0 {
			compacted = true
			if timings.PacksAfter != 1 {
				t.Fatalf("iter %d PacksAfter = %d, want 1 on full clone", i, timings.PacksAfter)
			}
		}
	}
	if !compacted {
		t.Fatalf("expected full-clone pack compaction to trigger (threshold=%d)", CompactPackThreshold)
	}
}

func TestReadHEAD(t *testing.T) {
	oid := strings.Repeat("a", 40)
	oid2 := strings.Repeat("b", 40)
	oid3 := strings.Repeat("c", 40)

	// 1. Directory .git with detached HEAD.
	dirRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dirRepo, ".git", "HEAD"), oid+"\n")
	if got := readHEAD(dirRepo); got != oid {
		t.Fatalf("dir .git detached HEAD = %q, want %q", got, oid)
	}

	// 2. Submodule gitdir file pointing to relative modules path.
	parent := t.TempDir()
	modDir := filepath.Join(parent, ".git", "modules", "sub")
	subDir := filepath.Join(parent, "sub")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(subDir, ".git"), "gitdir: ../.git/modules/sub\n")
	write(t, filepath.Join(modDir, "HEAD"), oid+"\n")
	if got := readHEAD(subDir); got != oid {
		t.Fatalf("gitdir file detached HEAD = %q, want %q", got, oid)
	}

	// 3. Symbolic ref resolved via loose ref file.
	write(t, filepath.Join(modDir, "HEAD"), "ref: refs/heads/main\n")
	if err := os.MkdirAll(filepath.Join(modDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(modDir, "refs", "heads", "main"), oid2+"\n")
	if got := readHEAD(subDir); got != oid2 {
		t.Fatalf("loose symbolic HEAD = %q, want %q", got, oid2)
	}

	// 4. Symbolic ref resolved via packed-refs when loose ref is absent.
	if err := os.Remove(filepath.Join(modDir, "refs", "heads", "main")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(modDir, "packed-refs"), "# pack-refs with: peeled fully-peeled sorted\n"+oid3+" refs/heads/main\n^"+oid+"\n")
	if got := readHEAD(subDir); got != oid3 {
		t.Fatalf("packed symbolic HEAD = %q, want %q", got, oid3)
	}

	// 5. Linked worktree layout using commondir.
	wtGitDir := filepath.Join(parent, ".git", "worktrees", "wt1")
	wtDir := filepath.Join(parent, "wt1")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(parent, ".git", "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(wtDir, ".git"), "gitdir: ../.git/worktrees/wt1\n")
	write(t, filepath.Join(wtGitDir, "commondir"), "../..\n")
	write(t, filepath.Join(wtGitDir, "HEAD"), "ref: refs/heads/topic\n")
	write(t, filepath.Join(parent, ".git", "refs", "heads", "topic"), oid+"\n")
	if got := readHEAD(wtDir); got != oid {
		t.Fatalf("worktree commondir HEAD = %q, want %q", got, oid)
	}

	// 6. Unborn ref or invalid traversal ref returns "" so caller falls back to git rev-parse.
	write(t, filepath.Join(modDir, "HEAD"), "ref: refs/heads/unborn\n")
	if got := readHEAD(subDir); got != "" {
		t.Fatalf("unborn symbolic HEAD = %q, want empty", got)
	}
	write(t, filepath.Join(modDir, "HEAD"), "ref: refs/../../HEAD\n")
	if got := readHEAD(subDir); got != "" {
		t.Fatalf("traversal symbolic HEAD = %q, want empty", got)
	}
}

func TestBundleForSyncWithHave(t *testing.T) {
	origin := filepath.Join(t.TempDir(), "origin.git")
	git(t, "", "init", "--bare", "-q", "-b", "main", origin)
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

	seed := t.TempDir()
	git(t, "", "clone", "-q", origin, seed)
	write(t, filepath.Join(seed, "a.txt"), "v1\n")
	write(t, filepath.Join(seed, "old.txt"), "ancestor-only\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "initial")
	ancestor := git(t, seed, "rev-parse", "HEAD")

	write(t, filepath.Join(seed, "a.txt"), "v2\n")
	if err := os.Remove(filepath.Join(seed, "old.txt")); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-q", "-m", "base")
	base := git(t, seed, "rev-parse", "HEAD")
	git(t, seed, "push", "-q", "origin", "main")

	agent := t.TempDir()
	git(t, "", "clone", "-q", origin, agent)
	ws := t.TempDir()
	git(t, "", "clone", "-q", "--filter=blob:none", "file://"+origin, ws)
	// Sever origin so any promisor fetch during Apply fails hard.
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}
	wsGit := Git{Dir: ws, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}

	// Deterministic incompressible 256 KiB payload to verify Sync #2 omits it.
	big := make([]byte, 256<<10)
	var state uint64 = 0x9e3779b97f4a7c15
	for i := range big {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		big[i] = byte(state)
	}

	syncApply := func(label, baseCommit, haveCommit string) (BundleResult, int) {
		t.Helper()
		snap, err := Snapshot(t.Context(), agent)
		if err != nil {
			t.Fatalf("%s Snapshot: %v", label, err)
		}
		var buf bytes.Buffer
		br, err := BundleForSyncWithHave(t.Context(), snap, baseCommit, haveCommit, &buf)
		if err != nil {
			t.Fatalf("%s BundleForSyncWithHave: %v", label, err)
		}
		bundlePath := filepath.Join(t.TempDir(), label+".bundle")
		if err := os.WriteFile(bundlePath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Apply(t.Context(), wsGit, bundlePath, br.Commit, baseCommit, nil); err != nil {
			t.Fatalf("%s Apply on offline partial clone: %v", label, err)
		}
		return br, buf.Len()
	}

	readStr := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// 1. Sync #1: large uncommitted file + edit relative to base.
	if err := os.WriteFile(filepath.Join(agent, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agent, "a.txt"), "dirty-1\n")
	br1, size1 := syncApply("sync1", base, base)
	if !br1.HasAnchor {
		t.Fatalf("sync1 HasAnchor = false, want true")
	}
	if size1 < 200<<10 {
		t.Fatalf("sync1 bundle size = %d, want >= 200 KiB for incompressible payload", size1)
	}

	// 2. Sync #2: tiny 1-line edit while big.bin stays unchanged in the worktree.
	// Bundling with have=br1.Commit must omit big.bin (>30x smaller).
	write(t, filepath.Join(agent, "a.txt"), "dirty-2\n")
	br2, size2 := syncApply("sync2", base, br1.Commit)
	if !br2.HasAnchor {
		t.Fatalf("sync2 HasAnchor = false, want true")
	}
	if size2 > 8<<10 {
		t.Fatalf("sync2 bundle size = %d (sync1=%d), want <= 8 KiB when only a.txt changed", size2, size1)
	}
	if got := readStr(filepath.Join(ws, "a.txt")); got != "dirty-2\n" {
		t.Fatalf("ws a.txt = %q, want dirty-2\\n", got)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "big.bin")); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("ws big.bin mismatch (err=%v, len=%d)", err, len(got))
	}

	// 3. Sync #3: clean revert back to clean HEAD (also test strict ancestor
	// interesting==0 path by bundling Commit=base directly against have=br2.Commit).
	if err := os.Remove(filepath.Join(agent, "big.bin")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agent, "a.txt"), "v2\n")
	var revertBuf bytes.Buffer
	baseTree := git(t, agent, "rev-parse", base+"^{tree}")
	br3, err := BundleForSyncWithHave(t.Context(), Snap{Root: agent, Commit: base, Tree: baseTree}, base, br2.Commit, &revertBuf)
	if err != nil {
		t.Fatalf("sync3-revert BundleForSyncWithHave: %v", err)
	}
	revertPath := filepath.Join(t.TempDir(), "sync3-revert.bundle")
	if err := os.WriteFile(revertPath, revertBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(t.Context(), wsGit, revertPath, br3.Commit, base, nil); err != nil {
		t.Fatalf("sync3-revert Apply on offline partial clone: %v", err)
	}
	if !br3.HasAnchor || br3.Commit != base {
		t.Fatalf("sync3-revert = %+v, want HasAnchor=true Commit=%s", br3, base)
	}
	if got := readStr(filepath.Join(ws, "a.txt")); got != "v2\n" {
		t.Fatalf("ws a.txt after revert = %q, want v2\\n", got)
	}

	// 4. Sync #4: commit on a branch + dirty edit, then switch to older ancestor
	// whose blob (old.txt) is missing from the partial clone.
	write(t, filepath.Join(agent, "a.txt"), "branch-1\n")
	git(t, agent, "add", "a.txt")
	git(t, agent, "commit", "-q", "-m", "branch commit")
	write(t, filepath.Join(agent, "a.txt"), "branch-dirty\n")
	br4, _ := syncApply("sync4-branch", base, br3.Commit)

	git(t, agent, "checkout", "-q", "--detach", "--force", ancestor)
	br5, _ := syncApply("sync5-ancestor", base, br4.Commit)
	if !br5.HasAnchor {
		t.Fatalf("sync5-ancestor HasAnchor = false, want true")
	}
	if got := readStr(filepath.Join(ws, "old.txt")); got != "ancestor-only\n" {
		t.Fatalf("ws old.txt = %q, want ancestor-only\\n", got)
	}

	// 5. Orphan workspace (unknown base commit): Sync #1 sends big.bin, Sync #2
	// with have=orphan1.Commit sends only the tiny delta.
	unknownBase := strings.Repeat("b", 40)
	if err := os.WriteFile(filepath.Join(agent, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agent, "a.txt"), "orphan-1\n")
	brOrphan1, orphanSize1 := syncApply("orphan1", unknownBase, "")
	if brOrphan1.HasAnchor {
		t.Fatalf("orphan1 HasAnchor = true, want false")
	}
	if orphanSize1 < 200<<10 {
		t.Fatalf("orphan1 bundle size = %d, want >= 200 KiB", orphanSize1)
	}
	write(t, filepath.Join(agent, "a.txt"), "orphan-2\n")
	brOrphan2, orphanSize2 := syncApply("orphan2", unknownBase, brOrphan1.Commit)
	if brOrphan2.HasAnchor {
		t.Fatalf("orphan2 HasAnchor = true, want false")
	}
	if orphanSize2 > 8<<10 {
		t.Fatalf("orphan2 bundle size = %d (orphan1=%d), want <= 8 KiB", orphanSize2, orphanSize1)
	}
	if got := readStr(filepath.Join(ws, "a.txt")); got != "orphan-2\n" {
		t.Fatalf("ws a.txt after orphan2 = %q, want orphan-2\\n", got)
	}
}

// Regression test: in a blobless partial clone (--filter=blob:none), hasCommit
// must stay strictly local (--no-lazy-fetch) and never silently lazy-fetch a
// missing commit from origin.
func TestHasCommitDoesNotLazyFetchInPartialClone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	work := filepath.Join(root, "work")
	partial := filepath.Join(root, "partial")

	git(t, root, "init", "--bare", origin)
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

	git(t, root, "clone", origin, work)
	git(t, work, "config", "user.name", "t")
	git(t, work, "config", "user.email", "t@t")
	write(t, filepath.Join(work, "a.txt"), "one\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "one")
	c1 := git(t, work, "rev-parse", "HEAD")
	git(t, work, "push", "-q", "origin", "HEAD:refs/heads/main")

	git(t, root, "clone", "--filter=blob:none", "--no-checkout", "file://"+origin, partial)
	pg := Git{Dir: partial}

	if ok, err := hasCommit(t.Context(), pg, c1); err != nil || !ok {
		t.Fatalf("hasCommit(c1) = (%v, %v), want (true, nil)", ok, err)
	}

	// Push a second commit to origin after the partial clone was created.
	write(t, filepath.Join(work, "a.txt"), "two\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "two")
	c2 := git(t, work, "rev-parse", "HEAD")
	git(t, work, "push", "-q", "origin", "HEAD:refs/heads/main")

	if ok, err := hasCommit(t.Context(), pg, c2); err != nil || ok {
		t.Fatalf("hasCommit(c2) = (%v, %v), want (false, nil) (must not lazy-fetch missing commit from promisor remote)", ok, err)
	}
	// Confirm c2 was not secretly fetched into partial's object store either.
	if _, err := pg.Run(t.Context(), "--no-lazy-fetch", "cat-file", "-e", c2+"^{commit}"); err == nil {
		t.Fatalf("c2 was fetched into partial clone by hasCommit")
	}

	// Now create a third commit c3 whose bundle has prerequisite c2 (which is
	// missing from partial, though reachable on origin). fetchBundleCommit must
	// fail fast without silently lazy-fetching c2 from origin.
	write(t, filepath.Join(work, "a.txt"), "three\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "three")
	c3 := git(t, work, "rev-parse", "HEAD")
	bundlePath := filepath.Join(root, "c2-to-c3.bundle")
	var buf bytes.Buffer
	if err := bundle(t.Context(), Git{Dir: work}, c3, c2, &buf); err != nil {
		t.Fatalf("bundle(c3, c2): %v", err)
	}
	if err := os.WriteFile(bundlePath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fetchBundleCommit(t.Context(), pg, bundlePath, c3); err == nil {
		t.Fatalf("fetchBundleCommit succeeded despite missing prerequisite c2 (lazy-fetched from promisor remote!)")
	}
	if _, err := pg.Run(t.Context(), "--no-lazy-fetch", "cat-file", "-e", c2+"^{commit}"); err == nil {
		t.Fatalf("c2 was lazy-fetched into partial clone by fetchBundleCommit")
	}
}

// Regression test: Apply counting changed files against base must not run
// rename detection over unmaterialized promisor blobs in a --filter=blob:none
// partial clone (which fails under --no-lazy-fetch when a file from base whose
// blob is not locally present is deleted and another file is added).
func TestApplyDiffCountOfflineWithUnmaterializedRenamedBlob(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	agent := filepath.Join(root, "agent")
	ws := filepath.Join(root, "ws")

	git(t, root, "init", "--bare", origin)
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

	git(t, root, "clone", origin, agent)
	git(t, agent, "config", "user.name", "t")
	git(t, agent, "config", "user.email", "t@t")
	content := strings.Repeat("rename-me-offline-line\n", 40)
	write(t, filepath.Join(agent, "old-name.txt"), content)
	git(t, agent, "add", ".")
	git(t, agent, "commit", "-q", "-m", "base")
	base := git(t, agent, "rev-parse", "HEAD")
	git(t, agent, "push", "-q", "origin", "HEAD:refs/heads/main")

	// Partial clone WITHOUT checking out base (so old-name.txt's blob is NOT
	// locally materialized), then point origin at a dead path so any lazy fetch
	// fails immediately.
	git(t, root, "clone", "--filter=blob:none", "--no-checkout", "file://"+origin, ws)
	git(t, ws, "remote", "set-url", "origin", "file://"+filepath.Join(root, "nonexistent.git"))

	// Agent renames old-name.txt -> new-name.txt with a small edit (high
	// similarity so git diff rename detection would try to read old-name.txt's
	// unmaterialized base blob, while new-name.txt has a distinct OID packed in
	// the sync bundle).
	if err := os.Remove(filepath.Join(agent, "old-name.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agent, "new-name.txt"), content+"edited-line\n")
	snap, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var buf bytes.Buffer
	if _, err := Bundle(t.Context(), snap, base, &buf); err != nil {
		t.Fatalf("Bundle: %v", err)
	}
	bundlePath := filepath.Join(root, "rename.bundle")
	if err := os.WriteFile(bundlePath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := Apply(t.Context(), Git{Dir: ws}, bundlePath, snap.Commit, base, nil)
	if err != nil {
		t.Fatalf("Apply failed on offline rename with unmaterialized base blob: %v", err)
	}
	if n != 2 {
		t.Fatalf("Apply changed files = %d, want 2 (old-name.txt deleted + new-name.txt added)", n)
	}
}

// Regression test: fetchSubPrerequisites in a --filter=blob:none partial-clone
// submodule must pass --filter=blob:none on git fetch so fetching a missing
// prerequisite commit does not download unfiltered historical blobs from origin.
func TestFetchSubPrerequisitesKeepsPartialCloneFiltered(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	agent := filepath.Join(root, "agent")
	ws := filepath.Join(root, "ws")

	git(t, root, "init", "--bare", origin)
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

	git(t, root, "clone", origin, agent)
	git(t, agent, "config", "user.name", "t")
	git(t, agent, "config", "user.email", "t@t")
	write(t, filepath.Join(agent, "a.txt"), "v1\n")
	git(t, agent, "add", ".")
	git(t, agent, "commit", "-q", "-m", "c1")
	git(t, agent, "push", "-q", "origin", "HEAD:refs/heads/main")

	// Partial clone at c1 before c2 exists.
	git(t, root, "clone", "--filter=blob:none", "--no-checkout", "file://"+origin, ws)

	// Push c2 with a new blob to origin, then create a bundle built on c2 -> c3.
	write(t, filepath.Join(agent, "big.bin"), strings.Repeat("historical-blob-payload\n", 200))
	git(t, agent, "add", ".")
	git(t, agent, "commit", "-q", "-m", "c2")
	c2 := git(t, agent, "rev-parse", "HEAD")
	bigBlob := git(t, agent, "rev-parse", c2+":big.bin")
	git(t, agent, "push", "-q", "origin", "HEAD:refs/heads/main")

	write(t, filepath.Join(agent, "a.txt"), "v3\n")
	snap, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var buf bytes.Buffer
	if _, err := Bundle(t.Context(), snap, c2, &buf); err != nil {
		t.Fatalf("Bundle: %v", err)
	}
	bundlePath := filepath.Join(root, "sub.bundle")
	if err := os.WriteFile(bundlePath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	wg := Git{Dir: ws}
	if err := fetchSubPrerequisites(t.Context(), wg, bundlePath); err != nil {
		t.Fatalf("fetchSubPrerequisites: %v", err)
	}
	if ok, err := hasCommit(t.Context(), wg, c2); err != nil || !ok {
		t.Fatalf("expected prerequisite commit %s to be fetched: (%v, %v)", c2, ok, err)
	}
	if _, err := wg.Run(t.Context(), "--no-lazy-fetch", "cat-file", "-e", bigBlob); err == nil {
		t.Fatalf("fetchSubPrerequisites downloaded unfiltered blob %s into partial-clone submodule", bigBlob)
	}
}

func TestReadBlobsBatchFramingAndErrors(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "config", "user.email", "t@t")
	want := []string{
		"",                       // empty blob
		"no-trailing-newline",    // no LF
		"line1\nline2\n",         // normal multi-line
		"bin\x00with\nnulls\xff", // binary + NUL + high bytes
	}
	names := []string{"empty", "nonl", "lines", "bin"}
	for i, name := range names {
		write(t, filepath.Join(dir, name), want[i])
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "blobs")

	g := Git{Dir: dir}
	oids := make([]string, len(names))
	for i, name := range names {
		oids[i] = git(t, dir, "rev-parse", "HEAD:"+name)
	}

	got, err := g.ReadBlobs(t.Context(), nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("ReadBlobs(nil) = %q, %v; want empty", got, err)
	}
	got, err = g.ReadBlobs(t.Context(), oids)
	if err != nil {
		t.Fatalf("ReadBlobs: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("ReadBlobs len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("blob[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Missing OID returns an error rather than silent empty content.
	if _, err := g.ReadBlobs(t.Context(), []string{strings.Repeat("0", 40)}); err == nil {
		t.Fatalf("ReadBlobs(missing) succeeded, want error")
	}
}

func TestSnapshotRefusesHiddenEditsWithSpacesAndUnicode(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "config", "user.email", "t@t")
	name := "dir with spaces/café file.txt"
	write(t, filepath.Join(dir, name), "hello\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "init")
	git(t, dir, "update-index", "--skip-worktree", name)

	_, err := Snapshot(t.Context(), dir)
	if err == nil {
		t.Fatalf("Snapshot succeeded with skip-worktree file, want refusal")
	}
	if !strings.Contains(err.Error(), filepath.FromSlash(name)) {
		t.Fatalf("error %q should include unquoted path %q", err.Error(), filepath.FromSlash(name))
	}
}

func TestFetchBundleCommitDirectIndexPackValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "config", "user.email", "t@t")
	write(t, filepath.Join(dir, "a.txt"), "v1\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "v1")
	c1 := git(t, dir, "rev-parse", "HEAD")

	g := Git{Dir: dir}
	tmp := t.TempDir()

	// 1. Not a git bundle.
	notBundle := filepath.Join(tmp, "not.bundle")
	write(t, notBundle, "hello world\n")
	if err := fetchBundleCommit(t.Context(), g, notBundle, c1); err == nil {
		t.Fatal("expected error for non-bundle file")
	}

	// 2. Valid header but missing SyncRef.
	noSyncRef := filepath.Join(tmp, "nosyncref.bundle")
	write(t, noSyncRef, "# v2 git bundle\n"+c1+" refs/heads/other\n\nPACK")
	if err := fetchBundleCommit(t.Context(), g, noSyncRef, c1); err == nil || !strings.Contains(err.Error(), SyncRef) {
		t.Fatalf("expected missing %s error, got %v", SyncRef, err)
	}

	// 3. Valid header with SyncRef but invalid packfile magic.
	badPack := filepath.Join(tmp, "badpack.bundle")
	write(t, badPack, "# v2 git bundle\n-"+c1+"\n"+c1+" "+SyncRef+"\n\nNOTAPACK")
	if err := fetchBundleCommit(t.Context(), g, badPack, c1); err == nil || !strings.Contains(err.Error(), "packfile") {
		t.Fatalf("expected invalid packfile error, got %v", err)
	}

	// 4. Prerequisite that is a blob (not a commit) must be rejected.
	blobOID := git(t, dir, "rev-parse", "HEAD:a.txt")
	blobPrereq := filepath.Join(tmp, "blobprereq.bundle")
	write(t, blobPrereq, "# v2 git bundle\n-"+blobOID+"\n"+c1+" "+SyncRef+"\n\nPACK")
	if err := fetchBundleCommit(t.Context(), g, blobPrereq, c1); err == nil || !strings.Contains(err.Error(), "prerequisite") {
		t.Fatalf("expected prerequisite error for blob OID, got %v", err)
	}

	// 5. Mismatched SyncRef OID must fail fast before running index-pack.
	wrongOID := strings.Repeat("a", 40)
	if strings.EqualFold(wrongOID, c1) {
		wrongOID = strings.Repeat("b", 40)
	}
	wrongBundle := filepath.Join(tmp, "wrongoid.bundle")
	write(t, wrongBundle, "# v2 git bundle\n"+wrongOID+" "+SyncRef+"\n\nNOTAPACK")
	if err := fetchBundleCommit(t.Context(), g, wrongBundle, c1); err == nil || !strings.Contains(err.Error(), "carries commit") {
		t.Fatalf("expected fast commit mismatch error before pack check, got %v", err)
	}
}

func TestApplySkipsRedundantForksOnNonSubmoduleRepo(t *testing.T) {
	t.Parallel()
	agent, base := agentRepo(t)
	ws := t.TempDir()
	git(t, ws, "clone", "--quiet", agent, ".")
	git(t, ws, "checkout", "--quiet", "--detach", base)

	write(t, filepath.Join(agent, "main.rs"), "fn main() { println!(\"v2\"); }\n")
	snap, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := Bundle(t.Context(), snap, base, &buf); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(t.TempDir(), "sync.bundle")
	if err := os.WriteFile(bundlePath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls [][]string
	g := Git{
		Dir: ws,
		Command: func(ctx context.Context, dir string, args []string) (*exec.Cmd, error) {
			calls = append(calls, slices.Clone(args))
			c := exec.CommandContext(ctx, "git", args...)
			c.Dir = dir
			return c, nil
		},
	}

	changed, _, err := ApplyWithTimings(t.Context(), g, bundlePath, snap.Commit, base, nil)
	if err != nil {
		t.Fatalf("ApplyWithTimings: %v", err)
	}
	if changed != 1 {
		t.Fatalf("changed = %d, want 1", changed)
	}

	var sawCheckoutWorkers, sawUpdateRefPeel bool
	for _, args := range calls {
		if slices.Contains(args, "ls-files") {
			t.Errorf("unexpected ls-files fork on repo without submodules: %v", args)
		}
		if slices.Contains(args, "rev-parse") {
			t.Errorf("unexpected rev-parse fork on detached HEAD repo: %v", args)
		}
		if slices.Contains(args, "config") {
			t.Errorf("unexpected git config fork on normal repo: %v", args)
		}
		if slices.Contains(args, "cat-file") {
			t.Errorf("unexpected cat-file fork when prereq matches checked-out HEAD: %v", args)
		}
		if slices.Contains(args, "checkout.workers=0") {
			sawCheckoutWorkers = true
		}
		if slices.Contains(args, "update-ref") && slices.Contains(args, snap.Commit+"^{commit}") {
			sawUpdateRefPeel = true
		}
	}
	if !sawCheckoutWorkers {
		t.Errorf("expected checkout.workers=0 on git checkout, calls = %v", calls)
	}
	if !sawUpdateRefPeel {
		t.Errorf("expected combined update-ref with ^{commit} verification, calls = %v", calls)
	}

	// Applying with commit == base skips diff-tree completely.
	calls = nil
	var baseBuf bytes.Buffer
	if err := writeSelfContainedBundle(t.Context(), Git{Dir: agent}, base, snap.Commit, []string{base}, []string{base}, 0, nil, &baseBuf); err != nil {
		t.Fatal(err)
	}
	baseBundle := filepath.Join(t.TempDir(), "base.bundle")
	if err := os.WriteFile(baseBundle, baseBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, _, err = ApplyWithTimings(t.Context(), g, baseBundle, base, base, nil)
	if err != nil {
		t.Fatalf("ApplyWithTimings(base): %v", err)
	}
	if changed != 0 {
		t.Fatalf("changed = %d, want 0", changed)
	}
	for _, args := range calls {
		if slices.Contains(args, "diff-tree") {
			t.Errorf("unexpected diff-tree fork when commit == base: %v", args)
		}
	}

	// First sync on a fresh clone whose HEAD is a symbolic ref (ref: refs/heads/main)
	// must also resolve prevHead without spawning git rev-parse.
	symWS := t.TempDir()
	git(t, symWS, "clone", "--quiet", agent, ".")
	calls = nil
	symG := Git{
		Dir: symWS,
		Command: func(ctx context.Context, dir string, args []string) (*exec.Cmd, error) {
			calls = append(calls, slices.Clone(args))
			c := exec.CommandContext(ctx, "git", args...)
			c.Dir = dir
			return c, nil
		},
	}
	changed, _, err = ApplyWithTimings(t.Context(), symG, bundlePath, snap.Commit, base, nil)
	if err != nil {
		t.Fatalf("ApplyWithTimings(symbolic HEAD): %v", err)
	}
	if changed != 1 {
		t.Fatalf("symbolic HEAD changed = %d, want 1", changed)
	}
	for _, args := range calls {
		if slices.Contains(args, "rev-parse") {
			t.Errorf("unexpected rev-parse fork on symbolic HEAD repo: %v", args)
		}
	}
}

func TestAnchorCommitAndSnapshotPureGoFastPaths(t *testing.T) {
	remote := t.TempDir()
	git(t, remote, "init", "--bare", "-b", "main")

	work := t.TempDir()
	git(t, work, "clone", "--quiet", remote, ".")
	git(t, work, "config", "user.email", "t@t")
	git(t, work, "config", "user.name", "t")
	write(t, filepath.Join(work, "sub", "a.txt"), "one\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "init")
	git(t, work, "push", "-q", "-u", "origin", "main")
	mainSHA := strings.TrimSpace(git(t, work, "rev-parse", "HEAD"))

	// Fast path: HEAD == origin/main (loose refs).
	anchor, ts := AnchorCommit(t.Context(), work)
	if anchor != mainSHA || ts <= 0 {
		t.Fatalf("AnchorCommit(loose) = (%q, %d), want (%q, >0)", anchor, ts, mainSHA)
	}

	// Fast path after packing all refs into packed-refs.
	git(t, work, "pack-refs", "--all")
	anchor, ts = AnchorCommit(t.Context(), work)
	if anchor != mainSHA || ts <= 0 {
		t.Fatalf("AnchorCommit(packed) = (%q, %d), want (%q, >0)", anchor, ts, mainSHA)
	}

	// Linked worktree (commondir) on a branch ahead of origin/main must still
	// return merge-base(HEAD, origin/main) == mainSHA.
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, work, "worktree", "add", "-q", "-b", "feat", wt)
	write(t, filepath.Join(wt, "sub", "b.txt"), "two\n")
	git(t, wt, "add", ".")
	git(t, wt, "commit", "-q", "-m", "feat")
	anchor, ts = AnchorCommit(t.Context(), wt)
	if anchor != mainSHA || ts <= 0 {
		t.Fatalf("AnchorCommit(worktree feat) = (%q, %d), want (%q, >0)", anchor, ts, mainSHA)
	}

	// Snapshot from root, subdir, symlinked root, and linked worktree all
	// produce canonical Snap.Root and valid Snapshot/BundleForSyncWithHave.
	wantRoot := strings.TrimSpace(git(t, work, "rev-parse", "--show-toplevel"))
	snapRoot, err := Snapshot(t.Context(), work)
	if err != nil {
		t.Fatalf("Snapshot(root): %v", err)
	}
	if snapRoot.Root != wantRoot || snapRoot.Head != mainSHA {
		t.Fatalf("Snapshot(root) = {Root:%q Head:%q}, want {%q %q}", snapRoot.Root, snapRoot.Head, wantRoot, mainSHA)
	}
	snapSub, err := Snapshot(t.Context(), filepath.Join(work, "sub"))
	if err != nil {
		t.Fatalf("Snapshot(subdir): %v", err)
	}
	if snapSub.Root != wantRoot || snapSub.Commit != snapRoot.Commit {
		t.Fatalf("Snapshot(subdir) = %+v, want same root/commit as %+v", snapSub, snapRoot)
	}
	link := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(work, link); err != nil {
		t.Fatal(err)
	}
	snapLink, err := Snapshot(t.Context(), link)
	if err != nil {
		t.Fatalf("Snapshot(symlink): %v", err)
	}
	if snapLink.Root != wantRoot || snapLink.Commit != snapRoot.Commit {
		t.Fatalf("Snapshot(symlink) = %+v, want same root/commit as %+v", snapLink, snapRoot)
	}

	// BundleForSyncWithHave when base == snap.Head takes the fast path cleanly.
	write(t, filepath.Join(work, "sub", "a.txt"), "edited\n")
	editedSnap, err := Snapshot(t.Context(), work)
	if err != nil {
		t.Fatalf("Snapshot(edited): %v", err)
	}
	var buf bytes.Buffer
	br, err := BundleForSyncWithHave(t.Context(), editedSnap, mainSHA, "", &buf)
	if err != nil {
		t.Fatalf("BundleForSyncWithHave(base == snap.Head): %v", err)
	}
	if !br.HasAnchor || br.Commit != editedSnap.Commit || buf.Len() == 0 {
		t.Fatalf("BundleForSyncWithHave = %+v (len=%d), want HasAnchor=true commit=%s", br, buf.Len(), editedSnap.Commit)
	}

	// Local-only repo without origin still anchors to HEAD.
	localOnly := t.TempDir()
	git(t, localOnly, "init", "-q", "-b", "main")
	git(t, localOnly, "config", "user.email", "t@t")
	git(t, localOnly, "config", "user.name", "t")
	write(t, filepath.Join(localOnly, "f.txt"), "hi\n")
	git(t, localOnly, "add", ".")
	git(t, localOnly, "commit", "-q", "-m", "local")
	localSHA := strings.TrimSpace(git(t, localOnly, "rev-parse", "HEAD"))
	anchor, ts = AnchorCommit(t.Context(), localOnly)
	if anchor != localSHA || ts <= 0 {
		t.Fatalf("AnchorCommit(local-only) = (%q, %d), want (%q, >0)", anchor, ts, localSHA)
	}
}

// Verify checkoutFetchedWithGitDir stays strictly offline (--no-lazy-fetch)
// even when origin is reachable: checking out a commit whose blob is missing
// from a --filter=blob:none partial clone must fail hard rather than silently
// fetching from the promisor remote. Also verify single-commit bundles
// (interesting == 1) skip `git rev-list --objects` while staying self-contained.
func TestCheckoutNeverLazyFetchesAndSingleCommitBundleSkipsRevListObjects(t *testing.T) {
	remote := t.TempDir()
	git(t, remote, "init", "--bare", "-b", "main")
	git(t, remote, "config", "uploadpack.allowFilter", "true")
	git(t, remote, "config", "uploadpack.allowAnySHA1InWant", "true")

	agent := t.TempDir()
	git(t, agent, "clone", "--quiet", remote, ".")
	git(t, agent, "config", "user.email", "t@t")
	git(t, agent, "config", "user.name", "t")
	write(t, filepath.Join(agent, "a.txt"), "old-content\n")
	git(t, agent, "add", ".")
	git(t, agent, "commit", "-q", "-m", "c1")
	c1 := strings.TrimSpace(git(t, agent, "rev-parse", "HEAD"))
	oldBlob := strings.TrimSpace(git(t, agent, "rev-parse", c1+":a.txt"))

	write(t, filepath.Join(agent, "a.txt"), "new-content\n")
	git(t, agent, "add", ".")
	git(t, agent, "commit", "-q", "-m", "c2")
	c2 := strings.TrimSpace(git(t, agent, "rev-parse", "HEAD"))
	git(t, agent, "push", "-q", "-u", "origin", "main")

	// Partial clone at c2 has c1's commit+tree locally, NOT c1's oldBlob; origin
	// stays live and reachable.
	ws := t.TempDir()
	git(t, ws, "clone", "--quiet", "--filter=blob:none", "file://"+remote, ".")
	wg := Git{Dir: ws}
	if _, err := wg.Run(t.Context(), "--no-lazy-fetch", "cat-file", "-e", oldBlob); err == nil {
		t.Fatalf("expected oldBlob %s to be unmaterialized in partial clone", oldBlob)
	}
	if err := checkoutFetchedWithGitDir(t.Context(), wg, resolveGitDir(ws), c1); err == nil {
		t.Fatalf("checkoutFetchedWithGitDir(c1) succeeded by lazy-fetching from live promisor origin")
	}
	if _, err := wg.Run(t.Context(), "--no-lazy-fetch", "cat-file", "-e", oldBlob); err == nil {
		t.Fatalf("checkoutFetchedWithGitDir materialized promisor blob %s from origin", oldBlob)
	}

	// Single-commit bundle (interesting == 1) on top of base must skip
	// `git rev-list --objects` yet remain self-contained offline on a partial clone.
	write(t, filepath.Join(agent, "a.txt"), "edited-after-c2\n")
	write(t, filepath.Join(agent, "b.txt"), "brand-new\n")
	snap, err := Snapshot(t.Context(), agent)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var calls [][]string
	ag := Git{
		Dir: snap.Root,
		Command: func(ctx context.Context, dir string, args []string) (*exec.Cmd, error) {
			calls = append(calls, slices.Clone(args))
			c := exec.CommandContext(ctx, "git", args...)
			c.Dir = dir
			return c, nil
		},
	}
	var bundleBuf bytes.Buffer
	if err := bundleWithHave(t.Context(), ag, snap.Commit, c2, "", nil, &bundleBuf); err != nil {
		t.Fatalf("bundleWithHave: %v", err)
	}
	for _, args := range calls {
		if slices.Contains(args, "--objects") {
			t.Errorf("unexpected rev-list --objects fork for single-commit bundle: %v", args)
		}
	}

	// Sever origin on ws and verify the single-commit bundle applies cleanly offline.
	git(t, ws, "remote", "set-url", "origin", "/nonexistent-origin")
	bundlePath := filepath.Join(t.TempDir(), "single.bundle")
	if err := os.WriteFile(bundlePath, bundleBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, _, err := ApplyWithTimings(t.Context(), wg, bundlePath, snap.Commit, c2, nil)
	if err != nil {
		t.Fatalf("ApplyWithTimings(single-commit bundle offline): %v", err)
	}
	if changed != 2 {
		t.Fatalf("changed = %d, want 2", changed)
	}
	gotA, _ := os.ReadFile(filepath.Join(ws, "a.txt"))
	gotB, _ := os.ReadFile(filepath.Join(ws, "b.txt"))
	if string(gotA) != "edited-after-c2\n" || string(gotB) != "brand-new\n" {
		t.Fatalf("applied files = (%q, %q), want (edited-after-c2, brand-new)", gotA, gotB)
	}
}

func TestUpdateSubmodulesScopesToMismatchedAndUsesFastGitFlags(t *testing.T) {
	t.Parallel()
	// Build two top-level submodules (sub-a, sub-b) and one nested submodule (sub-a/nested).
	nestedOrigin := origin(t, map[string]string{"n.txt": "n1\n"})
	subAOrigin := origin(t, map[string]string{"a.txt": "a1\n"})
	subBOrigin := origin(t, map[string]string{"b.txt": "b1\n"})
	appOrigin := origin(t, map[string]string{"root.txt": "r1\n"})
	for _, repo := range []string{nestedOrigin, subAOrigin, subBOrigin, appOrigin} {
		subGit(t, repo, "config", "uploadpack.allowFilter", "true")
	}
	addSubmodule(t, subAOrigin, "file://"+nestedOrigin, "nested")
	addSubmodule(t, appOrigin, "file://"+subAOrigin, "sub-a")
	addSubmodule(t, appOrigin, "file://"+subBOrigin, "sub-b")

	ws := t.TempDir()
	subGit(t, ws, "clone", "--quiet", "--recurse-submodules", "file://"+appOrigin, ".")

	// Commit a second revision (plus an unrelated tag) to sub-b and advance app's gitlink for sub-b only.
	write(t, filepath.Join(subBOrigin, "b.txt"), "b2\n")
	subGit(t, subBOrigin, "add", "b.txt")
	subGit(t, subBOrigin, "commit", "-q", "-m", "b2")
	subGit(t, subBOrigin, "tag", "v-unrelated-tag")
	subBCommit2 := strings.TrimSpace(subGit(t, subBOrigin, "rev-parse", "HEAD"))

	subGit(t, filepath.Join(appOrigin, "sub-b"), "fetch", "-q", "origin")
	subGit(t, filepath.Join(appOrigin, "sub-b"), "checkout", "-q", "--detach", subBCommit2)
	subGit(t, appOrigin, "add", "sub-b")
	subGit(t, appOrigin, "commit", "-q", "-m", "bump sub-b")

	// Pull only the parent commit in ws (--no-recurse-submodules so Git's default
	// on-demand submodule fetch does not pre-fetch sub-b or its tags before our test).
	subGit(t, ws, "fetch", "-q", "--no-recurse-submodules", "origin")
	subGit(t, ws, "checkout", "-q", "--detach", "origin/HEAD")

	// Dirty tracked files in BOTH sub-a (clean gitlink) and sub-b (mismatched gitlink).
	// updateInitializedSubmodule updates sub-b directly via targeted --no-tags fetch +
	// update-index --refresh + checkout --detach --force without running `git submodule
	// update` or touching sibling sub-a.
	write(t, filepath.Join(ws, "sub-a", "a.txt"), "local-untouched-in-sub-a\n")
	write(t, filepath.Join(ws, "sub-b", "b.txt"), "dirty-blocks-checkout\n")

	type gitCall struct {
		dir  string
		args []string
	}
	var calls []gitCall
	g := Git{
		Dir: ws,
		Command: func(ctx context.Context, dir string, args []string) (*exec.Cmd, error) {
			calls = append(calls, gitCall{dir: dir, args: slices.Clone(args)})
			c := exec.CommandContext(ctx, "git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
			c.Dir = dir
			return c, nil
		},
	}

	if err := updateSubmodules(t.Context(), g); err != nil {
		t.Fatalf("updateSubmodules: %v", err)
	}

	// sub-b moved to subBCommit2 with b2 without pulling unrelated tags; sub-a was untouched.
	if got := strings.TrimSpace(git(t, filepath.Join(ws, "sub-b"), "rev-parse", "HEAD")); got != subBCommit2 {
		t.Fatalf("sub-b HEAD = %s, want %s", got, subBCommit2)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "sub-b", "b.txt")); string(got) != "b2\n" {
		t.Fatalf("sub-b/b.txt = %q, want b2", got)
	}
	if tags := strings.TrimSpace(git(t, filepath.Join(ws, "sub-b"), "tag", "-l")); tags != "" {
		t.Fatalf("sub-b fetched unrelated tags: %q", tags)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "sub-a", "a.txt")); string(got) != "local-untouched-in-sub-a\n" {
		t.Fatalf("sub-a/a.txt was overwritten: %q", got)
	}

	var sawNoTagsFetch, sawDirectCheckout, sawScopedLsFiles bool
	subBDir := filepath.Join(ws, "sub-b")
	for _, call := range calls {
		if slices.Contains(call.args, "ls-files") {
			if !slices.Contains(call.args, "--") {
				t.Errorf("inspectSubmodules ran unscoped full-index ls-files: %v", call.args)
			} else {
				sawScopedLsFiles = true
			}
		}
		if slices.Contains(call.args, "submodule") && slices.Contains(call.args, "update") {
			t.Errorf("initialized submodule update should not invoke git submodule update: %v", call.args)
		}
		if call.dir == subBDir && slices.Contains(call.args, "fetch") && slices.Contains(call.args, "--no-tags") {
			sawNoTagsFetch = true
		}
		if call.dir == subBDir && slices.Contains(call.args, "checkout") &&
			slices.Contains(call.args, "core.fsync=none") &&
			slices.Contains(call.args, "core.logAllRefUpdates=false") &&
			slices.Contains(call.args, "checkout.workers=0") {
			sawDirectCheckout = true
		}
	}
	if !sawNoTagsFetch || !sawDirectCheckout || !sawScopedLsFiles {
		t.Fatalf("expected direct --no-tags fetch + fast checkout + scoped ls-files, calls=%v", calls)
	}

	// Advance sub-a itself (NOT sub-a/nested) while sub-a/nested has a local modification:
	// direct update of sub-a must NOT run `--recursive --force` over unchanged sub-a/nested.
	write(t, filepath.Join(subAOrigin, "a.txt"), "a2\n")
	subGit(t, subAOrigin, "add", "a.txt")
	subGit(t, subAOrigin, "commit", "-q", "-m", "a2")
	subACommit2 := strings.TrimSpace(subGit(t, subAOrigin, "rev-parse", "HEAD"))
	subGit(t, filepath.Join(appOrigin, "sub-a"), "fetch", "-q", "origin")
	subGit(t, filepath.Join(appOrigin, "sub-a"), "checkout", "-q", "--detach", subACommit2)
	subGit(t, appOrigin, "add", "sub-a")
	subGit(t, appOrigin, "commit", "-q", "-m", "bump sub-a")
	subGit(t, ws, "fetch", "-q", "--no-recurse-submodules", "origin")
	subGit(t, ws, "checkout", "-q", "--detach", "origin/HEAD")
	write(t, filepath.Join(ws, "sub-a", "nested", "n.txt"), "untouched-nested\n")

	calls = nil
	if err := updateSubmodules(t.Context(), g); err != nil {
		t.Fatalf("updateSubmodules (parent bump with clean nested): %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "sub-a", "a.txt")); string(got) != "a2\n" {
		t.Fatalf("sub-a/a.txt = %q, want a2", got)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "sub-a", "nested", "n.txt")); string(got) != "untouched-nested\n" {
		t.Fatalf("unchanged nested submodule was force-overwritten when parent bumped: %q", got)
	}
	for _, call := range calls {
		if slices.Contains(call.args, "--recursive") {
			t.Errorf("unexpected --recursive submodule update when parent bumped: %v", call.args)
		}
	}

	// Now remove the nested submodule (sub-a/nested) so it is uninitialized while sub-a
	// matches parent's index: updateSubmodules must repair sub-a/nested inside sub-a
	// via scoped non-recursive `git submodule update --init` without touching ws root.
	write(t, filepath.Join(ws, "sub-a", "a.txt"), "local-untouched-in-sub-a\n")
	if err := os.RemoveAll(filepath.Join(ws, "sub-a", "nested")); err != nil {
		t.Fatal(err)
	}
	calls = nil
	if err := updateSubmodules(t.Context(), g); err != nil {
		t.Fatalf("updateSubmodules (nested uninitialized): %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "sub-a", "nested", "n.txt")); string(got) != "n1\n" {
		t.Fatalf("sub-a/nested/n.txt = %q, want n1", got)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "sub-a", "a.txt")); string(got) != "local-untouched-in-sub-a\n" {
		t.Fatalf("sub-a/a.txt was overwritten on nested update: %q", got)
	}
	for _, call := range calls {
		if slices.Contains(call.args, "submodule") && call.dir == ws {
			t.Errorf("unexpected root-level submodule update when only nested submodule mismatched: %v", call.args)
		}
		if slices.Contains(call.args, "submodule") && slices.Contains(call.args, "update") {
			if !slices.Contains(call.args, "core.fsync=none") ||
				!slices.Contains(call.args, "core.logAllRefUpdates=false") ||
				!slices.Contains(call.args, "checkout.workers=0") {
				t.Errorf("uninitialized submodule update missing fast git flags: %v", call.args)
			}
		}
	}
}

// Regression test for #19280: on a --filter=blob:none partial clone,
// `git repack -a -d` passes --exclude-promisor-objects which stops tree walks
// at promisor trees and silently deletes non-promisor blobs reachable beneath
// them (such as BaseRef blobs when HEAD modified those files). Geometric repack
// must preserve those blobs while still consolidating non-promisor sync packs.
func TestCompactRepoPacksPreservesNonPromisorBlobsUnderPromisorTree(t *testing.T) {
	origin := t.TempDir()
	git(t, origin, "init", "--bare", "-q", "-b", "main")
	git(t, origin, "config", "uploadpack.allowfilter", "true")

	work := t.TempDir()
	git(t, "", "clone", "-q", origin, work)
	write(t, filepath.Join(work, "sub", "ci.yml"), "ci-v1\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "c1")
	c1 := git(t, work, "rev-parse", "HEAD")
	ciV1 := git(t, work, "rev-parse", "HEAD:sub/ci.yml")

	write(t, filepath.Join(work, "sub", "ci.yml"), "ci-v2\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "c2")
	git(t, work, "push", "-q", "origin", "main")

	ws := t.TempDir()
	git(t, "", "clone", "-q", "--filter=blob:none", "file://"+origin, ws)
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}
	wsGit := Git{Dir: ws, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}

	// Deliver c1's ci.yml blob in one non-promisor pack and an extra blob in a
	// second non-promisor pack while HEAD stays at c2 (so ciV1 is NOT in
	// .git/index, its parent tree `sub` lives in a .promisor pack, and compaction
	// actually consolidates >=2 non-promisor packs down to 1).
	var packBuf bytes.Buffer
	if err := (Git{Dir: work}).run(t.Context(), strings.NewReader(ciV1+"\n"), &packBuf, "pack-objects", "--stdout", "--quiet"); err != nil {
		t.Fatalf("pack-objects: %v", err)
	}
	if err := wsGit.run(t.Context(), bytes.NewReader(packBuf.Bytes()), io.Discard, "--no-lazy-fetch", "index-pack", "--stdin"); err != nil {
		t.Fatalf("index-pack: %v", err)
	}
	extraBlob := git(t, work, "hash-object", "-w", "--stdin")
	var packBuf2 bytes.Buffer
	if err := (Git{Dir: work}).run(t.Context(), strings.NewReader(extraBlob+"\n"), &packBuf2, "pack-objects", "--stdout", "--quiet"); err != nil {
		t.Fatalf("pack-objects extra: %v", err)
	}
	if err := wsGit.run(t.Context(), bytes.NewReader(packBuf2.Bytes()), io.Discard, "--no-lazy-fetch", "index-pack", "--stdin"); err != nil {
		t.Fatalf("index-pack extra: %v", err)
	}
	if _, err := wsGit.Run(t.Context(), "--no-lazy-fetch", "cat-file", "-e", ciV1); err != nil {
		t.Fatalf("ciV1 missing before compaction: %v", err)
	}
	if _, nonProm := countPackFiles(filepath.Join(ws, ".git")); nonProm < 2 {
		t.Fatalf("nonPromisorPacks before compaction = %d, want >= 2", nonProm)
	}

	compactRepoPacks(t.Context(), wsGit, filepath.Join(ws, ".git"), c1)

	if _, nonProm := countPackFiles(filepath.Join(ws, ".git")); nonProm != 1 {
		t.Fatalf("nonPromisorPacks after compaction = %d, want 1", nonProm)
	}
	if _, err := wsGit.Run(t.Context(), "--no-lazy-fetch", "cat-file", "-e", ciV1); err != nil {
		t.Fatalf("compactRepoPacks deleted non-promisor blob %s reachable under promisor tree (#19280): %v", ciV1, err)
	}
}

// Regression test for #19280: when a partial-clone workspace is missing a blob
// or subtree referenced by the target commit's tree (e.g. inherited from an
// auto-captured base whose working tree differed from its AnchorCommit), Apply
// must fail BEFORE mutating the working tree with *MissingObjectsError naming
// the missing OIDs, and a follow-up BundleForSyncWithExtraObjects must hydrate
// both missing blobs and missing subtrees (with all descendants) offline.
func TestApplyDetectsMissingPromisorObjectsAndHydratesWithoutWedging(t *testing.T) {
	origin := t.TempDir()
	git(t, origin, "init", "--bare", "-q", "-b", "main")
	git(t, origin, "config", "uploadpack.allowfilter", "true")

	work := t.TempDir()
	git(t, "", "clone", "-q", origin, work)
	write(t, filepath.Join(work, ".github", "workflows", "ci.yml"), "ci-base\n")
	write(t, filepath.Join(work, "crates", "src", "lib.rs"), "pub fn base() {}\n")
	write(t, filepath.Join(work, "app.txt"), "v1\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "c1")
	c1 := git(t, work, "rev-parse", "HEAD")
	ciBlob := git(t, work, "rev-parse", "HEAD:.github/workflows/ci.yml")

	write(t, filepath.Join(work, ".github", "workflows", "ci.yml"), "ci-modified\n")
	write(t, filepath.Join(work, "crates", "src", "lib.rs"), "pub fn modified() {}\n")
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "c2")
	git(t, work, "push", "-q", "origin", "main")

	// Clone blobless at c2 so c1's ci.yml and crates/src/lib.rs blobs are NOT present locally.
	ws := t.TempDir()
	git(t, "", "clone", "-q", "--filter=blob:none", "file://"+origin, ws)
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}
	wsGit := Git{Dir: ws, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}
	prevHead := git(t, ws, "rev-parse", "HEAD")

	// Client builds a commit on top of c1 (modifying only app.txt), assuming workspace
	// has c1 materialized (as happens with an auto-captured base whose AnchorCommit=c1
	// while its disk was checked out at c2).
	git(t, work, "checkout", "-q", "--detach", c1)
	write(t, filepath.Join(work, "app.txt"), "v2-local\n")
	snap, err := Snapshot(t.Context(), work)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var b1 bytes.Buffer
	if _, err := BundleForSyncWithHave(t.Context(), snap, c1, c1, &b1); err != nil {
		t.Fatalf("BundleForSyncWithHave: %v", err)
	}
	bp1 := filepath.Join(t.TempDir(), "sync1.bundle")
	if err := os.WriteFile(bp1, b1.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	// First Apply must detect the missing promisor blobs BEFORE mutating the working tree.
	_, _, err = ApplyWithTimings(t.Context(), wsGit, bp1, snap.Commit, c1, nil)
	var me *MissingObjectsError
	if !errors.As(err, &me) {
		t.Fatalf("first Apply err = %v, want *MissingObjectsError", err)
	}
	var ae *ApplyError
	if errors.As(err, &ae) {
		t.Fatalf("first Apply returned *ApplyError (mutated=%v), want unmutated *MissingObjectsError", ae.Mutated)
	}
	if !slices.Contains(me.OIDs, ciBlob) {
		t.Fatalf("MissingObjectsError.OIDs = %v, want to include ci.yml blob %s", me.OIDs, ciBlob)
	}
	// Working tree and HEAD must remain untouched.
	if got := git(t, ws, "rev-parse", "HEAD"); got != prevHead {
		t.Fatalf("HEAD mutated on MissingObjectsError: got %s, want %s", got, prevHead)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "app.txt")); string(got) != "v1\n" {
		t.Fatalf("app.txt mutated on MissingObjectsError: got %q, want %q", got, "v1\n")
	}

	// Second Sync hydrates the missing OIDs via BundleForSyncWithExtraObjects and succeeds offline.
	var b2 bytes.Buffer
	if _, err := BundleForSyncWithExtraObjects(t.Context(), snap, c1, c1, me.OIDs, &b2); err != nil {
		t.Fatalf("BundleForSyncWithExtraObjects: %v", err)
	}
	bp2 := filepath.Join(t.TempDir(), "sync2.bundle")
	if err := os.WriteFile(bp2, b2.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ApplyWithTimings(t.Context(), wsGit, bp2, snap.Commit, c1, nil); err != nil {
		t.Fatalf("hydrated ApplyWithTimings failed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, ".github", "workflows", "ci.yml")); string(got) != "ci-base\n" {
		t.Fatalf("ci.yml after hydration = %q, want ci-base", got)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "crates", "src", "lib.rs")); string(got) != "pub fn base() {}\n" {
		t.Fatalf("lib.rs after hydration = %q, want pub fn base() {}", got)
	}
	if got, _ := os.ReadFile(filepath.Join(ws, "app.txt")); string(got) != "v2-local\n" {
		t.Fatalf("app.txt after hydration = %q, want v2-local", got)
	}

	// Also verify missing subtree hydration (matching #19280 reply #19282 where a
	// tree object itself was missing from the workspace's ODB): delete the loose/packed
	// tree for crates/src by constructing a fresh partial clone with --filter=tree:0.
	origin2 := t.TempDir()
	git(t, origin2, "init", "--bare", "-q", "-b", "main")
	git(t, origin2, "config", "uploadpack.allowfilter", "true")
	work2 := t.TempDir()
	git(t, "", "clone", "-q", origin2, work2)
	write(t, filepath.Join(work2, "crates", "src", "nested", "mod.rs"), "pub fn nested() {}\n")
	write(t, filepath.Join(work2, "top.txt"), "t1\n")
	git(t, work2, "add", ".")
	git(t, work2, "commit", "-q", "-m", "c1")
	c1Tree := git(t, work2, "rev-parse", "HEAD")
	nestedTree := git(t, work2, "rev-parse", "HEAD:crates")

	write(t, filepath.Join(work2, "crates", "src", "nested", "mod.rs"), "pub fn nested2() {}\n")
	git(t, work2, "add", ".")
	git(t, work2, "commit", "-q", "-m", "c2")
	git(t, work2, "push", "-q", "origin", "main")

	ws2 := t.TempDir()
	git(t, "", "clone", "-q", "--filter=tree:0", "file://"+origin2, ws2)
	if err := os.RemoveAll(origin2); err != nil {
		t.Fatal(err)
	}
	ws2Git := Git{Dir: ws2, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}

	git(t, work2, "checkout", "-q", "--detach", c1Tree)
	write(t, filepath.Join(work2, "top.txt"), "t2-local\n")
	snap2, err := Snapshot(t.Context(), work2)
	if err != nil {
		t.Fatalf("Snapshot work2: %v", err)
	}
	var b3 bytes.Buffer
	if _, err := BundleForSyncWithHave(t.Context(), snap2, c1Tree, c1Tree, &b3); err != nil {
		t.Fatalf("BundleForSyncWithHave work2: %v", err)
	}
	bp3 := filepath.Join(t.TempDir(), "sync3.bundle")
	if err := os.WriteFile(bp3, b3.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	_, _, err = ApplyWithTimings(t.Context(), ws2Git, bp3, snap2.Commit, c1Tree, nil)
	var me2 *MissingObjectsError
	if !errors.As(err, &me2) {
		t.Fatalf("missing-tree Apply err = %v, want *MissingObjectsError", err)
	}
	if !slices.Contains(me2.OIDs, nestedTree) {
		t.Fatalf("MissingObjectsError.OIDs = %v, want missing subtree %s", me2.OIDs, nestedTree)
	}

	// Single hydration round trip must expand the missing subtree into all descendant
	// trees and blobs so Apply succeeds offline on the very next attempt.
	var b4 bytes.Buffer
	if _, err := BundleForSyncWithExtraObjects(t.Context(), snap2, c1Tree, c1Tree, me2.OIDs, &b4); err != nil {
		t.Fatalf("BundleForSyncWithExtraObjects work2: %v", err)
	}
	bp4 := filepath.Join(t.TempDir(), "sync4.bundle")
	if err := os.WriteFile(bp4, b4.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ApplyWithTimings(t.Context(), ws2Git, bp4, snap2.Commit, c1Tree, nil); err != nil {
		t.Fatalf("hydrated subtree ApplyWithTimings failed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(ws2, "crates", "src", "nested", "mod.rs")); string(got) != "pub fn nested() {}\n" {
		t.Fatalf("nested/mod.rs after hydration = %q, want pub fn nested() {}", got)
	}
	if got, _ := os.ReadFile(filepath.Join(ws2, "top.txt")); string(got) != "t2-local\n" {
		t.Fatalf("top.txt after hydration = %q, want t2-local", got)
	}

	// Also verify a dirty working-tree file whose blob is unchanged between
	// HEAD and the target commit is caught by missingCheckoutObjects when its
	// blob is missing from the local ODB (e.g. partial clone where a build
	// modified a file on disk after its blob was omitted).
	origin3 := t.TempDir()
	git(t, origin3, "init", "--bare", "-q", "-b", "main")
	git(t, origin3, "config", "uploadpack.allowfilter", "true")
	work3 := t.TempDir()
	git(t, "", "clone", "-q", origin3, work3)
	write(t, filepath.Join(work3, "keep.txt"), "keep-v1\n")
	write(t, filepath.Join(work3, "edit.txt"), "edit-v1\n")
	git(t, work3, "add", ".")
	git(t, work3, "commit", "-q", "-m", "c1")
	c1Dirty := git(t, work3, "rev-parse", "HEAD")
	keepBlob := git(t, work3, "rev-parse", "HEAD:keep.txt")
	git(t, work3, "push", "-q", "origin", "main")

	ws3 := t.TempDir()
	git(t, "", "clone", "-q", "--filter=blob:none", "--no-checkout", "file://"+origin3, ws3)
	if err := os.RemoveAll(origin3); err != nil {
		t.Fatal(err)
	}
	// Populate working tree files and index from work3 without copying keepBlob
	// into ws3's ODB, then dirty keep.txt on disk.
	git(t, ws3, "--no-lazy-fetch", "read-tree", c1Dirty)
	write(t, filepath.Join(ws3, "keep.txt"), "dirty-by-build\n")
	write(t, filepath.Join(ws3, "edit.txt"), "edit-v1\n")
	ws3Git := Git{Dir: ws3, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}

	write(t, filepath.Join(work3, "edit.txt"), "edit-v2\n")
	snap3, err := Snapshot(t.Context(), work3)
	if err != nil {
		t.Fatalf("Snapshot work3: %v", err)
	}
	var b5 bytes.Buffer
	if _, err := BundleForSyncWithHave(t.Context(), snap3, c1Dirty, c1Dirty, &b5); err != nil {
		t.Fatalf("BundleForSyncWithHave work3: %v", err)
	}
	bp5 := filepath.Join(t.TempDir(), "sync5.bundle")
	if err := os.WriteFile(bp5, b5.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = ApplyWithTimings(t.Context(), ws3Git, bp5, snap3.Commit, c1Dirty, nil)
	var me3 *MissingObjectsError
	if !errors.As(err, &me3) {
		t.Fatalf("dirty-file Apply err = %v, want *MissingObjectsError", err)
	}
	if !slices.Contains(me3.OIDs, keepBlob) {
		t.Fatalf("dirty-file MissingObjectsError.OIDs = %v, want keep.txt blob %s", me3.OIDs, keepBlob)
	}
}

func TestIsPromisorOriginFromGitDir(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		cfg      string
		wantProm bool
		wantOK   bool
	}{
		{
			name:     "normal clone",
			cfg:      "[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = https://example.com/repo.git\n",
			wantProm: false,
			wantOK:   true,
		},
		{
			name:     "promisor true with comment and mixed case",
			cfg:      "[REMOTE \"origin\"]\n\tPromisor = true # partial clone\n\tpartialclonefilter = blob:none\n",
			wantProm: true,
			wantOK:   true,
		},
		{
			name:     "bare boolean key means true",
			cfg:      "[remote \"origin\"]\n\tpromisor\n",
			wantProm: true,
			wantOK:   true,
		},
		{
			name:     "last value wins",
			cfg:      "[remote \"origin\"]\n\tpromisor = true\n\tpromisor = false\n",
			wantProm: false,
			wantOK:   true,
		},
		{
			name:     "other remote ignored",
			cfg:      "[remote \"upstream\"]\n\tpromisor = true\n[remote \"origin\"]\n\turl = https://example.com/repo.git\n",
			wantProm: false,
			wantOK:   true,
		},
		{
			name:     "include forces fallback",
			cfg:      "[include]\n\tpath = extra.cfg\n[remote \"origin\"]\n\turl = https://example.com/repo.git\n",
			wantProm: false,
			wantOK:   false,
		},
		{
			name:     "includeIf forces fallback",
			cfg:      "[includeIf \"gitdir:/tmp/\"]\n\tpath = extra.cfg\n",
			wantProm: false,
			wantOK:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotProm, gotOK := parsePromisorOriginConfig([]byte(tc.cfg))
			if gotProm != tc.wantProm || gotOK != tc.wantOK {
				t.Fatalf("parsePromisorOriginConfig = (%v, %v), want (%v, %v)", gotProm, gotOK, tc.wantProm, tc.wantOK)
			}
		})
	}

	// Verify fast path does not spawn git even when safe.directory is injected via GIT_CONFIG_KEY_0.
	dir := t.TempDir()
	git(t, dir, "init", "--quiet")
	gitDir := resolveGitDir(dir)
	var forks int
	g := Git{
		Dir: dir,
		Env: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*"},
		Command: func(ctx context.Context, d string, args []string) (*exec.Cmd, error) {
			forks++
			c := exec.CommandContext(ctx, "git", args...)
			c.Dir = d
			return c, nil
		},
	}
	if isPromisorOriginFromGitDir(t.Context(), g, gitDir) {
		t.Fatal("expected false for normal repo")
	}
	if forks != 0 {
		t.Fatalf("expected 0 git forks on fast path, got %d", forks)
	}

	// Verify promisor override via GIT_CONFIG_KEY_* triggers fallback to git config.
	gOverride := g
	gOverride.Env = []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=remote.origin.promisor",
		"GIT_CONFIG_VALUE_0=true",
	}
	if !isPromisorOriginFromGitDir(t.Context(), gOverride, gitDir) {
		t.Fatal("expected true when GIT_CONFIG_KEY_0 sets remote.origin.promisor=true")
	}
	if forks != 1 {
		t.Fatalf("expected 1 git fork on env override fallback, got %d", forks)
	}
}

func TestCompactRepoPacksIfMultiple(t *testing.T) {
	t.Run("non-git and single-pack repos skip without spawning git", func(t *testing.T) {
		var forks int
		countingGit := func(dir string) Git {
			return Git{
				Dir: dir,
				Command: func(ctx context.Context, d string, args []string) (*exec.Cmd, error) {
					forks++
					c := exec.CommandContext(ctx, "git", args...)
					c.Dir = d
					return c, nil
				},
			}
		}

		// Non-git directory.
		if before, after, compacted := CompactRepoPacksIfMultiple(t.Context(), countingGit(t.TempDir())); compacted || before != 0 || after != 0 {
			t.Fatalf("non-git dir = (%d, %d, %v), want (0, 0, false)", before, after, compacted)
		}
		if forks != 0 {
			t.Fatalf("non-git dir spawned git %d times, want 0", forks)
		}

		// Fresh repo with 0 packs and then 1 pack.
		repo := t.TempDir()
		git(t, repo, "init", "-q", "-b", "main")
		write(t, filepath.Join(repo, "a.txt"), "one\n")
		git(t, repo, "add", ".")
		git(t, repo, "commit", "-q", "-m", "one")
		if before, after, compacted := CompactRepoPacksIfMultiple(t.Context(), countingGit(repo)); compacted || before != 0 || after != 0 {
			t.Fatalf("0-pack repo = (%d, %d, %v), want (0, 0, false)", before, after, compacted)
		}
		git(t, repo, "repack", "-a", "-d", "-q")
		if before, after, compacted := CompactRepoPacksIfMultiple(t.Context(), countingGit(repo)); compacted || before != 1 || after != 1 {
			t.Fatalf("1-pack repo = (%d, %d, %v), want (1, 1, false)", before, after, compacted)
		}
		if forks != 0 {
			t.Fatalf("0/1-pack repo spawned git %d times, want 0", forks)
		}
	})

	t.Run("partial clone compacts multiple non-promisor packs offline", func(t *testing.T) {
		origin := filepath.Join(t.TempDir(), "origin.git")
		git(t, "", "init", "--bare", "-q", "-b", "main", origin)
		git(t, origin, "config", "uploadpack.allowFilter", "true")
		git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")

		seed := t.TempDir()
		git(t, "", "clone", "-q", origin, seed)
		write(t, filepath.Join(seed, "a.txt"), "v1\n")
		git(t, seed, "add", ".")
		git(t, seed, "commit", "-q", "-m", "base")
		base := git(t, seed, "rev-parse", "HEAD")
		git(t, seed, "push", "-q", "origin", "main")

		agent := t.TempDir()
		git(t, "", "clone", "-q", origin, agent)
		ws := t.TempDir()
		git(t, "", "clone", "-q", "--filter=blob:none", "file://"+origin, ws)
		// Disconnect origin so any lazy fetch fails hard.
		if err := os.RemoveAll(origin); err != nil {
			t.Fatal(err)
		}

		wsGit := Git{Dir: ws, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}
		// Run 3 syncs — well below CompactPackThreshold (16) so Apply leaves
		// multiple non-promisor packs behind, matching a workspace captured
		// before threshold.
		var lastCommit string
		syncIter := func(i int) {
			t.Helper()
			write(t, filepath.Join(agent, "a.txt"), fmt.Sprintf("iter-%d\n", i))
			snap, err := Snapshot(t.Context(), agent)
			if err != nil {
				t.Fatalf("iter %d Snapshot: %v", i, err)
			}
			var b bytes.Buffer
			if _, err := Bundle(t.Context(), snap, base, &b); err != nil {
				t.Fatalf("iter %d Bundle: %v", i, err)
			}
			bundlePath := filepath.Join(t.TempDir(), fmt.Sprintf("sync-%d.bundle", i))
			if err := os.WriteFile(bundlePath, b.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(t.Context(), wsGit, bundlePath, snap.Commit, base, nil); err != nil {
				t.Fatalf("iter %d Apply: %v", i, err)
			}
			lastCommit = snap.Commit
		}
		for i := 1; i <= 3; i++ {
			syncIter(i)
		}

		totalBefore, nonPromBefore := countPackFiles(filepath.Join(ws, ".git"))
		if nonPromBefore < 3 {
			t.Fatalf("precondition failed: nonPromBefore = %d (total=%d), want >= 3", nonPromBefore, totalBefore)
		}

		before, after, compacted := CompactRepoPacksIfMultiple(t.Context(), wsGit)
		if !compacted {
			t.Fatalf("CompactRepoPacksIfMultiple compacted=false (before=%d after=%d), want true", before, after)
		}
		if before != totalBefore || after >= before {
			t.Fatalf("CompactRepoPacksIfMultiple = (%d, %d), want (%d, <%d)", before, after, totalBefore, totalBefore)
		}
		totalAfter, nonPromAfter := countPackFiles(filepath.Join(ws, ".git"))
		if nonPromAfter != 1 {
			t.Fatalf("nonPromAfter = %d (total=%d), want 1", nonPromAfter, totalAfter)
		}
		if totalAfter <= nonPromAfter {
			t.Fatalf("promisor packs disappeared: total=%d nonProm=%d", totalAfter, nonPromAfter)
		}
		if got := git(t, ws, "rev-parse", "--verify", "--quiet", "HEAD"); got != lastCommit {
			t.Fatalf("HEAD = %q, want %s", got, lastCommit)
		}
		if got := git(t, ws, "rev-parse", "--verify", "--quiet", base+"^{commit}"); got != base {
			t.Fatalf("base commit = %q, want %s", got, base)
		}
		// Calling again must be a no-op.
		if _, _, compacted2 := CompactRepoPacksIfMultiple(t.Context(), wsGit); compacted2 {
			t.Fatal("second CompactRepoPacksIfMultiple compacted=true, want false")
		}
		// A follow-up offline sync against base must still succeed cleanly.
		syncIter(4)
		if got, err := os.ReadFile(filepath.Join(ws, "a.txt")); err != nil || string(got) != "iter-4\n" {
			t.Fatalf("a.txt after post-compaction sync = %q (err=%v), want %q", got, err, "iter-4\n")
		}
	})

	t.Run("full clone compacts multiple packs into one", func(t *testing.T) {
		origin := filepath.Join(t.TempDir(), "origin.git")
		git(t, "", "init", "--bare", "-q", "-b", "main", origin)
		seed := t.TempDir()
		git(t, "", "clone", "-q", origin, seed)
		write(t, filepath.Join(seed, "a.txt"), "base\n")
		git(t, seed, "add", ".")
		git(t, seed, "commit", "-q", "-m", "base")
		base := git(t, seed, "rev-parse", "HEAD")
		git(t, seed, "push", "-q", "origin", "main")

		agent := t.TempDir()
		git(t, "", "clone", "-q", origin, agent)
		ws := t.TempDir()
		git(t, "", "clone", "-q", origin, ws)
		wsGit := Git{Dir: ws, Env: append(slices.Clone(identity), "GIT_TERMINAL_PROMPT=0")}

		var lastCommit string
		syncIter := func(i int) {
			t.Helper()
			write(t, filepath.Join(agent, "a.txt"), fmt.Sprintf("full-%d\n", i))
			snap, err := Snapshot(t.Context(), agent)
			if err != nil {
				t.Fatalf("iter %d Snapshot: %v", i, err)
			}
			var b bytes.Buffer
			if _, err := Bundle(t.Context(), snap, base, &b); err != nil {
				t.Fatalf("iter %d Bundle: %v", i, err)
			}
			bundlePath := filepath.Join(t.TempDir(), fmt.Sprintf("full-%d.bundle", i))
			if err := os.WriteFile(bundlePath, b.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(t.Context(), wsGit, bundlePath, snap.Commit, base, nil); err != nil {
				t.Fatalf("iter %d Apply: %v", i, err)
			}
			lastCommit = snap.Commit
		}
		for i := 1; i <= 3; i++ {
			syncIter(i)
		}

		before, after, compacted := CompactRepoPacksIfMultiple(t.Context(), wsGit)
		if !compacted || before < 3 || after != 1 {
			t.Fatalf("CompactRepoPacksIfMultiple = (%d, %d, %v), want (>=3, 1, true)", before, after, compacted)
		}
		if got := git(t, ws, "rev-parse", "--verify", "--quiet", "HEAD"); got != lastCommit {
			t.Fatalf("HEAD = %q, want %s", got, lastCommit)
		}
		if got := git(t, ws, "rev-parse", "--verify", "--quiet", base+"^{commit}"); got != base {
			t.Fatalf("base commit = %q, want %s", got, base)
		}
		syncIter(4)
		if got, err := os.ReadFile(filepath.Join(ws, "a.txt")); err != nil || string(got) != "full-4\n" {
			t.Fatalf("a.txt after post-compaction sync = %q (err=%v), want %q", got, err, "full-4\n")
		}
	})
}

func TestGitmodulesPathsParsingAndPopulatedSubmodulesFastPath(t *testing.T) {
	t.Parallel()

	t.Run("parses standard and quoted entries and bails on ambiguous syntax", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if _, ok := gitmodulesPaths(dir); ok {
			t.Fatal("missing .gitmodules should return ok=false")
		}

		write(t, filepath.Join(dir, ".gitmodules"), "# comment\r\n[submodule \"a\"]\r\n\tpath = vendor/a/\r\n\turl = https://example.com/a.git\r\n[submodule \"b\"]\n\tpath = \"third_party/sub b\"\n[other]\n\tpath = ignored/dir\n")
		got, ok := gitmodulesPaths(dir)
		if !ok || !slices.Equal(got, []string{"vendor/a", "third_party/sub b"}) {
			t.Fatalf("gitmodulesPaths = (%v, %v), want ([vendor/a third_party/sub b], true)", got, ok)
		}

		for name, content := range map[string]string{
			"include":      "[include]\n\tpath = extra\n[submodule \"a\"]\n\tpath = a\n",
			"continuation": "[submodule \"a\"]\n\tpath = foo\\\nbar\n",
			"escape":       "[submodule \"a\"]\n\tpath = \"a\\\"b\"\n",
			"bad_header":   "[submodule \"a\"] path = a\n",
		} {
			d := t.TempDir()
			write(t, filepath.Join(d, ".gitmodules"), content)
			if p, ok := gitmodulesPaths(d); ok {
				t.Errorf("%s: gitmodulesPaths = (%v, true), want ok=false", name, p)
			}
		}
	})

	t.Run("populatedSubmodules avoids git when unpopulated and scopes ls-files when populated", func(t *testing.T) {
		t.Parallel()
		subOrigin := origin(t, map[string]string{"s.txt": "s1\n"})
		appOrigin := origin(t, map[string]string{"root.txt": "r1\n"})
		addSubmodule(t, appOrigin, "file://"+subOrigin, "vendor/sub")

		// Clone without --recurse-submodules: .gitmodules declares vendor/sub,
		// but vendor/sub/.git does not exist on disk.
		ws := t.TempDir()
		subGit(t, ws, "clone", "--quiet", "file://"+appOrigin, ".")

		var calls [][]string
		g := Git{
			Dir: ws,
			Command: func(ctx context.Context, dir string, args []string) (*exec.Cmd, error) {
				calls = append(calls, slices.Clone(args))
				c := exec.CommandContext(ctx, "git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
				c.Dir = dir
				return c, nil
			},
		}
		pop, err := populatedSubmodules(t.Context(), g)
		if err != nil || len(pop) != 0 {
			t.Fatalf("unpopulated populatedSubmodules = (%v, %v), want (nil, nil)", pop, err)
		}
		if len(calls) != 0 {
			t.Fatalf("unpopulated populatedSubmodules spawned git %d times (%v), want 0", len(calls), calls)
		}

		// Initialize the submodule and verify populatedSubmodules scopes ls-files.
		subGit(t, ws, "submodule", "update", "--init", "--quiet")
		pop, err = populatedSubmodules(t.Context(), g)
		if err != nil || !slices.Equal(pop, []string{"vendor/sub"}) {
			t.Fatalf("populatedSubmodules = (%v, %v), want ([vendor/sub], nil)", pop, err)
		}
		if len(calls) != 1 || !slices.Contains(calls[0], "--literal-pathspecs") || !slices.Contains(calls[0], "vendor/sub") {
			t.Fatalf("populatedSubmodules git calls = %v, want 1 scoped ls-files call for vendor/sub", calls)
		}
	})
}

// hasCommit, hasCommits, hasCommonAncestor, and submoduleNames must only report
// "missing / disjoint" when git itself cleanly says so — never when git fails
// to start, is killed, is canceled, or writes unexpected output (board #20048).
func TestHasCommitAndHelpersPropagateGitErrors(t *testing.T) {
	t.Parallel()
	dir, base := agentRepo(t)
	treeOID := git(t, dir, "rev-parse", base+"^{tree}")
	missingOID := strings.Repeat("a", 40)

	// Make an orphan commit in the same object store to test disjoint histories.
	orphan := git(t, dir, "commit-tree", treeOID, "-m", "orphan")

	realGit := Git{Dir: dir}

	t.Run("real git distinguishes present, missing, wrong type, and disjoint", func(t *testing.T) {
		t.Parallel()
		ok, err := hasCommit(t.Context(), realGit, base)
		if err != nil || !ok {
			t.Fatalf("hasCommit(base) = (%v, %v), want (true, nil)", ok, err)
		}
		ok, err = hasCommit(t.Context(), realGit, missingOID)
		if err != nil || ok {
			t.Fatalf("hasCommit(missing) = (%v, %v), want (false, nil)", ok, err)
		}
		ok, err = hasCommit(t.Context(), realGit, treeOID)
		if err != nil || ok {
			t.Fatalf("hasCommit(tree) = (%v, %v), want (false, nil)", ok, err)
		}
		ok, err = hasCommit(t.Context(), realGit, "not-a-sha")
		if err != nil || ok {
			t.Fatalf("hasCommit(invalid) = (%v, %v), want (false, nil)", ok, err)
		}

		got, err := hasCommits(t.Context(), realGit, base, missingOID, treeOID, "bad")
		if err != nil || !slices.Equal(got, []bool{true, false, false, false}) {
			t.Fatalf("hasCommits = (%v, %v), want ([true false false false], nil)", got, err)
		}

		anc, err := hasCommonAncestor(t.Context(), realGit, base, base)
		if err != nil || !anc {
			t.Fatalf("hasCommonAncestor(base, base) = (%v, %v), want (true, nil)", anc, err)
		}
		anc, err = hasCommonAncestor(t.Context(), realGit, base, orphan)
		if err != nil || anc {
			t.Fatalf("hasCommonAncestor(base, orphan) = (%v, %v), want (false, nil)", anc, err)
		}
		names, err := submoduleNames(t.Context(), realGit, base)
		if err != nil || len(names) != 0 {
			t.Fatalf("submoduleNames(no .gitmodules) = (%v, %v), want (empty, nil)", names, err)
		}
	})

	failingCases := []struct {
		name string
		make func(t *testing.T) (context.Context, Git)
	}{
		{
			name: "git fails to start (ENOENT)",
			make: func(t *testing.T) (context.Context, Git) {
				return t.Context(), Git{
					Dir: dir,
					Command: func(ctx context.Context, d string, _ []string) (*exec.Cmd, error) {
						c := exec.CommandContext(ctx, filepath.Join(t.TempDir(), "no-such-git"))
						c.Dir = d
						return c, nil
					},
				}
			},
		},
		{
			name: "git command factory error",
			make: func(t *testing.T) (context.Context, Git) {
				return t.Context(), Git{
					Dir: dir,
					Command: func(context.Context, string, []string) (*exec.Cmd, error) {
						return nil, errors.New("fork failed: resource temporarily unavailable")
					},
				}
			},
		},
		{
			name: "git exits 128",
			make: func(t *testing.T) (context.Context, Git) {
				return t.Context(), Git{
					Dir: dir,
					Command: func(ctx context.Context, d string, _ []string) (*exec.Cmd, error) {
						c := exec.CommandContext(ctx, "sh", "-c", "echo 'fatal: out of memory' >&2; exit 128")
						c.Dir = d
						return c, nil
					},
				}
			},
		},
		{
			name: "git killed by signal",
			make: func(t *testing.T) (context.Context, Git) {
				return t.Context(), Git{
					Dir: dir,
					Command: func(ctx context.Context, d string, _ []string) (*exec.Cmd, error) {
						c := exec.CommandContext(ctx, "sh", "-c", "kill -KILL $$")
						c.Dir = d
						return c, nil
					},
				}
			},
		},
		{
			name: "canceled context",
			make: func(t *testing.T) (context.Context, Git) {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx, realGit
			},
		},
	}

	for _, tc := range failingCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, g := tc.make(t)
			if ok, err := hasCommit(ctx, g, base); err == nil || ok {
				t.Errorf("hasCommit = (%v, %v), want (false, non-nil error)", ok, err)
			}
			if got, err := hasCommits(ctx, g, base, missingOID); err == nil || got != nil {
				t.Errorf("hasCommits = (%v, %v), want (nil, non-nil error)", got, err)
			}
			if ok, err := hasCommonAncestor(ctx, g, base, orphan); err == nil || ok {
				t.Errorf("hasCommonAncestor = (%v, %v), want (false, non-nil error)", ok, err)
			}
			if names, err := submoduleNames(ctx, g, base); err == nil || names != nil {
				t.Errorf("submoduleNames = (%v, %v), want (nil, non-nil error)", names, err)
			}
		})
	}

	t.Run("cat-file truncated or unexpected stdout errors", func(t *testing.T) {
		t.Parallel()
		truncGit := Git{
			Dir: dir,
			Command: func(ctx context.Context, d string, _ []string) (*exec.Cmd, error) {
				c := exec.CommandContext(ctx, "sh", "-c", "exit 0")
				c.Dir = d
				return c, nil
			},
		}
		if ok, err := hasCommit(t.Context(), truncGit, base); err == nil || ok {
			t.Errorf("truncated hasCommit = (%v, %v), want error", ok, err)
		}
		garbageGit := Git{
			Dir: dir,
			Command: func(ctx context.Context, d string, _ []string) (*exec.Cmd, error) {
				c := exec.CommandContext(ctx, "sh", "-c", "echo bogus-output")
				c.Dir = d
				return c, nil
			},
		}
		if ok, err := hasCommit(t.Context(), garbageGit, base); err == nil || ok {
			t.Errorf("unexpected stdout hasCommit = (%v, %v), want error", ok, err)
		}
	})

	t.Run("merge-base exit 1 with stderr errors instead of reporting disjoint", func(t *testing.T) {
		t.Parallel()
		errGit := Git{
			Dir: dir,
			Command: func(ctx context.Context, d string, _ []string) (*exec.Cmd, error) {
				c := exec.CommandContext(ctx, "sh", "-c", "echo 'error: corrupt pack' >&2; exit 1")
				c.Dir = d
				return c, nil
			},
		}
		if ok, err := hasCommonAncestor(t.Context(), errGit, base, orphan); err == nil || ok {
			t.Errorf("hasCommonAncestor(exit 1 + stderr) = (%v, %v), want error", ok, err)
		}
	})
}

// End-to-end Bundle and BundleForWorkspace must propagate a git failure (such
// as git unable to start or a canceled context) rather than turning it into
// SYNC_REFUSED ("does not have the workspace's base commit") or silently
// falling back to a tree-only commit (board #20048).
func TestBundlePropagatesGitFailureInsteadOfSyncRefused(t *testing.T) {
	dir, base := agentRepo(t)
	write(t, filepath.Join(dir, "main.go"), "package main\n// changed\n")
	snap, err := Snapshot(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	// Genuine missing base still produces SYNC_REFUSED.
	var buf bytes.Buffer
	_, err = Bundle(t.Context(), snap, strings.Repeat("b", 40), &buf)
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != api.CodeSyncRefused {
		t.Fatalf("Bundle(missing base) err = %v, want SYNC_REFUSED", err)
	}

	// Canceled context must NOT produce SYNC_REFUSED.
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	buf.Reset()
	_, err = Bundle(cctx, snap, base, &buf)
	if err == nil {
		t.Fatal("Bundle(canceled) succeeded, want error")
	}
	if errors.As(err, &apiErr) && apiErr.Code == api.CodeSyncRefused {
		t.Fatalf("Bundle(canceled) returned SYNC_REFUSED (%v), want git/cancel error", err)
	}

	// Unstartable git (empty PATH) must NOT produce SYNC_REFUSED or a tree-only bundle.
	t.Setenv("PATH", t.TempDir())
	buf.Reset()
	_, err = Bundle(t.Context(), snap, base, &buf)
	if err == nil {
		t.Fatal("Bundle(unstartable git) succeeded, want error")
	}
	if errors.As(err, &apiErr) && apiErr.Code == api.CodeSyncRefused {
		t.Fatalf("Bundle(unstartable git) returned SYNC_REFUSED (%v), want exec error", err)
	}
	buf.Reset()
	if _, err := BundleForSyncWithHave(t.Context(), snap, base, "", &buf); err == nil {
		t.Fatal("BundleForSyncWithHave(unstartable git) succeeded, want error")
	}
}
