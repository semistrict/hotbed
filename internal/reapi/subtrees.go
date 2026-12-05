package reapi

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sync/singleflight"
)

const (
	// DefaultMinLocalSubtreeFiles is the minimum recursive file count for caching
	// a reused immutable directory as a local read-only subtree bind mount.
	DefaultMinLocalSubtreeFiles = 16

	// DefaultMinEROFSSubtreeFiles is the minimum recursive file count for
	// promoting an immutable subtree to a shared CladeFS EROFS Kind::Disk mount.
	DefaultMinEROFSSubtreeFiles = 256

	// DefaultMinSubtreeSightings gates new local subtree builds on reuse so
	// per-action volatile parent directories (e.g. third_party/ or build/ whose
	// digest varies per .cc file) are never materialized into the subtree cache
	// while shared subtrees are cached locally on their second action.
	DefaultMinSubtreeSightings = 2

	// DefaultMinEROFSSubtreeSightings gates cluster-shared CladeFS EROFS image
	// publication (mkfs.erofs + ImportDisk + R2 upload + ublk slot) on sustained
	// reuse so per-target Chromium gen/ subtrees (~2,200 files reused by only a
	// handful of .cc files) stay in the fast local hardlink cache while hot
	// toolchains (sysroot, llvm-build, libc++) promote to shared EROFS mounts.
	DefaultMinEROFSSubtreeSightings = 16

	// DefaultMaxActionBindMounts caps read-only bind mounts per action so small
	// subtrees cannot bloat mount setup inside CLONE_NEWNS.
	DefaultMaxActionBindMounts = 32

	// DefaultMaxLocalSubtreeSlots reserves half of an action's bind-mount budget
	// for large (>= DefaultMinEROFSSubtreeFiles) subtrees so many 16-file dirs
	// cannot crowd out sysroot/toolchain mounts.
	DefaultMaxLocalSubtreeSlots = 16

	// DefaultMaxSubtreeEntries caps the number of cached local immutable subtrees.
	DefaultMaxSubtreeEntries = 256

	// DefaultMinSubtreeCacheBytes is the floor on local subtree cache budget.
	DefaultMinSubtreeCacheBytes = 1 << 30 // 1 GiB

	maxSubtreeSightingsWindow = 32768
	subtreeBuildTimeout       = 5 * time.Minute
)

// ErrSubtreeMountUnavailable is returned by a SubtreeMounter when kernel ublk,
// cladefsd, or mkfs.erofs is unavailable on this host, signaling fallback to
// the local immutable directory cache.
var ErrSubtreeMountUnavailable = errors.New("reapi: subtree mounter unavailable")

// SubtreeMounter mounts large immutable REAPI Merkle subtrees (e.g.
// deterministic EROFS images stored as CladeFS Kind::Disk versions and exposed
// read-only via cladefsd ublk) onto host read-only mountpoints shared across
// concurrent actions and cluster nodes.
type SubtreeMounter interface {
	// TryAttachExisting checks whether a mounted image for d already exists
	// (locally or published by another node) and pins it without building a new
	// image. Returns ("", nil, false, nil) when no existing image is available.
	TryAttachExisting(ctx context.Context, d *re.Digest) (mountPath string, release func(), ok bool, err error)

	// EnsureMounted returns a host read-only directory path containing the exact
	// Merkle tree rooted at d, building and publishing the image once if needed.
	// The returned release function unpins the mount when the action finishes.
	EnsureMounted(ctx context.Context, d *re.Digest, stats SubtreeStats, materializeLocal func(ctx context.Context, dst string) error) (mountPath string, release func(), err error)

	// Close unmounts any host mounts owned by this mounter.
	Close() error
}

// sandboxBindMount describes one read-only bind mount applied inside an
// action's private Linux mount namespace (CLONE_NEWNS).
type sandboxBindMount struct {
	Src       string `json:"src"`       // absolute host path (cached immutable subtree or EROFS mountpoint)
	RelTarget string `json:"relTarget"` // slash-separated path relative to inputRoot
}

// writablePlan records which relative paths inside inputRoot must stay real
// writable directories (never read-only bind-mounted).
type writablePlan struct {
	// ancestors holds "" (root) plus every slash-separated prefix of workRel
	// and every declared output path.
	ancestors map[string]struct{}
	// subtrees holds every declared output path relative to inputRoot; any
	// directory at or beneath one of these paths stays writable so actions may
	// write into declared output directories.
	subtrees []string
}

