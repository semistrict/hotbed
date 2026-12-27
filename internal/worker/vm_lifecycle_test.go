package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/profiler"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/sysinfo"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
	"google.golang.org/protobuf/proto"
)

type lifecycleTestResolver struct {
	mu        sync.Mutex
	clients   map[string]*guestd.Client
	stopped   map[string]bool
	bootCount map[string]int
	stopCount map[string]int
	stopErr   error
	// stoppedErr is what StopVM says after stopping the VM all the same, as
	// a stop whose guest sync failed does.
	stoppedErr error
	// onStop, if set, runs before StopVM acquires r.mu so tests can coordinate
	// concurrent Teardown/ReleaseWorkspace timing.
	onStop    func(wsID string)
	onStopCtx func(ctx context.Context, wsID string)
	// sizes is the size each VM was last asked for.
	sizes map[string]unit.VMBoot
	// cellLost names workspaces whose cell this node no longer knows, which
	// EnsureVM refuses as VMBackend's does.
	cellLost map[string]bool
	// cellBusy names workspaces whose cladefs cell is permanently wedged EBUSY.
	cellBusy map[string]bool
	// bootTimeout names workspaces whose VM times out waiting for hotbed-guestd.
	bootTimeout map[string]bool
	bootError   func(string) error
	onEnsureVM  func(ctx context.Context, wsID string, size unit.VMBoot)
}

func newLifecycleTestResolver() *lifecycleTestResolver {
	return &lifecycleTestResolver{
		clients:     map[string]*guestd.Client{},
		stopped:     map[string]bool{},
		bootCount:   map[string]int{},
		stopCount:   map[string]int{},
		sizes:       map[string]unit.VMBoot{},
		cellLost:    map[string]bool{},
		cellBusy:    map[string]bool{},
		bootTimeout: map[string]bool{},
	}
}

func (r *lifecycleTestResolver) EnsureVM(ctx context.Context, wsID string, size unit.VMBoot) (*guestd.Client, error) {
	r.mu.Lock()
	cb := r.onEnsureVM
	r.mu.Unlock()
	if cb != nil {
		cb(ctx, wsID, size)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sizes[wsID] = size
	if r.bootError != nil {
		if err := r.bootError(wsID); err != nil {
			return nil, err
		}
	}
	if r.cellLost[wsID] {
		return nil, fmt.Errorf("vm %s: %w", wsID, errNoWorkspaceCell)
	}
	if r.cellBusy[wsID] {
		return nil, fmt.Errorf("vm %s: start machine: %w: inspecting root cell: Errno(EBUSY)", wsID, vm.ErrCellBusy)
	}
	if r.bootTimeout[wsID] {
		return nil, fmt.Errorf("vm %s: %w: the guest's console has been silent for 30s", wsID, vm.ErrGuestdBootTimeout)
	}
	if r.stopped[wsID] {
		delete(r.stopped, wsID)
		r.bootCount[wsID]++
	}
	c, ok := r.clients[wsID]
	if !ok {
		return nil, fmt.Errorf("no guestd client for %s", wsID)
	}
	return c, nil
}

func (r *lifecycleTestResolver) ClientFor(wsID string) (*guestd.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped[wsID] {
		return nil, fmt.Errorf("vm %s is stopped", wsID)
	}
	c, ok := r.clients[wsID]
	if !ok {
		return nil, fmt.Errorf("no guestd client for %s", wsID)
	}
	return c, nil
}

func (r *lifecycleTestResolver) StopVM(ctx context.Context, wsID string) error {
	r.mu.Lock()
	hook := r.onStop
	ctxHook := r.onStopCtx
	r.mu.Unlock()
	if ctxHook != nil {
		ctxHook(ctx, wsID)
	}
	if hook != nil {
		hook(wsID)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopErr != nil {
		return r.stopErr
	}
	r.stopped[wsID] = true
	r.stopCount[wsID]++
	return r.stoppedErr
}

func (r *lifecycleTestResolver) VMExit(_ context.Context, _ string) (unit.VMExit, bool) {
	return unit.VMExit{}, false
}

var (
	_ runtime.VMExitReporter = (*lifecycleTestResolver)(nil)
	_ runtime.VMExitReporter = (*VMBackend)(nil)
)

func startLocalTestGuestd(t *testing.T) *guestd.Client {
	t.Helper()
	// Use a 0755 base under /tmp (and chown workDir when running as root) so
	// guestd's unprivileged command user can chdir into WorkDir under sudo
	// test runs (test-linux-root), while keeping socket paths <104 bytes.
	guestBase, err := os.MkdirTemp("/tmp", "hb-susp-gd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(guestBase) })
	if err := os.Chmod(guestBase, 0o755); err != nil {
		t.Fatal(err)
	}
	guestWork := filepath.Join(guestBase, "work")
	guestState := filepath.Join(guestBase, "state")
	guestRun := filepath.Join(guestBase, "run")
	if err := os.MkdirAll(guestWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(guestState, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(guestRun, 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		sp := fake.BaseImage(nil).Spec.Normalized()
		_ = os.Chown(guestWork, sp.UID, sp.GID)
	}
	ctrlSock := filepath.Join(guestBase, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  guestWork,
		StateDir: guestState,
		RunDir:   guestRun,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.ServeControl(ctx, ln) }()
	c := guestd.NewClient(guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock}))
	if _, err := c.WaitReady(ctx); err != nil {
		t.Fatalf("guestd WaitReady: %v", err)
	}
	return c
}

func newLifecycleTestEngine(t *testing.T) (*Engine, *lifecycleTestResolver, *fake.System, *time.Time) {
	t.Helper()
	return newLifecycleTestEngineWith(t, nil)
}

// newLifecycleTestEngineWith is newLifecycleTestEngine's, its config as
// more makes it.
func newLifecycleTestEngineWith(t *testing.T, more func(*EngineConfig)) (*Engine, *lifecycleTestResolver, *fake.System, *time.Time) {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	sys := fake.NewSystem()
	sys.Mem = sysinfo.Mem{Total: 16 << 30, Available: 12 << 30}
	resolver := newLifecycleTestResolver()
	rt := runtime.NewGuestRuntime(resolver)
	cfg := EngineConfig{
		Dir:        dir,
		NodeID:     "n1",
		Host:       "worker1",
		Store:      store,
		BaseImage:  fake.BaseImage(store),
		Units:      &fake.Units{},
		Runtime:    rt,
		RuntimeFor: func(string) bool { return true },
		System:     sys,
		Now:        func() time.Time { return now },
	}
	if more != nil {
		more(&cfg)
	}
	eng, err := NewEngine(ctx, cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, resolver, sys, &now
}

func seedTestVMWorkspace(t *testing.T, eng *Engine, resolver *lifecycleTestResolver, wsID string, now time.Time) {
	t.Helper()
	resolver.mu.Lock()
	resolver.clients[wsID] = startLocalTestGuestd(t)
	resolver.mu.Unlock()
	eng.mu.Lock()
	eng.vmWorkspaces.Store(wsID, struct{}{})
	eng.workspaces[wsID] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id:           wsID,
			Project:      "demo",
			State:        idle,
			Runtime:      runtime.KindVM,
			LastActiveAt: now.UnixMilli(),
		},
		Volume: "ws/" + wsID,
	}}
	eng.mu.Unlock()
}

// Two VMs cannot share a workspace's disk and each command runs in a VM of
// its own: a second command in a workspace waits while the first runs, the
// first's VM stops as soon as it ends, and the second boots a new one.
func TestSecondCommandInWorkspaceWaitsAndGetsAVMOfItsOwn(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-shared", *now)
	ctx := t.Context()

	c1, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-1", WorkspaceId: "ws-shared", Args: []string{"/bin/sh", "-c", "sleep 60"},
	})
	if err != nil {
		t.Fatalf("Exec c1: %v", err)
	}
	eng.step(ctx)
	*now = now.Add(time.Second)
	c2, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-2", WorkspaceId: "ws-shared", Args: []string{"/bin/sh", "-c", "echo SECOND_VM"},
	})
	if err != nil {
		t.Fatalf("Exec c2: %v", err)
	}
	eng.step(ctx)

	if cur, _ := eng.Command(c1.Id); cur.State != running {
		t.Fatalf("cmd-1 = %v (%q), want running", cur.State, cur.Reason)
	}
	if cur, _ := eng.Command(c2.Id); cur.State != queued || cur.Reason != "waiting for its workspace: command cmd-1 runs in its VM" {
		t.Fatalf("cmd-2 beside cmd-1 = %v (%q), want queued for its workspace", cur.State, cur.Reason)
	}

	if _, err := eng.Stop(ctx, c1.Id, "done"); err != nil {
		t.Fatalf("Stop c1: %v", err)
	}
	waitForCommandState(t, eng, c2.Id, succeeded)
	waitForVMRetireIdle(t, eng)

	resolver.mu.Lock()
	stops, boots := resolver.stopCount["ws-shared"], resolver.bootCount["ws-shared"]
	resolver.mu.Unlock()
	// cmd-1's VM stopped as it ended, cmd-2 booted a new one, and that
	// stopped as cmd-2 ended.
	if stops != 2 || boots != 1 {
		t.Fatalf("ws-shared stops=%d boots=%d, want 2 stops and 1 boot", stops, boots)
	}
	logPath, _ := eng.logPath(c2.Id)
	if got, _ := os.ReadFile(logPath); !strings.Contains(string(got), "SECOND_VM") {
		t.Fatalf("cmd-2 log = %q, want SECOND_VM", got)
	}
}

// waitForVMRetireIdle waits for any asynchronous retireOneVM goroutines
// dispatched by Engine.step to finish.
func waitForVMRetireIdle(t *testing.T, eng *Engine) {
	t.Helper()
	eventuallyTrue(t, "in-flight VM retirements finished", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, w := range eng.workspaces {
			if w.vmRetiring {
				return false
			}
		}
		return true
	})
}

