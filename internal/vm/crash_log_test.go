package vm

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/guestd"
)

func TestProcessStatusDiedAbnormally(t *testing.T) {
	cases := []struct {
		name string
		st   ProcessStatus
		want bool
	}{
		{"running", ProcessStatus{Loaded: true, Running: true, Result: "success"}, false},
		{"clean exit 0", ProcessStatus{Loaded: true, Exited: true, ExitCode: 0, Result: "success"}, false},
		{"not loaded", ProcessStatus{}, false},
		{"sigkill", ProcessStatus{Loaded: true, Exited: true, Signal: 9, Result: "signal"}, true},
		{"oom-kill", ProcessStatus{Loaded: true, Exited: true, Signal: 9, Result: "oom-kill", OOMKilled: true}, true},
		{"exit 158", ProcessStatus{Loaded: true, Exited: true, ExitCode: 158, Result: "exit-code"}, true},
		{"core-dump", ProcessStatus{Loaded: true, Exited: true, Signal: 11, Result: "core-dump"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.st.DiedAbnormally(); got != tc.want {
				t.Fatalf("DiedAbnormally(%+v) = %v, want %v", tc.st, got, tc.want)
			}
		})
	}
}

func TestManagerStopPreservesLogsOnSignalDeath(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	sockDir := shortSockDir(t)
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go func() { _ = srv.ServeControl(ctx, ln) }()

	fv := newFakeVMM()
	fv.onBoot = func(m Machine, _ LaunchSpec, _ Config) error {
		_ = os.WriteFile(m.ConsoleLog, []byte("guest kernel boot\n"), 0o644)
		return nil
	}
	dialerFactory := func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 500 * time.Millisecond,
	}, WithVMM(fv), WithDialerFactory(dialerFactory))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	inst, err := mgr.Start(ctx, LaunchSpec{
		ID:           "ws-sigkill",
		CellHostPath: "0/42",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Simulate VM crash: vsock closes and machined reports abnormal exit.
	_ = ln.Close()
	fv.mu.Lock()
	delete(fv.running, inst.UnitName)
	fv.customStatus[inst.UnitName] = ProcessStatus{
		Loaded: true,
		Exited: true,
		Signal: int(syscall.SIGKILL),
		Result: "signal",
	}
	fv.mu.Unlock()

	if err := mgr.Stop(ctx, "ws-sigkill", true); err == nil {
		t.Fatal("expected Stop to return guest shutdown/sync error after SIGKILL")
	}
	if _, err := os.Stat(inst.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected active vmDir %s removed after Stop", inst.Dir)
	}

	crashRoot := filepath.Join(runDir, crashedDirName)
	entries, err := os.ReadDir(crashRoot)
	if err != nil {
		t.Fatalf("read %s: %v", crashRoot, err)
	}
	if len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), "-ws-sigkill") {
		t.Fatalf("unexpected crash dirs: %+v", entries)
	}
	crashDir := filepath.Join(crashRoot, entries[0].Name())

	consoleBytes, err := os.ReadFile(filepath.Join(crashDir, "console.log"))
	if err != nil || !strings.Contains(string(consoleBytes), "guest kernel boot") {
		t.Fatalf("preserved console.log = (%q, %v)", string(consoleBytes), err)
	}
	exitBytes, err := os.ReadFile(filepath.Join(crashDir, "exit.json"))
	if err != nil {
		t.Fatalf("read exit.json: %v", err)
	}
	var rec crashedVMRecord
	if err := json.Unmarshal(exitBytes, &rec); err != nil {
		t.Fatalf("unmarshal exit.json: %v", err)
	}
	if rec.Status.Signal != int(syscall.SIGKILL) || rec.Status.Result != "signal" || rec.SyncErr == "" {
		t.Fatalf("unexpected exit.json record: %+v", rec)
	}

	// Neither Reconnect nor ReconcileOrphans may delete _crashed.
	if _, err := mgr.Reconnect(ctx); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	reaped, _ := mgr.ReconcileOrphans(ctx, nil)
	if len(reaped) != 0 {
		t.Fatalf("ReconcileOrphans must ignore %s, reaped=%v", crashedDirName, reaped)
	}
	if _, err := os.Stat(crashDir); err != nil {
		t.Fatalf("expected %s preserved across Reconnect/ReconcileOrphans: %v", crashDir, err)
	}
}

func TestManagerStopCleanExitDoesNotPreserveCrashLogs(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	sockDir := shortSockDir(t)
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	go func() { _ = srv.ServeControl(ctx, ln) }()

	fv := newFakeVMM()
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: time.Second,
	}, WithVMM(fv), WithDialerFactory(func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if _, err := mgr.Start(ctx, LaunchSpec{
		ID:           "ws-clean",
		CellHostPath: "0/43",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := mgr.Stop(ctx, "ws-clean", true); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, crashedDirName)); !os.IsNotExist(err) {
		t.Fatalf("clean stop should not create %s", crashedDirName)
	}
}

func TestManagerReconnectPreservesDeadSignaledVM(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	vmDir := filepath.Join(runDir, "ws-dead-reconnect")
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeMeta(vmDir, vmMeta{
		ID:         "ws-dead-reconnect",
		UnitName:   "hotbed-vm-ws-dead-reconnect",
		CellPath:   "0/44",
		VsockUDS:   filepath.Join(vmDir, "vsock.sock"),
		ConsoleLog: filepath.Join(vmDir, "console.log"),
		GuestCID:   3,
		StartedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(vmDir, "console.log"), []byte("kernel panic\n"), 0o644)

	fv := newFakeVMM()
	fv.customStatus["hotbed-vm-ws-dead-reconnect"] = ProcessStatus{
		Loaded: true,
		Exited: true,
		Signal: int(syscall.SIGKILL),
		Result: "signal",
	}
	mgr, err := NewManager(Config{RunDir: runDir, DisableNetwork: true}, WithVMM(fv))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := mgr.Reconnect(ctx); err != nil || n != 0 {
		t.Fatalf("Reconnect = (%d, %v), want (0, nil)", n, err)
	}
	entries, err := os.ReadDir(filepath.Join(runDir, crashedDirName))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 preserved crash dir, got entries=%v err=%v", entries, err)
	}
	got, err := os.ReadFile(filepath.Join(runDir, crashedDirName, entries[0].Name(), "console.log"))
	if err != nil || !strings.Contains(string(got), "kernel panic") {
		t.Fatalf("preserved console.log = (%q, %v)", string(got), err)
	}
}

func TestPruneCrashedVMDirsCapsRetention(t *testing.T) {
	crashRoot := t.TempDir()
	for _, name := range []string{"20260101T000001.000Z-a", "20260101T000002.000Z-b", "20260101T000003.000Z-c", "20260101T000004.000Z-d"} {
		if err := os.Mkdir(filepath.Join(crashRoot, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pruneCrashedDirs(crashRoot, 2)
	entries, err := os.ReadDir(crashRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name() != "20260101T000003.000Z-c" || entries[1].Name() != "20260101T000004.000Z-d" {
		t.Fatalf("remaining crash dirs = %v", entries)
	}
}
