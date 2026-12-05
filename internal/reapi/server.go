package reapi

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	semver "github.com/bazelbuild/remote-apis/build/bazel/semver"
	"github.com/klauspost/compress/zstd"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	maxBatchTotalBytes   = 4 * 1024 * 1024
	streamChunkBytes     = 1024 * 1024
	maxGRPCMsgBytes      = 64 * 1024 * 1024
	maxInlineFileBytes   = 256 * 1024
	batchBlobConcurrency = 64
)

// Dispatcher executes a single REAPI v2 Action on an eligible worker (either
// across the Hotbed fleet via the controller, or locally in standalone mode).
type Dispatcher interface {
	Dispatch(ctx context.Context, req *pb.RunREAPIActionRequest) (*pb.RunREAPIActionResponse, error)
}

// ServerConfig configures the REAPI v2 gRPC server.
type ServerConfig struct {
	CAS               *CAS
	Dispatcher        Dispatcher
	RequesterNodeID   string
	RequesterPeerAddr func() string
	ExecEnabled       bool
}

type inFlightOp struct {
	name     string
	action   *re.Digest
	mu       sync.Mutex
	done     bool
	latest   *longrunningpb.Operation
	err      error
	watchers []chan *longrunningpb.Operation
}

func (o *inFlightOp) publish(op *longrunningpb.Operation, done bool, err error) {
	o.mu.Lock()
	o.latest = op
	o.done = done
	o.err = err
	ws := o.watchers
	if done {
		o.watchers = nil
	}
	o.mu.Unlock()
	for _, ch := range ws {
		select {
		case ch <- op:
		default:
		}
		if done {
			close(ch)
		}
	}
}

func (o *inFlightOp) watch() (*longrunningpb.Operation, bool, error, <-chan *longrunningpb.Operation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.done {
		return o.latest, true, o.err, nil
	}
	ch := make(chan *longrunningpb.Operation, 8)
	o.watchers = append(o.watchers, ch)
	return o.latest, false, nil, ch
}

// Server implements the Bazel Remote Execution API v2.3 gRPC services
// (Capabilities, ActionCache, ContentAddressableStorage, ByteStream, Execution).
type Server struct {
	re.UnimplementedCapabilitiesServer
	re.UnimplementedActionCacheServer
	re.UnimplementedContentAddressableStorageServer
	re.UnimplementedExecutionServer
	bytestream.UnimplementedByteStreamServer

	cas               *CAS
	dispatcher        Dispatcher
	requesterNodeID   string
	requesterPeerAddr func() string
	execEnabled       bool

	opsMu sync.Mutex
	ops   map[string]*inFlightOp

	// outputPeers remembers the WorkerPeerAddr that produced recently returned
	// non-inlined outputs so siso's immediate BatchReadBlobs / ByteStream.Read
	// passes hint_peer to cladefsd for <1ms direct peer-to-peer fetches.
	outputPeersMu sync.RWMutex
	outputPeers   map[string]string

	// activeRPCs and lastRPCUnixNano track live requester-side gRPC traffic
	// (e.g. Chromium siso streaming Execute / CAS / AC over vsock -> reapi.sock)
	// so worker auto-upgrade never restarts mid-build during a brief lull.
	activeRPCs      atomic.Int64
	lastRPCUnixNano atomic.Int64
}

// ActiveOrRecent returns a positive count while any REAPI gRPC RPC or Execute
// operation is in flight on this server, or while an RPC completed within grace.
func (s *Server) ActiveOrRecent(grace time.Duration) int {
	if s == nil {
		return 0
	}
	active := int(s.activeRPCs.Load())
	s.opsMu.Lock()
	ops := len(s.ops)
	s.opsMu.Unlock()
	if ops > active {
		active = ops
	}
	if active > 0 {
		return active
	}
	if grace > 0 {
		if last := s.lastRPCUnixNano.Load(); last > 0 && time.Since(time.Unix(0, last)) < grace {
			return 1
		}
	}
	return 0
}

func (s *Server) trackRPC() func() {
	s.activeRPCs.Add(1)
	s.lastRPCUnixNano.Store(time.Now().UnixNano())
	return func() {
		s.lastRPCUnixNano.Store(time.Now().UnixNano())
		s.activeRPCs.Add(-1)
	}
}

const maxOutputPeerEntries = 16384

// NewServer constructs a REAPI v2 Server backed by cfg.CAS and cfg.Dispatcher.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.CAS == nil {
		return nil, errors.New("reapi server: CAS is required")
	}
	return &Server{
		cas:               cfg.CAS,
		dispatcher:        cfg.Dispatcher,
		requesterNodeID:   cfg.RequesterNodeID,
		requesterPeerAddr: cfg.RequesterPeerAddr,
		execEnabled:       cfg.ExecEnabled && cfg.Dispatcher != nil,
		ops:               make(map[string]*inFlightOp),
		outputPeers:       make(map[string]string, 1024),
	}, nil
}

func (s *Server) rememberOutputPeers(ar *re.ActionResult, peerAddr string) {
	if peerAddr == "" || ar == nil {
		return
	}
	digests := collectPackedActionOutputs(ar)
	if len(digests) == 0 {
		return
	}
	s.outputPeersMu.Lock()
	if len(s.outputPeers)+len(digests) > maxOutputPeerEntries {
		clear(s.outputPeers)
	}
	for _, d := range digests {
		s.outputPeers[digestKey(d)] = peerAddr
	}
	s.outputPeersMu.Unlock()
}

