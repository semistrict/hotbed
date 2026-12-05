package reapi

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/klauspost/compress/zstd"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// memObjectStore is a thread-safe in-memory ObjectStore simulating R2.
type memObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	putKeys []string
	getKeys []string
	gets    atomic.Int64
	puts    atomic.Int64
	heads   atomic.Int64
}

// putsUnder counts Puts to keys containing substr (e.g. "/ac/").
func (m *memObjectStore) putsUnder(substr string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, k := range m.putKeys {
		if strings.Contains(k, substr) {
			n++
		}
	}
	return n
}

// getsUnder counts Gets to keys containing substr (e.g. "/cas/").
func (m *memObjectStore) getsUnder(substr string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, k := range m.getKeys {
		if strings.Contains(k, substr) {
			n++
		}
	}
	return n
}

func newMemObjectStore() *memObjectStore {
	return &memObjectStore{objects: make(map[string][]byte)}
}

func (m *memObjectStore) Head(_ context.Context, key string) (int64, bool, error) {
	m.heads.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return 0, false, nil
	}
	return int64(len(b)), true, nil
}

func (m *memObjectStore) Get(_ context.Context, key string) (io.ReadCloser, int64, error) {
	m.gets.Add(1)
	m.mu.Lock()
	m.getKeys = append(m.getKeys, key)
	b, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return nil, 0, ErrNotFound
	}
	cp := append([]byte(nil), b...)
	return io.NopCloser(bytes.NewReader(cp)), int64(len(cp)), nil
}

func (m *memObjectStore) Put(_ context.Context, key string, body io.ReadSeeker, _ int64) error {
	m.puts.Add(1)
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return err
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[key] = b
	m.putKeys = append(m.putKeys, key)
	m.mu.Unlock()
	return nil
}

