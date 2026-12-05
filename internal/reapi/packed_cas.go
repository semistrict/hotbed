package reapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	casv1 "github.com/semistrict/cladefs/go/cas/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// MaxPackedCASBlobBytes matches cladefsd's unary cladefs.cas.v1 blob limit
	// (48 MiB, hotbed question 683). Larger blobs (such as clang++ or the 530 MiB
	// chrome binary) route through direct R2 until cladefs board 15908 adds
	// streaming CAS RPCs.
	MaxPackedCASBlobBytes = 48 << 20

	maxPackedCASBatchBytes    = 32 << 20
	maxPackedCASBatchCount    = 512
	maxPackedCASFindMissing   = 16384
	maxPackedCASActionOutputs = 65536
)

// ErrPackedCASUnavailable signals that cladefsd does not serve cladefs.cas.v1
// (e.g. [cas] is not enabled in cladefs.toml or an older cladefsd is running),
// allowing CAS to fall back cleanly to direct R2.
var ErrPackedCASUnavailable = errors.New("reapi: cladefsd packed CAS unavailable")

type peerHintCtxKey struct{}

// WithPeerHint attaches a cladefsd peer address ("HOST:PORT") to ctx so L1 CAS
// misses query that peer before the SipHash owner and R2.
func WithPeerHint(ctx context.Context, peerAddr string) context.Context {
	if peerAddr == "" {
		return ctx
	}
	return context.WithValue(ctx, peerHintCtxKey{}, peerAddr)
}

// PeerHintFromContext returns the cladefsd peer address hint carried on ctx.
func PeerHintFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if s, ok := ctx.Value(peerHintCtxKey{}).(string); ok {
		return s
	}
	return ""
}

// PackedBlobItem is one blob to upload in BatchPutBlobs.
type PackedBlobItem struct {
	Digest *re.Digest
	Data   []byte
}

// PackedBlobStatus reports the outcome for one blob in BatchPutBlobs.
type PackedBlobStatus struct {
	Digest  *re.Digest
	Code    codes.Code
	Message string
}

// PackedBlobResult holds the bytes or error status for one blob in BatchGetBlobs.
type PackedBlobResult struct {
	Digest  *re.Digest
	Data    []byte
	Code    codes.Code
	Message string
}

// PackedCAS abstracts cladefsd's cladefs.cas.v1 content-addressed packed blob
// store and post-pack-durable Action Cache.
type PackedCAS interface {
	PutBlob(ctx context.Context, d *re.Digest, data []byte) error
	BatchPutBlobs(ctx context.Context, items []PackedBlobItem) ([]PackedBlobStatus, error)
	GetBlob(ctx context.Context, d *re.Digest, hintPeer string) ([]byte, error)
	BatchGetBlobs(ctx context.Context, digests []*re.Digest, hintPeer string) ([]PackedBlobResult, error)
	FindMissingBlobs(ctx context.Context, digests []*re.Digest) ([]*re.Digest, error)
	GetActionResult(ctx context.Context, actionKey [32]byte) ([]byte, error)
	PutActionResult(ctx context.Context, actionKey [32]byte, result []byte, outputs []*re.Digest) error
	Flush(ctx context.Context) error
}

// CladeFSPackedCAS adapts a cladefs.cas.v1.CasClient to PackedCAS. It is a
// value type whose interface equality compares both the underlying gRPC client
// pointer and the cladefsd incarnation epoch, so a machined restart over the
// same persistent Unix-socket ClientConn invalidates cached availability state.
type CladeFSPackedCAS struct {
	client casv1.CasClient
	epoch  uint64
}

// NewCladeFSPackedCAS wraps a cladefs.cas.v1.CasClient as a PackedCAS.
func NewCladeFSPackedCAS(client casv1.CasClient) PackedCAS {
	return NewCladeFSPackedCASWithEpoch(client, 0)
}

// NewCladeFSPackedCASWithEpoch wraps a cladefs.cas.v1.CasClient tagged with
// cladefsd's incarnation epoch so daemon restarts over a persistent gRPC
// connection trigger an immediate re-probe.
func NewCladeFSPackedCASWithEpoch(client casv1.CasClient, epoch uint64) PackedCAS {
	if client == nil {
		return nil
	}
	return CladeFSPackedCAS{client: client, epoch: epoch}
}

