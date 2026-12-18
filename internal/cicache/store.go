// Package cicache keeps build outputs on the worker across disposable CI VMs.
// It speaks the Bazel HTTP cache protocol. Only the worker selects the namespace.
package cicache

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/semistrict/hotbed/internal/diskhold"
	"github.com/semistrict/hotbed/internal/storage"
)

const maxBlob = 2 << 30

type entry struct {
	name string
	size int64
	// deps holds resolved CAS entry names referenced by an AC entry.
	// nil means not yet resolved; non-nil (possibly empty) means resolved.
	deps []string
}

// A single worker-wide LRU bounds both bytes and inodes, including concurrent
// uploads. Rebuild it lazily on the first request after a worker restart.
type Store struct {
	dir                               string
	space                             func(context.Context) (storage.Space, error)
	once                              sync.Once
	err                               error
	mu                                sync.Mutex
	entries                           map[string]*list.Element
	lru                               list.List
	used, pending, limit              int64
	reclaim                           reclaimWindow
	capacityEvictions, spaceEvictions atomic.Uint64
}

func New(dir string) *Store {
	return &Store{dir: dir, space: storage.NewDir(dir).Space, entries: make(map[string]*list.Element), limit: 48 << 30}
}

func (s *Store) load() error {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var infos []os.FileInfo
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".put-") {
			if err := os.Remove(filepath.Join(s.dir, f.Name())); err != nil {
				return err
			}
			continue
		}
		info, err := f.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			infos = append(infos, info)
		}
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ModTime().Before(infos[j].ModTime()) })
	for _, i := range infos {
		s.add(i.Name(), i.Size())
	}
	return nil
}

// Account for metadata even for empty blobs, bounding inode count.
func charge(n int64) int64 { return max(64<<10, n) }

func (s *Store) add(name string, n int64) *list.Element {
	size := charge(n)
	el := s.lru.PushBack(&entry{name: name, size: size})
	s.entries[name] = el
	s.used += size
	return el
}

func (s *Store) removeEntryLocked(el *list.Element) error {
	old := el.Value.(*entry)
	if err := os.Remove(filepath.Join(s.dir, old.name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	delete(s.entries, old.name)
	s.lru.Remove(el)
	s.used -= old.size
	return nil
}

// Unlinked files may still be open or awaiting filesystem accounting.
// Share the no-progress budget across writers so retries cannot drain the
// LRU. A later PUT can try again even if other disk users took the space.
// Only observed free bytes can admit a write.
type reclaimWindow struct {
	high, discarded int64
	until           time.Time
}

const maxUnconfirmed = 64 << 20

var errReclaimPending = errors.New("cache disk space has not recovered after eviction")

func (w *reclaimWindow) observe(free int64, now time.Time) {
	if free > w.high || !now.Before(w.until) {
		*w = reclaimWindow{high: free, until: now.Add(5 * time.Second)}
	}
}

func (s *Store) reserveLocked(ctx context.Context, n int64) error {
	sp, err := s.space(ctx)
	if err != nil {
		return err
	}
	floor := sp.Size*diskhold.Percent/100 + (2 << 30) + s.pending
	// Leave space for the worker's disk hold even on smaller system disks.
	limit := min(s.limit, sp.Size*diskhold.CachePercent/100)
	if n+s.pending > limit {
		return errors.New("insufficient cache capacity")
	}
	// A slow unlink must not renew the budget within a single reservation.
	now := time.Now()
	for s.used+s.pending+n > limit || sp.Free < floor+n {
		head := s.lru.Front()
		if head == nil {
			return errors.New("insufficient cache space")
		}
		short := sp.Free < floor+n
		if short {
			s.reclaim.observe(sp.Free, now)
			if s.reclaim.discarded >= maxUnconfirmed {
				return errReclaimPending
			}
		}
		old := head.Value.(*entry)
		if err := s.removeEntryLocked(head); err != nil {
			return err
		}
		if short {
			s.spaceEvictions.Add(1)
			s.reclaim.discarded += old.size
			sp, err = s.space(ctx)
			if err != nil {
				return err
			}
			s.reclaim.observe(sp.Free, now)
			if s.reclaim.discarded >= maxUnconfirmed {
				slog.Warn("CI cache eviction stalled", "free", sp.Free, "required", floor+n, "pending", s.pending, "discardedCharge", s.reclaim.discarded, "entriesLeft", s.lru.Len())
			}
		} else {
			s.capacityEvictions.Add(1)
		}
	}
	s.pending += n
	return nil
}

// Session counts requests for one command on this worker incarnation.
// Snapshot never waits for disk I/O while the worker holds its engine lock.
type Session struct {
	store                     *Store
	scope                     string
	ac, cas                   requests
	capacityStart, spaceStart uint64
}

type requests struct{ hits, misses, puts atomic.Uint64 }

type Stats struct {
	Namespace                   string
	ACHits, ACMisses, ACPuts    uint64
	CASHits, CASMisses, CASPuts uint64
	// Evictions across ALL namespaces during the session, including concurrent jobs.
	WorkerCapacityEvictions, WorkerSpaceEvictions uint64
}

func (h *Session) Snapshot() Stats {
	return Stats{
		Namespace:               h.scope,
		ACHits:                  h.ac.hits.Load(),
		ACMisses:                h.ac.misses.Load(),
		ACPuts:                  h.ac.puts.Load(),
		CASHits:                 h.cas.hits.Load(),
		CASMisses:               h.cas.misses.Load(),
		CASPuts:                 h.cas.puts.Load(),
		WorkerCapacityEvictions: h.store.capacityEvictions.Load() - h.capacityStart,
		WorkerSpaceEvictions:    h.store.spaceEvictions.Load() - h.spaceStart,
	}
}

// Handler scopes both action results and their content to one trust domain.
// No part of the URL is used as a filesystem path.
func (s *Store) Handler(project, repo string) *Session {
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(project+"\x00"+repo)))
	return &Session{store: s, scope: scope, capacityStart: s.capacityEvictions.Load(), spaceStart: s.spaceEvictions.Load()}
}

