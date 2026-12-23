package worker

import (
	"context"
	"slices"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestVMBackendDarwinProvisionBaseImageFetchesRemoteXFSAndRetriesGone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cl := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, cl, newFakeVMLauncher())

	// Simulate cell 701 missing from R2 (NotFound -> cladefs.IsGone) so
	// forkRemoteOSBase must retry once with ForceRebuild=true and succeed on 702.
	var attemptedForks []uint64
	cl.forkHook = func(_ context.Context, req *cladefsdv1.ForkCellRequest) error {
		attemptedForks = append(attemptedForks, req.GetCell())
		if req.GetCell() == 701 {
			return status.Error(codes.NotFound, "cell 701 gone")
		}
		return nil
	}

	var fetchCalls []*pb.EnsureOSBaseImageRequest
	vmb.SetOSBaseImageFetcher(func(_ context.Context, req *pb.EnsureOSBaseImageRequest) (*pb.CladefsCell, error) {
		fetchCalls = append(fetchCalls, req)
		if !req.GetForceRebuild() {
			return &pb.CladefsCell{Tenant: 0, Cell: 701, Version: 1, Arch: req.GetArch(), Runtime: "vm"}, nil
		}
		return &pb.CladefsCell{Tenant: 0, Cell: 702, Version: 2, Arch: req.GetArch(), Runtime: "vm"}, nil
	})

	spec := baseimage.Spec{
		Image:  "public.ecr.aws/debian/debian:trixie-slim@sha256:0000000000000000000000000000000000000000000000000000000000000000",
		Arch:   "arm64",
		User:   "ramon",
		UID:    1000,
		GID:    1000,
		Script: "", // skip VM boot; we are testing the remote XFS import + fork + sync path
	}
	ref, err := vmb.provisionBaseImageForOS(ctx, "test-darwin-key", spec, nil, "darwin")
	if err != nil {
		t.Fatalf("provisionBaseImageForOS(darwin): %v", err)
	}
	if ref.Cell == 0 {
		t.Fatalf("expected non-zero forked cell ref, got %+v", ref)
	}
	if len(fetchCalls) != 2 {
		t.Fatalf("EnsureOSBaseImage calls = %d, want 2 (initial + force_rebuild on gone)", len(fetchCalls))
	}
	if fetchCalls[0].GetForceRebuild() {
		t.Fatalf("first call must have ForceRebuild=false")
	}
	if !fetchCalls[1].GetForceRebuild() {
		t.Fatalf("second call after gone cell must have ForceRebuild=true")
	}
	if fetchCalls[0].GetArch() != "arm64" || fetchCalls[0].GetImageRef() != spec.Image || fetchCalls[0].GetKey() == "" {
		t.Fatalf("unexpected EnsureOSBaseImage request: %+v", fetchCalls[0])
	}
	if !slices.Equal(attemptedForks, []uint64{701, 702}) {
		t.Fatalf("ForkCell attempted cells = %v, want [701 702]", attemptedForks)
	}
}

func TestPickAutoCaptureBaseRejectsLegacyUnkeyedBase(t *testing.T) {
	t.Parallel()
	p := &pb.HostedProject{Name: "cladefs", ScratchEpoch: 2}
	legacyUnkeyed := &projectBase{
		Ref:          cladefs.CellRef{Cell: 10, Version: 1},
		BaseID:       "cladefs-vm-cap-legacy",
		BaseKey:      "", // pre-BaseKey legacy Fxfs captured base
		ScratchEpoch: 2,
		CapturedAt:   200,
	}
	if got := pickAutoCaptureBase(legacyUnkeyed, legacyUnkeyed, false, false, p, "baseimg-xfs-1234"); got != nil {
		t.Fatalf("pickAutoCaptureBase accepted legacy unkeyed base %+v when baseKey was set", got)
	}
}

