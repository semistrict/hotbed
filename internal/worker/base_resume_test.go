package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/protobuf/proto"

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
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir:     r.dir,
		NodeID:  "node-1",
		Host:    "node-1",
		Store:   &fake.Store{Root: filepath.Join(r.dir, "volumes")},
		Units:   &fake.Units{},
		System:  fake.NewSystem(),
		VM:      r.vmb,
		Runtime: &guestRuntime{WorkspaceRuntime: r.vmb.Runtime(), g: r.guests},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	r.eng = eng
	r.vmb.imagesMu.Lock()
	r.vmb.baseImages[r.vmb.baseKeyFor(eng.cfg.BaseSpec)] = cladefs.CellRef{Tenant: r.vmb.tenantID(), Cell: 5, Version: 1}
	r.vmb.imagesMu.Unlock()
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
	var b *pb.Base
	eventuallyTrue(t, "base "+baseID+" interrupted", func() bool {
		evs, err := r.eng.Events(0, 10000)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			if c := ev.GetBase(); c.GetWhat() == "stale" && c.GetBase().GetId() == baseID {
				b = c.GetBase()
			}
		}
		r.eng.mu.Lock()
		defer r.eng.mu.Unlock()
		return b != nil && len(r.eng.baseBuilds) == 0
	})
	r.eng.mu.Lock()
	state := r.eng.commands[b.Command].cmd().State
	r.eng.mu.Unlock()
	if b.GetBuiltAt() != 0 || !strings.Contains(b.FailureReason, "did not outlive the worker's restart") || state != cancelled {
		t.Fatalf("base %s = (built at %d, %q), freshen %v; want unbuilt, its VM gone, its freshen cancelled", baseID, b.GetBuiltAt(), b.FailureReason, state)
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
