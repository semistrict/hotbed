package vm

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/guestd"
)

type fakeVMM struct {
	mu           sync.Mutex
	running      map[string]bool
	deactivating map[string]bool
	exited       map[string]int
	customStatus map[string]ProcessStatus
	lastSpec     map[string]LaunchSpec
	booted       map[string]Booted
	onBoot       func(m Machine, spec LaunchSpec, cfg Config) error
	onStop       func(ctx context.Context, unit string) error
	onKill       func(ctx context.Context, unit string) error
	onFree       func(ctx context.Context, m Machine, b Booted)
	stopCalls    []string
	killCalls    []string
	canKill      bool
}

func newFakeVMM() *fakeVMM {
	return &fakeVMM{
		running:      map[string]bool{},
		deactivating: map[string]bool{},
		exited:       map[string]int{},
		customStatus: map[string]ProcessStatus{},
		lastSpec:     map[string]LaunchSpec{},
		booted:       map[string]Booted{},
	}
}

func (f *fakeVMM) Boot(_ context.Context, m Machine, spec LaunchSpec, cfg Config) (Booted, error) {
	f.mu.Lock()
	onBoot := f.onBoot
	f.mu.Unlock()
	if onBoot != nil {
		if err := onBoot(m, spec, cfg); err != nil {
			return Booted{}, err
		}
	}
	vcpus, memMiB := spec.VCPUs, spec.MemMiB
	if vcpus <= 0 {
		vcpus = cfg.DefaultVCPUs
	}
	if memMiB <= 0 {
		memMiB = cfg.DefaultMemMiB
	}
	b := Booted{
		VsockUDS: filepath.Join(m.Dir, "vsock.sock"),
		VCPUs:    vcpus,
		MemMiB:   memMiB,
	}
	f.mu.Lock()
	f.running[m.Unit] = true
	delete(f.deactivating, m.Unit)
	delete(f.exited, m.Unit)
	f.lastSpec[m.Unit] = spec
	f.booted[m.Unit] = b
	f.mu.Unlock()
	return b, nil
}

func (f *fakeVMM) Stop(ctx context.Context, unit string) error {
	f.mu.Lock()
	f.stopCalls = append(f.stopCalls, unit)
	onStop := f.onStop
	f.mu.Unlock()
	if onStop != nil {
		return onStop(ctx, unit)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, unit)
	delete(f.deactivating, unit)
	delete(f.customStatus, unit)
	f.exited[unit] = 0
	return nil
}

func (f *fakeVMM) Kill(ctx context.Context, unit string) error {
	f.mu.Lock()
	canKill := f.canKill
	onKill := f.onKill
	if canKill || onKill != nil {
		f.killCalls = append(f.killCalls, unit)
	}
	f.mu.Unlock()
	if onKill != nil {
		return onKill(ctx, unit)
	}
	if !canKill {
		return ErrNoKill
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, unit)
	delete(f.deactivating, unit)
	f.exited[unit] = 137
	return nil
}

func (f *fakeVMM) Status(_ context.Context, unit string) (ProcessStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.customStatus[unit]; ok {
		return st, nil
	}
	if f.running[unit] {
		return ProcessStatus{Loaded: true, Running: true}, nil
	}
	if f.deactivating[unit] {
		return ProcessStatus{Loaded: true, Deactivating: true}, nil
	}
	if code, ok := f.exited[unit]; ok {
		return ProcessStatus{Loaded: true, Exited: true, ExitCode: code}, nil
	}
	return ProcessStatus{}, nil
}