func (s *Server) lookupOutputPeer(d *re.Digest) string {
	if d == nil {
		return ""
	}
	s.outputPeersMu.RLock()
	peer := s.outputPeers[digestKey(d)]
	s.outputPeersMu.RUnlock()
	return peer
}

// NewGRPCServer creates a configured gRPC server with all REAPI v2 services
// registered.
func (s *Server) NewGRPCServer() *grpc.Server {
	gs := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxGRPCMsgBytes),
		grpc.MaxSendMsgSize(maxGRPCMsgBytes),
		grpc.MaxConcurrentStreams(2048),
		// Chromium siso and Bazel send aggressive HTTP/2 keepalive pings even
		// with no active streams; Go gRPC's default MinTime (5m) triggers
		// GOAWAY ENHANCE_YOUR_CALM ("too_many_pings") mid-build.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             1 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    2 * time.Minute,
			Timeout: 20 * time.Second,
		}),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			defer s.trackRPC()()
			return handler(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			defer s.trackRPC()()
			return handler(srv, ss)
		}),
	)
	re.RegisterCapabilitiesServer(gs, s)
	re.RegisterActionCacheServer(gs, s)
	re.RegisterContentAddressableStorageServer(gs, s)
	re.RegisterExecutionServer(gs, s)
	bytestream.RegisterByteStreamServer(gs, s)
	return gs
}

// Serve serves the REAPI v2 gRPC server on ln until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	gs := s.NewGRPCServer()
	go func() {
		<-ctx.Done()
		gs.GracefulStop()
	}()
	err := gs.Serve(ln)
	if errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// ---- Capabilities ----------------------------------------------------------

func (s *Server) GetCapabilities(_ context.Context, _ *re.GetCapabilitiesRequest) (*re.ServerCapabilities, error) {
	caps := &re.ServerCapabilities{
		CacheCapabilities: &re.CacheCapabilities{
			DigestFunctions: []re.DigestFunction_Value{re.DigestFunction_SHA256},
			ActionCacheUpdateCapabilities: &re.ActionCacheUpdateCapabilities{
				UpdateEnabled: true,
			},
			CachePriorityCapabilities: &re.PriorityCapabilities{
				Priorities: []*re.PriorityCapabilities_PriorityRange{{MinPriority: -100, MaxPriority: 100}},
			},
			MaxBatchTotalSizeBytes:      maxBatchTotalBytes,
			SymlinkAbsolutePathStrategy: re.SymlinkAbsolutePathStrategy_ALLOWED,
			SupportedCompressors: []re.Compressor_Value{
				re.Compressor_IDENTITY,
				re.Compressor_ZSTD,
				re.Compressor_DEFLATE,
			},
			SupportedBatchUpdateCompressors: []re.Compressor_Value{
				re.Compressor_IDENTITY,
				re.Compressor_ZSTD,
				re.Compressor_DEFLATE,
			},
		},
		ExecutionCapabilities: &re.ExecutionCapabilities{
			DigestFunction:  re.DigestFunction_SHA256,
			ExecEnabled:     s.execEnabled,
			DigestFunctions: []re.DigestFunction_Value{re.DigestFunction_SHA256},
		},
		LowApiVersion:  &semver.SemVer{Major: 2, Minor: 0},
		HighApiVersion: &semver.SemVer{Major: 2, Minor: 3},
	}
	return caps, nil
}

// ---- ActionCache -----------------------------------------------------------

func (s *Server) GetActionResult(ctx context.Context, req *re.GetActionResultRequest) (*re.ActionResult, error) {
	if err := ValidateDigest(req.GetActionDigest()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid action digest: %v", err)
	}
	ar, err := s.cas.GetActionResult(ctx, req.GetInstanceName(), req.GetActionDigest())
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, status.Error(codes.NotFound, "action result not found")
		}
		return nil, status.Errorf(codes.Internal, "get action result: %v", err)
	}
	out := proto.Clone(ar).(*re.ActionResult)
	if req.GetInlineStdout() && len(out.StdoutRaw) == 0 && out.StdoutDigest != nil && out.StdoutDigest.SizeBytes <= maxInlineFileBytes {
		if b, err := s.cas.GetBytes(ctx, out.StdoutDigest); err == nil {
			out.StdoutRaw = b
		}
	}
	if req.GetInlineStderr() && len(out.StderrRaw) == 0 && out.StderrDigest != nil && out.StderrDigest.SizeBytes <= maxInlineFileBytes {
		if b, err := s.cas.GetBytes(ctx, out.StderrDigest); err == nil {
			out.StderrRaw = b
		}
	}
	if len(req.GetInlineOutputFiles()) > 0 {
		want := make(map[string]struct{}, len(req.GetInlineOutputFiles()))
		for _, p := range req.GetInlineOutputFiles() {
			want[p] = struct{}{}
		}
		for _, of := range out.OutputFiles {
			if _, ok := want[of.Path]; ok && len(of.Contents) == 0 && of.Digest != nil && of.Digest.SizeBytes <= maxInlineFileBytes {
				if b, err := s.cas.GetBytes(ctx, of.Digest); err == nil {
					of.Contents = b
				}
			}
		}
	}
	return out, nil
}

