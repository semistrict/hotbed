package runtime_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/semistrict/hotbed/internal/api"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/gen/guestd/v1/guestdv1connect"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/unit"
)

type fakeResolver struct {
	mu      sync.Mutex
	clients map[string]*guestd.Client
	stopped map[string]bool
	makeFn  func(wsID string) (*guestd.Client, error)
}

func (f *fakeResolver) EnsureVM(ctx context.Context, wsID string, _ unit.VMBoot) (*guestd.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.clients[wsID]; ok {
		return c, nil
	}
	c, err := f.makeFn(wsID)
	if err != nil {
		return nil, err
	}
	f.clients[wsID] = c
	return c, nil
}

func (f *fakeResolver) ClientFor(wsID string) (*guestd.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.clients[wsID]
	if !ok {
		return nil, errors.New("vm not running")
	}
	return c, nil
}

func (f *fakeResolver) StopVM(ctx context.Context, wsID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.clients, wsID)
	f.stopped[wsID] = true
	return nil
}

func TestGuestRuntimeEndToEnd(t *testing.T) {
	workDir := t.TempDir()
	sockDir, err := os.MkdirTemp("", "rt-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)

	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  workDir,
		StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	paths := map[uint32]string{}
	for _, port := range []uint32{guestd.ControlPort, guestd.ShellPort, guestd.TCPProxyPort} {
		p := filepath.Join(sockDir, fmt.Sprintf("p%d.sock", port))
		ln, err := net.Listen("unix", p)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		paths[port] = p
		switch port {
		case guestd.ControlPort:
			go func() { _ = srv.ServeControl(ctx, ln) }()
		case guestd.ShellPort:
			go func() { _ = srv.ServeShell(ctx, ln) }()
		case guestd.TCPProxyPort:
			go func() { _ = srv.ServeTCPProxy(ctx, ln) }()
		}
	}

	res := &fakeResolver{
		clients: map[string]*guestd.Client{},
		stopped: map[string]bool{},
		makeFn: func(wsID string) (*guestd.Client, error) {
			return guestd.NewClient(guestd.UnixMapDialer(paths)), nil
		},
	}

	var rt runtime.WorkspaceRuntime = runtime.NewGuestRuntime(res)
	if rt.Kind() != runtime.KindVM {
		t.Fatalf("Kind: got %q want %q", rt.Kind(), runtime.KindVM)
	}
	if err := rt.EnsureReady(ctx, "ws-1"); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	if err := rt.StartCommand(ctx, "ws-1", runtime.CommandSpec{
		ID:   "c1",
		Argv: []string{"/bin/sh", "-c", "echo runtime-ok"},
		Dir:  workDir,
	}); err != nil {
		t.Fatalf("StartCommand: %v", err)
	}
	var out bytes.Buffer
	if _, err := rt.StreamLogs(ctx, "ws-1", "c1", 0, true, &out); err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	if strings.TrimSpace(out.String()) != "runtime-ok" {
		t.Fatalf("unexpected log: %q", out.String())
	}
	sts, err := rt.StatusMany(ctx, "ws-1", []string{"c1"})
	if err != nil {
		t.Fatalf("StatusMany: %v", err)
	}
	if !sts["c1"].Exited || sts["c1"].ExitCode != 0 {
		t.Fatalf("unexpected status: %+v", sts["c1"])
	}
	if err := rt.Teardown(ctx, "ws-1"); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if !res.stopped["ws-1"] {
		t.Fatal("expected StopVM to be called")
	}
	if _, err := rt.StatusMany(ctx, "ws-1", nil); err == nil {
		t.Fatal("expected error after Teardown")
	}
	_ = time.Second
}

type deadVMResolver struct {
	*fakeResolver
	exited map[string]int
}

func (d *deadVMResolver) VMExit(_ context.Context, wsID string) (unit.VMExit, bool) {
	code, ok := d.exited[wsID]
	return unit.VMExit{ExitCode: code}, ok
}

// A runtime.VMExitReporter, as the worker's VM backend must be for a dead
// VM's commands to end rather than stay running forever.
var _ runtime.VMExitReporter = (*deadVMResolver)(nil)

func TestGuestRuntimeDeadVMStatusAndStop(t *testing.T) {
	// Point client at a closed Unix socket so every vsock RPC fails with ECONNREFUSED.
	closedSock := filepath.Join(t.TempDir(), "dead.sock")
	deadClient := guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{
		guestd.ControlPort: closedSock,
	}))
	res := &deadVMResolver{
		fakeResolver: &fakeResolver{
			clients: map[string]*guestd.Client{"ws-dead": deadClient},
			stopped: map[string]bool{},
		},
		exited: map[string]int{"ws-dead": 158},
	}
	rt := runtime.NewGuestRuntime(res)
	ctx := context.Background()

	sts, err := rt.StatusMany(ctx, "ws-dead", []string{"c1", "c2"})
	if err != nil {
		t.Fatalf("StatusMany on dead VM returned error: %v", err)
	}
	// Each command ended with its VM, with no exit of its own: the VM's exit
	// is the VM's, never passed off as the command's.
	for _, id := range []string{"c1", "c2"} {
		st := sts[id]
		want := runtime.CommandStatus{ID: id, Exited: true, VMExit: &unit.VMExit{ExitCode: 158}}
		if !reflect.DeepEqual(st, want) {
			t.Fatalf("status[%s] = %+v (VMExit %+v), want %+v (VMExit %+v)", id, st, st.VMExit, want, want.VMExit)
		}
	}
	if err := rt.StopCommand(ctx, "ws-dead", "c1", time.Second); err != nil {
		t.Fatalf("StopCommand on dead VM returned error: %v", err)
	}
}