func (f *fakeVMM) List(_ context.Context, _ string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for name := range f.running {
		if strings.HasPrefix(name, "hotbed-vm-") && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for name := range f.deactivating {
		if strings.HasPrefix(name, "hotbed-vm-") && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (f *fakeVMM) Adopt(Machine, Booted) {}
func (f *fakeVMM) Free(ctx context.Context, m Machine, b Booted) {
	f.mu.Lock()
	onFree := f.onFree
	f.mu.Unlock()
	if onFree != nil {
		onFree(ctx, m, b)
	}
}
func (f *fakeVMM) Sweep(context.Context, map[string]bool) {
}

func shortSockDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "hb-vm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func TestManagerStartReconnectAndStop(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	workDir := t.TempDir()
	stateDir := t.TempDir()

	// Start a real guestd control server on a Unix socket.
	sockDir := shortSockDir(t)
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: workDir, StateDir: stateDir})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go func() { _ = srv.ServeControl(ctx, ln) }()
	defer ln.Close()

	// Fake host git-auth target socket.
	gaTarget := filepath.Join(sockDir, "git-cred.sock")
	gaLn, err := net.Listen("unix", gaTarget)
	if err != nil {
		t.Fatalf("listen git-auth target: %v", err)
	}
	defer gaLn.Close()
	go func() {
		for {
			c, err := gaLn.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("GIT_AUTH_BRIDGE_OK"))
			_ = c.Close()
		}
	}()

	// Pre-populate the _tools cache dir to verify Reconnect preserves it.
	toolsFile := filepath.Join(runDir, toolsDirName, "guestd-test.cpio")
	if err := os.MkdirAll(filepath.Dir(toolsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(toolsFile, []byte("fake-cpio"), 0o644); err != nil {
		t.Fatal(err)
	}

	fv := newFakeVMM()
	dialerFactory := func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}

	mgr, err := NewManager(Config{
		RunDir:          runDir,
		GitAuthHostSock: gaTarget,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 2 * time.Second,
	}, WithVMM(fv), WithDialerFactory(dialerFactory))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	inst, err := mgr.Start(ctx, LaunchSpec{
		ID:           "ws-abc",
		CellHostPath: "0/10",
		VCPUs:        3,
		MemMiB:       1536,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if inst.GuestCID != 3 {
		t.Fatalf("GuestCID = %d, want 3", inst.GuestCID)
	}
	if inst.VCPUs != 3 || inst.MemMiB != 1536 {
		t.Fatalf("instance size = %d vCPUs, %d MiB, want 3, 1536", inst.VCPUs, inst.MemMiB)
	}
	if b := inst.Boot; b.HealthChecks < 1 || b.Guest <= 0 || b.Total() != b.Prepare+b.Launch+b.Guest {
		t.Fatalf("instance boot = %+v, want a guest wait and at least one health check", b)
	}

	// Verify git-auth vsock bridge socket (<vsock>_5002) forwards to gaTarget.
	bridgeSock := fmt.Sprintf("%s_%d", inst.VsockUDS, guestd.GitAuthPort)
	conn, err := net.Dial("unix", bridgeSock)
	if err != nil {
		t.Fatalf("dial git-auth bridge %s: %v", bridgeSock, err)
	}
	got, _ := io.ReadAll(conn)
	_ = conn.Close()
	if string(got) != "GIT_AUTH_BRIDGE_OK" {
		t.Fatalf("git-auth bridge got %q", string(got))
	}

	// Simulate hotbed-worker restart: new Manager reconnects to surviving VM.
	mgr2, err := NewManager(Config{
		RunDir:          runDir,
		GitAuthHostSock: gaTarget,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 2 * time.Second,
	}, WithVMM(fv), WithDialerFactory(dialerFactory))
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	n, err := mgr2.Reconnect(ctx)
	if err != nil || n != 1 {
		t.Fatalf("Reconnect = (%d, %v), want (1, nil)", n, err)
	}
	if _, err := os.Stat(toolsFile); err != nil {
		t.Fatalf("Reconnect must preserve %s cache dir: %v", toolsDirName, err)
	}
	client, err := mgr2.ClientFor("ws-abc")
	if err != nil {
		t.Fatalf("ClientFor after reconnect: %v", err)
	}
	if got := mgr2.Get("ws-abc"); got.VCPUs != 3 || got.MemMiB != 1536 {
		t.Fatalf("reconnected size = %d vCPUs, %d MiB, want 3, 1536", got.VCPUs, got.MemMiB)
	}
	if _, err := client.Health(ctx); err != nil {
		t.Fatalf("Health after reconnect: %v", err)
	}

	// Stop cleans up instance and directory.
	if err := mgr2.Stop(ctx, "ws-abc", true); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(inst.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed after Stop", inst.Dir)
	}
}

type exitingVMM struct {
	exitCode int
	unloaded bool
}

func (e *exitingVMM) Boot(_ context.Context, m Machine, _ LaunchSpec, _ Config) (Booted, error) {
	_ = os.WriteFile(m.ConsoleLog, []byte("boom cladefsd lost\n"), 0o644)
	return Booted{VsockUDS: filepath.Join(m.Dir, "vsock.sock")}, nil
}
func (e *exitingVMM) Stop(context.Context, string) error { return nil }
func (e *exitingVMM) Kill(context.Context, string) error { return ErrNoKill }
func (e *exitingVMM) Status(context.Context, string) (ProcessStatus, error) {
	if e.unloaded {
		return ProcessStatus{}, nil
	}
	return ProcessStatus{Loaded: true, Exited: true, ExitCode: e.exitCode}, nil
}
func (e *exitingVMM) List(context.Context, string) ([]string, error) { return nil, nil }
func (e *exitingVMM) Adopt(Machine, Booted)                          {}
func (e *exitingVMM) Free(context.Context, Machine, Booted)          {}
func (e *exitingVMM) Sweep(context.Context, map[string]bool)         {}

func TestManagerStartFailsFastOnExit158(t *testing.T) {
	mgr, err := NewManager(Config{
		RunDir:         t.TempDir(),
		DisableNetwork: true,
		BootTimeout:    5 * time.Second,
	}, WithVMM(&exitingVMM{exitCode: ExitCodeCladefsdLost}))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	_, err = mgr.Start(context.Background(), LaunchSpec{
		ID:           "ws-fail",
		CellHostPath: "0/11",
	})
	if err == nil || !strings.Contains(err.Error(), "158") {
		t.Fatalf("expected fast exit 158 error, got: %v", err)
	}
}

// When guest PID 1 fails early and exits, machined drops the VM (Loaded=false).
// waitHealthy must fail fast with the console tail rather than polling for the
// full BootTimeout.
func TestManagerStartFailsFastWhenCleanExitUnloadsUnit(t *testing.T) {
	mgr, err := NewManager(Config{
		RunDir:         t.TempDir(),
		DisableNetwork: true,
		BootTimeout:    5 * time.Second,
	}, WithVMM(&exitingVMM{unloaded: true}))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	start := time.Now()
	_, err = mgr.Start(context.Background(), LaunchSpec{
		ID:           "ws-unloaded",
		CellHostPath: "0/12",
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected boot failure when VM unloaded, got nil")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("Start took %s, expected fail-fast well before 5s BootTimeout (err: %v)", elapsed, err)
	}
	if strings.Contains(err.Error(), "timed out waiting for hotbed-guestd") {
		t.Fatalf("expected unloaded-unit fail-fast error, not timeout: %v", err)
	}
	if !strings.Contains(err.Error(), "boom cladefsd lost") {
		t.Fatalf("expected console tail in error, got: %v", err)
	}
}

func TestWriteGuestTar(t *testing.T) {
	var baseBuf bytes.Buffer
	tw := tar.NewWriter(&baseBuf)
	_ = tw.WriteHeader(&tar.Header{Name: "etc/hostname", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4})
	_, _ = tw.Write([]byte("deb\n"))
	_ = tw.WriteHeader(&tar.Header{Name: "etc/resolv.conf", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
	_, _ = tw.Write([]byte("old"))
	_ = tw.Close()

	outTar := filepath.Join(t.TempDir(), "out.tar")
	if err := WriteGuestTar(&baseBuf, []string{"1.1.1.1"}, outTar); err != nil {
		t.Fatalf("WriteGuestTar: %v", err)
	}
	f, err := os.Open(outTar)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	seen := map[string]string{}
	var order []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		seen[hdr.Name] = string(b)
		order = append(order, hdr.Name)
	}
	if seen["etc/hostname"] != "deb\n" {
		t.Fatalf("hostname = %q, want the base image's", seen["etc/hostname"])
	}
	if seen["etc/resolv.conf"] != "nameserver 1.1.1.1\n" {
		t.Fatalf("resolv.conf = %q, want only the configured nameserver", seen["etc/resolv.conf"])
	}
	if _, ok := seen["work/"]; !ok {
		t.Fatalf("missing work/ directory in tar")
	}
	if n := strings.Count(strings.Join(order, "\n"), "etc/resolv.conf"); n != 1 {
		t.Fatalf("resolv.conf appears %d times in %q, want once", n, order)
	}
	for name := range seen {
		if strings.Contains(name, "hotbed-guestd") {
			t.Fatalf("guestd entry %q in guest tar: guestd boots from initramfs", name)
		}
	}
}

func startTestGuestd(t *testing.T) func(string) guestd.DialFunc {
	t.Helper()
	sockDir := shortSockDir(t)
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.ServeControl(ctx, ln) }()
	return func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}
}

func TestManagerStopPreservesMetadataWhenUnitStaysAlive(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	fv := newFakeVMM()
	fv.onStop = func(_ context.Context, _ string) error {
		return errors.New("stop timed out")
	}
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 100 * time.Millisecond,
	}, WithVMM(fv), WithDialerFactory(startTestGuestd(t)))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	inst, err := mgr.Start(ctx, LaunchSpec{
		ID:           "ws-stubborn",
		CellHostPath: "0/20",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := mgr.Stop(ctx, "ws-stubborn", true); err == nil {
		t.Fatal("expected Stop to fail while unit remains alive")
	}
	if _, err := os.Stat(filepath.Join(inst.Dir, "meta.json")); err != nil {
		t.Fatalf("expected meta.json preserved when Stop fails, got: %v", err)
	}
	if mgr.Get("ws-stubborn") == nil {
		t.Fatal("expected instance to remain tracked in Manager when Stop fails")
	}
	mgr.mu.Lock()
	cidOwner := mgr.usedCIDs[inst.GuestCID]
	mgr.mu.Unlock()
	if cidOwner != "ws-stubborn" {
		t.Fatalf("CID %d owner = %q, want ws-stubborn preserved while VM still alive", inst.GuestCID, cidOwner)
	}

	// Once Stop actually kills the unit, retry cleans up dir, instance, and CID.
	fv.mu.Lock()
	fv.onStop = nil
	fv.mu.Unlock()
	if err := mgr.Stop(ctx, "ws-stubborn", false); err != nil {
		t.Fatalf("retry Stop: %v", err)
	}
	if _, err := os.Stat(inst.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed after verified Stop", inst.Dir)
	}
	if mgr.Get("ws-stubborn") != nil {
		t.Fatal("expected instance removed after verified Stop")
	}
}

func TestManagerStopEscalatesToKillAndHonorsCancelledContext(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	fv := newFakeVMM()
	fv.canKill = true
	fv.onStop = func(stopCtx context.Context, name string) error {
		if stopCtx.Err() != nil {
			t.Errorf("Stop received cancelled context for %s: %v", name, stopCtx.Err())
			return stopCtx.Err()
		}
		return errors.New("graceful stop hung")
	}
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 100 * time.Millisecond,
	}, WithVMM(fv), WithDialerFactory(startTestGuestd(t)))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	inst, err := mgr.Start(ctx, LaunchSpec{
		ID:           "base-cladefs-vm-deadbeef",
		CellHostPath: "0/21",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Pass an ALREADY-CANCELLED caller context (the base-build abort bug):
	// Manager.Stop(..., syncFS=false) must still stop/kill the VM instead
	// of deleting meta.json while leaving it running.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := mgr.Stop(cancelledCtx, "base-cladefs-vm-deadbeef", false); err != nil {
		t.Fatalf("Stop(syncFS=false) with cancelled ctx should escalate to Kill and succeed: %v", err)
	}
	fv.mu.Lock()
	kills := slices.Clone(fv.killCalls)
	alive := fv.running[inst.UnitName]
	fv.mu.Unlock()
	if len(kills) != 1 || kills[0] != inst.UnitName {
		t.Fatalf("killCalls = %q, want [%s]", kills, inst.UnitName)
	}
	if alive {
		t.Fatalf("unit %s must not remain running", inst.UnitName)
	}
	if _, err := os.Stat(inst.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed after Kill confirmed dead", inst.Dir)
	}
}

func TestManagerForceStopEscalatesAfterStopTimeout(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	fv := newFakeVMM()
	fv.canKill = true
	fv.running["hotbed-vm-prov-stuck"] = true
	// Simulate DeleteMachine(Force: true) hanging until stopCtx expires (the
	// macOS machined-vm HVF wedge); forceStopUnit must still get a fresh budget
	// to check Status, invoke Kill, and verify the unit stopped.
	fv.onStop = func(stopCtx context.Context, name string) error {
		fv.mu.Lock()
		alive := fv.running[name]
		fv.mu.Unlock()
		if !alive {
			return nil
		}
		<-stopCtx.Done()
		return stopCtx.Err()
	}
	fv.onKill = func(killCtx context.Context, name string) error {
		if killCtx.Err() != nil {
			t.Errorf("Kill received expired context: %v", killCtx.Err())
			return killCtx.Err()
		}
		fv.mu.Lock()
		fv.running[name] = false
		fv.mu.Unlock()
		return nil
	}
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 100 * time.Millisecond,
	}, WithVMM(fv))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	stopCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := mgr.forceStopUnit(stopCtx, "hotbed-vm-prov-stuck"); err != nil {
		t.Fatalf("forceStopUnit after Stop timeout should escalate to Kill and succeed: %v", err)
	}
	fv.mu.Lock()
	kills := slices.Clone(fv.killCalls)
	alive := fv.running["hotbed-vm-prov-stuck"]
	fv.mu.Unlock()
	if !slices.Equal(kills, []string{"hotbed-vm-prov-stuck"}) {
		t.Fatalf("killCalls = %v, want [hotbed-vm-prov-stuck]", kills)
	}
	if alive {
		t.Fatal("unit remained alive after forceStopUnit escalation")
	}
}

