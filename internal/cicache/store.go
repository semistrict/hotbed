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
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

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
	dir                  string
	once                 sync.Once
	err                  error
	mu                   sync.Mutex
	entries              map[string]*list.Element
	lru                  list.List
	used, pending, limit int64
}

func New(dir string) *Store {
	return &Store{dir: dir, entries: make(map[string]*list.Element), limit: 48 << 30}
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

func (s *Store) reserve(ctx context.Context, n int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := storage.NewDir(s.dir).Space(ctx)
	if err != nil {
		return err
	}
	floor := sp.Size*diskhold.Percent/100 + (2 << 30) + s.pending
	// Leave space for the worker's disk hold even on smaller system disks.
	limit := min(s.limit, sp.Size*diskhold.CachePercent/100)
	if n+s.pending > limit {
		return errors.New("insufficient cache capacity")
	}
	for s.used+s.pending+n > limit || sp.Free < floor+n {
		head := s.lru.Front()
		if head == nil {
			return errors.New("insufficient cache space")
		}
		old := head.Value.(entry)
		if err := os.Remove(filepath.Join(s.dir, old.name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		delete(s.entries, old.name)
		s.lru.Remove(head)
		s.used -= old.size
		if sp.Free < floor+n {
			sp, err = storage.NewDir(s.dir).Space(ctx)
			if err != nil {
				return err
			}
		}
	}
	s.pending += n
	return nil
}

// Handler scopes both action results and their content to one trust domain.
// No part of the URL is used as a filesystem path.
func (s *Store) Handler(project, repo string) http.Handler {
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(project+"\x00"+repo)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		name := scope + "-" + kind + "-" + digest
		switch r.Method {
		case http.MethodHead, http.MethodGet:
			s.mu.Lock()
			el := s.entries[name]
			if el != nil {
				s.lru.MoveToBack(el)
			}
			s.mu.Unlock()
			if el == nil {
				http.NotFound(w, r)
				return
			}
			f, err := os.Open(filepath.Join(s.dir, name))
			if os.IsNotExist(err) {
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
				http.Error(w, err.Error(), 500)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
}

func (s *Store) put(r *http.Request, name, kind, digest string) error {
	size := charge(r.ContentLength)
	if err := s.reserve(r.Context(), size); err != nil {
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
	var dst io.Writer = f
	h := sha256.New()
	if kind == "cas" {
		dst = io.MultiWriter(f, h)
	}
	n, err := io.Copy(dst, io.LimitReader(r.Body, r.ContentLength))
	cerr := f.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if n != r.ContentLength {
		return io.ErrUnexpectedEOF
	}
	if kind == "cas" && hex.EncodeToString(h.Sum(nil)) != digest {
		return errors.New("CAS digest mismatch")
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
	s.add(name, n)
	return nil
}
