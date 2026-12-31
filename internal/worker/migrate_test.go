package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/settle"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

// The hosts of newMigrationEngines.
const (
	testMoveSource = 11
	testMoveDest   = 12
)

var testMoveTarget = &pb.MigrationTarget{CladefsIncarnation: testMoveDest, FencingToken: 100}

// suspendingLauncher is a fakeVMLauncher whose VMs can be suspended.
type suspendingLauncher struct {
	*fakeVMLauncher
	mu         sync.Mutex
	saves      int
	suspendErr error
	resumeErr  error
	resumed    []vm.ResumeSpec
}

func (l *suspendingLauncher) CanSuspend(vm.Config) bool { return true }

func (l *suspendingLauncher) SaveMemory(context.Context, vm.Machine) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.saves++
	return nil
}

func (l *suspendingLauncher) Suspend(context.Context, vm.Machine) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return []byte("the CPUs"), l.suspendErr
}

func (l *suspendingLauncher) Unsuspend(context.Context, vm.Machine) error { return nil }

func (l *suspendingLauncher) Resume(_ context.Context, m vm.Machine, spec vm.ResumeSpec, _ vm.Config) (vm.Booted, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.resumeErr != nil {
		return vm.Booted{}, l.resumeErr
	}
	l.resumed = append(l.resumed, spec)
	l.fakeVMLauncher.mu.Lock()
	l.running[m.Unit] = true
	l.fakeVMLauncher.mu.Unlock()
	return vm.Booted{
		VsockUDS:    filepath.Join(m.Dir, "vsock.sock"),
		MemoryCell:  spec.MemoryCell,
		VCPUs:       spec.VCPUs,
		MemMiB:      spec.MemMiB,
		CPUTemplate: spec.CPUTemplate,
	}, nil
}

// The progress bridge appends its port to VsockUDS. An empty path makes
// parallel fixtures bind the same socket in the package working directory.
func TestMigrationResumeVsockPaths(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"source", "destination"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			l := &suspendingLauncher{fakeVMLauncher: newFakeVMLauncher()}
			m := vm.Machine{ID: "ws", Unit: "hotbed-vm-ws", Dir: shortTempDir(t)}
			b, err := l.Resume(t.Context(), m, vm.ResumeSpec{}, vm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(m.Dir, "vsock.sock"); b.VsockUDS != want {
				t.Fatalf("resumed vsock path %q, want %q", b.VsockUDS, want)
			}
		})
	}
}

func (l *suspendingLauncher) failResume(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.resumeErr = err
}

func (l *suspendingLauncher) resumes() []vm.ResumeSpec {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.resumed)
}

// moveNode is one of two nodes that share a cladefs bucket.
type moveNode struct {
	*Engine
	vmb  *VMBackend
	vms  *suspendingLauncher
	dirs [3]string // the worker's, the backend's and its VMs'
	dial func(string) guestd.DialFunc
	inc  uint64
}

func newMoveNode(t *testing.T, capi *strictVMCladefsClient, inc uint64) *moveNode {
	t.Helper()
	n := &moveNode{inc: inc, vms: &suspendingLauncher{fakeVMLauncher: newFakeVMLauncher()}, dial: startFakeGuestdDialer(t)}
	n.dirs = [3]string{t.TempDir(), t.TempDir(), shortTempDir(t)}
	n.open(t, capi)
	return n
}