func (s *Server) UpdateActionResult(ctx context.Context, req *re.UpdateActionResultRequest) (*re.ActionResult, error) {
	if err := ValidateDigest(req.GetActionDigest()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid action digest: %v", err)
	}
	if req.GetActionResult() == nil {
		return nil, status.Error(codes.InvalidArgument, "action_result is required")
	}
	if err := s.cas.PutActionResult(ctx, req.GetInstanceName(), req.GetActionDigest(), req.GetActionResult()); err != nil {
		return nil, status.Errorf(codes.Internal, "update action result: %v", err)
	}
	return req.GetActionResult(), nil
}

// ---- ContentAddressableStorage ---------------------------------------------

func (s *Server) FindMissingBlobs(ctx context.Context, req *re.FindMissingBlobsRequest) (*re.FindMissingBlobsResponse, error) {
	missing, err := s.cas.FindMissing(ctx, req.GetBlobDigests())
	if err != nil {
		return nil, status.Errorf(casErrorCode(err), "find missing blobs: %v", err)
	}
	return &re.FindMissingBlobsResponse{MissingBlobDigests: missing}, nil
}

func (s *Server) BatchUpdateBlobs(ctx context.Context, req *re.BatchUpdateBlobsRequest) (*re.BatchUpdateBlobsResponse, error) {
	reqs := req.GetRequests()
	responses := make([]*re.BatchUpdateBlobsResponse_Response, len(reqs))
	if len(reqs) == 0 {
		return &re.BatchUpdateBlobsResponse{Responses: responses}, nil
	}
	if s.cas.HasPackedCAS() {
		// Group-commit path: decompress up front and send one batched RPC to
		// cladefsd Packed CAS instead of N individual RPCs.
		var (
			items []PackedBlobItem
			idxs  []int
		)
		for i, r := range reqs {
			data, err := decompressBytes(r.GetCompressor(), r.GetData())
			if err != nil {
				responses[i] = &re.BatchUpdateBlobsResponse_Response{
					Digest: r.GetDigest(),
					Status: &rpcstatus.Status{Code: int32(codes.InvalidArgument), Message: err.Error()},
				}
				continue
			}
			items = append(items, PackedBlobItem{Digest: r.GetDigest(), Data: data})
			idxs = append(idxs, i)
		}
		if len(items) > 0 {
			sts := s.cas.BatchPutBytes(ctx, items)
			for j, st := range sts {
				responses[idxs[j]] = &re.BatchUpdateBlobsResponse_Response{
					Digest: items[j].Digest,
					Status: &rpcstatus.Status{Code: int32(st.Code), Message: st.Message},
				}
			}
		}
		return &re.BatchUpdateBlobsResponse{Responses: responses}, nil
	}
	workers := min(len(reqs), batchBlobConcurrency)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, r := range reqs {
		if ctx.Err() != nil {
			responses[i] = &re.BatchUpdateBlobsResponse_Response{
				Digest: r.GetDigest(),
				Status: &rpcstatus.Status{Code: int32(codes.Canceled), Message: ctx.Err().Error()},
			}
			continue
		}
		select {
		case <-ctx.Done():
			responses[i] = &re.BatchUpdateBlobsResponse_Response{
				Digest: r.GetDigest(),
				Status: &rpcstatus.Status{Code: int32(codes.Canceled), Message: ctx.Err().Error()},
			}
			continue
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(idx int, itemReq *re.BatchUpdateBlobsRequest_Request) {
			defer wg.Done()
			defer func() { <-sem }()
			item := &re.BatchUpdateBlobsResponse_Response{Digest: itemReq.GetDigest()}
			data, err := decompressBytes(itemReq.GetCompressor(), itemReq.GetData())
			if err != nil {
				item.Status = &rpcstatus.Status{Code: int32(codes.InvalidArgument), Message: err.Error()}
				responses[idx] = item
				return
			}
			if _, err := s.cas.PutBytes(ctx, itemReq.GetDigest(), data); err != nil {
				code := codes.InvalidArgument
				if errors.Is(err, context.Canceled) {
					code = codes.Canceled
				} else if errors.Is(err, context.DeadlineExceeded) {
					code = codes.DeadlineExceeded
				}
				item.Status = &rpcstatus.Status{Code: int32(code), Message: err.Error()}
				responses[idx] = item
				return
			}
			item.Status = &rpcstatus.Status{Code: int32(codes.OK)}
			responses[idx] = item
		}(i, r)
	}
	wg.Wait()
	return &re.BatchUpdateBlobsResponse{Responses: responses}, nil
}

func (s *Server) BatchReadBlobs(ctx context.Context, req *re.BatchReadBlobsRequest) (*re.BatchReadBlobsResponse, error) {
	comp := pickCompressor(req.GetAcceptableCompressors())
	digests := req.GetDigests()
	responses := make([]*re.BatchReadBlobsResponse_Response, len(digests))
	if len(digests) == 0 {
		return &re.BatchReadBlobsResponse{Responses: responses}, nil
	}
	workers := min(len(digests), batchBlobConcurrency)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, d := range digests {
		if ctx.Err() != nil {
			responses[i] = &re.BatchReadBlobsResponse_Response{
				Digest: d,
				Status: &rpcstatus.Status{Code: int32(codes.Canceled), Message: ctx.Err().Error()},
			}
			continue
		}
		select {
		case <-ctx.Done():
			responses[i] = &re.BatchReadBlobsResponse_Response{
				Digest: d,
				Status: &rpcstatus.Status{Code: int32(codes.Canceled), Message: ctx.Err().Error()},
			}
			continue
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(idx int, dig *re.Digest) {
			defer wg.Done()
			defer func() { <-sem }()
			item := &re.BatchReadBlobsResponse_Response{Digest: dig}
			readCtx := ctx
			if peer := s.lookupOutputPeer(dig); peer != "" {
				readCtx = WithPeerHint(readCtx, peer)
			}
			raw, err := s.cas.GetBytes(readCtx, dig)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					item.Status = &rpcstatus.Status{Code: int32(codes.NotFound), Message: "blob not found"}
				} else if errors.Is(err, context.Canceled) {
					item.Status = &rpcstatus.Status{Code: int32(codes.Canceled), Message: err.Error()}
				} else if errors.Is(err, context.DeadlineExceeded) {
					item.Status = &rpcstatus.Status{Code: int32(codes.DeadlineExceeded), Message: err.Error()}
				} else {
					item.Status = &rpcstatus.Status{Code: int32(codes.Internal), Message: err.Error()}
				}
				responses[idx] = item
				return
			}
			outData, outComp, err := compressBytes(comp, raw)
			if err != nil {
				item.Status = &rpcstatus.Status{Code: int32(codes.Internal), Message: err.Error()}
				responses[idx] = item
				return
			}
			item.Data = outData
			item.Compressor = outComp
			item.Status = &rpcstatus.Status{Code: int32(codes.OK)}
			responses[idx] = item
		}(i, d)
	}
	wg.Wait()
	return &re.BatchReadBlobsResponse{Responses: responses}, nil
}

