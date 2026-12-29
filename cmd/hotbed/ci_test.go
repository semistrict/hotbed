package main

import (
	"archive/tar"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestCICommandsAndSurgicalDAGReruns(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "demo")

	wfPath := filepath.Join(t.TempDir(), "ci.yml")
	wfYAML := `name: Demo CI
on: [push, pull_request]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo build
  test:
    needs: build
    strategy:
      matrix:
        slot: [a, b]
    steps:
      - run: echo test
  deploy:
    needs: test
    steps:
      - run: echo deploy
`
	if err := os.WriteFile(wfPath, []byte(wfYAML), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}

	var run pb.CIRun
	c.ok(&run, "ci", "run", "-p", "demo", "--workflow", wfPath, "--workflow-file", ".github/workflows/ci.yml")
	if run.GetId() == "" || run.GetWorkflowName() != "Demo CI" || run.GetProject() != "demo" {
		t.Fatalf("ci run = %v", &run)
	}

	var listed pb.ListCIRunsResponse
	c.ok(&listed, "ci", "ls", "-p", "demo")
	if len(listed.GetRuns()) != 1 || listed.GetRuns()[0].GetId() != run.GetId() {
		t.Fatalf("ci ls = %v", &listed)
	}

	var detail pb.CIRunDetail
	c.ok(&detail, "ci", "show", run.GetId())
	if len(detail.GetJobs()) != 4 {
		t.Fatalf("expected 4 expanded DAG jobs (build + 2 matrix test legs + deploy), got %d", len(detail.GetJobs()))
	}

	// Surgical single-matrix-leg rerun: only test-1 increments attempt to 2; build, test-0, deploy stay at 1.
	var rerun pb.CIRunDetail
	c.ok(&rerun, "ci", "rerun-node", run.GetId(), "--mode", "single", "--job-id", run.GetId()+"/test-1", "--env", "DEBUG=1", "--vm-cpus", "4", "--vm-mem", "8G")
	attempts := map[string]int32{}
	for _, j := range rerun.GetJobs() {
		attempts[j.GetId()] = j.GetAttempt()
	}
	if attempts[run.GetId()+"/build"] != 1 || attempts[run.GetId()+"/test-0"] != 1 || attempts[run.GetId()+"/deploy"] != 1 || attempts[run.GetId()+"/test-1"] != 2 {
		t.Fatalf("unexpected attempts after single matrix leg rerun: %#v", attempts)
	}

	// Downstream rerun from `test` bumps test-0, test-1, and deploy while leaving `build` at 1.
	var rerunDS pb.CIRunDetail
	c.ok(&rerunDS, "ci", "rerun-node", run.GetId(), "--mode", "downstream", "--job", "test")
	for _, j := range rerunDS.GetJobs() {
		attempts[j.GetId()] = j.GetAttempt()
	}
	if attempts[run.GetId()+"/build"] != 1 || attempts[run.GetId()+"/deploy"] != 2 {
		t.Fatalf("unexpected attempts after downstream rerun: %#v", attempts)
	}

	// Read log (including --tail / -n) & outputs + sweep expired R2 objects + cancel.
	var logResp pb.GetCILogResponse
	c.ok(&logResp, "ci", "log", run.GetId(), "--job-id", run.GetId()+"/build")
	c.ok(&logResp, "ci", "log", run.GetId(), "--job-id", run.GetId()+"/build", "--tail", "10")
	c.ok(&logResp, "ci", "log", run.GetId(), "--job-id", run.GetId()+"/build", "-n", "5")

	var outResp pb.GetCIOutputResponse
	c.ok(&outResp, "ci", "output", run.GetId(), "--job-id", run.GetId()+"/build")

	var gcResp pb.SweepCIObjectsResponse
	c.ok(&gcResp, "ci", "gc", "--dry-run")

	var cancelled pb.CIRun
	c.ok(&cancelled, "ci", "cancel", run.GetId())
	if cancelled.GetConclusion() != "cancelled" {
		t.Fatalf("expected cancelled conclusion, got %q", cancelled.GetConclusion())
	}

	// Register, list, trigger, and unregister a workflow definition.
	var reg pb.CIWorkflow
	c.ok(&reg, "ci", "register", "ci", "-p", "demo", "--workflow", wfPath, "--workflow-file", ".github/workflows/ci.yml")
	if reg.GetName() != "ci" || reg.GetProject() != "demo" || reg.GetJobCount() != 3 || reg.GetMatrixJobCount() != 4 {
		t.Fatalf("ci register = %v", &reg)
	}

	var wfs pb.ListCIWorkflowsResponse
	c.ok(&wfs, "ci", "workflows", "-p", "demo")
	if len(wfs.GetWorkflows()) != 1 || wfs.GetWorkflows()[0].GetName() != "ci" {
		t.Fatalf("ci workflows = %v", &wfs)
	}

	var trig pb.CIRun
	c.ok(&trig, "ci", "trigger", "ci", "-p", "demo")
	if trig.GetId() == "" || trig.GetWorkflowName() != "Demo CI" {
		t.Fatalf("ci trigger = %v", &trig)
	}
	c.ok(nil, "ci", "cancel", trig.GetId())

	var unreg pb.UnregisterCIWorkflowResponse
	c.ok(&unreg, "ci", "unregister", "ci", "-p", "demo")
	if unreg.GetProject() != "demo" || unreg.GetName() != "ci" {
		t.Fatalf("ci unregister = %v", &unreg)
	}
}

