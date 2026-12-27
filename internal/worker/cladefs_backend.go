package worker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	"github.com/semistrict/hotbed/internal/daemonlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
	"google.golang.org/protobuf/proto"
)

// cladefsBackend is a node's cladefs VM runtime: workspaces on cells forked
// from R2-backed project bases, built by the node or shared by the cluster,
// running each workspace in a microVM on its cell (*VMBackend).
type cladefsBackend interface {
	// Kind is the runtime its workspaces have (runtime.KindVM).
	Kind() string
	DefaultRuntime() string
	Runtimes() []string
	// RuntimesForHeartbeat is the runtimes to advertise now: none while the
	// backend cannot take workspaces.
	RuntimesForHeartbeat() []string
	HeartbeatMeta() (peerAddr string, incarnation uint64, held []*pb.SharedBase, retired []*pb.CladefsCell)
	PeerSite() string
	// SampleObjectStore samples its cladefsd's counters; nil, nil before it
	// has a cladefsd to ask, and the error when cladefsd did not answer.
	SampleObjectStore(ctx context.Context) (*pb.ObjectStoreStats, error)
	ApplyHeartbeat(ctx context.Context, scopedPeers []*pb.CladefsPeerEndpoint, legacyPeers []string, decommission []uint64, retire []*pb.CladefsCell)
	heldBases() *heldBases
	labels() cladefsLabels
	baseKeyFor(spec baseimage.Spec) string
	tenantID() uint64
	// StoreBucket is the bucket its daemon keeps the cells in, when the
	// worker is told it (a Mac's machined, which hotbed's daemon
	// configures); "" when it is not.
	StoreBucket() string
	// secretsFiles are the files its daemon's cladefs secrets are kept in;
	// false if the worker is not told them (a machined an older daemon of
	// hotbed's started).
	secretsFiles() (cladefsconf.Files, bool)
	currentStore() *cladefs.Store
	// forgetStore forgets every cell it recorded (base images, held project
	// bases, base cells retiring) for a daemon now on another bucket, where
	// their IDs name nothing, or another node's cells.
	forgetStore()

	EnsureProvisionedBaseImage(ctx context.Context, spec baseimage.Spec, prov baseimage.Provisioner) (cladefs.CellRef, error)
	forgetBaseImage(key string, cell uint64)
	ensureProjectBase(ctx context.Context, p *pb.HostedProject, heads map[string]string, shared *pb.SharedBase,
		spec baseimage.Spec, prov baseimage.Provisioner, sandboxEnv []string, onBaseTarget func(baseID string),
		runFreshen managedFreshenRunner, opts ensureBaseOpts) (ensureBaseResult, error)
	// resumeProjectBase finishes b, the build rec records, which a restart
	// left running (Engine.resumeBaseBuildLocked). Call with its project's
	// lock (heldBases.lock) held.
	resumeProjectBase(ctx context.Context, rec *pb.BaseBuildRecord, b *baseBuild, opts ensureBaseOpts) (ensureBaseResult, error)
	// reopenBaseBuild takes up the build rec records again after a worker
	// restart (cladefsPeer.reopenBaseBuild).
	reopenBaseBuild(ctx context.Context, rec *pb.BaseBuildRecord) (cell baseBuildCell, running bool, err error)

	// PrepareWorkspace forks baseRef into the cell wsID runs on. When
	// captureBase is true, it opens a bucket-backed cell with
	// captureUploadInterval (15s) so writes upload incrementally to R2;
	// otherwise it opens a local-only ephemeral cell (0 R2 bytes).
	PrepareWorkspace(ctx context.Context, wsID string, baseRef cladefs.CellRef, fencingToken uint64, captureBase bool) (*pb.CladefsCell, error)
	// ResumeCaptureWorkspace takes over an existing persistent bucket-backed
	// capture cell in-place with a fresh fencing token and captureUploadInterval.
	ResumeCaptureWorkspace(ctx context.Context, wsID string, cellRef cladefs.CellRef, fencingToken uint64) (*pb.CladefsCell, error)
	// SetPreserveCaptureCell marks whether wsID's uncaptured bucket-backed cell
	// must be synced + dropped locally (never deleted from R2) on release.
	SetPreserveCaptureCell(wsID string, preserve bool)
	// CaptureWorkspaceBase quiesces wsID's VM/mount, promotes its ephemeral cell
	// into its home bucket if needed, versions and syncs it as the project's new
	// warm base, holds it for future forks, drops the bucket cell's local copy,
	// and replaces wsID's backing cell with an ephemeral fork of the new version
	// so subsequent commands stay local-only. meta says what the base is built
	// for and from; its Ref and BaseID are the capture's to set.
	CaptureWorkspaceBase(ctx context.Context, wsID, project string, fencingToken uint64, meta *projectBase) (*projectBase, *pb.CladefsCell, error)
	// CellOwnBytes returns the bytes of extents newly written by cell (excluding
	// inherited base extents), used to detect substantial builds worth
	// retroactively promoting as a warm base.
	CellOwnBytes(ctx context.Context, cell *pb.CladefsCell) (uint64, error)
	// PrepareWorkspaceSnapshot pre-copies sealed extents of wsID's ephemeral
	// cell to its home bucket while the workspace continues running.
	PrepareWorkspaceSnapshot(ctx context.Context, wsID string, fencingToken uint64) (tenant, cell uint64, err error)
	// SnapshotWorkspace quiesces wsID's VM/mount, promotes its ephemeral cell
	// into its home bucket if needed, versions and syncs it durably (keepLast=0),
	// drops the local bucket copy, and either detaches wsID (release=true) or
	// forks a fresh ephemeral child cell for wsID (release=false).
	SnapshotWorkspace(ctx context.Context, wsID string, fencingToken uint64, release bool) (*workspaceSnapshotResult, error)
	// DeleteSnapshotCell deletes a durable snapshot's bucket cell.
	DeleteSnapshotCell(ctx context.Context, cell *pb.CladefsCell) error
	// DeleteWorkspace deletes the cell wsID ran on, once nothing runs on it.
	DeleteWorkspace(ctx context.Context, wsID string) error
	// CellDiskBytes is the disk cell takes of the node's: what cladefsd
	// charges it against its disk allowance (what it took, reserve for what
	// its writes may still add, and writes admitted but not landed), the
	// figure a write past the allowance is refused by.
	CellDiskBytes(ctx context.Context, cell *pb.CladefsCell) (int64, error)
	// GovernedDisk is the disk its daemon's governor allows the cells, summed
	// over the disks that take writes.
	GovernedDisk(ctx context.Context) (governedDisk, error)
	// RestoreWorkspaceCell notes the cell a saved workspace record names,
	// for a worker that restarted.
	RestoreWorkspaceCell(wsID string, cell *pb.CladefsCell, captureBase, preserveCapture bool)

	// StopAllForUpgrade stops what uses cladefsd before it restarts;
	// ReconnectCladefs reconnects once it is back.
	StopAllForUpgrade(ctx context.Context) error
	ReconnectCladefs(ctx context.Context) (uint64, error)
	applyConfig(cfg statedir.WorkerConfig)
	Close() error
}

// cladefs returns the node's cladefs VM backend, or nil when it runs none.
func (e *Engine) cladefs() cladefsBackend { return e.cfg.cladefs() }

// cladefsLabels is how a backend's workspaces are described in their
// records, events and feed.
type cladefsLabels struct {
	base      string // the base a workspace names while it prepares
	preparing string // its reason while it prepares
	created   string // the created event's detail
	failed    string // what its failure reason starts with
	ready     string // what is ready, in the ready event
	feed      string // the feed's word for it
}

// cladefsFlavor is what tells the two backends apart where they otherwise
// do the same.
type cladefsFlavor struct {
	kind      string // runtime.KindVM or runtime.KindCladefs
	label     string // in errors: "VM" or "cladefs FUSE"
	recipeTag string // salts the project base recipe
	baseIDTag string // in base IDs: <project>-<tag>-<recipe>
	cacheName string // the base cache directory under the worker's
	openPhase string // the freshen phase that readies a base build's fork
	ws        cladefsLabels
}

var (
	vmFlavor = cladefsFlavor{
		kind: runtime.KindVM, label: "VM", recipeTag: "vm-v2", baseIDTag: "vm",
		cacheName: "vm-bases", openPhase: "take_cell",
		ws: cladefsLabels{
			base: "vm-base", preparing: "preparing Firecracker VM base", created: "cladefs + Firecracker VM",
			failed: "could not start Firecracker VM", ready: "Firecracker VM", feed: "vm",
		},
	}
)

// cladefsPeer is what a backend does its own way, which its cladefsCore
// asks of it.
type cladefsPeer interface {
	// settings is its current tenant and cladefs peer address.
	settings() cladefsSettings
	// baseKey names the provisioned base image for spec on this node.
	baseKey(spec baseimage.Spec) string
	// provisionBaseImage builds the base image key from spec, returning
	// its cell unversioned and with nothing using it.
	provisionBaseImage(ctx context.Context, key string, spec baseimage.Spec, prov baseimage.Provisioner) (cladefs.CellRef, error)
	// lookupSharedBaseImage checks whether the controller already caches a
	// provisioned OS base image cell for (key, spec.Arch) built by a peer worker.
	lookupSharedBaseImage(ctx context.Context, key string, spec baseimage.Spec) (cladefs.CellRef, bool)
	// publishSharedBaseImage publishes ref into the controller's shared OS base
	// image cache (first-write-wins unless forceReplace is true) and returns the
	// canonical cached cell when the controller accepted the publish.
	publishSharedBaseImage(ctx context.Context, key string, spec baseimage.Spec, ref cladefs.CellRef, forceReplace bool) (cladefs.CellRef, bool)
	// prepareBaseBuild readies the node to build base baseID.
	prepareBaseBuild(ctx context.Context, baseID string) error
	// openBaseBuild readies fork, a fresh fork in the bucket, to build b on,
	// cleaning it up itself should it fail.
	openBaseBuild(ctx context.Context, fork cladefs.CellRef, b baseBuildTarget) (baseBuildCell, error)
	// reopenBaseBuild takes up the build rec records again after a worker
	// restart, saying whether what ran its freshen is running still.
	reopenBaseBuild(ctx context.Context, rec *pb.BaseBuildRecord) (cell baseBuildCell, running bool, err error)
}

type cladefsSettings struct {
	tenant   uint64
	peerAddr string
	peerSite string
}

// baseBuildTarget is the project base a build makes.
type baseBuildTarget struct {
	project string
	baseID  string
	spec    baseimage.Spec
}

// baseBuildCell is a project base build's cell, as the backend runs the
// build's freshen on it.
type baseBuildCell interface {
	// ref is the cell, unversioned.
	ref() cladefs.CellRef
	// freshen fills in where spec's freshen runs.
	freshen(spec *managedFreshenSpec)
	// finish ends what ran the freshen, once it ended (ran: it succeeded),
	// leaving the cell ready to version when ran; it returns the seconds
	// that took toward finalizing the base.
	finish(ctx context.Context, h *managedFreshenHandle, ran bool) (float64, error)
	// discard gives the cell up after the build failed.
	discard(ctx context.Context)
}

type promoCellKey struct {
	tenant uint64
	cell   uint64
}

// cladefsCore is what both cladefs backends keep and do alike: the cladefsd
// connection and its link, the provisioned base images, the project bases
// held, the base cells retiring, and the project base build pipeline.
type cladefsCore struct {
	cladefsFlavor
	peer        cladefsPeer
	workerDir   string
	store       atomic.Pointer[cladefs.Store]
	link        cladefsdLink
	metricsWarn daemonlog.RepeatLimiter
	// metricsURL is the host cladefsd's Prometheus endpoint, empty where
	// none serves one (machined embeds its daemon; tests run none).
	metricsURL string

	baseMu              ctxLock   // serializes base image provisioning (context-cancelable)
	held                heldBases // the project bases this node hands out
	retirer             baseRetirer
	imagesMu            sync.Mutex
	baseImages          map[string]cladefs.CellRef // baseKey -> R2 base image cell; guarded by imagesMu
	baseImageMeta       map[string]baseImageMeta   // baseKey -> image slot + LRU timestamp; guarded by imagesMu
	goneBaseImages      map[string]uint64          // baseKey -> cell ID observed gone from R2; guarded by imagesMu
	publishedBaseImages map[string]uint64          // baseKey -> cell ID confirmed published to controller; guarded by imagesMu

	promoMu        sync.Mutex
	preparedPromo  map[promoCellKey]bool          // cells with an active cladefsd PrepareEphemeralPromotion
	preparingPromo map[promoCellKey]chan struct{} // in-flight PrepareEphemeralPromotion calls
}

func newCladefsCore(flavor cladefsFlavor, peer cladefsPeer, workerDir string) cladefsCore {
	deletes := &bucketCellDeletes{}
	return cladefsCore{
		cladefsFlavor: flavor, peer: peer, workerDir: workerDir,
		baseImages: map[string]cladefs.CellRef{}, baseImageMeta: map[string]baseImageMeta{},
		held: heldBases{deletes: deletes}, retirer: baseRetirer{deletes: deletes},
		preparedPromo: map[promoCellKey]bool{}, preparingPromo: map[promoCellKey]chan struct{}{},
	}
}

func (c *cladefsCore) currentStore() *cladefs.Store { return c.store.Load() }

func (c *cladefsCore) Kind() string                   { return c.kind }
func (c *cladefsCore) DefaultRuntime() string         { return c.kind }
func (c *cladefsCore) Runtimes() []string             { return []string{c.kind} }
func (c *cladefsCore) RuntimesForHeartbeat() []string { return c.Runtimes() }
func (c *cladefsCore) heldBases() *heldBases          { return &c.held }
func (c *cladefsCore) labels() cladefsLabels          { return c.ws }
func (c *cladefsCore) baseKeyFor(spec baseimage.Spec) string {
	return c.peer.baseKey(spec.Normalized())
}
func (c *cladefsCore) tenantID() uint64 {
	if st := c.currentStore(); st != nil {
		return st.TenantID()
	}
	return c.peer.settings().tenant
}

func (c *cladefsCore) CellDiskBytes(ctx context.Context, cell *pb.CladefsCell) (int64, error) {
	st := c.currentStore()
	if st == nil {
		return 0, errors.New("no cladefsd connection")
	}
	charged, err := st.CellDiskCharge(ctx, cell.GetTenant(), cell.GetCell())
	if err != nil {
		return 0, err
	}
	if charged > math.MaxInt64 {
		return 0, fmt.Errorf("cell disk charge %d overflows int64", charged)
	}
	return int64(charged), nil
}

// CellOwnBytes returns the bytes of extents owned (newly written) by cell,
// excluding inherited base extents.
func (c *cladefsCore) CellOwnBytes(ctx context.Context, cell *pb.CladefsCell) (uint64, error) {
	if cell.GetCell() == 0 {
		return 0, nil
	}
	st := c.currentStore()
	if st == nil {
		return 0, errors.New("no cladefsd connection")
	}
	res, err := st.StatCell(ctx, cell.GetTenant(), cell.GetCell())
	if err != nil {
		return 0, err
	}
	return res.GetOwn(), nil
}

// governedDisk is the disk cladefsd's governor allows its cells (allowance:
// the disks' free space and what the daemon holds, less their headroom) and
// what they commit of it: what their files take, and reserve for what their
// own work may still add (a multiple of what they hold unframed or in open
// extents). A write past the allowance is refused, ENOSPC to the VM's guest,
// however much the disk has free.
type governedDisk struct {
	allowance, committed int64
}

// spare is what the cells may still commit.
func (g governedDisk) spare() int64 { return max(0, g.allowance-g.committed) }

