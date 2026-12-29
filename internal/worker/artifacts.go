package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// ArtifactStore caches controller-distributed binaries and guest kernels
// (hotbed-guestd, vmlinux) under <WorkerDir>/artifacts/<kind>/<arch>/<sha16>/<filename>,
// verified by SHA-256 and placed atomically so running VMs are never disrupted.
type ArtifactStore struct {
	WorkerDir      string
	ControllerURL  string
	AuthClient     *http.Client // authenticated client for controller-relative paths (/builds/...)
	DownloadClient *http.Client // clean client (no controller auth) for direct URLs

	mu sync.Mutex
}

type artifactKind struct {
	dir      string
	filename string
	mode     os.FileMode
}

var (
	artifactGuestd       = artifactKind{dir: "guestd", filename: "hotbed-guestd", mode: 0o755}
	artifactKernel       = artifactKind{dir: "kernels", filename: "vmlinux", mode: 0o644}
	artifactCladefsd     = artifactKind{dir: "cladefsd", filename: "cladefsd", mode: 0o755}
	artifactFirecracker  = artifactKind{dir: "firecracker", filename: "firecracker", mode: 0o755}
	artifactFalsim       = artifactKind{dir: "falsim", filename: "falsim", mode: 0o755}
	artifactFalsimKernel = artifactKind{dir: "falsim-kernels", filename: "vmlinux", mode: 0o644}
	artifactFalsimInitrd = artifactKind{dir: "falsim-initrds", filename: "initrd", mode: 0o644}
)

// CachedPath returns the on-disk path if art is already present and valid in
// the local artifact store (without performing any network I/O).
func (s *ArtifactStore) CachedPath(kind artifactKind, arch string, art *pb.ManagedArtifact) (string, bool) {
	if s == nil || s.WorkerDir == "" || art == nil {
		return "", false
	}
	sha := strings.ToLower(strings.TrimSpace(art.GetSha256()))
	if len(sha) != 64 {
		return "", false
	}
	p := s.targetPath(kind, arch, sha)
	if ok, _ := fileMatchesSHA256(p, sha); ok {
		return p, true
	}
	return "", false
}

// EnsureCladefsd stages and SHA-256-verifies a machined/cladefsd binary in the cache.
func (s *ArtifactStore) EnsureCladefsd(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactCladefsd, arch, art)
}

// EnsureFirecracker stages and SHA-256-verifies a Firecracker binary in the cache.
func (s *ArtifactStore) EnsureFirecracker(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactFirecracker, arch, art)
}

// EnsureKernel stages and SHA-256-verifies a guest kernel image in the cache.
func (s *ArtifactStore) EnsureKernel(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactKernel, arch, art)
}

// EnsureGuestd stages and SHA-256-verifies a hotbed-guestd binary in the cache.
func (s *ArtifactStore) EnsureGuestd(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactGuestd, arch, art)
}

// EnsureFalsim stages and SHA-256-verifies a managed L0 falsim binary in the cache.
func (s *ArtifactStore) EnsureFalsim(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactFalsim, arch, art)
}

// EnsureFalsimKernel stages and SHA-256-verifies a managed L0 falsim guest kernel.
func (s *ArtifactStore) EnsureFalsimKernel(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactFalsimKernel, arch, art)
}

// EnsureFalsimInitrd stages and SHA-256-verifies a managed L0 falsim guest initrd.
func (s *ArtifactStore) EnsureFalsimInitrd(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactFalsimInitrd, arch, art)
}

