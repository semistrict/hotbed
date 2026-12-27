// Package disksync makes one filesystem hold what another does, when both
// were forked from the same version of a cladefs disk cell.
//
// A workspace's disk is an ephemeral cell, which cladefs can never upload. To
// keep one, hotbed forks a persistent cell from the version the workspace
// itself was forked from and copies into it what the workspace changed. The
// common origin is what makes that cheap: a file neither side touched has the
// same inode number and ctime in both, so only stats are read of it, never its
// data, which may not even be on this host.
package disksync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// walkers is how many directories are read at once. Most of a first walk is
// waiting for inodes to be read from the cell.
const walkers = 32

const chunkBytes = 1 << 20

// Stats says what a Sync did.
type Stats struct {
	Inodes  int64 // entries of the source looked at
	Changed int64 // of those, the ones that differed
	Removed int64 // entries of the target the source has no more
	Read    int64 // bytes of data read from changed files of the source
	Written int64 // bytes of data written to the target
}

type syncer struct {
	src, dst string
	dev      uint64

	inodes, changed, removed, read, written atomic.Int64

	mu     sync.Mutex
	linked map[uint64][]entry // files of several names, by inode number, for after the walk
	dirs   []entry            // directories whose metadata to set, last of all
}

// entry is a name in the source that differs in the target.
type entry struct {
	rel    string
	src    unix.Stat_t
	dst    unix.Stat_t
	exists bool // in the target, as dst
}

// Sync makes the tree at dst hold exactly what the one at src does. Both are
// the roots of mounted filesystems of a common origin, src not written to
// meanwhile, and nothing mounted below either.
//
// A file renamed since the fork is copied whole, and copies share no extents
// with each other. Not copied are inode flags (chattr) and birth times.
func Sync(ctx context.Context, src, dst string) (Stats, error) {
	s := &syncer{src: src, dst: dst, linked: map[uint64][]entry{}}
	var a, b unix.Stat_t
	if err := lstat(src, &a); err != nil {
		return Stats{}, err
	}
	if err := lstat(dst, &b); err != nil {
		return Stats{}, err
	}
	if a.Dev == b.Dev {
		return Stats{}, fmt.Errorf("disksync: %s and %s are on one filesystem", src, dst)
	}
	if a.Ino != b.Ino {
		return Stats{}, fmt.Errorf("disksync: %s and %s have no common origin: their roots are inodes %d and %d", src, dst, a.Ino, b.Ino)
	}
	s.dev = a.Dev
	if !same(&a, &b) {
		s.dirs = append(s.dirs, entry{src: a, dst: b, exists: true})
	}
	err := s.walk(ctx, dir{changed: !same(&a, &b)})
	if err == nil {
		err = s.finish(ctx)
	}
	return Stats{s.inodes.Load(), s.changed.Load(), s.removed.Load(), s.read.Load(), s.written.Load()}, err
}

// dir is a directory to sync, which the target has.
type dir struct {
	rel     string
	changed bool
}

// walk syncs all but the files of several names, and the directories' own
// metadata, which it leaves to finish. It reads directories off a stack of
// those found and not yet read.
func (s *syncer) walk(ctx context.Context, root dir) error {
	g, ctx := errgroup.WithContext(ctx)
	var (
		mu    sync.Mutex
		cond  = sync.NewCond(&mu)
		stack = []dir{root}
		open  = 1 // directories found and not yet read through
	)
	stop := context.AfterFunc(ctx, func() { mu.Lock(); cond.Broadcast(); mu.Unlock() })
	defer stop()
	for range walkers {
		g.Go(func() error {
			for {
				mu.Lock()
				for len(stack) == 0 && open > 0 && ctx.Err() == nil {
					cond.Wait()
				}
				if ctx.Err() != nil || open == 0 {
					mu.Unlock()
					return ctx.Err()
				}
				d := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				mu.Unlock()

				subs, err := s.dir(d)
				if err != nil {
					return err
				}
				mu.Lock()
				stack = append(stack, subs...)
				open += len(subs) - 1
				cond.Broadcast()
				mu.Unlock()
			}
		})
	}
	return g.Wait()
}

