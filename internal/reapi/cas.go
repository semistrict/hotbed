package reapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// EmptyDigest is the canonical SHA-256 digest of a zero-byte blob.
var EmptyDigest = &re.Digest{Hash: emptySHA256Hex, SizeBytes: 0}

// CASConfig configures a two-tier (local NVMe L1 + optional R2 L2) CAS and
// Action Cache store.
type CASConfig struct {
	Dir                string
	Remote             ObjectStore
	RemotePrefix       string
	MaxLocalCacheBytes uint64
}

// CAS provides two-tier content-addressable blob storage and action caching.
type CAS struct {
	dir          string
	casDir       string
	acDir        string
	tmpDir       string
	remote       ObjectStore
	remotePrefix string
	maxBytes     uint64

	dlGroup   singleflight.Group
	ulGroup   singleflight.Group
	execGroup singleflight.Group

	remoteMu    sync.RWMutex
	remoteKnown map[string]struct{}

	evictMu     sync.Mutex
	lastEvictAt time.Time

	localBytes      atomic.Int64
	casHitsLocal    atomic.Uint64
	casHitsR2       atomic.Uint64
	casMisses       atomic.Uint64
	casUploads      atomic.Uint64
	casBytesDown    atomic.Uint64
	casBytesUp      atomic.Uint64
	acHits          atomic.Uint64
	acMisses        atomic.Uint64
	actionsExecuted atomic.Uint64
	actionsFailed   atomic.Uint64
}

// NewCAS initializes a CAS rooted at cfg.Dir (creating subdirectories if
// needed) and scans any existing L1 blobs to seed occupancy accounting.
func NewCAS(cfg CASConfig) (*CAS, error) {
	if cfg.Dir == "" {
		return nil, errors.New("reapi cas: Dir is required")
	}
	casDir := filepath.Join(cfg.Dir, "cas", "sha256")
	acDir := filepath.Join(cfg.Dir, "ac")
	tmpDir := filepath.Join(cfg.Dir, "tmp")
	// Write-through invariant migration: earlier builds committed uploaded blobs
	// to L1 before R2 Put completed, which could leave L1-only ghost blobs after
	// a canceled upload (breaking cross-node FindMissingBlobs consistency).
	// When backed by R2, wipe any pre-writethrough L1 once and drop a marker.
	wtMarker := filepath.Join(cfg.Dir, "cas", ".writethrough")
	if cfg.Remote != nil {
		if _, err := os.Stat(wtMarker); errors.Is(err, os.ErrNotExist) {
			_ = os.RemoveAll(casDir)
			_ = os.RemoveAll(acDir)
		}
	}
	for _, d := range []string{casDir, acDir, tmpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("reapi cas: mkdir %s: %w", d, err)
		}
	}
	if cfg.Remote != nil {
		_ = os.WriteFile(wtMarker, []byte("v1\n"), 0o644)
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.RemotePrefix), "/")
	if prefix == "" {
		prefix = DefaultR2Prefix
	}
	maxBytes := cfg.MaxLocalCacheBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxLocalCacheBytes
	}
	c := &CAS{
		dir:          cfg.Dir,
		casDir:       casDir,
		acDir:        acDir,
		tmpDir:       tmpDir,
		remote:       cfg.Remote,
		remotePrefix: prefix,
		maxBytes:     maxBytes,
		remoteKnown:  make(map[string]struct{}, 4096),
	}
	c.scanLocalUsage()
	return c, nil
}

// RecordActionOutcome increments worker action execution counters.
func (c *CAS) RecordActionOutcome(failed bool) {
	c.actionsExecuted.Add(1)
	if failed {
		c.actionsFailed.Add(1)
	}
}

// MetricsSnapshot returns cumulative CAS/AC/execution counters for heartbeats
// and CLI/Cockpit visibility.
func (c *CAS) MetricsSnapshot() *pb.REAPIMetrics {
	local := c.localBytes.Load()
	if local < 0 {
		local = 0
	}
	return &pb.REAPIMetrics{
		ActionsExecuted:         c.actionsExecuted.Load(),
		ActionsFailed:           c.actionsFailed.Load(),
		AcHits:                  c.acHits.Load(),
		AcMisses:                c.acMisses.Load(),
		CasHitsLocal:            c.casHitsLocal.Load(),
		CasHitsR2:               c.casHitsR2.Load(),
		CasMisses:               c.casMisses.Load(),
		CasUploads:              c.casUploads.Load(),
		CasBytesDown:            c.casBytesDown.Load(),
		CasBytesUp:              c.casBytesUp.Load(),
		LocalCacheBytes:         uint64(local),
		LocalCacheCapacityBytes: c.maxBytes,
	}
}