func (h *Session) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := h.store
	kind, digest, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if !ok || (kind != "cas" && kind != "ac") || len(digest) != 64 {
		http.NotFound(w, r)
		return
	}
	if _, err := hex.DecodeString(digest); err != nil {
		http.NotFound(w, r)
		return
	}
	digest = strings.ToLower(digest)
	s.once.Do(func() { s.err = s.load() })
	if s.err != nil {
		http.Error(w, "cache unavailable", 503)
		return
	}
	counts := &h.ac
	if kind == "cas" {
		counts = &h.cas
	}
	name := h.scope + "-" + kind + "-" + digest
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		var preloaded []byte
		if kind == "ac" {
			var ok bool
			var err error
			preloaded, ok, err = s.validateAndTouchAC(h.scope, name)
			if err != nil {
				http.Error(w, "cache read failed", 500)
				return
			}
			if !ok {
				counts.misses.Add(1)
				http.NotFound(w, r)
				return
			}
		} else {
			s.mu.Lock()
			el := s.entries[name]
			if el != nil {
				s.lru.MoveToBack(el)
			}
			s.mu.Unlock()
			if el == nil {
				counts.misses.Add(1)
				http.NotFound(w, r)
				return
			}
		}
		if preloaded != nil {
			counts.hits.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(preloaded)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(preloaded)
			}
			return
		}
		f, err := os.Open(filepath.Join(s.dir, name))
		if os.IsNotExist(err) {
			counts.misses.Add(1)
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, "cache read failed", 500)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			http.Error(w, "cache stat failed", 500)
			return
		}
		counts.hits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		if r.Method == http.MethodGet {
			_, _ = io.Copy(w, f)
		}
	case http.MethodPut:
		if r.ContentLength < 0 || r.ContentLength > maxBlob {
			http.Error(w, "bounded Content-Length required", 413)
			return
		}
		if kind == "ac" && r.ContentLength > maxActionResultBytes {
			http.Error(w, "action result too large", 413)
			return
		}
		if err := s.put(r, h.scope, name, kind, digest); err != nil {
			if errors.Is(err, errReclaimPending) {
				http.Error(w, err.Error(), http.StatusInsufficientStorage)
				return
			}
			http.Error(w, err.Error(), 500)
			return
		}
		counts.puts.Add(1)
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("cache blob exceeds limit (%d > %d)", info.Size(), limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("cache blob exceeds limit (%d)", limit)
	}
	return data, nil
}

// resolveActionDeps parses an ActionResult and any referenced OutputDirectory
// Tree or Directory blobs from disk, returning the deduplicated list of CAS
// entry names required for the action result to be complete.
func (s *Store) resolveActionDeps(scope string, acBytes []byte) ([]string, error) {
	refs, err := parseActionResult(acBytes)
	if err != nil {
		return nil, err
	}
	return s.resolveRefs(scope, refs)
}

