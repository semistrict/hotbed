package reapi

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sync/singleflight"

	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/storage"
)

const (
	defaultMaxMountedEROFS  = 64
	erofsAbsentNegativeTTL  = 30 * time.Second
	erofsUnmountCloseBudget = 10 * time.Second
)

var erofsUnmountBusyBackoffs = []time.Duration{
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	400 * time.Millisecond,
}

// EROFSCellRef identifies an immutable CladeFS Kind::Disk version holding a
// deterministic EROFS image for one REAPI Merkle Directory digest.
type EROFSCellRef struct {
	Tenant  uint64 `json:"tenant"`
	Cell    uint64 `json:"cell"`
	Version uint64 `json:"version"`
}

// EROFSBlockStore abstracts the cladefsd RPCs needed to publish and mount
// read-only EROFS Kind::Disk versions via Linux ublk.
type EROFSBlockStore interface {
	PickRoot() string
	ImportRawImage(ctx context.Context, imagePath string, capBytes uint64) (EROFSCellRef, error)
	MountDisk(ctx context.Context, tenant, cell, version uint64) (device string, sizeBytes uint64, err error)
	UnmountDisk(ctx context.Context, tenant, cell, version uint64, force bool) error
}

// CladeFSEROFSMounterConfig configures a CladeFSEROFSMounter.
type CladeFSEROFSMounterConfig struct {
	// WorkDir is the worker's REAPI directory; EROFS mountpoints live under
	// <WorkDir>/erofs/ and temporary staging trees under <WorkDir>/erofs-stage/.
	WorkDir string
	// StoreProvider returns the worker's live cladefsd block store (or nil when
	// cladefsd is unavailable). Detecting a changed store identity automatically
	// invalidates pre-restart ublk mounts.
	StoreProvider func() EROFSBlockStore
	// Remote is the optional shared R2 ObjectStore used to publish and discover
	// <RemotePrefix>/erofs/<hash>-<size>.json mappings across cluster nodes.
	Remote       ObjectStore
	RemotePrefix string
	// MaxMounted bounds concurrent active /dev/ublkbN + EROFS host mounts.
	MaxMounted int

	// Overridable OS hooks for unit testing without kernel ublk/mkfs.erofs.
	canMount     func() bool
	hasMkfs      func() bool
	buildImage   func(ctx context.Context, srcDir, imgPath string) error
	mountFS      func(device, mountPoint string) error
	unmountFS    func(mountPoint string, force bool) error
	now          func() time.Time
	busyBackoffs []time.Duration
}

type erofsIndexRecord struct {
	Tenant     uint64 `json:"tenant"`
	Cell       uint64 `json:"cell"`
	Version    uint64 `json:"version"`
	ImageBytes uint64 `json:"imageBytes"`
	Files      int    `json:"files"`
}

type mountedEROFSEntry struct {
	key        string
	ref        EROFSCellRef
	device     string
	mountPoint string
	files      int
	pins       int
	elem       *list.Element
}

// CladeFSEROFSMounter implements SubtreeMounter by building deterministic EROFS
// images of large immutable REAPI subtrees (>=256 files), importing them once
// into CladeFS Kind::Disk versions, indexing (dirDigest -> cell/version) in
// shared R2, and mounting them read-only via cladefsd's ublk MountDisk RPC.
type CladeFSEROFSMounter struct {
	mountRoot     string
	stageRoot     string
	storeProvider func() EROFSBlockStore
	remote        ObjectStore
	remotePrefix  string
	maxMounted    int

	canMount     func() bool
	hasMkfs      func() bool
	buildImage   func(ctx context.Context, srcDir, imgPath string) error
	mountFS      func(device, mountPoint string) error
	unmountFS    func(mountPoint string, force bool) error
	now          func() time.Time
	busyBackoffs []time.Duration

	unavailable atomic.Bool

	mu         sync.Mutex
	lastStore  EROFSBlockStore
	order      *list.List // front = MRU; values are *mountedEROFSEntry
	mounted    map[string]*mountedEROFSEntry
	absent     map[string]time.Time // negative cache for unbuilt remote index keys
	refUsers   map[EROFSCellRef]int
	unmounting map[EROFSCellRef]chan struct{}
	unmountWG  sync.WaitGroup
	attachGrp  singleflight.Group
	buildGrp   singleflight.Group
}

