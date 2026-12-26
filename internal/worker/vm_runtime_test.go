package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/go-cmp/cmp"
	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/fake"
	"github.com/semistrict/hotbed/internal/flame"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/profiler"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/unit"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

type testGuestResolver struct {
	mu      sync.Mutex
	clients map[string]*guestd.Client
}

func (r *testGuestResolver) EnsureVM(_ context.Context, wsID string, _ unit.VMBoot) (*guestd.Client, error) {
	return r.ClientFor(wsID)
}

func (r *testGuestResolver) ClientFor(wsID string) (*guestd.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.clients[wsID]
	if !ok {
		return nil, fmt.Errorf("no guestd client for %s", wsID)
	}
	return c, nil
}

func (r *testGuestResolver) StopVM(_ context.Context, _ string) error {
	return nil
}

type trackingRuntime struct {
	*runtime.GuestRuntime
	mu    sync.Mutex
	ready map[string]int
	torn  map[string]int
	ports []uint16
}

func (tr *trackingRuntime) DialPort(ctx context.Context, wsID string, port uint16) (net.Conn, error) {
	tr.mu.Lock()
	tr.ports = append(tr.ports, port)
	tr.mu.Unlock()
	return tr.GuestRuntime.DialPort(ctx, wsID, port)
}

func (tr *trackingRuntime) dialedPorts() []uint16 {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.ports)
}

func (tr *trackingRuntime) EnsureReady(ctx context.Context, wsID string) error {
	tr.mu.Lock()
	tr.ready[wsID]++
	tr.mu.Unlock()
	return tr.GuestRuntime.EnsureReady(ctx, wsID)
}

func (tr *trackingRuntime) Teardown(ctx context.Context, wsID string) error {
	tr.mu.Lock()
	tr.torn[wsID]++
	tr.mu.Unlock()
	// Don't power off host in tests; just verify Teardown was invoked.
	return nil
}

func (tr *trackingRuntime) TeardownForDiscard(ctx context.Context, wsID string) error {
	return tr.Teardown(ctx, wsID)
}

func (tr *trackingRuntime) tornCount(wsID string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.torn[wsID]
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestEngineWithGuestRuntimeEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create a real source repo and a guestd WorkDir with a clone of it.
	originRepo := t.TempDir()
	runGitTest(t, originRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(originRepo, "hello.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, originRepo, "add", ".")
	runGitTest(t, originRepo, "commit", "-m", "initial")
	baseCommit := runGitTest(t, originRepo, "rev-parse", "HEAD")

	// Start a real guestd.Server on Unix sockets (simulating one Firecracker VM's vsock).
	guestBase, err := os.MkdirTemp("/tmp", "hb-guest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(guestBase) })
	_ = os.Chmod(guestBase, 0o755)
	guestWork := filepath.Join(guestBase, "work")
	guestState := filepath.Join(guestBase, "state")
	if err := os.MkdirAll(guestWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(guestState, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, guestWork, "clone", originRepo, "app")
	if os.Geteuid() == 0 {
		sp := fake.BaseImage(nil).Spec.Normalized()
		_ = filepath.Walk(guestWork, func(p string, _ os.FileInfo, err error) error {
			if err == nil {
				_ = os.Chown(p, sp.UID, sp.GID)
			}
			return nil
		})
	}

	sockDir, err := os.MkdirTemp("/tmp", "hb-rt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	shellSock := filepath.Join(sockDir, "shell.sock")
	tcpSock := filepath.Join(sockDir, "tcp.sock")

	ctrlLn, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlLn.Close()
	shellLn, err := net.Listen("unix", shellSock)
	if err != nil {
		t.Fatal(err)
	}
	defer shellLn.Close()
	tcpLn, err := net.Listen("unix", tcpSock)
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()

	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: guestWork, StateDir: guestState})
	if err != nil {
		t.Fatalf("guestd.NewServer: %v", err)
	}
	go func() { _ = srv.ServeControl(ctx, ctrlLn) }()
	go func() { _ = srv.ServeShell(ctx, shellLn) }()
	go func() { _ = srv.ServeTCPProxy(ctx, tcpLn) }()

	guestClient := guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{
		guestd.ControlPort:  ctrlSock,
		guestd.ShellPort:    shellSock,
		guestd.TCPProxyPort: tcpSock,
	}))

	wsID := "ws-vm-e2e"
	resolver := &testGuestResolver{clients: map[string]*guestd.Client{wsID: guestClient}}
	rt := &trackingRuntime{
		GuestRuntime: runtime.NewGuestRuntime(resolver),
		ready:        map[string]int{},
		torn:         map[string]int{},
	}

	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	units := &fake.Units{}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:             dir,
		NodeID:          "n1",
		Host:            "worker1",
		Store:           store,
		BaseImage:       fake.BaseImage(store),
		Units:           units,
		Runtime:         rt,
		System:          fake.NewSystem(),
		AllowLocalRepos: true,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// Seed a warm base + snapshot so CreateWorkspace forks immediately.
	baseSnap := "demo-g1"
	if err := store.Create(ctx, "bases/demo/g1"); err != nil {
		t.Fatal(err)
	}
	if err := store.Snapshot(ctx, "bases/demo/g1", baseSnap); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.bases[baseSnap] = &pb.Base{
		Id:         baseSnap,
		Project:    "demo",
		Generation: 1,
		State:      warm,
		Repos:      []*pb.BaseRepo{{Repo: "app", Commit: baseCommit}},
	}
	eng.setBaseImage(baseSnap, eng.baseImageKey())
	eng.mu.Unlock()

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:    wsID,
		Agent: "test-agent",
		Project: &pb.HostedProject{
			Name:  "demo",
			Repos: []*pb.Repo{{Id: "app", Url: originRepo, Branch: "main"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if ws.State != idle {
		t.Fatalf("workspace state = %v, want idle", ws.State)
	}
	if rt.ready[wsID] != 1 {
		t.Fatalf("EnsureReady count = %d, want 1", rt.ready[wsID])
	}

	// 1. Sync a real modified file via gitops.Snapshot -> git bundle -> Engine.Sync -> guestd Sync RPC!
	clientRepo := t.TempDir()
	runGitTest(t, clientRepo, "clone", originRepo, ".")
	if err := os.WriteFile(filepath.Join(clientRepo, "hello.txt"), []byte("line1\nline2-edited\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := gitops.Snapshot(ctx, clientRepo)
	if err != nil {
		t.Fatalf("gitops.Snapshot: %v", err)
	}
	var bundleBuf bytes.Buffer
	if _, err := gitops.Bundle(ctx, snap, baseCommit, &bundleBuf); err != nil {
		t.Fatalf("gitops.Bundle: %v", err)
	}
	syncResp, err := eng.Sync(ctx, &pb.SyncHeader{
		WorkspaceId: wsID,
		Repo:        "app",
		Commit:      snap.Commit,
		Tree:        snap.Tree,
		Dir:         clientRepo,
	}, bytes.NewReader(bundleBuf.Bytes()))
	if err != nil {
		t.Fatalf("Engine.Sync via guestd: %v", err)
	}
	if syncResp.FilesChanged != 1 {
		t.Fatalf("FilesChanged = %d, want 1", syncResp.FilesChanged)
	}

	// 2. Files() and File() read directly from guestd over vsock.
	entries, err := eng.Files(ctx, wsID)
	if err != nil {
		t.Fatalf("Engine.Files: %v", err)
	}
	foundHello := false
	for _, ent := range entries {
		if ent.Path == "app/hello.txt" && ent.Change == "modified" {
			foundHello = true
		}
	}
	if !foundHello {
		t.Fatalf("expected modified app/hello.txt in %+v", entries)
	}
	fc, err := eng.File(ctx, wsID, "app/hello.txt")
	if err != nil {
		t.Fatalf("Engine.File: %v", err)
	}
	if !strings.Contains(fc.Text, "line2-edited") || len(fc.ChangedLines) == 0 {
		t.Fatalf("unexpected FileContent: %+v", fc)
	}

	// 3. Run a command via Engine.Exec -> admit -> guestd -> log pump -> host log file -> exit 0!
	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsID,
		Repo:        "app",
		Args:        []string{"/bin/sh", "-c", "cat hello.txt && echo VM_CMD_DONE"},
	})
	if err != nil {
		t.Fatalf("Engine.Exec: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		eng.step(ctx)
		cur, ok := eng.Command(cmd.Id)
		if ok && cur.State == succeeded {
			break
		}
		if ok && !api.Live(cur.State) && cur.State != succeeded {
			t.Fatalf("command ended in unexpected state %v (%s)", cur.State, cur.Reason)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for command %s to succeed", cmd.Id)
		}
		time.Sleep(50 * time.Millisecond)
	}
	logPath, _ := eng.logPath(cmd.Id)
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read host log %s: %v", logPath, err)
	}
	if !strings.Contains(string(logBytes), "line2-edited") || !strings.Contains(string(logBytes), "VM_CMD_DONE") {
		t.Fatalf("host log missing guest output: %q", string(logBytes))
	}
	// Its VM stopped as it ended: the next command boots a new one.
	eventuallyTrue(t, "Teardown count after command ended", func() bool {
		return rt.tornCount(wsID) == 1
	})

	// 3b. A detached command runs in a terminal by default: it sees one,
	// reads what hotbed send types, and its output reads settled.
	if !cmd.Tty || cmd.TtyInput {
		t.Fatalf("detached VM command tty %v, input %v; want a terminal for its output by default, not its input", cmd.Tty, cmd.TtyInput)
	}
	ttyCmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsID,
		Repo:        "app",
		Tty:         pb.TtyMode_TTY_MODE_ON,
		Args:        []string{"/bin/sh", "-c", `test -t 0 && test -t 1 && printf 'IN_A_TERMINAL\n'; printf '\033[31mred\033[0m 10%%\r\033[K100%%\n'; read answer; echo "GOT $answer"`},
	})
	if err != nil {
		t.Fatalf("Engine.Exec(tty): %v", err)
	}
	stepping, stopStepping := context.WithCancel(ctx)
	defer stopStepping()
	go func() {
		for stepping.Err() == nil {
			eng.step(stepping)
			time.Sleep(50 * time.Millisecond)
		}
	}()
	ready, err := eng.QueryOutput(ctx, &pb.QueryOutputRequest{Id: ttyCmd.Id, Until: "^100%$", TimeoutSeconds: 30})
	if err != nil {
		t.Fatalf("QueryOutput --until: %v", err)
	}
	if ready.Waited != "matched" {
		t.Fatalf("waited = %q, want matched; lines %v", ready.Waited, ready.Lines)
	}
	if err := eng.SendInput(ctx, ttyCmd.Id, []byte("yes\n")); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	ended, err := eng.QueryOutput(ctx, &pb.QueryOutputRequest{Id: ttyCmd.Id, Wait: true, TimeoutSeconds: 30})
	if err != nil {
		t.Fatalf("QueryOutput --wait: %v", err)
	}
	var got []string
	for _, l := range ended.Lines {
		got = append(got, l.Text)
	}
	// The terminal echoes what was typed; the redraw settles to its end.
	if want := []string{"IN_A_TERMINAL", "100%", "yes", "GOT yes"}; ended.Waited != "ended" || !slices.Equal(got, want) {
		t.Fatalf("after input: waited %q, lines %q; want ended, %q", ended.Waited, got, want)
	}

	// By default its output goes to a terminal but its input does not: a
	// prompt fails at once.
	outOnly, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsID,
		Repo:        "app",
		Args:        []string{"/bin/sh", "-c", `test -t 1 && echo OUT_TTY; test -t 0 || echo IN_NOT_TTY; read x || echo NO_INPUT`},
	})
	if err != nil {
		t.Fatalf("Engine.Exec(output-only tty): %v", err)
	}
	done, err := eng.QueryOutput(ctx, &pb.QueryOutputRequest{Id: outOnly.Id, Wait: true, TimeoutSeconds: 30})
	if err != nil {
		t.Fatalf("QueryOutput --wait: %v", err)
	}
	got = got[:0]
	for _, l := range done.Lines {
		got = append(got, l.Text)
	}
	if want := []string{"OUT_TTY", "IN_NOT_TTY", "NO_INPUT"}; done.Waited != "ended" || !slices.Equal(got, want) {
		t.Fatalf("output-only terminal: waited %q, lines %q; want ended, %q", done.Waited, got, want)
	}
	if err := eng.SendInput(ctx, outOnly.Id, []byte("x\n")); api.CodeOf(err) != api.CodeConflict {
		t.Fatalf("input to a command whose input is not a terminal: %v, want CONFLICT", err)
	}
	stopStepping()

	// 4. Interactive piped shell routed through guestd!
	var shOut bytes.Buffer
	shHandle, err := eng.guest.StartShell(ctx, wsID, runtime.ShellSpec{
		Argv: []string{"/bin/sh", "-c", "echo VM_SHELL_OK"},
		Dir:  "/work/app",
		Env:  []string{"HOTBED_WORKSPACE=" + wsID},
	}, unit.ShellIO{
		Stdin:  strings.NewReader(""),
		Stdout: &shOut,
		Stderr: io.Discard,
	})
	if err != nil {
		t.Fatalf("StartShell via guestd: %v", err)
	}
	if rc := shHandle.Wait(); rc != 0 {
		t.Fatalf("shell exit code = %d, want 0", rc)
	}
	if strings.TrimSpace(shOut.String()) != "VM_SHELL_OK" {
		t.Fatalf("shell output = %q", shOut.String())
	}

	// 5. A --port pipe to a VM command's dev server goes through the
	// runtime's DialPort (guestd TCPProxyPort), never a host listener.
	guestDevLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer guestDevLn.Close()
	go func() {
		c, err := guestDevLn.Accept()
		if err != nil {
			return
		}
		_, _ = c.Write([]byte("DEV_SERVER_VIA_VSOCK"))
		_ = c.Close()
	}()
	guestPort := guestDevLn.Addr().(*net.TCPAddr).Port
	server, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsID,
		Repo:        "app",
		Port:        int32(guestPort),
		Args:        []string{"/bin/sh", "-c", "sleep 30"},
	})
	if err != nil {
		t.Fatalf("Engine.Exec(--port): %v", err)
	}
	pConn, err := eng.OpenPipe(ctx, "port", wsID, guestPort)
	if err != nil {
		t.Fatalf("OpenPipe port: %v", err)
	}
	pBody, _ := io.ReadAll(pConn)
	_ = pConn.Close()
	if string(pBody) != "DEV_SERVER_VIA_VSOCK" {
		t.Fatalf("port pipe body = %q", string(pBody))
	}
	if got := rt.dialedPorts(); !slices.Equal(got, []uint16{uint16(guestPort)}) {
		t.Fatalf("runtime DialPort calls = %v, want [%d]", got, guestPort)
	}
	if _, err := eng.Stop(ctx, server.Id, "test done"); err != nil {
		t.Fatalf("Stop(--port): %v", err)
	}
	if _, err := eng.OpenPipe(ctx, "port", wsID, guestPort); api.CodeOf(err) != api.CodeNotFound {
		t.Fatalf("OpenPipe after the server stopped: %v, want NOT_FOUND", err)
	}
	// The server's VM stops once a step sees it ended, which the engine's
	// own loop may not have taken yet: released before then, the release
	// would stop it in place of that retire (CI's "3, want 4").
	for deadline := time.Now().Add(10 * time.Second); ; {
		eng.step(ctx)
		rt.mu.Lock()
		n := rt.torn[wsID]
		rt.mu.Unlock()
		if n == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Teardown count after the server stopped = %d, want 3", n)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 6. ReleaseWorkspace calls Runtime.Teardown cleanly.
	if err := eng.ReleaseWorkspace(ctx, wsID); err != nil {
		t.Fatalf("ReleaseWorkspace: %v", err)
	}
	// One for each command's VM that ran, and one for the release.
	if n := rt.tornCount(wsID); n != 4 {
		t.Fatalf("Teardown count after release = %d, want 4", n)
	}
}