func (s *Store) resolveRefs(scope string, refs actionResultRefs) ([]string, error) {
	seen := make(map[string]struct{}, len(refs.files)+len(refs.trees)+len(refs.rootDirs)+len(refs.rootOnly))
	deps := make([]string, 0, len(refs.files)+len(refs.trees)+len(refs.rootDirs)+len(refs.rootOnly))
	addCAS := func(hash string) {
		key := scope + "-cas-" + hash
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		deps = append(deps, key)
	}
	for _, h := range refs.files {
		addCAS(h)
	}
	for _, h := range refs.rootOnly {
		addCAS(h)
	}
	for _, treeHash := range refs.trees {
		addCAS(treeHash)
		data, err := readBoundedFile(filepath.Join(s.dir, scope+"-cas-"+treeHash), maxTreeBlobBytes)
		if err != nil {
			return nil, err
		}
		files, err := parseTree(data)
		if err != nil {
			return nil, err
		}
		for _, h := range files {
			addCAS(h)
		}
	}
	if len(refs.rootDirs) > 0 {
		visited := make(map[string]struct{}, len(refs.rootDirs))
		queue := append([]string(nil), refs.rootDirs...)
		for len(queue) > 0 {
			if len(visited) >= maxDirectoryWalk {
				return nil, errors.New("output directory walk limit exceeded")
			}
			dirHash := queue[0]
			queue = queue[1:]
			if _, ok := visited[dirHash]; ok {
				continue
			}
			visited[dirHash] = struct{}{}
			addCAS(dirHash)
			data, err := readBoundedFile(filepath.Join(s.dir, scope+"-cas-"+dirHash), maxTreeBlobBytes)
			if err != nil {
				return nil, err
			}
			files, subdirs, err := parseDirectory(data)
			if err != nil {
				return nil, err
			}
			for _, h := range files {
				addCAS(h)
			}
			for _, sub := range subdirs {
				if _, ok := visited[sub]; !ok {
					queue = append(queue, sub)
				}
			}
		}
	}
	return deps, nil
}

// touchACAndDepsLocked moves the AC entry to the back first and its referenced
// CAS entries behind it, so under capacity pressure an AC entry is evicted
// before the CAS blobs it points to (preventing Build-without-the-Bytes
// dangling action-cache hits).
func (s *Store) touchACAndDepsLocked(el *list.Element, deps []string) {
	s.lru.MoveToBack(el)
	for _, dep := range deps {
		if depEl := s.entries[dep]; depEl != nil {
			s.lru.MoveToBack(depEl)
		}
	}
}

func (s *Store) allPresentLocked(deps []string) bool {
	for _, dep := range deps {
		if s.entries[dep] == nil {
			return false
		}
	}
	return true
}

