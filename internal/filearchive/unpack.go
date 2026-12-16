package filearchive

import (
	"archive/tar"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Unpacked is what Unpack wrote.
type Unpacked struct {
	Files    int   `json:"files"`
	Dirs     int   `json:"dirs"`
	Symlinks int   `json:"symlinks"`
	Bytes    int64 `json:"bytes"`
}

// Unpack writes the archive r reads (Stream's) into dir, which must exist,
// replacing any file in its way as tar -x does. Nothing is written outside
// dir, whatever the archive's names or its symlinks say. Files and
// directories get the archive's permission bits (setuid, setgid and sticky
// left off) and modification times.
func Unpack(r io.Reader, dir string) (Unpacked, error) {
	var got Unpacked
	root, err := os.OpenRoot(dir)
	if err != nil {
		return got, err
	}
	defer root.Close()
	type dirMeta struct {
		name  string
		mode  fs.FileMode
		mtime time.Time
	}
	// A directory's own mode and time are set once all in it is written:
	// a read-only one would refuse its files, and each file written moves
	// its time.
	var dirs []dirMeta
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return got, fmt.Errorf("read the archive: %w", err)
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if !filepath.IsLocal(name) {
			return got, fmt.Errorf("the archive names %q, outside the directory it is unpacked in", hdr.Name)
		}
		name = filepath.FromSlash(name)
		mode := fs.FileMode(hdr.Mode).Perm()
		if parent := filepath.Dir(name); parent != "." {
			if err := root.MkdirAll(parent, 0o700); err != nil {
				return got, err
			}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o700); err != nil {
				return got, err
			}
			dirs = append(dirs, dirMeta{name: name, mode: mode, mtime: hdr.ModTime})
			got.Dirs++
		case tar.TypeReg:
			if err := writeFile(root, name, tr, mode, hdr.ModTime); err != nil {
				return got, err
			}
			got.Bytes += hdr.Size
			got.Files++
		case tar.TypeSymlink:
			if err := removeNonDir(root, name); err != nil {
				return got, err
			}
			if err := root.Symlink(hdr.Linkname, name); err != nil {
				return got, err
			}
			got.Symlinks++
		default:
			return got, fmt.Errorf("the archive's %s is of type %q, which is not unpacked", hdr.Name, hdr.Typeflag)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if err := root.Chmod(d.name, d.mode); err != nil {
			return got, err
		}
		if err := root.Chtimes(d.name, d.mtime, d.mtime); err != nil {
			return got, err
		}
	}
	return got, nil
}

// removeNonDir removes what is at name, unless it is a directory or
// nothing: a file is replaced, not written through (a symlink, or a hard
// link another name shares).
func removeNonDir(root *os.Root, name string) error {
	fi, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("%s is a directory here, a file in the archive", name)
	}
	return root.Remove(name)
}

// Publish one complete file at a time. A disconnect mid-entry must neither
// expose a partial file nor remove an earlier download (#18059). Rename also
// replaces a symlink or hard link without writing through it.
func writeFile(root *os.Root, name string, r io.Reader, mode fs.FileMode, mtime time.Time) error {
	tmp := filepath.Join(filepath.Dir(name), ".hotbed-download-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = root.Remove(tmp)
		}
	}()
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Chmod(mode)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := root.Chtimes(tmp, mtime, mtime); err != nil {
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		return err
	}
	published = true
	return nil
}
