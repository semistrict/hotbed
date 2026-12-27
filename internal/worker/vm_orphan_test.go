package worker

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

type strictVMCladefsClient struct {
	cladefsdv1.CladefsdClient
	mu              sync.Mutex
	cells           map[uint64]bool
	activePromos    map[uint64]bool
	cellTokens      map[uint64]uint64
	cellOwn         map[uint64]uint64
	cellCharged     map[uint64]uint64
	daemonToken     uint64
	forkReqs        []*cladefsdv1.ForkCellRequest
	createReqs      []*cladefsdv1.CreateCellRequest
	preparePromoReq []*cladefsdv1.PrepareEphemeralPromotionRequest
	abortPromoReqs  []*cladefsdv1.AbortEphemeralPromotionRequest
	promoteReqs     []*cladefsdv1.PromoteEphemeralCellRequest
	versionReqs     []*cladefsdv1.MakeVersionRequest
	deleted         []uint64
	dropped         []uint64
	nextCellID      uint64
	nextVersion     uint64
	forkHook        func(context.Context, *cladefsdv1.ForkCellRequest) error
	// createHook, versionHook and dropHook, when set, run before CreateCell,
	// MakeVersion and DropCell; an error they return is the call's.
	createHook  func(context.Context, *cladefsdv1.CreateCellRequest) error
	versionHook func(context.Context, *cladefsdv1.MakeVersionRequest) error
	dropHook    func(context.Context, *cladefsdv1.DropCellRequest) error
}

func newStrictVMCladefsClient() *strictVMCladefsClient {
	return &strictVMCladefsClient{
		cells:        map[uint64]bool{},
		activePromos: map[uint64]bool{},
		cellTokens:   map[uint64]uint64{},
		daemonToken:  1,
		nextCellID:   10,
	}
}

func (c *strictVMCladefsClient) ForkCell(ctx context.Context, req *cladefsdv1.ForkCellRequest, _ ...grpc.CallOption) (*cladefsdv1.ForkCellResponse, error) {
	c.mu.Lock()
	hook := c.forkHook
	c.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, req); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forkReqs = append(c.forkReqs, req)
	c.nextCellID++
	c.cells[c.nextCellID] = true
	return &cladefsdv1.ForkCellResponse{Tenant: req.GetTenant(), Cell: c.nextCellID}, nil
}

func (c *strictVMCladefsClient) CreateCell(ctx context.Context, req *cladefsdv1.CreateCellRequest, _ ...grpc.CallOption) (*cladefsdv1.CreateCellResponse, error) {
	c.mu.Lock()
	hook := c.createHook
	c.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, req); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.createReqs = append(c.createReqs, req)
	cell := req.GetCell()
	if cell == 0 {
		c.nextCellID++
		cell = c.nextCellID
	} else {
		tok := c.daemonToken
		if req.Token != nil {
			tok = *req.Token
		}
		if headTok := c.cellTokens[cell]; headTok > tok {
			return nil, syscall.ESTALE
		}
		c.cellTokens[cell] = tok
	}
	c.cells[cell] = true
	return &cladefsdv1.CreateCellResponse{Tenant: req.GetTenant(), Cell: cell}, nil
}

func (c *strictVMCladefsClient) SyncCell(_ context.Context, _ *cladefsdv1.SyncCellRequest, _ ...grpc.CallOption) (*cladefsdv1.SyncCellResponse, error) {
	return &cladefsdv1.SyncCellResponse{}, nil
}

func (c *strictVMCladefsClient) MakeVersion(ctx context.Context, req *cladefsdv1.MakeVersionRequest, _ ...grpc.CallOption) (*cladefsdv1.MakeVersionResponse, error) {
	c.mu.Lock()
	hook := c.versionHook
	c.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, req); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.versionReqs = append(c.versionReqs, req)
	c.nextVersion++
	return &cladefsdv1.MakeVersionResponse{Version: c.nextVersion}, nil
}

func (c *strictVMCladefsClient) PrepareEphemeralPromotion(_ context.Context, req *cladefsdv1.PrepareEphemeralPromotionRequest, _ ...grpc.CallOption) (*cladefsdv1.PrepareEphemeralPromotionResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.preparePromoReq = append(c.preparePromoReq, req)
	if c.activePromos[req.GetCell()] {
		return nil, syscall.EBUSY
	}
	c.activePromos[req.GetCell()] = true
	return &cladefsdv1.PrepareEphemeralPromotionResponse{}, nil
}