// Ensure downloads, verifies, and atomically installs art into the content-
// addressed artifact cache if not already present, returning its local path.
func (s *ArtifactStore) Ensure(ctx context.Context, kind artifactKind, arch string, art *pb.ManagedArtifact) (string, error) {
	if s == nil || s.WorkerDir == "" {
		return "", fmt.Errorf("artifact store has no worker dir")
	}
	if art == nil {
		return "", fmt.Errorf("artifact is nil")
	}
	sha := strings.ToLower(strings.TrimSpace(art.GetSha256()))
	if len(sha) != 64 {
		return "", fmt.Errorf("%s artifact for %s has invalid sha256 %q", kind.dir, arch, art.GetSha256())
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	dst := s.targetPath(kind, arch, sha)
	if ok, _ := fileMatchesSHA256(dst, sha); ok {
		if fi, err := os.Stat(dst); err == nil && fi.Mode().Perm() != kind.mode {
			_ = os.Chmod(dst, kind.mode)
		}
		return dst, nil
	}

	downloadURL, client, err := s.resolveSource(art)
	if err != nil {
		return "", fmt.Errorf("resolve %s artifact source: %w", kind.dir, err)
	}

	// Ensure parent directories are traversable by non-root Firecracker VMUser (e.g. cladefsd).
	_ = ensureDirTraversable(s.WorkerDir)
	for _, d := range []string{
		filepath.Join(s.WorkerDir, "artifacts"),
		filepath.Join(s.WorkerDir, "artifacts", kind.dir),
		filepath.Join(s.WorkerDir, "artifacts", kind.dir, arch),
		filepath.Dir(dst),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", fmt.Errorf("mkdir %s: %w", d, err)
		}
		_ = os.Chmod(d, 0o755)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "hotbed-worker")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", downloadURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s", downloadURL, resp.Status)
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+kind.filename+".tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("download %s: %w", downloadURL, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != sha {
		return "", fmt.Errorf("%s artifact sha256 mismatch: got %s, want %s", kind.dir, got, sha)
	}
	if err := os.Chmod(tmpPath, kind.mode); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return "", err
	}
	ok = true

	// Prune older versions beyond the 2 newest (current + previous) so active
	// VMs are not disturbed while disk usage stays bounded.
	s.pruneOldLocked(filepath.Join(s.WorkerDir, "artifacts", kind.dir, arch), filepath.Base(filepath.Dir(dst)), 2)
	return dst, nil
}

func (s *ArtifactStore) targetPath(kind artifactKind, arch, sha string) string {
	return filepath.Join(s.WorkerDir, "artifacts", kind.dir, arch, sha[:16], kind.filename)
}

func (s *ArtifactStore) activeKernelMarker(arch string) string {
	return filepath.Join(s.WorkerDir, "artifacts", artifactKernel.dir, arch, "active-path")
}

// ActiveKernel returns the last activated managed kernel path for arch if it
// still exists on disk, or "". Used at startup when the controller pins a new
// cladefs release whose kernel must wait for `hotbed system upgrade` (board 15023).
func (s *ArtifactStore) ActiveKernel(arch string) string {
	if s == nil || s.WorkerDir == "" || arch == "" {
		return ""
	}
	b, err := os.ReadFile(s.activeKernelMarker(arch))
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(b))
	if p == "" {
		return ""
	}
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// SaveActiveKernel persists path as the currently active managed kernel for arch.
func (s *ArtifactStore) SaveActiveKernel(arch, path string) error {
	return s.saveActiveMarker(s.activeKernelMarker(arch), path)
}

func (s *ArtifactStore) activeKindMarker(kind artifactKind, arch string) string {
	return filepath.Join(s.WorkerDir, "artifacts", kind.dir, arch, "active-path")
}

// ActivePath returns the last activated managed artifact path for kind/arch if
// it still exists on disk, or "".
func (s *ArtifactStore) ActivePath(kind artifactKind, arch string) string {
	if s == nil || s.WorkerDir == "" || arch == "" {
		return ""
	}
	b, err := os.ReadFile(s.activeKindMarker(kind, arch))
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(b))
	if p == "" {
		return ""
	}
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

var (
	artifactFalsimOverride       = artifactKind{dir: "falsim-overrides", filename: "falsim", mode: 0o755}
	artifactFalsimKernelOverride = artifactKind{dir: "falsim-kernel-overrides", filename: "vmlinux", mode: 0o644}
	artifactFalsimInitrdOverride = artifactKind{dir: "falsim-initrd-overrides", filename: "initrd", mode: 0o644}
)

// EnsureFalsimOverride stages a per-run falsim binary override in an isolated
// directory so overrides never prune or evict the active managed binary.
func (s *ArtifactStore) EnsureFalsimOverride(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactFalsimOverride, arch, art)
}

func (s *ArtifactStore) EnsureFalsimKernelOverride(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactFalsimKernelOverride, arch, art)
}

func (s *ArtifactStore) EnsureFalsimInitrdOverride(ctx context.Context, arch string, art *pb.ManagedArtifact) (string, error) {
	return s.Ensure(ctx, artifactFalsimInitrdOverride, arch, art)
}

