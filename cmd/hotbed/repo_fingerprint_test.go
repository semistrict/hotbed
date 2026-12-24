package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
)

func TestFingerprintFromPaths(t *testing.T) {
	t.Parallel()
	fp := fingerprintFromPaths("tree123", []string{
		".gitignore",
		"Cargo.toml",
		"README.md",
		"cf-controller/package.json",
		"fuzz/build.sh",
		"src/deep/nested/File.BLOOD",
		"src/deep/nested/types.d.ts",
	})
	if fp == nil {
		t.Fatal("fingerprintFromPaths returned nil")
	}
	if fp.Tree != "tree123" {
		t.Errorf("Tree = %q, want tree123", fp.Tree)
	}
	// Bare dotfiles (.gitignore) are excluded from extensions; deep files still contribute extensions.
	if want := []string{".blood", ".json", ".md", ".sh", ".toml", ".ts"}; !slices.Equal(fp.Extensions, want) {
		t.Errorf("Extensions = %v, want %v", fp.Extensions, want)
	}
	if want := []string{"cf-controller", "fuzz", "src"}; !slices.Equal(fp.Dirs, want) {
		t.Errorf("Dirs = %v, want %v", fp.Dirs, want)
	}
	// Only depth <= 2 paths go into Files; depth 3+ paths are omitted.
	if want := []string{".gitignore", "Cargo.toml", "README.md", "cf-controller/package.json", "fuzz/build.sh"}; !slices.Equal(fp.Files, want) {
		t.Errorf("Files = %v, want %v", fp.Files, want)
	}
}

func TestGitIndexPathNormalAndWorktree(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Normal repo (.git directory)
	normal := filepath.Join(dir, "normal")
	if err := os.MkdirAll(filepath.Join(normal, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, want := gitIndexPath(normal), filepath.Join(normal, ".git", "index"); got != want {
		t.Errorf("normal gitIndexPath = %q, want %q", got, want)
	}

	// Worktree (.git file with relative gitdir)
	wtRel := filepath.Join(dir, "wt-rel")
	if err := os.MkdirAll(wtRel, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtRel, ".git"), []byte("gitdir: ../normal/.git/worktrees/wt-rel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantRel := filepath.Join(dir, "normal", ".git", "worktrees", "wt-rel", "index")
	if got := gitIndexPath(wtRel); got != wantRel {
		t.Errorf("relative worktree gitIndexPath = %q, want %q", got, wantRel)
	}

	// Worktree (.git file with absolute gitdir)
	wtAbs := filepath.Join(dir, "wt-abs")
	if err := os.MkdirAll(wtAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	absTarget := filepath.Join(dir, "abs-gitdir")
	if err := os.WriteFile(filepath.Join(wtAbs, ".git"), []byte("gitdir: "+absTarget+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := gitIndexPath(wtAbs), filepath.Join(absTarget, "index"); got != want {
		t.Errorf("absolute worktree gitIndexPath = %q, want %q", got, want)
	}
}

func TestCachedRepoFingerprintHitsAndInvalidates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := filepath.Join(t.TempDir(), "repo")
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := gitops.Git{Dir: repo}
	if _, err := g.Run(ctx, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-q", "-m", "init"); err != nil {
		t.Fatal(err)
	}

	calls := 0
	wrapped := func(ctx context.Context, root, knownTree string) (*pb.RepoFileFingerprint, error) {
		calls++
		return computeRepoFingerprint(ctx, root, knownTree)
	}

	// First call misses cache and computes via git.
	fp1 := cachedRepoFingerprintWith(ctx, cacheDir, repo, "", wrapped)
	if fp1 == nil || calls != 1 {
		t.Fatalf("first call = (%v, calls=%d), want non-nil with 1 compute", fp1, calls)
	}
	if !slices.Contains(fp1.Extensions, ".go") || !slices.Contains(fp1.Files, "go.mod") {
		t.Errorf("fp1 = %+v, want .go and go.mod", fp1)
	}

	// Second call hits local JSON cache with 0 git spawns.
	fp2 := cachedRepoFingerprintWith(ctx, cacheDir, repo, "", wrapped)
	if fp2 == nil || calls != 1 {
		t.Fatalf("second call = (%v, calls=%d), want cache hit (calls=1)", fp2, calls)
	}
	if !slices.Equal(fp2.Extensions, fp1.Extensions) || !slices.Equal(fp2.Files, fp1.Files) {
		t.Errorf("cached fp2 = %+v, want %+v", fp2, fp1)
	}

	// Adding and staging a .blood file changes .git/index, invalidating the cache.
	if err := os.WriteFile(filepath.Join(repo, "src", "demo.blood"), []byte("fn main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "src/demo.blood"); err != nil {
		t.Fatal(err)
	}
	fp3 := cachedRepoFingerprintWith(ctx, cacheDir, repo, "", wrapped)
	if fp3 == nil || calls != 2 {
		t.Fatalf("after staging new file = (%v, calls=%d), want recompute (calls=2)", fp3, calls)
	}
	if !slices.Contains(fp3.Extensions, ".blood") {
		t.Errorf("fp3.Extensions = %v, want .blood", fp3.Extensions)
	}
}
