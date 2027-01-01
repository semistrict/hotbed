package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/fake"
	"github.com/semistrict/hotbed/internal/falsimmount"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/nbd"
	"github.com/semistrict/hotbed/internal/worker"
)

type cliFakeVersionReader struct {
	mu    sync.RWMutex
	cells map[string][]byte
}

func newCLIFakeVersionReader() *cliFakeVersionReader {
	return &cliFakeVersionReader{cells: map[string][]byte{}}
}

func (r *cliFakeVersionReader) put(tenant, cell, version uint64, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	r.cells[fmt.Sprintf("%d/%d@%d", tenant, cell, version)] = cp
}

func (r *cliFakeVersionReader) ReadVersion(_ context.Context, tenant, cell, version, offset uint64, length uint32) ([]byte, uint64, error) {
	r.mu.RLock()
	data, ok := r.cells[fmt.Sprintf("%d/%d@%d", tenant, cell, version)]
	r.mu.RUnlock()
	if !ok {
		return nil, 0, fmt.Errorf("version %d/%d@%d not found", tenant, cell, version)
	}
	capBytes := uint64(len(data))
	if length == 0 {
		return nil, capBytes, nil
	}
	if offset > capBytes {
		return nil, capBytes, fmt.Errorf("offset %d > cap %d", offset, capBytes)
	}
	end := min(offset+uint64(length), capBytes)
	out := make([]byte, end-offset)
	copy(out, data[offset:end])
	return out, capBytes, nil
}

type cliFakeFalsimRunner struct {
	mu            sync.Mutex
	calls         []worker.FalsimRunSpec
	blockCh       chan struct{}
	nbdVerified   atomic.Int32
	reproVerified atomic.Int32
	mergeCount    atomic.Int32
	expectedHead  []byte
	failSingleRun atomic.Bool
}

