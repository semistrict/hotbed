package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/nbd"
	"github.com/semistrict/hotbed/internal/vm"
)

type fakeFalsimRunner struct {
	mu      sync.Mutex
	specs   []FalsimRunSpec
	runFunc func(ctx context.Context, spec FalsimRunSpec) error
}

func (f *fakeFalsimRunner) Run(ctx context.Context, spec FalsimRunSpec) error {
	f.mu.Lock()
	f.specs = append(f.specs, spec)
	fn := f.runFunc
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, spec)
	}
	return nil
}

type fakeFalsimVersionReader struct {
	data []byte
}

func (f *fakeFalsimVersionReader) ReadVersion(_ context.Context, _, _, _, offset uint64, length uint32) ([]byte, uint64, error) {
	capBytes := uint64(len(f.data))
	if length == 0 {
		return nil, capBytes, nil
	}
	if offset >= capBytes {
		return nil, capBytes, nil
	}
	end := min(offset+uint64(length), capBytes)
	out := make([]byte, end-offset)
	copy(out, f.data[offset:end])
	return out, capBytes, nil
}

type fakeFalsimControllerClient struct {
	hotbedv1connect.UnimplementedFalsimServiceHandler
	mu            sync.Mutex
	reported      []*pb.WorkerFalsimShardStatus
	runs          map[string]*pb.FalsimRun
	snaps         map[string]*pb.FalsimRootfsSnapshot
	planFunc      func(context.Context, *pb.PlanFalsimRootfsRequest) (*pb.PlanFalsimRootfsResponse, error)
	commitFunc    func(context.Context, *pb.CommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error)
	lastPlanReq   *pb.PlanFalsimRootfsRequest
	lastCommitReq *pb.CommitFalsimRootfsRequest
}

func (f *fakeFalsimControllerClient) ReportFalsimShardStatus(_ context.Context, req *pb.ReportFalsimShardStatusRequest) (*pb.ReportFalsimShardStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reported = append(f.reported, clone(req.GetStatus()))
	return &pb.ReportFalsimShardStatusResponse{}, nil
}

