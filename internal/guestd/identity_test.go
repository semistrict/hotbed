package guestd

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

func TestResolveIdentityFollowsGuestPasswd(t *testing.T) {
	dir := t.TempDir()
	oldVultrPasswd := filepath.Join(dir, "passwd-1001")
	if err := os.WriteFile(oldVultrPasswd, []byte(
		"root:x:0:0:root:/root:/bin/bash\n"+
			"ubuntu:x:1000:1000:Ubuntu:/home/ubuntu:/bin/bash\n"+
			"hotbed:x:1001:1001::/work/.hotbed/home:/bin/bash\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	newBasePasswd := filepath.Join(dir, "passwd-1000")
	if err := os.WriteFile(newBasePasswd, []byte(
		"root:x:0:0:root:/root:/bin/bash\n"+
			"hotbed:x:1000:1000::/work/.hotbed/home:/bin/bash\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	oldSrv := &Server{
		runDir:       filepath.Join(dir, "run"),
		passwdPath:   oldVultrPasswd,
		workDirOwner: func() (int, int, bool) { return 1001, 1001, true },
	}
	// Named workspace user resolves from guest /etc/passwd even when host passes 1000:1000.
	if uid, gid := oldSrv.resolveIdentity("hotbed", 1000, 1000); uid != 1001 || gid != 1001 {
		t.Fatalf("old base named hotbed = (%d, %d), want (1001, 1001)", uid, gid)
	}
	// Nameless ApplySync resolves to hotbed's UID when /work is owned by hotbed (1001).
	if uid, gid := oldSrv.resolveIdentity("", 1000, 1000); uid != 1001 || gid != 1001 {
		t.Fatalf("old base nameless sync = (%d, %d), want (1001, 1001)", uid, gid)
	}
	// Explicit root (0:0) stays root.
	if uid, gid := oldSrv.resolveIdentity("hotbed", 0, 0); uid != 0 || gid != 0 {
		t.Fatalf("explicit root = (%d, %d), want (0, 0)", uid, gid)
	}
	// Unknown user falls back to caller's UID/GID.
	if uid, gid := oldSrv.resolveIdentity("other", 1234, 1234); uid != 1234 || gid != 1234 {
		t.Fatalf("unknown user = (%d, %d), want (1234, 1234)", uid, gid)
	}

	newSrv := &Server{
		runDir:       filepath.Join(dir, "run"),
		passwdPath:   newBasePasswd,
		workDirOwner: func() (int, int, bool) { return 1000, 1000, true },
	}
	if uid, gid := newSrv.resolveIdentity("hotbed", 1000, 1000); uid != 1000 || gid != 1000 {
		t.Fatalf("new base named hotbed = (%d, %d), want (1000, 1000)", uid, gid)
	}
	if uid, gid := newSrv.resolveIdentity("", 1000, 1000); uid != 1000 || gid != 1000 {
		t.Fatalf("new base nameless sync = (%d, %d), want (1000, 1000)", uid, gid)
	}

	// Default XDG_RUNTIME_DIR and SCCACHE_SERVER_UDS for reqUID=1000 remap to resolved 1001; custom overrides stay intact.
	defaultEnv := []string{
		"PATH=/usr/bin:/bin",
		"XDG_RUNTIME_DIR=" + filepath.Join(oldSrv.runDir, "user", "1000"),
		"SCCACHE_SERVER_UDS=" + filepath.Join(oldSrv.runDir, "user", "1000", "sccache.sock"),
	}
	wantRuntime := filepath.Join(oldSrv.runDir, "user", "1001")
	gotEnv := oldSrv.withResolvedRuntimeEnv(defaultEnv, 1000, 1001, wantRuntime)
	if got := strings.Join(gotEnv, "\n"); !strings.Contains(got, "XDG_RUNTIME_DIR="+wantRuntime) ||
		!strings.Contains(got, "SCCACHE_SERVER_UDS="+filepath.Join(wantRuntime, "sccache.sock")) {
		t.Fatalf("remapped env = %v, want XDG_RUNTIME_DIR and SCCACHE_SERVER_UDS under %s", gotEnv, wantRuntime)
	}
	customEnv := []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=/custom/run", "SCCACHE_SERVER_UDS=/custom/sccache.sock"}
	gotCustom := oldSrv.withResolvedRuntimeEnv(customEnv, 1000, 1001, wantRuntime)
	if got := strings.Join(gotCustom, "\n"); !strings.Contains(got, "XDG_RUNTIME_DIR=/custom/run") ||
		!strings.Contains(got, "SCCACHE_SERVER_UDS=/custom/sccache.sock") {
		t.Fatalf("custom env = %v, want preserved custom XDG_RUNTIME_DIR and SCCACHE_SERVER_UDS", gotCustom)
	}
}

func TestStartCommandUsesResolvedGuestRuntimeDir(t *testing.T) {
	dir := t.TempDir()
	workDir := filepath.Join(dir, "work")
	stateDir := filepath.Join(dir, "state")
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	passwd := filepath.Join(dir, "passwd")
	if err := os.WriteFile(passwd, []byte("hotbed:x:1001:1001::/work/.hotbed/home:/bin/bash\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(ServerConfig{
		WorkDir:  workDir,
		StateDir: stateDir,
		RunDir:   runDir,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.passwdPath = passwd

	_, err = srv.StartCommand(context.Background(), &guestdv1.StartCommandRequest{
		Id:   "cmd-remap",
		Argv: []string{"/bin/sh", "-c", `printf '%s' "$XDG_RUNTIME_DIR"`},
		User: "hotbed",
		Uid:  1000,
		Gid:  1000,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"XDG_RUNTIME_DIR=" + filepath.Join(runDir, "user", "1000"),
		},
	})
	if err != nil {
		t.Fatalf("StartCommand: %v", err)
	}
	srv.mu.Lock()
	c := srv.cmds["cmd-remap"]
	srv.mu.Unlock()
	<-c.done

	got, err := os.ReadFile(c.logPath)
	if err != nil {
		t.Fatal(err)
	}
	wantDir := filepath.Join(runDir, "user", "1001")
	if string(got) != wantDir {
		t.Fatalf("command XDG_RUNTIME_DIR = %q, want %q", got, wantDir)
	}
	if _, err := os.Stat(wantDir); err != nil {
		t.Fatalf("expected runtime dir %q to exist: %v", wantDir, err)
	}
}
