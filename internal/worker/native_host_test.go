package worker

import (
	"archive/tar"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/runtime"
)

// Regression test for board 16079: workers with native host runtime enabled
// (darwin macOS workers) advertise "host" in Heartbeat, run commands directly
// on the host without touching cladefs/VMs, stream logs, and remove the host
// workspace directory on release.
func TestNativeHostWorkspaceRunAndRelease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              dir,
		Host:             "test-mac",
		NodeID:           "node-mac",
		EnableNativeHost: true,
		System:           fake.NewSystem(),
		Store:            store,
		Units:            &fake.Units{},
		BaseImage:        fake.BaseImage(store),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	hb := eng.Heartbeat("cluster-1")
	if !slices.Contains(hb.GetResources().GetRuntimes(), runtime.KindHost) {
		t.Fatalf("Heartbeat runtimes = %v, want %q included", hb.GetResources().GetRuntimes(), runtime.KindHost)
	}

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-host-1",
		SessionId: "sess-1",
		Agent:     "ci",
		Repo:      "cladefs",
		Runtime:   runtime.KindHost,
		Project: &pb.HostedProject{
			Name:  "cladefs",
			Repos: []*pb.Repo{{Id: "cladefs", Url: "https://github.com/semistrict/cladefs.git"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace(host): %v", err)
	}
	if ws.GetRuntime() != runtime.KindHost || ws.GetState() != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("ws = (runtime=%q state=%v), want host/IDLE", ws.GetRuntime(), ws.GetState())
	}
	wsDir := eng.nativeHostWorkspaceDir("ws-host-1")
	if st, err := os.Stat(filepath.Join(wsDir, "cladefs")); err != nil || !st.IsDir() {
		t.Fatalf("expected repo dir in %s, err=%v", wsDir, err)
	}

	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: "ws-host-1",
		Repo:        "cladefs",
		Args:        []string{"sh", "-c", `echo "pwd=$(pwd) bin=${HOTBED_BIN:+set}"`},
		Tty:         pb.TtyMode_TTY_MODE_OFF,
	})
	if err != nil {
		t.Fatalf("Exec(host): %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		eng.step(ctx)
		cur, ok := eng.Command(cmd.GetId())
		if !ok {
			t.Fatalf("Command(%s) not found", cmd.GetId())
		}
		if cur.GetState() == pb.CommandState_COMMAND_STATE_SUCCEEDED {
			break
		}
		if cur.GetState() == pb.CommandState_COMMAND_STATE_FAILED {
			t.Fatalf("command failed: %+v", cur)
		}
		time.Sleep(20 * time.Millisecond)
	}
	finalCmd, ok := eng.Command(cmd.GetId())
	if !ok {
		t.Fatalf("Command(%s) final not found", cmd.GetId())
	}
	if finalCmd.GetState() != pb.CommandState_COMMAND_STATE_SUCCEEDED {
		t.Fatalf("final state = %v, want SUCCEEDED", finalCmd.GetState())
	}
	lp, err := eng.logPath(cmd.GetId())
	if err != nil {
		t.Fatalf("logPath: %v", err)
	}
	logBytes, err := os.ReadFile(lp)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(logBytes), "cladefs") || !strings.Contains(string(logBytes), "bin=set") {
		t.Fatalf("unexpected native host command log: %q", string(logBytes))
	}

	if err := eng.ReleaseWorkspace(ctx, "ws-host-1"); err != nil {
		t.Fatalf("ReleaseWorkspace: %v", err)
	}
	if _, err := os.Stat(wsDir); !os.IsNotExist(err) {
		t.Fatalf("host workspace dir still exists after release: %v", err)
	}
}