func (c *cladefsCore) GovernedDisk(ctx context.Context) (governedDisk, error) {
	st := c.currentStore()
	if st == nil {
		return governedDisk{}, errors.New("no cladefsd connection")
	}
	res, err := st.ListDisks(ctx)
	if err != nil {
		return governedDisk{}, err
	}
	var g governedDisk
	for _, d := range res.GetDisks() {
		if d.GetPlacement() == cladefsdv1.DiskPlacementMode_DISK_PLACEMENT_READ_ONLY || d.GetState() == cladefsdv1.DiskHealthMode_DISK_HEALTH_OFFLINE {
			continue
		}
		allowance := d.GetAllowanceBytes()
		if capBytes := d.GetCapBytes(); capBytes > 0 {
			allowance = min(allowance, capBytes)
		}
		g.allowance += int64(allowance)
		g.committed += int64(d.GetCellsBytes() + d.GetReservedBytes())
	}
	return g, nil
}

func (c *cladefsCore) RestoreWorkspaceCell(string, *pb.CladefsCell, bool, bool) {}
func (c *cladefsCore) SetPreserveCaptureCell(string, bool)                      {}

// HeartbeatMeta returns the cladefs peer address, incarnation, the project
// bases held here and the base cells retired since, for HeartbeatRequest.
func (c *cladefsCore) HeartbeatMeta() (peerAddr string, incarnation uint64, held []*pb.SharedBase, retired []*pb.CladefsCell) {
	held, retired = c.held.report(c.kind)
	return c.peer.settings().peerAddr, c.link.Incarnation(), held, retired
}

// PeerSite returns the cladefsd DC/site label ([peers].site) configured for this backend.
func (c *cladefsCore) PeerSite() string {
	return c.peer.settings().peerSite
}

// SampleObjectStore fetches cumulative cladefsd R2 object-store counters and
// the peer mesh this worker last applied.
func (c *cladefsCore) SampleObjectStore(ctx context.Context) (*pb.ObjectStoreStats, error) {
	s := c.peer.settings()
	out, err := sampleCladefsObjectStore(ctx, c.currentStore(), c.metricsURL, s.peerAddr, s.peerSite, c.link.Peers())
	if err != nil {
		c.metricsWarn.Warn("sample cladefsd object-store counters", err)
		return nil, err
	}
	if out != nil {
		c.metricsWarn.Recover("cladefsd object-store counters recovered")
	}
	return out, nil
}

// ApplyHeartbeat reconciles cladefs peer mesh (SetScopedPeers), retired-host
// decommissioning (DecommissionHost) and the project base cells to retire
// from HeartbeatResponse.
func (c *cladefsCore) ApplyHeartbeat(ctx context.Context, scopedPeers []*pb.CladefsPeerEndpoint, legacyPeers []string, decommission []uint64, retire []*pb.CladefsCell) {
	st := c.currentStore()
	if st == nil {
		return
	}
	s := c.peer.settings()
	c.link.sync(ctx, st, s.peerAddr, scopedPeers, legacyPeers, decommission)
	now := time.Now()
	c.held.retire(ctx, st, retire, now)
	c.retirer.sweep(ctx, st, now)
}

// cacheDir is where the backend keeps what it knows of its bases across
// restarts, one directory per tenant; "" keeps nothing (a backend without a
// worker directory, in tests).
func (c *cladefsCore) cacheDir() string {
	if c.workerDir == "" {
		return ""
	}
	if t := c.peer.settings().tenant; t > 0 {
		return filepath.Join(c.workerDir, fmt.Sprintf("%s-t%d", c.cacheName, t))
	}
	return filepath.Join(c.workerDir, c.cacheName)
}

// loadCachedBases loads the base images, project bases held and base cells
// retiring that the cache directory records for the backend's tenant.
func (c *cladefsCore) loadCachedBases() {
	dir := c.cacheDir()
	tenant := c.peer.settings().tenant
	c.retirer.load(dir)
	c.held.load(dir, tenant)
	if dir == "" {
		return
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read cached cladefs bases", "dir", dir, "err", err)
		}
		return
	}
	c.imagesMu.Lock()
	defer c.imagesMu.Unlock()
	for _, ent := range ents {
		key, ok := strings.CutPrefix(ent.Name(), "baseimage-")
		if !ok || !strings.HasSuffix(key, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			slog.Warn("read cached base image", "file", ent.Name(), "err", err)
			continue
		}
		var rec cachedBaseImageRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Cell > 0 && rec.Version > 0 && rec.Tenant == tenant {
			if c.baseImages == nil {
				c.baseImages = map[string]cladefs.CellRef{}
			}
			if c.baseImageMeta == nil {
				c.baseImageMeta = map[string]baseImageMeta{}
			}
			if rec.LastUsedAt == 0 {
				if info, ierr := ent.Info(); ierr == nil {
					rec.LastUsedAt = info.ModTime().UnixMilli()
				}
			}
			k := strings.TrimSuffix(key, ".json")
			c.baseImages[k] = rec.CellRef
			c.baseImageMeta[k] = rec.baseImageMeta
		}
	}
}

// StoreBucket is "": the backend is not told its daemon's bucket.
func (c *cladefsCore) StoreBucket() string { return "" }

// secretsFiles are the host's cladefsd.service's.
func (c *cladefsCore) secretsFiles() (cladefsconf.Files, bool) { return cladefsconf.DefaultFiles, true }

// forgetStore forgets every cell the backend recorded, with the cache
// directories recording them, every tenant's: its daemon now keeps its cells
// in another bucket.
func (c *cladefsCore) forgetStore() {
	c.held.forgetAll()
	c.retirer.forgetAll()
	c.imagesMu.Lock()
	c.baseImages = map[string]cladefs.CellRef{}
	c.baseImageMeta = map[string]baseImageMeta{}
	c.goneBaseImages = nil
	c.publishedBaseImages = nil
	c.imagesMu.Unlock()
	if c.workerDir == "" {
		return
	}
	// Every tenant's cache: the cells of each are in the bucket left.
	dirs, err := filepath.Glob(filepath.Join(c.workerDir, c.cacheName+"*"))
	if err != nil {
		slog.Error("list the caches of cells in a bucket the daemon left", "err", err)
		return
	}
	for _, dir := range dirs {
		if dir != filepath.Join(c.workerDir, c.cacheName) && !strings.HasPrefix(filepath.Base(dir), c.cacheName+"-t") {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			slog.Error("remove the cache of cells in a bucket the daemon left", "dir", dir, "err", err)
		}
	}
}

// saveCacheJSON keeps v as name in the cache directory.
func (c *cladefsCore) saveCacheJSON(name string, v any) {
	dir := c.cacheDir()
	if dir == "" {
		return
	}
	if err := writeJSONAtomic(filepath.Join(dir, name), v); err != nil {
		slog.Warn("cache cladefs base", "file", name, "err", err)
	}
}

// cleanupCell deletes cell, however ctx ended.
func (c *cladefsCore) cleanupCell(ctx context.Context, tenant, cell uint64) {
	if cell == 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := c.currentStore().DeleteCell(cctx, tenant, cell); err != nil {
		slog.Warn("delete a cladefs cell a failed build left", "tenant", tenant, "cell", cell, "err", err)
	}
}

// swapStore takes st, connected to a cladefsd of incarnation inc, for the
// store before.
func (c *cladefsCore) swapStore(st *cladefs.Store, inc uint64) {
	old := c.store.Swap(st)
	c.link.restarted(inc)
	c.promoMu.Lock()
	c.preparedPromo = map[promoCellKey]bool{}
	c.promoMu.Unlock()
	if old != nil && old != st {
		if err := old.Close(); err != nil {
			slog.Warn("close the cladefsd client of before its restart", "err", err)
		}
	}
}

// versionAndSyncBusyWait bounds retrying MakeVersion/SyncCell on storage.ErrBusy
// right after a VM or mount stops. On slow uplinks (e.g. macOS nodes flushing
// >1 GiB of newly provisioned base image segments to R2 on close), cladefsd's
// own wait_closed can time out after 20s and answer EBUSY while the close is
// still uploading; 15s was shorter than a single 20s MakeVersion call and
// discarded finished builds after one retry.
const versionAndSyncBusyWait = 3 * time.Minute

// versionAndSync makes ref's cell's next version and syncs it to R2.
// cladefsd tears down what used the cell (a build VM's virtio-extent
// session, a FUSE mount) asynchronously, so MakeVersion can fail with
// EBUSY (storage.ErrBusy) right after it ended: that is retried rather
// than discard a finished multi-minute build.
func (c *cladefsCore) versionAndSync(ctx context.Context, ref cladefs.CellRef) (uint64, error) {
	return makeVersionAndSyncAfterStop(ctx, func(ctx context.Context) (uint64, error) {
		return c.currentStore().MakeVersionAndSync(ctx, ref.Tenant, ref.Cell, 2)
	}, versionAndSyncBusyWait, 100*time.Millisecond)
}

// makeVersionAndSyncAfterStop calls makeAndSync until it does not fail with
// storage.ErrBusy, for up to maxWait, backing off from initialBackoff.
func makeVersionAndSyncAfterStop(
	ctx context.Context,
	makeAndSync func(context.Context) (uint64, error),
	maxWait time.Duration,
	initialBackoff time.Duration,
) (uint64, error) {
	deadline := time.Now().Add(maxWait)
	delay := initialBackoff
	for {
		ver, err := makeAndSync(ctx)
		if err == nil || !errors.Is(err, storage.ErrBusy) {
			return ver, err
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return 0, err
		}
		slog.Warn("cladefsd cell still busy right after what used it ended; retrying MakeVersion", "retryIn", delay, "err", err)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return 0, ctx.Err()
		case <-t.C:
		}
		delay = min(delay*2, time.Second)
	}
}

// workspaceSnapshotResult is what a cladefsBackend's SnapshotWorkspace returns.
type workspaceSnapshotResult struct {
	SnapCell         *pb.CladefsCell
	NewCell          *pb.CladefsCell
	SegmentsUploaded uint64
	ExtentsUploaded  uint64
	BytesUploaded    uint64
}

// versionAndSyncSnapshot makes ref's next version with keepLast=0 and syncs it
// to R2, retrying storage.ErrBusy right after a VM/mount stops.
func (c *cladefsCore) versionAndSyncSnapshot(ctx context.Context, ref cladefs.CellRef) (uint64, error) {
	return makeVersionAndSyncAfterStop(ctx, func(ctx context.Context) (uint64, error) {
		return c.currentStore().MakeVersionAndSync(ctx, ref.Tenant, ref.Cell, 0)
	}, versionAndSyncBusyWait, 100*time.Millisecond)
}

// prepareEphemeralPromotion starts background pre-copy of an ephemeral cell
// into its home bucket, making repeat and concurrent PrepareSnapshot calls for
// the same (tenant, cell) idempotent: cladefsd keeps running its precopy loop
// until PromoteEphemeralCell or AbortEphemeralPromotion and rejects duplicate
// PrepareEphemeralPromotion calls with EBUSY.
func (c *cladefsCore) prepareEphemeralPromotion(ctx context.Context, tenant, cell, token uint64) error {
	key := promoCellKey{tenant: tenant, cell: cell}
	for {
		c.promoMu.Lock()
		if c.preparedPromo[key] {
			c.promoMu.Unlock()
			return nil
		}
		if wait, inflight := c.preparingPromo[key]; inflight {
			c.promoMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if c.preparedPromo == nil {
			c.preparedPromo = map[promoCellKey]bool{}
		}
		if c.preparingPromo == nil {
			c.preparingPromo = map[promoCellKey]chan struct{}{}
		}
		done := make(chan struct{})
		c.preparingPromo[key] = done
		c.promoMu.Unlock()

		err := c.currentStore().PrepareEphemeralPromotion(ctx, tenant, cell, token)

		c.promoMu.Lock()
		delete(c.preparingPromo, key)
		if err == nil {
			c.preparedPromo[key] = true
		}
		close(done)
		c.promoMu.Unlock()
		return err
	}
}

func (c *cladefsCore) clearPreparedPromotion(tenant, cell uint64) {
	c.promoMu.Lock()
	delete(c.preparedPromo, promoCellKey{tenant: tenant, cell: cell})
	c.promoMu.Unlock()
}

func (c *cladefsCore) takePreparedPromotion(tenant, cell uint64) bool {
	key := promoCellKey{tenant: tenant, cell: cell}
	c.promoMu.Lock()
	was := c.preparedPromo[key]
	delete(c.preparedPromo, key)
	c.promoMu.Unlock()
	return was
}

// deleteWorkspaceCell deletes a workspace's ephemeral cell, aborting any active
// PrepareEphemeralPromotion first (cladefsd's guard_delete refuses DeleteCell
// with EBUSY while an active promotion entry exists). If DeleteCell still hits
// deleteWorkspaceCell deletes a workspace's ephemeral cladefs cell. It aborts
// any prepared promotion first, and retries transient storage.ErrBusy (e.g.
// while cladefsd finishes closing the VM's cell session right after stop, or if
// a worker restart left an active promotion).
func (c *cladefsCore) deleteWorkspaceCell(ctx context.Context, tenant, cell uint64) error {
	st := c.currentStore()
	if st == nil || cell == 0 {
		return nil
	}
	wasPrepared := c.takePreparedPromotion(tenant, cell)
	if wasPrepared {
		if err := st.AbortEphemeralPromotion(ctx, tenant, cell); err != nil && !errors.Is(err, storage.ErrNotFound) {
			slog.Warn("abort ephemeral promotion before cell delete failed", "tenant", tenant, "cell", cell, "err", err)
		}
	}
	aborted := wasPrepared
	backoff := 25 * time.Millisecond
	var err error
	for attempt := range 8 {
		err = st.DeleteCell(ctx, tenant, cell)
		if err == nil || !errors.Is(err, storage.ErrBusy) {
			return err
		}
		if !aborted {
			aborted = true
			if aerr := st.AbortEphemeralPromotion(ctx, tenant, cell); aerr == nil {
				continue
			}
		}
		if attempt == 7 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
			backoff *= 2
		}
	}
	return err
}

// promoteAfterStop calls PromoteEphemeralCell, retrying storage.ErrBusy right
// after a VM/mount stops while cladefsd finishes closing the cell session.
func (c *cladefsCore) promoteAfterStop(ctx context.Context, tenant, cell, token uint64) (*cladefsdv1.PromoteEphemeralCellResponse, error) {
	deadline := time.Now().Add(15 * time.Second)
	delay := 100 * time.Millisecond
	for {
		resp, err := c.currentStore().PromoteEphemeralCell(ctx, tenant, cell, token)
		if err == nil {
			c.clearPreparedPromotion(tenant, cell)
			return resp, nil
		}
		if !errors.Is(err, storage.ErrBusy) {
			return resp, err
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return nil, err
		}
		slog.Warn("cladefsd cell still busy right after stop; retrying PromoteEphemeralCell", "tenant", tenant, "cell", cell, "retryIn", delay, "err", err)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		delay = min(delay*2, time.Second)
	}
}

// DeleteSnapshotCell deletes a durable workspace snapshot's bucket cell.
func (c *cladefsCore) DeleteSnapshotCell(ctx context.Context, cell *pb.CladefsCell) error {
	if cell == nil || cell.GetCell() == 0 {
		return api.Errorf(api.CodeInvalidArgs, "snapshot cell is required")
	}
	tenant := cell.GetTenant()
	if tenant == 0 {
		tenant = c.tenantID()
	} else if c.tenantID() != 0 && tenant != c.tenantID() {
		return api.Errorf(api.CodeInvalidArgs, "snapshot cell tenant %d does not match this worker's tenant %d", tenant, c.tenantID())
	}
	if err := c.currentStore().DeleteBucketCell(ctx, tenant, cell.GetCell(), cell.GetFencingToken()); err != nil {
		if cladefs.IsGone(err) {
			return nil
		}
		if errors.Is(err, cladefs.ErrRemovedCellKind) {
			slog.Warn("giving up deleting a legacy removed-kind snapshot cell from the shared bucket; it stays there", "tenant", tenant, "cell", cell.GetCell(), "err", err)
			return nil
		}
		return fmt.Errorf("delete snapshot bucket cell %d/%d: %w", tenant, cell.GetCell(), err)
	}
	return nil
}