func (c *strictVMCladefsClient) PromoteEphemeralCell(_ context.Context, req *cladefsdv1.PromoteEphemeralCellRequest, _ ...grpc.CallOption) (*cladefsdv1.PromoteEphemeralCellResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.promoteReqs = append(c.promoteReqs, req)
	delete(c.activePromos, req.GetCell())
	tok := req.GetToken()
	if tok == 0 {
		tok = c.daemonToken
	}
	c.cellTokens[req.GetCell()] = tok
	return &cladefsdv1.PromoteEphemeralCellResponse{}, nil
}

func (c *strictVMCladefsClient) AbortEphemeralPromotion(_ context.Context, req *cladefsdv1.AbortEphemeralPromotionRequest, _ ...grpc.CallOption) (*cladefsdv1.AbortEphemeralPromotionResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.abortPromoReqs = append(c.abortPromoReqs, req)
	if !c.activePromos[req.GetCell()] {
		return nil, status.Error(codes.NotFound, "Errno(ENOENT)")
	}
	delete(c.activePromos, req.GetCell())
	return &cladefsdv1.AbortEphemeralPromotionResponse{}, nil
}

func (c *strictVMCladefsClient) DeleteCell(_ context.Context, req *cladefsdv1.DeleteCellRequest, _ ...grpc.CallOption) (*cladefsdv1.DeleteCellResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activePromos[req.GetCell()] {
		return nil, syscall.EBUSY
	}
	c.deleted = append(c.deleted, req.GetCell())
	delete(c.cells, req.GetCell())
	return &cladefsdv1.DeleteCellResponse{}, nil
}

func (c *strictVMCladefsClient) DropCell(ctx context.Context, req *cladefsdv1.DropCellRequest, _ ...grpc.CallOption) (*cladefsdv1.DropCellResponse, error) {
	c.mu.Lock()
	hook := c.dropHook
	c.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, req); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropped = append(c.dropped, req.GetCell())
	delete(c.cells, req.GetCell())
	return &cladefsdv1.DropCellResponse{}, nil
}

func (c *strictVMCladefsClient) PlaceCell(_ context.Context, req *cladefsdv1.PlaceCellRequest, _ ...grpc.CallOption) (*cladefsdv1.PlaceCellResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cells == nil {
		c.cells = map[uint64]bool{}
	}
	c.cells[req.GetCell()] = true
	return &cladefsdv1.PlaceCellResponse{}, nil
}

func (c *strictVMCladefsClient) GetCounters(_ context.Context, _ *cladefsdv1.GetCountersRequest, _ ...grpc.CallOption) (*cladefsdv1.GetCountersResponse, error) {
	return &cladefsdv1.GetCountersResponse{}, nil
}

// ListDisks says the daemon's one disk has room to spare, as the engine
// measures its disk.
func (c *strictVMCladefsClient) ListDisks(_ context.Context, _ *cladefsdv1.ListDisksRequest, _ ...grpc.CallOption) (*cladefsdv1.ListDisksResponse, error) {
	return &cladefsdv1.ListDisksResponse{Disks: []*cladefsdv1.DiskInfo{{AllowanceBytes: 100 << 30}}}, nil
}

// Disk charges and owned extent bytes vary independently.
func (c *strictVMCladefsClient) GetCellDiskUsage(_ context.Context, req *cladefsdv1.GetCellDiskUsageRequest, _ ...grpc.CallOption) (*cladefsdv1.GetCellDiskUsageResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cells[req.GetCell()] {
		return nil, status.Errorf(codes.NotFound, "no cell %d", req.GetCell())
	}
	return &cladefsdv1.GetCellDiskUsageResponse{ChargedBytes: c.cellCharged[req.GetCell()]}, nil
}

func (c *strictVMCladefsClient) StatCell(_ context.Context, req *cladefsdv1.StatCellRequest, _ ...grpc.CallOption) (*cladefsdv1.StatCellResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cells[req.GetCell()] {
		return nil, status.Errorf(codes.NotFound, "no cell %d", req.GetCell())
	}
	return &cladefsdv1.StatCellResponse{Own: c.cellOwn[req.GetCell()]}, nil
}

func (c *strictVMCladefsClient) GetStats(_ context.Context, _ *cladefsdv1.GetStatsRequest, _ ...grpc.CallOption) (*cladefsdv1.GetStatsResponse, error) {
	return &cladefsdv1.GetStatsResponse{}, nil
}