// startPipeShutdownGuestd runs an in-memory guestd Health+Shutdown HTTP server
// over net.Pipe so shutdown timing tests run deterministically inside
// testing/synctest without racing real sockets or CPU scheduling (#19733).
func startPipeShutdownGuestd(shutdownFn func(context.Context) error) (func(string) guestd.DialFunc, func()) {
	conns := make(chan net.Conn)
	done := make(chan struct{})
	var closeOnce sync.Once
	closeLn := func() { closeOnce.Do(func() { close(done) }) }
	ln := &chanPipeListener{conns: conns, done: done, closeFn: closeLn}
	mux := http.NewServeMux()
	mux.HandleFunc("/guestd.v1.GuestService/Health", func(w http.ResponseWriter, r *http.Request) {
		// Drain request body before replying: guestd.Client sets DisableKeepAlives
		// (Connection: close), so http.Server closes the unbuffered net.Pipe right
		// after flushing headers, which otherwise races http.Transport.writeLoop
		// with "io: read/write on closed pipe" (#19786).
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/guestd.v1.GuestService/Shutdown", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if err := shutdownFn(r.Context()); err != nil {
			if r.Context().Err() != nil {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"internal","message":"sync failed"}`))
			return
		}
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: mux}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()
	dial := func(ctx context.Context, port uint32) (net.Conn, error) {
		if port != guestd.ControlPort {
			return nil, os.ErrNotExist
		}
		c1, c2 := net.Pipe()
		select {
		case conns <- c2:
			return c1, nil
		case <-done:
			_ = c1.Close()
			_ = c2.Close()
			return nil, net.ErrClosed
		case <-ctx.Done():
			_ = c1.Close()
			_ = c2.Close()
			return nil, ctx.Err()
		}
	}
	cleanup := func() {
		_ = srv.Close()
		closeLn()
		<-serveDone
	}
	return func(string) guestd.DialFunc { return dial }, cleanup
}

func TestManagerStopSyncFSWaitsBeyondShutdownTimeoutAndFailsOnSyncError(t *testing.T) {
	// 1. Sync takes 150ms (> 50ms ShutdownTimeout, < 2s SyncShutdownTimeout):
	// Stop(syncFS=true) must wait for full guest syscall.Sync() (board 11807).
	t.Run("waits past ShutdownTimeout within SyncShutdownTimeout", func(t *testing.T) {
		runDir := shortSockDir(t)
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			fv1 := newFakeVMM()
			var completed1 atomic.Bool
			dialer1, stopSrv1 := startPipeShutdownGuestd(func(ctx context.Context) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(150 * time.Millisecond):
					completed1.Store(true)
					return nil
				}
			})
			defer stopSrv1()
			mgr1, err := NewManager(Config{
				RunDir:              runDir,
				DisableNetwork:      true,
				BootTimeout:         5 * time.Second,
				ShutdownTimeout:     50 * time.Millisecond,
				SyncShutdownTimeout: 2 * time.Second,
			}, WithVMM(fv1), WithDialerFactory(dialer1))
			if err != nil {
				t.Fatalf("NewManager 1: %v", err)
			}
			inst1, err := mgr1.Start(ctx, LaunchSpec{
				ID:           "prov-slow-sync",
				CellHostPath: "0/30",
			})
			if err != nil {
				t.Fatalf("Start 1: %v", err)
			}
			start := time.Now()
			if err := mgr1.Stop(ctx, "prov-slow-sync", true); err != nil {
				t.Fatalf("Stop(syncFS=true) failed on slow sync within SyncShutdownTimeout: %v", err)
			}
			if took := time.Since(start); took < 150*time.Millisecond {
				t.Fatalf("Stop returned in %v, want >= 150ms (past 50ms ShutdownTimeout)", took)
			}
			if !completed1.Load() {
				t.Fatal("guest Shutdown(SyncFs=true) did not complete before VM was stopped")
			}
			if _, err := os.Stat(inst1.Dir); !os.IsNotExist(err) {
				t.Fatalf("expected %s removed after Stop", inst1.Dir)
			}
		})
	})

	// 2. Sync blocks past SyncShutdownTimeout: Stop(syncFS=true) must still
	// stop the VM and clean up metadata, AND return an error so callers never
	// snapshot a half-flushed cell to R2.
	t.Run("fails and stops VM when sync exceeds SyncShutdownTimeout", func(t *testing.T) {
		runDir := shortSockDir(t)
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			fv2 := newFakeVMM()
			var entered2, completed2 atomic.Bool
			release2 := make(chan struct{})
			defer close(release2)
			dialer2, stopSrv2 := startPipeShutdownGuestd(func(ctx context.Context) error {
				entered2.Store(true)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release2:
					completed2.Store(true)
					return nil
				}
			})
			defer stopSrv2()
			mgr2, err := NewManager(Config{
				RunDir:              runDir,
				DisableNetwork:      true,
				BootTimeout:         5 * time.Second,
				ShutdownTimeout:     50 * time.Millisecond,
				SyncShutdownTimeout: 80 * time.Millisecond,
			}, WithVMM(fv2), WithDialerFactory(dialer2))
			if err != nil {
				t.Fatalf("NewManager 2: %v", err)
			}
			inst2, err := mgr2.Start(ctx, LaunchSpec{
				ID:           "prov-timeout-sync",
				CellHostPath: "0/31",
			})
			if err != nil {
				t.Fatalf("Start 2: %v", err)
			}
			start := time.Now()
			if err := mgr2.Stop(ctx, "prov-timeout-sync", true); err == nil {
				t.Fatal("expected Stop(syncFS=true) to fail when guest sync timed out")
			}
			if took := time.Since(start); took < 80*time.Millisecond {
				t.Fatalf("Stop returned in %v, want >= 80ms SyncShutdownTimeout", took)
			}
			if !entered2.Load() {
				t.Fatal("expected Stop(syncFS=true) to invoke guest Shutdown")
			}
			if completed2.Load() {
				t.Fatal("expected timed-out sync not to have completed")
			}
			if st, _ := fv2.Status(ctx, inst2.UnitName); st.Alive() {
				t.Fatalf("VM unit %s must still be stopped after sync timeout", inst2.UnitName)
			}
			if _, err := os.Stat(inst2.Dir); !os.IsNotExist(err) {
				t.Fatalf("expected %s cleaned up after sync timeout stop", inst2.Dir)
			}
		})
	})

	// 3. Cancelled context with syncFS=true: must still stop VM cleanly AND
	// return a non-nil sync-skipped error.
	t.Run("cancelled context reports sync skipped and stops VM", func(t *testing.T) {
		runDir := shortSockDir(t)
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			fv3 := newFakeVMM()
			dialer3, stopSrv3 := startPipeShutdownGuestd(func(context.Context) error { return nil })
			defer stopSrv3()
			mgr3, err := NewManager(Config{
				RunDir:          runDir,
				DisableNetwork:  true,
				BootTimeout:     5 * time.Second,
				ShutdownTimeout: 50 * time.Millisecond,
			}, WithVMM(fv3), WithDialerFactory(dialer3))
			if err != nil {
				t.Fatalf("NewManager 3: %v", err)
			}
			inst3, err := mgr3.Start(ctx, LaunchSpec{
				ID:           "prov-cancel-sync",
				CellHostPath: "0/32",
			})
			if err != nil {
				t.Fatalf("Start 3: %v", err)
			}
			cancelledCtx, cancel := context.WithCancel(ctx)
			cancel()
			if err := mgr3.Stop(cancelledCtx, "prov-cancel-sync", true); err == nil {
				t.Fatal("expected Stop(syncFS=true) with cancelled ctx to report sync skipped")
			}
			if st, _ := fv3.Status(ctx, inst3.UnitName); st.Alive() {
				t.Fatalf("VM unit %s must still be stopped on cancelled ctx", inst3.UnitName)
			}
		})
	})
}

func TestManagerReconnectAdoptsBaseBuildVMsAndReapsProvisioningVMs(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	fv := newFakeVMM()
	dialer := startTestGuestd(t)

	mgr1, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 200 * time.Millisecond,
	}, WithVMM(fv), WithDialerFactory(dialer))
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}

	for _, id := range []string{"ws-keep", "base-proj-vm-11111111", "prov-baseimg-22222222"} {
		if _, err := mgr1.Start(ctx, LaunchSpec{
			ID:           id,
			CellHostPath: "0/40",
		}); err != nil {
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	// Worker restarts: Reconnect must adopt ws-keep and base-* (a project
	// base build carries on across it, issue 58) and reap prov-*.
	mgr2, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 200 * time.Millisecond,
	}, WithVMM(fv), WithDialerFactory(dialer))
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	n, err := mgr2.Reconnect(ctx)
	if err != nil || n != 2 {
		t.Fatalf("Reconnect = (%d, %v), want (2, nil)", n, err)
	}
	for _, id := range []string{"ws-keep", "base-proj-vm-11111111"} {
		if mgr2.Get(id) == nil {
			t.Fatalf("expected %s reconnected", id)
		}
	}
	id := "prov-baseimg-22222222"
	if mgr2.Get(id) != nil {
		t.Fatalf("provisioning VM %s must not be reconnected", id)
	}
	if st, _ := fv.Status(ctx, "hotbed-vm-"+id); st.Alive() {
		t.Fatalf("provisioning VM %s must be stopped during Reconnect", id)
	}
	if _, err := os.Stat(filepath.Join(runDir, id)); !os.IsNotExist(err) {
		t.Fatalf("expected dir for %s removed", id)
	}
}

func reapedIDs(reaped []ReapedVM) (ids []string) {
	for _, r := range reaped {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestManagerReconcileOrphansReapsDirlessZombiesAndPreservesOwnedAndStarting(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	toolsFile := filepath.Join(runDir, toolsDirName, "guestd-test.cpio")
	if err := os.MkdirAll(filepath.Dir(toolsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(toolsFile, []byte("fake-cpio"), 0o644); err != nil {
		t.Fatal(err)
	}

	fv := newFakeVMM()
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		Slice:           "user-1000-hotbed.slice",
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 200 * time.Millisecond,
	}, WithVMM(fv), WithDialerFactory(startTestGuestd(t)))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := mgr.Start(ctx, LaunchSpec{
		ID:           "ws-owned",
		CellHostPath: "0/50",
	}); err != nil {
		t.Fatalf("Start ws-owned: %v", err)
	}

	// Simulate dir-less zombie VMs plus an untracked released workspace zombie
	// and an in-flight starting VM.
	fv.mu.Lock()
	fv.running["hotbed-vm-base-cladefs-vm-b470a516"] = true
	fv.running["hotbed-vm-base-cladefs-vm-cba75ac3"] = true
	fv.running["hotbed-vm-ws-zombie"] = true
	fv.running["hotbed-vm-ws-booting"] = true
	fv.mu.Unlock()

	mgr.mu.Lock()
	mgr.starting["ws-booting"] = DefaultMemMiB
	mgr.mu.Unlock()

	reaped := mgr.ReconcileOrphans(ctx, map[string]bool{"ws-owned": true})
	wantReaped := []string{"base-cladefs-vm-b470a516", "base-cladefs-vm-cba75ac3", "ws-zombie"}
	if got := reapedIDs(reaped); !slices.Equal(got, wantReaped) {
		t.Fatalf("reaped = %q, want %q", got, wantReaped)
	}
	for _, id := range wantReaped {
		if st, _ := fv.Status(ctx, "hotbed-vm-"+id); st.Alive() {
			t.Fatalf("zombie %s still alive after ReconcileOrphans", id)
		}
	}
	for _, keep := range []string{"ws-owned", "ws-booting"} {
		if st, _ := fv.Status(ctx, "hotbed-vm-"+keep); !st.Alive() {
			t.Fatalf("owned/starting VM %s was erroneously killed", keep)
		}
	}
	if _, err := os.Stat(toolsFile); err != nil {
		t.Fatalf("ReconcileOrphans must preserve %s cache dir: %v", toolsDirName, err)
	}
}

func TestManagerConcurrentStopJoinsInFlightStop(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	sockDir := shortSockDir(t)
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var shutdownCalls atomic.Int32
	enteredShutdown := make(chan struct{})
	releaseShutdown := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/guestd.v1.GuestService/Health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/guestd.v1.GuestService/Shutdown", func(w http.ResponseWriter, r *http.Request) {
		n := shutdownCalls.Add(1)
		if n == 1 {
			close(enteredShutdown)
			select {
			case <-releaseShutdown:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/proto")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"unavailable","message":"vsock gone"}`))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	fv := newFakeVMM()
	mgr, err := NewManager(Config{
		RunDir:              runDir,
		Slice:               "user-1000-hotbed.slice",
		DisableNetwork:      true,
		BootTimeout:         5 * time.Second,
		ShutdownTimeout:     100 * time.Millisecond,
		SyncShutdownTimeout: 5 * time.Second,
	}, WithVMM(fv), WithDialerFactory(func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := mgr.Start(ctx, LaunchSpec{
		ID:           "ws-race",
		CellHostPath: "0/60",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	err1 := make(chan error, 1)
	go func() { err1 <- mgr.Stop(ctx, "ws-race", true) }()
	<-enteredShutdown

	if _, err := mgr.Start(ctx, LaunchSpec{
		ID:           "ws-race",
		CellHostPath: "0/60",
	}); !errors.Is(err, ErrVMRunning) {
		t.Fatalf("Start while stopping = %v, want ErrVMRunning", err)
	}
	if err := mgr.EnsureNotRunning(ctx, "ws-race"); !errors.Is(err, ErrVMRunning) {
		t.Fatalf("EnsureNotRunning while stopping = %v, want ErrVMRunning", err)
	}
	if reaped := mgr.ReconcileOrphans(ctx, nil); len(reaped) != 0 {
		t.Fatalf("ReconcileOrphans while stopping reaped %+v, want none", reaped)
	}

	err2 := make(chan error, 1)
	err3 := make(chan error, 1)
	go func() { err2 <- mgr.Stop(ctx, "ws-race", true) }()
	go func() { err3 <- mgr.Stop(ctx, "ws-race", true) }()
	time.Sleep(25 * time.Millisecond)

	close(releaseShutdown)
	for i, ch := range []chan error{err1, err2, err3} {
		if err := <-ch; err != nil {
			t.Fatalf("Stop caller %d failed: %v", i+1, err)
		}
	}
	if got := shutdownCalls.Load(); got != 1 {
		t.Fatalf("Shutdown RPCs = %d, want 1", got)
	}
	fv.mu.Lock()
	stopCount := len(fv.stopCalls)
	fv.mu.Unlock()
	if stopCount != 1 {
		t.Fatalf("VMM Stop calls = %d, want 1", stopCount)
	}
	if _, err := os.Stat(filepath.Join(runDir, crashedDirName)); !os.IsNotExist(err) {
		t.Fatalf("unexpected _crashed dir created during clean concurrent stop: %v", err)
	}
	if mgr.Get("ws-race") != nil {
		t.Fatal("ws-race still tracked after concurrent stop")
	}

	// If an in-flight Stop(syncFS=false) is joined by Stop(syncFS=true), the
	// syncFS=true caller must be told guest sync did not run.
	enteredNoSync := make(chan struct{})
	releaseNoSync := make(chan struct{})
	fv2 := newFakeVMM()
	fv2.onStop = func(_ context.Context, name string) error {
		close(enteredNoSync)
		<-releaseNoSync
		fv2.mu.Lock()
		delete(fv2.running, name)
		fv2.exited[name] = 0
		fv2.mu.Unlock()
		return nil
	}
	mgr2, err := NewManager(Config{
		RunDir:          shortSockDir(t),
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 50 * time.Millisecond,
	}, WithVMM(fv2), WithDialerFactory(startTestGuestd(t)))
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	if _, err := mgr2.Start(ctx, LaunchSpec{
		ID:           "ws-nosync",
		CellHostPath: "0/61",
	}); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	noSyncErr := make(chan error, 1)
	go func() { noSyncErr <- mgr2.Stop(ctx, "ws-nosync", false) }()
	<-enteredNoSync
	syncJoinErr := make(chan error, 1)
	go func() { syncJoinErr <- mgr2.Stop(ctx, "ws-nosync", true) }()
	time.Sleep(25 * time.Millisecond)
	close(releaseNoSync)
	if err := <-noSyncErr; err != nil {
		t.Fatalf("Stop(syncFS=false) failed: %v", err)
	}
	if err := <-syncJoinErr; err == nil || !strings.Contains(err.Error(), "without guest sync") {
		t.Fatalf("Stop(syncFS=true) joining Stop(syncFS=false) = %v, want without-guest-sync error", err)
	}
}

// A guest booting slowly on a loaded host keeps writing to its console:
// Start waits for its guestd as long as the console advances, well past
// BootTimeout, rather than give it a flat BootTimeout (issue 39).
func TestManagerStartWaitsForAGuestWhoseConsoleAdvances(t *testing.T) {
	ctx := t.Context()
	sockDir := shortSockDir(t)
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	consoleWritten := make(chan string, 1)
	fv := newFakeVMM()
	fv.onBoot = func(m Machine, _ LaunchSpec, _ Config) error {
		if err := os.WriteFile(m.ConsoleLog, []byte("[    0.000000] Linux version\n"), 0o644); err != nil {
			return err
		}
		consoleWritten <- m.ConsoleLog
		return nil
	}
	mgr, err := NewManager(Config{
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		BootTimeout:    time.Second,
	}, WithVMM(fv), WithDialerFactory(func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	booted := make(chan error, 1)
	go func() {
		console := <-consoleWritten
		f, err := os.OpenFile(console, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			booted <- err
			return
		}
		defer f.Close()
		for i := range 30 {
			time.Sleep(100 * time.Millisecond)
			if _, err := fmt.Fprintf(f, "[   %d.%d00000] still booting\n", i/10, i%10); err != nil {
				booted <- err
				return
			}
		}
		ln, err := net.Listen("unix", ctrlSock)
		if err != nil {
			booted <- err
			return
		}
		t.Cleanup(func() { ln.Close() })
		srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
		if err != nil {
			booted <- err
			return
		}
		go func() { _ = srv.ServeControl(ctx, ln) }()
		booted <- nil
	}()

	start := time.Now()
	inst, err := mgr.Start(ctx, LaunchSpec{ID: "ws-slow", CellHostPath: "0/70"})
	if berr := <-booted; berr != nil {
		t.Fatalf("booting the fake guest: %v", berr)
	}
	if err != nil {
		t.Fatalf("Start of a guest whose console advances = %v, want it to wait for guestd", err)
	}
	if took := time.Since(start); took < 3*time.Second {
		t.Fatalf("Start returned after %s, before the guest's guestd could answer (3s)", took)
	}
	if inst.ID != "ws-slow" {
		t.Fatalf("instance = %q, want ws-slow", inst.ID)
	}
}

// A guest that hangs stops writing to its console: Start gives up once the
// console has been silent for BootTimeout, and says the console's last lines.
func TestManagerStartFailsOnAGuestWhoseConsoleIsSilent(t *testing.T) {
	fv := newFakeVMM()
	fv.onBoot = func(m Machine, _ LaunchSpec, _ Config) error {
		return os.WriteFile(m.ConsoleLog, []byte("[    0.000000] Linux version\n[    1.200000] stuck waiting for /dev/vext0\n"), 0o644)
	}
	mgr, err := NewManager(Config{
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		BootTimeout:    time.Second,
	}, WithVMM(fv), WithDialerFactory(func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: filepath.Join(shortSockDir(t), "nobody.sock")})
	}))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	start := time.Now()
	_, err = mgr.Start(t.Context(), LaunchSpec{ID: "ws-hung", CellHostPath: "0/71"})
	if err == nil {
		t.Fatal("Start of a hung guest succeeded, want a timeout")
	}
	if !errors.Is(err, ErrGuestdBootTimeout) {
		t.Fatalf("Start of a hung guest err = %v, want errors.Is(_, ErrGuestdBootTimeout)", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "timed out waiting for hotbed-guestd: the guest's console has been silent for 1s") ||
		!strings.Contains(msg, "console tail:\n[    0.000000] Linux version\n[    1.200000] stuck waiting for /dev/vext0") {
		t.Fatalf("Start of a hung guest = %q, want the console's silence and its last lines", msg)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("Start of a hung guest took %s, want about BootTimeout (1s)", took)
	}
}

// Regression test for board #17313: XFS log recovery ("Starting recovery"
// without "Ending recovery") is silent on the guest console and can exceed
// BootTimeout (30s) after an ungraceful stop of a busy workspace. waitHealthy
// must wait past BootTimeout for recovery to finish (up to BootLimit), and
// still fail with ErrGuestdBootTimeout if recovery wedges past BootLimit.
func TestManagerStartWaitsForXFSRecoveryBeyondBootTimeout(t *testing.T) {
	// startGatedPipeHealthServer runs an in-memory HTTP health server over
	// net.Pipe inside testing/synctest so XFS recovery timing tests never race
	// OS socket setup or host CPU scheduling (#17843). Dial returns ErrNotExist
	// until ready is flipped true, matching an unready guestd socket.
	startGatedPipeHealthServer := func(ready *atomic.Bool) (guestd.DialFunc, func()) {
		conns := make(chan net.Conn)
		done := make(chan struct{})
		var closeOnce sync.Once
		closeLn := func() { closeOnce.Do(func() { close(done) }) }
		ln := &chanPipeListener{conns: conns, done: done, closeFn: closeLn}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/proto")
			w.WriteHeader(http.StatusOK)
		})}
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			_ = srv.Serve(ln)
		}()
		dial := func(ctx context.Context, port uint32) (net.Conn, error) {
			if port != guestd.ControlPort || !ready.Load() {
				return nil, os.ErrNotExist
			}
			c1, c2 := net.Pipe()
			select {
			case conns <- c2:
				return c1, nil
			case <-done:
				_ = c1.Close()
				_ = c2.Close()
				return nil, net.ErrClosed
			case <-ctx.Done():
				_ = c1.Close()
				_ = c2.Close()
				return nil, ctx.Err()
			}
		}
		cleanup := func() {
			_ = srv.Close()
			closeLn()
			<-serveDone
		}
		return dial, cleanup
	}

	t.Run("recovers silently past BootTimeout and boots", func(t *testing.T) {
		runDir := shortSockDir(t)
		synctest.Test(t, func(t *testing.T) {
			fv := newFakeVMM()
			var ready atomic.Bool
			dial, stopSrv := startGatedPipeHealthServer(&ready)
			defer stopSrv()

			recoveryDone := make(chan struct{})
			fv.onBoot = func(m Machine, _ LaunchSpec, _ Config) error {
				if err := os.WriteFile(m.ConsoleLog, []byte(
					"[    9.664391] XFS (vext0): Mounting V5 Filesystem\n"+
						"[   15.606144] XFS (vext0): Starting recovery (logdev: internal)\n",
				), 0o644); err != nil {
					return err
				}
				go func() {
					defer close(recoveryDone)
					time.Sleep(450 * time.Millisecond)
					// Mark guestd ready before logging "Ending recovery" so the
					// health check can answer immediately once recovery finishes.
					ready.Store(true)
					if f, err := os.OpenFile(m.ConsoleLog, os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
						_, _ = f.WriteString("[   16.050000] XFS (vext0): Ending recovery (logdev: internal)\n")
						_ = f.Close()
					}
				}()
				return nil
			}
			mgr, err := NewManager(Config{
				RunDir:         runDir,
				DisableNetwork: true,
				BootTimeout:    200 * time.Millisecond,
				BootLimit:      3 * time.Second,
			}, WithVMM(fv), WithDialerFactory(func(string) guestd.DialFunc {
				return dial
			}))
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			start := time.Now()
			inst, err := mgr.Start(t.Context(), LaunchSpec{ID: "ws-xfs-ok", CellHostPath: "0/72"})
			<-recoveryDone
			if err != nil {
				t.Fatalf("Start during XFS recovery failed: %v", err)
			}
			if inst.ID != "ws-xfs-ok" {
				t.Fatalf("instance = %q, want ws-xfs-ok", inst.ID)
			}
			if took := time.Since(start); took < 450*time.Millisecond {
				t.Fatalf("Start returned in %v, expected >= 450ms (past 200ms BootTimeout)", took)
			}
		})
	})

	t.Run("recovers past BootTimeout even after >2KiB hung_task trace pushes Starting recovery past 2KiB tail (#17390)", func(t *testing.T) {
		runDir := shortSockDir(t)
		synctest.Test(t, func(t *testing.T) {
			fv := newFakeVMM()
			var ready atomic.Bool
			dial, stopSrv := startGatedPipeHealthServer(&ready)
			defer stopSrv()

			hungTrace := strings.Repeat("[   51.123456]  xlog_recover_inode_ra_pass2+0x42/0x90 [xfs]\n", 80) // >4 KiB
			recoveryDone := make(chan struct{})
			fv.onBoot = func(m Machine, _ LaunchSpec, _ Config) error {
				if err := os.WriteFile(m.ConsoleLog, []byte(
					"[    9.664391] XFS (vext0): Mounting V5 Filesystem\n"+
						"[   15.606144] XFS (vext0): Starting recovery (logdev: internal)\n"+
						hungTrace,
				), 0o644); err != nil {
					return err
				}
				go func() {
					defer close(recoveryDone)
					time.Sleep(450 * time.Millisecond)
					ready.Store(true)
					if f, err := os.OpenFile(m.ConsoleLog, os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
						_, _ = f.WriteString("[   52.050000] XFS (vext0): Ending recovery (logdev: internal)\n")
						_ = f.Close()
					}
				}()
				return nil
			}
			mgr, err := NewManager(Config{
				RunDir:         runDir,
				DisableNetwork: true,
				BootTimeout:    200 * time.Millisecond,
				BootLimit:      3 * time.Second,
			}, WithVMM(fv), WithDialerFactory(func(string) guestd.DialFunc {
				return dial
			}))
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			start := time.Now()
			inst, err := mgr.Start(t.Context(), LaunchSpec{ID: "ws-xfs-hung-trace", CellHostPath: "0/73"})
			<-recoveryDone
			if err != nil {
				t.Fatalf("Start during XFS recovery with hung_task trace failed: %v", err)
			}
			if inst.ID != "ws-xfs-hung-trace" {
				t.Fatalf("instance = %q, want ws-xfs-hung-trace", inst.ID)
			}
			if took := time.Since(start); took < 450*time.Millisecond {
				t.Fatalf("Start returned in %v, expected >= 450ms (past 200ms BootTimeout)", took)
			}
		})
	})

	t.Run("wedged XFS recovery still times out at BootLimit", func(t *testing.T) {
		runDir := shortSockDir(t)
		synctest.Test(t, func(t *testing.T) {
			fv := newFakeVMM()
			fv.onBoot = func(m Machine, _ LaunchSpec, _ Config) error {
				return os.WriteFile(m.ConsoleLog, []byte(
					"[   15.606144] XFS (vext0): Starting recovery (logdev: internal)\n",
				), 0o644)
			}
			mgr, err := NewManager(Config{
				RunDir:         runDir,
				DisableNetwork: true,
				BootTimeout:    150 * time.Millisecond,
				BootLimit:      500 * time.Millisecond,
			}, WithVMM(fv), WithDialerFactory(func(string) guestd.DialFunc {
				return func(context.Context, uint32) (net.Conn, error) { return nil, os.ErrNotExist }
			}))
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			_, err = mgr.Start(t.Context(), LaunchSpec{ID: "ws-xfs-stuck", CellHostPath: "0/73"})
			if !errors.Is(err, ErrGuestdBootTimeout) {
				t.Fatalf("Start err = %v, want ErrGuestdBootTimeout", err)
			}
			if !strings.Contains(err.Error(), "during filesystem recovery") {
				t.Fatalf("Start err = %q, want filesystem recovery detail", err.Error())
			}
		})
	})
}

