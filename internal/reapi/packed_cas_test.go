package reapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// fakePackedMesh simulates a multi-node cladefsd cladefs.cas.v1 cluster with
// per-node local packs (0ms R2 wait), direct peer-to-peer fetches via hint_peer
// + cluster mesh, explicit Flush() to a shared R2 pack store, post-pack
// durability barrier on Action Cache entries, and simulated peer loss.
type fakePackedMesh struct {
	mu       sync.Mutex
	nodes    map[string]*fakePackedNode // peerAddr -> node
	r2Blobs  map[string][]byte          // flushed packed blobs in R2
	r2AC     map[[32]byte][]byte        // flushed durable AC entries in R2
	r2Flushes atomic.Int32
}

func newFakePackedMesh() *fakePackedMesh {
	return &fakePackedMesh{
		nodes:   make(map[string]*fakePackedNode),
		r2Blobs: make(map[string][]byte),
		r2AC:    make(map[[32]byte][]byte),
	}
}

type pendingAC struct {
	raw     []byte
	outputs []string
}

type fakePackedNode struct {
	mesh        *fakePackedMesh
	peerAddr    string
	mu          sync.Mutex
	offline     bool
	unavail     bool
	localBlobs  map[string][]byte
	localAC     map[[32]byte]pendingAC
	hintHits    atomic.Int32
	peerGets    atomic.Int32
	r2Gets      atomic.Int32
	batchPuts   atomic.Int32
	putBlobs    atomic.Int32
}

func (m *fakePackedMesh) addNode(peerAddr string) *fakePackedNode {
	n := &fakePackedNode{
		mesh:       m,
		peerAddr:   peerAddr,
		localBlobs: make(map[string][]byte),
		localAC:    make(map[[32]byte]pendingAC),
	}
	m.mu.Lock()
	m.nodes[peerAddr] = n
	m.mu.Unlock()
	return n
}

func (n *fakePackedNode) setOffline(v bool) {
	n.mu.Lock()
	n.offline = v
	n.mu.Unlock()
}

func (n *fakePackedNode) setUnavailable(v bool) {
	n.mu.Lock()
	n.unavail = v
	n.mu.Unlock()
}

func (n *fakePackedNode) isOffline() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.offline
}

func (n *fakePackedNode) isUnavail() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.unavail
}

func (n *fakePackedNode) PutBlob(_ context.Context, d *re.Digest, data []byte) error {
	if n.isUnavail() {
		return ErrPackedCASUnavailable
	}
	n.putBlobs.Add(1)
	if int64(len(data)) > MaxPackedCASBlobBytes {
		return status.Error(codes.OutOfRange, "blob exceeds 48 MiB")
	}
	actual := DigestBytes(data)
	if actual.Hash != d.Hash || actual.SizeBytes != d.SizeBytes {
		return status.Error(codes.InvalidArgument, "digest mismatch")
	}
	n.mu.Lock()
	n.localBlobs[digestKey(d)] = append([]byte(nil), data...)
	n.mu.Unlock()
	return nil
}

func (n *fakePackedNode) BatchPutBlobs(ctx context.Context, items []PackedBlobItem) ([]PackedBlobStatus, error) {
	if n.isUnavail() {
		return nil, ErrPackedCASUnavailable
	}
	n.batchPuts.Add(1)
	out := make([]PackedBlobStatus, len(items))
	for i, it := range items {
		err := n.PutBlob(ctx, it.Digest, it.Data)
		if err != nil {
			out[i] = PackedBlobStatus{Digest: it.Digest, Code: status.Code(err), Message: err.Error()}
		} else {
			out[i] = PackedBlobStatus{Digest: it.Digest, Code: codes.OK}
		}
	}
	return out, nil
}

func (n *fakePackedNode) hasLocal(key string) ([]byte, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.offline {
		return nil, false
	}
	b, ok := n.localBlobs[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), b...), true
}

func (n *fakePackedNode) GetBlob(_ context.Context, d *re.Digest, hintPeer string) ([]byte, error) {
	if n.isUnavail() {
		return nil, ErrPackedCASUnavailable
	}
	key := digestKey(d)
	// 1. Local disk/memory
	if b, ok := n.hasLocal(key); ok {
		return b, nil
	}
	// 2. Hint peer directly
	if hintPeer != "" && hintPeer != n.peerAddr {
		n.mesh.mu.Lock()
		peer := n.mesh.nodes[hintPeer]
		n.mesh.mu.Unlock()
		if peer != nil {
			if b, ok := peer.hasLocal(key); ok {
				n.hintHits.Add(1)
				n.peerGets.Add(1)
				return b, nil
			}
		}
	}
	// 3. SipHash owner / peer mesh
	n.mesh.mu.Lock()
	peers := make([]*fakePackedNode, 0, len(n.mesh.nodes))
	for addr, p := range n.mesh.nodes {
		if addr != n.peerAddr {
			peers = append(peers, p)
		}
	}
	n.mesh.mu.Unlock()
	for _, p := range peers {
		if b, ok := p.hasLocal(key); ok {
			n.peerGets.Add(1)
			return b, nil
		}
	}
	// 4. Flushed R2 packs
	n.mesh.mu.Lock()
	rb, ok := n.mesh.r2Blobs[key]
	n.mesh.mu.Unlock()
	if ok {
		n.r2Gets.Add(1)
		return append([]byte(nil), rb...), nil
	}
	return nil, ErrNotFound
}