// waitForCommandState steps eng until command id is in state want.
func waitForCommandState(t *testing.T, eng *Engine, id string, want pb.CommandState) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		eng.step(t.Context())
		cur, ok := eng.Command(id)
		if ok && cur.State == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s to be %v: it is %v (%q)", id, want, cur.GetState(), cur.GetReason())
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// A VM booted ahead of any command (to prepare the workspace or sync a
// checkout) waits freshVMGrace for its command, then stops too. A command
// boots a new one on the workspace's disk, and that one stops as soon as the
// command ends: no VM idles between commands.
func TestFreshVMStopsAfterGraceAndEachCommandStopsItsVM(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-idle", *now)
	ctx := t.Context()
	stops := func() int {
		resolver.mu.Lock()
		defer resolver.mu.Unlock()
		return resolver.stopCount["ws-idle"]
	}

	*now = now.Add(freshVMGrace - time.Second)
	eng.step(ctx)
	if n := stops(); n != 0 {
		t.Fatalf("fresh ws-idle stopped %d times within freshVMGrace, want 0", n)
	}
	*now = now.Add(2 * time.Second)
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	if n := stops(); n != 1 {
		t.Fatalf("fresh ws-idle stopped %d times past freshVMGrace, want 1", n)
	}
	// A stopped VM is not stopped again.
	*now = now.Add(time.Minute)
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	if n := stops(); n != 1 {
		t.Fatalf("stopped ws-idle stopped %d times, want still 1", n)
	}

	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-wake", WorkspaceId: "ws-idle", Args: []string{"/bin/sh", "-c", "echo BOOTED_FOR_ME"},
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	waitForCommandState(t, eng, cmd.Id, succeeded)
	waitForVMRetireIdle(t, eng)
	resolver.mu.Lock()
	boots := resolver.bootCount["ws-idle"]
	resolver.mu.Unlock()
	if boots != 1 {
		t.Fatalf("ws-idle boots = %d, want 1 for cmd-wake", boots)
	}
	if n := stops(); n != 2 {
		t.Fatalf("ws-idle stops after cmd-wake ended = %d, want 2: its VM stops with it", n)
	}
	logPath, _ := eng.logPath(cmd.Id)
	if got, _ := os.ReadFile(logPath); !strings.Contains(string(got), "BOOTED_FOR_ME") {
		t.Fatalf("log missing BOOTED_FOR_ME: %q", got)
	}
}

// If stopping a VM whose command ended fails, its host RAM is reclaimed so it
// does not pin memory while it waits a minute to be stopped again.
func TestVMStopFailureReclaimsHostRAMAndRetries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	sys := fake.NewSystem()
	vmCG := "/user.slice/user-1000.slice/user-1000-hotbed.slice/hotbed-vm-ws-stuck.service"
	inner := &hostVMReclaimUnits{
		Units: &fake.Units{},
		vmUnits: map[string]unit.State{
			"hotbed-vm-ws-stuck": {Loaded: true, Running: true, Cgroup: vmCG},
		},
		vmMem: map[string]unit.MemoryUse{
			vmCG: {Anon: 1024 << 20, Swap: 0},
		},
	}
	resolver := newLifecycleTestResolver()
	resolver.stopErr = fmt.Errorf("simulated stop failure")
	rt := runtime.NewGuestRuntime(resolver)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:        dir,
		NodeID:     "n1",
		Host:       "worker1",
		Store:      store,
		BaseImage:  fake.BaseImage(store),
		Units:      inner,
		Runtime:    rt,
		RuntimeFor: func(string) bool { return true },
		System:     sys,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	seedTestVMWorkspace(t, eng, resolver, "ws-stuck", now)
	eng.mu.Lock()
	eng.workspaces["ws-stuck"].vmUsed = true // a command ran in it and ended
	eng.mu.Unlock()

	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	inner.mu.Lock()
	calls := len(inner.reclaimCalls)
	reclaimed := int64(0)
	if calls > 0 {
		reclaimed = inner.reclaimCalls[0].n
	}
	inner.mu.Unlock()
	wantReclaim := int64(1024<<20) - vmHostMinResidentBytes
	if calls != 1 || reclaimed != wantReclaim {
		t.Fatalf("after a failed stop: host reclaim calls=%d bytes=%d, want 1 call of %d bytes", calls, reclaimed, wantReclaim)
	}

	// Within the minute it does not try again; past it, it stops.
	resolver.mu.Lock()
	resolver.stopErr = nil
	resolver.mu.Unlock()
	now = now.Add(30 * time.Second)
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	resolver.mu.Lock()
	stops := resolver.stopCount["ws-stuck"]
	resolver.mu.Unlock()
	if stops != 0 {
		t.Fatalf("ws-stuck stopped %d times within the retry minute, want 0", stops)
	}
	now = now.Add(31 * time.Second)
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	resolver.mu.Lock()
	stops = resolver.stopCount["ws-stuck"]
	resolver.mu.Unlock()
	if stops != 1 {
		t.Fatalf("ws-stuck stopped %d times past the retry minute, want 1", stops)
	}
	eng.mu.Lock()
	used := eng.workspaces["ws-stuck"].vmUsed
	eng.mu.Unlock()
	if used {
		t.Fatal("ws-stuck vmUsed after its VM stopped, want false: the next VM is new")
	}
}

type lockCheckUnits struct {
	*fake.Units
	eng       *Engine
	mu        sync.Mutex
	memCalls  int
	lockedErr bool
}

func (u *lockCheckUnits) Memory(cgroup string) (unit.MemoryUse, error) {
	u.mu.Lock()
	u.memCalls++
	u.mu.Unlock()
	if !u.eng.mu.TryLock() {
		u.mu.Lock()
		u.lockedErr = true
		u.mu.Unlock()
	} else {
		u.eng.mu.Unlock()
	}
	return u.Units.Memory(cgroup)
}

// Engine.step must read Units.Memory outside e.mu so a slow cgroup or VM vsock
// memory read never blocks heartbeats, RPCs, or Stop calls across the worker.
func TestStepReadsMemoryOutsideEngineLock(t *testing.T) {
	t.Parallel()
	baseUnits := &fake.Units{}
	units := &lockCheckUnits{Units: baseUnits}
	sys := fake.NewSystem()
	store := &fake.Store{Root: t.TempDir()}
	now := time.Unix(1795400000, 0)
	e, err := NewEngine(t.Context(), EngineConfig{
		Dir: t.TempDir(), NodeID: "n", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: sys, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	units.eng = e
	if err := os.MkdirAll(filepath.Join(store.Path("ws/a"), "work", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.workspaces["a"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{Id: "a", Project: "app", Repos: []*pb.WorkspaceRepo{{Repo: "app"}}, State: idle},
		Volume:    "ws/a",
	}}
	_ = e.start(t, baseUnits, &now, "c-1", "a", "build")

	now = now.Add(time.Second)
	e.step(t.Context())

	units.mu.Lock()
	calls, wasLocked := units.memCalls, units.lockedErr
	units.mu.Unlock()
	if calls == 0 {
		t.Fatal("expected Units.Memory to be called during step")
	}
	if wasLocked {
		t.Fatal("Units.Memory was called while Engine.mu was held")
	}
}

// --vm-cpus and --vm-mem size the VM a command boots, and only that: the
// node reserves for it only what it reserves for any command.
func TestCommandVMSizeSizesItsVMOnly(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-sz", *now)
	ctx := t.Context()

	c, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-sz", WorkspaceId: "ws-sz", VmCpus: 2, VmMemoryBytes: 3<<30 + 1,
		Args: []string{"/bin/sh", "-c", "sleep 60"},
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	eng.step(ctx)
	if cur, _ := eng.Command(c.Id); cur.State != running {
		t.Fatalf("cmd-sz = %v (%q), want running", cur.State, cur.Reason)
	}
	resolver.mu.Lock()
	got := resolver.sizes["ws-sz"]
	resolver.mu.Unlock()
	if got != (unit.VMBoot{VCPUs: 2, MemMiB: 3073}) {
		t.Fatalf("VM size asked = %+v, want 2 vCPUs, 3073 MiB (rounded up)", got)
	}
	if r := eng.Heartbeat("cl").ReservedMemoryBytes; r != defaultReservation {
		t.Fatalf("reserved = %d, want the default %d: a VM's size is not a reservation", r, defaultReservation)
	}
	_, _ = eng.Stop(ctx, c.Id, "done")
}

// A measurement in a VM boots its VM on the node's measurement CPUs, a vCPU
// on each unless it asks fewer, once the node is isolated; more than there
// are is refused, as they would share them.
func TestBenchCommandBootsItsVMOnTheMeasurementCPUs(t *testing.T) {
	t.Parallel()
	iso := fake.NewIsolation("4-7,12-15", 8)
	eng, resolver, _, now := newLifecycleTestEngineWith(t, func(c *EngineConfig) { c.Bench = iso })
	ctx := t.Context()
	for _, tc := range []struct {
		ws     string
		vmCPUs int32
		want   unit.VMBoot
	}{
		{"ws-all", 0, unit.VMBoot{VCPUs: 8, BenchCPUs: "4-7,12-15"}},
		{"ws-two", 2, unit.VMBoot{VCPUs: 2, BenchCPUs: "4-7,12-15"}},
	} {
		seedTestVMWorkspace(t, eng, resolver, tc.ws, *now)
		c, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "m-" + tc.ws, WorkspaceId: tc.ws, Bench: true, VmCpus: tc.vmCPUs, Args: []string{"/bin/sh", "-c", "sleep 60"}})
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		ons := iso.Ons()
		eng.step(ctx)
		if cur, _ := eng.Command(c.Id); cur.State != running {
			t.Fatalf("%s = %v (%q), want running", c.Id, cur.State, cur.Reason)
		}
		resolver.mu.Lock()
		got := resolver.sizes[tc.ws]
		resolver.mu.Unlock()
		if got != tc.want {
			t.Errorf("%s's VM booted as %+v, want %+v", c.Id, got, tc.want)
		}
		if iso.Ons() != ons+1 {
			t.Errorf("%s: isolated %d times before it started, want once", c.Id, iso.Ons()-ons)
		}
		_, _ = eng.Stop(ctx, c.Id, "done")
		eng.step(ctx)
		waitForVMRetireIdle(t, eng)
	}

	seedTestVMWorkspace(t, eng, resolver, "ws-many", *now)
	_, err := eng.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws-many", Bench: true, VmCpus: 9, Args: []string{"nproc"}})
	if want := "INVALID_ARGS: --vm-cpus 9: a measurement's VM on worker1 runs on its 8 measurement CPUs (4-7,12-15), a vCPU on each"; err == nil || err.Error() != want {
		t.Fatalf("--bench --vm-cpus 9: err = %v, want %q", err, want)
	}
}

// The VM a measurement ran in, in the measurement's slice and pinned to its
// CPUs, is the measurement's alone: it stops once the measurement ends,
// even with a shell open in it, and no other measurement starts until it
// has (its stop failing at first).
func TestMeasuredVMStopsBeforeAnotherMeasurement(t *testing.T) {
	t.Parallel()
	iso := fake.NewIsolation("4-7", 4)
	eng, resolver, _, now := newLifecycleTestEngineWith(t, func(c *EngineConfig) { c.Bench = iso })
	ctx := t.Context()
	seedTestVMWorkspace(t, eng, resolver, "ws-a", *now)
	seedTestVMWorkspace(t, eng, resolver, "ws-b", *now)
	first, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "m-a", WorkspaceId: "ws-a", Bench: true, Args: []string{"/bin/sh", "-c", "sleep 60"}})
	if err != nil {
		t.Fatal(err)
	}
	eng.step(ctx)
	if cur, _ := eng.Command(first.Id); cur.State != running {
		t.Fatalf("m-a = %v (%q), want running", cur.State, cur.Reason)
	}
	shellDone := make(chan struct{})
	eng.mu.Lock()
	eng.shells["sh-a"] = fakeShell("sh-a", "ws-a", func() {}, shellDone)
	eng.mu.Unlock()
	t.Cleanup(func() { close(shellDone) }) // before the engine closes, waiting for its shells
	resolver.mu.Lock()
	resolver.stopErr = fmt.Errorf("simulated stop failure")
	resolver.mu.Unlock()
	if _, err := eng.Stop(ctx, first.Id, "done"); err != nil {
		t.Fatal(err)
	}
	second, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "m-b", WorkspaceId: "ws-b", Bench: true, Args: []string{"/bin/sh", "-c", "sleep 60"}})
	if err != nil {
		t.Fatal(err)
	}
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	want := "waiting for the VM a measurement ran in, workspace ws-a's, to stop"
	if cur, _ := eng.Command(second.Id); cur.State != queued || cur.Reason != want {
		t.Fatalf("m-b = %v (%q), want queued: %q", cur.State, cur.Reason, want)
	}

	resolver.mu.Lock()
	resolver.stopErr = nil
	resolver.mu.Unlock()
	*now = now.Add(61 * time.Second)
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	eng.mu.Lock()
	for _, id := range []string{"ws-a", "ws-b"} {
		w := eng.workspaces[id]
		if !w.vm.TryLock() {
			t.Errorf("%s still locked after retirement was reported complete", id)
		} else {
			w.vm.Unlock()
		}
	}
	eng.mu.Unlock()
	eng.step(ctx)
	resolver.mu.Lock()
	stops := resolver.stopCount["ws-a"]
	resolver.mu.Unlock()
	if stops != 1 {
		t.Errorf("ws-a's VM stopped %d times with a shell open in it, want once", stops)
	}
	if cur, _ := eng.Command(second.Id); cur.State != running {
		t.Errorf("m-b = %v (%q) once ws-a's VM stopped, want running", cur.State, cur.Reason)
	}
	_, _ = eng.Stop(ctx, second.Id, "done")
}

