package worker

import (
	"testing"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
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