// forgetBaseImage removes a cached base image entry (and its cache file) when
// its R2 cell is known to be gone, so the next caller re-provisions it.
func (c *cladefsCore) forgetBaseImage(key string, cell uint64) {
	if key == "" {
		return
	}
	c.imagesMu.Lock()
	cur, ok := c.baseImages[key]
	removed := ok && (cell == 0 || cur.Cell == cell)
	if removed {
		delete(c.baseImages, key)
		delete(c.baseImageMeta, key)
		delete(c.publishedBaseImages, key)
	}
	if cell > 0 {
		if c.goneBaseImages == nil {
			c.goneBaseImages = map[string]uint64{}
		}
		c.goneBaseImages[key] = cell
	}
	c.imagesMu.Unlock()
	if removed && c.cacheDir() != "" {
		_ = os.Remove(filepath.Join(c.cacheDir(), "baseimage-"+key+".json"))
	}
}

// storeBaseImage records ref under key in the local cache, retiring any
// superseded local-only entries and persisting baseimage-<key>.json.
func (c *cladefsCore) storeBaseImage(ctx context.Context, key, image string, ref cladefs.CellRef, shared bool, now time.Time) {
	meta := baseImageMeta{Image: image, LastUsedAt: now.UnixMilli(), Shared: shared}
	c.imagesMu.Lock()
	if c.baseImages == nil {
		c.baseImages = map[string]cladefs.CellRef{}
	}
	if c.baseImageMeta == nil {
		c.baseImageMeta = map[string]baseImageMeta{}
	}
	superseded := collectSupersededBaseImages(c.baseImages, c.baseImageMeta, key, image, ref.Cell, maxCachedBaseImages)
	c.baseImages[key] = ref
	c.baseImageMeta[key] = meta
	if shared {
		if c.publishedBaseImages == nil {
			c.publishedBaseImages = map[string]uint64{}
		}
		c.publishedBaseImages[key] = ref.Cell
	}
	if c.goneBaseImages[key] != ref.Cell {
		delete(c.goneBaseImages, key)
	}
	c.imagesMu.Unlock()
	c.saveCacheJSON("baseimage-"+key+".json", cachedBaseImageRecord{CellRef: ref, baseImageMeta: meta})
	retireSupersededBaseImages(c.cacheDir(), superseded, &c.retirer, now)
	c.retirer.sweep(ctx, c.currentStore(), now)
}

// EnsureProvisionedBaseImage returns the provisioned base image cell for
// spec, versioned and synced to R2, adopting a peer's shared cell from the
// controller before building locally.
func (c *cladefsCore) EnsureProvisionedBaseImage(ctx context.Context, spec baseimage.Spec, prov baseimage.Provisioner) (cladefs.CellRef, error) {
	spec = spec.Normalized()
	key := c.peer.baseKey(spec)

	if err := c.baseMu.LockContext(ctx); err != nil {
		return cladefs.CellRef{}, err
	}
	defer c.baseMu.Unlock()

	now := time.Now()
	c.imagesMu.Lock()
	ref, ok := c.baseImages[key]
	var persistHit *cachedBaseImageRecord
	needPublish := false
	if ok && ref.Cell > 0 && ref.Version > 0 {
		if c.baseImageMeta == nil {
			c.baseImageMeta = map[string]baseImageMeta{}
		}
		meta := c.baseImageMeta[key]
		needSave := meta.Image == "" && spec.Image != ""
		if spec.Image != "" && meta.Image == "" {
			meta.Image = spec.Image
		}
		meta.LastUsedAt = now.UnixMilli()
		c.baseImageMeta[key] = meta
		if needSave {
			rec := cachedBaseImageRecord{CellRef: ref, baseImageMeta: meta}
			persistHit = &rec
		}
		needPublish = c.publishedBaseImages[key] != ref.Cell
	}
	goneCell := c.goneBaseImages[key]
	c.imagesMu.Unlock()
	if ok && ref.Cell > 0 && ref.Version > 0 {
		if needPublish {
			if canonical, published := c.peer.publishSharedBaseImage(ctx, key, spec, ref, false); published {
				c.imagesMu.Lock()
				if c.publishedBaseImages == nil {
					c.publishedBaseImages = map[string]uint64{}
				}
				c.publishedBaseImages[key] = ref.Cell
				if canonical.Cell == ref.Cell {
					meta := c.baseImageMeta[key]
					if !meta.Shared {
						meta.Shared = true
						c.baseImageMeta[key] = meta
						rec := cachedBaseImageRecord{CellRef: ref, baseImageMeta: meta}
						persistHit = &rec
					}
				}
				c.imagesMu.Unlock()
			}
		}
		if persistHit != nil {
			c.saveCacheJSON("baseimage-"+key+".json", *persistHit)
		}
		c.retirer.sweep(ctx, c.currentStore(), now)
		return ref, nil
	}

	// Check whether another worker of the same arch already built and uploaded
	// this exact provisioned OS base image cell to the shared R2 bucket.
	if shared, found := c.peer.lookupSharedBaseImage(ctx, key, spec); found && shared.Cell > 0 && shared.Version > 0 && shared.Cell != goneCell {
		c.storeBaseImage(ctx, key, spec.Image, shared, true, time.Now())
		slog.Info("adopted shared provisioned base image from controller", "runtime", c.kind, "key", key, "arch", spec.Arch, "cell", shared.Cell, "version", shared.Version)
		return shared, nil
	}

	slog.Info("building base image", "runtime", c.kind, "key", key, "image", spec.Image)
	ref, err := c.peer.provisionBaseImage(ctx, key, spec, prov)
	if err != nil {
		return cladefs.CellRef{}, err
	}
	ver, err := c.versionAndSync(ctx, ref)
	if err != nil {
		c.cleanupCell(ctx, ref.Tenant, ref.Cell)
		return cladefs.CellRef{}, fmt.Errorf("version & sync %s base image %s to R2: %w", c.label, key, err)
	}
	// Its version is durable in R2: forks read it from there through the
	// local part cache, so the local cell directory goes.
	if err := c.currentStore().DropCell(ctx, ref.Tenant, ref.Cell); err != nil {
		slog.Warn("drop the local copy of a base image synced to R2", "key", key, "cell", ref.Cell, "err", err)
	}
	ref.Version = ver

	now = time.Now()
	shared := false
	if canonical, published := c.peer.publishSharedBaseImage(ctx, key, spec, ref, goneCell != 0); published && canonical.Cell > 0 && canonical.Version > 0 {
		shared = true
		if canonical.Cell != ref.Cell {
			// A peer won a concurrent publish race: converge on the canonical
			// shared cell and schedule our duplicate cell for deferred R2 retirement.
			c.retirer.enqueue(ref.Tenant, ref.Cell, "baseimage-dup-"+key, now)
			ref = canonical
		}
	}
	c.storeBaseImage(ctx, key, spec.Image, ref, shared, now)
	slog.Info("base image provisioned and synced to R2", "runtime", c.kind, "key", key, "cell", ref.Cell, "version", ref.Version, "shared", shared)
	return ref, nil
}