func TestIsVMWorkspaceNoDeadlockUnderEngineLock(t *testing.T) {
	t.Parallel()
	eng := &Engine{}
	eng.cfg.Runtime = &trackingRuntime{}
	eng.cfg.RuntimeFor = eng.isVMWorkspace
	eng.vmWorkspaces.Store("ws-vm", struct{}{})

	// Hold e.mu just like Engine.endBy / Exec / step do, and verify usesRuntime
	// does not re-enter e.mu.
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if !eng.usesRuntime("ws-vm") {
		t.Fatal("expected ws-vm to use runtime while e.mu is held")
	}
	if eng.usesRuntime("ws-cladefs") {
		t.Fatal("expected ws-cladefs not to use runtime while e.mu is held")
	}
}

func TestResolveWorkspaceRuntimeOnlyAllowsVM(t *testing.T) {
	t.Parallel()
	vmEng := &Engine{cfg: EngineConfig{VM: newVMBackend("", statedir.VMConfig{})}}

	if got, err := vmEng.resolveWorkspaceRuntime(&pb.CreateWorkspaceRequest{}); err != nil || got != runtime.KindVM {
		t.Fatalf("vm default = %q, %v; want %q, nil", got, err, runtime.KindVM)
	}
	if _, err := vmEng.resolveWorkspaceRuntime(&pb.CreateWorkspaceRequest{Runtime: "chroot"}); err == nil {
		t.Fatal("vm engine must reject chroot runtime")
	}
	if _, err := vmEng.resolveWorkspaceRuntime(&pb.CreateWorkspaceRequest{Runtime: runtime.KindCladefs}); err == nil {
		t.Fatal("vm-only engine must reject cladefs runtime")
	}
	// A measurement takes the node's runtime, as any run: on a VM node, a VM.
	if got, err := vmEng.resolveWorkspaceRuntime(&pb.CreateWorkspaceRequest{Placement: &pb.Placement{Bench: true}}); err != nil || got != runtime.KindVM {
		t.Fatalf("vm --bench = %q, %v; want %q, nil", got, err, runtime.KindVM)
	}
	if got, err := vmEng.resolveWorkspaceRuntime(&pb.CreateWorkspaceRequest{Placement: &pb.Placement{Bench: true, Runtime: runtime.KindVM}}); err != nil || got != runtime.KindVM {
		t.Fatalf("vm --bench --runtime vm = %q, %v; want %q, nil", got, err, runtime.KindVM)
	}
}