// FalsimActiveBundle persists the three managed L0 Falsim paths and version as
// one atomic JSON document so restarts never mix components across releases.
type FalsimActiveBundle struct {
	Bin     string `json:"bin"`
	Kernel  string `json:"kernel"`
	Initrd  string `json:"initrd"`
	Version string `json:"version"`
}

func (s *ArtifactStore) falsimBundlePath(arch string) string {
	return filepath.Join(s.WorkerDir, "artifacts", "falsim-active-"+arch+".json")
}

// LoadActiveFalsimBundle loads the atomically persisted managed L0 Falsim set
// for arch, returning zero if missing or if any of its three files is gone.
func (s *ArtifactStore) LoadActiveFalsimBundle(arch string) FalsimActiveBundle {
	if s == nil || s.WorkerDir == "" || arch == "" {
		return FalsimActiveBundle{}
	}
	raw, err := os.ReadFile(s.falsimBundlePath(arch))
	if err != nil {
		return FalsimActiveBundle{}
	}
	var b FalsimActiveBundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return FalsimActiveBundle{}
	}
	if b.Bin == "" || b.Kernel == "" || b.Initrd == "" {
		return FalsimActiveBundle{}
	}
	for _, p := range []string{b.Bin, b.Kernel, b.Initrd} {
		if _, err := os.Stat(p); err != nil {
			return FalsimActiveBundle{}
		}
	}
	return b
}

