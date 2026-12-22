package worker

import (
	"context"
	"slices"
	"testing"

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