// ValidateDigest verifies that d is a well-formed SHA-256 REAPI digest.
func ValidateDigest(d *re.Digest) error {
	if d == nil {
		return errors.New("nil digest")
	}
	if d.SizeBytes < 0 {
		return fmt.Errorf("negative digest size %d", d.SizeBytes)
	}
	if len(d.Hash) != 64 {
		return fmt.Errorf("invalid sha256 digest length %d", len(d.Hash))
	}
	for i := 0; i < 64; i++ {
		ch := d.Hash[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return fmt.Errorf("invalid sha256 hex char %q in digest", ch)
		}
	}
	if d.SizeBytes == 0 && d.Hash != emptySHA256Hex {
		return fmt.Errorf("zero-size digest has wrong sha256 %s", d.Hash)
	}
	return nil
}

// IsEmptyDigest reports whether d is the canonical empty SHA-256 digest.
func IsEmptyDigest(d *re.Digest) bool {
	return d != nil && d.SizeBytes == 0 && d.Hash == emptySHA256Hex
}

// DigestBytes computes the REAPI SHA-256 digest for data.
func DigestBytes(data []byte) *re.Digest {
	sum := sha256.Sum256(data)
	return &re.Digest{
		Hash:      hex.EncodeToString(sum[:]),
		SizeBytes: int64(len(data)),
	}
}

func (c *CAS) localBlobPath(d *re.Digest) string {
	return filepath.Join(c.casDir, d.Hash[:2], fmt.Sprintf("%s-%d", d.Hash, d.SizeBytes))
}

func (c *CAS) localExecBlobPath(d *re.Digest) string {
	return c.localBlobPath(d) + ".x"
}

func (c *CAS) remoteBlobKey(d *re.Digest) string {
	return fmt.Sprintf("%s/cas/sha256/%s/%s-%d", c.remotePrefix, d.Hash[:2], d.Hash, d.SizeBytes)
}

func sanitizeInstanceName(instance string) string {
	s := strings.TrimSpace(instance)
	if s == "" {
		return "default"
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "default"
	}
	return out
}

func (c *CAS) localACPath(instance string, d *re.Digest) string {
	return filepath.Join(c.acDir, sanitizeInstanceName(instance), "sha256", d.Hash[:2], fmt.Sprintf("%s-%d", d.Hash, d.SizeBytes))
}

func (c *CAS) remoteACKey(instance string, d *re.Digest) string {
	return fmt.Sprintf("%s/ac/%s/sha256/%s/%s-%d", c.remotePrefix, sanitizeInstanceName(instance), d.Hash[:2], d.Hash, d.SizeBytes)
}

func (c *CAS) scanLocalUsage() {
	var total int64
	_ = filepath.WalkDir(c.casDir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		}
		return nil
	})
	c.localBytes.Store(total)
}

func (c *CAS) touchFile(p string) {
	now := time.Now()
	_ = os.Chtimes(p, now, now)
}

const (
	maxRemoteKnownEntries  = 250_000
	sharedTransferTimeout  = 3 * time.Minute
)

func digestKey(d *re.Digest) string {
	return fmt.Sprintf("%s-%d", d.Hash, d.SizeBytes)
}

func (c *CAS) isRemoteKnown(d *re.Digest) bool {
	c.remoteMu.RLock()
	_, ok := c.remoteKnown[digestKey(d)]
	c.remoteMu.RUnlock()
	return ok
}

func (c *CAS) markRemoteKnown(d *re.Digest) {
	key := digestKey(d)
	c.remoteMu.Lock()
	if len(c.remoteKnown) >= maxRemoteKnownEntries {
		clear(c.remoteKnown)
	}
	c.remoteKnown[key] = struct{}{}
	c.remoteMu.Unlock()
}