type fakeVMLauncher struct {
	mu      sync.Mutex
	running map[string]bool
	stopped []string
	booted  []vm.LaunchSpec
	// starting, when set, is told of each Boot, which then waits for gate.
	starting chan string
	gate     chan struct{}
}

func newFakeVMLauncher() *fakeVMLauncher {
	return &fakeVMLauncher{running: map[string]bool{}}
}

func (l *fakeVMLauncher) Boot(_ context.Context, m vm.Machine, spec vm.LaunchSpec, cfg vm.Config) (vm.Booted, error) {
	if l.starting != nil {
		l.starting <- m.Unit
		<-l.gate
	}
	vcpus, memMiB := spec.VCPUs, spec.MemMiB
	if vcpus <= 0 {
		vcpus = cfg.DefaultVCPUs
	}
	if memMiB <= 0 {
		memMiB = cfg.DefaultMemMiB
	}
	l.mu.Lock()
	l.running[m.Unit] = true
	l.booted = append(l.booted, spec)
	l.mu.Unlock()
	return vm.Booted{
		VsockUDS: filepath.Join(m.Dir, "vsock.sock"),
		VCPUs:    vcpus,
		MemMiB:   memMiB,
	}, nil
}

func (l *fakeVMLauncher) Stop(_ context.Context, name string) error {
	l.mu.Lock()
	delete(l.running, name)
	l.stopped = append(l.stopped, name)
	l.mu.Unlock()
	return nil
}

func (l *fakeVMLauncher) Kill(_ context.Context, _ string) error { return vm.ErrNoKill }

func (l *fakeVMLauncher) Status(_ context.Context, name string) (vm.ProcessStatus, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running[name] {
		return vm.ProcessStatus{Loaded: true, Running: true}, nil
	}
	return ProcessStatusNotFound(), nil
}

func ProcessStatusNotFound() vm.ProcessStatus {
	return vm.ProcessStatus{}
}

