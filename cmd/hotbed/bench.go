package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/apicmd"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
)

const (
	benchDirtyLimit    = 50
	benchDiffStatLimit = 8 * 1024
)

// BenchmarkT3CodeThreadURL resolves the HTTPS link for
// RecordBenchmarkRequest.caller_t3code_thread_id from the local T3 Code CLI.
func (h cliHooks) BenchmarkT3CodeThreadURL(ctx context.Context, _ *apicmd.Call, req *pb.RecordBenchmarkRequest) (string, error) {
	if h.t3URL == nil || req.CallerT3CodeThreadId == "" {
		return "", nil
	}
	return h.t3URL(ctx, req.CallerT3CodeThreadId), nil
}

// BenchmarkInput parses structured benchmark JSON for `hotbed bench record`.
// It accepts both Hotbed's native BenchmarkData JSON (camelCase or snake_case)
// and cladefs/fxdax `profiles/runs/*.json` (schema v1/v2) verbatim, preserving
// any unknown fields in `extra_json`.
func (cliHooks) BenchmarkInput(_ context.Context, _ *apicmd.Call, input []byte) (*pb.BenchmarkData, error) {
	return parseBenchmarkInput(input)
}

// PopulateBenchmarkRecord enriches RecordBenchmarkRequest before sending to the
// controller: converts quick inline --metric flags into a BenchmarkCase, applies
// local environment flags, and captures full git repository details from the
// caller's checkout.
func (h cliHooks) PopulateBenchmarkRecord(ctx context.Context, _ *apicmd.Call, req *pb.RecordBenchmarkRequest) error {
	if req.Data == nil {
		req.Data = &pb.BenchmarkData{}
	}
	if len(req.Metrics) > 0 {
		suite := strings.TrimSpace(req.Suite)
		if suite == "" {
			suite = "default"
		}
		caseName := strings.TrimSpace(req.CaseName)
		if caseName == "" {
			caseName = "default"
		}
		var target *pb.BenchmarkCase
		for _, c := range req.Data.Cases {
			if c.Suite == suite && c.Name == caseName {
				target = c
				break
			}
		}
		if target == nil {
			target = &pb.BenchmarkCase{Suite: suite, Name: caseName}
			req.Data.Cases = append(req.Data.Cases, target)
		}
		for _, raw := range req.Metrics {
			m, err := parseInlineMetric(raw)
			if err != nil {
				return err
			}
			target.Metrics = append(target.Metrics, m)
		}
	}

	if req.Host != "" || req.Isolated || req.BuildConfig != "" {
		if req.Data.Environment == nil {
			req.Data.Environment = &pb.BenchmarkEnvironment{}
		}
		if req.Host != "" {
			req.Data.Environment.Host = req.Host
		}
		if req.Isolated {
			req.Data.Environment.IsolatedBench = true
		}
		if req.BuildConfig != "" {
			req.Data.Environment.BuildConfig = req.BuildConfig
		}
	}

	gitInfo := h.captureBenchmarkGit(ctx, req.Data.Git)
	if gitInfo != nil {
		req.Data.Git = gitInfo
	}
	return nil
}