func buildWritablePlan(inputRoot, workRel string, outputFull []string) *writablePlan {
	p := &writablePlan{
		ancestors: map[string]struct{}{"": {}},
	}
	addPrefixes := func(relSlash string) {
		if relSlash == "" || relSlash == "." {
			return
		}
		cur := ""
		for _, part := range strings.Split(relSlash, "/") {
			if part == "" || part == "." {
				continue
			}
			if cur == "" {
				cur = part
			} else {
				cur += "/" + part
			}
			p.ancestors[cur] = struct{}{}
		}
	}
	addPrefixes(workRel)
	for _, full := range outputFull {
		rel, err := filepath.Rel(inputRoot, full)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == "." || relSlash == "" {
			p.subtrees = append(p.subtrees, "")
			continue
		}
		addPrefixes(relSlash)
		p.subtrees = append(p.subtrees, relSlash)
	}
	return p
}

// isWritable reports whether relSlash (slash-separated path relative to
// inputRoot) must remain a real writable directory and cannot be read-only
// bind-mounted.
func (p *writablePlan) isWritable(relSlash string) bool {
	if p == nil {
		return true
	}
	if _, ok := p.ancestors[relSlash]; ok {
		return true
	}
	for _, sub := range p.subtrees {
		if sub == "" || relSlash == sub || strings.HasPrefix(relSlash, sub+"/") {
			return true
		}
	}
	return false
}

type subtreeCacheConfig struct {
	Root              string
	MaxBytes          int64
	MaxEntries        int
	MinLocalFiles     int
	MinEROFSFiles     int
	MinSightings      int
	MinEROFSSightings int
	Mounter           SubtreeMounter
}

type subtreeMeta struct {
	Files      int   `json:"files"`
	TotalBytes int64 `json:"bytes"`
}

type subtreeEntry struct {
	key      string
	dirPath  string // <root>/<key>
	treePath string // <root>/<key>/tree (exact Merkle content, bind-mounted directly)
	files    int
	bytes    int64
	pins     int
	elem     *list.Element
}

// subtreeCache caches immutable REAPI Merkle subtrees as read-only local
// directories (and delegates large subtrees to an optional SubtreeMounter such
// as CladeFS EROFS over ublk) for O(1) read-only bind mounts per action.
type subtreeCache struct {
	root              string
	maxBytes          int64
	maxEntries        int
	minLocalFiles     int
	minEROFSFiles     int
	minSightings      int
	minEROFSSightings int
	mounter           SubtreeMounter

	mounterWarned atomic.Bool

	sightMu       sync.Mutex
	curSightings  map[string]int
	prevSightings map[string]int

	mu      sync.Mutex
	bytes   int64
	order   *list.List // front = most recently used; values are *subtreeEntry
	entries map[string]*subtreeEntry

	buildGroup singleflight.Group
	evictWG    sync.WaitGroup
}

func newSubtreeCache(cfg subtreeCacheConfig) (*subtreeCache, error) {
	if cfg.Root == "" {
		return nil, errors.New("reapi subtree cache: Root is required")
	}
	if err := os.MkdirAll(cfg.Root, 0o755); err != nil {
		return nil, fmt.Errorf("reapi subtree cache: mkdir %s: %w", cfg.Root, err)
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMinSubtreeCacheBytes
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = DefaultMaxSubtreeEntries
	}
	if cfg.MinLocalFiles <= 0 {
		cfg.MinLocalFiles = DefaultMinLocalSubtreeFiles
	}
	if cfg.MinEROFSFiles <= 0 {
		cfg.MinEROFSFiles = DefaultMinEROFSSubtreeFiles
	}
	if cfg.MinSightings <= 0 {
		cfg.MinSightings = DefaultMinSubtreeSightings
	}
	if cfg.MinEROFSSightings <= 0 {
		cfg.MinEROFSSightings = DefaultMinEROFSSubtreeSightings
	}
	if cfg.MinEROFSSightings < cfg.MinSightings {
		cfg.MinEROFSSightings = cfg.MinSightings
	}
	c := &subtreeCache{
		root:              cfg.Root,
		maxBytes:          cfg.MaxBytes,
		maxEntries:        cfg.MaxEntries,
		minLocalFiles:     cfg.MinLocalFiles,
		minEROFSFiles:     cfg.MinEROFSFiles,
		minSightings:      cfg.MinSightings,
		minEROFSSightings: cfg.MinEROFSSightings,
		mounter:           cfg.Mounter,
		curSightings:  make(map[string]int, 1024),
		prevSightings: make(map[string]int),
		order:         list.New(),
		entries:       make(map[string]*subtreeEntry, 64),
	}
	if err := c.scanExisting(); err != nil {
		return nil, err
	}
	return c, nil
}