// NewCladeFSEROFSMounter initializes a CladeFSEROFSMounter rooted under
// cfg.WorkDir and cleans up any stale EROFS mountpoints from a prior crash.
func NewCladeFSEROFSMounter(cfg CladeFSEROFSMounterConfig) (*CladeFSEROFSMounter, error) {
	if cfg.WorkDir == "" {
		return nil, errors.New("reapi erofs mounter: WorkDir is required")
	}
	if cfg.StoreProvider == nil {
		return nil, errors.New("reapi erofs mounter: StoreProvider is required")
	}
	mountRoot := filepath.Join(cfg.WorkDir, "erofs")
	stageRoot := filepath.Join(cfg.WorkDir, "erofs-stage")
	for _, d := range []string{mountRoot, stageRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("reapi erofs mounter: mkdir %s: %w", d, err)
		}
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.RemotePrefix), "/")
	if prefix == "" {
		prefix = DefaultR2Prefix
	}
	if cfg.MaxMounted <= 0 {
		cfg.MaxMounted = defaultMaxMountedEROFS
	}
	if cfg.canMount == nil {
		cfg.canMount = erofsOSCanMount
	}
	if cfg.hasMkfs == nil {
		cfg.hasMkfs = erofsOSHasMkfs
	}
	if cfg.buildImage == nil {
		cfg.buildImage = erofsOSBuildImage
	}
	if cfg.mountFS == nil {
		cfg.mountFS = erofsOSMount
	}
	if cfg.unmountFS == nil {
		cfg.unmountFS = erofsOSUnmount
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	busyBackoffs := cfg.busyBackoffs
	if busyBackoffs == nil {
		busyBackoffs = erofsUnmountBusyBackoffs
	}
	m := &CladeFSEROFSMounter{
		mountRoot:     mountRoot,
		stageRoot:     stageRoot,
		storeProvider: cfg.StoreProvider,
		remote:        cfg.Remote,
		remotePrefix:  prefix,
		maxMounted:    cfg.MaxMounted,
		canMount:      cfg.canMount,
		hasMkfs:       cfg.hasMkfs,
		buildImage:    cfg.buildImage,
		mountFS:       cfg.mountFS,
		unmountFS:     cfg.unmountFS,
		now:           cfg.now,
		busyBackoffs:  busyBackoffs,
		order:         list.New(),
		mounted:       make(map[string]*mountedEROFSEntry, 16),
		absent:        make(map[string]time.Time, 64),
		refUsers:      make(map[EROFSCellRef]int, 16),
		unmounting:    make(map[EROFSCellRef]chan struct{}, 8),
	}
	m.sweepStale()
	return m, nil
}

func (m *CladeFSEROFSMounter) sweepStale() {
	if ents, err := os.ReadDir(m.stageRoot); err == nil {
		for _, ent := range ents {
			_ = removeImmutableTree(filepath.Join(m.stageRoot, ent.Name()))
		}
	}
	if ents, err := os.ReadDir(m.mountRoot); err == nil {
		for _, ent := range ents {
			p := filepath.Join(m.mountRoot, ent.Name())
			_ = m.unmountFS(p, true)
			_ = os.RemoveAll(p)
		}
	}
}

func (m *CladeFSEROFSMounter) indexKey(key string) string {
	return fmt.Sprintf("%s/erofs/%s.json", m.remotePrefix, key)
}