func (l *fakeVMLauncher) List(_ context.Context, _ string) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for name := range l.running {
		if strings.HasPrefix(name, "hotbed-vm-") {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (l *fakeVMLauncher) Adopt(vm.Machine, vm.Booted)                 {}
func (l *fakeVMLauncher) Free(context.Context, vm.Machine, vm.Booted) {}
func (l *fakeVMLauncher) Sweep(context.Context, map[string]bool)      {}

func startFakeGuestdDialer(t *testing.T) func(string) guestd.DialFunc {
	t.Helper()
	return startFakeGuestdCopying(t, func(context.Context, *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
		return &guestdv1.CopyDiskResponse{}, nil
	})
}

// startFakeGuestdCopying is startFakeGuestdDialer with a guest that copies its
// disks, which a fake VM has none of, by copyDisk.
func startFakeGuestdCopying(t *testing.T, copyDisk guestd.CopyDiskFunc) func(string) guestd.DialFunc {
	t.Helper()
	// Use a 0755 base under /tmp (and chown workDir when running as root) so
	// guestd's unprivileged command user can chdir into WorkDir under sudo
	// test runs (test-linux-root), while keeping socket paths <104 bytes.
	sockDir, err := os.MkdirTemp("/tmp", "hb-vmtest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	if err := os.Chmod(sockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	guestWork := filepath.Join(sockDir, "work")
	guestState := filepath.Join(sockDir, "state")
	guestRun := filepath.Join(sockDir, "run")
	for _, d := range []string{guestWork, guestState, guestRun} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() == 0 {
		sp := fake.BaseImage(nil).Spec.Normalized()
		_ = os.Chown(guestWork, sp.UID, sp.GID)
	}
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  guestWork,
		StateDir: guestState,
		RunDir:   guestRun,
		CopyDisk: copyDisk,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.ServeControl(ctx, ln) }()
	return func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}
}

func newTestVMBackend(t *testing.T, api *strictVMCladefsClient, fl vm.VMM) (*VMBackend, string) {
	t.Helper()
	tmp := t.TempDir()
	runDir, err := os.MkdirTemp("/tmp", "hb-vmrun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	return newTestVMBackendAt(t, api, fl, tmp, runDir, startFakeGuestdDialer(t)), filepath.Join(tmp, "cells")
}

// newTestVMBackendAt is a VM backend whose worker directory is workerDir and
// whose VMs' run directory is runDir, reaching guestd through dialer: a
// second one made on the same is the first's worker restarted.
func newTestVMBackendAt(t *testing.T, api *strictVMCladefsClient, fl vm.VMM, workerDir, runDir string, dialer func(string) guestd.DialFunc) *VMBackend {
	t.Helper()
	ctx := context.Background()
	cellRoot := filepath.Join(workerDir, "cells")
	if err := os.MkdirAll(cellRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := cladefs.NewStore(ctx, cladefs.Config{
		CellRoot: cellRoot,
		VMSock:   "/run/cladefsd/vm.sock",
	}, api, nil, nil)
	if err != nil {
		t.Fatalf("cladefs.NewStore: %v", err)
	}
	mgr, err := vm.NewManager(vm.Config{
		RunDir:          runDir,
		DisableNetwork:  true,
		BootTimeout:     30 * time.Second,
		ShutdownTimeout: 200 * time.Millisecond,
	}, vm.WithVMM(fl), vm.WithDialerFactory(dialer))
	if err != nil {
		t.Fatalf("vm.NewManager: %v", err)
	}
	b := newVMBackend(workerDir, statedir.VMConfig{})
	b.mgr = mgr
	b.activeBuilds = map[string]struct{}{}
	b.store.Store(store)
	b.rt = runtime.NewGuestRuntime(b)
	return b
}

func TestVMBackendPrepareWorkspaceIdempotentAndGuardsLiveVM(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)

	baseRef := cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}

	// Seed a stale disk with NO live VM: PrepareWorkspace must delete it
	// before forking a fresh cell.
	api.cells[999] = true
	b.disks["uhuvox5f"] = workspaceDisk{ref: cladefs.CellRef{Tenant: 1, Cell: 999, HostPath: cladefs.FormatCellID(1, 999)}}
	cell, err := b.PrepareWorkspace(ctx, "uhuvox5f", baseRef, 1, false)
	if err != nil {
		t.Fatalf("PrepareWorkspace with stale cell failed: %v", err)
	}
	if cell.GetCell() == 0 {
		t.Fatalf("expected non-zero forked cell, got %+v", cell)
	}
	if api.cells[999] {
		t.Fatal("expected stale cell 999 to be deleted")
	}

	// While uhuvox5f's VM is alive, PrepareWorkspace must refuse with ErrBusy
	// and MUST NOT delete the live workspace's cell.
	api.mu.Lock()
	deletedBefore := len(api.deleted)
	api.mu.Unlock()
	if _, err := b.PrepareWorkspace(ctx, "uhuvox5f", baseRef, 2, false); !errors.Is(err, storage.ErrBusy) {
		t.Fatalf("PrepareWorkspace while VM alive: err = %v, want storage.ErrBusy", err)
	}
	api.mu.Lock()
	deletedAfter := len(api.deleted)
	api.mu.Unlock()
	if deletedAfter != deletedBefore {
		t.Fatalf("PrepareWorkspace deleted cell while live VM held ws/uhuvox5f")
	}

	// Same guard must hold even for an UNTRACKED zombie VM unit in systemd.
	fl.mu.Lock()
	fl.running["hotbed-vm-zombie-ws"] = true
	fl.mu.Unlock()
	if _, err := b.PrepareWorkspace(ctx, "zombie-ws", baseRef, 3, false); !errors.Is(err, storage.ErrBusy) {
		t.Fatalf("PrepareWorkspace while untracked zombie VM alive: err = %v, want storage.ErrBusy", err)
	}
}

func TestEngineSweepOrphansAndPeriodicReconcileVMZombies(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	// Seed a live VM workspace in worker.db on first boot, then close engine.
	e1, err := NewEngine(ctx, EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: fake.NewSystem(),
	})
	if err != nil {
		t.Fatal(err)
	}
	e1.mu.Lock()
	liveWS := &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{Id: "ws-live", Project: "cladefs", State: idle, Runtime: runtime.KindVM},
		Volume:    "ws/ws-live",
	}}
	e1.workspaces["ws-live"] = liveWS
	e1.saveWorkspace(liveWS, change{what: "ready"})
	relWS := &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{Id: "ws-released", Project: "cladefs", State: released, Runtime: runtime.KindVM},
		Volume:    "ws/ws-released",
	}}
	e1.workspaces["ws-released"] = relWS
	e1.saveWorkspace(relWS, change{what: "released"})
	e1.mu.Unlock()
	if err := e1.Close(); err != nil {
		t.Fatal(err)
	}

	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, api, fl)

	// Live workspace VM + cell must survive startup sweep.
	if _, err := vmb.PrepareWorkspace(ctx, "ws-live", cladefs.CellRef{Tenant: 1, Cell: 1, Version: 1}, 1, false); err != nil {
		t.Fatalf("PrepareWorkspace ws-live: %v", err)
	}

	// Simulate surviving dir-less zombie units from prior worker incarnation:
	// two base-build VMs, a prov VM, and a released workspace VM with a tracked cell.
	fl.mu.Lock()
	fl.running["hotbed-vm-base-cladefs-vm-b470a516"] = true
	fl.running["hotbed-vm-base-cladefs-vm-cba75ac3"] = true
	fl.running["hotbed-vm-prov-baseimg-deadbeef"] = true
	fl.running["hotbed-vm-ws-released"] = true
	fl.mu.Unlock()
	api.cells[500] = true
	vmb.disks["ws-released"] = workspaceDisk{ref: cladefs.CellRef{Tenant: 1, Cell: 500, HostPath: cladefs.FormatCellID(1, 500)}}

	// Restart engine with VMBackend: NewEngine runs sweepOrphans -> reconcileVMOrphans(startup=true).
	e2, err := NewEngine(ctx, EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: fake.NewSystem(),
		VM: vmb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e2.Close() })

	// Every zombie unit must be stopped; live workspace VM must stay running.
	for _, dead := range []string{
		"hotbed-vm-base-cladefs-vm-b470a516",
		"hotbed-vm-base-cladefs-vm-cba75ac3",
		"hotbed-vm-prov-baseimg-deadbeef",
		"hotbed-vm-ws-released",
	} {
		if st, _ := fl.Status(ctx, dead); st.Alive() {
			t.Fatalf("zombie VM unit %s survived startup sweep", dead)
		}
	}
	if st, _ := fl.Status(ctx, "hotbed-vm-ws-live"); !st.Alive() {
		t.Fatal("live workspace VM ws-live was erroneously reaped")
	}
	if api.cells[500] {
		t.Fatalf("expected orphan cell 500 swept at startup")
	}

	// Periodic reconciliation (startup=false) must preserve an active in-flight
	// base build tracked in vmb.activeBuilds while reaping an untracked zombie.
	untrack := vmb.trackBuild("base-cladefs-vm-active01")
	defer untrack()
	fl.mu.Lock()
	fl.running["hotbed-vm-base-cladefs-vm-active01"] = true
	fl.running["hotbed-vm-base-cladefs-vm-escaped1"] = true
	fl.mu.Unlock()

	e2.reconcileVMOrphans(ctx, false)

	if st, _ := fl.Status(ctx, "hotbed-vm-base-cladefs-vm-active01"); !st.Alive() {
		t.Fatal("active in-flight base build VM was erroneously reaped during periodic reconcile")
	}
	if st, _ := fl.Status(ctx, "hotbed-vm-base-cladefs-vm-escaped1"); st.Alive() {
		t.Fatal("untracked zombie base VM escaped periodic reconcile")
	}
}