type chanPipeListener struct {
	conns   <-chan net.Conn
	done    <-chan struct{}
	closeFn func()
}

func (l *chanPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanPipeListener) Close() error {
	l.closeFn()
	return nil
}

func (l *chanPipeListener) Addr() net.Addr { return chanPipeAddr{} }

type chanPipeAddr struct{}

func (chanPipeAddr) Network() string { return "pipe" }
func (chanPipeAddr) String() string  { return "pipe" }

func TestSetBridgeHostSocksAttachesToReconnectedVMs(t *testing.T) {
	ctx := t.Context()
	runDir := shortSockDir(t)
	fv := newFakeVMM()
	dialer := startTestGuestd(t)

	// Launch a VM before any host socks are configured (simulating a VM that
	// survives a worker upgrade and gets reconnected before startCFAuth /
	// startGitAuth wire the host sockets).
	mgr1, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 100 * time.Millisecond,
	}, WithVMM(fv), WithDialerFactory(dialer))
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}
	inst1, err := mgr1.Start(ctx, LaunchSpec{ID: "ws-survive", CellHostPath: "0/88"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Simulate worker restart: new Manager reconnects BEFORE SetCFAuthHostSock /
	// SetGitAuthHostSock are called.
	mgr2, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 100 * time.Millisecond,
	}, WithVMM(fv), WithDialerFactory(dialer))
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	n, err := mgr2.Reconnect(ctx)
	if err != nil || n != 1 {
		t.Fatalf("Reconnect = (%d, %v), want (1, nil)", n, err)
	}
	t.Cleanup(func() { _ = mgr2.Stop(context.Background(), "ws-survive", false) })

	// Start a dummy host CF-auth echo socket and wire it via SetCFAuthHostSock.
	sockDir := shortSockDir(t)
	cfAuthTarget := filepath.Join(sockDir, "cfauth.sock")
	ln, err := net.Listen("unix", cfAuthTarget)
	if err != nil {
		t.Fatalf("listen cf-auth target: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("pong"))
			_ = c.Close()
		}
	}()

	mgr2.SetCFAuthHostSock(cfAuthTarget)

	bridgePath := fmt.Sprintf("%s_%d", inst1.VsockUDS, guestd.CloudflareAuthPort)
	conn, err := net.DialTimeout("unix", bridgePath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial reconnected CF-auth vsock bridge %s: %v", bridgePath, err)
	}
	defer conn.Close()
	buf := make([]byte, 4)
	if _, err := conn.Read(buf); err != nil || string(buf) != "pong" {
		t.Fatalf("bridge read = (%q, %v), want (\"pong\", nil)", string(buf), err)
	}
}