// projectRecipe hashes what a project base is made of: the base image, the
// node's arch, and the project's repos at heads and steps, salted by tag so
// the two backends' bases never share a recipe.
func projectRecipe(tag, baseKey string, p *pb.HostedProject, heads map[string]string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\nbase=%s\narch=%s\nproject=%s\nepoch=%d\n", tag, baseKey, goruntime.GOARCH, p.GetName(), p.GetScratchEpoch())
	for _, r := range p.GetRepos() {
		fmt.Fprintf(h, "repo=%s|%s|%s|%s\n", r.GetId(), r.GetUrl(), r.GetBranch(), heads[r.GetId()])
	}
	for _, s := range p.GetSteps() {
		fmt.Fprintf(h, "step=%s|%s|%v\n", s.GetName(), s.GetHash(), s.GetEveryPull())
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// selectProjectBaseSteps returns the subset of p's setup steps that must run
// when freshening from prev (nil for a cold build from the OS base image).
// On an incremental freshen, steps whose script hash changed (or that are new)
// always run, and --every-pull steps run whenever any repo commit moved.
func selectProjectBaseSteps(p *pb.HostedProject, prev *projectBase, heads map[string]string) []*pb.Step {
	steps := p.GetSteps()
	if prev == nil || prev.StepHashes == nil {
		return steps
	}
	repoMoved := false
	for _, r := range p.GetRepos() {
		want := heads[r.GetId()]
		if want == "" || prev.Repos[r.GetId()] != want {
			repoMoved = true
			break
		}
	}
	var out []*pb.Step
	for _, s := range steps {
		prevHash, ran := prev.StepHashes[s.GetName()]
		if !ran || prevHash != s.GetHash() || (s.GetEveryPull() && repoMoved) {
			out = append(out, s)
		}
	}
	return out
}

func projectStepHashes(p *pb.HostedProject) map[string]string {
	out := make(map[string]string, len(p.GetSteps()))
	for _, s := range p.GetSteps() {
		out[s.GetName()] = s.GetHash()
	}
	return out
}

// EnsureProjectBase returns a warm project base for p's workspaces: the one
// this node holds or the cluster's newest (shared), whichever is up to date,
// or a new one built on top of the newer of them, with every repo at its
// head under /work/<repo> and the steps that need to run run, and uploaded
// to the shared bucket.
func (c *cladefsCore) EnsureProjectBase(
	ctx context.Context,
	p *pb.HostedProject,
	heads map[string]string,
	shared *pb.SharedBase,
	spec baseimage.Spec,
	prov baseimage.Provisioner,
	sandboxEnv []string,
	onBaseTarget func(baseID string),
	runFreshen managedFreshenRunner,
) (*projectBase, error) {
	res, err := c.ensureProjectBase(ctx, p, heads, shared, spec, prov, sandboxEnv, onBaseTarget, runFreshen, ensureBaseOpts{})
	return res.Base, err
}

func (c *cladefsCore) ensureProjectBase(
	ctx context.Context,
	p *pb.HostedProject,
	heads map[string]string,
	shared *pb.SharedBase,
	spec baseimage.Spec,
	prov baseimage.Provisioner,
	sandboxEnv []string,
	onBaseTarget func(baseID string),
	runFreshen managedFreshenRunner,
	opts ensureBaseOpts,
) (ensureBaseResult, error) {
	spec = spec.Normalized()
	baseKey := c.peer.baseKey(spec)
	recipe := projectRecipe(c.recipeTag, baseKey, p, heads)
	tenant := c.peer.settings().tenant
	if st := c.currentStore(); st != nil {
		tenant = st.TenantID()
	}
	return c.held.ensure(ctx, baseRequest{
		project:      p,
		heads:        heads,
		shared:       shared,
		runtime:      c.kind,
		tenant:       tenant,
		baseKey:      baseKey,
		recipe:       recipe,
		baseID:       fmt.Sprintf("%s-%s-%s", p.GetName(), c.baseIDTag, recipe[:8]),
		onBaseTarget: onBaseTarget,
		opts:         opts,
		build: func(ctx context.Context, plan basePlan) (builtBase, error) {
			return c.buildProjectBase(ctx, p, heads, spec, prov, baseKey, sandboxEnv, runFreshen, opts.BeginBase, plan)
		},
	})
}

func (c *cladefsCore) resumeProjectBase(ctx context.Context, rec *pb.BaseBuildRecord, b *baseBuild, opts ensureBaseOpts) (ensureBaseResult, error) {
	tenant := c.peer.settings().tenant
	if st := c.currentStore(); st != nil {
		tenant = st.TenantID()
	}
	r := baseRequest{
		project: rec.GetProject(),
		heads:   rec.GetHeads(),
		runtime: c.kind,
		tenant:  tenant,
		baseKey: rec.GetBaseKey(),
		recipe:  rec.GetRecipe(),
		baseID:  rec.GetBaseId(),
		opts:    opts,
	}
	plan := basePlan{baseID: rec.GetBaseId(), recipe: rec.GetRecipe(), required: rec.GetRequired(), fromID: rec.GetFromBaseId()}
	return c.held.resume(ctx, r, plan, func(ctx context.Context) (builtBase, error) {
		return c.completeBaseBuild(ctx, b)
	})
}

// buildProjectBase builds plan's base: it forks the base to build on (or the
// provisioned base image), readies the fork the backend's way, freshens the
// repos and runs the steps that need to run on it, and uploads the result.
func (c *cladefsCore) buildProjectBase(
	ctx context.Context,
	p *pb.HostedProject,
	heads map[string]string,
	spec baseimage.Spec,
	prov baseimage.Provisioner,
	baseKey string,
	sandboxEnv []string,
	runFreshen managedFreshenRunner,
	begin func(managedFreshenSpec) *preparingBase,
	plan basePlan,
) (builtBase, error) {
	if ctx.Err() != nil {
		return builtBase{}, context.Cause(ctx)
	}
	baseID, prevBase := plan.baseID, plan.prev
	fromLabel, fromBaseID := baseKey, ""
	if prevBase != nil {
		fromLabel, fromBaseID = prevBase.BaseID, prevBase.BaseID
	}
	createdAt := time.Now().UnixMilli()
	// The base is the node's, building, from here on: what prepares it
	// (provisioning the base image can take many minutes on a new node) is
	// part of its freshen, which workspaces wait on (issue 47).
	var prep *preparingBase
	if begin != nil {
		prep = begin(managedFreshenSpec{
			Project: p, BaseID: baseID, Recipe: plan.recipe, Arch: goruntime.GOARCH, Runtime: c.kind,
			Cold: prevBase == nil, ColdReason: plan.coldReason, FromBaseID: fromBaseID, CreatedAt: createdAt, Heads: heads,
		})
	}
	fail := func(cmdID, summary string, stepFailed bool, active time.Duration, err error) (builtBase, error) {
		return builtBase{}, &baseBuildError{cmdID: cmdID, summary: summary, stepFailed: stepFailed, active: active, err: err}
	}
	failPrep := func(active time.Duration, err error) (builtBase, error) {
		summary := fmt.Sprintf("base %s failed: %v", baseID, err)
		if ctx.Err() != nil {
			prep.interrupt(err.Error())
		} else {
			prep.fail(summary)
		}
		return fail("", summary, false, active, err)
	}
	if runFreshen == nil {
		return failPrep(0, fmt.Errorf("freshen %s project base %s: no freshen runner configured", c.label, baseID))
	}
	prepStart := time.Now()
	var prepPhases []*pb.FreshenPhase
	// start says the preparation is doing doing now, and when it began.
	start := func(doing string) time.Time {
		prep.phase(doing)
		return time.Now()
	}
	phase := func(name string, start time.Time, detail string) {
		end := time.Now()
		endMs := end.UnixMilli()
		ph := &pb.FreshenPhase{
			Name: name, StartedAt: start.UnixMilli(), EndedAt: &endMs, Seconds: end.Sub(start).Seconds(), Detail: detail,
		}
		prepPhases = append(prepPhases, ph)
		prep.done(clone(ph))
	}
	start("making room for its build")
	if err := c.peer.prepareBaseBuild(ctx, baseID); err != nil {
		return failPrep(0, fmt.Errorf("prepare %s project base %s: %w", c.label, baseID, err))
	}

	from := cladefs.CellRef{}
	if prevBase != nil {
		from = prevBase.Ref
	} else {
		imgStart := start(fmt.Sprintf("provisioning the base image %s it builds from", baseKey))
		ref, err := c.EnsureProvisionedBaseImage(ctx, spec, prov)
		if err != nil {
			return failPrep(time.Since(prepStart), err)
		}
		phase("base_image", imgStart, baseKey)
		from = ref
	}

	forkStart := start("forking " + fromLabel)
	var fork cladefs.CellRef
	err := retryCladefsd(ctx, time.Now, func() (err error) {
		fork, err = c.currentStore().ForkVersion(ctx, from, false)
		return err
	}, func(reason string, err error) {
		prep.phase(reason)
		slog.Info("base build waits for cladefsd", "base", baseID, "why", reason, "err", err)
	})
	if err != nil {
		if prevBase == nil {
			if cladefs.IsGone(err) {
				c.forgetBaseImage(baseKey, from.Cell)
			}
			return failPrep(time.Since(prepStart), fmt.Errorf("fork %s project base %s: %w", c.label, baseID, err))
		}
		if ctx.Err() != nil {
			prep.interrupt(err.Error())
			return fail("", fmt.Sprintf("base %s cancelled: %v", baseID, err), false, time.Since(prepStart), err)
		}
		// ensure builds it again on another base.
		prep.fail(fmt.Sprintf("base %s could not fork %s to build on: %v", baseID, fromLabel, err))
		return builtBase{}, &incrementalForkError{err: err}
	}
	phase("fork", forkStart, "from "+fromLabel)

	// The backend re-opens the fork with baseBuildUploadInterval so cladefsd
	// coalesces segment uploads while the build writes; MakeVersionAndSync
	// flushes everything at the end (question 534).
	openStart := start("readying its fork")
	cell, err := c.peer.openBaseBuild(ctx, fork, baseBuildTarget{project: p.GetName(), baseID: baseID, spec: spec})
	if err != nil {
		return failPrep(time.Since(prepStart), fmt.Errorf("ready %s project base %s: %w", c.label, baseID, err))
	}
	phase(c.openPhase, openStart, "")
	prepSeconds := time.Since(prepStart).Seconds()

	stepsToRun := selectProjectBaseSteps(p, prevBase, heads)
	fspec := managedFreshenSpec{
		Project:     p,
		BaseID:      baseID,
		CommandID:   prep.commandID(),
		Recipe:      plan.recipe,
		BaseKey:     baseKey,
		Arch:        goruntime.GOARCH,
		Runtime:     c.kind,
		Cold:        prevBase == nil,
		ColdReason:  plan.coldReason,
		FromBaseID:  fromBaseID,
		Optional:    !plan.required,
		CreatedAt:   createdAt,
		PrepSeconds: prepSeconds,
		PrepPhases:  prepPhases,
		PrevBase:    prevBase,
		StepsToRun:  stepsToRun,
		Heads:       heads,
		Script:      freshenScript(p.GetRepos(), heads, prevBase.repoIDs(), stepsToRun),
		Env:         slices.Clone(sandboxEnv),
		Cell:        cell.ref(),
	}
	cell.freshen(&fspec)
	handle, err := runFreshen(ctx, fspec)
	if err != nil {
		cell.discard(ctx)
		return failPrep(time.Since(prepStart), fmt.Errorf("queue %s project base %s: %w", c.label, baseID, err))
	}
	return c.completeBaseBuild(ctx, &baseBuild{
		baseID: baseID, cell: cell, handle: handle, prepSeconds: prepSeconds, steps: len(stepsToRun),
	})
}

// baseBuild is a project base build whose freshen command is queued, as
// finishing it needs it: one this worker queued, or one a restart left
// running that it carries on (resumeBaseBuild).
type baseBuild struct {
	baseID      string
	cell        baseBuildCell
	handle      *managedFreshenHandle
	prepSeconds float64
	steps       int
	// syncedVersion is the version its cell was synced to the bucket at
	// before the worker restarted, finishing it; 0 if it was not.
	syncedVersion uint64
}

// completeBaseBuild waits for b's freshen to end, finishes what ran it,
// versions its cell and uploads it to the shared bucket. A worker stopping
// leaves a build that outlives it as it is, for the next to carry on
// (errWorkerStopping).
func (c *cladefsCore) completeBaseBuild(ctx context.Context, b *baseBuild) (builtBase, error) {
	baseID, cell, handle := b.baseID, b.cell, b.handle
	var (
		freshenRes      managedFreshenResult
		finalizeSeconds float64
	)
	activeDuration := func() time.Duration {
		return time.Duration(max(b.prepSeconds+freshenRes.ActiveRunSeconds+finalizeSeconds, 0) * float64(time.Second))
	}
	freshenRes, waitErr := handle.Wait(ctx)
	if handle.stopping(ctx) {
		return builtBase{}, errWorkerStopping
	}
	ran := waitErr == nil && freshenRes.State == succeeded
	finishSeconds, finishErr := cell.finish(ctx, handle, ran)
	finalizeSeconds += finishSeconds
	freshenRes.FinalizeSeconds = finalizeSeconds
	if handle.stopping(ctx) {
		return builtBase{}, errWorkerStopping
	}
	failRun := func(detail string, stepFailed bool, err error) (builtBase, error) {
		cell.discard(ctx)
		handle.Finish(false, freshenRes, cladefs.CellRef{}, detail)
		summary := managedFreshenFailureSummary(baseID, handle.CommandID(), freshenRes, detail)
		return builtBase{}, &baseBuildError{cmdID: handle.CommandID(), summary: summary, stepFailed: stepFailed,
			interrupted: freshenRes.Interrupted, active: activeDuration(), err: err}
	}
	switch {
	case waitErr != nil:
		return failRun(waitErr.Error(), freshenRes.StepFailed,
			fmt.Errorf("freshen %s project base %s (command %s): %w", c.label, baseID, handle.CommandID(), waitErr))
	case freshenRes.State != succeeded:
		detail := freshenRes.failureDetail()
		return failRun(detail, freshenRes.StepFailed,
			fmt.Errorf("freshen %s project base %s failed (command %s): %s", c.label, baseID, handle.CommandID(), detail))
	case finishErr != nil:
		return failRun(finishErr.Error(), false, fmt.Errorf("finish %s project base %s: %w", c.label, baseID, finishErr))
	}

	ref := cell.ref()
	ver := b.syncedVersion
	if ver == 0 {
		handle.SetFinalizing("r2_sync")
		syncStart := time.Now()
		var err error
		ver, err = c.versionAndSync(ctx, ref)
		syncSecs := time.Since(syncStart).Seconds()
		finalizeSeconds += syncSecs
		freshenRes.FinalizeSeconds = finalizeSeconds
		if err != nil && handle.stopping(ctx) {
			return builtBase{}, errWorkerStopping
		}
		handle.RecordPhase("r2_sync", syncStart.UnixMilli(), time.Now().UnixMilli(), syncSecs, "")
		if err != nil {
			c.cleanupCell(ctx, ref.Tenant, ref.Cell)
			detail := fmt.Sprintf("sync to R2: %v", err)
			handle.Finish(false, freshenRes, cladefs.CellRef{}, detail)
			summary := managedFreshenFailureSummary(baseID, handle.CommandID(), freshenRes, detail)
			return builtBase{}, &baseBuildError{cmdID: handle.CommandID(), summary: summary, active: activeDuration(),
				err: fmt.Errorf("sync %s project base %s to R2: %w", c.label, baseID, err)}
		}
		handle.Synced(ver)
	}
	// The local cell directory goes now that the base is durable in R2: local
	// SSD stays a cache (CLADEFSD_PART_CACHE) and active workspaces. One a
	// restart finishing it already dropped is gone.
	if err := c.currentStore().DropCell(ctx, ref.Tenant, ref.Cell); err != nil {
		if handle.stopping(ctx) {
			return builtBase{}, errWorkerStopping
		}
		slog.Warn("drop the local copy of a project base synced to R2", "baseId", baseID, "cell", ref.Cell, "err", err)
	}
	ref.Version = ver
	return builtBase{
		ref: ref, repoHeads: freshenRes.RepoHeads, steps: b.steps, active: activeDuration(),
		commit: func() { handle.Finish(true, freshenRes, ref, "") },
	}, nil
}

// tenantCellRoot returns the cell root directory (or colon-separated JBOD list)
// for a cladefs tenant. Tenant 0 (default/legacy org) uses baseRoot directly to
// preserve existing on-disk cell paths; non-zero org tenants each get an
// isolated tenant-<id> subdirectory under every configured JBOD root so
// cladefsd.Grant (Dir + Dirs) isolates tenants without losing JBOD striping.
func tenantCellRoot(baseRoot string, tenantID uint64) string {
	if tenantID == 0 {
		return baseRoot
	}
	sub := fmt.Sprintf("tenant-%d", tenantID)
	parts := filepath.SplitList(baseRoot)
	var scoped []string
	for _, r := range parts {
		if r == "" {
			continue
		}
		scoped = append(scoped, filepath.Join(r, sub))
	}
	if len(scoped) == 0 {
		return filepath.Join(baseRoot, sub)
	}
	return strings.Join(scoped, string(filepath.ListSeparator))
}

// defaultCellRoot is where cladefsd keeps a node's cells unless configured.
const defaultCellRoot = "/mnt/fxdax-scratch/cladefsd/cells/hotbed"

// cladefsCreateReadyWait is how long CreateWorkspace waits for a cladefs/VM
// workspace's asynchronous prepare (warm fork) to finish before returning
// WORKSPACE_STATE_PREPARING. Warm forks normally finish well within this
// window and return IDLE directly, letting controller 2-host workspace races
// pick whichever worker actually becomes ready first while cold base builds
// still return PREPARING promptly.
const cladefsCreateReadyWait = 1500 * time.Millisecond

// cladefsMemoryWaitBackoff and cladefsMemoryWaitMax bound how long workspace
// preparation waits for cladefsd to free host memory headroom when ForkVersion
// fails with ResourceExhausted ("the host's memory is full").
var (
	cladefsMemoryWaitBackoff = time.Second
	cladefsMemoryWaitMaxWait = maxQueueWait
)

// cladefsdRestartWait bounds how long a fork waits for a cladefsd that
// does not answer (board 14866, issue 56): one restarting drains for up to
// cladefsd.service's TimeoutStopSec (90s), refusing new calls, and the next
// recovers its cells before it serves its socket (cladefsdStartWait). One
// that stays away past it is not restarting, and the fork fails, saying so.
var cladefsdRestartWait = 90*time.Second + cladefsdStartWait

const bootMemoryWait = "waiting for cladefsd host memory headroom (daemon memory full)"

// cladefsdWait is why a call to cladefsd that failed with err waits to be
// made again, and for how long at most; ok false when it does not.
func cladefsdWait(err error) (reason string, maxWait time.Duration, ok bool) {
	switch {
	case cladefs.IsResourceExhausted(err):
		maxWait := cladefsMemoryWaitMaxWait
		if maxWait <= 0 {
			maxWait = maxQueueWait
		}
		return bootMemoryWait, maxWait, true
	case cladefs.IsUnavailable(err):
		// A daemon that refused the call as it drained, or whose socket is
		// gone, never ran it. One that went away mid-fork may have made the
		// cell: an ephemeral one, local, ReconcileOrphans reaps.
		return "waiting for cladefsd to answer again (it restarts, or is down)", cladefsdRestartWait, true
	}
	return "", 0, false
}

// retryCladefsd calls op, again with backoff while it fails as cladefsdWait
// says it waits, telling waiting why before each wait, until op succeeds,
// fails otherwise, ctx ends, or the wait's bound passes.
func retryCladefsd(ctx context.Context, now func() time.Time, op func() error, waiting func(reason string, err error)) error {
	return retryCladefsdWhile(ctx, now, op, waiting, cladefsdWait)
}

func retryCladefsdWhile(ctx context.Context, now func() time.Time, op func() error, waiting func(string, error), classify func(error) (string, time.Duration, bool)) error {
	var waitStarted time.Time
	delay := cladefsMemoryWaitBackoff
	if delay <= 0 {
		delay = time.Second
	}
	for {
		err := op()
		if err == nil {
			return nil
		}
		reason, maxWait, ok := classify(err)
		if !ok || ctx.Err() != nil {
			return err
		}
		if waitStarted.IsZero() {
			waitStarted = now()
		}
		if waited := now().Sub(waitStarted); waited >= maxWait {
			if cladefs.IsUnavailable(err) {
				return &cladefsdDownError{waited: waited.Round(time.Second), err: err}
			}
			return err
		}
		waiting(reason, err)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		delay = min(delay*2, 5*time.Second)
	}
}

type vmBootPreparer interface {
	PrepareWorkspaceWithBoot(ctx context.Context, wsID string, baseRef cladefs.CellRef, fencingToken uint64, captureBase bool, initBoot unit.VMBoot, skipBoot bool) (*pb.CladefsCell, error)
}

type vmBootCaptureResumer interface {
	ResumeCaptureWorkspaceWithBoot(ctx context.Context, wsID string, cellRef cladefs.CellRef, fencingToken uint64, initBoot unit.VMBoot, skipBoot bool) (*pb.CladefsCell, error)
}

// workspaceInitVMBoot derives the initial VM boot size for CreateWorkspace from
// req.Placement so custom --vm-cpus / --vm-mem runs boot once at the requested
// size instead of booting a default-sized VM and immediately tearing it down.
// Unsynced --bench runs skip eager boot altogether because they boot on
// isolated bench CPUs only once admitted.
func workspaceInitVMBoot(req *pb.CreateWorkspaceRequest) (boot unit.VMBoot, skipBoot bool) {
	return workspaceInitVMBootFor(req, 0, 0)
}

func workspaceInitVMBootFor(req *pb.CreateWorkspaceRequest, defaultMiB, maxMiB int) (boot unit.VMBoot, skipBoot bool) {
	pl := req.GetPlacement()
	if pl == nil {
		return unit.VMBoot{}, false
	}
	if pl.GetBench() && req.GetSyncDir() == "" {
		return unit.VMBoot{}, true
	}
	need := max(pl.GetMemoryEstimateBytes(), pl.GetMemoryLowBytes())
	return unit.VMBoot{
		VCPUs:  int(pl.GetVmCpus()),
		MemMiB: scaledVMMemMiB(pl.GetVmMemoryBytes(), need, defaultMiB, maxMiB),

		DisablePauseExits: disablePauseExits(pl),
	}, false
}

// workspaceInitVMBoot derives the initial VM boot size for CreateWorkspace on
// this worker, scaling up automatically when req.Placement carries a large
// --mem / memory estimate so the fresh workspace boots once at the target size.
func (e *Engine) workspaceInitVMBoot(req *pb.CreateWorkspaceRequest) (boot unit.VMBoot, skipBoot bool) {
	e.mu.Lock()
	defaultMiB, maxMiB := e.defaultVMMemMiBLocked(), e.hostVMMemoryMaxMiBLocked()
	e.mu.Unlock()
	return workspaceInitVMBootFor(req, defaultMiB, maxMiB)
}

// prepareCladefsCell calls b.PrepareWorkspace, retrying with backoff while
// cladefsd reports ResourceExhausted (host memory full) or does not answer
// (it restarts) instead of failing the workspace at once. While waiting, it
// updates w's reason so WatchWorkspace callers see why preparation is held.
func (e *Engine) prepareCladefsCell(
	ctx context.Context,
	w *workspace,
	b cladefsBackend,
	wsID string,
	fromRef cladefs.CellRef,
	fencingToken uint64,
	captureBase bool,
	initBoot unit.VMBoot,
	skipBoot bool,
) (*pb.CladefsCell, error) {
	var cell *pb.CladefsCell
	err := retryCladefsd(ctx, e.now, func() (err error) {
		if wb, ok := b.(vmBootPreparer); ok {
			cell, err = wb.PrepareWorkspaceWithBoot(ctx, wsID, fromRef, fencingToken, captureBase, initBoot, skipBoot)
		} else {
			cell, err = b.PrepareWorkspace(ctx, wsID, fromRef, fencingToken, captureBase)
		}
		return err
	}, func(reason string, err error) {
		e.mu.Lock()
		if w.ws().State == preparing && !w.releasing && w.ws().Reason != reason {
			w.ws().Reason = reason
			e.saveWorkspace(w, change{what: "waiting", detail: reason})
		}
		e.mu.Unlock()
		slog.Info("preparing workspace waits for cladefsd", "workspace", wsID, "why", reason, "err", err)
	})
	if err != nil {
		return nil, err
	}
	return cell, nil
}

// resumeCladefsCaptureCell takes over an existing persistent bucket-backed
// capture cell via b.ResumeCaptureWorkspace, retrying cladefsd transient
// memory/restart waits just like prepareCladefsCell.
func (e *Engine) resumeCladefsCaptureCell(
	ctx context.Context,
	w *workspace,
	b cladefsBackend,
	wsID string,
	cellRef cladefs.CellRef,
	fencingToken uint64,
	initBoot unit.VMBoot,
	skipBoot bool,
) (*pb.CladefsCell, error) {
	var cell *pb.CladefsCell
	err := retryCladefsd(ctx, e.now, func() (err error) {
		if wb, ok := b.(vmBootCaptureResumer); ok {
			cell, err = wb.ResumeCaptureWorkspaceWithBoot(ctx, wsID, cellRef, fencingToken, initBoot, skipBoot)
		} else {
			cell, err = b.ResumeCaptureWorkspace(ctx, wsID, cellRef, fencingToken)
		}
		return err
	}, func(reason string, err error) {
		e.mu.Lock()
		if w.ws().State == preparing && !w.releasing && w.ws().Reason != reason {
			w.ws().Reason = reason
			e.saveWorkspace(w, change{what: "waiting", detail: reason})
		}
		e.mu.Unlock()
		slog.Info("resuming capture workspace waits for cladefsd", "workspace", wsID, "why", reason, "err", err)
	})
	if err != nil {
		return nil, err
	}
	return cell, nil
}

// cladefsdDownError is a fork giving up on a cladefsd that did not answer
// for cladefsdRestartWait.
type cladefsdDownError struct {
	waited time.Duration
	err    error
}

func (e *cladefsdDownError) Error() string {
	return fmt.Sprintf("cladefsd did not answer for %s: %v", e.waited, e.err)
}

func (e *cladefsdDownError) Unwrap() error { return e.err }

// waitForBaseRetry says on w, preparing, that it waits for its base's
// retry at at, the last attempt having failed as why says.
func (e *Engine) waitForBaseRetry(w *workspace, why error, at time.Time) {
	first, _, _ := strings.Cut(why.Error(), "\n")
	reason := fmt.Sprintf("waiting for its base's retry in %s: %s", at.Sub(e.now()).Round(time.Second), first)
	e.mu.Lock()
	if w.ws().State == preparing && !w.releasing {
		w.ws().Reason = reason
		e.saveWorkspace(w, change{what: "waiting", detail: reason})
	}
	e.mu.Unlock()
	slog.Info("a workspace waits for its base's retry", "workspace", w.ws().Id, "retryAt", at, "err", why)
}

// createCladefsWorkspace creates a workspace on b from the project's warm base
// (or the bare OS base image on a cold project / --fresh), without touching the
// host's ZFS/btrfs store. Synced runs and runs with an existing warm base fork
// immediately without polling remotes or running a freshen job.
func (e *Engine) createCladefsWorkspace(ctx context.Context, req *pb.CreateWorkspaceRequest, b cladefsBackend) (*pb.Workspace, error) {
	p := req.Project
	l := b.labels()
	now := e.nowMs()
	var repos []*pb.WorkspaceRepo
	for _, r := range p.GetRepos() {
		repos = append(repos, &pb.WorkspaceRepo{Repo: r.GetId()})
	}
	noCapture := req.GetNoCapture() || req.GetPlacement().GetBench() || req.GetBaseImage() != "" ||
		((req.GetFromSnapshot() != "" || req.GetFromSnapshotCell() != nil) && !req.GetCaptureBase()) ||
		(req.GetDirty() && !req.GetCaptureBase() && req.GetResumeCapture() == "")
	w := &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id: req.Id, Project: p.Name, BaseId: l.base, NodeId: e.cfg.NodeID, Agent: req.Agent,
			Repos: repos, State: preparing, CreatedAt: now, LastActiveAt: now,
			SessionId: req.SessionId, SyncHost: req.SyncHost, Runtime: b.Kind(), Throwaway: req.Throwaway,
			Reason: l.preparing, CaptureId: req.GetCaptureId(),
		},
		Volume: wsVolume(req.Id), BaseSnapshot: l.base,
		NoCapture: noCapture, ScratchEpoch: p.GetScratchEpoch(),
		DiskReserveBytes: req.GetDiskReserveBytes(),
	}}
	if b.Kind() == runtime.KindVM {
		// A VM workspace prepares again after a worker restart, for the
		// same request (resumePrepareLocked).
		w.rec.Prepare = req
	}
	e.mu.Lock()
	if _, dup := e.workspaces[req.Id]; dup {
		e.mu.Unlock()
		return nil, fmt.Errorf("workspace %s exists", req.Id)
	}
	if err := e.diskRoomForWorkspaceKind(req.GetDiskReserveBytes(), true); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	if b.Kind() == runtime.KindVM {
		e.vmWorkspaces.Store(req.Id, struct{}{})
	}
	e.workspaces[req.Id] = w
	e.saveWorkspace(w, change{what: "created", detail: l.created})
	e.mu.Unlock()

	done, err := e.startCladefsPrepare(w, req, b)
	if err != nil {
		return nil, err
	}
	timer := time.NewTimer(cladefsCreateReadyWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
	}
	return e.Workspace(req.Id)
}

