package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/gitops"
)

func TestARMCheckoutFromPartialWorkspace(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	g := gitops.Git{Dir: src}
	git := func(args ...string) string {
		t.Helper()
		out, err := g.Run(t.Context(), args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	write := func(root, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(text string) {
		t.Helper()
		write(src, "source", text)
		git("add", ".")
		git("-c", "user.name=test", "-c", "user.email=test@example.org", "commit", "-qm", text)
	}
	git("init", "-q")
	write(src, ".gitignore", "target\n")
	write(src, "target", "native")
	commit("old")
	blob := git("rev-parse", "HEAD:source")
	commit("new")
	// A full clone hides a dependency on history. A Hotbed sync guarantees
	// only the tree at HEAD is locally available.
	if err := os.Remove(filepath.Join(src, ".git/objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	if err := syncARMCheckout(src, dst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "target")); !os.IsNotExist(err) {
		t.Fatal("copied native build output", err)
	}
	write(dst, "target", "arm")
	commit("next")
	if err := syncARMCheckout(src, dst); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"source": "next", "target": "arm"} {
		if got, err := os.ReadFile(filepath.Join(dst, name)); err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", name, got, err)
		}
	}
}

func TestARMSetupUsesTargetEnvAndCachesOnlySuccess(t *testing.T) {
	work := t.TempDir()
	dir := filepath.Join(work, "repo")
	steps := filepath.Join(dir, ".hotbed/steps")
	env := filepath.Join(work, ".hotbed/env.d")
	for _, d := range []string{steps, env} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOTBED_ENV_DIR", env)
	g := gitops.Git{Dir: dir}
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=test", "-c", "user.email=test@example.org", "commit", "-qm", "initial", "--allow-empty"}} {
		if _, err := g.Run(t.Context(), args...); err != nil {
			t.Fatal(err)
		}
	}
	for name, script := range map[string]string{
		"10-env":   `echo ARM_TEST_VALUE=target > "$HOTBED_ENV_DIR/test.env"; echo first >> result`,
		"20-check": `echo "$ARM_TEST_VALUE" >> result; test -f ready | cat`,
	} {
		if err := os.WriteFile(filepath.Join(steps, name+".sh"), []byte(script), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := setupARMRepo(dir, work); err == nil || !strings.Contains(err.Error(), "20-check") {
		t.Fatalf("first setup = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := setupARMRepo(dir, work); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "result")); err != nil || string(data) != "first\ntarget\ntarget\n" {
		t.Fatalf("setup = %q, %v", data, err)
	}
}