// captureBenchmarkGit inspects the local git checkout and merges full repo
// details into existing (which may already specify a historical commit from
// imported JSON).
func (h here) captureBenchmarkGit(ctx context.Context, existing *pb.BenchmarkGit) *pb.BenchmarkGit {
	out := &pb.BenchmarkGit{}
	if existing != nil {
		out = proto.Clone(existing).(*pb.BenchmarkGit)
	}
	dir, err := h.getwd()
	if err != nil || dir == "" {
		if existing == nil {
			return nil
		}
		return out
	}
	g := gitops.Git{Dir: dir}
	root, err := g.Run(ctx, "rev-parse", "--show-toplevel")
	if err != nil || root == "" {
		if out.Dir == "" {
			out.Dir = dir
		}
		return out
	}
	g.Dir = root
	localRemote := ""
	if remotes := gitRemoteURLs(ctx, root); len(remotes) > 0 {
		localRemote = remotes[0]
	} else if remote, rerr := g.Run(ctx, "remote", "get-url", "origin"); rerr == nil && remote != "" {
		localRemote = remote
	}
	localRepo := ""
	if localRemote != "" {
		localRepo = gitops.CanonicalRemote(localRemote)
	}

	// Never mix provenance from an unrelated local checkout when the imported
	// JSON explicitly names a different repository.
	existingRepo := out.Repo
	if existingRepo == "" && out.RemoteUrl != "" {
		existingRepo = gitops.CanonicalRemote(out.RemoteUrl)
	} else if existingRepo != "" {
		if c := gitops.CanonicalRemote(existingRepo); c != "" {
			existingRepo = c
		}
	}
	if existingRepo != "" && localRepo != "" && existingRepo != localRepo {
		return out
	}

	head, _ := g.Run(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
	headLower := strings.ToLower(strings.TrimSpace(head))
	commitLower := strings.ToLower(strings.TrimSpace(out.Commit))
	explicitOtherCommit := commitLower != "" && (headLower == "" || (!strings.HasPrefix(headLower, commitLower) && !strings.HasPrefix(commitLower, headLower)))

	if explicitOtherCommit {
		// Preserve historical commit/branch/dirty from imported JSON. Only enrich
		// with local repo metadata if that commit actually exists in this checkout,
		// so importing a JSON run from another repository never stamps this cwd's
		// dir/remote/repo onto it.
		if full, ferr := g.Run(ctx, "rev-parse", "--verify", "--quiet", commitLower+"^{commit}"); ferr == nil && full != "" {
			if out.Dir == "" {
				out.Dir = root
			}
			if out.RemoteUrl == "" && localRemote != "" {
				out.RemoteUrl = localRemote
			}
			if out.Repo == "" && out.RemoteUrl != "" {
				out.Repo = gitops.CanonicalRemote(out.RemoteUrl)
			}
			out.Commit = full
			populateCommitMetadata(ctx, g, full, out)
		}
		return out
	}

	if out.Dir == "" {
		out.Dir = root
	}
	if out.RemoteUrl == "" && localRemote != "" {
		out.RemoteUrl = localRemote
	}
	if out.Repo == "" && out.RemoteUrl != "" {
		out.Repo = gitops.CanonicalRemote(out.RemoteUrl)
	}

	if head != "" {
		out.Commit = head
		populateCommitMetadata(ctx, g, head, out)
	}
	if out.Branch == "" {
		out.Branch, _ = g.Run(ctx, "branch", "--show-current")
	}
	if out.Describe == "" {
		out.Describe, _ = g.Run(ctx, "describe", "--always", "--tags", "--dirty")
	}

	if out.BaseRef == "" {
		if sym, serr := g.Run(ctx, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); serr == nil && sym != "" {
			out.BaseRef = sym
		}
	}
	if out.BaseCommit == "" && out.BaseRef != "" && out.Commit != "" {
		if mb, merr := g.Run(ctx, "merge-base", out.Commit, out.BaseRef); merr == nil && mb != "" {
			out.BaseCommit = mb
		}
	}
	if out.BaseRef != "" && out.Commit != "" && out.Ahead == 0 && out.Behind == 0 {
		if counts, cerr := g.Run(ctx, "rev-list", "--left-right", "--count", out.BaseRef+"..."+out.Commit); cerr == nil {
			fields := strings.Fields(counts)
			if len(fields) == 2 {
				if behind, err := strconv.Atoi(fields[0]); err == nil {
					out.Behind = int32(behind)
				}
				if ahead, err := strconv.Atoi(fields[1]); err == nil {
					out.Ahead = int32(ahead)
				}
			}
		}
	}

	if dirtyLines, derr := g.Lines(ctx, "status", "--porcelain=v1"); derr == nil {
		if len(dirtyLines) > 0 {
			out.Dirty = true
			out.DirtyFiles = int32(len(dirtyLines))
			out.DirtyPaths = dirtyLines[:min(len(dirtyLines), benchDirtyLimit)]
			if stat, serr := g.Raw(ctx, "diff", "--stat", "HEAD"); serr == nil {
				stat = strings.TrimSpace(stat)
				if len(stat) > benchDiffStatLimit {
					stat = truncateUTF8(stat, benchDiffStatLimit) + "\n... (truncated)"
				}
				out.DiffStat = stat
			}
		}
	}

	return out
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func populateCommitMetadata(ctx context.Context, g gitops.Git, sha string, out *pb.BenchmarkGit) {
	if out.TreeSha == "" {
		out.TreeSha, _ = g.Run(ctx, "rev-parse", "--verify", "--quiet", sha+"^{tree}")
	}
	if out.CommitSubject == "" || out.CommitAuthor == "" || out.CommitAt == 0 {
		if meta, err := g.Raw(ctx, "show", "-s", "--format=%s%x00%an <%ae>%x00%ct", sha); err == nil {
			parts := strings.SplitN(strings.TrimSpace(meta), "\x00", 3)
			if len(parts) >= 1 && out.CommitSubject == "" {
				out.CommitSubject = strings.TrimSpace(parts[0])
			}
			if len(parts) >= 2 && out.CommitAuthor == "" {
				out.CommitAuthor = strings.TrimSpace(parts[1])
			}
			if len(parts) == 3 && out.CommitAt == 0 {
				if secs, perr := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64); perr == nil && secs > 0 {
					out.CommitAt = secs * 1000
				}
			}
		}
	}
}

// parseInlineMetric parses "NAME=VALUE [UNIT] [lower|higher|info]" into a BenchmarkMetric.
func parseInlineMetric(raw string) (*pb.BenchmarkMetric, error) {
	s := strings.TrimSpace(raw)
	name, rest, ok := strings.Cut(s, "=")
	name = strings.TrimSpace(name)
	rest = strings.TrimSpace(rest)
	if !ok || name == "" || rest == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "--metric %q: expected NAME=VALUE [UNIT] [lower|higher|info]", raw).
			WithSuggestion(`e.g. --metric "throughput=24617 ops/s higher" --metric "latency_p99=69 us lower"`)
	}
	fields := strings.Fields(rest)
	val, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return nil, api.Errorf(api.CodeInvalidArgs, "--metric %q: invalid numeric value %q", raw, fields[0])
	}
	unit := "count"
	dir := pb.BenchmarkDirection_BENCHMARK_DIRECTION_INFORMATIONAL
	if len(fields) >= 2 {
		if d, ok := parseBenchmarkDirection(fields[1]); ok && len(fields) == 2 {
			dir = d
		} else {
			unit = fields[1]
			if len(fields) >= 3 {
				d, ok := parseBenchmarkDirection(fields[2])
				if !ok {
					return nil, api.Errorf(api.CodeInvalidArgs, "--metric %q: unknown direction %q (use lower, higher, or info)", raw, fields[2])
				}
				dir = d
			}
			if len(fields) > 3 {
				return nil, api.Errorf(api.CodeInvalidArgs, "--metric %q: too many tokens; expected NAME=VALUE UNIT [lower|higher|info]", raw)
			}
		}
	}
	return &pb.BenchmarkMetric{
		Name:      name,
		Value:     val,
		Unit:      unit,
		Direction: dir,
	}, nil
}