// startCladefsPrepare starts preparing w on b as req asks, in the
// background, returning what closes once its preparation ends.
func (e *Engine) startCladefsPrepare(w *workspace, req *pb.CreateWorkspaceRequest, b cladefsBackend) (<-chan struct{}, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	w.forking = true
	done := make(chan struct{})
	w.forkDone = done
	forkCtx, forkCancel := context.WithCancel(e.bgCtx)
	w.forkCancel = forkCancel
	started := e.startBgLocked(func(context.Context) {
		defer forkCancel()
		e.prepareCladefsWorkspace(forkCtx, w, req, b, done)
	})
	if !started {
		forkCancel()
		w.forking = false
		w.forkDone = nil
		w.forkCancel = nil
		close(done)
		w.ws().State = failedWS
		w.ws().Reason = "worker is shutting down"
		return nil, fmt.Errorf("worker is shutting down")
	}
	return done, nil
}

// prepareCladefsWorkspace prepares w on b as req asks: forks it from the
// project's warm base, built first if need be, or the bare OS image, and
// readies it, closing done once it is ready, failed or released. A worker
// stopping leaves a VM workspace preparing, for the next worker to prepare
// again (resumePrepareLocked).
func (e *Engine) prepareCladefsWorkspace(forkCtx context.Context, w *workspace, req *pb.CreateWorkspaceRequest, b cladefsBackend, done chan struct{}) {
	p := req.Project
	l := b.labels()
	noCapture := w.rec.NoCapture
	start := e.now()
	prov := e.baseProvisioner()
	// What this node knows of p's setup, beyond what the controller sends
	// (its config repo's and repos' steps, its base image), as it last read
	// it; read again in the background once it is not fresh, so what was
	// pushed since reaches the workspaces after.
	known, fresh, everRead := e.repoSteps.known(p.Name, start)
	if !fresh {
		e.refreshKnown(p)
	}
	baseSpec := e.cfg.BaseSpec
	if everRead {
		baseSpec = known.Spec
	}
	customBaseImage := strings.TrimSpace(req.GetBaseImage())
	var customBaseErr error
	if customBaseImage != "" {
		if runnerSpec, serr := baseimage.RunnerSpec(customBaseImage, e.cfg.BaseSpec); serr != nil {
			customBaseErr = serr
		} else {
			baseSpec = runnerSpec
		}
	}
	baseKey := b.baseKeyFor(baseSpec)
	// p with the steps it is known to have besides, which a base it forks
	// must have run.
	withKnown := clone(p)
	withKnown.Steps = append(withKnown.Steps, known.Steps...)
	held, shared, heldFresh := b.heldBases().candidates(p.Name, req.GetSharedBase(), b.tenantID())
	var projBase *projectBase
	if customBaseImage == "" {
		projBase = pickAutoCaptureBase(held, shared, req.GetFresh(), heldFresh, withKnown, baseKey)
	}

	var (
		fromRef        cladefs.CellRef
		baseID         string
		baseSetupHash  string
		baseStepHashes map[string]string
		// The base's setup revision; 0 for the bare OS image, which has
		// none of the project's steps.
		baseSetupRevision *int64
		scratchEpoch      = p.GetScratchEpoch()
		resumedRepos      map[string]string
		resumedTrees      map[string]string
		resumedCommitTime int64
		note              string
		captureBase       bool
		preserveCapture   bool
		cell              *pb.CladefsCell
		err               error
	)
	applyMeta := func(meta *pb.WorkspaceCaptureMeta) {
		if meta == nil {
			return
		}
		if meta.GetBaseKey() != "" {
			baseKey = meta.GetBaseKey()
		}
		baseSetupHash = meta.GetSetupHash()
		baseStepHashes = maps.Clone(meta.GetStepHashes())
		baseSetupRevision = clonePtr(meta.SetupRevision)
		if meta.GetScratchEpoch() > 0 {
			scratchEpoch = meta.GetScratchEpoch()
		}
		resumedRepos = maps.Clone(meta.GetRepos())
		resumedTrees = maps.Clone(meta.GetRepoTrees())
		resumedCommitTime = meta.GetBaseCommitTime()
	}
	initBoot, skipBoot := e.workspaceInitVMBoot(req)
	if customBaseErr != nil {
		err = customBaseErr
	} else if capTarget := req.GetResumeCaptureTarget(); capTarget != nil {
		// Resume an existing persistent bucket-backed capture cell in-place.
		// Never fall back to a fresh base if the cell is gone.
		projBase = nil
		capCell := capTarget.GetCell()
		tenant := capCell.GetTenant()
		if tenant == 0 {
			tenant = b.tenantID()
		}
		if b.tenantID() != 0 && tenant != b.tenantID() {
			err = fmt.Errorf("capture %s tenant %d does not match this worker's tenant %d", capTarget.GetId(), tenant, b.tenantID())
		} else if capCell.GetCell() == 0 {
			err = fmt.Errorf("capture %s has an invalid cell reference (%d/%d)", capTarget.GetId(), tenant, capCell.GetCell())
		} else {
			fromRef = cladefs.CellRef{Tenant: tenant, Cell: capCell.GetCell()}
			baseID = cmp.Or(capTarget.GetId(), fmt.Sprintf("capture-%d-%d", tenant, capCell.GetCell()))
			captureBase = true
			preserveCapture = true
			applyMeta(capTarget.GetMeta())
			cell, err = e.resumeCladefsCaptureCell(forkCtx, w, b, req.Id, fromRef, req.GetFencingToken(), initBoot, skipBoot)
			if err != nil && cladefs.IsGone(err) {
				err = fmt.Errorf("capture %s (cell %d/%d) is no longer available in cladefs: %w", baseID, tenant, capCell.GetCell(), err)
			}
		}
	} else if snapCell := req.GetFromSnapshotCell(); snapCell != nil {
		// Fork directly from an explicit durable workspace snapshot cell.
		// Never fall back to a base image; only capture if explicitly requested.
		projBase = nil
		tenant := snapCell.GetTenant()
		if tenant == 0 {
			tenant = b.tenantID()
		}
		if b.tenantID() != 0 && tenant != b.tenantID() {
			err = fmt.Errorf("snapshot %s tenant %d does not match this worker's tenant %d", req.GetFromSnapshot(), tenant, b.tenantID())
		} else if snapCell.GetCell() == 0 || snapCell.GetVersion() == 0 {
			err = fmt.Errorf("snapshot %s has an invalid cell reference (%d/%d v%d)", req.GetFromSnapshot(), tenant, snapCell.GetCell(), snapCell.GetVersion())
		} else {
			fromRef = cladefs.CellRef{Tenant: tenant, Cell: snapCell.GetCell(), Version: snapCell.GetVersion()}
			baseID = cmp.Or(req.GetFromSnapshot(), fmt.Sprintf("snapshot-%d-%d", snapCell.GetCell(), snapCell.GetVersion()))
			applyMeta(req.GetFromSnapshotMeta())
			if !noCapture && req.GetCaptureBase() {
				captureBase = true
				preserveCapture = req.GetPreserveCaptureCell()
			}
			cell, err = e.prepareCladefsCell(forkCtx, w, b, req.Id, fromRef, req.GetFencingToken(), captureBase, initBoot, skipBoot)
			if err == nil && preserveCapture {
				b.SetPreserveCaptureCell(req.Id, true)
			}
			if err != nil && cladefs.IsGone(err) {
				err = fmt.Errorf("snapshot %s (cell %d/%d v%d) is no longer available in cladefs: %w", baseID, tenant, snapCell.GetCell(), snapCell.GetVersion(), err)
			}
		}
	} else {
		// Steps of its own, or its config repo's or repos', which p, as the
		// controller sends it, does not list: never read, they may be there.
		// A repo-less project with no config repo has no git-defined steps to read.
		hasSteps := len(withKnown.GetSteps()) > 0 || (!everRead && (len(p.GetRepos()) > 0 || p.GetConfigRepo() != nil))
		// Fast path: fork directly without polling git remotes or running
		// freshen steps when a compatible stepped warm base exists, when
		// --fresh explicitly asked for the bare OS image, or on a synced/scratch
		// run for a project with no setup steps. Projects with setup steps and no
		// compatible warm base MUST run ensureProjectBase so setup toolchains
		// exist and bare OS images are never auto-captured as project bases
		// (issue #23).
		fastPath := customBaseImage != "" || projBase != nil || req.GetFresh() || (!hasSteps && (req.GetSyncDir() != "" || len(p.GetRepos()) == 0))
		if fastPath {
			if projBase != nil {
				fromRef = projBase.Ref
				baseID = projBase.BaseID
				if projBase.BaseKey != "" {
					baseKey = projBase.BaseKey
				}
				if projBase.ScratchEpoch > 0 {
					scratchEpoch = projBase.ScratchEpoch
				}
				baseSetupHash = projBase.SetupHash
				baseStepHashes = maps.Clone(projBase.StepHashes)
				baseSetupRevision = clonePtr(projBase.SetupRevision)
				reason := fmt.Sprintf("forking workspace from %s", baseID)
				e.mu.Lock()
				if w.ws().State == preparing && !w.releasing && w.ws().Reason != reason {
					w.ws().Reason = reason
					e.saveWorkspace(w, change{what: "forking", detail: reason})
				}
				e.mu.Unlock()
			} else {
				fromRef, err = b.EnsureProvisionedBaseImage(forkCtx, baseSpec, prov)
				baseID = "baseimage-" + baseKey
				baseSetupRevision = proto.Int64(0)
			}
			// Never auto-capture a workspace that started from the bare OS
			// image when the project defines setup steps.
			if !noCapture && (!req.GetThrowaway() || req.GetCaptureBase()) && (!hasSteps || projBase != nil) {
				captureBase = req.GetCaptureBase()
				preserveCapture = captureBase && req.GetPreserveCaptureCell()
			}
			if err == nil {
				cell, err = e.prepareCladefsCell(forkCtx, w, b, req.Id, fromRef, req.GetFencingToken(), captureBase, initBoot, skipBoot)
				if err == nil && preserveCapture {
					b.SetPreserveCaptureCell(req.Id, true)
				}
				if err == nil && projBase != nil {
					// Hold and record an adopted shared base only after
					// PrepareWorkspace actually forked it, so an unreachable
					// remote cell can never poison this node's base cache.
					projBase = b.heldBases().hold(p.Name, projBase, false, false)
					e.recordWarmCladefsBase(p, projBase, goruntime.GOARCH)
				} else if err != nil && projBase == nil && cladefs.IsGone(err) {
					b.forgetBaseImage(baseKey, fromRef.Cell)
					if imgRef, ierr := b.EnsureProvisionedBaseImage(forkCtx, baseSpec, prov); ierr == nil {
						cell, err = e.prepareCladefsCell(forkCtx, w, b, req.Id, imgRef, req.GetFencingToken(), captureBase, initBoot, skipBoot)
						if err == nil && preserveCapture {
							b.SetPreserveCaptureCell(req.Id, true)
						}
					} else {
						err = ierr
					}
				} else if err != nil && projBase != nil && missingWorkspaceBase(err) {
					b.heldBases().forget(p.Name, projBase.Ref)
					projBase = nil
					baseSetupHash = ""
					baseStepHashes = nil
					baseSetupRevision = proto.Int64(0)
					if !hasSteps {
						baseID = "baseimage-" + baseKey
						if imgRef, ierr := b.EnsureProvisionedBaseImage(forkCtx, baseSpec, prov); ierr == nil {
							cell, err = e.prepareCladefsCell(forkCtx, w, b, req.Id, imgRef, req.GetFencingToken(), captureBase, initBoot, skipBoot)
							if err == nil && preserveCapture {
								b.SetPreserveCaptureCell(req.Id, true)
							}
						} else {
							err = ierr
						}
					} else {
						// Stepped project lost its warm base cell: fall through
						// to ensureProjectBase so setup steps run instead of
						// serving or capturing an unstepped bare OS image.
						captureBase = false
						preserveCapture = false
						err = nil
						fastPath = false
					}
				}
			}
		}
		if !fastPath {
			// The base build reads p's setup now.
			setup, perr := e.prepareProject(forkCtx, w, p)
			err = perr
			var baseRes ensureBaseResult
			if err == nil {
				baseSpec = setup.spec
				baseKey = b.baseKeyFor(baseSpec)
				e.awaitBase(w, true)
				baseRes, err = b.ensureProjectBase(
					forkCtx, setup.project, setup.heads, req.GetSharedBase(), baseSpec, prov, e.sandboxEnv(),
					func(id string) { e.setPreparingWorkspaceBase(req.Id, id) },
					e.startManagedFreshen,
					ensureBaseOpts{
						WorkspaceEngine: e,
						BeginBase:       e.beginManagedBase,
						Budget:          e.freshenBudget,
						Now:             e.now,
						AllowBackground: false,
						OnRequireBuild:  func() { e.cancelBgFreshen(p.Name) },
						OnRetryWait:     func(why error, at time.Time) { e.waitForBaseRetry(w, why, at) },
					},
				)
				e.awaitBase(w, false)
			}
			if err == nil {
				projBase = baseRes.Base
				baseID = projBase.BaseID
				if projBase.BaseKey != "" {
					baseKey = projBase.BaseKey
				}
				if projBase.ScratchEpoch > 0 {
					scratchEpoch = projBase.ScratchEpoch
				}
				baseSetupHash = projBase.SetupHash
				baseStepHashes = maps.Clone(projBase.StepHashes)
				baseSetupRevision = clonePtr(projBase.SetupRevision)
				note = baseRes.Note
				e.recordWarmCladefsBase(setup.project, projBase, goruntime.GOARCH)
				if !noCapture && (!req.GetThrowaway() || req.GetCaptureBase()) {
					captureBase = req.GetCaptureBase()
					preserveCapture = captureBase && req.GetPreserveCaptureCell()
				}
				cell, err = e.prepareCladefsCell(forkCtx, w, b, req.Id, projBase.Ref, req.GetFencingToken(), captureBase, initBoot, skipBoot)
				if err == nil && preserveCapture {
					b.SetPreserveCaptureCell(req.Id, true)
				}
				if missingWorkspaceBase(err) {
					b.heldBases().forget(p.Name, projBase.Ref)
				}
			}
		}
	}
	forkMs := e.now().Sub(start).Milliseconds()

	e.mu.Lock()
	w.forking = false
	w.forkDone = nil
	w.forkCancel = nil
	close(done)
	if w.ws().State == released || w.releasing {
		e.mu.Unlock()
		if err == nil {
			e.dropCladefsWorkspace(context.Background(), b, req.Id)
		}
		return
	}
	if err != nil && w.rec.Prepare != nil && workerStopping(forkCtx) {
		// The next worker prepares it again.
		e.mu.Unlock()
		return
	}
	w.rec.Prepare, w.rec.PrepareHeads = nil, nil
	if err != nil {
		if isWireVersionMismatch(err) {
			now := e.now()
			e.cladefsd.noteWireMismatch(now, err)
			e.weighHold(now)
			w.ws().Suggestion = fmt.Sprintf("cladefsd and Firecracker on %s speak different wire versions: run `hotbed system upgrade %s` to restart cladefsd", e.cfg.Host, e.cfg.Host)
		} else if isForkTimeout(err) {
			now := e.now()
			e.cladefsd.noteForkTimeout(now, err)
			e.weighHold(now)
			w.ws().Suggestion = fmt.Sprintf("cladefsd on %s timed out forking the workspace; rerun to place on another node", e.cfg.Host)
		} else if cladefs.IsUnavailable(err) {
			w.ws().Suggestion = fmt.Sprintf("cladefsd on %s does not answer: check it (systemctl status cladefsd, journalctl -u cladefsd), then run again", e.cfg.Host)
		}
		e.failWorkspaceLocked(w, l.failed+": "+err.Error())
		e.mu.Unlock()
		return
	}
	w.ws().BaseId = baseID
	w.ws().CaptureBase = captureBase
	if captureBase && req.GetCaptureId() != "" {
		w.ws().CaptureId = req.GetCaptureId()
	} else {
		w.ws().CaptureId = ""
	}
	w.rec.BaseSnapshot = baseID
	w.rec.Note = note
	w.rec.CaptureBase = captureBase
	w.rec.PreserveCaptureCell = preserveCapture
	w.rec.BaseKey = baseKey
	w.rec.ScratchEpoch = scratchEpoch
	w.rec.SetupHash = baseSetupHash
	w.rec.StepHashes = baseStepHashes
	// Capture refuses a workspace with none of the steps its project is
	// known to have (as read now, if a base build just read it).
	nowKnown, _, _ := e.repoSteps.known(p.Name, e.now())
	w.baseRequiresSteps = len(p.GetSteps())+len(nowKnown.Steps) > 0
	w.ws().SetupRevision = forkedSetupRevision(p, baseSetupRevision, baseStepHashes)
	if projBase != nil {
		for _, r := range w.ws().Repos {
			if head, ok := projBase.Repos[r.Repo]; ok && head != "" {
				r.Head = head
				r.BaseCommit = head
				r.AnchorCommit = head
				r.BaseCommitTime = projBase.BaseCommitTime
			}
		}
	} else if len(resumedRepos) > 0 || len(resumedTrees) > 0 {
		for _, r := range w.ws().Repos {
			if head, ok := resumedRepos[r.Repo]; ok && head != "" {
				r.Head = head
				r.BaseCommit = head
				r.AnchorCommit = head
				r.BaseCommitTime = resumedCommitTime
			}
			if tree, ok := resumedTrees[r.Repo]; ok && tree != "" {
				r.Tree = tree
			}
		}
	}
	refreshWorkspaceCaptureMetaLocked(w)
	w.ws().State = idle
	if e.workspaceBusy(w.ws().Id) {
		w.ws().State = activeWS
	}
	w.ws().Reason = note
	w.ws().ForkMillis = forkMs
	w.ws().CladefsCell = cell
	if !skipBoot {
		w.vmBoot = initBoot
	}
	w.ws().LastActiveAt = e.nowMs()
	if !e.cladefsd.wireMismatchSince.IsZero() || e.cladefsd.forkTimeoutCount > 0 || !e.cladefsd.forkStalledUntil.IsZero() {
		now := e.now()
		e.cladefsd.clearWireMismatch(now)
		e.cladefsd.clearForkStalled(now)
		e.weighHold(now)
	}
	e.saveWorkspace(w, change{
		what:   "ready",
		detail: fmt.Sprintf("%s ready in %d ms (cell %d/%d)", l.ready, forkMs, cell.Tenant, cell.Cell),
		feed:   feed(feedFork, fmt.Sprintf("%s %s ready in %d ms · %s", l.feed, req.Id, forkMs, req.Agent), ref("workspace", req.Id)),
	})
	e.stepSoon()
	e.mu.Unlock()
}