// finish syncs what the walk left: first the files of several names, then the
// directories' metadata, as every name made or removed changes their times.
func (s *syncer) finish(ctx context.Context) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(walkers)
	for _, names := range s.linked {
		g.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			return s.links(names)
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for _, d := range s.dirs {
		if err := s.metadata(d.rel, &d.src); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// dir syncs what d holds, but for the directories in it, which it returns.
func (s *syncer) dir(d dir) ([]dir, error) {
	names, err := readNames(filepath.Join(s.src, d.rel))
	if err != nil {
		return nil, err
	}
	if d.changed {
		if err := s.removeOthers(d.rel, names); err != nil {
			return nil, err
		}
	}
	var subs []dir
	for _, name := range names {
		rel := filepath.Join(d.rel, name)
		e := entry{rel: rel}
		if err := lstat(filepath.Join(s.src, rel), &e.src); err != nil {
			return nil, err
		}
		if e.src.Dev != s.dev {
			return nil, fmt.Errorf("disksync: another filesystem is mounted at %s", filepath.Join(s.src, rel))
		}
		s.inodes.Add(1)
		err := lstat(filepath.Join(s.dst, rel), &e.dst)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			return nil, err
		}
		e.exists = err == nil
		isDir := kind(&e.src) == unix.S_IFDIR
		if e.exists && same(&e.src, &e.dst) {
			if isDir {
				subs = append(subs, dir{rel: rel})
			}
			continue
		}
		s.changed.Add(1)
		switch {
		case isDir:
			if err := s.mkdir(e); err != nil {
				return nil, err
			}
			subs = append(subs, dir{rel: rel, changed: true})
			s.mu.Lock()
			s.dirs = append(s.dirs, e)
			s.mu.Unlock()
		case e.src.Nlink > 1:
			s.mu.Lock()
			s.linked[e.src.Ino] = append(s.linked[e.src.Ino], e)
			s.mu.Unlock()
		default:
			if err := s.file(e); err != nil {
				return nil, err
			}
		}
	}
	return subs, nil
}

func (s *syncer) removeOthers(rel string, names []string) error {
	keep := make(map[string]struct{}, len(names))
	for _, n := range names {
		keep[n] = struct{}{}
	}
	had, err := readNames(filepath.Join(s.dst, rel))
	if err != nil {
		return err
	}
	for _, n := range had {
		if _, ok := keep[n]; ok {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.dst, rel, n)); err != nil {
			return err
		}
		s.removed.Add(1)
	}
	return nil
}