func (f *fakeFalsimControllerClient) PlanFalsimRootfs(ctx context.Context, req *pb.PlanFalsimRootfsRequest) (*pb.PlanFalsimRootfsResponse, error) {
	f.mu.Lock()
	f.lastPlanReq = clone(req)
	fn := f.planFunc
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	paths := make([]string, 0, len(req.GetFiles()))
	for _, ent := range req.GetFiles() {
		paths = append(paths, ent.GetPath())
	}
	return &pb.PlanFalsimRootfsResponse{
		UpToDate:       false,
		UploadPaths:    paths,
		ManifestSha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, nil
}

func (f *fakeFalsimControllerClient) CommitFalsimRootfs(ctx context.Context, req *pb.CommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error) {
	f.mu.Lock()
	f.lastCommitReq = clone(req)
	fn := f.commitFunc
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	snap := &pb.FalsimRootfsSnapshot{
		Id:        "fsnap-test01",
		Project:   req.GetProject(),
		Name:      req.GetName(),
		RootRef:   "cladefs-snap://fsnap-test01",
		RootHash:  "sha256:" + req.GetManifestSha256(),
		Cell:      req.GetCell(),
		SizeBytes: req.GetSizeBytes(),
	}
	f.mu.Lock()
	if f.snaps == nil {
		f.snaps = map[string]*pb.FalsimRootfsSnapshot{}
	}
	f.snaps[snap.Id] = snap
	f.mu.Unlock()
	return snap, nil
}

func (f *fakeFalsimControllerClient) GetFalsimRootfs(_ context.Context, req *pb.GetFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snaps[req.GetId()], nil
}

func (f *fakeFalsimControllerClient) StartFalsimRun(_ context.Context, req *pb.StartFalsimRunRequest) (*pb.FalsimRun, error) {
	run := &pb.FalsimRun{
		Id:              "fsim-test01",
		Project:         req.GetProject(),
		SessionId:       req.GetSessionId(),
		Kind:            req.GetKind(),
		State:           "completed",
		ShardsRequested: max(req.GetShards(), int32(1)),
		Progress:        &pb.FalsimProgress{Branches: 10, Passed: 10, Features: 42, Status: "done"},
		SummaryJson:     `{"total_branches":10,"passed":10,"failed":0}`,
		ArtifactToken:   "tok-bridge",
		Artifacts: []*pb.FalsimArtifact{
			{Name: "report.json", ContentType: "application/json", Path: "/falsim-artifacts/fsim-test01/report.json"},
		},
		Shards: []*pb.FalsimShard{
			{ShardIndex: 0, ShardCount: 1, Hostname: "worker-1", State: "completed"},
		},
	}
	f.mu.Lock()
	if f.runs == nil {
		f.runs = map[string]*pb.FalsimRun{}
	}
	f.runs[run.Id] = run
	f.mu.Unlock()
	return run, nil
}

func (f *fakeFalsimControllerClient) GetFalsimRun(_ context.Context, req *pb.GetFalsimRunRequest) (*pb.FalsimRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs[req.GetId()], nil
}

func (f *fakeFalsimControllerClient) ListFalsimRuns(context.Context, *pb.ListFalsimRunsRequest) (*pb.ListFalsimRunsResponse, error) {
	return &pb.ListFalsimRunsResponse{}, nil
}

func (f *fakeFalsimControllerClient) CancelFalsimRun(_ context.Context, req *pb.CancelFalsimRunRequest) (*pb.FalsimRun, error) {
	return &pb.FalsimRun{Id: req.GetId(), State: "cancelled"}, nil
}

func (f *fakeFalsimControllerClient) ListFalsimRootfs(context.Context, *pb.ListFalsimRootfsRequest) (*pb.ListFalsimRootfsResponse, error) {
	return &pb.ListFalsimRootfsResponse{}, nil
}

func (f *fakeFalsimControllerClient) DeleteFalsimRootfs(_ context.Context, req *pb.DeleteFalsimRootfsRequest) (*pb.DeleteFalsimRootfsResponse, error) {
	return &pb.DeleteFalsimRootfsResponse{Id: req.GetId(), Deleted: true}, nil
}

func TestWorkerFalsimShardNBDAndArtifacts(t *testing.T) {
	t.Parallel()

	// Mock R2 artifact upload server.
	var mu sync.Mutex
	uploaded := map[string][]byte{}
	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		name := filepath.Base(r.URL.Path)
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploaded[name] = b
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			b, ok := uploaded[name]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(artSrv.Close)

	rootfsImage := bytes.Repeat([]byte("EXT4-SNAPSHOT-BYTES-"), 4096)
	ctrlClient := &fakeFalsimControllerClient{}
	var nbdVerified bool
	runner := &fakeFalsimRunner{
		runFunc: func(ctx context.Context, spec FalsimRunSpec) error {
			// Verify spec.json rewrote cladefs-snap:// -> nbd+unix:// and can be read via NBD!
			specPath := filepath.Join(spec.RunDir, "spec.json")
			raw, err := os.ReadFile(specPath)
			if err != nil {
				return err
			}
			var parsed struct {
				Nodes []struct {
					Root     string `json:"root"`
					RootHash string `json:"root_hash"`
				} `json:"nodes"`
			}
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return err
			}
			if len(parsed.Nodes) != 1 || !strings.HasPrefix(parsed.Nodes[0].Root, "nbd+unix://") {
				t.Errorf("expected rewritten nbd+unix:// root, got %+v", parsed.Nodes)
			}
			if parsed.Nodes[0].RootHash != "sha256:deadbeef" {
				t.Errorf("expected root_hash=sha256:deadbeef, got %q", parsed.Nodes[0].RootHash)
			}
			sock := strings.TrimPrefix(parsed.Nodes[0].Root, "nbd+unix://")
			c, err := nbd.DialUnix(ctx, sock, "")
			if err != nil {
				return err
			}
			defer c.Close()
			buf := make([]byte, 256)
			if _, err := c.ReadAt(buf, 4096); err != nil {
				return err
			}
			if !bytes.Equal(buf, rootfsImage[4096:4096+256]) {
				t.Errorf("NBD read bytes mismatch")
			}
			nbdVerified = true

			if spec.OnProgress != nil {
				spec.OnProgress(&pb.FalsimProgress{
					Branches:       50,
					Passed:         50,
					BranchesPerSec: 25.0,
					Features:       120,
					Status:         "50 branches",
				})
			}

			// Verify FALSIM_DISK_DIR is set to the stable worker-level falsim-disks dir (#8232).
			hasDiskDir := false
			for _, kv := range spec.Env {
				if strings.HasPrefix(kv, "FALSIM_DISK_DIR=") && strings.HasSuffix(kv, "/falsim-disks") {
					hasDiskDir = true
					break
				}
			}
			if !hasDiskDir {
				t.Errorf("expected stable FALSIM_DISK_DIR in env, got %v", spec.Env)
			}
			// Write expected report/repro/html files + sentinel into persistent warm-roots cache.
			warmEntry := filepath.Join(spec.RunDir, "home", "cache", "warm-roots", "key-abc")
			if err := os.MkdirAll(warmEntry, 0o755); err != nil {
				t.Errorf("mkdir warm-roots entry: %v", err)
			} else if err := os.WriteFile(filepath.Join(warmEntry, "root.kf"), []byte("warm"), 0o644); err != nil {
				t.Errorf("write warm-roots entry: %v", err)
			}
			outDir := filepath.Join(spec.RunDir, "out")
			_ = os.WriteFile(filepath.Join(outDir, "report.json"), []byte(`{"name":"test","total_branches":50,"passed":50,"failed":0,"features":120}`), 0o644)
			_ = os.WriteFile(filepath.Join(outDir, "report.html"), []byte(`<html>report</html>`), 0o644)
			_ = os.WriteFile(filepath.Join(outDir, "repro.json"), []byte(`{"seed":1}`), 0o644)
			return nil
		},
	}

	eng := &Engine{
		cfg: EngineConfig{
			Dir:                 t.TempDir(),
			Host:                "baremetal-1",
			Store:               &fake.Store{Root: t.TempDir()},
			ControllerURL:       artSrv.URL,
			FalsimClient:        ctrlClient,
			FalsimHTTPClient:    artSrv.Client(),
			FalsimRunner:        runner,
			FalsimVersionReader: &fakeFalsimVersionReader{data: rootfsImage},
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 16 << 30},
	}

	// Heartbeat must advertise falsim-l0 capability.
	hb := eng.Heartbeat("cl-1")
	if !hasCap(hb.GetResources().GetCapabilities(), CapFalsimL0) {
		t.Fatalf("expected %s capability in heartbeat, got %v", CapFalsimL0, hb.GetResources().GetCapabilities())
	}

	st, err := eng.StartWorkerFalsimShard(t.Context(), &pb.WorkerStartFalsimShardRequest{
		RunId:                 "fsim-abc123",
		ShardIndex:            0,
		ShardCount:            1,
		Kind:                  "explore",
		SpecJson:              `{"name":"test","nodes":[{"name":"n1","root":"cladefs-snap://fsnap-1"}]}`,
		OptionsJson:           `{"mode":"guided","branches":50,"nemesis_enabled":true,"buggify":true}`,
		KnownProbes:           []string{"p1", "p2"},
		WantReportHtml:        true,
		WantRepro:             true,
		ArtifactUploadBaseUrl: artSrv.URL + "/falsim-artifacts/fsim-abc123",
		ArtifactToken:         "test-tok",
		ResolvedRootfs: []*pb.ResolvedFalsimRootfs{
			{
				RootRef:   "cladefs-snap://fsnap-1",
				RootHash:  "sha256:deadbeef",
				Cell:      &pb.CladefsCell{Tenant: 0, Cell: 99, Version: 3},
				SizeBytes: int64(len(rootfsImage)),
			},
		},
	})
	if err != nil {
		t.Fatalf("StartWorkerFalsimShard: %v", err)
	}
	if st.GetState() != "running" {
		t.Fatalf("initial state = %q, want running", st.GetState())
	}

	// Wait for shard goroutine to complete.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := eng.GetWorkerFalsimShard(t.Context(), &pb.WorkerGetFalsimShardRequest{RunId: "fsim-abc123", ShardIndex: 0})
		if err != nil {
			t.Fatal(err)
		}
		if cur.GetState() == "completed" {
			if !nbdVerified {
				t.Fatal("expected NBD read verification inside runner")
			}
			mu.Lock()
			_, hasRep := uploaded["report.json"]
			_, hasHTML := uploaded["report.html"]
			_, hasRepro := uploaded["repro.json"]
			mu.Unlock()
			if !hasRep || !hasHTML || !hasRepro {
				t.Fatalf("missing uploaded artifacts: report=%v html=%v repro=%v", hasRep, hasHTML, hasRepro)
			}
			// Wait briefly for the shard goroutine's deferred cleanup (NBD close,
			// runDir removal, active map retirement) to finish after finishFalsimShard (#8077).
			runDir := filepath.Join(eng.cfg.Dir, "falsim-runs", "fsim-abc123-s0")
			cleanupDeadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(cleanupDeadline) {
				eng.mu.Lock()
				activeShards := len(eng.falsimShards)
				hold := eng.restartHoldLocked()
				eng.mu.Unlock()
				_, statErr := os.Stat(runDir)
				if activeShards == 0 && hold.none() && os.IsNotExist(statErr) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := os.Stat(runDir); !os.IsNotExist(err) {
				t.Fatalf("expected runDir %s wiped after completion", runDir)
			}
			if _, err := os.Stat(filepath.Join(eng.cfg.Dir, "falsim-warm-cache", "key-abc", "root.kf")); err != nil {
				t.Fatalf("expected warm-root cache entry to persist across runDir cleanup: %v", err)
			}
			eng.mu.Lock()
			activeShards := len(eng.falsimShards)
			hold := eng.restartHoldLocked()
			eng.mu.Unlock()
			if activeShards != 0 || !hold.none() {
				t.Fatalf("expected completed shard retired from active map; active=%d hold=%+v", activeShards, hold)
			}
			// 64-bit seed preservation and strict validation in extractFalsimReportSummary (#8050, #8072).
			sum64 := extractFalsimReportSummary([]byte(`{"seed":9007199254740993,"total_branches":1}`))
			if !strings.Contains(sum64, "9007199254740993") {
				t.Fatalf("expected exact 64-bit seed in summary, got %q", sum64)
			}
			if bad := extractFalsimReportSummary([]byte(`null`)); bad != "" {
				t.Fatalf("expected empty summary for null JSON, got %q", bad)
			}
			if bad := extractFalsimReportSummary([]byte(`{"total_branches":1} trailing`)); bad != "" {
				t.Fatalf("expected empty summary for trailing garbage, got %q", bad)
			}
			// Repro snapshot ref rewriting (#8089) & execution error verdict check (#8088).
			rewritten := rewriteReproSnapshotRefs(
				[]byte(`{"spec":{"nodes":[{"name":"n1","root":"nbd+unix:///run/hbf/r0.nbd","root_hash":"abc"}]}}`),
				map[string]string{"nbd+unix:///run/hbf/r0.nbd": "cladefs-snap://fsnap-1"},
			)
			if !strings.Contains(string(rewritten), "cladefs-snap://fsnap-1") || strings.Contains(string(rewritten), "nbd+unix://") {
				t.Fatalf("expected repro rewritten to cladefs-snap://, got %s", rewritten)
			}
			if msg := reportExecutionError([]byte(`{"verdict":"error","error":"kvm open failed"}`)); msg == "" {
				t.Fatalf("expected reportExecutionError to detect verdict=error")
			}
			return
		}
		if cur.GetState() == "failed" {
			t.Fatalf("shard failed unexpectedly: %s", cur.GetError())
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for falsim shard to complete")
}

func TestFalsimBridgePlanCommitAndExplore(t *testing.T) {
	t.Parallel()
	ctrlClient := &fakeFalsimControllerClient{}
	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/falsim-artifacts/fsim-test01/report.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total_branches":10,"passed":10,"failed":0,"full":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(artSrv.Close)

	eng := &Engine{
		cfg: EngineConfig{
			Dir:              t.TempDir(),
			Host:             "baremetal-1",
			ControllerURL:    artSrv.URL,
			FalsimClient:     ctrlClient,
			FalsimHTTPClient: artSrv.Client(),
			FalsimRootfsBuilder: func(_ context.Context, req *pb.WorkerCommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error) {
				return &pb.FalsimRootfsSnapshot{
					Project:   req.GetProject(),
					Name:      req.GetName(),
					SizeBytes: int64(req.GetSizeMib()) << 20,
					Cell:      &pb.CladefsCell{Tenant: 0, Cell: 777, Version: 1},
				}, nil
			},
		},
	}

	srv := httptest.NewServer(eng.falsimBridgeHandler("cladefs", "sess-1"))
	t.Cleanup(srv.Close)

	// 1. POST /rootfs/plan
	planResp, err := srv.Client().Post(srv.URL+"/rootfs/plan", "application/json", strings.NewReader(`{"name":"falsim-x86_64","size_mib":512,"files":[{"path":"bin/cladefsd","sha256":"abc","mode":493}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer planResp.Body.Close()
	if planResp.StatusCode != http.StatusOK {
		t.Fatalf("plan status = %d", planResp.StatusCode)
	}
	var planBody map[string]any
	if err := json.NewDecoder(planResp.Body).Decode(&planBody); err != nil {
		t.Fatal(err)
	}
	if planBody["up_to_date"] != false {
		t.Fatalf("expected up_to_date=false, got %v", planBody)
	}

	// 2. POST /rootfs/commit (multipart meta + tar)
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("meta", `{"name":"falsim-x86_64","size_mib":512,"manifest_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","files":[{"path":"bin/cladefsd","sha256":"abc","mode":493}]}`)
	fw, _ := mw.CreateFormFile("tar", "delta.tar")
	_, _ = fw.Write([]byte("tar-bytes"))
	_ = mw.Close()

	commitResp, err := srv.Client().Post(srv.URL+"/rootfs/commit", mw.FormDataContentType(), &mp)
	if err != nil {
		t.Fatal(err)
	}
	defer commitResp.Body.Close()
	if commitResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(commitResp.Body)
		t.Fatalf("commit status = %d: %s", commitResp.StatusCode, b)
	}
	var commitBody map[string]any
	if err := json.NewDecoder(commitResp.Body).Decode(&commitBody); err != nil {
		t.Fatal(err)
	}
	if commitBody["root_ref"] != "cladefs-snap://fsnap-test01" {
		t.Fatalf("commit root_ref = %v", commitBody)
	}

	// 3. POST /explore with SDK-shaped nested options + Rust SDK string override (#8073, #8095)
	expResp, err := srv.Client().Post(srv.URL+"/explore", "application/json", strings.NewReader(`{"spec":{"name":"s","nodes":[{"name":"n1","root":"cladefs-snap://fsnap-test01"}]},"options":{"mode":"guided","branches":10,"want_report_html":true,"want_repro":true},"override":{"falsim":"v1,https://example.com/falsim,aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer expResp.Body.Close()
	if expResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(expResp.Body)
		t.Fatalf("explore status = %d: %s", expResp.StatusCode, b)
	}
	rawNDJSON, _ := io.ReadAll(expResp.Body)
	lines := strings.Split(strings.TrimSpace(string(rawNDJSON)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected >= 2 NDJSON lines (started + result), got %q", rawNDJSON)
	}
	if !strings.Contains(lines[0], `"type":"started"`) || !strings.Contains(lines[len(lines)-1], `"type":"result"`) || !strings.Contains(lines[len(lines)-1], `"full":true`) || !strings.Contains(lines[len(lines)-1], `"report_json"`) {
		t.Fatalf("unexpected NDJSON stream:\n%s", rawNDJSON)
	}

	// 4. Reject duplicate multipart payload parts (#8044).
	var dupMP bytes.Buffer
	dmw := multipart.NewWriter(&dupMP)
	_ = dmw.WriteField("meta", `{"name":"x","size_mib":512}`)
	fw1, _ := dmw.CreateFormFile("tar", "a.tar")
	_, _ = fw1.Write([]byte("a"))
	fw2, _ := dmw.CreateFormFile("tar", "b.tar")
	_, _ = fw2.Write([]byte("b"))
	_ = dmw.Close()
	dupResp, err := srv.Client().Post(srv.URL+"/rootfs/commit", dmw.FormDataContentType(), &dupMP)
	if err != nil {
		t.Fatal(err)
	}
	_ = dupResp.Body.Close()
	if dupResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on duplicate tar part, got %d", dupResp.StatusCode)
	}
}

func TestFalsimReportExecutionErrorAndReproRewrite(t *testing.T) {
	t.Parallel()

	// #8088: verdict="error" and aborted_reason are execution errors; verdict="fail" is a discovered simulation failure.
	if got := reportExecutionError([]byte(`{"verdict":"pass","branches":10,"passed":10,"failed":0}`)); got != "" {
		t.Fatalf("unexpected error for pass verdict: %q", got)
	}
	if got := reportExecutionError([]byte(`{"verdict":"fail","branches":10,"passed":9,"failed":1}`)); got != "" {
		t.Fatalf("verdict=fail should not be treated as execution error: %q", got)
	}
	if got := reportExecutionError([]byte(`{"verdict":"error","error":"kvm open failed"}`)); !strings.Contains(got, "kvm open failed") {
		t.Fatalf("expected verdict=error message, got %q", got)
	}
	if got := reportExecutionError([]byte(`{"verdict":"fail","aborted_reason":"time limit"}`)); !strings.Contains(got, "aborted: time limit") {
		t.Fatalf("expected aborted_reason error, got %q", got)
	}

	// #8089: rewrite ephemeral nbd+unix:// URIs in repro.json back to cladefs-snap://<id>.
	raw := []byte(`{"spec":{"nodes":[{"name":"n1","root":"nbd+unix:///run/hotbed/fsim.sock?export=snap-1"},{"name":"n2","root":"/local.erofs"}]},"root":"nbd+unix:///run/hotbed/fsim.sock?export=snap-1"}`)
	rewritten := rewriteReproSnapshotRefs(raw, map[string]string{
		"nbd+unix:///run/hotbed/fsim.sock?export=snap-1": "cladefs-snap://fsnap-abc123",
	})
	if strings.Contains(string(rewritten), "nbd+unix://") {
		t.Fatalf("ephemeral nbd+unix URI survived rewrite: %s", rewritten)
	}
	if strings.Count(string(rewritten), "cladefs-snap://fsnap-abc123") != 2 {
		t.Fatalf("expected both node and top-level refs rewritten, got %s", rewritten)
	}
}

// TestCommitWorkerFalsimRootfsColdUsesHelperVM verifies that cold ext4 rootfs
// builds create an empty CladeFS disk cell and populate it inside the helper VM
// with format_ext4=true (never calling cladefsd.ImportImage), and that
// dropRootfsHelper reaps both cells if a worker restarts mid-build.
func TestCommitWorkerFalsimRootfsColdUsesHelperVM(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		gotFormat  bool
		gotTag     string
		gotPayload []byte
		applyCalls int
	)

	sockDir := shortTempDir(t)
	guestWork := filepath.Join(sockDir, "work")
	guestState := filepath.Join(sockDir, "state")
	guestRun := filepath.Join(sockDir, "run")
	for _, d := range []string{guestWork, guestState, guestRun} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctrlSock := filepath.Join(sockDir, "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  guestWork,
		StateDir: guestState,
		RunDir:   guestRun,
		ApplyRootfsDelta: func(_ context.Context, hdr *guestdv1.ApplyRootfsDeltaHeader, r io.Reader) (*guestdv1.ApplyRootfsDeltaResponse, error) {
			b, rerr := io.ReadAll(r)
			if rerr != nil {
				return nil, rerr
			}
			mu.Lock()
			applyCalls++
			gotFormat = hdr.GetFormatExt4()
			gotTag = hdr.GetDiskTag()
			gotPayload = b
			mu.Unlock()
			return &guestdv1.ApplyRootfsDeltaResponse{FilesWritten: 1, BytesWritten: int64(len(b))}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.ServeControl(ctx, ln) }()

	capi := newStrictVMCladefsClient()
	vmm := newFakeVMLauncher()
	vmBackend := newTestVMBackendAt(t, capi, vmm, t.TempDir(), shortTempDir(t), func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	})
	vmBackend.imagesMu.Lock()
	vmBackend.baseImages["fake-base"] = cladefs.CellRef{Tenant: 0, Cell: 1, Version: 1}
	vmBackend.imagesMu.Unlock()

	eng := &Engine{
		cfg: EngineConfig{
			Host:  "ubu-test",
			Dir:   t.TempDir(),
			Store: &fake.Store{Root: t.TempDir()},
			VM:    vmBackend,
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 16 << 30},
	}

	payload := []byte("fake-cold-rootfs-tar-bytes")
	snap, err := eng.CommitWorkerFalsimRootfs(ctx, &pb.WorkerCommitFalsimRootfsRequest{
		Project:      "cladefs",
		Name:         "falsim-x86_64",
		SizeMib:      512,
		TarData:      payload,
		FencingToken: 42,
	})
	if err != nil {
		t.Fatalf("CommitWorkerFalsimRootfs cold build failed: %v", err)
	}
	if snap.GetCell() == nil || snap.GetCell().GetCell() == 0 || snap.GetCell().GetVersion() == 0 {
		t.Fatalf("expected non-zero cell+version, got %+v", snap.GetCell())
	}
	mu.Lock()
	defer mu.Unlock()
	if applyCalls != 1 || gotFormat || gotTag != rootfsHelperDiskTag || !bytes.Equal(gotPayload, payload) {
		t.Fatalf("unexpected helper VM call: calls=%d format=%v tag=%q payload=%q", applyCalls, gotFormat, gotTag, gotPayload)
	}

	ephRef, err := vmBackend.currentStore().CreateCell(ctx, 64<<20, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	tgtRef, err := vmBackend.currentStore().CreateCell(ctx, 512<<20, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	vmBackend.dropRootfsHelper(ctx, vm.ReapedVM{
		ID:       "rootfs-interrupted",
		CellPath: ephRef.CellID(),
		Disks:    []vm.Disk{{Tag: rootfsHelperDiskTag, CellHostPath: tgtRef.CellID()}},
	})
	capi.mu.Lock()
	ephStill := capi.cells[ephRef.Cell]
	tgtStill := capi.cells[tgtRef.Cell]
	capi.mu.Unlock()
	if ephStill || tgtStill {
		t.Fatalf("expected dropRootfsHelper to delete both cells, still present: eph=%v tgt=%v", ephStill, tgtStill)
	}
}

func TestPruneFalsimWarmCache(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()

	writeEntry := func(name string, size int, modAge, accessAge time.Duration, withLock bool) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(p, "root.kf")
		if err := os.WriteFile(f, bytes.Repeat([]byte("x"), size), 0o644); err != nil {
			t.Fatal(err)
		}
		atime := now.Add(-accessAge)
		mtime := now.Add(-modAge)
		_ = os.Chtimes(f, atime, mtime)
		_ = os.Chtimes(p, atime, mtime)
		if withLock {
			lp := filepath.Join(dir, name+".lock")
			if err := os.WriteFile(lp, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(lp, atime, mtime)
		}
		return p
	}

	// #8238: hotOld was created 4h ago but accessed 1m ago -> must survive ahead of coldNewer (created 1h ago, never re-read).
	hotOld := writeEntry("key-hot-old", 4000, 4*time.Hour, 1*time.Minute, true)
	coldNewer := writeEntry("key-cold-newer", 4000, 1*time.Hour, 1*time.Hour, true)
	inputsDir := writeEntry(".inputs", 2000, 5*time.Hour, 5*time.Hour, false)
	staleTmp := writeEntry(".tmp-leftover", 4000, 1*time.Minute, 1*time.Minute, false)
	orphanLock := filepath.Join(dir, "key-gone.lock")
	if err := os.WriteFile(orphanLock, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// Budget 7000 bytes (inputs=2000 + hotOld=4000 = 6000 <= 7000):
	// must remove staleTmp, orphanLock, and coldNewer (+ its lock),
	// while keeping hotOld (+ its lock) and .inputs (#8233, #8238).
	pruneFalsimWarmCache(dir, 7000)

	for _, gone := range []string{coldNewer, coldNewer + ".lock", staleTmp, orphanLock} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be pruned", filepath.Base(gone))
		}
	}
	for _, kept := range []string{hotOld, hotOld + ".lock", inputsDir} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to remain, err=%v", filepath.Base(kept), err)
		}
	}
}

func TestPrepareFalsimSpecRejectsStaleRootHash(t *testing.T) {
	t.Parallel()
	eng := &Engine{
		cfg: EngineConfig{
			Dir:                 t.TempDir(),
			FalsimVersionReader: &fakeFalsimVersionReader{data: make([]byte, 4096)},
		},
	}
	spec := `{"name":"s","nodes":[{"name":"n1","root":"cladefs-snap://fsnap-b","root_hash":"sha256:old-snapshot-a"}]}`
	resolved := []*pb.ResolvedFalsimRootfs{{
		RootRef:  "cladefs-snap://fsnap-b",
		RootHash: "sha256:new-snapshot-b",
		Cell:     &pb.CladefsCell{Tenant: 0, Cell: 9, Version: 2},
	}}
	_, _, _, err := eng.prepareFalsimSpecAndNBD(t.Context(), spec, resolved, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "does not match resolved snapshot") {
		t.Fatalf("expected root_hash mismatch error, got %v", err)
	}
}

func TestFalsimL0CPUCheckGatesCapabilityAndAdmission(t *testing.T) {
	calls := 0
	runnerCalled := false
	eng := &Engine{
		cfg: EngineConfig{
			Dir:   t.TempDir(),
			Host:  "ubu2",
			Store: &fake.Store{Root: t.TempDir()},
			FalsimRunner: &fakeFalsimRunner{
				runFunc: func(context.Context, FalsimRunSpec) error {
					runnerCalled = true
					return nil
				},
			},
			FalsimVersionReader: &fakeFalsimVersionReader{data: make([]byte, 4096)},
			FalsimL0CPUCheck: func() error {
				calls++
				return errors.New("this CPU lacks the x86-64-v3 model's leaf 7 EBX bits 0x600")
			},
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 16 << 30},
	}

	// Heartbeat must NOT advertise falsim-l0 or falsim-snap-read on incompatible CPUs (#20827).
	hb1 := eng.Heartbeat("cl-1")
	if hasCap(hb1.GetResources().GetCapabilities(), CapFalsimL0) {
		t.Fatalf("expected %s omitted from heartbeat on incompatible CPU, got %v", CapFalsimL0, hb1.GetResources().GetCapabilities())
	}
	if hasCap(hb1.GetResources().GetCapabilities(), CapFalsimSnapRead) {
		t.Fatalf("expected %s omitted from heartbeat on incompatible CPU, got %v", CapFalsimSnapRead, hb1.GetResources().GetCapabilities())
	}

	// Repeated heartbeats and shard admission must reuse the cached CPU check result.
	_ = eng.Heartbeat("cl-1")
	_, err := eng.StartWorkerFalsimShard(t.Context(), &pb.WorkerStartFalsimShardRequest{
		RunId:    "fsim-cpufail",
		Kind:     "explore",
		SpecJson: `{"name":"test","nodes":[]}`,
	})
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != api.CodePlatformNotSupported {
		t.Fatalf("expected PlatformNotSupported error, got %v", err)
	}
	if !strings.Contains(apiErr.Message, "leaf 7 EBX bits 0x600") {
		t.Fatalf("expected missing CPU bits in error, got %q", apiErr.Message)
	}
	if runnerCalled {
		t.Fatal("FalsimRunner should not be invoked when CPU check fails")
	}
	if calls != 1 {
		t.Fatalf("FalsimL0CPUCheck called %d times, want 1 (cached)", calls)
	}

	// Transient permission errors must not be cached permanently.
	permCalls := 0
	eng2 := &Engine{
		cfg: EngineConfig{
			Dir:          t.TempDir(),
			Host:         "ubu1",
			Store:        &fake.Store{Root: t.TempDir()},
			FalsimRunner: &fakeFalsimRunner{runFunc: func(context.Context, FalsimRunSpec) error { return nil }},
			FalsimL0CPUCheck: func() error {
				permCalls++
				if permCalls == 1 {
					return os.ErrPermission
				}
				return nil
			},
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 16 << 30},
	}
	if hasCap(eng2.Heartbeat("cl-1").GetResources().GetCapabilities(), CapFalsimL0) {
		t.Fatal("expected falsim-l0 omitted while /dev/kvm returns permission denied")
	}
	if !hasCap(eng2.Heartbeat("cl-1").GetResources().GetCapabilities(), CapFalsimL0) {
		t.Fatal("expected falsim-l0 advertised once transient /dev/kvm error resolves")
	}
	if !hasCap(eng2.Heartbeat("cl-1").GetResources().GetCapabilities(), CapFalsimL0) {
		t.Fatal("expected falsim-l0 to stay advertised on cached success")
	}
	if permCalls != 2 {
		t.Fatalf("permCalls = %d, want 2 (retried after transient EPERM, then cached)", permCalls)
	}

	// Host advertising full x86-64-v3 gets falsim-l0-v3; v3-compat-only host gets
	// falsim-l0-v3-compat and rejects cpu="v3" replay-repro upfront on amd64.
	engV3 := &Engine{
		cfg: EngineConfig{
			Dir:                   t.TempDir(),
			Host:                  "ubu1",
			Store:                 &fake.Store{Root: t.TempDir()},
			FalsimRunner:          &fakeFalsimRunner{runFunc: func(context.Context, FalsimRunSpec) error { return nil }},
			FalsimL0CPUModelCheck: func() (bool, error) { return true, nil },
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 16 << 30},
	}
	v3Caps := engV3.Heartbeat("cl-1").GetResources().GetCapabilities()
	if !hasCap(v3Caps, CapFalsimL0) || !hasCap(v3Caps, CapFalsimL0V3) || hasCap(v3Caps, CapFalsimL0V3Compat) {
		t.Fatalf("full v3 host caps = %v, want %s + %s without %s", v3Caps, CapFalsimL0, CapFalsimL0V3, CapFalsimL0V3Compat)
	}

	engCompat := &Engine{
		cfg: EngineConfig{
			Dir:                   t.TempDir(),
			Host:                  "vultr-ord-b92f",
			Store:                 &fake.Store{Root: t.TempDir()},
			FalsimRunner:          &fakeFalsimRunner{runFunc: func(context.Context, FalsimRunSpec) error { return nil }},
			FalsimL0CPUModelCheck: func() (bool, error) { return false, nil },
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 16 << 30},
	}
	compatCaps := engCompat.Heartbeat("cl-1").GetResources().GetCapabilities()
	if !hasCap(compatCaps, CapFalsimL0) || !hasCap(compatCaps, CapFalsimL0V3Compat) || hasCap(compatCaps, CapFalsimL0V3) {
		t.Fatalf("v3-compat host caps = %v, want %s + %s without %s", compatCaps, CapFalsimL0, CapFalsimL0V3Compat, CapFalsimL0V3)
	}
	if goruntime.GOARCH == "amd64" {
		_, err := engCompat.StartWorkerFalsimShard(t.Context(), &pb.WorkerStartFalsimShardRequest{
			RunId:    "fsim-v3-on-compat",
			Kind:     "replay-repro",
			SpecJson: `{"cpu":"v3","spec":{"nodes":[]}}`,
		})
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || apiErr.Code != api.CodePlatformNotSupported || !strings.Contains(apiErr.Message, "v3-compat") {
			t.Fatalf("v3 replay on v3-compat host = %v, want PlatformNotSupported naming v3-compat", err)
		}
	}
}

func TestFalsimBridgePR39To43OptionsSpecAndSummary(t *testing.T) {
	// 1. Explore argv forwards PR #39/#43 options: sched_fuzz_ppm, trigger_probes,
	//    and disk_faults.{arm_after_mount,fail_writes_only}.
	optsJSON := `{
		"mode": "guided",
		"branches": 200,
		"nemesis_enabled": true,
		"sched_fuzz_ppm": 2500,
		"trigger_probes": ["wal_recover", "syscall:rename"],
		"disk_faults": {
			"io_error_ppm": 1000,
			"arm_after_mount": true,
			"fail_writes_only": true
		}
	}`
	argv, err := buildFalsimArgv("explore", "/tmp/spec.json", optsJSON, falsimArgPaths{
		reportOut: "/tmp/report.json",
	})
	if err != nil {
		t.Fatalf("buildFalsimArgv: %v", err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"--sched-fuzz-ppm 2500",
		"--trigger-probe wal_recover",
		"--trigger-probe syscall:rename",
		"--disk-io-error-ppm 1000",
		"--disk-arm-after-mount",
		"--disk-fail-writes-only",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("explore argv %q missing %q", joined, want)
		}
	}

	// 2. prepareFalsimSpecAndNBD preserves PR #39/#41/#43 spec fields
	//    (spec.sched_fuzz_ppm, spec.nemesis.{replace_prob_ppm,disk_stall_*,disk_error_*})
	//    and resolves mixed-version per-node rootfs snapshots onto distinct NBD sockets.
	eng := &Engine{
		cfg: EngineConfig{
			Dir:                 t.TempDir(),
			FalsimVersionReader: &fakeFalsimVersionReader{data: make([]byte, 4096)},
		},
	}
	specJSON := `{
		"name": "mixed-version-test",
		"sched_fuzz_ppm": 1500,
		"nemesis": {
			"replace_prob_ppm": 50000,
			"disk_stall_prob_ppm": 20000,
			"max_disk_stall_ms": 250,
			"disk_error_prob_ppm": 10000,
			"max_disk_error_ms": 100,
			"disk_error_io_ppm": 500000
		},
		"nodes": [
			{"name": "n1", "root": "cladefs-snap://fsnap-old"},
			{"name": "n2", "root": "cladefs-snap://fsnap-new"}
		]
	}`
	resolved := []*pb.ResolvedFalsimRootfs{
		{
			RootRef:  "cladefs-snap://fsnap-old",
			RootHash: "sha256:oldhash",
			Cell:     &pb.CladefsCell{Tenant: 0, Cell: 10, Version: 1},
		},
		{
			RootRef:  "cladefs-snap://fsnap-new",
			RootHash: "sha256:newhash",
			Cell:     &pb.CladefsCell{Tenant: 0, Cell: 20, Version: 2},
		},
	}
	rewritten, servers, _, err := eng.prepareFalsimSpecAndNBD(t.Context(), specJSON, resolved, t.TempDir())
	if err != nil {
		t.Fatalf("prepareFalsimSpecAndNBD: %v", err)
	}
	defer func() {
		for _, s := range servers {
			_ = s.Close()
		}
	}()
	if len(servers) != 2 {
		t.Fatalf("len(servers) = %d, want 2 (distinct per-node mixed-version NBD servers)", len(servers))
	}
	var parsed map[string]any
	if err := json.Unmarshal(rewritten, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten spec: %v", err)
	}
	if parsed["sched_fuzz_ppm"] != float64(1500) {
		t.Fatalf("spec.sched_fuzz_ppm = %v, want 1500", parsed["sched_fuzz_ppm"])
	}
	nem, _ := parsed["nemesis"].(map[string]any)
	for k, want := range map[string]float64{
		"replace_prob_ppm":    50000,
		"disk_stall_prob_ppm": 20000,
		"max_disk_stall_ms":   250,
		"disk_error_prob_ppm": 10000,
		"max_disk_error_ms":   100,
		"disk_error_io_ppm":   500000,
	} {
		if nem[k] != want {
			t.Fatalf("spec.nemesis.%s = %v, want %v", k, nem[k], want)
		}
	}
	nodes, _ := parsed["nodes"].([]any)
	r0 := nodes[0].(map[string]any)["root"].(string)
	r1 := nodes[1].(map[string]any)["root"].(string)
	if !strings.HasPrefix(r0, "nbd+unix://") || !strings.HasPrefix(r1, "nbd+unix://") || r0 == r1 {
		t.Fatalf("expected distinct nbd+unix:// sockets for mixed-version nodes, got %q and %q", r0, r1)
	}

	// 3. extractFalsimReportSummary preserves state_features, cross_node_state_pairs,
	//    sched_fuzz_events, max_probes, and max_probes_sum.
	rawReport := []byte(`{
		"name": "mixed-version-test",
		"mode": "guided",
		"total_branches": 100,
		"passed": 100,
		"failed": 0,
		"state_features": 42,
		"cross_node_state_pairs": 17,
		"sched_fuzz_events": 312,
		"max_probes": {"commit_idx": 99},
		"max_probes_sum": {"commit_idx": 4500}
	}`)
	sumJSON := extractFalsimReportSummary(rawReport)
	var sum map[string]any
	if err := json.Unmarshal([]byte(sumJSON), &sum); err != nil {
		t.Fatalf("unmarshal summary %q: %v", sumJSON, err)
	}
	if sum["state_features"] != float64(42) || sum["cross_node_state_pairs"] != float64(17) || sum["sched_fuzz_events"] != float64(312) {
		t.Fatalf("unexpected PR #39/#40 summary fields: %+v", sum)
	}
	if mp, _ := sum["max_probes"].(map[string]any); mp["commit_idx"] != float64(99) {
		t.Fatalf("max_probes = %v, want {commit_idx:99}", sum["max_probes"])
	}
	if mps, _ := sum["max_probes_sum"].(map[string]any); mps["commit_idx"] != float64(4500) {
		t.Fatalf("max_probes_sum = %v, want {commit_idx:4500}", sum["max_probes_sum"])
	}
}

func TestFalsimBridgeCommitDelegatesOffNonL0AndTightMemoryHosts(t *testing.T) {
	t.Parallel()

	postCommit := func(t *testing.T, srv *httptest.Server, metaJSON string, tarBytes []byte) *http.Response {
		t.Helper()
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		if err := mw.WriteField("meta", metaJSON); err != nil {
			t.Fatal(err)
		}
		fw, err := mw.CreateFormFile("tar", "delta.tar")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(tarBytes); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Post(srv.URL+"/rootfs/commit", mw.FormDataContentType(), &mp)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Non-falsim-l0 workspace host (like ubu2) delegates small tar inline to controller
	//    instead of attempting a local helper VM build (#20845).
	ctrlClient := &fakeFalsimControllerClient{
		commitFunc: func(_ context.Context, req *pb.CommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error) {
			return &pb.FalsimRootfsSnapshot{
				Id:        "fsnap-remote01",
				Project:   req.GetProject(),
				Name:      req.GetName(),
				RootRef:   "cladefs-snap://fsnap-remote01",
				RootHash:  "sha256:remote",
				SizeBytes: 512 << 20,
				Cell:      &pb.CladefsCell{Tenant: 0, Cell: 901, Version: 1},
			}, nil
		},
	}
	nonL0Eng := &Engine{
		cfg: EngineConfig{
			Dir:          t.TempDir(),
			Host:         "ubu2",
			FalsimClient: ctrlClient,
			FalsimRunner: &fakeFalsimRunner{},
			FalsimL0CPUCheck: func() error {
				return errors.New("CPU lacks x86-64-v3")
			},
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 8 << 30},
		usage:     &pb.NodeUsage{MemoryUsedBytes: 7 << 30},
	}
	srv := httptest.NewServer(nonL0Eng.falsimBridgeHandler("cladefs", "sess-ubu2"))
	t.Cleanup(srv.Close)

	smallTar := []byte("small-sancov-rootfs-tar")
	resp := postCommit(t, srv, `{"name":"sancov-x86_64","size_mib":512,"node":"vultr-ord-b92f","arch":"amd64","manifest_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`, smallTar)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("small delegated commit status = %d: %s", resp.StatusCode, b)
	}
	ctrlClient.mu.Lock()
	gotSmall := ctrlClient.lastCommitReq
	ctrlClient.mu.Unlock()
	if gotSmall == nil {
		t.Fatal("expected CommitFalsimRootfs to be called")
	}
	if gotSmall.GetCell() != nil {
		t.Fatalf("expected delegated commit to leave Cell nil, got %+v", gotSmall.GetCell())
	}
	if !bytes.Equal(gotSmall.GetTarData(), smallTar) {
		t.Fatalf("delegated TarData = %q, want %q", gotSmall.GetTarData(), smallTar)
	}
	if gotSmall.GetPayloadUrl() != "" {
		t.Fatalf("expected empty PayloadUrl for small inline tar, got %q", gotSmall.GetPayloadUrl())
	}
	if gotSmall.GetNode() != "vultr-ord-b92f" || gotSmall.GetArch() != "amd64" {
		t.Fatalf("expected node/arch forwarded, got node=%q arch=%q", gotSmall.GetNode(), gotSmall.GetArch())
	}

	// 2. Large tar (> 4 MiB) mints an R2 staging URL via PlanFalsimRootfs(raw_image_format="stage"),
	//    streams PUT with Bearer auth, and passes payload_url/payload_token to CommitFalsimRootfs.
	var (
		stageMu    sync.Mutex
		stageAuth  string
		stageBytes []byte
	)
	stageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/falsim-artifacts/rootfs-stage1/payload.bin" {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		stageMu.Lock()
		stageAuth = r.Header.Get("Authorization")
		stageBytes = b
		stageMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(stageSrv.Close)

	nonL0Eng.cfg.FalsimHTTPClient = stageSrv.Client()
	ctrlClient.mu.Lock()
	ctrlClient.planFunc = func(_ context.Context, req *pb.PlanFalsimRootfsRequest) (*pb.PlanFalsimRootfsResponse, error) {
		if req.GetRawImageFormat() != "stage" {
			return nil, fmt.Errorf("unexpected raw_image_format %q", req.GetRawImageFormat())
		}
		return &pb.PlanFalsimRootfsResponse{
			UpToDate:    false,
			UploadUrl:   stageSrv.URL + "/falsim-artifacts/rootfs-stage1/payload.bin",
			UploadToken: "stage-tok-xyz",
		}, nil
	}
	ctrlClient.mu.Unlock()

	largeTar := bytes.Repeat([]byte("A"), maxBridgeInlineRootfsTarBytes+256)
	respLarge := postCommit(t, srv, `{"name":"sancov-x86_64","size_mib":512,"manifest_sha256":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}`, largeTar)
	defer respLarge.Body.Close()
	if respLarge.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(respLarge.Body)
		t.Fatalf("large staged commit status = %d: %s", respLarge.StatusCode, b)
	}
	stageMu.Lock()
	gotAuth := stageAuth
	gotStaged := stageBytes
	stageMu.Unlock()
	if gotAuth != "Bearer stage-tok-xyz" {
		t.Fatalf("staging PUT Authorization = %q, want Bearer stage-tok-xyz", gotAuth)
	}
	if !bytes.Equal(gotStaged, largeTar) {
		t.Fatalf("staged payload length = %d, want %d", len(gotStaged), len(largeTar))
	}
	ctrlClient.mu.Lock()
	gotLarge := ctrlClient.lastCommitReq
	ctrlClient.mu.Unlock()
	if len(gotLarge.GetTarData()) != 0 {
		t.Fatalf("expected empty inline TarData for >4 MiB payload, got %d bytes", len(gotLarge.GetTarData()))
	}
	if gotLarge.GetPayloadUrl() != stageSrv.URL+"/falsim-artifacts/rootfs-stage1/payload.bin" || gotLarge.GetPayloadToken() != "stage-tok-xyz" {
		t.Fatalf("unexpected staged payload ref: url=%q token=%q", gotLarge.GetPayloadUrl(), gotLarge.GetPayloadToken())
	}
	if gotLarge.GetCell() != nil {
		t.Fatalf("expected Cell nil on delegated large commit, got %+v", gotLarge.GetCell())
	}

	// 3. Tight-memory falsim-l0 host skips local build and delegates cleanly too.
	tightL0Eng := &Engine{
		cfg: EngineConfig{
			Dir:              t.TempDir(),
			Host:             "ubu1",
			FalsimClient:     ctrlClient,
			FalsimRunner:     &fakeFalsimRunner{},
			FalsimL0CPUCheck: func() error { return nil },
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 8 << 30},
		usage:     &pb.NodeUsage{MemoryUsedBytes: (7 << 30) + (512 << 20)},
	}
	if tightL0Eng.shouldBuildBridgeRootfsLocally("", "", "") {
		t.Fatal("expected shouldBuildBridgeRootfsLocally=false when host lacks helper VM memory headroom")
	}
}