func parseBenchmarkDirection(raw string) (pb.BenchmarkDirection, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "informational", "info", "benchmark_direction_informational":
		return pb.BenchmarkDirection_BENCHMARK_DIRECTION_INFORMATIONAL, true
	case "lower_is_better", "lower", "down", "benchmark_direction_lower_is_better":
		return pb.BenchmarkDirection_BENCHMARK_DIRECTION_LOWER_IS_BETTER, true
	case "higher_is_better", "higher", "up", "benchmark_direction_higher_is_better":
		return pb.BenchmarkDirection_BENCHMARK_DIRECTION_HIGHER_IS_BETTER, true
	default:
		return pb.BenchmarkDirection_BENCHMARK_DIRECTION_UNSPECIFIED, false
	}
}

func parseBenchmarkInput(input []byte) (*pb.BenchmarkData, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(input, &raw); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "read benchmark JSON: %v", err)
	}
	// Support envelope {"data": {...}} as well as top-level BenchmarkData / cladefs JSON.
	if inner, ok := raw["data"]; ok && len(raw) == 1 {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(inner, &nested); err == nil {
			raw = nested
		}
	}

	out := &pb.BenchmarkData{}
	consumed := map[string]bool{}
	take := func(names ...string) (json.RawMessage, bool) {
		for _, n := range names {
			if v, ok := raw[n]; ok {
				consumed[n] = true
				return v, true
			}
		}
		return nil, false
	}
	readStr := func(dst *string, names ...string) error {
		v, ok := take(names...)
		if !ok || string(v) == "null" {
			return nil
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return fmt.Errorf("%s: expected string: %w", names[0], err)
		}
		*dst = s
		return nil
	}

	// Mark cladefs schema_version as recognized metadata (preserved in extra_json if desired).
	if err := readStr(&out.Slug, "slug", "id"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.Kind, "kind"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.Title, "title"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.Description, "description"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.Expectations, "expectations"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.Interpretation, "interpretation"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.Notes, "notes"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.Command, "command"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.CommandId, "command_id", "commandId"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if err := readStr(&out.CiRunId, "ci_run_id", "ciRunId"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	if v, ok := take("baseline_ref", "baselineRef", "baseline_id", "baselineId"); ok && string(v) != "null" {
		ref, err := parseBenchmarkRefField(v)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "baseline_ref: %v", err)
		}
		out.BaselineRef = ref
	}
	if err := readStr(&out.ExtraJson, "extra_json", "extraJson"); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}

	if v, ok := take("tags"); ok && string(v) != "null" {
		if err := json.Unmarshal(v, &out.Tags); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "tags: expected string array: %v", err)
		}
	}

	if v, ok := take("recorded_at", "recordedAt"); ok && string(v) != "null" {
		ts, err := parseTimestampMs(v)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "recorded_at: %v", err)
		}
		out.RecordedAt = ts
	}

	// Parse git / cladefs `source` provenance.
	if v, ok := take("git"); ok && string(v) != "null" {
		g, baseRef, err := parseGitObject(v)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "git: %v", err)
		}
		out.Git = g
		if out.BaselineRef == "" && baseRef != "" {
			out.BaselineRef = baseRef
		}
	}
	if v, ok := take("source"); ok && string(v) != "null" {
		g, baseRef, err := parseGitObject(v)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "source: %v", err)
		}
		if out.Git == nil {
			out.Git = g
		}
		if out.BaselineRef == "" && baseRef != "" {
			out.BaselineRef = baseRef
		}
	}

	if v, ok := take("environment"); ok && string(v) != "null" {
		env, err := parseEnvironmentObject(v)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "environment: %v", err)
		}
		out.Environment = env
	}

	if v, ok := take("cases"); ok && string(v) != "null" {
		var rawCases []json.RawMessage
		if err := json.Unmarshal(v, &rawCases); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "cases: expected array: %v", err)
		}
		for i, rc := range rawCases {
			c, err := parseCaseObject(rc)
			if err != nil {
				return nil, api.Errorf(api.CodeInvalidArgs, "cases[%d]: %v", i, err)
			}
			out.Cases = append(out.Cases, c)
		}
	}

	// Preserve any unconsumed top-level keys in extra_json so schema evolution never drops data.
	out.ExtraJson = mergeExtraKeys(out.ExtraJson, raw, consumed)
	return out, nil
}