// mkdir makes the target have a directory at e, any at all: what it holds and
// its metadata are synced later.
func (s *syncer) mkdir(e entry) error {
	path := filepath.Join(s.dst, e.rel)
	if e.exists {
		if kind(&e.dst) == unix.S_IFDIR {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return os.Mkdir(path, 0o700)
}

// links makes names, all of one inode of the source, one inode of the target
// too: the same one, if any of them has it.
func (s *syncer) links(names []entry) error {
	first := max(0, slices.IndexFunc(names, func(e entry) bool { return e.exists && e.dst.Ino == e.src.Ino }))
	if err := s.file(names[first]); err != nil {
		return err
	}
	path := filepath.Join(s.dst, names[first].rel)
	var made unix.Stat_t
	if err := lstat(path, &made); err != nil {
		return err
	}
	for i, e := range names {
		// The walk's stat of the target may be of an inode freed since, and
		// its number given to the one just made.
		if i == first || (e.exists && e.dst.Ino == e.src.Ino && e.dst.Ino == made.Ino) {
			continue
		}
		other := filepath.Join(s.dst, e.rel)
		if e.exists {
			if err := os.RemoveAll(other); err != nil {
				return err
			}
		}
		if err := os.Link(path, other); err != nil {
			return err
		}
	}
	return nil
}

// file makes the target's e, no directory, what the source's is. It keeps the
// target's inode where it is the source's, whatever other names it has there:
// the source's has them too, or something else has them, which replaces them.
// That the names stay matters, as their directory may be one that is the same
// on both sides and whose times are not set again.
func (s *syncer) file(e entry) error {
	from, path := filepath.Join(s.src, e.rel), filepath.Join(s.dst, e.rel)
	k := kind(&e.src)
	var target string
	if k == unix.S_IFLNK {
		var err error
		if target, err = os.Readlink(from); err != nil {
			return err
		}
	}
	keep := e.exists && e.src.Ino == e.dst.Ino && k == kind(&e.dst)
	switch {
	case !keep:
	case k == unix.S_IFLNK:
		had, err := os.Readlink(path)
		if err != nil {
			return err
		}
		keep = had == target
	case k != unix.S_IFREG:
		keep = e.src.Rdev == e.dst.Rdev
	}
	if e.exists && !keep {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	switch {
	case k == unix.S_IFREG:
		if err := s.data(e.rel, e.src.Size, keep); err != nil {
			return fmt.Errorf("disksync: copy %s: %w", e.rel, err)
		}
	case keep:
	case k == unix.S_IFLNK:
		if err := os.Symlink(target, path); err != nil {
			return err
		}
	default: // a device, a pipe or a socket
		if err := unix.Mknod(path, e.src.Mode, int(e.src.Rdev)); err != nil {
			return fmt.Errorf("disksync: mknod %s: %w", path, err)
		}
	}
	return s.metadata(e.rel, &e.src)
}

// data makes the target's file hold the source's size bytes. In place it
// writes only the chunks that differ: what isn't written stays shared with the
// origin, and isn't uploaded.
func (s *syncer) data(rel string, size int64, inPlace bool) error {
	in, err := os.Open(filepath.Join(s.src, rel))
	if err != nil {
		return err
	}
	defer in.Close()
	flags := os.O_RDWR | unix.O_NOFOLLOW
	if !inPlace {
		flags |= os.O_CREATE | os.O_EXCL
	}
	out, err := os.OpenFile(filepath.Join(s.dst, rel), flags, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if err := out.Truncate(size); err != nil {
		return err
	}
	var buf, old []byte
	for at := int64(0); at < size; {
		from, err := unix.Seek(int(in.Fd()), at, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			from = size
		} else if err != nil {
			return err
		}
		if inPlace && from > at {
			if err := unix.Fallocate(int(out.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, at, from-at); err != nil {
				return fmt.Errorf("punch a hole: %w", err)
			}
		}
		if from >= size {
			break
		}
		to, err := unix.Seek(int(in.Fd()), from, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		if buf == nil {
			n := min(size, chunkBytes)
			buf = make([]byte, n)
			if inPlace {
				old = make([]byte, n)
			}
		}
		for at = from; at < to; {
			p := buf[:min(to-at, int64(len(buf)))]
			if _, err := io.ReadFull(io.NewSectionReader(in, at, int64(len(p))), p); err != nil {
				return err
			}
			s.read.Add(int64(len(p)))
			differs := true
			if inPlace {
				o := old[:len(p)]
				if _, err := io.ReadFull(io.NewSectionReader(out, at, int64(len(o))), o); err != nil {
					return err
				}
				differs = !bytes.Equal(o, p)
			}
			if differs {
				if _, err := out.WriteAt(p, at); err != nil {
					return err
				}
				s.written.Add(int64(len(p)))
			}
			at += int64(len(p))
		}
	}
	return out.Close()
}

// metadata gives the target's rel the source's owner, attributes, mode and
// times, in that order: a new owner clears file capabilities and setuid.
func (s *syncer) metadata(rel string, a *unix.Stat_t) error {
	path := filepath.Join(s.dst, rel)
	if err := os.Lchown(path, int(a.Uid), int(a.Gid)); err != nil {
		return err
	}
	if err := s.xattrs(rel); err != nil {
		return fmt.Errorf("disksync: attributes of %s: %w", rel, err)
	}
	if kind(a) != unix.S_IFLNK {
		if err := unix.Chmod(path, a.Mode&0o7777); err != nil {
			return fmt.Errorf("disksync: chmod %s: %w", path, err)
		}
	}
	times := []unix.Timespec{a.Atim, a.Mtim}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("disksync: times of %s: %w", path, err)
	}
	return nil
}

func (s *syncer) xattrs(rel string) error {
	want, err := readXattrs(filepath.Join(s.src, rel))
	if err != nil {
		return err
	}
	path := filepath.Join(s.dst, rel)
	had, err := readXattrs(path)
	if err != nil {
		return err
	}
	for name := range had {
		if _, ok := want[name]; !ok {
			if err := unix.Lremovexattr(path, name); err != nil {
				return err
			}
		}
	}
	for name, value := range want {
		if old, ok := had[name]; ok && bytes.Equal(old, value) {
			continue
		}
		if err := unix.Lsetxattr(path, name, value, 0); err != nil {
			return err
		}
	}
	return nil
}

func readXattrs(path string) (map[string][]byte, error) {
	n, err := unix.Llistxattr(path, nil)
	if err != nil || n == 0 {
		return nil, err
	}
	list := make([]byte, n)
	if n, err = unix.Llistxattr(path, list); err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for name := range strings.SplitSeq(strings.TrimSuffix(string(list[:n]), "\x00"), "\x00") {
		size, err := unix.Lgetxattr(path, name, nil)
		if err != nil {
			return nil, err
		}
		value := make([]byte, size)
		if size > 0 {
			if size, err = unix.Lgetxattr(path, name, value); err != nil {
				return nil, err
			}
		}
		out[name] = value[:size]
	}
	return out, nil
}

// same reports whether neither side changed an entry since the fork. Every
// change to an inode, its data included, sets its ctime, which no program can
// set back.
func same(a, b *unix.Stat_t) bool {
	return a.Ino == b.Ino && a.Ctim == b.Ctim && a.Mode == b.Mode && a.Size == b.Size
}

func kind(st *unix.Stat_t) uint32 { return st.Mode & unix.S_IFMT }

func lstat(path string, st *unix.Stat_t) error {
	if err := unix.Lstat(path, st); err != nil {
		return &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	return nil
}

func readNames(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}
