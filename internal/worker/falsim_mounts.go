package worker

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/semistrict/hotbed/internal/falsimmount"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/nbd"
)

// Older Hotbed workers would pass the source URI through as a host path.
const CapFalsimMounts = "falsim-mounts"

// Falsim 0.9 added SourceMount and promoted the cluster subcommands to top-level commands.
func (a falsimArtifacts) supportsMounts() bool {
	return semver.Compare(strings.TrimPrefix(a.version, "falsim-"), "v0.9.0") >= 0
}

func (e *Engine) falsimSnapshotReader(ctx context.Context, res *pb.ResolvedFalsimRootfs) (nbd.BlockReader, error) {
	vr := e.cfg.FalsimVersionReader
	if vr == nil {
		if b := e.cladefs(); b != nil && b.currentStore() != nil {
			vr = b.currentStore()
		}
	}
	if vr == nil {
		return nil, fmt.Errorf("host cladefsd is unavailable to serve snapshot %s", res.GetRootRef())
	}
	c := res.GetCell()
	return nbd.OpenCladefsReader(ctx, vr, c.GetTenant(), c.GetCell(), c.GetVersion())
}

type mountReader struct {
	context.Context
	nbd.BlockReader
	off int64
}

func (r *mountReader) Read(p []byte) (int, error) {
	n, err := r.ReadAt(r.Context, p, r.off)
	r.off += int64(n)
	return n, err
}

// ProtectSystem=strict keeps these trees read-only to the L0 unit. Only
// Falsim owns the branch-local VirtioFS changes and disk CoW overlays.
// Hold falsimWarmMu for reading through runner exit to exclude eviction.
func (e *Engine) mountTree(ctx context.Context, res *pb.ResolvedFalsimRootfs) (string, error) {
	digest := res.GetRootHash()
	size := res.GetSizeBytes()
	if b, err := hex.DecodeString(digest); err != nil || len(b) != sha256.Size || size < 1024 || size > falsimmount.MaxBytes || e.cfg.Dir == "" {
		return "", fmt.Errorf("invalid mount snapshot digest, size or worker directory")
	}
	cache := filepath.Join(e.cfg.Dir, "falsim-mounts")
	// Keep distinct references reversible even if concurrent publishers
	// committed identical archives under different snapshot IDs.
	dir := filepath.Join(cache, digest+"-"+strings.TrimPrefix(res.GetRootRef(), "cladefs-snap://"))
	e.falsimMountMu.Lock()
	defer e.falsimMountMu.Unlock()
	if st, err := os.Lstat(dir); err == nil && st.IsDir() {
		return dir, nil
	}
	if err := os.MkdirAll(cache, 0755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(cache, ".tmp-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	reader, err := e.falsimSnapshotReader(ctx, res)
	if err != nil {
		return "", err
	}
	if reader.Size() < size {
		return "", io.ErrUnexpectedEOF
	}
	h := sha256.New()
	r := io.TeeReader(bufio.NewReaderSize(io.LimitReader(&mountReader{Context: ctx, BlockReader: reader}, size), nbd.DefaultChunkSize), h)
	root, err := os.OpenRoot(tmp)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err = falsimmount.Unpack(r, root); err != nil {
		return "", err
	}
	if _, err = io.Copy(io.Discard, r); err != nil {
		return "", err
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return "", fmt.Errorf("mount tar SHA256 mismatch for %s", res.GetRootRef())
	}
	if e.cred != nil {
		err = filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			return e.chownForFalsim(p)
		})
		if err != nil {
			return "", err
		}
	}
	if err = os.Chmod(tmp, 0755); err != nil {
		return "", err
	}
	if err = os.Rename(tmp, dir); err != nil {
		return "", err
	}
	return dir, nil
}

// Cache paths are local to the worker. Reproducers keep portable snapshot
// references, and Falsim keys its source state on the archive digest and
// selected subpath, independent of extraction timestamps and cache location.
const serviceInputs = "/run/hotbed-falsim-inputs"

type falsimInputs struct {
	trees   map[string]string
	restore map[string]string
	digests map[string]string
}

func (e *Engine) resolveFalsimMounts(ctx context.Context, node map[string]any, byRef map[string]*pb.ResolvedFalsimRootfs, inputs *falsimInputs) error {
	resolve := func(obj map[string]any, field string) error {
		source, _ := obj[field].(string)
		id, sub, hasSub := strings.Cut(strings.TrimPrefix(source, "cladefs-snap://"), "/")
		ref := "cladefs-snap://" + id
		res := byRef[ref]
		if !strings.HasPrefix(source, "cladefs-snap://fsnap-") || res.GetCell() == nil || !fs.ValidPath(id) || strings.ContainsRune(source, 0) || hasSub && (!fs.ValidPath(sub) || sub == ".") {
			return fmt.Errorf("invalid or unresolved %s %q: use hotbed falsim mount", field, source)
		}
		dir, err := e.mountTree(ctx, res)
		if err != nil {
			return err
		}
		base, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return err
		}
		local := filepath.Join(base, sub)
		info, err := os.Lstat(local)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && (!info.IsDir() || field == "disk_image") {
			return fmt.Errorf("invalid %s type for %s", field, source)
		}
		canonical, err := filepath.EvalSymlinks(local)
		if err != nil || canonical != local {
			return fmt.Errorf("%s must select a real path within the snapshot: %q", field, source)
		}
		// VirtioFS opens every parent O_RDONLY, while the worker directory
		// allows traversal only. Expose this tree alone in the unit, without
		// granting the simulation listing access to unrelated worker state.
		unitRoot := filepath.Join(serviceInputs, filepath.Base(base))
		inputs.trees[unitRoot] = base
		local = filepath.Join(unitRoot, sub)
		if field == "source" {
			inputs.digests[local] = res.GetRootHash() + strings.TrimPrefix(source, ref)
		}
		obj[field] = local
		inputs.restore[local] = source
		return nil
	}
	if node["disk_image"] != nil {
		if err := resolve(node, "disk_image"); err != nil {
			return err
		}
	}
	if raw, ok := node["mounts"]; ok {
		mounts, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("node.mounts must be an array")
		}
		for _, m := range mounts {
			mount, _ := m.(map[string]any)
			if err := resolve(mount, "source"); err != nil {
				return err
			}
		}
	}
	return nil
}
