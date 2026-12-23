package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/runtime"
)

// guestTable is what the guestd in every VM of a node runs: its commands
// run on through a worker restart, as a VM's do, writing and ending as the
// test says.
type guestTable struct {
	mu      sync.Mutex
	cmds    map[string]*guestCmd
	changed chan struct{} // closed, and replaced, at each change
}

type guestCmd struct {
	vm     string
	log    []byte
	exited bool
	code   int
	signal int
}

func newGuestTable() *guestTable {
	return &guestTable{cmds: map[string]*guestCmd{}, changed: make(chan struct{})}
}

func (g *guestTable) changedLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// started is the command running in VM vm, or "".
func (g *guestTable) started(vm string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, c := range g.cmds {
		if c.vm == vm && !c.exited {
			return id
		}
	}
	return ""
}

func (g *guestTable) write(id, s string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cmds[id].log = append(g.cmds[id].log, s...)
	g.changedLocked()
}

func (g *guestTable) end(id string, code int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cmds[id].exited, g.cmds[id].code = true, code
	g.changedLocked()
}

// guestRuntime is a VM backend's runtime whose commands g runs.
type guestRuntime struct {
	runtime.WorkspaceRuntime
	g *guestTable
}

func (r *guestRuntime) StartCommand(_ context.Context, wsID string, spec runtime.CommandSpec) error {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	r.g.cmds[spec.ID] = &guestCmd{vm: wsID}
	r.g.changedLocked()
	return nil
}

func (r *guestRuntime) IsVMRunning(wsID string) bool {
	if checker, ok := r.WorkspaceRuntime.(interface{ IsVMRunning(string) bool }); ok {
		return checker.IsVMRunning(wsID)
	}
	return false
}

func (r *guestRuntime) StatusMany(_ context.Context, _ string, ids []string) (map[string]runtime.CommandStatus, error) {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	out := map[string]runtime.CommandStatus{}
	for _, id := range ids {
		if c, ok := r.g.cmds[id]; ok {
			out[id] = runtime.CommandStatus{ID: id, Running: !c.exited, Exited: c.exited, ExitCode: c.code, Signal: c.signal}
		}
	}
	return out, nil
}

func (r *guestRuntime) StreamLogs(ctx context.Context, _, cmdID string, offset int64, follow bool, dst io.Writer) (int64, error) {
	var n int64
	for {
		r.g.mu.Lock()
		c, ok := r.g.cmds[cmdID]
		if !ok {
			r.g.mu.Unlock()
			return n, fmt.Errorf("no command %s", cmdID)
		}
		data := slices.Clone(c.log[min(offset, int64(len(c.log))):])
		exited, changed := c.exited, r.g.changed
		r.g.mu.Unlock()
		if len(data) > 0 {
			w, err := dst.Write(data)
			n, offset = n+int64(w), offset+int64(w)
			if err != nil {
				return n, err
			}
		}
		if exited || !follow {
			return n, nil
		}
		select {
		case <-ctx.Done():
			return n, ctx.Err()
		case <-changed:
		}
	}
}

func (r *guestRuntime) StopCommand(_ context.Context, _, cmdID string, _ time.Duration) error {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	if c, ok := r.g.cmds[cmdID]; ok && !c.exited {
		c.exited, c.signal = true, 15
		r.g.changedLocked()
	}
	return nil
}

func (r *guestRuntime) FreezeCommand(context.Context, string, string) error        { return nil }
func (r *guestRuntime) ThawCommand(context.Context, string, string) error          { return nil }
func (r *guestRuntime) Reclaim(context.Context, string, string, int64) error       { return nil }
func (r *guestRuntime) ForgetCommandProfile(context.Context, string, string) error { return nil }

// restartRig is a VM node's worker, which a test restarts as an upgrade
// does: its VMs, their guests and its cladefsd run on through the restart.
type restartRig struct {
	t         *testing.T
	api       *strictVMCladefsClient
	fl        *fakeVMLauncher
	guests    *guestTable
	dir       string // the engine's state directory
	workerDir string // the VM backend's
	runDir    string
	dialer    func(string) guestd.DialFunc
	gitAuth   GitAuthClient

	vmb     *VMBackend
	eng     *Engine
	stopRun context.CancelFunc
	runDone chan struct{}
}

func newRestartRig(t *testing.T) *restartRig {
	runDir, err := os.MkdirTemp("/tmp", "hb-vmrun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	r := &restartRig{
		t: t, api: newStrictVMCladefsClient(), fl: newFakeVMLauncher(), guests: newGuestTable(),
		dir: t.TempDir(), workerDir: t.TempDir(), runDir: runDir, dialer: startFakeGuestdDialer(t),
	}
	r.start()
	t.Cleanup(r.stop)
	return r
}