// A command asks of its VM only what its workspace and node can give.
func TestExecRefusesVMRequestsItCannotMeet(t *testing.T) {
	t.Parallel()
	e, _, _, _ := parkEngine(t) // host runtime: no VMs
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{WorkspaceId: "a", VmCpus: 2, Args: []string{"true"}}); err == nil ||
		err.Error() != "INVALID_ARGS: workspace a runs commands on the host: --vm-cpus and --vm-mem need the vm runtime" {
		t.Fatalf("--vm-cpus on a host workspace: err = %v", err)
	}

	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-big", *now)
	eng.mu.Lock()
	eng.resources.Cpus, eng.resources.MemoryBytes = 8, 16<<30
	eng.mu.Unlock()
	if _, err := eng.Exec(t.Context(), &pb.RunCommandRequest{WorkspaceId: "ws-big", VmCpus: 9, Args: []string{"true"}}); err == nil ||
		err.Error() != "INVALID_ARGS: --vm-cpus 9: worker1 has 8 CPUs" {
		t.Fatalf("--vm-cpus 9 on 8 CPUs: err = %v", err)
	}
	if _, err := eng.Exec(t.Context(), &pb.RunCommandRequest{WorkspaceId: "ws-big", VmMemoryBytes: 17 << 30, Args: []string{"true"}}); err == nil ||
		err.Error() != "INVALID_ARGS: --vm-mem 17.0 GiB: a VM on worker1 takes 0.5 GiB to 16.0 GiB" {
		t.Fatalf("--vm-mem 17G on 16 GiB: err = %v", err)
	}
}

// A VM a sync, file read or shell is using is not stopped under it, even one
// whose command ended: it stops once they let it go.
func TestVMInUseIsNotStopped(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-use", *now)
	eng.mu.Lock()
	eng.workspaces["ws-use"].vmUsed = true // a command ran in it and ended
	eng.mu.Unlock()
	stops := func() int {
		resolver.mu.Lock()
		defer resolver.mu.Unlock()
		return resolver.stopCount["ws-use"]
	}

	release, err := eng.useVM("ws-use")
	if err != nil {
		t.Fatal(err)
	}
	eng.step(t.Context())
	if n := stops(); n != 0 {
		t.Fatalf("ws-use stopped %d times while in use, want 0", n)
	}
	release()
	eng.step(t.Context())
	waitForVMRetireIdle(t, eng)
	if n := stops(); n != 1 {
		t.Fatalf("ws-use stopped %d times once let go, want 1", n)
	}
}

// A shell open in a fresh VM keeps it: a command asking no size runs in it,
// and one asking a size of its own waits rather than reboot it under the
// shell.
func TestSizedCommandWaitsForAShellsVM(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-sh", *now)
	eng.mu.Lock()
	eng.shells["sh-1"] = fakeShell("sh-1", "ws-sh", nil, make(chan struct{}))
	eng.mu.Unlock()
	t.Cleanup(func() { // the shell closes before the engine does
		eng.mu.Lock()
		delete(eng.shells, "sh-1")
		eng.mu.Unlock()
	})
	ctx := t.Context()

	sized, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-big", WorkspaceId: "ws-sh", VmCpus: 2, Args: []string{"/bin/sh", "-c", "true"}})
	if err != nil {
		t.Fatalf("Exec sized: %v", err)
	}
	eng.step(ctx)
	if cur, _ := eng.Command(sized.Id); cur.State != queued || cur.Reason != "waiting for its workspace: a shell is open in its VM, and it asks a VM of its own (its size, or a measurement's)" {
		t.Fatalf("sized command beside a shell = %v (%q), want queued for the shell", cur.State, cur.Reason)
	}
	_, _ = eng.Stop(ctx, sized.Id, "done")

	plain, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-plain", WorkspaceId: "ws-sh", Args: []string{"/bin/sh", "-c", "echo IN_SHELLS_VM"}})
	if err != nil {
		t.Fatalf("Exec plain: %v", err)
	}
	waitForCommandState(t, eng, plain.Id, succeeded)
	if n := func() int { resolver.mu.Lock(); defer resolver.mu.Unlock(); return resolver.stopCount["ws-sh"] }(); n != 0 {
		t.Fatalf("ws-sh stopped %d times with a shell open in it, want 0", n)
	}
}

// A node profile reads the profiles of VMs that are up, and boots none: most
// workspaces' VMs are down between commands. It says whose time it then cannot
// break down.
func TestNodeProfileBootsNoVM(t *testing.T) {
	t.Parallel()
	prof := fake.NewProfiler()
	eng, resolver, _, now := newLifecycleTestEngineWith(t, func(cfg *EngineConfig) { cfg.Profiler = prof })
	seedTestVMWorkspace(t, eng, resolver, "ws-down", *now)
	if err := resolver.StopVM(t.Context(), "ws-down"); err != nil {
		t.Fatal(err)
	}
	prof.Store.Record(profiler.Sample{
		VM: "ws-down", Timestamp: *now, Comm: "fc_vcpu 0",
		Frames: []profiler.ResolvedFrame{{Name: "ioctl", FrameType: "native"}},
	})
	p, err := eng.NodeProfile(t.Context(), "worker1", &pb.GetProfileRequest{})
	if err != nil {
		t.Fatalf("NodeProfile: %v", err)
	}
	if len(p.Vms) != 1 || p.Vms[0].Id != "ws-down" || p.Vms[0].Note == "" || p.MatchedSamples != 1 {
		t.Fatalf("NodeProfile = %d samples, VMs %v; want ws-down's, with a note why it has no profile", p.MatchedSamples, p.Vms)
	}
	resolver.mu.Lock()
	_, asked := resolver.sizes["ws-down"]
	boots := resolver.bootCount["ws-down"]
	resolver.mu.Unlock()
	if asked || boots != 0 {
		t.Fatalf("NodeProfile asked ws-down's VM up (asked=%v boots=%d), want it left down", asked, boots)
	}
}

// A stop that errs but leaves the VM gone (its guest's sync failed) counts
// as a stop: the workspace's next command does not wait a minute for it.
func TestVMGoneDespiteStopErrorCountsAsStopped(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-err", *now)
	resolver.mu.Lock()
	resolver.stoppedErr = fmt.Errorf("guest shutdown/sync failed: connection reset")
	resolver.mu.Unlock()
	eng.mu.Lock()
	eng.workspaces["ws-err"].vmUsed = true
	eng.mu.Unlock()

	eng.step(t.Context())
	waitForVMRetireIdle(t, eng)
	eng.mu.Lock()
	used, retryAt := eng.workspaces["ws-err"].vmUsed, eng.workspaces["ws-err"].vmRetryAt
	eng.mu.Unlock()
	if used || !retryAt.IsZero() {
		t.Fatalf("after a stop that erred but left no VM: vmUsed=%v vmRetryAt=%v, want false and zero", used, retryAt)
	}
}

// A sized command, which may boot its workspace's VM again at its size,
// waits while a sync, file read or shell uses the VM, and starts once it is
// let go.
func TestSizedCommandWaitsWhileItsVMIsInUse(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-busy", *now)
	ctx := t.Context()
	release, err := eng.useVM("ws-busy")
	if err != nil {
		t.Fatal(err)
	}
	c, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-sz2", WorkspaceId: "ws-busy", VmMemoryBytes: 1 << 30, Args: []string{"/bin/sh", "-c", "sleep 60"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	eng.step(ctx)
	if cur, _ := eng.Command(c.Id); cur.State != queued || cur.Reason != "waiting for its workspace: a sync, file read or shell is using its VM" {
		t.Fatalf("sized command while its VM is in use = %v (%q), want queued", cur.State, cur.Reason)
	}
	release()
	eng.step(ctx)
	if cur, _ := eng.Command(c.Id); cur.State != running {
		t.Fatalf("sized command once its VM is let go = %v (%q), want running", cur.State, cur.Reason)
	}
	_, _ = eng.Stop(ctx, c.Id, "done")
}

// The VM of a failed workspace, in which nothing will run, stops.
func TestFailedWorkspaceVMStops(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-failed", *now)
	eng.mu.Lock()
	eng.workspaces["ws-failed"].ws().State = failedWS
	eng.mu.Unlock()
	eng.step(t.Context())
	waitForVMRetireIdle(t, eng)
	resolver.mu.Lock()
	stops := resolver.stopCount["ws-failed"]
	resolver.mu.Unlock()
	if stops != 1 {
		t.Fatalf("failed workspace's VM stopped %d times, want 1", stops)
	}
}