// open starts the node's worker, again if it was closed: its VMs ran on.
func (n *moveNode) open(t *testing.T, capi *strictVMCladefsClient) {
	t.Helper()
	n.vmb = newTestVMBackendAt(t, capi, n.vms, n.dirs[1], n.dirs[2], n.dial)
	n.vmb.link.restarted(n.inc)
	n.vmb.imagesMu.Lock()
	n.vmb.baseImages[n.vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	n.vmb.imagesMu.Unlock()
	units := &fake.Units{}
	t.Cleanup(units.Close)
	var err error
	n.Engine, err = NewEngine(t.Context(), EngineConfig{
		Dir: n.dirs[0], NodeID: fmt.Sprint("n-", n.inc), Host: fmt.Sprint("host-", n.inc), ControllerNodeID: "ctrl-1",
		Store: &fake.Store{Root: t.TempDir()}, VM: n.vmb, Units: units, System: fake.NewSystem(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
}

// newMigrationEngines are the workers on two nodes a workspace moves between,
// with the source's VM backend and the cladefs server both share.
func newMigrationEngines(t *testing.T) (srcEng, dstEng *Engine, srcVMB *VMBackend, capi *strictVMCladefsClient) {
	t.Helper()
	capi = newStrictVMCladefsClient()
	src, dst := newMoveNode(t, capi, testMoveSource), newMoveNode(t, capi, testMoveDest)
	return src.Engine, dst.Engine, src.vmb, capi
}

// idleWorkspace makes scratch workspace id on eng, and waits until it is ready:
// on a busy machine creating it answers before then.
func idleWorkspace(t *testing.T, eng *Engine, id string) {
	t.Helper()
	if _, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{
		Id: id, SessionId: "s-mig", Agent: "agent-1", Project: &pb.HostedProject{Name: "scratch"},
	}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	eventuallyTrue(t, "workspace "+id+" to be idle", func() bool {
		ws, err := eng.Workspace(id)
		if err != nil {
			t.Fatal(err)
		}
		return ws.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
}

// Boot is fakeVMLauncher's, with the VM's memory in a cell, as a VMM that can
// suspend it has it.
func (l *suspendingLauncher) Boot(ctx context.Context, m vm.Machine, spec vm.LaunchSpec, cfg vm.Config) (vm.Booted, error) {
	b, err := l.fakeVMLauncher.Boot(ctx, m, spec, cfg)
	b.MemoryCell = testMemoryCell
	return b, err
}

// memoryCell holds the memory of the VMs that suspendingLauncher boots.
const memoryCell = 7000

var testMemoryCell = cladefs.FormatCellID(1, memoryCell)

// live makes workspace ws on n, with command id running in its VM.
func (n *moveNode) live(t *testing.T, ws, id string) {
	t.Helper()
	idleWorkspace(t, n.Engine, ws)
	if _, err := n.vmb.EnsureVM(t.Context(), ws, unit.VMBoot{}); err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.workspaces[ws].vmUsed = true
	n.workspaces[ws].vmBoot = unit.VMBoot{MemMiB: 3000}
	c := &command{rec: &pb.CommandRecord{Command: &pb.Command{
		Id: id, WorkspaceId: ws, SessionId: "s-mig", State: running, Runtime: "vm", Tty: true, Filter: &pb.OutputFilter{Grep: []string{"FAIL"}, Tail: 5},
	}}}
	n.commands[id] = c
	n.saveCommand(c, change{what: "started"})
}

// has reports whether ws, and command id in it, go on on n.
func (n *moveNode) has(ws, id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	w, c := n.workspaces[ws], n.commands[id]
	return w != nil && !w.migrating && w.rec.Move == nil && w.rec.Suspended == nil && c != nil && c.cmd().State == running &&
		n.vmb.Manager().Get(ws) != nil
}

// knows reports whether n has a record of ws or of command id.
func (n *moveNode) knows(ws, id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.workspaces[ws] != nil || n.commands[id] != nil
}

// move takes the steps of a move of ws from one node to another as the
// controller does (migrateWorkspace in migration.ts), after which it is on to
// if moved. An error is the step's that had it stay.
func move(ctx context.Context, from, to *moveNode, ws string) (moved bool, err error) {
	target := &pb.MigrationTarget{CladefsIncarnation: to.inc, FencingToken: 100 * to.inc}
	stay := func(err error) (bool, error) {
		res, aerr := from.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: ws})
		return res.GetMoved(), errors.Join(err, aerr)
	}
	if _, err := from.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{WorkspaceId: ws}); err != nil {
		return false, err
	}
	cells, err := from.AllowWorkspacePreCopy(ctx, &pb.AllowWorkspacePreCopyRequest{WorkspaceId: ws, Target: target})
	if err != nil {
		return stay(err)
	}
	if _, err := to.PreCopyWorkspace(ctx, &pb.PreCopyWorkspaceRequest{Cells: cells.Cells, SourcePeerAddr: "source:1"}); err != nil {
		return stay(err)
	}
	for {
		var res *pb.ImportWorkspaceMigrationResponse
		froze, err := from.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{WorkspaceId: ws, Target: target})
		if err == nil {
			res, err = to.ImportWorkspaceMigration(ctx, &pb.ImportWorkspaceMigrationRequest{Payload: froze.Payload, SourcePeerAddr: "source:1"})
		}
		if err != nil {
			if moved, err := stay(err); !moved {
				return false, err
			}
			continue // it can only go on there
		}
		if _, err := from.FinalizeWorkspaceMigration(ctx, &pb.FinalizeWorkspaceMigrationRequest{WorkspaceId: ws}); err != nil {
			return true, err
		}
		if res.ResumeError != "" {
			return true, errors.New(res.ResumeError)
		}
		return true, nil
	}
}

func cellID(t *testing.T, n *moveNode, ws string) uint64 {
	t.Helper()
	ref, _, ok := n.vmb.WorkspaceCell(ws)
	if !ok {
		t.Fatalf("%s has no cell", ws)
	}
	return ref.Cell
}

// A workspace moves with its VM and what runs in it, and back.
func TestRunningWorkspaceMoves(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	src, dst := newMoveNode(t, capi, testMoveSource), newMoveNode(t, capi, testMoveDest)
	const ws, cmd = "ws-live", "c-live"
	src.live(t, ws, cmd)
	disk := cellID(t, src, ws)
	origin := clone(src.workspaces[ws].ws().CladefsCell.ForkedFrom)
	if origin.GetCell() == 0 {
		t.Fatal("the workspace has no origin")
	}

	for i, hop := range [][2]*moveNode{{src, dst}, {dst, src}} {
		from, to := hop[0], hop[1]
		if moved, err := move(ctx, from, to, ws); err != nil || !moved {
			t.Fatalf("move %d: moved %v, %v", i, moved, err)
		}
		if !to.has(ws, cmd) {
			t.Fatalf("move %d: it does not go on where it moved to", i)
		}
		if from.knows(ws, cmd) || from.vmb.Manager().Get(ws) != nil {
			t.Errorf("move %d: the node it left has it still", i)
		}
		got := to.vms.resumes()
		if len(got) != 1 || got[0].MemoryCell != testMemoryCell || got[0].CellHostPath != cladefs.FormatCellID(1, disk) || string(got[0].State) != "the CPUs" {
			t.Errorf("move %d: resumed %+v", i, got)
		}
		w := to.workspaces[ws]
		if c := w.ws().CladefsCell; c.Cell != disk || c.FencingToken != 0 || !proto.Equal(c.ForkedFrom, origin) || w.rec.CaptureBase {
			t.Errorf("move %d: its disk is now %v (capture %v), want its ephemeral cell %d forked from %v", i, c, w.rec.CaptureBase, disk, origin)
		}
		if !w.vmUsed || w.vmBoot.MemMiB != 3000 || w.ws().NodeId != to.cfg.NodeID {
			t.Errorf("move %d: used %v, boot %+v, node %s", i, w.vmUsed, w.vmBoot, w.ws().NodeId)
		}
		// Queries read these from beside the log once the engine forgets it.
		lp, err := to.logPath(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := cmdlog.ReadFilter(lp); err != nil || got.GetTail() != 5 {
			t.Errorf("move %d: the command's filter is %v (%v)", i, got, err)
		}
		if cols := cmdlog.ReadTTYCols(lp); cols != settle.ScreenCols {
			t.Errorf("move %d: the command's terminal is %d wide, want %d", i, cols, settle.ScreenCols)
		}
	}
	if want := []uint64{disk, memoryCell, disk, memoryCell}; !slices.Equal(sorted(capi.finished), sorted(want)) || !slices.Equal(sorted(capi.preCopied), sorted(want)) {
		t.Errorf("finished %v and copied ahead %v, want %v", capi.finished, capi.preCopied, want)
	}
	if slices.Contains(capi.deleted, disk) || slices.Contains(capi.deleted, memoryCell) {
		t.Errorf("deleted %v, which has a cell that moved", capi.deleted)
	}
}

func sorted(s []uint64) []uint64 { return slices.Sorted(slices.Values(s)) }

// An idle workspace moves by its disk alone, and one whose disk is in the
// bucket by its placements.
func TestIdleWorkspaceMoves(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	src, dst := newMoveNode(t, capi, testMoveSource), newMoveNode(t, capi, testMoveDest)
	for _, bucket := range []bool{false, true} {
		ws := fmt.Sprint("ws-idle-", bucket)
		idleWorkspace(t, src.Engine, ws)
		if bucket {
			src.mu.Lock()
			rec := src.workspaces[ws].rec
			rec.CaptureBase, rec.Workspace.CladefsCell.FencingToken = true, 42
			src.vmb.RestoreWorkspaceCell(ws, rec.Workspace.CladefsCell, true, false)
			src.mu.Unlock()
		}
		if _, err := src.vmb.EnsureVM(ctx, ws, unit.VMBoot{}); err != nil {
			t.Fatal(err)
		}
		if moved, err := move(ctx, src, dst, ws); err != nil || !moved {
			t.Fatalf("bucket %v: moved %v, %v", bucket, moved, err)
		}
		if got := dst.vms.resumes(); len(got) != 0 {
			t.Errorf("bucket %v: resumed a VM that was idle: %+v", bucket, got)
		}
		w := dst.workspaces[ws]
		_, inBucket, _ := dst.vmb.WorkspaceCell(ws)
		token := map[bool]uint64{false: 0, true: 100 * testMoveDest}[bucket]
		if w.migrating || w.rec.CaptureBase != bucket || inBucket != bucket || w.ws().CladefsCell.FencingToken != token {
			t.Errorf("bucket %v: arrived as %v, in the bucket %v, migrating %v", bucket, w.rec, inBucket, w.migrating)
		}
		if src.knows(ws, "") {
			t.Errorf("bucket %v: the node it left has it still", bucket)
		}
	}
}

// Wherever a move fails, its workspace goes on on one of the nodes, with what
// ran in it, and the other knows nothing of it.
func TestMoveThatFailsLeavesOneWorkspace(t *testing.T) {
	t.Parallel()
	broken := errors.New("the network is gone")
	const mem = memoryCell
	for _, tc := range []struct {
		name  string
		moves bool // it ends up on the target
		fail  func(src, dst *moveNode, capi *strictVMCladefsClient)
	}{
		{"suspend", false, func(src, _ *moveNode, _ *strictVMCladefsClient) { src.vms.suspendErr = broken }},
		{"no cell arrives", false, func(_, _ *moveNode, capi *strictVMCladefsClient) {
			capi.receiveHook = func(uint64, bool) error { return syscall.ESTALE }
		}},
		{"only the memory arrives at first", true, func(_, _ *moveNode, capi *strictVMCladefsClient) {
			capi.receiveHook = failFirst(func(c uint64, taken bool) bool { return c != mem && !taken }, syscall.ESTALE)
		}},
		{"only the disk arrives at first", true, func(_, _ *moveNode, capi *strictVMCladefsClient) {
			capi.receiveHook = failFirst(func(c uint64, taken bool) bool { return c == mem && !taken }, syscall.ESTALE)
		}},
		{"the answers of both are lost", true, func(_, _ *moveNode, capi *strictVMCladefsClient) {
			capi.receiveHook = failFirst(func(_ uint64, taken bool) bool { return taken }, syscall.ESTALE, syscall.ESTALE)
		}},
		{"an answer is lost and asked for again at once", true, func(_, _ *moveNode, capi *strictVMCladefsClient) {
			capi.receiveHook = failFirst(func(_ uint64, taken bool) bool { return taken }, syscall.ENOTCONN)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capi := newStrictVMCladefsClient()
			src, dst := newMoveNode(t, capi, testMoveSource), newMoveNode(t, capi, testMoveDest)
			src.live(t, "ws", "c")
			tc.fail(src, dst, capi)
			moved, err := move(t.Context(), src, dst, "ws")
			if moved != tc.moves || (err == nil) != tc.moves {
				t.Fatalf("moved %v, %v; want %v", moved, err, tc.moves)
			}
			on, off := src, dst
			if moved {
				on, off = dst, src
			}
			if !on.has("ws", "c") {
				t.Error("it does not go on")
			}
			if off.knows("ws", "c") || off.vmb.Manager().Get("ws") != nil {
				t.Error("the other node has it too")
			}
			if len(capi.offered) != 0 {
				t.Errorf("cells are offered still: %d", len(capi.offered))
			}
			if slices.Contains(capi.deleted, mem) {
				t.Error("its memory was deleted")
			}
			// It can move again.
			capi.handoverMu.Lock()
			capi.receiveHook = nil
			capi.handoverMu.Unlock()
			src.vms.suspendErr = nil
			if moved, err := move(t.Context(), on, off, "ws"); err != nil || !moved || !off.has("ws", "c") {
				t.Errorf("move it after that: moved %v, %v", moved, err)
			}
		})
	}
}

// failFirst fails the first receives that match with errs, one each.
func failFirst(match func(cell uint64, taken bool) bool, errs ...error) func(uint64, bool) error {
	var mu sync.Mutex
	return func(cell uint64, taken bool) error {
		mu.Lock()
		defer mu.Unlock()
		if len(errs) == 0 || !match(cell, taken) {
			return nil
		}
		err := errs[0]
		errs = errs[1:]
		return err
	}
}

// A VM that cannot go on where it moved to can move back, and go on there.
func TestVMThatCannotGoOnMovesBack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	src, dst := newMoveNode(t, capi, testMoveSource), newMoveNode(t, capi, testMoveDest)
	src.live(t, "ws", "c")
	dst.vms.failResume(errors.New("not this CPU"))
	moved, err := move(ctx, src, dst, "ws")
	if !moved || err == nil || !strings.Contains(err.Error(), "not this CPU") {
		t.Fatalf("moved %v, %v; want it there with its VM suspended", moved, err)
	}
	if src.knows("ws", "c") || dst.has("ws", "c") {
		t.Fatal("it is on the node it left, or goes on")
	}
	dst.mu.Lock()
	refused := dst.workspaces["ws"].moving()
	dst.mu.Unlock()
	if refused == nil {
		t.Error("work can start in a workspace whose VM is suspended")
	}
	if moved, err := move(ctx, dst, src, "ws"); err != nil || !moved || !src.has("ws", "c") || dst.knows("ws", "c") {
		t.Fatalf("move it back: moved %v, %v", moved, err)
	}

	// If it cannot go back either, it loses what ran in it, and not its disk.
	if moved, err := move(ctx, src, dst, "ws"); !moved || err == nil {
		t.Fatalf("moved %v, %v", moved, err)
	}
	disk := cellID(t, dst, "ws")
	if res, err := dst.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: "ws"}); err != nil || res.Moved {
		t.Fatalf("have it go on without: %v, %v", res, err)
	}
	if !slices.Contains(capi.deleted, memoryCell) || slices.Contains(capi.deleted, disk) {
		t.Errorf("deleted %v, want the memory, and not the disk %d", capi.deleted, disk)
	}
	dst.vms.failResume(nil)
	if _, err := dst.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws", Args: []string{"true"}}); err != nil {
		t.Errorf("run in it then: %v", err)
	}
}