func (m *memObjectStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

func TestR2ConfigFromCladefsEnv(t *testing.T) {
	env := `
CLADEFSD_BUCKET="s3://hotbed-cladefs"
AWS_ENDPOINT=https://acct123.r2.cloudflarestorage.com
AWS_ACCESS_KEY_ID=ak_test
AWS_SECRET_ACCESS_KEY=sk_test
`
	cfg, err := R2ConfigFromCladefsEnv(env, "", "", "")
	if err != nil {
		t.Fatalf("R2ConfigFromCladefsEnv: %v", err)
	}
	if cfg.Bucket != "hotbed-cladefs" || cfg.Prefix != DefaultR2Prefix || cfg.Region != "auto" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	cfg2, err := R2ConfigFromCladefsEnv(env, "s3://custom-bucket/sub", "https://custom.r2.dev/", "my-reapi")
	if err != nil {
		t.Fatalf("R2ConfigFromCladefsEnv override: %v", err)
	}
	if cfg2.Bucket != "custom-bucket" || cfg2.Prefix != "sub/my-reapi" || cfg2.Endpoint != "https://custom.r2.dev" {
		t.Fatalf("unexpected override cfg: %+v", cfg2)
	}
}

func TestR2ClientSigV4RoundTripAndRetry(t *testing.T) {
	var (
		mu       sync.Mutex
		store    = map[string][]byte{}
		putTries atomic.Int32
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=ak/20261204/auto/s3/aws4_request, SignedHeaders=") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/hotbed-cladefs/")
		switch r.Method {
		case http.MethodPut:
			if putTries.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			store[key] = b
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			mu.Lock()
			b, ok := store[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", "5")
			_ = b
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			b, ok := store[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		case http.MethodDelete:
			mu.Lock()
			delete(store, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer ts.Close()

	client, err := NewR2Client(R2Config{
		Endpoint:        ts.URL,
		Bucket:          "hotbed-cladefs",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		Region:          "auto",
		HTTPClient:      ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewR2Client: %v", err)
	}
	client.now = func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }

	ctx := context.Background()
	if err := client.Put(ctx, "_reapi/v2/test", bytes.NewReader([]byte("hello")), 5); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if putTries.Load() != 2 {
		t.Fatalf("expected 1 retry on 503, got %d attempts", putTries.Load())
	}
	sz, ok, err := client.Head(ctx, "_reapi/v2/test")
	if err != nil || !ok || sz != 5 {
		t.Fatalf("Head: sz=%d ok=%v err=%v", sz, ok, err)
	}
	rc, _, err := client.Get(ctx, "_reapi/v2/test")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "hello" {
		t.Fatalf("Get body=%q want hello", string(got))
	}
	if err := client.Delete(ctx, "_reapi/v2/test"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, _, err = client.Get(ctx, "_reapi/v2/test")
	if err != ErrNotFound {
		t.Fatalf("Get after delete: got %v want ErrNotFound", err)
	}
}

func TestCASTwoTierSingleflightAndLinkInput(t *testing.T) {
	remote := newMemObjectStore()
	ctx := context.Background()

	// Node A uploads blob to R2.
	casA, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("#!/bin/sh\necho hi\n")
	d, err := casA.PutBytes(ctx, nil, payload)
	if err != nil {
		t.Fatal(err)
	}

	// Node B (fresh L1) pulls via concurrent LinkInput calls; remote.Get must be called once.
	casB, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			dst := filepath.Join(dstDir, "tool-"+stringInt(int64(idx)))
			if err := casB.LinkInput(ctx, d, dst, true); err != nil {
				t.Errorf("LinkInput %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
	if got := remote.gets.Load(); got != 1 {
		t.Fatalf("expected singleflight R2 download (1 GET), got %d", got)
	}
	st, err := os.Stat(filepath.Join(dstDir, "tool-0"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable mode, got %o", st.Mode().Perm())
	}
}

func TestREAPIServerEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	remote := newMemObjectStore()
	// Client-side worker (node A) serves gRPC REAPI frontend.
	casA, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	// Remote execution worker (node B) executes actions against the same shared R2 store!
	casB, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	var admitOK atomic.Bool
	admitOK.Store(true)
	execB, err := NewExecutor(ExecutorConfig{
		WorkDir:        t.TempDir(),
		CAS:            casB,
		NodeID:         "node-b",
		Hostname:       "vultr-test",
		MaxConcurrency: 4,
		ExecuteEnabled: true,
		DisableSandbox: true,
		Admit: func() (bool, string) {
			if !admitOK.Load() {
				return false, "CPU pressure 80%"
			}
			return true, ""
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(ServerConfig{
		CAS:             casA,
		Dispatcher:      execB,
		RequesterNodeID: "node-a",
		ExecEnabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { _ = srv.Serve(ctx, ln) }()

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	capsClient := re.NewCapabilitiesClient(conn)
	casClient := re.NewContentAddressableStorageClient(conn)
	bsClient := bytestream.NewByteStreamClient(conn)
	acClient := re.NewActionCacheClient(conn)
	execClient := re.NewExecutionClient(conn)

	// 1. Capabilities check.
	caps, err := capsClient.GetCapabilities(ctx, &re.GetCapabilitiesRequest{InstanceName: "browsish"})
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if !caps.GetExecutionCapabilities().GetExecEnabled() {
		t.Fatalf("expected exec_enabled=true")
	}

	// 2. Upload input script via ZSTD-compressed ByteStream.Write (just like Chromium siso!).
	script := []byte("#!/bin/sh\nset -e\ncat input.txt > out/result.txt\nmkdir -p out/sub\necho nested > out/sub/file.txt\necho hello-stdout\n")
	scriptDigest := DigestBytes(script)
	enc, _ := zstd.NewWriter(nil)
	zstdScript := enc.EncodeAll(script, nil)
	_ = enc.Close()

	wStream, err := bsClient.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := wStream.Send(&bytestream.WriteRequest{
		ResourceName: "browsish/uploads/u1/compressed-blobs/zstd/" + scriptDigest.Hash + "/" + stringInt(scriptDigest.SizeBytes),
		WriteOffset:  0,
		FinishWrite:  true,
		Data:         zstdScript,
	}); err != nil {
		t.Fatal(err)
	}
	wResp, err := wStream.CloseAndRecv()
	if err != nil {
		t.Fatalf("compressed ByteStream.Write: %v", err)
	}
	if wResp.GetCommittedSize() != -1 {
		t.Fatalf("compressed write committed_size=%d want -1", wResp.GetCommittedSize())
	}

	// Read it back compressed over ByteStream.Read to verify round-trip.
	rStream, err := bsClient.Read(ctx, &bytestream.ReadRequest{
		ResourceName: "browsish/compressed-blobs/zstd/" + scriptDigest.Hash + "/" + stringInt(scriptDigest.SizeBytes),
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotCompressed bytes.Buffer
	for {
		msg, err := rStream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		gotCompressed.Write(msg.GetData())
	}
	dec, _ := zstd.NewReader(nil)
	gotPlain, err := dec.DecodeAll(gotCompressed.Bytes(), nil)
	dec.Close()
	if err != nil || !bytes.Equal(gotPlain, script) {
		t.Fatalf("ByteStream zstd roundtrip mismatch: err=%v got=%q", err, string(gotPlain))
	}

	// 3. BatchUpdateBlobs for input.txt, root Directory, Command, and Action.
	inputTxt := []byte("chromium-reapi-works\n")
	inputDigest := DigestBytes(inputTxt)
	rootDir := &re.Directory{
		Files: []*re.FileNode{
			{Name: "build.sh", Digest: scriptDigest, IsExecutable: true},
			{Name: "input.txt", Digest: inputDigest},
		},
	}
	rootDirBytes, _ := proto.Marshal(rootDir)
	rootDirDigest := DigestBytes(rootDirBytes)

	cmdProto := &re.Command{
		Arguments:   []string{"./build.sh"},
		OutputPaths: []string{"out/result.txt", "out/sub"},
		EnvironmentVariables: []*re.Command_EnvironmentVariable{
			{Name: "PATH", Value: "/usr/local/bin:/usr/bin:/bin"},
		},
		Platform: &re.Platform{
			Properties: []*re.Platform_Property{
				{Name: "OSFamily", Value: HostOSFamily()},
				{Name: "ISA", Value: HostISA()},
			},
		},
	}
	cmdBytes, _ := proto.Marshal(cmdProto)
	cmdDigest := DigestBytes(cmdBytes)

	actionProto := &re.Action{
		CommandDigest:   cmdDigest,
		InputRootDigest: rootDirDigest,
		Timeout:         durationpb.New(30 * time.Second),
	}
	actionBytes, _ := proto.Marshal(actionProto)
	actionDigest := DigestBytes(actionBytes)

	// FindMissingBlobs should report the 4 new blobs missing, not scriptDigest.
	missingResp, err := casClient.FindMissingBlobs(ctx, &re.FindMissingBlobsRequest{
		InstanceName: "browsish",
		BlobDigests:  []*re.Digest{scriptDigest, inputDigest, rootDirDigest, cmdDigest, actionDigest, EmptyDigest},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(missingResp.GetMissingBlobDigests()) != 4 {
		t.Fatalf("expected 4 missing blobs, got %d", len(missingResp.GetMissingBlobDigests()))
	}

	_, err = casClient.BatchUpdateBlobs(ctx, &re.BatchUpdateBlobsRequest{
		InstanceName: "browsish",
		Requests: []*re.BatchUpdateBlobsRequest_Request{
			{Digest: inputDigest, Data: inputTxt},
			{Digest: rootDirDigest, Data: rootDirBytes},
			{Digest: cmdDigest, Data: cmdBytes},
			{Digest: actionDigest, Data: actionBytes},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Execute cold action on Node B via Node A's REAPI frontend!
	execResp := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName: "browsish",
		ActionDigest: actionDigest,
	})
	if execResp.GetCachedResult() {
		t.Fatalf("expected cold run cached_result=false")
	}
	if execResp.GetResult().GetExitCode() != 0 {
		t.Fatalf("exit code=%d stderr=%q", execResp.GetResult().GetExitCode(), string(execResp.GetResult().GetStderrRaw()))
	}
	if strings.TrimSpace(string(execResp.GetResult().GetStdoutRaw())) != "hello-stdout" {
		t.Fatalf("stdout=%q want hello-stdout", string(execResp.GetResult().GetStdoutRaw()))
	}
	if len(execResp.GetResult().GetOutputFiles()) != 1 || execResp.GetResult().GetOutputFiles()[0].GetPath() != "out/result.txt" {
		t.Fatalf("unexpected output files: %+v", execResp.GetResult().GetOutputFiles())
	}
	if len(execResp.GetResult().GetOutputDirectories()) != 1 || execResp.GetResult().GetOutputDirectories()[0].GetPath() != "out/sub" {
		t.Fatalf("unexpected output dirs: %+v", execResp.GetResult().GetOutputDirectories())
	}
	// Verify Node A can read the output file produced on Node B via shared R2!
	outData, err := casA.GetBytes(ctx, execResp.GetResult().GetOutputFiles()[0].GetDigest())
	if err != nil || string(outData) != "chromium-reapi-works\n" {
		t.Fatalf("read output file from Node A: err=%v data=%q", err, string(outData))
	}

	// 5. Execute again -> MUST be an immediate Action Cache hit!
	execResp2 := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName: "browsish",
		ActionDigest: actionDigest,
	})
	if !execResp2.GetCachedResult() {
		t.Fatalf("expected second Execute to hit Action Cache")
	}
	// Also verify ActionCache.GetActionResult with inline_output_files.
	acRes, err := acClient.GetActionResult(ctx, &re.GetActionResultRequest{
		InstanceName:      "browsish",
		ActionDigest:      actionDigest,
		InlineOutputFiles: []string{"out/result.txt"},
	})
	if err != nil {
		t.Fatalf("GetActionResult: %v", err)
	}
	if string(acRes.GetOutputFiles()[0].GetContents()) != "chromium-reapi-works\n" {
		t.Fatalf("expected inlined output file contents, got %q", string(acRes.GetOutputFiles()[0].GetContents()))
	}

	// 6. Verify admission control rejection returns RESOURCE_EXHAUSTED on skip_cache_lookup.
	admitOK.Store(false)
	execRespHeld := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName:    "browsish",
		ActionDigest:    actionDigest,
		SkipCacheLookup: true,
	})
	if execRespHeld.GetStatus().GetCode() != int32(codes.ResourceExhausted) {
		t.Fatalf("expected ResourceExhausted under admission hold, got code=%d msg=%q",
			execRespHeld.GetStatus().GetCode(), execRespHeld.GetStatus().GetMessage())
	}
}

func runExecuteToDone(t *testing.T, ctx context.Context, client re.ExecutionClient, req *re.ExecuteRequest) *re.ExecuteResponse {
	t.Helper()
	stream, err := client.Execute(ctx, req)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var resp re.ExecuteResponse
	for {
		op, err := stream.Recv()
		if err != nil {
			t.Fatalf("Execute Recv (status=%v): %v", status.Code(err), err)
		}
		if op.GetDone() {
			if err := op.GetResponse().UnmarshalTo(&resp); err != nil {
				t.Fatalf("unmarshal ExecuteResponse: %v", err)
			}
			return &resp
		}
	}
}

func stringInt(n int64) string {
	return string(bytes.TrimSpace([]byte(strings.TrimSpace(func() string {
		var buf [32]byte
		i := len(buf)
		if n == 0 {
			return "0"
		}
		for n > 0 {
			i--
			buf[i] = byte('0' + n%10)
			n /= 10
		}
		return string(buf[i:])
	}()))))
}

// slowStore wraps memObjectStore with fixed per-RPC latency and operation
// counters to catch regressions back to serial R2 batching or redundant uploads.
type slowStore struct {
	*memObjectStore
	delay    time.Duration
	putCount atomic.Int64
	getCount atomic.Int64
}

func (s *slowStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	s.getCount.Add(1)
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	return s.memObjectStore.Get(ctx, key)
}

func (s *slowStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64) error {
	s.putCount.Add(1)
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.memObjectStore.Put(ctx, key, body, size)
}

func TestBatchAndMaterializeRunConcurrently(t *testing.T) {
	const (
		blobCount = 24
		opDelay   = 35 * time.Millisecond
		// Serial execution would take >= 24*35ms = 840ms; concurrent execution
		// finishes in ~1-2 RTTs (<350ms even on slow CI runners).
		maxParallelDur = 550 * time.Millisecond
	)
	store := &slowStore{memObjectStore: newMemObjectStore(), delay: opDelay}

	casA, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: store})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(ServerConfig{CAS: casA, ExecEnabled: false})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	updateReqs := make([]*re.BatchUpdateBlobsRequest_Request, blobCount)
	digests := make([]*re.Digest, blobCount)
	for i := range blobCount {
		data := []byte("parallel-blob-" + stringInt(int64(i)))
		d := DigestBytes(data)
		digests[i] = d
		updateReqs[i] = &re.BatchUpdateBlobsRequest_Request{Digest: d, Data: data}
	}

	// 1. BatchUpdateBlobs must upload blobs concurrently.
	t0 := time.Now()
	upResp, err := srv.BatchUpdateBlobs(ctx, &re.BatchUpdateBlobsRequest{
		InstanceName: "browsish",
		Requests:     updateReqs,
	})
	upElapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("BatchUpdateBlobs: %v", err)
	}
	for i, r := range upResp.GetResponses() {
		if r.GetStatus().GetCode() != int32(codes.OK) {
			t.Fatalf("BatchUpdateBlobs[%d]: %v", i, r.GetStatus())
		}
	}
	if upElapsed > maxParallelDur {
		t.Fatalf("BatchUpdateBlobs took %v for %d blobs (delay=%v) — expected concurrent uploads", upElapsed, blobCount, opDelay)
	}

	// Re-uploading the same blobs must hit remoteKnown and issue 0 extra R2 Puts.
	putsBefore := store.putCount.Load()
	if _, err := srv.BatchUpdateBlobs(ctx, &re.BatchUpdateBlobsRequest{
		InstanceName: "browsish",
		Requests:     updateReqs,
	}); err != nil {
		t.Fatalf("second BatchUpdateBlobs: %v", err)
	}
	if got := store.putCount.Load() - putsBefore; got != 0 {
		t.Fatalf("re-upload issued %d redundant R2 Puts, want 0", got)
	}

	// 2. BatchReadBlobs on a cold worker CAS must download blobs concurrently.
	casB, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: store})
	if err != nil {
		t.Fatal(err)
	}
	srvB, err := NewServer(ServerConfig{CAS: casB, ExecEnabled: false})
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Now()
	rdResp, err := srvB.BatchReadBlobs(ctx, &re.BatchReadBlobsRequest{
		InstanceName: "browsish",
		Digests:      digests,
	})
	rdElapsed := time.Since(t1)
	if err != nil {
		t.Fatalf("BatchReadBlobs: %v", err)
	}
	for i, r := range rdResp.GetResponses() {
		if r.GetStatus().GetCode() != int32(codes.OK) {
			t.Fatalf("BatchReadBlobs[%d]: %v", i, r.GetStatus())
		}
	}
	if rdElapsed > maxParallelDur {
		t.Fatalf("BatchReadBlobs took %v for %d cold blobs (delay=%v) — expected concurrent downloads", rdElapsed, blobCount, opDelay)
	}

	// 3. Executor.materializeDirectory on a cold worker CAS must fetch the nested
	// Merkle tree and files concurrently.
	var subNodes []*re.DirectoryNode
	for g := range 4 {
		sub := &re.Directory{}
		for j := range blobCount / 4 {
			idx := g*(blobCount/4) + j
			sub.Files = append(sub.Files, &re.FileNode{
				Name:   "f" + stringInt(int64(idx)) + ".h",
				Digest: digests[idx],
			})
		}
		rawSub, _ := proto.Marshal(sub)
		subDig, err := casA.PutBytes(ctx, nil, rawSub)
		if err != nil {
			t.Fatal(err)
		}
		subNodes = append(subNodes, &re.DirectoryNode{
			Name:   "dir" + stringInt(int64(g)),
			Digest: subDig,
		})
	}
	rootRaw, _ := proto.Marshal(&re.Directory{Directories: subNodes})
	rootDig, err := casA.PutBytes(ctx, nil, rootRaw)
	if err != nil {
		t.Fatal(err)
	}

	casC, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: store})
	if err != nil {
		t.Fatal(err)
	}
	execC, err := NewExecutor(ExecutorConfig{
		WorkDir:        t.TempDir(),
		CAS:            casC,
		NodeID:         "node-c",
		Hostname:       "node-c",
		ExecuteEnabled: true,
		DisableSandbox: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "root")
	t2 := time.Now()
	if err := execC.materializeDirectory(ctx, rootDig, dst); err != nil {
		t.Fatalf("materializeDirectory: %v", err)
	}
	matElapsed := time.Since(t2)
	if matElapsed > maxParallelDur {
		t.Fatalf("materializeDirectory took %v for %d cold files (delay=%v) — expected concurrent materialization", matElapsed, blobCount, opDelay)
	}
	got, err := os.ReadFile(filepath.Join(dst, "dir3", "f23.h"))
	if err != nil || string(got) != "parallel-blob-23" {
		t.Fatalf("materialized file mismatch: err=%v got=%q", err, string(got))
	}
}

func TestSingleflightDetachedCancellation(t *testing.T) {
	store := &slowStore{memObjectStore: newMemObjectStore(), delay: 120 * time.Millisecond}
	casSrc, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: store})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("shared-clang-binary-content")
	d, err := casSrc.PutBytes(context.Background(), nil, data)
	if err != nil {
		t.Fatal(err)
	}

	casDst, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: store})
	if err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)

	go func() {
		_, err := casDst.EnsureLocal(ctx1, d)
		errCh1 <- err
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		_, err := casDst.EnsureLocal(context.Background(), d)
		errCh2 <- err
	}()
	time.Sleep(15 * time.Millisecond)
	cancel1()

	if err := <-errCh1; err == nil {
		t.Fatalf("expected canceled caller 1 to receive error")
	}
	if err := <-errCh2; err != nil {
		t.Fatalf("caller 2 failed after caller 1 canceled shared download: %v", err)
	}
}

func TestGRPCServerAcceptsKeepaliveClient(t *testing.T) {
	cas, err := NewCAS(CASConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(ServerConfig{CAS: cas, ExecEnabled: false})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, ln) }()

	conn, err := grpc.NewClient(
		ln.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                10 * time.Second,
			Timeout:             5 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	capClient := re.NewCapabilitiesClient(conn)
	if _, err := capClient.GetCapabilities(ctx, &re.GetCapabilitiesRequest{}); err != nil {
		t.Fatalf("GetCapabilities with keepalive client: %v", err)
	}
}

func TestOutputPathParentTraversalInsideInputRoot(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	cas, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: store})
	if err != nil {
		t.Fatal(err)
	}
	exec, err := NewExecutor(ExecutorConfig{
		WorkDir:        t.TempDir(),
		CAS:            cas,
		NodeID:         "node-rel",
		Hostname:       "node-rel",
		ExecuteEnabled: true,
		DisableSandbox: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate Chromium siso layout: working_directory="out/BrowsishChrome",
	// output_paths=["obj/foo.o", "../clang-crashreports"] (resolves to
	// "out/clang-crashreports", inside inputRoot!).
	script := []byte("#!/bin/sh\nset -e\necho ok > obj/foo.o\nmkdir -p ../clang-crashreports\necho diag > ../clang-crashreports/report.txt\n")
	scriptDig, err := cas.PutBytes(ctx, nil, script)
	if err != nil {
		t.Fatal(err)
	}
	rootDirRaw, _ := proto.Marshal(&re.Directory{
		Files: []*re.FileNode{{Name: "run.sh", Digest: scriptDig, IsExecutable: true}},
	})
	rootDirDig, err := cas.PutBytes(ctx, nil, rootDirRaw)
	if err != nil {
		t.Fatal(err)
	}

	cmdRaw, _ := proto.Marshal(&re.Command{
		Arguments:        []string{"../../run.sh"},
		WorkingDirectory: "out/BrowsishChrome",
		OutputPaths:      []string{"obj/foo.o", "../clang-crashreports"},
	})
	cmdDig, err := cas.PutBytes(ctx, nil, cmdRaw)
	if err != nil {
		t.Fatal(err)
	}
	actRaw, _ := proto.Marshal(&re.Action{
		CommandDigest:   cmdDig,
		InputRootDigest: rootDirDig,
	})
	actDig, err := cas.PutBytes(ctx, nil, actRaw)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := exec.RunAction(ctx, &pb.RunREAPIActionRequest{
		InstanceName:     "browsish",
		ActionDigestHash: actDig.Hash,
		ActionDigestSize: actDig.SizeBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetGrpcCode() != 0 || resp.GetExitCode() != 0 {
		t.Fatalf("expected success for ../clang-crashreports inside inputRoot, got grpc=%d msg=%q exit=%d",
			resp.GetGrpcCode(), resp.GetGrpcMessage(), resp.GetExitCode())
	}
	var ar re.ActionResult
	if err := proto.Unmarshal(resp.GetActionResultProto(), &ar); err != nil {
		t.Fatal(err)
	}
	if len(ar.OutputFiles) != 1 || ar.OutputFiles[0].Path != "obj/foo.o" {
		t.Fatalf("unexpected output files: %+v", ar.OutputFiles)
	}
	if len(ar.OutputDirectories) != 1 || ar.OutputDirectories[0].Path != "../clang-crashreports" {
		t.Fatalf("unexpected output dirs: %+v", ar.OutputDirectories)
	}

	// Escaping ABOVE inputRoot (../../../escape from out/BrowsishChrome) must still be rejected.
	badCmdRaw, _ := proto.Marshal(&re.Command{
		Arguments:        []string{"../../run.sh"},
		WorkingDirectory: "out/BrowsishChrome",
		OutputPaths:      []string{"../../../escape.txt"},
	})
	badCmdDig, err := cas.PutBytes(ctx, nil, badCmdRaw)
	if err != nil {
		t.Fatal(err)
	}
	badActRaw, _ := proto.Marshal(&re.Action{
		CommandDigest:   badCmdDig,
		InputRootDigest: rootDirDig,
	})
	badActDig, err := cas.PutBytes(ctx, nil, badActRaw)
	if err != nil {
		t.Fatal(err)
	}
	badResp, err := exec.RunAction(ctx, &pb.RunREAPIActionRequest{
		InstanceName:     "browsish",
		ActionDigestHash: badActDig.Hash,
		ActionDigestSize: badActDig.SizeBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if badResp.GetGrpcCode() != int32(codes.InvalidArgument) {
		t.Fatalf("expected InvalidArgument for escaping output path, got code=%d msg=%q",
			badResp.GetGrpcCode(), badResp.GetGrpcMessage())
	}
}

type failingPutStore struct {
	*memObjectStore
	failPut atomic.Bool
}

func (f *failingPutStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64) error {
	if f.failPut.Load() {
		return context.DeadlineExceeded
	}
	return f.memObjectStore.Put(ctx, key, body, size)
}

func TestWriteThroughCASNeverExposesUnuploadedBlobToL1(t *testing.T) {
	ctx := context.Background()
	store := &failingPutStore{memObjectStore: newMemObjectStore()}
	store.failPut.Store(true)

	dir := t.TempDir()
	cas, err := NewCAS(CASConfig{Dir: dir, Remote: store})
	if err != nil {
		t.Fatal(err)
	}

	data := []byte("must-not-appear-in-l1-without-r2")
	d := DigestBytes(data)
	if _, err := cas.PutBytes(ctx, d, data); err == nil {
		t.Fatalf("expected PutBytes to fail when R2 Put fails")
	}
	if cas.ExistsLocal(d) {
		t.Fatalf("blob leaked into L1 despite failed R2 Put (violates write-through invariant)")
	}
	missing, err := cas.FindMissing(ctx, []*re.Digest{d})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 {
		t.Fatalf("expected failed-upload blob to still be reported missing, got %d", len(missing))
	}

	// Same invariant for Action Cache.
	if err := cas.PutActionResult(ctx, "browsish", d, &re.ActionResult{ExitCode: 0}); err == nil {
		t.Fatalf("expected PutActionResult to fail when R2 Put fails")
	}
	if _, err := cas.GetActionResult(ctx, "browsish", d); err == nil {
		t.Fatalf("ActionResult leaked into L1 AC despite failed R2 Put")
	}

	// Verify startup migration clears legacy pre-writethrough L1 ghost blobs.
	ghostDir := t.TempDir()
	ghostPath := filepath.Join(ghostDir, "cas", "sha256", d.Hash[:2], d.Hash+"-"+stringInt(d.SizeBytes))
	if err := os.MkdirAll(filepath.Dir(ghostPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ghostPath, data, 0o444); err != nil {
		t.Fatal(err)
	}
	store.failPut.Store(false)
	migratedCAS, err := NewCAS(CASConfig{Dir: ghostDir, Remote: store})
	if err != nil {
		t.Fatal(err)
	}
	if migratedCAS.ExistsLocal(d) {
		t.Fatalf("expected pre-writethrough ghost blob to be wiped on startup")
	}
}

func TestExecuteReturnsMissingPreconditionFailure(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	cas, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: store})
	if err != nil {
		t.Fatal(err)
	}
	exec, err := NewExecutor(ExecutorConfig{
		WorkDir:        t.TempDir(),
		CAS:            cas,
		NodeID:         "node-miss",
		Hostname:       "node-miss",
		ExecuteEnabled: true,
		DisableSandbox: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(ServerConfig{CAS: cas, Dispatcher: exec, ExecEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = srv.Serve(srvCtx, ln) }()

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	execClient := re.NewExecutionClient(conn)

	// Upload Action + Command + root Directory referencing TWO missing blobs
	// (simulating Chromium siso's optimistic precomputed subtree execution).
	missingSubDir := DigestBytes([]byte("not-yet-uploaded-subdir"))
	missingFile := DigestBytes([]byte("not-yet-uploaded-header"))
	rootRaw, _ := proto.Marshal(&re.Directory{
		Directories: []*re.DirectoryNode{{Name: "missing_sub", Digest: missingSubDir}},
		Files:       []*re.FileNode{{Name: "missing.h", Digest: missingFile}},
	})
	rootDig, err := cas.PutBytes(ctx, nil, rootRaw)
	if err != nil {
		t.Fatal(err)
	}
	cmdRaw, _ := proto.Marshal(&re.Command{Arguments: []string{"/bin/true"}})
	cmdDig, err := cas.PutBytes(ctx, nil, cmdRaw)
	if err != nil {
		t.Fatal(err)
	}
	actRaw, _ := proto.Marshal(&re.Action{CommandDigest: cmdDig, InputRootDigest: rootDig})
	actDig, err := cas.PutBytes(ctx, nil, actRaw)
	if err != nil {
		t.Fatal(err)
	}

	// Execute must return FailedPrecondition with PreconditionFailure(MISSING)
	// naming the missing Directory digest so siso can upload it and retry!
	execResp := runExecuteToDone(t, ctx, execClient, &re.ExecuteRequest{
		InstanceName: "browsish",
		ActionDigest: actDig,
	})
	if execResp.GetStatus().GetCode() != int32(codes.FailedPrecondition) {
		t.Fatalf("expected FailedPrecondition, got code=%d msg=%q", execResp.GetStatus().GetCode(), execResp.GetStatus().GetMessage())
	}
	st := status.FromProto(execResp.GetStatus())
	var pf *errdetails.PreconditionFailure
	for _, det := range st.Details() {
		if p, ok := det.(*errdetails.PreconditionFailure); ok {
			pf = p
			break
		}
	}
	if pf == nil || len(pf.GetViolations()) == 0 {
		t.Fatalf("expected PreconditionFailure detail in ExecuteResponse.Status, got details=%v", st.Details())
	}
	wantSubj := "blobs/" + missingSubDir.Hash + "/" + stringInt(missingSubDir.SizeBytes)
	found := false
	for _, v := range pf.GetViolations() {
		if v.GetType() == "MISSING" && v.GetSubject() == wantSubj {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected MISSING violation for %q, got %+v", wantSubj, pf.GetViolations())
	}
}

func TestServerActiveOrRecent(t *testing.T) {
	cas, err := NewCAS(CASConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(ServerConfig{CAS: cas, ExecEnabled: false})
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.ActiveOrRecent(30 * time.Second); got != 0 {
		t.Fatalf("idle server ActiveOrRecent = %d, want 0", got)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, ln) }()

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	capClient := re.NewCapabilitiesClient(conn)
	if _, err := capClient.GetCapabilities(ctx, &re.GetCapabilitiesRequest{}); err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if got := srv.ActiveOrRecent(30 * time.Second); got == 0 {
		t.Fatalf("recently-used server ActiveOrRecent(30s) = 0, want > 0")
	}
	if got := srv.ActiveOrRecent(0); got != 0 {
		t.Fatalf("completed RPC with grace=0 ActiveOrRecent = %d, want 0", got)
	}
	// Backdate lastRPCUnixNano past grace to verify clean expiry.
	srv.lastRPCUnixNano.Store(time.Now().Add(-time.Minute).UnixNano())
	if got := srv.ActiveOrRecent(30 * time.Second); got != 0 {
		t.Fatalf("expired grace ActiveOrRecent(30s) = %d, want 0", got)
	}
}