func (r *restartRig) start() {
	t := r.t
	t.Helper()
	r.vmb = newTestVMBackendAt(t, r.api, r.fl, r.workerDir, r.runDir, r.dialer)
	if _, err := r.vmb.mgr.Reconnect(t.Context()); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	r.vmb.loadCachedBases()
	// The node has its base image before the engine is up: NewEngine starts
	// the preparations a restart left behind.
	r.vmb.imagesMu.Lock()
	r.vmb.baseImages[r.vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: r.vmb.tenantID(), Cell: 5, Version: 1}
	r.vmb.imagesMu.Unlock()
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir:     r.dir,
		NodeID:  "node-1",
		Host:    "node-1",
		Store:   &fake.Store{Root: filepath.Join(r.dir, "volumes")},
		Units:   &fake.Units{},
		System:  fake.NewSystem(),
		VM:      r.vmb,
		Runtime: &guestRuntime{WorkspaceRuntime: r.vmb.Runtime(), g: r.guests},
		GitAuth: r.gitAuth,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	r.eng = eng
	if eng.cfg.BaseSpec != (baseimage.Spec{}) {
		t.Fatalf("engine base spec %+v, want the zero one the base image was seeded for", eng.cfg.BaseSpec)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.stopRun, r.runDone = cancel, make(chan struct{})
	go func() {
		defer close(r.runDone)
		eng.Run(ctx)
	}()
}

// stop stops the worker, as a restart does before it starts again; its
// VMs run on.
func (r *restartRig) stop() {
	if r.eng == nil {
		return
	}
	r.stopRun()
	<-r.runDone
	if err := r.eng.Close(); err != nil {
		r.t.Errorf("Close: %v", err)
	}
	if err := r.vmb.Close(); err != nil {
		r.t.Errorf("close VM backend: %v", err)
	}
	r.eng = nil
}

func (r *restartRig) restart() {
	r.stop()
	r.start()
}

type ensureOutcome struct {
	res ensureBaseResult
	err error
}

// ensure asks for p's base, as a run of p does, in the engine's background.
func (r *restartRig) ensure(p *pb.HostedProject) <-chan ensureOutcome {
	out := make(chan ensureOutcome, 1)
	eng, vmb := r.eng, r.vmb
	eng.mu.Lock()
	defer eng.mu.Unlock()
	eng.startBgLocked(func(ctx context.Context) {
		res, err := vmb.ensureProjectBase(ctx, p, map[string]string{}, nil, eng.cfg.BaseSpec, eng.baseProvisioner(), nil, nil,
			eng.startManagedFreshen, ensureBaseOpts{BeginBase: eng.beginManagedBase, Budget: eng.freshenBudget, Now: eng.now})
		out <- ensureOutcome{res, err}
	})
	return out
}

// freshening waits for the freshen of p's base to start in its VM and
// returns its base and command.
func (r *restartRig) freshening(p *pb.HostedProject) (baseID, cmdID string) {
	r.t.Helper()
	eventuallyTrue(r.t, "the base's freshen runs in its VM", func() bool {
		r.eng.mu.Lock()
		defer r.eng.mu.Unlock()
		for _, b := range r.eng.bases {
			if b.Project == p.Name && b.State == building {
				baseID = b.Id
			}
		}
		cmdID = r.guests.started(buildVMID(baseID))
		return baseID != "" && cmdID != ""
	})
	return baseID, cmdID
}

// buildCell is the cell base baseID's build record names.
func (r *restartRig) buildCell(baseID string) uint64 {
	r.t.Helper()
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	rec := r.eng.baseBuilds[baseID]
	if rec == nil {
		r.t.Fatalf("no build record of base %s", baseID)
	}
	return rec.GetCell().GetCell()
}

// wantBuilt waits for base baseID of p to be built and held, its every
// step baked, and checks that nothing of its build is left over: no
// record, no VM, no local copy of its cell, which stays in the bucket.
func (r *restartRig) wantBuilt(p *pb.HostedProject, baseID string, cell uint64) {
	t := r.t
	t.Helper()
	eventuallyTrue(t, "base "+baseID+" built and held", func() bool {
		held, _ := r.vmb.heldBases().get(p.Name)
		r.eng.mu.Lock()
		defer r.eng.mu.Unlock()
		b := r.eng.bases[baseID]
		return held != nil && held.BaseID == baseID && b != nil && b.State == warm
	})
	held, _ := r.vmb.heldBases().get(p.Name)
	r.eng.mu.Lock()
	b := proto.Clone(r.eng.bases[baseID]).(*pb.Base)
	records := len(r.eng.baseBuilds)
	cmd := proto.Clone(r.eng.commands[b.Command].cmd()).(*pb.Command)
	r.eng.mu.Unlock()
	if held.Ref.Cell != cell || held.Ref.Version == 0 || b.GetCladefsCell().GetCell() != cell {
		t.Fatalf("held %+v, base cell %+v; want cell %d, versioned", held.Ref, b.GetCladefsCell(), cell)
	}
	if want := []string{"build"}; !slices.Equal(b.Baked, want) {
		t.Fatalf("base %s baked %v, want %v: its freshen's output, read across the restart", baseID, b.Baked, want)
	}
	if cmd.State != succeeded {
		t.Fatalf("freshen %s state = %v, want SUCCEEDED", cmd.Id, cmd.State)
	}
	if records != 0 {
		t.Fatalf("%d base build records kept after the build ended, want none", records)
	}
	var stored int
	if err := r.eng.db.all(baseBuildRecordKind, func() proto.Message { return &pb.BaseBuildRecord{} }, func(proto.Message) { stored++ }); err != nil || stored != 0 {
		t.Fatalf("worker.db keeps %d base build records (err %v), want none", stored, err)
	}
	r.wantNoBuildVM(baseID)
	r.api.mu.Lock()
	defer r.api.mu.Unlock()
	if slices.Contains(r.api.deleted, cell) || !slices.Contains(r.api.dropped, cell) {
		t.Fatalf("build cell %d: deleted %v, dropped %v; want its local copy dropped and the cell kept", cell, r.api.deleted, r.api.dropped)
	}
}

func (r *restartRig) wantNoBuildVM(baseID string) {
	r.t.Helper()
	unit := "hotbed-vm-" + buildVMID(baseID)
	r.fl.mu.Lock()
	running := r.fl.running[unit]
	r.fl.mu.Unlock()
	if running || r.vmb.mgr.Get(buildVMID(baseID)) != nil {
		r.t.Fatalf("build VM of base %s runs on after its build ended", baseID)
	}
}

func stepProject() *pb.HostedProject {
	return &pb.HostedProject{
		Name:          "demo",
		ScratchEpoch:  1,
		SetupRevision: 1,
		Steps:         []*pb.Step{{Name: "build", Script: "true", Hash: "h-build"}},
	}
}

// wantStopping checks that the build the worker ran as it stopped was left
// for the next to carry on, not given up.
func wantStopping(t *testing.T, out <-chan ensureOutcome) {
	t.Helper()
	if o := <-out; !errors.Is(o.err, errWorkerStopping) {
		t.Fatalf("ensure as the worker stopped = %+v, %v; want errWorkerStopping", o.res, o.err)
	}
}

// A worker restart (an upgrade) while a base's freshen runs leaves the
// freshen running in its VM, and the new worker finishes the build: the
// base is built, from the freshen's whole log, and nothing of the build is
// left over (issue 58). The worker used to cancel the freshen and throw the
// build away.
func TestABaseBuildCarriesOnAcrossARestartWhileItsFreshenRuns(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	out := r.ensure(p)
	baseID, cmdID := r.freshening(p)
	cell := r.buildCell(baseID)
	r.guests.write(cmdID, "::hotbed:: step 1/1 build\n")

	r.restart()
	wantStopping(t, out)
	r.guests.write(cmdID, "::hotbed:: step-done build 1000\n")
	r.guests.end(cmdID, 0)
	r.wantBuilt(p, baseID, cell)
}

// A freshen that ends while the worker is down is finished by the worker
// that comes up.
func TestABaseBuildWhoseFreshenEndedWhileTheWorkerWasDownIsFinished(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	out := r.ensure(p)
	baseID, cmdID := r.freshening(p)
	cell := r.buildCell(baseID)

	r.stop()
	wantStopping(t, out)
	r.guests.write(cmdID, "::hotbed:: step 1/1 build\n::hotbed:: step-done build 1000\n")
	r.guests.end(cmdID, 0)
	r.start()
	r.wantBuilt(p, baseID, cell)
}

// A restart while a build versions its cell (its freshen done, its VM
// stopped) versions it again once the worker is back.
func TestABaseBuildRestartedWhileItVersionsItsCellVersionsItAgain(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	out := r.ensure(p)
	baseID, cmdID := r.freshening(p)
	cell := r.buildCell(baseID)
	versioning := make(chan struct{})
	var held atomic.Bool
	held.Store(true)
	r.api.mu.Lock()
	r.api.versionHook = func(ctx context.Context, req *cladefsdv1.MakeVersionRequest) error {
		if req.GetCell() != cell || !held.Load() {
			return nil
		}
		close(versioning)
		<-ctx.Done()
		return ctx.Err()
	}
	r.api.mu.Unlock()
	r.guests.write(cmdID, "::hotbed:: step 1/1 build\n::hotbed:: step-done build 1000\n")
	r.guests.end(cmdID, 0)
	<-versioning

	held.Store(false)
	r.restart()
	wantStopping(t, out)
	r.wantBuilt(p, baseID, cell)
}

// A restart once a build's cell is versioned and synced to the bucket
// finishes the build without versioning it again.
func TestABaseBuildRestartedOnceItsCellSyncedIsNotVersionedAgain(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	out := r.ensure(p)
	baseID, cmdID := r.freshening(p)
	cell := r.buildCell(baseID)
	dropping := make(chan struct{})
	var held atomic.Bool
	held.Store(true)
	r.api.mu.Lock()
	r.api.dropHook = func(ctx context.Context, req *cladefsdv1.DropCellRequest) error {
		if req.GetCell() != cell || !held.Load() {
			return nil
		}
		close(dropping)
		<-ctx.Done()
		return ctx.Err()
	}
	r.api.mu.Unlock()
	r.guests.write(cmdID, "::hotbed:: step 1/1 build\n::hotbed:: step-done build 1000\n")
	r.guests.end(cmdID, 0)
	<-dropping

	held.Store(false)
	r.restart()
	wantStopping(t, out)
	r.wantBuilt(p, baseID, cell)
	r.api.mu.Lock()
	defer r.api.mu.Unlock()
	if r.api.nextVersion != 1 {
		t.Fatalf("cell versioned %d times, want once", r.api.nextVersion)
	}
}

// A build whose VM did not outlive the restart (the host rebooted) is
// interrupted, not failed: its base unbuilt, its cell deleted, nothing of
// it left over; the next run builds the base again.
func TestABaseBuildWhoseVMDidNotOutliveTheRestartIsInterrupted(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	out := r.ensure(p)
	baseID, _ := r.freshening(p)
	cell := r.buildCell(baseID)

	r.stop()
	wantStopping(t, out)
	r.fl.mu.Lock()
	delete(r.fl.running, "hotbed-vm-"+buildVMID(baseID))
	r.fl.mu.Unlock()
	r.start()
	// The base as it went stale, from the worker's events: the collector
	// may delete the record of a stale base nothing uses as soon as it is.
	eventuallyTrue(t, "base "+baseID+" interrupted", func() bool {
		r.eng.mu.Lock()
		defer r.eng.mu.Unlock()
		return len(r.eng.baseBuilds) == 0 && r.baseChange(baseID, "stale") != nil
	})
	ch := r.baseChange(baseID, "stale")
	if ch.GetBase().GetBuiltAt() != 0 || !strings.Contains(ch.GetDetail(), "did not outlive the worker's restart") {
		t.Fatalf("base %s went stale as %+v, want unbuilt, its build VM gone", baseID, ch)
	}
	r.eng.mu.Lock()
	freshen := proto.Clone(r.eng.commands[ch.GetBase().GetCommand()].cmd()).(*pb.Command)
	r.eng.mu.Unlock()
	if freshen.State != cancelled {
		t.Fatalf("freshen %s = %v, want CANCELLED", freshen.Id, freshen.State)
	}
	r.wantNoBuildVM(baseID)
	eventuallyTrue(t, fmt.Sprintf("build cell %d deleted", cell), func() bool {
		r.api.mu.Lock()
		defer r.api.mu.Unlock()
		return slices.Contains(r.api.deleted, cell)
	})
	if held, _ := r.vmb.heldBases().get(p.Name); held != nil {
		t.Fatalf("held %+v after its build was interrupted, want none", held)
	}
}

// createVMWorkspace asks for VM workspace id of p, as a run does.
func (r *restartRig) createVMWorkspace(id string, p *pb.HostedProject, syncDir string) {
	r.t.Helper()
	if _, err := r.eng.CreateWorkspace(r.t.Context(), &pb.CreateWorkspaceRequest{
		Id: id, SessionId: "sess", Agent: "agent", Runtime: runtime.KindVM, Project: p, SyncDir: syncDir,
	}); err != nil {
		r.t.Fatalf("CreateWorkspace %s: %v", id, err)
	}
}

func (r *restartRig) workspace(id string) *pb.Workspace {
	r.t.Helper()
	ws, err := r.eng.Workspace(id)
	if err != nil {
		r.t.Fatalf("Workspace %s: %v", id, err)
	}
	return ws
}

// wantReady waits for workspace id to be ready, forked from base baseID,
// its preparation's record cleared.
func (r *restartRig) wantReady(id, baseID string) {
	t := r.t
	t.Helper()
	eventuallyTrue(t, "workspace "+id+" ready", func() bool {
		ws := r.workspace(id)
		if ws.State == pb.WorkspaceState_WORKSPACE_STATE_FAILED {
			t.Fatalf("workspace %s failed: %s", id, ws.Reason)
		}
		return ws.State == idle || ws.State == activeWS
	})
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	w := r.eng.workspaces[id]
	if w.ws().BaseId != baseID || w.rec.Prepare != nil || w.rec.PrepareHeads != nil {
		t.Fatalf("workspace %s from base %s, prepare %v heads %v; want base %s and its preparation's record cleared",
			id, w.ws().BaseId, w.rec.Prepare, w.rec.PrepareHeads, baseID)
	}
}

// A run waiting for its base to be built rides out a worker restart: its
// workspace prepares again once the worker is back, gets the base the build
// the restart left running makes, and the command queued in it runs. The
// worker used to fail the workspace ("interrupted by worker restart while
// preparing workspace").
func TestAWorkspaceWaitingForItsBaseRidesOutARestart(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	r.createVMWorkspace("ws1", p, "")
	baseID, freshen := r.freshening(p)
	cell := r.buildCell(baseID)
	cmd, err := r.eng.Exec(t.Context(), &pb.RunCommandRequest{WorkspaceId: "ws1", Args: []string{"make", "test"}, Kind: "test"})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	r.guests.write(freshen, "::hotbed:: step 1/1 build\n")
	if h := r.eng.restartHold(); !h.none() {
		t.Fatalf("restart hold while the base's freshen runs and ws1 waits for it = %+v, want none: all of it outlives the worker", h)
	}

	r.restart()
	if ws := r.workspace("ws1"); ws.State != preparing {
		t.Fatalf("workspace ws1 after the restart = %v (%s), want PREPARING", ws.State, ws.Reason)
	}
	r.guests.write(freshen, "::hotbed:: step-done build 1000\n")
	r.guests.end(freshen, 0)
	r.wantBuilt(p, baseID, cell)
	r.wantReady("ws1", baseID)

	var run string
	eventuallyTrue(t, "the command queued in ws1 runs", func() bool {
		run = r.guests.started("ws1")
		return run != ""
	})
	if run != cmd.Id {
		t.Fatalf("ws1 runs %s, want the command queued in it, %s", run, cmd.Id)
	}
	r.guests.end(run, 0)
	eventuallyTrue(t, "the command queued in ws1 succeeded", func() bool {
		c, ok := r.eng.Command(cmd.Id)
		return ok && c.State == succeeded
	})
}

// blockForks makes cladefsd's next fork wait for its caller to give up,
// and returns what closes when it starts.
func (r *restartRig) blockForks() <-chan struct{} {
	started := make(chan struct{})
	var hold atomic.Bool
	hold.Store(true)
	r.api.mu.Lock()
	r.api.forkHook = func(ctx context.Context, _ *cladefsdv1.ForkCellRequest) error {
		if !hold.CompareAndSwap(true, false) {
			return nil
		}
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	r.api.mu.Unlock()
	return started
}

// A workspace the worker stopped while it forked prepares again, from the
// start, once the worker is back.
func TestAWorkspaceRestartedWhileItForksPreparesAgain(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	forking := r.blockForks()
	if _, err := r.eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{
		Id: "ws2", SessionId: "sess", Agent: "agent", Runtime: runtime.KindVM, Project: &pb.HostedProject{Name: "plain"}, Fresh: true,
	}); err != nil {
		t.Fatalf("CreateWorkspace ws2: %v", err)
	}
	<-forking

	r.restart()
	r.wantReady("ws2", "baseimage-"+r.vmb.baseKeyFor(r.eng.cfg.BaseSpec))
}

// A run whose base build the worker stopped while it prepared (forking
// what it builds on), which does not outlive the worker, gets its base
// built again once the worker is back: the build is marked unbuilt, not
// failed, and the workspace prepares again.
func TestAWorkspaceWhoseBaseWasPreparingGetsItBuiltAfterARestart(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	forking := r.blockForks()
	p := stepProject()
	r.createVMWorkspace("ws4", p, "")
	<-forking

	r.restart()
	baseID, freshen := r.freshening(p)
	cell := r.buildCell(baseID)
	r.guests.write(freshen, "::hotbed:: step 1/1 build\n::hotbed:: step-done build 1000\n")
	r.guests.end(freshen, 0)
	r.wantBuilt(p, baseID, cell)
	r.wantReady("ws4", baseID)
}

type restartGitAuthClient struct {
	mu     sync.Mutex
	minted int
	user   string
	token  string
}

func (c *restartGitAuthClient) MintGitToken(_ context.Context, _ *pb.MintGitTokenRequest) (*pb.GitToken, error) {
	c.mu.Lock()
	c.minted++
	u, tok := c.user, c.token
	c.mu.Unlock()
	return &pb.GitToken{Username: u, Token: tok}, nil
}

func (c *restartGitAuthClient) ListGitCredentials(_ context.Context, _ *pb.ListGitCredentialsRequest) (*pb.ListGitCredentialsResponse, error) {
	return &pb.ListGitCredentialsResponse{}, nil
}

func (c *restartGitAuthClient) ProxyGitHubAPI(_ context.Context, _ *pb.ProxyGitHubAPIRequest) (*pb.ProxyGitHubAPIResponse, error) {
	return &pb.ProxyGitHubAPIResponse{}, nil
}

// board 15083: a workspace prepare resumed across a worker restart must see an
// initialized gitAuth helper (and VM git-auth socket), so git ls-remote on a
// private config repo (e.g. semistrict/.hotbed) authenticates instead of
// failing with "could not read Username ... terminal prompts disabled" or
// racing on Engine.gitAuth.
func TestResumedPrepareStartsGitAuthBeforeResuming(t *testing.T) {
	t.Parallel()
	src := initTestOriginRepo(t)
	bare := filepath.Join(t.TempDir(), "config.git")
	if out, err := exec.Command("git", "clone", "--bare", "--quiet", src, bare).CombinedOutput(); err != nil {
		t.Fatalf("git clone --bare: %v: %s", err, out)
	}
	const wantUser, wantPass = "x-access-token", "secret-config-tok"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != wantUser || p != wantPass {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/semistrict/.hotbed/info/refs" && r.URL.Query().Get("service") == "git-upload-pack" {
			cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", "--advertise-refs", bare)
			out, err := cmd.Output()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			hdr := "# service=git-upload-pack\n"
			fmt.Fprintf(w, "%04x%s0000", len(hdr)+4, hdr)
			_, _ = w.Write(out)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/semistrict/.hotbed/git-upload-pack" {
			cmd := exec.CommandContext(r.Context(), "git", "upload-pack", "--stateless-rpc", bare)
			cmd.Stdin = r.Body
			cmd.Stdout = w
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_ = cmd.Run()
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)

	auth := &restartGitAuthClient{user: wantUser, token: wantPass}
	runDir, err := os.MkdirTemp("/tmp", "hb-vmrun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	r := &restartRig{
		t: t, api: newStrictVMCladefsClient(), fl: newFakeVMLauncher(), guests: newGuestTable(),
		dir: t.TempDir(), workerDir: t.TempDir(), runDir: runDir, dialer: startFakeGuestdDialer(t),
		gitAuth: auth,
	}
	r.start()
	t.Cleanup(r.stop)

	forking := r.blockForks()
	p := &pb.HostedProject{
		Name:       "cladefs",
		ConfigRepo: &pb.Repo{Id: ".hotbed", Url: ts.URL + "/semistrict/.hotbed"},
		Steps:      []*pb.Step{{Name: "build", Script: "true", Hash: "h1"}},
	}
	r.createVMWorkspace("ws-auth", p, "")
	<-forking

	// Reset auth counter and restart: startResumedPrepares must authenticate
	// against the private config repo using the restarted engine's gitAuth.
	auth.mu.Lock()
	auth.minted = 0
	auth.mu.Unlock()

	r.restart()
	baseID, freshen := r.freshening(p)
	cell := r.buildCell(baseID)
	r.guests.write(freshen, "::hotbed:: step 1/1 build\n::hotbed:: step-done build 1000\n")
	r.guests.end(freshen, 0)
	r.wantBuilt(p, baseID, cell)
	r.wantReady("ws-auth", baseID)

	auth.mu.Lock()
	minted := auth.minted
	auth.mu.Unlock()
	if minted == 0 {
		t.Fatal("expected resumed workspace prepare to mint git auth token for private config repo")
	}
}

// A base build still preparing (forking what it builds on) does not
// outlive the worker: a restart waits for it.
func TestARestartWaitsForABaseBuildPreparing(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	forking := make(chan struct{})
	release := make(chan struct{})
	r.api.mu.Lock()
	r.api.forkHook = func(context.Context, *cladefsdv1.ForkCellRequest) error {
		close(forking)
		<-release
		return nil
	}
	r.api.mu.Unlock()
	p := stepProject()
	r.createVMWorkspace("ws3", p, "")
	<-forking
	if h := r.eng.restartHold(); h.bases != 1 || h.forks != 0 {
		t.Fatalf("restart hold while ws3's base forks what it builds on = %+v, want the base alone", h)
	}
	r.api.mu.Lock()
	r.api.forkHook = nil
	r.api.mu.Unlock()
	close(release)
	r.freshening(p)
	eventuallyTrue(t, "nothing holds a restart once the base's freshen runs", func() bool { return r.eng.restartHold().none() })
}

// baseChange is the last event saying base id went what; nil for none.
func (r *restartRig) baseChange(id, what string) *pb.BaseChange {
	r.t.Helper()
	evs, err := r.eng.db.events(0, 100000)
	if err != nil {
		r.t.Fatalf("read events: %v", err)
	}
	var last *pb.BaseChange
	for _, ev := range evs {
		if bc := ev.GetBase(); bc.GetBase().GetId() == id && bc.GetWhat() == what {
			last = bc
		}
	}
	return last
}

// A request for a project's base that takes the project's lock after the
// worker began stopping plans nothing: the lock's holder let it go to leave
// its build for the next worker, and a build of the same base would take
// that build's record over, so the next worker would drop it.
func TestAWaiterForAProjectsLockAsTheWorkerStopsPlansNothing(t *testing.T) {
	t.Parallel()
	var h heldBases
	p := stepProject()
	ctx, stop := context.WithCancelCause(context.Background())
	built := make(chan struct{}, 1)
	lock := h.lock(p.Name)
	lock.Lock()
	out := make(chan error, 1)
	go func() {
		_, err := h.ensure(ctx, baseRequest{
			project: p, runtime: runtime.KindVM, recipe: "r1", baseID: "demo-vm-r1",
			build: func(context.Context, basePlan) (builtBase, error) {
				built <- struct{}{}
				return builtBase{}, nil
			},
		})
		out <- err
	}()
	stop(errWorkerStopping)
	lock.Unlock()
	if err := <-out; !errors.Is(err, errWorkerStopping) {
		t.Fatalf("ensure that took the lock as the worker stopped = %v, want errWorkerStopping", err)
	}
	select {
	case <-built:
		t.Fatal("ensure that took the lock as the worker stopped built the base")
	default:
	}
}

// Canceling a workspace's context while it waits for another workspace's
// in-flight base build must unblock ensure immediately without waiting for the
// lock holder to finish (otherwise ReleaseWorkspace times out).
func TestEnsureCancelsWhileWaitingForProjectLock(t *testing.T) {
	t.Parallel()
	var h heldBases
	p := stepProject()
	ctx, cancel := context.WithCancel(context.Background())
	lock := h.lock(p.Name)
	lock.Lock()
	defer lock.Unlock()

	out := make(chan error, 1)
	go func() {
		_, err := h.ensure(ctx, baseRequest{
			project: p, runtime: runtime.KindVM, recipe: "r1", baseID: "demo-vm-r1",
			build: func(context.Context, basePlan) (builtBase, error) {
				t.Error("canceled waiter unexpectedly entered build")
				return builtBase{}, nil
			},
		})
		out <- err
	}()

	cancel()
	select {
	case err := <-out:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ensure err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ensure blocked on project lock after context cancellation")
	}
}

// Releasing a second workspace that is queued behind another workspace's
// in-flight base freshen must succeed immediately instead of timing out.
func TestReleaseWorkspaceCancelsWaiterBehindBaseBuild(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ release, keep string }{{"wsb", "wsa"}, {"wsa", "wsb"}} {
		t.Run("release-"+tc.release, func(t *testing.T) {
			r := newRestartRig(t)
			p := stepProject()
			r.createVMWorkspace("wsa", p, "")
			baseID, freshen := r.freshening(p)
			cell := r.buildCell(baseID)
			r.createVMWorkspace("wsb", p, "")

			// While wsb waits on the project base lock, it must immediately link to
			// wsa's in-flight baseID so WatchWorkspace/Cockpit shows live freshen
			// progress rather than a static "preparing Firecracker VM base" (board 16730).
			eventuallyTrue(t, "wsb linked to in-flight base "+baseID, func() bool {
				wsb := r.workspace("wsb")
				return wsb.GetBaseId() == baseID && strings.Contains(wsb.GetReason(), baseID)
			})

			relCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := r.eng.ReleaseWorkspace(relCtx, tc.release); err != nil {
				t.Fatalf("ReleaseWorkspace(%s) during shared build = %v, want nil", tc.release, err)
			}

			// The remaining workspace must use the original command and cell,
			// even when the workspace that started the build leaves (#18017).
			r.guests.write(freshen, "::hotbed:: step 1/1 build\n::hotbed:: step-done build 1000\n")
			r.guests.end(freshen, 0)
			r.wantBuilt(p, baseID, cell)
			r.wantReady(tc.keep, baseID)
		})
	}
}

