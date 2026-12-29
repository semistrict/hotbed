package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/vm"
)

const (
	defaultFalsimRootfsMiB = 512
	minFalsimRootfsMiB     = 64
	maxFalsimRootfsMiB     = 8192
	rootfsHelperDiskTag    = "rootfs"
)

// CommitWorkerFalsimRootfs builds or incrementally updates a dedicated CladeFS
// ext4 disk cell for a Falsim rootfs snapshot, versions and syncs it to R2,
// drops the local copy, and returns the immutable CladeFS cell descriptor.
//
// Three modes:
//  1. Raw image import (raw_image_format != ""): imports a raw ext4/EROFS image
//     via cladefsd.ImportRawImage.
//  2. Cold ext4 build (base_cell == nil): imports a tar archive directly into a
//     fresh ext4 CladeFS cell via cladefsd.ImportImage(EXT4).
//  3. Incremental ext4 update (base_cell != nil): forks the previous immutable
//     version, applies ONLY changed/deleted files inside a locked-down ephemeral
//     Firecracker helper VM (guestd.ApplyRootfsDelta, zero host FUSE/loop mount),
//     syncs only the dirty extents to R2 via MakeVersionAndSync, and drops the
//     local copy.
func (e *Engine) CommitWorkerFalsimRootfs(ctx context.Context, req *pb.WorkerCommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error) {
	if req == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "request is required")
	}
	if e.cfg.FalsimRootfsBuilder != nil {
		return e.cfg.FalsimRootfsBuilder(ctx, req)
	}
	b := e.cladefs()
	if b == nil || b.currentStore() == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "cladefs backend is required to build CladeFS rootfs snapshots")
	}
	st := b.currentStore()

	sizeMiB := int(req.GetSizeMib())
	if sizeMiB <= 0 {
		sizeMiB = defaultFalsimRootfsMiB
	}
	if sizeMiB < minFalsimRootfsMiB || sizeMiB > maxFalsimRootfsMiB {
		return nil, api.Errorf(api.CodeInvalidArgs, "size_mib %d out of range [%d, %d]", sizeMiB, minFalsimRootfsMiB, maxFalsimRootfsMiB)
	}
	capBytes := uint64(sizeMiB) << 20

	var cellRef cladefs.CellRef
	var err error

	switch {
	case strings.TrimSpace(req.GetRawImageFormat()) != "":
		// Plain .erofs or raw .ext4 image import.
		stagingDir := st.PickRoot()
		f, cerr := os.CreateTemp(stagingDir, ".falsim-rootfs-raw-*")
		if cerr != nil {
			return nil, fmt.Errorf("create raw rootfs staging file: %w", cerr)
		}
		stagingPath := f.Name()
		defer func() { _ = os.Remove(stagingPath) }()
		if _, werr := f.Write(req.GetTarData()); werr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("stage raw rootfs image: %w", werr)
		}
		if cerr := f.Close(); cerr != nil {
			return nil, cerr
		}
		imgSize := uint64(len(req.GetTarData()))
		if imgSize > capBytes {
			capBytes = (imgSize + (1<<20) - 1) &^ ((1 << 20) - 1)
		}
		cellRef, err = st.ImportRawImage(ctx, stagingPath, capBytes)
		if err != nil {
			return nil, fmt.Errorf("import raw rootfs image into cladefs: %w", err)
		}
		_ = st.DropCell(ctx, cellRef.Tenant, cellRef.Cell)

	case req.GetBaseCell() == nil || req.GetBaseCell().GetCell() == 0 || req.GetBaseCell().GetVersion() == 0:
		// Cold ext4 cell build from full tar archive.
		stagingDir := st.PickRoot()
		f, cerr := os.CreateTemp(stagingDir, ".falsim-rootfs-tar-*")
		if cerr != nil {
			return nil, fmt.Errorf("create tar rootfs staging file: %w", cerr)
		}
		stagingPath := f.Name()
		defer func() { _ = os.Remove(stagingPath) }()
		if _, werr := f.Write(req.GetTarData()); werr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("stage tar rootfs: %w", werr)
		}
		if cerr := f.Close(); cerr != nil {
			return nil, cerr
		}
		cellRef, err = st.ImportImage(ctx, stagingPath, capBytes)
		if err != nil {
			return nil, fmt.Errorf("import ext4 rootfs tar into cladefs: %w", err)
		}
		_ = st.DropCell(ctx, cellRef.Tenant, cellRef.Cell)

	default:
		// Incremental ext4 update: fork previous immutable version, apply delta
		// inside a tiny ephemeral Firecracker helper VM, version & sync to R2.
		if e.cfg.VM == nil {
			return nil, api.Errorf(api.CodePlatformNotSupported, "VM backend is required for incremental CladeFS ext4 rootfs updates")
		}
		base := req.GetBaseCell()
		baseRef := cladefs.CellRef{
			Tenant:  base.GetTenant(),
			Cell:    base.GetCell(),
			Version: base.GetVersion(),
		}
		target, ferr := st.ForkVersion(ctx, baseRef, false)
		if ferr != nil {
			return nil, fmt.Errorf("fork base rootfs snapshot %d/%d@%d: %w", baseRef.Tenant, baseRef.Cell, baseRef.Version, ferr)
		}
		if tok := req.GetFencingToken(); tok > 0 {
			if perr := st.PlaceCell(ctx, target.Tenant, target.Cell, tok); perr != nil {
				_ = st.DeleteCell(ctx, target.Tenant, target.Cell)
				return nil, fmt.Errorf("place forked rootfs cell: %w", perr)
			}
		}

		// Pick an already-cached OS base image cell as the helper VM's read-only boot root.
		helperRoot, rerr := e.cfg.VM.anyCachedBaseImageRef()
		if rerr != nil {
			_ = st.DeleteCell(ctx, target.Tenant, target.Cell)
			return nil, fmt.Errorf("helper VM base image unavailable: %w", rerr)
		}
		ephemeralRoot, ferr := st.ForkVersion(ctx, helperRoot, true)
		if ferr != nil {
			_ = st.DeleteCell(ctx, target.Tenant, target.Cell)
			return nil, fmt.Errorf("fork helper VM root: %w", ferr)
		}

		var rnd [6]byte
		_, _ = rand.Read(rnd[:])
		vmID := "rootfs-" + hex.EncodeToString(rnd[:])
		_, applyErr := e.cfg.VM.applyRootfsDeltaInVM(ctx, vmID, ephemeralRoot, target, false, req.GetDeletePaths(), bytes.NewReader(req.GetTarData()))
		_ = st.DeleteCell(ctx, ephemeralRoot.Tenant, ephemeralRoot.Cell)
		if applyErr != nil {
			_ = st.DeleteCell(ctx, target.Tenant, target.Cell)
			return nil, fmt.Errorf("apply rootfs delta in helper VM: %w", applyErr)
		}
		ver, verr := st.MakeVersionAndSync(ctx, target.Tenant, target.Cell, 0)
		if verr != nil {
			_ = st.DeleteCell(ctx, target.Tenant, target.Cell)
			return nil, fmt.Errorf("version and sync updated rootfs cell: %w", verr)
		}
		target.Version = ver
		if derr := st.DropCell(ctx, target.Tenant, target.Cell); derr != nil {
			slog.Warn("drop local copy of synced falsim rootfs cell", "cell", target.CellID(), "err", derr)
		}
		cellRef = target
	}

	return &pb.FalsimRootfsSnapshot{
		Project:        req.GetProject(),
		Name:           req.GetName(),
		BaseSnapshotId: req.GetBaseSnapshotId(),
		SizeBytes:      int64(capBytes),
		Cell: &pb.CladefsCell{
			Tenant:  cellRef.Tenant,
			Cell:    cellRef.Cell,
			Version: cellRef.Version,
		},
	}, nil
}