func (s *Server) GetTree(req *re.GetTreeRequest, stream re.ContentAddressableStorage_GetTreeServer) error {
	ctx := stream.Context()
	if err := ValidateDigest(req.GetRootDigest()); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid root digest: %v", err)
	}
	var dirs []*re.Directory
	seen := make(map[string]struct{})
	queue := []*re.Digest{req.GetRootDigest()}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		k := fmt.Sprintf("%s/%d", cur.Hash, cur.SizeBytes)
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		dir, err := s.cas.GetDirectory(ctx, cur)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return status.Errorf(codes.NotFound, "directory %s not found", cur.Hash)
			}
			if errors.Is(err, ErrInvalidDirectory) {
				return status.Errorf(codes.DataLoss, "%v", err)
			}
			return status.Errorf(codes.Internal, "read directory %s: %v", cur.Hash, err)
		}
		dirs = append(dirs, dir)
		for _, sub := range dir.Directories {
			if sub.Digest != nil {
				queue = append(queue, sub.Digest)
			}
		}
		if len(dirs) >= 64 {
			if err := stream.Send(&re.GetTreeResponse{Directories: dirs}); err != nil {
				return err
			}
			dirs = nil
		}
	}
	if len(dirs) > 0 {
		if err := stream.Send(&re.GetTreeResponse{Directories: dirs}); err != nil {
			return err
		}
	}
	return nil
}

// ---- ByteStream ------------------------------------------------------------

type parsedResource struct {
	instance   string
	compressor re.Compressor_Value
	digest     *re.Digest
}

// parseReadResource parses:
//
//	[<instance>/]blobs/<hash>/<size>
//	[<instance>/]compressed-blobs/<compressor>/<hash>/<size>
func parseReadResource(name string) (parsedResource, error) {
	parts := strings.Split(strings.TrimPrefix(name, "/"), "/")
	for i := 0; i < len(parts); i++ {
		if parts[i] == "blobs" && i+2 < len(parts) {
			sz, err := strconv.ParseInt(parts[i+2], 10, 64)
			if err != nil {
				return parsedResource{}, fmt.Errorf("invalid blob size in %q", name)
			}
			d := &re.Digest{Hash: parts[i+1], SizeBytes: sz}
			if err := ValidateDigest(d); err != nil {
				return parsedResource{}, err
			}
			return parsedResource{
				instance:   strings.Join(parts[:i], "/"),
				compressor: re.Compressor_IDENTITY,
				digest:     d,
			}, nil
		}
		if parts[i] == "compressed-blobs" && i+3 < len(parts) {
			comp, err := parseCompressorName(parts[i+1])
			if err != nil {
				return parsedResource{}, err
			}
			sz, err := strconv.ParseInt(parts[i+3], 10, 64)
			if err != nil {
				return parsedResource{}, fmt.Errorf("invalid compressed blob size in %q", name)
			}
			d := &re.Digest{Hash: parts[i+2], SizeBytes: sz}
			if err := ValidateDigest(d); err != nil {
				return parsedResource{}, err
			}
			return parsedResource{
				instance:   strings.Join(parts[:i], "/"),
				compressor: comp,
				digest:     d,
			}, nil
		}
	}
	return parsedResource{}, fmt.Errorf("unrecognized bytestream read resource %q", name)
}