// Regression test for board 16187: native host workspaces support full git
// checkout sync (initial + incremental), skip Linux repo setup steps, confine
// file read/write/download/delete operations to /work inside the host workspace
// directory, and reject interactive SSH shells with CodePlatformNotSupported.
func TestNativeHostWorkspaceSyncFilesAndShell(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              dir,
		Host:             "test-mac",
		NodeID:           "node-mac",
		EnableNativeHost: true,
		System:           fake.NewSystem(),
		Store:            store,
		Units:            &fake.Units{},
		BaseImage:        fake.BaseImage(store),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// Create a real source git repository with a file to sync.
	srcRepo := filepath.Join(dir, "src-repo")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = srcRepo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "--quiet")
	if err := os.WriteFile(filepath.Join(srcRepo, "hello.txt"), []byte("hello v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "hello.txt")
	runGit("commit", "--quiet", "-m", "initial")

	_, err = eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-host-sync",
		SessionId: "sess-sync",
		Agent:     "agent",
		Repo:      "app",
		Runtime:   runtime.KindHost,
		Project: &pb.HostedProject{
			Name:  "app",
			Repos: []*pb.Repo{{Id: "app", Url: "https://example.com/app.git"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	// Sync initial checkout along with a Linux setup step that MUST be skipped on host runtime.
	snap1, err := gitops.Snapshot(ctx, srcRepo)
	if err != nil {
		t.Fatalf("Snapshot 1: %v", err)
	}
	var bundle1 bytes.Buffer
	br1, err := gitops.BundleForSync(ctx, snap1, "", &bundle1)
	if err != nil {
		t.Fatalf("BundleForSync 1: %v", err)
	}
	stepScript := "apt-get update && exit 99"
	syncResp1, err := eng.Sync(ctx, &pb.SyncHeader{
		WorkspaceId: "ws-host-sync",
		Repo:        "app",
		Commit:      br1.Commit,
		Tree:        snap1.Tree,
		Steps:       []*pb.Step{{Name: "app/linux-only", Script: stepScript, Hash: api.StepHash(stepScript)}},
	}, bytes.NewReader(bundle1.Bytes()))
	if err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	if syncResp1.GetSetupCommand() != "" {
		t.Fatalf("host runtime started setup command %q, want empty", syncResp1.GetSetupCommand())
	}

	// Verify synced content via Files + File.
	files, err := eng.Files(ctx, "ws-host-sync")
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	foundHello := false
	for _, f := range files {
		if f.GetPath() == "app/hello.txt" {
			foundHello = true
		}
	}
	if !foundHello {
		t.Fatalf("Files = %v, want app/hello.txt", files)
	}
	fc, err := eng.File(ctx, "ws-host-sync", "app/hello.txt")
	if err != nil {
		t.Fatalf("File: %v", err)
	}
	if fc.GetText() != "hello v1\n" {
		t.Fatalf("File text = %q, want %q", fc.GetText(), "hello v1\n")
	}

	// Incremental dirty sync updates the checkout.
	if err := os.WriteFile(filepath.Join(srcRepo, "hello.txt"), []byte("hello v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2, err := gitops.Snapshot(ctx, srcRepo)
	if err != nil {
		t.Fatalf("Snapshot 2: %v", err)
	}
	var bundle2 bytes.Buffer
	br2, err := gitops.BundleForSync(ctx, snap2, br1.Commit, &bundle2)
	if err != nil {
		t.Fatalf("BundleForSync 2: %v", err)
	}
	if _, err := eng.Sync(ctx, &pb.SyncHeader{
		WorkspaceId: "ws-host-sync",
		Repo:        "app",
		Commit:      br2.Commit,
		Tree:        snap2.Tree,
	}, bytes.NewReader(bundle2.Bytes())); err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	fc2, err := eng.File(ctx, "ws-host-sync", "app/hello.txt")
	if err != nil {
		t.Fatalf("File after sync 2: %v", err)
	}
	if fc2.GetText() != "hello v2\n" {
		t.Fatalf("File text after sync 2 = %q, want %q", fc2.GetText(), "hello v2\n")
	}

	// PutFile, DownloadFiles, DeleteFile work under /work and refuse paths outside /work.
	if _, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-host-sync",
		Path:        "app/out.txt",
		Data:        []byte("written\n"),
	}); err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if _, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-host-sync",
		Path:        "/etc/evil.txt",
		Data:        []byte("nope"),
	}); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("PutFile(/etc/evil.txt) err = %v, want InvalidArgs", err)
	}
	var tarBuf bytes.Buffer
	if err := eng.DownloadFiles(ctx, "ws-host-sync", []string{"app/out.txt"}, func(c *pb.FileArchiveChunk) error {
		tarBuf.Write(c.GetData())
		return nil
	}); err != nil {
		t.Fatalf("DownloadFiles: %v", err)
	}
	tr := tar.NewReader(&tarBuf)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("tar Next: %v", err)
	}
	gotData, err := io.ReadAll(tr)
	if err != nil {
		t.Fatalf("tar ReadAll: %v", err)
	}
	if !strings.HasSuffix(hdr.Name, "out.txt") || string(gotData) != "written\n" {
		t.Fatalf("downloaded tar entry (%q, %q), want out.txt / written", hdr.Name, string(gotData))
	}
	if err := eng.DownloadFiles(ctx, "ws-host-sync", []string{"/etc/hosts"}, func(*pb.FileArchiveChunk) error { return nil }); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("DownloadFiles(/etc/hosts) err = %v, want InvalidArgs", err)
	}
	if _, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{
		WorkspaceId: "ws-host-sync",
		Path:        "app/out.txt",
	}); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{
		WorkspaceId: "ws-host-sync",
		Path:        "/etc/hosts",
	}); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("DeleteFile(/etc/hosts) err = %v, want InvalidArgs", err)
	}

	// OpenShell rejects host-runtime workspaces cleanly.
	eng.SetShellServer(NewShellServer(eng))
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.OpenShell(ctx, &pb.OpenShellRequest{
		WorkspaceId: "ws-host-sync",
		PublicKey:   string(ssh.MarshalAuthorizedKey(sshPub)),
	}); api.CodeOf(err) != api.CodePlatformNotSupported {
		t.Fatalf("OpenShell(host) err = %v, want PlatformNotSupported", err)
	}
}

