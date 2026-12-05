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
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// EmptyDigest is the canonical SHA-256 digest of a zero-byte blob.
var EmptyDigest = &re.Digest{Hash: emptySHA256Hex, SizeBytes: 0}

// ErrInvalidDigest marks malformed digests or content/digest mismatches so
// gRPC handlers return InvalidArgument only for client-side digest errors and
// preserve retryable codes (DeadlineExceeded, Unavailable, Internal) for
// backend failures.
var ErrInvalidDigest = errors.New("invalid digest")

// CASConfig configures a two-tier (local NVMe L1 + optional cladefsd Packed CAS
// and/or direct R2 L2) CAS and Action Cache store.
type CASConfig struct {
	Dir                string
	Remote             ObjectStore
	RemotePrefix       string
	MaxLocalCacheBytes uint64
	// PackedCASProvider optionally returns the live cladefsd cladefs.cas.v1
	// client for packed blob & post-pack-durable Action Cache operations.
	// Blobs <= 48 MiB route through PackedCAS when available; larger blobs and
	// hosts without [cas] enabled fall back cleanly to Remote.
	PackedCASProvider func() PackedCAS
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

	packedProvider  func() PackedCAS
	packedMu        sync.Mutex
	packedReady     PackedCAS // probed and confirmed serving cladefs.cas.v1
	packedUnavail   PackedCAS // probed/observed Unimplemented on this daemon
	packedUnavailAt time.Time
	packedWarned    bool
	packedRetryTTL  time.Duration // default 30s; re-probe Unimplemented even if client pointer unchanged

	dlGroup   singleflight.Group
	ulGroup   singleflight.Group
	execGroup singleflight.Group

	// now is the clock behind touch throttling and remoteKnown expiry (tests fake it).
	now func() time.Time

	remoteMu    sync.RWMutex
	remoteKnown map[string]time.Time // digestKey -> when R2 was last seen holding it

	// touchMu/touched throttle L1 mtime refreshes (see touchFile).
	touchMu sync.Mutex
	touched map[string]time.Time

	// acMu/acRemote dedupe Action Cache writes to R2 (see PutActionResult).
	acMu     sync.Mutex
	acRemote map[string]acSighting // remote AC key -> the bytes R2 was last seen holding

	dirs *dirCache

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
		dir:            cfg.Dir,
		casDir:         casDir,
		acDir:          acDir,
		tmpDir:         tmpDir,
		remote:         cfg.Remote,
		remotePrefix:   prefix,
		maxBytes:       maxBytes,
		packedProvider: cfg.PackedCASProvider,
		packedRetryTTL: 30 * time.Second,
		now:            time.Now,
		remoteKnown:    make(map[string]time.Time, 4096),
		touched:        make(map[string]time.Time, 4096),
		acRemote:       make(map[string]acSighting, 1024),
		dirs:           newDirCache(defaultDirCacheBytes),
	}
	c.scanLocalUsage()
	return c, nil
}

// livePackedCAS returns the active cladefsd PackedCAS client, probing
// cladefs.cas.v1 once per client instance so HasPackedCAS accurately reports
// whether [cas] is enabled from the very first heartbeat. Reconnecting to a new
// cladefsd client instance automatically re-probes so upgrading cladefsd
// activates Packed CAS without restarting the worker.
func (c *CAS) livePackedCAS() PackedCAS {
	if c.packedProvider == nil {
		return nil
	}
	p := c.packedProvider()
	if p == nil {
		return nil
	}
	c.packedMu.Lock()
	if c.packedReady != nil && c.packedReady == p {
		c.packedMu.Unlock()
		return p
	}
	if c.packedUnavail != nil && c.packedUnavail == p && c.now().Sub(c.packedUnavailAt) < c.packedRetryTTL {
		c.packedMu.Unlock()
		return nil
	}
	if c.packedUnavail != nil && c.packedUnavail != p {
		c.packedUnavail = nil
		c.packedUnavailAt = time.Time{}
		c.packedWarned = false
	}
	c.packedMu.Unlock()

	probeCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := p.FindMissingBlobs(probeCtx, nil)
	if err == nil {
		c.packedMu.Lock()
		changed := c.packedReady != p
		c.packedReady = p
		c.packedUnavail = nil
		c.packedUnavailAt = time.Time{}
		c.packedWarned = false
		c.packedMu.Unlock()
		if changed {
			// A new cladefsd incarnation (or newly activated [cas]) may not hold
			// blobs or AC entries written before the restart/switch; re-verify.
			c.remoteMu.Lock()
			clear(c.remoteKnown)
			c.remoteMu.Unlock()
			c.acMu.Lock()
			clear(c.acRemote)
			c.acMu.Unlock()
		}
		return p
	}
	if errors.Is(err, ErrPackedCASUnavailable) {
		c.markPackedUnavailable(p, err)
	}
	return nil
}

