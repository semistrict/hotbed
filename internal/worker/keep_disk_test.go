package worker

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/vm"
)

// keepDiskRig is a VM backend whose guests copy disks as copy says, and what
// is needed to make the worker after it (restart).
type keepDiskRig struct {
	*VMBackend
	capi              *strictVMCladefsClient
	vmm               *fakeVMLauncher
	copy              guestd.CopyDiskFunc
	workerDir, runDir string
}

func newKeepDiskRig(t *testing.T) *keepDiskRig {
	t.Helper()
	runDir, err := os.MkdirTemp("/tmp", "hb-vmrun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	r := &keepDiskRig{
		capi: newStrictVMCladefsClient(), vmm: newFakeVMLauncher(), workerDir: t.TempDir(), runDir: runDir,
		copy: func(context.Context, *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
			return &guestdv1.CopyDiskResponse{}, nil
		},
	}
	r.VMBackend = r.restart(t)
	return r
}

// restart is the backend of the worker after r's, whose guests copy as r's do.
func (r *keepDiskRig) restart(t *testing.T) *VMBackend {
	t.Helper()
	return newTestVMBackendAt(t, r.capi, r.vmm, r.workerDir, r.runDir, startFakeGuestdCopying(t,
		func(ctx context.Context, req *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
			return r.copy(ctx, req)
		}))
}

// workspace is a workspace of r forked from origin, and its cell.
func (r *keepDiskRig) workspace(t *testing.T, id string, origin cladefs.CellRef) *pb.CladefsCell {
	t.Helper()
	cell, err := r.PrepareWorkspace(t.Context(), id, origin, 1, false)
	if err != nil {
		t.Fatalf("PrepareWorkspace: %v", err)
	}
	return cell
}

// copies are the VMs that copied a disk, as they were launched.
func (r *keepDiskRig) copies() (specs []vm.LaunchSpec) {
	r.vmm.mu.Lock()
	defer r.vmm.mu.Unlock()
	for _, s := range r.vmm.booted {
		if vm.IsCopyID(s.ID) {
			specs = append(specs, s)
		}
	}
	return specs
}

// cellsLeft are the cells of r that are here still.
func (r *keepDiskRig) cellsLeft() (left []uint64) {
	r.capi.mu.Lock()
	defer r.capi.mu.Unlock()
	for c, there := range r.capi.cells {
		if there {
			left = append(left, c)
		}
	}
	slices.Sort(left)
	return left
}

func (r *keepDiskRig) wasDeleted(cell uint64) bool {
	r.capi.mu.Lock()
	defer r.capi.mu.Unlock()
	return slices.Contains(r.capi.deleted, cell)
}

func cellNumber(t *testing.T, path string) uint64 {
	t.Helper()
	_, cell, ok := cladefs.ParseCellID(path)
	if !ok {
		t.Fatalf("%q names no cell", path)
	}
	return cell
}

var keepDiskOrigin = cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}