// liveStore returns the current cladefsd store, resetting cached mounts if
// cladefsd reconnected (mounted ublk disks do not persist across daemon restarts).
func (m *CladeFSEROFSMounter) liveStore() (EROFSBlockStore, error) {
	if !m.canMount() {
		return nil, ErrSubtreeMountUnavailable
	}
	if m.unavailable.Load() {
		return nil, ErrSubtreeMountUnavailable
	}
	st := m.storeProvider()
	if st == nil {
		return nil, ErrSubtreeMountUnavailable
	}
	m.mu.Lock()
	var stale []*mountedEROFSEntry
	if m.lastStore != nil && m.lastStore != st {
		// cladefsd restarted/reconnected: detach pre-restart host mounts so new
		// actions re-mount fresh ublk devices instead of hitting EIO.
		for _, ent := range m.mounted {
			stale = append(stale, ent)
		}
		m.mounted = make(map[string]*mountedEROFSEntry, 16)
		m.order.Init()
	}
	m.lastStore = st
	m.mu.Unlock()
	if len(stale) > 0 {
		// Detach pre-restart mounts synchronously (MNT_DETACH) so no stale
		// mount can linger or race with re-mounting after daemon reconnect.
		m.detachEntries(nil, stale, true)
	}
	return st, nil
}

func (m *CladeFSEROFSMounter) lookupAndPin(key string) (string, func(), bool) {
	m.mu.Lock()
	ent, ok := m.mounted[key]
	if !ok {
		m.mu.Unlock()
		return "", nil, false
	}
	m.order.MoveToFront(ent.elem)
	ent.pins++
	mp := ent.mountPoint
	m.mu.Unlock()
	return mp, m.makeUnpin(ent), true
}

func (m *CladeFSEROFSMounter) makeUnpin(ent *mountedEROFSEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if ent.pins > 0 {
				ent.pins--
			}
			var evicted []*mountedEROFSEntry
			var store EROFSBlockStore
			if ent.pins == 0 && len(m.mounted) > m.maxMounted {
				evicted = m.evictLocked(nil)
				store = m.lastStore
			}
			m.mu.Unlock()
			m.detachEntriesAsync(store, evicted, false)
		})
	}
}

// TryAttachExisting implements SubtreeMounter.
func (m *CladeFSEROFSMounter) TryAttachExisting(ctx context.Context, d *re.Digest) (string, func(), bool, error) {
	if d == nil || IsEmptyDigest(d) {
		return "", nil, false, nil
	}
	store, err := m.liveStore()
	if err != nil {
		return "", nil, false, err
	}
	key := subtreeKey(d)
	if mp, rel, ok := m.lookupAndPin(key); ok {
		return mp, rel, true, nil
	}
	if m.remote == nil {
		return "", nil, false, nil
	}
	m.mu.Lock()
	if ts, neg := m.absent[key]; neg && m.now().Sub(ts) < erofsAbsentNegativeTTL {
		m.mu.Unlock()
		return "", nil, false, nil
	}
	m.mu.Unlock()

	resCh := m.attachGrp.DoChan(key, func() (any, error) {
		if m.isMounted(key) {
			return true, nil
		}
		attachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()

		rec, found, err := m.fetchRemoteIndex(attachCtx, key)
		if err != nil {
			return false, err
		}
		if !found {
			m.mu.Lock()
			m.absent[key] = m.now()
			m.mu.Unlock()
			return false, nil
		}
		ref := EROFSCellRef{Tenant: rec.Tenant, Cell: rec.Cell, Version: rec.Version}
		if err := m.attachCell(attachCtx, store, key, ref, rec.Files); err != nil {
			if cladefs.IsGone(err) {
				// Index pointed at a GC'd/deleted cell: clear negative cache so
				// EnsureMounted can rebuild and overwrite the index cleanly.
				return false, nil
			}
			return false, err
		}
		return true, nil
	})
	select {
	case <-ctx.Done():
		return "", nil, false, ctx.Err()
	case r := <-resCh:
		if r.Err != nil {
			return "", nil, false, r.Err
		}
		if !r.Val.(bool) {
			return "", nil, false, nil
		}
		if mp, rel, ok := m.lookupAndPin(key); ok {
			return mp, rel, true, nil
		}
		return "", nil, false, nil
	}
}