func (c *CAS) markPackedUnavailable(p PackedCAS, err error) {
	c.packedMu.Lock()
	if c.packedReady == p {
		c.packedReady = nil
	}
	c.packedUnavail = p
	c.packedUnavailAt = c.now()
	shouldLog := !c.packedWarned
	c.packedWarned = true
	c.packedMu.Unlock()
	if shouldLog {
		slog.Info("REAPI: cladefsd packed CAS unavailable, falling back to direct R2", "err", err)
	}
}

// HasPackedCAS reports whether cladefsd Packed CAS is currently active.
func (c *CAS) HasPackedCAS() bool {
	return c.livePackedCAS() != nil
}

// FlushPacked flushes any buffered open packs in cladefsd to R2 (no-op when
// Packed CAS is inactive).
func (c *CAS) FlushPacked(ctx context.Context) error {
	p := c.livePackedCAS()
	if p == nil {
		return nil
	}
	err := p.Flush(ctx)
	if errors.Is(err, ErrPackedCASUnavailable) {
		c.markPackedUnavailable(p, err)
		return nil
	}
	return err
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
		return fmt.Errorf("%w: nil digest", ErrInvalidDigest)
	}
	if d.SizeBytes < 0 {
		return fmt.Errorf("%w: negative digest size %d", ErrInvalidDigest, d.SizeBytes)
	}
	if len(d.Hash) != 64 {
		return fmt.Errorf("%w: invalid sha256 digest length %d", ErrInvalidDigest, len(d.Hash))
	}
	for i := 0; i < 64; i++ {
		ch := d.Hash[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return fmt.Errorf("%w: invalid sha256 hex char %q in digest", ErrInvalidDigest, ch)
		}
	}
	if d.SizeBytes == 0 && d.Hash != emptySHA256Hex {
		return fmt.Errorf("%w: zero-size digest has wrong sha256 %s", ErrInvalidDigest, d.Hash)
	}
	return nil
}

// casErrorCode classifies a CAS/storage error into the right gRPC status code.
// Only client-side validation/digest errors map to InvalidArgument; timeouts,
// cancellations, and backend errors stay retryable for REAPI clients like siso.
func casErrorCode(err error) codes.Code {
	if err == nil {
		return codes.OK
	}
	if errors.Is(err, ErrInvalidDigest) {
		return codes.InvalidArgument
	}
	if errors.Is(err, ErrNotFound) {
		return codes.NotFound
	}
	if errors.Is(err, context.Canceled) {
		return codes.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return codes.DeadlineExceeded
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.InvalidArgument, codes.Canceled, codes.DeadlineExceeded, codes.Unavailable, codes.ResourceExhausted, codes.FailedPrecondition, codes.DataLoss:
			return st.Code()
		}
	}
	return codes.Internal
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

// touchFile refreshes p's mtime, which EvictNow uses as its LRU clock, at most
// once per touchInterval per path. Touching on every L1 hit made 48 slots
// linking the same sysroot files serialize on utimensat(2) inode locks; LRU
// eviction only needs mtime accurate to well under the cache's turnover time.
func (c *CAS) touchFile(p string) {
	now := c.now()
	c.touchMu.Lock()
	last, ok := c.touched[p]
	if ok && now.Sub(last) < touchInterval {
		c.touchMu.Unlock()
		return
	}
	if !ok && len(c.touched) >= maxTouchedEntries {
		clear(c.touched)
	}
	c.touched[p] = now
	c.touchMu.Unlock()
	_ = os.Chtimes(p, now, now)
}

const (
	maxRemoteKnownEntries = 250_000
	maxTouchedEntries     = 250_000
	maxACRemoteEntries    = 250_000
	sharedTransferTimeout = 3 * time.Minute
	touchInterval         = 30 * time.Minute
	// remoteKnownTTL bounds how long a sighting of a blob in R2 is trusted:
	// the controller's R2 GC deletes objects older than DEFAULT_REAPI_TTL_DAYS
	// (cf-controller/src/reapi-gc.ts, 14 days), so a sighting must expire well
	// before that or a long-lived worker would vouch for a deleted blob.
	remoteKnownTTL = 6 * time.Hour
)