// A snapshot is a copy: a new cell in the bucket, forked from what the
// workspace's was. The workspace goes on in a fork of the snapshot, which is
// what the next snapshot is a copy onto a fork of.
func TestSnapshotCopiesOntoAForkOfTheOrigin(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newKeepDiskRig(t)
	cell := r.workspace(t, "ws", keepDiskOrigin)
	if f := cell.GetForkedFrom(); f.GetTenant() != 1 || f.GetCell() != 100 || f.GetVersion() != 5 {
		t.Fatalf("workspace's cell is forked from %v, want 1/100 version 5", f)
	}
	r.copy = func(_ context.Context, req *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
		if req.GetFrom() != copyFrom || req.GetTo() != copyTo {
			t.Errorf("copied %q to %q", req.GetFrom(), req.GetTo())
		}
		if r.mgr.Get("ws") != nil {
			t.Error("the workspace's VM is up while its disk is copied")
		}
		return &guestdv1.CopyDiskResponse{}, nil
	}

	kept, err := r.SnapshotWorkspace(ctx, "ws", 43, false)
	if err != nil {
		t.Fatalf("SnapshotWorkspace: %v", err)
	}
	copies := r.copies()
	if len(copies) != 1 {
		t.Fatalf("%d VMs copied, want 1", len(copies))
	}
	c := copies[0]
	root := cellNumber(t, c.CellHostPath)
	if !c.DisableNet || c.VCPUs > copyVCPUs || c.MemMiB > copyMemMiB || len(c.Disks) != 2 ||
		c.Disks[0] != (vm.Disk{Tag: copyFrom, CellHostPath: cladefs.FormatCellID(1, cell.GetCell())}) ||
		c.Disks[1] != (vm.Disk{Tag: copyTo, CellHostPath: cladefs.FormatCellID(1, kept.SnapCell.GetCell())}) {
		t.Fatalf("copied in %+v, want from cell %d to %d", c, cell.GetCell(), kept.SnapCell.GetCell())
	}
	r.capi.mu.Lock()
	var kinds []bool
	for _, f := range r.capi.forkReqs[:3] {
		if f.GetCell() != keepDiskOrigin.Cell || f.GetVersion() != keepDiskOrigin.Version {
			t.Errorf("forked %d version %d, want the origin", f.GetCell(), f.GetVersion())
		}
		kinds = append(kinds, forkReqEphemeral(f))
	}
	if want := []bool{true, false, true}; !slices.Equal(kinds, want) {
		t.Errorf("forks of the origin ephemeral = %v, want %v (the workspace's, the copy, the VM's root)", kinds, want)
	}
	if tok := r.capi.cellTokens[kept.SnapCell.GetCell()]; tok != 43 {
		t.Errorf("the copy is held with token %d, want 43", tok)
	}
	if v := r.capi.versionReqs; len(v) != 1 || v[0].GetCell() != kept.SnapCell.GetCell() || v[0].GetKeepLast() != 0 {
		t.Errorf("versions made: %+v, want one of the copy, all kept", v)
	}
	if len(r.capi.promoteReqs) != 0 {
		t.Errorf("promoted %+v", r.capi.promoteReqs)
	}
	r.capi.mu.Unlock()
	if kept.SnapCell.GetVersion() == 0 || r.wasDeleted(kept.SnapCell.GetCell()) {
		t.Errorf("snapshot %v is no version, or deleted", kept.SnapCell)
	}
	if !r.wasDeleted(root) || !r.wasDeleted(cell.GetCell()) {
		t.Errorf("deleted %v, want the VM's root %d and the workspace's old cell %d", r.capi.deleted, root, cell.GetCell())
	}
	if f := kept.NewCell.GetForkedFrom(); f.GetCell() != kept.SnapCell.GetCell() || f.GetVersion() != kept.SnapCell.GetVersion() {
		t.Errorf("the workspace is on a fork of %v, want of the snapshot %v", f, kept.SnapCell)
	}

	// Released, the workspace leaves only the snapshot.
	last, err := r.SnapshotWorkspace(ctx, "ws", 44, true)
	if err != nil {
		t.Fatalf("SnapshotWorkspace with release: %v", err)
	}
	r.capi.mu.Lock()
	onto := r.capi.forkReqs[len(r.capi.forkReqs)-1]
	r.capi.mu.Unlock()
	if onto.GetCell() != kept.SnapCell.GetCell() || last.NewCell != nil {
		t.Errorf("released: copied onto a fork of %d, workspace on %v, want of %d and none", onto.GetCell(), last.NewCell, kept.SnapCell.GetCell())
	}
	if err := r.DeleteWorkspace(ctx, "ws"); err != nil {
		t.Fatalf("DeleteWorkspace once released: %v", err)
	}
	if left := r.cellsLeft(); len(left) != 0 {
		t.Errorf("cells %v are here still", left)
	}
	if r.wasDeleted(kept.SnapCell.GetCell()) || r.wasDeleted(last.SnapCell.GetCell()) {
		t.Errorf("a snapshot was deleted: %v", r.capi.deleted)
	}

	if err := r.DeleteSnapshotCell(ctx, kept.SnapCell); err != nil || !r.wasDeleted(kept.SnapCell.GetCell()) {
		t.Errorf("DeleteSnapshotCell = %v, deleted %v", err, r.capi.deleted)
	}
}

