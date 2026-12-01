package vm

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
)

type fakeLauncher struct {
	mu           sync.Mutex
	running      map[string]bool
	deactivating map[string]bool
	exited       map[string]int
	customStatus map[string]ProcessStatus
	slices       map[string]string
	props        map[string][]string
	lists        []string
	onStart      func(ProcessSpec) error
	onStop       func(ctx context.Context, name string) error
	onKill       func(ctx context.Context, name string) error
	stopCalls    []string
	killCalls    []string
}

func newFakeLauncher() *fakeLauncher {
	return &fakeLauncher{
		running:      map[string]bool{},
		deactivating: map[string]bool{},
		exited:       map[string]int{},
		customStatus: map[string]ProcessStatus{},
		slices:       map[string]string{},
		props:        map[string][]string{},
	}
}

func (f *fakeLauncher) Start(_ context.Context, s ProcessSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onStart != nil {
		if err := f.onStart(s); err != nil {
			return err
		}
	}
	f.running[s.Name] = true
	delete(f.deactivating, s.Name)
	delete(f.exited, s.Name)
	f.slices[s.Name] = s.Slice
	f.props[s.Name] = s.Properties
	return nil
}

func (f *fakeLauncher) Stop(ctx context.Context, name string) error {
	f.mu.Lock()
	f.stopCalls = append(f.stopCalls, name)
	onStop := f.onStop
	f.mu.Unlock()
	if onStop != nil {
		return onStop(ctx, name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, name)
	delete(f.deactivating, name)
	delete(f.customStatus, name)
	f.exited[name] = 0
	return nil
}

func (f *fakeLauncher) Status(_ context.Context, name string) (ProcessStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.customStatus[name]; ok {
		return st, nil
	}
	if f.running[name] {
		return ProcessStatus{Loaded: true, Running: true}, nil
	}
	if f.deactivating[name] {
		return ProcessStatus{Loaded: true, Deactivating: true}, nil
	}
	if code, ok := f.exited[name]; ok {
		return ProcessStatus{Loaded: true, Exited: true, ExitCode: code}, nil
	}
	return ProcessStatus{}, nil
}

func (f *fakeLauncher) List(_ context.Context, slice string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = append(f.lists, slice)
	seen := map[string]bool{}
	var out []string
	for name := range f.running {
		if slice != "" && f.slices[name] != "" && f.slices[name] != slice {
			continue
		}
		if strings.HasPrefix(name, "hotbed-vm-") && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for name := range f.deactivating {
		if slice != "" && f.slices[name] != "" && f.slices[name] != slice {
			continue
		}
		if strings.HasPrefix(name, "hotbed-vm-") && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

type fakeKillerLauncher struct {
	*fakeLauncher
}

func (f *fakeKillerLauncher) Kill(ctx context.Context, name string) error {
	f.mu.Lock()
	f.killCalls = append(f.killCalls, name)
	onKill := f.onKill
	f.mu.Unlock()
	if onKill != nil {
		return onKill(ctx, name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, name)
	delete(f.deactivating, name)
	f.exited[name] = 137
	return nil
}

func fakeToolsDiskOpt(t *testing.T) ManagerOption {
	t.Helper()
	return WithToolsDiskBuilder(func(cacheDir, _ string) (string, error) {
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			return "", err
		}
		p := filepath.Join(cacheDir, "guestd-test.ext4")
		if err := os.WriteFile(p, []byte("fake-ext4"), 0o644); err != nil {
			return "", err
		}
		return p, nil
	})
}

func TestBuildFirecrackerConfig(t *testing.T) {
	mgr, err := NewManager(Config{
		RunDir:             t.TempDir(),
		KernelPath:         "/var/lib/cladefs/vmlinux",
		DefaultVCPUs:       4,
		DefaultMemMiB:      2048,
		DefaultDiskBytes:   16 << 30,
		DAXWindowBytes:     1 << 30,
		DAXPrivateMaxBytes: 256 << 20,
		DisableNetwork:     true,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	netAlloc := NetAlloc{
		TAPName:   "hbt-1234567890",
		GuestIP:   "10.199.0.2",
		GatewayIP: "10.199.0.1",
		Netmask:   "255.255.0.0",
		GuestMAC:  "02:68:62:aa:bb:cc",
	}
	fc := mgr.BuildFirecrackerConfig(LaunchSpec{
		ID:            "ws-1",
		CellHostPath:  "/mnt/cells/ws-1",
		CladefsVMSock: "/run/cladefsd/vm.sock",
		ToolsDiskPath: "/var/lib/hotbed/vms/_tools/guestd-abc123.ext4",
	}, 3, "/run/hotbed/vms/ws-1/vsock.sock", netAlloc)

	if !strings.Contains(fc.BootSource.BootArgs, "init=/hotbed-guestd") {
		t.Fatalf("boot_args missing init: %q", fc.BootSource.BootArgs)
	}
	if !strings.Contains(fc.BootSource.BootArgs, "psi=1") {
		t.Fatalf("boot_args missing psi=1: %q", fc.BootSource.BootArgs)
	}
	for _, wantArg := range []string{"loglevel=5", "i8042.noaux", "i8042.nokbd", "8250.nr_uarts=1", "tsc=reliable", "no_timer_check"} {
		if !strings.Contains(fc.BootSource.BootArgs, wantArg) {
			t.Fatalf("boot_args missing fast-boot param %q: %q", wantArg, fc.BootSource.BootArgs)
		}
	}
	if !strings.Contains(fc.BootSource.BootArgs, "ip=10.199.0.2::10.199.0.1:255.255.0.0::eth0:off") {
		t.Fatalf("boot_args missing ip=: %q", fc.BootSource.BootArgs)
	}
	if strings.Contains(fc.BootSource.BootArgs, "HOTBED_NOFILE=") {
		t.Fatalf("boot_args should omit HOTBED_NOFILE when unset: %q", fc.BootSource.BootArgs)
	}
	// Its guest checks it has every vCPU it booted with (issue 38).
	if !strings.Contains(fc.BootSource.BootArgs, " HOTBED_VCPUS=4 ") || fc.MachineConfig.VCPUCount != 4 {
		t.Fatalf("boot_args for %d vCPUs = %q, want HOTBED_VCPUS=4", fc.MachineConfig.VCPUCount, fc.BootSource.BootArgs)
	}
	nofileMgr, err := NewManager(Config{
		RunDir:         t.TempDir(),
		KernelPath:     "/var/lib/cladefs/vmlinux",
		Nofile:         131072,
		DisableNetwork: true,
	})
	if err != nil {
		t.Fatalf("NewManager(Nofile): %v", err)
	}
	nofileFC := nofileMgr.BuildFirecrackerConfig(LaunchSpec{
		ID:            "ws-nofile",
		CellHostPath:  "/mnt/cells/ws-nofile",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	}, 5, "/run/hotbed/vms/ws-nofile/vsock.sock", NetAlloc{})
	if !strings.Contains(nofileFC.BootSource.BootArgs, "HOTBED_NOFILE=131072") {
		t.Fatalf("boot_args missing HOTBED_NOFILE=131072: %q", nofileFC.BootSource.BootArgs)
	}
	if len(fc.Cladefs) != 1 || fc.Cladefs[0].DAXPrivateMaxBytes != 256<<20 {
		t.Fatalf("unexpected cladefs config: %+v", fc.Cladefs)
	}
	if len(fc.NetInterfaces) != 1 || fc.NetInterfaces[0].HostDevName != "hbt-1234567890" {
		t.Fatalf("unexpected net config: %+v", fc.NetInterfaces)
	}
	if fc.Balloon == nil || !fc.Balloon.DeflateOnOOM {
		t.Fatalf("expected balloon with deflate_on_oom")
	}
	b, err := json.Marshal(fc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"drives":[{"drive_id":"hotbed-tools",`) {
		t.Fatalf("Firecracker JSON must hold the tools disk as its only drive: %s", string(b))
	}
	if !strings.Contains(string(b), `"cache_type":"Unsafe"`) {
		t.Fatalf("Firecracker JSON must default cache_type to Unsafe: %s", string(b))
	}

	noDAXMgr, err := NewManager(Config{
		RunDir:         t.TempDir(),
		KernelPath:     "/var/lib/cladefs/Image",
		DisableDAX:     true,
		DisableNetwork: true,
	})
	if err != nil {
		t.Fatalf("NewManager(DisableDAX): %v", err)
	}
	noDAXFC := noDAXMgr.BuildFirecrackerConfig(LaunchSpec{
		ID:            "ws-arm64",
		CellHostPath:  "/mnt/cells/ws-arm64",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	}, 4, "/run/hotbed/vms/ws-arm64/vsock.sock", NetAlloc{})
	noDAXBytes, err := json.Marshal(noDAXFC)
	if err != nil {
		t.Fatalf("marshal noDAX: %v", err)
	}
	if strings.Contains(string(noDAXBytes), "dax_window_size") || strings.Contains(string(noDAXBytes), "dax_private_max_bytes") {
		t.Fatalf("DisableDAX must omit dax_window_size and dax_private_max_bytes: %s", string(noDAXBytes))
	}

	// Firecracker attaches the tools disk as a read-only root virtio-blk
	// drive (never virtio-pmem, which it maps past what a 39-bit CPU
	// addresses: issue 54) and boots /hotbed-guestd with
	// HOTBED_ROOT=cladefs:rootfs.
	toolsFC := mgr.BuildFirecrackerConfig(LaunchSpec{
		ID:            "ws-tools",
		CellHostPath:  "/mnt/cells/ws-tools",
		CladefsVMSock: "/run/cladefsd/vm.sock",
		ToolsDiskPath: "/var/lib/hotbed/vms/_tools/guestd-abc123.ext4",
	}, 6, "/run/hotbed/vms/ws-tools/vsock.sock", netAlloc)
	if !strings.Contains(toolsFC.BootSource.BootArgs, "init=/hotbed-guestd") || !strings.Contains(toolsFC.BootSource.BootArgs, "HOTBED_ROOT=cladefs:rootfs") {
		t.Fatalf("tools-disk boot_args missing init or HOTBED_ROOT: %q", toolsFC.BootSource.BootArgs)
	}
	if strings.Contains(toolsFC.BootSource.BootArgs, "root=rootfs") || strings.Contains(toolsFC.BootSource.BootArgs, "rootfstype=cladefs") {
		t.Fatalf("tools-disk boot_args must not override root=/dev/vda: %q", toolsFC.BootSource.BootArgs)
	}
	want := []fcDrive{{DriveID: "hotbed-tools", PathOnHost: "/var/lib/hotbed/vms/_tools/guestd-abc123.ext4", IsRootDevice: true, IsReadOnly: true}}
	if !slices.Equal(toolsFC.Drives, want) {
		t.Fatalf("tools disk drives = %+v, want %+v", toolsFC.Drives, want)
	}
	if raw, err := json.Marshal(toolsFC); err != nil || strings.Contains(string(raw), "pmem") {
		t.Fatalf("Firecracker config holds a pmem device (%v): %s", err, raw)
	}

	// Default initramfs (.cpio) boot omits virtio-blk drives so Firecracker
	// snapshots carry no host drive paths, yet MUST still serialize an empty
	// "drives":[] JSON array (Firecracker v1.18 rejects both missing "drives"
	// and "drives":null; board 15440).
	initrdFC := mgr.BuildFirecrackerConfig(LaunchSpec{
		ID:            "ws-initrd",
		CellHostPath:  "/mnt/cells/ws-initrd",
		CladefsVMSock: "/run/cladefsd/vm.sock",
		ToolsDiskPath: "/var/lib/hotbed/vms/_tools/guestd-abc123.cpio",
	}, 7, "/run/hotbed/vms/ws-initrd/vsock.sock", netAlloc)
	if !strings.Contains(initrdFC.BootSource.BootArgs, "rdinit=/hotbed-guestd") {
		t.Fatalf("initramfs boot_args missing rdinit=/hotbed-guestd: %q", initrdFC.BootSource.BootArgs)
	}
	if strings.Contains(initrdFC.BootSource.BootArgs, " init=/hotbed-guestd") {
		t.Fatalf("initramfs boot_args must use rdinit, not init: %q", initrdFC.BootSource.BootArgs)
	}
	if initrdFC.BootSource.InitrdPath != "/var/lib/hotbed/vms/_tools/guestd-abc123.cpio" {
		t.Fatalf("initrd_path = %q, want .cpio path", initrdFC.BootSource.InitrdPath)
	}
	initrdJSON, err := json.Marshal(initrdFC)
	if err != nil {
		t.Fatalf("marshal initrdFC: %v", err)
	}
	if !strings.Contains(string(initrdJSON), `"drives":[]`) {
		t.Fatalf("initramfs Firecracker JSON must include empty drives array: %s", string(initrdJSON))
	}
	if !strings.Contains(string(initrdJSON), `"initrd_path":"/var/lib/hotbed/vms/_tools/guestd-abc123.cpio"`) {
		t.Fatalf("initramfs Firecracker JSON missing initrd_path: %s", string(initrdJSON))
	}
	// Even a zero-value FirecrackerConfig (nil Drives/Cladefs) must marshal
	// required slice fields as [] rather than null.
	zeroJSON, err := json.Marshal(FirecrackerConfig{})
	if err != nil {
		t.Fatalf("marshal zero FirecrackerConfig: %v", err)
	}
	if !strings.Contains(string(zeroJSON), `"drives":[]`) || !strings.Contains(string(zeroJSON), `"cladefs":[]`) {
		t.Fatalf("zero FirecrackerConfig must encode empty arrays for drives and cladefs: %s", string(zeroJSON))
	}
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

	fl := newFakeLauncher()
	dialerFactory := func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}

	mgr, err := NewManager(Config{
		RunDir:          runDir,
		GitAuthHostSock: gaTarget,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 2 * time.Second,
	}, WithLauncher(fl), WithDialerFactory(dialerFactory), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	inst, err := mgr.Start(ctx, LaunchSpec{
		ID:            "ws-abc",
		CellHostPath:  "/mnt/cells/ws-abc",
		CladefsVMSock: "/run/cladefsd/vm.sock",
		VCPUs:         3,
		MemMiB:        1536,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if inst.GuestCID != 3 {
		t.Fatalf("GuestCID = %d, want 3", inst.GuestCID)
	}
	// It boots at the size asked, and says so.
	if inst.VCPUs != 3 || inst.MemMiB != 1536 {
		t.Fatalf("instance size = %d vCPUs, %d MiB, want 3, 1536", inst.VCPUs, inst.MemMiB)
	}
	// It says how long its boot took, step by step, the steps adding up.
	if b := inst.Boot; b.HealthChecks < 1 || b.Guest <= 0 || b.Total() != b.Prepare+b.Launch+b.Guest {
		t.Fatalf("instance boot = %+v, want a guest wait and at least one health check", b)
	}
	var fcCfg FirecrackerConfig
	if b, err := os.ReadFile(filepath.Join(inst.Dir, "vm.json")); err != nil {
		t.Fatalf("read vm.json: %v", err)
	} else if err := json.Unmarshal(b, &fcCfg); err != nil {
		t.Fatalf("decode vm.json: %v", err)
	}
	if fcCfg.MachineConfig.VCPUCount != 3 || fcCfg.MachineConfig.MemSizeMiB != 1536 {
		t.Fatalf("vm.json machine config = %+v, want 3 vCPUs, 1536 MiB", fcCfg.MachineConfig)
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

	// Simulate hotbed-worker restart: new Manager reconnects to surviving VM!
	mgr2, err := NewManager(Config{
		RunDir:          runDir,
		GitAuthHostSock: gaTarget,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 2 * time.Second,
	}, WithLauncher(fl), WithDialerFactory(dialerFactory), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	n, err := mgr2.Reconnect(ctx)
	if err != nil || n != 1 {
		t.Fatalf("Reconnect = (%d, %v), want (1, nil)", n, err)
	}
	if _, err := os.Stat(filepath.Join(runDir, toolsDirName, "guestd-test.ext4")); err != nil {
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

func TestManagerStartFailsFastOnExit158(t *testing.T) {
	fl := newFakeLauncher()
	fl.onStart = func(s ProcessSpec) error {
		_ = os.WriteFile(s.ConsoleLog, []byte("fatal: cladefsd disconnected\n"), 0o644)
		fl.exited[s.Name] = ExitCodeCladefsdLost
		return nil
	}
	// Override Start so running=false immediately
	fl2 := &exitingLauncher{exitCode: ExitCodeCladefsdLost}
	mgr, err := NewManager(Config{
		RunDir:         t.TempDir(),
		DisableNetwork: true,
		BootTimeout:    5 * time.Second,
	}, WithLauncher(fl2), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	_, err = mgr.Start(context.Background(), LaunchSpec{
		ID:            "ws-fail",
		CellHostPath:  "/mnt/cells/ws-fail",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	})
	if err == nil || !strings.Contains(err.Error(), "158") {
		t.Fatalf("expected fast exit 158 error, got: %v", err)
	}
}

type exitingLauncher struct {
	exitCode int
	unloaded bool
}

func (e *exitingLauncher) Start(_ context.Context, s ProcessSpec) error {
	return os.WriteFile(s.ConsoleLog, []byte("boom cladefsd lost\n"), 0o644)
}
func (e *exitingLauncher) Stop(context.Context, string) error { return nil }
func (e *exitingLauncher) Status(context.Context, string) (ProcessStatus, error) {
	if e.unloaded {
		return ProcessStatus{}, nil
	}
	return ProcessStatus{Loaded: true, Exited: true, ExitCode: e.exitCode}, nil
}
func (e *exitingLauncher) List(context.Context, string) ([]string, error) { return nil, nil }

// When guest PID 1 fails early and reboots, Firecracker exits cleanly with
// exit code 0 and systemd unloads the RemainAfterExit=no transient unit
// (Loaded=false). waitHealthy must fail fast with the console tail rather than
// polling for the full BootTimeout.
func TestManagerStartFailsFastWhenCleanExitUnloadsUnit(t *testing.T) {
	fl := &exitingLauncher{unloaded: true}
	mgr, err := NewManager(Config{
		RunDir:         t.TempDir(),
		DisableNetwork: true,
		BootTimeout:    5 * time.Second,
	}, WithLauncher(fl), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	start := time.Now()
	_, err = mgr.Start(context.Background(), LaunchSpec{
		ID:            "ws-unloaded",
		CellHostPath:  "/mnt/cells/ws-unloaded",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected boot failure when VM unit unloaded, got nil")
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
			t.Fatalf("guestd entry %q in guest tar: guestd boots from the tools disk", name)
		}
	}
}

func TestProcessStatusFromUnitState(t *testing.T) {
	cases := []struct {
		name string
		st   unit.State
		want ProcessStatus
	}{
		{
			name: "oom-kill by systemd-oomd",
			st:   unit.State{Loaded: true, Exited: true, Signal: 9, Result: "oom-kill", OOMKilled: true},
			want: ProcessStatus{Loaded: true, Exited: true, Signal: 9, Result: "oom-kill", OOMKilled: true},
		},
		{
			name: "normal exit 158",
			st:   unit.State{Loaded: true, Exited: true, ExitCode: 158, Result: "exit-code"},
			want: ProcessStatus{Loaded: true, Exited: true, ExitCode: 158, Result: "exit-code"},
		},
		{
			name: "running",
			st:   unit.State{Loaded: true, Running: true, Result: "success", PID: 42, Cgroup: "/hotbed.slice/x.service"},
			want: ProcessStatus{Loaded: true, Running: true, Result: "success", Cgroup: "/hotbed.slice/x.service"},
		},
		{
			name: "deactivating",
			st:   unit.State{Loaded: true, Deactivating: true, Result: "success"},
			want: ProcessStatus{Loaded: true, Deactivating: true, Result: "success"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := processStatus(tc.st); got != tc.want {
				t.Fatalf("processStatus = %+v, want %+v", got, tc.want)
			}
		})
	}
	if !(ProcessStatus{Deactivating: true}).Alive() {
		t.Fatal("Deactivating status must report Alive() == true")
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
	fl := newFakeLauncher()
	fl.onStop = func(_ context.Context, _ string) error {
		// Simulate systemctl stop failing while Firecracker stays alive.
		return errors.New("systemctl stop timed out")
	}
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 100 * time.Millisecond,
	}, WithLauncher(fl), WithDialerFactory(startTestGuestd(t)), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	inst, err := mgr.Start(ctx, LaunchSpec{
		ID:            "ws-stubborn",
		CellHostPath:  "/mnt/cells/ws-stubborn",
		CladefsVMSock: "/run/cladefsd/vm.sock",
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
	fl.mu.Lock()
	fl.onStop = nil
	fl.mu.Unlock()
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
	fl := &fakeKillerLauncher{fakeLauncher: newFakeLauncher()}
	fl.onStop = func(stopCtx context.Context, name string) error {
		if stopCtx.Err() != nil {
			t.Errorf("Stop received cancelled context for %s: %v", name, stopCtx.Err())
			return stopCtx.Err()
		}
		// Leave unit alive so Manager must escalate to Killer.Kill.
		return errors.New("graceful stop hung")
	}
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 100 * time.Millisecond,
	}, WithLauncher(fl), WithDialerFactory(startTestGuestd(t)), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	inst, err := mgr.Start(ctx, LaunchSpec{
		ID:            "base-cladefs-vm-deadbeef",
		CellHostPath:  "/mnt/cells/bases/cladefs/cladefs-vm-deadbeef",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Pass an ALREADY-CANCELLED caller context (the exact base-build abort bug):
	// Manager.Stop(..., syncFS=false) must still stop/kill Firecracker instead
	// of deleting meta.json while leaving the unit running.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := mgr.Stop(cancelledCtx, "base-cladefs-vm-deadbeef", false); err != nil {
		t.Fatalf("Stop(syncFS=false) with cancelled ctx should escalate to Kill and succeed: %v", err)
	}
	fl.mu.Lock()
	kills := slices.Clone(fl.killCalls)
	alive := fl.running[inst.UnitName]
	fl.mu.Unlock()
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

func startSlowShutdownGuestd(t *testing.T, shutdownDelay time.Duration, shutdownErr bool) (func(string) guestd.DialFunc, *atomic.Bool) {
	t.Helper()
	sockDir := shortSockDir(t)
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var completed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/guestd.v1.GuestService/Health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/guestd.v1.GuestService/Shutdown", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(shutdownDelay):
		}
		if shutdownErr {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"internal","message":"sync failed"}`))
			return
		}
		completed.Store(true)
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}, &completed
}

func TestManagerStopSyncFSWaitsBeyondShutdownTimeoutAndFailsOnSyncError(t *testing.T) {
	ctx := context.Background()

	// 1. Sync takes 150ms (> 50ms ShutdownTimeout, < 2s SyncShutdownTimeout):
	// Stop(syncFS=true) must wait for full guest syscall.Sync() instead of
	// killing Firecracker mid-sync (board 11807).
	fl1 := newFakeLauncher()
	dialer1, completed1 := startSlowShutdownGuestd(t, 150*time.Millisecond, false)
	mgr1, err := NewManager(Config{
		RunDir:              shortSockDir(t),
		DisableNetwork:      true,
		BootTimeout:         5 * time.Second,
		ShutdownTimeout:     50 * time.Millisecond,
		SyncShutdownTimeout: 2 * time.Second,
	}, WithLauncher(fl1), WithDialerFactory(dialer1), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}
	inst1, err := mgr1.Start(ctx, LaunchSpec{
		ID:            "prov-slow-sync",
		CellHostPath:  "/mnt/cells/prov-slow-sync",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	})
	if err != nil {
		t.Fatalf("Start 1: %v", err)
	}
	if err := mgr1.Stop(ctx, "prov-slow-sync", true); err != nil {
		t.Fatalf("Stop(syncFS=true) failed on slow sync within SyncShutdownTimeout: %v", err)
	}
	if !completed1.Load() {
		t.Fatal("guest Shutdown(SyncFs=true) did not complete before VM was stopped")
	}
	if _, err := os.Stat(inst1.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed after Stop", inst1.Dir)
	}

	// 2. Sync exceeds SyncShutdownTimeout: Stop(syncFS=true) must still stop
	// Firecracker and clean up metadata, AND return an error so callers never
	// snapshot a half-flushed cell to R2.
	fl2 := newFakeLauncher()
	dialer2, completed2 := startSlowShutdownGuestd(t, 400*time.Millisecond, false)
	mgr2, err := NewManager(Config{
		RunDir:              shortSockDir(t),
		DisableNetwork:      true,
		BootTimeout:         5 * time.Second,
		ShutdownTimeout:     50 * time.Millisecond,
		SyncShutdownTimeout: 80 * time.Millisecond,
	}, WithLauncher(fl2), WithDialerFactory(dialer2), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	inst2, err := mgr2.Start(ctx, LaunchSpec{
		ID:            "prov-timeout-sync",
		CellHostPath:  "/mnt/cells/prov-timeout-sync",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	})
	if err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	if err := mgr2.Stop(ctx, "prov-timeout-sync", true); err == nil {
		t.Fatal("expected Stop(syncFS=true) to fail when guest sync timed out")
	}
	if completed2.Load() {
		t.Fatal("expected timed-out sync not to have completed")
	}
	if st, _ := fl2.Status(ctx, inst2.UnitName); st.Alive() {
		t.Fatalf("VM unit %s must still be stopped after sync timeout", inst2.UnitName)
	}
	if _, err := os.Stat(inst2.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected %s cleaned up after sync timeout stop", inst2.Dir)
	}

	// 3. Cancelled context with syncFS=true: must still stop VM cleanly AND
	// return a non-nil sync-skipped error.
	fl3 := newFakeLauncher()
	mgr3, err := NewManager(Config{
		RunDir:          shortSockDir(t),
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 50 * time.Millisecond,
	}, WithLauncher(fl3), WithDialerFactory(startTestGuestd(t)), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager 3: %v", err)
	}
	inst3, err := mgr3.Start(ctx, LaunchSpec{
		ID:            "prov-cancel-sync",
		CellHostPath:  "/mnt/cells/prov-cancel-sync",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	})
	if err != nil {
		t.Fatalf("Start 3: %v", err)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := mgr3.Stop(cancelledCtx, "prov-cancel-sync", true); err == nil {
		t.Fatal("expected Stop(syncFS=true) with cancelled ctx to report sync skipped")
	}
	if st, _ := fl3.Status(ctx, inst3.UnitName); st.Alive() {
		t.Fatalf("VM unit %s must still be stopped on cancelled ctx", inst3.UnitName)
	}
}

func TestManagerReconnectAdoptsBaseBuildVMsAndReapsProvisioningVMs(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	fl := newFakeLauncher()
	dialer := startTestGuestd(t)

	mgr1, err := NewManager(Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 200 * time.Millisecond,
	}, WithLauncher(fl), WithDialerFactory(dialer), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}

	for _, id := range []string{"ws-keep", "base-proj-vm-11111111", "prov-baseimg-22222222"} {
		if _, err := mgr1.Start(ctx, LaunchSpec{
			ID:            id,
			CellHostPath:  "/mnt/cells/" + id,
			CladefsVMSock: "/run/cladefsd/vm.sock",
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
	}, WithLauncher(fl), WithDialerFactory(dialer))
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
	if st, _ := fl.Status(ctx, "hotbed-vm-"+id); st.Alive() {
		t.Fatalf("provisioning VM %s must be stopped during Reconnect", id)
	}
	if _, err := os.Stat(filepath.Join(runDir, id)); !os.IsNotExist(err) {
		t.Fatalf("expected dir for %s removed", id)
	}
}

func TestManagerReconcileOrphansReapsDirlessZombiesAndPreservesOwnedAndStarting(t *testing.T) {
	ctx := context.Background()
	runDir := shortSockDir(t)
	fl := newFakeLauncher()
	mgr, err := NewManager(Config{
		RunDir:          runDir,
		Slice:           "user-1000-hotbed.slice",
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 200 * time.Millisecond,
	}, WithLauncher(fl), WithDialerFactory(startTestGuestd(t)), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Start a legitimately owned workspace VM.
	if _, err := mgr.Start(ctx, LaunchSpec{
		ID:            "ws-owned",
		CellHostPath:  "/mnt/cells/ws/ws-owned",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	}); err != nil {
		t.Fatalf("Start ws-owned: %v", err)
	}

	// Simulate two dir-less zombie units in systemd (exact ubu1 incident) plus
	// an untracked released workspace zombie and an in-flight starting VM.
	fl.mu.Lock()
	fl.running["hotbed-vm-base-cladefs-vm-b470a516"] = true
	fl.slices["hotbed-vm-base-cladefs-vm-b470a516"] = "user-1000-hotbed.slice"
	fl.running["hotbed-vm-base-cladefs-vm-cba75ac3"] = true
	fl.slices["hotbed-vm-base-cladefs-vm-cba75ac3"] = "user-1000-hotbed.slice"
	fl.running["hotbed-vm-ws-zombie"] = true
	fl.slices["hotbed-vm-ws-zombie"] = "user-1000-hotbed.slice"
	fl.running["hotbed-vm-ws-booting"] = true
	fl.slices["hotbed-vm-ws-booting"] = "user-1000-hotbed.slice"
	fl.mu.Unlock()

	mgr.mu.Lock()
	mgr.starting["ws-booting"] = struct{}{}
	mgr.mu.Unlock()

	reaped, _ := mgr.ReconcileOrphans(ctx, map[string]bool{"ws-owned": true})
	wantReaped := []string{"base-cladefs-vm-b470a516", "base-cladefs-vm-cba75ac3", "ws-zombie"}
	if !slices.Equal(reaped, wantReaped) {
		t.Fatalf("reaped = %q, want %q", reaped, wantReaped)
	}
	for _, id := range wantReaped {
		if st, _ := fl.Status(ctx, "hotbed-vm-"+id); st.Alive() {
			t.Fatalf("zombie %s still alive after ReconcileOrphans", id)
		}
	}
	for _, keep := range []string{"ws-owned", "ws-booting"} {
		if st, _ := fl.Status(ctx, "hotbed-vm-"+keep); !st.Alive() {
			t.Fatalf("owned/starting VM %s was erroneously killed", keep)
		}
	}
	if _, err := os.Stat(filepath.Join(runDir, toolsDirName, "guestd-test.ext4")); err != nil {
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
		// Simulate vsock gone on a duplicate concurrent Shutdown.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"unavailable","message":"vsock gone"}`))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	fl := newFakeLauncher()
	mgr, err := NewManager(Config{
		RunDir:              runDir,
		Slice:               "user-1000-hotbed.slice",
		DisableNetwork:      true,
		BootTimeout:         5 * time.Second,
		ShutdownTimeout:     100 * time.Millisecond,
		SyncShutdownTimeout: 5 * time.Second,
	}, WithLauncher(fl), WithDialerFactory(func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := mgr.Start(ctx, LaunchSpec{
		ID:            "ws-race",
		CellHostPath:  "/mnt/cells/ws-race",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	err1 := make(chan error, 1)
	go func() { err1 <- mgr.Stop(ctx, "ws-race", true) }()
	<-enteredShutdown

	// While Stop is in flight, Start and EnsureNotRunning must reject the ID
	// as busy, and ReconcileOrphans must skip it.
	if _, err := mgr.Start(ctx, LaunchSpec{
		ID:            "ws-race",
		CellHostPath:  "/mnt/cells/ws-race",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	}); !errors.Is(err, ErrVMRunning) {
		t.Fatalf("Start while stopping = %v, want ErrVMRunning", err)
	}
	if err := mgr.EnsureNotRunning(ctx, "ws-race"); !errors.Is(err, ErrVMRunning) {
		t.Fatalf("EnsureNotRunning while stopping = %v, want ErrVMRunning", err)
	}
	if reaped, _ := mgr.ReconcileOrphans(ctx, nil); len(reaped) != 0 {
		t.Fatalf("ReconcileOrphans while stopping reaped %q, want none", reaped)
	}

	// Concurrent Stop(syncFS=true) callers must join the in-flight Stop rather
	// than issuing duplicate Shutdown RPCs or preserving fake crash logs.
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
	fl.mu.Lock()
	stopCount := len(fl.stopCalls)
	fl.mu.Unlock()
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
	fl2 := newFakeLauncher()
	fl2.onStop = func(_ context.Context, name string) error {
		close(enteredNoSync)
		<-releaseNoSync
		fl2.mu.Lock()
		delete(fl2.running, name)
		fl2.exited[name] = 0
		fl2.mu.Unlock()
		return nil
	}
	mgr2, err := NewManager(Config{
		RunDir:          shortSockDir(t),
		DisableNetwork:  true,
		BootTimeout:     5 * time.Second,
		ShutdownTimeout: 50 * time.Millisecond,
	}, WithLauncher(fl2), WithDialerFactory(startTestGuestd(t)), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	if _, err := mgr2.Start(ctx, LaunchSpec{
		ID:            "ws-nosync",
		CellHostPath:  "/mnt/cells/ws-nosync",
		CladefsVMSock: "/run/cladefsd/vm.sock",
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
	fl := newFakeLauncher()
	fl.onStart = func(s ProcessSpec) error {
		consoleWritten <- s.ConsoleLog
		return os.WriteFile(s.ConsoleLog, []byte("[    0.000000] Linux version\n"), 0o644)
	}
	mgr, err := NewManager(Config{
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		BootTimeout:    time.Second,
	}, WithLauncher(fl), WithDialerFactory(func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// The guest boots for three BootTimeouts, a console line every 100 ms,
	// and only then does its guestd answer.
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
	inst, err := mgr.Start(ctx, LaunchSpec{ID: "ws-slow", CellHostPath: "/mnt/cells/ws-slow", CladefsVMSock: "/run/cladefsd/vm.sock"})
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
	fl := newFakeLauncher()
	fl.onStart = func(s ProcessSpec) error {
		return os.WriteFile(s.ConsoleLog, []byte("[    0.000000] Linux version\n[    1.200000] stuck waiting for /dev/vda\n"), 0o644)
	}
	mgr, err := NewManager(Config{
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		BootTimeout:    time.Second,
	}, WithLauncher(fl), WithDialerFactory(func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: filepath.Join(shortSockDir(t), "nobody.sock")})
	}), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	start := time.Now()
	_, err = mgr.Start(t.Context(), LaunchSpec{ID: "ws-hung", CellHostPath: "/mnt/cells/ws-hung", CladefsVMSock: "/run/cladefsd/vm.sock"})
	if err == nil {
		t.Fatal("Start of a hung guest succeeded, want a timeout")
	}
	msg := err.Error()
	if !strings.Contains(msg, "timed out waiting for hotbed-guestd: the guest's console has been silent for 1s") ||
		!strings.Contains(msg, "console tail:\n[    0.000000] Linux version\n[    1.200000] stuck waiting for /dev/vda") {
		t.Fatalf("Start of a hung guest = %q, want the console's silence and its last lines", msg)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("Start of a hung guest took %s, want about BootTimeout (1s)", took)
	}
}

func TestFirecrackerConfigClampsLargeHostDefaults(t *testing.T) {
	cfg := Config{DefaultVCPUs: 48, DefaultMemMiB: 300 * 1024}.Normalized()
	fc := firecrackerConfig(cfg, LaunchSpec{
		ID:            "ws-huge",
		CellHostPath:  "/mnt/cells/ws-huge",
		CladefsVMSock: "/run/cladefsd/vm.sock",
		ToolsDiskPath: "/tmp/tools.ext4",
	}, 3, "/tmp/vsock.sock", NetAlloc{}, false)
	if fc.MachineConfig.VCPUCount != MaxFirecrackerVCPUs {
		t.Fatalf("vcpu_count = %d, want %d", fc.MachineConfig.VCPUCount, MaxFirecrackerVCPUs)
	}
	if fc.MachineConfig.MemSizeMiB != MaxFirecrackerMemMiB {
		t.Fatalf("mem_size_mib = %d, want %d", fc.MachineConfig.MemSizeMiB, MaxFirecrackerMemMiB)
	}
	if want := fmt.Sprintf("HOTBED_VCPUS=%d", MaxFirecrackerVCPUs); !strings.Contains(fc.BootSource.BootArgs, want) {
		t.Fatalf("boot_args = %q, want %q", fc.BootSource.BootArgs, want)
	}
}

type servedMemoryCall struct {
	cellID          string
	socketPath      string
	connectDeadline time.Duration
}

type fakeMemoryCellStore struct {
	mu           sync.Mutex
	next         uint64
	createdBytes []uint64
	createdIDs   []string
	served       []servedMemoryCall
	deletedIDs   []string
	busyLeft     map[string]int
	serveErr     error
	onServe      func(socketPath string) error
}

func (s *fakeMemoryCellStore) CreateMemoryCell(_ context.Context, memBytes uint64) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	id := fmt.Sprintf("0/%d", 900+s.next)
	s.createdBytes = append(s.createdBytes, memBytes)
	s.createdIDs = append(s.createdIDs, id)
	return id, nil
}

func (s *fakeMemoryCellStore) ServeMemoryCell(_ context.Context, cellID, socketPath string, connectDeadline time.Duration) error {
	s.mu.Lock()
	s.served = append(s.served, servedMemoryCall{cellID: cellID, socketPath: socketPath, connectDeadline: connectDeadline})
	err := s.serveErr
	cb := s.onServe
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if cb != nil {
		return cb(socketPath)
	}
	return nil
}

func (s *fakeMemoryCellStore) DeleteMemoryCell(_ context.Context, cellID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busyLeft[cellID] > 0 {
		s.busyLeft[cellID]--
		return storage.ErrBusy
	}
	s.deletedIDs = append(s.deletedIDs, cellID)
	return nil
}

func TestFirecrackerMemoryCellLifecycleAndCleanup(t *testing.T) {
	ctx := t.Context()
	sockDir := shortSockDir(t)
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeControl(ctx, ln) }()

	binDir := t.TempDir()
	fcBin := filepath.Join(binDir, "firecracker")
	// 1. Legacy Firecracker binary (no "memory-cell" token) omits memory-cell and allocates nothing.
	if err := os.WriteFile(fcBin, []byte("old-firecracker-v1.18"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := &fakeMemoryCellStore{busyLeft: map[string]int{}}
	fl := newFakeLauncher()
	runDir := shortSockDir(t)
	mgr, err := NewManager(Config{
		FirecrackerBin: fcBin,
		RunDir:         runDir,
		DisableNetwork: true,
		DefaultMemMiB:  2048,
	}, WithLauncher(fl), WithMemoryCells(store), WithDialerFactory(func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatal(err)
	}

	var capturedJSON []byte
	fl.onStart = func(s ProcessSpec) error {
		for i := range s.Args {
			if s.Args[i] == "--config-file" && i+1 < len(s.Args) {
				capturedJSON, _ = os.ReadFile(s.Args[i+1])
			}
		}
		return nil
	}
	instOld, err := mgr.Start(ctx, LaunchSpec{ID: "ws-old", CellHostPath: "0/10", CladefsVMSock: "/run/cladefsd/vm.sock"})
	if err != nil {
		t.Fatalf("Start legacy: %v", err)
	}
	if instOld.MemoryCell != "" || bytes.Contains(capturedJSON, []byte(`"memory-cell"`)) {
		t.Fatalf("legacy Firecracker should not get memory-cell: inst=%q json=%s", instOld.MemoryCell, capturedJSON)
	}
	if len(store.createdIDs) != 0 {
		t.Fatalf("legacy Firecracker created memory cells: %v", store.createdIDs)
	}
	if err := mgr.Stop(ctx, "ws-old", false); err != nil {
		t.Fatalf("Stop legacy: %v", err)
	}

	// 2. Replace binary in-place with cladefs-78575dda Firecracker containing "memory-cell"
	// (size changes so cached probe invalidates immediately, as in hotbed system upgrade).
	if err := os.WriteFile(fcBin, []byte("new-firecracker-v1.18 PUT /memory-cell NoBootMemoryCell"), 0o755); err != nil {
		t.Fatal(err)
	}
	instNew, err := mgr.Start(ctx, LaunchSpec{ID: "ws-new", CellHostPath: "0/11", CladefsVMSock: "/run/cladefsd/vm.sock", MemMiB: 4096})
	if err != nil {
		t.Fatalf("Start memory-cell: %v", err)
	}
	if instNew.MemoryCell != "0/901" {
		t.Fatalf("instNew.MemoryCell = %q, want 0/901", instNew.MemoryCell)
	}
	if len(store.createdBytes) != 1 || store.createdBytes[0] != uint64(4096)<<20 {
		t.Fatalf("createdBytes = %v, want [%d]", store.createdBytes, uint64(4096)<<20)
	}
	var parsed FirecrackerConfig
	if err := json.Unmarshal(capturedJSON, &parsed); err != nil {
		t.Fatalf("unmarshal vm.json: %v", err)
	}
	if parsed.MemoryCell == nil || parsed.MemoryCell.PathOnHost != "0/901" || parsed.MemoryCell.CladefsdSocket != "/run/cladefsd/vm.sock" || !parsed.MemoryCell.Ephemeral {
		t.Fatalf("vm.json memory-cell = %+v, want path=0/901 sock=/run/cladefsd/vm.sock ephemeral=true", parsed.MemoryCell)
	}
	meta, err := readMeta(instNew.Dir)
	if err != nil || meta.MemoryCell != "0/901" {
		t.Fatalf("meta.json MemoryCell = %q (err=%v), want 0/901", meta.MemoryCell, err)
	}

	// Simulate transient cladefsd EBUSY right after Firecracker exits: Free must retry and delete.
	store.mu.Lock()
	store.busyLeft["0/901"] = 2
	store.mu.Unlock()
	if err := mgr.Stop(ctx, "ws-new", false); err != nil {
		t.Fatalf("Stop memory-cell: %v", err)
	}
	if !slices.Equal(store.deletedIDs, []string{"0/901"}) {
		t.Fatalf("deletedIDs after Stop = %v, want [0/901]", store.deletedIDs)
	}

	// 3. Boot failure (exiting Firecracker) must clean up its freshly allocated memory cell.
	mgrFail, err := NewManager(Config{
		FirecrackerBin: fcBin,
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		BootTimeout:    2 * time.Second,
	}, WithLauncher(&exitingLauncher{exitCode: 1}), WithMemoryCells(store), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgrFail.Start(ctx, LaunchSpec{ID: "ws-bootfail", CellHostPath: "0/12", CladefsVMSock: "/run/cladefsd/vm.sock"}); err == nil {
		t.Fatal("expected boot failure")
	}
	if !slices.Equal(store.deletedIDs, []string{"0/901", "0/902"}) {
		t.Fatalf("deletedIDs after failed Start = %v, want [0/901 0/902]", store.deletedIDs)
	}

	// 4. Reconnect reaping a dead VM from a previous worker incarnation deletes its persisted memory cell.
	deadDir := filepath.Join(runDir, "ws-dead")
	if err := os.MkdirAll(deadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeMeta(deadDir, vmMeta{
		ID:         "ws-dead",
		UnitName:   unitName("ws-dead"),
		CellPath:   "0/13",
		MemoryCell: "0/999",
	}); err != nil {
		t.Fatal(err)
	}
	mgr2, err := NewManager(Config{
		FirecrackerBin: fcBin,
		RunDir:         runDir,
		DisableNetwork: true,
	}, WithLauncher(newFakeLauncher()), WithMemoryCells(store), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr2.Reconnect(ctx); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if !slices.Equal(store.deletedIDs, []string{"0/901", "0/902", "0/999"}) {
		t.Fatalf("deletedIDs after Reconnect reap = %v, want [0/901 0/902 0/999]", store.deletedIDs)
	}
}

func TestFirecrackerMemoryCellClampsGuestRAMToMaxWindow(t *testing.T) {
	ctx := t.Context()
	ctrlSock := filepath.Join(shortSockDir(t), "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeControl(ctx, ln) }()

	fcBin := filepath.Join(t.TempDir(), "firecracker")
	if err := os.WriteFile(fcBin, []byte("firecracker-v1.18 PUT /memory-cell"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := &fakeMemoryCellStore{busyLeft: map[string]int{}}
	fl := newFakeLauncher()
	var capturedJSON []byte
	fl.onStart = func(s ProcessSpec) error {
		for i := range s.Args {
			if s.Args[i] == "--config-file" && i+1 < len(s.Args) {
				capturedJSON, _ = os.ReadFile(s.Args[i+1])
			}
		}
		return nil
	}
	// Simulate a 192 GiB Linux host (like vultr-ams-9926) defaulting VMs to full usable RAM.
	mgr, err := NewManager(Config{
		FirecrackerBin: fcBin,
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		DefaultMemMiB:  188 * 1024,
	}, WithLauncher(fl), WithMemoryCells(store), WithDialerFactory(func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatal(err)
	}

	inst, err := mgr.Start(ctx, LaunchSpec{ID: "ws-big", CellHostPath: "0/20", CladefsVMSock: "/run/cladefsd/vm.sock"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Stop(ctx, "ws-big", false) })

	if inst.MemMiB != MaxFirecrackerMemoryCellMiB {
		t.Fatalf("inst.MemMiB = %d, want %d", inst.MemMiB, MaxFirecrackerMemoryCellMiB)
	}
	wantBytes := uint64(MaxFirecrackerMemoryCellMiB) << 20
	if len(store.createdBytes) != 1 || store.createdBytes[0] != wantBytes {
		t.Fatalf("CreateMemoryCell bytes = %v, want [%d]", store.createdBytes, wantBytes)
	}
	var parsed FirecrackerConfig
	if err := json.Unmarshal(capturedJSON, &parsed); err != nil {
		t.Fatalf("unmarshal vm.json: %v", err)
	}
	if parsed.MachineConfig.MemSizeMiB != MaxFirecrackerMemoryCellMiB {
		t.Fatalf("vm.json mem_size_mib = %d, want %d", parsed.MachineConfig.MemSizeMiB, MaxFirecrackerMemoryCellMiB)
	}

	// Legacy non-memory-cell config still allows up to MaxFirecrackerMemMiB (252 GiB).
	legacy := firecrackerConfig(Config{DefaultMemMiB: 300 * 1024}, LaunchSpec{
		CellHostPath:  "0/21",
		CladefsVMSock: "/run/cladefsd/vm.sock",
	}, 10, "/tmp/v.sock", NetAlloc{}, false)
	if legacy.MachineConfig.MemSizeMiB != MaxFirecrackerMemMiB {
		t.Fatalf("legacy mem_size_mib = %d, want %d", legacy.MachineConfig.MemSizeMiB, MaxFirecrackerMemMiB)
	}
}

func TestFirecrackerMappingsMemoryBackendLifecycleAndFullRAM(t *testing.T) {
	ctx := t.Context()
	ctrlSock := filepath.Join(shortSockDir(t), "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeControl(ctx, ln) }()

	// Firecracker binary with both "memory-backend" and "memory-cell" (cladefs-78575dda+)
	// must prefer Mappings "memory-backend" via ServeMemory and allow full usable RAM (>64 GiB).
	fcBin := filepath.Join(t.TempDir(), "firecracker")
	if err := os.WriteFile(fcBin, []byte("firecracker-v1.18 memory-backend Mappings memory-cell"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := &fakeMemoryCellStore{busyLeft: map[string]int{}}
	fl := newFakeLauncher()
	var capturedJSON []byte
	fl.onStart = func(s ProcessSpec) error {
		for i := range s.Args {
			if s.Args[i] == "--config-file" && i+1 < len(s.Args) {
				capturedJSON, _ = os.ReadFile(s.Args[i+1])
			}
		}
		return nil
	}
	const hostMemMiB = 188 * 1024 // 188 GiB (vultr-ams-9926)
	mgr, err := NewManager(Config{
		FirecrackerBin: fcBin,
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		DefaultMemMiB:  hostMemMiB,
	}, WithLauncher(fl), WithMemoryCells(store), WithDialerFactory(func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatal(err)
	}

	cladefsRunDir := shortSockDir(t)
	cladefsVMSock := filepath.Join(cladefsRunDir, "vm.sock")
	inst, err := mgr.Start(ctx, LaunchSpec{ID: "ws-map", CellHostPath: "0/30", CladefsVMSock: cladefsVMSock})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if inst.MemMiB != hostMemMiB {
		t.Fatalf("inst.MemMiB = %d, want %d (no 64 GiB UFFD cap under Mappings)", inst.MemMiB, hostMemMiB)
	}
	if inst.MemoryCell != "0/901" {
		t.Fatalf("inst.MemoryCell = %q, want 0/901", inst.MemoryCell)
	}
	if len(store.createdBytes) != 1 || store.createdBytes[0] != uint64(hostMemMiB)<<20 {
		t.Fatalf("CreateMemoryCell bytes = %v, want [%d]", store.createdBytes, uint64(hostMemMiB)<<20)
	}
	if len(store.served) != 1 || store.served[0].cellID != "0/901" {
		t.Fatalf("ServeMemoryCell calls = %+v, want 1 call for 0/901", store.served)
	}
	gotSock := store.served[0].socketPath
	// cladefsd runs with ProtectSystem=strict and ReadWritePaths=/run/cladefsd,
	// so the ServeMemory socket must live alongside CladefsVMSock (not inst.Dir).
	if filepath.Dir(gotSock) != cladefsRunDir {
		t.Fatalf("ServeMemory socket dir = %q, want cladefsd dir %q (not VM dir %q)", filepath.Dir(gotSock), cladefsRunDir, inst.Dir)
	}
	if !strings.HasPrefix(filepath.Base(gotSock), "mem-ws-map-") || !strings.HasSuffix(gotSock, ".sock") {
		t.Fatalf("ServeMemory socket name = %q, want mem-ws-map-<rand>.sock", filepath.Base(gotSock))
	}
	// Verify long VM IDs stay well under Linux's 108-byte sun_path limit (including cladefsd's +3 byte .<name>/s temp bind) and remain unique per boot.
	p1 := memoryBackendSocketPath("/run/cladefsd/vm.sock", "base-very-long-project-name-vm-abcdef123456")
	p2 := memoryBackendSocketPath("/run/cladefsd/vm.sock", "base-very-long-project-name-vm-abcdef123456")
	if len(p1)+3 >= 108 {
		t.Fatalf("memoryBackendSocketPath too long (%d + 3 >= 108): %q", len(p1), p1)
	}
	if p1 == p2 {
		t.Fatalf("memoryBackendSocketPath reused identical path across boots: %q", p1)
	}
	var parsed FirecrackerConfig
	if err := json.Unmarshal(capturedJSON, &parsed); err != nil {
		t.Fatalf("unmarshal vm.json: %v", err)
	}
	if parsed.MemoryCell != nil {
		t.Fatalf("vm.json should omit legacy memory-cell when using Mappings backend: %+v", parsed.MemoryCell)
	}
	if parsed.MemoryBackend == nil || parsed.MemoryBackend.BackendType != "Mappings" || parsed.MemoryBackend.BackendPath != gotSock {
		t.Fatalf("vm.json memory-backend = %+v, want Mappings @ %s", parsed.MemoryBackend, gotSock)
	}
	if len(parsed.Cladefs) != 1 || parsed.Cladefs[0].Stream != nil {
		t.Fatalf("cladefs-78575dda binary should omit cladefs stream by default: %+v", parsed.Cladefs)
	}
	if parsed.MachineConfig.MemSizeMiB != hostMemMiB {
		t.Fatalf("vm.json mem_size_mib = %d, want %d", parsed.MachineConfig.MemSizeMiB, hostMemMiB)
	}

	if err := mgr.Stop(ctx, "ws-map", false); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !slices.Equal(store.deletedIDs, []string{"0/901"}) {
		t.Fatalf("deletedIDs after Stop = %v, want [0/901]", store.deletedIDs)
	}

	// Launch failure after ServeMemoryCell must wake the listener socket and delete the cell.
	woke := make(chan struct{}, 1)
	store.onServe = func(sock string) error {
		l, err := net.Listen("unix", sock)
		if err != nil {
			return err
		}
		go func() {
			defer l.Close()
			if c, err := l.Accept(); err == nil {
				_ = c.Close()
				woke <- struct{}{}
			}
		}()
		return nil
	}
	flFail := newFakeLauncher()
	flFail.onStart = func(ProcessSpec) error { return errors.New("systemd start failed") }
	mgrFail, err := NewManager(Config{
		FirecrackerBin: fcBin,
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		DefaultMemMiB:  4096,
	}, WithLauncher(flFail), WithMemoryCells(store), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgrFail.Start(ctx, LaunchSpec{ID: "ws-fail", CellHostPath: "0/31", CladefsVMSock: cladefsVMSock}); err == nil {
		t.Fatal("expected launch failure")
	}
	select {
	case <-woke:
	case <-time.After(2 * time.Second):
		t.Fatal("expected freeResources to wake ServeMemory listener socket on launch failure")
	}
	if !slices.Equal(store.deletedIDs, []string{"0/901", "0/902"}) {
		t.Fatalf("deletedIDs after launch failure = %v, want [0/901 0/902]", store.deletedIDs)
	}

	// Early Firecracker exit AFTER launcher.Start succeeds (before Firecracker
	// connects to ServeMemory, e.g. invalid vm.json) tears down via Free rather
	// than Boot's freeResources. Free must still wake and remove MemoryBackendSock
	// so cladefsd releases the cell before deleteMemoryCell gives up on EBUSY.
	wokeEarlyExit := make(chan struct{}, 1)
	var servedEarlySock string
	store.mu.Lock()
	store.busyLeft["0/903"] = 100 // stays EBUSY until ServeMemory listener is woken
	store.onServe = func(sock string) error {
		servedEarlySock = sock
		l, err := net.Listen("unix", sock)
		if err != nil {
			return err
		}
		go func() {
			defer l.Close()
			if c, err := l.Accept(); err == nil {
				_ = c.Close()
				store.mu.Lock()
				store.busyLeft["0/903"] = 0
				store.mu.Unlock()
				wokeEarlyExit <- struct{}{}
			}
		}()
		return nil
	}
	store.mu.Unlock()
	mgrEarlyExit, err := NewManager(Config{
		FirecrackerBin: fcBin,
		RunDir:         shortSockDir(t),
		DisableNetwork: true,
		DefaultMemMiB:  4096,
		BootTimeout:    2 * time.Second,
	}, WithLauncher(&exitingLauncher{exitCode: 1}), WithMemoryCells(store), fakeToolsDiskOpt(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgrEarlyExit.Start(ctx, LaunchSpec{ID: "ws-early-exit", CellHostPath: "0/32", CladefsVMSock: cladefsVMSock}); err == nil {
		t.Fatal("expected early-exit boot failure")
	}
	select {
	case <-wokeEarlyExit:
	case <-time.After(2 * time.Second):
		t.Fatal("expected Free to wake ServeMemory listener socket on early Firecracker exit")
	}
	if _, err := os.Stat(servedEarlySock); !os.IsNotExist(err) {
		t.Fatalf("expected ServeMemory socket %s removed after early Firecracker exit, stat err=%v", servedEarlySock, err)
	}
	if !slices.Equal(store.deletedIDs, []string{"0/901", "0/902", "0/903"}) {
		t.Fatalf("deletedIDs after early Firecracker exit = %v, want [0/901 0/902 0/903]", store.deletedIDs)
	}
}

func TestFirecrackerCladefsExtentStreamConfig(t *testing.T) {
	ctx := t.Context()
	ctrlSock := filepath.Join(shortSockDir(t), "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeControl(ctx, ln) }()

	for _, tc := range []struct {
		name       string
		binPayload string
		wantStream bool
	}{
		{name: "pre-memory-cell", binPayload: "firecracker-legacy", wantStream: false},
		{name: "memory-cell-only", binPayload: "firecracker memory-cell", wantStream: false},
		{name: "cladefs-78575dda", binPayload: "firecracker memory-backend Mappings memory-cell", wantStream: false},
		{name: "cladefs-63b726e6", binPayload: "firecracker memory-backend Mappings StreamRequired", wantStream: true},
		{name: "future-post-memory-cell", binPayload: "firecracker memory-backend Mappings", wantStream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fcBin := filepath.Join(t.TempDir(), "firecracker")
			if err := os.WriteFile(fcBin, []byte(tc.binPayload), 0o755); err != nil {
				t.Fatal(err)
			}
			fl := newFakeLauncher()
			var capturedJSON []byte
			fl.onStart = func(s ProcessSpec) error {
				for i := range s.Args {
					if s.Args[i] == "--config-file" && i+1 < len(s.Args) {
						capturedJSON, _ = os.ReadFile(s.Args[i+1])
					}
				}
				return nil
			}
			mgr, err := NewManager(Config{
				FirecrackerBin: fcBin,
				RunDir:         shortSockDir(t),
				DisableNetwork: true,
			}, WithLauncher(fl), WithMemoryCells(&fakeMemoryCellStore{busyLeft: map[string]int{}}), WithDialerFactory(func(string) guestd.DialFunc {
				return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
			}), fakeToolsDiskOpt(t))
			if err != nil {
				t.Fatal(err)
			}
			cladefsVMSock := filepath.Join(shortSockDir(t), "vm.sock")
			inst, err := mgr.Start(ctx, LaunchSpec{ID: "ws-stream", CellHostPath: "0/40", CladefsVMSock: cladefsVMSock})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = mgr.Stop(ctx, "ws-stream", false) }()

			var parsed FirecrackerConfig
			if err := json.Unmarshal(capturedJSON, &parsed); err != nil {
				t.Fatalf("unmarshal vm.json: %v", err)
			}
			if len(parsed.Cladefs) != 1 {
				t.Fatalf("cladefs devices = %+v, want 1", parsed.Cladefs)
			}
			got := parsed.Cladefs[0].Stream
			if !tc.wantStream {
				if got != nil {
					t.Fatalf("cladefs stream = %+v, want nil", got)
				}
				return
			}
			wantListener := fmt.Sprintf("%s_%d", inst.VsockUDS, CladefsExtentStreamPort)
			if got == nil || got.Port != CladefsExtentStreamPort || got.Listener != wantListener {
				t.Fatalf("cladefs stream = %+v, want {Port:%d Listener:%q}", got, CladefsExtentStreamPort, wantListener)
			}
			if got.Port == guestd.ControlPort || got.Port == guestd.ShellPort || got.Port == guestd.GitAuthPort || got.Port == guestd.TCPProxyPort {
				t.Fatalf("CladefsExtentStreamPort %d collides with guestd vsock port", got.Port)
			}
		})
	}
}