func TestEnsureProvisionedBaseImageAdoptsSharedCellAndProtectsFromLocalDelete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cl := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, cl, newFakeVMLauncher())

	spec := baseimage.Spec{
		Image: "public.ecr.aws/debian/debian:trixie-slim@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Arch:  "amd64",
	}.Normalized()
	wantKey := vmb.baseKey(spec)

	var reqs []*pb.EnsureOSBaseImageRequest
	vmb.SetOSBaseImageFetcher(func(_ context.Context, req *pb.EnsureOSBaseImageRequest) (*pb.CladefsCell, error) {
		reqs = append(reqs, req)
		if req.GetLookupOnly() && req.GetKey() == wantKey {
			return &pb.CladefsCell{
				Tenant:  vmb.tenantID(),
				Cell:    888,
				Version: 4,
				Arch:    req.GetArch(),
				Runtime: "vm",
			}, nil
		}
		return nil, nil
	})

	ref, err := vmb.EnsureProvisionedBaseImage(ctx, spec, nil)
	if err != nil {
		t.Fatalf("EnsureProvisionedBaseImage: %v", err)
	}
	if ref.Cell != 888 || ref.Version != 4 {
		t.Fatalf("adopted ref = %+v, want cell 888@4", ref)
	}
	if len(reqs) != 1 || !reqs[0].GetLookupOnly() || reqs[0].GetKey() != wantKey {
		t.Fatalf("EnsureOSBaseImage requests = %+v, want 1 lookup_only for %s", reqs, wantKey)
	}
	if !vmb.baseImageMeta[wantKey].Shared {
		t.Fatal("adopted base image was not marked Shared=true")
	}

	// Second call hits local cache without hitting the controller again (already published/shared).
	ref2, err := vmb.EnsureProvisionedBaseImage(ctx, spec, nil)
	if err != nil || ref2.Cell != 888 {
		t.Fatalf("second EnsureProvisionedBaseImage = (%+v, %v), want 888", ref2, err)
	}
	if len(reqs) != 1 {
		t.Fatalf("second hit made unexpected controller call: reqs=%d", len(reqs))
	}

	// Superseding the shared base image in the same slot must NOT enqueue local R2 deletion.
	newSpec := spec
	newSpec.Image = "public.ecr.aws/debian/debian:trixie-slim@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	newKey := vmb.baseKey(newSpec)
	vmb.storeBaseImage(ctx, newKey, newSpec.Image, cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 889, Version: 5}, true, time.Now())
	if got := len(vmb.retirer.pending); got != 0 {
		t.Fatalf("superseding a shared base image enqueued %d local bucket deletions, want 0", got)
	}
}

func TestEnsureProvisionedBaseImageSeedsControllerOnLocalHit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cl := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, cl, newFakeVMLauncher())

	spec := baseimage.Spec{
		Image: "public.ecr.aws/debian/debian:trixie-slim@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Arch:  "amd64",
	}.Normalized()
	key := vmb.baseKey(spec)
	vmb.baseImages[key] = cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 777, Version: 2}
	vmb.baseImageMeta[key] = baseImageMeta{Image: spec.Image}

	var publishReqs []*pb.EnsureOSBaseImageRequest
	vmb.SetOSBaseImageFetcher(func(_ context.Context, req *pb.EnsureOSBaseImageRequest) (*pb.CladefsCell, error) {
		publishReqs = append(publishReqs, req)
		return req.GetPublishCell(), nil
	})

	ref, err := vmb.EnsureProvisionedBaseImage(ctx, spec, nil)
	if err != nil || ref.Cell != 777 {
		t.Fatalf("EnsureProvisionedBaseImage = (%+v, %v), want 777", ref, err)
	}
	if len(publishReqs) != 1 || publishReqs[0].GetPublishCell().GetCell() != 777 || publishReqs[0].GetForceRebuild() {
		t.Fatalf("publish requests = %+v, want 1 publish for cell 777", publishReqs)
	}
	if !vmb.baseImageMeta[key].Shared {
		t.Fatal("locally cached base image was not marked Shared=true after seeding controller")
	}

	// Subsequent hit does not republish the same cell.
	if _, err := vmb.EnsureProvisionedBaseImage(ctx, spec, nil); err != nil {
		t.Fatalf("second EnsureProvisionedBaseImage: %v", err)
	}
	if len(publishReqs) != 1 {
		t.Fatalf("republished already-published cell: count=%d", len(publishReqs))
	}
}