func TestObjectStoreStatsFromCounters(t *testing.T) {
	t.Parallel()
	got := objectStoreStatsFromCounters(&cladefsdv1.GetCountersResponse{
		CommitWaitNs: 1_500_000_000,
		PageInBytes:  900,
		FetchedBytes: 100,
		ObjectStorage: &cladefsdv1.ObjectStorageStats{
			DownloadedBytes: 4096,
			UploadedBytes: map[string]uint64{
				"segments":    1000,
				"extents":     200,
				"checkpoints": 50,
				"other":       10,
			},
			Requests: map[string]uint64{
				"get":       3,
				"get-range": 7,
				"create":    5,
				"update":    2,
				"overwrite": 1,
				"head":      4,
				"delete":    2,
			},
			Failures: map[string]uint64{
				"create": 1,
				"get":    2,
			},
		},
	})
	if got.UploadedBytes != 1260 || got.UploadedSegmentsBytes != 1000 || got.UploadedExtentsBytes != 200 || got.UploadedCheckpointsBytes != 50 || got.UploadedOtherBytes != 10 {
		t.Fatalf("unexpected upload breakdown: %+v", got)
	}
	if got.DownloadedBytes != 4096 || got.GetRequests != 10 || got.PutRequests != 8 || got.OtherRequests != 6 || got.FailedRequests != 3 {
		t.Fatalf("unexpected requests/downloads: %+v", got)
	}
	if got.CommitWaitNs != 1_500_000_000 || got.PageInBytes != 900 || got.FetchedBytes != 100 {
		t.Fatalf("unexpected daemon counters: %+v", got)
	}

	applyCladefsStats(got, &cladefsdv1.GetStatsResponse{
		Gauges: map[string]uint64{
			"memory_bytes":                4_000_000_000,
			"memory_capacity_bytes":       6_000_000_000,
			"extent_cache_pinned_entries": 2451,
			"extent_cache_idle_entries":   10943,
			"window_mapped_bytes":         3_000_000_000,
			"stores_open":                 4,
			"disk_bytes":                  12_000_000_000,
		},
		Counters: map[string]uint64{
			"cache_trims": 7,
		},
		Vms: []*cladefsdv1.VmStats{
			{Guest: &cladefsdv1.GuestStats{Counters: map[string]uint64{
				"window_full":             2,
				"window_reclaims":         5,
				"window_regions_full":     1,
				"writes_held_by_seals_ns": 1_000_000_000,
				"device_read_bytes":       100_000,
				"device_reads_ns":         200_000,
			}}},
			{Guest: &cladefsdv1.GuestStats{Counters: map[string]uint64{
				"window_full":             3,
				"window_reclaims":         4,
				"writes_held_by_seals_ns": 500_000_000,
				"device_read_bytes":       50_000,
				"device_reads_ns":         100_000,
			}}},
		},
	})
	if got.ExtentCacheBytes != 4_000_000_000 || got.ExtentCacheCapacityBytes != 6_000_000_000 || got.ExtentCachePinnedEntries != 2451 || got.ExtentCacheIdleEntries != 10943 || got.CacheTrims != 7 || got.OpenCells != 4 || got.HostDiskCellsBytes != 12_000_000_000 {
		t.Fatalf("unexpected extent cache / daemon stats: %+v", got)
	}
	if got.ActiveVms != 2 || got.WindowMappedBytes != 3_000_000_000 || got.DaxWindowFull != 5 || got.DaxWindowReclaims != 9 || got.DaxRegionsFull != 1 || got.DaxWritesHeldBySealsNs != 1_500_000_000 || got.DaxDeviceReadBytes != 150_000 || got.DaxDeviceReadsNs != 300_000 {
		t.Fatalf("unexpected DAX stats: %+v", got)
	}

	prom := strings.Join([]string{
		"# HELP cladefsd_part_cache_bytes x",
		"cladefsd_part_cache_bytes 37995837625",
		"cladefsd_part_cache_capacity_bytes 593477874669",
		`cladefsd_host_disk_size_bytes{device="259:2"} 1000000000000`,
		`cladefsd_host_disk_free_bytes{device="259:2"} 700000000000`,
		`cladefsd_host_disk_stores_bytes{device="259:2"} 20000000000`,
		`cladefsd_host_disk_cache_bytes{device="259:2"} 180000000000`,
		`cladefsd_host_disk_other_bytes{device="259:2"} 100000000000`,
		`cladefsd_host_disk_pressure{device="259:2"} 1`,
		`cladefsd_mount_cells{state="attached"} 3`,
		`cladefsd_mount_cells{state="detaching"} 1`,
		"cladefsd_page_cache_bytes 268435456",
		"cladefsd_page_cache_dirty_bytes 8388608",
		"cladefsd_page_cache_limit_bytes 536870912",
		`cladefsd_peer_parts_total{outcome="given"} 42`,
		`cladefsd_peer_parts_total{outcome="missing"} 5`,
		`cladefsd_peer_parts_total{outcome="failed"} 3`,
		`cladefsd_peer_served_parts_total{outcome="served"} 19`,
		`cladefsd_peer_served_parts_total{outcome="missing"} 2`,
		"cladefsd_peer_asked_parts_total 50",
		"cladefsd_peer_given_bytes_total 44040192",
		"cladefsd_peer_served_bytes_total 19922944",
		`cladefsd_part_fetches_total{source="memory"} 900`,
		`cladefsd_part_fetches_total{source="part_cache"} 400`,
		`cladefsd_part_fetches_total{source="peer"} 42`,
		`cladefsd_part_fetches_total{source="bucket"} 11`,
		`cladefsd_part_fetch_bytes_total{source="memory"} 943718400`,
		`cladefsd_part_fetch_bytes_total{source="part_cache"} 419430400`,
		`cladefsd_part_fetch_bytes_total{source="peer"} 44040192`,
		`cladefsd_part_fetch_bytes_total{source="bucket"} 11534336`,
		`cladefsd_tail_fetches_total{source="part_cache"} 30`,
		`cladefsd_tail_fetches_total{source="bucket"} 6`,
		`cladefsd_part_cache_shard_state{device="230:16",shard="0"} 0`,
		`cladefsd_part_cache_shard_state{device="230:0",shard="1"} 2`,
		`cladefsd_upload_pending_bytes{cell="0/abc"} 1000`,
		`cladefsd_upload_pending_bytes{cell="0/def"} 2500`,
		"cladefsd_memory_pressure 1",
		"cladefsd_memory_full 1",
		"cladefsd_memory_limit_bytes 464519168",
		"cladefsd_memory_floor_bytes 464519168",
	}, "\n")
	if ok := applyCladefsPrometheusMetrics(got, prom); !ok {
		t.Fatal("applyCladefsPrometheusMetrics returned false")
	}
	if got.PartCacheBytes != 37995837625 || got.PartCacheCapacityBytes != 593477874669 {
		t.Fatalf("unexpected part cache: %+v", got)
	}
	if got.HostDiskSizeBytes != 1000000000000 || got.HostDiskFreeBytes != 700000000000 || got.HostDiskCellsBytes != 20000000000 || got.HostDiskCacheBytes != 180000000000 || got.HostDiskOtherBytes != 100000000000 || !got.HostDiskPressure {
		t.Fatalf("unexpected host disk stats: %+v", got)
	}
	if got.MountCellsAttached != 3 || got.PageCacheBytes != 268435456 || got.PageCacheDirtyBytes != 8388608 || got.PageCacheLimitBytes != 536870912 {
		t.Fatalf("unexpected mount/page cache stats: %+v", got)
	}
	if got.PeerPartsGiven != 42 || got.PeerPartsServed != 19 || got.UploadPendingBytes != 3500 || !got.MemoryPressure || !got.MemoryFull || got.ExtentCacheLimitBytes != 464519168 || got.ExtentCacheFloorBytes != 464519168 {
		t.Fatalf("unexpected peer/upload/memory governor stats: %+v", got)
	}
	if got.PeerPartsMissing != 5 || got.PeerPartsFailed != 3 || got.PeerServedPartsMissing != 2 {
		t.Fatalf("peer outcomes: missing=%d failed=%d served-missing=%d, want 5 3 2", got.PeerPartsMissing, got.PeerPartsFailed, got.PeerServedPartsMissing)
	}
	if got.PeerPartsAsked != 50 || got.PeerGivenBytes != 44040192 || got.PeerServedBytes != 19922944 {
		t.Fatalf("peer asked/bytes: asked=%d given-bytes=%d served-bytes=%d, want 50 44040192 19922944", got.PeerPartsAsked, got.PeerGivenBytes, got.PeerServedBytes)
	}
	wantFetches := &pb.PartFetches{
		Memory: 900, MemoryBytes: 943718400,
		PartCache: 400, PartCacheBytes: 419430400,
		Peer: 42, PeerBytes: 44040192,
		Bucket: 11, BucketBytes: 11534336,
		TailsFromPartCache: 30, TailsFromBucket: 6,
	}
	if diff := cmp.Diff(wantFetches, got.PartFetches, protocmp.Transform()); diff != "" {
		t.Fatalf("part fetches (-want +got):\n%s", diff)
	}
	wantShards := []*pb.PartCacheShard{
		{Shard: 0, Device: "230:16", State: pb.PartCacheShardState_PART_CACHE_SHARD_STATE_ONLINE},
		{Shard: 1, Device: "230:0", State: pb.PartCacheShardState_PART_CACHE_SHARD_STATE_OFFLINE},
	}
	if diff := cmp.Diff(wantShards, got.PartCacheShards, protocmp.Transform()); diff != "" {
		t.Fatalf("part cache shards (-want +got):\n%s", diff)
	}
}

func TestGuestStatePreservesFrozenAndOOM(t *testing.T) {
	t.Parallel()
	frozen := guestState(runtime.CommandStatus{
		ID:     "c-1",
		Frozen: true,
	}, unit.MemoryUse{})
	if !frozen.Running || !frozen.Frozen || frozen.Exited {
		t.Fatalf("frozen unit state = %+v, want Running=true Frozen=true Exited=false", frozen)
	}
	// A guest's cgroups are not the host's: none reaches the engine, which
	// would read or reclaim it on the host.
	if frozen.Cgroup != "" {
		t.Fatalf("cgroup = %q, want none", frozen.Cgroup)
	}

	oom := guestState(runtime.CommandStatus{
		ID:        "c-2",
		Exited:    true,
		Signal:    9,
		Result:    "oom-kill",
		OOMKilled: true,
	}, unit.MemoryUse{})
	if !oom.Exited || !oom.OOMKilled || oom.Signal != 9 || oom.Result != "oom-kill" {
		t.Fatalf("oom unit state = %+v, want Exited=true OOMKilled=true Signal=9 Result=oom-kill", oom)
	}
}

func TestProjectBaseRecipesAndIncrementalStepSelection(t *testing.T) {
	t.Parallel()
	proj := &pb.HostedProject{
		Name: "cladefs",
		Repos: []*pb.Repo{
			{Id: "cladefs", Url: "https://example.com/cladefs.git", Branch: "main"},
		},
		Steps: []*pb.Step{
			{Name: "deps", Hash: "h-deps", EveryPull: false},
			{Name: "build", Hash: "h-build", EveryPull: true},
		},
	}

	r1VM := projectRecipe(vmFlavor.recipeTag, "base-a", proj, map[string]string{"cladefs": "aaa111"})
	r2VM := projectRecipe(vmFlavor.recipeTag, "base-a", proj, map[string]string{"cladefs": "bbb222"})
	if r1VM == r2VM {
		t.Fatalf("vmProjectRecipe did not change when repo HEAD moved: %q", r1VM)
	}

	// Cold build runs all steps.
	cold := selectProjectBaseSteps(proj, nil, map[string]string{"cladefs": "aaa111"})
	if len(cold) != 2 {
		t.Fatalf("cold build selected %d steps, want 2", len(cold))
	}

	// Incremental freshen when only repo HEAD moved runs only --every-pull steps.
	prev := &projectBase{
		Repos:      map[string]string{"cladefs": "aaa111"},
		StepHashes: map[string]string{"deps": "h-deps", "build": "h-build"},
	}
	pullOnly := selectProjectBaseSteps(proj, prev, map[string]string{"cladefs": "bbb222"})
	if len(pullOnly) != 1 || pullOnly[0].GetName() != "build" {
		t.Fatalf("repo-moved freshen selected %v, want [build]", pullOnly)
	}

	// Incremental freshen when a non-every-pull step hash changed runs that step too.
	proj2 := &pb.HostedProject{
		Name:  proj.Name,
		Repos: proj.Repos,
		Steps: []*pb.Step{
			{Name: "deps", Hash: "h-deps-v2", EveryPull: false},
			{Name: "build", Hash: "h-build", EveryPull: true},
		},
	}
	hashChanged := selectProjectBaseSteps(proj2, prev, map[string]string{"cladefs": "aaa111"})
	if len(hashChanged) != 1 || hashChanged[0].GetName() != "deps" {
		t.Fatalf("step-hash-changed freshen selected %v, want [deps]", hashChanged)
	}
}

type reclaimSpyRuntime struct {
	runtime.WorkspaceRuntime
	mu    sync.Mutex
	calls []struct {
		wsID  string
		cmdID string
		bytes int64
	}
	reclaimErr error
	statuses   map[string]map[string]runtime.CommandStatus
}

func (r *reclaimSpyRuntime) Reclaim(_ context.Context, wsID, cmdID string, bytes int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, struct {
		wsID  string
		cmdID string
		bytes int64
	}{wsID: wsID, cmdID: cmdID, bytes: bytes})
	return r.reclaimErr
}