// A worker that dies while a workspace moves goes on with it as it finds it
// once it is back: here, or as the other node's.
func TestMoveOutlivesItsWorkers(t *testing.T) {
	t.Parallel()
	target := &pb.MigrationTarget{CladefsIncarnation: testMoveDest, FencingToken: 100}
	for _, arrived := range []bool{false, true} {
		t.Run(fmt.Sprint("arrived ", arrived), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			capi := newStrictVMCladefsClient()
			src, dst := newMoveNode(t, capi, testMoveSource), newMoveNode(t, capi, testMoveDest)
			src.live(t, "ws", "c")
			if _, err := src.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{WorkspaceId: "ws"}); err != nil {
				t.Fatal(err)
			}
			froze, err := src.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{WorkspaceId: "ws", Target: target})
			if err != nil {
				t.Fatal(err)
			}
			if err := src.ReleaseWorkspace(ctx, "ws"); api.CodeOf(err) != api.CodeConflict {
				t.Errorf("release it as it moves: %v, want CONFLICT", err)
			}
			if _, err := src.FinalizeWorkspaceMigration(ctx, &pb.FinalizeWorkspaceMigrationRequest{WorkspaceId: "ws"}); api.CodeOf(err) != api.CodeConflict {
				t.Errorf("finalize it before it moved: %v, want CONFLICT", err)
			}
			take := &pb.ImportWorkspaceMigrationRequest{Payload: froze.Payload}
			if arrived {
				// It dies before its VM could go on.
				dst.vms.failResume(errors.New("the worker is going"))
				if _, err := dst.ImportWorkspaceMigration(ctx, take); err != nil {
					t.Fatal(err)
				}
				dst.Close()
				dst.vms.failResume(nil)
				dst.open(t, capi)
			}
			src.Close()
			src.open(t, capi)
			if src.has("ws", "c") {
				t.Fatal("it goes on while it may be the other node's")
			}

			if !arrived {
				src.reapStaleMigrations()
				eventuallyTrue(t, "it to go on on its source", func() bool { return src.has("ws", "c") })
				if _, err := dst.ImportWorkspaceMigration(ctx, take); err == nil || dst.knows("ws", "c") {
					t.Errorf("import it once it was taken back: %v", err)
				}
				return
			}
			if res, err := src.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: "ws"}); err != nil || !res.Moved {
				t.Fatalf("abort it once it moved: %v, %v", res, err)
			}
			again, err := src.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{WorkspaceId: "ws", Target: target})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				res, err := dst.ImportWorkspaceMigration(ctx, &pb.ImportWorkspaceMigrationRequest{Payload: again.Payload})
				if err != nil || res.ResumeError != "" || len(res.Commands) != 1 || !dst.has("ws", "c") {
					t.Fatalf("import it again: %v, %v", res, err)
				}
			}
			if n := len(dst.vms.resumes()); n != 1 {
				t.Errorf("resumed it %d times", n)
			}
			for range 2 {
				if _, err := src.FinalizeWorkspaceMigration(ctx, &pb.FinalizeWorkspaceMigrationRequest{WorkspaceId: "ws"}); err != nil {
					t.Fatal(err)
				}
			}
			if src.knows("ws", "c") {
				t.Error("the node it left has it still")
			}
		})
	}
}