// A captured base is a copy too, held with the capture's token.
func TestCaptureCopiesOntoAForkOfTheOrigin(t *testing.T) {
	t.Parallel()
	r := newKeepDiskRig(t)
	cell := r.workspace(t, "ws", keepDiskOrigin)
	base, now, err := r.CaptureWorkspaceBase(t.Context(), "ws", "browsish", 99, &projectBase{BaseKey: "base-key-1", CapturedAt: 1700000500000})
	if err != nil {
		t.Fatalf("CaptureWorkspaceBase: %v", err)
	}
	if copies := r.copies(); len(copies) != 1 || cellNumber(t, copies[0].Disks[1].CellHostPath) != base.Ref.Cell {
		t.Errorf("copied in %+v, want once, to %d", copies, base.Ref.Cell)
	}
	if base.Ref.Cell == cell.GetCell() || base.Ref.Version == 0 || base.FencingToken != 99 {
		t.Errorf("captured %+v, want a version of a copy, token 99", base)
	}
	if f := now.GetForkedFrom(); f.GetCell() != base.Ref.Cell || f.GetVersion() != base.Ref.Version {
		t.Errorf("the workspace is on a fork of %v, want of the base", f)
	}
	if held, _ := r.heldBases().get("browsish"); held == nil || held.Ref != base.Ref {
		t.Errorf("held base = %+v, want %+v", held, base.Ref)
	}
}

// Whatever step fails, the workspace has its disk still, and nothing else is
// left.
func TestFailedCopyLeavesTheWorkspacesDisk(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	failFork := func(ephemeral bool) func(*keepDiskRig) {
		return func(r *keepDiskRig) {
			r.capi.forkHook = func(_ context.Context, req *cladefsdv1.ForkCellRequest) error {
				if forkReqEphemeral(req) == ephemeral {
					return boom
				}
				return nil
			}
		}
	}
	for name, breakIt := range map[string]func(*keepDiskRig){
		"fork the copy": failFork(false),
		"fork the root": failFork(true),
		"open the copy": func(r *keepDiskRig) {
			r.capi.createHook = func(context.Context, *cladefsdv1.CreateCellRequest) error { return boom }
		},
		"copy": func(r *keepDiskRig) {
			r.copy = func(context.Context, *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) { return nil, boom }
		},
		"make a version": func(r *keepDiskRig) {
			r.capi.versionHook = func(context.Context, *cladefsdv1.MakeVersionRequest) error { return boom }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newKeepDiskRig(t)
			cell := r.workspace(t, "ws", keepDiskOrigin)
			r.capi.mu.Lock()
			breakIt(r)
			r.capi.mu.Unlock()
			if res, err := r.SnapshotWorkspace(t.Context(), "ws", 43, true); err == nil || !strings.Contains(err.Error(), "boom") {
				t.Fatalf("SnapshotWorkspace = %+v, %v, want the failure", res, err)
			}
			if left := r.cellsLeft(); !slices.Equal(left, []uint64{cell.GetCell()}) {
				t.Errorf("cells left: %v, want the workspace's, %d", left, cell.GetCell())
			}
			if d, ok := r.disk("ws"); !ok || d.ref.Cell != cell.GetCell() || d.bucket || d.origin.Cell != keepDiskOrigin.Cell {
				t.Errorf("the workspace's disk is %+v, %v, want the one it had", d, ok)
			}
			if inst := r.mgr.Get(vm.CopyID("ws")); inst != nil {
				t.Errorf("the VM that copied is up still: %+v", inst)
			}
		})
	}
}

// A snapshot that was made is one, though the workspace could not be moved
// onto a fork of it: it stays on its own disk.
func TestSnapshotLeavesTheWorkspaceIfItCannotMove(t *testing.T) {
	t.Parallel()
	r := newKeepDiskRig(t)
	cell := r.workspace(t, "ws", keepDiskOrigin)
	r.capi.mu.Lock()
	r.capi.forkHook = func(_ context.Context, req *cladefsdv1.ForkCellRequest) error {
		if req.GetCell() != keepDiskOrigin.Cell {
			return errors.New("boom")
		}
		return nil
	}
	r.capi.mu.Unlock()
	res, err := r.SnapshotWorkspace(t.Context(), "ws", 43, false)
	if err != nil {
		t.Fatalf("SnapshotWorkspace: %v", err)
	}
	if res.SnapCell.GetVersion() == 0 || res.NewCell.GetCell() != cell.GetCell() || res.NewCell.GetForkedFrom().GetCell() != keepDiskOrigin.Cell {
		t.Errorf("snapshot %v, workspace on %v, want its own cell %d still", res.SnapCell, res.NewCell, cell.GetCell())
	}
	if r.wasDeleted(cell.GetCell()) {
		t.Error("the workspace's cell was deleted")
	}
}