func (r *reclaimSpyRuntime) StatusMany(_ context.Context, wsID string, ids []string) (map[string]runtime.CommandStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]runtime.CommandStatus{}
	for _, id := range ids {
		if st, ok := r.statuses[wsID][id]; ok {
			out[id] = st
		}
	}
	return out, nil
}

type hostVMReclaimUnits struct {
	*fake.Units
	mu           sync.Mutex
	vmUnits      map[string]unit.State
	vmMem        map[string]unit.MemoryUse
	reclaimCalls []struct {
		cg string
		n  int64
	}
	freezeCalls []string
	reclaimErr  error
}

func (h *hostVMReclaimUnits) Status(ctx context.Context, name string) (unit.State, error) {
	h.mu.Lock()
	st, ok := h.vmUnits[name]
	h.mu.Unlock()
	if ok {
		return st, nil
	}
	return h.Units.Status(ctx, name)
}

func (h *hostVMReclaimUnits) Freeze(ctx context.Context, name string) error {
	h.mu.Lock()
	h.freezeCalls = append(h.freezeCalls, name)
	h.mu.Unlock()
	return h.Units.Freeze(ctx, name)
}

func (h *hostVMReclaimUnits) Memory(cg string) (unit.MemoryUse, error) {
	h.mu.Lock()
	m, ok := h.vmMem[cg]
	h.mu.Unlock()
	if ok {
		return m, nil
	}
	return h.Units.Memory(cg)
}

func (h *hostVMReclaimUnits) Reclaim(cg string, n int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reclaimCalls = append(h.reclaimCalls, struct {
		cg string
		n  int64
	}{cg: cg, n: n})
	if h.reclaimErr != nil {
		return h.reclaimErr
	}
	if m, ok := h.vmMem[cg]; ok {
		moved := min(n, m.Anon)
		m.Anon -= moved
		m.Swap += moved
		h.vmMem[cg] = m
	}
	return nil
}

func TestGuestExecutorReclaimsInTheGuestAndTheHostVMUnit(t *testing.T) {
	t.Parallel()
	vmCG := "/user.slice/user-1000.slice/user-1000-hotbed.slice/hotbed-vm-ws-42.service"
	inner := &hostVMReclaimUnits{
		Units: &fake.Units{},
		vmUnits: map[string]unit.State{
			"hotbed-vm-ws-42": {Loaded: true, Running: true, Cgroup: vmCG},
		},
		vmMem: map[string]unit.MemoryUse{
			// 1024 MiB anon on host Firecracker unit (960 MiB workload + 64 MiB VMM/guestd).
			vmCG: {Anon: 1024 << 20, Swap: 0},
		},
	}
	spy := &reclaimSpyRuntime{
		statuses: map[string]map[string]runtime.CommandStatus{
			"ws-42": {
				"cmd-9": {ID: "cmd-9", Frozen: true, MemoryAnon: 960 << 20, MemorySwap: 0},
			},
		},
	}
	ru := newGuestExecutor(t.Context(), spy, inner, 0, 0)

	// Reclaim pushes 960 MiB out of the host Firecracker unit while preserving the
	// 64 MiB hot floor (never freezing the host Firecracker unit!).
	if err := ru.Reclaim(t.Context(), cmdRef{target: "ws-42", id: "cmd-9"}, 1024<<20); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	spy.mu.Lock()
	if len(spy.calls) != 1 || spy.calls[0].wsID != "ws-42" || spy.calls[0].cmdID != "cmd-9" || spy.calls[0].bytes != 1024<<20 {
		spy.mu.Unlock()
		t.Fatalf("guest reclaim calls = %+v", spy.calls)
	}
	spy.mu.Unlock()

	inner.mu.Lock()
	if len(inner.freezeCalls) != 0 {
		inner.mu.Unlock()
		t.Fatalf("host Firecracker unit must NEVER be frozen, got freezeCalls=%v", inner.freezeCalls)
	}
	if len(inner.reclaimCalls) != 1 || inner.reclaimCalls[0].cg != vmCG || inner.reclaimCalls[0].n != 960<<20 {
		inner.mu.Unlock()
		t.Fatalf("host reclaim calls = %+v, want 960 MiB (clamped by 64 MiB floor)", inner.reclaimCalls)
	}
	inner.mu.Unlock()

	// Memory() now reflects host-swapped anonymous RAM while preserving Held().
	mem, err := ru.Memory(t.Context(), cmdRef{target: "ws-42", id: "cmd-9"})
	if err != nil {
		t.Fatalf("Memory after reclaim: %v", err)
	}
	if mem.Anon != 64<<20 || mem.Swap != 896<<20 || mem.Held() != 960<<20 {
		t.Fatalf("Memory after host reclaim = %+v (held=%d), want Anon=64MiB Swap=896MiB Held=960MiB", mem, mem.Held())
	}

	// Tiny VM below the 64 MiB floor does not needlessly reclaim host VMM RAM.
	if err := ru.Reclaim(t.Context(), cmdRef{target: "ws-42", id: "cmd-9"}, 64<<20); err != nil {
		t.Fatalf("Reclaim below floor: %v", err)
	}
	inner.mu.Lock()
	if len(inner.reclaimCalls) != 1 {
		inner.mu.Unlock()
		t.Fatalf("expected no host reclaim when host anon <= 64 MiB floor, got %+v", inner.reclaimCalls)
	}
	inner.mu.Unlock()

	// Even when in-guest reclaim fails (older guestd timeout), host reclaim still runs.
	inner.mu.Lock()
	inner.vmMem[vmCG] = unit.MemoryUse{Anon: 576 << 20, Swap: 0}
	inner.mu.Unlock()
	spy.mu.Lock()
	spy.reclaimErr = context.DeadlineExceeded
	spy.mu.Unlock()
	if err := ru.Reclaim(t.Context(), cmdRef{target: "ws-42", id: "cmd-9"}, 512<<20); err != nil {
		t.Fatalf("Reclaim when guestd fails but host succeeds should succeed, got: %v", err)
	}
	inner.mu.Lock()
	if len(inner.reclaimCalls) != 2 || inner.reclaimCalls[1].n != 512<<20 {
		inner.mu.Unlock()
		t.Fatalf("expected host reclaim fallback call of 512 MiB, got %+v", inner.reclaimCalls)
	}
	// Host reclaim error MUST propagate so scheduler does not mark reclaimed=true.
	inner.vmMem[vmCG] = unit.MemoryUse{Anon: 576 << 20, Swap: 0}
	inner.reclaimErr = errors.New("memory.reclaim: EPERM")
	inner.mu.Unlock()
	if err := ru.Reclaim(t.Context(), cmdRef{target: "ws-42", id: "cmd-9"}, 512<<20); err == nil {
		t.Fatal("expected error when host memory.reclaim fails")
	}
}

// When guest zram, tmpfs, or guest kernel caches hold gigabytes inside the host
// Firecracker process while the guest command cgroup reports tiny anon memory
// (0-1 MiB), guestExecutor.Memory must attribute the real host Firecracker RAM
// and guestExecutor.Reclaim on a quiescent VM must reclaim all host RAM above
// vmHostMinResidentBytes (not just the tiny guest cgroup anon figure).
func TestGuestExecutorMemoryAndReclaimAccountForHostVMRam(t *testing.T) {
	t.Parallel()
	vmCG := "/user.slice/user-1000.slice/user-1000-hotbed.slice/hotbed-vm-ws-zram.service"
	inner := &hostVMReclaimUnits{
		Units: &fake.Units{},
		vmUnits: map[string]unit.State{
			"hotbed-vm-ws-zram": {Loaded: true, Running: true, Cgroup: vmCG},
		},
		vmMem: map[string]unit.MemoryUse{
			// 3000 MiB host anon + 400 MiB host swap on the Firecracker unit.
			vmCG: {Anon: 3000 << 20, Swap: 400 << 20},
		},
	}
	spy := &reclaimSpyRuntime{
		statuses: map[string]map[string]runtime.CommandStatus{
			"ws-zram": {
				// Guest command pushed its pages to guest zram: guest anon is 1 MiB.
				"cmd-1": {ID: "cmd-1", Frozen: true, MemoryAnon: 1 << 20, MemorySwap: 256 << 20},
			},
		},
	}
	ru := newGuestExecutor(t.Context(), spy, inner, 0, 0)
	ru.isVMQuiescent = func(string) bool { return true }

	mem, err := ru.Memory(t.Context(), cmdRef{target: "ws-zram", id: "cmd-1"})
	if err != nil {
		t.Fatalf("Memory: %v", err)
	}
	wantAnon := int64(3000<<20) - vmHostMinResidentBytes
	wantHeld := int64(3400<<20) - vmHostMinResidentBytes
	if mem.Anon != wantAnon || mem.Held() != wantHeld {
		t.Fatalf("Memory = %+v (held=%d), want Anon=%d Held=%d (real host VM RAM)",
			mem, mem.Held(), wantAnon, wantHeld)
	}

	// Even when the caller passes n=0 (or tiny n=1 MiB), quiescent VM fallback
	// reclaim must push ALL reclaimable host VM RAM (3000 - 64 = 2936 MiB).
	if err := ru.Reclaim(t.Context(), cmdRef{target: "ws-zram", id: "cmd-1"}, 0); err != nil {
		t.Fatalf("Reclaim(0): %v", err)
	}
	inner.mu.Lock()
	if len(inner.reclaimCalls) != 1 || inner.reclaimCalls[0].n != wantAnon {
		inner.mu.Unlock()
		t.Fatalf("host reclaim calls = %+v, want single reclaim of %d bytes", inner.reclaimCalls, wantAnon)
	}
	inner.mu.Unlock()
}

