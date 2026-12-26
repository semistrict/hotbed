package ci

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkflowExecuteJobCompositeCacheMaskingAndOverrides(t *testing.T) {
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, ".github", "actions", "greet"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, "go.sum"), []byte("v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, ".github", "actions", "greet", "action.yml"), []byte(`
name: Greet
inputs:
  who:
    default: world
outputs:
  msg:
    value: ${{ steps.say.outputs.msg }}
runs:
  using: composite
  steps:
    - id: say
      shell: bash
      run: echo "msg=hi-${{ inputs.who }}" >> "$GITHUB_OUTPUT"
`), 0o644)

	wfYAML := `
name: Hotbed CI Test
on: push
jobs:
  build:
    runs-on: ubuntu-latest
    outputs:
      greeting: ${{ steps.g.outputs.msg }}
      upstream: ${{ needs.prep.outputs.token }}
      hash: ${{ steps.h.outputs.val }}
    steps:
      - uses: actions/checkout@v4
      - id: g
        uses: ./.github/actions/greet
        with:
          who: ${{ matrix.target }}
      - id: h
        run: |
          echo "SECRET_TOKEN_XYZ"
          echo "::add-mask::DYN_MASK_123"
          echo "DYN_MASK_123 leaked?"
          echo "::warning file=go.sum,line=1::check hash"
          echo "val=${{ hashFiles('go.sum') }}" >> "$GITHUB_OUTPUT"
          echo "## Summary" >> "$GITHUB_STEP_SUMMARY"
      - name: Override Target
        run: exit 1
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-1",
		JobID:        "ci-1/build",
		JobKey:       "build",
		Attempt:      2,
		Repo:         "semistrict/hotbed",
		Ref:          "refs/heads/main",
		Event:        "push",
		WorkflowYAML: wfYAML,
		WorkDir:      tmp,
		Matrix:       map[string]any{"target": "hotbed"},
		Needs: map[string]NeedsContext{
			"prep": {Result: "success", Outputs: map[string]string{"token": "from-r2"}},
		},
		Secrets:       map[string]string{"TOK": "SECRET_TOKEN_XYZ"},
		StepOverrides: map[int]string{3: "echo overridden-ok"},
	}, &stdout, &stderr)

	if res.Conclusion != "success" {
		t.Fatalf("expected success, got %s (err=%s)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	if res.Outputs["greeting"] != "hi-hotbed" || res.Outputs["upstream"] != "from-r2" || len(res.Outputs["hash"]) != 64 {
		t.Fatalf("unexpected outputs: %#v", res.Outputs)
	}
	if strings.Contains(stdout.String(), "SECRET_TOKEN_XYZ") || strings.Contains(stdout.String(), "DYN_MASK_123") {
		t.Fatalf("secret leaked in stdout: %s", stdout.String())
	}
	if len(res.Annotations) != 1 || res.Annotations[0].Level != "warning" || res.Annotations[0].File != "go.sum" {
		t.Fatalf("unexpected annotations: %#v", res.Annotations)
	}
	if !strings.Contains(res.Summary, "## Summary") {
		t.Fatalf("missing step summary: %q", res.Summary)
	}
}