// A workspace from before origins were recorded is refused, its VM untouched.
func TestKeepingADiskNeedsItsOrigin(t *testing.T) {
	t.Parallel()
	r := newKeepDiskRig(t)
	r.workspace(t, "ws", keepDiskOrigin)
	r.updateDisk("ws", func(d *workspaceDisk) { d.origin = cladefs.CellRef{} })
	_, snapErr := r.SnapshotWorkspace(t.Context(), "ws", 43, false)
	_, _, captErr := r.CaptureWorkspaceBase(t.Context(), "ws", "p", 43, &projectBase{})
	for what, err := range map[string]error{"SnapshotWorkspace": snapErr, "CaptureWorkspaceBase": captErr} {
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Code != api.CodeConflict || ae.Suggestion == "" {
			t.Errorf("%s = %v, want a conflict that says what to do", what, err)
		}
	}
	if r.mgr.Get("ws") == nil {
		t.Error("the workspace's VM was stopped")
	}
}

// The next worker knows a workspace's origin from its record.
func TestOriginOutlivesTheWorker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newKeepDiskRig(t)
	cell := r.workspace(t, "ws", keepDiskOrigin)
	if err := r.StopVM(ctx, "ws"); err != nil {
		t.Fatal(err)
	}
	next := r.restart(t)
	next.RestoreWorkspaceCell("ws", cell, false, false)
	if _, err := next.SnapshotWorkspace(ctx, "ws", 43, false); err != nil {
		t.Fatalf("SnapshotWorkspace after a restart: %v", err)
	}
	r.capi.mu.Lock()
	defer r.capi.mu.Unlock()
	if f := r.capi.forkReqs[1]; f.GetCell() != keepDiskOrigin.Cell || f.GetVersion() != keepDiskOrigin.Version {
		t.Errorf("copied onto a fork of %d version %d, want of the origin", f.GetCell(), f.GetVersion())
	}
}

// A worker that died copying leaves the VM, its root and the half-made copy:
// the next one deletes those, and not the workspace's disk.
func TestNextWorkerDropsAnUnfinishedCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newKeepDiskRig(t)
	cell := r.workspace(t, "ws", keepDiskOrigin)
	copying, letGo := make(chan struct{}), make(chan struct{})
	r.copy = func(context.Context, *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
		close(copying)
		<-letGo
		return nil, errors.New("the worker is gone")
	}
	died := make(chan struct{})
	go func() {
		defer close(died)
		_, _ = r.SnapshotWorkspace(ctx, "ws", 43, false)
	}()
	defer func() { close(letGo); <-died }()
	<-copying

	next := r.restart(t)
	next.RestoreWorkspaceCell("ws", cell, false, false)
	if _, err := next.mgr.Reconnect(ctx); err != nil {
		t.Fatal(err)
	}
	if inst := next.mgr.Get(vm.CopyID("ws")); inst != nil {
		t.Errorf("took over the VM of an unfinished copy: %+v", inst)
	}
	next.ReconcileOrphans(ctx, map[string]bool{"ws": true}, true)
	if left := r.cellsLeft(); !slices.Equal(left, []uint64{cell.GetCell()}) {
		t.Errorf("cells left: %v, want the workspace's, %d", left, cell.GetCell())
	}
	c := r.copies()[0]
	if !r.wasDeleted(cellNumber(t, c.CellHostPath)) || !r.wasDeleted(cellNumber(t, c.Disks[1].CellHostPath)) {
		t.Errorf("deleted %v, want the root and the copy of %+v", r.capi.deleted, c)
	}
	if st, _ := r.vmm.Status(ctx, "hotbed-vm-"+c.ID); st.Alive() {
		t.Error("the VM is up still")
	}
}
