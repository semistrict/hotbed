// Package falsimmount transports a portable file tree in a raw immutable
// CladeFS cell. The cell contains a tar, never a host-mounted filesystem.
package falsimmount

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const Format = "mount-tar"
const MaxBytes = 2 << 30

// Pack never follows a runfiles link into an unrelated host directory.
func Pack(dir string, w io.Writer) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tw := tar.NewWriter(w)
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		h := &tar.Header{Name: name, Mode: int64(info.Mode().Perm())}
		switch {
		case info.IsDir():
			h.Typeflag = tar.TypeDir
		case info.Mode()&os.ModeSymlink != 0:
			h.Typeflag = tar.TypeSymlink
			h.Linkname, err = root.Readlink(name)
			if err != nil {
				return err
			}
			if _, err = root.Stat(name); err != nil {
				return fmt.Errorf("materialize external or broken runfiles link %q before upload: %w", name, err)
			}
		case info.Mode().IsRegular():
			h.Typeflag = tar.TypeReg
			h.Size = info.Size()
		default:
			return fmt.Errorf("unsupported mount input %q (%s)", name, info.Mode())
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			return nil
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// Unpack validates the same archive on upload (nil destination) and on
// materialization. Create links last so no entry is extracted through a link.
func Unpack(r io.Reader, dst *os.Root) error {
	tr := tar.NewReader(r)
	var links []tar.Header
	dirs := map[string]os.FileMode{}
	var total int64
	for count := 0; ; count++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if count >= 100000 || h.Size > MaxBytes-total {
			return fmt.Errorf("mount exceeds 100000 entries or 2 GiB")
		}
		total += h.Size
		name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
		if name == "." && h.Typeflag == tar.TypeDir {
			continue
		}
		if !fs.ValidPath(name) || name == "." || strings.ContainsRune(name, 0) {
			return fmt.Errorf("invalid mount entry %q", h.Name)
		}
		mode := os.FileMode(h.Mode).Perm()
		if dst != nil {
			if err := dst.MkdirAll(path.Dir(name), 0755); err != nil {
				return err
			}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if dst != nil {
				if err := dst.MkdirAll(name, 0755); err != nil {
					return err
				}
				dirs[name] = mode
			}
		case tar.TypeReg:
			if dst == nil {
				continue
			}
			f, err := dst.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if err == nil {
				err = f.Chmod(mode)
			}
			cerr := f.Close()
			if err != nil {
				return err
			}
			if cerr != nil {
				return cerr
			}
		case tar.TypeSymlink:
			target := path.Join(path.Dir(name), h.Linkname)
			if h.Linkname == "" || path.IsAbs(h.Linkname) || !fs.ValidPath(target) {
				return fmt.Errorf("materialize external mount symlink %q -> %q before upload", name, h.Linkname)
			}
			if dst != nil {
				h.Name = name
				links = append(links, *h)
			}
		default:
			return fmt.Errorf("unsupported mount entry %q (type %q)", name, h.Typeflag)
		}
	}
	if dst == nil {
		return nil
	}
	for _, h := range links {
		if err := dst.Symlink(h.Linkname, h.Name); err != nil {
			return err
		}
	}
	// A chain of individually relative targets can still leave the tree.
	for _, h := range links {
		if _, err := dst.Stat(h.Name); err != nil {
			return fmt.Errorf("unsafe or broken mount link %q: %w", h.Name, err)
		}
	}
	for name, mode := range dirs {
		if err := dst.Chmod(name, mode); err != nil {
			return err
		}
	}
	return nil
}

type Client interface {
	PlanFalsimRootfs(context.Context, *pb.PlanFalsimRootfsRequest) (*pb.PlanFalsimRootfsResponse, error)
	CommitFalsimRootfs(context.Context, *pb.CommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error)
}

func Plan(ctx context.Context, c Client, project, digest string) (*pb.PlanFalsimRootfsResponse, error) {
	if b, err := hex.DecodeString(digest); err != nil || len(b) != sha256.Size || strings.ToLower(digest) != digest {
		return nil, fmt.Errorf("expected lowercase SHA256 mount digest")
	}
	return c.PlanFalsimRootfs(ctx, &pb.PlanFalsimRootfsRequest{Project: project, Name: "mount-" + digest, RawImageFormat: Format})
}

// Inspect validates a tar and returns the identity of the original bytes,
// excluding any trailing disk padding added by the raw cell import.
func Inspect(f *os.File) (string, int64, error) {
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	size := info.Size()
	if size < 1024 || size > MaxBytes || size%512 != 0 {
		return "", 0, fmt.Errorf("expected uncompressed mount tar up to 2 GiB (got %d bytes)", size)
	}
	h := sha256.New()
	r := io.TeeReader(io.NewSectionReader(f, 0, size), h)
	if err := Unpack(r, nil); err != nil {
		return "", 0, fmt.Errorf("invalid mount tar: %w", err)
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// Publish keys both upload paths by the exact archive bytes. The raw import
// pads its disk to whole MiB, so keep the original byte length for verification.
func Publish(ctx context.Context, c Client, project string, f *os.File, upload func(url, token string, size int64) error) (*pb.FalsimRootfsSnapshot, error) {
	digest, size, err := Inspect(f)
	if err != nil {
		return nil, err
	}
	plan, err := Plan(ctx, c, project, digest)
	if err != nil {
		return nil, err
	}
	snap := plan.GetSnapshot()
	if !plan.GetUpToDate() {
		req := &pb.CommitFalsimRootfsRequest{Project: project, Name: "mount-" + digest, RawImageFormat: Format, ManifestSha256: digest, SizeBytes: size}
		if size <= 4<<20 {
			req.TarData = make([]byte, size)
			if _, err := f.ReadAt(req.TarData, 0); err != nil {
				return nil, err
			}
		} else {
			if plan.GetUploadUrl() == "" {
				return nil, fmt.Errorf("mount tar requires a staging upload URL")
			}
			req.PayloadUrl, req.PayloadToken = plan.GetUploadUrl(), plan.GetUploadToken()
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
			if err := upload(req.PayloadUrl, req.PayloadToken, size); err != nil {
				return nil, err
			}
		}
		snap, err = c.CommitFalsimRootfs(ctx, req)
		if err != nil {
			return nil, err
		}
	}
	if snap.GetRootHash() != digest || snap.GetImageFormat() != Format || snap.GetSizeBytes() != size {
		return nil, fmt.Errorf("controller returned incompatible mount snapshot; upgrade Hotbed")
	}
	return snap, nil
}