func toCasDigest(d *re.Digest) (*casv1.Digest, error) {
	if err := ValidateDigest(d); err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(d.Hash)
	if err != nil || len(raw) != 32 {
		return nil, fmt.Errorf("invalid sha256 hex %q", d.Hash)
	}
	return &casv1.Digest{Sha256: raw, Size: uint64(d.SizeBytes)}, nil
}

func fromCasDigest(d *casv1.Digest) *re.Digest {
	if d == nil {
		return nil
	}
	return &re.Digest{
		Hash:      hex.EncodeToString(d.GetSha256()),
		SizeBytes: int64(d.GetSize()),
	}
}

func mapPackedCASErr(err error) error {
	if err == nil {
		return nil
	}
	switch status.Code(err) {
	case codes.NotFound:
		return ErrNotFound
	case codes.Unimplemented:
		return fmt.Errorf("%w: %v", ErrPackedCASUnavailable, err)
	default:
		return err
	}
}

func (p CladeFSPackedCAS) PutBlob(ctx context.Context, d *re.Digest, data []byte) error {
	cd, err := toCasDigest(d)
	if err != nil {
		return err
	}
	_, err = p.client.PutBlob(ctx, &casv1.PutBlobRequest{Digest: cd, Data: data})
	return mapPackedCASErr(err)
}

func (p CladeFSPackedCAS) BatchPutBlobs(ctx context.Context, items []PackedBlobItem) ([]PackedBlobStatus, error) {
	out := make([]PackedBlobStatus, len(items))
	for start := 0; start < len(items); {
		var (
			reqs       []*casv1.PutBlobRequest
			chunkBytes int64
			end        = start
		)
		for end < len(items) && len(reqs) < maxPackedCASBatchCount {
			it := items[end]
			sz := int64(len(it.Data))
			if len(reqs) > 0 && chunkBytes+sz > maxPackedCASBatchBytes {
				break
			}
			cd, err := toCasDigest(it.Digest)
			if err != nil {
				return nil, err
			}
			reqs = append(reqs, &casv1.PutBlobRequest{Digest: cd, Data: it.Data})
			chunkBytes += sz
			end++
		}
		resp, err := p.client.BatchPutBlobs(ctx, &casv1.BatchPutBlobsRequest{Blobs: reqs})
		if err != nil {
			return nil, mapPackedCASErr(err)
		}
		if len(resp.GetStatuses()) != len(reqs) {
			return nil, fmt.Errorf("cladefsd BatchPutBlobs returned %d statuses for %d items", len(resp.GetStatuses()), len(reqs))
		}
		for i, st := range resp.GetStatuses() {
			out[start+i] = PackedBlobStatus{
				Digest:  items[start+i].Digest,
				Code:    codes.Code(st.GetCode()),
				Message: st.GetMessage(),
			}
		}
		start = end
	}
	return out, nil
}

func (p CladeFSPackedCAS) GetBlob(ctx context.Context, d *re.Digest, hintPeer string) ([]byte, error) {
	cd, err := toCasDigest(d)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.GetBlob(ctx, &casv1.GetBlobRequest{
		Digest:   cd,
		HintPeer: hintPeer,
	})
	if err != nil {
		return nil, mapPackedCASErr(err)
	}
	return resp.GetData(), nil
}

func (p CladeFSPackedCAS) BatchGetBlobs(ctx context.Context, digests []*re.Digest, hintPeer string) ([]PackedBlobResult, error) {
	out := make([]PackedBlobResult, len(digests))
	for start := 0; start < len(digests); {
		var (
			reqs       []*casv1.Digest
			chunkBytes int64
			end        = start
		)
		for end < len(digests) && len(reqs) < maxPackedCASBatchCount {
			d := digests[end]
			if len(reqs) > 0 && chunkBytes+d.SizeBytes > maxPackedCASBatchBytes {
				break
			}
			cd, err := toCasDigest(d)
			if err != nil {
				return nil, err
			}
			reqs = append(reqs, cd)
			chunkBytes += d.SizeBytes
			end++
		}
		resp, err := p.client.BatchGetBlobs(ctx, &casv1.BatchGetBlobsRequest{
			Digests:  reqs,
			HintPeer: hintPeer,
		})
		if err != nil {
			return nil, mapPackedCASErr(err)
		}
		if len(resp.GetBlobs()) != len(reqs) {
			return nil, fmt.Errorf("cladefsd BatchGetBlobs returned %d entries for %d digests", len(resp.GetBlobs()), len(reqs))
		}
		for i, bd := range resp.GetBlobs() {
			out[start+i] = PackedBlobResult{
				Digest:  digests[start+i],
				Data:    bd.GetData(),
				Code:    codes.Code(bd.GetStatus().GetCode()),
				Message: bd.GetStatus().GetMessage(),
			}
		}
		start = end
	}
	return out, nil
}