// SaveActiveFalsimBundle writes all three managed L0 Falsim paths atomically.
func (s *ArtifactStore) SaveActiveFalsimBundle(arch string, b FalsimActiveBundle) error {
	if s == nil || s.WorkerDir == "" || arch == "" {
		return nil
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return s.saveActiveMarker(s.falsimBundlePath(arch), string(data))
}

// ClearActiveFalsimBundle removes the persisted managed L0 Falsim manifest.
func (s *ArtifactStore) ClearActiveFalsimBundle(arch string) error {
	if s == nil || s.WorkerDir == "" || arch == "" {
		return nil
	}
	err := os.Remove(s.falsimBundlePath(arch))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ClearActivePath removes the persisted active-path marker for kind/arch.
func (s *ArtifactStore) ClearActivePath(kind artifactKind, arch string) error {
	if s == nil || s.WorkerDir == "" || arch == "" {
		return nil
	}
	err := os.Remove(s.activeKindMarker(kind, arch))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// SaveActivePath persists path as the currently active managed artifact for kind/arch.
func (s *ArtifactStore) SaveActivePath(kind artifactKind, arch, path string) error {
	if s == nil || s.WorkerDir == "" || arch == "" || path == "" {
		return nil
	}
	return s.saveActiveMarker(s.activeKindMarker(kind, arch), path)
}

func (s *ArtifactStore) saveActiveMarker(dst, path string) error {
	if s == nil || s.WorkerDir == "" || dst == "" || path == "" {
		return nil
	}
	if raw, err := os.ReadFile(dst); err == nil && strings.TrimSpace(string(raw)) == path {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".active-path.tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.WriteString(path + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

func (s *ArtifactStore) resolveSource(art *pb.ManagedArtifact) (string, *http.Client, error) {
	if raw := strings.TrimSpace(art.GetUrl()); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return "", nil, fmt.Errorf("invalid url %q", raw)
		}
		c := s.DownloadClient
		if c == nil {
			c = &http.Client{Timeout: 10 * time.Minute}
		}
		return raw, c, nil
	}
	if p := strings.TrimSpace(art.GetPath()); p != "" {
		if s.ControllerURL == "" {
			return "", nil, fmt.Errorf("artifact path %q has no controller URL", p)
		}
		c := s.AuthClient
		if c == nil {
			c = s.DownloadClient
		}
		if c == nil {
			c = &http.Client{Timeout: 10 * time.Minute}
		}
		return strings.TrimRight(s.ControllerURL, "/") + p, c, nil
	}
	return "", nil, fmt.Errorf("artifact has neither url nor path")
}

func (s *ArtifactStore) protectedDirsLocked(archDir string) map[string]bool {
	out := map[string]bool{}
	if raw, err := os.ReadFile(filepath.Join(archDir, "active-path")); err == nil {
		if p := strings.TrimSpace(string(raw)); p != "" {
			out[filepath.Base(filepath.Dir(p))] = true
		}
	}
	arch := filepath.Base(archDir)
	if b := s.LoadActiveFalsimBundle(arch); b.Bin != "" {
		for _, p := range []string{b.Bin, b.Kernel, b.Initrd} {
			if filepath.Dir(filepath.Dir(p)) == archDir {
				out[filepath.Base(filepath.Dir(p))] = true
			}
		}
	}
	return out
}

func (s *ArtifactStore) pruneOldLocked(archDir, keepDir string, keepCount int) {
	ents, err := os.ReadDir(archDir)
	if err != nil || len(ents) <= keepCount {
		return
	}
	protected := s.protectedDirsLocked(archDir)
	protected[keepDir] = true
	type entry struct {
		name  string
		mtime time.Time
	}
	var dirs []entry
	for _, ent := range ents {
		if !ent.IsDir() || protected[ent.Name()] {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, entry{name: ent.Name(), mtime: info.ModTime()})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mtime.After(dirs[j].mtime) })
	// Keep (keepCount - 1) older unprotected dirs alongside protected/active dirs.
	for i := max(keepCount-1, 0); i < len(dirs); i++ {
		_ = os.RemoveAll(filepath.Join(archDir, dirs[i].name))
	}
}

type fileSHA256Entry struct {
	size    int64
	modNano int64
	dev     uint64
	ino     uint64
	sum     string
}

var (
	fileSHA256Mu    sync.Mutex
	fileSHA256Cache = map[string]fileSHA256Entry{}
	// test hook invoked whenever fileMatchesSHA256 hashes a file from disk.
	onFileSHA256Computed func(path string)
)

func fileStatKey(st os.FileInfo) (size, modNano int64, dev, ino uint64, ok bool) {
	if st == nil || st.IsDir() {
		return 0, 0, 0, 0, false
	}
	if raw, has := st.Sys().(*syscall.Stat_t); has {
		dev, ino = uint64(raw.Dev), uint64(raw.Ino)
	}
	return st.Size(), st.ModTime().UnixNano(), dev, ino, true
}

// fileMatchesSHA256 reports whether path's SHA-256 digest equals want, caching
// digests by (path, size, mtime, dev, ino) so periodic heartbeat reconciliation
// (ConfigSyncer.Reconcile) does not re-read and hash ~150+ MB of unchanged
// binaries from disk every 15 seconds.
func fileMatchesSHA256(path, want string) (bool, error) {
	want = strings.ToLower(strings.TrimSpace(want))
	st, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if size, modNano, dev, ino, ok := fileStatKey(st); ok {
		fileSHA256Mu.Lock()
		if cached, hit := fileSHA256Cache[path]; hit &&
			cached.size == size && cached.modNano == modNano &&
			cached.dev == dev && cached.ino == ino {
			fileSHA256Mu.Unlock()
			return cached.sum == want, nil
		}
		fileSHA256Mu.Unlock()
	}

	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fst, err := f.Stat()
	if err != nil {
		return false, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if onFileSHA256Computed != nil {
		onFileSHA256Computed(path)
	}
	if size, modNano, dev, ino, ok := fileStatKey(fst); ok {
		fileSHA256Mu.Lock()
		if len(fileSHA256Cache) >= 256 {
			clear(fileSHA256Cache)
		}
		fileSHA256Cache[path] = fileSHA256Entry{
			size:    size,
			modNano: modNano,
			dev:     dev,
			ino:     ino,
			sum:     sum,
		}
		fileSHA256Mu.Unlock()
	}
	return sum == want, nil
}

// SyncFileAtomically copies src to dst atomically if dst is missing or has a
// different SHA-256.
func SyncFileAtomically(src, dst, wantSHA string, mode os.FileMode) error {
	return syncFileAtomically(src, dst, wantSHA, mode)
}

// syncFileAtomically copies src to dst atomically if dst is missing or has a
// different SHA-256. Used to keep default system paths like /usr/local/bin/hotbed-guestd
// aligned with the managed artifact cache.
func syncFileAtomically(src, dst, wantSHA string, mode os.FileMode) error {
	if ok, _ := fileMatchesSHA256(dst, wantSHA); ok {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

// ensureDirTraversable adds o+x/g+x (0111) to dir without granting read/list
// permissions, so non-root Firecracker VMUser can traverse workerDir to reach
// world-readable subdirectories like vms/ and artifacts/.
func ensureDirTraversable(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	perm := info.Mode().Perm()
	want := perm | 0o111
	if want == perm {
		return nil
	}
	return os.Chmod(dir, want)
}