// What cannot move with its VM is refused before that is suspended, and goes on.
func TestWhatCannotMove(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	src := newMoveNode(t, capi, testMoveSource)
	src.live(t, "ws", "c")

	_, err := src.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{WorkspaceId: "ws", ColdOnly: true})
	if e := api.FromConnect(err); e == nil || e.Code != api.CodeConflict || !e.Retryable {
		t.Errorf("prepare it cold only: %v, want a retryable CONFLICT", err)
	}
	if !src.has("ws", "c") {
		t.Fatal("it does not go on")
	}

	inst := *src.vmb.Manager().Get("ws")
	inst.NestedKVM = true
	src.vmb.Manager().SeedInstanceForTest(&inst)
	if _, err := src.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{WorkspaceId: "ws"}); api.CodeOf(err) != api.CodePlatformNotSupported {
		t.Errorf("prepare a VM that may run VMs: %v, want PLATFORM_NOT_SUPPORTED", err)
	}
	if !src.has("ws", "c") {
		t.Fatal("it does not go on")
	}
}

// PrepareWorkspaceMigration waits for an in-flight idle VM retirement
// (w.vmRetiring) instead of failing with a retryable conflict that forces the
// controller to skip automatic migration and keep the workspace on a busy node.
// It also holds off background auto-capture during the handoff so retireOneVM
// cannot race ahead into capture before migration claims the workspace.
func TestPrepareWorkspaceMigrationWaitsForRetiringVM(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, capi, newFakeVMLauncher())
	vmb.imagesMu.Lock()
	vmb.baseImages[vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	vmb.imagesMu.Unlock()

	units := &fake.Units{}
	t.Cleanup(units.Close)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-retire",
		Host:             "vm-retire",
		ControllerNodeID: "ctrl-1",
		Store:            &fake.Store{Root: t.TempDir()},
		VM:               vmb,
		Units:            units,
		System:           fake.NewSystem(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	idleWorkspace(t, eng, "ws-retire")

	// Simulate an in-flight retireOneVM holding w.vm exclusively.
	eng.mu.Lock()
	w := eng.workspaces["ws-retire"]
	w.vm.Lock()
	w.vmRetiring = true
	w.vmRetireDone = make(chan struct{})
	w.capturePending = true
	w.rec.CaptureBase = true
	eng.mu.Unlock()

	type res struct {
		prep *pb.PrepareWorkspaceMigrationResponse
		err  error
	}
	done := make(chan res, 1)
	go func() {
		prep, err := eng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
			WorkspaceId: "ws-retire",
		})
		done <- res{prep, err}
	}()

	// Wait until PrepareWorkspaceMigration is parked on w.vmRetireDone.
	deadline := time.Now().Add(2 * time.Second)
	for {
		eng.mu.Lock()
		waiters := w.migrationWaiters
		eng.mu.Unlock()
		if waiters == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("PrepareWorkspaceMigration did not wait on vmRetireDone")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Finish retirement and call maybeStartCaptureLocked just as retireOneVM
	// does: auto-capture must defer to the waiting migration.
	eng.mu.Lock()
	w.finishRetirementLocked()
	eng.maybeStartCaptureLocked(w)
	capturing := w.capturing
	eng.mu.Unlock()
	if capturing {
		t.Fatal("maybeStartCaptureLocked started capture while migrationWaiters > 0")
	}

	got := <-done
	if got.err != nil {
		t.Fatalf("PrepareWorkspaceMigration after vmRetiring finished: %v", got.err)
	}
	if got.prep.GetHasLiveVm() {
		t.Fatalf("PrepareWorkspaceMigration HasLiveVm = true, want false")
	}

	// Abort so we can also verify context cancellation while waiting.
	if _, err := eng.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: "ws-retire"}); err != nil {
		t.Fatalf("AbortWorkspaceMigration: %v", err)
	}
	eng.mu.Lock()
	w.vm.Lock()
	w.vmRetiring = true
	w.vmRetireDone = make(chan struct{})
	eng.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if _, err := eng.PrepareWorkspaceMigration(cctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId: "ws-retire",
	}); err == nil {
		t.Fatal("PrepareWorkspaceMigration with canceled ctx succeeded, want error")
	}
	eng.mu.Lock()
	waitersAfterCancel := w.migrationWaiters
	w.finishRetirementLocked()
	eng.mu.Unlock()
	if waitersAfterCancel != 0 {
		t.Fatalf("migrationWaiters after cancel = %d, want 0", waitersAfterCancel)
	}
}

