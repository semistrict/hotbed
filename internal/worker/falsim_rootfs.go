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
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/falsimmount"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/vm"
)

const (
	defaultFalsimRootfsMiB       = 512
	minFalsimRootfsMiB           = 64
	maxFalsimRootfsMiB           = 8192
	maxFalsimRootfsPayloadBytes  = 2 << 30
	rootfsHelperDiskTag          = "rootfs"
	rootfsStagingMemReserveBytes = 256 << 20
	rootfsHelperMemReserveBytes  = 1 << 30
	rootfsCleanupTimeout         = 30 * time.Second
)

// CommitWorkerFalsimRootfs builds or incrementally updates a dedicated CladeFS
// ext4 disk cell for a Falsim rootfs snapshot, versions and syncs it to R2,
// drops the local copy, and returns the immutable CladeFS cell descriptor.
//
// Three modes:
//  1. Raw image import (raw_image_format != ""): imports a raw ext4/EROFS image
//     via cladefsd.ImportRawImage.
//  2. Cold ext4 build (base_cell == nil): allocates a fresh empty CladeFS disk
//     cell and formats + extracts the tar inside a locked-down ephemeral
//     Firecracker helper VM (guestd.ApplyRootfsDelta with format_ext4=true,
//     avoiding any host e2fsprogs >= 1.47.1 / mke2fs -d - dependency (#20816)),
//     falling back to cladefsd.ImportImage(EXT4) only on non-VM workers.
//  3. Incremental ext4 update (base_cell != nil): forks the previous immutable
//     version, applies ONLY changed/deleted files inside the same ephemeral
//     Firecracker helper VM (format_ext4=false, zero host FUSE/loop mount),
//     syncs only the dirty extents to R2 via MakeVersionAndSync, and drops the
//     local copy.
func (e *Engine) CommitWorkerFalsimRootfs(ctx context.Context, req *pb.WorkerCommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error) {
	return e.commitWorkerFalsimRootfsFile(ctx, req, "")
}