// parseWriteResource parses:
//
//	[<instance>/]uploads/<uuid>/blobs/<hash>/<size>[/<optional>]
//	[<instance>/]uploads/<uuid>/compressed-blobs/<compressor>/<hash>/<size>[/<optional>]
func parseWriteResource(name string) (parsedResource, error) {
	parts := strings.Split(strings.TrimPrefix(name, "/"), "/")
	for i := 0; i < len(parts); i++ {
		if parts[i] == "uploads" && i+4 < len(parts) {
			instance := strings.Join(parts[:i], "/")
			kind := parts[i+2]
			if kind == "blobs" && i+4 < len(parts) {
				sz, err := strconv.ParseInt(parts[i+4], 10, 64)
				if err != nil {
					return parsedResource{}, fmt.Errorf("invalid upload blob size in %q", name)
				}
				d := &re.Digest{Hash: parts[i+3], SizeBytes: sz}
				if err := ValidateDigest(d); err != nil {
					return parsedResource{}, err
				}
				return parsedResource{
					instance:   instance,
					compressor: re.Compressor_IDENTITY,
					digest:     d,
				}, nil
			}
			if kind == "compressed-blobs" && i+5 < len(parts) {
				comp, err := parseCompressorName(parts[i+3])
				if err != nil {
					return parsedResource{}, err
				}
				sz, err := strconv.ParseInt(parts[i+5], 10, 64)
				if err != nil {
					return parsedResource{}, fmt.Errorf("invalid compressed upload blob size in %q", name)
				}
				d := &re.Digest{Hash: parts[i+4], SizeBytes: sz}
				if err := ValidateDigest(d); err != nil {
					return parsedResource{}, err
				}
				return parsedResource{
					instance:   instance,
					compressor: comp,
					digest:     d,
				}, nil
			}
		}
	}
	return parsedResource{}, fmt.Errorf("unrecognized bytestream write resource %q", name)
}

func parseCompressorName(s string) (re.Compressor_Value, error) {
	switch strings.ToLower(s) {
	case "identity":
		return re.Compressor_IDENTITY, nil
	case "zstd":
		return re.Compressor_ZSTD, nil
	case "deflate":
		return re.Compressor_DEFLATE, nil
	default:
		return re.Compressor_IDENTITY, fmt.Errorf("unsupported compressor %q", s)
	}
}

func (s *Server) Read(req *bytestream.ReadRequest, stream bytestream.ByteStream_ReadServer) error {
	ctx := stream.Context()
	if req.GetReadOffset() < 0 || req.GetReadLimit() < 0 {
		return status.Error(codes.InvalidArgument, "read_offset and read_limit must be non-negative")
	}
	res, err := parseReadResource(req.GetResourceName())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	readCtx := ctx
	if peer := s.lookupOutputPeer(res.digest); peer != "" {
		readCtx = WithPeerHint(readCtx, peer)
	}
	rc, err := s.cas.Open(readCtx, res.digest)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return status.Error(codes.NotFound, "blob not found")
		}
		return status.Errorf(codes.Internal, "open blob: %v", err)
	}
	defer rc.Close()

	var reader io.Reader = rc
	if res.compressor != re.Compressor_IDENTITY {
		pr, pw := io.Pipe()
		go func() {
			err := compressStream(res.compressor, pw, rc)
			_ = pw.CloseWithError(err)
		}()
		defer pr.Close()
		reader = pr
	}

	if req.GetReadOffset() > 0 {
		if rs, ok := reader.(io.Seeker); ok && res.compressor == re.Compressor_IDENTITY {
			if req.GetReadOffset() > res.digest.SizeBytes {
				return status.Error(codes.OutOfRange, "read_offset exceeds blob size")
			}
			if _, err := rs.Seek(req.GetReadOffset(), io.SeekStart); err != nil {
				return status.Errorf(codes.Internal, "seek blob: %v", err)
			}
		} else {
			skipped, err := io.CopyN(io.Discard, reader, req.GetReadOffset())
			if err != nil && !errors.Is(err, io.EOF) {
				return status.Errorf(codes.Internal, "skip offset: %v", err)
			}
			if skipped < req.GetReadOffset() {
				return status.Error(codes.OutOfRange, "read_offset exceeds stream length")
			}
		}
	}

	if req.GetReadLimit() > 0 {
		reader = io.LimitReader(reader, req.GetReadLimit())
	}

	buf := make([]byte, streamChunkBytes)
	sentAny := false
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			sentAny = true
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if serr := stream.Send(&bytestream.ReadResponse{Data: chunk}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) {
			if !sentAny {
				if serr := stream.Send(&bytestream.ReadResponse{}); serr != nil {
					return serr
				}
			}
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Internal, "read blob stream: %v", err)
		}
	}
}