// Regression test for board #19739: while a workspace is migrating on its
// source worker, Exec, Sync, and OpenShell must fail with a retryable Conflict
// so no new command can be accepted on the source worker after Freeze snapshots
// commands and then be wiped by FinalizeWorkspaceMigration. Conversely,
// PrepareWorkspaceMigration must refuse with Conflict while Sync is in flight.
func TestMigrationRejectsConcurrentExecSyncAndOpenShell(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, capi, newFakeVMLauncher())
	vmb.imagesMu.Lock()
	vmb.baseImages[vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	vmb.imagesMu.Unlock()

	units := &fake.Units{}
	t.Cleanup(units.Close)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-src",
		Host:             "ubu2",
		ControllerNodeID: "ctrl-1",
		Store:            &fake.Store{Root: t.TempDir()},
		Units:            units,
		System:           fake.NewSystem(),
		VM:               vmb,
		Now:              time.Now,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	idleWorkspace(t, eng, "ws-mig-guard")

	// 1. PrepareWorkspaceMigration must reject while Sync is active on the workspace.
	eng.mu.Lock()
	w := eng.workspaces["ws-mig-guard"]
	w.syncing = true
	eng.mu.Unlock()
	if _, err := eng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId: "ws-mig-guard",
	}); api.CodeOf(err) != api.CodeConflict {
		t.Fatalf("PrepareWorkspaceMigration while syncing = %v, want CONFLICT", err)
	}
	eng.mu.Lock()
	w.syncing = false
	eng.mu.Unlock()

	// 2. Prepare migration (marks w.migrating = true).
	if _, err := eng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId: "ws-mig-guard",
	}); err != nil {
		t.Fatalf("PrepareWorkspaceMigration: %v", err)
	}

	// 3. Exec, Sync, and OpenShell must all refuse with retryable Conflict.
	if _, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: "ws-mig-guard",
		Args:        []string{"echo", "hi"},
	}); api.CodeOf(err) != api.CodeConflict || !api.FromConnect(err).Retryable {
		t.Fatalf("Exec while migrating = %v, want retryable CONFLICT", err)
	}
	if _, err := eng.Sync(ctx, &pb.SyncHeader{
		WorkspaceId: "ws-mig-guard",
		Repo:        "hotbed",
	}, bytes.NewReader(nil)); api.CodeOf(err) != api.CodeConflict || !api.FromConnect(err).Retryable {
		t.Fatalf("Sync while migrating = %v, want retryable CONFLICT", err)
	}
	eng.shellServer = &ShellServer{}
	if _, err := eng.OpenShell(ctx, &pb.OpenShellRequest{
		WorkspaceId: "ws-mig-guard",
		PublicKey:   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@hotbed",
	}); api.CodeOf(err) != api.CodeConflict || !api.FromConnect(err).Retryable {
		t.Fatalf("OpenShell while migrating = %v, want retryable CONFLICT", err)
	}

	// 4. After AbortWorkspaceMigration, Exec succeeds again.
	if _, err := eng.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{
		WorkspaceId: "ws-mig-guard",
	}); err != nil {
		t.Fatalf("AbortWorkspaceMigration: %v", err)
	}
	if cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: "ws-mig-guard",
		Args:        []string{"echo", "ok"},
	}); err != nil || cmd.Id == "" {
		t.Fatalf("Exec after AbortWorkspaceMigration = (%v, %v), want queued command", cmd, err)
	}
}

