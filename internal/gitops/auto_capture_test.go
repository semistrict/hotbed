package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBundleForSyncEmptyDirAndTreeOnlyPreservesMtimes(t *testing.T) {
	ctx := t.Context()

	// 1. Source repo with two files.
	src := t.TempDir()
	sg := Git{Dir: src, Env: []string{"GIT_CONFIG_GLOBAL=/dev/null"}}
	mustGit := func(g Git, args ...string) string {
		t.Helper()
		out, err := g.Run(ctx, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	mustGit(sg, "init", "-q", "-b", "main")
	mustGit(sg, "config", "user.name", "test")
	mustGit(sg, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(src, "keep.txt"), []byte("unchanged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "edit.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(sg, "add", ".")
	mustGit(sg, "commit", "-q", "-m", "initial")

	snap1, err := Snapshot(ctx, src)
	if err != nil {
		t.Fatalf("Snapshot 1: %v", err)
	}

	// 2. First sync into a brand-new, non-existent workspace directory (base == "").
	ws := filepath.Join(t.TempDir(), "fresh-repo")
	var b1 bytes.Buffer
	res1, err := BundleForSync(ctx, snap1, "", &b1)
	if err != nil {
		t.Fatalf("BundleForSync empty base: %v", err)
	}
	if res1.HasAnchor {
		t.Fatal("expected HasAnchor=false for empty base tree-only bundle")
	}
	f1 := filepath.Join(t.TempDir(), "b1.bundle")
	if err := os.WriteFile(f1, b1.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	wg := Git{Dir: ws, Env: []string{"GIT_CONFIG_GLOBAL=/dev/null"}}
	changed, err := Apply(ctx, wg, f1, res1.Commit, "", nil)
	if err != nil {
		t.Fatalf("Apply onto fresh dir: %v", err)
	}
	if changed != 2 {
		t.Fatalf("initial changed = %d, want 2", changed)
	}

	// Set an old mtime on both files so we can verify mtime preservation.
	oldTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	for _, name := range []string{"keep.txt", "edit.txt"} {
		if err := os.Chtimes(filepath.Join(ws, name), oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Edit one file in src and sync with an unknown base SHA (simulating a
	// workspace captured from a commit this checkout has not fetched).
	if err := os.WriteFile(filepath.Join(src, "edit.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := Snapshot(ctx, src)
	if err != nil {
		t.Fatalf("Snapshot 2: %v", err)
	}
	unknownBase := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var b2 bytes.Buffer
	res2, err := BundleForSync(ctx, snap2, unknownBase, &b2)
	if err != nil {
		t.Fatalf("BundleForSync unknown base: %v", err)
	}
	if res2.HasAnchor {
		t.Fatal("expected HasAnchor=false for unknown base tree-only bundle")
	}
	f2 := filepath.Join(t.TempDir(), "b2.bundle")
	if err := os.WriteFile(f2, b2.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	changed2, err := Apply(ctx, wg, f2, res2.Commit, unknownBase, nil)
	if err != nil {
		t.Fatalf("Apply tree-only over existing checkout: %v", err)
	}
	if changed2 != 1 {
		t.Fatalf("changed2 = %d, want 1", changed2)
	}

	keepInfo, err := os.Stat(filepath.Join(ws, "keep.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !keepInfo.ModTime().Equal(oldTime) {
		t.Fatalf("keep.txt mtime changed (%v -> %v); tree-only checkout must preserve unchanged mtimes", oldTime, keepInfo.ModTime())
	}
	editInfo, err := os.Stat(filepath.Join(ws, "edit.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !editInfo.ModTime().After(oldTime) {
		t.Fatalf("edit.txt mtime did not advance (%v)", editInfo.ModTime())
	}
	got, err := os.ReadFile(filepath.Join(ws, "edit.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v2\n" {
		t.Fatalf("edit.txt = %q, want v2", string(got))
	}
}

// TestBundleForSyncOrphanBaseAvoidsFullHistory verifies board #15815: when a
// warm base has an orphan "hotbed sync" commit that also exists in the caller's
// local object store, BundleForSync must NOT pack full repository history; it
// emits a compact diff-only tree commit parented on the orphan base.
func TestBundleForSyncOrphanBaseAvoidsFullHistory(t *testing.T) {
	ctx := t.Context()

	src := t.TempDir()
	sg := Git{Dir: src, Env: []string{"GIT_CONFIG_GLOBAL=/dev/null"}}
	mustGit := func(g Git, args ...string) string {
		t.Helper()
		out, err := g.Run(ctx, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	mustGit(sg, "init", "-q", "-b", "main")
	mustGit(sg, "config", "user.name", "test")
	mustGit(sg, "config", "user.email", "test@example.com")

	// Commit 1 adds a large incompressible-ish blob that is deleted in Commit 2.
	// If BundleForSync mistakenly shipped full history against an orphan base,
	// this historical blob would bloat the sync bundle.
	big := make([]byte, 256*1024)
	for i := range big {
		big[i] = byte((i*31 + i/257) & 0xff)
	}
	if err := os.WriteFile(filepath.Join(src, "old.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(sg, "add", ".")
	mustGit(sg, "commit", "-q", "-m", "historical big blob")

	if err := os.Remove(filepath.Join(src, "old.bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "keep.txt"), []byte("unchanged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "edit.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(sg, "add", "-A")
	mustGit(sg, "commit", "-q", "-m", "remove big blob")

	// First tree-only sync creates an orphan "hotbed sync" commit inside src's
	// .git/objects and applies it to ws (simulating a captured warm base).
	snap1, err := Snapshot(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	var b1 bytes.Buffer
	res1, err := BundleForSync(ctx, snap1, "", &b1)
	if err != nil {
		t.Fatalf("initial tree-only BundleForSync: %v", err)
	}
	ws := filepath.Join(t.TempDir(), "ws")
	f1 := filepath.Join(t.TempDir(), "b1.bundle")
	if err := os.WriteFile(f1, b1.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	wg := Git{Dir: ws, Env: []string{"GIT_CONFIG_GLOBAL=/dev/null"}}
	if _, err := Apply(ctx, wg, f1, res1.Commit, "", nil); err != nil {
		t.Fatalf("initial Apply: %v", err)
	}

	// Edit one tiny file and sync against the orphan base commit res1.Commit,
	// which IS present in src's local .git/objects.
	if err := os.WriteFile(filepath.Join(src, "edit.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := Snapshot(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	var b2 bytes.Buffer
	res2, err := BundleForSync(ctx, snap2, res1.Commit, &b2)
	if err != nil {
		t.Fatalf("BundleForSync against orphan base: %v", err)
	}
	if res2.HasAnchor {
		t.Fatal("expected HasAnchor=false when base is an orphan commit")
	}
	if b2.Len() > 16*1024 {
		t.Fatalf("bundle against orphan base = %d bytes, want compact diff (<16 KiB; must not ship historical 256 KiB blob)", b2.Len())
	}
	f2 := filepath.Join(t.TempDir(), "b2.bundle")
	if err := os.WriteFile(f2, b2.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := Apply(ctx, wg, f2, res2.Commit, res1.Commit, nil)
	if err != nil {
		t.Fatalf("Apply diff over orphan base: %v", err)
	}
	if changed != 1 {
		t.Fatalf("changed = %d, want 1", changed)
	}
	got, err := os.ReadFile(filepath.Join(ws, "edit.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v2\n" {
		t.Fatalf("edit.txt = %q, want v2", string(got))
	}
}

func TestAnchorCommitPrefersOriginMergeBase(t *testing.T) {
	ctx := t.Context()
	origin := t.TempDir()
	og := Git{Dir: origin, Env: []string{"GIT_CONFIG_GLOBAL=/dev/null"}}
	mustGit := func(g Git, args ...string) string {
		t.Helper()
		out, err := g.Run(ctx, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	mustGit(og, "init", "-q", "--bare", "-b", "main")

	work := t.TempDir()
	wg := Git{Dir: work, Env: []string{"GIT_CONFIG_GLOBAL=/dev/null"}}
	mustGit(wg, "init", "-q", "-b", "main")
	mustGit(wg, "config", "user.name", "test")
	mustGit(wg, "config", "user.email", "test@example.com")
	mustGit(wg, "remote", "add", "origin", origin)
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(wg, "add", ".")
	mustGit(wg, "commit", "-q", "-m", "main commit")
	mustGit(wg, "push", "-q", "-u", "origin", "main")
	mainSHA := mustGit(wg, "rev-parse", "HEAD")

	// Branch off main with a local unpushed commit.
	mustGit(wg, "checkout", "-q", "-b", "feat")
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(wg, "add", ".")
	mustGit(wg, "commit", "-q", "-m", "feature commit")

	got, ts := AnchorCommit(ctx, work)
	if got != mainSHA {
		t.Fatalf("AnchorCommit = %q, want origin/main merge-base %q", got, mainSHA)
	}
	if ts <= 0 {
		t.Fatalf("AnchorCommit timestamp = %d, want > 0", ts)
	}
}