func (s *Server) Write(stream bytestream.ByteStream_WriteServer) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return status.Error(codes.InvalidArgument, "empty bytestream write")
		}
		return err
	}
	res, err := parseWriteResource(first.GetResourceName())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if first.GetWriteOffset() != 0 {
		return status.Errorf(codes.InvalidArgument, "non-zero initial write_offset %d unsupported", first.GetWriteOffset())
	}

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		var r io.Reader = pr
		var closer io.Closer
		switch res.compressor {
		case re.Compressor_IDENTITY:
		case re.Compressor_ZSTD:
			dec, derr := zstd.NewReader(pr)
			if derr != nil {
				_ = pr.CloseWithError(derr)
				errCh <- derr
				return
			}
			r = dec
			closer = io.NopCloser(nil)
			defer dec.Close()
		case re.Compressor_DEFLATE:
			fl := flate.NewReader(pr)
			r = fl
			closer = fl
		default:
			derr := fmt.Errorf("unsupported compressor %v", res.compressor)
			_ = pr.CloseWithError(derr)
			errCh <- derr
			return
		}
		perr := s.cas.PutReader(ctx, res.digest, r)
		if closer != nil {
			_ = closer.Close()
		}
		// Drain any trailing bytes on error so writer unblocks cleanly.
		if perr != nil {
			_ = pr.CloseWithError(perr)
		}
		errCh <- perr
	}()

	var wireOffset int64
	writeChunk := func(msg *bytestream.WriteRequest) (bool, error) {
		if msg.GetWriteOffset() != wireOffset {
			return false, status.Errorf(codes.InvalidArgument, "write_offset mismatch: got %d, want %d", msg.GetWriteOffset(), wireOffset)
		}
		if len(msg.GetData()) > 0 {
			if _, werr := pw.Write(msg.GetData()); werr != nil {
				return false, status.Errorf(codes.InvalidArgument, "write stream failed: %v", werr)
			}
			wireOffset += int64(len(msg.GetData()))
		}
		return msg.GetFinishWrite(), nil
	}

	finished, werr := writeChunk(first)
	if werr != nil {
		_ = pw.CloseWithError(werr)
		<-errCh
		return werr
	}
	for !finished {
		msg, rerr := stream.Recv()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			_ = pw.CloseWithError(rerr)
			<-errCh
			return rerr
		}
		finished, werr = writeChunk(msg)
		if werr != nil {
			_ = pw.CloseWithError(werr)
			<-errCh
			return werr
		}
	}
	_ = pw.Close()
	if perr := <-errCh; perr != nil {
		return status.Errorf(casErrorCode(perr), "commit blob %s/%d: %v", res.digest.Hash, res.digest.SizeBytes, perr)
	}
	committed := res.digest.SizeBytes
	if res.compressor != re.Compressor_IDENTITY {
		// Per REAPI v2.1 ByteStream spec, compressed uploads MUST return -1
		// upon completion.
		committed = -1
	}
	return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: committed})
}

func (s *Server) QueryWriteStatus(_ context.Context, req *bytestream.QueryWriteStatusRequest) (*bytestream.QueryWriteStatusResponse, error) {
	res, err := parseWriteResource(req.GetResourceName())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if s.cas.ExistsLocal(res.digest) {
		committed := res.digest.SizeBytes
		if res.compressor != re.Compressor_IDENTITY {
			committed = -1
		}
		return &bytestream.QueryWriteStatusResponse{CommittedSize: committed, Complete: true}, nil
	}
	return &bytestream.QueryWriteStatusResponse{CommittedSize: 0, Complete: false}, nil
}

// ---- Execution -------------------------------------------------------------

