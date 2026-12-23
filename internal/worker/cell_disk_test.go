package worker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/storage"
)

// A workspace is charged for reserves as well as bytes held. StatCell would
// recover the whole workspace, and its own extents cannot substitute for charge.
func TestCellDiskIsWhatCladefsdCharges(t *testing.T) {
	t.Parallel()
	api := newStrictVMCladefsClient()
	api.cells[7] = true
	api.cellOwn = map[uint64]uint64{7: 1 << 30}
	api.cellCharged = make(map[uint64]uint64)
	store, err := cladefs.NewStore(t.Context(), cladefs.Config{}, api, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var core cladefsCore
	core.store.Store(store)
	cell := &pb.CladefsCell{Cell: 7}
	for _, want := range []int64{3 << 30, 0} {
		api.cellCharged[7] = uint64(want)
		if got, err := core.CellDiskBytes(t.Context(), cell); err != nil || got != want {
			t.Fatalf("disk charge = %d, %v, want %d", got, err, want)
		}
	}
	delete(api.cells, 7)
	if _, err := core.CellDiskBytes(t.Context(), cell); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing cell: %v", err)
	}
}

// Regression test for ubu1's recurring "measure workspace cells: DeadlineExceeded"
// warnings: measuring N workspace cells must run concurrently within cellMeasureWait
// instead of summing each disk usage RPC serially into a 5s wall-clock timeout.
func TestMeasureCellsRunsConcurrentlyWithinBudget(t *testing.T) {
	origWait := cellMeasureWait
	cellMeasureWait = 350 * time.Millisecond
	t.Cleanup(func() { cellMeasureWait = origWait })

	cells := make(map[string]*pb.CladefsCell, 8)
	for i := range 8 {
		cells[fmt.Sprintf("ws-%d", i)] = &pb.CladefsCell{Tenant: 0, Cell: uint64(i + 1)}
	}
	got := measureCellsWith(t.Context(), cells, func(ctx context.Context, cell *pb.CladefsCell) (int64, error) {
		select {
		case <-time.After(100 * time.Millisecond):
			return int64(cell.GetCell() << 20), nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}, nil)
	if len(got) != len(cells) {
		t.Fatalf("measured %d/%d cells within %v (want all %d measured concurrently)", len(got), len(cells), cellMeasureWait, len(cells))
	}
	for i := range 8 {
		want := int64(uint64(i+1) << 20)
		if got[fmt.Sprintf("ws-%d", i)] != want {
			t.Fatalf("ws-%d = %d, want %d", i, got[fmt.Sprintf("ws-%d", i)], want)
		}
	}
}

func TestMeasureCellsSkipsGoneWorkspacesOnNotFound(t *testing.T) {
	t.Parallel()
	cells := map[string]*pb.CladefsCell{
		"live": {Tenant: 0, Cell: 1},
		"gone": {Tenant: 0, Cell: 2},
	}
	var checked []string
	got := measureCellsWith(
		t.Context(),
		cells,
		func(_ context.Context, cell *pb.CladefsCell) (int64, error) {
			if cell.GetCell() == 2 {
				return 0, fmt.Errorf("cladefs get disk usage: %w", storage.ErrNotFound)
			}
			return 4096, nil
		},
		func(id string, _ *pb.CladefsCell) bool {
			checked = append(checked, id)
			return id == "gone"
		},
	)
	if len(got) != 1 || got["live"] != 4096 {
		t.Fatalf("got = %v, want only live=4096", got)
	}
	if len(checked) != 1 || checked[0] != "gone" {
		t.Fatalf("isGone checked %v, want [gone]", checked)
	}
}

func TestMeasureCellsSkipsSwappedOrFailedWorkspaceCell(t *testing.T) {
	t.Parallel()
	// Workspace "swapped" moved from cell 10 -> cell 11 (e.g. after capture or
	// snapshot replaced its ephemeral cell); workspace "failed" transitioned to
	// failedWS. Measuring their stale cell IDs returns ErrNotFound and must be
	// treated as gone rather than logged as a measurement failure.
	cells := map[string]*pb.CladefsCell{
		"swapped": {Tenant: 0, Cell: 10},
		"failed":  {Tenant: 0, Cell: 20},
		"live":    {Tenant: 0, Cell: 30},
	}
	cur := map[string]*workspace{
		"swapped": {rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "swapped", State: idle, CladefsCell: &pb.CladefsCell{Tenant: 0, Cell: 11}}}},
		"failed":  {rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "failed", State: failedWS, CladefsCell: &pb.CladefsCell{Tenant: 0, Cell: 20}}}},
		"live":    {rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "live", State: idle, CladefsCell: &pb.CladefsCell{Tenant: 0, Cell: 30}}}},
	}
	isGone := func(id string, cell *pb.CladefsCell) bool {
		w, ok := cur[id]
		if !ok || w.ws().State == released || w.ws().State == failedWS || w.releasing {
			return true
		}
		c := w.ws().GetCladefsCell()
		return c == nil || c.GetTenant() != cell.GetTenant() || c.GetCell() != cell.GetCell()
	}
	var suppressed int
	got := measureCellsWith(
		t.Context(),
		cells,
		func(_ context.Context, cell *pb.CladefsCell) (int64, error) {
			if cell.GetCell() == 30 {
				return 8192, nil
			}
			return 0, fmt.Errorf("cladefs get disk usage: %w", storage.ErrNotFound)
		},
		func(id string, cell *pb.CladefsCell) bool {
			if isGone(id, cell) {
				suppressed++
				return true
			}
			return false
		},
	)
	if suppressed != 2 {
		t.Fatalf("suppressed = %d, want 2 (swapped + failed)", suppressed)
	}
	if len(got) != 1 || got["live"] != 8192 {
		t.Fatalf("got = %v, want only live=8192", got)
	}
}