// ExistsLocal checks if d is present in the local NVMe L1 cache.
func (c *CAS) ExistsLocal(d *re.Digest) bool {
	if IsEmptyDigest(d) {
		return true
	}
	st, err := os.Stat(c.localBlobPath(d))
	return err == nil && !st.IsDir() && st.Size() == d.SizeBytes
}

// FindMissing returns the subset of digests not present in L1 or R2.
func (c *CAS) FindMissing(ctx context.Context, digests []*re.Digest) ([]*re.Digest, error) {
	if len(digests) == 0 {
		return nil, nil
	}
	var checkRemote []*re.Digest
	seen := make(map[string]struct{}, len(digests))
	for _, d := range digests {
		if err := ValidateDigest(d); err != nil {
			return nil, err
		}
		if IsEmptyDigest(d) {
			continue
		}
		key := fmt.Sprintf("%s/%d", d.Hash, d.SizeBytes)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if c.ExistsLocal(d) {
			c.casHitsLocal.Add(1)
			continue
		}
		checkRemote = append(checkRemote, d)
	}
	if len(checkRemote) == 0 {
		return nil, nil
	}
	if c.remote == nil {
		c.casMisses.Add(uint64(len(checkRemote)))
		return checkRemote, nil
	}

	const maxHeadConcurrency = 128
	sem := make(chan struct{}, maxHeadConcurrency)
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		missing []*re.Digest
		first   error
	)
	for _, d := range checkRemote {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(dig *re.Digest) {
			defer wg.Done()
			defer func() { <-sem }()
			_, ok, err := c.remote.Head(ctx, c.remoteBlobKey(dig))
			if err == nil && ok {
				c.markRemoteKnown(dig)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if first == nil {
					first = err
				}
				return
			}
			if ok {
				c.casHitsR2.Add(1)
			} else {
				c.casMisses.Add(1)
				missing = append(missing, dig)
			}
		}(d)
	}
	wg.Wait()
	if first != nil {
		return nil, first
	}
	return missing, nil
}

// EnsureLocal makes sure d exists on local disk (pulling from R2 via
// singleflight if needed) and returns its local path.
func (c *CAS) EnsureLocal(ctx context.Context, d *re.Digest) (string, error) {
	if err := ValidateDigest(d); err != nil {
		return "", err
	}
	if IsEmptyDigest(d) {
		return "", nil
	}
	p := c.localBlobPath(d)
	if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() == d.SizeBytes {
		c.casHitsLocal.Add(1)
		c.touchFile(p)
		return p, nil
	}
	if c.remote == nil {
		c.casMisses.Add(1)
		return "", ErrNotFound
	}

	sfKey := digestKey(d)
	resCh := c.dlGroup.DoChan(sfKey, func() (any, error) {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() == d.SizeBytes {
			return p, nil
		}
		// Detach cancellation so one canceled caller never aborts a shared
		// singleflight download for concurrent actions waiting on the same blob.
		dlCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedTransferTimeout)
		defer cancel()

		rc, _, err := c.remote.Get(dlCtx, c.remoteBlobKey(d))
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				c.casMisses.Add(1)
			}
			return "", err
		}
		defer rc.Close()

		written, err := c.commitStreamLocal(d, rc)
		if err != nil {
			return "", err
		}
		c.markRemoteKnown(d)
		c.casHitsR2.Add(1)
		c.casBytesDown.Add(uint64(written))
		return p, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-resCh:
		if r.Err != nil {
			return "", r.Err
		}
		return r.Val.(string), nil
	}
}