// Two runs waiting for the same base both ride out a restart: the second
// waits for the build the first's restart left running.
func TestTwoWorkspacesWaitingForOneBaseRideOutARestart(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	r.createVMWorkspace("wsa", p, "")
	baseID, freshen := r.freshening(p)
	cell := r.buildCell(baseID)
	r.createVMWorkspace("wsb", p, "")

	r.restart()
	r.guests.write(freshen, "::hotbed:: step 1/1 build\n::hotbed:: step-done build 1000\n")
	r.guests.end(freshen, 0)
	r.wantBuilt(p, baseID, cell)
	r.wantReady("wsa", baseID)
	r.wantReady("wsb", baseID)
}

// Regression test for #17899: once shutdown begins (e.closing or a cancelled
// context), neither beginManagedBase nor buildProjectBase may overwrite an
// in-flight building base record, otherwise the restarted worker drops the
// resumable build and reaps its live build VM as an orphan.
func TestShutdownNeverClobbersLiveBaseBuildRecord(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	r.createVMWorkspace("wsa", p, "")
	baseID, freshen := r.freshening(p)

	// 1. Calling buildProjectBase with an already-stopping context must return
	// errWorkerStopping before calling beginManagedBase.
	stopCtx, stopCancel := context.WithCancelCause(context.Background())
	stopCancel(errWorkerStopping)
	beginCalled := false
	_, err := r.vmb.buildProjectBase(
		stopCtx, p, map[string]string{}, baseimage.Spec{}, nil, r.vmb.baseKeyFor(baseimage.Spec{}),
		nil, nil,
		func(spec managedFreshenSpec) *preparingBase {
			beginCalled = true
			return r.eng.beginManagedBase(spec)
		},
		basePlan{baseID: baseID, recipe: "r1", required: true},
	)
	if !errors.Is(err, errWorkerStopping) {
		t.Fatalf("buildProjectBase(stopping ctx) err = %v, want errWorkerStopping", err)
	}
	if beginCalled {
		t.Fatal("buildProjectBase called beginManagedBase despite already-cancelled context")
	}

	// 2. beginManagedBase itself must refuse to clobber e.bases[baseID] once
	// Engine.Close has marked e.closing.
	r.eng.mu.Lock()
	r.eng.closing = true
	r.eng.mu.Unlock()
	if prep := r.eng.beginManagedBase(managedFreshenSpec{
		Project: p, BaseID: baseID, Recipe: "r1", Runtime: runtime.KindVM,
	}); prep != nil {
		t.Fatalf("beginManagedBase while e.closing = %+v, want nil", prep)
	}
	r.eng.mu.Lock()
	b := r.eng.bases[baseID]
	r.eng.closing = false
	r.eng.mu.Unlock()
	if b == nil || b.State != building || b.Command != freshen {
		t.Fatalf("live base record after closing beginManagedBase = %+v, want building with command %s", b, freshen)
	}

	// 3. ctxLock.tryLockContext must refuse an already-cancelled context and
	// leave the lock unlocked.
	var l ctxLock
	if locked, lerr := l.tryLockContext(stopCtx); locked || !errors.Is(lerr, errWorkerStopping) {
		t.Fatalf("tryLockContext(stopping ctx) = (%v, %v), want (false, errWorkerStopping)", locked, lerr)
	}
	if locked, lerr := l.tryLockContext(context.Background()); !locked || lerr != nil {
		t.Fatalf("tryLockContext(live ctx) after cancelled attempt = (%v, %v), want (true, nil)", locked, lerr)
	}
	l.Unlock()
}