func digestKey(d *re.Digest) string {
	return fmt.Sprintf("%s-%d", d.Hash, d.SizeBytes)
}

func (c *CAS) isRemoteKnown(d *re.Digest) bool {
	c.remoteMu.RLock()
	seen, ok := c.remoteKnown[digestKey(d)]
	c.remoteMu.RUnlock()
	return ok && c.now().Sub(seen) < remoteKnownTTL
}

func (c *CAS) markRemoteKnown(d *re.Digest) {
	key := digestKey(d)
	c.remoteMu.Lock()
	if len(c.remoteKnown) >= maxRemoteKnownEntries {
		clear(c.remoteKnown)
	}
	c.remoteKnown[key] = c.now()
	c.remoteMu.Unlock()
}

// ForgetRemote evicts d from the positive remote-presence cache so the next
// FindMissing/BatchPut re-checks and re-uploads it (e.g. after a remote worker
// reports PreconditionFailure(MISSING) following a peer crash).
func (c *CAS) ForgetRemote(d *re.Digest) {
	if d == nil {
		return
	}
	c.remoteMu.Lock()
	delete(c.remoteKnown, digestKey(d))
	c.remoteMu.Unlock()
}

// ForgetRemoteSubject parses a REAPI PreconditionFailure MISSING subject
// ("blobs/<hash>/<size>") and evicts it from remoteKnown.
func (c *CAS) ForgetRemoteSubject(subj string) {
	rest, ok := strings.CutPrefix(subj, "blobs/")
	if !ok {
		return
	}
	hash, sizeStr, ok := strings.Cut(rest, "/")
	if !ok {
		return
	}
	size, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil || size < 0 {
		return
	}
	d := &re.Digest{Hash: hash, SizeBytes: size}
	if ValidateDigest(d) != nil {
		return
	}
	c.ForgetRemote(d)
}

// ExistsLocal checks if d is present in the local NVMe L1 cache.
// Callers deciding whether a blob is readable by other workers in the fleet
// must use IsDurablyKnown instead: R2 GC (14-day TTL) can delete an object
// while it still sits in local L1.
func (c *CAS) ExistsLocal(d *re.Digest) bool {
	if IsEmptyDigest(d) {
		return true
	}
	st, err := os.Stat(c.localBlobPath(d))
	return err == nil && !st.IsDir() && st.Size() == d.SizeBytes
}

// IsDurablyKnown reports whether d is present locally and, when a shared remote
// tier (Packed CAS or R2) is configured, has been verified in that remote tier
// within remoteKnownTTL (and not evicted via ForgetRemote).
func (c *CAS) IsDurablyKnown(d *re.Digest) bool {
	return c.isDurablyKnownWithPacked(d, c.livePackedCAS())
}

func (c *CAS) isDurablyKnownWithPacked(d *re.Digest, packed PackedCAS) bool {
	if IsEmptyDigest(d) {
		return true
	}
	if !c.ExistsLocal(d) {
		return false
	}
	if c.remote == nil && packed == nil {
		return true
	}
	return c.isRemoteKnown(d)
}

