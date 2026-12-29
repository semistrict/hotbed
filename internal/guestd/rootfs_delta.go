package guestd

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/gen/guestd/v1/guestdv1connect"
)

// ApplyRootfsDeltaFunc applies a rootfs tar delta to an attached ext4 disk.
type ApplyRootfsDeltaFunc func(ctx context.Context, hdr *guestdv1.ApplyRootfsDeltaHeader, tarReader io.Reader) (*guestdv1.ApplyRootfsDeltaResponse, error)

// ApplyRootfsDelta implements GuestService.ApplyRootfsDelta.
func (s *Server) ApplyRootfsDelta(ctx context.Context, stream guestdv1connect.GuestServiceApplyRootfsDeltaServerStream) (*guestdv1.ApplyRootfsDeltaResponse, error) {
	first, err := stream.Receive()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, api.Errorf(api.CodeInvalidArgs, "ApplyRootfsDelta requires an initial header message")
		}
		return nil, err
	}
	hdr := first.GetHeader()
	if hdr == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "ApplyRootfsDelta first message must carry header")
	}

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for {
			msg, rerr := stream.Receive()
			if errors.Is(rerr, io.EOF) {
				return
			}
			if rerr != nil {
				_ = pw.CloseWithError(rerr)
				return
			}
			chunk := msg.GetTarChunk()
			if len(chunk) == 0 {
				continue
			}
			if _, werr := pw.Write(chunk); werr != nil {
				return
			}
		}
	}()

	resp, err := s.applyRootfsDelta(ctx, hdr, pr)
	_ = pr.Close()
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// cleanRelRootfsPath validates that raw is a safe relative path inside a rootfs
// (no leading slash, no ".." traversal, no NUL bytes).
func cleanRelRootfsPath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", api.Errorf(api.CodeInvalidArgs, "invalid rootfs path containing NUL")
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(raw, "./"), "/")
	clean := filepath.Clean(trimmed)
	if clean == "" || clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(clean) {
		return "", api.Errorf(api.CodeInvalidArgs, "rootfs path %q escapes root", raw)
	}
	return clean, nil
}

// applyRootfsDeltaToDir deletes deletePaths and extracts tarReader into rootDir
// without allowing symlinks or ".." segments to escape rootDir.
func applyRootfsDeltaToDir(rootDir string, deletePaths []string, tarReader io.Reader) (*guestdv1.ApplyRootfsDeltaResponse, error) {
	rootAbs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	rootOpen, err := os.OpenRoot(rootAbs)
	if err != nil {
		return nil, fmt.Errorf("open rootfs dir %s: %w", rootAbs, err)
	}
	defer rootOpen.Close()

	var resp guestdv1.ApplyRootfsDeltaResponse
	type dirMode struct {
		rel  string
		mode os.FileMode
	}
	var dirModes []dirMode
	for _, raw := range deletePaths {
		rel, err := cleanRelRootfsPath(raw)
		if err != nil {
			return nil, err
		}
		if rel == "" {
			continue
		}
		if err := rootOpen.RemoveAll(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("delete %s: %w", rel, err)
		}
		resp.FilesDeleted++
	}

	if tarReader == nil {
		return &resp, nil
	}
	tr := tar.NewReader(tarReader)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read rootfs delta tar: %w", err)
		}
		rel, err := cleanRelRootfsPath(hdr.Name)
		if err != nil {
			return nil, err
		}
		if rel == "" {
			continue
		}
		mode := hdr.FileInfo().Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, lerr := rootOpen.Lstat(rel); lerr == nil && !fi.IsDir() {
				if rerr := rootOpen.Remove(rel); rerr != nil {
					return nil, fmt.Errorf("remove non-dir %s before mkdir: %w", rel, rerr)
				}
			}
			// Create with 0755 first so child entries can be created, then apply exact
			// mode after all entries are extracted (handles read-only 0555 dirs).
			if err := rootOpen.MkdirAll(rel, 0o755); err != nil {
				return nil, fmt.Errorf("mkdir %s: %w", rel, err)
			}
			dirModes = append(dirModes, dirMode{rel: rel, mode: mode})
		case tar.TypeReg, tar.TypeRegA:
			if parent := filepath.Dir(rel); parent != "." && parent != "" {
				if fi, lerr := rootOpen.Lstat(parent); lerr == nil && !fi.IsDir() {
					if rerr := rootOpen.Remove(parent); rerr != nil {
						return nil, fmt.Errorf("remove non-dir parent %s: %w", parent, rerr)
					}
				}
				if err := rootOpen.MkdirAll(parent, 0o755); err != nil {
					return nil, fmt.Errorf("mkdir parent of %s: %w", rel, err)
				}
			}
			// Remove any existing file, symlink, or directory before creating the regular file.
			if err := rootOpen.RemoveAll(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("remove existing %s: %w", rel, err)
			}
			// Create writable during streaming, then apply exact mode (including 0000 / setuid / setgid / sticky).
			f, err := rootOpen.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return nil, fmt.Errorf("create %s: %w", rel, err)
			}
			n, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return nil, fmt.Errorf("write %s: %w", rel, copyErr)
			}
			if closeErr != nil {
				return nil, fmt.Errorf("close %s: %w", rel, closeErr)
			}
			if err := rootOpen.Chmod(rel, mode); err != nil {
				return nil, fmt.Errorf("chmod %s: %w", rel, err)
			}
			resp.FilesWritten++
			resp.BytesWritten += n
		case tar.TypeSymlink:
			if parent := filepath.Dir(rel); parent != "." && parent != "" {
				if err := rootOpen.MkdirAll(parent, 0o755); err != nil {
					return nil, fmt.Errorf("mkdir parent of symlink %s: %w", rel, err)
				}
			}
			if err := rootOpen.RemoveAll(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("remove existing %s before symlink: %w", rel, err)
			}
			if err := rootOpen.Symlink(hdr.Linkname, rel); err != nil {
				return nil, fmt.Errorf("symlink %s -> %s: %w", rel, hdr.Linkname, err)
			}
			resp.FilesWritten++
		case tar.TypeLink:
			targetRel, err := cleanRelRootfsPath(hdr.Linkname)
			if err != nil || targetRel == "" {
				return nil, fmt.Errorf("invalid hardlink target %q for %s", hdr.Linkname, rel)
			}
			if parent := filepath.Dir(rel); parent != "." && parent != "" {
				if err := rootOpen.MkdirAll(parent, 0o755); err != nil {
					return nil, fmt.Errorf("mkdir parent of link %s: %w", rel, err)
				}
			}
			if err := rootOpen.RemoveAll(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("remove existing %s before hardlink: %w", rel, err)
			}
			if err := rootOpen.Link(targetRel, rel); err != nil {
				return nil, fmt.Errorf("hardlink %s -> %s: %w", rel, targetRel, err)
			}
			resp.FilesWritten++
		}
	}
	for i := len(dirModes) - 1; i >= 0; i-- {
		d := dirModes[i]
		if err := rootOpen.Chmod(d.rel, d.mode); err != nil {
			return nil, fmt.Errorf("chmod dir %s: %w", d.rel, err)
		}
	}
	return &resp, nil
}
