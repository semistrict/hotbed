package guestd

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/semistrict/hotbed/internal/gitops"
)

const preCaptureCompactTimeout = 30 * time.Second

// compactWorkReposBeforeCapture consolidates multi-pack git repositories under
// s.workDir right before a base capture. Must run BEFORE normalizeWorkDirOwner
// so any pack/idx files written while guestd runs as root are chowned back to
// the workspace user before the filesystem is synced and quiesced. Best-effort:
// never fails Shutdown.
func (s *Server) compactWorkReposBeforeCapture(ctx context.Context) {
	if s.workDir == "" {
		return
	}
	entries, err := os.ReadDir(s.workDir)
	if err != nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, preCaptureCompactTimeout)
	defer cancel()
	for _, e := range entries {
		if cctx.Err() != nil {
			return
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") || !e.IsDir() {
			continue
		}
		dir := filepath.Join(s.workDir, name)
		g := repoGit(dir)
		g.Env = append(g.Env, "GIT_TERMINAL_PROMPT=0")
		t0 := time.Now()
		before, after, compacted := gitops.CompactRepoPacksIfMultiple(cctx, g)
		if compacted {
			s.log.Info("compacted git packs before capture",
				"repo", name,
				"packsBefore", before,
				"packsAfter", after,
				"elapsed", time.Since(t0).Round(time.Millisecond),
			)
		}
	}
}

// resolveWorkOwner returns the target (uid, gid) that should own files under
// s.workDir when normalizing ownership before a base capture. Returns ok=false
// when no workspace user can be resolved (or when running unprivileged in host
// tests without explicit test hooks).
func (s *Server) resolveWorkOwner() (uid, gid int, ok bool) {
	if s.workDir == "" {
		return 0, 0, false
	}
	if os.Geteuid() != 0 && s.workOwnerChown == nil {
		return 0, 0, false
	}
	u, g := s.resolveIdentity("hotbed", 1000, 1000)
	if u <= 0 {
		if wu, wg, wok := s.statWorkDirOwner(); wok && wu > 0 {
			return wu, wg, true
		}
		return 0, 0, false
	}
	return u, g, true
}

// defaultWorkOwnerNeedsChown reports whether an entry under /work still carries
// root user or root group ownership and should be chowned back to the workspace
// user before publishing a shared base.
func defaultWorkOwnerNeedsChown(_ string, st *syscall.Stat_t) bool {
	return st.Uid == 0 || st.Gid == 0
}

// normalizeWorkDirOwner walks s.workDir in parallel without crossing filesystem
// boundaries or following symlinks, chowning any root-owned entries (uid == 0
// or gid == 0) back to the workspace user. Used before base capture / freshen
// so commands or setup steps that ran sudo never publish root-owned build
// artifacts into a shared warm base (board 16212, board 16443).
func (s *Server) normalizeWorkDirOwner(ctx context.Context) (int, error) {
	uid, gid, ok := s.resolveWorkOwner()
	if !ok {
		return 0, nil
	}
	needsChown := s.workOwnerNeedsChown
	if needsChown == nil {
		needsChown = defaultWorkOwnerNeedsChown
	}
	lchown := s.workOwnerChown
	if lchown == nil {
		lchown = os.Lchown
	}
	return normalizeWorkOwner(ctx, s.workDir, uid, gid, needsChown, lchown)
}

func normalizeWorkOwner(
	ctx context.Context,
	workDir string,
	uid, gid int,
	needsChown func(path string, st *syscall.Stat_t) bool,
	lchown func(path string, uid, gid int) error,
) (int, error) {
	rootInfo, err := os.Lstat(workDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	rootSt, ok := rootInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, nil
	}
	rootDev := uint64(rootSt.Dev)

	var chowned atomic.Int64
	var errOnce sync.Once
	var firstErr error
	recordErr := func(op, path string, e error) {
		if e == nil || os.IsNotExist(e) {
			return
		}
		errOnce.Do(func() {
			firstErr = fmt.Errorf("%s %s: %w", op, path, e)
		})
	}

	if needsChown(workDir, rootSt) {
		if err := lchown(workDir, uid, gid); err == nil {
			chowned.Add(1)
		} else {
			recordErr("lchown", workDir, err)
		}
	}
	if !rootInfo.IsDir() {
		return int(chowned.Load()), cmp.Or(ctx.Err(), firstErr)
	}

	// Keep directory walk concurrency modest so cold cladefs/DAX workspaces do
	// not flood the host with 16 simultaneous metadata fault streams during
	// pre-capture shutdown while still hiding per-extent round-trip latency.
	workers := min(max(runtime.NumCPU(), 2), 4)
	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	queue := []string{workDir}
	active := 1

	stopWake := context.AfterFunc(ctx, func() {
		mu.Lock()
		cond.Broadcast()
		mu.Unlock()
	})
	defer stopWake()

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && active > 0 && ctx.Err() == nil {
					cond.Wait()
				}
				if active == 0 || ctx.Err() != nil {
					mu.Unlock()
					return
				}
				dir := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				mu.Unlock()

				names, err := readDirNames(dir)
				var subdirs []string
				if err != nil {
					recordErr("readdir", dir, err)
				} else {
					for _, name := range names {
						if ctx.Err() != nil {
							break
						}
						child := filepath.Join(dir, name)
						info, lerr := os.Lstat(child)
						if lerr != nil {
							recordErr("lstat", child, lerr)
							continue
						}
						st, ok := info.Sys().(*syscall.Stat_t)
						if !ok {
							continue
						}
						// Stay strictly within the /work filesystem (-xdev): never
						// descend into mount points (e.g. loopback/FUSE/proc).
						if uint64(st.Dev) != rootDev {
							continue
						}
						if needsChown(child, st) {
							if cerr := lchown(child, uid, gid); cerr == nil {
								chowned.Add(1)
							} else {
								recordErr("lchown", child, cerr)
							}
						}
						if info.IsDir() {
							subdirs = append(subdirs, child)
						}
					}
				}

				mu.Lock()
				if len(subdirs) > 0 && ctx.Err() == nil {
					queue = append(queue, subdirs...)
					active += len(subdirs)
				}
				active--
				if len(subdirs) > 0 || active == 0 {
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return int(chowned.Load()), cmp.Or(ctx.Err(), firstErr)
}

// readDirNames returns the unsorted entry names in dir without paying
// os.ReadDir's per-directory sort cost on large build trees.
func readDirNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	return names, err
}