func (n *fakePackedNode) BatchGetBlobs(ctx context.Context, digests []*re.Digest, hintPeer string) ([]PackedBlobResult, error) {
	if n.isUnavail() {
		return nil, ErrPackedCASUnavailable
	}
	out := make([]PackedBlobResult, len(digests))
	for i, d := range digests {
		b, err := n.GetBlob(ctx, d, hintPeer)
		if errors.Is(err, ErrNotFound) {
			out[i] = PackedBlobResult{Digest: d, Code: codes.NotFound, Message: "not found"}
		} else if err != nil {
			out[i] = PackedBlobResult{Digest: d, Code: codes.Internal, Message: err.Error()}
		} else {
			out[i] = PackedBlobResult{Digest: d, Data: b, Code: codes.OK}
		}
	}
	return out, nil
}

func (n *fakePackedNode) FindMissingBlobs(ctx context.Context, digests []*re.Digest) ([]*re.Digest, error) {
	if n.isUnavail() {
		return nil, ErrPackedCASUnavailable
	}
	var missing []*re.Digest
	for _, d := range digests {
		if _, err := n.GetBlob(ctx, d, ""); errors.Is(err, ErrNotFound) {
			missing = append(missing, d)
		} else if err != nil {
			return nil, err
		}
	}
	return missing, nil
}

func (n *fakePackedNode) allOutputsExist(ctx context.Context, keys []string) bool {
	for _, k := range keys {
		// Parse "<hash>-<size>"
		var hash string
		var sz int64
		if _, err := fmt.Sscanf(k, "%64s", &hash); err != nil {
			return false
		}
		// Look up directly across mesh + R2.
		found := false
		n.mesh.mu.Lock()
		if _, ok := n.mesh.r2Blobs[k]; ok {
			found = true
		}
		peers := make([]*fakePackedNode, 0, len(n.mesh.nodes))
		for _, p := range n.mesh.nodes {
			peers = append(peers, p)
		}
		n.mesh.mu.Unlock()
		if !found {
			for _, p := range peers {
				if _, ok := p.hasLocal(k); ok {
					found = true
					break
				}
			}
		}
		_ = sz
		_ = ctx
		if !found {
			return false
		}
	}
	return true
}

func (n *fakePackedNode) GetActionResult(ctx context.Context, actionKey [32]byte) ([]byte, error) {
	if n.isUnavail() {
		return nil, ErrPackedCASUnavailable
	}
	// 1. Check live peer AC entries (owner peer) — only valid if outputs still exist!
	n.mesh.mu.Lock()
	peers := make([]*fakePackedNode, 0, len(n.mesh.nodes))
	for _, p := range n.mesh.nodes {
		peers = append(peers, p)
	}
	n.mesh.mu.Unlock()
	for _, p := range peers {
		p.mu.Lock()
		off := p.offline
		ent, ok := p.localAC[actionKey]
		p.mu.Unlock()
		if !off && ok {
			if n.allOutputsExist(ctx, ent.outputs) {
				return append([]byte(nil), ent.raw...), nil
			}
			return nil, ErrNotFound
		}
	}
	// 2. Flushed durable R2 AC (only populated after all referenced outputs reached R2!)
	n.mesh.mu.Lock()
	raw, ok := n.mesh.r2AC[actionKey]
	n.mesh.mu.Unlock()
	if ok {
		return append([]byte(nil), raw...), nil
	}
	return nil, ErrNotFound
}

func (n *fakePackedNode) PutActionResult(ctx context.Context, actionKey [32]byte, result []byte, outputs []*re.Digest) error {
	if n.isUnavail() {
		return ErrPackedCASUnavailable
	}
	keys := make([]string, 0, len(outputs))
	for _, d := range outputs {
		if d.SizeBytes > MaxPackedCASBlobBytes {
			return status.Error(codes.FailedPrecondition, "oversized output not in packed CAS")
		}
		if _, err := n.GetBlob(ctx, d, ""); err != nil {
			return status.Errorf(codes.FailedPrecondition, "missing output %s", d.Hash)
		}
		keys = append(keys, digestKey(d))
	}
	n.mu.Lock()
	n.localAC[actionKey] = pendingAC{
		raw:     append([]byte(nil), result...),
		outputs: keys,
	}
	n.mu.Unlock()
	return nil
}

