package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
)

const (
	defaultBaseRetireGrace  = 5 * time.Minute
	retiredBasesFile        = "retired-bases.json"
	baseBuildUploadInterval = 15 * time.Second
	// captureUploadInterval is the cladefsd per-cell upload interval for
	// capture-enabled workspaces. Matching baseBuildUploadInterval streams
	// committed extents incrementally to the bucket as long-running builds
	// progress (rather than buffering everything locally and uploading all at
	// once at the end), so crashes partway through preserve progress in R2 and
	// can be resumed on any compatible node.
	captureUploadInterval = baseBuildUploadInterval
)

type retiredBase struct {
	Tenant      uint64    `json:"tenant"`
	Cell        uint64    `json:"cell"`
	BaseID      string    `json:"baseId,omitempty"`
	RetireAfter time.Time `json:"retireAfter"`
}

// baseRetirer tracks this node's superseded base image cells and deletes them
// after a short grace window so forks under way finish before the old cell
// head is marked deleted for cladefs-gc (hotbed question 537). Project bases
// are not its: the controller retires those (HeartbeatResponse.retire_bases).
type baseRetirer struct {
	mu       sync.Mutex
	sweepMu  sync.Mutex
	grace    time.Duration // <=0 uses defaultBaseRetireGrace; set explicit tiny/negative via override
	graceSet bool
	cacheDir string
	pending  []retiredBase
	deletes  *bucketCellDeletes // paces deletes; shared with heldBases
}

// deleter is r's bucketCellDeletes, made on first use when none was given.
func (r *baseRetirer) deleter() *bucketCellDeletes {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deletes == nil {
		r.deletes = &bucketCellDeletes{}
	}
	return r.deletes
}

func (r *baseRetirer) setGrace(d time.Duration) {
	r.mu.Lock()
	r.grace = d
	r.graceSet = true
	r.mu.Unlock()
}

func (r *baseRetirer) gracePeriodLocked() time.Duration {
	if r.graceSet {
		return r.grace
	}
	return defaultBaseRetireGrace
}

// forgetAll drops every base cell waiting to retire: cells of a bucket the
// node's daemon no longer keeps its cells in, which deleting would delete
// another cell there, or none.
func (r *baseRetirer) forgetAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = nil
}

func (r *baseRetirer) load(cacheDir string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cacheDir = cacheDir
	if cacheDir == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(cacheDir, retiredBasesFile))
	if err != nil {
		return
	}
	var saved []retiredBase
	if json.Unmarshal(raw, &saved) == nil {
		// Project bases are the controller's to retire now (another node may
		// hold one this node replaced): keep only base images.
		for _, b := range saved {
			if strings.HasPrefix(b.BaseID, "baseimage-") {
				r.pending = append(r.pending, b)
			} else {
				slog.Info("leaving project base cell to the controller to retire", "baseId", b.BaseID, "cell", b.Cell)
			}
		}
	}
}

func (r *baseRetirer) saveLocked() {
	if r.cacheDir == "" {
		return
	}
	if err := writeJSONAtomic(filepath.Join(r.cacheDir, retiredBasesFile), r.pending); err != nil {
		slog.Warn("save the base cells waiting to retire", "dir", r.cacheDir, "err", err)
	}
}

// enqueue schedules (tenant, cell) for bucket deletion after the grace period.
// Duplicate entries are ignored so the original RetireAfter is preserved.
func (r *baseRetirer) enqueue(tenant, cell uint64, baseID string, now time.Time) {
	if cell == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.pending {
		if p.Tenant == tenant && p.Cell == cell {
			return
		}
	}
	r.pending = append(r.pending, retiredBase{
		Tenant:      tenant,
		Cell:        cell,
		BaseID:      baseID,
		RetireAfter: now.Add(r.gracePeriodLocked()),
	})
	r.saveLocked()
}

// sweep deletes any pending retired base cells whose grace window has elapsed.
// Cells that fail transiently stay queued for the next sweep. Concurrent sweeps
// return immediately so two callers never collide.
func (r *baseRetirer) sweep(ctx context.Context, store *cladefs.Store, now time.Time) {
	if store == nil {
		return
	}
	if !r.sweepMu.TryLock() {
		return
	}
	defer r.sweepMu.Unlock()
	r.mu.Lock()
	var due []retiredBase
	for _, p := range r.pending {
		if !p.RetireAfter.After(now) {
			due = append(due, p)
		}
	}
	r.mu.Unlock()
	if len(due) == 0 {
		return
	}

	deletes := r.deleter()
	deleted := make(map[[2]uint64]bool, len(due))
	for _, entry := range due {
		err := deletes.delete(ctx, store, entry.Tenant, entry.Cell, 0, now)
		switch {
		case errors.Is(err, errDeleteDeferred):
			continue
		case errors.Is(err, errDeleteGivenUp):
			if errors.Is(err, cladefs.ErrRemovedCellKind) {
				slog.Warn("retire superseded R2 base cell: legacy removed cell kind; dropping from retry queue",
					"baseId", entry.BaseID, "tenant", entry.Tenant, "cell", entry.Cell, "err", err)
			} else {
				slog.Error("retire superseded R2 base cell: given up; it stays in the bucket",
					"baseId", entry.BaseID, "tenant", entry.Tenant, "cell", entry.Cell, "err", err)
			}
		case err != nil:
			slog.Warn("retire superseded R2 base cell failed; will retry",
				"baseId", entry.BaseID, "tenant", entry.Tenant, "cell", entry.Cell, "err", err)
			continue
		default:
			slog.Info("retired superseded R2 base cell",
				"baseId", entry.BaseID, "tenant", entry.Tenant, "cell", entry.Cell)
		}
		deleted[[2]uint64{entry.Tenant, entry.Cell}] = true
	}
	if len(deleted) == 0 {
		return
	}

	r.mu.Lock()
	kept := r.pending[:0]
	for _, p := range r.pending {
		if !deleted[[2]uint64{p.Tenant, p.Cell}] {
			kept = append(kept, p)
		}
	}
	r.pending = kept
	r.saveLocked()
	r.mu.Unlock()
}