func makeTestGitRepo(t *testing.T) (repoDir, firstSHA, secondSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("config", "uploadpack.allowReachableSHA1InWant", "true")
	if err := os.WriteFile(filepath.Join(repoDir, "version.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "version.txt")
	run("commit", "-q", "-m", "first")
	firstSHA = run("rev-parse", "HEAD")
	run("tag", "v1.0.0")

	if err := os.WriteFile(filepath.Join(repoDir, "version.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "version.txt")
	run("commit", "-q", "-m", "second")
	secondSHA = run("rev-parse", "HEAD")
	return repoDir, firstSHA, secondSHA
}

// Regression test for board 16075: cloning an action pinned to a full commit
// SHA (including non-HEAD commits) must succeed alongside tags and branches,
// and a failed clone must not leave a partial cache directory behind.
func TestCloneActionRefCommitSHATagAndBranch(t *testing.T) {
	repoDir, firstSHA, secondSHA := makeTestGitRepo(t)
	url := "file://" + repoDir
	cacheDir := t.TempDir()

	cases := []struct {
		name    string
		ref     string
		wantVer string
	}{
		{name: "full-non-head-sha", ref: firstSHA, wantVer: "v1"},
		{name: "full-head-sha", ref: secondSHA, wantVer: "v2"},
		{name: "short-sha", ref: firstSHA[:12], wantVer: "v1"},
		{name: "tag", ref: "v1.0.0", wantVer: "v1"},
		{name: "branch", ref: "main", wantVer: "v2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(cacheDir, tc.name)
			if err := cloneActionRef(context.Background(), url, tc.ref, dest); err != nil {
				t.Fatalf("cloneActionRef(%s): %v", tc.ref, err)
			}
			got, err := os.ReadFile(filepath.Join(dest, "version.txt"))
			if err != nil {
				t.Fatalf("read version.txt: %v", err)
			}
			if strings.TrimSpace(string(got)) != tc.wantVer {
				t.Fatalf("version.txt = %q, want %q", strings.TrimSpace(string(got)), tc.wantVer)
			}
		})
	}

	// Failed clone must not poison dest or leave temp directories behind.
	badDest := filepath.Join(cacheDir, "bad-ref")
	if err := cloneActionRef(context.Background(), url, "no-such-branch-xyz", badDest); err == nil {
		t.Fatal("expected error for nonexistent ref")
	}
	if _, err := os.Stat(badDest); !os.IsNotExist(err) {
		t.Fatalf("failed clone left dest behind: err=%v", err)
	}
}

// Regression test for board 16077: a job skipped by its `if:` condition must
// exit 0 (not 1) and emit conclusion=skipped so the controller never marks it
// failed.
func TestRunExecMainSkippedJobExitsZero(t *testing.T) {
	repoDir, _, headSHA := makeTestGitRepo(t)
	wfYAML := `
name: Hunt
on: workflow_dispatch
jobs:
  cladefsd:
    runs-on: ubuntu-24.04
    if: github.event_name == 'schedule' || inputs.cladefsd
    steps:
      - run: exit 1
`
	spec := JobSpec{
		RunID:        "ci-hunt-1",
		JobID:        "ci-hunt-1/cladefsd",
		JobKey:       "cladefsd",
		Attempt:      1,
		Repo:         "cladefs",
		Ref:          "refs/heads/main",
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      repoDir,
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	specFile := filepath.Join(t.TempDir(), "spec.b64")
	if err := os.WriteFile(specFile, []byte(base64.StdEncoding.EncodeToString(rawSpec)), 0o600); err != nil {
		t.Fatal(err)
	}

	// Capture stdout from RunExecMain.
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := RunExecMain([]string{"--spec-file", specFile})
	_ = w.Close()
	os.Stdout = oldStdout

	var out bytes.Buffer
	_, _ = out.ReadFrom(r)
	_ = r.Close()

	if code != 0 {
		t.Fatalf("RunExecMain exit code = %d, want 0 for skipped job\nstdout:\n%s", code, out.String())
	}
	var env JobResult
	found := false
	for _, line := range strings.Split(out.String(), "\n") {
		if idx := strings.Index(line, ResultMarkerPrefix); idx >= 0 {
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line[idx+len(ResultMarkerPrefix):]))
			if err != nil {
				t.Fatalf("decode result marker: %v", err)
			}
			if err := json.Unmarshal(decoded, &env); err != nil {
				t.Fatalf("unmarshal result marker: %v", err)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("missing %s marker in stdout:\n%s", ResultMarkerPrefix, out.String())
	}
	if env.Conclusion != "skipped" {
		t.Fatalf("conclusion = %q, want skipped", env.Conclusion)
	}
	if env.SHA != headSHA {
		t.Fatalf("sha = %q, want %q", env.SHA, headSHA)
	}
}

// Regression test for board 16078 + clean runner checkout (#16076/#16079):
// actions/checkout clones from RepoURL into a fresh workdir, resolves HEAD SHA,
// populates GITHUB_SHA/github.sha, and reports SHA in JobResult.
func TestExecuteJobCleanCheckoutRecordsSHA(t *testing.T) {
	repoDir, _, headSHA := makeTestGitRepo(t)
	cleanWorkDir := filepath.Join(t.TempDir(), "cladefs")
	wfYAML := `
name: CI
on: workflow_dispatch
jobs:
  check:
    runs-on: ubuntu-24.04
    outputs:
      sha: ${{ steps.s.outputs.sha }}
      ver: ${{ steps.s.outputs.ver }}
    steps:
      - uses: actions/checkout@v4
      - id: s
        run: |
          echo "sha=$GITHUB_SHA" >> "$GITHUB_OUTPUT"
          echo "ver=$(cat version.txt)" >> "$GITHUB_OUTPUT"
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-clean-1",
		JobID:        "ci-clean-1/check",
		JobKey:       "check",
		Attempt:      1,
		Repo:         "cladefs",
		RepoURL:      "file://" + repoDir,
		Ref:          "refs/heads/main",
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      cleanWorkDir,
	}, &stdout, &stderr)

	if res.Conclusion != "success" {
		t.Fatalf("conclusion = %q (err=%q)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	if res.SHA != headSHA {
		t.Fatalf("res.SHA = %q, want %q", res.SHA, headSHA)
	}
	if res.Outputs["sha"] != headSHA {
		t.Fatalf("GITHUB_SHA output = %q, want %q", res.Outputs["sha"], headSHA)
	}
	if res.Outputs["ver"] != "v2" {
		t.Fatalf("version.txt output = %q, want v2", res.Outputs["ver"])
	}
}

// Regression test for board 16082 & post-action STATE propagation:
// RUNNER_TOOL_CACHE is populated and dual-entrypoint Node actions (like
// pnpm/action-setup) receive STATE_* saved during main when their post hook runs.
func TestNodeActionPostHookReceivesSavedStateAndToolCache(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed in test environment")
	}
	tmp := t.TempDir()
	actDir := filepath.Join(tmp, ".github", "actions", "dual")
	if err := os.MkdirAll(actDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(actDir, "action.yml"), []byte(`
name: Dual
runs:
  using: node20
  main: index.js
  post: index.js
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(actDir, "index.js"), []byte(`
const fs = require("fs");
if (!process.env.RUNNER_TOOL_CACHE) {
  console.error("missing RUNNER_TOOL_CACHE");
  process.exit(1);
}
if (process.env.STATE_isPost === "true") {
  fs.appendFileSync("phases.log", "post\n");
} else {
  fs.appendFileSync(process.env.GITHUB_STATE, "isPost=true\n");
  fs.appendFileSync("phases.log", "main\n");
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	wfYAML := `
name: NodePost
on: push
jobs:
  run:
    runs-on: ubuntu-24.04
    steps:
      - uses: ./.github/actions/dual
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-node-1",
		JobID:        "ci-node-1/run",
		JobKey:       "run",
		Attempt:      1,
		Repo:         "semistrict/hotbed",
		Ref:          "refs/heads/main",
		Event:        "push",
		WorkflowYAML: wfYAML,
		WorkDir:      tmp,
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("conclusion = %q (err=%q)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	got, err := os.ReadFile(filepath.Join(tmp, "phases.log"))
	if err != nil {
		t.Fatalf("read phases.log: %v", err)
	}
	if string(got) != "main\npost\n" {
		t.Fatalf("phases.log = %q, want %q", string(got), "main\npost\n")
	}
}

// Regression test for board 16084: actions/checkout with fetch-depth: 0 must
// fetch full commit history, all branches under refs/remotes/origin/*, and all
// tags so commands referencing origin/main or git history work identically to
// GitHub Actions.
func TestExecuteJobCheckoutFetchDepthZeroPopulatesOriginRefsAndTags(t *testing.T) {
	repoDir, firstSHA, secondSHA := makeTestGitRepo(t)
	// Create a second branch to verify all branches are fetched into origin/*.
	if out, err := runGit(context.Background(), repoDir, "branch", "feature", firstSHA); err != nil {
		t.Fatalf("git branch feature: %v\n%s", err, out)
	}

	cleanWorkDir := filepath.Join(t.TempDir(), "cladefs")
	wfYAML := `
name: HistoryCheck
on: workflow_dispatch
jobs:
  check:
    runs-on: ubuntu-24.04
    outputs:
      origin_main: ${{ steps.s.outputs.origin_main }}
      origin_feature: ${{ steps.s.outputs.origin_feature }}
      tag_sha: ${{ steps.s.outputs.tag_sha }}
      commit_count: ${{ steps.s.outputs.commit_count }}
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - id: s
        run: |
          echo "origin_main=$(git rev-parse origin/main)" >> "$GITHUB_OUTPUT"
          echo "origin_feature=$(git rev-parse origin/feature)" >> "$GITHUB_OUTPUT"
          echo "tag_sha=$(git rev-parse v1.0.0)" >> "$GITHUB_OUTPUT"
          echo "commit_count=$(git rev-list --count HEAD)" >> "$GITHUB_OUTPUT"
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-depth0-1",
		JobID:        "ci-depth0-1/check",
		JobKey:       "check",
		Attempt:      1,
		Repo:         "cladefs",
		RepoURL:      "file://" + repoDir,
		Ref:          "refs/heads/main",
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      cleanWorkDir,
	}, &stdout, &stderr)

	if res.Conclusion != "success" {
		t.Fatalf("conclusion = %q (err=%q)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	if res.Outputs["origin_main"] != secondSHA {
		t.Fatalf("origin/main = %q, want %q", res.Outputs["origin_main"], secondSHA)
	}
	if res.Outputs["origin_feature"] != firstSHA {
		t.Fatalf("origin/feature = %q, want %q", res.Outputs["origin_feature"], firstSHA)
	}
	if res.Outputs["tag_sha"] != firstSHA {
		t.Fatalf("v1.0.0 = %q, want %q", res.Outputs["tag_sha"], firstSHA)
	}
	if res.Outputs["commit_count"] != "2" {
		t.Fatalf("commit_count = %q, want 2", res.Outputs["commit_count"])
	}
}

// Regression test for board 16093: USER and LOGNAME must match the process UID
// (`id -un`) inside CI steps even when the parent environment has USER empty or
// mismatched, so `sudo chown "$USER"` and `sudo setfacl -m "u:$USER:rw"` work.
func TestExecuteJobSetsUserMatchingUID(t *testing.T) {
	t.Setenv("USER", "")
	t.Setenv("LOGNAME", "")
	tmp := t.TempDir()
	wfYAML := `
name: UserCheck
on: workflow_dispatch
jobs:
  check:
    runs-on: ubuntu-24.04
    outputs:
      env_user: ${{ steps.u.outputs.env_user }}
      env_logname: ${{ steps.u.outputs.env_logname }}
      id_user: ${{ steps.u.outputs.id_user }}
    steps:
      - id: u
        run: |
          echo "env_user=$USER" >> "$GITHUB_OUTPUT"
          echo "env_logname=$LOGNAME" >> "$GITHUB_OUTPUT"
          echo "id_user=$(id -un)" >> "$GITHUB_OUTPUT"
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-user-1",
		JobID:        "ci-user-1/check",
		JobKey:       "check",
		Attempt:      1,
		Repo:         "cladefs",
		Ref:          "refs/heads/main",
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      tmp,
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("conclusion = %q (err=%q)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	want := res.Outputs["id_user"]
	if want == "" {
		t.Fatal("id -un returned empty string")
	}
	if got := res.Outputs["env_user"]; got != want {
		t.Fatalf("USER = %q, want id -un %q", got, want)
	}
	if got := res.Outputs["env_logname"]; got != want {
		t.Fatalf("LOGNAME = %q, want id -un %q", got, want)
	}
}

// Regression test for board #16150: ExecuteJob must enforce each job's
// `timeout-minutes` (and default to 360m when omitted), cancelling running
// steps cleanly and reporting the timeout error rather than being killed by
// an unrelated 60m idle limit or running forever.
func TestExecuteJobEnforcesTimeoutMinutes(t *testing.T) {
	origUnit := jobTimeoutUnit
	jobTimeoutUnit = 50 * time.Millisecond
	t.Cleanup(func() { jobTimeoutUnit = origUnit })

	tmp := t.TempDir()
	wfYAML := `
name: TimeoutCheck
on: workflow_dispatch
jobs:
  slow:
    runs-on: ubuntu-24.04
    timeout-minutes: 2
    steps:
      - name: Sleep past timeout
        run: sleep 10
      - name: Never runs
        run: echo SHOULD_NOT_RUN
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-timeout-1",
		JobID:        "ci-timeout-1/slow",
		JobKey:       "slow",
		Attempt:      1,
		Repo:         "cladefs",
		Ref:          "refs/heads/main",
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      tmp,
	}, &stdout, &stderr)
	if res.Conclusion != "cancelled" {
		t.Fatalf("conclusion = %q (err=%q), want cancelled\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	if !strings.Contains(res.ErrorMsg, "timeout-minutes (2m)") {
		t.Fatalf("ErrorMsg = %q, want mention of timeout-minutes (2m)", res.ErrorMsg)
	}
	if strings.Contains(stdout.String(), "SHOULD_NOT_RUN") {
		t.Fatalf("subsequent step ran after job timeout:\n%s", stdout.String())
	}
}

// Regression test: after a job hits `timeout-minutes`, `if: always()` /
// `if: cancelled()` cleanup steps (such as actions/cache/save and
// actions/upload-artifact) must run with a fresh bounded post-cancel context
// and see `${{ job.status }} == "cancelled"`, rather than failing immediately
// with `context deadline exceeded` on the expired jobCtx.
func TestExecuteJobRunsAlwaysCleanupAndUploadsAfterTimeoutMinutes(t *testing.T) {
	origUnit := jobTimeoutUnit
	origPost := postCancelStepTimeout
	jobTimeoutUnit = 50 * time.Millisecond
	postCancelStepTimeout = 5 * time.Second
	t.Cleanup(func() {
		jobTimeoutUnit = origUnit
		postCancelStepTimeout = origPost
	})

	var uploadedCache, uploadedArtifact bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/ci-cache/"):
			_, _ = io.Copy(io.Discard, r.Body)
			uploadedCache = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/ci-artifacts/"):
			_, _ = io.Copy(io.Discard, r.Body)
			uploadedArtifact = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "corpus.bin"), []byte("fuzz-seed-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "report.txt"), []byte("crash-summary"), 0o644); err != nil {
		t.Fatal(err)
	}

	wfYAML := `
name: TimeoutCleanup
on: workflow_dispatch
jobs:
  fuzz:
    runs-on: ubuntu-24.04
    timeout-minutes: 2
    steps:
      - name: Slow fuzz step
        run: sleep 10
      - name: Normal step skipped
        run: echo SHOULD_NOT_RUN
      - name: Check job status
        if: always()
        run: echo "JOB_STATUS=${{ job.status }}"
      - name: Save corpus cache
        if: always()
        uses: actions/cache/save@v4
        with:
          path: corpus.bin
          key: fuzz-corpus-after-timeout
      - name: Upload report artifact
        if: always()
        uses: actions/upload-artifact@v4
        with:
          name: fuzz-report
          path: report.txt
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(t.Context(), JobSpec{
		RunID:           "ci-timeout-cleanup",
		JobID:           "ci-timeout-cleanup/fuzz",
		JobKey:          "fuzz",
		Attempt:         1,
		Repo:            "cladefs",
		Ref:             "refs/heads/main",
		Event:           "workflow_dispatch",
		WorkflowYAML:    wfYAML,
		WorkDir:         tmp,
		CacheBaseURL:    srv.URL + "/ci-cache/tok/scope",
		CacheToken:      "cache-secret",
		ArtifactBaseURL: srv.URL + "/ci-artifacts/tok/ci-timeout-cleanup",
		ArtifactToken:   "art-secret",
	}, &stdout, &stderr)

	if res.Conclusion != "cancelled" {
		t.Fatalf("conclusion = %q (err=%q), want cancelled\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	if !strings.Contains(res.ErrorMsg, "timeout-minutes (2m)") {
		t.Fatalf("ErrorMsg = %q, want mention of timeout-minutes (2m)", res.ErrorMsg)
	}
	if strings.Contains(stdout.String(), "SHOULD_NOT_RUN") {
		t.Fatalf("regular step ran after timeout:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "JOB_STATUS=cancelled") {
		t.Fatalf("expected if: always() step to see job.status=cancelled, got:\n%s", stdout.String())
	}
	if !uploadedCache {
		t.Fatalf("expected actions/cache/save (if: always()) to upload after timeout:\n%s", stdout.String())
	}
	if !uploadedArtifact {
		t.Fatalf("expected actions/upload-artifact (if: always()) to upload after timeout:\n%s", stdout.String())
	}
	if len(res.Steps) != 5 {
		t.Fatalf("len(res.Steps) = %d, want 5", len(res.Steps))
	}
	if res.Steps[1].Conclusion != "skipped" {
		t.Fatalf("step 1 conclusion = %q, want skipped", res.Steps[1].Conclusion)
	}
	for _, idx := range []int{2, 3, 4} {
		if res.Steps[idx].Conclusion != "success" {
			t.Fatalf("cleanup step %d (%s) conclusion = %q, want success\nstdout:\n%s", idx, res.Steps[idx].Name, res.Steps[idx].Conclusion, stdout.String())
		}
	}
}

// Regression test for CI step pipe hang: when a step spawns a background child
// (such as `vmstat 60 &`) that inherits stdout/stderr and outlives the step's
// shell, runCmd must return promptly once the step process exits rather than
// hanging until job timeout-minutes, while still letting intentional background
// daemons survive across steps.
func TestExecuteJobDoesNotHangWhenBackgroundChildHoldsStdout(t *testing.T) {
	origGrace := stepPipeDrainGrace
	stepPipeDrainGrace = 100 * time.Millisecond
	t.Cleanup(func() { stepPipeDrainGrace = origGrace })

	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "bg.pid")
	daemonPidFile := filepath.Join(tmp, "daemon.pid")
	t.Cleanup(func() {
		for _, pf := range []string{pidFile, daemonPidFile} {
			if data, err := os.ReadFile(pf); err == nil {
				var pid int
				if _, err := exec.Command("kill", "-9", strings.TrimSpace(string(data))).CombinedOutput(); err == nil {
					_ = pid
				}
			}
		}
	})

	wfYAML := `
name: OrphanPipeCheck
on: workflow_dispatch
jobs:
  check:
    runs-on: ubuntu-24.04
    steps:
      - name: Start intentional daemon
        run: |
          sleep 60 </dev/null >/dev/null 2>&1 &
          echo $! > "` + daemonPidFile + `"
          echo "daemon-started"
      - name: Spawn leaky background child and exit 0
        run: |
          echo "step2-before-bg"
          sleep 60 &
          echo $! > "` + pidFile + `"
          echo "step2-after-bg"
      - name: Verify next step runs and daemon survived
        run: |
          kill -0 "$(cat "` + daemonPidFile + `")"
          kill -0 "$(cat "` + pidFile + `")"
          kill "$(cat "` + daemonPidFile + `")"
          kill "$(cat "` + pidFile + `")" 2>/dev/null || true
          echo "step3-ok"
      - name: Spawn leaky background child and exit 1
        run: |
          sleep 60 &
          echo $! > "` + pidFile + `"
          echo "step4-failing"
          exit 7
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-orphan-1",
		JobID:        "ci-orphan-1/check",
		JobKey:       "check",
		Attempt:      1,
		Repo:         "cladefs",
		Ref:          "refs/heads/main",
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      tmp,
	}, &stdout, &stderr)
	// Verify ExecuteJob returned while step 4's leaked background child was
	// still alive (holding stdout/stderr open), instead of asserting against a
	// wall-clock duration that flakes under heavy host load (#20259).
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read leaked child pid file: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	leakedPID := strings.TrimSpace(string(pidBytes))
	if out, err := exec.Command("kill", "-0", leakedPID).CombinedOutput(); err != nil {
		t.Fatalf("ExecuteJob did not return before leaked background child (pid %s) exited: %v (%s)\nstdout:\n%s\nstderr:\n%s",
			leakedPID, err, strings.TrimSpace(string(out)), stdout.String(), stderr.String())
	}
	if res.Conclusion != "failure" {
		t.Fatalf("conclusion = %q, want failure (from step 4 exit 7)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, stdout.String(), stderr.String())
	}
	for _, want := range []string{"daemon-started", "step2-before-bg", "step2-after-bg", "step3-ok", "step4-failing"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout missing %q:\n%s", want, stdout.String())
		}
	}
	if len(res.Steps) != 4 || res.Steps[2].Conclusion != "success" || res.Steps[3].ExitCode != 7 {
		t.Fatalf("unexpected step results: %+v", res.Steps)
	}
}

func TestGitEnvDefaultsAndOverrides(t *testing.T) {
	got := gitEnv([]string{"PATH=/usr/bin"})
	have := map[string]bool{}
	for _, kv := range got {
		have[kv] = true
	}
	for _, want := range []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_HTTP_LOW_SPEED_LIMIT=1000",
		"GIT_HTTP_LOW_SPEED_TIME=120",
	} {
		if !have[want] {
			t.Fatalf("gitEnv missing %q: %v", want, got)
		}
	}

	overridden := gitEnv([]string{"GIT_HTTP_LOW_SPEED_LIMIT=500", "GIT_HTTP_LOW_SPEED_TIME=30"})
	for _, kv := range overridden {
		if kv == "GIT_HTTP_LOW_SPEED_LIMIT=1000" || kv == "GIT_HTTP_LOW_SPEED_TIME=120" {
			t.Fatalf("gitEnv clobbered caller override: %v", overridden)
		}
	}
}

func TestRetryGitOp(t *testing.T) {
	attempts := 0
	retries := 0
	err := retryGitOp(context.Background(), []time.Duration{time.Millisecond, time.Millisecond}, func(int, error) {
		retries++
	}, func() error {
		attempts++
		if attempts < 3 {
			return errors.New("transient network reset")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retryGitOp failed after transient errors: %v", err)
	}
	if attempts != 3 || retries != 2 {
		t.Fatalf("attempts=%d retries=%d, want 3 and 2", attempts, retries)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelledAttempts := 0
	if err := retryGitOp(ctx, []time.Duration{time.Second}, nil, func() error {
		cancelledAttempts++
		return errors.New("aborted")
	}); err == nil {
		t.Fatal("expected error when ctx already cancelled")
	}
	if cancelledAttempts != 1 {
		t.Fatalf("cancelledAttempts = %d, want 1 (no retry after ctx cancel)", cancelledAttempts)
	}

	// Permanent git fetch errors (e.g. force-pushed/missing commit SHA) must
	// fail on attempt 1 without redundant retries or backoff sleeps.
	for _, msg := range []string{
		"git fetch origin (abc): exit status 128 (fatal: remote error: upload-pack: not our ref abc)",
		"git fetch origin (abc): exit status 128 (fatal: couldn't find remote ref refs/heads/gone)",
		"git fetch origin (abc): exit status 128 (error: Server does not allow request for unadvertised object abc)",
		"git fetch origin (abc): exit status 128 (remote: Repository not found.)",
	} {
		permAttempts := 0
		permRetries := 0
		perr := retryGitOp(context.Background(), []time.Duration{time.Second, time.Second}, func(int, error) {
			permRetries++
		}, func() error {
			permAttempts++
			return errors.New(msg)
		})
		if perr == nil || permAttempts != 1 || permRetries != 0 {
			t.Fatalf("permanent error %q: err=%v attempts=%d retries=%d, want 1 attempt and 0 retries", msg, perr, permAttempts, permRetries)
		}
	}
}

func TestCheckoutFetchAndSwitchIncludesGitStderrOnMissingSHA(t *testing.T) {
	ctx := t.Context()
	origin := filepath.Join(t.TempDir(), "origin.git")
	if out, err := runGit(ctx, "", "init", "--bare", "-q", "-b", "main", origin); err != nil {
		t.Fatalf("git init bare: %v (%s)", err, out)
	}
	seed := t.TempDir()
	if out, err := runGit(ctx, "", "clone", "-q", origin, seed); err != nil {
		t.Fatalf("git clone seed: %v (%s)", err, out)
	}
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"config", "user.name", "test"},
		{"config", "user.email", "test@example.com"},
		{"add", "."},
		{"commit", "-q", "-m", "init"},
		{"push", "-q", "origin", "main"},
	} {
		if out, err := runGit(ctx, seed, args...); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}

	checkoutDir := t.TempDir()
	if out, err := runGit(ctx, "", "clone", "-q", origin, checkoutDir); err != nil {
		t.Fatalf("git clone checkout: %v (%s)", err, out)
	}
	missingSHA := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	err := checkoutFetchAndSwitch(ctx, checkoutDir, origin, missingSHA, "", "", "0")
	if err == nil {
		t.Fatal("expected error fetching missing SHA")
	}
	if !strings.Contains(err.Error(), missingSHA) || !isPermanentGitError(err) {
		t.Fatalf("err = %q, want git stderr detailing permanent ref failure", err)
	}
}

func TestCloneActionRetriesTransientFailure(t *testing.T) {
	var logBuf bytes.Buffer
	attempts := 0
	actionDir := t.TempDir()
	jr := &jobRunner{
		actionDir:     actionDir,
		stdout:        &logBuf,
		stderr:        &logBuf,
		retryBackoffs: []time.Duration{time.Millisecond, time.Millisecond},
		cloneActionRef: func(_ context.Context, url, ref, dest string) error {
			attempts++
			if url != "https://github.com/actions/setup-node.git" || ref != "v4" {
				t.Fatalf("unexpected clone target: url=%q ref=%q", url, ref)
			}
			if attempts == 1 {
				return errors.New("exit status 128 (fatal: unable to access 'https://github.com/actions/setup-node.git/': Failed to connect to github.com port 443 after 23 ms: Couldn't connect to server)")
			}
			return os.MkdirAll(filepath.Join(dest, "sub"), 0o755)
		},
	}

	dir, err := jr.cloneAction(context.Background(), "actions/setup-node/sub@v4")
	if err != nil {
		t.Fatalf("cloneAction failed after transient error: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	wantDir := filepath.Join(actionDir, sanitizeKey("actions-setup-node-v4"), "sub")
	if dir != wantDir {
		t.Fatalf("dir = %q, want %q", dir, wantDir)
	}
	if !strings.Contains(logBuf.String(), "clone action actions/setup-node/sub@v4 failed (attempt 1/3)") {
		t.Fatalf("expected retry log line, got %q", logBuf.String())
	}

	// Second call reuses the cached directory without cloning again.
	if _, err := jr.cloneAction(context.Background(), "actions/setup-node@v4"); err != nil {
		t.Fatalf("cached cloneAction: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("cached lookup triggered extra clone: attempts = %d, want 2", attempts)
	}
}

func TestExecuteJobWithGitBundleURL(t *testing.T) {
	originDir, baseSHA, _ := makeTestGitRepo(t)
	// Clone at baseSHA into the simulated CI job workdir (as a pre-warmed base image would have).
	workDir := filepath.Join(t.TempDir(), "work")
	if out, err := exec.Command("git", "clone", "-q", originDir, workDir).CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", workDir, "checkout", "-q", baseSHA).CombinedOutput(); err != nil {
		t.Fatalf("git checkout base: %v\n%s", err, out)
	}

	// Create a new unpushed commit in a separate local checkout and bundle it against baseSHA.
	localDir := filepath.Join(t.TempDir(), "local")
	if out, err := exec.Command("git", "clone", "-q", originDir, localDir).CombinedOutput(); err != nil {
		t.Fatalf("git clone local: %v\n%s", err, out)
	}
	runLocal := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", localDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runLocal("checkout", "-q", "-b", "feat/unpushed", baseSHA)
	if err := os.WriteFile(filepath.Join(localDir, "pre_pr.txt"), []byte("from-bundle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runLocal("add", "pre_pr.txt")
	runLocal("commit", "-q", "-m", "unpushed pre-PR change")
	unpushedSHA := runLocal("rev-parse", "HEAD")

	bundlePath := filepath.Join(t.TempDir(), "commit.bundle")
	runLocal("bundle", "create", bundlePath, "HEAD", "^"+baseSHA)
	bundleBytes, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatalf("read bundle: %v", err)
	}

	const wantToken = "ci-art-test-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(bundleBytes)
	}))
	defer srv.Close()

	wfYAML := `
name: Bundle Test
on: workflow_dispatch
jobs:
  verify:
    runs-on: ubuntu-24.04
    outputs:
      head: ${{ steps.check.outputs.head }}
      content: ${{ steps.check.outputs.content }}
    steps:
      - uses: actions/checkout@v4
      - id: check
        run: |
          echo "head=$(git rev-parse HEAD)" >> "$GITHUB_OUTPUT"
          echo "content=$(cat pre_pr.txt)" >> "$GITHUB_OUTPUT"
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:         "ci-bundle-1",
		JobID:         "ci-bundle-1/verify",
		JobKey:        "verify",
		Attempt:       1,
		Repo:          "acme/localci",
		Ref:           "refs/heads/feat/unpushed",
		SHA:           unpushedSHA,
		GitBundleURL:  srv.URL + "/__git_bundle__",
		ArtifactToken: wantToken,
		Event:         "workflow_dispatch",
		WorkflowYAML:  wfYAML,
		WorkDir:       workDir,
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("ExecuteJob with bundle failed: conclusion=%s err=%s\nstdout:\n%s\nstderr:\n%s",
			res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	if res.Outputs["head"] != unpushedSHA {
		t.Fatalf("checked-out HEAD = %q, want %q", res.Outputs["head"], unpushedSHA)
	}
	if res.Outputs["content"] != "from-bundle" {
		t.Fatalf("pre_pr.txt content = %q, want from-bundle", res.Outputs["content"])
	}

	// Tampered/mismatched target SHA must fail hard!
	stdout.Reset()
	stderr.Reset()
	badRes := ExecuteJob(context.Background(), JobSpec{
		RunID:         "ci-bundle-2",
		JobID:         "ci-bundle-2/verify",
		JobKey:        "verify",
		Attempt:       1,
		Repo:          "acme/localci",
		Ref:           "refs/heads/feat/unpushed",
		SHA:           "0000000000000000000000000000000000000000",
		GitBundleURL:  srv.URL + "/__git_bundle__",
		ArtifactToken: wantToken,
		Event:         "workflow_dispatch",
		WorkflowYAML:  wfYAML,
		WorkDir:       workDir,
	}, &stdout, &stderr)
	if badRes.Conclusion == "success" {
		t.Fatalf("expected SHA mismatch to fail, but got success")
	}
}

func TestParseWorkflowBoolAndIntExpressions(t *testing.T) {
	wfYAML := `
name: CI
on: [push, pull_request]
concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
jobs:
  test:
    runs-on: ubuntu-latest
    continue-on-error: ${{ matrix.experimental }}
    timeout-minutes: ${{ matrix.timeout }}
    strategy:
      fail-fast: ${{ github.event_name != 'schedule' }}
      max-parallel: ${{ matrix.parallel }}
      matrix:
        experimental: [false, true]
    steps:
      - name: allow failure expr
        continue-on-error: ${{ github.event_name == 'pull_request' }}
        timeout-minutes: ${{ matrix.step_timeout }}
        run: echo ok
`
	wf, err := ParseWorkflow([]byte(wfYAML))
	if err != nil {
		t.Fatalf("ParseWorkflow with expression bool/int fields failed: %v", err)
	}
	if wf.Concurrency == nil {
		t.Fatal("Concurrency is nil")
	}
	if wf.Concurrency.CancelInProgress.Expr != "${{ github.event_name == 'pull_request' }}" {
		t.Fatalf("CancelInProgress.Expr = %q", wf.Concurrency.CancelInProgress.Expr)
	}
	prCtx := &EvalContext{Data: map[string]any{
		"github": map[string]any{"event_name": "pull_request"},
		"matrix": map[string]any{"experimental": true, "timeout": "45", "parallel": "4", "step_timeout": "10"},
	}}
	pushCtx := &EvalContext{Data: map[string]any{
		"github": map[string]any{"event_name": "push"},
		"matrix": map[string]any{"experimental": false, "timeout": "15", "parallel": "2", "step_timeout": "5"},
	}}
	if !wf.Concurrency.CancelInProgress.Eval(prCtx, false) {
		t.Error("CancelInProgress.Eval(pull_request) = false, want true")
	}
	if wf.Concurrency.CancelInProgress.Eval(pushCtx, true) {
		t.Error("CancelInProgress.Eval(push) = true, want false")
	}
	job := wf.Jobs["test"]
	if !job.ContinueOnError.Eval(prCtx, false) || job.ContinueOnError.Eval(pushCtx, true) {
		t.Error("job.ContinueOnError.Eval mismatch")
	}
	if got := job.TimeoutMinutes.Eval(prCtx); got != 45 {
		t.Errorf("job.TimeoutMinutes.Eval = %d, want 45", got)
	}
	if got := job.Strategy.MaxParallel.Eval(prCtx); got != 4 {
		t.Errorf("job.Strategy.MaxParallel.Eval = %d, want 4", got)
	}
	if !job.Strategy.FailFast.Eval(prCtx, false) {
		t.Error("job.Strategy.FailFast.Eval(pull_request) = false, want true")
	}
	if !job.Steps[0].ContinueOnError.Eval(prCtx, false) || job.Steps[0].ContinueOnError.Eval(pushCtx, true) {
		t.Error("step.ContinueOnError.Eval mismatch")
	}
	if got := job.Steps[0].TimeoutMinutes.Eval(prCtx); got != 10 {
		t.Errorf("step.TimeoutMinutes.Eval = %d, want 10", got)
	}

	// Non-expression garbage strings must still fail to parse.
	badYAML := `
name: Bad
on: push
concurrency:
  group: ci
  cancel-in-progress: not-a-bool
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo ok
`
	if _, err := ParseWorkflow([]byte(badYAML)); err == nil {
		t.Fatal("expected invalid non-expression bool string to fail ParseWorkflow")
	}
}

func TestRunJobPopulatesGitHubPullRequestEventContext(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	wfYAML := `
name: CI
on: [pull_request]
jobs:
  changes:
    runs-on: ubuntu-24.04
    outputs:
      base_sha: ${{ steps.check.outputs.base_sha }}
      head_sha: ${{ steps.check.outputs.head_sha }}
      base_ref: ${{ steps.check.outputs.base_ref }}
      head_ref: ${{ steps.check.outputs.head_ref }}
      event_file_ok: ${{ steps.check.outputs.event_file_ok }}
    steps:
      - id: check
        env:
          BASE: ${{ github.event.pull_request.base.sha }}
          HEAD: ${{ github.event.pull_request.head.sha }}
          BASE_REF: ${{ github.base_ref }}
          HEAD_REF: ${{ github.head_ref }}
        run: |
          echo "base_sha=$BASE" >> "$GITHUB_OUTPUT"
          echo "head_sha=$HEAD" >> "$GITHUB_OUTPUT"
          echo "base_ref=$BASE_REF" >> "$GITHUB_OUTPUT"
          echo "head_ref=$HEAD_REF" >> "$GITHUB_OUTPUT"
          test -s "$GITHUB_EVENT_PATH" && echo "event_file_ok=true" >> "$GITHUB_OUTPUT"
`
	var outBuf bytes.Buffer
	res := ExecuteJob(t.Context(), JobSpec{
		RunID:        "ci-pr-event-test",
		JobID:        "ci-pr-event-test/changes",
		JobKey:       "changes",
		Attempt:      1,
		Repo:         "cladefs",
		GitHubRepo:   "semistrict/cladefs",
		Ref:          "refs/pull/52/head",
		SHA:          "5892f9d3e086975023ac243bf9af8b1d5868f7af",
		Event:        "pull_request",
		Actor:        "semistrict",
		WorkflowYAML: wfYAML,
		WorkDir:      workDir,
		ExtraEnv: map[string]string{
			"GITHUB_BASE_REF":  "main",
			"GITHUB_BASE_SHA":  "1111111111111111111111111111111111111111",
			"GITHUB_HEAD_REF":  "feature/tla-fix",
			"GITHUB_HEAD_SHA":  "5892f9d3e086975023ac243bf9af8b1d5868f7af",
			"GITHUB_PR_NUMBER": "52",
		},
	}, &outBuf, &outBuf)
	if res.Conclusion != "success" {
		t.Fatalf("Conclusion = %q, err = %q, output:\n%s", res.Conclusion, res.ErrorMsg, outBuf.String())
	}
	if res.Outputs["base_sha"] != "1111111111111111111111111111111111111111" {
		t.Errorf("base_sha = %q", res.Outputs["base_sha"])
	}
	if res.Outputs["head_sha"] != "5892f9d3e086975023ac243bf9af8b1d5868f7af" {
		t.Errorf("head_sha = %q", res.Outputs["head_sha"])
	}
	if res.Outputs["base_ref"] != "main" {
		t.Errorf("base_ref = %q", res.Outputs["base_ref"])
	}
	if res.Outputs["head_ref"] != "feature/tla-fix" {
		t.Errorf("head_ref = %q", res.Outputs["head_ref"])
	}
	if res.Outputs["event_file_ok"] != "true" {
		t.Errorf("event_file_ok = %q", res.Outputs["event_file_ok"])
	}
}

func TestExecuteJobGitHubToken(t *testing.T) {
	workDir := t.TempDir()
	wfYAML := `name: CI
jobs:
  check:
    runs-on: ubuntu-latest
    env:
      GH_TOKEN: ${{ github.token }}
      SECRET_TOK: ${{ secrets.GITHUB_TOKEN }}
    steps:
      - name: Verify token and masking
        run: |
          if [ "$GH_TOKEN" != "$SECRET_TOK" ]; then
            echo "mismatch between github.token and secrets.GITHUB_TOKEN" >&2
            exit 1
          fi
          printf '%s' "$GH_TOKEN" | wc -c | tr -d ' ' > token_len.txt
          echo "leaked=$GH_TOKEN"
          echo "expr_leaked=${{ github.token }}"
`
	const tok = "ghs_test_github_token_1234567890"
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(t.Context(), JobSpec{
		RunID:        "ci-gh-tok",
		JobID:        "ci-gh-tok/check",
		JobKey:       "check",
		Attempt:      1,
		Repo:         "cladefs",
		GitHubRepo:   "semistrict/cladefs",
		Ref:          "refs/pull/76/head",
		Event:        "pull_request",
		WorkflowYAML: wfYAML,
		WorkDir:      workDir,
		Secrets:      map[string]string{"GITHUB_TOKEN": tok},
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("Conclusion = %q, err = %q\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	gotLen, err := os.ReadFile(filepath.Join(workDir, "token_len.txt"))
	if err != nil {
		t.Fatalf("read token_len.txt: %v", err)
	}
	if strings.TrimSpace(string(gotLen)) != "32" {
		t.Fatalf("GH_TOKEN length = %q, want 32", strings.TrimSpace(string(gotLen)))
	}
	if strings.Contains(stdout.String(), tok) || strings.Contains(stderr.String(), tok) {
		t.Fatalf("github.token leaked in output:\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "leaked=***") || !strings.Contains(stdout.String(), "expr_leaked=***") {
		t.Fatalf("expected masked token in stdout, got:\n%s", stdout.String())
	}
}

// Regression test for board #17263: pull_request default actions/checkout must
// merge PR head into github.event.pull_request.base.sha (matching GitHub
// Actions' refs/pull/<N>/merge) rather than checking out unmerged PR head,
// while honoring explicit with.ref overrides and failing hard on conflicts.
func TestCheckoutPullRequestMergesIntoBaseSHA(t *testing.T) {
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	remote := t.TempDir()
	run(remote, "init", "--bare", "--initial-branch=main")

	seed := t.TempDir()
	run(seed, "init", "--initial-branch=main")
	run(seed, "remote", "add", "origin", remote)
	if err := os.WriteFile(filepath.Join(seed, "vendor.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "app.txt"), []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", ".")
	run(seed, "commit", "-m", "initial")
	baseAnchor := run(seed, "rev-parse", "HEAD")

	// PR branch from baseAnchor: touches only app.txt (never vendor.txt).
	run(seed, "checkout", "-b", "pr-78", baseAnchor)
	if err := os.WriteFile(filepath.Join(seed, "app.txt"), []byte("a2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "app.txt")
	run(seed, "commit", "-m", "pr change")
	headSHA := run(seed, "rev-parse", "HEAD")

	// Conflicting PR branch from baseAnchor: edits vendor.txt to v-pr.
	run(seed, "checkout", "-b", "pr-conflict", baseAnchor)
	if err := os.WriteFile(filepath.Join(seed, "vendor.txt"), []byte("v-pr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "vendor.txt")
	run(seed, "commit", "-m", "conflicting pr change")
	conflictHeadSHA := run(seed, "rev-parse", "HEAD")

	// Meanwhile main advances vendor.txt from v1 to v2.
	run(seed, "checkout", "main")
	if err := os.WriteFile(filepath.Join(seed, "vendor.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "vendor.txt")
	run(seed, "commit", "-m", "advance vendor to v2")
	baseSHA := run(seed, "rev-parse", "HEAD")

	run(seed, "push", "origin", "main")
	run(seed, "push", "origin", headSHA+":refs/pull/78/head")
	run(seed, "push", "origin", conflictHeadSHA+":refs/pull/79/head")

	wfYAML := `
name: CI
on: [pull_request]
jobs:
  check:
    runs-on: ubuntu-latest
    outputs:
      vendor: ${{ steps.inspect.outputs.vendor }}
      app: ${{ steps.inspect.outputs.app }}
      vendor_diff: ${{ steps.inspect.outputs.vendor_diff }}
      app_diff: ${{ steps.inspect.outputs.app_diff }}
      head_eq_github_sha: ${{ steps.inspect.outputs.head_eq_github_sha }}
      pr_head_sha: ${{ steps.inspect.outputs.pr_head_sha }}
      pr_base_sha: ${{ steps.inspect.outputs.pr_base_sha }}
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - id: inspect
        run: |
          BASE="${{ github.event.pull_request.base.sha }}"
          HEAD_NOW="$(git rev-parse HEAD)"
          echo "vendor=$(cat vendor.txt)" >> "$GITHUB_OUTPUT"
          echo "app=$(cat app.txt)" >> "$GITHUB_OUTPUT"
          echo "vendor_diff=$(git diff --name-only "$BASE..HEAD" -- vendor.txt)" >> "$GITHUB_OUTPUT"
          echo "app_diff=$(git diff --name-only "$BASE..HEAD" -- app.txt)" >> "$GITHUB_OUTPUT"
          if [ "$HEAD_NOW" = "${{ github.sha }}" ]; then
            echo "head_eq_github_sha=true" >> "$GITHUB_OUTPUT"
          else
            echo "head_eq_github_sha=false" >> "$GITHUB_OUTPUT"
          fi
          echo "pr_head_sha=${{ github.event.pull_request.head.sha }}" >> "$GITHUB_OUTPUT"
          echo "pr_base_sha=${{ github.event.pull_request.base.sha }}" >> "$GITHUB_OUTPUT"
`

	// 1. Default pull_request checkout merges headSHA into baseSHA.
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(t.Context(), JobSpec{
		RunID:        "ci-pr-merge",
		JobID:        "ci-pr-merge/check",
		JobKey:       "check",
		Attempt:      1,
		Repo:         "cladefs",
		RepoURL:      remote,
		Ref:          "refs/pull/78/merge",
		SHA:          headSHA,
		Event:        "pull_request",
		WorkflowYAML: wfYAML,
		WorkDir:      t.TempDir(),
		ExtraEnv: map[string]string{
			"GITHUB_BASE_SHA":  baseSHA,
			"GITHUB_HEAD_SHA":  headSHA,
			"GITHUB_PR_NUMBER": "78",
		},
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("PR merge checkout failed: %q err=%q\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	if res.Outputs["vendor"] != "v2" {
		t.Errorf("vendor.txt = %q, want v2 (base branch update preserved)", res.Outputs["vendor"])
	}
	if res.Outputs["app"] != "a2" {
		t.Errorf("app.txt = %q, want a2 (PR change preserved)", res.Outputs["app"])
	}
	if res.Outputs["vendor_diff"] != "" {
		t.Errorf("vendor_diff = %q, want empty (PR did not touch vendor.txt)", res.Outputs["vendor_diff"])
	}
	if res.Outputs["app_diff"] != "app.txt" {
		t.Errorf("app_diff = %q, want app.txt", res.Outputs["app_diff"])
	}
	if res.Outputs["head_eq_github_sha"] != "true" {
		t.Errorf("head_eq_github_sha = %q, want true", res.Outputs["head_eq_github_sha"])
	}
	if res.Outputs["pr_head_sha"] != headSHA {
		t.Errorf("pr_head_sha = %q, want %q", res.Outputs["pr_head_sha"], headSHA)
	}
	if res.Outputs["pr_base_sha"] != baseSHA {
		t.Errorf("pr_base_sha = %q, want %q", res.Outputs["pr_base_sha"], baseSHA)
	}

	// 2. Explicit with.ref override checks out unmerged headSHA.
	overrideYAML := `
name: CI
on: [pull_request]
jobs:
  check:
    runs-on: ubuntu-latest
    outputs:
      vendor: ${{ steps.inspect.outputs.vendor }}
    steps:
      - uses: actions/checkout@v4
        with:
          ref: ${{ github.event.pull_request.head.sha }}
      - id: inspect
        run: echo "vendor=$(cat vendor.txt)" >> "$GITHUB_OUTPUT"
`
	stdout.Reset()
	stderr.Reset()
	resOverride := ExecuteJob(t.Context(), JobSpec{
		RunID:        "ci-pr-override",
		JobID:        "ci-pr-override/check",
		JobKey:       "check",
		Attempt:      1,
		Repo:         "cladefs",
		RepoURL:      remote,
		Ref:          "refs/pull/78/merge",
		SHA:          headSHA,
		Event:        "pull_request",
		WorkflowYAML: overrideYAML,
		WorkDir:      t.TempDir(),
		ExtraEnv: map[string]string{
			"GITHUB_BASE_SHA":  baseSHA,
			"GITHUB_HEAD_SHA":  headSHA,
			"GITHUB_PR_NUMBER": "78",
		},
	}, &stdout, &stderr)
	if resOverride.Conclusion != "success" {
		t.Fatalf("explicit ref override failed: %q err=%q\nstdout:\n%s", resOverride.Conclusion, resOverride.ErrorMsg, stdout.String())
	}
	if resOverride.Outputs["vendor"] != "v1" {
		t.Errorf("explicit ref override vendor.txt = %q, want v1", resOverride.Outputs["vendor"])
	}

	// 3. Merge conflict fails hard rather than silently checking out unmerged head.
	stdout.Reset()
	stderr.Reset()
	resConflict := ExecuteJob(t.Context(), JobSpec{
		RunID:        "ci-pr-conflict",
		JobID:        "ci-pr-conflict/check",
		JobKey:       "check",
		Attempt:      1,
		Repo:         "cladefs",
		RepoURL:      remote,
		Ref:          "refs/pull/79/merge",
		SHA:          conflictHeadSHA,
		Event:        "pull_request",
		WorkflowYAML: wfYAML,
		WorkDir:      t.TempDir(),
		ExtraEnv: map[string]string{
			"GITHUB_BASE_SHA":  baseSHA,
			"GITHUB_HEAD_SHA":  conflictHeadSHA,
			"GITHUB_PR_NUMBER": "79",
		},
	}, &stdout, &stderr)
	if resConflict.Conclusion != "failure" {
		t.Fatalf("merge conflict conclusion = %q, want failure", resConflict.Conclusion)
	}
	combined := resConflict.ErrorMsg + "\n" + stdout.String() + "\n" + stderr.String()
	if !strings.Contains(combined, "git merge pull request head") {
		t.Errorf("merge conflict output missing merge failure message:\n%s", combined)
	}
}

func TestSeedToolCacheFromPath(t *testing.T) {
	toolCacheDir := t.TempDir()
	seedToolCacheFromPath(t.Context(), toolCacheDir)

	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	out, err := exec.Command(goBin, "env", "GOVERSION", "GOROOT").Output()
	if err != nil {
		t.Fatalf("go env: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	ver := strings.TrimPrefix(strings.TrimSpace(lines[0]), "go")
	if strings.Count(ver, ".") == 1 {
		ver += ".0"
	}
	goroot := strings.TrimSpace(lines[1])
	arch := strings.ToLower(runnerArch())

	linkPath := filepath.Join(toolCacheDir, "go", ver, arch)
	target, err := os.Readlink(linkPath)
	if err != nil {
		t.Fatalf("expected seeded go symlink at %s: %v", linkPath, err)
	}
	if target != goroot {
		t.Errorf("go symlink target = %q, want %q", target, goroot)
	}
	if _, err := os.Stat(filepath.Join(toolCacheDir, "go", ver, arch+".complete")); err != nil {
		t.Errorf("expected .complete marker for seeded go: %v", err)
	}

	// Two-part version normalization and non-clobber check.
	fakeTarget := t.TempDir()
	seedToolCacheEntry(toolCacheDir, "custom", "1.27", arch, fakeTarget)
	got, err := os.Readlink(filepath.Join(toolCacheDir, "custom", "1.27.0", arch))
	if err != nil || got != fakeTarget {
		t.Fatalf("normalized entry = %q (err=%v), want %q", got, err, fakeTarget)
	}
	otherTarget := t.TempDir()
	seedToolCacheEntry(toolCacheDir, "custom", "1.27", arch, otherTarget)
	gotAfter, _ := os.Readlink(filepath.Join(toolCacheDir, "custom", "1.27.0", arch))
	if gotAfter != fakeTarget {
		t.Errorf("existing entry was clobbered: got %q, want %q", gotAfter, fakeTarget)
	}
}

func TestSeedVersionedNode(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	opt := filepath.Join(root, "opt")
	if err := os.MkdirAll(opt, 0755); err != nil {
		t.Fatal(err)
	}
	for _, major := range []string{"24", "26"} {
		prefix := filepath.Join(root, "Cellar", "node@"+major, major+".1.2")
		if err := os.MkdirAll(filepath.Join(prefix, "bin"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prefix, "bin", "node"), []byte("#!/bin/sh\necho v"+major+".1.2\n"), 0755); err != nil {
			t.Fatal(err)
		}
		if major == "26" {
			t.Setenv("PATH", filepath.Join(prefix, "bin"))
		}
		if err := os.Symlink(prefix, filepath.Join(opt, "node@"+major)); err != nil {
			t.Fatal(err)
		}
	}
	seedToolCacheNode(t.Context(), cache, "arm64", opt)
	for _, major := range []string{"24", "26"} {
		link := filepath.Join(cache, "node", major+".1.2", "arm64")
		if _, err := os.Stat(link + ".complete"); err != nil {
			t.Fatal(err)
		}
		if got, err := os.Readlink(link); err != nil || got != filepath.Join(root, "Cellar", "node@"+major, major+".1.2") {
			t.Fatalf("node %s: %q %v", major, got, err)
		}
	}
}

func TestWorkflowDispatchInputsInExecuteJob(t *testing.T) {
	wfYAML := `
name: Hunt
on:
  schedule:
    - cron: '0 3 * * *'
  workflow_dispatch:
    inputs:
      cladefsd:
        description: run cladefsd hunt
        type: boolean
        default: true
      fuzz:
        type: boolean
        default: false
      omitted_bool:
        type: boolean
      retries:
        type: number
        default: 5
      scale:
        type: string
        default: ''
      mode:
        type: choice
        options: [fast, slow]
        default: fast
jobs:
  check:
    runs-on: ubuntu-latest
    outputs:
      cladefsd_ran: ${{ steps.flag.outputs.ran }}
      fuzz_ran: ${{ steps.fuzz.outputs.ran }}
      summary: ${{ steps.summary.outputs.val }}
      event_inputs: ${{ steps.summary.outputs.ev }}
    steps:
      - id: flag
        if: github.event_name == 'schedule' || inputs.cladefsd
        run: echo "ran=yes" >> "$GITHUB_OUTPUT"
      - id: fuzz
        if: inputs.fuzz
        run: echo "ran=yes" >> "$GITHUB_OUTPUT"
      - id: summary
        env:
          IN_CLADEFSD: ${{ inputs.cladefsd }}
          IN_OMITTED_BOOL: ${{ inputs.omitted_bool }}
          IN_RETRIES: ${{ inputs.retries }}
          IN_SCALE: ${{ inputs.scale }}
          IN_MODE: ${{ inputs.mode }}
          EV_CLADEFSD: ${{ github.event.inputs.cladefsd }}
          EV_MODE: ${{ github.event.inputs.mode }}
        run: |
          echo "val=${IN_CLADEFSD}|${IN_OMITTED_BOOL}|${IN_RETRIES}|${IN_SCALE}|${IN_MODE}" >> "$GITHUB_OUTPUT"
          echo "ev=${EV_CLADEFSD}|${EV_MODE}" >> "$GITHUB_OUTPUT"
`

	// 1. Standalone workflow_dispatch with no explicit spec.Inputs fills typed defaults from YAML.
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-inputs-default",
		JobID:        "ci-inputs-default/check",
		JobKey:       "check",
		Attempt:      1,
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      t.TempDir(),
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("default workflow_dispatch failed: %s\nstdout:\n%s\nstderr:\n%s", res.ErrorMsg, stdout.String(), stderr.String())
	}
	if res.Outputs["cladefsd_ran"] != "yes" {
		t.Errorf("cladefsd_ran = %q, want yes (default true)", res.Outputs["cladefsd_ran"])
	}
	if res.Outputs["fuzz_ran"] != "" {
		t.Errorf("fuzz_ran = %q, want empty (default false)", res.Outputs["fuzz_ran"])
	}
	if got, want := res.Outputs["summary"], "true|false|5||fast"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if got, want := res.Outputs["event_inputs"], "true|fast"; got != want {
		t.Errorf("event_inputs = %q, want %q", got, want)
	}

	// 2. Controller-supplied spec.Inputs overrides defaults with typed values.
	stdout.Reset()
	stderr.Reset()
	overrideRes := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-inputs-override",
		JobID:        "ci-inputs-override/check",
		JobKey:       "check",
		Attempt:      1,
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		Inputs: map[string]any{
			"cladefsd":     false,
			"fuzz":         true,
			"omitted_bool": true,
			"retries":      float64(12),
			"scale":        "smoke",
			"mode":         "slow",
		},
		WorkDir: t.TempDir(),
	}, &stdout, &stderr)
	if overrideRes.Conclusion != "success" {
		t.Fatalf("override workflow_dispatch failed: %s", overrideRes.ErrorMsg)
	}
	if overrideRes.Outputs["cladefsd_ran"] != "" {
		t.Errorf("override cladefsd_ran = %q, want empty (overridden false)", overrideRes.Outputs["cladefsd_ran"])
	}
	if overrideRes.Outputs["fuzz_ran"] != "yes" {
		t.Errorf("override fuzz_ran = %q, want yes (overridden true)", overrideRes.Outputs["fuzz_ran"])
	}
	if got, want := overrideRes.Outputs["summary"], "false|true|12|smoke|slow"; got != want {
		t.Errorf("override summary = %q, want %q", got, want)
	}
	if got, want := overrideRes.Outputs["event_inputs"], "false|slow"; got != want {
		t.Errorf("override event_inputs = %q, want %q", got, want)
	}

	// 3. Schedule event leaves inputs empty (does not inject workflow_dispatch defaults).
	stdout.Reset()
	stderr.Reset()
	schedRes := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-inputs-sched",
		JobID:        "ci-inputs-sched/check",
		JobKey:       "check",
		Attempt:      1,
		Event:        "schedule",
		WorkflowYAML: wfYAML,
		WorkDir:      t.TempDir(),
	}, &stdout, &stderr)
	if schedRes.Conclusion != "success" {
		t.Fatalf("schedule failed: %s", schedRes.ErrorMsg)
	}
	if schedRes.Outputs["cladefsd_ran"] != "yes" {
		t.Errorf("schedule cladefsd_ran = %q, want yes (github.event_name == 'schedule')", schedRes.Outputs["cladefsd_ran"])
	}
	if got, want := schedRes.Outputs["summary"], "||||"; got != want {
		t.Errorf("schedule summary = %q, want %q (empty inputs)", got, want)
	}
}

func TestActionInputDefaultExpressionEvaluation(t *testing.T) {
	writeLocalActions := func(t *testing.T, workDir string) {
		t.Helper()
		compDir := filepath.Join(workDir, ".github", "actions", "probe-comp")
		if err := os.MkdirAll(compDir, 0o755); err != nil {
			t.Fatal(err)
		}
		compYAML := `name: Probe Composite
inputs:
  token:
    default: ${{ github.server_url == 'https://github.com' && github.token || '' }}
  step_val:
    default: ${{ env.STEP_ONLY }}
  owner:
    default: ${{ github.repository_owner }}
runs:
  using: composite
  steps:
    - shell: bash
      run: |
        printf '%s|%s|%s|%s|%s|%s|%s' \
          "${{ inputs.token }}" \
          "${{ inputs.step_val }}" \
          "${{ inputs.owner }}" \
          "$GITHUB_SERVER_URL" \
          "$GITHUB_API_URL" \
          "$GITHUB_GRAPHQL_URL" \
          "$GITHUB_REPOSITORY_OWNER" > comp_out.txt
`
		if err := os.WriteFile(filepath.Join(compDir, "action.yml"), []byte(compYAML), 0o644); err != nil {
			t.Fatal(err)
		}

		nodeDir := filepath.Join(workDir, ".github", "actions", "probe-node")
		if err := os.MkdirAll(nodeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		nodeActionYAML := `name: Probe Node
inputs:
  token:
    default: ${{ github.server_url == 'https://github.com' && github.token || '' }}
runs:
  using: node20
  main: index.js
`
		nodeJS := `const fs = require("fs");
fs.writeFileSync("node_token.txt", process.env.INPUT_TOKEN || "");
`
		if err := os.WriteFile(filepath.Join(nodeDir, "action.yml"), []byte(nodeActionYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nodeDir, "index.js"), []byte(nodeJS), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	hasNode := false
	if _, err := exec.LookPath("node"); err == nil {
		hasNode = true
	}

	const tok = "ghs_action_default_tok_987654321"

	// 1. github.com with GITHUB_TOKEN set: default expression evaluates to token,
	// step-level env is visible to the action default and does not leak afterward.
	t.Run("github_com_with_token", func(t *testing.T) {
		workDir := t.TempDir()
		writeLocalActions(t, workDir)
		wfYAML := `name: ActionDefaults
jobs:
  check:
    runs-on: ubuntu-latest
    outputs:
      leaked_step_env: ${{ steps.after.outputs.leaked }}
      server_url: ${{ steps.after.outputs.server_url }}
    steps:
      - uses: ./.github/actions/probe-comp
        env:
          STEP_ONLY: scoped-secret
      - id: after
        run: |
          echo "leaked=${{ env.STEP_ONLY }}" >> "$GITHUB_OUTPUT"
          echo "server_url=${{ github.server_url }}" >> "$GITHUB_OUTPUT"
`
		if hasNode {
			wfYAML += "      - uses: ./.github/actions/probe-node\n"
		}
		var stdout, stderr bytes.Buffer
		res := ExecuteJob(t.Context(), JobSpec{
			RunID:        "ci-act-def-1",
			JobID:        "ci-act-def-1/check",
			JobKey:       "check",
			Attempt:      1,
			Repo:         "hotbed",
			RepoURL:      "https://github.com/semistrict/hotbed.git",
			GitHubRepo:   "semistrict/hotbed",
			Event:        "push",
			WorkflowYAML: wfYAML,
			WorkDir:      workDir,
			Secrets:      map[string]string{"GITHUB_TOKEN": tok},
		}, &stdout, &stderr)
		if res.Conclusion != "success" {
			t.Fatalf("Conclusion = %q, err = %q\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
		}
		got, err := os.ReadFile(filepath.Join(workDir, "comp_out.txt"))
		if err != nil {
			t.Fatal(err)
		}
		want := tok + "|scoped-secret|semistrict|https://github.com|https://api.github.com|https://api.github.com/graphql|semistrict"
		if string(got) != want {
			t.Fatalf("comp_out.txt = %q, want %q", string(got), want)
		}
		if res.Outputs["leaked_step_env"] != "" {
			t.Errorf("step env leaked to subsequent step: %q", res.Outputs["leaked_step_env"])
		}
		if res.Outputs["server_url"] != "https://github.com" {
			t.Errorf("server_url = %q, want https://github.com", res.Outputs["server_url"])
		}
		if hasNode {
			nodeTok, err := os.ReadFile(filepath.Join(workDir, "node_token.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(nodeTok) != tok {
				t.Fatalf("node INPUT_TOKEN = %q, want %q", string(nodeTok), tok)
			}
		}
	})

	// 2. github.com without GITHUB_TOKEN: default evaluates to "" instead of literal ${{ ... }}.
	t.Run("github_com_without_token", func(t *testing.T) {
		workDir := t.TempDir()
		writeLocalActions(t, workDir)
		wfYAML := `name: ActionDefaultsEmpty
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: ./.github/actions/probe-comp
`
		if hasNode {
			wfYAML += "      - uses: ./.github/actions/probe-node\n"
		}
		var stdout, stderr bytes.Buffer
		res := ExecuteJob(t.Context(), JobSpec{
			RunID:        "ci-act-def-2",
			JobID:        "ci-act-def-2/check",
			JobKey:       "check",
			Attempt:      1,
			Repo:         "hotbed",
			GitHubRepo:   "semistrict/hotbed",
			Event:        "pull_request",
			WorkflowYAML: wfYAML,
			WorkDir:      workDir,
		}, &stdout, &stderr)
		if res.Conclusion != "success" {
			t.Fatalf("Conclusion = %q, err = %q\nstdout:\n%s", res.Conclusion, res.ErrorMsg, stdout.String())
		}
		got, err := os.ReadFile(filepath.Join(workDir, "comp_out.txt"))
		if err != nil {
			t.Fatal(err)
		}
		want := "||semistrict|https://github.com|https://api.github.com|https://api.github.com/graphql|semistrict"
		if string(got) != want {
			t.Fatalf("comp_out.txt = %q, want %q", string(got), want)
		}
		if hasNode {
			nodeTok, err := os.ReadFile(filepath.Join(workDir, "node_token.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(nodeTok) != "" {
				t.Fatalf("node INPUT_TOKEN = %q, want empty", string(nodeTok))
			}
		}
	})

	// 3. GHES RepoURL: github.server_url != https://github.com so token default evaluates to "",
	// and caller `with` override (case-insensitive) wins over default.
	t.Run("ghes_and_with_override", func(t *testing.T) {
		workDir := t.TempDir()
		writeLocalActions(t, workDir)
		wfYAML := `name: ActionDefaultsGHES
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: ./.github/actions/probe-comp
`
		if hasNode {
			wfYAML += `      - uses: ./.github/actions/probe-node
        with:
          Token: explicit-override
`
		}
		var stdout, stderr bytes.Buffer
		res := ExecuteJob(t.Context(), JobSpec{
			RunID:        "ci-act-def-3",
			JobID:        "ci-act-def-3/check",
			JobKey:       "check",
			Attempt:      1,
			Repo:         "widget",
			RepoURL:      "https://ghe.internal/acme/widget.git",
			GitHubRepo:   "acme/widget",
			Event:        "push",
			WorkflowYAML: wfYAML,
			WorkDir:      workDir,
			Secrets:      map[string]string{"GITHUB_TOKEN": tok},
		}, &stdout, &stderr)
		if res.Conclusion != "success" {
			t.Fatalf("Conclusion = %q, err = %q\nstdout:\n%s", res.Conclusion, res.ErrorMsg, stdout.String())
		}
		got, err := os.ReadFile(filepath.Join(workDir, "comp_out.txt"))
		if err != nil {
			t.Fatal(err)
		}
		want := "||acme|https://ghe.internal|https://ghe.internal/api/v3|https://ghe.internal/api/graphql|acme"
		if string(got) != want {
			t.Fatalf("comp_out.txt = %q, want %q", string(got), want)
		}
		if hasNode {
			nodeTok, err := os.ReadFile(filepath.Join(workDir, "node_token.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(nodeTok) != "explicit-override" {
				t.Fatalf("node INPUT_TOKEN = %q, want explicit-override", string(nodeTok))
			}
		}
	})
}

func TestNodeActionPreAndPostIf(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not on PATH")
	}

	writeHooksAction := func(t *testing.T, workDir, name, preIf, postIf string) {
		t.Helper()
		dir := filepath.Join(workDir, ".github", "actions", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		sb.WriteString("name: " + name + "\nruns:\n  using: node20\n  pre: pre.js\n")
		if preIf != "" {
			sb.WriteString("  pre-if: " + preIf + "\n")
		}
		sb.WriteString("  main: main.js\n  post: post.js\n")
		if postIf != "" {
			sb.WriteString("  post-if: " + postIf + "\n")
		}
		if err := os.WriteFile(filepath.Join(dir, "action.yml"), []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, phase := range []string{"pre", "main", "post"} {
			js := fmt.Sprintf(`require("fs").appendFileSync("trace.log", %q + "\n");`, name+":"+phase)
			if err := os.WriteFile(filepath.Join(dir, phase+".js"), []byte(js), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	workDir := t.TempDir()
	writeHooksAction(t, workDir, "gated", "false", "success()")
	writeHooksAction(t, workDir, "always_post", "", "")

	wfYAML := `name: Hooks
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: ./.github/actions/gated
      - uses: ./.github/actions/always_post
      - run: exit 1
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(t.Context(), JobSpec{
		RunID:        "ci-hooks",
		JobID:        "ci-hooks/check",
		JobKey:       "check",
		Attempt:      1,
		Event:        "push",
		WorkflowYAML: wfYAML,
		WorkDir:      workDir,
	}, &stdout, &stderr)
	if res.Conclusion != "failure" {
		t.Fatalf("Conclusion = %q, want failure", res.Conclusion)
	}
	traceBytes, err := os.ReadFile(filepath.Join(workDir, "trace.log"))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(traceBytes))
	want := strings.Join([]string{
		"gated:main",
		"always_post:pre",
		"always_post:main",
		"always_post:post",
	}, "\n")
	if got != want {
		t.Fatalf("trace.log =\n%s\nwant:\n%s", got, want)
	}
}

func TestExecuteJobBoundsAnnotationsAndSummary(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	wfYAML := `name: Noisy
jobs:
  flood:
    runs-on: ubuntu-latest
    steps:
      - name: flood annotations and summary
        run: |
          i=0
          while [ "$i" -lt 120 ]; do
            printf '::error title=seed-%d::failure message %d\n' "$i" "$i"
            i=$((i + 1))
          done
          # Write ~96 KiB including multi-byte UTF-8 into GITHUB_STEP_SUMMARY.
          line="✓ seed failure row — 0123456789abcdef0123456789abcdef0123456789abcdef"
          i=0
          while [ "$i" -lt 1500 ]; do
            printf '%s\n' "$line" >> "$GITHUB_STEP_SUMMARY"
            i=$((i + 1))
          done
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(t.Context(), JobSpec{
		RunID:        "ci-flood",
		JobID:        "ci-flood/flood",
		JobKey:       "flood",
		Attempt:      1,
		Event:        "push",
		WorkflowYAML: wfYAML,
		WorkDir:      workDir,
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("Conclusion = %q, want success (err=%s)\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stderr.String())
	}
	if len(res.Annotations) != maxJobAnnotations+1 {
		t.Fatalf("len(Annotations) = %d, want %d", len(res.Annotations), maxJobAnnotations+1)
	}
	last := res.Annotations[len(res.Annotations)-1]
	if last.Level != "notice" || last.Title != "annotations truncated" || !strings.Contains(last.Message, "70 additional annotations omitted") {
		t.Fatalf("unexpected truncation notice annotation: %+v", last)
	}
	if len(res.Summary) > maxJobSummaryBytes {
		t.Fatalf("len(Summary) = %d, want <= %d", len(res.Summary), maxJobSummaryBytes)
	}
	if !strings.Contains(res.Summary, "summary truncated from") {
		t.Fatalf("expected truncation footer in Summary, tail=%q", res.Summary[max(0, len(res.Summary)-160):])
	}
	if strings.ContainsRune(strings.ToValidUTF8(res.Summary, "\ufffd"), '\ufffd') {
		t.Fatalf("Summary contains invalid UTF-8 after truncation")
	}
}