// A VM up at another size than a command asks (booted for a sync, say) boots
// again at that size; one asking no size takes the VM as it is.
func TestVMBackendEnsureVMBootsAgainAtTheSizeAsked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)
	if _, err := b.PrepareWorkspace(ctx, "sizews", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}, 1, false); err != nil {
		t.Fatalf("PrepareWorkspace: %v", err)
	}
	t.Cleanup(func() { _ = b.mgr.Stop(context.Background(), "sizews", true) })
	stops := func() int {
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return len(fl.stopped)
	}

	if _, err := b.EnsureVM(ctx, "sizews", unit.VMBoot{}); err != nil {
		t.Fatalf("EnsureVM at no size: %v", err)
	}
	if n := stops(); n != 0 {
		t.Fatalf("EnsureVM at no size stopped %d VMs, want 0", n)
	}

	if _, err := b.EnsureVM(ctx, "sizews", unit.VMBoot{VCPUs: 3, MemMiB: 1536}); err != nil {
		t.Fatalf("EnsureVM at 3 vCPUs, 1536 MiB: %v", err)
	}
	if inst := b.mgr.Get("sizews"); inst == nil || inst.VCPUs != 3 || inst.MemMiB != 1536 {
		t.Fatalf("VM after EnsureVM at 3 vCPUs, 1536 MiB = %+v", inst)
	}
	if n := stops(); n != 1 {
		t.Fatalf("EnsureVM at another size stopped %d VMs, want 1", n)
	}

	// At the size it has, it stays.
	if _, err := b.EnsureVM(ctx, "sizews", unit.VMBoot{VCPUs: 3}); err != nil {
		t.Fatalf("EnsureVM at 3 vCPUs again: %v", err)
	}
	if n := stops(); n != 1 {
		t.Fatalf("EnsureVM at its own size stopped %d VMs, want still 1", n)
	}
}