func TestNativeHostResolvesBareBinaryFromCommandPATH(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	customBin := filepath.Join(dir, "custom-bin")
	if err := os.MkdirAll(customBin, 0o755); err != nil {
		t.Fatal(err)
	}
	toolPath := filepath.Join(customBin, "hotbed-test-bare-tool")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\necho bare-tool-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	store := &fake.Store{Root: filepath.Join(dir, "store")}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              dir,
		Host:             "test-mac",
		NodeID:           "node-mac",
		EnableNativeHost: true,
		System:           fake.NewSystem(),
		Store:            store,
		Units:            &fake.Units{},
		BaseImage:        fake.BaseImage(store),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-host-path",
		SessionId: "sess-1",
		Agent:     "agent",
		Repo:      "app",
		Runtime:   runtime.KindHost,
		Project: &pb.HostedProject{
			Name:  "app",
			Repos: []*pb.Repo{{Id: "app", Url: "https://example.com/app.git"}},
		},
	}); err != nil {
		t.Fatalf("CreateWorkspace(host): %v", err)
	}

	// Pass the custom bin dir only in the command's PATH (not the worker's
	// process PATH), matching launchd-spawned macOS workers running bare
	// binaries like `brew` or `cargo` from /opt/homebrew/bin or ~/.cargo/bin.
	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: "ws-host-path",
		Repo:        "app",
		Args:        []string{"hotbed-test-bare-tool"},
		Env:         []string{"PATH=" + customBin + ":/usr/bin:/bin"},
		Tty:         pb.TtyMode_TTY_MODE_OFF,
	})
	if err != nil {
		t.Fatalf("Exec(host bare binary): %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		eng.step(ctx)
		cur, ok := eng.Command(cmd.GetId())
		if !ok {
			t.Fatalf("Command(%s) not found", cmd.GetId())
		}
		if cur.GetState() == pb.CommandState_COMMAND_STATE_SUCCEEDED {
			break
		}
		if cur.GetState() == pb.CommandState_COMMAND_STATE_FAILED {
			t.Fatalf("command failed: %+v", cur)
		}
		time.Sleep(20 * time.Millisecond)
	}
	finalCmd, _ := eng.Command(cmd.GetId())
	if finalCmd.GetState() != pb.CommandState_COMMAND_STATE_SUCCEEDED {
		t.Fatalf("final state = %v, want SUCCEEDED", finalCmd.GetState())
	}
	lp, err := eng.logPath(cmd.GetId())
	if err != nil {
		t.Fatal(err)
	}
	logBytes, err := os.ReadFile(lp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logBytes), "bare-tool-ok") {
		t.Fatalf("log = %q, want bare-tool-ok", string(logBytes))
	}
}