// validateAndTouchAC ensures every CAS blob referenced by an ActionResult is
// still in the store and refreshes their LRU recency behind the AC entry.
// Dangling or corrupt AC entries are evicted and reported as misses.
func (s *Store) validateAndTouchAC(scope, name string) ([]byte, bool, error) {
	for range 2 {
		s.mu.Lock()
		el := s.entries[name]
		if el == nil {
			s.mu.Unlock()
			return nil, false, nil
		}
		e := el.Value.(*entry)
		if e.deps != nil {
			if !s.allPresentLocked(e.deps) {
				_ = s.removeEntryLocked(el)
				s.mu.Unlock()
				return nil, false, nil
			}
			s.touchACAndDepsLocked(el, e.deps)
			s.mu.Unlock()
			return nil, true, nil
		}
		s.mu.Unlock()

		acBytes, err := readBoundedFile(filepath.Join(s.dir, name), maxActionResultBytes)
		if os.IsNotExist(err) {
			s.mu.Lock()
			if s.entries[name] == el {
				_ = s.removeEntryLocked(el)
			}
			s.mu.Unlock()
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		deps, derr := s.resolveActionDeps(scope, acBytes)
		if derr != nil {
			s.mu.Lock()
			if s.entries[name] == el {
				_ = s.removeEntryLocked(el)
			}
			s.mu.Unlock()
			return nil, false, nil
		}

		s.mu.Lock()
		cur := s.entries[name]
		if cur != el {
			s.mu.Unlock()
			if cur == nil {
				return nil, false, nil
			}
			// Replaced concurrently while resolving; re-check the newer entry.
			continue
		}
		if !s.allPresentLocked(deps) {
			_ = s.removeEntryLocked(el)
			s.mu.Unlock()
			return nil, false, nil
		}
		e.deps = deps
		s.touchACAndDepsLocked(el, deps)
		s.mu.Unlock()
		return acBytes, true, nil
	}
	return nil, false, nil
}

func copyUpload(dst io.Writer, r *http.Request, kind, digest string) error {
	h := sha256.New()
	if kind == "cas" {
		dst = io.MultiWriter(dst, h)
	}
	n, err := io.Copy(dst, io.LimitReader(r.Body, r.ContentLength))
	if err != nil {
		return err
	}
	if n != r.ContentLength {
		return io.ErrUnexpectedEOF
	}
	if kind == "cas" && hex.EncodeToString(h.Sum(nil)) != digest {
		return errors.New("CAS digest mismatch")
	}
	return nil
}

func (s *Store) put(r *http.Request, scope, name, kind, digest string) error {
	size := charge(r.ContentLength)
	if kind == "ac" {
		return s.putAC(r, scope, name, digest, size)
	}
	s.mu.Lock()
	// Reserving a second copy at capacity would evict unrelated entries
	// or even the first writer's value. Validate without locking over I/O.
	if s.entries[name] != nil {
		s.mu.Unlock()
		if err := copyUpload(io.Discard, r, kind, digest); err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		// This PUT hit at lookup. As with a GET, another key may have
		// legitimately evicted it while the body was in flight.
		if el := s.entries[name]; el != nil {
			s.lru.MoveToBack(el)
		}
		return nil
	}
	err := s.reserveLocked(r.Context(), size)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() {
		if size == 0 {
			return
		}
		s.mu.Lock()
		s.pending -= size
		s.mu.Unlock()
	}()
	f, err := os.CreateTemp(s.dir, ".put-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = copyUpload(f, r, kind, digest)
	cerr := f.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending -= size
	size = 0
	if el := s.entries[name]; el != nil {
		s.lru.MoveToBack(el)
		return nil
	}
	if err := os.Rename(f.Name(), filepath.Join(s.dir, name)); err != nil {
		return err
	}
	s.add(name, r.ContentLength)
	return nil
}

// putAC validates and stores an ActionResult, replacing any existing entry for
// the same action digest so nondeterministic rebuilds after CAS eviction update
// the action cache instead of staying pinned to evicted output digests.
func (s *Store) putAC(r *http.Request, scope, name, digest string, size int64) error {
	s.mu.Lock()
	var oldSize int64
	if oldEl := s.entries[name]; oldEl != nil {
		s.lru.MoveToBack(oldEl)
		oldSize = oldEl.Value.(*entry).size
	}
	reserved := max(0, size-oldSize)
	if reserved > 0 {
		if err := s.reserveLocked(r.Context(), reserved); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	s.mu.Unlock()
	defer func() {
		if reserved == 0 {
			return
		}
		s.mu.Lock()
		s.pending -= reserved
		s.mu.Unlock()
	}()

	f, err := os.CreateTemp(s.dir, ".put-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	var buf bytes.Buffer
	if r.ContentLength > 0 {
		buf.Grow(int(r.ContentLength))
	}
	err = copyUpload(io.MultiWriter(f, &buf), r, "ac", digest)
	cerr := f.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	refs, err := parseActionResult(buf.Bytes())
	if err != nil {
		return fmt.Errorf("invalid ActionResult: %w", err)
	}
	// Resolve transitive Tree/Directory deps outside the lock if all referenced
	// directory protos are already present in CAS (the standard Bazel upload order).
	resolvedDeps, derr := s.resolveRefs(scope, refs)
	if derr != nil {
		resolvedDeps = nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending -= reserved
	reserved = 0
	if err := os.Rename(f.Name(), filepath.Join(s.dir, name)); err != nil {
		return err
	}
	if oldEl := s.entries[name]; oldEl != nil {
		s.lru.Remove(oldEl)
		delete(s.entries, name)
		s.used -= oldEl.Value.(*entry).size
	}
	el := s.lru.PushBack(&entry{name: name, size: size, deps: resolvedDeps})
	s.entries[name] = el
	s.used += size
	if resolvedDeps != nil {
		s.touchACAndDepsLocked(el, resolvedDeps)
	} else {
		// Still keep any already-uploaded direct/tree CAS blobs behind the AC entry.
		for _, h := range refs.files {
			if depEl := s.entries[scope+"-cas-"+h]; depEl != nil {
				s.lru.MoveToBack(depEl)
			}
		}
		for _, h := range refs.trees {
			if depEl := s.entries[scope+"-cas-"+h]; depEl != nil {
				s.lru.MoveToBack(depEl)
			}
		}
		for _, h := range refs.rootDirs {
			if depEl := s.entries[scope+"-cas-"+h]; depEl != nil {
				s.lru.MoveToBack(depEl)
			}
		}
		for _, h := range refs.rootOnly {
			if depEl := s.entries[scope+"-cas-"+h]; depEl != nil {
				s.lru.MoveToBack(depEl)
			}
		}
	}
	// If the replaced entry was evicted while this PUT was in flight, enforce s.limit.
	for s.used+s.pending > s.limit {
		head := s.lru.Front()
		if head == nil || head == el {
			break
		}
		if err := s.removeEntryLocked(head); err != nil {
			break
		}
		s.capacityEvictions.Add(1)
	}
	return nil
}
