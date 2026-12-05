package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
)

// Deleting a cell from the shared bucket (Store.DeleteBucketCell: drop,
// take, delete) is retried by whoever asks for it on every heartbeat or
// sweep, so a cell cladefsd cannot take must not be asked for again at once:
// on ubu1 (2026-11-29, board 14865) two retired base cells' TakeCell answered
// ESTALE, then hung, and a fresh attempt every ~15 s piled up hung calls in
// cladefsd (686 at its drain) until it stopped flushing and reaching its
// bucket, and every workspace on the node hung with it. So each cell's
// failures back off, from deleteBackoffBase doubling to deleteBackoffMax,
// one attempt per cell at a time, and after deleteMaxTries the cell is given
// up on, loudly: left in the bucket, rather than retried forever.
const (
	deleteBackoffBase = time.Minute
	deleteBackoffMax  = time.Hour
	deleteMaxTries    = 8
)

// errDeleteDeferred is a delete not tried now: the cell's last attempt
// failed too recently, or one is in flight.
var errDeleteDeferred = errors.New("deferred: an earlier delete of the cell failed or is still running")

// errDeleteGivenUp is a delete given up on after deleteMaxTries failures.
var errDeleteGivenUp = errors.New("given up")

type deleteTry struct {
	failures int
	next     time.Time
	inFlight bool
}

// bucketCellDeletes paces deletes of cells from the shared bucket (above).
// The zero value is ready.
type bucketCellDeletes struct {
	mu    sync.Mutex
	tries map[[2]uint64]*deleteTry
}

// delete deletes (tenant, cell) from the bucket unless an attempt for it is
// in flight or backing off (errDeleteDeferred). A failure wraps
// errDeleteGivenUp once it is the cell's last try: the caller then stops
// asking.
func (d *bucketCellDeletes) delete(ctx context.Context, store *cladefs.Store, tenant, cell, fencingToken uint64, now time.Time) error {
	key := [2]uint64{tenant, cell}
	d.mu.Lock()
	if d.tries == nil {
		d.tries = map[[2]uint64]*deleteTry{}
	}
	t := d.tries[key]
	if t == nil {
		t = &deleteTry{}
		d.tries[key] = t
	}
	if t.inFlight || now.Before(t.next) {
		d.mu.Unlock()
		return errDeleteDeferred
	}
	t.inFlight = true
	d.mu.Unlock()

	err := store.DeleteBucketCell(ctx, tenant, cell, fencingToken)

	d.mu.Lock()
	defer d.mu.Unlock()
	t.inFlight = false
	if err == nil {
		delete(d.tries, key)
		return nil
	}
	if errors.Is(err, cladefs.ErrRemovedCellKind) {
		delete(d.tries, key)
		slog.Warn("giving up deleting a legacy removed-kind cell from the shared bucket; it stays there", "tenant", tenant, "cell", cell, "err", err)
		return fmt.Errorf("%w: %w", errDeleteGivenUp, err)
	}
	t.failures++
	if t.failures >= deleteMaxTries {
		delete(d.tries, key)
		slog.Error("giving up deleting a cell from the shared bucket; it stays there", "tenant", tenant, "cell", cell, "tries", t.failures, "err", err)
		return fmt.Errorf("%w after %d tries: %w", errDeleteGivenUp, t.failures, err)
	}
	backoff := deleteBackoffBase << (t.failures - 1)
	if backoff > deleteBackoffMax || backoff <= 0 {
		backoff = deleteBackoffMax
	}
	t.next = now.Add(backoff)
	return fmt.Errorf("%w (next try in %s)", err, backoff)
}