// PrepareWorkspaceWithBoot boots directly at the requested custom size so a
// follow-up RunCommand with --vm-cpus / --vm-mem reuses the VM without tearing
// down and double-booting, and skips eager boot when skipBoot is true (--bench).
func TestVMBackendPrepareWorkspaceWithBootAvoidsDoubleBoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)

	want := unit.VMBoot{VCPUs: 2, MemMiB: 1024}
	if _, err := b.PrepareWorkspaceWithBoot(ctx, "customws", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}, 1, false, want, false); err != nil {
		t.Fatalf("PrepareWorkspaceWithBoot custom: %v", err)
	}
	t.Cleanup(func() { _ = b.mgr.Stop(context.Background(), "customws", true) })
	if _, err := b.EnsureVM(ctx, "customws", want); err != nil {
		t.Fatalf("EnsureVM matching custom size: %v", err)
	}
	fl.mu.Lock()
	stoppedCustom := len(fl.stopped)
	fl.mu.Unlock()
	if stoppedCustom != 0 {
		t.Fatalf("custom-sized workspace double-booted (stops=%d, want 0)", stoppedCustom)
	}
	if inst := b.mgr.Get("customws"); inst == nil || inst.VCPUs != 2 || inst.MemMiB != 1024 {
		t.Fatalf("customws VM = %+v, want 2 vCPUs / 1024 MiB", inst)
	}

	// skipBoot (unsynced --bench) forks the cell without booting a throwaway VM.
	if _, err := b.PrepareWorkspaceWithBoot(ctx, "benchws", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}, 2, false, unit.VMBoot{}, true); err != nil {
		t.Fatalf("PrepareWorkspaceWithBoot skipBoot: %v", err)
	}
	if inst := b.mgr.Get("benchws"); inst != nil {
		t.Fatalf("skipBoot eagerly booted VM %+v, want nil", inst)
	}

	// Verify workspaceInitVMBoot derives custom size and skips unsynced --bench.
	gotBoot, gotSkip := workspaceInitVMBoot(&pb.CreateWorkspaceRequest{
		Placement: &pb.Placement{VmCpus: 2, VmMemoryBytes: 1 << 30},
	})
	if gotSkip || gotBoot != (unit.VMBoot{VCPUs: 2, MemMiB: 1024}) {
		t.Fatalf("workspaceInitVMBoot(custom) = (%+v, %v), want ({2 1024}, false)", gotBoot, gotSkip)
	}
	gotBoot, _ = workspaceInitVMBoot(&pb.CreateWorkspaceRequest{Placement: &pb.Placement{Kvm: true}})
	if want := (unit.VMBoot{DisablePauseExits: goruntime.GOARCH == "amd64"}); gotBoot != want {
		t.Fatalf("workspaceInitVMBoot(kvm) = %+v, want %+v: a --kvm run boots once, as it needs", gotBoot, want)
	}
	_, gotSkip = workspaceInitVMBoot(&pb.CreateWorkspaceRequest{
		Placement: &pb.Placement{Bench: true},
	})
	if !gotSkip {
		t.Fatal("workspaceInitVMBoot(unsynced bench) skipBoot = false, want true")
	}
	_, gotSkip = workspaceInitVMBoot(&pb.CreateWorkspaceRequest{
		SyncDir:   "/tmp/repo",
		Placement: &pb.Placement{Bench: true},
	})
	if gotSkip {
		t.Fatal("workspaceInitVMBoot(synced bench) skipBoot = true, want false")
	}
}

// Callers that find a VM down at once (a file list and a file read, say)
// wait for one boot rather than fail on the boot in flight.
func TestVMBackendEnsureVMBootsOnceForConcurrentCallers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)
	if _, err := b.PrepareWorkspace(ctx, "twows", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}, 1, false); err != nil {
		t.Fatalf("PrepareWorkspace: %v", err)
	}
	t.Cleanup(func() { _ = b.mgr.Stop(context.Background(), "twows", true) })
	if err := b.mgr.Stop(ctx, "twows", true); err != nil {
		t.Fatalf("stop: %v", err)
	}

	fl.mu.Lock()
	fl.starting, fl.gate = make(chan string, 2), make(chan struct{})
	fl.mu.Unlock()
	errs := make(chan error, 2)
	go func() { _, err := b.EnsureVM(ctx, "twows", unit.VMBoot{}); errs <- err }()
	<-fl.starting // the first boot is in flight
	go func() { _, err := b.EnsureVM(ctx, "twows", unit.VMBoot{}); errs <- err }()
	close(fl.gate)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("EnsureVM beside a boot in flight: %v", err)
		}
	}
	select {
	case name := <-fl.starting:
		t.Fatalf("second boot %s, want one", name)
	default:
	}
}