// Open returns a ReadCloser over the blob bytes for d.
func (c *CAS) Open(ctx context.Context, d *re.Digest) (io.ReadCloser, error) {
	if err := ValidateDigest(d); err != nil {
		return nil, err
	}
	if IsEmptyDigest(d) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	p, err := c.EnsureLocal(ctx, d)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

// GetBytes reads the complete blob for d into memory (use Open for large blobs).
func (c *CAS) GetBytes(ctx context.Context, d *re.Digest) ([]byte, error) {
	if err := ValidateDigest(d); err != nil {
		return nil, err
	}
	if IsEmptyDigest(d) {
		return nil, nil
	}
	p, err := c.EnsureLocal(ctx, d)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

// LinkInput materializes digest d at dstPath with executable or read-only mode,
// hardlinking from L1 CAS when on the same filesystem so repeated builds across
// thousands of actions avoid copying toolchains and headers.
func (c *CAS) LinkInput(ctx context.Context, d *re.Digest, dstPath string, executable bool) error {
	if err := ValidateDigest(d); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	if IsEmptyDigest(d) {
		mode := os.FileMode(0o444)
		if executable {
			mode = 0o555
		}
		return os.WriteFile(dstPath, nil, mode)
	}
	srcPath, err := c.EnsureLocal(ctx, d)
	if err != nil {
		return err
	}
	if executable {
		execPath, err := c.ensureExecTwin(d, srcPath)
		if err != nil {
			return err
		}
		srcPath = execPath
	}
	if err := os.Link(srcPath, dstPath); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) && !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EMLINK) {
		return err
	}
	mode := os.FileMode(0o444)
	if executable {
		mode = 0o555
	}
	return copyFileMode(srcPath, dstPath, mode)
}

func (c *CAS) ensureExecTwin(d *re.Digest, srcPath string) (string, error) {
	execPath := c.localExecBlobPath(d)
	if st, err := os.Stat(execPath); err == nil && !st.IsDir() && st.Size() == d.SizeBytes {
		return execPath, nil
	}
	sfKey := fmt.Sprintf("%s-%d", d.Hash, d.SizeBytes)
	v, err, _ := c.execGroup.Do(sfKey, func() (any, error) {
		if st, err := os.Stat(execPath); err == nil && !st.IsDir() && st.Size() == d.SizeBytes {
			return execPath, nil
		}
		tmp, err := os.CreateTemp(c.tmpDir, "exec-*")
		if err != nil {
			return "", err
		}
		tmpName := tmp.Name()
		defer func() { _ = os.Remove(tmpName) }()
		src, err := os.Open(srcPath)
		if err != nil {
			_ = tmp.Close()
			return "", err
		}
		_, copyErr := io.Copy(tmp, src)
		_ = src.Close()
		if copyErr != nil {
			_ = tmp.Close()
			return "", copyErr
		}
		if err := tmp.Chmod(0o555); err != nil {
			_ = tmp.Close()
			return "", err
		}
		if err := tmp.Close(); err != nil {
			return "", err
		}
		created, err := commitImmutableFile(tmpName, execPath)
		if err != nil {
			return "", err
		}
		if created {
			c.localBytes.Add(d.SizeBytes)
		}
		return execPath, nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

// commitImmutableFile publishes a fully written, read-only temp file at dstPath
// without ever unlinking an already-committed immutable inode at dstPath.
// Using link(2) instead of rename(2) guarantees that concurrent hardlink
// callers (LinkInput) can never observe Linux VFS ENOENT (i_nlink == 0) while
// another goroutine commits the identical content-addressed blob.
func commitImmutableFile(tmpPath, dstPath string) (created bool, err error) {
	if err := os.Link(tmpPath, dstPath); err == nil {
		return true, nil
	} else if errors.Is(err, os.ErrExist) {
		return false, nil
	} else if !errors.Is(err, syscall.EXDEV) && !errors.Is(err, syscall.EPERM) {
		return false, err
	}
	// Fallback only on filesystems that disallow hardlinks (never hit on local NVMe).
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return false, err
	}
	return true, nil
}

// PutBytes verifies and stores data under d (or computes d if nil) in L1 + R2.
func (c *CAS) PutBytes(ctx context.Context, d *re.Digest, data []byte) (*re.Digest, error) {
	actual := DigestBytes(data)
	if d != nil {
		if err := ValidateDigest(d); err != nil {
			return nil, err
		}
		if d.Hash != actual.Hash || d.SizeBytes != actual.SizeBytes {
			return nil, fmt.Errorf("digest mismatch: expected %s/%d, got %s/%d", d.Hash, d.SizeBytes, actual.Hash, actual.SizeBytes)
		}
	}
	if IsEmptyDigest(actual) {
		return EmptyDigest, nil
	}
	if err := c.PutReader(ctx, actual, bytes.NewReader(data)); err != nil {
		return nil, err
	}
	return actual, nil
}

// PutReader streams r, verifies its SHA-256 and size match d, uploads to R2
// first (write-through), and only then publishes the immutable blob to L1.
// Because L1 is strictly a write-through cache of R2, ExistsLocal(d) guarantees
// the blob is already durably readable from R2 by every other worker in the fleet.
func (c *CAS) PutReader(ctx context.Context, d *re.Digest, r io.Reader) error {
	if err := ValidateDigest(d); err != nil {
		return err
	}
	if IsEmptyDigest(d) {
		// Drain to verify empty.
		n, err := io.Copy(io.Discard, io.LimitReader(r, 1))
		if err != nil {
			return err
		}
		if n != 0 {
			return fmt.Errorf("digest mismatch: expected empty blob, got non-empty stream")
		}
		return nil
	}

	if c.ExistsLocal(d) {
		// Still verify the incoming stream matches d.
		h := sha256.New()
		n, err := io.Copy(h, r)
		if err != nil {
			return err
		}
		got := hex.EncodeToString(h.Sum(nil))
		if n != d.SizeBytes || got != d.Hash {
			return fmt.Errorf("digest mismatch: expected %s/%d, got %s/%d", d.Hash, d.SizeBytes, got, n)
		}
		c.touchFile(c.localBlobPath(d))
		if c.remote != nil {
			c.markRemoteKnown(d)
		}
		return nil
	}

	tmpName, n, err := c.stageStreamTemp(d, r)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmpName) }()

	// Write-through: upload to R2 BEFORE publishing to L1 so concurrent
	// FindMissingBlobs or worker restarts can never observe an L1-only blob
	// that other fleet workers cannot fetch from R2.
	if c.remote != nil {
		if err := c.uploadFileToRemote(ctx, d, tmpName); err != nil {
			return err
		}
	}

	p := c.localBlobPath(d)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	created, err := commitImmutableFile(tmpName, p)
	if err != nil {
		return err
	}
	if created {
		c.localBytes.Add(n)
	}
	c.maybeEvictAsync()
	return nil
}

