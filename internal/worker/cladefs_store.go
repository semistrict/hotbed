package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	workerdb "github.com/semistrict/hotbed/internal/worker/db/gen"
)

// cladefsBucketMeta is the worker database's meta key recording the bucket
// its cladefs backend's cells were in (cladefsBackend.StoreBucket), so a
// worker whose daemon moved to another bucket knows the cells it recorded
// name nothing there, or other nodes' cells.
const cladefsBucketMeta = "cladefs_bucket"

// cladefsStoreMoved reports whether the cladefs backend's daemon keeps its
// cells in another bucket than the one this database recorded them in: a
// Mac's machined moved off the bucket of its own it kept them in before
// (none recorded), onto the cluster's. Never for a backend not told its
// bucket (StoreBucket ""), as Firecracker's is not.
func (e *Engine) cladefsStoreMoved() (bool, error) {
	b := e.cladefs()
	if b == nil || b.StoreBucket() == "" {
		return false, nil
	}
	was, err := e.db.meta(cladefsBucketMeta)
	if err != nil {
		return false, err
	}
	return was != b.StoreBucket(), nil
}

// leaveCladefsStore forgets the cells the worker recorded in the bucket its
// daemon left: the backend's caches of them (cladefsBackend.forgetStore); the
// workspaces running on one, which fail, as their cell is not there; and the
// bases built in one, which go stale. It never deletes one: its ID may be
// another node's cell in the bucket the daemon is on now. The bucket is
// recorded last, so a worker that stops midway forgets them again.
func (e *Engine) leaveCladefsStore() error {
	b := e.cladefs()
	bucket := b.StoreBucket()
	slog.Warn("cladefs daemon keeps its cells in another bucket: forgetting the cells recorded in the one before", "bucket", bucket)
	b.forgetStore()
	e.mu.Lock()
	for _, w := range e.workspaces {
		ws := w.ws()
		if ws.GetCladefsCell() == nil {
			continue
		}
		ws.CladefsCell = nil
		if wsHasVolume(ws.State) || ws.State == preparing {
			ws.State = failedWS
			ws.Reason = "its cell was in the cladefs bucket this node's daemon left; a new workspace forks the cluster's base"
			ws.LastActiveAt = e.nowMs()
		}
		e.saveWorkspace(w, change{what: "failed", detail: ws.Reason})
	}
	for _, base := range e.bases {
		if base.GetCladefsCell() == nil {
			continue
		}
		base.CladefsCell = nil
		if base.State == warm {
			base.State = stale
		}
		e.saveBase(base, change{what: "stale", detail: fmt.Sprintf("base %s was in the cladefs bucket this node's daemon left", base.Id)})
	}
	e.mu.Unlock()
	return e.db.setMeta(cladefsBucketMeta, bucket)
}

// meta is key's value in the database's meta table, "" if it has none.
func (d *db) meta(key string) (string, error) {
	v, err := d.q.GetMeta(context.Background(), key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// setMeta sets key's value in the database's meta table.
func (d *db) setMeta(key, value string) error {
	ctx := context.Background()
	if err := d.q.InsertMetaIgnore(ctx, workerdb.InsertMetaIgnoreParams{Key: key, Value: value}); err != nil {
		return err
	}
	return d.q.UpdateMeta(ctx, workerdb.UpdateMetaParams{Value: value, Key: key})
}