// A resumed build the project does not need (optional) is a background
// freshen still: a build the project needs cancels it, as before the
// restart, rather than wait behind it.
func TestAResumedOptionalBuildIsCancelledByARequiredOne(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	ctx, done := e.resumedBuildContext(t.Context(), "demo", &pb.BaseBuildRecord{BaseId: "demo-vm-1", Required: false})
	defer done()
	e.cancelBgFreshen("demo")
	if ctx.Err() == nil {
		t.Fatal("a required build did not cancel the resumed optional one")
	}
	required, doneRequired := e.resumedBuildContext(t.Context(), "demo", &pb.BaseBuildRecord{BaseId: "demo-vm-2", Required: true})
	defer doneRequired()
	e.cancelBgFreshen("demo")
	if required.Err() != nil {
		t.Fatal("cancelBgFreshen cancelled a resumed build the project needs")
	}
}

// A build VM that Reconnect could not adopt, which may still run on the
// build's cell, keeps the cell from being deleted when the build is given
// up.
func TestAnUnadoptedBuildVMThatMayRunKeepsItsCell(t *testing.T) {
	t.Parallel()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)
	api.cells[42] = true
	fl.running["hotbed-vm-base-demo-vm-1"] = true
	cell, running, err := b.reopenBaseBuild(t.Context(), &pb.BaseBuildRecord{
		BaseId: "demo-vm-1", VmId: "base-demo-vm-1", Cell: &pb.CladefsCell{Tenant: 0, Cell: 42},
	})
	if err != nil || running {
		t.Fatalf("reopenBaseBuild = running %v, %v; want not running (not adopted), no error", running, err)
	}
	cell.discard(t.Context())
	api.mu.Lock()
	defer api.mu.Unlock()
	if slices.Contains(api.deleted, 42) || !api.cells[42] {
		t.Fatalf("discard deleted cell 42 (deleted %v) while an unadopted VM may run on it", api.deleted)
	}
}