// A fresh VM does not idle for a command still queued, waiting for room, past
// freshVMGrace: holding its RAM would keep that room from coming. The
// command boots its own VM once admitted.
func TestFreshVMDoesNotIdleForAQueuedCommand(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-q", *now)
	eng.mu.Lock()
	eng.workspaces["ws-q"].ws().LastActiveAt = now.UnixMilli()
	eng.commands["waits"] = eng.newCommand(&pb.CommandRecord{Command: &pb.Command{Id: "waits", WorkspaceId: "ws-q", State: queued, Limits: &pb.CommandLimits{}}})
	eng.mu.Unlock()
	t.Cleanup(func() {
		eng.mu.Lock()
		delete(eng.commands, "waits")
		eng.mu.Unlock()
	})

	*now = now.Add(freshVMGrace + time.Second)
	eng.mu.Lock()
	why := eng.retireReasonLocked(eng.workspaces["ws-q"])
	eng.mu.Unlock()
	if why != "no command ran in it" {
		t.Fatalf("fresh VM past its grace with a command queued for it: retire reason %q, want %q", why, "no command ran in it")
	}
}

type reclaimCall struct {
	wsID  string
	cmdID string
	bytes int64
}

type proactiveReclaimSpyRuntime struct {
	runtime.WorkspaceRuntime
	mu      sync.Mutex
	calls   []reclaimCall
	ch      chan reclaimCall
	blockCh chan struct{}
}

func (r *proactiveReclaimSpyRuntime) Kind() string { return runtime.KindVM }

func (r *proactiveReclaimSpyRuntime) Reclaim(ctx context.Context, wsID, cmdID string, bytes int64) error {
	call := reclaimCall{wsID: wsID, cmdID: cmdID, bytes: bytes}
	r.mu.Lock()
	r.calls = append(r.calls, call)
	ch := r.ch
	blockCh := r.blockCh
	r.mu.Unlock()
	if ch != nil {
		ch <- call
	}
	if blockCh != nil {
		select {
		case <-blockCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *proactiveReclaimSpyRuntime) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func TestMeasurementWaitsForPreviousGuestReclaim(t *testing.T) {
	t.Parallel()
	e := &Engine{vmCacheReclaim: map[string]vmCacheReclaimState{"ws": {inFlight: true}}}
	w := &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "ws"}}}
	c := &command{rec: &pb.CommandRecord{Command: &pb.Command{WorkspaceId: "ws", Bench: true, State: queued}}}
	if e.vmBlockerLocked(c, w) == "" {
		t.Fatal("measurement admitted during guest reclaim")
	}
	e.vmCacheReclaim["ws"] = vmCacheReclaimState{lastAt: time.Now()}
	if reason := e.vmBlockerLocked(c, w); reason != "" {
		t.Fatalf("measurement blocked after guest reclaim: %s", reason)
	}
}

func TestProactiveGuestCacheReclaimUnderHostPressure(t *testing.T) {
	t.Parallel()
	spy := &proactiveReclaimSpyRuntime{ch: make(chan reclaimCall, 8)}
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	sys := fake.NewSystem()
	sys.Mem = sysinfo.Mem{Total: 16 << 30, Available: 12 << 30}
	now := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)

	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir:        dir,
		NodeID:     "node-vm",
		Host:       "node-vm.tail.ts.net",
		BaseImage:  fake.BaseImage(store),
		Store:      store,
		Units:      &fake.Units{},
		Runtime:    spy,
		RuntimeFor: func(string) bool { return true },
		System:     sys,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// Seed a running VM command in ws-hot.
	eng.mu.Lock()
	eng.commands["c-run"] = eng.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "c-run", WorkspaceId: "ws-hot", State: running, Limits: &pb.CommandLimits{}},
	})
	eng.mu.Unlock()

	waitCall := func(wantWS string) {
		t.Helper()
		select {
		case got := <-spy.ch:
			if got.wsID != wantWS || got.cmdID != "" || got.bytes != 0 {
				t.Fatalf("reclaim call = %+v, want {wsID:%q cmdID:\"\" bytes:0}", got, wantWS)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for proactive guest cache reclaim on %s", wantWS)
		}
	}

	// 1. Comfortable host (0% PSI, 50% used): no reclaim.
	sys.SetUsed(8 << 30)
	sys.Psi = 0
	eng.Sample()
	eng.bg.Wait()
	if got := spy.count(); got != 0 {
		t.Fatalf("reclaims under comfortable host = %d, want 0", got)
	}

	// 2. Pressure should reclaim ordinary VMs while leaving a measurement
	// alone. Keep both running through the PSI, DAX and usage cases below.
	sys.Psi = 6.0
	eng.mu.Lock()
	eng.commands["measure"] = eng.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "measure", WorkspaceId: "ws-bench", State: running, Bench: true, Limits: &pb.CommandLimits{}},
	})
	eng.mu.Unlock()
	eng.Sample()
	waitCall("ws-hot")
	eng.bg.Wait()
	if got := spy.count(); got != 1 {
		t.Fatalf("reclaims with one ordinary VM and one measurement = %d, want 1", got)
	}

	// 3. Within cooldown, another Sample does not re-trigger.
	now = now.Add(guestCacheReclaimCooldown - time.Second)
	eng.Sample()
	eng.bg.Wait()
	if got := spy.count(); got != 1 {
		t.Fatalf("reclaims within cooldown = %d, want 1", got)
	}

	// 4a. Past cooldown, steady-state cladefsd MemoryPressure=true while the DAX
	// cache allowance is comfortably above floor (> 1.5x floor, e.g. 7 GiB limit
	// vs 1.5 GiB floor in IdleOnly cache trimming) must NOT drop guest page cache
	// or deny keeping warm VMs.
	sys.Psi = 0
	sys.SetUsed(4 << 30)
	eng.mu.Lock()
	eng.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      7 << 30,
		ExtentCacheLimitBytes: 7 << 30,
		ExtentCacheFloorBytes: 1536 << 20, // 1.5 GiB -> 1.5x floor = 2.25 GiB
		MemoryPressure:        true,
	}
	eng.mu.Unlock()
	now = now.Add(2 * time.Second)
	eng.Sample()
	eng.bg.Wait()
	if got := spy.count(); got != 1 {
		t.Fatalf("steady-state cladefsd cache trimming above 1.5x floor false-triggered reclaim: count = %d, want 1", got)
	}
	eng.mu.Lock()
	if deny := eng.keepWarmDenyReasonLocked(); deny != "" {
		eng.mu.Unlock()
		t.Fatalf("keepWarmDenyReasonLocked under comfortable cladefsd cache limit = %q, want empty", deny)
	}
	eng.mu.Unlock()

	// 4b. Once cladefsd's DAX cache allowance is squeezed to <= 1.5x floor while
	// pressured, both guest cache reclaim and warm-VM eviction trigger at 0% PSI.
	eng.mu.Lock()
	eng.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      2 << 30,
		ExtentCacheLimitBytes: 2 << 30, // <= 2.25 GiB (1.5x floor)
		ExtentCacheFloorBytes: 1536 << 20,
		MemoryPressure:        true,
	}
	if deny := eng.keepWarmDenyReasonLocked(); !strings.Contains(deny, "cladefsd memory tight") {
		eng.mu.Unlock()
		t.Fatalf("keepWarmDenyReasonLocked under tight cladefsd cache = %q, want cladefsd memory tight", deny)
	}
	eng.mu.Unlock()
	eng.Sample()
	waitCall("ws-hot")
	eng.bg.Wait()

	// 4c. Legacy cladefsd stats without floor/limit gauges still fall back to
	// MemoryPressure, and MemoryFull always triggers regardless of limit/floor.
	eng.mu.Lock()
	eng.objectStore = &pb.ObjectStoreStats{MemoryPressure: true}
	if deny := eng.keepWarmDenyReasonLocked(); deny != "cladefsd memory pressure" {
		eng.mu.Unlock()
		t.Fatalf("keepWarmDenyReasonLocked legacy MemoryPressure = %q, want cladefsd memory pressure", deny)
	}
	eng.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      7 << 30,
		ExtentCacheLimitBytes: 7 << 30,
		ExtentCacheFloorBytes: 1536 << 20,
		MemoryFull:            true,
	}
	if deny := eng.keepWarmDenyReasonLocked(); deny != "cladefsd memory full" {
		eng.mu.Unlock()
		t.Fatalf("keepWarmDenyReasonLocked MemoryFull = %q, want cladefsd memory full", deny)
	}
	eng.mu.Unlock()

	// 5. Effective memory >= 80% of admitLimit triggers reclaim, but evictable
	// cladefsd DAX cache above floor does NOT false-trigger.
	eng.mu.Lock()
	eng.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      6 << 30,
		ExtentCacheFloorBytes: 2 << 30,
	}
	eng.mu.Unlock()
	sys.SetUsed(14 << 30) // 14 GiB - 4 GiB reclaimable DAX = 10 GiB (62.5% < 80%)
	now = now.Add(guestCacheReclaimCooldown + time.Second)
	eng.Sample()
	eng.bg.Wait()
	if got := spy.count(); got != 2 {
		t.Fatalf("evictable DAX cache false-triggered reclaim: count = %d, want 2", got)
	}

	// Drop reclaimable DAX cache so effective used is 14 GiB (87.5% >= 80%).
	eng.mu.Lock()
	eng.objectStore = nil
	eng.mu.Unlock()
	eng.Sample()
	waitCall("ws-hot")
	eng.bg.Wait()

	// 6. While a reclaim is in flight, even past cooldown a concurrent Sample
	// must not overlap a second reclaim on the same VM.
	block := make(chan struct{})
	spy.mu.Lock()
	spy.blockCh = block
	spy.mu.Unlock()
	now = now.Add(guestCacheReclaimCooldown + time.Second)
	eng.Sample()
	waitCall("ws-hot")
	now = now.Add(guestCacheReclaimCooldown + time.Second)
	eng.Sample()
	close(block)
	eng.bg.Wait()
	if got := spy.count(); got != 4 {
		t.Fatalf("overlapping reclaim fired while in-flight: count = %d, want 4", got)
	}
}

// A VM workspace forgotten after its release leaves nothing in the index of
// VM workspaces behind: the index would otherwise grow with every workspace
// the node ever held.
func TestForgottenVMWorkspaceLeavesTheVMIndex(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	const wsID = "ws-forget"
	seedTestVMWorkspace(t, eng, resolver, wsID, *now)
	if err := eng.ReleaseWorkspace(t.Context(), wsID); err != nil {
		t.Fatalf("ReleaseWorkspace: %v", err)
	}
	*now = now.Add(keepReleased + time.Minute)
	eng.mu.Lock()
	eng.forgetReleased()
	_, kept := eng.workspaces[wsID]
	eng.mu.Unlock()
	if kept {
		t.Fatalf("released workspace %s not forgotten", wsID)
	}
	if eng.isVMWorkspace(wsID) {
		t.Fatalf("forgotten workspace %s is still indexed as a VM workspace", wsID)
	}
}