func TestVMCommandInspectTraceSampleDiagnoseAndProfile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	originRepo := t.TempDir()
	runGitTest(t, originRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(originRepo, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, originRepo, "add", ".")
	runGitTest(t, originRepo, "commit", "-m", "init")
	baseCommit := runGitTest(t, originRepo, "rev-parse", "HEAD")

	guestBase, err := os.MkdirTemp("/tmp", "hb-guest-diag-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(guestBase) })
	if err := os.Chmod(guestBase, 0o755); err != nil {
		t.Fatal(err)
	}
	guestWork := filepath.Join(guestBase, "work")
	guestState := filepath.Join(guestBase, "state")
	if err := os.MkdirAll(guestWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(guestState, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, guestWork, "clone", originRepo, "app")
	if os.Geteuid() == 0 {
		sp := fake.BaseImage(nil).Spec.Normalized()
		_ = filepath.Walk(guestWork, func(p string, _ os.FileInfo, err error) error {
			if err == nil {
				_ = os.Chown(p, sp.UID, sp.GID)
			}
			return nil
		})
	}

	sockDir, err := os.MkdirTemp("/tmp", "hb-vmdiag-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ctrlLn, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlLn.Close()

	guestProf := fake.NewProfiler()
	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:   guestWork,
		StateDir:  guestState,
		Inspector: fake.Inspector{},
		Profiler:  guestProf,
	})
	if err != nil {
		t.Fatalf("guestd.NewServer: %v", err)
	}
	go func() { _ = srv.ServeControl(ctx, ctrlLn) }()

	guestClient := guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{
		guestd.ControlPort: ctrlSock,
	}))
	wsID := "ws-vm-diag"
	resolver := &testGuestResolver{clients: map[string]*guestd.Client{wsID: guestClient}}
	rt := runtime.NewGuestRuntime(resolver)

	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	hostProf := fake.NewProfiler()
	// Deliberately leave host Inspector nil to prove VM diagnostics route through
	// guestd via WorkspaceRuntime rather than host inspect.Linux.
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:             dir,
		NodeID:          "n1",
		Host:            "worker1",
		Store:           store,
		BaseImage:       fake.BaseImage(store),
		Units:           &fake.Units{},
		Runtime:         rt,
		Profiler:        hostProf,
		System:          fake.NewSystem(),
		AllowLocalRepos: true,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	baseSnap := "demo-g1"
	if err := store.Create(ctx, "bases/demo/g1"); err != nil {
		t.Fatal(err)
	}
	if err := store.Snapshot(ctx, "bases/demo/g1", baseSnap); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.bases[baseSnap] = &pb.Base{
		Id:         baseSnap,
		Project:    "demo",
		Generation: 1,
		State:      warm,
		Repos:      []*pb.BaseRepo{{Repo: "app", Commit: baseCommit}},
	}
	eng.setBaseImage(baseSnap, eng.baseImageKey())
	eng.mu.Unlock()

	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:    wsID,
		Agent: "test-agent",
		Project: &pb.HostedProject{
			Name:  "demo",
			Repos: []*pb.Repo{{Id: "app", Url: originRepo, Branch: "main"}},
		},
	}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsID,
		Repo:        "app",
		Args:        []string{"/bin/sh", "-c", "sleep 30"},
	})
	if err != nil {
		t.Fatalf("Engine.Exec: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		eng.step(ctx)
		if cur, ok := eng.Command(cmd.Id); ok {
			if cur.State == running {
				break
			}
			if !api.Live(cur.State) {
				t.Fatalf("command %s ended before running: state=%v reason=%q", cmd.Id, cur.State, cur.Reason)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for command %s to start running", cmd.Id)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 1. Inspect routes through guestd and returns live guest processes.
	ins, err := eng.Inspect(ctx, &pb.InspectCommandRequest{Id: cmd.Id})
	if err != nil {
		t.Fatalf("Engine.Inspect(vm): %v", err)
	}
	if ins.CommandId != cmd.Id || len(ins.Procs) == 0 {
		t.Fatalf("unexpected VM inspect result: %+v", ins)
	}

	// 2. Trace routes through guestd and streams chunks.
	var gotTraceSummary *pb.TraceSummary
	if err := eng.Trace(ctx, &pb.TraceCommandRequest{
		Id:   cmd.Id,
		Kind: pb.TraceKind_TRACE_KIND_STACKS,
	}, func(ch *pb.TraceCommandChunk) error {
		if ch.Summary != nil {
			gotTraceSummary = ch.Summary
		}
		return nil
	}); err != nil {
		t.Fatalf("Engine.Trace(vm): %v", err)
	}
	if gotTraceSummary == nil || gotTraceSummary.Raw == "" {
		t.Fatalf("expected trace summary from guestd, got %+v", gotTraceSummary)
	}

	// 3. Sample routes through guestd and annotates Hostname with worker + VM
	// workspace, and the sample is kept so labeled.
	var gotSample *pb.ProcessSample
	var gotSeq int32
	if err := eng.SampleCommand(ctx, &pb.SampleCommandRequest{
		Id:              cmd.Id,
		DurationSeconds: 1,
	}, "laptop", func(ch *pb.SampleCommandChunk) error {
		if ch.Sample != nil {
			gotSample = ch.Sample
		}
		if ch.Done {
			gotSeq = ch.Kept.GetSeq()
		}
		return nil
	}); err != nil {
		t.Fatalf("Engine.SampleCommand(vm): %v", err)
	}
	if gotSample == nil || len(gotSample.Procs) == 0 {
		t.Fatalf("expected ProcessSample from guestd, got %+v", gotSample)
	}
	if wantHost := "worker1 (vm:" + wsID + ")"; gotSample.Hostname != wantHost {
		t.Fatalf("sample Hostname = %q, want %q", gotSample.Hostname, wantHost)
	}
	if gotSeq != 1 {
		t.Fatalf("final sample chunk seq = %d, want 1", gotSeq)
	}
	kept, err := eng.PendingSamples()
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || kept[0].Seq != 1 || kept[0].Sample.GetHostname() != gotSample.Hostname || kept[0].By.GetHost() != "laptop" {
		t.Fatalf("kept samples = %+v, want sample 1 from laptop labeled %q", kept, gotSample.Hostname)
	}

	// 4. CommandProfile queries the guest's always-on eBPF profiler live over vsock.
	// The guest's only sample comes before all of the host's, in one bucket.
	sampledAt := time.Now().Truncate(5 * time.Second)
	guestProf.Store.Record(profiler.Sample{
		CommandID: cmd.Id,
		Timestamp: sampledAt,
		Comm:      "python3",
		Frames: []profiler.ResolvedFrame{
			{Name: "_PyEval_EvalFrameDefault", FrameType: "native"},
			{Name: "hot_loop", FrameType: "python"},
		},
	})
	prof, err := eng.CommandProfile(cmd.Id, &pb.GetProfileRequest{
		Target: &pb.GetProfileRequest_CommandId{CommandId: cmd.Id},
	})
	if err != nil {
		t.Fatalf("Engine.CommandProfile(vm): %v", err)
	}
	if !prof.Active || !prof.Live || prof.TotalSamples != 1 {
		t.Fatalf("unexpected live VM CommandProfile: active=%v live=%v samples=%d note=%q", prof.Active, prof.Live, prof.TotalSamples, prof.StatusNote)
	}

	// 4b. NodeProfile counts the VM's CPU time once, as the host measured it,
	// and shows it as what ran inside.
	for range 4 {
		hostProf.Store.Record(profiler.Sample{
			VM:        wsID,
			Timestamp: sampledAt.Add(time.Second),
			Comm:      "fc_vcpu 0",
			Process:   "firecracker",
			Frames:    []profiler.ResolvedFrame{{Name: "vcpu_run", FrameType: "native"}, {Name: "ioctl", FrameType: "native"}},
		})
	}
	hostProf.Store.Record(profiler.Sample{
		Timestamp: sampledAt.Add(time.Second),
		Comm:      "tokio-rt-worker",
		Process:   "machined",
		Frames:    []profiler.ResolvedFrame{{Name: "serve_read", FrameType: "native"}},
	})
	nodeProfile := func(req *pb.GetProfileRequest) (*pb.CommandProfile, []string) {
		t.Helper()
		req.Target = &pb.GetProfileRequest_Node{Node: "worker1"}
		p, err := eng.NodeProfile(ctx, "worker1", req)
		if err != nil {
			t.Fatalf("Engine.NodeProfile: %v", err)
		}
		var stacks []string
		for _, st := range p.Stacks {
			stacks = append(stacks, fmt.Sprintf("%s %d", flame.Fold(p.Frames, st), st.Samples))
		}
		return p, stacks
	}
	ranInVM := "python3;_PyEval_EvalFrameDefault;hot_loop 4"
	p, stacks := nodeProfile(&pb.GetProfileRequest{})
	if want := []string{ranInVM, "machined;serve_read 1"}; !p.Active || p.TotalSamples != 5 || p.MatchedSamples != 5 || !slices.Equal(stacks, want) {
		t.Fatalf("NodeProfile: active=%v total=%d matched=%d stacks=%q, want 5 samples of %q", p.Active, p.TotalSamples, p.MatchedSamples, stacks, want)
	}
	if len(p.Vms) != 1 || p.Vms[0].Id != wsID || p.Vms[0].Samples != 4 || p.Vms[0].Note != "" {
		t.Fatalf("NodeProfile's VMs = %v, want %s with 4 samples", p.Vms, wsID)
	}
	if _, stacks := nodeProfile(&pb.GetProfileRequest{Query: "hot_loop"}); !slices.Equal(stacks, []string{ranInVM}) {
		t.Fatalf("NodeProfile(query=hot_loop) = %q, want %q", stacks, ranInVM)
	}

	// The VM's profile is inside it. Kept while the VM is up, it still says what
	// ran once the VM cannot be asked, and is not counted twice meanwhile.
	eng.keepVMProfiles(ctx)
	if _, stacks := nodeProfile(&pb.GetProfileRequest{Comm: "python3"}); !slices.Equal(stacks, []string{ranInVM}) {
		t.Fatalf("NodeProfile with the VM's profile kept = %q, want %q", stacks, ranInVM)
	}
	// Its waits are what its own threads say, live and kept.
	waited := func(when string) {
		t.Helper()
		p, stacks := nodeProfile(&pb.GetProfileRequest{Kind: pb.ProfileKind_PROFILE_KIND_WAIT})
		if want := []string{"python3;pipe_read_[k] 1500"}; p.TotalSamples != 1500 || !slices.Equal(stacks, want) {
			t.Fatalf("NodeProfile of waits %s = %d ms of %q (note %q), want %q", when, p.TotalSamples, stacks, p.StatusNote, want)
		}
	}
	guestProf.Waits.Record(profiler.Sample{
		CommandID: cmd.Id,
		Timestamp: sampledAt.Add(2 * time.Second),
		Since:     sampledAt.Add(500 * time.Millisecond),
		Waited:    1500,
		Comm:      "python3",
		Frames:    []profiler.ResolvedFrame{{Name: "pipe_read", FrameType: "kernel"}},
	})
	waited("of a VM that is up")
	eng.keepVMProfiles(ctx)
	resolver.mu.Lock()
	delete(resolver.clients, wsID)
	resolver.mu.Unlock()
	waited("after the VM stopped")
	if p, stacks := nodeProfile(&pb.GetProfileRequest{Comm: "python3"}); !slices.Equal(stacks, []string{ranInVM}) || p.Vms[0].Note != "" {
		t.Fatalf("NodeProfile after the VM stopped = %q (VMs %v), want %q", stacks, p.Vms, ranInVM)
	}
	resolver.mu.Lock()
	resolver.clients[wsID] = guestClient
	resolver.mu.Unlock()

	// 5. StopWith --diagnose collects guest sample + inspection before stopping,
	//    and synchronously snapshots + persists the guest eBPF profile BEFORE
	//    returning so immediate VM teardown cannot race persistence.
	stopped, err := eng.StopWith(ctx, cmd.Id, Intervention{
		Comment:  "checking VM diagnostics on stop",
		Diagnose: true,
		Host:     "laptop",
	})
	if err != nil {
		t.Fatalf("StopWith(diagnose): %v", err)
	}
	if len(stopped.Interventions) != 1 || !stopped.Interventions[0].Diagnosed || stopped.Interventions[0].DiagnosticsError != "" {
		t.Fatalf("unexpected VM intervention diagnostics: %+v", stopped.Interventions)
	}

	// Immediately tear down guestd (simulating instant `hotbed session end`):
	// the profile must ALREADY be persisted on disk with no polling delay.
	_ = ctrlLn.Close()
	profPath, _ := eng.profilePath(cmd.Id)
	if _, statErr := os.Stat(profPath); statErr != nil {
		t.Fatalf("guest command profile not persisted synchronously on stop at %s: %v", profPath, statErr)
	}
	persisted, err := eng.CommandProfile(cmd.Id, &pb.GetProfileRequest{
		Target: &pb.GetProfileRequest_CommandId{CommandId: cmd.Id},
	})
	if err != nil {
		t.Fatalf("Engine.CommandProfile(persisted vm): %v", err)
	}
	if persisted.Live || persisted.TotalSamples != 1 {
		t.Fatalf("unexpected persisted VM CommandProfile: live=%v samples=%d", persisted.Live, persisted.TotalSamples)
	}

	waits, err := eng.CommandProfile(cmd.Id, &pb.GetProfileRequest{
		Target: &pb.GetProfileRequest_CommandId{CommandId: cmd.Id},
		Kind:   pb.ProfileKind_PROFILE_KIND_WAIT,
	})
	if err != nil {
		t.Fatalf("Engine.CommandProfile(persisted vm, waits): %v", err)
	}
	if waits.Live || waits.TotalSamples != 1500 {
		t.Fatalf("unexpected persisted waits: live=%v ms=%d note=%q", waits.Live, waits.TotalSamples, waits.StatusNote)
	}

	// 6. Ended VM command returns CONFLICT suggesting `hotbed profile`.
	_, err = eng.Inspect(ctx, &pb.InspectCommandRequest{Id: cmd.Id})
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Code != api.CodeConflict {
		t.Fatalf("Inspect(ended vm) err = %v, want CONFLICT", err)
	}
	if !strings.Contains(ae.Suggestion, "hotbed profile") {
		t.Fatalf("ended VM inspect should suggest hotbed profile, got suggestion=%q", ae.Suggestion)
	}
}

func TestVMCommandGuestOOMAndPeakMemoryTelemetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, _, _, now := parkEngine(t)

	for _, tc := range []struct {
		name         string
		id           string
		status       runtime.CommandStatus
		wantReason   string
		wantFailure  string
		wantExitCode *int32
	}{
		{
			name: "main process OOM killed in guest",
			id:   "guest-oom-main",
			status: runtime.CommandStatus{
				ID:         "guest-oom-main",
				Exited:     true,
				ExitCode:   137,
				Signal:     9,
				OOMKilled:  true,
				Result:     "oom-kill",
				MemoryAnon: 0,
				MemoryPeak: 7 << 30,
				CPUUsec:    120000,
			},
			wantReason:   "killed by the OOM killer (signal 9; peak 7.0 GiB)",
			wantFailure:  "oom",
			wantExitCode: nil,
		},
		{
			name: "child process OOM killed under shell",
			id:   "guest-oom-child",
			status: runtime.CommandStatus{
				ID:         "guest-oom-child",
				Exited:     true,
				ExitCode:   137,
				Signal:     0,
				OOMKilled:  true,
				Result:     "oom-kill",
				MemoryAnon: 0,
				MemoryPeak: 6 << 30,
			},
			wantReason:   "killed by the OOM killer (exit 137; peak 6.0 GiB)",
			wantFailure:  "oom",
			wantExitCode: func() *int32 { v := int32(137); return &v }(),
		},
		// The VM's end is never passed off as the command's own: cladefsd
		// letting a stalled VM go SIGKILLs Firecracker, and the command
		// was reported "killed by signal 9".
		{
			name:        "VM killed by a signal under it",
			id:          "vm-signal",
			status:      runtime.CommandStatus{ID: "vm-signal", Exited: true, VMExit: &unit.VMExit{Signal: 9, Result: "signal"}},
			wantReason:  "its VM was killed by signal 9",
			wantFailure: "vm",
		},
		{
			name:        "VM killed by the host's OOM killer",
			id:          "vm-oom",
			status:      runtime.CommandStatus{ID: "vm-oom", Exited: true, VMExit: &unit.VMExit{Signal: 9, Result: "oom-kill", OOMKilled: true}},
			wantReason:  "its VM was killed by the host's OOM killer",
			wantFailure: "vm",
		},
		{
			name:        "VM lost cladefsd",
			id:          "vm-158",
			status:      runtime.CommandStatus{ID: "vm-158", Exited: true, VMExit: &unit.VMExit{ExitCode: 158, Result: "exit-code"}},
			wantReason:  "its VM ended: firecracker exited 158: lost connection to cladefsd (or VM process was frozen past quarantine deadline)",
			wantFailure: "vm",
		},
		{
			name:        "VM gone",
			id:          "vm-gone",
			status:      runtime.CommandStatus{ID: "vm-gone", Exited: true, VMExit: &unit.VMExit{Gone: true}},
			wantReason:  "its VM stopped while it ran",
			wantFailure: "vm",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Seed a previously synced repo tree on workspace "a" so we verify
			// that a VM exit invalidates recorded sync state (issue #17) while
			// normal/OOM command exits leave it intact.
			const baseSHA = "1111111111111111111111111111111111111111"
			const syncedTree = "2222222222222222222222222222222222222222"
			e.mu.Lock()
			if w, ok := e.workspaces["a"]; ok {
				w.ws().Repos = []*pb.WorkspaceRepo{{
					Repo:         "app",
					BaseCommit:   baseSHA,
					Head:         syncedTree,
					Tree:         syncedTree,
					FilesChanged: 5,
				}}
			}
			e.mu.Unlock()

			c := e.newCommand(&pb.CommandRecord{
				Command: &pb.Command{
					Id:          tc.id,
					WorkspaceId: "a",
					State:       running,
					Kind:        "run",
				},
			})
			e.mu.Lock()
			e.commands[tc.id] = c
			e.mu.Unlock()

			st := guestState(tc.status, unit.MemoryUse{Anon: tc.status.MemoryAnon, Swap: tc.status.MemorySwap})
			e.observe(ctx, c, st, *now)

			e.mu.Lock()
			wsRepo := e.workspaces["a"].ws().Repos[0]
			gotTree, gotHead, gotBase, gotChanged := wsRepo.Tree, wsRepo.Head, wsRepo.BaseCommit, wsRepo.FilesChanged
			e.mu.Unlock()
			if gotBase != baseSHA {
				t.Fatalf("BaseCommit = %q, want %q", gotBase, baseSHA)
			}
			if tc.status.VMExit != nil {
				if gotTree != "" || gotHead != "" || gotChanged != 0 {
					t.Fatalf("VM exit must invalidate workspace sync: got tree=%q head=%q changed=%d", gotTree, gotHead, gotChanged)
				}
			} else if gotTree != syncedTree {
				t.Fatalf("non-VM exit must keep synced tree %q, got %q", syncedTree, gotTree)
			}

			got := c.cmd()
			if got.State != failed {
				t.Fatalf("state = %v, want failed", got.State)
			}
			if got.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", got.Reason, tc.wantReason)
			}
			if got.MemoryBytes != tc.status.MemoryPeak {
				t.Fatalf("MemoryBytes = %d, want %d", got.MemoryBytes, tc.status.MemoryPeak)
			}
			if c.rec.PeakMemoryBytes != tc.status.MemoryPeak {
				t.Fatalf("PeakMemoryBytes = %d, want %d", c.rec.PeakMemoryBytes, tc.status.MemoryPeak)
			}
			if tc.wantExitCode == nil && got.ExitCode != nil {
				t.Fatalf("ExitCode = %d, want nil", *got.ExitCode)
			}
			if tc.wantExitCode != nil && (got.ExitCode == nil || *got.ExitCode != *tc.wantExitCode) {
				t.Fatalf("ExitCode = %v, want %d", got.ExitCode, *tc.wantExitCode)
			}
			events, err := e.Events(0, 10000)
			if err != nil {
				t.Fatal(err)
			}
			var finished *pb.FinishedCommand
			for _, ev := range events {
				if ch := ev.GetCommand(); ch != nil && ch.Command.Id == tc.id && ch.Finished != nil {
					finished = ch.Finished
				}
			}
			if finished == nil || finished.Failure != tc.wantFailure {
				t.Fatalf("finished = %+v, want failure %q", finished, tc.wantFailure)
			}
		})
	}
}