// Flush models cladefsd's background packer: writes local packs to R2 first,
// then promotes pending AC entries whose outputs are all in R2.
func (n *fakePackedNode) Flush(_ context.Context) error {
	if n.isUnavail() {
		return ErrPackedCASUnavailable
	}
	n.mu.Lock()
	blobsCopy := make(map[string][]byte, len(n.localBlobs))
	for k, v := range n.localBlobs {
		blobsCopy[k] = append([]byte(nil), v...)
	}
	acCopy := make(map[[32]byte]pendingAC, len(n.localAC))
	for k, v := range n.localAC {
		acCopy[k] = v
	}
	n.mu.Unlock()

	n.mesh.mu.Lock()
	for k, v := range blobsCopy {
		n.mesh.r2Blobs[k] = v
	}
	for acKey, ent := range acCopy {
		allInR2 := true
		for _, okKey := range ent.outputs {
			if _, ok := n.mesh.r2Blobs[okKey]; !ok {
				allInR2 = false
				break
			}
		}
		if allInR2 {
			n.mesh.r2AC[acKey] = ent.raw
		}
	}
	n.mesh.r2Flushes.Add(1)
	n.mesh.mu.Unlock()
	return nil
}

func serveREAPIFull(t *testing.T, srv *Server) (re.ExecutionClient, re.ContentAddressableStorageClient, re.ActionCacheClient) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.Serve(ctx, ln) }()
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return re.NewExecutionClient(conn), re.NewContentAddressableStorageClient(conn), re.NewActionCacheClient(conn)
}