func parseTimestampMs(v json.RawMessage) (int64, error) {
	var n int64
	if err := json.Unmarshal(v, &n); err == nil {
		if n > 0 && n < 10_000_000_000 {
			return n * 1000, nil // unix seconds -> ms
		}
		return n, nil
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return 0, fmt.Errorf("expected RFC3339 timestamp or unix milliseconds")
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 0 && n < 10_000_000_000 {
			return n * 1000, nil
		}
		return n, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("invalid timestamp %q (expected RFC3339 or unix ms)", s)
}

func parseGitObject(rawBytes json.RawMessage) (*pb.BenchmarkGit, string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, "", err
	}
	g := &pb.BenchmarkGit{}
	var baselineRef string
	readS := func(dst *string, keys ...string) {
		for _, k := range keys {
			if v, ok := raw[k]; ok && string(v) != "null" {
				_ = json.Unmarshal(v, dst)
				return
			}
		}
	}
	readI32 := func(dst *int32, keys ...string) {
		for _, k := range keys {
			if v, ok := raw[k]; ok && string(v) != "null" {
				_ = json.Unmarshal(v, dst)
				return
			}
		}
	}
	readS(&g.Repo, "repo")
	readS(&g.RemoteUrl, "remote_url", "remoteUrl")
	readS(&g.Dir, "dir")
	readS(&g.Commit, "commit")
	readS(&g.CommitSubject, "commit_subject", "commitSubject")
	readS(&g.CommitAuthor, "commit_author", "commitAuthor")
	if v, ok := raw["commit_at"]; ok && string(v) != "null" {
		if ts, err := parseTimestampMs(v); err == nil {
			g.CommitAt = ts
		}
	} else if v, ok := raw["commitAt"]; ok && string(v) != "null" {
		if ts, err := parseTimestampMs(v); err == nil {
			g.CommitAt = ts
		}
	}
	readS(&g.TreeSha, "tree_sha", "treeSha")
	readS(&g.Branch, "branch")
	readS(&g.BaseRef, "base_ref", "baseRef")
	readS(&g.BaseCommit, "base_commit", "baseCommit")
	readI32(&g.Ahead, "ahead")
	readI32(&g.Behind, "behind")
	readS(&g.Describe, "describe")
	if v, ok := raw["dirty"]; ok && string(v) != "null" {
		_ = json.Unmarshal(v, &g.Dirty)
	}
	readI32(&g.DirtyFiles, "dirty_files", "dirtyFiles")
	if v, ok := raw["dirty_paths"]; ok && string(v) != "null" {
		_ = json.Unmarshal(v, &g.DirtyPaths)
	} else if v, ok := raw["dirtyPaths"]; ok && string(v) != "null" {
		_ = json.Unmarshal(v, &g.DirtyPaths)
	}
	readS(&g.DiffStat, "diff_stat", "diffStat")
	readI32(&g.Pr, "pr")
	readI32(&g.BoardTask, "board_task", "boardTask")
	for _, k := range []string{"baseline_id", "baselineId", "baseline_ref", "baselineRef"} {
		if v, ok := raw[k]; ok && string(v) != "null" {
			if ref, err := parseBenchmarkRefField(v); err == nil && ref != "" {
				baselineRef = ref
			}
			break
		}
	}
	return g, baselineRef, nil
}