// TestUpdateConfigPreservesAllHostBridgeSocks guards against a hot-reloaded
// VM config wiping any *HostSock field wired after Manager creation (such as
// SetProgressHostSock / SetCFAuthHostSock / SetGitAuthHostSock).
func TestUpdateConfigPreservesAllHostBridgeSocks(t *testing.T) {
	t.Parallel()
	var initCfg Config
	initCfg.RunDir = t.TempDir()
	initCfg.DisableNetwork = true
	rv := reflect.ValueOf(&initCfg).Elem()
	rt := rv.Type()
	wantSocks := map[string]string{}
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.Type.Kind() == reflect.String && strings.HasSuffix(f.Name, "HostSock") {
			val := "/tmp/test-" + strings.ToLower(f.Name) + ".sock"
			rv.Field(i).SetString(val)
			wantSocks[f.Name] = val
		}
	}
	if len(wantSocks) < len(guestd.HostBridgePorts()) {
		t.Fatalf("found %d *HostSock fields (%v), expected at least %d matching HostBridgePorts()", len(wantSocks), wantSocks, len(guestd.HostBridgePorts()))
	}

	mgr, err := NewManager(initCfg, WithVMM(newFakeVMM()))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.UpdateConfig(Config{DefaultVCPUs: 4, DefaultMemMiB: 2048})
	got := mgr.Config()
	grv := reflect.ValueOf(got)
	for name, want := range wantSocks {
		if actual := grv.FieldByName(name).String(); actual != want {
			t.Errorf("UpdateConfig cleared Config.%s: got %q, want %q", name, actual, want)
		}
	}
}