const (
	// autoPromoteMinOwnBytes is the minimum net newly-written bytes (e.g.
	// compiler caches in /work/.hotbed/{ccache,sccache} or build outputs) a
	// routine ephemeral workspace must have written before automatic
	// retroactive promotion captures it as the project's warm base.
	autoPromoteMinOwnBytes uint64 = 64 << 20 // 64 MiB

	// autoPromoteCooldown bounds how often automatic retroactive promotion
	// captures a new warm base for the same project on this node.
	autoPromoteCooldown = 15 * time.Minute

	// autoPromoteSameCommitMinOwnBytes is the higher net newly-written byte
	// threshold required to re-capture an ephemeral workspace when this node
	// already holds a recent (< autoPromoteSameCommitCooldown) auto-captured
	// warm base at the exact same upstream repo commits. Prevents a small
	// incremental recompile from repeatedly evicting an active warm VM and
	// re-uploading the same commit every 15 minutes, while still capturing a
	// genuinely large new build cache (e.g. a new target/profile).
	autoPromoteSameCommitMinOwnBytes uint64 = 512 << 20 // 512 MiB

	// autoPromoteSameCommitCooldown is the window during which an existing
	// auto-captured warm base at the same upstream commits requires
	// autoPromoteSameCommitMinOwnBytes instead of autoPromoteMinOwnBytes.
	autoPromoteSameCommitCooldown = 1 * time.Hour
)

// workspaceCaptureRepos derives the repo->commit map and newest upstream commit
// timestamp for ws using the same precedence as workspaceCaptureMetaLocked.
func workspaceCaptureRepos(ws *pb.Workspace) (map[string]string, int64) {
	repos := make(map[string]string, len(ws.Repos))
	var maxCommitTime int64
	for _, r := range ws.Repos {
		commit := cmp.Or(r.AnchorCommit, r.Head, r.BaseCommit)
		if commit != "" {
			repos[r.Repo] = commit
		}
		if r.BaseCommitTime > maxCommitTime {
			maxCommitTime = r.BaseCommitTime
		}
	}
	return repos, maxCommitTime
}

// workspaceCaptureMetaLocked builds the projectBase metadata recorded when w
// is captured as its project's warm base. Call with e.mu held.
func workspaceCaptureMetaLocked(w *workspace, nowMs int64) (*projectBase, map[string]string) {
	ws := w.ws()
	repos, maxCommitTime := workspaceCaptureRepos(ws)
	syncedHeads := make(map[string]string, len(ws.Repos))
	for _, r := range ws.Repos {
		if r.Repo != "" && r.Head != "" {
			syncedHeads[r.Repo] = r.Head
		}
	}
	return &projectBase{
		BaseKey:        w.rec.BaseKey,
		SetupHash:      w.rec.SetupHash,
		ScratchEpoch:   w.rec.ScratchEpoch,
		Repos:          repos,
		SyncedHeads:    syncedHeads,
		StepHashes:     maps.Clone(w.rec.StepHashes),
		SetupRevision:  clonePtr(ws.SetupRevision),
		BaseCommitTime: maxCommitTime,
		CapturedAt:     nowMs,
	}, repos
}

// applyCapturedReposLocked updates w's in-memory WorkspaceRepo records when
// capture probed newer git HEADs from inside the guest (#19823).
func applyCapturedReposLocked(w *workspace, captured *projectBase) {
	if w == nil || captured == nil || len(captured.Repos) == 0 {
		return
	}
	for _, r := range w.ws().Repos {
		head, ok := captured.Repos[r.Repo]
		if !ok || head == "" {
			continue
		}
		if r.Head != head || r.BaseCommit != head || r.AnchorCommit != head {
			r.Head = head
			r.BaseCommit = head
			r.AnchorCommit = head
			if captured.BaseCommitTime > r.BaseCommitTime {
				r.BaseCommitTime = captured.BaseCommitTime
			}
		}
	}
}

// workspaceMetaProtoLocked builds the portable WorkspaceCaptureMeta describing
// w's completed setup steps, base lineage, and synced repo heads/trees so both
// resumable captures and durable workspace snapshots preserve setup state
// across forks and nodes. Call with e.mu held.
func workspaceMetaProtoLocked(w *workspace) *pb.WorkspaceCaptureMeta {
	meta, repos := workspaceCaptureMetaLocked(w, 0)
	var repoTrees map[string]string
	for _, r := range w.ws().Repos {
		if r.Repo != "" && r.Tree != "" {
			if repoTrees == nil {
				repoTrees = make(map[string]string, len(w.ws().Repos))
			}
			repoTrees[r.Repo] = r.Tree
		}
	}
	return &pb.WorkspaceCaptureMeta{
		BaseKey:        meta.BaseKey,
		SetupHash:      meta.SetupHash,
		StepHashes:     maps.Clone(meta.StepHashes),
		ScratchEpoch:   meta.ScratchEpoch,
		Repos:          repos,
		RepoTrees:      repoTrees,
		BaseCommitTime: meta.BaseCommitTime,
		SetupRevision:  clonePtr(meta.SetupRevision),
	}
}

// refreshWorkspaceCaptureMetaLocked updates w.ws().CaptureMeta when w is an
// active resumable capture workspace, or clears it otherwise. Call with e.mu held.
func refreshWorkspaceCaptureMetaLocked(w *workspace) {
	if w == nil {
		return
	}
	ws := w.ws()
	if !w.rec.CaptureBase || ws.CaptureId == "" {
		ws.CaptureMeta = nil
		return
	}
	ws.CaptureMeta = workspaceMetaProtoLocked(w)
}

// autoCaptureMaxWorkDiskPct caps guest /work disk utilization for automatic
// ephemeral workspace base promotion so a nearly-full workspace (e.g.
// 238/256 GiB = 93% full with 18 GiB free, board 16509) cannot poison future
// project forks, while still allowing legitimately large multi-toolchain caches
// (e.g. Cargo + Bazel/V8 at ~78-85% / 40-55 GiB free on a 256 GiB disk).
const autoCaptureMaxWorkDiskPct = 90

func workDiskTooFullForAutoCapture(total, avail uint64) bool {
	if total == 0 {
		return false
	}
	var used uint64
	if total > avail {
		used = total - avail
	}
	return used*100 >= total*autoCaptureMaxWorkDiskPct
}

// autoCaptureStaleReasonLocked reports why w must not be auto-captured as its
// project's shared warm base ("" when eligible). Call with e.mu held.
func (e *Engine) autoCaptureStaleReasonLocked(w *workspace, b cladefsBackend, explicitCapture bool) string {
	ws := w.ws()
	if held, _ := b.heldBases().get(ws.Project); held != nil {
		if held.ScratchEpoch > 0 && w.rec.ScratchEpoch < held.ScratchEpoch {
			return "scratch_epoch_behind_held"
		}
		if held.BaseKey != "" && w.rec.BaseKey != "" && w.rec.BaseKey != held.BaseKey {
			return "base_key_differs_from_held"
		}
		if !explicitCapture {
			if held.SetupHash != "" && w.rec.SetupHash != held.SetupHash {
				return "setup_hash_differs_from_held"
			}
			for name, wantHash := range held.StepHashes {
				if w.rec.StepHashes[name] != wantHash {
					return "step_hashes_behind_held:" + name
				}
			}
		}
	}
	baseSpec := e.cfg.BaseSpec
	if known, _, everRead := e.repoSteps.known(ws.Project, e.now()); everRead {
		baseSpec = known.Spec
		for _, s := range known.Steps {
			if w.rec.StepHashes[s.GetName()] != s.GetHash() {
				return "step_hashes_stale:" + s.GetName()
			}
		}
	}
	if proj := e.projects[ws.Project]; proj != nil {
		for _, s := range proj.GetSteps() {
			if w.rec.StepHashes[s.GetName()] != s.GetHash() {
				return "project_step_hashes_stale:" + s.GetName()
			}
		}
	}
	if w.rec.BaseKey != "" {
		if curBaseKey := b.baseKeyFor(baseSpec); curBaseKey != "" && w.rec.BaseKey != curBaseKey {
			return "base_key_stale"
		}
	}
	return ""
}