// EnsureMounted implements SubtreeMounter.
func (m *CladeFSEROFSMounter) EnsureMounted(
	ctx context.Context,
	d *re.Digest,
	stats SubtreeStats,
	materializeLocal func(ctx context.Context, dst string) error,
) (string, func(), error) {
	if d == nil || IsEmptyDigest(d) {
		return "", nil, ErrSubtreeMountUnavailable
	}
	store, err := m.liveStore()
	if err != nil {
		return "", nil, err
	}
	key := subtreeKey(d)
	if mp, rel, ok := m.lookupAndPin(key); ok {
		return mp, rel, nil
	}
	// Check if another node published an EROFS image for d before building one.
	if mp, rel, ok, aerr := m.TryAttachExisting(ctx, d); aerr == nil && ok {
		return mp, rel, nil
	} else if errors.Is(aerr, ErrSubtreeMountUnavailable) {
		return "", nil, aerr
	}

	if !m.hasMkfs() {
		return "", nil, fmt.Errorf("%w: mkfs.erofs not available", ErrSubtreeMountUnavailable)
	}

	resCh := m.buildGrp.DoChan(key, func() (any, error) {
		if m.isMounted(key) {
			return nil, nil
		}
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), subtreeBuildTimeout)
		defer cancel()

		// Re-check shared R2 index in case a peer finished publishing while we waited.
		if m.remote != nil {
			if rec, found, err := m.fetchRemoteIndex(buildCtx, key); err == nil && found {
				ref := EROFSCellRef{Tenant: rec.Tenant, Cell: rec.Cell, Version: rec.Version}
				if aerr := m.attachCell(buildCtx, store, key, ref, rec.Files); aerr == nil {
					return nil, nil
				} else if errors.Is(aerr, ErrSubtreeMountUnavailable) {
					return nil, aerr
				}
			}
		}

		// 1. Materialize the exact Merkle subtree into a temporary staging tree.
		stageDir := filepath.Join(m.stageRoot, key+".tmp-"+newExecID())
		treeDir := filepath.Join(stageDir, "tree")
		if err := os.MkdirAll(treeDir, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir erofs stage %s: %w", treeDir, err)
		}
		defer func() { _ = removeImmutableTree(stageDir) }()

		if err := materializeLocal(buildCtx, treeDir); err != nil {
			return nil, err
		}

		// 2. Build a deterministic uncompressed EROFS image in cladefsd's staging root.
		imgRoot := store.PickRoot()
		if imgRoot == "" {
			imgRoot = stageDir
		}
		imgPath := filepath.Join(imgRoot, fmt.Sprintf("reapi-erofs-%s-%s.img", key, newExecID()))
		defer func() { _ = os.Remove(imgPath) }()

		if err := m.buildImage(buildCtx, treeDir, imgPath); err != nil {
			return nil, err
		}
		st, err := os.Stat(imgPath)
		if err != nil {
			return nil, fmt.Errorf("stat erofs image %s: %w", imgPath, err)
		}

		// 3. Import the raw EROFS image into a CladeFS Kind::Disk version synced to R2.
		ref, err := store.ImportRawImage(buildCtx, imgPath, uint64(st.Size()))
		if err != nil {
			if cladefs.IsNotSupported(err) {
				m.unavailable.Store(true)
				return nil, fmt.Errorf("%w: %v", ErrSubtreeMountUnavailable, err)
			}
			return nil, fmt.Errorf("import erofs image for %s: %w", key, err)
		}

		// 4. Mount the version read-only via cladefsd ublk + kernel erofs.
		if err := m.attachCell(buildCtx, store, key, ref, stats.Files); err != nil {
			return nil, err
		}

		// 5. Publish the (dirDigest -> cell/version) index record in shared R2
		// so every other worker node attaches in <5ms without rebuilding.
		if m.remote != nil {
			recBytes, merr := json.Marshal(erofsIndexRecord{
				Tenant:     ref.Tenant,
				Cell:       ref.Cell,
				Version:    ref.Version,
				ImageBytes: uint64(st.Size()),
				Files:      stats.Files,
			})
			if merr == nil {
				if perr := m.remote.Put(buildCtx, m.indexKey(key), bytes.NewReader(recBytes), int64(len(recBytes))); perr != nil {
					slog.Warn("REAPI: publish EROFS index to R2", "digest", key, "err", perr)
				}
			}
		}
		m.mu.Lock()
		delete(m.absent, key)
		m.mu.Unlock()
		slog.Info("REAPI: published shared CladeFS EROFS subtree",
			"digest", key,
			"files", stats.Files,
			"imageBytes", st.Size(),
			"cell", cladefs.FormatCellID(ref.Tenant, ref.Cell),
			"version", ref.Version,
		)
		return nil, nil
	})
	select {
	case <-ctx.Done():
		return "", nil, ctx.Err()
	case r := <-resCh:
		if r.Err != nil {
			return "", nil, r.Err
		}
		if mp, rel, ok := m.lookupAndPin(key); ok {
			return mp, rel, nil
		}
		return "", nil, ErrSubtreeMountUnavailable
	}
}