type oomVMResolver struct {
	*fakeResolver
	ensureCalls int
	reclaimHits int
}

func (o *oomVMResolver) EnsureVM(ctx context.Context, wsID string, _ unit.VMBoot) (*guestd.Client, error) {
	o.mu.Lock()
	o.ensureCalls++
	o.mu.Unlock()
	return o.fakeResolver.EnsureVM(ctx, wsID, unit.VMBoot{})
}

func (o *oomVMResolver) VMExit(ctx context.Context, wsID string) (unit.VMExit, bool) {
	if ctx.Err() != nil {
		return unit.VMExit{}, false
	}
	if wsID == "ws-oom" {
		return unit.VMExit{Signal: 9, Result: "oom-kill", OOMKilled: true}, true
	}
	return unit.VMExit{}, false
}

// TestGuestRuntimeStatusManyDetectsOOMAfterGuestDeadlineExceeded guards against
// #17032: when guestd's vsock StatusMany hangs until the caller's 3s deadline
// expires (e.g. host OOM-killed Firecracker), vmExit must NOT inherit the
// expired context or the command stays "running" forever until hotbed stop.
func TestGuestRuntimeStatusManyDetectsOOMAfterGuestDeadlineExceeded(t *testing.T) {
	// A dialer that blocks until ctx expires, mimicking a wedged/dead vsock
	// after Firecracker is killed.
	hangingClient := guestd.NewClient(func(ctx context.Context, _ uint32) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	base := &fakeResolver{clients: map[string]*guestd.Client{"ws-oom": hangingClient}}
	res := &oomVMResolver{fakeResolver: base}
	rt := runtime.NewGuestRuntime(res)

	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	got, err := rt.StatusMany(shortCtx, "ws-oom", []string{"cmd-oom"})
	if err != nil {
		t.Fatalf("StatusMany after guestd timeout returned err = %v, want VMExit OOMKilled", err)
	}
	st, ok := got["cmd-oom"]
	if !ok || !st.Exited || st.VMExit == nil || !st.VMExit.OOMKilled {
		t.Fatalf("StatusMany = %+v, want Exited with VMExit.OOMKilled=true", st)
	}
}

type fakeGuestHandler struct {
	guestdv1connect.UnimplementedGuestServiceHandler
	reclaimUnimplemented bool
	reclaimSeen          int
	statuses             map[string]*guestdv1.CommandStatus
}

func (f *fakeGuestHandler) StartCommand(_ context.Context, req *guestdv1.StartCommandRequest) (*guestdv1.CommandStatus, error) {
	return &guestdv1.CommandStatus{
		Id:      req.Id,
		State:   guestdv1.CommandState_COMMAND_STATE_RUNNING,
		MainPid: 42,
	}, nil
}

func (f *fakeGuestHandler) Status(_ context.Context, req *guestdv1.StatusRequest) (*guestdv1.StatusResponse, error) {
	out := make(map[string]*guestdv1.CommandStatus, len(req.Ids))
	for _, id := range req.Ids {
		if st, ok := f.statuses[id]; ok {
			out[id] = st
		}
	}
	return &guestdv1.StatusResponse{Commands: out}, nil
}

func (f *fakeGuestHandler) Reclaim(_ context.Context, _ *guestdv1.ReclaimRequest) (*guestdv1.ReclaimResponse, error) {
	f.reclaimSeen++
	if f.reclaimUnimplemented {
		return nil, connect.NewError(connect.CodeUnimplemented, "reclaim not implemented")
	}
	return &guestdv1.ReclaimResponse{}, nil
}

func TestGuestRuntimeOOMStatusEnsureVMAndReclaim(t *testing.T) {
	ctx := context.Background()
	closedSock := filepath.Join(t.TempDir(), "dead.sock")
	deadClient := guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{
		guestd.ControlPort: closedSock,
	}))

	// Start a minimal Connect server on a unix socket to test StartCommand -> EnsureVM
	// recovery and Reclaim (including CodeUnimplemented compatibility with older guestd).
	sockDir, err := os.MkdirTemp("", "rt-rec-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	fakeHandler := &fakeGuestHandler{}
	cs := connect.NewServer()
	guestdv1connect.RegisterGuestServiceHandler(cs, fakeHandler)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	liveClient := guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{
		guestd.ControlPort: ctrlSock,
	}))

	res := &oomVMResolver{
		fakeResolver: &fakeResolver{
			clients: map[string]*guestd.Client{
				"ws-oom":  deadClient,
				"ws-live": liveClient,
			},
			stopped: map[string]bool{},
		},
	}
	rt := runtime.NewGuestRuntime(res)

	// 1. StatusMany reports the host OOM kill of the VM as the VM's end, not
	// as the command's own OOM kill or signal.
	sts, err := rt.StatusMany(ctx, "ws-oom", []string{"c1"})
	if err != nil {
		t.Fatalf("StatusMany on OOM VM: %v", err)
	}
	st := sts["c1"]
	wantVM := unit.VMExit{Signal: 9, Result: "oom-kill", OOMKilled: true}
	if !st.Exited || st.OOMKilled || st.Signal != 0 || st.ExitCode != 0 || st.VMExit == nil || *st.VMExit != wantVM {
		t.Fatalf("OOM status = %+v (VMExit %+v), want Exited with VMExit %+v and no exit of its own", st, st.VMExit, wantVM)
	}

	// 2. StartCommand always goes through EnsureVM (not bypassing it via ClientFor),
	// so a dead VM gets detected/rebooted instead of dialing a stale vsock client.
	if err := rt.StartCommand(ctx, "ws-live", runtime.CommandSpec{
		ID:   "c-new",
		Argv: []string{"true"},
		Dir:  "/work",
	}); err != nil {
		t.Fatalf("StartCommand: %v", err)
	}
	if res.ensureCalls != 1 {
		t.Fatalf("StartCommand called EnsureVM %d times, want 1", res.ensureCalls)
	}

	// 3. Reclaim calls GuestService.Reclaim and ignores Unimplemented from older guestd binaries.
	if err := rt.Reclaim(ctx, "ws-live", "c-new", 1<<20); err != nil {
		t.Fatalf("Reclaim (OK): %v", err)
	}
	fakeHandler.reclaimUnimplemented = true
	if err := rt.Reclaim(ctx, "ws-live", "", 0); err != nil {
		t.Fatalf("Reclaim (Unimplemented compat): %v", err)
	}
	if fakeHandler.reclaimSeen != 2 {
		t.Fatalf("reclaimSeen = %d, want 2", fakeHandler.reclaimSeen)
	}

	// 4. StatusMany forwards in-guest OOM, signal, result, and peak memory fields.
	fakeHandler.statuses = map[string]*guestdv1.CommandStatus{
		"c-guest-oom": {
			Id:             "c-guest-oom",
			State:          guestdv1.CommandState_COMMAND_STATE_EXITED,
			ExitCode:       137,
			Signal:         9,
			OomKilled:      true,
			Result:         "oom-kill",
			MemoryAnon:     0,
			MemoryPeak:         7 << 30,
			MemorySwapPeak:     1 << 30,
			WorkDiskTotalBytes: 256 << 30,
			WorkDiskAvailBytes: 512 << 20,
			CpuUsec:            250000,
		},
	}
	guestSts, err := rt.StatusMany(ctx, "ws-live", []string{"c-guest-oom"})
	if err != nil {
		t.Fatalf("StatusMany(ws-live): %v", err)
	}
	gst := guestSts["c-guest-oom"]
	if !gst.Exited || !gst.OOMKilled || gst.Signal != 9 || gst.Result != "oom-kill" || gst.MemoryPeak != 7<<30 || gst.MemorySwapPeak != 1<<30 ||
		gst.WorkDiskTotalBytes != 256<<30 || gst.WorkDiskAvailBytes != 512<<20 {
		t.Fatalf("guest OOM status = %+v", gst)
	}
}