func TestManagerStopForCaptureSetsNormalizeWorkOwner(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotReqs []*guestdv1.ShutdownRequest

	sock := filepath.Join(shortSockDir(t), "guestd-cap.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/guestd.v1.GuestService/Health", func(w http.ResponseWriter, r *http.Request) {
		b, _ := proto.Marshal(&guestdv1.HealthResponse{})
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/guestd.v1.GuestService/Shutdown", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req guestdv1.ShutdownRequest
		_ = proto.Unmarshal(body, &req)
		mu.Lock()
		gotReqs = append(gotReqs, &req)
		mu.Unlock()
		b, _ := proto.Marshal(&guestdv1.ShutdownResponse{})
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(b)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	dialer := func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: sock})
	}

	mgr, err := NewManager(Config{
		RunDir:              t.TempDir(),
		DisableNetwork:      true,
		BootTimeout:         5 * time.Second,
		ShutdownTimeout:     100 * time.Millisecond,
		SyncShutdownTimeout: 2 * time.Second,
	}, WithVMM(newFakeVMM()), WithDialerFactory(dialer))
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	if _, err := mgr.Start(ctx, LaunchSpec{ID: "ws-normal", CellHostPath: "0/1"}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Stop(ctx, "ws-normal", true); err != nil {
		t.Fatalf("Stop(syncFS=true): %v", err)
	}
	if _, err := mgr.Start(ctx, LaunchSpec{ID: "ws-capture", CellHostPath: "0/2"}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StopForCapture(ctx, "ws-capture"); err != nil {
		t.Fatalf("StopForCapture: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotReqs) != 2 {
		t.Fatalf("Shutdown RPCs = %d, want 2", len(gotReqs))
	}
	if !gotReqs[0].GetSyncFs() || gotReqs[0].GetNormalizeWorkOwner() {
		t.Errorf("normal Stop req = %+v, want SyncFs=true NormalizeWorkOwner=false", gotReqs[0])
	}
	if !gotReqs[1].GetSyncFs() || !gotReqs[1].GetNormalizeWorkOwner() {
		t.Errorf("StopForCapture req = %+v, want SyncFs=true NormalizeWorkOwner=true", gotReqs[1])
	}
}

func TestConsoleProgressRecoveryEndsBetweenPollAndTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	start := time.Now()
	const recovery = "XFS (vext0): Starting recovery (logdev: internal)\n"
	if err := os.WriteFile(path, []byte(recovery), 0600); err != nil {
		t.Fatal(err)
	}
	c := consoleProgress{path: path, at: start}
	c.advanced(start)
	now := start.Add(time.Minute)
	c.advanced(now)
	// The guest writes between the normal size poll and the recovery check.
	if err := os.WriteFile(path, []byte(recovery+"XFS (vext0): Ending recovery (logdev: internal)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if c.silent(now, time.Second) {
		t.Fatal("recovery completion must restart the idle timer")
	}
	if c.silent(now.Add(time.Second/2), time.Second) {
		t.Fatal("lost the new idle window")
	}
	if !c.silent(now.Add(time.Second), time.Second) {
		t.Fatal("a stalled guest after recovery must still time out")
	}
}

// A sync can boot a VM before any command exists. Its boot and teardown
// must compete for the same host RAM as ordinary commands (#16823).
func TestBootMemoryAcrossSyncAndAdmission(t *testing.T) {
	m, err := NewManager(Config{RunDir: shortSockDir(t), DefaultMemMiB: 4096}, WithVMM(newFakeVMM()))
	if err != nil {
		t.Fatal(err)
	}
	m.SetMemoryBudget(4096)
	m.starting["sync"] = 1024
	m.instances["stopping"] = &Instance{ID: "stopping", MemMiB: 2048}
	m.stopping["stopping"] = &stopOp{}
	if release, wait, full := m.TryReserveBoot("cmd", 1025); release != nil || wait == "" || !full {
		t.Fatal("admitted beyond budget while a sync booted and another VM stopped")
	}
	release, wait, _ := m.TryReserveBoot("cmd", 1024)
	if wait != "" || release == nil {
		t.Fatalf("exact fit refused: %s", wait)
	}
	// Room is not what a second boot of the same guest waits for.
	if again, wait, full := m.TryReserveBoot("cmd", 1024); again != nil || wait == "" || full {
		t.Fatalf("second boot of the guest: wait %q, full %v", wait, full)
	}
	m.mu.Lock()
	if used := m.committedExceptLocked("cmd"); used != 3072 {
		t.Fatalf("charged own reservation: %d", used)
	}
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		done <- m.waitForMemoryLocked(ctx, "another-sync", 1024)
	}()
	for !m.HasMemoryWaiters() {
		select {
		case err := <-done:
			t.Fatalf("sync bypassed command reservation: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if m.HasMemoryWaiters() {
		t.Fatal("waiter leaked")
	}
	cancel()
	if _, err := m.Start(ctx, LaunchSpec{ID: "default", CellHostPath: "0/10"}); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "VM RAM") {
		t.Fatalf("default-sized boot must wait cancellably: %v", err)
	}
	if _, err := m.Start(t.Context(), LaunchSpec{ID: "oversized", CellHostPath: "0/11", MemMiB: 4097}); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("impossible boot must fail immediately: %v", err)
	}
}

// TestManagerFreeGetsFreshDeadlineAfterSlowStop guards against Stop and
// ReconcileOrphans passing forceStopUnit's expired stopCtx into vmm.Free(),
// which previously starved DeleteMemoryCell with context deadline exceeded when
// vmm.Stop hung until stopCtx expired and forceStopUnit escalated to Kill.
func TestManagerFreeGetsFreshDeadlineAfterSlowStop(t *testing.T) {
	t.Parallel()
	runDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		vmm := newFakeVMM()
		vmm.canKill = true
		var mu sync.Mutex
		var freeRem []time.Duration
		var freeErrs []error

		vmm.onStop = func(stopCtx context.Context, _ string) error {
			// Hang until stopCtx expires so forceStopUnit escalates to Kill on
			// a fresh context and returns nil with stopCtx already expired.
			<-stopCtx.Done()
			return stopCtx.Err()
		}
		vmm.onFree = func(ctx context.Context, _ Machine, _ Booted) {
			dl, ok := ctx.Deadline()
			var rem time.Duration
			if ok {
				rem = time.Until(dl)
			}
			mu.Lock()
			freeRem = append(freeRem, rem)
			freeErrs = append(freeErrs, ctx.Err())
			mu.Unlock()
		}

		mgr, err := NewManager(Config{
			RunDir:          runDir,
			DisableNetwork:  true,
			BootTimeout:     5 * time.Second,
			ShutdownTimeout: 50 * time.Millisecond,
		}, WithVMM(vmm))
		if err != nil {
			t.Fatal(err)
		}

		// 1. Tracked Stop with a cancelled caller ctx and an expired stopCtx after Kill escalation.
		trackedDir := filepath.Join(runDir, "ws-slow-stop")
		if err := os.MkdirAll(trackedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mgr.mu.Lock()
		mgr.instances["ws-slow-stop"] = &Instance{
			ID:         "ws-slow-stop",
			UnitName:   unitName("ws-slow-stop"),
			Dir:        trackedDir,
			MemoryCell: "0/20",
		}
		mgr.mu.Unlock()
		vmm.mu.Lock()
		vmm.running[unitName("ws-slow-stop")] = true
		vmm.mu.Unlock()

		cancelledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := mgr.Stop(cancelledCtx, "ws-slow-stop", false); err != nil {
			t.Fatalf("Stop: %v", err)
		}

		// 2. Untracked orphan reap with an expired stopCtx after Kill escalation.
		orphanDir := filepath.Join(runDir, "ws-orphan")
		if err := os.MkdirAll(orphanDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeMeta(orphanDir, vmMeta{
			ID:         "ws-orphan",
			UnitName:   unitName("ws-orphan"),
			MemoryCell: "0/99",
		}); err != nil {
			t.Fatal(err)
		}
		vmm.mu.Lock()
		vmm.running[unitName("ws-orphan")] = true
		vmm.mu.Unlock()

		reaped := mgr.ReconcileOrphans(cancelledCtx, map[string]bool{})
		if !slices.Equal(reapedIDs(reaped), []string{"ws-orphan"}) {
			t.Fatalf("ReconcileOrphans reaped = %v, want [ws-orphan]", reaped)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(freeRem) != 2 {
			t.Fatalf("Free calls = %d, want 2", len(freeRem))
		}
		for i, rem := range freeRem {
			if freeErrs[i] != nil {
				t.Errorf("Free call %d got cancelled/expired ctx: %v", i, freeErrs[i])
			}
			if rem < deleteMemCellTimeout/2 {
				t.Errorf("Free call %d remaining deadline = %v, want >= %v (fresh budget)", i, rem, deleteMemCellTimeout/2)
			}
		}
	})
}

// What a VM's stop takes with it is read before its guest shuts down, also when
// the VM is only discarded; one whose guest is wedged is not waited for, and a
// guest that does not answer holds up no stop for long.
func TestManagerBeforeStop(t *testing.T) {
	runDir := shortSockDir(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var events []string
		dialer, stopSrv := startPipeShutdownGuestd(func(context.Context) error {
			events = append(events, "shutdown")
			return nil
		})
		defer stopSrv()
		mgr, err := NewManager(Config{
			RunDir:              runDir,
			DisableNetwork:      true,
			BootTimeout:         5 * time.Second,
			ShutdownTimeout:     50 * time.Millisecond,
			SyncShutdownTimeout: 5 * time.Second,
		}, WithVMM(newFakeVMM()), WithDialerFactory(dialer))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		mgr.SetBeforeStop(func(ctx context.Context, id string) {
			if _, err := mgr.ClientFor(id); err != nil {
				t.Errorf("before %s stops: %v", id, err)
			}
			events = append(events, "before "+id)
			<-ctx.Done() // a guest that never answers
		})
		for _, tc := range []struct {
			id   string
			opts StopOptions
			want []string
		}{
			{"ws-sync", StopOptions{SyncFS: true}, []string{"before ws-sync", "shutdown"}},
			{"ws-discard", StopOptions{Discard: true}, []string{"before ws-discard"}},
			{"ws-wedged", StopOptions{}, []string{"shutdown"}},
		} {
			if _, err := mgr.Start(ctx, LaunchSpec{ID: tc.id, CellHostPath: "0/41"}); err != nil {
				t.Fatalf("Start %s: %v", tc.id, err)
			}
			events = nil
			start := time.Now()
			if err := mgr.StopWithOptions(ctx, tc.id, tc.opts); err != nil {
				t.Fatalf("stop %s: %v", tc.id, err)
			}
			if !slices.Equal(events, tc.want) {
				t.Errorf("stop %s: %q, want %q", tc.id, events, tc.want)
			}
			if took := time.Since(start); took > beforeStopTimeout+time.Second {
				t.Errorf("stop %s took %v", tc.id, took)
			}
		}
	})
}

func TestManagerStopForDiscardSkipsGuestShutdownAndWaitLoop(t *testing.T) {
	runDir := shortSockDir(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		// Shutdown RPC would block until cancelled and ShutdownTimeout is 2s,
		// so if StopForDiscard mistakenly ran guest Shutdown or the
		// graceful-poweroff waitLoop it would advance fake time by seconds
		// instead of stopping the VMM unit immediately.
		fv := newFakeVMM()
		var shutdownCalled atomic.Bool
		dialer, stopSrv := startPipeShutdownGuestd(func(ctx context.Context) error {
			shutdownCalled.Store(true)
			<-ctx.Done()
			return ctx.Err()
		})
		defer stopSrv()
		mgr, err := NewManager(Config{
			RunDir:              runDir,
			DisableNetwork:      true,
			BootTimeout:         5 * time.Second,
			ShutdownTimeout:     2 * time.Second,
			SyncShutdownTimeout: 5 * time.Second,
		}, WithVMM(fv), WithDialerFactory(dialer))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		inst, err := mgr.Start(ctx, LaunchSpec{
			ID:           "ws-discard",
			CellHostPath: "0/40",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		start := time.Now()
		if err := mgr.StopForDiscard(ctx, "ws-discard"); err != nil {
			t.Fatalf("StopForDiscard: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("StopForDiscard took %v, expected immediate VMM stop without waiting for guest shutdown", elapsed)
		}
		if shutdownCalled.Load() {
			t.Fatal("StopForDiscard called guest Shutdown RPC; want VMM-only stop")
		}
		if st, _ := fv.Status(ctx, inst.UnitName); st.Alive() {
			t.Fatalf("VM unit %s still alive after StopForDiscard", inst.UnitName)
		}
		if _, err := os.Stat(inst.Dir); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed after StopForDiscard", inst.Dir)
		}
		if mgr.Get("ws-discard") != nil {
			t.Fatal("expected ws-discard removed from Manager.instances after StopForDiscard")
		}
	})
}