// ReleaseWorkspace must coordinate with w.vm so it never calls Teardown or
// deletes a workspace's storage while retireVMs is stopping the same VM.
func TestReleaseWorkspaceWaitsForInFlightRetireVM(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	const wsID = "ws-rel-retire"
	seedTestVMWorkspace(t, eng, resolver, wsID, *now)
	eng.mu.Lock()
	eng.workspaces[wsID].vmUsed = true
	eng.mu.Unlock()

	var activeStops int
	var overlapped bool
	var mu sync.Mutex
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	resolver.mu.Lock()
	resolver.onStop = func(id string) {
		if id != wsID {
			return
		}
		mu.Lock()
		activeStops++
		if activeStops > 1 {
			overlapped = true
		}
		mu.Unlock()
		enteredOnce.Do(func() {
			close(entered)
			<-release
		})
		mu.Lock()
		activeStops--
		mu.Unlock()
	}
	resolver.mu.Unlock()

	retireDone := make(chan struct{})
	go func() {
		defer close(retireDone)
		eng.retireVMs(t.Context())
	}()
	<-entered

	relDone := make(chan error, 1)
	go func() {
		relDone <- eng.ReleaseWorkspace(t.Context(), wsID)
	}()

	select {
	case err := <-relDone:
		t.Fatalf("ReleaseWorkspace returned (%v) while retireVMs still held w.vm", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	<-retireDone
	if err := <-relDone; err != nil {
		t.Fatalf("ReleaseWorkspace: %v", err)
	}
	mu.Lock()
	gotOverlap := overlapped
	mu.Unlock()
	if gotOverlap {
		t.Fatal("ReleaseWorkspace overlapped StopVM with retireVMs")
	}
}

// A VM workspace whose VM an earlier command ran in (or one a restart cannot
// vouch for) catches up on its setup all the same: that VM stops, the setup
// command boots one of its own, and the run queued behind it follows.
func TestSetupCatchUpRunsInAVMWorkspaceWhoseVMWasUsed(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-setup", *now)
	eng.mu.Lock()
	w := eng.workspaces["ws-setup"]
	w.ws().SessionId = "s1"
	w.ws().SetupRevision = proto.Int64(1)
	w.vmUsed = true
	eng.mu.Unlock()
	ctx := t.Context()

	step := &pb.Step{Name: "tool", Script: "echo SETUP_RAN", Hash: "h-tool"}
	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id: "ws-setup", SessionId: "s1", Resume: true, CatchUpSteps: []*pb.Step{step},
		Project: &pb.HostedProject{Name: "demo", SetupRevision: 2, Steps: []*pb.Step{step}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ws.State != preparing {
		t.Fatalf("resumed VM workspace = %v (%q), want preparing", ws.State, ws.Reason)
	}
	run, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-after", WorkspaceId: "ws-setup", Args: []string{"/bin/sh", "-c", "echo AFTER"}})
	if err != nil {
		t.Fatal(err)
	}
	waitForCommandState(t, eng, run.Id, succeeded)

	eng.mu.Lock()
	setup := eng.commands[w.rec.SetupCommand]
	rev, state, hashes := w.ws().GetSetupRevision(), w.ws().State, w.rec.StepHashes
	eng.mu.Unlock()
	if hashes["tool"] != "h-tool" {
		t.Errorf("step hashes a capture records after the catch-up = %v, want tool's", hashes)
	}
	if setup != nil || rev != 2 || state != idle {
		var setups []string
		for _, c := range eng.Commands() {
			if c.Kind == "setup" {
				setups = append(setups, fmt.Sprintf("%s %v %q", c.Id, c.State, c.Reason))
			}
		}
		t.Fatalf("after the run: setup command still pending %v, revision %d, state %v (%q), setups %v; want none, 2, idle", setup != nil, rev, state, w.ws().Reason, setups)
	}
}

// A VM workspace whose cell this node lost (issue 53: a restart forgot it)
// can never boot again: the command that finds that out fails saying so,
// with the commands queued behind it, and the workspace fails, so the
// controller hands the session a new one rather than every later run failing
// to start in it.
func TestLostWorkspaceCellFailsTheWorkspace(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-lost", *now)
	resolver.mu.Lock()
	resolver.cellLost["ws-lost"] = true
	resolver.mu.Unlock()
	ctx := t.Context()

	run, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-lost", WorkspaceId: "ws-lost", Args: []string{"/bin/sh", "-c", "true"}})
	if err != nil {
		t.Fatal(err)
	}
	queuedBehind, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-behind", WorkspaceId: "ws-lost", Args: []string{"/bin/sh", "-c", "true"}})
	if err != nil {
		t.Fatal(err)
	}
	waitForCommandState(t, eng, run.Id, failed)
	waitForCommandState(t, eng, queuedBehind.Id, failed)

	why := "this node lost the cladefs cell of workspace ws-lost, so nothing can run in it again"
	for _, id := range []string{run.Id, queuedBehind.Id} {
		c, ok := eng.Command(id)
		if !ok {
			t.Fatalf("no command %s", id)
		}
		if want := api.WorkspaceFailedReason(why); c.Reason != want {
			t.Errorf("%s ended %q, want %q", id, c.Reason, want)
		}
	}
	ws, err := eng.Workspace("ws-lost")
	if err != nil {
		t.Fatal(err)
	}
	if ws.State != failedWS || ws.Reason != why {
		t.Fatalf("workspace = %v (%q), want failed (%q)", ws.State, ws.Reason, why)
	}
}

func TestWedgedCellBusyFailsTheWorkspace(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-busy", *now)
	resolver.mu.Lock()
	resolver.cellBusy["ws-busy"] = true
	resolver.mu.Unlock()
	ctx := t.Context()

	run, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-busy", WorkspaceId: "ws-busy", Args: []string{"/bin/sh", "-c", "true"}})
	if err != nil {
		t.Fatal(err)
	}
	waitForCommandState(t, eng, run.Id, failed)

	ws, err := eng.Workspace("ws-busy")
	if err != nil {
		t.Fatal(err)
	}
	if ws.State != failedWS || !strings.Contains(ws.Reason, "EBUSY") {
		t.Fatalf("workspace = %v (%q), want failed with EBUSY reason", ws.State, ws.Reason)
	}

	// Sync hitting vm.ErrCellBusy on a separate workspace also retires it immediately
	// with an actionable suggestion so the session's next run gets a fresh workspace.
	seedTestVMWorkspace(t, eng, resolver, "ws-busy-sync", *now)
	eng.mu.Lock()
	eng.workspaces["ws-busy-sync"].rec.Workspace.Repos = []*pb.WorkspaceRepo{{Repo: "app"}}
	eng.mu.Unlock()
	resolver.mu.Lock()
	resolver.cellBusy["ws-busy-sync"] = true
	resolver.mu.Unlock()

	_, err = eng.Sync(ctx, &pb.SyncHeader{
		WorkspaceId: "ws-busy-sync",
		Repo:        "app",
		Tree:        "deadbeef",
		Commit:      "deadbeef",
	}, strings.NewReader("fake-bundle"))
	if err == nil {
		t.Fatal("Sync succeeded on wedged EBUSY workspace, want error")
	}
	var ae *api.Error
	if !errors.As(err, &ae) || !strings.Contains(ae.Suggestion, "retired") {
		t.Fatalf("Sync error = %v (suggestion=%q), want *api.Error with retired suggestion", err, ae.Suggestion)
	}
	wsSync, err := eng.Workspace("ws-busy-sync")
	if err != nil {
		t.Fatal(err)
	}
	if wsSync.State != failedWS || !strings.Contains(wsSync.Reason, "EBUSY") {
		t.Fatalf("workspace after Sync EBUSY = %v (%q), want failed with EBUSY reason", wsSync.State, wsSync.Reason)
	}
}

func TestConsecutiveGuestdBootTimeoutsRetireWorkspace(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-hung", *now)
	resolver.mu.Lock()
	resolver.bootTimeout["ws-hung"] = true
	resolver.mu.Unlock()
	ctx := t.Context()

	// 1st boot timeout fails the command but leaves the workspace alive for a retry.
	run1, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-hung-1", WorkspaceId: "ws-hung", Args: []string{"/bin/sh", "-c", "true"}})
	if err != nil {
		t.Fatal(err)
	}
	waitForCommandState(t, eng, run1.Id, failed)
	ws, err := eng.Workspace("ws-hung")
	if err != nil {
		t.Fatal(err)
	}
	if ws.State == failedWS {
		t.Fatalf("workspace retired after 1st boot timeout (%q), want alive for retry", ws.Reason)
	}

	// 2nd consecutive boot timeout retires the workspace so the next run gets a fresh one.
	run2, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-hung-2", WorkspaceId: "ws-hung", Args: []string{"/bin/sh", "-c", "true"}})
	if err != nil {
		t.Fatal(err)
	}
	waitForCommandState(t, eng, run2.Id, failed)
	ws, err = eng.Workspace("ws-hung")
	if err != nil {
		t.Fatal(err)
	}
	if ws.State != failedWS || !strings.Contains(ws.Reason, "failed to boot 2 times in a row") {
		t.Fatalf("workspace after 2nd boot timeout = %v (%q), want failed with boot-timeout reason", ws.State, ws.Reason)
	}
}

// A run asking a Firecracker VM for more vCPUs than Firecracker takes (64) is
// refused when it is run, saying so, not queued to fail at boot with
// "TooManyVcpus { requested: 80, max: 64 }".
func TestRunAskingFirecrackerForTooManyVCPUsIsRefused(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngineWith(t, func(c *EngineConfig) {
		c.System.(*fake.System).CPUs = 96
	})
	seedTestVMWorkspace(t, eng, resolver, "ws-big", *now)
	_, err := eng.Exec(t.Context(), &pb.RunCommandRequest{WorkspaceId: "ws-big", VmCpus: 80, Args: []string{"nproc"}})
	if want := "INVALID_ARGS: --vm-cpus 80: a Firecracker VM takes at most 64 vCPUs"; err == nil || err.Error() != want {
		t.Fatalf("--vm-cpus 80: err = %v, want %q", err, want)
	}
	if _, err := eng.Exec(t.Context(), &pb.RunCommandRequest{WorkspaceId: "ws-big", VmCpus: 64, Args: []string{"nproc"}}); err != nil {
		t.Fatalf("--vm-cpus 64: %v", err)
	}
}

// On a memory-abundant host (e.g. 188 GiB vultr-ams-9926), a normal workspace
// VM stays warm across consecutive commands instead of tearing down and
// rebooting every time, then retires after warmVMIdleTTL or immediately if
// host memory headroom tightens or a custom-sized/throwaway command runs.
func TestWarmVMReusedAcrossCommandsWhenRAMPlentifulAndEvictedUnderPressure(t *testing.T) {
	t.Parallel()
	const hostRAM int64 = 192 << 30
	eng, resolver, _, now := newLifecycleTestEngineWith(t, func(c *EngineConfig) {
		sys := c.System.(*fake.System)
		sys.CPUs = 48
		sys.Mem = sysinfo.Mem{Total: hostRAM, Available: hostRAM - (32 << 30)}
	})
	eng.Sample()
	seedTestVMWorkspace(t, eng, resolver, "ws-warm", *now)
	ctx := t.Context()

	counts := func() (stops, boots int) {
		resolver.mu.Lock()
		defer resolver.mu.Unlock()
		return resolver.stopCount["ws-warm"], resolver.bootCount["ws-warm"]
	}

	// Command 1 runs and succeeds: VM stays warm (0 stops).
	c1, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-1", WorkspaceId: "ws-warm", Args: []string{"/bin/sh", "-c", "echo FIRST"},
	})
	if err != nil {
		t.Fatalf("Exec c1: %v", err)
	}
	waitForCommandState(t, eng, c1.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != 0 || boots != 0 {
		t.Fatalf("after cmd-1 on abundant-RAM host: stops=%d boots=%d, want 0/0 (stay warm)", stops, boots)
	}

	// Command 2 reuses the warm VM directly: still 0 stops, 0 reboots.
	*now = now.Add(30 * time.Second)
	c2, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-2", WorkspaceId: "ws-warm", Args: []string{"/bin/sh", "-c", "echo SECOND"},
	})
	if err != nil {
		t.Fatalf("Exec c2: %v", err)
	}
	waitForCommandState(t, eng, c2.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != 0 || boots != 0 {
		t.Fatalf("after cmd-2 reusing warm VM: stops=%d boots=%d, want 0/0", stops, boots)
	}

	// Past warmVMIdleTTL idle -> VM retires cleanly.
	*now = now.Add(warmVMIdleTTL + time.Second)
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	if stops, _ := counts(); stops != 1 {
		t.Fatalf("after warmVMIdleTTL idle: stops=%d, want 1", stops)
	}

	// Command 3 boots a new VM and stays warm even at ~66% of admitLimit (~58 GiB
	// free on a 192 GiB host), avoiding stop+reboot thrash while RAM is still
	// plentiful, then evicts immediately once usage reaches 80% of admitLimit.
	eng.cfg.System.(*fake.System).Mem = sysinfo.Mem{Total: hostRAM, Available: hostRAM - (118 << 30)}
	eng.Sample()
	c3, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-3", WorkspaceId: "ws-warm", Args: []string{"/bin/sh", "-c", "echo THIRD"},
	})
	if err != nil {
		t.Fatalf("Exec c3: %v", err)
	}
	waitForCommandState(t, eng, c3.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != 1 || boots != 1 {
		t.Fatalf("after cmd-3 at ~66%% of admitLimit with >50 GiB free: stops=%d boots=%d, want 1/1 (stay warm)", stops, boots)
	}

	// Host RAM tightens (>= 80% of admitLimit used) -> warm VM evicted immediately.
	eng.cfg.System.(*fake.System).Mem = sysinfo.Mem{Total: hostRAM, Available: hostRAM / 5}
	eng.Sample()
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	if stops, _ := counts(); stops != 2 {
		t.Fatalf("after host RAM tightened: stops=%d, want 2 (immediate eviction)", stops)
	}

	// With plentiful RAM again, consecutive commands with identical custom
	// --vm-cpus stay warm and reuse the same VM; a different size reboots cleanly.
	eng.cfg.System.(*fake.System).Mem = sysinfo.Mem{Total: hostRAM, Available: hostRAM - (32 << 30)}
	eng.Sample()
	c4, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-4", WorkspaceId: "ws-warm", VmCpus: 16, Args: []string{"/bin/sh", "-c", "echo SIZED1"},
	})
	if err != nil {
		t.Fatalf("Exec c4: %v", err)
	}
	waitForCommandState(t, eng, c4.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != 2 || boots != 2 {
		t.Fatalf("after custom-sized cmd-4: stops=%d boots=%d, want 2/2 (stays warm)", stops, boots)
	}

	*now = now.Add(5 * time.Second)
	c5, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-5", WorkspaceId: "ws-warm", VmCpus: 16, Args: []string{"/bin/sh", "-c", "echo SIZED2"},
	})
	if err != nil {
		t.Fatalf("Exec c5: %v", err)
	}
	waitForCommandState(t, eng, c5.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != 2 || boots != 2 {
		t.Fatalf("after same-size cmd-5: stops=%d boots=%d, want 2/2 (reused warm custom VM)", stops, boots)
	}

	// Switching back to default size triggers a clean stop + reboot.
	*now = now.Add(5 * time.Second)
	c6, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-6", WorkspaceId: "ws-warm", Args: []string{"/bin/sh", "-c", "echo DEFAULT"},
	})
	if err != nil {
		t.Fatalf("Exec c6: %v", err)
	}
	eng.step(ctx)
	waitForCommandState(t, eng, c6.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != 3 || boots != 3 {
		t.Fatalf("after size change cmd-6: stops=%d boots=%d, want 3/3 (rebooted for default size)", stops, boots)
	}
}

