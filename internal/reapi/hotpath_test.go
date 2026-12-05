package reapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// fakeClock is a settable clock for a CAS's touch throttling and R2 sighting
// expiry. It starts on a whole second so file mtimes compare exactly.
type fakeClock struct{ now atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.now.Store(time.Now().Truncate(time.Second).UnixNano())
	return c
}

func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.now.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.now.Add(int64(d)) }

func newTestCAS(t *testing.T, remote ObjectStore) *CAS {
	t.Helper()
	c, err := NewCAS(CASConfig{Dir: t.TempDir(), Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newTestExecutor(t *testing.T, cfg ExecutorConfig) *Executor {
	t.Helper()
	if cfg.WorkDir == "" {
		cfg.WorkDir = t.TempDir()
	}
	cfg.ExecuteEnabled = true
	cfg.DisableSandbox = true
	e, err := NewExecutor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

// stageShellAction stores an Action running `/bin/sh -c script` over an empty
// input root and returns its digest.
func stageShellAction(t *testing.T, ctx context.Context, cas *CAS, script string, outputs ...string) *re.Digest {
	t.Helper()
	cmdRaw, err := proto.Marshal(&re.Command{Arguments: []string{"/bin/sh", "-c", script}, OutputPaths: outputs})
	if err != nil {
		t.Fatal(err)
	}
	cmdDig, err := cas.PutBytes(ctx, nil, cmdRaw)
	if err != nil {
		t.Fatal(err)
	}
	actRaw, err := proto.Marshal(&re.Action{CommandDigest: cmdDig, InputRootDigest: EmptyDigest})
	if err != nil {
		t.Fatal(err)
	}
	actDig, err := cas.PutBytes(ctx, nil, actRaw)
	if err != nil {
		t.Fatal(err)
	}
	return actDig
}

func runActionReq(d *re.Digest) *pb.RunREAPIActionRequest {
	return &pb.RunREAPIActionRequest{InstanceName: "browsish", ActionDigestHash: d.Hash, ActionDigestSize: d.SizeBytes}
}

func serveExecution(t *testing.T, srv *Server) re.ExecutionClient {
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
	return re.NewExecutionClient(conn)
}

// An executed action's ActionResult goes to R2 once: the executing worker
// writes it through, and the requester only warms its own L1.
func TestExecuteWritesActionResultToR2Once(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		workerNodeID string
	}{
		{name: "dispatched to another worker", workerNodeID: "node-b"},
		{name: "executed on the requester", workerNodeID: "node-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemObjectStore()
			casA := newTestCAS(t, store)
			workerCAS := newTestCAS(t, store)
			if tc.workerNodeID == "node-a" {
				workerCAS = casA
			}
			exec := newTestExecutor(t, ExecutorConfig{CAS: workerCAS, NodeID: tc.workerNodeID})
			srv, err := NewServer(ServerConfig{CAS: casA, Dispatcher: exec, RequesterNodeID: "node-a", ExecEnabled: true})
			if err != nil {
				t.Fatal(err)
			}
			client := serveExecution(t, srv)

			actDig := stageShellAction(t, ctx, casA, "echo once > out.txt", "out.txt")
			resp := runExecuteToDone(t, ctx, client, &re.ExecuteRequest{InstanceName: "browsish", ActionDigest: actDig})
			if resp.GetStatus().GetCode() != 0 || resp.GetResult().GetExitCode() != 0 {
				t.Fatalf("Execute: status=%v exit=%d", resp.GetStatus(), resp.GetResult().GetExitCode())
			}
			if got := store.putsUnder("/ac/"); got != 1 {
				t.Fatalf("ActionResult R2 puts = %d, want 1", got)
			}
			if _, err := os.Stat(casA.localACPath("browsish", actDig)); err != nil {
				t.Fatalf("requester L1 Action Cache entry: %v", err)
			}
		})
	}
}

func TestPutActionResultSkipsRepeatR2Write(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	clock := newFakeClock()
	cas := newTestCAS(t, store)
	cas.now = clock.Now
	actDig := DigestBytes([]byte("action"))
	res := &re.ActionResult{ExitCode: 0, StdoutRaw: []byte("a")}

	put := func() {
		t.Helper()
		if err := cas.PutActionResult(ctx, "browsish", actDig, res); err != nil {
			t.Fatal(err)
		}
	}
	put()
	put()
	if got := store.putsUnder("/ac/"); got != 1 {
		t.Fatalf("identical repeat: R2 AC puts = %d, want 1", got)
	}
	res.StdoutRaw = []byte("b")
	put()
	if got := store.putsUnder("/ac/"); got != 2 {
		t.Fatalf("changed result: R2 AC puts = %d, want 2", got)
	}
	clock.Advance(remoteKnownTTL)
	put()
	if got := store.putsUnder("/ac/"); got != 3 {
		t.Fatalf("expired sighting: R2 AC puts = %d, want 3", got)
	}

	// A result fetched from R2 is known to be there already.
	fresh := newTestCAS(t, store)
	got, err := fresh.GetActionResult(ctx, "browsish", actDig)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.PutActionResult(ctx, "browsish", actDig, got); err != nil {
		t.Fatal(err)
	}
	if got := store.putsUnder("/ac/"); got != 3 {
		t.Fatalf("re-put of fetched result: R2 AC puts = %d, want 3", got)
	}
}

func TestL1HitTouchIsThrottled(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock()
	cas := newTestCAS(t, nil)
	cas.now = clock.Now
	d, err := cas.PutBytes(ctx, nil, []byte("sysroot header"))
	if err != nil {
		t.Fatal(err)
	}
	p := cas.localBlobPath(d)
	old := clock.Now().Add(-24 * time.Hour)
	ageBlob := func() {
		t.Helper()
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	hitMtime := func() time.Time {
		t.Helper()
		if _, err := cas.EnsureLocal(ctx, d); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return st.ModTime()
	}

	ageBlob()
	if got := hitMtime(); !got.Equal(clock.Now()) {
		t.Fatalf("first hit: mtime %v, want touched to %v", got, clock.Now())
	}
	ageBlob()
	clock.Advance(touchInterval - time.Second)
	if got := hitMtime(); !got.Equal(old) {
		t.Fatalf("hit within touchInterval: mtime %v, want untouched %v", got, old)
	}
	clock.Advance(time.Second)
	if got := hitMtime(); !got.Equal(clock.Now()) {
		t.Fatalf("hit after touchInterval: mtime %v, want touched to %v", got, clock.Now())
	}
}

func TestWritableDirsScopedToWorkDirAndOutputs(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	for _, d := range []string{
		"sysroot/usr/include/linux",
		"third_party/llvm/bin",
		"out/Release/obj/foo",
		"out/gen",
	} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "out/Release")
	got := writableDirs(root, work, []string{
		filepath.Join(work, "obj/foo/bar.o"),
		filepath.Join(root, "out/gen"),
		filepath.Join(root, "link/escape"),
	})
	want := []string{
		root,
		filepath.Join(root, "out"),
		filepath.Join(root, "out/Release"),
		filepath.Join(root, "out/Release/obj"),
		filepath.Join(root, "out/Release/obj/foo"),
		filepath.Join(root, "out/gen"),
	}
	if len(got) != len(want) {
		t.Fatalf("writableDirs = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("writableDirs = %q, want %q", got, want)
		}
	}
}

func TestActionTeardownDoesNotHoldSlot(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	removing := make(chan string, 1)
	release := make(chan struct{})
	exec, err := NewExecutor(ExecutorConfig{
		WorkDir:        workDir,
		CAS:            newTestCAS(t, nil),
		MaxConcurrency: 1,
		ExecuteEnabled: true,
		DisableSandbox: true,
		removeAll: func(p string) error {
			removing <- p
			<-release
			return os.RemoveAll(p)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := exec.RunAction(ctx, runActionReq(stageShellAction(t, ctx, exec.cfg.CAS, "echo hi > out.txt", "out.txt")))
	if err != nil || resp.GetGrpcCode() != 0 || resp.GetExitCode() != 0 {
		t.Fatalf("RunAction: err=%v resp=%v", err, resp)
	}
	trashed := <-removing
	// The result returned and the slot is free while the delete is still blocked.
	if n := len(exec.sem); n != 0 {
		t.Fatalf("slot still held during teardown: %d of 1 in use", n)
	}
	if entries, _ := os.ReadDir(filepath.Join(workDir, "work")); len(entries) != 0 {
		t.Fatalf("action dir left in work/: %v", entries)
	}
	if filepath.Dir(trashed) != filepath.Join(workDir, "trash") {
		t.Fatalf("deleting %s, want a dir under trash/", trashed)
	}
	close(release)
	exec.Close()
	if entries, _ := os.ReadDir(filepath.Join(workDir, "trash")); len(entries) != 0 {
		t.Fatalf("trash not drained by Close: %v", entries)
	}
}

func TestExecutorStartupSweepsLeftoverActionDirs(t *testing.T) {
	workDir := t.TempDir()
	for _, d := range []string{"work/stale-exec/root/obj", "trash/half-deleted/root"} {
		if err := os.MkdirAll(filepath.Join(workDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exec, err := NewExecutor(ExecutorConfig{WorkDir: workDir, CAS: newTestCAS(t, nil)})
	if err != nil {
		t.Fatal(err)
	}
	exec.Close()
	for _, d := range []string{"work", "trash"} {
		if entries, _ := os.ReadDir(filepath.Join(workDir, d)); len(entries) != 0 {
			t.Fatalf("%s/ not swept: %v", d, entries)
		}
	}
}

// LinkInput relies on materializeDirectory having created every directory.
func TestLinkInputDoesNotCreateParents(t *testing.T) {
	ctx := context.Background()
	cas := newTestCAS(t, nil)
	d, err := cas.PutBytes(ctx, nil, []byte("header"))
	if err != nil {
		t.Fatal(err)
	}
	err = cas.LinkInput(ctx, d, filepath.Join(t.TempDir(), "missing", "h.h"), false)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("LinkInput into missing parent: err=%v, want fs.ErrNotExist", err)
	}
}

// readOnly hides every method but Read, so PutStream cannot seek back over it.
type readOnly struct{ r io.Reader }

func (o readOnly) Read(p []byte) (int, error) { return o.r.Read(p) }

func TestPutStreamDigestsInOnePass(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	cas := newTestCAS(t, store)
	data := bytes.Repeat([]byte("obj"), 100_000)
	want := DigestBytes(data)

	d, err := cas.PutStream(ctx, readOnly{bytes.NewReader(data)})
	if err != nil {
		t.Fatal(err)
	}
	if d.Hash != want.Hash || d.SizeBytes != want.SizeBytes {
		t.Fatalf("digest %s/%d, want %s/%d", d.Hash, d.SizeBytes, want.Hash, want.SizeBytes)
	}
	if !cas.ExistsLocal(d) {
		t.Fatal("blob not in L1")
	}
	store.mu.Lock()
	remote := store.objects[cas.remoteBlobKey(d)]
	store.mu.Unlock()
	if !bytes.Equal(remote, data) {
		t.Fatalf("R2 holds %d bytes, want the %d stored", len(remote), len(data))
	}
	if _, err := cas.PutStream(ctx, readOnly{bytes.NewReader(data)}); err != nil {
		t.Fatal(err)
	}
	if got := store.puts.Load(); got != 1 {
		t.Fatalf("R2 puts = %d after storing the same output twice, want 1", got)
	}
}

func TestFindMissingTrustsRecentR2Sightings(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	d, err := newTestCAS(t, store).PutBytes(ctx, nil, []byte("uploaded by another node"))
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeClock()
	cas := newTestCAS(t, store)
	cas.now = clock.Now

	find := func(wantHeads int64) {
		t.Helper()
		missing, err := cas.FindMissing(ctx, []*re.Digest{d})
		if err != nil {
			t.Fatal(err)
		}
		if len(missing) != 0 {
			t.Fatalf("missing = %v, want none", missing)
		}
		if got := store.heads.Load(); got != wantHeads {
			t.Fatalf("R2 HEADs = %d, want %d", got, wantHeads)
		}
	}
	find(1)
	find(1)
	clock.Advance(remoteKnownTTL)
	find(2)
}

func TestGetDirectoryServesParsedProtoFromMemory(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	raw, err := proto.Marshal(&re.Directory{Files: []*re.FileNode{{Name: "a.h", Digest: DigestBytes([]byte("a"))}}})
	if err != nil {
		t.Fatal(err)
	}
	d, err := newTestCAS(t, store).PutBytes(ctx, nil, raw)
	if err != nil {
		t.Fatal(err)
	}
	cas := newTestCAS(t, store)
	first, err := cas.GetDirectory(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	// With the blob gone from both tiers, only the in-memory cache can answer.
	if err := os.Remove(cas.localBlobPath(d)); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, cas.remoteBlobKey(d)); err != nil {
		t.Fatal(err)
	}
	second, err := cas.GetDirectory(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatal("second GetDirectory did not return the cached proto")
	}

	bad, err := cas.PutBytes(ctx, nil, []byte{0xff, 0xff, 0xff})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cas.GetDirectory(ctx, bad); !errors.Is(err, ErrInvalidDirectory) {
		t.Fatalf("GetDirectory of a non-Directory blob: err=%v, want ErrInvalidDirectory", err)
	}
}

func TestDirCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := newDirCache(100)
	a, b, cc := &re.Directory{}, &re.Directory{}, &re.Directory{}
	c.add("a", a, 40)
	c.add("b", b, 40)
	if _, ok := c.get("a"); !ok {
		t.Fatal("a missing")
	}
	c.add("c", cc, 40) // over budget: evicts b, the least recently used
	if _, ok := c.get("b"); ok {
		t.Fatal("b survived eviction")
	}
	for _, k := range []string{"a", "c"} {
		if _, ok := c.get(k); !ok {
			t.Fatalf("%s evicted", k)
		}
	}
	c.add("huge", &re.Directory{}, 101)
	if _, ok := c.get("huge"); ok {
		t.Fatal("entry larger than the whole budget was cached")
	}
}

type countingDispatcher struct{ calls atomic.Int32 }

func (d *countingDispatcher) Dispatch(context.Context, *pb.RunREAPIActionRequest) (*pb.RunREAPIActionResponse, error) {
	d.calls.Add(1)
	return &pb.RunREAPIActionResponse{WorkerNodeId: "remote"}, nil
}

func TestLocalFirstDispatcherSpillsWhenLocalCannotStart(t *testing.T) {
	ctx := context.Background()
	var admit atomic.Bool
	admit.Store(true)
	exec := newTestExecutor(t, ExecutorConfig{
		CAS:            newTestCAS(t, nil),
		NodeID:         "local",
		MaxConcurrency: 1,
		Admit: func() (bool, string) {
			if !admit.Load() {
				return false, "CPU pressure"
			}
			return true, ""
		},
	})
	actDig := stageShellAction(t, ctx, exec.cfg.CAS, "true")

	for _, tc := range []struct {
		name      string
		setup     func() (undo func())
		mutate    func(*pb.RunREAPIActionRequest)
		wantNode  string
		wantSpill int32
	}{
		{name: "free slot runs locally", wantNode: "local"},
		{
			name: "busy slots spill",
			setup: func() func() {
				exec.sem <- struct{}{}
				return func() { <-exec.sem }
			},
			wantNode: "remote", wantSpill: 1,
		},
		{
			name: "admission hold spills",
			setup: func() func() {
				admit.Store(false)
				return func() { admit.Store(true) }
			},
			wantNode: "remote", wantSpill: 1,
		},
		{
			name:     "other ISA spills",
			mutate:   func(r *pb.RunREAPIActionRequest) { r.Isa = "riscv64" },
			wantNode: "remote", wantSpill: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := &countingDispatcher{}
			d := &LocalFirstDispatcher{Local: exec, Remote: remote}
			if tc.setup != nil {
				defer tc.setup()()
			}
			req := runActionReq(actDig)
			if tc.mutate != nil {
				tc.mutate(req)
			}
			resp, err := d.Dispatch(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetWorkerNodeId() != tc.wantNode || resp.GetGrpcCode() != 0 {
				t.Fatalf("ran on %q (code %d %q), want %q", resp.GetWorkerNodeId(), resp.GetGrpcCode(), resp.GetGrpcMessage(), tc.wantNode)
			}
			if got := remote.calls.Load(); got != tc.wantSpill {
				t.Fatalf("controller dispatches = %d, want %d", got, tc.wantSpill)
			}
		})
	}
}

type inspectingDispatcher struct {
	inner   Dispatcher
	lastReq *pb.RunREAPIActionRequest
	lastRes *pb.RunREAPIActionResponse
}

func (d *inspectingDispatcher) Dispatch(ctx context.Context, req *pb.RunREAPIActionRequest) (*pb.RunREAPIActionResponse, error) {
	d.lastReq = req
	resp, err := d.inner.Dispatch(ctx, req)
	d.lastRes = resp
	return resp, err
}

func TestExecuteInlinesActionCommandOutputsAndPeerHints(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	casA := newTestCAS(t, store)
	casB := newTestCAS(t, store)

	execB := newTestExecutor(t, ExecutorConfig{
		CAS:      casB,
		NodeID:   "node-b",
		PeerAddr: func() string { return "10.0.0.2:9185" },
	})
	insp := &inspectingDispatcher{inner: execB}
	srvA, err := NewServer(ServerConfig{
		CAS:               casA,
		Dispatcher:        insp,
		RequesterNodeID:   "node-a",
		RequesterPeerAddr: func() string { return "10.0.0.1:9185" },
		ExecEnabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := serveExecution(t, srvA)

	// Produce a small .d depfile, a small .o, and a >256 KiB large .o.
	script := `printf 'foo.o: foo.cc\n' > foo.o.d
dd if=/dev/zero bs=1024 count=32 2>/dev/null | tr '\0' 'a' > small.o
dd if=/dev/zero bs=1024 count=300 2>/dev/null | tr '\0' 'b' > large.o`
	actDig := stageShellAction(t, ctx, casA, script, "foo.o.d", "small.o", "large.o")

	casGetsBeforeExec := store.getsUnder("/cas/")
	resp := runExecuteToDone(t, ctx, client, &re.ExecuteRequest{InstanceName: "browsish", ActionDigest: actDig})
	if resp.GetStatus().GetCode() != 0 || resp.GetResult().GetExitCode() != 0 {
		t.Fatalf("Execute failed: status=%v exit=%d stderr=%q", resp.GetStatus(), resp.GetResult().GetExitCode(), string(resp.GetResult().GetStderrRaw()))
	}

	// Worker must have used the inlined Action and Command with ZERO CAS R2 GETs.
	if gotGets := store.getsUnder("/cas/") - casGetsBeforeExec; gotGets != 0 {
		t.Fatalf("worker performed %d CAS R2 GETs despite inlined Action/Command, want 0", gotGets)
	}
	if insp.lastReq.GetRequesterPeerAddr() != "10.0.0.1:9185" {
		t.Fatalf("RequesterPeerAddr = %q, want 10.0.0.1:9185", insp.lastReq.GetRequesterPeerAddr())
	}
	if len(insp.lastReq.GetActionProto()) == 0 || len(insp.lastReq.GetCommandProto()) == 0 {
		t.Fatalf("expected non-empty inlined ActionProto and CommandProto")
	}
	if insp.lastRes.GetWorkerPeerAddr() != "10.0.0.2:9185" {
		t.Fatalf("WorkerPeerAddr = %q, want 10.0.0.2:9185", insp.lastRes.GetWorkerPeerAddr())
	}
	if len(insp.lastRes.GetInlineOutputs()) != 2 {
		t.Fatalf("InlineOutputs count = %d, want 2 (foo.o.d + small.o, excluding 300 KiB large.o)", len(insp.lastRes.GetInlineOutputs()))
	}

	// Requester L1 must already hold foo.o.d and small.o with ZERO R2 GETs.
	byPath := make(map[string]*re.Digest)
	for _, of := range resp.GetResult().GetOutputFiles() {
		byPath[of.Path] = of.Digest
	}
	getsBeforeRead := store.gets.Load()
	depBytes, err := casA.GetBytes(ctx, byPath["foo.o.d"])
	if err != nil || string(depBytes) != "foo.o: foo.cc\n" {
		t.Fatalf("casA.GetBytes(foo.o.d): err=%v data=%q", err, string(depBytes))
	}
	smallBytes, err := casA.GetBytes(ctx, byPath["small.o"])
	if err != nil || len(smallBytes) != 32*1024 {
		t.Fatalf("casA.GetBytes(small.o): err=%v len=%d", err, len(smallBytes))
	}
	if gotGets := store.gets.Load() - getsBeforeRead; gotGets != 0 {
		t.Fatalf("requester performed %d R2 GETs for inlined outputs, want 0", gotGets)
	}
	// Large output (>256 KiB) was not inlined and fetches cleanly from R2.
	largeBytes, err := casA.GetBytes(ctx, byPath["large.o"])
	if err != nil || len(largeBytes) != 300*1024 {
		t.Fatalf("casA.GetBytes(large.o): err=%v len=%d", err, len(largeBytes))
	}
	if gotGets := store.gets.Load() - getsBeforeRead; gotGets != 1 {
		t.Fatalf("expected 1 R2 GET for large.o, got %d", gotGets)
	}

	// Corrupted inline blob must be rejected by CacheBlobLocal.
	if err := casA.CacheBlobLocal(byPath["foo.o.d"], []byte("tampered")); err == nil {
		t.Fatalf("CacheBlobLocal accepted mismatched bytes")
	}

	// Corrupted ActionProto in request must not be trusted; worker falls back to CAS.
	badReq := runActionReq(actDig)
	badReq.ActionProto = []byte("corrupt-bytes")
	badReq.CommandProto = []byte("corrupt-cmd")
	r2, err := execB.RunAction(ctx, badReq)
	if err != nil || r2.GetGrpcCode() != 0 || r2.GetExitCode() != 0 {
		t.Fatalf("worker failed to fall back on corrupt inline proto: err=%v resp=%v", err, r2)
	}
}

// TestL1SurvivingR2GCRecoversExecuteOnReupload verifies board #15904: when R2
// GC deletes a blob that still lives in node A's local L1, Execute's MISSING
// response evicts the stale remote sighting so FindMissing, QueryWriteStatus,
// PutReader, and PutBytes re-upload the blob to R2 and the retry succeeds
// instead of looping on MISSING forever. It also verifies that repeated Put
// skips do not slide remoteKnown forward past remoteKnownTTL.
func TestL1SurvivingR2GCRecoversExecuteOnReupload(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	clock := newFakeClock()
	casA := newTestCAS(t, store)
	casA.now = clock.Now
	casB := newTestCAS(t, store)

	execB := newTestExecutor(t, ExecutorConfig{
		CAS:    casB,
		NodeID: "node-b",
	})
	srvA, err := NewServer(ServerConfig{
		CAS:             casA,
		Dispatcher:      execB,
		RequesterNodeID: "node-a",
		ExecEnabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := serveExecution(t, srvA)

	// Stage an action that reads an input file `in.txt`.
	inputData := []byte("survives in L1 past 14d R2 GC")
	inDig, err := casA.PutBytes(ctx, nil, inputData)
	if err != nil {
		t.Fatal(err)
	}
	rootDir := &re.Directory{Files: []*re.FileNode{{Name: "in.txt", Digest: inDig}}}
	rootBytes, err := proto.Marshal(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	rootDig, err := casA.PutBytes(ctx, nil, rootBytes)
	if err != nil {
		t.Fatal(err)
	}
	cmd := &re.Command{
		Arguments:   []string{"/bin/sh", "-c", "cat in.txt > out.txt"},
		OutputFiles: []string{"out.txt"},
	}
	cmdBytes, err := proto.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}
	cmdDig, err := casA.PutBytes(ctx, nil, cmdBytes)
	if err != nil {
		t.Fatal(err)
	}
	act := &re.Action{CommandDigest: cmdDig, InputRootDigest: rootDig, DoNotCache: true}
	actBytes, err := proto.Marshal(act)
	if err != nil {
		t.Fatal(err)
	}
	actDig, err := casA.PutBytes(ctx, nil, actBytes)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate R2 GC deleting in.txt while node A still holds it in L1.
	if err := store.Delete(ctx, casA.remoteBlobKey(inDig)); err != nil {
		t.Fatal(err)
	}
	if !casA.ExistsLocal(inDig) {
		t.Fatal("precondition: inDig should still exist in node A L1")
	}

	// 1. First Execute fails with FailedPrecondition (MISSING) from node B, and
	//    srvA must forget remoteKnown for inDig despite L1 still holding it.
	resp1 := runExecuteToDone(t, ctx, client, &re.ExecuteRequest{InstanceName: "browsish", ActionDigest: actDig})
	if codes.Code(resp1.GetStatus().GetCode()) != codes.FailedPrecondition {
		t.Fatalf("first Execute status = %v, want FailedPrecondition (MISSING)", resp1.GetStatus())
	}
	if casA.IsDurablyKnown(inDig) {
		t.Fatal("IsDurablyKnown(inDig) = true after MISSING, want false")
	}
	qws, err := srvA.QueryWriteStatus(ctx, &bytestream.QueryWriteStatusRequest{
		ResourceName: "browsish/uploads/u1/blobs/" + inDig.Hash + "/" + "29",
	})
	if err != nil {
		t.Fatalf("QueryWriteStatus: %v", err)
	}
	if qws.GetComplete() {
		t.Fatalf("QueryWriteStatus.Complete = true for R2-deleted blob, want false")
	}

	// 2. FindMissing reports inDig missing and PutReader re-uploads it to R2.
	missing, err := casA.FindMissing(ctx, []*re.Digest{inDig})
	if err != nil {
		t.Fatalf("FindMissing: %v", err)
	}
	if len(missing) != 1 || missing[0].Hash != inDig.Hash {
		t.Fatalf("FindMissing = %v, want [%s]", missing, inDig.Hash)
	}
	if err := casA.PutReader(ctx, inDig, bytes.NewReader(inputData)); err != nil {
		t.Fatalf("PutReader re-upload: %v", err)
	}
	if _, ok, err := store.Head(ctx, casA.remoteBlobKey(inDig)); err != nil || !ok {
		t.Fatalf("inDig not restored to R2 after PutReader: ok=%v err=%v", ok, err)
	}

	// 3. Retry Execute succeeds immediately after the single client re-upload.
	resp2 := runExecuteToDone(t, ctx, client, &re.ExecuteRequest{InstanceName: "browsish", ActionDigest: actDig})
	if resp2.GetStatus().GetCode() != 0 || resp2.GetResult().GetExitCode() != 0 {
		t.Fatalf("retry Execute failed: status=%v exit=%d stderr=%q", resp2.GetStatus(), resp2.GetResult().GetExitCode(), string(resp2.GetResult().GetStderrRaw()))
	}

	// 4. Repeated PutBytes within remoteKnownTTL must NOT slide remoteKnown
	//    forward indefinitely; once remoteKnownTTL elapses from the real R2
	//    sighting, a deleted R2 object is detected by FindMissing and re-uploaded
	//    by PutBytes even though L1 still holds it.
	clock.Advance(remoteKnownTTL - time.Minute)
	if _, err := casA.PutBytes(ctx, inDig, inputData); err != nil {
		t.Fatalf("PutBytes within TTL: %v", err)
	}
	if err := store.Delete(ctx, casA.remoteBlobKey(inDig)); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	missing, err = casA.FindMissing(ctx, []*re.Digest{inDig})
	if err != nil {
		t.Fatalf("FindMissing after TTL: %v", err)
	}
	if len(missing) != 1 || missing[0].Hash != inDig.Hash {
		t.Fatalf("FindMissing after TTL = %v, want [%s] (PutBytes must not slide remoteKnownTTL)", missing, inDig.Hash)
	}
	if _, err := casA.PutBytes(ctx, inDig, inputData); err != nil {
		t.Fatalf("PutBytes re-upload after TTL: %v", err)
	}
	if _, ok, err := store.Head(ctx, casA.remoteBlobKey(inDig)); err != nil || !ok {
		t.Fatalf("inDig not restored to R2 after TTL PutBytes: ok=%v err=%v", ok, err)
	}
}

// TestL1ActionCacheSurvivingR2GCExpires verifies board #15904 for Action Cache:
// once remoteKnownTTL expires, an L1 Action Cache file whose R2 object was GC'd
// is not served as a zombie hit and is cleaned from L1.
func TestL1ActionCacheSurvivingR2GCExpires(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	clock := newFakeClock()
	cas := newTestCAS(t, store)
	cas.now = clock.Now

	actDig := DigestBytes([]byte("ac-gc-action"))
	want := &re.ActionResult{ExitCode: 0, StdoutRaw: []byte("ok")}
	if err := cas.PutActionResult(ctx, "browsish", actDig, want); err != nil {
		t.Fatal(err)
	}

	// Simulate R2 GC deleting the Action Cache entry while L1 still holds it.
	if err := store.Delete(ctx, cas.remoteACKey("browsish", actDig)); err != nil {
		t.Fatal(err)
	}

	// Within remoteKnownTTL, L1 serves the hot entry without hitting R2.
	getsBefore := store.gets.Load()
	if got, err := cas.GetActionResult(ctx, "browsish", actDig); err != nil || string(got.StdoutRaw) != "ok" {
		t.Fatalf("GetActionResult within TTL: got=%v err=%v", got, err)
	}
	if store.gets.Load() != getsBefore {
		t.Fatalf("expected 0 R2 GETs within TTL, got %d", store.gets.Load()-getsBefore)
	}

	// Once remoteKnownTTL expires, GetActionResult must re-check R2, observe
	// ErrNotFound, and delete the stale L1 AC file.
	clock.Advance(remoteKnownTTL)
	if got, err := cas.GetActionResult(ctx, "browsish", actDig); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetActionResult after TTL = (%v, %v), want ErrNotFound", got, err)
	}
	if _, err := os.Stat(cas.localACPath("browsish", actDig)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stale L1 AC file was not removed: stat err=%v", err)
	}
}