// Regression test: when a peer publishes a SharedBase with the EXACT same
// baseID as a local build currently running on this node (identical recipe),
// adoptPeerBases must look up and cancel the duplicate freshen command BEFORE
// recordWarmCladefsBaseLocked overwrites e.bases[baseID] to warm (clearing
// Command). Otherwise the duplicate build keeps running and burning RAM/CPU
// until a restart reaps its VM and records a false "systemd unit disappeared"
// failure.
func TestAdoptPeerBaseWithSameBaseIDCancelsDuplicateFreshen(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	r.createVMWorkspace("wsa", p, "")
	baseID, freshen := r.freshening(p)

	r.eng.mu.Lock()
	b := r.eng.bases[baseID]
	recipe := b.GetRecipe()
	r.eng.mu.Unlock()

	// Seed the peer-published cell in the fake cladefs server so the waiting
	// workspace can fork from it immediately after adoption.
	const peerCell uint64 = 999
	r.api.mu.Lock()
	r.api.cells[peerCell] = true
	r.api.mu.Unlock()

	r.eng.adoptPeerBases(r.vmb, []*pb.SharedBase{{
		Cell: &pb.CladefsCell{
			Tenant:  0,
			Cell:    peerCell,
			Version: 7,
			Project: p.Name,
			Runtime: runtime.KindVM,
			BaseId:  baseID,
			Recipe:  recipe,
		},
		BaseKey: r.vmb.baseKeyFor(baseimage.Spec{}),
	}})

	// 1. The duplicate local freshen command MUST be cancelled (not left running).
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.eng.mu.Lock()
		c := r.eng.commands[freshen]
		done := c != nil && c.cmd().State == cancelled
		r.eng.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("duplicate freshen %s was not cancelled after adopting same-ID peer base", freshen)
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.eng.mu.Lock()
	reason := r.eng.commands[freshen].cmd().Reason
	warmBase := r.eng.bases[baseID]
	r.eng.mu.Unlock()
	if !strings.Contains(reason, "adopted base "+baseID) {
		t.Fatalf("cancelled freshen reason = %q, want mention of adopted base %s", reason, baseID)
	}
	if warmBase == nil || warmBase.State != warm || warmBase.GetCladefsCell().GetCell() != peerCell {
		t.Fatalf("base %s = %+v, want warm with peer cell %d", baseID, warmBase, peerCell)
	}

	// 2. The waiting workspace finishes preparing on the adopted peer base.
	r.wantReady("wsa", baseID)
}