// FindMissing returns the subset of digests not present in L1, cladefsd Packed
// CAS (for <= 48 MiB blobs), or direct R2 (for > 48 MiB blobs or standalone).
func (c *CAS) FindMissing(ctx context.Context, digests []*re.Digest) ([]*re.Digest, error) {
	if len(digests) == 0 {
		return nil, nil
	}
	packed := c.livePackedCAS()
	var (
		checkPacked []*re.Digest
		checkRemote []*re.Digest
		missing     []*re.Digest
	)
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
		if packed != nil && d.SizeBytes <= MaxPackedCASBlobBytes {
			// Never assume a local L1 file (which may predate [cas] enablement
			// or survive a peer crash) is present in cladefsd Packed CAS; only
			// skip the daemon query when confirmed in remoteKnown for this epoch.
			if c.isRemoteKnown(d) {
				c.casHitsLocal.Add(1)
				continue
			}
			checkPacked = append(checkPacked, d)
			continue
		}
		if c.remote == nil {
			if c.ExistsLocal(d) {
				c.casHitsLocal.Add(1)
				continue
			}
			checkRemote = append(checkRemote, d)
			continue
		}
		// Never vouch for R2 presence from an L1 file alone: R2 GC deletes
		// objects by upload age (14d) while L1 holds blobs until disk pressure.
		// Require a fresh remoteKnown sighting (bounded by remoteKnownTTL and
		// cleared on MISSING) before skipping R2 HEAD.
		if c.isRemoteKnown(d) {
			if c.ExistsLocal(d) {
				c.casHitsLocal.Add(1)
			} else {
				c.casHitsR2.Add(1)
			}
			continue
		}
		checkRemote = append(checkRemote, d)
	}

	if len(checkPacked) > 0 {
		pMissing, err := packed.FindMissingBlobs(ctx, checkPacked)
		if err != nil {
			if errors.Is(err, ErrPackedCASUnavailable) {
				c.markPackedUnavailable(packed, err)
				for _, d := range checkPacked {
					if c.remote == nil {
						if c.ExistsLocal(d) {
							c.casHitsLocal.Add(1)
							continue
						}
						checkRemote = append(checkRemote, d)
						continue
					}
					if c.isRemoteKnown(d) {
						if c.ExistsLocal(d) {
							c.casHitsLocal.Add(1)
						} else {
							c.casHitsR2.Add(1)
						}
						continue
					}
					checkRemote = append(checkRemote, d)
				}
			} else {
				return nil, err
			}
		} else {
			missingSet := make(map[string]struct{}, len(pMissing))
			for _, m := range pMissing {
				missingSet[digestKey(m)] = struct{}{}
			}
			for _, d := range checkPacked {
				if _, isMiss := missingSet[digestKey(d)]; !isMiss {
					c.markRemoteKnown(d)
				}
			}
			hits := len(checkPacked) - len(pMissing)
			if hits > 0 {
				c.casHitsR2.Add(uint64(hits))
			}
			c.casMisses.Add(uint64(len(pMissing)))
			missing = append(missing, pMissing...)
		}
	}

	if len(checkRemote) == 0 {
		return missing, nil
	}
	if c.remote == nil {
		c.casMisses.Add(uint64(len(checkRemote)))
		return append(missing, checkRemote...), nil
	}

	const maxHeadConcurrency = 128
	sem := make(chan struct{}, maxHeadConcurrency)
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		first error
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

