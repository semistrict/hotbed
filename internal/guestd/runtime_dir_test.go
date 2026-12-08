package guestd_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/unit"
)

func startTestGuestdWithRunDir(t *testing.T, workDir, runDir string) *guestd.Client {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "gd-run-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  workDir,
		StateDir: t.TempDir(),
		RunDir:   runDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	paths := map[uint32]string{}
	listen := func(port uint32) net.Listener {
		p := filepath.Join(sockDir, fmt.Sprintf("p%d.sock", port))
		ln, err := net.Listen("unix", p)
		if err != nil {
			t.Fatal(err)
		}
		paths[port] = p
		t.Cleanup(func() { _ = ln.Close() })
		return ln
	}

	ctrlLn := listen(guestd.ControlPort)
	shellLn := listen(guestd.ShellPort)

	go func() { _ = srv.ServeControl(ctx, ctrlLn) }()
	go func() { _ = srv.ServeShell(ctx, shellLn) }()

	client := guestd.NewClient(guestd.UnixMapDialer(paths))
	if _, err := client.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	return client
}

func TestGuestdCreatesRuntimeDirAndExportsXDGRuntimeDir(t *testing.T) {
	workDir := t.TempDir()
	runDir := t.TempDir()
	client := startTestGuestdWithRunDir(t, workDir, runDir)
	ctx := context.Background()

	uid := os.Getuid()
	gid := os.Getgid()
	if uid == 0 {
		uid, gid = 1000, 1000
	}
	wantDir := filepath.Join(runDir, "user", fmt.Sprintf("%d", uid))

	// 1. Command without XDG_RUNTIME_DIR in req.Env gets <runDir>/user/<uid>
	//    created (0700) and exported in XDG_RUNTIME_DIR.
	if _, err := client.StartCommand(ctx, &guestdv1.StartCommandRequest{
		Id:   "cmd-xdg-default",
		Argv: []string{"/bin/sh", "-c", `printf '%s' "$XDG_RUNTIME_DIR"`},
		Dir:  workDir,
		Env:  []string{"PATH=/usr/bin:/bin"},
		Uid:  int32(uid),
		Gid:  int32(gid),
	}); err != nil {
		t.Fatalf("StartCommand: %v", err)
	}
	var out bytes.Buffer
	if _, err := client.StreamLogs(ctx, "cmd-xdg-default", 0, true, &out); err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	if strings.TrimSpace(out.String()) != wantDir {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want %q", out.String(), wantDir)
	}
	info, err := os.Stat(wantDir)
	if err != nil {
		t.Fatalf("stat %s: %v", wantDir, err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("%s perm = %04o, want 0700", wantDir, got)
	}

	// 2. Explicit XDG_RUNTIME_DIR in req.Env is preserved.
	if _, err := client.StartCommand(ctx, &guestdv1.StartCommandRequest{
		Id:   "cmd-xdg-override",
		Argv: []string{"/bin/sh", "-c", `printf '%s' "$XDG_RUNTIME_DIR"`},
		Dir:  workDir,
		Env:  []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/custom/run"},
		Uid:  int32(uid),
		Gid:  int32(gid),
	}); err != nil {
		t.Fatalf("StartCommand override: %v", err)
	}
	out.Reset()
	if _, err := client.StreamLogs(ctx, "cmd-xdg-override", 0, true, &out); err != nil {
		t.Fatalf("StreamLogs override: %v", err)
	}
	if strings.TrimSpace(out.String()) != "/custom/run" {
		t.Fatalf("override XDG_RUNTIME_DIR = %q, want /custom/run", out.String())
	}

	// 3. Shell without XDG_RUNTIME_DIR also gets <runDir>/user/<uid> created
	//    and exported.
	if err := os.RemoveAll(wantDir); err != nil {
		t.Fatal(err)
	}
	var shOut, shErr bytes.Buffer
	h, err := client.StartShell(ctx, guestd.ShellOpenRequest{
		Argv: []string{"/bin/sh", "-c", `printf '%s' "$XDG_RUNTIME_DIR"`},
		Dir:  workDir,
		Env:  []string{"PATH=/usr/bin:/bin"},
		UID:  uid,
		GID:  gid,
	}, unit.ShellIO{
		Stdin:  bytes.NewReader(nil),
		Stdout: &shOut,
		Stderr: &shErr,
	})
	if err != nil {
		t.Fatalf("StartShell: %v", err)
	}
	code := h.Wait()
	_ = h.Close()
	if code != 0 {
		t.Fatalf("shell exit=%d stderr=%q", code, shErr.String())
	}
	if strings.TrimSpace(shOut.String()) != wantDir {
		t.Fatalf("shell XDG_RUNTIME_DIR = %q, want %q", shOut.String(), wantDir)
	}
	info, err = os.Stat(wantDir)
	if err != nil {
		t.Fatalf("stat %s after shell: %v", wantDir, err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("%s perm after shell = %04o, want 0700", wantDir, got)
	}
}

func TestGuestdResolvesCommandAndShellUsingRequestEnvPATH(t *testing.T) {
	workDir := t.TempDir()
	runDir := t.TempDir()
	binDir := t.TempDir()
	toolPath := filepath.Join(binDir, "hotbed-env-path-probe")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\nprintf 'from-req-path:%s' \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	client := startTestGuestdWithRunDir(t, workDir, runDir)
	ctx := context.Background()
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {
		uid, gid = 1000, 1000
	}
	reqEnv := []string{"PATH=" + binDir + ":/usr/bin:/bin"}

	// 1. StartCommand resolves bare argv[0] from req.Env's PATH even though
	//    binDir is absent from guestd's own process PATH.
	if _, err := client.StartCommand(ctx, &guestdv1.StartCommandRequest{
		Id:   "cmd-env-path",
		Argv: []string{"hotbed-env-path-probe", "cmd-ok"},
		Dir:  workDir,
		Env:  reqEnv,
		Uid:  int32(uid),
		Gid:  int32(gid),
	}); err != nil {
		t.Fatalf("StartCommand with bare argv[0] in req.Env PATH: %v", err)
	}
	var out bytes.Buffer
	if _, err := client.StreamLogs(ctx, "cmd-env-path", 0, true, &out); err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	if got := out.String(); got != "from-req-path:cmd-ok" {
		t.Fatalf("StartCommand output = %q, want %q", got, "from-req-path:cmd-ok")
	}

	// 2. StartShell resolves bare argv[0] from req.Env's PATH as well.
	var shOut, shErr bytes.Buffer
	h, err := client.StartShell(ctx, guestd.ShellOpenRequest{
		Argv: []string{"hotbed-env-path-probe", "shell-ok"},
		Dir:  workDir,
		Env:  reqEnv,
		UID:  uid,
		GID:  gid,
	}, unit.ShellIO{
		Stdin:  bytes.NewReader(nil),
		Stdout: &shOut,
		Stderr: &shErr,
	})
	if err != nil {
		t.Fatalf("StartShell with bare argv[0] in req.Env PATH: %v", err)
	}
	code := h.Wait()
	_ = h.Close()
	if code != 0 {
		t.Fatalf("shell exit=%d stderr=%q", code, shErr.String())
	}
	if got := shOut.String(); got != "from-req-path:shell-ok" {
		t.Fatalf("StartShell output = %q, want %q", got, "from-req-path:shell-ok")
	}
}

func TestStartCommandRecreatesMissingStateDirs(t *testing.T) {
	workDir := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	runDir := t.TempDir()

	sockDir, err := os.MkdirTemp("", "gd-state-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  workDir,
		StateDir: stateDir,
		RunDir:   runDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sockPath := filepath.Join(sockDir, "p5000.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { _ = srv.ServeControl(ctx, ln) }()

	client := guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{
		guestd.ControlPort: sockPath,
	}))
	if _, err := client.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	// Simulate a guest command or tmpfs remount wiping /run/hotbed-guestd after boot.
	if err := os.RemoveAll(stateDir); err != nil {
		t.Fatal(err)
	}

	if _, err := client.StartCommand(ctx, &guestdv1.StartCommandRequest{
		Id:   "cmd-after-wipe",
		Argv: []string{"/bin/sh", "-c", "printf recovered"},
		Dir:  workDir,
		Uid:  int32(os.Getuid()),
		Gid:  int32(os.Getgid()),
	}); err != nil {
		t.Fatalf("StartCommand after stateDir wipe: %v", err)
	}
	var out bytes.Buffer
	if _, err := client.StreamLogs(ctx, "cmd-after-wipe", 0, true, &out); err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	if got := out.String(); got != "recovered" {
		t.Fatalf("StartCommand output = %q, want %q", got, "recovered")
	}
}