// A --kvm run's VM boots without exits at its PAUSEs, for the VMs it runs,
// and no other command's does: one after the other in a workspace, each has
// the VM booted anew, however warm.
func TestOnlyKVMRunsBootWithoutPauseExits(t *testing.T) {
	t.Parallel()
	const hostRAM int64 = 128 << 30
	eng, resolver, _, now := newLifecycleTestEngineWith(t, func(c *EngineConfig) {
		c.System.(*fake.System).Mem = sysinfo.Mem{Total: hostRAM, Available: hostRAM - (32 << 30)}
	})
	eng.Sample()
	seedTestVMWorkspace(t, eng, resolver, "ws-kvm", *now)
	for i, kvm := range []bool{false, true, true, false} {
		c, err := eng.Exec(t.Context(), &pb.RunCommandRequest{
			Id: fmt.Sprintf("cmd-%d", i), WorkspaceId: "ws-kvm", Args: []string{"/bin/sh", "-c", "true"},
			Placement: &pb.PlacementDecision{Request: &pb.Placement{Kvm: kvm}},
		})
		if err != nil {
			t.Fatal(err)
		}
		eng.step(t.Context())
		waitForCommandState(t, eng, c.Id, succeeded)
		eng.step(t.Context())
		resolver.mu.Lock()
		got, boots := resolver.sizes["ws-kvm"], resolver.bootCount["ws-kvm"]
		resolver.mu.Unlock()
		if want := (unit.VMBoot{DisablePauseExits: kvm && goruntime.GOARCH == "amd64"}); got != want {
			t.Errorf("command %d (kvm %v) ran in a VM booted as %+v, want %+v", i, kvm, got, want)
		}
		wantBoots := 0
		if goruntime.GOARCH == "amd64" {
			wantBoots = []int{0, 1, 1, 2}[i]
		}
		if boots != wantBoots {
			t.Errorf("command %d (kvm %v): %d boots anew so far, want %d", i, kvm, boots, wantBoots)
		}
		*now = now.Add(5 * time.Second)
	}
}

// On a 24 GiB host like ubu1 (admitLimit ~18-21 GiB < 24 GiB), warm VMs must
// still be reused across consecutive commands while RAM headroom is >= 25% of
// admitLimit and evicted immediately when RAM tightens below that headroom.
func TestWarmVMReusedOnMediumRAMHostLikeUbu1(t *testing.T) {
	t.Parallel()
	const hostRAM int64 = 24 << 30
	eng, resolver, _, now := newLifecycleTestEngineWith(t, func(c *EngineConfig) {
		sys := c.System.(*fake.System)
		sys.CPUs = 16
		sys.Mem = sysinfo.Mem{Total: hostRAM, Available: 16 << 30} // 8 GiB used (~33%)
	})
	eng.Sample()
	seedTestVMWorkspace(t, eng, resolver, "ws-ubu1", *now)
	ctx := t.Context()

	counts := func() (stops, boots int) {
		resolver.mu.Lock()
		defer resolver.mu.Unlock()
		return resolver.stopCount["ws-ubu1"], resolver.bootCount["ws-ubu1"]
	}

	c1, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-u1", WorkspaceId: "ws-ubu1", Args: []string{"/bin/sh", "-c", "echo ONE"},
	})
	if err != nil {
		t.Fatalf("Exec c1: %v", err)
	}
	waitForCommandState(t, eng, c1.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != 0 || boots != 0 {
		t.Fatalf("after cmd-u1 on 24 GiB host with 66%% free: stops=%d boots=%d, want 0/0", stops, boots)
	}

	*now = now.Add(15 * time.Second)
	c2, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-u2", WorkspaceId: "ws-ubu1", Args: []string{"/bin/sh", "-c", "echo TWO"},
	})
	if err != nil {
		t.Fatalf("Exec c2: %v", err)
	}
	waitForCommandState(t, eng, c2.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != 0 || boots != 0 {
		t.Fatalf("after cmd-u2 reusing warm VM on 24 GiB host: stops=%d boots=%d, want 0/0", stops, boots)
	}

	// Host tightens below 25% of admitLimit headroom (4 GiB free on 24 GiB host,
	// ~80% of admitLimit used) -> warm VM evicted immediately.
	eng.cfg.System.(*fake.System).Mem = sysinfo.Mem{Total: hostRAM, Available: 4 << 30}
	eng.Sample()
	eng.step(ctx)
	eventuallyTrue(t, "ws-ubu1 warm VM evicted after host tightened below 25% headroom", func() bool {
		stops, _ := counts()
		return stops == 1
	})
}