// Regression test: when a peer base is adopted while a local build is still in
// preparation (before startManagedFreshen queues its command), its buildCtx is
// cancelled immediately and startManagedFreshen refuses to overwrite the
// adopted warm base back to building.
func TestAdoptPeerBaseDuringPrepCancelsBeforeQueueingFreshen(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	const (
		baseID  = "demo-vm-prep1234"
		recipe  = "prep1234deadbeef"
		baseKey = "img-prep"
	)

	inPrep := make(chan struct{})
	releasePrep := make(chan struct{})
	var buildCtxErr error
	var startErr error

	resCh := make(chan ensureBaseResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := r.vmb.heldBases().ensure(t.Context(), baseRequest{
			project: p,
			runtime: runtime.KindVM,
			tenant:  0,
			baseKey: baseKey,
			recipe:  recipe,
			baseID:  baseID,
			opts:    ensureBaseOpts{Budget: r.eng.freshenBudget},
			build: func(ctx context.Context, plan basePlan) (builtBase, error) {
				prep := r.eng.beginManagedBase(managedFreshenSpec{
					Project: p, BaseID: baseID, Recipe: recipe, Runtime: runtime.KindVM,
				})
				close(inPrep)
				<-ctx.Done()
				buildCtxErr = context.Cause(ctx)
				// Even if a caller races into startManagedFreshen after adoption,
				// it must reject the cancelled ctx and leave e.bases[baseID] warm.
				_, startErr = r.eng.startManagedFreshen(ctx, managedFreshenSpec{
					Project: p, BaseID: baseID, CommandID: prep.commandID(), Recipe: recipe, Runtime: runtime.KindVM,
				})
				close(releasePrep)
				prep.interrupt(buildCtxErr.Error())
				return builtBase{}, buildCtxErr
			},
		})
		resCh <- res
		errCh <- err
	}()

	<-inPrep
	r.eng.adoptPeerBases(r.vmb, []*pb.SharedBase{{
		Cell: &pb.CladefsCell{
			Tenant:  0,
			Cell:    888,
			Version: 3,
			Project: p.Name,
			Runtime: runtime.KindVM,
			BaseId:  baseID,
			Recipe:  recipe,
		},
		BaseKey: baseKey,
	}})

	<-releasePrep
	if !errors.Is(buildCtxErr, errPeerBaseAdopted) {
		t.Fatalf("buildCtx cause = %v, want errPeerBaseAdopted", buildCtxErr)
	}
	if !errors.Is(startErr, errPeerBaseAdopted) {
		t.Fatalf("startManagedFreshen(adopted ctx) err = %v, want errPeerBaseAdopted", startErr)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("ensure after prep adoption err = %v, want nil", err)
	}
	if res := <-resCh; res.Base == nil || res.Base.Ref.Cell != 888 {
		t.Fatalf("ensure Base = %+v, want adopted cell 888", res.Base)
	}
	r.eng.mu.Lock()
	b := r.eng.bases[baseID]
	r.eng.mu.Unlock()
	if b == nil || b.State != warm || b.GetCladefsCell().GetCell() != 888 {
		t.Fatalf("e.bases[%s] = %+v, want warm with peer cell 888", baseID, b)
	}
}