const maxCachedBaseImages = 8

type baseImageMeta struct {
	Image      string `json:"image,omitempty"`
	LastUsedAt int64  `json:"last_used_at,omitempty"`
	// Shared is true when this base image cell is published in or adopted from
	// the controller's cluster-wide os-base-image cache. Workers evict their
	// local cache file without calling DeleteBucketCell so a single node can
	// never delete a cell peer workers still reference; CladeFS R2 GC reclaims
	// it once superseded in controller metadata and unreferenced.
	Shared bool `json:"shared,omitempty"`
}

type cachedBaseImageRecord struct {
	cladefs.CellRef
	baseImageMeta
}

type supersededBaseImage struct {
	key      string
	ref      cladefs.CellRef
	keepFile bool // true when key itself was overwritten with a newer cell
	shared   bool // true when owned by the cluster-wide controller OS base image cache
}

// baseImageSlot groups base image keys belonging to the same logical OS image
// tag (e.g. "public.ecr.aws/debian/debian:trixie-slim" vs
// "public.ecr.aws/ubuntu/ubuntu:24.04") by stripping any "@sha256:..." content
// digest. Rebuilding the same slot (digest, provisioner, DNS, or disk change)
// retires its previous cell, while distinct OS images stay cached side by side.
func baseImageSlot(image string) string {
	image = strings.TrimSpace(image)
	if i := strings.IndexByte(image, '@'); i > 0 {
		image = image[:i]
	}
	return image
}

// collectSupersededBaseImages removes cached base images that are actually
// superseded by storing keepKey (for keepImage/keepCell) and returns them for
// cache-file cleanup and deferred R2 retirement:
//  1. An older cell previously cached under keepKey itself.
//  2. Any other key in the same non-empty baseImageSlot(keepImage), without
//     evicting unrelated OS images (e.g. ubuntu:24.04 for CI vs debian:trixie
//     for project workspaces).
//  3. Least-recently-used entries beyond maxKeep (defaults to
//     maxCachedBaseImages).
//
// Caller must hold the map lock.
func collectSupersededBaseImages(
	baseImages map[string]cladefs.CellRef,
	meta map[string]baseImageMeta,
	keepKey, keepImage string,
	keepCell uint64,
	maxKeep int,
) []supersededBaseImage {
	if maxKeep <= 0 {
		maxKeep = maxCachedBaseImages
	}
	var out []supersededBaseImage
	if oldRef, ok := baseImages[keepKey]; ok && oldRef.Cell > 0 && oldRef.Cell != keepCell {
		out = append(out, supersededBaseImage{key: keepKey, ref: oldRef, keepFile: true, shared: meta[keepKey].Shared})
	}
	keepSlot := baseImageSlot(keepImage)
	var remaining []string
	for oldKey, oldRef := range baseImages {
		if oldKey == keepKey {
			continue
		}
		if keepSlot != "" && baseImageSlot(meta[oldKey].Image) == keepSlot {
			if oldRef.Cell > 0 && oldRef.Cell != keepCell {
				out = append(out, supersededBaseImage{key: oldKey, ref: oldRef, shared: meta[oldKey].Shared})
			}
			delete(baseImages, oldKey)
			delete(meta, oldKey)
			continue
		}
		remaining = append(remaining, oldKey)
	}
	if excess := len(remaining) + 1 - maxKeep; excess > 0 {
		slices.SortFunc(remaining, func(a, b string) int {
			if c := cmp.Compare(meta[a].LastUsedAt, meta[b].LastUsedAt); c != 0 {
				return c
			}
			return cmp.Compare(a, b)
		})
		for _, oldKey := range remaining[:excess] {
			oldRef := baseImages[oldKey]
			if oldRef.Cell > 0 && oldRef.Cell != keepCell {
				out = append(out, supersededBaseImage{key: oldKey, ref: oldRef, shared: meta[oldKey].Shared})
			}
			delete(baseImages, oldKey)
			delete(meta, oldKey)
		}
	}
	return out
}

// retireSupersededBaseImages removes stale baseimage-<key>.json cache files and
// enqueues non-shared R2 cells for deferred deletion after the grace window.
func retireSupersededBaseImages(cacheDir string, superseded []supersededBaseImage, retirer *baseRetirer, now time.Time) {
	for _, old := range superseded {
		if cacheDir != "" && !old.keepFile {
			_ = os.Remove(filepath.Join(cacheDir, "baseimage-"+old.key+".json"))
		}
		if old.shared {
			continue
		}
		retirer.enqueue(old.ref.Tenant, old.ref.Cell, "baseimage-"+old.key, now)
	}
}