func subtreeKey(d *re.Digest) string {
	return fmt.Sprintf("%s-%d", d.GetHash(), d.GetSizeBytes())
}

// scanExisting sweeps any incomplete staging/evicting directories left by a
// killed worker and loads completed subtrees into the LRU so restarts stay warm.
func (c *subtreeCache) scanExisting() error {
	ents, err := os.ReadDir(c.root)
	if err != nil {
		return fmt.Errorf("reapi subtree cache: readdir %s: %w", c.root, err)
	}
	type loaded struct {
		key      string
		dirPath  string
		treePath string
		meta     subtreeMeta
		mtime    time.Time
	}
	var ready []loaded
	for _, ent := range ents {
		name := ent.Name()
		full := filepath.Join(c.root, name)
		if !ent.IsDir() || strings.Contains(name, ".tmp-") || strings.HasPrefix(name, ".evict-") {
			_ = removeImmutableTree(full)
			continue
		}
		metaBytes, err := os.ReadFile(filepath.Join(full, "meta.json"))
		if err != nil {
			_ = removeImmutableTree(full)
			continue
		}
		var meta subtreeMeta
		if err := json.Unmarshal(metaBytes, &meta); err != nil {
			_ = removeImmutableTree(full)
			continue
		}
		treePath := filepath.Join(full, "tree")
		st, err := os.Stat(treePath)
		if err != nil || !st.IsDir() {
			_ = removeImmutableTree(full)
			continue
		}
		info, _ := ent.Info()
		var mt time.Time
		if info != nil {
			mt = info.ModTime()
		}
		ready = append(ready, loaded{
			key:      name,
			dirPath:  full,
			treePath: treePath,
			meta:     meta,
			mtime:    mt,
		})
	}
	// Oldest first so PushFront leaves most recently used at the front.
	sort.Slice(ready, func(i, j int) bool { return ready[i].mtime.Before(ready[j].mtime) })

	c.mu.Lock()
	for _, r := range ready {
		e := &subtreeEntry{
			key:      r.key,
			dirPath:  r.dirPath,
			treePath: r.treePath,
			files:    r.meta.Files,
			bytes:    r.meta.TotalBytes,
		}
		e.elem = c.order.PushFront(e)
		c.entries[r.key] = e
		c.bytes += e.bytes
	}
	evicted := c.evictLocked(nil)
	c.mu.Unlock()
	c.deleteEvictedAsync(evicted)
	return nil
}

// Close tears down any host mounts owned by the configured SubtreeMounter and
// waits for asynchronous eviction deletes to finish.
func (c *subtreeCache) Close() {
	if c == nil {
		return
	}
	if c.mounter != nil {
		if err := c.mounter.Close(); err != nil {
			slog.Warn("REAPI: close subtree mounter", "err", err)
		}
	}
	c.evictWG.Wait()
}

func (c *subtreeCache) observeSighting(key string) int {
	c.sightMu.Lock()
	defer c.sightMu.Unlock()
	if len(c.curSightings) >= maxSubtreeSightingsWindow {
		c.prevSightings = c.curSightings
		c.curSightings = make(map[string]int, 1024)
	}
	c.curSightings[key]++
	return c.curSightings[key] + c.prevSightings[key]
}

// LookupAndPin checks whether d is already cached locally and pins it against
// eviction until the returned release function is called.
func (c *subtreeCache) LookupAndPin(d *re.Digest) (src string, release func(), isLarge bool, ok bool) {
	if c == nil || d == nil {
		return "", nil, false, false
	}
	key := subtreeKey(d)
	c.mu.Lock()
	ent, found := c.entries[key]
	if !found {
		c.mu.Unlock()
		return "", nil, false, false
	}
	c.order.MoveToFront(ent.elem)
	ent.pins++
	src = ent.treePath
	isLarge = ent.files >= c.minEROFSFiles
	c.mu.Unlock()
	return src, c.makeUnpin(ent), isLarge, true
}