func TestBuildNativeHostPathIncludesHomebrewRustupAndPrecedence(t *testing.T) {
	t.Parallel()
	got := buildNativeHostPath("/usr/bin:/bin:/usr/sbin:/sbin", "/Users/ramon/.local/bin", "/Users/ramon")
	entries := filepath.SplitList(got)

	indexOf := func(want string) int {
		for i, e := range entries {
			if e == want {
				return i
			}
		}
		return -1
	}

	// Regression test for board 16204: Macs with Homebrew keg-only rustup keep
	// cargo/rustc shims in /opt/homebrew/opt/rustup/bin (or /usr/local/opt/rustup/bin),
	// and user/Homebrew tool paths must precede launchd's /usr/bin:/bin.
	for _, want := range []string{
		"/Users/ramon/.cargo/bin",
		"/opt/homebrew/opt/rustup/bin",
		"/usr/local/opt/rustup/bin",
		"/opt/homebrew/opt/openjdk/bin",
		"/opt/homebrew/bin",
		"/usr/bin",
	} {
		if indexOf(want) < 0 {
			t.Fatalf("PATH %q missing %q", got, want)
		}
	}
	if indexOf("/opt/homebrew/opt/rustup/bin") > indexOf("/usr/bin") {
		t.Errorf("expected /opt/homebrew/opt/rustup/bin before /usr/bin in %q", got)
	}
	if indexOf("/Users/ramon/.cargo/bin") > indexOf("/opt/homebrew/opt/rustup/bin") {
		t.Errorf("expected ~/.cargo/bin before /opt/homebrew/opt/rustup/bin in %q", got)
	}
	if indexOf("/opt/homebrew/bin") > indexOf("/usr/bin") {
		t.Errorf("expected /opt/homebrew/bin before /usr/bin in %q", got)
	}
	// Ensure no duplicate entries.
	seen := map[string]bool{}
	for _, e := range entries {
		if seen[e] {
			t.Errorf("duplicate PATH entry %q in %q", e, got)
		}
		seen[e] = true
	}
}

func TestDisableNativeHostSuppressesHostRuntime(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:               dir,
		Host:              "test-node",
		NodeID:            "node-no-host",
		EnableNativeHost:  true,
		DisableNativeHost: true,
		System:            fake.NewSystem(),
		Store:             store,
		Units:             &fake.Units{},
		BaseImage:         fake.BaseImage(store),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	if eng.native != nil {
		t.Fatal("expected native host executor to be nil when DisableNativeHost is set")
	}
	for _, rt := range eng.resources.GetRuntimes() {
		if rt == runtime.KindHost {
			t.Fatalf("runtimes = %v, should not include %q when DisableNativeHost is set", eng.resources.GetRuntimes(), runtime.KindHost)
		}
	}
}

func TestNativeHostPriorityAndTaskpolicyWrap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tp := filepath.Join(dir, "taskpolicy")
	if err := os.WriteFile(tp, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gotBin, gotArgs := wrapNativeHostWithTaskpolicy(tp, "/bin/sh", []string{"-c", "true"})
	wantArgs := []string{"-c", "utility", "-d", "utility", "--", "/bin/sh", "-c", "true"}
	if gotBin != tp || !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("wrapNativeHostWithTaskpolicy = (%q, %v), want (%q, %v)", gotBin, gotArgs, tp, wantArgs)
	}
	if b, a := wrapNativeHostWithTaskpolicy(filepath.Join(dir, "missing"), "/bin/sh", []string{"-c", "true"}); b != "/bin/sh" || !slices.Equal(a, []string{"-c", "true"}) {
		t.Fatalf("missing taskpolicy = (%q, %v), want passthrough", b, a)
	}

	// Verify a started native host command receives nice 19.
	exec := newNativeHostExecutor()
	defer exec.Close()
	logPath := filepath.Join(dir, "cmd.log")
	err := exec.Start(t.Context(), launch{
		ref: cmdRef{unit: "native-prio", id: "native-prio"},
		native: nativeHostSpec{
			// Give lowerNativeHostProcessPriority time to apply before reading nice.
			Argv:    []string{"sh", "-c", "sleep 0.1; ps -o ni= -p $$"},
			Dir:     dir,
			Env:     os.Environ(),
			LogPath: logPath,
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := exec.Status(t.Context(), cmdRef{unit: "native-prio"})
		if st.Exited {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(raw), "19") {
		t.Fatalf("native host command nice log = %q, want nice 19", string(raw))
	}
}
