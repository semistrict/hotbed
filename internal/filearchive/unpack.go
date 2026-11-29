package filearchive

import (
	"archive/tar"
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
			if err := removeNonDir(root, name); err != nil {
				return got, err
			}
			n, err := writeFile(root, name, tr, mode)
			got.Bytes += n
			if err != nil {
				return got, err
			}
			if err := root.Chtimes(name, hdr.ModTime, hdr.ModTime); err != nil {
				return got, err
			}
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

func writeFile(root *os.Root, name string, r io.Reader, mode fs.FileMode) (int64, error) {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, r)
	if err != nil {
		f.Close()
		return n, fmt.Errorf("write %s: %w", name, err)
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return n, err
	}
	return n, f.Close()
}