func (p CladeFSPackedCAS) FindMissingBlobs(ctx context.Context, digests []*re.Digest) ([]*re.Digest, error) {
	if len(digests) == 0 {
		// Still issue an empty RPC so callers can probe whether cladefs.cas.v1
		// is enabled on this daemon (Unimplemented when [cas] is disabled).
		if _, err := p.client.FindMissingBlobs(ctx, &casv1.FindMissingBlobsRequest{}); err != nil {
			return nil, mapPackedCASErr(err)
		}
		return nil, nil
	}
	var missing []*re.Digest
	for start := 0; start < len(digests); start += maxPackedCASFindMissing {
		end := min(start+maxPackedCASFindMissing, len(digests))
		reqs := make([]*casv1.Digest, 0, end-start)
		for _, d := range digests[start:end] {
			cd, err := toCasDigest(d)
			if err != nil {
				return nil, err
			}
			reqs = append(reqs, cd)
		}
		resp, err := p.client.FindMissingBlobs(ctx, &casv1.FindMissingBlobsRequest{Digests: reqs})
		if err != nil {
			return nil, mapPackedCASErr(err)
		}
		for _, md := range resp.GetMissing() {
			missing = append(missing, fromCasDigest(md))
		}
	}
	return missing, nil
}

func (p CladeFSPackedCAS) GetActionResult(ctx context.Context, actionKey [32]byte) ([]byte, error) {
	resp, err := p.client.GetActionResult(ctx, &casv1.GetActionResultRequest{Action: actionKey[:]})
	if err != nil {
		return nil, mapPackedCASErr(err)
	}
	return resp.GetResult(), nil
}

func (p CladeFSPackedCAS) PutActionResult(ctx context.Context, actionKey [32]byte, result []byte, outputs []*re.Digest) error {
	cdOutputs := make([]*casv1.Digest, 0, min(len(outputs), maxPackedCASActionOutputs))
	for _, d := range outputs {
		if len(cdOutputs) >= maxPackedCASActionOutputs {
			break
		}
		cd, err := toCasDigest(d)
		if err != nil {
			continue
		}
		cdOutputs = append(cdOutputs, cd)
	}
	_, err := p.client.PutActionResult(ctx, &casv1.PutActionResultRequest{
		Action:  actionKey[:],
		Result:  result,
		Outputs: cdOutputs,
	})
	return mapPackedCASErr(err)
}

func (p CladeFSPackedCAS) Flush(ctx context.Context) error {
	_, err := p.client.Flush(ctx, &casv1.FlushRequest{})
	return mapPackedCASErr(err)
}

// packedActionKey derives a 32-byte instance-scoped Action Cache key for
// cladefs.cas.v1 so distinct REAPI instances (projects) never collide in _cas/ac/.
func packedActionKey(instance string, actionDigest *re.Digest) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(instance))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(actionDigest.GetHash()))
	_, _ = h.Write([]byte{'/'})
	_, _ = h.Write([]byte(strconv.FormatInt(actionDigest.GetSizeBytes(), 10)))
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// collectPackedActionOutputs extracts every unique non-empty digest <= 48 MiB
// referenced by ar so cladefsd's post-pack durability barrier holds the R2 AC
// write until every referenced output pack has landed in R2. Oversized outputs
// (> 48 MiB) are already written synchronously through to direct R2 before
// PutActionResult runs, so excluding them avoids FAILED_PRECONDITION.
func collectPackedActionOutputs(ar *re.ActionResult) []*re.Digest {
	if ar == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(ar.OutputFiles)+len(ar.OutputDirectories)*2+2)
	var out []*re.Digest
	add := func(d *re.Digest) {
		if d == nil || IsEmptyDigest(d) || d.SizeBytes > MaxPackedCASBlobBytes {
			return
		}
		if err := ValidateDigest(d); err != nil {
			return
		}
		k := digestKey(d)
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, d)
	}
	add(ar.GetStdoutDigest())
	add(ar.GetStderrDigest())
	for _, f := range ar.GetOutputFiles() {
		add(f.GetDigest())
	}
	for _, dir := range ar.GetOutputDirectories() {
		add(dir.GetTreeDigest())
		add(dir.GetRootDirectoryDigest())
	}
	return out
}