func (m *CladeFSEROFSMounter) isMounted(key string) bool {
	m.mu.Lock()
	_, ok := m.mounted[key]
	m.mu.Unlock()
	return ok
}

func (m *CladeFSEROFSMounter) fetchRemoteIndex(ctx context.Context, key string) (erofsIndexRecord, bool, error) {
	rc, _, err := m.remote.Get(ctx, m.indexKey(key))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return erofsIndexRecord{}, false, nil
		}
		return erofsIndexRecord{}, false, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, 64*1024))
	if err != nil {
		return erofsIndexRecord{}, false, err
	}
	var rec erofsIndexRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return erofsIndexRecord{}, false, nil
	}
	if rec.Cell == 0 || rec.Version == 0 {
		return erofsIndexRecord{}, false, nil
	}
	return rec, true, nil
}

func (m *CladeFSEROFSMounter) acquireRef(ctx context.Context, ref EROFSCellRef) error {
	for {
		m.mu.Lock()
		waitCh := m.unmounting[ref]
		if waitCh == nil {
			m.refUsers[ref]++
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (m *CladeFSEROFSMounter) releaseRef(ctx context.Context, store EROFSBlockStore, ref EROFSCellRef, force bool) error {
	m.mu.Lock()
	if n := m.refUsers[ref]; n > 1 {
		m.refUsers[ref] = n - 1
		m.mu.Unlock()
		return nil
	}
	delete(m.refUsers, ref)
	if store == nil {
		m.mu.Unlock()
		return nil
	}
	done := make(chan struct{})
	m.unmounting[ref] = done
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.unmounting, ref)
		close(done)
		m.mu.Unlock()
	}()

	return m.unmountDiskWithRetry(ctx, store, ref, force)
}

func (m *CladeFSEROFSMounter) unmountDiskWithRetry(ctx context.Context, store EROFSBlockStore, ref EROFSCellRef, force bool) error {
	err := store.UnmountDisk(ctx, ref.Tenant, ref.Cell, ref.Version, force)
	if err == nil || force || !errors.Is(err, storage.ErrBusy) {
		return err
	}
	// On Linux, umount(2) can return before the kernel finishes releasing the
	// superblock's exclusive block-device holder (blkdev_put via task_work/RCU),
	// causing an immediate UnmountDisk(force=false) O_EXCL check to see EBUSY.
	for _, wait := range m.busyBackoffs {
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return err
			}
		}
		err = store.UnmountDisk(ctx, ref.Tenant, ref.Cell, ref.Version, force)
		if err == nil || !errors.Is(err, storage.ErrBusy) {
			return err
		}
	}
	return err
}