func parseBenchmarkRefField(v json.RawMessage) (string, error) {
	var s string
	if err := json.Unmarshal(v, &s); err == nil {
		return strings.TrimSpace(s), nil
	}
	var id int64
	if err := json.Unmarshal(v, &id); err == nil {
		if id > 0 {
			return strconv.FormatInt(id, 10), nil
		}
		return "", nil
	}
	return "", fmt.Errorf("expected string or positive integer")
}

func parseEnvironmentObject(rawBytes json.RawMessage) (*pb.BenchmarkEnvironment, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, err
	}
	env := &pb.BenchmarkEnvironment{}
	consumed := map[string]bool{}
	take := func(keys ...string) (json.RawMessage, bool) {
		for _, k := range keys {
			if v, ok := raw[k]; ok {
				consumed[k] = true
				return v, true
			}
		}
		return nil, false
	}
	readS := func(dst *string, keys ...string) {
		if v, ok := take(keys...); ok && string(v) != "null" {
			_ = json.Unmarshal(v, dst)
		}
	}
	readS(&env.Host, "host")
	readS(&env.Arch, "arch")
	readS(&env.Os, "os")
	readS(&env.Kernel, "kernel")
	readS(&env.CpuModel, "cpu_model", "cpuModel")
	if v, ok := take("cpus"); ok && string(v) != "null" {
		_ = json.Unmarshal(v, &env.Cpus)
	}
	if v, ok := take("memory_bytes", "memoryBytes"); ok && string(v) != "null" {
		_ = json.Unmarshal(v, &env.MemoryBytes)
	}
	readS(&env.Filesystem, "filesystem")
	if v, ok := take("isolated_bench", "isolatedBench"); ok && string(v) != "null" {
		_ = json.Unmarshal(v, &env.IsolatedBench)
	}
	readS(&env.BuildConfig, "build_config", "buildConfig")
	readS(&env.ExtraJson, "extra_json", "extraJson")
	env.ExtraJson = mergeExtraKeys(env.ExtraJson, raw, consumed)
	return env, nil
}