// A worker that restarts boots a VM workspace again on the cell its saved
// record names, whatever state the workspace is in: the in-memory cell map
// starts empty, and the record is what lasts. Issue 53: one preparing while
// it caught up on its setup (aea6da49) was left without its cell, and every
// command after the catch-up failed to start in it.
func TestEngineRestartBootsSavedVMWorkspaceOnItsCell(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	e1, err := NewEngine(ctx, EngineConfig{
		Dir: dir, NodeID: "n1", Host: "vm1",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: fake.NewSystem(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Each state a workspace record with a cell can be saved in, but released.
	kept := map[string]*pb.WorkspaceRecord{
		"ws-idle":   {Workspace: &pb.Workspace{State: idle}},
		"ws-active": {Workspace: &pb.Workspace{State: activeWS}},
		"ws-setup":  {Workspace: &pb.Workspace{State: preparing}, SetupCommand: "cmd-setup"},
		"ws-failed": {Workspace: &pb.Workspace{State: failedWS}},
	}
	cells := map[string]uint64{}
	e1.mu.Lock()
	saved := map[string]*pb.WorkspaceRecord{
		"ws-released": {Workspace: &pb.Workspace{State: released}},
	}
	for id, r := range kept {
		saved[id] = r
	}
	next := uint64(42)
	for id, r := range saved {
		r.Workspace.Id, r.Workspace.Project, r.Workspace.Runtime = id, "hotbed", runtime.KindVM
		r.Workspace.CladefsCell = &pb.CladefsCell{Tenant: 1, Cell: next, Version: 7}
		r.Volume = "ws/" + id
		cells[id] = next
		next++
		w := &workspace{rec: r}
		e1.workspaces[id] = w
		e1.saveWorkspace(w, change{what: "ready"})
	}
	e1.mu.Unlock()
	if err := e1.Close(); err != nil {
		t.Fatal(err)
	}

	api := newStrictVMCladefsClient()
	for _, c := range cells {
		api.cells[c] = true
	}
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, api, fl)
	e2, err := NewEngine(ctx, EngineConfig{
		Dir: dir, NodeID: "n1", Host: "vm1",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: fake.NewSystem(),
		VM: vmb,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e2.Close() })

	// Each default guest can consume the entire host budget (#16823).
	// Verify every saved cell and release its RAM before booting the next.
	for id := range kept {
		bootCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := vmb.EnsureVM(bootCtx, id, unit.VMBoot{})
		cancel()
		if err != nil {
			t.Errorf("EnsureVM %s after restart: %v", id, err)
			continue
		}
		if got, want := vmb.mgr.Get(id).CellPath, cladefs.FormatCellID(1, cells[id]); got != want {
			t.Errorf("%s booted on cell %q, want the saved %q", id, got, want)
		}
		if err := vmb.mgr.Stop(ctx, id, true); err != nil {
			t.Fatalf("stop %s after checking its saved cell: %v", id, err)
		}
		if !api.cells[cells[id]] {
			t.Errorf("restart deleted %s's cell", id)
		}
	}
	if _, err := vmb.EnsureVM(ctx, "ws-released", unit.VMBoot{}); !errors.Is(err, errNoWorkspaceCell) {
		t.Fatalf("EnsureVM on a released workspace = %v, want %v", err, errNoWorkspaceCell)
	}
}

func TestVMBackendPrepareWorkspaceWithBootBoundsHungFork(t *testing.T) {
	orig := cladefsForkTimeout
	cladefsForkTimeout = 40 * time.Millisecond
	t.Cleanup(func() { cladefsForkTimeout = orig })

	api := newStrictVMCladefsClient()
	api.forkHook = func(ctx context.Context, _ *cladefsdv1.ForkCellRequest) error {
		<-ctx.Done()
		return ctx.Err()
	}
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)

	_, err := b.PrepareWorkspaceWithBoot(context.Background(), "hungws", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}, 1, false, unit.VMBoot{}, true)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PrepareWorkspaceWithBoot error = %v, want context.DeadlineExceeded", err)
	}
}