func (m *CladeFSEROFSMounter) attachCell(ctx context.Context, store EROFSBlockStore, key string, ref EROFSCellRef, files int) error {
	if err := m.acquireRef(ctx, ref); err != nil {
		return err
	}
	device, _, err := store.MountDisk(ctx, ref.Tenant, ref.Cell, ref.Version)
	if err != nil {
		_ = m.releaseRef(ctx, nil, ref, false)
		if cladefs.IsNotSupported(err) {
			m.unavailable.Store(true)
			return fmt.Errorf("%w: cladefsd MountDisk unsupported: %v", ErrSubtreeMountUnavailable, err)
		}
		return err
	}

	// Use a unique mountpoint directory per mount instance so an evicted or
	// detaching mount of the same digest can never collide with a fresh mount.
	mountPoint := filepath.Join(m.mountRoot, key+"-"+newExecID())
	if err := os.MkdirAll(mountPoint, 0o755); err != nil {
		_ = m.releaseRef(ctx, store, ref, false)
		return fmt.Errorf("mkdir erofs mountpoint %s: %w", mountPoint, err)
	}
	if err := m.mountFS(device, mountPoint); err != nil {
		_ = os.Remove(mountPoint)
		_ = m.releaseRef(ctx, store, ref, false)
		if errors.Is(err, ErrSubtreeMountUnavailable) {
			m.unavailable.Store(true)
		}
		return err
	}

	m.mu.Lock()
	var evicted []*mountedEROFSEntry
	var dupMount bool
	if ent, exists := m.mounted[key]; exists {
		m.order.MoveToFront(ent.elem)
		dupMount = true
	} else {
		ent := &mountedEROFSEntry{
			key:        key,
			ref:        ref,
			device:     device,
			mountPoint: mountPoint,
			files:      files,
		}
		ent.elem = m.order.PushFront(ent)
		m.mounted[key] = ent
		delete(m.absent, key)
		evicted = m.evictLocked(ent)
	}
	m.mu.Unlock()
	if dupMount {
		_ = m.unmountFS(mountPoint, false)
		_ = os.Remove(mountPoint)
		_ = m.releaseRef(ctx, store, ref, false)
	}
	m.detachEntriesAsync(store, evicted, false)
	return nil
}

func (m *CladeFSEROFSMounter) evictLocked(keep *mountedEROFSEntry) []*mountedEROFSEntry {
	var evicted []*mountedEROFSEntry
	for el := m.order.Back(); el != nil && len(m.mounted) > m.maxMounted; {
		prev := el.Prev()
		ent := el.Value.(*mountedEROFSEntry)
		if ent == keep || ent.pins > 0 {
			el = prev
			continue
		}
		m.order.Remove(el)
		delete(m.mounted, ent.key)
		evicted = append(evicted, ent)
		el = prev
	}
	return evicted
}

func (m *CladeFSEROFSMounter) detachEntries(store EROFSBlockStore, entries []*mountedEROFSEntry, force bool) {
	if len(entries) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), erofsUnmountCloseBudget)
	defer cancel()
	for _, ent := range entries {
		if err := m.unmountFS(ent.mountPoint, force); err != nil {
			slog.Warn("REAPI: unmount EROFS subtree", "mountPoint", ent.mountPoint, "err", err)
		}
		_ = os.Remove(ent.mountPoint)
		if err := m.releaseRef(ctx, store, ent.ref, force); err != nil {
			slog.Warn("REAPI: unmount cladefsd ublk disk", "cell", cladefs.FormatCellID(ent.ref.Tenant, ent.ref.Cell), "version", ent.ref.Version, "err", err)
		}
	}
}

func (m *CladeFSEROFSMounter) detachEntriesAsync(store EROFSBlockStore, entries []*mountedEROFSEntry, force bool) {
	if len(entries) == 0 {
		return
	}
	m.unmountWG.Add(1)
	go func() {
		defer m.unmountWG.Done()
		m.detachEntries(store, entries, force)
	}()
}

// Close implements SubtreeMounter: unmounts every active EROFS mountpoint and
// detaches its underlying cladefsd ublk device cleanly.
func (m *CladeFSEROFSMounter) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	entries := make([]*mountedEROFSEntry, 0, len(m.mounted))
	for _, ent := range m.mounted {
		entries = append(entries, ent)
	}
	m.mounted = make(map[string]*mountedEROFSEntry)
	m.order.Init()
	store := m.lastStore
	m.mu.Unlock()

	if len(entries) > 0 {
		m.detachEntries(store, entries, true)
	}
	m.unmountWG.Wait()
	return nil
}
