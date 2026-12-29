package nbd

import (
	"context"
	"fmt"
	"io"
)

// VersionReader abstracts cladefsd's Cladefsd.ReadVersion RPC so internal/nbd
// stays decoupled from gRPC and is trivially testable with fakes.
type VersionReader interface {
	ReadVersion(ctx context.Context, tenant, cell, version, offset uint64, length uint32) (data []byte, capacity uint64, err error)
}

// CladefsReader exposes an immutable uploaded CladeFS disk version
// (tenant, cell, version) as a BlockReader backed lazily by cladefsd.ReadVersion.
type CladefsReader struct {
	vr      VersionReader
	tenant  uint64
	cell    uint64
	version uint64
	size    int64
}

// OpenCladefsReader probes capacity via ReadVersion(len=0) and returns a
// read-only BlockReader backed by (tenant, cell, version).
func OpenCladefsReader(ctx context.Context, vr VersionReader, tenant, cell, version uint64) (*CladefsReader, error) {
	if vr == nil {
		return nil, fmt.Errorf("nbd: cladefs version reader is nil")
	}
	if cell == 0 || version == 0 {
		return nil, fmt.Errorf("nbd: invalid cladefs version ref %d/%d@%d", tenant, cell, version)
	}
	_, capBytes, err := vr.ReadVersion(ctx, tenant, cell, version, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("nbd: probe cladefs version %d/%d@%d: %w", tenant, cell, version, err)
	}
	return &CladefsReader{
		vr:      vr,
		tenant:  tenant,
		cell:    cell,
		version: version,
		size:    int64(capBytes),
	}, nil
}

func (r *CladefsReader) Size() int64 { return r.size }

func (r *CladefsReader) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("nbd: negative offset %d", off)
	}
	if off >= r.size || len(p) == 0 {
		return 0, io.EOF
	}
	want := len(p)
	if off+int64(want) > r.size {
		want = int(r.size - off)
	}
	done := 0
	for done < want {
		step := min(want-done, int(maxReadLen))
		data, _, err := r.vr.ReadVersion(ctx, r.tenant, r.cell, r.version, uint64(off+int64(done)), uint32(step))
		if err != nil {
			return done, err
		}
		if len(data) == 0 {
			return done, io.EOF
		}
		n := copy(p[done:done+step], data)
		done += n
		if n < step {
			break
		}
	}
	if done < len(p) {
		return done, io.EOF
	}
	return done, nil
}