// EnsureLocal makes sure d exists on local disk (pulling from cladefsd Packed
// CAS with any peer hint on ctx, or direct R2 for > 48 MiB blobs / standalone,
// via singleflight) and returns its local path.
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
	packed := c.livePackedCAS()
	if packed == nil && c.remote == nil {
		c.casMisses.Add(1)
		return "", ErrNotFound
	}

	hintPeer := PeerHintFromContext(ctx)
	sfKey := digestKey(d)
	resCh := c.dlGroup.DoChan(sfKey, func() (any, error) {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() == d.SizeBytes {
			return p, nil
		}
		// Detach cancellation so one canceled caller never aborts a shared
		// singleflight download for concurrent actions waiting on the same blob.
		dlCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedTransferTimeout)
		defer cancel()

		if packed != nil && d.SizeBytes <= MaxPackedCASBlobBytes {
			data, err := packed.GetBlob(dlCtx, d, hintPeer)
			if err == nil {
				tmpName, serr := c.stageVerifiedTemp(d, bytes.NewReader(data))
				if serr != nil {
					return "", serr
				}
				defer func() { _ = os.Remove(tmpName) }()
				if cerr := c.commitLocal(d, tmpName); cerr != nil {
					return "", cerr
				}
				c.casHitsR2.Add(1)
				c.casBytesDown.Add(uint64(d.SizeBytes))
				c.maybeEvictAsync()
				return p, nil
			}
			if errors.Is(err, ErrPackedCASUnavailable) {
				c.markPackedUnavailable(packed, err)
			} else {
				if errors.Is(err, ErrNotFound) {
					c.casMisses.Add(1)
				}
				return "", err
			}
		}

		if c.remote == nil {
			c.casMisses.Add(1)
			return "", ErrNotFound
		}
		rc, _, err := c.remote.Get(dlCtx, c.remoteBlobKey(d))
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				c.casMisses.Add(1)
			}
			return "", err
		}
		defer rc.Close()

		tmpName, err := c.stageVerifiedTemp(d, rc)
		if err != nil {
			return "", err
		}
		defer func() { _ = os.Remove(tmpName) }()
		if err := c.commitLocal(d, tmpName); err != nil {
			return "", err
		}
		c.markRemoteKnown(d)
		c.casHitsR2.Add(1)
		c.casBytesDown.Add(uint64(d.SizeBytes))
		c.maybeEvictAsync()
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
// thousands of actions avoid copying toolchains and headers. dstPath's parent
// directory must already exist: materializeDirectory creates every directory
// before linking any file, so a per-file MkdirAll would only add syscalls.
func (c *CAS) LinkInput(ctx context.Context, d *re.Digest, dstPath string, executable bool) error {
	if err := ValidateDigest(d); err != nil {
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

// PutBytes verifies and stores data under d (or computes d if nil) in cladefsd
// Packed CAS (<= 48 MiB, 0ms R2 wait) or direct R2, plus L1.
func (c *CAS) PutBytes(ctx context.Context, d *re.Digest, data []byte) (*re.Digest, error) {
	actual := DigestBytes(data)
	if d != nil {
		if err := ValidateDigest(d); err != nil {
			return nil, err
		}
		if d.Hash != actual.Hash || d.SizeBytes != actual.SizeBytes {
			return nil, fmt.Errorf("%w: digest mismatch: expected %s/%d, got %s/%d", ErrInvalidDigest, d.Hash, d.SizeBytes, actual.Hash, actual.SizeBytes)
		}
	}
	if IsEmptyDigest(actual) {
		return EmptyDigest, nil
	}
	packed := c.livePackedCAS()
	if c.isDurablyKnownWithPacked(actual, packed) {
		c.touchFile(c.localBlobPath(actual))
		return actual, nil
	}
	if packed != nil && actual.SizeBytes <= MaxPackedCASBlobBytes {
		err := packed.PutBlob(ctx, actual, data)
		if err == nil {
			c.markRemoteKnown(actual)
			c.casUploads.Add(1)
			c.casBytesUp.Add(uint64(actual.SizeBytes))
			if err := c.commitBytesLocal(actual, data); err != nil {
				return nil, err
			}
			c.maybeEvictAsync()
			return actual, nil
		}
		if errors.Is(err, ErrPackedCASUnavailable) {
			c.markPackedUnavailable(packed, err)
		} else {
			return nil, err
		}
	}
	if err := c.PutReader(ctx, actual, bytes.NewReader(data)); err != nil {
		return nil, err
	}
	return actual, nil
}

// BatchPutBytes stores multiple verified blobs, using cladefsd's group-commit
// BatchPutBlobs RPC for <= 48 MiB blobs when Packed CAS is active.
func (c *CAS) BatchPutBytes(ctx context.Context, items []PackedBlobItem) []PackedBlobStatus {
	statuses := make([]PackedBlobStatus, len(items))
	packed := c.livePackedCAS()
	var (
		packedIdx   []int
		packedBatch []PackedBlobItem
		fallbackIdx []int
	)
	for i, it := range items {
		actual := DigestBytes(it.Data)
		if it.Digest != nil {
			if err := ValidateDigest(it.Digest); err != nil {
				statuses[i] = PackedBlobStatus{Digest: it.Digest, Code: codes.InvalidArgument, Message: err.Error()}
				continue
			}
			if it.Digest.Hash != actual.Hash || it.Digest.SizeBytes != actual.SizeBytes {
				statuses[i] = PackedBlobStatus{
					Digest:  it.Digest,
					Code:    codes.InvalidArgument,
					Message: fmt.Sprintf("digest mismatch: expected %s/%d, got %s/%d", it.Digest.Hash, it.Digest.SizeBytes, actual.Hash, actual.SizeBytes),
				}
				continue
			}
		}
		if IsEmptyDigest(actual) {
			statuses[i] = PackedBlobStatus{Digest: actual, Code: codes.OK}
			continue
		}
		if c.isDurablyKnownWithPacked(actual, packed) {
			c.touchFile(c.localBlobPath(actual))
			statuses[i] = PackedBlobStatus{Digest: actual, Code: codes.OK}
			continue
		}
		if packed != nil && actual.SizeBytes <= MaxPackedCASBlobBytes {
			packedIdx = append(packedIdx, i)
			packedBatch = append(packedBatch, PackedBlobItem{Digest: actual, Data: it.Data})
		} else {
			fallbackIdx = append(fallbackIdx, i)
		}
	}

	if len(packedBatch) > 0 {
		res, err := packed.BatchPutBlobs(ctx, packedBatch)
		if err != nil {
			if errors.Is(err, ErrPackedCASUnavailable) {
				c.markPackedUnavailable(packed, err)
				fallbackIdx = append(fallbackIdx, packedIdx...)
			} else {
				code := codes.Internal
				if errors.Is(err, context.Canceled) {
					code = codes.Canceled
				} else if errors.Is(err, context.DeadlineExceeded) {
					code = codes.DeadlineExceeded
				}
				for _, idx := range packedIdx {
					statuses[idx] = PackedBlobStatus{Digest: items[idx].Digest, Code: code, Message: err.Error()}
				}
			}
		} else {
			for j, st := range res {
				origIdx := packedIdx[j]
				if st.Code != codes.OK {
					statuses[origIdx] = st
					continue
				}
				it := packedBatch[j]
				c.markRemoteKnown(it.Digest)
				c.casUploads.Add(1)
				c.casBytesUp.Add(uint64(it.Digest.SizeBytes))
				if err := c.commitBytesLocal(it.Digest, it.Data); err != nil {
					statuses[origIdx] = PackedBlobStatus{Digest: it.Digest, Code: codes.Internal, Message: err.Error()}
					continue
				}
				statuses[origIdx] = PackedBlobStatus{Digest: it.Digest, Code: codes.OK}
			}
			c.maybeEvictAsync()
		}
	}

	for _, idx := range fallbackIdx {
		it := items[idx]
		if _, err := c.PutBytes(ctx, it.Digest, it.Data); err != nil {
			statuses[idx] = PackedBlobStatus{Digest: it.Digest, Code: casErrorCode(err), Message: err.Error()}
		} else {
			statuses[idx] = PackedBlobStatus{Digest: it.Digest, Code: codes.OK}
		}
	}
	return statuses
}

func (c *CAS) commitBytesLocal(d *re.Digest, data []byte) error {
	tmp, err := os.CreateTemp(c.tmpDir, "blob-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o444); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return c.commitLocal(d, tmpName)
}

// CacheBlobLocal verifies that data matches d and writes it to L1 only (without
// re-uploading to R2). Callers may only invoke this for blobs that another
// worker has already durably written to shared CAS (e.g. small outputs inlined
// in RunREAPIActionResponse), preserving the write-through L1 invariant.
func (c *CAS) CacheBlobLocal(d *re.Digest, data []byte) error {
	if err := ValidateDigest(d); err != nil {
		return err
	}
	if IsEmptyDigest(d) {
		if len(data) != 0 {
			return fmt.Errorf("digest mismatch: expected empty blob, got %d bytes", len(data))
		}
		return nil
	}
	actual := DigestBytes(data)
	if actual.Hash != d.Hash || actual.SizeBytes != d.SizeBytes {
		return fmt.Errorf("digest mismatch: expected %s/%d, got %s/%d", d.Hash, d.SizeBytes, actual.Hash, actual.SizeBytes)
	}
	if c.ExistsLocal(d) {
		c.touchFile(c.localBlobPath(d))
		if c.remote != nil {
			c.markRemoteKnown(d)
		}
		return nil
	}
	tmpName, err := c.stageVerifiedTemp(d, bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmpName) }()
	if err := c.commitLocal(d, tmpName); err != nil {
		return err
	}
	if c.remote != nil {
		c.markRemoteKnown(d)
	}
	c.maybeEvictAsync()
	return nil
}

// PutReader streams r, verifies its SHA-256 and size match d, uploads to R2
// first (write-through), and only then publishes the immutable blob to L1.
// Skipping the remote upload requires IsDurablyKnown(d) (both present in L1
// and confirmed in remote within remoteKnownTTL) so a blob deleted by R2's
// 14-day GC is re-uploaded instead of looping on MISSING.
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
			return fmt.Errorf("%w: digest mismatch: expected empty blob, got non-empty stream", ErrInvalidDigest)
		}
		return nil
	}

	if c.IsDurablyKnown(d) {
		// Still verify the incoming stream matches d.
		h := sha256.New()
		n, err := io.Copy(h, r)
		if err != nil {
			return err
		}
		got := hex.EncodeToString(h.Sum(nil))
		if n != d.SizeBytes || got != d.Hash {
			return fmt.Errorf("%w: digest mismatch: expected %s/%d, got %s/%d", ErrInvalidDigest, d.Hash, d.SizeBytes, got, n)
		}
		c.touchFile(c.localBlobPath(d))
		return nil
	}

	tmpName, err := c.stageVerifiedTemp(d, r)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmpName) }()
	return c.publishStaged(ctx, d, tmpName)
}