func TestReapStaleMigrationsAbortsOrphanedPrepare(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Unix(1798190000, 0)
	capi := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, capi, newFakeVMLauncher())
	vmb.imagesMu.Lock()
	vmb.baseImages[vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	vmb.imagesMu.Unlock()

	units := &fake.Units{}
	t.Cleanup(units.Close)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-src",
		Host:             "vultr",
		ControllerNodeID: "ctrl-1",
		Store:            &fake.Store{Root: t.TempDir()},
		Units:            units,
		System:           fake.NewSystem(),
		VM:               vmb,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	idleWorkspace(t, eng, "ws-stale-mig")

	if _, err := eng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{
		WorkspaceId: "ws-stale-mig",
	}); err != nil {
		t.Fatalf("PrepareWorkspaceMigration: %v", err)
	}

	// A step under way must never be reaped even past the timeout.
	eng.mu.Lock()
	w := eng.workspaces["ws-stale-mig"]
	w.migrationOps++
	eng.mu.Unlock()
	now = now.Add(stalePreparedMigrationAfter + 5*time.Second)
	eng.reapStaleMigrations()
	eng.mu.Lock()
	stillMigrating := w.migrating
	w.migrationOps--
	eng.mu.Unlock()
	if !stillMigrating {
		t.Fatal("reapStaleMigrations aborted while a step was active")
	}

	// Once idle past stalePreparedMigrationAfter, reapStaleMigrations aborts it
	// so Exec and restartHold are unblocked.
	eng.reapStaleMigrations()
	eventuallyTrue(t, "the orphaned move to be aborted", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !w.migrating
	})
	if cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: "ws-stale-mig",
		Args:        []string{"echo", "recovered"},
	}); err != nil || cmd.Id == "" {
		t.Fatalf("Exec after stale migration reap = (%v, %v), want queued command", cmd, err)
	}
}