func TestObserveMachinedSigkillReportsHostOOM(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sigkillDetail := "machine ended: failed: firecracker exited with signal: 9 (SIGKILL)"

	t.Run("kernel oom_kill counter increment", func(t *testing.T) {
		e, _, _, now := parkEngine(t)
		e.mu.Lock()
		c := e.newCommand(&pb.CommandRecord{
			Command: &pb.Command{Id: "vm-kernel-oom", WorkspaceId: "a", State: running, Kind: "run"},
		})
		c.startOOMKills = 2
		c.hasStartOOMKills = true
		c.rec.PeakMemoryBytes = 4 << 30
		e.oomKills = 3
		e.commands[c.cmd().Id] = c
		e.mu.Unlock()

		st := guestState(runtime.CommandStatus{
			ID:     c.cmd().Id,
			Exited: true,
			VMExit: &unit.VMExit{ExitCode: 1, Result: "failed", Detail: sigkillDetail},
		}, unit.MemoryUse{})
		e.observe(ctx, c, st, *now)

		if got, want := c.cmd().Reason, "its VM was killed by the host's OOM killer (peak 4.0 GiB)"; got != want {
			t.Fatalf("reason = %q, want %q", got, want)
		}
	})

	t.Run("host memory pressure / systemd-oomd", func(t *testing.T) {
		e, _, _, now := parkEngine(t)
		e.mu.Lock()
		c := e.newCommand(&pb.CommandRecord{
			Command: &pb.Command{Id: "vm-oomd", WorkspaceId: "a", State: running, Kind: "run"},
		})
		c.rec.PeakMemoryBytes = 4 << 30
		e.memPressureHolding = true
		e.commands[c.cmd().Id] = c
		e.mu.Unlock()

		st := guestState(runtime.CommandStatus{
			ID:     c.cmd().Id,
			Exited: true,
			VMExit: &unit.VMExit{ExitCode: 1, Result: "failed", Detail: sigkillDetail},
		}, unit.MemoryUse{})
		e.observe(ctx, c, st, *now)

		if got, want := c.cmd().Reason, "its VM was killed by the host's OOM killer (peak 4.0 GiB)"; got != want {
			t.Fatalf("reason = %q, want %q", got, want)
		}
	})

	t.Run("healthy host sigkill stays non-OOM", func(t *testing.T) {
		e, _, _, now := parkEngine(t)
		e.mu.Lock()
		c := e.newCommand(&pb.CommandRecord{
			Command: &pb.Command{Id: "vm-plain-kill", WorkspaceId: "a", State: running, Kind: "run"},
		})
		c.startOOMKills = 2
		c.hasStartOOMKills = true
		e.oomKills = 2
		e.commands[c.cmd().Id] = c
		e.mu.Unlock()

		st := guestState(runtime.CommandStatus{
			ID:     c.cmd().Id,
			Exited: true,
			VMExit: &unit.VMExit{ExitCode: 1, Result: "failed", Detail: sigkillDetail},
		}, unit.MemoryUse{})
		e.observe(ctx, c, st, *now)

		if strings.Contains(c.cmd().Reason, "OOM") {
			t.Fatalf("unexpected OOM reason on healthy host: %q", c.cmd().Reason)
		}
	})
}

