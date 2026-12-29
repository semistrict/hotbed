package cladefs

import (
	"context"
	"errors"
	"fmt"
	"net"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

const readVersionMethod = "/cladefs.cladefsd.v1.Cladefsd/ReadVersion"

// rawProtoCodec encodes/decodes raw protobuf bytes without requiring a
// generated proto.Message wrapper (used for Cladefsd.ReadVersion while the
// cladefs Go module is updated in lockstep).
type rawProtoCodec struct{}

func (rawProtoCodec) Name() string { return "proto" }
func (rawProtoCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.(*[]byte)
	if !ok {
		return nil, fmt.Errorf("cladefs rawProtoCodec: unexpected marshal type %T", v)
	}
	return *b, nil
}
func (rawProtoCodec) Unmarshal(data []byte, v any) error {
	b, ok := v.(*[]byte)
	if !ok {
		return fmt.Errorf("cladefs rawProtoCodec: unexpected unmarshal type %T", v)
	}
	*b = append((*b)[:0], data...)
	return nil
}

var _ encoding.Codec = rawProtoCodec{}

func encodeReadVersionRequest(tenant, cell, version, offset uint64, length uint32) []byte {
	var b []byte
	if tenant != 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, tenant)
	}
	if cell != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, cell)
	}
	if version != 0 {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, version)
	}
	if offset != 0 {
		b = protowire.AppendTag(b, 4, protowire.VarintType)
		b = protowire.AppendVarint(b, offset)
	}
	if length != 0 {
		b = protowire.AppendTag(b, 5, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(length))
	}
	return b
}

func decodeReadVersionResponse(b []byte) (data []byte, capacity uint64, err error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, 0, fmt.Errorf("decode ReadVersionResponse tag: %w", protowire.ParseError(n))
		}
		b = b[n:]
		switch num {
		case 1:
			if typ != protowire.BytesType {
				return nil, 0, fmt.Errorf("ReadVersionResponse.data: unexpected wire type %d", typ)
			}
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, 0, fmt.Errorf("decode ReadVersionResponse.data: %w", protowire.ParseError(m))
			}
			data = append([]byte(nil), v...)
			b = b[m:]
		case 2:
			if typ != protowire.VarintType {
				return nil, 0, fmt.Errorf("ReadVersionResponse.capacity: unexpected wire type %d", typ)
			}
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return nil, 0, fmt.Errorf("decode ReadVersionResponse.capacity: %w", protowire.ParseError(m))
			}
			capacity = v
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return nil, 0, fmt.Errorf("skip ReadVersionResponse field %d: %w", num, protowire.ParseError(m))
			}
			b = b[m:]
		}
	}
	return data, capacity, nil
}

// ReadVersion reads up to length bytes from an immutable uploaded Disk cell
// version at offset via cladefsd's Cladefsd.ReadVersion RPC. When length == 0,
// it probes capacity only.
func (s *Store) ReadVersion(ctx context.Context, tenant, cell, version, offset uint64, length uint32) ([]byte, uint64, error) {
	if s.readVersionFn != nil {
		return s.readVersionFn(ctx, tenant, cell, version, offset, length)
	}
	conn, err := s.ensureRawConn()
	if err != nil {
		return nil, 0, err
	}
	reqBytes := encodeReadVersionRequest(tenant, cell, version, offset, length)
	var respBytes []byte
	err = conn.Invoke(ctx, readVersionMethod, &reqBytes, &respBytes, grpc.ForceCodec(rawProtoCodec{}))
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			return nil, 0, fmt.Errorf("cladefsd does not support ReadVersion for L0 snapshot rootfs: upgrade cladefsd with 'hotbed system upgrade' (%w)", err)
		}
		return nil, 0, mapErr(fmt.Sprintf("read version %d/%d@%d", tenant, cell, version), err)
	}
	return decodeReadVersionResponse(respBytes)
}

// SetReadVersionHook overrides ReadVersion (used by tests with fake stores).
func (s *Store) SetReadVersionHook(fn func(ctx context.Context, tenant, cell, version, offset uint64, length uint32) ([]byte, uint64, error)) {
	s.readVersionFn = fn
}

func (s *Store) ensureRawConn() (*grpc.ClientConn, error) {
	s.rawConnMu.Lock()
	defer s.rawConnMu.Unlock()
	if s.rawConn != nil {
		return s.rawConn, nil
	}
	sock := s.cfg.ControlSock
	if sock == "" {
		return nil, errors.New("cladefs: no control socket configured for ReadVersion")
	}
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}
	conn, err := grpc.NewClient("passthrough:///cladefsd-read-version",
		grpc.WithContextDialer(dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(cladefsdv1.MaxMessageBytes)),
	)
	if err != nil {
		return nil, fmt.Errorf("cladefs: dial %s for ReadVersion: %w", sock, err)
	}
	s.rawConn = conn
	return conn, nil
}