// While a workspace's move is cut over, its source takes nothing new into it:
// the target has its commands and files as they were at the freeze, so a run
// taken later would never start, on either node, and leave no trace. All that
// changes a workspace is refused the same way, which the controller sends
// again to the node the move ends on.
func TestFrozenWorkspaceTakesNothingNew(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	eng, _, _, _ := newMigrationEngines(t)
	eng.SetShellServer(NewShellServer(eng))
	const ws = "ws-mig-busy"
	idleWorkspace(t, eng, ws)
	_, pub := genTestKey(t)
	changes := map[string]func() error{
		"run": func() error {
			_, err := eng.Exec(ctx, &pb.RunCommandRequest{Id: "cmd-late", WorkspaceId: ws, Args: []string{"true"}})
			return err
		},
		"shell": func() error {
			_, err := eng.OpenShell(ctx, &pb.OpenShellRequest{WorkspaceId: ws, PublicKey: pub})
			return err
		},
		"sync": func() error {
			_, err := eng.Sync(ctx, &pb.SyncHeader{WorkspaceId: ws, Repo: "app", Commit: strings.Repeat("a", 40), Tree: strings.Repeat("b", 40)}, strings.NewReader(""))
			return err
		},
		"put": func() error {
			_, err := eng.PutFile(ctx, &pb.PutFileRequest{WorkspaceId: ws, Path: "/work/x", Data: []byte("x")})
			return err
		},
		"delete": func() error {
			_, err := eng.DeleteFile(ctx, &pb.DeleteFileRequest{WorkspaceId: ws, Path: "/work/x"})
			return err
		},
	}
	const moving = "workspace " + ws + " is migrating to another node; retry shortly"

	if _, err := eng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{WorkspaceId: ws}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{WorkspaceId: ws, Target: testMoveTarget}); err != nil {
		t.Fatal(err)
	}
	for what, do := range changes {
		err := do()
		if e := api.FromConnect(err); err == nil || e.Message != moving || e.Code != api.CodeConflict || !e.Retryable {
			t.Errorf("%s into the frozen workspace = %v, want a retryable CONFLICT: %s", what, err, moving)
		}
	}
	if got := eng.Commands(); len(got) != 0 {
		t.Errorf("the source kept commands it refused: %v", got)
	}

	if _, err := eng.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: ws}); err != nil {
		t.Fatal(err)
	}
	for what, do := range changes {
		if err := do(); err != nil && api.FromConnect(err).Message == moving {
			t.Errorf("%s after the move was aborted = %v, want it taken", what, err)
		}
	}
	if _, ok := eng.Command("cmd-late"); !ok {
		t.Error("the run sent again after the abort was not taken")
	}
}