// autoCaptureIneligibleReasonLocked reports why w cannot currently be
// auto-captured as its project's shared warm base ("" when eligible).
// Call with e.mu held.
func (e *Engine) autoCaptureIneligibleReasonLocked(w *workspace, b cladefsBackend, explicitCapture bool) string {
	if w.baseRequiresSteps && len(w.rec.StepHashes) == 0 {
		return "base_requires_steps"
	}
	if w.captureEphemeral && !explicitCapture && workDiskTooFullForAutoCapture(w.workDiskTotalBytes, w.workDiskAvailBytes) {
		return "work_disk_too_full"
	}
	return e.autoCaptureStaleReasonLocked(w, b, explicitCapture)
}

// scheduleExplicitCaptureLocked arms capturePending for an explicit CaptureBase
// workspace after a successful non-server command, skipping (without killing a
// warm VM) when the workspace is already ineligible for project-base capture
// (e.g. its BaseKey or ScratchEpoch is behind the project's held base).
// Call with e.mu held.
func (e *Engine) scheduleExplicitCaptureLocked(w *workspace) {
	b := e.cladefs()
	if b == nil || w == nil || !w.rec.CaptureBase || w.rec.NoCapture || w.ws().Runtime != b.Kind() {
		return
	}
	if reason := e.autoCaptureIneligibleReasonLocked(w, b, true); reason != "" {
		if reason == "base_requires_steps" {
			w.rec.CaptureBase = false
			w.ws().CaptureBase = false
		}
		w.capturePending = false
		w.captureEphemeral = false
		slog.Debug("skipping auto-capture: workspace ineligible for project base",
			"workspace", w.ws().Id, "project", w.ws().Project, "reason", reason)
		return
	}
	w.capturePending = true
	e.maybeStartCaptureLocked(w)
}

// maybePromoteCaptureLocked checks whether a routine ephemeral workspace w has
// written substantial build/cache data (>= autoPromoteMinOwnBytes) and, if so,
// schedules it for automatic retroactive promotion and capture as its project's
// warm base. Call with e.mu held.
func (e *Engine) maybePromoteCaptureLocked(w *workspace) {
	b := e.cladefs()
	if b == nil || w == nil {
		return
	}
	ws := w.ws()
	if w.capturePending || w.capturing || w.promoteChecking || w.snapshotting || w.releasing || w.forking ||
		ws.State == released || ws.State == failedWS {
		return
	}
	if w.rec.CaptureBase || w.rec.NoCapture || ws.Throwaway || ws.Runtime != b.Kind() {
		return
	}
	if e.acuteMemoryPressureOrUpgradeLocked() != "" {
		return
	}
	if w.baseRequiresSteps && len(w.rec.StepHashes) == 0 {
		return
	}
	if workDiskTooFullForAutoCapture(w.workDiskTotalBytes, w.workDiskAvailBytes) {
		slog.Info("skipping auto-promote: workspace /work disk too full for project base",
			"workspace", ws.Id, "project", ws.Project,
			"totalBytes", w.workDiskTotalBytes, "availBytes", w.workDiskAvailBytes)
		return
	}
	cell := clone(ws.CladefsCell)
	if cell.GetCell() == 0 {
		return
	}
	if reason := e.autoCaptureStaleReasonLocked(w, b, false); reason != "" {
		return
	}
	minOwnBytes := autoPromoteMinOwnBytes
	if held, _ := b.heldBases().get(ws.Project); held != nil {
		wsRepos, wsCommitTime := workspaceCaptureRepos(ws)
		if wsCommitTime > 0 && held.BaseCommitTime > 0 && wsCommitTime < held.BaseCommitTime {
			return
		}
		ageMs := e.nowMs() - held.CapturedAt
		if held.CapturedAt > 0 && ageMs < autoPromoteCooldown.Milliseconds() {
			return
		}
		if held.AutoCaptured && held.CapturedAt > 0 &&
			ageMs < autoPromoteSameCommitCooldown.Milliseconds() &&
			len(wsRepos) > 0 && maps.Equal(wsRepos, held.Repos) {
			minOwnBytes = autoPromoteSameCommitMinOwnBytes
		}
	}
	wsID := ws.Id
	w.promoteChecking = true
	if !e.startBgLocked(func(bgCtx context.Context) {
		own, err := b.CellOwnBytes(bgCtx, cell)
		e.mu.Lock()
		if err != nil || own < minOwnBytes {
			w.promoteChecking = false
			e.mu.Unlock()
			return
		}
		ws := w.ws()
		if w.releasing || w.capturing || w.snapshotting || w.capturePending || w.rec.NoCapture || ws.Throwaway ||
			ws.State == released || ws.State == failedWS || ws.CladefsCell.GetCell() != cell.GetCell() {
			w.promoteChecking = false
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()

		// Start background R2 pre-copy of sealed extents while the workspace
		// stays warm/live so PromoteEphemeralCell finishes quickly once the VM
		// retires instead of stalling a user's next Sync for minutes.
		// Idempotent in cladefsCore; non-fatal if unsupported or transiently busy.
		if _, _, perr := b.PrepareWorkspaceSnapshot(bgCtx, wsID, cell.GetFencingToken()); perr != nil {
			slog.Debug("background ephemeral pre-copy before auto-promote failed", "workspace", wsID, "err", perr)
		}

		e.mu.Lock()
		defer e.mu.Unlock()
		w.promoteChecking = false
		ws = w.ws()
		if w.releasing || w.capturing || w.snapshotting || w.capturePending || w.rec.NoCapture || ws.Throwaway ||
			ws.State == released || ws.State == failedWS || ws.CladefsCell.GetCell() != cell.GetCell() ||
			e.acuteMemoryPressureOrUpgradeLocked() != "" {
			return
		}
		w.capturePending = true
		w.captureEphemeral = true
		e.maybeStartCaptureLocked(w)
		e.stepSoon()
	}) {
		w.promoteChecking = false
	}
}

// maybeStartCaptureLocked starts an asynchronous project-base capture for w if
// w is eligible, quiescent, and not already capturing or releasing. Call with
// e.mu held.
func (e *Engine) maybeStartCaptureLocked(w *workspace) {
	b := e.cladefs()
	if b == nil || w == nil {
		return
	}
	ws := w.ws()
	if e.restarting || !w.capturePending || w.capturing || w.snapshotting || w.releasing || w.forking || w.migrating || w.migrationWaiters > 0 || ws.State == released || ws.State == failedWS {
		return
	}
	if (!w.rec.CaptureBase && !w.captureEphemeral) || w.rec.NoCapture || (ws.Throwaway && !w.rec.CaptureBase) || ws.Runtime != b.Kind() {
		w.capturePending = false
		w.captureEphemeral = false
		return
	}
	if w.captureEphemeral && !w.rec.CaptureBase && e.acuteMemoryPressureOrUpgradeLocked() != "" {
		w.capturePending = false
		w.captureEphemeral = false
		return
	}
	// Clear pending capture before waiting for a warm VM to retire if the
	// workspace has already become ineligible (e.g. a newer held base landed
	// while the VM stayed warm), so we never stop a warm VM only to skip capture.
	if reason := e.autoCaptureIneligibleReasonLocked(w, b, w.rec.CaptureBase); reason != "" {
		if reason == "base_requires_steps" {
			w.rec.CaptureBase = false
			w.ws().CaptureBase = false
		}
		w.capturePending = false
		w.captureEphemeral = false
		return
	}
	if e.usesRuntime(ws.Id) {
		if e.commandInVMLocked(ws.Id, nil) != nil || e.shellOpenLocked(ws.Id) || w.vmUsed {
			return
		}
	} else if e.workspaceBusy(ws.Id) {
		return
	}
	w.capturing = true
	done := make(chan struct{})
	w.captureDone = done
	started := e.startBgLocked(func(bgCtx context.Context) {
		e.runWorkspaceCapture(bgCtx, w, b, done)
	})
	if !started {
		w.capturing = false
		w.captureDone = nil
		close(done)
	}
}

func (e *Engine) runWorkspaceCapture(ctx context.Context, w *workspace, b cladefsBackend, done chan struct{}) {
	defer func() {
		e.mu.Lock()
		w.capturing = false
		if w.captureDone == done {
			w.captureDone = nil
		}
		close(done)
		e.stepSoon()
		e.mu.Unlock()
	}()

	w.vm.Lock()
	defer w.vm.Unlock()

	e.mu.Lock()
	ws := w.ws()
	if w.releasing || ws.State == released || ws.State == failedWS || !w.capturePending || (!w.rec.CaptureBase && !w.captureEphemeral) || w.rec.NoCapture {
		w.capturePending = false
		w.captureEphemeral = false
		e.mu.Unlock()
		return
	}
	if e.usesRuntime(ws.Id) {
		if e.commandInVMLocked(ws.Id, nil) != nil || e.shellOpenLocked(ws.Id) || w.vmUsed {
			e.mu.Unlock()
			return
		}
	} else if e.workspaceBusy(ws.Id) {
		e.mu.Unlock()
		return
	}
	if w.baseRequiresSteps && len(w.rec.StepHashes) == 0 {
		w.capturePending = false
		w.captureEphemeral = false
		w.rec.CaptureBase = false
		w.ws().CaptureBase = false
		e.mu.Unlock()
		return
	}
	if w.captureEphemeral && !w.rec.CaptureBase && workDiskTooFullForAutoCapture(w.workDiskTotalBytes, w.workDiskAvailBytes) {
		slog.Info("skipping auto-capture: workspace /work disk too full for project base",
			"workspace", ws.Id, "project", ws.Project,
			"totalBytes", w.workDiskTotalBytes, "availBytes", w.workDiskAvailBytes)
		w.capturePending = false
		w.captureEphemeral = false
		e.mu.Unlock()
		return
	}
	if reason := e.autoCaptureStaleReasonLocked(w, b, w.rec.CaptureBase); reason != "" {
		slog.Info("skipping auto-capture: workspace setup is stale relative to project base",
			"workspace", ws.Id, "project", ws.Project, "reason", reason)
		w.capturePending = false
		w.captureEphemeral = false
		e.mu.Unlock()
		return
	}
	wsID := ws.Id
	project := ws.Project
	fencingToken := ws.GetCladefsCell().GetFencingToken()
	meta, _ := workspaceCaptureMetaLocked(w, e.nowMs())
	if meta != nil && !w.rec.PreserveCaptureCell {
		meta.RejectDirty = true
	}
	e.mu.Unlock()

	captured, newCell, err := b.CaptureWorkspaceBase(ctx, wsID, project, fencingToken, meta)
	if err != nil {
		if errors.Is(err, errDirtyWorkspaceCapture) {
			slog.Info("skipping auto-capture: workspace has uncommitted edits",
				"workspace", wsID, "project", project, "err", err)
			e.mu.Lock()
			w.capturePending = false
			w.captureEphemeral = false
			if !w.rec.PreserveCaptureCell {
				w.rec.NoCapture = true
				e.saveWorkspace(w, change{what: "no-capture", detail: err.Error()})
			}
			e.mu.Unlock()
			return
		}
		slog.Warn("auto-capture workspace base failed (keeping previous project base)",
			"workspace", wsID, "project", project, "err", err)
		e.mu.Lock()
		w.capturePending = false
		w.captureEphemeral = false
		if captured != nil {
			// The base cell was already promoted into heldBases; never leave
			// the workspace record pointing at it or a restart/release could
			// alias and delete the held base.
			w.rec.CaptureBase = false
			w.rec.PreserveCaptureCell = false
			w.ws().CaptureBase = false
			w.ws().CaptureId = ""
			w.ws().CaptureMeta = nil
			w.ws().CladefsCell = nil
			e.saveWorkspace(w, change{what: "captured"})
		}
		e.mu.Unlock()
		if captured != nil {
			e.recordWarmCladefsBase(&pb.HostedProject{Name: project, ScratchEpoch: meta.ScratchEpoch}, captured, goruntime.GOARCH)
		}
		return
	}
	if e.guest != nil {
		e.guest.forgetVMCgroup(wsID)
	}

	e.mu.Lock()
	w.capturePending = false
	w.captureEphemeral = false
	w.rec.CaptureBase = false
	w.rec.PreserveCaptureCell = false
	w.ws().CaptureBase = false
	w.ws().CaptureId = ""
	w.ws().CaptureMeta = nil
	w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{}
	w.vmRetryAt = time.Time{}
	w.ws().BaseId = captured.BaseID
	w.rec.BaseSnapshot = captured.BaseID
	applyCapturedReposLocked(w, captured)
	if newCell != nil {
		w.ws().CladefsCell = newCell
	}
	e.saveWorkspace(w, change{
		what:   "captured",
		detail: fmt.Sprintf("captured project base %s (cell %d/%d v%d)", captured.BaseID, captured.Ref.Tenant, captured.Ref.Cell, captured.Ref.Version),
		feed:   feed(feedBase, fmt.Sprintf("captured %s ← %s", captured.BaseID, wsID), ref("workspace", wsID)),
	})
	e.mu.Unlock()
	e.recordWarmCladefsBase(&pb.HostedProject{Name: project, ScratchEpoch: meta.ScratchEpoch}, captured, goruntime.GOARCH)
	slog.Info("auto-captured workspace as project base",
		"workspace", wsID, "project", project, "baseId", captured.BaseID,
		"cell", captured.Ref.Cell, "version", captured.Ref.Version, "repos", maps.Clone(captured.Repos))
}

// CaptureWorkspaceBase explicitly quiesces a workspace (stopping its VM/mount),
// promotes its ephemeral cell into its home bucket if needed, versions and
// syncs it as the project's new warm shared base, and swaps the workspace onto
// a fresh ephemeral fork of the captured base.
func (e *Engine) CaptureWorkspaceBase(ctx context.Context, req *pb.CaptureWorkspaceBaseRequest) (*pb.SharedBase, error) {
	wsID := req.GetWorkspaceId()
	if err := validateID(wsID); err != nil {
		return nil, err
	}
	b := e.cladefs()
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace base capture requires a cladefs backend")
	}

	e.mu.Lock()
	if e.restarting {
		e.mu.Unlock()
		err := api.Errorf(api.CodeWorkerUnreachable, "worker is restarting; retry shortly")
		err.Retryable = true
		return nil, err
	}
	w, ok := e.workspaces[wsID]
	if !ok || w.ws().State == released || w.releasing {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", wsID)
	}
	if w.ws().Runtime != b.Kind() {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace %s runtime %q does not support cladefs base capture", wsID, w.ws().Runtime)
	}
	switch w.ws().State {
	case preparing:
		why := w.ws().Reason
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "workspace " + wsID + " is still preparing: " + why, Retryable: true}
	case failedWS:
		why := w.ws().Reason
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeWorkspaceFailed, "workspace %s failed: %s", wsID, why)
	}
	if w.capturing {
		e.mu.Unlock()
		return nil, (&api.Error{Code: api.CodeConflict, Message: "workspace " + wsID + " is already being captured", Retryable: true}).
			WithSuggestion("wait for the in-flight capture to finish, or inspect `hotbed project bases`")
	}
	if err := w.moving(); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	if w.snapshotting {
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "workspace " + wsID + " is currently being snapshotted", Retryable: true}
	}
	if w.baseRequiresSteps && len(w.rec.StepHashes) == 0 {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s started from bare OS image without project setup steps; cannot capture as project base", wsID)
	}
	var running []string
	for _, c := range e.commands {
		if c.cmd().WorkspaceId == wsID && api.Live(c.cmd().State) {
			running = append(running, c.cmd().Id)
		}
	}
	shells := e.shellsInLocked(wsID)
	if (len(running) > 0 || len(shells) > 0) && !req.GetStopCommands() {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s has %d live command(s) and %d open shell(s)", wsID, len(running), len(shells)).
			WithSuggestion("pass --stop-commands to quiesce the workspace before capturing")
	}
	w.capturing = true
	done := make(chan struct{})
	w.captureDone = done
	project := w.ws().Project
	e.recordUserActivityLocked(e.now())
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		w.capturing = false
		if w.captureDone == done {
			w.captureDone = nil
		}
		close(done)
		e.stepSoon()
		e.mu.Unlock()
	}()

	for _, cid := range running {
		if _, err := e.Stop(ctx, cid, "workspace captured as base"); err != nil {
			return nil, err
		}
	}
	if err := e.stopShells(ctx, shells, "workspace captured as base", nil); err != nil {
		return nil, err
	}
	if err := e.tmpsGone(ctx, wsID); err != nil {
		return nil, err
	}

	// Lock order matches SnapshotWorkspace and ReleaseWorkspace: w.sync -> w.vm.
	w.sync.Lock()
	defer w.sync.Unlock()
	w.vm.Lock()
	defer w.vm.Unlock()

	e.mu.Lock()
	if w.ws().State == released || w.releasing {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", wsID)
	}
	meta, _ := workspaceCaptureMetaLocked(w, e.nowMs())
	e.mu.Unlock()

	captured, newCell, err := b.CaptureWorkspaceBase(ctx, wsID, project, req.GetFencingToken(), meta)
	if err != nil {
		if captured != nil {
			e.mu.Lock()
			w.capturePending = false
			w.captureEphemeral = false
			w.rec.CaptureBase = false
			w.rec.PreserveCaptureCell = false
			w.ws().CaptureBase = false
			w.ws().CaptureId = ""
			w.ws().CaptureMeta = nil
			w.ws().CladefsCell = nil
			w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{}
			e.saveWorkspace(w, change{what: "captured"})
			e.mu.Unlock()
			e.recordWarmCladefsBase(&pb.HostedProject{Name: project, ScratchEpoch: meta.ScratchEpoch}, captured, goruntime.GOARCH)
		}
		return nil, fmt.Errorf("capture workspace %s as base: %w", wsID, err)
	}
	if e.guest != nil {
		e.guest.forgetVMCgroup(wsID)
	}

	now := e.nowMs()
	e.mu.Lock()
	w.capturePending = false
	w.captureEphemeral = false
	w.rec.CaptureBase = false
	w.rec.PreserveCaptureCell = false
	w.ws().CaptureBase = false
	w.ws().CaptureId = ""
	w.ws().CaptureMeta = nil
	w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{}
	w.vmRetryAt = time.Time{}
	w.ws().LastActiveAt = now
	w.ws().BaseId = captured.BaseID
	w.rec.BaseSnapshot = captured.BaseID
	applyCapturedReposLocked(w, captured)
	if newCell != nil {
		w.ws().CladefsCell = newCell
	}
	e.saveWorkspace(w, change{
		what:   "captured",
		detail: fmt.Sprintf("captured project base %s (cell %d/%d v%d)", captured.BaseID, captured.Ref.Tenant, captured.Ref.Cell, captured.Ref.Version),
		feed:   feed(feedBase, fmt.Sprintf("captured %s ← %s", captured.BaseID, wsID), ref("workspace", wsID)),
	})
	e.mu.Unlock()
	e.recordWarmCladefsBase(&pb.HostedProject{Name: project, ScratchEpoch: meta.ScratchEpoch}, captured, goruntime.GOARCH)
	slog.Info("captured workspace as project base",
		"workspace", wsID, "project", project, "baseId", captured.BaseID,
		"cell", captured.Ref.Cell, "version", captured.Ref.Version, "repos", maps.Clone(captured.Repos))
	return captured.shared(project, b.Kind()), nil
}