// commitWorkerFalsimRootfsFile runs CommitWorkerFalsimRootfs using an already-staged
// payload file on disk (when non-empty, e.g. streamed from the in-VM bridge) to avoid
// buffering gigabyte images in worker memory.
func (e *Engine) commitWorkerFalsimRootfsFile(ctx context.Context, req *pb.WorkerCommitFalsimRootfsRequest, stagedFile string) (*pb.FalsimRootfsSnapshot, error) {
	if req == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "request is required")
	}

	e.mu.Lock()
	if e.closing || e.restarting || e.systemUpgrading {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeWorkerUnreachable, "worker is draining or upgrading")
	}
	if e.cfg.FalsimRootfsBuilder == nil {
		if err := e.checkFalsimAdmissionLocked(rootfsStagingMemReserveBytes); err != nil {
			e.mu.Unlock()
			return nil, err
		}
		e.falsimAuxMemBytes += rootfsStagingMemReserveBytes
	}
	e.falsimRootfsOps++
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		if e.cfg.FalsimRootfsBuilder == nil {
			e.falsimAuxMemBytes = max(int64(0), e.falsimAuxMemBytes-rootfsStagingMemReserveBytes)
		}
		e.falsimRootfsOps--
		e.mu.Unlock()
	}()

	if e.cfg.FalsimRootfsBuilder != nil {
		// In tests/hooks with payload_url, materialize payload if tar_data is empty.
		if len(req.GetTarData()) == 0 && strings.TrimSpace(req.GetPayloadUrl()) != "" {
			data, err := e.downloadFalsimPayloadBytes(ctx, req.GetPayloadUrl(), req.GetPayloadToken())
			if err != nil {
				return nil, fmt.Errorf("download staged rootfs payload: %w", err)
			}
			cp := clone(req)
			cp.TarData = data
			return e.cfg.FalsimRootfsBuilder(ctx, cp)
		}
		if len(req.GetTarData()) == 0 && stagedFile != "" {
			data, err := os.ReadFile(stagedFile)
			if err != nil {
				return nil, fmt.Errorf("read staged rootfs file: %w", err)
			}
			cp := clone(req)
			cp.TarData = data
			return e.cfg.FalsimRootfsBuilder(ctx, cp)
		}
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

	// Stage payload onto disk (either from stagedFile, streaming HTTP GET of
	// payload_url, or inline tar_data) so cladefsd/helper VM read from disk
	// without holding large images in RAM.
	payloadPath := stagedFile
	var payloadSize int64
	if payloadPath != "" {
		fi, serr := os.Stat(payloadPath)
		if serr != nil {
			return nil, fmt.Errorf("stat staged rootfs payload: %w", serr)
		}
		payloadSize = fi.Size()
	} else if strings.TrimSpace(req.GetPayloadUrl()) != "" {
		tmpPath, n, derr := e.downloadFalsimPayloadToFile(ctx, st.PickRoot(), req.GetPayloadUrl(), req.GetPayloadToken())
		if derr != nil {
			return nil, fmt.Errorf("download staged rootfs payload: %w", derr)
		}
		payloadPath = tmpPath
		payloadSize = n
		defer func() { _ = os.Remove(tmpPath) }()
	} else if len(req.GetTarData()) > 0 {
		f, cerr := os.CreateTemp(st.PickRoot(), ".falsim-rootfs-in-*")
		if cerr != nil {
			return nil, fmt.Errorf("create rootfs staging file: %w", cerr)
		}
		tmpPath := f.Name()
		defer func() { _ = os.Remove(tmpPath) }()
		if _, werr := f.Write(req.GetTarData()); werr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("stage rootfs payload: %w", werr)
		}
		if cerr := f.Close(); cerr != nil {
			return nil, cerr
		}
		payloadPath = tmpPath
		payloadSize = int64(len(req.GetTarData()))
	}

	cleanupCell := func(op string, fn func(context.Context) error) {
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), rootfsCleanupTimeout)
		defer ccancel()
		if cerr := fn(cctx); cerr != nil {
			slog.Warn("falsim rootfs cell cleanup failed", "op", op, "err", cerr)
		}
	}

	// Verify the bytes received from staging before publishing a reusable
	// digest. The client may have changed its input between plan and upload.
	var mountDigest string
	if req.GetRawImageFormat() == falsimmount.Format {
		digest, err := stageMountImage(payloadPath, req.GetName())
		if err != nil {
			return nil, err
		}
		mountDigest = digest
	}

	var cellRef cladefs.CellRef
	var err error

	isCold := req.GetBaseCell() == nil || req.GetBaseCell().GetCell() == 0 || req.GetBaseCell().GetVersion() == 0

	switch {
	case strings.TrimSpace(req.GetRawImageFormat()) != "":
		if payloadPath == "" {
			return nil, api.Errorf(api.CodeInvalidArgs, "raw image publish requires payload_url or tar_data")
		}
		imgSize := uint64(payloadSize)
		if imgSize > capBytes {
			capBytes = (imgSize + (1 << 20) - 1) &^ ((1 << 20) - 1)
		}
		cellRef, err = st.ImportRawImage(ctx, payloadPath, capBytes)
		if err != nil {
			return nil, fmt.Errorf("import raw rootfs image into cladefs: %w", err)
		}
		cleanupCell("drop-raw-cell", func(cctx context.Context) error {
			return st.DropCell(cctx, cellRef.Tenant, cellRef.Cell)
		})

	case isCold && e.cfg.VM == nil:
		// Non-VM CladeFS backend fallback: relies on host cladefsd / mke2fs >= 1.47.1.
		if payloadPath == "" {
			return nil, api.Errorf(api.CodeInvalidArgs, "cold rootfs build requires tar payload")
		}
		cellRef, err = st.ImportImage(ctx, payloadPath, capBytes)
		if err != nil {
			return nil, fmt.Errorf("import ext4 rootfs tar into cladefs: %w", err)
		}
		cleanupCell("drop-cold-cell", func(cctx context.Context) error {
			return st.DropCell(cctx, cellRef.Tenant, cellRef.Cell)
		})

	default:
		// Cold (formatExt4=true) or incremental (formatExt4=false) ext4 build
		// inside a tiny network-disabled ephemeral Firecracker helper VM,
		// eliminating host e2fsprogs 1.47.1 / mke2fs -d - version dependency (#20816)
		// and avoiding host FUSE/loopback mounts of untrusted tarballs.
		if e.cfg.VM == nil {
			return nil, api.Errorf(api.CodePlatformNotSupported, "VM backend is required for CladeFS ext4 rootfs builds")
		}
		if isCold && payloadPath == "" {
			return nil, api.Errorf(api.CodeInvalidArgs, "cold rootfs build requires tar payload")
		}
		if err := e.reserveFalsimAuxMem(rootfsHelperMemReserveBytes); err != nil {
			return nil, err
		}
		defer e.releaseFalsimAuxMem(rootfsHelperMemReserveBytes)

		var target cladefs.CellRef
		if isCold {
			// Format an empty sparse ext4 image on the host (works on any
			// e2fsprogs version, including Ubuntu 24.04's 1.47.0 without -d -)
			// and import it as an unversioned cell before populating inside the
			// locked-down Firecracker helper VM (#20816). Avoids both host
			// mke2fs 1.47.1 and guest mke2fs requirements.
			var rndImg [6]byte
			_, _ = rand.Read(rndImg[:])
			emptyPath := fmt.Sprintf("%s/.falsim-empty-%s.ext4", st.PickRoot(), hex.EncodeToString(rndImg[:]))
			if ferr := vm.FormatEmptyExt4Image(ctx, emptyPath, capBytes); ferr != nil {
				return nil, fmt.Errorf("format empty ext4 rootfs image (%d MiB): %w", sizeMiB, ferr)
			}
			var ierr error
			target, ierr = st.ImportRawImageCell(ctx, emptyPath, capBytes)
			_ = os.Remove(emptyPath)
			if ierr != nil {
				return nil, fmt.Errorf("import empty ext4 rootfs cell (%d MiB): %w", sizeMiB, ierr)
			}
		} else {
			base := req.GetBaseCell()
			baseRef := cladefs.CellRef{
				Tenant:  base.GetTenant(),
				Cell:    base.GetCell(),
				Version: base.GetVersion(),
			}
			var ferr error
			target, ferr = st.ForkVersion(ctx, baseRef, false)
			if ferr != nil {
				return nil, fmt.Errorf("fork base rootfs snapshot %d/%d@%d: %w", baseRef.Tenant, baseRef.Cell, baseRef.Version, ferr)
			}
		}
		if tok := req.GetFencingToken(); tok > 0 {
			if perr := st.PlaceCell(ctx, target.Tenant, target.Cell, tok); perr != nil {
				cleanupCell("delete-target-after-place-err", func(cctx context.Context) error {
					return st.DeleteCell(cctx, target.Tenant, target.Cell)
				})
				return nil, fmt.Errorf("place rootfs cell: %w", perr)
			}
		}

		// Pick an already-cached OS base image cell as the helper VM's read-only
		// boot root, provisioning/adopting the default base image if needed.
		helperRoot, rerr := e.ensureHelperBaseImageRef(ctx)
		if rerr != nil {
			cleanupCell("delete-target-no-helper-base", func(cctx context.Context) error {
				return st.DeleteCell(cctx, target.Tenant, target.Cell)
			})
			return nil, fmt.Errorf("helper VM base image unavailable: %w", rerr)
		}
		ephemeralRoot, ferr := st.ForkVersion(ctx, helperRoot, true)
		if ferr != nil {
			cleanupCell("delete-target-helper-fork-err", func(cctx context.Context) error {
				return st.DeleteCell(cctx, target.Tenant, target.Cell)
			})
			return nil, fmt.Errorf("fork helper VM root: %w", ferr)
		}

		var deltaReader io.Reader
		var deltaFile *os.File
		if payloadPath != "" {
			deltaFile, err = os.Open(payloadPath)
			if err != nil {
				cleanupCell("delete-ephemeral-open-err", func(cctx context.Context) error {
					return st.DeleteCell(cctx, ephemeralRoot.Tenant, ephemeralRoot.Cell)
				})
				cleanupCell("delete-target-open-err", func(cctx context.Context) error {
					return st.DeleteCell(cctx, target.Tenant, target.Cell)
				})
				return nil, fmt.Errorf("open rootfs tar: %w", err)
			}
			deltaReader = deltaFile
		} else {
			deltaReader = bytes.NewReader(nil)
		}

		var rnd [6]byte
		_, _ = rand.Read(rnd[:])
		vmID := "rootfs-" + hex.EncodeToString(rnd[:])
		deletePaths := req.GetDeletePaths()
		if isCold {
			deletePaths = nil
		}
		_, applyErr := e.cfg.VM.applyRootfsDeltaInVM(ctx, vmID, ephemeralRoot, target, false, deletePaths, deltaReader)
		if deltaFile != nil {
			_ = deltaFile.Close()
		}
		cleanupCell("delete-ephemeral-root", func(cctx context.Context) error {
			return st.DeleteCell(cctx, ephemeralRoot.Tenant, ephemeralRoot.Cell)
		})
		if applyErr != nil {
			cleanupCell("delete-target-after-apply-err", func(cctx context.Context) error {
				return st.DeleteCell(cctx, target.Tenant, target.Cell)
			})
			return nil, fmt.Errorf("apply rootfs in helper VM (cold=%v): %w", isCold, applyErr)
		}

		ver, verr := st.MakeVersionAndSync(ctx, target.Tenant, target.Cell, 0)
		if verr != nil {
			cleanupCell("delete-target-after-sync-err", func(cctx context.Context) error {
				return st.DeleteCell(cctx, target.Tenant, target.Cell)
			})
			return nil, fmt.Errorf("version & sync rootfs cell %d/%d: %w", target.Tenant, target.Cell, verr)
		}
		cellRef = cladefs.CellRef{Tenant: target.Tenant, Cell: target.Cell, Version: ver}
		cleanupCell("drop-target-after-sync", func(cctx context.Context) error {
			return st.DropCell(cctx, target.Tenant, target.Cell)
		})
	}

	publishedBytes := int64(capBytes)
	if mountDigest != "" {
		publishedBytes = payloadSize
	}
	return &pb.FalsimRootfsSnapshot{
		RootHash: mountDigest,
		Cell: &pb.CladefsCell{
			Tenant:  cellRef.Tenant,
			Cell:    cellRef.Cell,
			Version: cellRef.Version,
		},
		SizeBytes: publishedBytes,
		SizeMib:   int32(sizeMiB),
	}, nil
}