func (c *subtreeCache) makeUnpin(ent *subtreeEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if ent.pins > 0 {
				ent.pins--
			}
			var evicted []string
			if ent.pins == 0 && (c.bytes > c.maxBytes || len(c.entries) > c.maxEntries) {
				evicted = c.evictLocked(nil)
			}
			c.mu.Unlock()
			c.deleteEvictedAsync(evicted)
		})
	}
}

// TryAcquire returns a pinned read-only host directory for the immutable Merkle
// subtree rooted at d when it is already cached, attachable from an existing
// CladeFS EROFS image, or eligible for promotion (enough sightings and files).
// Returns ok=false, err=nil when the caller should materialize normally.
func (c *subtreeCache) TryAcquire(
	ctx context.Context,
	d *re.Digest,
	stats SubtreeStats,
	materialize func(ctx context.Context, dst string) error,
) (src string, release func(), ok bool, err error) {
	if c == nil || d == nil || IsEmptyDigest(d) {
		return "", nil, false, nil
	}

	// Fast path for already-mounted or remote-published CladeFS EROFS images:
	// O(1) in-memory map lookup when mounted locally, and attaches immediately
	// on sighting #1 on cold nodes joining an active build.
	if c.mounter != nil && stats.Files >= c.minEROFSFiles {
		mountPath, rel, attached, aerr := c.mounter.TryAttachExisting(ctx, d)
		if aerr == nil && attached {
			return mountPath, rel, true, nil
		}
		if aerr != nil && !errors.Is(aerr, ErrSubtreeMountUnavailable) {
			return "", nil, false, aerr
		}
	}

	key := subtreeKey(d)
	if src, rel, _, hit := c.LookupAndPin(d); hit {
		if c.mounter != nil && stats.Files >= c.minEROFSFiles {
			if c.observeSighting(key) >= c.minEROFSSightings {
				mountPath, erel, merr := c.mounter.EnsureMounted(ctx, d, stats, materialize)
				if merr == nil {
					rel()
					return mountPath, erel, true, nil
				}
				if errors.Is(merr, ErrSubtreeMountUnavailable) {
					if c.mounterWarned.CompareAndSwap(false, true) {
						slog.Info("REAPI: EROFS subtree mounter unavailable, using local immutable subtree cache", "err", merr)
					}
				} else {
					rel()
					return "", nil, false, merr
				}
			}
		}
		return src, rel, true, nil
	}

	sightings := c.observeSighting(key)
	if sightings < c.minSightings {
		return "", nil, false, nil
	}
	if stats.Files < c.minLocalFiles {
		return "", nil, false, nil
	}

	// Large hot subtrees (>= 256 files and >= minEROFSSightings): promote to
	// CladeFS EROFS via ublk when available, falling back cleanly to the local
	// immutable directory cache.
	if c.mounter != nil && stats.Files >= c.minEROFSFiles && sightings >= c.minEROFSSightings {
		mountPath, rel, merr := c.mounter.EnsureMounted(ctx, d, stats, materialize)
		if merr == nil {
			return mountPath, rel, true, nil
		}
		if errors.Is(merr, ErrSubtreeMountUnavailable) {
			if c.mounterWarned.CompareAndSwap(false, true) {
				slog.Info("REAPI: EROFS subtree mounter unavailable, using local immutable subtree cache", "err", merr)
			}
		} else {
			return "", nil, false, merr
		}
	}

	// Local immutable directory cache (16..255 files, or fallback for >=256).
	if err := c.ensureLocalBuilt(ctx, d, key, stats, materialize); err != nil {
		return "", nil, false, err
	}
	if src, rel, _, hit := c.LookupAndPin(d); hit {
		return src, rel, true, nil
	}
	return "", nil, false, nil
}