// A shell holds its workspace's VM and cannot follow it: a workspace with one
// open is not moved, rather than have the cutover wait for it to be closed.
func TestWorkspaceWithAShellOpenDoesNotMove(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	eng, _, _, _ := newMigrationEngines(t)
	const ws = "ws-mig-shell"
	idleWorkspace(t, eng, ws)
	done := make(chan struct{})
	close(done)
	eng.mu.Lock()
	eng.shells["cmd-shell"] = fakeShell("cmd-shell", ws, func() {}, done)
	eng.mu.Unlock()
	prepare := func() error {
		_, err := eng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{WorkspaceId: ws})
		return err
	}
	if err := prepare(); api.CodeOf(err) != api.CodeConflict || !strings.Contains(err.Error(), "has a shell open (cmd-shell)") {
		t.Errorf("prepare with a shell open = %v, want CONFLICT naming it", err)
	}
	eng.mu.Lock()
	delete(eng.shells, "cmd-shell")
	eng.mu.Unlock()
	if err := prepare(); err != nil {
		t.Errorf("prepare once it closed = %v", err)
	}
}

// A freeze that waited for a sync to end while its move was aborted leaves
// the workspace as the abort did: taking commands.
func TestFreezeAbortedAsItWaitsStaysAborted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	eng, _, _, _ := newMigrationEngines(t)
	const ws = "ws-mig-late"
	idleWorkspace(t, eng, ws)
	if _, err := eng.PrepareWorkspaceMigration(ctx, &pb.PrepareWorkspaceMigrationRequest{WorkspaceId: ws}); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	w := eng.workspaces[ws]
	eng.mu.Unlock()
	refusal := func() error {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return w.cutOver()
	}
	w.sync.Lock() // a sync under way
	froze := make(chan error, 1)
	go func() {
		_, err := eng.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{WorkspaceId: ws, Target: testMoveTarget})
		froze <- err
	}()
	eventuallyTrue(t, "the freeze to refuse changes", func() bool { return refusal() != nil })
	if _, err := eng.AbortWorkspaceMigration(ctx, &pb.AbortWorkspaceMigrationRequest{WorkspaceId: ws}); err != nil {
		t.Fatal(err)
	}
	w.sync.Unlock()
	if err := <-froze; api.CodeOf(err) != api.CodeConflict {
		t.Errorf("the aborted freeze = %v, want CONFLICT", err)
	}
	if err := refusal(); err != nil {
		t.Errorf("after the abort the workspace refuses changes: %v", err)
	}
}
