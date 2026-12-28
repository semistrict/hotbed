package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/vm"
)

// The disks of a VM that copies a workspace's (vm.CopyID), beside its root:
// the workspace's own, and the new one, the copy's until it is kept.
const (
	copyFrom = "from"
	copyTo   = "to"
)

// A copy's VM looks at every file of two disks and writes what changed. More
// vCPUs than this do not make that faster, and the memory holds the inodes of
// two disks of a million files.
const (
	copyVCPUs  = 8
	copyMemMiB = 4096
)

// keepable says why d cannot be kept (keepDisk), if it cannot.
func (d workspaceDisk) keepable() error {
	if d.bucket || d.origin.Cell != 0 {
		return nil
	}
	return api.Errorf(api.CodeConflict, "its disk cannot be kept: the workspace is from before hotbed recorded what a disk was forked from").
		WithSuggestion("run in a new workspace (hotbed run --fresh), and capture or snapshot that")
}

// keepDisk makes what the disk of workspace wsID holds, its VM stopped, a
// version in the shared bucket, for a base or a snapshot. Of a cell already in
// the bucket that is a version of the cell itself, which the caller must not
// leave the workspace on.
//
// Of an ephemeral cell, which only this host has, it is a version of a new
// cell: a fork of what the ephemeral one was forked from, made in a VM to hold
// what that does (internal/disksync). It uploads what the workspace changed,
// and the workspace's own cell is as it was, whatever becomes of the copy.
func (b *VMBackend) keepDisk(ctx context.Context, wsID string, d workspaceDisk, fencingToken uint64, keepLast uint32) (cladefs.CellRef, error) {
	if err := d.keepable(); err != nil {
		return cladefs.CellRef{}, err
	}
	kept := d.ref
	if !d.bucket {
		var err error
		if kept, err = b.copyDisk(ctx, wsID, d, fencingToken); err != nil {
			return cladefs.CellRef{}, err
		}
	}
	ver, err := b.versionAndSync(ctx, kept, keepLast)
	if err != nil {
		if !d.bucket {
			b.cleanupCell(ctx, kept.Tenant, kept.Cell)
		}
		return cladefs.CellRef{}, fmt.Errorf("version cell %d/%d: %w", kept.Tenant, kept.Cell, err)
	}
	kept.Version = ver
	// The bucket has it: what is here only takes room.
	if err := b.currentStore().DropCell(ctx, kept.Tenant, kept.Cell); err != nil {
		slog.Warn("drop the local copy of a kept disk", "workspace", wsID, "cell", kept.Cell, "err", err)
	}
	return kept, nil
}

// copyDisk is a new cell in the bucket that holds what d does.
func (b *VMBackend) copyDisk(ctx context.Context, wsID string, d workspaceDisk, fencingToken uint64) (cladefs.CellRef, error) {
	began := time.Now()
	st := b.currentStore()
	to, err := st.ForkVersion(ctx, d.origin, false)
	if err != nil {
		return cladefs.CellRef{}, fmt.Errorf("fork what it was forked from: %w", err)
	}
	if to, err = b.openInBucket(ctx, to, fencingToken); err != nil {
		return cladefs.CellRef{}, err
	}
	root, err := st.ForkVersion(ctx, d.origin, true)
	if err != nil {
		b.cleanupCell(ctx, to.Tenant, to.Cell)
		return cladefs.CellRef{}, fmt.Errorf("fork a root for the VM to copy in: %w", err)
	}
	did, err := b.copyInVM(ctx, vm.CopyID(wsID), root, d.ref, to)
	b.cleanupCell(ctx, root.Tenant, root.Cell)
	if err != nil {
		b.cleanupCell(ctx, to.Tenant, to.Cell)
		return cladefs.CellRef{}, fmt.Errorf("copy cell %d/%d: %w", d.ref.Tenant, d.ref.Cell, err)
	}
	slog.Info("copied a workspace's disk to keep it", "workspace", wsID, "from", d.ref.CellID(), "to", to.CellID(), "took", time.Since(began),
		"inodes", did.GetInodes(), "changed", did.GetChanged(), "removed", did.GetRemoved(), "read", did.GetBytesRead(), "written", did.GetBytesWritten())
	return to, nil
}

// copyInVM makes cell to hold what from does, in a VM vmID booted on root and
// gone again when it returns.
func (b *VMBackend) copyInVM(ctx context.Context, vmID string, root, from, to cladefs.CellRef) (_ *guestdv1.CopyDiskResponse, err error) {
	if b.mgr == nil {
		return nil, errors.New("no VM manager")
	}
	defer b.trackBuild(vmID)()
	if err := b.mgr.EnsureNotRunning(ctx, vmID); err != nil {
		return nil, err
	}
	vcpus, memMiB := b.buildVMSize()
	inst, err := b.mgr.Start(ctx, vm.LaunchSpec{
		ID:               vmID,
		CellHostPath:     root.CellID(),
		CladefsVMSock:    b.currentStore().VMSock(),
		VCPUs:            min(vcpus, copyVCPUs),
		MemMiB:           min(memMiB, copyMemMiB),
		DisableNet:       true,
		DisableNestedKVM: true,
		Disks: []vm.Disk{
			// Not read-only: a VM that died may have left its log to replay,
			// which mounting the disk does.
			{Tag: copyFrom, CellHostPath: from.CellID()},
			{Tag: copyTo, CellHostPath: to.CellID()},
		},
	})
	if err != nil {
		return nil, err
	}
	// The guest has the copy on its disk when it answers, so the VM can go as
	// one whose own disk is of no use.
	defer func() { err = errors.Join(err, b.stopBuildVM(ctx, vmID, false)) }()
	return inst.Client.CopyDisk(ctx, copyFrom, copyTo)
}

// dropCopy deletes the cells of r, a VM an earlier worker was copying a
// workspace's disk in: its root and the copy, not the workspace's own.
func (b *VMBackend) dropCopy(ctx context.Context, r vm.ReapedVM) {
	paths := []string{r.CellPath}
	for _, d := range r.Disks {
		if d.Tag == copyTo {
			paths = append(paths, d.CellHostPath)
		}
	}
	for _, p := range paths {
		if tenant, cell, ok := cladefs.ParseCellID(p); ok {
			b.cleanupCell(ctx, tenant, cell)
		}
	}
}

// moveOnto puts workspace wsID, whose disk d is kept as kept, on an ephemeral
// fork of that, and returns the cell it is on now. What it writes next is then
// small to keep, and releasing it deletes only its own cell.
//
// If the fork fails, a workspace whose disk was copied stays on it. One whose
// cell is the kept one is left with none, and that is the error.
func (b *VMBackend) moveOnto(ctx context.Context, wsID string, d workspaceDisk, kept cladefs.CellRef) (*pb.CladefsCell, error) {
	ref, err := b.currentStore().ForkVersion(ctx, kept, true)
	if err != nil {
		if d.bucket {
			b.takeDisk(wsID)
			return nil, fmt.Errorf("fork workspace %s from its kept disk: %w", wsID, err)
		}
		slog.Warn("a workspace stays on its own disk, as what it was kept as could not be forked", "workspace", wsID, "kept", kept.CellID(), "err", err)
		return d.cell(0), nil
	}
	next := workspaceDisk{ref: ref, origin: kept}
	b.setDisk(wsID, next)
	if !d.bucket {
		b.cleanupCell(ctx, d.ref.Tenant, d.ref.Cell)
	}
	return next.cell(0), nil
}