func TestCIWebhooksCLIAndDelivery(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "whdemo", "--repo", "https://github.com/acme/whdemo.git")

	wfPath := filepath.Join(t.TempDir(), "ci.yml")
	wfYAML := `name: PR Check
on:
  push:
    branches: [main]
  pull_request:
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo ok
`
	if err := os.WriteFile(wfPath, []byte(wfYAML), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}
	c.ok(nil, "ci", "register", "pr-check", "-p", "whdemo", "--workflow", wfPath, "--workflow-file", ".github/workflows/ci.yml")

	var created pb.CreateCIWebhookResponse
	c.ok(&created, "ci", "webhook", "add", "-p", "whdemo", "--report-mode", "none")
	wh := created.GetWebhook()
	if wh.GetId() == "" || wh.GetGithubRepo() != "acme/whdemo" || created.GetSecret() == "" {
		t.Fatalf("ci webhook add = %v", &created)
	}
	if !strings.Contains(wh.GetWebhookUrl(), "/webhooks/github/") {
		t.Fatalf("unexpected webhook url: %q", wh.GetWebhookUrl())
	}

	var listed pb.ListCIWebhooksResponse
	c.ok(&listed, "ci", "webhook", "ls", "-p", "whdemo")
	if len(listed.GetWebhooks()) != 1 || listed.GetWebhooks()[0].GetId() != wh.GetId() {
		t.Fatalf("ci webhook ls = %v", &listed)
	}

	var shown pb.CIWebhook
	c.ok(&shown, "ci", "webhook", "show", wh.GetId())
	if shown.GetId() != wh.GetId() || !shown.GetActive() {
		t.Fatalf("ci webhook show = %v", &shown)
	}

	// Send a real signed GitHub pull_request webhook POST to the live test controller.
	payloadBytes, _ := json.Marshal(map[string]any{
		"action":     "opened",
		"number":     19,
		"repository": map[string]any{"full_name": "acme/whdemo"},
		"sender":     map[string]any{"login": "ramon"},
		"pull_request": map[string]any{
			"number": 19,
			"head": map[string]any{
				"sha":  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"ref":  "feat/webhooks",
				"repo": map[string]any{"full_name": "acme/whdemo"},
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "acme/whdemo"},
			},
		},
	})
	mac := hmac.New(sha256.New, []byte(created.GetSecret()))
	mac.Write(payloadBytes)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req, err := http.NewRequest(http.MethodPost, wh.GetWebhookUrl(), bytes.NewReader(payloadBytes))
	if err != nil {
		t.Fatalf("new webhook request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", "go-test-deliv-19")
	req.Header.Set("X-Hub-Signature-256", sig)
	if c.doName != "" {
		req.Header.Set("X-Hotbed-Test-DO", c.doName)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post webhook: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("webhook POST status = %d, want 200", resp.StatusCode)
	}

	var runs pb.ListCIRunsResponse
	c.ok(&runs, "ci", "ls", "-p", "whdemo")
	if len(runs.GetRuns()) != 1 {
		t.Fatalf("expected 1 webhook-triggered run, got %d (%v)", len(runs.GetRuns()), &runs)
	}
	if got := runs.GetRuns()[0]; got.GetGithubPrNumber() != 19 || got.GetWebhookId() != wh.GetId() || got.GetSha() != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("unexpected webhook run metadata: %v", got)
	}

	var updated pb.UpdateCIWebhookResponse
	c.ok(&updated, "ci", "webhook", "update", wh.GetId(), "--allow-fork-prs", "--rotate-secret")
	if !updated.GetWebhook().GetAllowForkPrs() || updated.GetSecret() == "" || updated.GetSecret() == created.GetSecret() {
		t.Fatalf("ci webhook update = %v", &updated)
	}

	var removed pb.DeleteCIWebhookResponse
	c.ok(&removed, "ci", "webhook", "rm", wh.GetId())
	if removed.GetId() != wh.GetId() {
		t.Fatalf("ci webhook rm = %v", &removed)
	}
}

