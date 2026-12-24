package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestBenchmarkRoundTripCLIAndCladefsSchema(t *testing.T) {
	t.Parallel()
	c, _, v := reviewCluster(t)

	// Record a cladefs v2 profiles/runs/*.json payload verbatim, supplemented by
	// freeform description, expectations, and interpretation flags.
	cladefsJSON := `{
  "schema_version": 2,
  "id": "2026-12-18-sqlite-baseline",
  "recorded_at": "2026-12-18T13:37:00Z",
  "kind": "benchmark",
  "title": "SQLite direct vs Firecracker XFS DAX baseline",
  "tags": ["sqlite", "dax", "xfs"],
  "source": {
    "commit": "` + v.head + `",
    "branch": "work",
    "dirty": false,
    "pr": 281,
    "board_task": 18025
  },
  "environment": {
    "host": "ubu1",
    "arch": "x86_64",
    "os": "Linux",
    "kernel": "6.18.62+",
    "cpu_model": "AMD EPYC 7443P",
    "cpus": 32,
    "filesystem": "XFS dax=always on F_DISK",
    "isolated_bench": true,
    "build_config": "bazel --config=release",
    "custom_numa_nodes": 2
  },
  "command": "CLADEFS_E2E_REPEATS=3 scripts/test-e2e.sh sqlite-xfs-dax-disk",
  "cases": [
    {
      "suite": "sqlite-xfs-dax-disk",
      "name": "direct-exclusive/commit",
      "parameters": {
        "path": "extension",
        "journal_mode": "DELETE",
        "mmap": false,
        "scale": 1
      },
      "metrics": [
        {
          "name": "throughput",
          "value": 20000.0,
          "unit": "ops/s",
          "direction": "higher_is_better",
          "samples": [19800.0, 20000.0, 20200.0],
          "expected": {"min": 18000, "target": 20000, "passed": true}
        },
        {
          "name": "latency_p99",
          "value": 100.0,
          "unit": "us",
          "direction": "lower_is_better",
          "samples": [98.0, 100.0, 102.0]
        },
        {
          "name": "legacy_only",
          "value": 42.0,
          "unit": "count",
          "direction": "informational"
        }
      ],
      "breakdown": [
        {"phase": "wal_append", "mean_us": 18.5, "p99_us": 31.0, "share_pct": 45.0},
        {"phase": "fsync", "mean_us": 22.5, "p99_us": 44.0, "share_pct": 55.0}
      ],
      "hotspots": [
        {"symbol": "cladefsd::wal::append", "self_pct": 34.2, "inclusive_pct": 52.0, "samples": 1200, "metric": "cpu"}
      ],
      "histograms": [
        {"name": "commit_us", "unit": "us", "buckets": [{"le": 50, "count": 900}, {"le": 100, "count": 95}, {"label": "+Inf", "count": 5}]}
      ],
      "series": [
        {"name": "rss_over_time", "x_label": "time", "x_unit": "s", "y_label": "rss", "y_unit": "MiB", "points": [{"x": 0, "y": 64}, {"x": 60, "y": 72}]}
      ],
      "counters": [
        {"name": "l1d_cache_misses", "value": 123456, "unit": "count"}
      ]
    }
  ],
  "notes": "Baseline on ubu1 isolated CPUs."
}`
	baseFile := filepath.Join(t.TempDir(), "baseline.json")
	write(t, baseFile, cladefsJSON)

	base := &pb.BenchmarkRun{}
	c.ok(base, "bench", "record",
		"-s", "brave-otter",
		"--model", "gemini-4-neon",
		"--file", baseFile,
		"--description", "Comparing SQLite direct extension vs Firecracker VM XFS DAX.",
		"--expectations", "Baseline should hold ~20k ops/s and <=100us p99.",
		"--interpretation", "Baseline is stable with 2% sample spread.",
	)
	if base.Id != 1 || base.Slug != "2026-12-18-sqlite-baseline" || base.Project != "test" {
		t.Fatalf("unexpected base identity: id=%d slug=%q project=%q", base.Id, base.Slug, base.Project)
	}
	if base.Description != "Comparing SQLite direct extension vs Firecracker VM XFS DAX." ||
		base.Expectations != "Baseline should hold ~20k ops/s and <=100us p99." ||
		base.Interpretation != "Baseline is stable with 2% sample spread." ||
		base.Notes != "Baseline on ubu1 isolated CPUs." {
		t.Fatalf("freeform prose mismatch: desc=%q exp=%q interp=%q notes=%q", base.Description, base.Expectations, base.Interpretation, base.Notes)
	}
	// Verify full session provenance.
	if base.Session == nil || base.Session.SessionId != "brave-otter" || base.Session.Model != "gemini-4-neon" || base.Session.Project != "test" {
		t.Fatalf("unexpected session details: %+v", base.Session)
	}
	// Verify full git provenance captured from checkout + cladefs source fields.
	if base.Git == nil || base.Git.Commit != v.head || base.Git.Branch != "work" ||
		base.Git.Repo != "example.invalid/o/app" || base.Git.CommitSubject != "work" ||
		base.Git.TreeSha == "" || base.Git.BaseCommit != v.main || base.Git.Ahead != 1 ||
		base.Git.Pr != 281 || base.Git.BoardTask != 18025 || base.Git.Dirty {
		t.Fatalf("unexpected git details: %+v", base.Git)
	}
	// Verify flexible cladefs schema fields survived round-trip.
	if len(base.Cases) != 1 || len(base.Cases[0].Parameters) != 4 || len(base.Cases[0].Metrics) != 3 ||
		len(base.Cases[0].Breakdown) != 2 || len(base.Cases[0].Hotspots) != 1 ||
		len(base.Cases[0].Histograms) != 1 || len(base.Cases[0].Series) != 1 || len(base.Cases[0].Counters) != 1 {
		t.Fatalf("unexpected case payload: %+v", base.Cases)
	}
	if !strings.Contains(base.Environment.ExtraJson, "custom_numa_nodes") {
		t.Errorf("expected unknown environment key preserved in extra_json, got %q", base.Environment.ExtraJson)
	}
	if !strings.Contains(base.ExtraJson, "schema_version") {
		t.Errorf("expected cladefs schema_version preserved in run extra_json, got %q", base.ExtraJson)
	}

	// Make the checkout dirty and record a candidate run via inline --metric flags (no JSON).
	write(t, filepath.Join(v.dir, "a.go"), "package a\n\nfunc A() { _ = 1 }\n")
	cand := &pb.BenchmarkRun{}
	c.ok(cand, "bench", "record",
		"-s", "brave-otter",
		"--title", "SQLite direct commit after batching",
		"--kind", "benchmark",
		"--suite", "sqlite-xfs-dax-disk",
		"--case", "direct-exclusive/commit",
		"--metric", "throughput=30000 ops/s higher",
		"--metric", "latency_p99=60 us lower",
		"--metric", "new_metric=7 count info",
		"--baseline", base.Slug,
		"--host", "ubu1",
		"--isolated",
		"--build-config", "bazel --config=release",
		"--tag", "sqlite",
		"--tag", "candidate",
		"--description", "Candidate with batched WAL commits.",
		"--expectations", "Expect >= 25k ops/s and < 75us p99.",
		"--interpretation", "1.50x throughput speedup and 1.67x p99 latency reduction.",
	)
	if cand.Id != 2 || cand.BaselineId != 1 || cand.BaselineSlug != base.Slug {
		t.Fatalf("candidate baseline resolution = (%d, %q), want (1, %q)", cand.BaselineId, cand.BaselineSlug, base.Slug)
	}
	if cand.Git == nil || !cand.Git.Dirty || cand.Git.DirtyFiles != 1 || len(cand.Git.DirtyPaths) != 1 || !strings.Contains(cand.Git.DiffStat, "a.go") {
		t.Fatalf("expected dirty checkout details captured: %+v", cand.Git)
	}

	// List with filters.
	listed := &pb.ListBenchmarksResponse{}
	c.ok(listed, "bench", "ls", "-s", "brave-otter", "--suite", "sqlite-xfs-dax-disk", "--tag", "sqlite", "--isolated", "--host", "ubu1")
	if len(listed.Benchmarks) != 2 {
		t.Fatalf("listed %d benchmarks, want 2", len(listed.Benchmarks))
	}
	listedCand := &pb.ListBenchmarksResponse{}
	c.ok(listedCand, "bench", "ls", "-s", "brave-otter", "--tag", "candidate", "-q", "batching")
	if len(listedCand.Benchmarks) != 1 || listedCand.Benchmarks[0].Id != 2 {
		t.Fatalf("filtered list = %+v, want only #2", listedCand.Benchmarks)
	}

	// Show by slug (JSON) and by ID (plain text).
	shown := &pb.BenchmarkRun{}
	c.ok(shown, "bench", "show", "-s", "brave-otter", base.Slug)
	if shown.Id != 1 || len(shown.Cases) != 1 {
		t.Fatalf("bench show by slug = %+v", shown)
	}
	code, plainShow, stderr := c.hotbed("bench", "show", "-s", "brave-otter", "1")
	if code != exitOK {
		t.Fatalf("bench show plain: exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{
		"Description:", "Expectations:", "Interpretation:",
		"sqlite-xfs-dax-disk / direct-exclusive/commit",
		"throughput", "spread", "pass", "target 20000.0",
		"counters: l1d_cache_misses=123456.0 count",
		"histograms: commit_us (3 buckets)",
		"series: rss_over_time (2 pts)",
	} {
		if !strings.Contains(plainShow, want) {
			t.Errorf("bench show plain missing %q:\n%s", want, plainShow)
		}
	}

	// Compare baseline vs candidate (JSON + plain text).
	cmp := &pb.CompareBenchmarksResponse{}
	c.ok(cmp, "bench", "compare", "-s", "brave-otter", "1", "2")
	if len(cmp.Rows) != 2 || len(cmp.BaselineOnly) != 1 || len(cmp.CandidateOnly) != 1 {
		t.Fatalf("compare rows=%d baseOnly=%d candOnly=%d", len(cmp.Rows), len(cmp.BaselineOnly), len(cmp.CandidateOnly))
	}
	if len(cmp.Warnings) == 0 {
		t.Errorf("expected comparability warning for dirty candidate / differing filesystem")
	}
	for _, row := range cmp.Rows {
		if row.Verdict != pb.BenchmarkCompareVerdict_BENCHMARK_COMPARE_VERDICT_IMPROVED {
			t.Errorf("row %s verdict = %v, want IMPROVED", row.Metric, row.Verdict)
		}
	}
	code, plainCmp, stderr := c.hotbed("bench", "compare", "-s", "brave-otter", base.Slug, cand.Slug)
	if code != exitOK {
		t.Fatalf("bench compare plain: exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(plainCmp, "improved") || !strings.Contains(plainCmp, "1.50x") {
		t.Errorf("unexpected plain compare output:\n%s", plainCmp)
	}

	// Edit freeform interpretation and tags.
	interpFile := filepath.Join(t.TempDir(), "interp.md")
	if err := os.WriteFile(interpFile, []byte("Updated interpretation after follow-up profiling."), 0o644); err != nil {
		t.Fatal(err)
	}
	edited := &pb.BenchmarkRun{}
	c.ok(edited, "bench", "edit", "-s", "brave-otter", "2", "--interpretation-file", interpFile, "--tag", "verified")
	if edited.Interpretation != "Updated interpretation after follow-up profiling." {
		t.Fatalf("edited interpretation = %q", edited.Interpretation)
	}

	// Delete baseline #1 and verify candidate #2 keeps baseline_ref while clearing baseline_id.
	del := &pb.DeleteBenchmarkResponse{}
	c.ok(del, "bench", "rm", "-s", "brave-otter", "1")
	if del.Id != 1 || del.Slug != base.Slug {
		t.Fatalf("deleted = %+v", del)
	}
	candAfter := &pb.BenchmarkRun{}
	c.ok(candAfter, "bench", "show", "-s", "brave-otter", "2")
	if candAfter.BaselineId != 0 || candAfter.BaselineRef != base.Slug {
		t.Fatalf("after baseline delete: baseline_id=%d baseline_ref=%q", candAfter.BaselineId, candAfter.BaselineRef)
	}

	// Fetching deleted benchmark returns NOT_FOUND.
	if _, e := c.fails("bench", "show", "-s", "brave-otter", "1"); e.Code != api.CodeNotFound {
		t.Errorf("show deleted = %v, want NOT_FOUND", e)
	}
}

func TestBenchmarkImportPreservesForeignGitProvenanceAndNumericBaseline(t *testing.T) {
	t.Parallel()
	c, _, _ := reviewCluster(t)

	// Record a run first so numeric baselineId=1 can be referenced.
	first := &pb.BenchmarkRun{}
	c.ok(first, "bench", "record",
		"-s", "brave-otter",
		"--title", "Local baseline",
		"--metric", "ops=100 ops/s higher",
	)

	// Import JSON from a DIFFERENT repo (both explicit foreign repo and unknown
	// commit not present in the local checkout) with numeric baselineId.
	foreignJSON := `{
  "title": "Imported from another repo",
  "baselineId": 1,
  "git": {
    "repo": "github.com/other/foreign-repo",
    "branch": "release-v2",
    "commit": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
    "dirty": false
  },
  "cases": [
    {"suite": "s", "name": "c", "metrics": [{"name": "m", "value": 42, "unit": "ms", "direction": "lower_is_better"}]}
  ]
}`
	foreignFile := filepath.Join(t.TempDir(), "foreign.json")
	write(t, foreignFile, foreignJSON)

	got := &pb.BenchmarkRun{}
	c.ok(got, "bench", "record", "-s", "brave-otter", "--file", foreignFile)
	if got.BaselineId != 1 || got.BaselineRef != "1" {
		t.Fatalf("numeric baselineId resolution = (%d, %q), want (1, \"1\")", got.BaselineId, got.BaselineRef)
	}
	if got.Git == nil {
		t.Fatalf("expected git provenance to be preserved")
	}
	if got.Git.Repo != "github.com/other/foreign-repo" {
		t.Errorf("foreign git.repo = %q, want github.com/other/foreign-repo", got.Git.Repo)
	}
	if got.Git.Dir != "" || got.Git.RemoteUrl != "" {
		t.Errorf("foreign git provenance polluted with local checkout: dir=%q remote=%q", got.Git.Dir, got.Git.RemoteUrl)
	}
	if got.Git.Commit != "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef" || got.Git.Branch != "release-v2" {
		t.Errorf("foreign commit/branch overwritten: %+v", got.Git)
	}

	// Unknown commit without explicit repo should also not stamp local checkout's repo/dir.
	unknownCommitJSON := `{
  "title": "Imported commit not in cwd",
  "source": {
    "commit": "cafebabecafebabecafebabecafebabecafebabe",
    "branch": "main",
    "baseline_id": 1
  },
  "cases": [
    {"suite": "s", "name": "c", "metrics": [{"name": "m", "value": 10, "unit": "ms"}]}
  ]
}`
	unknownFile := filepath.Join(t.TempDir(), "unknown-commit.json")
	write(t, unknownFile, unknownCommitJSON)

	gotUnknown := &pb.BenchmarkRun{}
	c.ok(gotUnknown, "bench", "record", "-s", "brave-otter", "--file", unknownFile)
	if gotUnknown.BaselineId != 1 {
		t.Errorf("source.baseline_id numeric resolution = %d, want 1", gotUnknown.BaselineId)
	}
	if gotUnknown.Git == nil || gotUnknown.Git.Dir != "" || gotUnknown.Git.RemoteUrl != "" || gotUnknown.Git.Commit != "cafebabecafebabecafebabecafebabecafebabe" {
		t.Errorf("unknown-commit import polluted with local repo: %+v", gotUnknown.Git)
	}
}

func TestTruncateUTF8PreservesValidRunes(t *testing.T) {
	t.Parallel()
	// "é" is 2 bytes, "🚀" is 4 bytes.
	s := "abcé🚀z"
	if got := truncateUTF8(s, 4); got != "abc" {
		t.Fatalf("truncateUTF8(%q, 4) = %q, want %q", s, got, "abc")
	}
	if got := truncateUTF8(s, 7); got != "abcé" {
		t.Fatalf("truncateUTF8(%q, 7) = %q, want %q", s, got, "abcé")
	}
	if got := truncateUTF8(s, len(s)); got != s {
		t.Fatalf("truncateUTF8 full = %q, want %q", got, s)
	}
}