func (f *cliFakeFalsimRunner) Run(ctx context.Context, spec worker.FalsimRunSpec) error {
	f.mu.Lock()
	f.calls = append(f.calls, spec)
	f.mu.Unlock()

	if f.blockCh != nil {
		select {
		case <-f.blockCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Merge mode: falsim merge-reports <shard1> <shard2> ... -o <out>
	if len(spec.Argv) > 0 && spec.Argv[0] == "merge-reports" {
		f.mergeCount.Add(1)
		outPath := flagVal(spec.Argv, "-o")
		htmlPath := flagVal(spec.Argv, "--report-html")
		reproPath := flagVal(spec.Argv, "--repro-out")
		merged := map[string]any{
			"name":             "merged-suite",
			"mode":             "guided",
			"total_branches":   200,
			"passed":           200,
			"failed":           0,
			"branches_per_sec": 50.0,
			"features":         888,
		}
		b, _ := json.Marshal(merged)
		if outPath != "" {
			if err := os.WriteFile(outPath, b, 0o600); err != nil {
				return err
			}
		}
		if htmlPath != "" {
			_ = os.WriteFile(htmlPath, []byte("<html>merged-report</html>"), 0o600)
		}
		if reproPath != "" {
			_ = os.WriteFile(reproPath, []byte(`{"merged":true}`), 0o600)
		}
		return nil
	}

	// Replay minimized reproducer: falsim replay-repro <repro.json> --json (#8128)
	if len(spec.Argv) >= 2 && spec.Argv[0] == "replay-repro" {
		rawRepro, err := os.ReadFile(spec.Argv[1])
		if err != nil {
			return err
		}
		var parsed struct {
			Lineage []any `json:"lineage"`
			Spec    struct {
				Nodes []struct {
					Mounts []struct {
						Source   string
						Target   string
						ReadOnly bool `json:"read_only"`
					}
					Name     string `json:"name"`
					Root     string `json:"root"`
					RootHash string `json:"root_hash"`
				} `json:"nodes"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(rawRepro, &parsed); err != nil {
			return err
		}
		if len(parsed.Lineage) == 0 {
			return fmt.Errorf("reproducer lineage was dropped")
		}
		for _, n := range parsed.Spec.Nodes {
			if len(n.Mounts) != 1 || n.Mounts[0].Target != "/app" || !n.Mounts[0].ReadOnly {
				return fmt.Errorf("lost source mount on replay: %+v", n)
			}
			if b, err := os.ReadFile(filepath.Join(spec.MountTrees[n.Mounts[0].Source], "tool")); err != nil || string(b) != "version 1" {
				return fmt.Errorf("replay input: %q, %v", b, err)
			}
			if !strings.HasPrefix(n.Root, "nbd+unix://") {
				return fmt.Errorf("repro node root not rewritten to fresh nbd+unix:// socket: %q", n.Root)
			}
			if n.RootHash == "" {
				return fmt.Errorf("repro node root_hash missing")
			}
			sock := strings.TrimPrefix(n.Root, "nbd+unix://")
			cl, err := nbd.DialUnix(ctx, sock, "")
			if err != nil {
				return fmt.Errorf("dial fresh repro NBD socket %s: %w", sock, err)
			}
			got := make([]byte, len(f.expectedHead))
			_, err = cl.ReadAt(got, 0)
			_ = cl.Close()
			if err != nil {
				return fmt.Errorf("read fresh repro NBD socket %s: %w", sock, err)
			}
			if len(f.expectedHead) > 0 && !bytes.Equal(got, f.expectedHead) {
				return fmt.Errorf("repro NBD content mismatch: got %q, want %q", got, f.expectedHead)
			}
			f.reproVerified.Add(1)
		}
		b := []byte(`{"name":"repro-suite","reproduced":true,"passed":false,"cluster_ns":1500000,"wall_ms":42,"failure_reasons":["assertion failed"]}`)
		if spec.StdoutPath != "" {
			return os.WriteFile(spec.StdoutPath, b, 0o600)
		}
		return nil
	}

	// Single cluster run: falsim run <spec> --json
	if len(spec.Argv) >= 2 && spec.Argv[0] == "run" {
		if f.failSingleRun.Load() {
			b := []byte(`{"verdict":{"state":"failed","reasons":["node n1 panicked"]},"seed":42,"schedule":7,"virtual_ms":1200}`)
			if spec.StdoutPath != "" {
				_ = os.WriteFile(spec.StdoutPath, b, 0o600)
			}
			return nil
		}
		b := []byte(`{"verdict":{"state":"passed"},"seed":42,"schedule":7,"virtual_ms":1200}`)
		if spec.StdoutPath != "" {
			return os.WriteFile(spec.StdoutPath, b, 0o600)
		}
		return nil
	}

	// Explore mode: verify rewritten spec's nbd+unix:// root actually serves
	// the immutable CladeFS snapshot bytes read-only over Unix socket!
	var mountedSpec json.RawMessage
	specIdx := slices.Index(spec.Argv, "explore")
	if specIdx >= 0 && specIdx+1 < len(spec.Argv) {
		rawSpec, err := os.ReadFile(spec.Argv[specIdx+1])
		if err != nil {
			return err
		}
		mountedSpec = rawSpec
		var parsed struct {
			Nodes []struct {
				Name     string `json:"name"`
				Root     string `json:"root"`
				RootHash string `json:"root_hash"`
			} `json:"nodes"`
		}
		if err := json.Unmarshal(rawSpec, &parsed); err != nil {
			return err
		}
		for _, n := range parsed.Nodes {
			if strings.HasPrefix(n.Root, "nbd+unix://") {
				sock := strings.TrimPrefix(n.Root, "nbd+unix://")
				cl, err := nbd.DialUnix(ctx, sock, "")
				if err != nil {
					return fmt.Errorf("dial NBD socket %s: %w", sock, err)
				}
				got := make([]byte, len(f.expectedHead))
				_, err = cl.ReadAt(got, 0)
				_ = cl.Close()
				if err != nil {
					return fmt.Errorf("read NBD socket %s: %w", sock, err)
				}
				if len(f.expectedHead) > 0 && !bytes.Equal(got, f.expectedHead) {
					return fmt.Errorf("NBD content mismatch: got %q, want %q", got, f.expectedHead)
				}
				f.nbdVerified.Add(1)
			}
		}
	}

	if spec.OnProgress != nil {
		spec.OnProgress(&pb.FalsimProgress{
			Branches:       100,
			Passed:         100,
			Failed:         0,
			BranchesPerSec: 25.0,
			Features:       444,
			ElapsedMs:      4000,
			Status:         "100 branches (25.0/s)",
		})
	}
	if rp := flagVal(spec.Argv, "--report-out"); rp != "" {
		_ = os.WriteFile(rp, []byte(`{"name":"suite","mode":"guided","total_branches":100,"passed":100,"failed":0,"branches_per_sec":25.0,"features":444}`), 0o600)
	}
	if hp := flagVal(spec.Argv, "--report-html"); hp != "" {
		_ = os.WriteFile(hp, []byte("<html>report-html</html>"), 0o600)
	}
	if rep := flagVal(spec.Argv, "--repro-out"); rep != "" {
		reproDoc := map[string]any{
			"seed":    1,
			"events":  []any{},
			"lineage": []any{map[string]any{"seed": 1, "step": 0}},
		}
		if len(mountedSpec) > 0 {
			reproDoc["spec"] = mountedSpec
		}
		rb, _ := json.Marshal(reproDoc)
		_ = os.WriteFile(rep, rb, 0o600)
	}
	if cov := flagVal(spec.Argv, "--coverage-out"); cov != "" {
		_ = os.WriteFile(cov, []byte(`{"features":[1,2,3]}`), 0o600)
	}
	return nil
}

func flagVal(argv []string, flag string) string {
	for i := range len(argv) - 1 {
		if argv[i] == flag {
			return argv[i+1]
		}
	}
	return ""
}

func TestFalsimCLIAndMultiNodeEndToEnd(t *testing.T) {
	t.Parallel()

	vr := newCLIFakeVersionReader()
	var nextCell atomic.Uint64
	// Use a cell ID > 2^53 to verify full uint64 fidelity through SQLite & JS BigInt (#8031).
	nextCell.Store(9007199254740993)
	imageHeader := []byte("CLADEFS-IMMUTABLE-EXT4-ROOTFS-MAGIC\x00")
	runner := &cliFakeFalsimRunner{expectedHead: imageHeader}

	var commitCalls atomic.Int32
	builder := func(_ context.Context, req *pb.WorkerCommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error) {
		commitCalls.Add(1)
		cellID := nextCell.Add(1)
		img := make([]byte, 4096)
		copy(img, imageHeader)
		if len(req.GetTarData()) > 0 {
			copy(img[64:], req.GetTarData()[:min(len(req.GetTarData()), len(img)-64)])
		}
		if req.GetRawImageFormat() == "mount-tar" {
			img = append(slices.Clone(req.GetTarData()), make([]byte, 4096)...)
		}
		vr.put(7, cellID, 1, img)
		snapshot := &pb.FalsimRootfsSnapshot{
			Cell:      &pb.CladefsCell{Tenant: 7, Cell: cellID, Version: 1},
			SizeBytes: int64(len(img)),
		}
		if req.GetRawImageFormat() == "mount-tar" {
			snapshot.SizeBytes = int64(len(req.GetTarData()))
			snapshot.RootHash = fmt.Sprintf("%x", sha256.Sum256(req.GetTarData()))
		}
		return snapshot, nil
	}

	c := newFleetWith(t, 2, clusterOpts{
		engine: []func(*worker.EngineConfig){
			func(cfg *worker.EngineConfig) {
				if sys, ok := cfg.System.(*fake.System); ok {
					sys.Arch = "amd64"
				}
				cfg.FalsimRunner = runner
				cfg.FalsimVersionReader = vr
				cfg.FalsimRootfsBuilder = builder
			},
		},
	})
	c.online()

	// 1. Rootfs incremental sync: cold -> up-to-date -> incremental delta.
	stageDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stageDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "bin", "app"), []byte("v1-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "etc-old"), []byte("remove-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	var snap1 pb.FalsimRootfsSnapshot
	c.ok(&snap1, "falsim", "rootfs", "sync", "-p", "test", "--name", "cladefs-base", "--dir", stageDir, "--size-mib", "256")
	if !strings.HasPrefix(snap1.GetRootRef(), "cladefs-snap://fsnap-") || snap1.GetCell().GetCell() != 9007199254740994 {
		t.Fatalf("unexpected snap1 (want full uint64 cell 9007199254740994): %+v", &snap1)
	}
	if commitCalls.Load() != 1 {
		t.Fatalf("expected 1 worker commit for cold sync, got %d", commitCalls.Load())
	}

	// Re-syncing identical directory must hit up_to_date with zero worker commit.
	var snap1Dup pb.FalsimRootfsSnapshot
	c.ok(&snap1Dup, "falsim", "rootfs", "sync", "-p", "test", "--name", "cladefs-base", "--dir", stageDir, "--size-mib", "256")
	if snap1Dup.GetId() != snap1.GetId() {
		t.Fatalf("expected up_to_date snapshot %s, got %s", snap1.GetId(), snap1Dup.GetId())
	}
	if commitCalls.Load() != 1 {
		t.Fatalf("up_to_date sync should not call worker commit, got %d", commitCalls.Load())
	}

	// Modify one file and delete another -> incremental update creates snap2.
	if err := os.WriteFile(filepath.Join(stageDir, "bin", "app"), []byte("v2-binary-updated"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(stageDir, "etc-old")); err != nil {
		t.Fatal(err)
	}
	var snap2 pb.FalsimRootfsSnapshot
	c.ok(&snap2, "falsim", "rootfs", "sync", "-p", "test", "--name", "cladefs-base", "--dir", stageDir, "--size-mib", "256")
	if snap2.GetId() == snap1.GetId() || snap2.GetBaseSnapshotId() != snap1.GetId() {
		t.Fatalf("expected incremental snap2 with base %s, got %+v", snap1.GetId(), &snap2)
	}

	// Changing --size-mib must force a cold build (empty base_snapshot_id) instead of forking incompatible capacity (#8040).
	var snapResized pb.FalsimRootfsSnapshot
	c.ok(&snapResized, "falsim", "rootfs", "sync", "-p", "test", "--name", "cladefs-base", "--dir", stageDir, "--size-mib", "512")
	if snapResized.GetBaseSnapshotId() != "" {
		t.Fatalf("expected cold build with empty base_snapshot_id on size change, got %q", snapResized.GetBaseSnapshotId())
	}

	// Raw image publish (.erofs backwards compatibility, streamed via R2 payload_url).
	rawImgPath := filepath.Join(t.TempDir(), "legacy.erofs")
	if err := os.WriteFile(rawImgPath, append(slices.Clone(imageHeader), []byte("erofs-data")...), 0o644); err != nil {
		t.Fatal(err)
	}
	var rawSnap pb.FalsimRootfsSnapshot
	c.ok(&rawSnap, "falsim", "rootfs", "publish", "-p", "test", "--name", "legacy-erofs", "--image", rawImgPath)
	if rawSnap.GetId() == "" {
		t.Fatalf("expected raw snapshot id, got %+v", &rawSnap)
	}

	// Show, ls, rm.
	var shown pb.FalsimRootfsSnapshot
	c.ok(&shown, "falsim", "rootfs", "show", "-p", "test", "cladefs-base")
	if shown.GetId() != snapResized.GetId() {
		t.Fatalf("rootfs show latest = %s, want %s", shown.GetId(), snapResized.GetId())
	}
	var lsRootfs pb.ListFalsimRootfsResponse
	c.ok(&lsRootfs, "falsim", "rootfs", "ls", "-p", "test")
	if len(lsRootfs.GetSnapshots()) < 3 {
		t.Fatalf("expected >= 3 snapshots, got %d", len(lsRootfs.GetSnapshots()))
	}
	var delRes pb.DeleteFalsimRootfsResponse
	c.ok(&delRes, "falsim", "rootfs", "rm", rawSnap.GetId())
	if !delRes.GetDeleted() {
		t.Fatalf("expected raw snapshot %s deleted", rawSnap.GetId())
	}

	inputs := t.TempDir()
	tool := filepath.Join(inputs, "tool")
	if err := os.WriteFile(tool, []byte("version 1"), 0755); err != nil {
		t.Fatal(err)
	}
	var app, hit, changed pb.FalsimRootfsSnapshot
	baseCalls := commitCalls.Load()
	c.ok(&app, "falsim", "mount", "-p", "test", "--dir", inputs)
	archive := filepath.Join(t.TempDir(), "inputs.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := falsimmount.Pack(inputs, f); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	c.ok(&hit, "falsim", "mount", "-p", "test", "--tar", archive)
	if app.GetId() == "" || hit.GetId() != app.GetId() || commitCalls.Load() != baseCalls+1 {
		t.Fatal("identical inputs were not cached")
	}
	if err := os.WriteFile(tool, []byte("version 2"), 0755); err != nil {
		t.Fatal(err)
	}
	c.ok(&changed, "falsim", "mount", "-p", "test", "--dir", inputs)
	if changed.GetRootHash() == app.GetRootHash() || commitCalls.Load() != baseCalls+2 {
		t.Fatal("binary change must create exactly one independent snapshot")
	}

	// 2. Single-shard L0 explore backed by cladefs-snap:// + R2 artifact download.
	specPath := filepath.Join(t.TempDir(), "spec.json")
	specDoc := map[string]any{
		"name": "cladefs-smoke",
		"nodes": []map[string]any{
			{"name": "n1", "root": "cladefs-snap://latest", "mounts": []map[string]any{{"source": app.GetRootRef(), "target": "/app", "read_only": true}}},
		},
	}
	specBytes, _ := json.Marshal(specDoc)
	if err := os.WriteFile(specPath, specBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	reportOut := filepath.Join(outDir, "report.json")
	htmlOut := filepath.Join(outDir, "report.html")
	reproOut := filepath.Join(outDir, "repro.json")

	var exploreRun pb.FalsimRun
	c.ok(&exploreRun, "falsim", "explore",
		"-p", "test",
		"--spec", specPath,
		"--root-snapshot", "cladefs-base",
		"--branches", "100",
		"--epoch", "1795651200",
		"--nemesis",
		"--minimize",
		"--report-out", reportOut,
		"--report-html", htmlOut,
		"--repro-out", reproOut,
	)
	if exploreRun.GetState() != "completed" {
		t.Fatalf("explore state = %s (err=%s)", exploreRun.GetState(), exploreRun.GetError())
	}
	if runner.nbdVerified.Load() < 1 {
		t.Fatalf("expected L0 runner to verify NBD socket read from immutable CladeFS snapshot")
	}
	if b, err := os.ReadFile(reportOut); err != nil || !strings.Contains(string(b), `"total_branches":100`) {
		t.Fatalf("downloaded report.json invalid: err=%v body=%q", err, string(b))
	}
	if b, err := os.ReadFile(htmlOut); err != nil || !strings.Contains(string(b), "report-html") {
		t.Fatalf("downloaded report.html invalid: err=%v body=%q", err, string(b))
	}
	if b, err := os.ReadFile(reproOut); err != nil || !strings.Contains(string(b), app.GetRootRef()) || strings.Contains(string(b), "nbd+unix://") {
		t.Fatalf("downloaded repro.json must contain immutable cladefs-snap:// ref (no ephemeral nbd+unix://): err=%v body=%q", err, string(b))
	}

	// Replay the archived snapshot-backed repro.json AFTER the exploration run's NBD
	// sockets have closed (#8128): verifies fresh NBD socket creation + lineage/hash preservation!
	reproReportOut := filepath.Join(outDir, "replay-repro-report.json")
	var reproRun pb.FalsimRun
	c.ok(&reproRun,
		"falsim", "replay-repro",
		"-p", "test",
		"--spec", reproOut,
		"--report-out", reproReportOut,
	)
	if reproRun.GetState() != "completed" || !strings.Contains(reproRun.GetSummaryJson(), `"reproduced":true`) {
		t.Fatalf("unexpected replay-repro result: state=%s summary=%q err=%q", reproRun.GetState(), reproRun.GetSummaryJson(), reproRun.GetError())
	}
	if runner.reproVerified.Load() < 1 {
		t.Fatalf("expected replay-repro to verify fresh NBD socket read from CladeFS snapshot")
	}

	// Explicit `hotbed falsim download` + `status` + `ls`.
	dlPath := filepath.Join(outDir, "explicit-report.json")
	var dlRes falsimDownloadResult
	c.ok(&dlRes, "falsim", "download", exploreRun.GetId(), "report.json", "-o", dlPath)
	if dlRes.SizeBytes == 0 {
		t.Fatalf("expected non-zero downloaded artifact, got %+v", dlRes)
	}
	var statusRun pb.FalsimRun
	c.ok(&statusRun, "falsim", "status", exploreRun.GetId())
	if statusRun.GetId() != exploreRun.GetId() || statusRun.GetState() != "completed" {
		t.Fatalf("unexpected status: %+v", &statusRun)
	}
	var runsList pb.ListFalsimRunsResponse
	c.ok(&runsList, "falsim", "ls", "-p", "test")
	if len(runsList.GetRuns()) == 0 {
		t.Fatalf("expected explore run in falsim ls")
	}

	// 3. Multi-node sharded explore (--shards 2) across the 2 distinct nodes + merge.
	var shardedRun pb.FalsimRun
	c.ok(&shardedRun, "falsim", "explore",
		"-p", "test",
		"--spec", specPath,
		"--root-snapshot", snap2.GetId(),
		"--shards", "2",
		"--report-html", filepath.Join(outDir, "merged.html"),
		"--repro-out", filepath.Join(outDir, "merged-repro.json"),
	)
	if shardedRun.GetState() != "completed" {
		t.Fatalf("sharded run state = %s (err=%s)", shardedRun.GetState(), shardedRun.GetError())
	}
	if len(shardedRun.GetShards()) != 2 {
		t.Fatalf("expected 2 shards, got %d", len(shardedRun.GetShards()))
	}
	if shardedRun.GetShards()[0].GetNodeId() == shardedRun.GetShards()[1].GetNodeId() {
		t.Fatalf("expected shards spread across 2 distinct nodes, both landed on %s", shardedRun.GetShards()[0].GetNodeId())
	}
	if runner.mergeCount.Load() != 1 {
		t.Fatalf("expected MergeWorkerFalsimReports to run once, got %d", runner.mergeCount.Load())
	}
	if !strings.Contains(shardedRun.GetSummaryJson(), `"total_branches":200`) {
		t.Fatalf("expected merged summary JSON, got %q", shardedRun.GetSummaryJson())
	}

	// Individual shard artifacts (e.g. shard-0-report.json) must be downloadable too (#8053).
	shardDLPath := filepath.Join(outDir, "shard0.json")
	var shardDL falsimDownloadResult
	c.ok(&shardDL, "falsim", "download", shardedRun.GetId(), "shard-0-report.json", "-o", shardDLPath)
	if shardDL.SizeBytes == 0 {
		t.Fatalf("expected non-zero shard-0-report.json download, got %+v", shardDL)
	}

	// 4. Single deterministic `hotbed falsim run`.
	var singleRun pb.FalsimRun
	c.ok(&singleRun, "falsim", "run",
		"-p", "test",
		"--spec", specPath,
		"--root-snapshot", snap2.GetId(),
		"--seed", "42",
		"--schedule", "7",
		"--epoch", "1795651200",
	)
	if singleRun.GetState() != "completed" || !strings.Contains(singleRun.GetSummaryJson(), `"state":"passed"`) {
		t.Fatalf("unexpected single run result: state=%s summary=%q err=%q", singleRun.GetState(), singleRun.GetSummaryJson(), singleRun.GetError())
	}

	// A single cluster run whose ClusterVerdict is {"state":"failed","reasons":[...]}
	// must download --report-out AND exit non-zero (#8126)!
	runner.failSingleRun.Store(true)
	t.Cleanup(func() { runner.failSingleRun.Store(false) })
	failedReportOut := filepath.Join(outDir, "failed-run-report.json")
	code, apiErr := c.fails(
		"falsim", "run",
		"-p", "test",
		"--spec", specPath,
		"--root-snapshot", "cladefs-base",
		"--report-out", failedReportOut,
	)
	if code == 0 || apiErr == nil || !strings.Contains(apiErr.Message, "node n1 panicked") {
		t.Fatalf("expected non-zero exit with tagged verdict reason, got code=%d err=%+v", code, apiErr)
	}
	if b, err := os.ReadFile(failedReportOut); err != nil || !strings.Contains(string(b), "node n1 panicked") {
		t.Fatalf("expected failed run report.json to still be downloaded: err=%v body=%q", err, string(b))
	}
	runner.failSingleRun.Store(false)
}

func TestFalsimCancelAndFailHard(t *testing.T) {
	t.Parallel()

	// Node WITHOUT FalsimRunner does not advertise falsim-l0 -> fail hard!
	cNoL0 := newCluster(t)
	cNoL0.online()
	specPath := filepath.Join(t.TempDir(), "spec.json")
	if err := os.WriteFile(specPath, []byte(`{"name":"s","nodes":[{"name":"n1","root":"/tmp/a.erofs"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, apiErr := cNoL0.fails("falsim", "explore", "-p", "test", "--spec", specPath, "--no-wait")
	if code == 0 || apiErr == nil || apiErr.Code != api.CodeNotFound {
		t.Fatalf("expected NOT_FOUND when no falsim-l0 node exists, got code=%d err=%+v", code, apiErr)
	}

	// Node WITH gated FalsimRunner -> detach and cancel!
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	runner := &cliFakeFalsimRunner{blockCh: gate}
	c := newCluster(t, func(cfg *worker.EngineConfig) {
		if sys, ok := cfg.System.(*fake.System); ok {
			sys.Arch = "amd64"
		}
		cfg.FalsimRunner = runner
	})
	c.online()

	var started pb.FalsimRun
	c.ok(&started, "falsim", "explore", "-p", "test", "--spec", specPath, "--no-wait")
	if started.GetId() == "" {
		t.Fatalf("expected run id")
	}

	var cancelled pb.FalsimRun
	c.ok(&cancelled, "falsim", "cancel", started.GetId())
	if cancelled.GetState() != "cancelled" {
		t.Fatalf("expected cancelled state, got %s", cancelled.GetState())
	}

	// Missing cladefs-snap:// reference must fail hard immediately.
	badSpec := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badSpec, []byte(`{"name":"s","nodes":[{"name":"n1","root":"cladefs-snap://fsnap-missing"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, apiErr = c.fails("falsim", "explore", "-p", "test", "--spec", badSpec, "--no-wait")
	if code == 0 || apiErr == nil || apiErr.Code != api.CodeNotFound {
		t.Fatalf("expected NOT_FOUND for missing snapshot ref, got code=%d err=%+v", code, apiErr)
	}
	_ = time.Second
}

func TestFalsimTerminalError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		run     *pb.FalsimRun
		wantErr string
	}{
		{
			name: "pass",
			run: &pb.FalsimRun{
				Id:          "fsim-1",
				State:       "completed",
				SummaryJson: `{"verdict":"pass","branches":10,"passed":10,"failed":0}`,
			},
		},
		{
			name: "discovered_failure",
			run: &pb.FalsimRun{
				Id:          "fsim-2",
				State:       "completed",
				SummaryJson: `{"verdict":"failed","branches":10,"passed":9,"failed":1}`,
			},
			wantErr: "verdict=failed",
		},
		{
			name: "tagged_cluster_verdict_failed",
			run: &pb.FalsimRun{
				Id:          "fsim-2b",
				State:       "completed",
				SummaryJson: `{"verdict":{"state":"failed","reasons":["node n1 panicked"]},"seed":42}`,
			},
			wantErr: "node n1 panicked",
		},
		{
			name: "tagged_cluster_verdict_passed",
			run: &pb.FalsimRun{
				Id:          "fsim-2c",
				State:       "completed",
				SummaryJson: `{"verdict":{"state":"passed"},"seed":42}`,
			},
		},
		{
			name: "nonstrict_unmet_properties_passes",
			run: &pb.FalsimRun{
				Id:          "fsim-3a",
				State:       "completed",
				SummaryJson: `{"verdict":"passed","properties_failed":false,"unmet_properties":["reachable_rare"]}`,
			},
		},
		{
			name: "strict_unmet_properties_fails",
			run: &pb.FalsimRun{
				Id:          "fsim-3b",
				State:       "completed",
				SummaryJson: `{"verdict":"passed","properties_failed":true,"unmet_properties":["linearizable"]}`,
			},
			wantErr: "unmet property check",
		},
		{
			name: "replay_repro_reproduced",
			run: &pb.FalsimRun{
				Id:          "fsim-6a",
				State:       "completed",
				SummaryJson: `{"reproduced":true,"passed":false}`,
			},
		},
		{
			name: "replay_repro_not_reproduced",
			run: &pb.FalsimRun{
				Id:          "fsim-6b",
				State:       "completed",
				SummaryJson: `{"reproduced":false,"passed":true}`,
			},
			wantErr: "did not reproduce",
		},
		{
			name: "aborted",
			run: &pb.FalsimRun{
				Id:          "fsim-4",
				State:       "completed",
				SummaryJson: `{"verdict":"pass","aborted_reason":"oom"}`,
			},
			wantErr: "aborted: oom",
		},
		{
			name: "failed_state",
			run: &pb.FalsimRun{
				Id:    "fsim-5",
				State: "failed",
				Error: "worker crashed",
			},
			wantErr: "worker crashed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := falsimTerminalError(tc.run)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