// PutFile computes the digest of srcPath, commits it to L1, and uploads to R2.
func (c *CAS) PutFile(ctx context.Context, srcPath string) (*re.Digest, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return nil, err
	}
	d := &re.Digest{
		Hash:      hex.EncodeToString(h.Sum(nil)),
		SizeBytes: n,
	}
	if IsEmptyDigest(d) {
		return EmptyDigest, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if err := c.PutReader(ctx, d, f); err != nil {
		return nil, err
	}
	return d, nil
}

func (c *CAS) stageStreamTemp(d *re.Digest, r io.Reader) (string, int64, error) {
	tmp, err := os.CreateTemp(c.tmpDir, "blob-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if err != nil {
		cleanup()
		return "", 0, err
	}
	gotHash := hex.EncodeToString(h.Sum(nil))
	if n != d.SizeBytes || gotHash != d.Hash {
		cleanup()
		return "", 0, fmt.Errorf("digest mismatch: expected %s/%d, got %s/%d", d.Hash, d.SizeBytes, gotHash, n)
	}
	if err := tmp.Chmod(0o444); err != nil {
		cleanup()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", 0, err
	}
	return tmpName, n, nil
}

func (c *CAS) commitStreamLocal(d *re.Digest, r io.Reader) (int64, error) {
	tmpName, n, err := c.stageStreamTemp(d, r)
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(tmpName) }()

	p := c.localBlobPath(d)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return 0, err
	}
	created, err := commitImmutableFile(tmpName, p)
	if err != nil {
		return 0, err
	}
	if created {
		c.localBytes.Add(n)
	}
	return n, nil
}

