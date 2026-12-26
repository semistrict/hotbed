package guestd

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/gitops"
)

// TestSyncSerializesConcurrentCallsAndRespectsCancel verifies that Server.Sync
// serializes mutating git operations via syncSem so a retry arriving while a
// canceled prior Sync is still finishing rollbackApply waits cleanly rather
// than racing on .git/index.lock, and that a waiting Sync exits promptly when
// its own context is canceled.
func TestSyncSerializesConcurrentCallsAndRespectsCancel(t *testing.T) {
	workDir := t.TempDir()
	srcDir := t.TempDir()
	wsDir := filepath.Join(workDir, "app")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
		}
		return string(bytes.TrimSpace(out))
	}

	runGit(srcDir, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(srcDir, "add", "a.txt")
	runGit(srcDir, "commit", "--quiet", "-m", "v1")
	base := runGit(srcDir, "rev-parse", "HEAD")

	runGit(workDir, "clone", "--quiet", srcDir, wsDir)

	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := gitops.Snapshot(t.Context(), srcDir)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var bundleBuf bytes.Buffer
	if _, err := gitops.Bundle(t.Context(), snap, base, &bundleBuf); err != nil {
		t.Fatalf("Bundle: %v", err)
	}
	bundlePath := filepath.Join(t.TempDir(), "sync.bundle")
	if err := os.WriteFile(bundlePath, bundleBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("", "gd-sync-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	srv, err := NewServer(ServerConfig{WorkDir: workDir, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	sockPath := filepath.Join(sockDir, fmt.Sprintf("p%d.sock", ControlPort))
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { _ = srv.ServeControl(ctx, ln) }()

	client := NewClient(func(ctx context.Context, port uint32) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
	})

	// Simulate an in-flight prior Sync (e.g. rollbackApply still running after
	// its RPC context was canceled) by holding srv.syncSem.
	releaseHeld, err := srv.acquireSync(t.Context())
	if err != nil {
		t.Fatalf("acquireSync: %v", err)
	}

	// Start a retry Sync while syncSem is held; it must block until released.
	retryDone := make(chan error, 1)
	go func() {
		_, err := client.ApplySync(t.Context(), "app", bundlePath, snap.Commit, base, nil, nil, 0, 0)
		retryDone <- err
	}()

	// A second Sync whose context cancels while waiting on syncSem must return
	// CodeCanceled promptly without racing into gitops.Apply.
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer waitCancel()
	_, cancelErr := client.ApplySync(waitCtx, "app", bundlePath, snap.Commit, base, nil, nil, 0, 0)
	if cancelErr == nil {
		t.Fatal("canceled waiting ApplySync succeeded, want error")
	}
	if code := connect.CodeOf(cancelErr); code != connect.CodeDeadlineExceeded && code != connect.CodeCanceled {
		t.Fatalf("waiting ApplySync error = %v (code %v), want Canceled or DeadlineExceeded", cancelErr, code)
	}

	// Confirm the queued retry has still not mutated wsDir while syncSem is held.
	select {
	case err := <-retryDone:
		t.Fatalf("retry ApplySync returned before syncSem was released: %v", err)
	default:
	}
	if got, err := os.ReadFile(filepath.Join(wsDir, "a.txt")); err != nil || string(got) != "v1\n" {
		t.Fatalf("ws a.txt mutated while syncSem held: %q (err=%v)", got, err)
	}

	// Release syncSem: the waiting retry must now proceed and check out v2.
	releaseHeld()
	select {
	case err := <-retryDone:
		if err != nil {
			t.Fatalf("retry ApplySync after release failed: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for retry ApplySync after syncSem release")
	}
	if got, err := os.ReadFile(filepath.Join(wsDir, "a.txt")); err != nil || string(got) != "v2\n" {
		t.Fatalf("ws a.txt after retry = %q (err=%v), want v2", got, err)
	}
}