// dropCladefsWorkspace stops what runs workspace id and deletes its cell.
// Once a workspace is committed to release/drop, cleanup detaches from caller
// cancellation with bounded timeouts so a canceled ReleaseWorkspace RPC (e.g.
// client timeout or tunnel reconnect during deploy) never aborts VM teardown or
// skips DeleteWorkspace and orphans the workspace's cladefs cell.
func (e *Engine) teardownForDiscard(ctx context.Context, id string) error {
	if d, ok := e.cfg.Runtime.(interface {
		TeardownForDiscard(context.Context, string) error
	}); ok {
		return d.TeardownForDiscard(ctx, id)
	}
	return e.cfg.Runtime.Teardown(ctx, id)
}

func (e *Engine) dropCladefsWorkspace(ctx context.Context, b cladefsBackend, id string) {
	base := context.WithoutCancel(ctx)
	if e.usesRuntime(id) {
		tctx, cancel := context.WithTimeout(base, 3*time.Minute)
		if err := e.teardownForDiscard(tctx, id); err != nil {
			slog.Warn("tear down a workspace's runtime", "workspace", id, "err", err)
		}
		cancel()
	}
	dctx, cancel := context.WithTimeout(base, 30*time.Second)
	if err := b.DeleteWorkspace(dctx, id); err != nil {
		slog.Warn("delete a workspace's cladefs cell", "workspace", id, "err", err)
	}
	cancel()
}

// PrepareSnapshot pre-copies sealed extents of a live ephemeral workspace cell
// to its home bucket while the workspace stays running.
func (e *Engine) PrepareSnapshot(ctx context.Context, req *pb.PrepareSnapshotRequest) (*pb.PrepareSnapshotResponse, error) {
	wsID := req.GetWorkspaceId()
	if err := validateID(wsID); err != nil {
		return nil, err
	}
	b := e.cladefs()
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace snapshots require a cladefs backend")
	}
	e.mu.Lock()
	if e.restarting {
		e.mu.Unlock()
		err := api.Errorf(api.CodeWorkerUnreachable, "worker is restarting; retry shortly")
		err.Retryable = true
		return nil, err
	}
	w, ok := e.workspaces[wsID]
	if !ok || w.ws().State == released || w.releasing {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", wsID)
	}
	if w.ws().Runtime != b.Kind() {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace %s runtime %q does not support cladefs snapshots", wsID, w.ws().Runtime)
	}
	switch w.ws().State {
	case preparing:
		why := w.ws().Reason
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "workspace " + wsID + " is still preparing: " + why, Retryable: true}
	case failedWS:
		why := w.ws().Reason
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeWorkspaceFailed, "workspace %s failed: %s", wsID, why)
	}
	if err := w.moving(); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	if w.snapshotting {
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "workspace " + wsID + " is already being snapshotted", Retryable: true}
	}
	e.recordUserActivityLocked(e.now())
	w.ws().LastActiveAt = e.nowMs()
	e.mu.Unlock()

	tenant, cell, err := b.PrepareWorkspaceSnapshot(ctx, wsID, req.GetFencingToken())
	if err != nil {
		if errors.Is(err, storage.ErrBusy) {
			return nil, &api.Error{
				Code:      api.CodeConflict,
				Message:   fmt.Sprintf("prepare snapshot for workspace %s: %v", wsID, err),
				Retryable: true,
			}
		}
		return nil, fmt.Errorf("prepare snapshot for workspace %s: %w", wsID, err)
	}
	return &pb.PrepareSnapshotResponse{
		WorkspaceId: wsID,
		Tenant:      tenant,
		Cell:        cell,
	}, nil
}

// SnapshotWorkspace quiesces a workspace, promotes its ephemeral cell into its
// home bucket if needed, versions and syncs it durably, and either releases
// the workspace or swaps it onto a fresh ephemeral child cell.
func (e *Engine) SnapshotWorkspace(ctx context.Context, req *pb.SnapshotWorkspaceRequest) (*pb.WorkspaceSnapshot, error) {
	wsID := req.GetWorkspaceId()
	if err := validateID(wsID); err != nil {
		return nil, err
	}
	b := e.cladefs()
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace snapshots require a cladefs backend")
	}

	e.mu.Lock()
	if e.restarting {
		e.mu.Unlock()
		err := api.Errorf(api.CodeWorkerUnreachable, "worker is restarting; retry shortly")
		err.Retryable = true
		return nil, err
	}
	w, ok := e.workspaces[wsID]
	if !ok || w.ws().State == released || w.releasing {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", wsID)
	}
	if w.ws().Runtime != b.Kind() {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace %s runtime %q does not support cladefs snapshots", wsID, w.ws().Runtime)
	}
	switch w.ws().State {
	case preparing:
		why := w.ws().Reason
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "workspace " + wsID + " is still preparing: " + why, Retryable: true}
	case failedWS:
		why := w.ws().Reason
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeWorkspaceFailed, "workspace %s failed: %s", wsID, why)
	}
	if err := w.moving(); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	if w.snapshotting {
		e.mu.Unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: "workspace " + wsID + " is already being snapshotted", Retryable: true}
	}
	var running []string
	for _, c := range e.commands {
		if c.cmd().WorkspaceId == wsID && api.Live(c.cmd().State) {
			running = append(running, c.cmd().Id)
		}
	}
	shells := e.shellsInLocked(wsID)
	if (len(running) > 0 || len(shells) > 0) && !req.GetStopCommands() && !req.GetRelease() {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s has %d live command(s) and %d open shell(s)", wsID, len(running), len(shells)).
			WithSuggestion("pass --stop-commands or --release to quiesce the workspace before snapshotting")
	}
	w.snapshotting = true
	done := make(chan struct{})
	w.snapshotDone = done
	captureDone := w.captureDone
	project := w.ws().Project
	sessionID := w.ws().SessionId
	wsRuntime := w.ws().Runtime
	agent := w.ws().Agent
	e.recordUserActivityLocked(e.now())
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		w.snapshotting = false
		if w.snapshotDone == done {
			w.snapshotDone = nil
		}
		close(done)
		e.stepSoon()
		e.mu.Unlock()
	}()

	if captureDone != nil {
		select {
		case <-captureDone:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for _, cid := range running {
		if _, err := e.Stop(ctx, cid, "workspace snapshotted"); err != nil {
			return nil, err
		}
	}
	if err := e.stopShells(ctx, shells, "workspace snapshotted", nil); err != nil {
		return nil, err
	}
	if err := e.tmpsGone(ctx, wsID); err != nil {
		return nil, err
	}

	// Lock order matches ReleaseWorkspace: w.sync -> w.vm.
	w.sync.Lock()
	defer w.sync.Unlock()
	w.vm.Lock()
	defer w.vm.Unlock()

	e.mu.Lock()
	if w.ws().State == released || w.releasing {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", wsID)
	}
	e.mu.Unlock()

	snapID := req.GetSnapshotId()
	if snapID == "" {
		snapID = "snap-" + randomHex(8)
	}
	res, err := b.SnapshotWorkspace(ctx, wsID, req.GetFencingToken(), req.GetRelease())
	if err != nil {
		if res != nil && res.SnapCell != nil {
			// The snapshot cell is durable in the bucket; never leave the
			// workspace record pointing at it or a future release could
			// alias and delete the snapshot cell.
			e.mu.Lock()
			w.capturePending = false
			w.rec.CaptureBase = false
			w.ws().CaptureBase = false
			w.ws().CladefsCell = nil
			w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{}
			e.saveWorkspace(w, change{what: "snapshotted"})
			e.mu.Unlock()
		}
		return nil, fmt.Errorf("snapshot workspace %s: %w", wsID, err)
	}
	if e.guest != nil {
		e.guest.forgetVMCgroup(wsID)
	}

	now := e.nowMs()
	e.mu.Lock()
	snapMeta := workspaceMetaProtoLocked(w)
	w.capturePending = false
	w.rec.CaptureBase = false
	w.rec.PreserveCaptureCell = false
	w.ws().CaptureBase = false
	w.ws().CaptureId = ""
	w.ws().CaptureMeta = nil
	w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{}
	w.vmRetryAt = time.Time{}
	w.ws().LastActiveAt = now
	if req.GetRelease() {
		w.ws().State = released
		w.ws().CladefsCell = nil
		w.rec.Volume = ""
		e.saveWorkspace(w, change{
			what:   "released",
			detail: fmt.Sprintf("snapshotted %s (cell %d/%d v%d) and released", snapID, res.SnapCell.Tenant, res.SnapCell.Cell, res.SnapCell.Version),
			feed:   feed(feedRelease, fmt.Sprintf("snapshot+release %s → %s · %s", wsID, snapID, agent), ref("workspace", wsID)),
		})
		e.dropSuperseded(project)
		e.collectSoon()
	} else {
		w.ws().CladefsCell = res.NewCell
		e.saveWorkspace(w, change{
			what:   "snapshotted",
			detail: fmt.Sprintf("snapshotted %s (cell %d/%d v%d)", snapID, res.SnapCell.Tenant, res.SnapCell.Cell, res.SnapCell.Version),
			feed:   feed(feedBase, fmt.Sprintf("snapshot %s → %s", wsID, snapID), ref("workspace", wsID)),
		})
	}
	e.mu.Unlock()

	return &pb.WorkspaceSnapshot{
		Id:               snapID,
		Name:             req.GetName(),
		Project:          project,
		WorkspaceId:      wsID,
		SessionId:        sessionID,
		NodeId:           e.cfg.NodeID,
		Arch:             res.SnapCell.Arch,
		Runtime:          wsRuntime,
		Cell:             res.SnapCell,
		CreatedAt:        now,
		SegmentsUploaded: res.SegmentsUploaded,
		ExtentsUploaded:  res.ExtentsUploaded,
		BytesUploaded:    res.BytesUploaded,
		Meta:             snapMeta,
	}, nil
}

// DeleteWorkspaceSnapshot deletes a durable snapshot's bucket cell on cladefs.
func (e *Engine) DeleteWorkspaceSnapshot(ctx context.Context, req *pb.DeleteWorkspaceSnapshotRequest) (*pb.DeleteWorkspaceSnapshotResponse, error) {
	b := e.cladefs()
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace snapshots require a cladefs backend")
	}
	if err := b.DeleteSnapshotCell(ctx, req.GetCell()); err != nil {
		return nil, err
	}
	return &pb.DeleteWorkspaceSnapshotResponse{
		Id:      req.GetId(),
		Deleted: true,
	}, nil
}

// DeleteWorkspaceCapture deletes a discarded resumable capture's bucket cell on cladefs.
func (e *Engine) DeleteWorkspaceCapture(ctx context.Context, req *pb.DeleteWorkspaceCaptureRequest) (*pb.DeleteWorkspaceCaptureResponse, error) {
	b := e.cladefs()
	if b == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace captures require a cladefs backend")
	}
	if err := b.DeleteSnapshotCell(ctx, req.GetCell()); err != nil {
		return nil, err
	}
	return &pb.DeleteWorkspaceCaptureResponse{
		Id:      req.GetId(),
		Deleted: true,
	}, nil
}

// reconnectStore waits for cladefsd, as ccfg reaches it, to answer probe,
// readies the new store with ready (when set), and takes it.
func (c *cladefsCore) reconnectStore(ctx context.Context, ccfg cladefs.Config, probe func(context.Context, *cladefs.Store) (uint64, error), ready func(*cladefs.Store) error) (uint64, error) {
	st, inc, err := waitForCladefsReconnect(ctx, ccfg, cladefsdStartWait, probe)
	if err != nil {
		return 0, err
	}
	if ready != nil {
		if err := ready(st); err != nil {
			_ = st.Close()
			return 0, err
		}
	}
	c.swapStore(st, inc)
	return inc, nil
}

// cladefs returns the cladefs backend cfg runs on, or nil.
func (cfg *EngineConfig) cladefs() cladefsBackend {
	if cfg.VM != nil {
		return cfg.VM
	}
	return nil
}
