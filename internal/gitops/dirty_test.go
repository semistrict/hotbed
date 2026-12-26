package gitops

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorktreeDirtyAndSnapDirty(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	g := Git{Dir: dir}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		if _, err := g.Run(ctx, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "initial"); err != nil {
		t.Fatal(err)
	}

	if WorktreeDirty(ctx, dir) {
		t.Fatal("clean repo reported WorktreeDirty=true")
	}
	snap, err := Snapshot(ctx, dir)
	if err != nil {
		t.Fatalf("Snapshot(clean): %v", err)
	}
	if snap.Dirty() {
		t.Fatalf("clean Snapshot reported Dirty=true (head=%s commit=%s)", snap.Head, snap.Commit)
	}

	// Untracked non-ignored file makes the worktree dirty.
	untracked := filepath.Join(dir, "new.txt")
	if err := os.WriteFile(untracked, []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !WorktreeDirty(ctx, dir) {
		t.Fatal("repo with untracked file reported WorktreeDirty=false")
	}
	snap, err = Snapshot(ctx, dir)
	if err != nil {
		t.Fatalf("Snapshot(untracked): %v", err)
	}
	if !snap.Dirty() {
		t.Fatalf("untracked Snapshot reported Dirty=false (head=%s commit=%s)", snap.Head, snap.Commit)
	}
	if err := os.Remove(untracked); err != nil {
		t.Fatal(err)
	}

	// Modified tracked file makes the worktree dirty.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !WorktreeDirty(ctx, dir) {
		t.Fatal("repo with modified tracked file reported WorktreeDirty=false")
	}
	snap, err = Snapshot(ctx, dir)
	if err != nil {
		t.Fatalf("Snapshot(modified): %v", err)
	}
	if !snap.Dirty() {
		t.Fatalf("modified Snapshot reported Dirty=false (head=%s commit=%s)", snap.Head, snap.Commit)
	}
}