// Board 16691: when the host swaps out Firecracker guest pages while guest
// swap is 0, vmAdjustedMemory must surface hostMem.Swap / nLive even when
// guestAnon sits near hostAnon or within vmHostMinResidentBytes.
func TestVMAdjustedMemorySurfacesHostSwap(t *testing.T) {
	t.Parallel()
	ru := newGuestExecutor(t.Context(), &reclaimSpyRuntime{}, &fake.Units{}, 0, 0)
	ru.mu.Lock()
	ru.cmds["hotbed-c1"] = &rtCmd{wsID: "ws-1", cmdID: "c1"}
	ru.cmds["hotbed-c2"] = &rtCmd{wsID: "ws-1", cmdID: "c2"}
	ru.mu.Unlock()

	// Two live commands in ws-1: host has 2.5 GiB anon + 1.0 GiB swap;
	// guest reports 2.48 GiB anon and 0 swap (within vmHostMinResidentBytes of hostAnon).
	got := ru.vmAdjustedMemory("ws-1", 2480<<20, 0, unit.MemoryUse{Anon: 2500 << 20, Swap: 1000 << 20}, true)
	wantSwap := int64(500 << 20)
	if got.Swap != wantSwap {
		t.Fatalf("vmAdjustedMemory Swap = %d, want %d (hostMem.Swap / nLive)", got.Swap, wantSwap)
	}
}

type strictMemUnits struct {
	*hostVMReclaimUnits
}

func (s strictMemUnits) Memory(cg string) (unit.MemoryUse, error) {
	s.mu.Lock()
	m, ok := s.vmMem[cg]
	s.mu.Unlock()
	if !ok {
		return unit.MemoryUse{}, os.ErrNotExist
	}
	return m, nil
}

// Board 14974: machined places Firecracker VMs in direct cgroups under
// /sys/fs/cgroup/machined-vms/machined-vm-hotbed-vm-<wsID>-<pid>-<seq> rather
// than systemd hotbed-vm-<wsID> units. guestExecutor must discover those
// cgroups so host VM memory/swap accounting and reclaim work on machined nodes.
func TestGuestExecutorDiscoversMachinedVMCgroup(t *testing.T) {
	t.Parallel()
	cgRoot := t.TempDir()
	machinedBase := filepath.Join(cgRoot, "machined-vms")
	cg1Name := "machined-vm-hotbed-vm-ws-mac1-2113456-941"
	cg1Dir := filepath.Join(machinedBase, cg1Name)
	if err := os.MkdirAll(cg1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg1Dir, "cgroup.procs"), []byte("2631993\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cg1Rel := "/machined-vms/" + cg1Name

	inner := &hostVMReclaimUnits{
		Units: &fake.Units{},
		// No systemd unit for hotbed-vm-ws-mac1 (matches real machined hosts).
		vmMem: map[string]unit.MemoryUse{
			cg1Rel: {Anon: 6 << 30, Swap: 2 << 30},
		},
	}
	spy := &reclaimSpyRuntime{
		statuses: map[string]map[string]runtime.CommandStatus{
			"ws-mac1": {
				"cmd-1": {ID: "cmd-1", Running: true, MemoryAnon: 1 << 30, MemorySwap: 0},
			},
		},
	}
	ru := newGuestExecutor(t.Context(), spy, strictMemUnits{inner}, 0, 0)
	ru.cgroupRoot = cgRoot
	ru.machinedCgroupBase = machinedBase
	t.Cleanup(ru.Close)

	// Memory() must discover the machined cgroup and surface host anon + swap.
	mem, err := ru.Memory(t.Context(), cmdRef{target: "ws-mac1", id: "cmd-1"})
	if err != nil {
		t.Fatalf("Memory: %v", err)
	}
	if wantHeld := int64(8<<30) - vmHostMinResidentBytes; mem.Held() < wantHeld {
		t.Fatalf("Memory.Held() = %d, want >= %d (anon=%d swap=%d)", mem.Held(), wantHeld, mem.Anon, mem.Swap)
	}

	// Reclaim() must write to the discovered machined cgroup.
	ru.isVMQuiescent = func(string) bool { return true }
	if err := ru.Reclaim(t.Context(), cmdRef{target: "ws-mac1", id: "cmd-1"}, 1<<30); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if len(inner.reclaimCalls) != 1 || inner.reclaimCalls[0].cg != cg1Rel {
		t.Fatalf("reclaimCalls = %+v, want 1 call targeting %s", inner.reclaimCalls, cg1Rel)
	}

	// After VM restart under a new seq, stale cgroup returns ErrNotExist and
	// vmHostMemory re-discovers the new machined cgroup automatically.
	if err := os.RemoveAll(cg1Dir); err != nil {
		t.Fatal(err)
	}
	delete(inner.vmMem, cg1Rel)
	cg2Name := "machined-vm-hotbed-vm-ws-mac1-2113456-999"
	cg2Dir := filepath.Join(machinedBase, cg2Name)
	if err := os.MkdirAll(cg2Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg2Dir, "cgroup.procs"), []byte("2639999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cg2Rel := "/machined-vms/" + cg2Name
	inner.vmMem[cg2Rel] = unit.MemoryUse{Anon: 4 << 30, Swap: 1 << 30}

	gotCG, gotMem, ok := ru.vmHostMemory(t.Context(), "ws-mac1")
	if !ok || gotCG != cg2Rel || gotMem.Held() != 5<<30 {
		t.Fatalf("vmHostMemory after restart = (%q, %+v, %v), want (%q, 5GiB, true)", gotCG, gotMem, ok, cg2Rel)
	}
}

// TestPeakMemoryBytesExcludesReclaimablePageCache ensures that a command's
// recorded PeakMemoryBytes (used by CI to estimate future --mem placement)
// tracks only its non-reclaimable working set (anon), never reclaimable file
// page cache from guest memory.peak, Firecracker host RSS, or systemd
// MemoryCurrent. Host admission/reclaim still sees PeakHeldBytes.
func TestPeakMemoryBytesExcludesReclaimablePageCache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, u, _, now := parkEngine(t)

	// 1. VM command: 500 MiB guest anon, 11 GiB Firecracker host RSS (page cache),
	//    16 GiB guest cgroup memory.peak (page cache). Normal exit.
	vmCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id:          "vm-page-cache",
			WorkspaceId: "a",
			State:       running,
			Kind:        "run",
		},
	})
	e.mu.Lock()
	e.commands[vmCmd.cmd().Id] = vmCmd
	e.mu.Unlock()

	const (
		guestAnon  = 500 << 20
		vmHostAnon = 11 << 30
		guestPeak  = 16 << 30
	)
	liveSt := guestState(
		runtime.CommandStatus{
			ID:         "vm-page-cache",
			Running:    true,
			MemoryAnon: guestAnon,
			MemoryPeak: guestPeak,
		},
		unit.MemoryUse{Anon: vmHostAnon, Swap: 0},
	)
	e.observe(ctx, vmCmd, liveSt, *now)
	if vmCmd.rec.PeakMemoryBytes != guestAnon {
		t.Fatalf("live VM PeakMemoryBytes = %d, want guestAnon %d (not page-cache peak/host RSS)", vmCmd.rec.PeakMemoryBytes, int64(guestAnon))
	}
	if vmCmd.rec.PeakHeldBytes != vmHostAnon {
		t.Fatalf("live VM PeakHeldBytes = %d, want vmHostAnon %d", vmCmd.rec.PeakHeldBytes, int64(vmHostAnon))
	}

	exitSt := guestState(
		runtime.CommandStatus{
			ID:         "vm-page-cache",
			Exited:     true,
			ExitCode:   0,
			Result:     "success",
			MemoryAnon: 0,
			MemoryPeak: guestPeak,
		},
		unit.MemoryUse{Anon: vmHostAnon, Swap: 0},
	)
	e.observe(ctx, vmCmd, exitSt, now.Add(time.Second))
	if vmCmd.rec.PeakMemoryBytes != guestAnon {
		t.Fatalf("exited VM PeakMemoryBytes = %d, want guestAnon %d (must not fold non-OOM memory.peak)", vmCmd.rec.PeakMemoryBytes, int64(guestAnon))
	}

	// 2. Host cgroup command: 400 MiB memory.stat anon, 12 GiB systemd MemoryCurrent
	//    (file page cache). PeakMemoryBytes must track anon, not MemoryCurrent.
	hostCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id:          "host-page-cache",
			WorkspaceId: "a",
			State:       running,
			Kind:        "run",
		},
		Cgroup: "/hotbed.slice/hotbed-c-host-page-cache.service",
	})
	e.mu.Lock()
	e.commands[hostCmd.cmd().Id] = hostCmd
	e.mu.Unlock()

	const hostAnon = 400 << 20
	u.SetAnon("hotbed-c-host-page-cache", hostAnon)
	e.observe(ctx, hostCmd, unit.State{
		Loaded:  true,
		Running: true,
		Cgroup:  hostCmd.rec.Cgroup,
		Memory:  12 << 30, // MemoryCurrent includes file cache
	}, *now)
	if hostCmd.rec.PeakMemoryBytes != hostAnon {
		t.Fatalf("host cgroup PeakMemoryBytes = %d, want hostAnon %d (not MemoryCurrent)", hostCmd.rec.PeakMemoryBytes, int64(hostAnon))
	}
}

