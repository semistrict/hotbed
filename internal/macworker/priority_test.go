package macworker

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWrapWithTaskpolicy(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tp := filepath.Join(dir, "taskpolicy")
	if err := os.WriteFile(tp, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	gotBin, gotArgs := wrapWithTaskpolicy(tp, "/usr/local/bin/machined", []string{"--socket", "/tmp/m.sock"})
	wantArgs := []string{"-c", "utility", "-d", "utility", "--", "/usr/local/bin/machined", "--socket", "/tmp/m.sock"}
	if gotBin != tp || !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("wrapWithTaskpolicy = (%q, %v), want (%q, %v)", gotBin, gotArgs, tp, wantArgs)
	}

	// Missing, empty, directory, or non-executable taskpolicy falls back cleanly.
	nonExec := filepath.Join(dir, "nonexec")
	if err := os.WriteFile(nonExec, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	origArgs := []string{"serve", "/tmp/worker"}
	for _, bad := range []string{"", filepath.Join(dir, "missing"), dir, nonExec} {
		b, a := wrapWithTaskpolicy(bad, "/usr/local/bin/hotbed", origArgs)
		if b != "/usr/local/bin/hotbed" || !slices.Equal(a, origArgs) {
			t.Fatalf("wrapWithTaskpolicy(%q) = (%q, %v), want passthrough", bad, b, a)
		}
	}
}