type errGuestHandler struct {
	guestdv1connect.UnimplementedGuestServiceHandler
	putErr error
}

func (e *errGuestHandler) PutFile(_ context.Context, _ *guestdv1.PutFileRequest) (*guestdv1.PutFileResponse, error) {
	return nil, e.putErr
}

// TestGuestRuntimeMapsGuestConnectErrors verifies that bare Connect errors
// returned by hotbed-guestd over vsock are mapped into structured *api.Error
// codes at the GuestRuntime boundary instead of leaking raw Connect errors
// into httpx/api.FromConnect (which turns NotFound/InvalidArgument/
// FailedPrecondition into CodeInternal + daemon ERROR logs, PermissionDenied
// into CodeNotAuthorized, and vsock Unavailable into CodeControllerUnreachable).
func TestGuestRuntimeMapsGuestConnectErrors(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	repoDir := filepath.Join(workDir, "demo")
	if err := os.MkdirAll(filepath.Join(repoDir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "plain.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "subdir", "child.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("", "rt-err-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  workDir,
		StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	realSock := filepath.Join(sockDir, "real.sock")
	realLn, err := net.Listen("unix", realSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = realLn.Close() })
	go func() { _ = srv.ServeControl(ctx, realLn) }()

	// Second socket backed by errGuestHandler to inject arbitrary Connect codes.
	injSock := filepath.Join(sockDir, "inj.sock")
	injLn, err := net.Listen("unix", injSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = injLn.Close() })
	inj := &errGuestHandler{}
	cs := connect.NewServer()
	guestdv1connect.RegisterGuestServiceHandler(cs, inj)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	injSrv := &http.Server{Handler: mux}
	go func() { _ = injSrv.Serve(injLn) }()
	t.Cleanup(func() { _ = injSrv.Close() })

	deadSock := filepath.Join(sockDir, "dead.sock")
	res := &fakeResolver{
		clients: map[string]*guestd.Client{
			"ws-real": guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: realSock})),
			"ws-inj":  guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: injSock})),
			"ws-dead": guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: deadSock})),
		},
		stopped: map[string]bool{},
	}
	rt := runtime.NewGuestRuntime(res)

	// 1. PutFile with missing parent directory -> CodeNotFound (not CodeInternal).
	_, err = rt.PutFile(ctx, "ws-real", runtime.PutFileSpec{
		Path: "/work/demo/no-such-dir/file.txt",
		Data: []byte("abc"),
	})
	if got := api.CodeOf(err); got != api.CodeNotFound {
		t.Fatalf("PutFile missing parent: code = %s (%v), want %s", got, err, api.CodeNotFound)
	}

	// 2. PutFile whose parent is a regular file -> CodeInvalidArgs.
	_, err = rt.PutFile(ctx, "ws-real", runtime.PutFileSpec{
		Path: "/work/demo/plain.txt/child",
		Data: []byte("abc"),
	})
	if got := api.CodeOf(err); got != api.CodeInvalidArgs {
		t.Fatalf("PutFile parent not dir: code = %s (%v), want %s", got, err, api.CodeInvalidArgs)
	}

	// 3. DeleteFile on missing file -> CodeNotFound.
	_, err = rt.DeleteFile(ctx, "ws-real", "/work/demo/missing.txt", false, false)
	if got := api.CodeOf(err); got != api.CodeNotFound {
		t.Fatalf("DeleteFile missing: code = %s (%v), want %s", got, err, api.CodeNotFound)
	}

	// 4. DeleteFile on non-empty directory without recursive -> CodeInvalidArgs.
	_, err = rt.DeleteFile(ctx, "ws-real", "/work/demo/subdir", false, false)
	if got := api.CodeOf(err); got != api.CodeInvalidArgs {
		t.Fatalf("DeleteFile non-empty dir: code = %s (%v), want %s", got, err, api.CodeInvalidArgs)
	}

	// 5. GetFile on missing file -> CodeNotFound; on directory -> CodeInvalidArgs.
	_, err = rt.GetFile(ctx, "ws-real", "demo", "", "missing.txt")
	if got := api.CodeOf(err); got != api.CodeNotFound {
		t.Fatalf("GetFile missing: code = %s (%v), want %s", got, err, api.CodeNotFound)
	}
	_, err = rt.GetFile(ctx, "ws-real", "demo", "", "subdir")
	if got := api.CodeOf(err); got != api.CodeInvalidArgs {
		t.Fatalf("GetFile dir: code = %s (%v), want %s", got, err, api.CodeInvalidArgs)
	}

	// 6. ListFiles on missing repo -> CodeNotFound.
	_, err = rt.ListFiles(ctx, "ws-real", []runtime.RepoRef{{Repo: "no-such-repo"}})
	if got := api.CodeOf(err); got != api.CodeNotFound {
		t.Fatalf("ListFiles missing repo: code = %s (%v), want %s", got, err, api.CodeNotFound)
	}

	// 7. DownloadFiles on missing path -> CodeNotFound.
	err = rt.DownloadFiles(ctx, "ws-real", []string{"/work/demo/missing.txt"}, func(*pb.FileArchiveChunk) error { return nil })
	if got := api.CodeOf(err); got != api.CodeNotFound {
		t.Fatalf("DownloadFiles missing: code = %s (%v), want %s", got, err, api.CodeNotFound)
	}

	// 8. SendInput on unknown command -> CodeNotFound; on non-TTY command -> CodeConflict.
	err = rt.SendInput(ctx, "ws-real", "no-such-cmd", []byte("hi"))
	if got := api.CodeOf(err); got != api.CodeNotFound {
		t.Fatalf("SendInput missing cmd: code = %s (%v), want %s", got, err, api.CodeNotFound)
	}
	if err := rt.StartCommand(ctx, "ws-real", runtime.CommandSpec{
		ID:   "c-notty",
		Argv: []string{"/bin/sh", "-c", "true"},
		Dir:  workDir,
	}); err != nil {
		t.Fatalf("StartCommand: %v", err)
	}
	err = rt.SendInput(ctx, "ws-real", "c-notty", []byte("hi"))
	if got := api.CodeOf(err); got != api.CodeConflict {
		t.Fatalf("SendInput non-tty cmd: code = %s (%v), want %s", got, err, api.CodeConflict)
	}

	// 9. Guest OS PermissionDenied maps to CodeInvalidArgs (never CodeNotAuthorized).
	inj.putErr = connect.NewError(connect.CodePermissionDenied, "open /etc/shadow: permission denied")
	_, err = rt.PutFile(ctx, "ws-inj", runtime.PutFileSpec{Path: "/etc/shadow", Data: []byte("x")})
	if got := api.CodeOf(err); got != api.CodeInvalidArgs {
		t.Fatalf("PutFile permission denied: code = %s (%v), want %s", got, err, api.CodeInvalidArgs)
	}

	// 10. Real guest Internal error stays CodeInternal.
	inj.putErr = connect.NewError(connect.CodeInternal, "disk i/o error")
	_, err = rt.PutFile(ctx, "ws-inj", runtime.PutFileSpec{Path: "/work/demo/x", Data: []byte("x")})
	if got := api.CodeOf(err); got != api.CodeInternal {
		t.Fatalf("PutFile internal error: code = %s (%v), want %s", got, err, api.CodeInternal)
	}

	// 11. Dead vsock (Unavailable) maps to retryable CodeWorkspaceFailed, never CodeControllerUnreachable.
	_, err = rt.PutFile(ctx, "ws-dead", runtime.PutFileSpec{Path: "/work/demo/x", Data: []byte("x"), Append: true})
	ae := api.FromConnect(err)
	if ae.Code != api.CodeWorkspaceFailed || !ae.Retryable {
		t.Fatalf("PutFile dead vsock: got %+v, want retryable %s", ae, api.CodeWorkspaceFailed)
	}

	// 12. Caller-cancelled context stays context.Canceled (not WorkspaceFailed).
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	_, err = rt.PutFile(canceledCtx, "ws-dead", runtime.PutFileSpec{Path: "/work/demo/x", Data: []byte("x"), Append: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("PutFile canceled ctx: got %v, want context.Canceled", err)
	}
}