// PutFile digests srcPath and stores it in R2 and L1, reading the file once.
func (c *CAS) PutFile(ctx context.Context, srcPath string) (*re.Digest, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return c.PutStream(ctx, f)
}

// PutStream stores r's bytes in R2 and L1 and returns their digest. It takes a
// plain io.Reader and reads it exactly once, copying into the staging file and
// hashing in the same pass (outputs used to be read and hashed twice).
func (c *CAS) PutStream(ctx context.Context, r io.Reader) (*re.Digest, error) {
	tmpName, d, err := c.stageTemp(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmpName) }()
	if IsEmptyDigest(d) {
		return EmptyDigest, nil
	}
	if c.IsDurablyKnown(d) {
		c.touchFile(c.localBlobPath(d))
		return d, nil
	}
	if err := c.publishStaged(ctx, d, tmpName); err != nil {
		return nil, err
	}
	return d, nil
}

// publishStaged makes the staged, verified temp file tmpName durable as d.
// For <= 48 MiB blobs when cladefsd Packed CAS is active, it writes locally to
// cladefsd (0ms synchronous R2 wait, immediately visible via peer mesh) before
// publishing to L1. Otherwise it uploads write-through to direct R2 first so
// L1 never exposes blobs invisible to other workers.
func (c *CAS) publishStaged(ctx context.Context, d *re.Digest, tmpName string) error {
	if packed := c.livePackedCAS(); packed != nil && d.SizeBytes <= MaxPackedCASBlobBytes {
		data, err := os.ReadFile(tmpName)
		if err != nil {
			return err
		}
		err = packed.PutBlob(ctx, d, data)
		if err == nil {
			c.markRemoteKnown(d)
			c.casUploads.Add(1)
			c.casBytesUp.Add(uint64(d.SizeBytes))
			if err := c.commitLocal(d, tmpName); err != nil {
				return err
			}
			c.maybeEvictAsync()
			return nil
		}
		if errors.Is(err, ErrPackedCASUnavailable) {
			c.markPackedUnavailable(packed, err)
		} else {
			return err
		}
	}
	if c.remote != nil {
		if err := c.uploadFileToRemote(ctx, d, tmpName); err != nil {
			return err
		}
	}
	if err := c.commitLocal(d, tmpName); err != nil {
		return err
	}
	c.maybeEvictAsync()
	return nil
}