func (s *Server) Execute(req *re.ExecuteRequest, stream re.Execution_ExecuteServer) error {
	ctx := stream.Context()
	if !s.execEnabled {
		return status.Error(codes.Unimplemented, "remote execution is disabled on this Hotbed worker")
	}
	actionDigest := req.GetActionDigest()
	if err := ValidateDigest(actionDigest); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid action digest: %v", err)
	}

	actionBytes, err := s.cas.GetBytes(ctx, actionDigest)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return missingBlobsGRPCError([]string{missingBlobSubject(actionDigest)}, fmt.Sprintf("missing Action blob %s/%d in CAS", actionDigest.Hash, actionDigest.SizeBytes))
		}
		return status.Errorf(codes.Internal, "load Action %s: %v", actionDigest.Hash, err)
	}
	var action re.Action
	if err := proto.Unmarshal(actionBytes, &action); err != nil {
		return status.Errorf(codes.InvalidArgument, "unmarshal Action %s: %v", actionDigest.Hash, err)
	}

	opName := newOperationName(req.GetInstanceName())

	// Fast path: check Action Cache locally / in R2 before touching the controller.
	if !req.GetSkipCacheLookup() && !action.GetDoNotCache() {
		if cached, err := s.cas.GetActionResult(ctx, req.GetInstanceName(), actionDigest); err == nil {
			op, err := buildCompletedOp(opName, actionDigest, cached, true, nil)
			if err != nil {
				return status.Errorf(codes.Internal, "build cached execute response: %v", err)
			}
			return stream.Send(op)
		}
	}

	// Load Command to extract target platform constraints and timeout.
	cmdBytes, err := s.cas.GetBytes(ctx, action.GetCommandDigest())
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return missingBlobsGRPCError([]string{missingBlobSubject(action.GetCommandDigest())}, fmt.Sprintf("missing Command blob %s/%d in CAS", action.GetCommandDigest().GetHash(), action.GetCommandDigest().GetSizeBytes()))
		}
		return status.Errorf(codes.Internal, "load Command: %v", err)
	}
	var cmd re.Command
	if err := proto.Unmarshal(cmdBytes, &cmd); err != nil {
		return status.Errorf(codes.InvalidArgument, "unmarshal Command: %v", err)
	}

	plat := extractPlatform(&action, &cmd)
	var timeoutSec int32
	if action.GetTimeout() != nil {
		timeoutSec = int32(action.GetTimeout().GetSeconds())
		if timeoutSec <= 0 && action.GetTimeout().GetNanos() > 0 {
			timeoutSec = 1
		}
	}

	op := &inFlightOp{name: opName, action: actionDigest}
	s.opsMu.Lock()
	s.ops[opName] = op
	s.opsMu.Unlock()
	defer func() {
		s.opsMu.Lock()
		delete(s.ops, opName)
		s.opsMu.Unlock()
	}()

	queuedOp, err := buildStageOp(opName, actionDigest, re.ExecutionStage_QUEUED)
	if err != nil {
		return status.Errorf(codes.Internal, "build queued op: %v", err)
	}
	op.publish(queuedOp, false, nil)
	if err := stream.Send(queuedOp); err != nil {
		return err
	}

	execOp, err := buildStageOp(opName, actionDigest, re.ExecutionStage_EXECUTING)
	if err == nil {
		op.publish(execOp, false, nil)
		if serr := stream.Send(execOp); serr != nil {
			return serr
		}
	}

	var reqPeerAddr string
	if s.requesterPeerAddr != nil {
		reqPeerAddr = s.requesterPeerAddr()
	}
	dispatchReq := &pb.RunREAPIActionRequest{
		InstanceName:      req.GetInstanceName(),
		ActionDigestHash:  actionDigest.Hash,
		ActionDigestSize:  actionDigest.SizeBytes,
		SkipCacheLookup:   req.GetSkipCacheLookup(),
		DoNotCache:        action.GetDoNotCache(),
		OsFamily:          plat.OSFamily,
		Isa:               plat.ISA,
		ContainerImage:    plat.ContainerImage,
		TimeoutSeconds:    timeoutSec,
		RequesterNodeId:   s.requesterNodeID,
		RequesterPeerAddr: reqPeerAddr,
		PackedCas:         s.cas.HasPackedCAS(),
	}
	if len(actionBytes) <= maxInlineFileBytes {
		dispatchReq.ActionProto = actionBytes
	}
	if len(cmdBytes) <= maxInlineFileBytes {
		dispatchReq.CommandProto = cmdBytes
	}

	resp, err := s.dispatcher.Dispatch(ctx, dispatchReq)
	if err != nil {
		op.publish(nil, true, err)
		if _, ok := status.FromError(err); ok {
			return err
		}
		return status.Errorf(codes.Unavailable, "dispatch REAPI action: %v", err)
	}

	var ar re.ActionResult
	if len(resp.GetActionResultProto()) > 0 {
		if err := proto.Unmarshal(resp.GetActionResultProto(), &ar); err != nil {
			err = status.Errorf(codes.Internal, "unmarshal dispatched ActionResult: %v", err)
			op.publish(nil, true, err)
			return err
		}
	}

	var rpcErr *rpcstatus.Status
	if resp.GetGrpcCode() != 0 {
		rpcErr = &rpcstatus.Status{
			Code:    resp.GetGrpcCode(),
			Message: resp.GetGrpcMessage(),
		}
		if len(resp.GetMissingBlobs()) > 0 {
			for _, subj := range resp.GetMissingBlobs() {
				s.cas.ForgetRemoteSubject(subj)
			}
			if pfAny, perr := anypb.New(buildMissingPreconditionFailure(resp.GetMissingBlobs())); perr == nil {
				rpcErr.Details = []*anypb.Any{pfAny}
			}
		}
	} else if !s.executedHere(resp) {
		if wp := resp.GetWorkerPeerAddr(); wp != "" {
			s.rememberOutputPeers(&ar, wp)
		}
		// Warm requester's L1 with small outputs inlined by the executing worker
		// so siso's immediate BatchReadBlobs/ByteStream.Read of .d and small .o
		// files hits L1 in 0ms without a cross-region R2 round-trip.
		for _, ib := range resp.GetInlineOutputs() {
			d := &re.Digest{Hash: ib.GetHash(), SizeBytes: ib.GetSizeBytes()}
			if err := s.cas.CacheBlobLocal(d, ib.GetData()); err != nil {
				slog.Warn("REAPI: cache inline output locally", "digest", ib.GetHash(), "err", err)
			}
		}
		if ar.ExitCode == 0 && !action.GetDoNotCache() && !resp.GetCachedResult() {
			// The executing worker already wrote this result through to R2; only
			// warm this node's L1 so its next lookup is local. (When this node
			// executed it, its executor wrote both tiers already.)
			if err := s.cas.CacheActionResultLocal(req.GetInstanceName(), actionDigest, &ar); err != nil {
				slog.Warn("REAPI: cache dispatched ActionResult locally", "action", actionDigest.Hash, "err", err)
			}
		}
	}

	doneOp, err := buildCompletedOp(opName, actionDigest, &ar, resp.GetCachedResult(), rpcErr)
	if err != nil {
		op.publish(nil, true, err)
		return status.Errorf(codes.Internal, "build completed op: %v", err)
	}
	op.publish(doneOp, true, nil)
	return stream.Send(doneOp)
}

// executedHere reports whether resp came from this node's own executor.
func (s *Server) executedHere(resp *pb.RunREAPIActionResponse) bool {
	return s.requesterNodeID != "" && resp.GetWorkerNodeId() == s.requesterNodeID
}

func (s *Server) WaitExecution(req *re.WaitExecutionRequest, stream re.Execution_WaitExecutionServer) error {
	s.opsMu.Lock()
	op, ok := s.ops[req.GetName()]
	s.opsMu.Unlock()
	if !ok {
		return status.Errorf(codes.NotFound, "execution operation %q not found", req.GetName())
	}
	latest, done, err, ch := op.watch()
	if latest != nil {
		if serr := stream.Send(latest); serr != nil {
			return serr
		}
	}
	if done {
		return err
	}
	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case msg, open := <-ch:
			if !open {
				op.mu.Lock()
				finalErr := op.err
				op.mu.Unlock()
				return finalErr
			}
			if msg != nil {
				if serr := stream.Send(msg); serr != nil {
					return serr
				}
			}
		}
	}
}