// High speculative admission reservations (e.reserved()) from other running
// commands' conservative estimates must not evict an idle warm VM while actual
// host RAM is plentiful and no command is queued waiting for memory. Once a
// command actually queues on memory, the warm VM retires immediately with a
// specific deny reason.
func TestWarmVMIgnoresSpeculativeReservationWhenActualRAMPlentiful(t *testing.T) {
	t.Parallel()
	const hostRAM int64 = 192 << 30
	eng, resolver, _, now := newLifecycleTestEngineWith(t, func(c *EngineConfig) {
		sys := c.System.(*fake.System)
		sys.CPUs = 48
		// 50 GiB actually used (~26%), 142 GiB actually free.
		sys.Mem = sysinfo.Mem{Total: hostRAM, Available: hostRAM - (50 << 30)}
	})
	eng.Sample()
	seedTestVMWorkspace(t, eng, resolver, "ws-interactive", *now)
	seedTestVMWorkspace(t, eng, resolver, "ws-ci", *now)
	seedTestVMWorkspace(t, eng, resolver, "ws-waiter", *now)
	ctx := t.Context()

	counts := func() (stops, boots int) {
		resolver.mu.Lock()
		defer resolver.mu.Unlock()
		return resolver.stopCount["ws-interactive"], resolver.bootCount["ws-interactive"]
	}

	// Run another workspace's command with a large speculative memory estimate
	// (140 GiB > 65% of 192 GiB) while actual host RAM remains 26% used.
	// Size the VMs explicitly (144 GiB + 16 GiB <= 192 GiB) so non-overcommit
	// hosts (macOS HVF) can run both VMs concurrently.
	cBig, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-big-est", WorkspaceId: "ws-ci",
		VmMemoryBytes: 144 << 30,
		Estimate:      &pb.CommandEstimate{MemoryBytes: 140 << 30},
		Args:          []string{"/bin/sh", "-c", "sleep 60"},
	})
	if err != nil {
		t.Fatalf("Exec cBig: %v", err)
	}
	t.Cleanup(func() { _, _ = eng.Stop(context.Background(), cBig.Id, "") })
	waitForCommandState(t, eng, cBig.Id, running)

	eng.mu.Lock()
	reserved := eng.reserved()
	eng.mu.Unlock()
	if reserved < 130<<30 {
		t.Fatalf("expected speculative reserved >= 130 GiB, got %d", reserved)
	}

	c1, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-i1", WorkspaceId: "ws-interactive",
		VmMemoryBytes: 16 << 30,
		Args:          []string{"/bin/sh", "-c", "echo ONE"},
	})
	if err != nil {
		t.Fatalf("Exec c1: %v", err)
	}
	waitForCommandState(t, eng, c1.Id, succeeded)
	stopsAfter1, bootsAfter1 := counts()
	eng.step(ctx)
	if stops, boots := counts(); stops != stopsAfter1 || boots != bootsAfter1 {
		t.Fatalf("after cmd-i1 with high speculative reservation but plentiful actual RAM: stops=%d boots=%d, want %d/%d", stops, boots, stopsAfter1, bootsAfter1)
	}

	// Consecutive command reuses the warm VM without rebooting.
	*now = now.Add(10 * time.Second)
	c2, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-i2", WorkspaceId: "ws-interactive",
		VmMemoryBytes: 16 << 30,
		Args:          []string{"/bin/sh", "-c", "echo TWO"},
	})
	if err != nil {
		t.Fatalf("Exec c2: %v", err)
	}
	waitForCommandState(t, eng, c2.Id, succeeded)
	eng.step(ctx)
	if stops, boots := counts(); stops != stopsAfter1 || boots != bootsAfter1 {
		t.Fatalf("after cmd-i2 reusing warm VM: stops=%d boots=%d, want %d/%d", stops, boots, stopsAfter1, bootsAfter1)
	}

	// As soon as another workspace's command genuinely queues waiting for memory,
	// the warm VM must retire immediately and report the specific reason.
	cWait, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-waiter", WorkspaceId: "ws-waiter",
		VmMemoryBytes: 180 << 30,
		Estimate:      &pb.CommandEstimate{MemoryBytes: 180 << 30},
		Args:          []string{"/bin/sh", "-c", "echo WAIT"},
	})
	if err != nil {
		t.Fatalf("Exec cWait: %v", err)
	}
	t.Cleanup(func() { _, _ = eng.Stop(context.Background(), cWait.Id, "") })
	eng.step(ctx)
	waitForVMRetireIdle(t, eng)
	if stops, _ := counts(); stops != stopsAfter1+1 {
		t.Fatalf("after memory waiter queued: stops=%d, want %d", stops, stopsAfter1+1)
	}
	eng.mu.Lock()
	eng.workspaces["ws-interactive"].vmUsed = true
	why := eng.retireReasonLocked(eng.workspaces["ws-interactive"])
	eng.workspaces["ws-interactive"].vmUsed = false
	eng.mu.Unlock()
	if !strings.Contains(why, "command queued for memory") {
		t.Fatalf("retireReasonLocked = %q, want mention of command queued for memory", why)
	}
}

// A slow or hanging VM teardown (e.g., a 3-minute guest sync/shutdown before
// base capture) must not freeze Engine.step() for other workspaces, nor allow a
// new command on the retiring workspace to race Teardown (board #17038).
func TestSlowRetireVMDoesNotBlockStepForOtherWorkspaces(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	ctx := t.Context()
	seedTestVMWorkspace(t, eng, resolver, "ws-slow-retire", *now)
	seedTestVMWorkspace(t, eng, resolver, "ws-other", *now)

	eng.mu.Lock()
	eng.workspaces["ws-slow-retire"].vmUsed = true
	eng.mu.Unlock()

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	resolver.mu.Lock()
	resolver.onStop = func(id string) {
		if id != "ws-slow-retire" {
			return
		}
		enteredOnce.Do(func() {
			close(entered)
			<-release
		})
	}
	resolver.mu.Unlock()

	// Kick off retirement of ws-slow-retire. Engine.step must return promptly
	// even while ws-slow-retire's Teardown is blocked.
	stepDone := make(chan struct{})
	go func() {
		defer close(stepDone)
		eng.step(ctx)
	}()
	select {
	case <-stepDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Engine.step blocked on slow VM teardown of ws-slow-retire")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("ws-slow-retire never entered Teardown")
	}

	// A command queued on the retiring workspace itself must wait cleanly with
	// an explicit reason rather than racing Teardown.
	cSlow, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-on-retiring", WorkspaceId: "ws-slow-retire", Args: []string{"/bin/sh", "-c", "echo AFTER_RETIRE"},
	})
	if err != nil {
		t.Fatalf("Exec cSlow: %v", err)
	}

	// Meanwhile, another workspace must continue to admit and complete commands
	// immediately while ws-slow-retire is still stuck in Teardown.
	cOther, err := eng.Exec(ctx, &pb.RunCommandRequest{
		Id: "cmd-on-other", WorkspaceId: "ws-other", Args: []string{"/bin/sh", "-c", "echo OTHER_OK"},
	})
	if err != nil {
		t.Fatalf("Exec cOther: %v", err)
	}
	waitForCommandState(t, eng, cOther.Id, succeeded)

	if cur, _ := eng.Command(cSlow.Id); cur.State != queued || cur.Reason != "waiting for its workspace: the VM an earlier command ran in is stopping" {
		t.Fatalf("cmd-on-retiring while ws-slow-retire is stopping = %v (%q), want queued waiting for stopping VM", cur.State, cur.Reason)
	}

	// Unblock ws-slow-retire's teardown: its queued command must now boot a
	// fresh VM and succeed.
	close(release)
	waitForCommandState(t, eng, cSlow.Id, succeeded)
}

// Automatic setup boots separately from the command that requested it (#17883).
func TestAutomaticSetupVMSize(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"sync", "catch-up"} {
		t.Run(path, func(t *testing.T) {
			eng, resolver, _, now := newLifecycleTestEngine(t)
			const id = "ws-auto"
			seedTestVMWorkspace(t, eng, resolver, id, *now)
			eng.mu.Lock()
			ws := eng.workspaces[id].ws()
			ws.SessionId = "s1"
			ws.SetupRevision = proto.Int64(1)
			ws.Repos = []*pb.WorkspaceRepo{{Repo: "app", Tree: "same"}}
			eng.mu.Unlock()
			size := &pb.Placement{VmCpus: 2, VmMemoryBytes: 8 << 30, Bench: true}
			steps := []*pb.Step{{Name: "app/tool", Script: "echo setup", Hash: api.StepHash("echo setup")}}
			if path == "sync" {
				_, err := eng.Sync(t.Context(), &pb.SyncHeader{
					WorkspaceId: id, Repo: "app", Tree: "same", StepsOnly: true, Steps: steps, SetupPlacement: size,
				}, strings.NewReader(""))
				if err != nil {
					t.Fatal(err)
				}
			} else {
				_, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{
					Id: id, SessionId: "s1", Resume: true, CatchUpSteps: steps, Placement: size,
					Project: &pb.HostedProject{Name: "demo", SetupRevision: 2, Steps: steps},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			eng.mu.Lock()
			defer eng.mu.Unlock()
			c := eng.commands[eng.workspaces[id].rec.SetupCommand]
			if c == nil {
				t.Fatal("no setup queued")
			}
			if got := eng.vmBoot(c); got != (unit.VMBoot{VCPUs: 2, MemMiB: 8192}) || c.cmd().Bench {
				t.Errorf("setup boot = %+v, bench = %v, want 2 CPUs, 8 GiB and no measurement", got, c.cmd().Bench)
			}
			if got := eng.reservation(c); got != defaultReservation {
				t.Errorf("setup reservation = %d, want %d independently of VM size", got, defaultReservation)
			}
		})
	}
}

func TestAutomaticVMSetupReservesBaseBuildMemory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		peak, vm, want int64
	}{
		{"no history", 0, 0, defaultReservation},
		{"small base", 1 << 30, 0, defaultReservation},
		{"past build", 10 << 30, 0, 10 << 30},
		{"smaller guest", 10 << 30, 6 << 30, 6 << 30},
		{"larger than node", 22 << 30, 0, 16 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, resolver, _, now := newLifecycleTestEngine(t)
			seedTestVMWorkspace(t, e, resolver, "ws-setup", *now)
			e.mu.Lock()
			defer e.mu.Unlock()
			e.resources.MemoryBytes = 16 << 30
			e.freshenBudget.recordHeld("demo", tc.peak, false)
			e.freshenBudget.recordHeld("other", 30<<30, false)
			id := e.startSetupLocked(e.workspaces["ws-setup"], []*pb.Step{{Name: "app/build", Script: "true"}}, 0, &pb.Placement{VmMemoryBytes: tc.vm})
			c := e.commands[id]
			if got := e.reservation(c); got != tc.want {
				t.Fatalf("setup reservation = %d, want %d", got, tc.want)
			}
			if tc.want <= defaultReservation {
				return
			}
			if owed, growth := e.charge(c); owed != tc.want || growth != 0 {
				t.Fatalf("setup charge = %d owed + %d pooled, want %d owed", owed, growth, tc.want)
			}
			if _, why := e.room(c); why != "" {
				t.Fatalf("setup cannot run alone: %s", why)
			}
			e.commands["other"] = e.newCommand(&pb.CommandRecord{
				Command: &pb.Command{Id: "other", WorkspaceId: "other", State: running, Limits: &pb.CommandLimits{MemoryLowBytes: 11 << 30}},
			})
			if kind, why := e.room(c); kind != "memory" {
				t.Fatalf("setup beside 11 GiB of work: got %q %q, want memory hold", kind, why)
			}
		})
	}
}