func (e *Engine) downloadFalsimPayloadBytes(ctx context.Context, rawURL, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.falsimHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", rawURL, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxFalsimRootfsPayloadBytes))
}

func (e *Engine) downloadFalsimPayloadToFile(ctx context.Context, dir, rawURL, token string) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.falsimHTTPClient().Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("GET %s: %s", rawURL, resp.Status)
	}
	f, err := os.CreateTemp(dir, ".falsim-rootfs-dl-*")
	if err != nil {
		return "", 0, err
	}
	tmpPath := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxFalsimRootfsPayloadBytes+1))
	closeErr := f.Close()
	if err != nil {
		return "", 0, err
	}
	if closeErr != nil {
		return "", 0, closeErr
	}
	if n > maxFalsimRootfsPayloadBytes {
		return "", 0, api.Errorf(api.CodeInvalidArgs, "staged rootfs payload exceeds %d-byte limit", maxFalsimRootfsPayloadBytes)
	}
	ok = true
	return tmpPath, n, nil
}

// ensureHelperBaseImageRef returns any already-cached OS base image ref for
// the helper VM, falling back to adopting/provisioning the worker's default
// base image so freshly started nodes can build rootfs snapshots too.
func (e *Engine) ensureHelperBaseImageRef(ctx context.Context) (cladefs.CellRef, error) {
	if ref, err := e.cfg.VM.anyCachedBaseImageRef(); err == nil {
		return ref, nil
	}
	return e.cfg.VM.EnsureProvisionedBaseImage(ctx, e.cfg.BaseSpec, e.baseProvisioner())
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

// dropRootfsHelper deletes the cells of an interrupted Falsim rootfs helper VM
// reaped by ReconcileOrphans: its ephemeral boot root and its unregistered
// target ext4 disk cell.
func (b *VMBackend) dropRootfsHelper(ctx context.Context, r vm.ReapedVM) {
	paths := []string{r.CellPath}
	for _, d := range r.Disks {
		if d.Tag == rootfsHelperDiskTag {
			paths = append(paths, d.CellHostPath)
		}
	}
	for _, p := range paths {
		if tenant, cell, ok := cladefs.ParseCellID(p); ok {
			b.cleanupCell(ctx, tenant, cell)
		}
	}
}

// stageMountImage operates on the worker's private staging file only.
func stageMountImage(payloadPath, name string) (string, error) {
	f, err := os.Open(payloadPath)
	if err != nil {
		return "", err
	}
	digest, size, err := falsimmount.Inspect(f)
	_ = f.Close()
	if err != nil {
		return "", api.Errorf(api.CodeInvalidArgs, "invalid mount archive: %v", err)
	}
	if name != "mount-"+digest {
		return "", api.Errorf(api.CodeInvalidArgs, "mount archive SHA256 differs from upload plan")
	}
	// CladeFS requires whole 4 KiB blocks. Keep the original size and
	// digest in the snapshot so the worker never hashes this disk padding.
	const block = 4096
	if n := size % block; n != 0 {
		if err := os.Truncate(payloadPath, size+block-n); err != nil {
			return "", fmt.Errorf("align mount image: %w", err)
		}
	}
	return digest, nil
}