func parseCaseObject(rawBytes json.RawMessage) (*pb.BenchmarkCase, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, err
	}
	c := &pb.BenchmarkCase{}
	consumed := map[string]bool{}
	take := func(keys ...string) (json.RawMessage, bool) {
		for _, k := range keys {
			if v, ok := raw[k]; ok {
				consumed[k] = true
				return v, true
			}
		}
		return nil, false
	}
	if v, ok := take("suite"); ok && string(v) != "null" {
		if err := json.Unmarshal(v, &c.Suite); err != nil {
			return nil, fmt.Errorf("suite: %w", err)
		}
	}
	if v, ok := take("name"); ok && string(v) != "null" {
		if err := json.Unmarshal(v, &c.Name); err != nil {
			return nil, fmt.Errorf("name: %w", err)
		}
	}
	if v, ok := take("description"); ok && string(v) != "null" {
		_ = json.Unmarshal(v, &c.Description)
	}
	if v, ok := take("extra_json", "extraJson"); ok && string(v) != "null" {
		_ = json.Unmarshal(v, &c.ExtraJson)
	}

	if v, ok := take("parameters"); ok && string(v) != "null" {
		params, err := parseParams(v)
		if err != nil {
			return nil, fmt.Errorf("parameters: %w", err)
		}
		c.Parameters = params
	}

	if v, ok := take("metrics"); ok && string(v) != "null" {
		var rawMetrics []json.RawMessage
		if err := json.Unmarshal(v, &rawMetrics); err != nil {
			return nil, fmt.Errorf("metrics: expected array: %w", err)
		}
		for i, rm := range rawMetrics {
			m, err := parseMetricObject(rm)
			if err != nil {
				return nil, fmt.Errorf("metrics[%d]: %w", i, err)
			}
			c.Metrics = append(c.Metrics, m)
		}
	}

	if v, ok := take("breakdown"); ok && string(v) != "null" {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, fmt.Errorf("breakdown: %w", err)
		}
		for _, item := range items {
			p := &pb.BenchmarkPhase{}
			if x, ok := item["phase"]; ok {
				_ = json.Unmarshal(x, &p.Phase)
			}
			for _, k := range []string{"mean_us", "meanUs"} {
				if x, ok := item[k]; ok && string(x) != "null" {
					_ = json.Unmarshal(x, &p.MeanUs)
					break
				}
			}
			p.P50Us = optFloat(item, "p50_us", "p50Us")
			p.P99Us = optFloat(item, "p99_us", "p99Us")
			p.MaxUs = optFloat(item, "max_us", "maxUs")
			p.SharePct = optFloat(item, "share_pct", "sharePct")
			c.Breakdown = append(c.Breakdown, p)
		}
	}

	if v, ok := take("hotspots"); ok && string(v) != "null" {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, fmt.Errorf("hotspots: %w", err)
		}
		for _, item := range items {
			h := &pb.BenchmarkHotspot{}
			if x, ok := item["symbol"]; ok {
				_ = json.Unmarshal(x, &h.Symbol)
			}
			for _, k := range []string{"self_pct", "selfPct"} {
				if x, ok := item[k]; ok && string(x) != "null" {
					_ = json.Unmarshal(x, &h.SelfPct)
					break
				}
			}
			h.InclusivePct = optFloat(item, "inclusive_pct", "inclusivePct")
			if x, ok := item["samples"]; ok && string(x) != "null" {
				var n int64
				if json.Unmarshal(x, &n) == nil {
					h.Samples = &n
				}
			}
			if x, ok := item["metric"]; ok && string(x) != "null" {
				_ = json.Unmarshal(x, &h.Metric)
			}
			c.Hotspots = append(c.Hotspots, h)
		}
	}

	if v, ok := take("histograms"); ok && string(v) != "null" {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, fmt.Errorf("histograms: %w", err)
		}
		for _, item := range items {
			h := &pb.BenchmarkHistogram{}
			if x, ok := item["name"]; ok {
				_ = json.Unmarshal(x, &h.Name)
			}
			if x, ok := item["unit"]; ok {
				_ = json.Unmarshal(x, &h.Unit)
			}
			if x, ok := item["buckets"]; ok && string(x) != "null" {
				var buckets []map[string]json.RawMessage
				if err := json.Unmarshal(x, &buckets); err != nil {
					return nil, fmt.Errorf("histograms.buckets: %w", err)
				}
				for _, b := range buckets {
					bk := &pb.BenchmarkHistogramBucket{Le: optFloat(b, "le")}
					if lv, ok := b["label"]; ok {
						_ = json.Unmarshal(lv, &bk.Label)
					}
					if cv, ok := b["count"]; ok {
						_ = json.Unmarshal(cv, &bk.Count)
					}
					h.Buckets = append(h.Buckets, bk)
				}
			}
			c.Histograms = append(c.Histograms, h)
		}
	}

	if v, ok := take("series"); ok && string(v) != "null" {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, fmt.Errorf("series: %w", err)
		}
		for _, item := range items {
			s := &pb.BenchmarkSeries{}
			if x, ok := item["name"]; ok {
				_ = json.Unmarshal(x, &s.Name)
			}
			for _, k := range []string{"x_label", "xLabel"} {
				if x, ok := item[k]; ok {
					_ = json.Unmarshal(x, &s.XLabel)
					break
				}
			}
			for _, k := range []string{"x_unit", "xUnit"} {
				if x, ok := item[k]; ok {
					_ = json.Unmarshal(x, &s.XUnit)
					break
				}
			}
			for _, k := range []string{"y_label", "yLabel"} {
				if x, ok := item[k]; ok {
					_ = json.Unmarshal(x, &s.YLabel)
					break
				}
			}
			for _, k := range []string{"y_unit", "yUnit"} {
				if x, ok := item[k]; ok {
					_ = json.Unmarshal(x, &s.YUnit)
					break
				}
			}
			if x, ok := item["points"]; ok && string(x) != "null" {
				var pts []map[string]json.RawMessage
				if err := json.Unmarshal(x, &pts); err != nil {
					return nil, fmt.Errorf("series.points: %w", err)
				}
				for _, pt := range pts {
					p := &pb.BenchmarkSeriesPoint{}
					if xv, ok := pt["x"]; ok {
						_ = json.Unmarshal(xv, &p.X)
					}
					if yv, ok := pt["y"]; ok {
						_ = json.Unmarshal(yv, &p.Y)
					}
					if lv, ok := pt["label"]; ok {
						_ = json.Unmarshal(lv, &p.Label)
					}
					s.Points = append(s.Points, p)
				}
			}
			c.Series = append(c.Series, s)
		}
	}

	if v, ok := take("counters"); ok && string(v) != "null" {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, fmt.Errorf("counters: %w", err)
		}
		for _, item := range items {
			ct := &pb.BenchmarkCounter{}
			if x, ok := item["name"]; ok {
				_ = json.Unmarshal(x, &ct.Name)
			}
			if x, ok := item["value"]; ok {
				_ = json.Unmarshal(x, &ct.Value)
			}
			if x, ok := item["unit"]; ok {
				_ = json.Unmarshal(x, &ct.Unit)
			}
			c.Counters = append(c.Counters, ct)
		}
	}

	c.ExtraJson = mergeExtraKeys(c.ExtraJson, raw, consumed)
	return c, nil
}