// TestPeakMemoryBytesSurvivesWorkerRestart verifies that a running command's
// PeakMemoryBytes and PeakHeldBytes are not lost when the worker restarts or
// auto-upgrades mid-run, and that guestd's MemoryAnonPeak also bridges peaks
// that occurred while the worker was down or between poll ticks (#20074).
func TestPeakMemoryBytesSurvivesWorkerRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := t.TempDir()
	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)
	nowVal := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	newEng := func() *Engine {
		e, err := NewEngine(ctx, EngineConfig{
			Dir:       dir,
			NodeID:    "n1",
			Host:      "worker1",
			Store:     store,
			BaseImage: fake.BaseImage(store),
			Units:     units,
			System:    fake.NewSystem(),
			Now:       func() time.Time { return nowVal },
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}

	// 1. Ungraceful restart (no Close) after a large peak (12 GiB anon / 13 GiB held):
	//    observe must already have persisted the high-water mark to worker.db.
	// 2. Graceful restart (Close) after a small incremental growth (<32 MiB, <15s):
	//    Close must flush the unpersisted peak before shutting down.
	e1 := newEng()

	bigCmd := e1.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id:          "build-big-peak",
			WorkspaceId: "ws1",
			State:       running,
			Kind:        "build",
		},
	})
	smallCmd := e1.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id:          "build-small-delta",
			WorkspaceId: "ws1",
			State:       running,
			Kind:        "build",
		},
	})
	e1.mu.Lock()
	e1.commands[bigCmd.cmd().Id] = bigCmd
	e1.saveCommand(bigCmd, change{what: "admitted"})
	e1.commands[smallCmd.cmd().Id] = smallCmd
	e1.saveCommand(smallCmd, change{what: "admitted"})
	e1.mu.Unlock()

	const (
		bigPeakAnon = 12 << 30
		bigPeakHeld = 13 << 30
		lateAnon    = 3 << 30
		smallBase   = 500 << 20
		smallPeak   = 510 << 20 // +10 MiB (< 32 MiB threshold) within 2s (< 15s interval)
	)
	e1.observe(ctx, bigCmd, guestState(
		runtime.CommandStatus{ID: "build-big-peak", Running: true, MemoryAnon: bigPeakAnon, MemoryPeak: 16 << 30},
		unit.MemoryUse{Anon: bigPeakHeld},
	), nowVal)

	// Confirm bigPeakAnon was persisted to SQLite immediately (survives crash without Close).
	var gotCrashRec *pb.CommandRecord
	if err := e1.db.all("command", func() proto.Message { return &pb.CommandRecord{} }, func(m proto.Message) {
		r := m.(*pb.CommandRecord)
		if r.Command.Id == "build-big-peak" {
			gotCrashRec = r
		}
	}); err != nil {
		t.Fatal(err)
	}
	if gotCrashRec == nil || gotCrashRec.PeakMemoryBytes != bigPeakAnon || gotCrashRec.PeakHeldBytes != bigPeakHeld {
		t.Fatalf("persisted record before Close = %+v, want PeakMemoryBytes=%d PeakHeldBytes=%d", gotCrashRec, int64(bigPeakAnon), int64(bigPeakHeld))
	}

	// Small command: first sample persists 500 MiB, second sample (+10 MiB, +2s)
	// stays in memory until graceful Close() flushes it.
	e1.observe(ctx, smallCmd, guestState(
		runtime.CommandStatus{ID: "build-small-delta", Running: true, MemoryAnon: smallBase},
		unit.MemoryUse{Anon: smallBase},
	), nowVal)
	nowVal = nowVal.Add(2 * time.Second)
	e1.observe(ctx, smallCmd, guestState(
		runtime.CommandStatus{ID: "build-small-delta", Running: true, MemoryAnon: smallPeak},
		unit.MemoryUse{Anon: smallPeak},
	), nowVal)

	if err := e1.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen a fresh engine on the same worker.db (simulating worker restart / auto-upgrade).
	e2 := newEng()
	t.Cleanup(func() { _ = e2.Close() })

	e2.mu.Lock()
	reloadedBig := e2.commands["build-big-peak"]
	reloadedSmall := e2.commands["build-small-delta"]
	e2.mu.Unlock()
	if reloadedBig == nil || reloadedSmall == nil {
		t.Fatalf("reloaded commands missing: big=%v small=%v", reloadedBig, reloadedSmall)
	}
	if reloadedBig.rec.PeakMemoryBytes != bigPeakAnon || reloadedBig.rec.PeakHeldBytes != bigPeakHeld {
		t.Fatalf("reloaded big peaks = (%d, %d), want (%d, %d)",
			reloadedBig.rec.PeakMemoryBytes, reloadedBig.rec.PeakHeldBytes, int64(bigPeakAnon), int64(bigPeakHeld))
	}
	if reloadedSmall.rec.PeakMemoryBytes != smallPeak {
		t.Fatalf("reloaded small PeakMemoryBytes = %d, want %d (flushed on Close)", reloadedSmall.rec.PeakMemoryBytes, int64(smallPeak))
	}

	// Late-run polls only see 3 GiB, then exit: ended MemoryBytes must still be 12 GiB.
	nowVal = nowVal.Add(5 * time.Second)
	e2.observe(ctx, reloadedBig, guestState(
		runtime.CommandStatus{ID: "build-big-peak", Running: true, MemoryAnon: lateAnon, MemoryPeak: 16 << 30},
		unit.MemoryUse{Anon: lateAnon},
	), nowVal)
	nowVal = nowVal.Add(5 * time.Second)
	e2.observe(ctx, reloadedBig, guestState(
		runtime.CommandStatus{ID: "build-big-peak", Exited: true, ExitCode: 0, Result: "success", MemoryAnon: 0, MemoryPeak: 16 << 30},
		unit.MemoryUse{Anon: lateAnon},
	), nowVal)
	if reloadedBig.cmd().MemoryBytes != bigPeakAnon {
		t.Fatalf("ended build-big-peak MemoryBytes = %d, want %d", reloadedBig.cmd().MemoryBytes, int64(bigPeakAnon))
	}

	// 3. Guestd MemoryAnonPeak bridges a spike that occurred while the worker was
	//    down (or between polls), without letting reclaimable MemoryPeak poison it.
	const guestSpikeAnon = 11 << 30
	e2.observe(ctx, reloadedSmall, guestState(
		runtime.CommandStatus{
			ID:             "build-small-delta",
			Exited:         true,
			ExitCode:       0,
			Result:         "success",
			MemoryAnon:     lateAnon,
			MemoryAnonPeak: guestSpikeAnon,
			MemoryPeak:     20 << 30, // page cache — must NOT be used on normal exit
		},
		unit.MemoryUse{Anon: lateAnon},
	), nowVal)
	if reloadedSmall.cmd().MemoryBytes != guestSpikeAnon {
		t.Fatalf("ended build-small-delta MemoryBytes = %d, want guestd MemoryAnonPeak %d", reloadedSmall.cmd().MemoryBytes, int64(guestSpikeAnon))
	}
}

func TestEngineFileOpsViaGuestRuntimeErrorCodes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	workDir := filepath.Join(dir, "guest-work")
	repoDir := filepath.Join(workDir, "demo")
	if err := os.MkdirAll(filepath.Join(repoDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ok.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "sub", "item.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("", "hb-vmfile-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  workDir,
		StateDir: filepath.Join(dir, "guest-state"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { _ = srv.ServeControl(ctx, ln) }()

	resolver := &testGuestResolver{
		clients: map[string]*guestd.Client{
			"ws-vmfiles": guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})),
		},
	}
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:       filepath.Join(dir, "worker-data"),
		NodeID:    "n-vmfiles",
		Host:      "vmfiles-host",
		Store:     store,
		BaseImage: fake.BaseImage(store),
		Units:     &fake.Units{},
		System:    fake.NewSystem(),
		Runtime:   runtime.NewGuestRuntime(resolver),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	eng.mu.Lock()
	eng.workspaces["ws-vmfiles"] = &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{
				Id:      "ws-vmfiles",
				State:   idle,
				Runtime: runtime.KindVM,
				Repos:   []*pb.WorkspaceRepo{{Repo: "demo"}},
			},
			Volume: "vol-vmfiles",
		},
	}
	eng.mu.Unlock()

	if _, err := eng.File(ctx, "ws-vmfiles", "demo/missing.txt"); api.CodeOf(err) != api.CodeNotFound {
		t.Fatalf("Engine.File missing via VM: code = %s (%v), want %s", api.CodeOf(err), err, api.CodeNotFound)
	}
	if _, err := eng.File(ctx, "ws-vmfiles", "demo/sub"); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("Engine.File dir via VM: code = %s (%v), want %s", api.CodeOf(err), err, api.CodeInvalidArgs)
	}
	if _, err := eng.PutFile(ctx, &pb.PutFileRequest{
		WorkspaceId: "ws-vmfiles",
		Path:        "/work/demo/no-such-dir/f.txt",
		Data:        []byte("hi"),
	}); api.CodeOf(err) != api.CodeNotFound {
		t.Fatalf("Engine.PutFile missing parent via VM: code = %s (%v), want %s", api.CodeOf(err), err, api.CodeNotFound)
	}
	if _, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{
		WorkspaceId: "ws-vmfiles",
		Path:        "/work/demo/missing.txt",
	}); api.CodeOf(err) != api.CodeNotFound {
		t.Fatalf("Engine.DeleteFile missing via VM: code = %s (%v), want %s", api.CodeOf(err), err, api.CodeNotFound)
	}
	if _, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{
		WorkspaceId: "ws-vmfiles",
		Path:        "/work/demo/sub",
	}); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("Engine.DeleteFile non-empty dir via VM: code = %s (%v), want %s", api.CodeOf(err), err, api.CodeInvalidArgs)
	}
}

func TestIsUserStartErrorIncludesE2BIG(t *testing.T) {
	t.Parallel()
	if !isUserStartError(fmt.Errorf("fork/exec /usr/bin/bash: %w", syscall.E2BIG)) {
		t.Fatal("isUserStartError(syscall.E2BIG) = false, want true")
	}
	if !isUserStartError(connect.NewError(connect.CodeInternal, "start command: fork/exec /usr/bin/bash: argument list too long")) {
		t.Fatal("isUserStartError(guestd E2BIG message) = false, want true")
	}
	if isUserStartError(connect.NewError(connect.CodeInternal, "start command: unexpected cgroup failure")) {
		t.Fatal("isUserStartError(internal cgroup failure) = true, want false")
	}
}
