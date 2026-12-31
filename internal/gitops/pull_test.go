package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
)

func TestCollectRepoChangesAndVerifyHead(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("node_modules/\ndist/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src/keep.ts"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src/mod.ts"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src/del.ts"), []byte("bye\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "--quiet", "-m", "base")

	head, err := (Git{Dir: dir}).Run(t.Context(), "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if actual, ok := VerifyHead(dir, head); !ok || actual != head {
		t.Fatalf("VerifyHead(match) = (%q, %v), want (%q, true)", actual, ok, head)
	}
	if actual, ok := VerifyHead(dir, "0000000000000000000000000000000000000000"); ok || actual != head {
		t.Fatalf("VerifyHead(mismatch) = (%q, %v), want (%q, false)", actual, ok, head)
	}

	// Mutate checkout: modify, add untracked, delete tracked, create ignored files.
	if err := os.WriteFile(filepath.Join(dir, "src/mod.ts"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src/gen.ts"), []byte("generated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "src/del.ts")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules/pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules/pkg/index.js"), []byte("ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist/out.js"), []byte("bundle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Unfiltered: excludes node_modules/ and dist/, includes mod, gen, del.
	got, err := CollectRepoChanges(t.Context(), Git{Dir: dir}, root, nil)
	if err != nil {
		t.Fatalf("CollectRepoChanges(all): %v", err)
	}
	if got.Head != head {
		t.Errorf("Head = %q, want %q", got.Head, head)
	}
	if !slices.Equal(got.ChangedPaths, []string{"src/gen.ts", "src/mod.ts"}) {
		t.Errorf("ChangedPaths = %v, want [src/gen.ts src/mod.ts]", got.ChangedPaths)
	}
	if !slices.Equal(got.DeletedPaths, []string{"src/del.ts"}) {
		t.Errorf("DeletedPaths = %v, want [src/del.ts]", got.DeletedPaths)
	}

	// Filtered to explicit gitignored file: pulls it cleanly.
	gotIgnored, err := CollectRepoChanges(t.Context(), Git{Dir: dir}, root, []string{"dist/out.js"})
	if err != nil {
		t.Fatalf("CollectRepoChanges(dist/out.js): %v", err)
	}
	if !slices.Equal(gotIgnored.ChangedPaths, []string{"dist/out.js"}) || len(gotIgnored.DeletedPaths) != 0 {
		t.Errorf("filtered ignored = %+v", gotIgnored)
	}

	// Missing explicit path returns CodeNotFound.
	if _, err := CollectRepoChanges(t.Context(), Git{Dir: dir}, root, []string{"src/nope.ts"}); api.CodeOf(err) != api.CodeNotFound {
		t.Errorf("missing explicit path err = %v, want NOT_FOUND", err)
	}

	// .git or .. rejected.
	for _, bad := range []string{".git/HEAD", "../escape"} {
		if _, err := CollectRepoChanges(t.Context(), Git{Dir: dir}, root, []string{bad}); api.CodeOf(err) != api.CodeInvalidArgs {
			t.Errorf("bad path %q err = %v, want INVALID_ARGS", bad, err)
		}
	}
}

func TestValidatePullPath(t *testing.T) {
	t.Parallel()
	for _, name := range []string{".git", "src/.GIT/config", "src/.GitModules", ".g\u200cit/HEAD", "a/../b", "/abs", "a//b", ".", ""} {
		if ValidatePullPath(name) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{".gitignore", ".github/workflows/test.yml", "a/b"} {
		if err := ValidatePullPath(name); err != nil {
			t.Error(err)
		}
	}
}
