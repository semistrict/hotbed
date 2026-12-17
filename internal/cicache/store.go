// Package cicache keeps build outputs on the worker across disposable CI VMs.
// It speaks the Bazel HTTP cache protocol. Only the worker selects the namespace.
package cicache

import (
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

func (s *Store) add(name string, n int64) {
	size := charge(n)
	s.entries[name] = s.lru.PushBack(entry{name, size})
	s.used += size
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
		old := head.Value.(entry)
		if err := os.Remove(filepath.Join(s.dir, old.name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		delete(s.entries, old.name)
		s.lru.Remove(head)
		s.used -= old.size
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
		if err := s.put(r, name, kind, digest); err != nil {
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

func (s *Store) put(r *http.Request, name, kind, digest string) error {
	size := charge(r.ContentLength)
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