func TestFileAccessDoesNotQueueForGuestMemory(t *testing.T) {
	t.Parallel()
	b, _ := newTestVMBackend(t, newStrictVMCladefsClient(), newFakeVMLauncher())
	b.disks["idle"] = workspaceDisk{ref: cladefs.CellRef{Tenant: 1, Cell: 999, HostPath: cladefs.FormatCellID(1, 999)}}
	b.mgr.SetMemoryBudget(65536)
	release, wait, _ := b.mgr.TryReserveBoot("busy", 65536)
	if release == nil {
		t.Fatal(wait)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := b.rt.DownloadFiles(ctx, "idle", []string{"/work/file"}, func(*pb.FileArchiveChunk) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "retry") || !strings.Contains(err.Error(), "VM RAM") || ctx.Err() != nil {
		t.Fatalf("download should report unavailable RAM immediately, got %v (context %v)", err, ctx.Err())
	}
}

// A VM may lose the race for memory after admission but before any guest
// command starts. Exercise the real allocation error, including its wrapping.
func refusedBootMemory(t *testing.T) error {
	t.Helper()
	api := newStrictVMCladefsClient()
	api.createHook = func(context.Context, *cladefsdv1.CreateCellRequest) error {
		return status.Error(codes.ResourceExhausted, "host full")
	}
	b, _ := newTestVMBackend(t, api, newFakeVMLauncher())
	_, err := (vmMemoryCellStore{b: b}).CreateMemoryCell(t.Context(), 1<<30)
	if !cladefs.IsResourceExhausted(err) {
		t.Fatalf("memory allocation: %v", err)
	}
	return err
}

func TestVMAllocationCommandWait(t *testing.T) {
	t.Parallel()
	e, r, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, e, r, "ws-memory", *now)
	refusal := refusedBootMemory(t)
	r.bootError = func(string) error { return refusal }
	cmd, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "cmd-memory", WorkspaceId: "ws-memory", Args: []string{"/bin/sh", "-c", "true"}})
	if err != nil {
		t.Fatal(err)
	}
	e.admit(t.Context())
	got, _ := e.Command(cmd.Id)
	if got.State != queued || !strings.Contains(got.Reason, "memory") {
		t.Fatalf("expected memory wait, got %v %q", got.State, got.Reason)
	}
	r.mu.Lock()
	r.bootError = nil
	r.mu.Unlock()
	*now = now.Add(10 * time.Second)
	waitForCommandState(t, e, cmd.Id, succeeded)
}

func TestVMAllocationSyncWait(t *testing.T) {
	t.Parallel()
	e, r, _, now := newLifecycleTestEngine(t)
	seedTestVMWorkspace(t, e, r, "ws-memory", *now)
	refusal := refusedBootMemory(t)
	other := status.Error(codes.ResourceExhausted, "unrelated limit")
	calls := 0
	r.bootError = func(string) error {
		calls++
		if calls == 1 {
			return refusal
		}
		return other
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := e.applyViaRuntime(ctx, "ws-memory", "app", "unused", "", "", nil, nil)
	if !errors.Is(err, other) || calls != 2 {
		t.Fatalf("got %v after %d calls, want unrelated error after 2", err, calls)
	}
}

func TestVMAllocationBenchmarkKeepsPlace(t *testing.T) {
	t.Parallel()
	e, r, _, now := newLifecycleTestEngineWith(t, func(c *EngineConfig) { c.Bench = fake.NewIsolation("4-7", 4) })
	refusal := refusedBootMemory(t)
	r.bootError = func(id string) error {
		if id == "measure" {
			return refusal
		}
		return nil
	}
	for _, id := range []string{"measure", "later"} {
		seedTestVMWorkspace(t, e, r, id, *now)
		if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: id, WorkspaceId: id, Bench: id == "measure", Args: []string{"/bin/sh", "-c", "true"}}); err != nil {
			t.Fatal(err)
		}
	}
	e.admit(t.Context())
	got, _ := e.Command("later")
	if got.State != queued || !strings.Contains(got.Reason, "behind measurement") {
		t.Fatalf("later command got %v %q", got.State, got.Reason)
	}
}

func TestVMMemoryCellStoreDeleteReturnsErrorWhenStoreNil(t *testing.T) {
	t.Parallel()
	b := &VMBackend{}
	if err := (vmMemoryCellStore{b: b}).DeleteMemoryCell(t.Context(), "0/42"); err == nil {
		t.Fatal("DeleteMemoryCell with nil store = nil, want error so Machined queues Sweep retry")
	}
}