func newOperationName(instance string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	if instance == "" {
		return "operations/" + id
	}
	return strings.TrimRight(instance, "/") + "/operations/" + id
}

func buildStageOp(name string, actionDigest *re.Digest, stage re.ExecutionStage_Value) (*longrunningpb.Operation, error) {
	meta, err := anypb.New(&re.ExecuteOperationMetadata{
		Stage:        stage,
		ActionDigest: actionDigest,
	})
	if err != nil {
		return nil, err
	}
	return &longrunningpb.Operation{
		Name:     name,
		Metadata: meta,
		Done:     false,
	}, nil
}

func buildMissingPreconditionFailure(subjects []string) *errdetails.PreconditionFailure {
	violations := make([]*errdetails.PreconditionFailure_Violation, 0, len(subjects))
	for _, subj := range subjects {
		if subj == "" {
			continue
		}
		violations = append(violations, &errdetails.PreconditionFailure_Violation{
			Type:    "MISSING",
			Subject: subj,
		})
	}
	return &errdetails.PreconditionFailure{Violations: violations}
}

func missingBlobsGRPCError(subjects []string, msg string) error {
	st := status.New(codes.FailedPrecondition, msg)
	if detailed, err := st.WithDetails(buildMissingPreconditionFailure(subjects)); err == nil {
		return detailed.Err()
	}
	return st.Err()
}

func buildCompletedOp(name string, actionDigest *re.Digest, result *re.ActionResult, cached bool, execStatus *rpcstatus.Status) (*longrunningpb.Operation, error) {
	meta, err := anypb.New(&re.ExecuteOperationMetadata{
		Stage:        re.ExecutionStage_COMPLETED,
		ActionDigest: actionDigest,
	})
	if err != nil {
		return nil, err
	}
	if execStatus == nil {
		execStatus = &rpcstatus.Status{Code: int32(codes.OK)}
	}
	respAny, err := anypb.New(&re.ExecuteResponse{
		Result:       result,
		CachedResult: cached,
		Status:       execStatus,
	})
	if err != nil {
		return nil, err
	}
	return &longrunningpb.Operation{
		Name:     name,
		Metadata: meta,
		Done:     true,
		Result:   &longrunningpb.Operation_Response{Response: respAny},
	}, nil
}

// ---- Compression helpers ---------------------------------------------------

func pickCompressor(acceptable []re.Compressor_Value) re.Compressor_Value {
	for _, c := range acceptable {
		if c == re.Compressor_ZSTD {
			return re.Compressor_ZSTD
		}
	}
	for _, c := range acceptable {
		if c == re.Compressor_DEFLATE {
			return re.Compressor_DEFLATE
		}
	}
	return re.Compressor_IDENTITY
}

func compressBytes(comp re.Compressor_Value, raw []byte) ([]byte, re.Compressor_Value, error) {
	switch comp {
	case re.Compressor_IDENTITY:
		return raw, re.Compressor_IDENTITY, nil
	case re.Compressor_ZSTD:
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			return nil, re.Compressor_IDENTITY, err
		}
		out := enc.EncodeAll(raw, make([]byte, 0, len(raw)))
		_ = enc.Close()
		return out, re.Compressor_ZSTD, nil
	case re.Compressor_DEFLATE:
		var buf bytes.Buffer
		w, err := flate.NewWriter(&buf, flate.DefaultCompression)
		if err != nil {
			return nil, re.Compressor_IDENTITY, err
		}
		if _, err := w.Write(raw); err != nil {
			_ = w.Close()
			return nil, re.Compressor_IDENTITY, err
		}
		if err := w.Close(); err != nil {
			return nil, re.Compressor_IDENTITY, err
		}
		return buf.Bytes(), re.Compressor_DEFLATE, nil
	default:
		return raw, re.Compressor_IDENTITY, nil
	}
}

func decompressBytes(comp re.Compressor_Value, data []byte) ([]byte, error) {
	switch comp {
	case re.Compressor_IDENTITY:
		return data, nil
	case re.Compressor_ZSTD:
		dec, err := zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		return dec.DecodeAll(data, nil)
	case re.Compressor_DEFLATE:
		r := flate.NewReader(bytes.NewReader(data))
		defer r.Close()
		return io.ReadAll(r)
	default:
		return nil, fmt.Errorf("unsupported compressor %v", comp)
	}
}

func compressStream(comp re.Compressor_Value, dst io.Writer, src io.Reader) error {
	switch comp {
	case re.Compressor_ZSTD:
		w, err := zstd.NewWriter(dst)
		if err != nil {
			return err
		}
		if _, err := io.Copy(w, src); err != nil {
			_ = w.Close()
			return err
		}
		return w.Close()
	case re.Compressor_DEFLATE:
		w, err := flate.NewWriter(dst, flate.DefaultCompression)
		if err != nil {
			return err
		}
		if _, err := io.Copy(w, src); err != nil {
			_ = w.Close()
			return err
		}
		return w.Close()
	default:
		_, err := io.Copy(dst, src)
		return err
	}
}