func (c *CAS) uploadFileToRemote(ctx context.Context, d *re.Digest, srcPath string) error {
	if c.isRemoteKnown(d) {
		return nil
	}
	// Open srcPath before entering singleflight so the fd stays valid even if
	// this caller cancels and unlinks its temp file while sibling callers wait
	// on the detached singleflight upload.
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	sfKey := digestKey(d)
	resCh := c.ulGroup.DoChan(sfKey, func() (any, error) {
		if c.isRemoteKnown(d) {
			return nil, nil
		}
		ulCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedTransferTimeout)
		defer cancel()

		key := c.remoteBlobKey(d)
		// Fast-path: check if already in R2 before uploading large blobs (>256 KiB).
		if d.SizeBytes > 256*1024 {
			if _, ok, err := c.remote.Head(ulCtx, key); err == nil && ok {
				c.markRemoteKnown(d)
				return nil, nil
			}
		}
		if err := c.remote.Put(ulCtx, key, f, d.SizeBytes); err != nil {
			return nil, err
		}
		c.markRemoteKnown(d)
		c.casUploads.Add(1)
		c.casBytesUp.Add(uint64(d.SizeBytes))
		return nil, nil
	})
	done := make(chan error, 1)
	go func() {
		r := <-resCh
		_ = f.Close()
		done <- r.Err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// GetActionResult fetches a cached ActionResult for (instance, actionDigest)
// from L1 or R2. Returns ErrNotFound on cache miss.
func (c *CAS) GetActionResult(ctx context.Context, instance string, actionDigest *re.Digest) (*re.ActionResult, error) {
	if err := ValidateDigest(actionDigest); err != nil {
		return nil, err
	}
	localPath := c.localACPath(instance, actionDigest)
	if raw, err := os.ReadFile(localPath); err == nil {
		var ar re.ActionResult
		if err := proto.Unmarshal(raw, &ar); err == nil {
			c.acHits.Add(1)
			c.touchFile(localPath)
			return &ar, nil
		}
	}
	if c.remote == nil {
		c.acMisses.Add(1)
		return nil, ErrNotFound
	}
	rc, _, err := c.remote.Get(ctx, c.remoteACKey(instance, actionDigest))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			c.acMisses.Add(1)
		}
		return nil, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	var ar re.ActionResult
	if err := proto.Unmarshal(raw, &ar); err != nil {
		c.acMisses.Add(1)
		return nil, ErrNotFound
	}
	_ = c.writeLocalAC(localPath, raw)
	c.acHits.Add(1)
	return &ar, nil
}

// PutActionResult stores res in R2 first (write-through) and then in L1 Action Cache.
func (c *CAS) PutActionResult(ctx context.Context, instance string, actionDigest *re.Digest, res *re.ActionResult) error {
	if err := ValidateDigest(actionDigest); err != nil {
		return err
	}
	if res == nil {
		return errors.New("nil ActionResult")
	}
	raw, err := proto.Marshal(res)
	if err != nil {
		return err
	}
	if c.remote != nil {
		if err := c.remote.Put(ctx, c.remoteACKey(instance, actionDigest), bytes.NewReader(raw), int64(len(raw))); err != nil {
			return err
		}
	}
	localPath := c.localACPath(instance, actionDigest)
	if err := c.writeLocalAC(localPath, raw); err != nil {
		return err
	}
	return nil
}

func (c *CAS) writeLocalAC(dstPath string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.tmpDir, "ac-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, dstPath)
}

func (c *CAS) maybeEvictAsync() {
	if uint64(max(0, c.localBytes.Load())) <= c.maxBytes {
		return
	}
	go c.EvictNow()
}

// EvictNow trims the L1 CAS cache to 85% of MaxLocalCacheBytes by oldest mtime.
func (c *CAS) EvictNow() {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()
	if time.Since(c.lastEvictAt) < 10*time.Second && uint64(max(0, c.localBytes.Load())) <= c.maxBytes {
		return
	}
	c.lastEvictAt = time.Now()

	type entry struct {
		path  string
		size  int64
		mtime time.Time
	}
	var entries []entry
	var total int64
	_ = filepath.WalkDir(c.casDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		total += info.Size()
		entries = append(entries, entry{path: p, size: info.Size(), mtime: info.ModTime()})
		return nil
	})
	c.localBytes.Store(total)
	if uint64(total) <= c.maxBytes {
		return
	}
	target := int64(float64(c.maxBytes) * 0.85)
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].mtime.Before(entries[j].mtime)
	})
	for _, e := range entries {
		if total <= target {
			break
		}
		if err := os.Remove(e.path); err == nil {
			total -= e.size
		}
	}
	c.localBytes.Store(max(0, total))
}

func copyFileMode(srcPath, dstPath string, mode os.FileMode) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := dst.Chmod(mode); err != nil {
		_ = dst.Close()
		_ = os.Remove(dstPath)
		return err
	}
	return dst.Close()
}