func (c *subtreeCache) ensureLocalBuilt(
	ctx context.Context,
	d *re.Digest,
	key string,
	stats SubtreeStats,
	materialize func(ctx context.Context, dst string) error,
) error {
	resCh := c.buildGroup.DoChan(key, func() (any, error) {
		c.mu.Lock()
		_, exists := c.entries[key]
		c.mu.Unlock()
		if exists {
			return nil, nil
		}

		// Detach cancellation so one canceled action never aborts a shared
		// subtree build for concurrent actions waiting on the same digest.
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), subtreeBuildTimeout)
		defer cancel()

		stageDir := filepath.Join(c.root, key+".tmp-"+newExecID())
		treeTmp := filepath.Join(stageDir, "tree")
		if err := os.MkdirAll(treeTmp, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir subtree stage %s: %w", treeTmp, err)
		}
		cleanupStage := func() { _ = removeImmutableTree(stageDir) }

		if err := materialize(buildCtx, treeTmp); err != nil {
			cleanupStage()
			return nil, err
		}
		metaBytes, err := json.Marshal(subtreeMeta{Files: stats.Files, TotalBytes: stats.TotalBytes})
		if err != nil {
			cleanupStage()
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(stageDir, "meta.json"), metaBytes, 0o444); err != nil {
			cleanupStage()
			return nil, err
		}

		finalDir := filepath.Join(c.root, key)
		if err := os.Rename(stageDir, finalDir); err != nil {
			cleanupStage()
			if _, serr := os.Stat(filepath.Join(finalDir, "tree")); serr != nil {
				return nil, fmt.Errorf("publish subtree %s: %w", key, err)
			}
		}

		c.mu.Lock()
		var evicted []string
		if ent, ok := c.entries[key]; ok {
			c.order.MoveToFront(ent.elem)
		} else {
			ent := &subtreeEntry{
				key:      key,
				dirPath:  finalDir,
				treePath: filepath.Join(finalDir, "tree"),
				files:    stats.Files,
				bytes:    stats.TotalBytes,
			}
			ent.elem = c.order.PushFront(ent)
			c.entries[key] = ent
			c.bytes += ent.bytes
			evicted = c.evictLocked(ent)
		}
		c.mu.Unlock()
		c.deleteEvictedAsync(evicted)
		return nil, nil
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-resCh:
		return r.Err
	}
}

// evictLocked removes least-recently-used unpinned entries (excluding keep)
// until total bytes and entry count are within budget. It renames each evicted
// directory aside synchronously so a future rebuild of the same key never
// collides with an in-flight asynchronous delete, and returns the paths to
// delete outside c.mu.
func (c *subtreeCache) evictLocked(keep *subtreeEntry) []string {
	var evicted []string
	for el := c.order.Back(); el != nil && (c.bytes > c.maxBytes || len(c.entries) > c.maxEntries); {
		prev := el.Prev()
		ent := el.Value.(*subtreeEntry)
		if ent == keep || ent.pins > 0 {
			el = prev
			continue
		}
		c.order.Remove(el)
		delete(c.entries, ent.key)
		c.bytes -= ent.bytes
		aside := filepath.Join(c.root, ".evict-"+ent.key+"-"+newExecID())
		if err := os.Rename(ent.dirPath, aside); err == nil {
			evicted = append(evicted, aside)
		} else {
			evicted = append(evicted, ent.dirPath)
		}
		el = prev
	}
	return evicted
}

func (c *subtreeCache) deleteEvictedAsync(paths []string) {
	if len(paths) == 0 {
		return
	}
	c.evictWG.Add(1)
	go func() {
		defer c.evictWG.Done()
		for _, p := range paths {
			if err := removeImmutableTree(p); err != nil {
				slog.Warn("REAPI: remove evicted subtree", "dir", p, "err", err)
			}
		}
	}()
}

// chmodDirsReadOnly marks every directory under root (bottom-up, including
// root itself) as 0555 so the cached subtree is read-only even outside a
// read-only bind mount while remaining traversable by any non-root build UID.
func chmodDirsReadOnly(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], 0o555); err != nil {
			return err
		}
	}
	return nil
}

// removeImmutableTree restores owner write permissions on read-only (0555)
// directories before deleting root, so eviction and cleanup succeed for both
// root and non-root users.
func removeImmutableTree(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.IsDir() {
		_ = os.Chmod(root, 0o700)
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				_ = os.Chmod(p, 0o700)
				return nil
			}
			if d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	}
	return os.RemoveAll(root)
}
