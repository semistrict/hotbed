package guestd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
)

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

// normalizeWorkDirOwner walks s.workDir in parallel without crossing filesystem
// boundaries or following symlinks, chowning any root-owned entries (uid == 0)
// back to the workspace user. Used before base capture / freshen so commands
// or setup steps that ran sudo never publish root-owned build artifacts into a
// shared warm base (board 16212).
func (s *Server) normalizeWorkDirOwner(ctx context.Context) (int, error) {
	uid, gid, ok := s.resolveWorkOwner()
	if !ok {
		return 0, nil
	}
	needsChown := s.workOwnerNeedsChown
	if needsChown == nil {
		needsChown = func(_ string, st *syscall.Stat_t) bool {
			return st.Uid == 0
		}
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
	if needsChown(workDir, rootSt) {
		if err := lchown(workDir, uid, gid); err == nil {
			chowned.Add(1)
		}
	}
	if !rootInfo.IsDir() {
		return int(chowned.Load()), nil
	}

	workers := min(max(runtime.NumCPU(), 4), 16)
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

				entries, err := os.ReadDir(dir)
				var subdirs []string
				if err == nil {
					for _, e := range entries {
						if ctx.Err() != nil {
							break
						}
						child := filepath.Join(dir, e.Name())
						info, lerr := os.Lstat(child)
						if lerr != nil {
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
	return int(chowned.Load()), ctx.Err()
}