// anyCachedBaseImageRef returns any already-provisioned OS base image version
// held by b so a short-lived helper VM (e.g. ApplyRootfsDelta) can boot cleanly.
func (b *VMBackend) anyCachedBaseImageRef() (cladefs.CellRef, error) {
	b.imagesMu.Lock()
	defer b.imagesMu.Unlock()
	for _, ref := range b.baseImages {
		if ref.Cell != 0 && ref.Version != 0 {
			return ref, nil
		}
	}
	return cladefs.CellRef{}, errors.New("no provisioned VM base image cached on this node yet")
}

// applyRootfsDeltaInVM boots a short-lived network-disabled Firecracker helper
// VM attaching target as an ExtraDisk, applies tarData + deletePaths via
// guestd.ApplyRootfsDelta, and cleanly shuts the VM down.
func (b *VMBackend) applyRootfsDeltaInVM(
	ctx context.Context,
	vmID string,
	root, target cladefs.CellRef,
	formatExt4 bool,
	deletePaths []string,
	tarData io.Reader,
) (_ *guestdv1.ApplyRootfsDeltaResponse, err error) {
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
		VCPUs:            min(vcpus, 2),
		MemMiB:           min(memMiB, 1024),
		DisableNet:       true,
		DisableNestedKVM: true,
		Disks: []vm.Disk{
			{Tag: rootfsHelperDiskTag, CellHostPath: target.CellID()},
		},
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, b.stopBuildVM(ctx, vmID, false)) }()
	return inst.Client.ApplyRootfsDelta(ctx, rootfsHelperDiskTag, formatExt4, deletePaths, tarData)
}