func TestCILocalSHADetectionBundleAndFilter(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "localci", "--repo", "https://github.com/acme/localci.git")

	repoDir := t.TempDir()
	runGit := func(args ...string) string {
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
	runGit("init", "-q", "-b", "feat/pre-pr")
	runGit("remote", "add", "origin", "https://github.com/acme/localci.git")
	wfPath := filepath.Join(repoDir, ".github", "workflows", "ci.yml")
	if err := os.MkdirAll(filepath.Dir(wfPath), 0o755); err != nil {
		t.Fatal(err)
	}
	wfYAML := `name: Local CI
on: [push, pull_request]
jobs:
  test:
    runs-on: ubuntu-24.04
    steps:
      - run: echo ok
`
	if err := os.WriteFile(wfPath, []byte(wfYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "unpushed pre-PR commit")
	headSHA := runGit("rev-parse", "HEAD")

	c.chdir(repoDir)

	// Clean checkout with unpushed commit: PrepareLocalCIRun attaches HEAD SHA, branch ref, and bundle.
	var cleanRun pb.CIRun
	c.ok(&cleanRun, "ci", "run", "-p", "localci", "--workflow", wfPath)
	if cleanRun.GetSha() != headSHA {
		t.Fatalf("cleanRun.Sha = %q, want %q", cleanRun.GetSha(), headSHA)
	}
	if tree := runGit("rev-parse", "HEAD^{tree}"); cleanRun.GetTreeSha() != tree {
		t.Fatalf("tree = %q, want %q", cleanRun.GetTreeSha(), tree)
	}
	runGit("commit", "--amend", "-q", "-m", "new history")
	var amended pb.CIRun
	c.ok(&amended, "ci", "run", "-p", "localci", "--workflow", wfPath)
	if amended.Sha == headSHA || amended.TreeSha != cleanRun.TreeSha {
		t.Fatalf("amend changed source identity or retained commit: %v", &amended)
	}
	if cleanRun.GetRef() != "refs/heads/feat/pre-pr" {
		t.Fatalf("cleanRun.Ref = %q, want refs/heads/feat/pre-pr", cleanRun.GetRef())
	}
	if !cleanRun.GetClean() {
		t.Fatalf("expected cleanRun.Clean=true")
	}

	// Filter runs by --sha prefix.
	var bySha pb.ListCIRunsResponse
	c.ok(&bySha, "ci", "ls", "-p", "localci", "--sha", headSHA[:10])
	if len(bySha.GetRuns()) != 1 || bySha.GetRuns()[0].GetId() != cleanRun.GetId() {
		t.Fatalf("ci ls --sha = %v, want [%s]", &bySha, cleanRun.GetId())
	}

	// Dirty working tree: PrepareLocalCIRun refuses to attach the clean local SHA.
	if err := os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var dirtyRun pb.CIRun
	c.ok(&dirtyRun, "ci", "run", "-p", "localci", "--workflow", wfPath)
	if dirtyRun.GetSha() != "" {
		t.Fatalf("dirty working tree should not attach local SHA, got %q", dirtyRun.GetSha())
	}
}

func TestCISkipCommandsAndLocalCheckoutBinding(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "skipci", "--repo", "https://github.com/acme/skipci.git")

	repoDir := t.TempDir()
	runGit := func(args ...string) string {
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
	runGit("init", "-q", "-b", "feat/docs")
	runGit("remote", "add", "origin", "https://github.com/acme/skipci.git")
	wfPath := filepath.Join(repoDir, ".github", "workflows", "ci.yml")
	if err := os.MkdirAll(filepath.Dir(wfPath), 0o755); err != nil {
		t.Fatal(err)
	}
	wfYAML := `name: Skip CI
on: [push, pull_request]
jobs:
  lint:
    runs-on: ubuntu-24.04
    steps:
      - run: echo lint
  test:
    runs-on: ubuntu-24.04
    steps:
      - run: echo test
`
	if err := os.WriteFile(wfPath, []byte(wfYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "initial commit")
	headSHA := runGit("rev-parse", "HEAD")
	treeSHA := runGit("rev-parse", "HEAD^{tree}")

	c.chdir(repoDir)

	// Record a pre-push skip for `test` on the clean local HEAD commit/tree.
	var skipResp pb.SkipCIJobsResponse
	c.ok(&skipResp, "ci", "skip", "-p", "skipci", "--job", "test", "--reason", "docs-only change")
	if skipResp.GetSkip().GetId() == "" || skipResp.GetSkip().GetSha() != headSHA || skipResp.GetSkip().GetTreeSha() != treeSHA {
		t.Fatalf("ci skip = %v", &skipResp)
	}

	// List recorded skips.
	var skips pb.ListCISkipsResponse
	c.ok(&skips, "ci", "skips", "-p", "skipci", "--sha", headSHA[:8])
	if len(skips.GetSkips()) != 1 || skips.GetSkips()[0].GetId() != skipResp.GetSkip().GetId() {
		t.Fatalf("ci skips = %v", &skips)
	}

	// Starting a run on this commit immediately skips `test` while leaving `lint` queued.
	var run1 pb.CIRun
	c.ok(&run1, "ci", "run", "-p", "skipci", "--workflow", wfPath)
	if run1.GetJobsSkipped() != 1 || run1.GetStatus() != "running" {
		t.Fatalf("expected 1 skipped job and running status, got %v", &run1)
	}
	var detail1 pb.CIRunDetail
	c.ok(&detail1, "ci", "show", run1.GetId())
	byKey := map[string]*pb.CIJob{}
	for _, j := range detail1.GetJobs() {
		byKey[j.GetJobKey()] = j
	}
	if byKey["test"].GetConclusion() != "skipped" || byKey["test"].GetSkipReason() != "docs-only change" {
		t.Fatalf("expected test skipped with reason, got %v", byKey["test"])
	}
	if byKey["lint"].GetStatus() != "queued" {
		t.Fatalf("expected lint queued, got %v", byKey["lint"])
	}

	// Skipping the remaining job mid-run completes the run immediately!
	var midSkip pb.SkipCIJobsResponse
	c.ok(&midSkip, "ci", "skip", "--run", run1.GetId(), "--job", "lint", "--reason", "trivial rebase")
	if len(midSkip.GetSkippedJobIds()) != 1 || len(midSkip.GetAffectedRunIds()) != 1 {
		t.Fatalf("expected mid-run skip to apply immediately, got %v", &midSkip)
	}
	var detailAfter pb.CIRunDetail
	c.ok(&detailAfter, "ci", "show", run1.GetId())
	if detailAfter.GetRun().GetStatus() != "completed" || detailAfter.GetRun().GetConclusion() != "success" || detailAfter.GetRun().GetJobsSkipped() != 2 {
		t.Fatalf("expected run completed/success with 2 skipped jobs, got %v", detailAfter.GetRun())
	}

	// Amending commit message keeps identical treeSha -> still skips both jobs on a new run!
	runGit("commit", "--amend", "-q", "-m", "reworded commit message")
	var runAmended pb.CIRun
	c.ok(&runAmended, "ci", "run", "-p", "skipci", "--workflow", wfPath)
	if runAmended.GetStatus() != "completed" || runAmended.GetConclusion() != "success" || runAmended.GetJobsSkipped() != 2 {
		t.Fatalf("expected amended commit with same tree to complete immediately as skipped, got %v", &runAmended)
	}

	// Removing both skips via `ci unskip` restores normal queueing.
	var un1 pb.DeleteCISkipResponse
	c.ok(&un1, "ci", "unskip", skipResp.GetSkip().GetId())
	if un1.GetId() != skipResp.GetSkip().GetId() {
		t.Fatalf("ci unskip = %v", &un1)
	}
	c.ok(nil, "ci", "unskip", midSkip.GetSkip().GetId())

	var runFresh pb.CIRun
	c.ok(&runFresh, "ci", "run", "-p", "skipci", "--workflow", wfPath)
	if runFresh.GetJobsSkipped() != 0 || runFresh.GetStatus() != "running" {
		t.Fatalf("expected unskipped run to queue all jobs, got %v", &runFresh)
	}
	c.ok(nil, "ci", "cancel", runFresh.GetId())

	// Dirty working tree must fail hard on `ci skip` without --sha/--run.
	if err := os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("uncommitted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := c.hotbed("ci", "skip", "-p", "skipci", "--all", "--reason", "should fail"); code == 0 || !strings.Contains(stderr, "uncommitted changes") {
		t.Fatalf("expected dirty checkout ci skip to fail with uncommitted changes error, got code=%d stderr=%q", code, stderr)
	}
}

// hotbed run refuses, before placing it, a command the repo's CI runs anyway
// on the change's pull request: a whole step of a job its webhook runs.
// hotbed ci covers names the job; --allow-ci-step, or a narrower command,
// runs.
func TestRunRefusesWhatCIRunsAnyway(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	sess := &pb.Session{}
	c.ok(sess, "session", "start")

	wfPath := filepath.Join(t.TempDir(), "build.yml")
	if err := os.WriteFile(wfPath, []byte(`name: build
on:
  pull_request:
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Read the library
        run: cat src/lib.txt
`), 0o644); err != nil {
		t.Fatal(err)
	}
	c.ok(nil, "ci", "register", "build", "-p", "app", "-r", "app", "--workflow", wfPath)
	run := func(args ...string) (int, string, string) {
		return c.hotbed(append([]string{"run", "-s", sess.Id, "-r", "app"}, args...)...)
	}

	// Registered, but nothing runs it on a pull request without a webhook.
	if code, out, stderr := run("--", "cat", "src/lib.txt"); code != 0 || out != "base\n" {
		t.Fatalf("run with no webhook: exit %d, stdout %q, stderr %q", code, out, stderr)
	}

	c.ok(nil, "ci", "webhook", "add", "-p", "app", "--github-repo", "acme/app", "--report-mode", "none")
	var covers pb.FindCoveringCIJobsResponse
	c.ok(&covers, "ci", "covers", "-p", "app", "-r", "app", "--", "cat", "src/lib.txt")
	if len(covers.Jobs) != 1 {
		t.Fatalf("ci covers = %v, want job check", &covers)
	}
	if j := covers.Jobs[0]; j.Workflow != "build" || j.JobKey != "check" || len(j.Steps) != 1 || j.Steps[0].Index != 1 ||
		!slices.Equal(j.Events, []string{"pull_request"}) || !j.Reusable {
		t.Errorf("ci covers job = %v", j)
	}
	if code, out, _ := c.hotbed("ci", "covers", "-p", "app", "-r", "app", "--", "cat", "src/lib.txt"); code != 0 ||
		out != "build / check: steps #1 Read the library · on pull_request · reusable\n" {
		t.Errorf("ci covers printed %q (exit %d)", out, code)
	}

	_, e := c.fails("run", "-s", sess.Id, "-r", "app", "-d", "read lib via sh", "--", "sh", "-c", "cat 'src/lib.txt'")
	if e.Code != api.CodeCIRunsThis || !strings.Contains(e.Message, `workflow build, job "check" (step #1 "Read the library"), on every pull request`) ||
		!strings.Contains(e.Suggestion, "hotbed ci trigger build --job check --event pull_request") || !strings.Contains(e.Suggestion, "--allow-ci-step") {
		t.Fatalf("run of CI's step = %+v, want CI_RUNS_THIS naming the job and what to do", e)
	}
	var ps pb.ListCommandsResponse
	c.ok(&ps, "ps", "-s", sess.Id, "-e")
	if len(ps.Commands) != 1 {
		t.Errorf("a refused run was queued: the session has commands %v", ps.Commands)
	}

	if code, out, stderr := run("--allow-ci-step", "--", "cat", "src/lib.txt"); code != 0 || out != "base\n" {
		t.Errorf("run --allow-ci-step: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	if code, out, stderr := run("--", "cat", "src/keep.txt"); code != 0 || out != "keep\n" {
		t.Errorf("run of a command CI does not run: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
}

func TestCIWorkflowDispatchInputsCLI(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "huntdemo")

	wfPath := filepath.Join(t.TempDir(), "hunt.yml")
	wfYAML := `name: Hunt
on:
  schedule:
    - cron: '0 3 * * *'
  workflow_dispatch:
    inputs:
      cladefsd:
        type: boolean
        default: true
      scale:
        type: choice
        options: [smoke, hotbed]
        default: smoke
jobs:
  plan:
    runs-on: ubuntu-latest
    steps:
      - run: echo "${{ inputs.scale }}"
  cladefsd:
    needs: plan
    if: github.event_name == 'schedule' || inputs.cladefsd
    runs-on: ubuntu-latest
    steps:
      - run: echo hunt
`
	if err := os.WriteFile(wfPath, []byte(wfYAML), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}

	// `hotbed ci run` accepts repeatable --input KEY=VALUE and rejects unknown/invalid values.
	var run pb.CIRun
	c.ok(&run, "ci", "run", "-p", "huntdemo", "--workflow", wfPath, "--input", "cladefsd=false", "--input", "scale=hotbed")
	if run.GetId() == "" || run.GetWorkflowName() != "Hunt" {
		t.Fatalf("ci run --input = %v", &run)
	}
	c.ok(nil, "ci", "cancel", run.GetId())

	if _, errObj := c.fails("ci", "run", "-p", "huntdemo", "--workflow", wfPath, "--input", "bogus=1"); !strings.Contains(errObj.Message, `unknown workflow_dispatch input "bogus"`) {
		t.Fatalf("ci run unknown --input = %+v, want unknown workflow_dispatch input error", errObj)
	}
	if _, errObj := c.fails("ci", "run", "-p", "huntdemo", "--workflow", wfPath, "--input", "scale=invalid"); !strings.Contains(errObj.Message, `invalid choice`) {
		t.Fatalf("ci run invalid choice = %+v, want invalid choice error", errObj)
	}

	// `hotbed ci trigger` also accepts --input KEY=VALUE and rejects --input with non-workflow_dispatch events.
	c.ok(nil, "ci", "register", "hunt", "-p", "huntdemo", "--workflow", wfPath, "--workflow-file", ".github/workflows/hunt.yml")
	var trig pb.CIRun
	c.ok(&trig, "ci", "trigger", "hunt", "-p", "huntdemo", "--input", "cladefsd=true", "--input", "scale=smoke")
	if trig.GetId() == "" || trig.GetWorkflowName() != "Hunt" {
		t.Fatalf("ci trigger --input = %v", &trig)
	}
	c.ok(nil, "ci", "cancel", trig.GetId())

	if _, errObj := c.fails("ci", "trigger", "hunt", "-p", "huntdemo", "--event", "schedule", "--input", "cladefsd=false"); !strings.Contains(errObj.Message, "--input is only supported for workflow_dispatch") {
		t.Fatalf("ci trigger --event schedule --input = %+v, want workflow_dispatch-only error", errObj)
	}
}

func makeTestTarBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		body := []byte(files[k])
		if err := tw.WriteHeader(&tar.Header{
			Name:     k,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatalf("write tar header %s: %v", k, err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write tar body %s: %v", k, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

func signTestCIArtifactToken(secret, clusterID, runID string, expMs int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "ci-art-v1:%s:%s:%d", clusterID, runID, expMs)
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%d.%s", expMs, sig)
}

func TestCIArtifactsListAndDownloadCLI(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "artdemo")

	wfPath := filepath.Join(t.TempDir(), "hunt.yml")
	wfYAML := `name: Hunt
on: [push]
jobs:
  unkernel-torture:
    runs-on: ubuntu-latest
    steps:
      - run: echo torture
`
	if err := os.WriteFile(wfPath, []byte(wfYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	var run pb.CIRun
	c.ok(&run, "ci", "run", "-p", "artdemo", "--workflow", wfPath)

	// Discover the controller's cluster ID from snapshot so we can upload via
	// the real Worker-edge /ci-artifacts/ route just like actions/upload-artifact.
	var snap pb.Snapshot
	c.ok(&snap, "snapshot")
	clusterID := snap.GetClusterId()
	if clusterID == "" {
		t.Fatal("snapshot returned empty clusterId")
	}

	tarPayload := makeTestTarBytes(t, map[string]string{
		"logs/torture.log": "line1: seed=42\nline2: PANIC at foo.rs:99\n",
		"summary.txt":      "failed=1\n",
	})
	tok := signTestCIArtifactToken("hotbed-ci-test-secret", clusterID, run.GetId(), time.Now().Add(time.Hour).UnixMilli())

	putArtifact := func(name string, body []byte) {
		t.Helper()
		u := fmt.Sprintf("%s/ci-artifacts/%s/%s/%s", c.ctrlSrv.URL, clusterID, run.GetId(), name)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, u, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := peerClient(laptop).Do(req)
		if err != nil {
			t.Fatalf("PUT %s: %v", u, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("PUT %s status = %d, want 201", u, resp.StatusCode)
		}
	}
	putArtifact("unkernel-torture-hunt", tarPayload)
	// Internal __git_bundle__ must never appear in user artifact listings.
	putArtifact("__git_bundle__", []byte("internal-bundle"))

	// 1. `hotbed ci artifacts RUN` lists uploaded artifacts and hides __git_bundle__.
	var listed pb.ListCIArtifactsResponse
	c.ok(&listed, "ci", "artifacts", run.GetId())
	if len(listed.GetArtifacts()) != 1 || listed.GetArtifacts()[0].GetName() != "unkernel-torture-hunt" {
		t.Fatalf("ci artifacts = %+v, want [unkernel-torture-hunt]", listed.GetArtifacts())
	}
	if code, text, stderr := c.hotbed("ci", "artifacts", run.GetId()); code != 0 || !strings.Contains(text, "unkernel-torture-hunt") {
		t.Fatalf("ci artifacts text: code=%d out=%q stderr=%q", code, text, stderr)
	}

	// 2. `hotbed ci show RUN` exposes artifacts in both JSON and text output.
	var detail pb.CIRunDetail
	c.ok(&detail, "ci", "show", run.GetId())
	if len(detail.GetArtifacts()) != 1 || detail.GetArtifacts()[0].GetName() != "unkernel-torture-hunt" {
		t.Fatalf("ci show artifacts = %+v, want [unkernel-torture-hunt]", detail.GetArtifacts())
	}
	if code, text, stderr := c.hotbed("ci", "show", run.GetId()); code != 0 || !strings.Contains(text, "Artifacts (1):") || !strings.Contains(text, "unkernel-torture-hunt") {
		t.Fatalf("ci show text: code=%d out=%q stderr=%q", code, text, stderr)
	}

	// 3. `hotbed ci download RUN NAME --list` lists archive entries without extracting.
	var listRes pb.GetCIArtifactResponse
	c.ok(&listRes, "ci", "download", run.GetId(), "unkernel-torture-hunt", "--list")
	if len(listRes.GetEntries()) != 2 || listRes.GetOutputDir() != "" {
		t.Fatalf("ci download --list = %+v", &listRes)
	}
	if listRes.GetArtifact().GetDownloadToken() != "" {
		t.Fatal("ci download leaked downloadToken in JSON response")
	}

	// 4. `hotbed ci download RUN NAME --file PATH` prints exact file contents to stdout.
	if code, text, stderr := c.hotbed("ci", "download", run.GetId(), "unkernel-torture-hunt", "--file", "logs/torture.log"); code != 0 || text != "line1: seed=42\nline2: PANIC at foo.rs:99\n" {
		t.Fatalf("ci download --file: code=%d out=%q stderr=%q", code, text, stderr)
	}
	if _, errObj := c.fails("ci", "download", run.GetId(), "unkernel-torture-hunt", "--file", "missing.log"); errObj.Code != api.CodeNotFound {
		t.Fatalf("ci download --file missing = %+v, want NOT_FOUND", errObj)
	}

	// 5. `hotbed ci download RUN NAME -o DIR` extracts all files cleanly.
	outDir := filepath.Join(t.TempDir(), "extracted")
	var dlRes pb.GetCIArtifactResponse
	c.ok(&dlRes, "ci", "download", run.GetId(), "unkernel-torture-hunt", "-o", outDir)
	if dlRes.GetOutputDir() != outDir || len(dlRes.GetEntries()) != 2 {
		t.Fatalf("ci download extract = %+v", &dlRes)
	}
	gotLog, err := os.ReadFile(filepath.Join(outDir, "logs", "torture.log"))
	if err != nil || string(gotLog) != "line1: seed=42\nline2: PANIC at foo.rs:99\n" {
		t.Fatalf("extracted torture.log = (%q, %v)", gotLog, err)
	}

	// 6. `hotbed ci download RUN NAME --raw -o FILE` saves the raw tar archive.
	rawPath := filepath.Join(t.TempDir(), "out.tar")
	c.ok(nil, "ci", "download", run.GetId(), "unkernel-torture-hunt", "--raw", "-o", rawPath)
	gotRaw, err := os.ReadFile(rawPath)
	if err != nil || !bytes.Equal(gotRaw, tarPayload) {
		t.Fatalf("raw tar mismatch: len=%d want=%d err=%v", len(gotRaw), len(tarPayload), err)
	}

	// 7. Missing artifact returns NOT_FOUND with actionable hint.
	if _, errObj := c.fails("ci", "download", run.GetId(), "does-not-exist"); errObj.Code != api.CodeNotFound {
		t.Fatalf("ci download missing artifact = %+v, want NOT_FOUND", errObj)
	}

	// 8. extractCIArtifactTar rejects path traversal and escaping symlinks.
	var badBuf bytes.Buffer
	tw := tar.NewWriter(&badBuf)
	_ = tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 4, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("evil"))
	_ = tw.Close()
	if _, err := extractCIArtifactTar(bytes.NewReader(badBuf.Bytes()), t.TempDir()); err == nil {
		t.Fatal("extractCIArtifactTar accepted ../escape.txt")
	}

	var badSym bytes.Buffer
	tw2 := tar.NewWriter(&badSym)
	_ = tw2.WriteHeader(&tar.Header{Name: "link", Linkname: "../../etc/passwd", Typeflag: tar.TypeSymlink})
	_ = tw2.Close()
	if _, err := extractCIArtifactTar(bytes.NewReader(badSym.Bytes()), t.TempDir()); err == nil {
		t.Fatal("extractCIArtifactTar accepted escaping symlink")
	}
}