func TestAutomaticVMSetupLearnsOnlyMatchingSuccessfulInstallers(t *testing.T) {
	t.Parallel()
	e, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, e, resolver, "ws-setup", *now)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resources.MemoryBytes = 48 << 30
	e.freshenBudget.recordHeld("demo", 36<<30, false)
	w := e.workspaces["ws-setup"]
	step := &pb.Step{Name: "app/tool", Script: "install-tool"}
	start := func(steps []*pb.Step, size *pb.Placement, want int64) *command {
		t.Helper()
		c := e.commands[e.startSetupLocked(w, steps, 0, size)]
		if got := e.reservation(c); got != want {
			t.Fatalf("reservation = %d, want %d", got, want)
		}
		return c
	}
	steps := []*pb.Step{step}
	c := start(steps, nil, 36<<30)
	e.recordSetupPeakLocked(c, succeeded) // no sample
	c = start(steps, nil, 36<<30)
	c.rec.PeakHeldBytes = 4 << 30
	e.setupEndedLocked(w, c, succeeded)
	c = start(steps, nil, 4<<30)
	c.rec.PeakHeldBytes = 1 << 30
	e.recordSetupPeakLocked(c, succeeded)
	start([]*pb.Step{{Name: step.Name, Script: "new-tool"}}, nil, 36<<30)
	start([]*pb.Step{step, {Name: "app/build", Script: "make"}}, nil, 36<<30)
	start(steps, &pb.Placement{VmCpus: 2}, 36<<30)
	start(steps, &pb.Placement{VmMemoryBytes: 8 << 30}, 8<<30)
	start([]*pb.Step{{Name: step.Name, Script: step.Script, EveryPull: true}}, nil, 36<<30)
	c = start(steps, nil, 4<<30)
	e.recordSetupPeakLocked(c, failed)
	start(steps, nil, 36<<30)
}

// A Sync RPC streaming a large bundle over the wire has not yet written the
// persisted sync-in-progress apply marker, but the workspace is actively
// syncing: its fresh VM must not be retired past freshVMGrace, host memory
// reclaim must not treat it as quiescent, worker upgrades must hold for it,
// background freshens must see active user work, and throwaway reaping must
// leave it alone. A fast-skip Sync must also refresh LastActiveAt.
func TestSyncReceiveProtectsFreshVMAndRestartAndThrowaway(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-sync", *now)
	eng.mu.Lock()
	w := eng.workspaces["ws-sync"]
	w.ws().Repos = []*pb.WorkspaceRepo{{Repo: "app", Tree: "tree-old", BaseCommit: "base"}}
	w.ws().Throwaway = true
	eng.mu.Unlock()

	pr, pw := io.Pipe()
	readStarted := make(chan struct{})
	var once sync.Once
	reader := io.Reader(readerFunc(func(p []byte) (int, error) {
		once.Do(func() { close(readStarted) })
		return pr.Read(p)
	}))

	syncDone := make(chan error, 1)
	go func() {
		_, err := eng.Sync(t.Context(), &pb.SyncHeader{
			WorkspaceId: "ws-sync",
			Repo:        "app",
			Tree:        "tree-new",
			Commit:      "commit-new",
		}, reader)
		syncDone <- err
	}()

	select {
	case <-readStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Sync to start receiving bundle")
	}

	// Advance clock past both freshVMGrace and unusedThrowawayGrace while
	// receiveBundle is blocked streaming the bundle (ws.Reason is still empty).
	*now = now.Add(max(freshVMGrace, unusedThrowawayGrace) + time.Minute)

	eng.mu.Lock()
	if isSyncInProgress(w.ws().Reason) {
		eng.mu.Unlock()
		t.Fatalf("expected persisted sync-in-progress marker to still be unset during receiveBundle, got %q", w.ws().Reason)
	}
	if vmWorkspaceSettled(w) {
		eng.mu.Unlock()
		t.Fatal("vmWorkspaceSettled = true during Sync receiveBundle, want false")
	}
	if why := eng.retireReasonLocked(w); why != "" {
		eng.mu.Unlock()
		t.Fatalf("retireReasonLocked during Sync receiveBundle = %q, want empty", why)
	}
	if hold := eng.restartHoldLocked(); hold.syncs != 1 {
		eng.mu.Unlock()
		t.Fatalf("restartHoldLocked().syncs = %d during Sync receiveBundle, want 1", hold.syncs)
	}
	if !eng.hasActiveUserWorkLocked() {
		eng.mu.Unlock()
		t.Fatal("hasActiveUserWorkLocked = false during Sync receiveBundle, want true")
	}
	if spent := eng.throwawaySpentLocked(w); spent != "" {
		eng.mu.Unlock()
		t.Fatalf("throwawaySpentLocked during Sync receiveBundle = %q, want empty", spent)
	}
	eng.mu.Unlock()

	if eng.isVMQuiescent("ws-sync") {
		t.Fatal("isVMQuiescent = true during Sync receiveBundle, want false")
	}
	eng.step(t.Context())
	waitForVMRetireIdle(t, eng)
	resolver.mu.Lock()
	stops := resolver.stopCount["ws-sync"]
	resolver.mu.Unlock()
	if stops != 0 {
		t.Fatalf("fresh VM stopped %d times during Sync receiveBundle, want 0", stops)
	}

	// Abort stream and verify w.syncing clears cleanly on error return.
	_ = pw.CloseWithError(errors.New("simulated stream abort"))
	select {
	case err := <-syncDone:
		if err == nil {
			t.Fatal("expected Sync to return stream error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Sync to finish after pipe error")
	}

	eng.mu.Lock()
	if w.syncing || eng.restartHoldLocked().syncs != 0 {
		eng.mu.Unlock()
		t.Fatalf("syncing state leaked after Sync error: syncing=%v hold=%+v", w.syncing, eng.restartHoldLocked())
	}
	// Reset LastActiveAt to just before freshVMGrace expires, then run a
	// fast-skip Sync (same tree) and verify it refreshes LastActiveAt.
	w.ws().LastActiveAt = now.Add(-freshVMGrace + time.Second).UnixMilli()
	eng.mu.Unlock()

	*now = now.Add(5 * time.Second)
	res, err := eng.Sync(t.Context(), &pb.SyncHeader{
		WorkspaceId: "ws-sync",
		Repo:        "app",
		Tree:        "tree-old",
	}, bytes.NewReader(nil))
	if err != nil || !res.Skipped {
		t.Fatalf("fast-skip Sync = (%+v, %v), want Skipped=true nil err", res, err)
	}
	eng.mu.Lock()
	why := eng.retireReasonLocked(w)
	eng.mu.Unlock()
	if why != "" {
		t.Fatalf("retireReasonLocked right after fast-skip Sync = %q, want empty", why)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// Regular (non-capture) VM retirement still calls Teardown -> Stop(syncFS=true)
// so dirty guest build outputs flush cleanly to cladefsd. Its context deadline
// must cover vm.DefaultSyncShutdownTimeout instead of truncating at 30s.
func TestRetireOneVMAllowsFullSyncShutdownBudget(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-sync-budget", *now)

	eng.mu.Lock()
	eng.workspaces["ws-sync-budget"].vmUsed = true
	eng.mu.Unlock()

	gotRemaining := make(chan time.Duration, 1)
	resolver.mu.Lock()
	resolver.onStopCtx = func(ctx context.Context, id string) {
		if id != "ws-sync-budget" {
			return
		}
		if d, ok := ctx.Deadline(); ok {
			gotRemaining <- time.Until(d)
		} else {
			gotRemaining <- -1
		}
	}
	resolver.mu.Unlock()

	eng.step(t.Context())
	waitForVMRetireIdle(t, eng)

	select {
	case rem := <-gotRemaining:
		if rem < vm.DefaultSyncShutdownTimeout {
			t.Fatalf("non-capture Teardown deadline budget = %v, want >= %v", rem, vm.DefaultSyncShutdownTimeout)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ws-sync-budget never entered Teardown")
	}
}

// Sync must overlap booting a stopped VM with incoming bundle streaming
// (using NoWait so it never stalls on RAM pressure), and cancel + release
// w.vm.RLock cleanly if the bundle stream aborts.
func TestSyncPrewarmsVMWhileReceivingBundle(t *testing.T) {
	t.Parallel()
	eng, resolver, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, eng, resolver, "ws-prewarm", *now)

	// Mark the workspace's VM stopped so ClientFor fails and Sync must boot it.
	resolver.mu.Lock()
	resolver.stopped["ws-prewarm"] = true
	prewarmStarted := make(chan unit.VMBoot, 1)
	prewarmCanceled := make(chan struct{}, 1)
	resolver.onEnsureVM = func(ctx context.Context, wsID string, size unit.VMBoot) {
		if wsID != "ws-prewarm" {
			return
		}
		select {
		case prewarmStarted <- size:
		default:
		}
		<-ctx.Done()
		select {
		case prewarmCanceled <- struct{}{}:
		default:
		}
	}
	resolver.mu.Unlock()

	eng.mu.Lock()
	w := eng.workspaces["ws-prewarm"]
	w.ws().Repos = []*pb.WorkspaceRepo{{Repo: "app", BaseCommit: "base1", Tree: "tree-old"}}
	eng.mu.Unlock()

	pr, pw := io.Pipe()
	syncDone := make(chan error, 1)
	go func() {
		_, err := eng.Sync(t.Context(), &pb.SyncHeader{
			WorkspaceId: "ws-prewarm",
			Repo:        "app",
			Tree:        "tree-new",
			Commit:      "commit-new",
		}, pr)
		syncDone <- err
	}()

	// Prewarm must begin BEFORE the bundle stream finishes!
	select {
	case size := <-prewarmStarted:
		if !size.NoWait {
			t.Fatalf("prewarm EnsureVM called with NoWait=false, want NoWait=true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Sync did not start PrewarmVM while receiving bundle")
	}

	// Aborting the stream cancels PrewarmVM and releases w.vm.RLock cleanly.
	_ = pw.CloseWithError(errors.New("client disconnected"))
	select {
	case <-prewarmCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("PrewarmVM context was not canceled when Sync stream aborted")
	}
	select {
	case err := <-syncDone:
		if err == nil {
			t.Fatal("expected Sync to return stream error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Sync to return after stream abort")
	}

	// Verify w.vm.RLock was released (TryLock succeeds immediately).
	if !w.vm.TryLock() {
		t.Fatal("w.vm.RLock leaked after Sync aborted during PrewarmVM")
	}
	w.vm.Unlock()
}