func parseParams(rawBytes json.RawMessage) ([]*pb.BenchmarkParam, error) {
	trimmed := strings.TrimSpace(string(rawBytes))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []struct {
			Key       string `json:"key"`
			Value     string `json:"value"`
			JSONValue string `json:"json_value"`
			JSONCamel string `json:"jsonValue"`
		}
		if err := json.Unmarshal(rawBytes, &arr); err != nil {
			return nil, err
		}
		out := make([]*pb.BenchmarkParam, 0, len(arr))
		for _, p := range arr {
			jv := p.JSONValue
			if jv == "" {
				jv = p.JSONCamel
			}
			out = append(out, &pb.BenchmarkParam{Key: p.Key, Value: p.Value, JsonValue: jv})
		}
		return out, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &obj); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]*pb.BenchmarkParam, 0, len(keys))
	for _, k := range keys {
		jv := strings.TrimSpace(string(obj[k]))
		var val string
		var s string
		if json.Unmarshal(obj[k], &s) == nil {
			val = s
		} else {
			val = jv
		}
		out = append(out, &pb.BenchmarkParam{
			Key:       k,
			Value:     val,
			JsonValue: jv,
		})
	}
	return out, nil
}

func parseMetricObject(rawBytes json.RawMessage) (*pb.BenchmarkMetric, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, err
	}
	m := &pb.BenchmarkMetric{}
	consumed := map[string]bool{}
	take := func(keys ...string) (json.RawMessage, bool) {
		for _, k := range keys {
			if v, ok := raw[k]; ok {
				consumed[k] = true
				return v, true
			}
		}
		return nil, false
	}
	if v, ok := take("name"); ok && string(v) != "null" {
		if err := json.Unmarshal(v, &m.Name); err != nil {
			return nil, fmt.Errorf("name: %w", err)
		}
	}
	hasValue := false
	if v, ok := take("value"); ok && string(v) != "null" {
		if err := json.Unmarshal(v, &m.Value); err != nil {
			return nil, fmt.Errorf("value: %w", err)
		}
		hasValue = true
	}
	if v, ok := take("unit"); ok && string(v) != "null" {
		if err := json.Unmarshal(v, &m.Unit); err != nil {
			return nil, fmt.Errorf("unit: %w", err)
		}
	}
	if v, ok := take("direction"); ok && string(v) != "null" {
		var dirStr string
		if err := json.Unmarshal(v, &dirStr); err == nil {
			d, ok := parseBenchmarkDirection(dirStr)
			if !ok {
				return nil, fmt.Errorf("direction: unknown value %q", dirStr)
			}
			m.Direction = d
		} else {
			var dirNum int32
			if err := json.Unmarshal(v, &dirNum); err != nil {
				return nil, fmt.Errorf("direction: %w", err)
			}
			m.Direction = pb.BenchmarkDirection(dirNum)
		}
	}
	if v, ok := take("samples"); ok && string(v) != "null" {
		if err := json.Unmarshal(v, &m.Samples); err != nil {
			return nil, fmt.Errorf("samples: %w", err)
		}
	}
	if v, ok := take("summary_stat", "summaryStat"); ok && string(v) != "null" {
		_ = json.Unmarshal(v, &m.SummaryStat)
	}
	if !hasValue && len(m.Samples) > 0 {
		m.Value = median(m.Samples)
		if m.SummaryStat == "" {
			m.SummaryStat = "median"
		}
	}
	if v, ok := take("expected"); ok && string(v) != "null" {
		var exp map[string]json.RawMessage
		if err := json.Unmarshal(v, &exp); err != nil {
			return nil, fmt.Errorf("expected: %w", err)
		}
		e := &pb.BenchmarkExpectation{
			Min:     optFloat(exp, "min"),
			Max:     optFloat(exp, "max"),
			Target:  optFloat(exp, "target"),
			GateAbs: optFloat(exp, "gate_abs", "gateAbs"),
			GatePct: optFloat(exp, "gate_pct", "gatePct"),
		}
		if pv, ok := exp["passed"]; ok && string(pv) != "null" {
			var b bool
			if json.Unmarshal(pv, &b) == nil {
				e.Passed = &b
			}
		}
		if nv, ok := exp["note"]; ok && string(nv) != "null" {
			_ = json.Unmarshal(nv, &e.Note)
		}
		m.Expected = e
	}
	if v, ok := take("extra_json", "extraJson"); ok && string(v) != "null" {
		_ = json.Unmarshal(v, &m.ExtraJson)
	}
	m.ExtraJson = mergeExtraKeys(m.ExtraJson, raw, consumed)
	return m, nil
}

func optFloat(m map[string]json.RawMessage, keys ...string) *float64 {
	for _, k := range keys {
		if v, ok := m[k]; ok && string(v) != "null" {
			var f float64
			if json.Unmarshal(v, &f) == nil {
				return &f
			}
		}
	}
	return nil
}

func median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := slices.Clone(vals)
	slices.Sort(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2.0
}

func mergeExtraKeys(existing string, raw map[string]json.RawMessage, consumed map[string]bool) string {
	extra := map[string]json.RawMessage{}
	if strings.TrimSpace(existing) != "" {
		_ = json.Unmarshal([]byte(existing), &extra)
	}
	added := false
	for k, v := range raw {
		if consumed[k] {
			continue
		}
		extra[k] = v
		added = true
	}
	if !added {
		return existing
	}
	b, err := json.Marshal(extra)
	if err != nil {
		return existing
	}
	return string(b)
}