// Regression test: if a worker restarts after e.bases[id] has already become
// warm (e.g. superseded by an adopted peer base) while e.baseBuilds[id] and
// its freshen command are still persisted as live, reconcileLoaded must cancel
// the live command cleanly rather than forget the build record and let
// sweepOrphans reap the VM into a false "systemd unit disappeared" failure.
func TestReconcileLoadedCancelsSupersededBaseBuildCommand(t *testing.T) {
	t.Parallel()
	r := newRestartRig(t)
	p := stepProject()
	r.createVMWorkspace("wsa", p, "")
	baseID, freshen := r.freshening(p)

	// Simulate the restart window: peer base marked e.bases[baseID] warm in
	// worker.db while e.baseBuilds[baseID] and the live freshen command remain.
	r.eng.recordWarmCladefsBase(p, &projectBase{
		Ref:    cladefs.CellRef{Tenant: 0, Cell: 777, Version: 2},
		BaseID: baseID,
		Recipe: "peer-recipe",
	}, "amd64")

	r.restart()

	r.eng.mu.Lock()
	c := r.eng.commands[freshen]
	_, hasBuildRec := r.eng.baseBuilds[baseID]
	b := r.eng.bases[baseID]
	r.eng.mu.Unlock()

	if hasBuildRec {
		t.Fatalf("baseBuilds[%s] still present after restart, want forgotten", baseID)
	}
	if c == nil || c.cmd().State != cancelled {
		t.Fatalf("superseded freshen command = %+v, want cancelled", c)
	}
	if !strings.Contains(c.cmd().Reason, "superseded before worker restart") {
		t.Fatalf("superseded freshen reason = %q, want 'superseded before worker restart'", c.cmd().Reason)
	}
	if b == nil || b.State != warm || b.GetCladefsCell().GetCell() != 777 {
		t.Fatalf("base %s after restart = %+v, want warm cell 777", baseID, b)
	}
}