// Verifies two-worker peer blob transfer BEFORE any R2 flush:
// 1. Node A uploads inputs via BatchUpdateBlobs -> cladefsd Packed CAS (0 R2 PUTs).
// 2. Node B executes action with RequesterPeerAddr hint -> fetches inputs directly
//    from Node A via hint_peer (0 R2 GETs), writes 300 KiB output to Node B's
//    Packed CAS (0 R2 PUTs).
// 3. Node A reads the non-inlined 300 KiB output via BatchReadBlobs using the
//    remembered WorkerPeerAddr hint -> fetches directly from Node B (0 R2 GETs).
// 4. Clean Node C sees AC miss BEFORE Flush (never dangling!) and warm R2 AC hit
//    + readable output AFTER Flush!
func TestPackedCASTwoWorkerPeerTransferAndDurableActionCache(t *testing.T) {
	ctx := context.Background()
	mesh := newFakePackedMesh()
	directR2 := newMemObjectStore()

	nodeA := mesh.addNode("10.0.0.1:9185")
	nodeB := mesh.addNode("10.0.0.2:9185")
	nodeC := mesh.addNode("10.0.0.3:9185")

	casA, err := NewCAS(CASConfig{
		Dir:               t.TempDir(),
		Remote:            directR2,
		PackedCASProvider: func() PackedCAS { return nodeA },
	})
	if err != nil {
		t.Fatal(err)
	}
	casB, err := NewCAS(CASConfig{
		Dir:               t.TempDir(),
		Remote:            directR2,
		PackedCASProvider: func() PackedCAS { return nodeB },
	})
	if err != nil {
		t.Fatal(err)
	}
	casC, err := NewCAS(CASConfig{
		Dir:               t.TempDir(),
		Remote:            directR2,
		PackedCASProvider: func() PackedCAS { return nodeC },
	})
	if err != nil {
		t.Fatal(err)
	}

	execB := newTestExecutor(t, ExecutorConfig{
		CAS:      casB,
		NodeID:   "node-b",
		PeerAddr: func() string { return "10.0.0.2:9185" },
	})
	srvA, err := NewServer(ServerConfig{
		CAS:               casA,
		Dispatcher:        execB,
		RequesterNodeID:   "node-a",
		RequesterPeerAddr: func() string { return "10.0.0.1:9185" },
		ExecEnabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	execClient, casClient, _ := serveREAPIFull(t, srvA)

	// Upload input tree, Command, and Action via BatchUpdateBlobs on Node A.
	srcBytes := []byte("hello-from-node-a\n")
	srcDig := DigestBytes(srcBytes)
	rootRaw, _ := proto.Marshal(&re.Directory{
		Files: []*re.FileNode{{Name: "in.txt", Digest: srcDig}},
	})
	rootDig := DigestBytes(rootRaw)

	// Produce a 300 KiB output (> 256 KiB inline cap) so Node A must fetch it via WorkerPeerAddr hint!
	cmdRaw, _ := proto.Marshal(&re.Command{
		Arguments:   []string{"/bin/sh", "-c", "cat in.txt > small.d && dd if=/dev/zero bs=1024 count=300 2>/dev/null | tr '\\0' 'x' > big.o"},
		OutputPaths: []string{"small.d", "big.o"},
	})
	cmdDig := DigestBytes(cmdRaw)
	actRaw, _ := proto.Marshal(&re.Action{CommandDigest: cmdDig, InputRootDigest: rootDig})
	actDig := DigestBytes(actRaw)

	batchResp, err := casClient.BatchUpdateBlobs(ctx, &re.BatchUpdateBlobsRequest{
		InstanceName: "browsish",
		Requests: []*re.BatchUpdateBlobsRequest_Request{
			{Digest: srcDig, Data: srcBytes},
			{Digest: rootDig, Data: rootRaw},
			{Digest: cmdDig, Data: cmdRaw},
			{Digest: actDig, Data: actRaw},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range batchResp.Responses {
		if r.GetStatus().GetCode() != 0 {
			t.Fatalf("BatchUpdateBlobs item failed: %v", r)
		}
	}
	if nodeA.batchPuts.Load() != 1 {
		t.Fatalf("BatchUpdateBlobs should use cladefsd BatchPutBlobs once, got %d", nodeA.batchPuts.Load())
	}
	if directR2.puts.Load() != 0 {
		t.Fatalf("expected 0 direct R2 PUTs for <= 48 MiB blobs, got %d", directR2.puts.Load())
	}

	// Execute on Node B before ANY R2 flush!
	execResp := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName: "browsish",
		ActionDigest: actDig,
	})
	if execResp.GetStatus().GetCode() != 0 || execResp.GetResult().GetExitCode() != 0 {
		t.Fatalf("Execute failed: status=%v exit=%d stderr=%q", execResp.GetStatus(), execResp.GetResult().GetExitCode(), string(execResp.GetResult().GetStderrRaw()))
	}
	// Node B MUST have fetched rootDig + in.txt directly from Node A using RequesterPeerAddr hint!
	if nodeB.hintHits.Load() < 2 {
		t.Fatalf("Node B hint_peer hits = %d, want >= 2 (root dir + in.txt)", nodeB.hintHits.Load())
	}
	if directR2.puts.Load() != 0 || directR2.gets.Load() != 0 {
		t.Fatalf("expected 0 direct R2 calls on hot path, got puts=%d gets=%d", directR2.puts.Load(), directR2.gets.Load())
	}

	// Node A reads non-inlined 300 KiB big.o via BatchReadBlobs -> MUST use remembered WorkerPeerAddr hint!
	var bigDig *re.Digest
	for _, of := range execResp.GetResult().GetOutputFiles() {
		if of.Path == "big.o" {
			bigDig = of.Digest
		}
	}
	if bigDig == nil {
		t.Fatalf("missing big.o output")
	}
	readResp, err := casClient.BatchReadBlobs(ctx, &re.BatchReadBlobsRequest{
		InstanceName: "browsish",
		Digests:      []*re.Digest{bigDig},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(readResp.Responses) != 1 || readResp.Responses[0].GetStatus().GetCode() != 0 || len(readResp.Responses[0].Data) != 300*1024 {
		t.Fatalf("BatchReadBlobs(big.o) failed: %+v", readResp.Responses)
	}
	if nodeA.hintHits.Load() < 1 {
		t.Fatalf("Node A did not use remembered WorkerPeerAddr hint_peer for big.o (hintHits=%d)", nodeA.hintHits.Load())
	}

	// Simulate R2 durability barrier:
	// Take Node A and Node B offline BEFORE Flush -> clean Node C MUST see AC miss
	// (no dangling R2 AC entry before output packs reach R2!).
	nodeA.setOffline(true)
	nodeB.setOffline(true)
	if _, err := casC.GetActionResult(ctx, "browsish", actDig); !errors.Is(err, ErrNotFound) {
		t.Fatalf("clean Node C before Flush: err=%v, want ErrNotFound", err)
	}

	// Bring Node B online, Flush packs + AC to R2, then take Node A & B offline again:
	// clean Node C must now get a warm R2 AC hit AND read big.o from R2 packs!
	nodeB.setOffline(false)
	if err := casB.FlushPacked(ctx); err != nil {
		t.Fatal(err)
	}
	nodeB.setOffline(true)

	arC, err := casC.GetActionResult(ctx, "browsish", actDig)
	if err != nil {
		t.Fatalf("clean Node C warm R2 AC hit failed: %v", err)
	}
	if arC.ExitCode != 0 || len(arC.OutputFiles) != 2 {
		t.Fatalf("unexpected AC result on Node C: %+v", arC)
	}
	gotBig, err := casC.GetBytes(ctx, bigDig)
	if err != nil || len(gotBig) != 300*1024 {
		t.Fatalf("Node C read big.o from flushed R2 pack: err=%v len=%d", err, len(gotBig))
	}
	if nodeC.r2Gets.Load() < 1 {
		t.Fatalf("expected Node C to fetch big.o from R2 pack")
	}
}

// Verifies simulated peer loss BEFORE R2 flush: Node B returns
// PreconditionFailure(MISSING, Subject="blobs/<hash>/<size>") so siso can
// re-upload the lost blob and retry cleanly.
func TestPackedCASPeerLossReturnsMissingPreconditionFailure(t *testing.T) {
	ctx := context.Background()
	mesh := newFakePackedMesh()
	nodeA := mesh.addNode("10.0.0.1:9185")
	nodeB := mesh.addNode("10.0.0.2:9185")

	casA, err := NewCAS(CASConfig{
		Dir:               t.TempDir(),
		PackedCASProvider: func() PackedCAS { return nodeA },
	})
	if err != nil {
		t.Fatal(err)
	}
	casB, err := NewCAS(CASConfig{
		Dir:               t.TempDir(),
		PackedCASProvider: func() PackedCAS { return nodeB },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage input blob ONLY on Node A (not flushed to R2).
	lostBytes := []byte("ephemeral-peer-blob-before-flush")
	lostDig, err := casA.PutBytes(ctx, nil, lostBytes)
	if err != nil {
		t.Fatal(err)
	}
	rootRaw, _ := proto.Marshal(&re.Directory{
		Files: []*re.FileNode{{Name: "lost.txt", Digest: lostDig}},
	})
	rootDig, err := casB.PutBytes(ctx, nil, rootRaw)
	if err != nil {
		t.Fatal(err)
	}
	cmdRaw, _ := proto.Marshal(&re.Command{
		Arguments:   []string{"/bin/sh", "-c", "cat lost.txt > out.txt"},
		OutputPaths: []string{"out.txt"},
	})
	cmdDig, err := casB.PutBytes(ctx, nil, cmdRaw)
	if err != nil {
		t.Fatal(err)
	}
	actRaw, _ := proto.Marshal(&re.Action{CommandDigest: cmdDig, InputRootDigest: rootDig})
	actDig, err := casB.PutBytes(ctx, nil, actRaw)
	if err != nil {
		t.Fatal(err)
	}

	// Kill Node A before its open pack flushes to R2!
	nodeA.setOffline(true)

	execB := newTestExecutor(t, ExecutorConfig{CAS: casB, NodeID: "node-b"})
	srvB, err := NewServer(ServerConfig{
		CAS:             casB,
		Dispatcher:      execB,
		RequesterNodeID: "node-req",
		ExecEnabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	execClient, _, _ := serveREAPIFull(t, srvB)

	resp := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName: "browsish",
		ActionDigest: actDig,
	})
	if codes.Code(resp.GetStatus().GetCode()) != codes.FailedPrecondition {
		t.Fatalf("status = %v, want FailedPrecondition", resp.GetStatus())
	}
	foundMissing := false
	wantSubj := missingBlobSubject(lostDig)
	for _, det := range resp.GetStatus().GetDetails() {
		var pf errdetails.PreconditionFailure
		if err := det.UnmarshalTo(&pf); err == nil {
			for _, v := range pf.GetViolations() {
				if v.GetType() == "MISSING" && v.GetSubject() == wantSubj {
					foundMissing = true
				}
			}
		}
	}
	if !foundMissing {
		t.Fatalf("expected PreconditionFailure MISSING for %s, got %+v", wantSubj, resp.GetStatus())
	}

	// Re-upload lost blob (simulating siso retry) -> action now succeeds!
	if _, err := casB.PutBytes(ctx, lostDig, lostBytes); err != nil {
		t.Fatal(err)
	}
	resp2 := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName: "browsish",
		ActionDigest: actDig,
	})
	if resp2.GetStatus().GetCode() != 0 || resp2.GetResult().GetExitCode() != 0 {
		t.Fatalf("retry after re-upload failed: status=%v exit=%d", resp2.GetStatus(), resp2.GetResult().GetExitCode())
	}
}

// Verifies:
// 1. Oversized (>48 MiB) digests are excluded from PutActionResult packed output
//    checks and routed to direct R2 rather than PackedCAS.
// 2. ErrPackedCASUnavailable falls back cleanly to direct R2 and automatically
//    recovers when PackedCASProvider yields a new client instance (cladefsd upgrade).
func TestPackedCASFallbackAndReconnectRecovery(t *testing.T) {
	ctx := context.Background()
	directR2 := newMemObjectStore()
	mesh := newFakePackedMesh()
	oldDaemon := mesh.addNode("10.0.0.1:9185")
	oldDaemon.setUnavailable(true)

	var cur atomic.Pointer[fakePackedNode]
	cur.Store(oldDaemon)

	cas, err := NewCAS(CASConfig{
		Dir:    t.TempDir(),
		Remote: directR2,
		PackedCASProvider: func() PackedCAS {
			return cur.Load()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// HasPackedCAS probes immediately on first call so heartbeats report false
	// on daemons without [cas] before any action runs.
	if cas.HasPackedCAS() {
		t.Fatal("HasPackedCAS() = true on daemon returning Unimplemented, want false")
	}

	// Regression: when machined restarts over the SAME persistent Unix-socket
	// gRPC connection with [cas] newly enabled, the Unimplemented latch must
	// expire after packedRetryTTL and re-probe cleanly.
	now := time.Now()
	cas.now = func() time.Time { return now }
	cas.packedMu.Lock()
	cas.packedUnavailAt = now
	cas.packedMu.Unlock()
	oldDaemon.setUnavailable(false)
	if cas.HasPackedCAS() {
		t.Fatal("HasPackedCAS() = true before retry TTL elapsed, want cached false")
	}
	now = now.Add(cas.packedRetryTTL + time.Second)
	if !cas.HasPackedCAS() {
		t.Fatal("HasPackedCAS() = false after retry TTL elapsed on re-enabled daemon, want true")
	}
	// Reset back to unavailable to verify reconnect-driven latch clear too.
	oldDaemon.setUnavailable(true)
	cas.packedMu.Lock()
	cas.packedReady = nil
	cas.packedUnavail = nil
	cas.packedMu.Unlock()
	if cas.HasPackedCAS() {
		t.Fatal("HasPackedCAS() = true after re-disabling oldDaemon, want false")
	}

	// While oldDaemon returns Unimplemented, PutBytes falls back cleanly to direct R2.
	d1, err := cas.PutBytes(ctx, nil, []byte("fallback-to-direct-r2"))
	if err != nil {
		t.Fatal(err)
	}
	if directR2.puts.Load() != 1 {
		t.Fatalf("expected fallback to direct R2 (puts=%d, want 1)", directR2.puts.Load())
	}
	_ = d1

	// Upgrade/reconnect to a new cladefsd instance with [cas] enabled -> latch clears!
	newDaemon := mesh.addNode("10.0.0.1:9185-v2")
	cur.Store(newDaemon)
	if !cas.HasPackedCAS() {
		t.Fatal("HasPackedCAS() = false after reconnect to [cas]-enabled daemon, want true")
	}
	d2, err := cas.PutBytes(ctx, nil, []byte("routed-to-packed-cas"))
	if err != nil {
		t.Fatal(err)
	}
	if directR2.puts.Load() != 1 {
		t.Fatalf("after reconnect, PutBytes should use PackedCAS (directR2 puts=%d, want 1)", directR2.puts.Load())
	}
	if newDaemon.putBlobs.Load() != 1 {
		t.Fatalf("newDaemon.putBlobs = %d, want 1", newDaemon.putBlobs.Load())
	}

	// collectPackedActionOutputs must omit > 48 MiB outputs so PutActionResult
	// never fails FAILED_PRECONDITION on large binaries (clang++, chrome).
	oversizedHash := hex.EncodeToString(sha256.New().Sum(nil))
	ar := &re.ActionResult{
		OutputFiles: []*re.OutputFile{
			{Path: "small.o", Digest: d2},
			{Path: "chrome", Digest: &re.Digest{Hash: oversizedHash, SizeBytes: MaxPackedCASBlobBytes + 1}},
		},
	}
	outs := collectPackedActionOutputs(ar)
	if len(outs) != 1 || outs[0].Hash != d2.Hash {
		t.Fatalf("collectPackedActionOutputs = %+v, want only small.o (%s)", outs, d2.Hash)
	}
	if err := cas.PutActionResult(ctx, "browsish", DigestBytes([]byte("link-chrome")), ar); err != nil {
		t.Fatalf("PutActionResult with oversized output: %v", err)
	}
	// Verify instance scoping: same actionDigest under a different instance must NOT collide!
	if _, err := cas.GetActionResult(ctx, "other-project", DigestBytes([]byte("link-chrome"))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-instance AC lookup should miss, got err=%v", err)
	}
}

type deadlinePackedCAS struct {
	PackedCAS
	failFindMissing atomic.Bool
}

func (d *deadlinePackedCAS) FindMissingBlobs(ctx context.Context, digests []*re.Digest) ([]*re.Digest, error) {
	if len(digests) > 0 && d.failFindMissing.Load() {
		return nil, context.DeadlineExceeded
	}
	return d.PackedCAS.FindMissingBlobs(ctx, digests)
}

// Regression for multi-node Packed CAS rollout & worker-kill recovery:
// 1. A blob sitting in local NVMe L1 from before [cas] was enabled (or from a
//    crashed peer pack) must STILL be reported missing by FindMissing so siso
//    uploads it to cladefsd Packed CAS for remote workers.
// 2. When a remote worker returns PreconditionFailure(MISSING), Server.Execute
//    evicts the missing digest from remoteKnown so siso's immediate retry
//    (FindMissingBlobs -> BatchUpdateBlobs -> Execute) recovers cleanly.
// 3. A backend DeadlineExceeded from FindMissingBlobs maps to gRPC
//    codes.DeadlineExceeded (retryable by siso), never codes.InvalidArgument.
func TestPackedCASFindMissingIgnoresStaleLocalL1AndForgetsOnPeerLoss(t *testing.T) {
	ctx := context.Background()
	mesh := newFakePackedMesh()
	nodeA := mesh.addNode("10.0.0.1:9185")
	nodeB := mesh.addNode("10.0.0.2:9185")
	wrappedA := &deadlinePackedCAS{PackedCAS: nodeA}

	casA, err := NewCAS(CASConfig{
		Dir:               t.TempDir(),
		PackedCASProvider: func() PackedCAS { return wrappedA },
	})
	if err != nil {
		t.Fatal(err)
	}
	casB, err := NewCAS(CASConfig{
		Dir:               t.TempDir(),
		PackedCASProvider: func() PackedCAS { return nodeB },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pre-populate stale L1 blob on Node A (as if left over from legacy direct-R2
	// before [cas] was enabled — NOT present in cladefsd Packed CAS!).
	staleBytes := []byte("legacy-l1-blob-not-in-packed-cas\n")
	staleDig := DigestBytes(staleBytes)
	if err := casA.CacheBlobLocal(staleDig, staleBytes); err != nil {
		t.Fatal(err)
	}
	if !casA.ExistsLocal(staleDig) {
		t.Fatal("expected staleDig in Node A local L1")
	}

	execB := newTestExecutor(t, ExecutorConfig{CAS: casB, NodeID: "node-b"})
	srvA, err := NewServer(ServerConfig{
		CAS:               casA,
		Dispatcher:        execB,
		RequesterNodeID:   "node-a",
		RequesterPeerAddr: func() string { return "10.0.0.1:9185" },
		ExecEnabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	execClient, casClient, _ := serveREAPIFull(t, srvA)

	// 1. FindMissingBlobs must report staleDig as missing because Packed CAS
	//    does not hold it, even though Node A's L1 disk cache does.
	fmResp, err := casClient.FindMissingBlobs(ctx, &re.FindMissingBlobsRequest{
		InstanceName: "browsish",
		BlobDigests:  []*re.Digest{staleDig},
	})
	if err != nil {
		t.Fatalf("FindMissingBlobs: %v", err)
	}
	if len(fmResp.MissingBlobDigests) != 1 || fmResp.MissingBlobDigests[0].Hash != staleDig.Hash {
		t.Fatalf("expected stale L1 blob to be reported missing, got %+v", fmResp.MissingBlobDigests)
	}

	// 2. Backend DeadlineExceeded must NOT be rewritten to codes.InvalidArgument.
	wrappedA.failFindMissing.Store(true)
	_, err = casClient.FindMissingBlobs(ctx, &re.FindMissingBlobsRequest{
		InstanceName: "browsish",
		BlobDigests:  []*re.Digest{staleDig},
	})
	wrappedA.failFindMissing.Store(false)
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Fatalf("FindMissingBlobs deadline error code = %v, want DeadlineExceeded (err=%v)", got, err)
	}

	// 3. Upload inputs + Action to Node A, then simulate Node A losing its
	//    unflushed pack before Node B runs -> PreconditionFailure(MISSING) ->
	//    Server.Execute forgets remoteKnown -> siso re-checks FindMissingBlobs,
	//    re-uploads, and retries Execute cleanly!
	rootRaw, _ := proto.Marshal(&re.Directory{Files: []*re.FileNode{{Name: "in.txt", Digest: staleDig}}})
	rootDig := DigestBytes(rootRaw)
	cmdRaw, _ := proto.Marshal(&re.Command{Arguments: []string{"/bin/sh", "-c", "cat in.txt > out.txt"}, OutputPaths: []string{"out.txt"}})
	cmdDig := DigestBytes(cmdRaw)
	actRaw, _ := proto.Marshal(&re.Action{CommandDigest: cmdDig, InputRootDigest: rootDig})
	actDig := DigestBytes(actRaw)
	if _, err := casClient.BatchUpdateBlobs(ctx, &re.BatchUpdateBlobsRequest{
		InstanceName: "browsish",
		Requests: []*re.BatchUpdateBlobsRequest_Request{
			{Digest: staleDig, Data: staleBytes},
			{Digest: rootDig, Data: rootRaw},
			{Digest: cmdDig, Data: cmdRaw},
			{Digest: actDig, Data: actRaw},
		},
	}); err != nil {
		t.Fatalf("initial BatchUpdateBlobs: %v", err)
	}

	// Drop staleDig from all unflushed packed stores (simulating the holding
	// peer crashing before R2 pack flush).
	for _, n := range []*fakePackedNode{nodeA, nodeB} {
		n.mu.Lock()
		delete(n.localBlobs, digestKey(staleDig))
		n.mu.Unlock()
	}

	resp1 := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName: "browsish",
		ActionDigest: actDig,
	})
	if codes.Code(resp1.GetStatus().GetCode()) != codes.FailedPrecondition {
		t.Fatalf("first Execute status = %v, want FailedPrecondition", resp1.GetStatus())
	}

	// Server.Execute must have forgotten staleDig from remoteKnown so siso's
	// immediate FindMissingBlobs sees it as missing again!
	fmRetry, err := casClient.FindMissingBlobs(ctx, &re.FindMissingBlobsRequest{
		InstanceName: "browsish",
		BlobDigests:  []*re.Digest{staleDig},
	})
	if err != nil {
		t.Fatalf("retry FindMissingBlobs: %v", err)
	}
	if len(fmRetry.MissingBlobDigests) != 1 || fmRetry.MissingBlobDigests[0].Hash != staleDig.Hash {
		t.Fatalf("after PreconditionFailure(MISSING), FindMissingBlobs returned %+v, want [%s]", fmRetry.MissingBlobDigests, staleDig.Hash)
	}

	// Re-upload and re-execute -> succeeds with exit 0!
	if _, err := casClient.BatchUpdateBlobs(ctx, &re.BatchUpdateBlobsRequest{
		InstanceName: "browsish",
		Requests:     []*re.BatchUpdateBlobsRequest_Request{{Digest: staleDig, Data: staleBytes}},
	}); err != nil {
		t.Fatalf("retry BatchUpdateBlobs: %v", err)
	}
	resp2 := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName: "browsish",
		ActionDigest: actDig,
	})
	if resp2.GetStatus().GetCode() != 0 || resp2.GetResult().GetExitCode() != 0 {
		t.Fatalf("retry Execute failed: status=%v exit=%d", resp2.GetStatus(), resp2.GetResult().GetExitCode())
	}
}

type outagePackedCAS struct {
	PackedCAS
	readErr  error
	flushErr error
}

func (o *outagePackedCAS) GetBlob(ctx context.Context, d *re.Digest, hintPeer string) ([]byte, error) {
	if o.readErr != nil {
		return nil, o.readErr
	}
	return o.PackedCAS.GetBlob(ctx, d, hintPeer)
}

func (o *outagePackedCAS) GetActionResult(ctx context.Context, actionKey [32]byte) ([]byte, error) {
	if o.readErr != nil {
		return nil, o.readErr
	}
	return o.PackedCAS.GetActionResult(ctx, actionKey)
}

func (o *outagePackedCAS) Flush(ctx context.Context) error {
	if o.flushErr != nil {
		return o.flushErr
	}
	return o.PackedCAS.Flush(ctx)
}

// Verifies hardened cladefsd dc59efab error contracts:
// - Bucket outages return codes.Unavailable (never NotFound/Internal/FailedPrecondition)
//   across GetActionResult, BatchReadBlobs, and Executor.RunAction.
// - Flush preserves codes.DataLoss (damaged local pack dropped blobs during salvage).
func TestPackedCASPreservesUnavailableAndDataLoss(t *testing.T) {
	ctx := context.Background()
	mesh := newFakePackedMesh()
	node := mesh.addNode("10.0.0.1:9185")
	outage := &outagePackedCAS{
		PackedCAS: node,
		readErr:   status.Error(codes.Unavailable, "bucket unreachable"),
		flushErr:  status.Error(codes.DataLoss, "damaged local pack dropped blobs"),
	}

	cas, err := NewCAS(CASConfig{
		Dir:               t.TempDir(),
		PackedCASProvider: func() PackedCAS { return outage },
	})
	if err != nil {
		t.Fatal(err)
	}
	exec := newTestExecutor(t, ExecutorConfig{CAS: cas, NodeID: "node-a"})
	srv, err := NewServer(ServerConfig{CAS: cas, Dispatcher: exec, ExecEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	_, casClient, acClient := serveREAPIFull(t, srv)

	d := DigestBytes([]byte("outage-blob"))

	// 1. GetActionResult preserves codes.Unavailable (retryable, not NotFound/Internal).
	_, err = acClient.GetActionResult(ctx, &re.GetActionResultRequest{
		InstanceName: "browsish",
		ActionDigest: d,
	})
	if got := status.Code(err); got != codes.Unavailable {
		t.Fatalf("GetActionResult during outage = %v, want Unavailable (err=%v)", got, err)
	}

	// 2. BatchReadBlobs preserves codes.Unavailable per blob item.
	rdResp, err := casClient.BatchReadBlobs(ctx, &re.BatchReadBlobsRequest{
		InstanceName: "browsish",
		Digests:      []*re.Digest{d},
	})
	if err != nil {
		t.Fatalf("BatchReadBlobs RPC failed: %v", err)
	}
	if len(rdResp.GetResponses()) != 1 || codes.Code(rdResp.Responses[0].GetStatus().GetCode()) != codes.Unavailable {
		t.Fatalf("BatchReadBlobs status = %+v, want Unavailable", rdResp.GetResponses())
	}

	// 3. Executor.RunAction preserves codes.Unavailable (not FailedPrecondition).
	runResp, err := exec.RunAction(ctx, &pb.RunREAPIActionRequest{
		InstanceName:     "browsish",
		ActionDigestHash: d.Hash,
		ActionDigestSize: d.SizeBytes,
	})
	if err != nil {
		t.Fatalf("RunAction: %v", err)
	}
	if got := codes.Code(runResp.GetGrpcCode()); got != codes.Unavailable {
		t.Fatalf("RunAction during outage grpc_code = %v, want Unavailable (msg=%q)", got, runResp.GetGrpcMessage())
	}

	// 4. FlushPacked preserves codes.DataLoss (and casErrorCode maps it to DataLoss).
	ferr := cas.FlushPacked(ctx)
	if got := casErrorCode(ferr); got != codes.DataLoss {
		t.Fatalf("FlushPacked DataLoss mapped to %v, want DataLoss (err=%v)", got, ferr)
	}
}
