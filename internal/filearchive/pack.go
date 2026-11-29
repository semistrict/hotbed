// Package filearchive is the archive WorkspaceService.DownloadFiles streams:
// a tar of files and directories of a workspace, packed where they are (a
// worker's volume, a VM's guestd) and unpacked where they are wanted
// (hotbed workspace download). Regular files, directories and symlinks go
// with their permission bits and modification times, no owners; symlinks
// are archived as links, never followed, so nothing outside what was named
// is read.
package filearchive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// ChunkSize is how many bytes of archive a FileArchiveChunk carries, but
// the last.
const ChunkSize = 256 << 10

// WorkDir is where a workspace's repos are checked out, and what a path
// that is not absolute is below.
const WorkDir = "/work"

// Source is one file or directory to archive.
type Source struct {
	// Name is its name in the archive: the path's last element.
	Name string
	// Path is its absolute path in the workspace, cleaned.
	Path string
}

// Sources are the files a DownloadFilesRequest names: each path below
// WorkDir, or absolute, archived under its last element, no two the same.
func Sources(paths []string) ([]Source, error) {
	if len(paths) == 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "name a file or directory to download")
	}
	srcs := make([]Source, 0, len(paths))
	byName := map[string]string{}
	for _, p := range paths {
		if p == "" {
			return nil, api.Errorf(api.CodeInvalidArgs, "an empty path names no file")
		}
		abs := p
		if !path.IsAbs(abs) {
			abs = WorkDir + "/" + abs
		}
		abs = path.Clean(abs)
		name := path.Base(abs)
		if abs == "/" {
			return nil, api.Errorf(api.CodeInvalidArgs, "%q is the workspace's whole filesystem: name a file or directory in it", p)
		}
		if prev, ok := byName[name]; ok {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s and %s would both be unpacked as %s", prev, p, name).
				WithSuggestion("download them one at a time, into different directories")
		}
		byName[name] = p
		srcs = append(srcs, Source{Name: name, Path: abs})
	}
	return srcs, nil
}

// RootRelative is p, absolute, as a path in a root opened at "/" of the
// workspace's filesystem.
func RootRelative(p string) string {
	if p == "/" {
		return "."
	}
	return strings.TrimPrefix(p, "/")
}

// Stream sends a tar archive of srcs, each Path relative to root
// (RootRelative), to send in chunks of ChunkSize. A source that is not there
// fails it before any byte is sent; a file that changes size as it is read
// fails it where it is. send must be done with a chunk when it returns.
func Stream(ctx context.Context, root *os.Root, srcs []Source, send func(*pb.FileArchiveChunk) error) error {
	for _, s := range srcs {
		if _, err := root.Lstat(s.Path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return api.Errorf(api.CodeNotFound, "%s: no such file or directory in the workspace", displayPath(s.Path))
			}
			return api.Errorf(api.CodeInvalidArgs, "%s: %v", displayPath(s.Path), err)
		}
	}
	out := &chunks{send: send, buf: make([]byte, 0, ChunkSize)}
	p := packer{ctx: ctx, root: root, tw: tar.NewWriter(out), out: out}
	for _, s := range srcs {
		if err := p.add(s.Path, s.Name); err != nil {
			return err
		}
	}
	if err := p.tw.Close(); err != nil {
		return err
	}
	return out.flush()
}

// displayPath is a root-relative path as the workspace has it.
func displayPath(rel string) string {
	if rel == "." {
		return "/"
	}
	return "/" + rel
}

type packer struct {
	ctx  context.Context
	root *os.Root
	tw   *tar.Writer
	out  *chunks
}

// add archives rel, in root, as name, and all a directory holds below it.
func (p *packer) add(rel, name string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	fi, err := p.root.Lstat(rel)
	if err != nil {
		return fmt.Errorf("%s: %w", displayPath(rel), err)
	}
	// To the second, so a header needs no PAX record for it.
	hdr := &tar.Header{
		Name:    name,
		Mode:    int64(unixMode(fi.Mode())),
		ModTime: fi.ModTime().Truncate(time.Second),
	}
	switch {
	case fi.Mode().IsRegular():
		return p.addFile(rel, hdr, fi.Size())
	case fi.IsDir():
		hdr.Typeflag = tar.TypeDir
		hdr.Name += "/"
		if err := p.tw.WriteHeader(hdr); err != nil {
			return err
		}
		names, err := p.readDir(rel)
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := p.add(path.Join(rel, n), name+"/"+n); err != nil {
				return err
			}
		}
		return nil
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err := p.root.Readlink(rel)
		if err != nil {
			return fmt.Errorf("%s: %w", displayPath(rel), err)
		}
		hdr.Typeflag = tar.TypeSymlink
		hdr.Linkname = target
		return p.tw.WriteHeader(hdr)
	default:
		p.out.skipped = append(p.out.skipped, name)
		return nil
	}
}

// addFile archives the regular file rel, size bytes long when it was
// looked at.
func (p *packer) addFile(rel string, hdr *tar.Header, size int64) error {
	f, err := p.root.Open(rel)
	if err != nil {
		return fmt.Errorf("%s: %w", displayPath(rel), err)
	}
	defer f.Close()
	hdr.Typeflag = tar.TypeReg
	hdr.Size = size
	if err := p.tw.WriteHeader(hdr); err != nil {
		return err
	}
	n, err := io.Copy(p.tw, &ctxReader{ctx: p.ctx, r: io.LimitReader(f, size)})
	if err != nil {
		return fmt.Errorf("%s: %w", displayPath(rel), err)
	}
	if n != size {
		return api.Errorf(api.CodeConflict, "%s shrank from %d to %d bytes as it was read", displayPath(rel), size, n).
			WithSuggestion("download it again once nothing writes it")
	}
	return nil
}

// readDir is the names in the directory rel, sorted.
func (p *packer) readDir(rel string) ([]string, error) {
	d, err := p.root.Open(rel)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", displayPath(rel), err)
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", displayPath(rel), err)
	}
	slices.Sort(names)
	return names, nil
}

// unixMode is m's permission, setuid, setgid and sticky bits as a Unix
// mode's low 12 bits.
func unixMode(m fs.FileMode) uint32 {
	u := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		u |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		u |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		u |= 0o1000
	}
	return u
}

// ctxReader stops reading once ctx ends: a caller gone ends a large file's
// copy at its next read.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

// chunks sends what is written to it in FileArchiveChunks of ChunkSize,
// each with the special files skipped since the last.
type chunks struct {
	send    func(*pb.FileArchiveChunk) error
	buf     []byte
	skipped []string
}

func (c *chunks) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		k := min(len(b), ChunkSize-len(c.buf))
		c.buf = append(c.buf, b[:k]...)
		b = b[k:]
		if len(c.buf) == ChunkSize {
			if err := c.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

func (c *chunks) flush() error {
	if len(c.buf) == 0 && len(c.skipped) == 0 {
		return nil
	}
	err := c.send(&pb.FileArchiveChunk{Data: c.buf, Skipped: c.skipped})
	c.buf, c.skipped = c.buf[:0], nil
	return err
}