// stageTemp copies r into a new read-only temp file under tmpDir, digesting it
// in the same pass.
func (c *CAS) stageTemp(r io.Reader) (string, *re.Digest, error) {
	tmp, err := os.CreateTemp(c.tmpDir, "blob-*")
	if err != nil {
		return "", nil, err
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
		return "", nil, err
	}
	if err := tmp.Chmod(0o444); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", nil, err
	}
	return tmpName, &re.Digest{Hash: hex.EncodeToString(h.Sum(nil)), SizeBytes: n}, nil
}

// stageVerifiedTemp is stageTemp for a stream that must match d.
func (c *CAS) stageVerifiedTemp(d *re.Digest, r io.Reader) (string, error) {
	tmpName, got, err := c.stageTemp(r)
	if err != nil {
		return "", err
	}
	if got.SizeBytes != d.SizeBytes || got.Hash != d.Hash {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("%w: digest mismatch: expected %s/%d, got %s/%d", ErrInvalidDigest, d.Hash, d.SizeBytes, got.Hash, got.SizeBytes)
	}
	return tmpName, nil
}

// commitLocal publishes the staged, verified temp file tmpName as d's L1 blob.
func (c *CAS) commitLocal(d *re.Digest, tmpName string) error {
	p := c.localBlobPath(d)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	created, err := commitImmutableFile(tmpName, p)
	if err != nil {
		return err
	}
	if created {
		c.localBytes.Add(d.SizeBytes)
	}
	return nil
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
// from L1, cladefsd Packed CAS (owner peer -> R2 _cas/ac/), or direct R2.
// Returns ErrNotFound on cache miss.
func (c *CAS) GetActionResult(ctx context.Context, instance string, actionDigest *re.Digest) (*re.ActionResult, error) {
	if err := ValidateDigest(actionDigest); err != nil {
		return nil, err
	}
	packed := c.livePackedCAS()
	hasRemote := c.remote != nil || packed != nil
	remoteKey := c.remoteACKey(instance, actionDigest)
	localPath := c.localACPath(instance, actionDigest)
	if raw, err := os.ReadFile(localPath); err == nil {
		// When backed by a shared remote AC, only serve L1 without re-checking
		// remote while our remote sighting is still within remoteKnownTTL so
		// entries deleted by R2's 14-day GC do not survive forever in L1.
		if !hasRemote || c.acRemoteHolds(remoteKey, raw) {
			var ar re.ActionResult
			if err := proto.Unmarshal(raw, &ar); err == nil {
				c.acHits.Add(1)
				c.touchFile(localPath)
				return &ar, nil
			}
		}
	}
	if packed != nil {
		raw, err := packed.GetActionResult(ctx, packedActionKey(instance, actionDigest))
		if err == nil {
			var ar re.ActionResult
			if uerr := proto.Unmarshal(raw, &ar); uerr != nil {
				c.acMisses.Add(1)
				return nil, ErrNotFound
			}
			c.markACRemote(remoteKey, raw)
			_ = c.writeLocalAC(localPath, raw)
			c.acHits.Add(1)
			return &ar, nil
		}
		if errors.Is(err, ErrPackedCASUnavailable) {
			c.markPackedUnavailable(packed, err)
		} else {
			if errors.Is(err, ErrNotFound) {
				_ = os.Remove(localPath)
				c.acMisses.Add(1)
			}
			return nil, err
		}
	}
	if c.remote == nil {
		c.acMisses.Add(1)
		return nil, ErrNotFound
	}
	rc, _, err := c.remote.Get(ctx, remoteKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			_ = os.Remove(localPath)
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
	c.markACRemote(remoteKey, raw)
	_ = c.writeLocalAC(localPath, raw)
	c.acHits.Add(1)
	return &ar, nil
}

// PutActionResult stores res through cladefsd Packed CAS (0ms R2 wait; served
// immediately at owner peer and written to R2 only after all referenced output
// packs land so R2 AC entries never dangle) or write-through to direct R2, plus
// L1 Action Cache.
func (c *CAS) PutActionResult(ctx context.Context, instance string, actionDigest *re.Digest, res *re.ActionResult) error {
	raw, err := marshalActionResult(actionDigest, res)
	if err != nil {
		return err
	}
	key := c.remoteACKey(instance, actionDigest)
	if packed := c.livePackedCAS(); packed != nil {
		err := packed.PutActionResult(ctx, packedActionKey(instance, actionDigest), raw, collectPackedActionOutputs(res))
		if err == nil {
			c.markACRemote(key, raw)
			return c.writeLocalAC(c.localACPath(instance, actionDigest), raw)
		}
		if errors.Is(err, ErrPackedCASUnavailable) {
			c.markPackedUnavailable(packed, err)
		} else {
			return err
		}
	}
	if c.remote != nil {
		if !c.acRemoteHolds(key, raw) {
			if err := c.remote.Put(ctx, key, bytes.NewReader(raw), int64(len(raw))); err != nil {
				return err
			}
			c.markACRemote(key, raw)
		}
	}
	return c.writeLocalAC(c.localACPath(instance, actionDigest), raw)
}

// CacheActionResultLocal stores res in the L1 Action Cache only. It is for a
// result another worker executed and already wrote through to R2, so this
// node's next lookup is a local hit without a second synchronous R2 write.
func (c *CAS) CacheActionResultLocal(instance string, actionDigest *re.Digest, res *re.ActionResult) error {
	raw, err := marshalActionResult(actionDigest, res)
	if err != nil {
		return err
	}
	if err := c.writeLocalAC(c.localACPath(instance, actionDigest), raw); err != nil {
		return err
	}
	if c.remote != nil || c.livePackedCAS() != nil {
		c.markACRemote(c.remoteACKey(instance, actionDigest), raw)
	}
	return nil
}

func marshalActionResult(actionDigest *re.Digest, res *re.ActionResult) ([]byte, error) {
	if err := ValidateDigest(actionDigest); err != nil {
		return nil, err
	}
	if res == nil {
		return nil, errors.New("nil ActionResult")
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(res)
}

// acSighting is when R2 was last seen holding an Action Cache object and what
// those bytes hashed to. Like remoteKnown, it expires after remoteKnownTTL so
// R2 GC cannot leave it vouching for a deleted object.
type acSighting struct {
	sum [sha256.Size]byte
	at  time.Time
}

func (c *CAS) acRemoteHolds(key string, raw []byte) bool {
	sum := sha256.Sum256(raw)
	c.acMu.Lock()
	seen, ok := c.acRemote[key]
	c.acMu.Unlock()
	return ok && seen.sum == sum && c.now().Sub(seen.at) < remoteKnownTTL
}

func (c *CAS) markACRemote(key string, raw []byte) {
	sighting := acSighting{sum: sha256.Sum256(raw), at: c.now()}
	c.acMu.Lock()
	if _, ok := c.acRemote[key]; !ok && len(c.acRemote) >= maxACRemoteEntries {
		clear(c.acRemote)
	}
	c.acRemote[key] = sighting
	c.acMu.Unlock()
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
