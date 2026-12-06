package worker

import (
	"context"
	"fmt"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// A workspace's disk is what cladefsd charges its cell against its allowance,
// which a write past it is refused by (ENOSPC): several times what it holds
// while its writes are unframed, so placing forks by bytes held alone sent
// them where they ran out. A daemon older than reporting the charge gives
// what the cell holds of its own.
func TestCellDiskIsWhatCladefsdCharges(t *testing.T) {
	if got := cellDiskBytes(&cladefsdv1.StatCellResponse{Own: 1 << 30, DiskBytes: 1 << 30, DiskChargedBytes: 3 << 30}); got != 3<<30 {
		t.Fatalf("cell disk = %d, want the 3 GiB charged, not the 1 GiB held", got)
	}
	if got := cellDiskBytes(&cladefsdv1.StatCellResponse{Own: 1 << 30}); got != 1<<30 {
		t.Fatalf("cell disk from a daemon reporting no charge = %d, want the 1 GiB held", got)
	}
}

// Regression test for ubu1's recurring "measure workspace cells: DeadlineExceeded"
// warnings: measuring N workspace cells must run concurrently within cellMeasureWait
// instead of summing each slow StatCell RPC serially into a 5s wall-clock timeout.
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
	})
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
