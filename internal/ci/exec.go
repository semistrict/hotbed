package ci

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"go.yaml.in/yaml/v3"
)

// ExecSubcommand is the internal worker binary subcommand run inside hotbed workspaces
// to execute one CI DAG job node (`$HOTBED_BIN __ci-exec`).
const ExecSubcommand = "__ci-exec"

// ResultMarkerPrefix is the single-line marker written to stdout when a CI job finishes
// so cf-controller settles step timings, annotations, outputs, and summaries without needing
// extra credentials inside the workspace.
const ResultMarkerPrefix = "::hotbed-ci-result::"

// defaultJobTimeoutMinutes matches GitHub Actions' default job timeout (6 hours)
// when a job omits `timeout-minutes` (board #16150).
const defaultJobTimeoutMinutes = 360

// Bounds on job diagnostics emitted into ::hotbed-ci-result:: so noisy jobs
// (e.g. thousands of ::error:: lines or large GITHUB_STEP_SUMMARY dumps) stay
// small in CommandDO logs, ControllerDO SQLite, and GetCIRun responses.
const (
	maxJobAnnotations         = 50
	maxAnnotationMessageBytes = 2 * 1024
	maxAnnotationTitleBytes   = 256
	maxAnnotationFileBytes    = 512
	maxJobSummaryBytes        = 32 * 1024
	maxJobErrorMsgBytes       = 4 * 1024
)

func truncateUTF8Bytes(s string, maxBytes int, suffix string) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if len(suffix) >= maxBytes {
		return cutUTF8Prefix(suffix, maxBytes)
	}
	return cutUTF8Prefix(s, maxBytes-len(suffix)) + suffix
}

func cutUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// jobTimeoutUnit is overridden only in unit tests so job timeout enforcement
// can be verified without waiting real minutes.
var jobTimeoutUnit = time.Minute

// postCancelStepTimeout bounds `if: always()` / `if: cancelled()` cleanup
// steps (such as actions/cache/save and actions/upload-artifact) that run
// after a job exceeds `timeout-minutes`, matching GitHub Actions' 5-minute
// post-cancellation grace window. Overridden only in unit tests.
var postCancelStepTimeout = 5 * time.Minute

// stepPipeDrainGrace bounds how long runCmd waits after a step's main process
// exits for stdout/stderr pipes to reach EOF before closing the read ends.
// Normal steps hit EOF immediately; this prevents orphaned background children
// (e.g. `vmstat 60 &`) that inherited stdout/stderr from hanging a step until
// job timeout-minutes expires.
var stepPipeDrainGrace = 250 * time.Millisecond

// JobSpec is the serialized payload passed from cf-controller into `hotbed __ci-exec`.
type JobSpec struct {
	merge           *pb.CIMergeSpec
	RunID           string                  `json:"run_id"`
	JobID           string                  `json:"job_id"`
	JobKey          string                  `json:"job_key"`
	Attempt         int32                   `json:"attempt"`
	Repo            string                  `json:"repo"`
	RepoURL         string                  `json:"repo_url,omitempty"`
	GitHubRepo      string                  `json:"github_repository,omitempty"`
	Ref             string                  `json:"ref"`
	SHA             string                  `json:"sha"`
	Event           string                  `json:"event"`
	EventPayload    map[string]any          `json:"event_payload,omitempty"`
	Actor           string                  `json:"actor"`
	WorkflowYAML    string                  `json:"workflow_yaml"`
	Matrix          map[string]any          `json:"matrix,omitempty"`
	Needs           map[string]NeedsContext `json:"needs,omitempty"`
	Inputs          map[string]any          `json:"inputs,omitempty"`
	ExtraEnv        map[string]string       `json:"extra_env,omitempty"`
	StepOverrides   map[int]string          `json:"step_overrides,omitempty"`
	Secrets         map[string]string       `json:"secrets,omitempty"`
	WorkDir         string                  `json:"work_dir,omitempty"`
	CacheDir        string                  `json:"cache_dir,omitempty"`
	CacheBaseURL    string                  `json:"cache_base_url,omitempty"`
	CacheToken      string                  `json:"cache_token,omitempty"`
	ArtifactsDir    string                  `json:"artifacts_dir,omitempty"`
	ArtifactBaseURL string                  `json:"artifact_base_url,omitempty"`
	ArtifactToken   string                  `json:"artifact_token,omitempty"`
	GitBundleURL    string                  `json:"git_bundle_url,omitempty"`
}

// NeedsContext carries an upstream DAG node's conclusion and hydrated outputs.
type NeedsContext struct {
	Result  string            `json:"result"`
	Outputs map[string]string `json:"outputs,omitempty"`
}

// StepResult captures structured timing and exit status for one step.
type StepResult struct {
	Index      int32  `json:"index"`
	StepID     string `json:"step_id,omitempty"`
	Name       string `json:"name"`
	Uses       string `json:"uses,omitempty"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	ExitCode   int32  `json:"exit_code"`
	StartedAt  int64  `json:"started_at"`
	EndedAt    int64  `json:"ended_at"`
	DurationMs int64  `json:"duration_ms"`
}

// Annotation captures a parsed ::error::, ::warning::, or ::notice:: workflow command.
type Annotation struct {
	Level   string `json:"level"`
	Title   string `json:"title,omitempty"`
	Message string `json:"message"`
	File    string `json:"file,omitempty"`
	Line    int32  `json:"line,omitempty"`
	Col     int32  `json:"col,omitempty"`
}

// JobResult is the structured envelope emitted at the end of `hotbed __ci-exec`.
type JobResult struct {
	MergeConflict *pb.CIMergeGroup  `json:"merge_conflict,omitempty"`
	RunID         string            `json:"run_id"`
	JobID         string            `json:"job_id"`
	Attempt       int32             `json:"attempt"`
	Conclusion    string            `json:"conclusion"`
	SHA           string            `json:"sha,omitempty"`
	Outputs       map[string]string `json:"outputs,omitempty"`
	Steps         []StepResult      `json:"steps,omitempty"`
	Annotations   []Annotation      `json:"annotations,omitempty"`
	Summary       string            `json:"summary,omitempty"`
	ErrorMsg      string            `json:"error_msg,omitempty"`
	// ReadsRun is whether an action the job ran may read its run's context
	// (actionReadsRun). Always there: without it the controller must assume so.
	ReadsRun bool `json:"reads_run"`
}

// ActionMeta models a GitHub Action's `action.yml` / `action.yaml`.
type ActionMeta struct {
	Name   string `yaml:"name"`
	Inputs map[string]struct {
		Default string `yaml:"default"`
	} `yaml:"inputs"`
	Outputs map[string]struct {
		Value string `yaml:"value"`
	} `yaml:"outputs"`
	Runs struct {
		Using  string   `yaml:"using"`
		Pre    string   `yaml:"pre"`
		PreIf  string   `yaml:"pre-if"`
		Main   string   `yaml:"main"`
		Post   string   `yaml:"post"`
		PostIf string   `yaml:"post-if"`
		Image  string   `yaml:"image"`
		Args   []string `yaml:"args"`
		Steps  []*Step  `yaml:"steps"`
	} `yaml:"runs"`
}

// RunExecMain is the CLI entrypoint for `hotbed __ci-exec`.
func RunExecMain(args []string) int {
	rawB64 := os.Getenv("HOTBED_CI_JOB_SPEC")
	merge, err := readMergeSpec()
	if err != nil {
		fmt.Fprintf(os.Stderr, "hotbed __ci-exec: parse merge spec: %v\n", err)
		return 2
	}
	if merge != nil {
		rawB64 = merge.JobSpecBase64
	}
	if len(args) >= 2 && args[0] == "--spec" {
		rawB64 = args[1]
	} else if len(args) >= 2 && args[0] == "--spec-file" {
		b, err := os.ReadFile(args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "hotbed __ci-exec: read spec file: %v\n", err)
			return 2
		}
		rawB64 = strings.TrimSpace(string(b))
	}
	if rawB64 == "" {
		fmt.Fprintln(os.Stderr, "hotbed __ci-exec: missing HOTBED_CI_JOB_SPEC")
		return 2
	}
	specBytes, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil {
		// Allow raw JSON directly too.
		specBytes = []byte(rawB64)
	}
	var spec JobSpec
	if err := json.Unmarshal(specBytes, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "hotbed __ci-exec: parse job spec: %v\n", err)
		return 2
	}
	spec.merge = merge
	res := ExecuteJob(context.Background(), spec, os.Stdout, os.Stderr)
	if encoded, err := json.Marshal(res); err == nil {
		fmt.Fprintf(os.Stdout, "\n%s%s\n", ResultMarkerPrefix, base64.StdEncoding.EncodeToString(encoded))
	}
	if res.Conclusion != "success" && res.Conclusion != "skipped" {
		return 1
	}
	return 0
}

type jobRunner struct {
	spec              JobSpec
	wf                *Workflow
	jobDef            *Job
	workDir           string
	tempDir           string
	cacheDir          string
	artDir            string
	actionDir         string
	stdout            io.Writer
	stderr            io.Writer
	outMu             sync.Mutex
	masker            *SecretMasker
	evalCtx           *EvalContext
	jobEnv            map[string]string
	extraPath         []string
	stepStates        map[string]string
	stepsData         map[string]any
	anns              []Annotation
	droppedAnns       int
	summaryBuf        strings.Builder
	summaryTotalBytes int64
	summaryTruncated  bool
	postHooks         []func(context.Context) error
	jobStatus         string
	resolvedSHA       string
	readsRun          bool // an action it ran may read the run's context or exchanges artifacts
	cloneActionRef    func(ctx context.Context, url, ref, dest string) error
	retryBackoffs     []time.Duration
}

// ExecuteJob runs one GitHub Actions job node inside the workspace and returns its structured result.
func ExecuteJob(ctx context.Context, spec JobSpec, stdout, stderr io.Writer) JobResult {
	res := JobResult{
		RunID:      spec.RunID,
		JobID:      spec.JobID,
		Attempt:    spec.Attempt,
		Conclusion: "failure",
		Outputs:    map[string]string{},
	}

	wf, err := ParseWorkflow([]byte(spec.WorkflowYAML))
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("parse workflow: %v", err)
		return res
	}
	jobDef, ok := wf.Jobs[spec.JobKey]
	if !ok {
		res.ErrorMsg = fmt.Sprintf("job %q not found in workflow %q", spec.JobKey, wf.Name)
		return res
	}

	workDir := spec.WorkDir
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		res.ErrorMsg = fmt.Sprintf("create work dir: %v", err)
		return res
	}
	tempDir, err := os.MkdirTemp("", "hotbed-ci-*")
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("create temp dir: %v", err)
		return res
	}
	defer os.RemoveAll(tempDir)

	resolvedSHA := strings.TrimSpace(spec.SHA)
	if resolvedSHA == "" {
		resolvedSHA = gitHeadSHA(ctx, workDir)
	}
	spec.SHA = resolvedSHA
	ghRepo := resolveGitHubRepository(spec)

	cacheDir := spec.CacheDir
	if cacheDir == "" {
		cacheDir = filepath.Join(workDir, ".hotbed", "ci-cache")
	}
	artDir := spec.ArtifactsDir
	if artDir == "" {
		artDir = filepath.Join(workDir, ".hotbed", "ci-artifacts", sanitizeKey(spec.RunID))
	}
	actionDir := filepath.Join(workDir, ".hotbed", "ci-actions")
	toolCacheDir := filepath.Join(workDir, ".hotbed", "ci-tool-cache")
	_ = os.MkdirAll(toolCacheDir, 0o755)
	seedToolCacheFromPath(ctx, toolCacheDir)

	needsMap := map[string]any{}
	for dep, nc := range spec.Needs {
		needsMap[dep] = map[string]any{
			"result":  nc.Result,
			"outputs": strMapToAny(nc.Outputs),
		}
	}

	resolvedInputs := map[string]any{}
	if len(spec.Inputs) > 0 {
		for k, v := range spec.Inputs {
			resolvedInputs[k] = v
		}
	} else if spec.Event == "workflow_dispatch" {
		resolvedInputs = DefaultWorkflowDispatchInputs(wf)
	}

	eventMap := buildGitHubEvent(spec, resolvedSHA, resolvedInputs)
	eventPath := filepath.Join(tempDir, "event.json")
	if eventBytes, merr := json.Marshal(eventMap); merr == nil {
		_ = os.WriteFile(eventPath, eventBytes, 0o644)
	}

	serverURL, apiURL, graphqlURL := resolveGitHubURLs(spec.RepoURL)
	repoOwner, _, _ := strings.Cut(ghRepo, "/")
	if !strings.Contains(ghRepo, "/") {
		repoOwner = ""
	}
	jobEnv := buildJobEnv(spec, wf.Name, ghRepo, repoOwner, serverURL, apiURL, graphqlURL, workDir, tempDir, toolCacheDir, eventPath)
	evalData := map[string]any{
		"github": map[string]any{
			"repository":       ghRepo,
			"repository_owner": repoOwner,
			"server_url":       serverURL,
			"api_url":          apiURL,
			"graphql_url":      graphqlURL,
			"ref":              spec.Ref,
			"ref_name":         strings.TrimPrefix(strings.TrimPrefix(spec.Ref, "refs/heads/"), "refs/tags/"),
			"base_ref":         spec.ExtraEnv["GITHUB_BASE_REF"],
			"head_ref":         spec.ExtraEnv["GITHUB_HEAD_REF"],
			"sha":              resolvedSHA,
			"event_name":       spec.Event,
			"event":            eventMap,
			"event_path":       eventPath,
			"actor":            spec.Actor,
			"workflow":         wf.Name,
			"run_id":           spec.RunID,
			"workspace":        workDir,
			"token":            spec.Secrets["GITHUB_TOKEN"],
		},
		"runner": map[string]any{
			"os":         runnerOS(),
			"arch":       runnerArch(),
			"name":       "hotbed",
			"temp":       tempDir,
			"tool_cache": toolCacheDir,
		},
		"matrix":   spec.Matrix,
		"needs":    needsMap,
		"secrets":  strMapToAny(spec.Secrets),
		"env":      strMapToAny(jobEnv),
		"steps":    map[string]any{},
		"job":      map[string]any{"status": "success"},
		"inputs":   resolvedInputs,
		"strategy": map[string]any{"job-total": max(1, len(ExpandMatrix(jobDef.Strategy)))},
	}

	jr := &jobRunner{
		spec:        spec,
		wf:          wf,
		jobDef:      jobDef,
		workDir:     workDir,
		tempDir:     tempDir,
		cacheDir:    cacheDir,
		artDir:      artDir,
		actionDir:   actionDir,
		stdout:      stdout,
		stderr:      stderr,
		masker:      NewSecretMasker(spec.Secrets),
		evalCtx:     &EvalContext{Data: evalData, WorkDir: workDir, JobStatus: "success"},
		jobEnv:      jobEnv,
		stepStates:  map[string]string{},
		stepsData:   evalData["steps"].(map[string]any),
		jobStatus:   "success",
		resolvedSHA: resolvedSHA,
	}
	if spec.ArtifactToken != "" {
		jr.masker.Add(spec.ArtifactToken)
	}
	if spec.CacheToken != "" {
		jr.masker.Add(spec.CacheToken)
	}

	applyEnv := func() {
		if spec.merge != nil {
			// Start both evaluations from the runner environment so an
			// expression like PATH: /opt/bin:${{ env.PATH }} applies once.
			jr.jobEnv = copyStrMap(jobEnv)
			jr.jobEnv["GITHUB_SHA"] = jr.resolvedSHA
			jr.evalCtx.Data["env"] = strMapToAny(jr.jobEnv)
		}
		for _, layer := range []map[string]string{wf.Env, jobDef.Env, spec.ExtraEnv} {
			for k, v := range layer {
				ev, _ := EvalString(v, jr.evalCtx)
				jr.jobEnv[k] = ev
			}
			jr.evalCtx.Data["env"] = strMapToAny(jr.jobEnv)
		}
	}
	applyEnv()

	jr.printf("[hotbed/ci] job %s (attempt #%d) in %s\n", spec.JobID, max32(spec.Attempt, 1), workDir)

	if strings.TrimSpace(jobDef.If) != "" {
		if ok, err := EvalCondition(jobDef.If, jr.evalCtx); err == nil && !ok {
			jr.printf("[hotbed/ci] job skipped by if condition: %s\n", jobDef.If)
			if jr.resolvedSHA == "" && spec.RepoURL != "" {
				jr.setResolvedSHA(gitRemoteRefSHA(ctx, spec.RepoURL, spec.Ref))
			}
			res.Conclusion = "skipped"
			res.SHA = jr.resolvedSHA
			return res
		}
	}

	timeoutMin := jobDef.TimeoutMinutes.Eval(jr.evalCtx)
	if timeoutMin <= 0 {
		timeoutMin = defaultJobTimeoutMinutes
	}
	jobCtx, cancelJob := context.WithTimeout(ctx, time.Duration(timeoutMin)*jobTimeoutUnit)
	defer cancelJob()

	if spec.merge != nil {
		if err := jr.checkoutMerge(jobCtx); err != nil {
			var conflict *mergeConflict
			if errors.As(err, &conflict) {
				res.MergeConflict = conflict.excluded
			}
			res.ErrorMsg = fmt.Sprintf("merge group checkout: %v", err)
			jr.printf("[hotbed/ci/merge] %s\n", res.ErrorMsg)
			return res
		}
		// Resolve build stamps against the tested commit, including workflow env.
		applyEnv()
	}

	if err := jr.configureBuildCache(); err != nil {
		res.ErrorMsg = fmt.Sprintf("configure CI build cache: %v", err)
		return res
	}
	// Bind the @actions/cache loopback shim to the outer ctx (not jobCtx) so
	// post-timeout `if: always()` steps and postHooks can still save caches
	// before defer stopCacheShim() tears the server down.
	if stopCacheShim, err := jr.startActionsCacheShim(ctx); err != nil {
		jr.printf("[hotbed/ci/cache] warning: failed to start @actions/cache shim: %v\n", err)
	} else if stopCacheShim != nil {
		defer stopCacheShim()
	}
	var postCancelCtx context.Context
	markJobCancelled := func() {
		jr.jobStatus = "cancelled"
		jr.evalCtx.Cancelled = true
		jr.evalCtx.JobStatus = "cancelled"
		jr.evalCtx.Data["job"] = map[string]any{"status": "cancelled"}
	}
	var stepResults []StepResult
	for i, step := range jobDef.Steps {
		stepRunCtx := jobCtx
		if jobCtx.Err() != nil {
			if jobCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil && res.ErrorMsg == "" {
				res.ErrorMsg = fmt.Sprintf("job exceeded timeout-minutes (%dm)", timeoutMin)
				jr.printf("[hotbed/ci] %s; cancelling remaining steps\n", res.ErrorMsg)
			}
			markJobCancelled()
			// Give `if: always()` / `if: cancelled()` cleanup steps (such as
			// actions/cache/save and actions/upload-artifact) a fresh bounded
			// grace context when the job timed out instead of passing the
			// already-expired jobCtx (which failed uploads immediately with
			// context deadline exceeded).
			if ctx.Err() == nil {
				if postCancelCtx == nil {
					var cancelPost context.CancelFunc
					postCancelCtx, cancelPost = context.WithTimeout(ctx, postCancelStepTimeout)
					defer cancelPost()
				}
				stepRunCtx = postCancelCtx
			}
		}
		effStep := step
		if overrideRun, ok := spec.StepOverrides[i]; ok {
			cp := *step
			cp.Run = overrideRun
			cp.Uses = ""
			effStep = &cp
			jr.printf("[hotbed/ci] step #%d command overridden\n", i)
		}
		sr := jr.runStep(stepRunCtx, i, effStep)
		stepResults = append(stepResults, sr)
		if sr.Conclusion == "failure" && !effStep.ContinueOnError.Eval(jr.evalCtx, false) && jr.jobStatus != "cancelled" {
			jr.jobStatus = "failure"
			jr.evalCtx.JobStatus = "failure"
			jr.evalCtx.Data["job"] = map[string]any{"status": "failure"}
		}
	}
	if jobCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		if res.ErrorMsg == "" {
			res.ErrorMsg = fmt.Sprintf("job exceeded timeout-minutes (%dm)", timeoutMin)
			jr.printf("[hotbed/ci] %s\n", res.ErrorMsg)
		}
		markJobCancelled()
	}

	for i := len(jr.postHooks) - 1; i >= 0; i-- {
		pctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		_ = jr.postHooks[i](pctx)
		cancel()
	}

	for k, expr := range jobDef.Outputs {
		if v, err := EvalString(expr, jr.evalCtx); err == nil {
			res.Outputs[k] = v
		}
	}

	if jr.resolvedSHA == "" {
		jr.setResolvedSHA(gitHeadSHA(ctx, workDir))
	}
	res.Conclusion = jr.jobStatus
	res.SHA = jr.resolvedSHA
	res.ReadsRun = jr.readsRun
	res.Steps = stepResults
	res.Annotations = jr.finalAnnotations()
	res.Summary = jr.finalSummary()
	res.ErrorMsg = truncateUTF8Bytes(res.ErrorMsg, maxJobErrorMsgBytes, "… (truncated)")
	return res
}

func (jr *jobRunner) addAnnotation(a Annotation) {
	if len(jr.anns) >= maxJobAnnotations {
		jr.droppedAnns++
		return
	}
	a.Title = truncateUTF8Bytes(a.Title, maxAnnotationTitleBytes, "…")
	a.File = truncateUTF8Bytes(a.File, maxAnnotationFileBytes, "…")
	a.Message = truncateUTF8Bytes(a.Message, maxAnnotationMessageBytes, "… (truncated)")
	jr.anns = append(jr.anns, a)
}

func (jr *jobRunner) finalAnnotations() []Annotation {
	if jr.droppedAnns == 0 {
		return jr.anns
	}
	out := make([]Annotation, len(jr.anns), len(jr.anns)+1)
	copy(out, jr.anns)
	out = append(out, Annotation{
		Level:   "notice",
		Title:   "annotations truncated",
		Message: fmt.Sprintf("%d additional annotations omitted (limit %d per job); inspect the job log for full output", jr.droppedAnns, maxJobAnnotations),
	})
	return out
}

func (jr *jobRunner) appendSummaryFile(path string) {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() <= 0 {
		return
	}
	if jr.summaryTotalBytes > 0 {
		jr.summaryTotalBytes++ // separator newline between step summaries
	}
	jr.summaryTotalBytes += fi.Size()

	rem := maxJobSummaryBytes - jr.summaryBuf.Len()
	if rem <= 0 {
		jr.summaryTruncated = true
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	needSep := jr.summaryBuf.Len() > 0
	if needSep {
		if rem <= 1 {
			jr.summaryTruncated = true
			return
		}
		jr.summaryBuf.WriteByte('\n')
		rem--
	}
	buf, err := io.ReadAll(io.LimitReader(f, int64(rem)+1))
	if err != nil || len(buf) == 0 {
		return
	}
	if len(buf) > rem {
		jr.summaryTruncated = true
		jr.summaryBuf.Write(buf[:rem])
	} else {
		jr.summaryBuf.Write(buf)
	}
}

func (jr *jobRunner) finalSummary() string {
	if jr.summaryBuf.Len() == 0 {
		return ""
	}
	s := jr.summaryBuf.String()
	if !jr.summaryTruncated {
		return s + "\n"
	}
	suffix := fmt.Sprintf("\n\n… (summary truncated from %d B to %d B; inspect the job log for full output)", jr.summaryTotalBytes, maxJobSummaryBytes)
	if len(suffix) >= maxJobSummaryBytes {
		return cutUTF8Prefix(suffix, maxJobSummaryBytes)
	}
	return cutUTF8Prefix(s, maxJobSummaryBytes-len(suffix)) + suffix
}

func (jr *jobRunner) runStep(ctx context.Context, idx int, step *Step) StepResult {
	name := step.Name
	if name == "" {
		if step.Uses != "" {
			name = step.Uses
		} else {
			first := strings.SplitN(strings.TrimSpace(step.Run), "\n", 2)[0]
			if len(first) > 64 {
				first = first[:64] + "..."
			}
			name = first
		}
	}
	if strings.Contains(name, "${{") {
		if v, err := EvalString(name, jr.evalCtx); err == nil {
			name = v
		}
	}

	sr := StepResult{
		Index:     int32(idx),
		StepID:    step.ID,
		Name:      name,
		Uses:      step.Uses,
		StartedAt: time.Now().UnixMilli(),
	}

	ok, err := EvalCondition(step.If, jr.evalCtx)
	if err != nil || !ok {
		sr.Status = "completed"
		sr.Conclusion = "skipped"
		sr.EndedAt = time.Now().UnixMilli()
		jr.recordStep(sr, "skipped", nil)
		return sr
	}

	jr.printf("##[group]Step %d: %s\n", idx+1, name)
	defer jr.printf("##[endgroup]\n")

	stepCtx := ctx
	var cancel context.CancelFunc
	if stepTimeoutMin := step.TimeoutMinutes.Eval(jr.evalCtx); stepTimeoutMin > 0 {
		stepCtx, cancel = context.WithTimeout(ctx, time.Duration(stepTimeoutMin)*time.Minute)
		defer cancel()
	}

	sf, err := CreateStepFiles(jr.tempDir, idx)
	if err != nil {
		sr.Status = "completed"
		sr.Conclusion = "failure"
		sr.ExitCode = 1
		sr.EndedAt = time.Now().UnixMilli()
		jr.recordStep(sr, "failure", nil)
		return sr
	}

	stepEnv := copyStrMap(jr.jobEnv)
	for k, v := range step.Env {
		ev, _ := EvalString(v, jr.evalCtx)
		stepEnv[k] = ev
	}
	stepEnv["GITHUB_ENV"] = sf.EnvFile
	stepEnv["GITHUB_PATH"] = sf.PathFile
	stepEnv["GITHUB_OUTPUT"] = sf.OutputFile
	stepEnv["GITHUB_STATE"] = sf.StateFile
	stepEnv["GITHUB_STEP_SUMMARY"] = sf.SummaryFile
	if len(jr.extraPath) > 0 {
		stepEnv["PATH"] = strings.Join(jr.extraPath, string(os.PathListSeparator)) + string(os.PathListSeparator) + stepEnv["PATH"]
	}
	for k, v := range jr.stepStates {
		stepEnv["STATE_"+k] = v
	}

	stepEvalCtx := &EvalContext{
		Data:      cloneAnyMap(jr.evalCtx.Data),
		WorkDir:   jr.evalCtx.WorkDir,
		JobStatus: jr.evalCtx.JobStatus,
		Cancelled: jr.evalCtx.Cancelled,
	}
	stepEvalCtx.Data["env"] = strMapToAny(stepEnv)

	stepOutputs := map[string]string{}
	start := time.Now()
	var execErr error

	if step.Uses != "" {
		with := map[string]string{}
		for k, v := range step.With {
			ev, _ := EvalString(v, stepEvalCtx)
			with[k] = ev
		}
		handled, berr := jr.tryBuiltin(stepCtx, step.Uses, with, stepEnv, stepOutputs)
		if handled {
			execErr = berr
		} else {
			execErr = jr.runUsesAction(stepCtx, step.Uses, with, stepEnv, sf, stepOutputs)
		}
	} else if step.Run != "" {
		script, err := EvalString(step.Run, stepEvalCtx)
		if err != nil {
			execErr = err
		} else {
			shell := firstNonEmpty(step.Shell, jr.jobDef.Defaults.Run.Shell, jr.wf.Defaults.Run.Shell, "bash")
			wd := firstNonEmpty(step.WorkingDirectory, jr.jobDef.Defaults.Run.WorkingDirectory, jr.wf.Defaults.Run.WorkingDirectory)
			if wd != "" {
				wd, _ = EvalString(wd, stepEvalCtx)
			}
			execErr = jr.execShell(stepCtx, idx, script, shell, resolveDir(jr.workDir, wd), stepEnv, stepOutputs)
		}
	}

	if envUpd, err := ParseKeyValueFile(sf.EnvFile); err == nil {
		for k, v := range envUpd {
			jr.jobEnv[k] = v
		}
		jr.evalCtx.Data["env"] = strMapToAny(jr.jobEnv)
	}
	if pathAdd, err := ParsePathFile(sf.PathFile); err == nil && len(pathAdd) > 0 {
		jr.extraPath = append(pathAdd, jr.extraPath...)
	}
	if outUpd, err := ParseKeyValueFile(sf.OutputFile); err == nil {
		for k, v := range outUpd {
			stepOutputs[k] = v
		}
	}
	if stUpd, err := ParseKeyValueFile(sf.StateFile); err == nil {
		for k, v := range stUpd {
			jr.stepStates[k] = v
		}
	}
	jr.appendSummaryFile(sf.SummaryFile)

	outcome := "success"
	conclusion := "success"
	exitCode := int32(0)
	if execErr != nil {
		outcome = "failure"
		conclusion = "failure"
		exitCode = 1
		if ee, ok := execErr.(*exec.ExitError); ok {
			exitCode = int32(ee.ExitCode())
		}
		if step.ContinueOnError.Eval(jr.evalCtx, false) {
			conclusion = "success"
		}
		jr.printf("[hotbed/ci] step %q failed (exit=%d): %v\n", name, exitCode, execErr)
	}

	sr.Status = "completed"
	sr.Conclusion = conclusion
	sr.ExitCode = exitCode
	sr.EndedAt = time.Now().UnixMilli()
	sr.DurationMs = time.Since(start).Milliseconds()
	jr.recordStep(sr, outcome, stepOutputs)
	return sr
}

func (jr *jobRunner) recordStep(sr StepResult, outcome string, outputs map[string]string) {
	if sr.StepID != "" {
		jr.stepsData[sr.StepID] = map[string]any{
			"outputs":    strMapToAny(outputs),
			"outcome":    outcome,
			"conclusion": sr.Conclusion,
		}
	}
}

func (jr *jobRunner) tryBuiltin(ctx context.Context, uses string, with, stepEnv, outputs map[string]string) (bool, error) {
	name := uses
	if at := strings.IndexByte(name, '@'); at > 0 {
		name = name[:at]
	}
	home := stepHomeDir(stepEnv)
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "actions/checkout":
		return true, jr.runCheckout(ctx, with)

	case "actions/cache", "actions/cache/restore", "actions/cache/save":
		doRestore := !strings.HasSuffix(strings.ToLower(name), "/save")
		doSave := !strings.HasSuffix(strings.ToLower(name), "/restore")
		key := strings.TrimSpace(with["key"])
		paths, _ := splitActionPaths(with["path"], jr.workDir, home)
		restoreKeys := splitLines(with["restore-keys"])

		exact := false
		if doRestore && key != "" {
			matched, isExact, rerr := jr.restoreCache(ctx, key, restoreKeys, paths)
			if rerr != nil {
				msg := fmt.Sprintf("cache restore failed for %q: %v", key, rerr)
				jr.addAnnotation(Annotation{Level: "warning", Message: msg})
				jr.printf("[hotbed/ci/cache] WARNING: %s\n", msg)
				jr.printf("::warning::%s\n", msg)
				outputs["cache-hit"] = "false"
			} else if isExact {
				exact = true
				outputs["cache-hit"] = "true"
				outputs["cache-matched-key"] = matched
				jr.printf("[hotbed/ci/cache] EXACT HIT %q\n", matched)
			} else if matched != "" {
				outputs["cache-hit"] = "false"
				outputs["cache-matched-key"] = matched
				jr.printf("[hotbed/ci/cache] RESTORE HIT %q (wanted %q)\n", matched, key)
			} else {
				outputs["cache-hit"] = "false"
				jr.printf("[hotbed/ci/cache] MISS %q\n", key)
			}
		}
		if doSave && !doRestore {
			return true, jr.saveCache(ctx, key, paths)
		}
		if doSave && !exact && key != "" && len(paths) > 0 {
			k, ps := key, append([]string(nil), paths...)
			jr.postHooks = append(jr.postHooks, func(pctx context.Context) error {
				if jr.jobStatus == "success" {
					if serr := jr.saveCache(pctx, k, ps); serr != nil {
						if errors.Is(serr, errCacheReadOnly) {
							jr.printf("[hotbed/ci/cache] skipping save for %q: read-only cache scope\n", k)
							return nil
						}
						msg := fmt.Sprintf("cache save failed for %q: %v", k, serr)
						jr.addAnnotation(Annotation{Level: "warning", Message: msg})
						jr.printf("[hotbed/ci/cache] WARNING: %s\n", msg)
						jr.printf("::warning::%s\n", msg)
					}
				}
				return nil
			})
		}
		return true, nil

	case "actions/upload-artifact":
		jr.readsRun = true // An artifact stays with its run.
		artName := firstNonEmpty(with["name"], "artifact")
		ifNoFiles := strings.ToLower(strings.TrimSpace(firstNonEmpty(with["if-no-files-found"], "warn")))
		includes, excludes := splitActionPaths(with["path"], jr.workDir, home)
		files, err := expandArtifactFiles(includes, excludes, jr.workDir)
		if err != nil {
			return true, err
		}
		if len(files) == 0 {
			pathSummary := strings.Join(splitLines(with["path"]), ", ")
			msg := fmt.Sprintf("No files were found with the provided path: %s. No artifacts will be uploaded.", pathSummary)
			switch ifNoFiles {
			case "error":
				return true, errors.New(msg)
			case "ignore":
				jr.printf("[hotbed/ci/artifact] no files found for %q (if-no-files-found=ignore); skipping upload\n", artName)
				return true, nil
			default:
				jr.addAnnotation(Annotation{Level: "warning", Message: msg})
				jr.printf("::warning::%s\n", msg)
				return true, nil
			}
		}
		dest := filepath.Join(jr.artDir, sanitizeKey(artName))
		_ = os.RemoveAll(dest)
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return true, err
		}
		for _, f := range files {
			if err := copyTreeCoW(ctx, f.src, filepath.Join(dest, f.rel)); err != nil {
				return true, err
			}
		}
		if jr.spec.ArtifactBaseURL != "" && jr.spec.ArtifactToken != "" {
			nbytes, err := uploadRemoteArtifact(ctx, jr.spec.ArtifactBaseURL, jr.spec.ArtifactToken, artName, dest)
			if err != nil {
				return true, err
			}
			jr.printf("[hotbed/ci/artifact] uploaded %q (%d files, %d bytes) -> controller R2\n", artName, len(files), nbytes)
		} else {
			jr.printf("[hotbed/ci/artifact] saved %q (%d files) -> %s\n", artName, len(files), dest)
		}
		return true, nil

	case "actions/download-artifact":
		jr.readsRun = true
		artName := firstNonEmpty(with["name"], "artifact")
		dest := resolveActionPath(jr.workDir, home, firstNonEmpty(with["path"], "."))
		src := filepath.Join(jr.artDir, sanitizeKey(artName))
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return true, err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			if jr.spec.ArtifactBaseURL != "" && jr.spec.ArtifactToken != "" {
				if derr := downloadRemoteArtifact(ctx, jr.spec.ArtifactBaseURL, jr.spec.ArtifactToken, artName, dest); derr != nil {
					return true, derr
				}
				jr.printf("[hotbed/ci/artifact] downloaded %q from controller R2 -> %s\n", artName, dest)
				return true, nil
			}
			return true, fmt.Errorf("artifact %q not found: %w", artName, err)
		}
		for _, e := range entries {
			if err := copyTreeCoW(ctx, filepath.Join(src, e.Name()), filepath.Join(dest, e.Name())); err != nil {
				return true, err
			}
		}
		jr.printf("[hotbed/ci/artifact] restored %q -> %s\n", artName, dest)
		return true, nil
	}
	return false, nil
}

// removeCacheTree also handles module directories copied with their original
// read-only modes. Only walk the remaining tree if ordinary removal fails.
func removeCacheTree(dir string) error {
	if err := os.RemoveAll(dir); !errors.Is(err, os.ErrPermission) {
		return err
	}
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		return os.Chmod(p, 0o700)
	}); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func (jr *jobRunner) restoreCache(ctx context.Context, primary string, restoreKeys, paths []string) (string, bool, error) {
	if jr.spec.CacheBaseURL != "" && jr.spec.CacheToken != "" {
		stage, err := os.MkdirTemp(jr.tempDir, "cache-restore-*")
		if err != nil {
			return "", false, fmt.Errorf("create cache restore dir: %w", err)
		}
		defer removeCacheTree(stage)

		matched, isExact, err := downloadRemoteCache(ctx, jr.spec.CacheBaseURL, jr.spec.CacheToken, primary, restoreKeys, stage)
		if err != nil || matched == "" {
			return "", false, err
		}
		if err := jr.applyStagedCache(ctx, stage, paths); err != nil {
			return "", false, err
		}
		return matched, isExact, nil
	}
	return jr.restoreLocalCache(ctx, primary, restoreKeys, paths)
}

func (jr *jobRunner) applyStagedCache(ctx context.Context, base string, paths []string) error {
	for pi, p := range paths {
		src := filepath.Join(base, fmt.Sprintf("p%d", pi))
		if _, err := os.Stat(src); err == nil {
			dst := resolveDir(jr.workDir, p)
			if err := removeCacheTree(dst); err != nil {
				return fmt.Errorf("clear cache target %q: %w", dst, err)
			}
			if err := copyTreeCoW(ctx, src, dst); err != nil {
				return fmt.Errorf("copy restored cache into %q: %w", dst, err)
			}
		}
	}
	return nil
}

func (jr *jobRunner) restoreLocalCache(ctx context.Context, primary string, restoreKeys, paths []string) (string, bool, error) {
	candidates := append([]string{primary}, restoreKeys...)
	entries, err := os.ReadDir(jr.cacheDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	for i, cand := range candidates {
		safe := sanitizeCacheKey(cand)
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if (i == 0 && e.Name() == safe) || (i > 0 && strings.HasPrefix(e.Name(), safe)) {
				base := filepath.Join(jr.cacheDir, e.Name())
				if err := jr.applyStagedCache(ctx, base, paths); err != nil {
					return "", false, err
				}
				return cand, i == 0, nil
			}
		}
	}
	return "", false, nil
}

func (jr *jobRunner) saveCache(ctx context.Context, key string, paths []string) error {
	if key == "" || len(paths) == 0 {
		return nil
	}
	if jr.spec.CacheBaseURL != "" && jr.spec.CacheToken != "" {
		stage, err := os.MkdirTemp(jr.tempDir, "cache-save-*")
		if err != nil {
			return fmt.Errorf("create cache save staging dir: %w", err)
		}
		defer removeCacheTree(stage)

		copied := 0
		for i, p := range paths {
			src := resolveDir(jr.workDir, p)
			if _, err := os.Stat(src); err == nil {
				if err := copyTreeCoW(ctx, src, filepath.Join(stage, fmt.Sprintf("p%d", i))); err != nil {
					return fmt.Errorf("stage cache path %q: %w", src, err)
				}
				copied++
			}
		}
		if copied == 0 {
			jr.printf("[hotbed/ci/cache] skipping save for %q: no matching paths exist\n", key)
			return nil
		}
		nbytes, alreadyExists, err := uploadRemoteCache(ctx, jr.spec.CacheBaseURL, jr.spec.CacheToken, key, stage)
		if err != nil {
			return err
		}
		if alreadyExists {
			jr.printf("[hotbed/ci/cache] key %q already exists in controller R2; skipping upload\n", key)
		} else {
			jr.printf("[hotbed/ci/cache] saved %q (%d bytes) -> controller R2\n", key, nbytes)
		}
		return nil
	}
	return jr.saveLocalCache(ctx, key, paths)
}

func (jr *jobRunner) saveLocalCache(ctx context.Context, key string, paths []string) error {
	if key == "" || len(paths) == 0 {
		return nil
	}
	dest := filepath.Join(jr.cacheDir, sanitizeCacheKey(key))
	if _, err := os.Stat(dest); err == nil {
		return nil
	}
	tmp := dest + ".tmp"
	_ = removeCacheTree(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	for i, p := range paths {
		src := resolveDir(jr.workDir, p)
		if _, err := os.Stat(src); err == nil {
			if err := copyTreeCoW(ctx, src, filepath.Join(tmp, fmt.Sprintf("p%d", i))); err != nil {
				_ = removeCacheTree(tmp)
				return err
			}
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	jr.printf("[hotbed/ci/cache] saved %q -> %s\n", key, dest)
	return nil
}

func (jr *jobRunner) runUsesAction(ctx context.Context, uses string, with, stepEnv map[string]string, sf *StepFiles, stepOutputs map[string]string) error {
	var dir string
	if strings.HasPrefix(uses, "./") || strings.HasPrefix(uses, "../") {
		dir = filepath.Join(jr.workDir, uses)
	} else if strings.HasPrefix(uses, "docker://") {
		img := strings.TrimPrefix(uses, "docker://")
		jr.readsRun = true
		return jr.runDockerAction(ctx, img, nil, with, stepEnv)
	} else {
		var err error
		dir, err = jr.cloneAction(ctx, uses)
		if err != nil {
			return err
		}
	}

	meta, source, err := loadActionMeta(dir)
	if err != nil {
		return err
	}
	jr.readsRun = jr.readsRun || actionReadsRun(uses, source)
	actionEvalCtx := &EvalContext{
		Data:      cloneAnyMap(jr.evalCtx.Data),
		WorkDir:   jr.evalCtx.WorkDir,
		JobStatus: jr.evalCtx.JobStatus,
		Cancelled: jr.evalCtx.Cancelled,
	}
	actionEvalCtx.Data["env"] = strMapToAny(stepEnv)

	provided := make(map[string]struct{}, len(with))
	for k := range with {
		provided[strings.ToLower(k)] = struct{}{}
	}
	inputs := map[string]string{}
	for k, spec := range meta.Inputs {
		if _, ok := provided[strings.ToLower(k)]; ok {
			continue
		}
		if spec.Default != "" {
			ev, err := EvalString(spec.Default, actionEvalCtx)
			if err != nil {
				return fmt.Errorf("action %s input %q default: %w", uses, k, err)
			}
			inputs[k] = ev
		}
	}
	for k, v := range with {
		inputs[k] = v
	}

	using := strings.ToLower(strings.TrimSpace(meta.Runs.Using))
	switch {
	case using == "composite":
		return jr.runCompositeAction(ctx, dir, meta, inputs, stepEnv, sf, stepOutputs)
	case strings.HasPrefix(using, "node"):
		return jr.runNodeAction(ctx, dir, meta, inputs, stepEnv)
	case using == "docker":
		args := make([]string, len(meta.Runs.Args))
		argCtx := &EvalContext{
			Data:      cloneAnyMap(actionEvalCtx.Data),
			WorkDir:   actionEvalCtx.WorkDir,
			JobStatus: actionEvalCtx.JobStatus,
			Cancelled: actionEvalCtx.Cancelled,
		}
		argCtx.Data["inputs"] = strMapToAny(inputs)
		for i, a := range meta.Runs.Args {
			ev, err := EvalString(a, argCtx)
			if err != nil {
				return fmt.Errorf("action %s docker arg %d: %w", uses, i, err)
			}
			args[i] = ev
		}
		return jr.runDockerAction(ctx, strings.TrimPrefix(meta.Runs.Image, "docker://"), args, inputs, stepEnv)
	default:
		return fmt.Errorf("unsupported action runs.using=%q", meta.Runs.Using)
	}
}

func (jr *jobRunner) cloneAction(ctx context.Context, uses string) (string, error) {
	at := strings.LastIndex(uses, "@")
	if at <= 0 {
		return "", fmt.Errorf("invalid action ref %q", uses)
	}
	repoPath, ref := uses[:at], uses[at+1:]
	parts := strings.Split(repoPath, "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("invalid action repo %q", uses)
	}
	dest := filepath.Join(jr.actionDir, sanitizeKey(parts[0]+"-"+parts[1]+"-"+ref))
	if _, err := os.Stat(dest); err != nil {
		if err := os.MkdirAll(jr.actionDir, 0o755); err != nil {
			return "", fmt.Errorf("create action cache dir: %w", err)
		}
		url := fmt.Sprintf("https://github.com/%s/%s.git", parts[0], parts[1])
		cloneFn := jr.cloneActionRef
		if cloneFn == nil {
			cloneFn = cloneActionRef
		}
		backoffs := jr.retryBackoffs
		if backoffs == nil {
			backoffs = checkoutRetryBackoffs
		}
		if err := retryGitOp(ctx, backoffs, func(attempt int, err error) {
			jr.printf("[hotbed/ci] clone action %s failed (attempt %d/%d): %v; retrying\n", uses, attempt, len(backoffs)+1, err)
		}, func() error {
			if _, statErr := os.Stat(dest); statErr == nil {
				return nil
			}
			return cloneFn(ctx, url, ref, dest)
		}); err != nil {
			return "", fmt.Errorf("clone action %s: %w", uses, err)
		}
	}
	if len(parts) > 2 {
		return filepath.Join(dest, filepath.Join(parts[2:]...)), nil
	}
	return dest, nil
}

// cloneActionRef fetches a GitHub Action repo at ref (branch, tag, or commit SHA)
// into a temporary sibling directory and atomically renames it to dest so a
// failed or interrupted fetch never leaves a partial cache directory behind.
func cloneActionRef(ctx context.Context, url, ref, dest string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("empty action ref")
	}
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".clone-*")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmp)
		}
	}()

	if isFullCommitSHA(ref) {
		if err := gitFetchAndCheckoutSHA(ctx, url, ref, tmp); err != nil {
			return err
		}
	} else {
		// Try shallow branch/tag clone first; fall back to SHA fetch for short SHAs.
		if out, err := runGit(ctx, "", "clone", "--depth=1", "--branch", ref, url, tmp); err != nil {
			if !isShortCommitSHA(ref) {
				return fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
			}
			_ = os.RemoveAll(tmp)
			if err := os.MkdirAll(tmp, 0o755); err != nil {
				return err
			}
			if shaErr := gitFetchAndCheckoutSHA(ctx, url, ref, tmp); shaErr != nil {
				return fmt.Errorf("%v (%s); sha fallback: %w", err, strings.TrimSpace(string(out)), shaErr)
			}
		}
	}

	if err := os.Rename(tmp, dest); err != nil {
		// Another concurrent clone may have populated dest first.
		if _, statErr := os.Stat(dest); statErr == nil {
			return nil
		}
		return err
	}
	cleanup = false
	return nil
}

func gitFetchAndCheckoutSHA(ctx context.Context, url, ref, dir string) error {
	if out, err := runGit(ctx, "", "init", "-q", dir); err != nil {
		return fmt.Errorf("git init: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := runGit(ctx, dir, "remote", "add", "origin", url); err != nil {
		return fmt.Errorf("git remote add: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	// GitHub and servers with uploadpack.allowReachableSHA1InWant accept
	// direct shallow SHA fetches; fall back to a full fetch only if the server
	// refuses an unadvertised object or short SHA.
	if _, err := runGit(ctx, dir, "fetch", "--depth=1", "origin", ref); err == nil {
		if out, err := runGit(ctx, dir, "checkout", "--detach", "FETCH_HEAD"); err != nil {
			return fmt.Errorf("git checkout FETCH_HEAD: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if out, err := runGit(ctx, dir, "fetch", "origin"); err != nil {
		return fmt.Errorf("git fetch origin: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := runGit(ctx, dir, "checkout", "--detach", ref); err != nil {
		return fmt.Errorf("git checkout %s: %v (%s)", ref, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func gitEnv(base []string) []string {
	env := append(append([]string(nil), base...), "GIT_TERMINAL_PROMPT=0")
	hasLimit, hasTime := false, false
	for _, kv := range base {
		if strings.HasPrefix(kv, "GIT_HTTP_LOW_SPEED_LIMIT=") {
			hasLimit = true
		} else if strings.HasPrefix(kv, "GIT_HTTP_LOW_SPEED_TIME=") {
			hasTime = true
		}
	}
	// Abort half-open stalled HTTP fetches instead of hanging until job timeout-minutes.
	if !hasLimit {
		env = append(env, "GIT_HTTP_LOW_SPEED_LIMIT=1000")
	}
	if !hasTime {
		env = append(env, "GIT_HTTP_LOW_SPEED_TIME=120")
	}
	return env
}

func runGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	fullArgs := args
	if dir != "" {
		fullArgs = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = gitEnv(os.Environ())
	return cmd.CombinedOutput()
}

var checkoutRetryBackoffs = []time.Duration{2 * time.Second, 5 * time.Second}

func retryGitOp(ctx context.Context, backoffs []time.Duration, onRetry func(attempt int, err error), fn func() error) error {
	var err error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		if err = fn(); err == nil {
			return nil
		}
		if ctx.Err() != nil || attempt == len(backoffs) || isPermanentGitError(err) {
			return err
		}
		if onRetry != nil {
			onRetry(attempt+1, err)
		}
		timer := time.NewTimer(backoffs[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

// isPermanentGitError reports git errors that cannot succeed on retry (such as
// a force-pushed/missing commit SHA or nonexistent ref/repository), avoiding
// redundant full-repo re-fetches and backoff sleeps.
func isPermanentGitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"not our ref",
		"couldn't find remote ref",
		"does not allow request for unadvertised object",
		"repository not found",
		"not a valid object name",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isFullCommitSHA(ref string) bool {
	return (len(ref) == 40 || len(ref) == 64) && isHexString(ref)
}

func isShortCommitSHA(ref string) bool {
	return len(ref) >= 7 && len(ref) < 40 && isHexString(ref)
}

func gitHeadSHA(ctx context.Context, dir string) string {
	if dir == "" {
		return ""
	}
	out, err := runGit(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	sha := strings.TrimSpace(string(out))
	if isFullCommitSHA(sha) {
		return sha
	}
	return ""
}

func gitRemoteRefSHA(ctx context.Context, repoURL, ref string) string {
	repoURL = strings.TrimSpace(repoURL)
	if repoURL == "" {
		return ""
	}
	target := strings.TrimSpace(ref)
	if target == "" {
		target = "HEAD"
	}
	var out []byte
	if err := retryGitOp(ctx, checkoutRetryBackoffs, nil, func() error {
		var gerr error
		out, gerr = runGit(ctx, "", "ls-remote", repoURL, target)
		return gerr
	}); err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 1 && isFullCommitSHA(fields[0]) {
			return fields[0]
		}
	}
	return ""
}

func resolveGitHubRepository(spec JobSpec) string {
	if s := strings.TrimSpace(spec.GitHubRepo); s != "" {
		return s
	}
	if strings.Contains(spec.Repo, "/") {
		return spec.Repo
	}
	if u := strings.TrimSpace(spec.RepoURL); u != "" {
		trimmed := strings.TrimSuffix(u, ".git")
		trimmed = strings.TrimSuffix(trimmed, "/")
		for _, prefix := range []string{"https://github.com/", "http://github.com/", "git@github.com:"} {
			if rest, ok := strings.CutPrefix(trimmed, prefix); ok && strings.Contains(rest, "/") {
				return rest
			}
		}
	}
	return spec.Repo
}

func (jr *jobRunner) setResolvedSHA(sha string) {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return
	}
	jr.resolvedSHA = sha
	jr.jobEnv["GITHUB_SHA"] = sha
	if gh, ok := jr.evalCtx.Data["github"].(map[string]any); ok {
		gh["sha"] = sha
	}
}

func (jr *jobRunner) runCheckout(ctx context.Context, with map[string]string) error {
	checkoutDir := jr.workDir
	if rel := strings.TrimSpace(with["path"]); rel != "" {
		checkoutDir = resolveDir(jr.workDir, rel)
	}
	target := strings.TrimSpace(with["ref"])
	refBranch := ""
	explicitRef := ""
	if target == "" {
		rawRef := strings.TrimSpace(jr.spec.Ref)
		if b, ok := strings.CutPrefix(rawRef, "refs/heads/"); ok {
			refBranch = b
		} else if strings.HasPrefix(rawRef, "refs/") {
			explicitRef = rawRef
		}
		target = strings.TrimSpace(jr.spec.SHA)
	}
	if target == "" {
		target = strings.TrimSpace(jr.spec.Ref)
	}
	fetchDepth := strings.TrimSpace(with["fetch-depth"])

	repoURL := strings.TrimSpace(jr.spec.RepoURL)
	if repo := strings.TrimSpace(with["repository"]); repo != "" && strings.Contains(repo, "/") {
		repoURL = fmt.Sprintf("https://github.com/%s.git", repo)
	}

	// For default pull_request checkouts (no explicit ref/repository override),
	// match GitHub Actions' refs/pull/<N>/merge semantics by merging PR head
	// into GITHUB_BASE_SHA so diffs against github.event.pull_request.base.sha
	// only reflect the PR's changes and never regress base-branch advances.
	prBaseSHA := ""
	prHeadRef := ""
	if strings.TrimSpace(with["ref"]) == "" &&
		strings.TrimSpace(with["repository"]) == "" &&
		jr.spec.Event == "pull_request" &&
		isFullCommitSHA(target) {
		if b := strings.TrimSpace(jr.spec.ExtraEnv["GITHUB_BASE_SHA"]); isFullCommitSHA(b) && !strings.EqualFold(b, target) {
			prBaseSHA = b
			if prNum := strings.TrimSpace(jr.spec.ExtraEnv["GITHUB_PR_NUMBER"]); prNum != "" {
				prHeadRef = "refs/pull/" + prNum + "/head"
			} else if strings.HasPrefix(explicitRef, "refs/pull/") {
				if parts := strings.Split(explicitRef, "/"); len(parts) >= 3 {
					prHeadRef = "refs/pull/" + parts[2] + "/head"
				}
			}
		}
	}

	_, gitErr := os.Stat(filepath.Join(checkoutDir, ".git"))
	if jr.spec.merge != nil {
		// The group checkout already ran before any workflow code.
		if checkoutDir != jr.workDir || with["ref"] != "" || with["repository"] != "" || gitHeadSHA(ctx, checkoutDir) != jr.resolvedSHA {
			return fmt.Errorf("checkout would replace the merge group")
		}
	} else if prBaseSHA != "" {
		if err := jr.checkoutPRMerge(ctx, checkoutDir, repoURL, prBaseSHA, target, prHeadRef, fetchDepth); err != nil {
			return err
		}
	} else if gitErr != nil {
		if repoURL == "" {
			jr.printf("[hotbed/ci/checkout] workspace already prepared (%s)\n", checkoutDir)
			return nil
		}
		if err := os.MkdirAll(checkoutDir, 0o755); err != nil {
			return err
		}
		if out, err := runGit(ctx, "", "init", "-q", checkoutDir); err != nil {
			return fmt.Errorf("git init %s: %v (%s)", checkoutDir, err, strings.TrimSpace(string(out)))
		}
		if out, err := runGit(ctx, checkoutDir, "remote", "add", "origin", repoURL); err != nil {
			return fmt.Errorf("git remote add origin: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		checkedOutFromBundle := false
		if jr.spec.GitBundleURL != "" && isFullCommitSHA(target) {
			if berr := jr.fetchAndCheckoutBundle(ctx, checkoutDir, target); berr == nil {
				checkedOutFromBundle = true
				jr.printf("[hotbed/ci/checkout] checked out unpushed commit %s from uploaded git bundle\n", target)
			} else if strings.Contains(berr.Error(), "does not match requested SHA") {
				return berr
			}
		}
		if !checkedOutFromBundle {
			if err := retryGitOp(ctx, checkoutRetryBackoffs, func(attempt int, err error) {
				jr.printf("[hotbed/ci/checkout] git fetch failed (attempt %d/%d): %v; retrying\n", attempt, len(checkoutRetryBackoffs)+1, err)
			}, func() error {
				return checkoutFetchAndSwitch(ctx, checkoutDir, repoURL, target, refBranch, explicitRef, fetchDepth)
			}); err != nil {
				return err
			}
		}
		jr.printf("[hotbed/ci/checkout] cloned %s into %s\n", repoURL, checkoutDir)
	} else {
		// Warm CoW workspace with .git already present.
		hasOrigin := false
		if _, remErr := runGit(ctx, checkoutDir, "remote", "get-url", "origin"); remErr == nil {
			hasOrigin = true
		}
		if hasOrigin && (fetchDepth == "0" || (target != "" && gitHeadSHA(ctx, checkoutDir) != target)) {
			// If a local git bundle was attached for an unpushed pre-PR commit, try it first
			// so we don't wait on a guaranteed-to-fail origin fetch.
			checkedOutFromBundle := false
			if jr.spec.GitBundleURL != "" && isFullCommitSHA(target) {
				if berr := jr.fetchAndCheckoutBundle(ctx, checkoutDir, target); berr == nil {
					checkedOutFromBundle = true
					jr.printf("[hotbed/ci/checkout] checked out unpushed commit %s from uploaded git bundle\n", target)
				} else if strings.Contains(berr.Error(), "does not match requested SHA") {
					return berr
				} else {
					jr.printf("[hotbed/ci/checkout] git bundle fetch note: %v (falling back to origin)\n", berr)
				}
			}
			if !checkedOutFromBundle {
				if err := retryGitOp(ctx, checkoutRetryBackoffs, func(attempt int, err error) {
					jr.printf("[hotbed/ci/checkout] git fetch failed (attempt %d/%d): %v; retrying\n", attempt, len(checkoutRetryBackoffs)+1, err)
				}, func() error {
					return checkoutFetchAndSwitch(ctx, checkoutDir, repoURL, target, refBranch, explicitRef, fetchDepth)
				}); err != nil {
					if isFullCommitSHA(target) {
						return fmt.Errorf("git checkout target commit %s failed: %w", target, err)
					}
					jr.printf("[hotbed/ci/checkout] git checkout %s skipped/warn: %v\n", target, err)
				}
			}
		} else if !hasOrigin && target != "" && gitHeadSHA(ctx, checkoutDir) != target {
			if out, err := runGit(ctx, checkoutDir, "checkout", "--force", target); err != nil {
				if isFullCommitSHA(target) {
					return fmt.Errorf("git checkout target commit %s failed: %v (%s)", target, err, strings.TrimSpace(string(out)))
				}
				jr.printf("[hotbed/ci/checkout] git checkout %s skipped/warn: %v\n", target, err)
			}
		}
		jr.printf("[hotbed/ci/checkout] workspace already warm via hotbed CoW base (%s)\n", checkoutDir)
	}

	if sub := strings.ToLower(strings.TrimSpace(with["submodules"])); sub == "true" || sub == "recursive" {
		if _, err := os.Stat(filepath.Join(checkoutDir, ".gitmodules")); err == nil {
			args := []string{"submodule", "update", "--init"}
			if sub == "recursive" {
				args = append(args, "--recursive")
			}
			var subOut []byte
			if err := retryGitOp(ctx, checkoutRetryBackoffs, func(attempt int, err error) {
				jr.printf("[hotbed/ci/checkout] submodule update failed (attempt %d/%d): %v; retrying\n", attempt, len(checkoutRetryBackoffs)+1, err)
			}, func() error {
				var gerr error
				subOut, gerr = runGit(ctx, checkoutDir, args...)
				return gerr
			}); err != nil {
				jr.printf("[hotbed/ci/checkout] submodule update warn: %v (%s)\n", err, strings.TrimSpace(string(subOut)))
			}
		}
	}
	if checkoutDir == jr.workDir {
		if sha := gitHeadSHA(ctx, checkoutDir); sha != "" {
			jr.setResolvedSHA(sha)
		}
	}
	return nil
}

// checkoutPRMerge synthesizes the PR merge commit (merging headSHA into baseSHA)
// in checkoutDir, matching GitHub Actions' default refs/pull/<N>/merge checkout
// for pull_request events while staying pinned to the exact webhook base/head SHAs.
func (jr *jobRunner) checkoutPRMerge(ctx context.Context, checkoutDir, repoURL, baseSHA, headSHA, prHeadRef, fetchDepth string) error {
	if _, gitErr := os.Stat(filepath.Join(checkoutDir, ".git")); gitErr != nil {
		if repoURL == "" {
			jr.printf("[hotbed/ci/checkout] workspace already prepared (%s)\n", checkoutDir)
			return nil
		}
		if err := os.MkdirAll(checkoutDir, 0o755); err != nil {
			return err
		}
		if out, err := runGit(ctx, "", "init", "-q", checkoutDir); err != nil {
			return fmt.Errorf("git init %s: %v (%s)", checkoutDir, err, strings.TrimSpace(string(out)))
		}
		if out, err := runGit(ctx, checkoutDir, "remote", "add", "origin", repoURL); err != nil {
			return fmt.Errorf("git remote add origin: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}

	hasOrigin := false
	if _, remErr := runGit(ctx, checkoutDir, "remote", "get-url", "origin"); remErr == nil {
		hasOrigin = true
	}

	if hasOrigin {
		if fetchDepth == "0" {
			args := []string{"fetch", "--prune", "--tags"}
			if _, err := os.Stat(filepath.Join(checkoutDir, ".git", "shallow")); err == nil {
				args = append(args, "--unshallow")
			}
			args = append(args, "origin", "+refs/heads/*:refs/remotes/origin/*")
			if err := retryGitOp(ctx, checkoutRetryBackoffs, func(attempt int, err error) {
				jr.printf("[hotbed/ci/checkout] git fetch failed (attempt %d/%d): %v; retrying\n", attempt, len(checkoutRetryBackoffs)+1, err)
			}, func() error {
				out, err := runGit(ctx, checkoutDir, args...)
				if err != nil {
					return fmt.Errorf("git fetch %s (full): %v (%s)", repoURL, err, strings.TrimSpace(string(out)))
				}
				return nil
			}); err != nil {
				return err
			}
		} else if _, err := os.Stat(filepath.Join(checkoutDir, ".git", "shallow")); err == nil {
			// A shallow checkout cannot reliably find the merge-base between baseSHA and headSHA.
			if err := retryGitOp(ctx, checkoutRetryBackoffs, func(attempt int, err error) {
				jr.printf("[hotbed/ci/checkout] git unshallow failed (attempt %d/%d): %v; retrying\n", attempt, len(checkoutRetryBackoffs)+1, err)
			}, func() error {
				out, err := runGit(ctx, checkoutDir, "fetch", "--unshallow", "origin")
				if err != nil {
					return fmt.Errorf("git fetch --unshallow %s: %v (%s)", repoURL, err, strings.TrimSpace(string(out)))
				}
				return nil
			}); err != nil {
				return err
			}
		}

		ensureCommit := func(sha, fallbackRef string) error {
			if _, err := runGit(ctx, checkoutDir, "--no-lazy-fetch", "cat-file", "-e", sha+"^{commit}"); err == nil {
				return nil
			}
			var lastShaOut string
			lastErr := retryGitOp(ctx, checkoutRetryBackoffs, func(attempt int, err error) {
				jr.printf("[hotbed/ci/checkout] git fetch %s failed (attempt %d/%d): %v; retrying\n", sha[:7], attempt, len(checkoutRetryBackoffs)+1, err)
			}, func() error {
				if out, err := runGit(ctx, checkoutDir, "fetch", "origin", sha); err == nil {
					return nil
				} else {
					lastShaOut = strings.TrimSpace(string(out))
				}
				if fallbackRef != "" {
					if _, ferr := runGit(ctx, checkoutDir, "fetch", "origin", fallbackRef); ferr == nil {
						return nil
					}
				}
				out, ferr := runGit(ctx, checkoutDir, "fetch", "origin", "+refs/heads/*:refs/remotes/origin/*")
				if ferr != nil {
					return fmt.Errorf("git fetch %s (%s): %v (%s)", repoURL, sha, ferr, strings.TrimSpace(string(out)))
				}
				return nil
			})
			if _, err := runGit(ctx, checkoutDir, "--no-lazy-fetch", "cat-file", "-e", sha+"^{commit}"); err != nil {
				if lastErr != nil {
					return fmt.Errorf("commit %s not available after fetching %s: %w", sha, repoURL, lastErr)
				}
				if lastShaOut != "" {
					return fmt.Errorf("commit %s not available after fetching %s (%s)", sha, repoURL, lastShaOut)
				}
				return fmt.Errorf("commit %s not available after fetching %s", sha, repoURL)
			}
			return nil
		}

		if err := ensureCommit(baseSHA, ""); err != nil {
			return err
		}
		if jr.spec.GitBundleURL != "" {
			if berr := jr.fetchBundle(ctx, checkoutDir, headSHA, jr.spec.GitBundleURL, jr.spec.ArtifactToken); berr != nil && strings.Contains(berr.Error(), "does not match requested SHA") {
				return berr
			}
		}
		if err := ensureCommit(headSHA, prHeadRef); err != nil {
			return err
		}
	} else {
		for _, sha := range []string{baseSHA, headSHA} {
			if _, err := runGit(ctx, checkoutDir, "--no-lazy-fetch", "cat-file", "-e", sha+"^{commit}"); err != nil {
				return fmt.Errorf("commit %s not found in local checkout %s", sha, checkoutDir)
			}
		}
	}

	if out, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", baseSHA); err != nil {
		return fmt.Errorf("git checkout PR base %s: %v (%s)", baseSHA, err, strings.TrimSpace(string(out)))
	}
	if out, err := runGit(ctx, checkoutDir,
		"-c", "user.name=Hotbed CI",
		"-c", "user.email=ci@hotbed.invalid",
		"-c", "commit.gpgSign=false",
		"-c", "rerere.enabled=false",
		"merge", "--no-edit", "--no-ff", "--no-verify", headSHA,
	); err != nil {
		_, _ = runGit(ctx, checkoutDir, "merge", "--abort")
		return fmt.Errorf("git merge pull request head %s into base %s: %v (%s)", headSHA, baseSHA, err, strings.TrimSpace(string(out)))
	}
	head := gitHeadSHA(ctx, checkoutDir)
	jr.printf("[hotbed/ci/checkout] merged PR head %s into base %s (HEAD=%s)\n", headSHA, baseSHA, head)
	return nil
}

// fetchAndCheckoutBundle downloads a run-scoped git bundle (uploaded by `hotbed ci run`/`trigger`
// for an unpushed local commit), fetches HEAD from it, verifies the commit SHA matches target
// byte-for-byte, and detaches HEAD at target.
func (jr *jobRunner) fetchAndCheckoutBundle(ctx context.Context, checkoutDir, target string) error {
	if err := jr.fetchBundle(ctx, checkoutDir, target, jr.spec.GitBundleURL, jr.spec.ArtifactToken); err != nil {
		return err
	}
	if out, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", target); err != nil {
		return fmt.Errorf("git checkout %s from bundle: %v (%s)", target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (jr *jobRunner) fetchBundle(ctx context.Context, checkoutDir, target, url, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET git bundle HTTP %d", resp.StatusCode)
	}
	bundleFile := filepath.Join(jr.tempDir, "local-commit.bundle")
	f, err := os.Create(bundleFile)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	// If the checkout lacks the bundle's prerequisite commits, fetch origin first.
	if _, err := runGit(ctx, checkoutDir, "fetch", bundleFile, "HEAD"); err != nil {
		_, _ = runGit(ctx, checkoutDir, "fetch", "origin")
		if out, ferr := runGit(ctx, checkoutDir, "fetch", bundleFile, "HEAD"); ferr != nil {
			return fmt.Errorf("git fetch bundle: %v (%s)", ferr, strings.TrimSpace(string(out)))
		}
	}
	fetchedSHA, err := runGit(ctx, checkoutDir, "rev-parse", "FETCH_HEAD")
	if err != nil {
		return fmt.Errorf("resolve bundle FETCH_HEAD: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(string(fetchedSHA)), strings.TrimSpace(target)) {
		return fmt.Errorf("git bundle HEAD %s does not match requested SHA %s", strings.TrimSpace(string(fetchedSHA)), target)
	}
	return nil
}

// checkoutFetchAndSwitch fetches from origin into checkoutDir, populating
// refs/remotes/origin/* (and all tags when fetchDepth == "0") just like
// GitHub's actions/checkout, then detaches HEAD at target.
func checkoutFetchAndSwitch(ctx context.Context, checkoutDir, repoURL, target, refBranch, explicitRef, fetchDepth string) error {
	if fetchDepth == "0" {
		args := []string{"fetch", "--prune", "--tags"}
		if _, err := os.Stat(filepath.Join(checkoutDir, ".git", "shallow")); err == nil {
			args = append(args, "--unshallow")
		}
		args = append(args, "origin", "+refs/heads/*:refs/remotes/origin/*")
		if out, err := runGit(ctx, checkoutDir, args...); err != nil {
			return fmt.Errorf("git fetch %s (full): %v (%s)", repoURL, err, strings.TrimSpace(string(out)))
		}
		if target == "" {
			_, _ = runGit(ctx, checkoutDir, "remote", "set-head", "origin", "--auto")
		}
		coRef := resolveCheckoutTarget(ctx, checkoutDir, target)
		if coRef == "" && target != "" {
			// Target may be an unadvertised/PR commit SHA not on refs/heads/*.
			if out, err := runGit(ctx, checkoutDir, "fetch", "origin", target); err != nil {
				if explicitRef != "" {
					if out2, ferr := runGit(ctx, checkoutDir, "fetch", "origin", explicitRef); ferr != nil {
						return fmt.Errorf("git fetch %s (%s): %v (%s)", repoURL, explicitRef, ferr, strings.TrimSpace(string(out2)))
					}
					coRef = target
				} else {
					return fmt.Errorf("git fetch %s (%s): %v (%s)", repoURL, target, err, strings.TrimSpace(string(out)))
				}
			} else {
				coRef = "FETCH_HEAD"
			}
		}
		if coRef == "" {
			coRef = "FETCH_HEAD"
		}
		if out, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", coRef); err != nil {
			return fmt.Errorf("git checkout %s: %v (%s)", coRef, err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	depth := "1"
	if fetchDepth != "" {
		depth = fetchDepth
	}
	switch {
	case target == "":
		if out, err := runGit(ctx, checkoutDir, "fetch", "--depth="+depth, "origin", "HEAD"); err != nil {
			return fmt.Errorf("git fetch %s (HEAD): %v (%s)", repoURL, err, strings.TrimSpace(string(out)))
		}
		if out, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", "FETCH_HEAD"); err != nil {
			return fmt.Errorf("git checkout FETCH_HEAD: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	case strings.HasPrefix(target, "refs/heads/"):
		branch := strings.TrimPrefix(target, "refs/heads/")
		refspec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", branch, branch)
		if out, err := runGit(ctx, checkoutDir, "fetch", "--depth="+depth, "origin", refspec); err != nil {
			return fmt.Errorf("git fetch %s (%s): %v (%s)", repoURL, target, err, strings.TrimSpace(string(out)))
		}
		if out, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", "refs/remotes/origin/"+branch); err != nil {
			return fmt.Errorf("git checkout origin/%s: %v (%s)", branch, err, strings.TrimSpace(string(out)))
		}
	case isFullCommitSHA(target):
		if refBranch != "" {
			refspec := fmt.Sprintf("+%s:refs/remotes/origin/%s", target, refBranch)
			if _, err := runGit(ctx, checkoutDir, "fetch", "--depth="+depth, "origin", refspec); err == nil {
				if out, cerr := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", "refs/remotes/origin/"+refBranch); cerr != nil {
					return fmt.Errorf("git checkout origin/%s: %v (%s)", refBranch, cerr, strings.TrimSpace(string(out)))
				}
				return nil
			}
		}
		if _, err := runGit(ctx, checkoutDir, "fetch", "--depth="+depth, "origin", target); err != nil {
			if explicitRef != "" {
				if _, perr := runGit(ctx, checkoutDir, "fetch", "--depth="+depth, "origin", explicitRef); perr == nil {
					if out, cerr := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", target); cerr == nil {
						return nil
					} else if out2, cerr2 := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", "FETCH_HEAD"); cerr2 != nil {
						return fmt.Errorf("git checkout %s: %v (%s / %s)", target, cerr2, strings.TrimSpace(string(out)), strings.TrimSpace(string(out2)))
					}
					return nil
				}
			}
			if out, ferr := runGit(ctx, checkoutDir, "fetch", "origin"); ferr != nil {
				return fmt.Errorf("git fetch %s (%s): %v (%s)", repoURL, target, ferr, strings.TrimSpace(string(out)))
			}
			if out, cerr := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", target); cerr != nil {
				return fmt.Errorf("git checkout %s: %v (%s)", target, cerr, strings.TrimSpace(string(out)))
			}
			return nil
		}
		if out, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", "FETCH_HEAD"); err != nil {
			return fmt.Errorf("git checkout FETCH_HEAD: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	default:
		refspec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", target, target)
		if _, err := runGit(ctx, checkoutDir, "fetch", "--depth="+depth, "origin", refspec); err == nil {
			if out, cerr := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", "refs/remotes/origin/"+target); cerr != nil {
				return fmt.Errorf("git checkout origin/%s: %v (%s)", target, cerr, strings.TrimSpace(string(out)))
			}
			return nil
		}
		if out, err := runGit(ctx, checkoutDir, "fetch", "--depth="+depth, "origin", target); err != nil {
			return fmt.Errorf("git fetch %s (%s): %v (%s)", repoURL, target, err, strings.TrimSpace(string(out)))
		}
		if out, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", "FETCH_HEAD"); err != nil {
			return fmt.Errorf("git checkout FETCH_HEAD: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func resolveCheckoutTarget(ctx context.Context, dir, target string) string {
	candidates := []string{}
	if target == "" {
		candidates = append(candidates, "refs/remotes/origin/HEAD", "refs/remotes/origin/main", "refs/remotes/origin/master")
	} else if branch, ok := strings.CutPrefix(target, "refs/heads/"); ok {
		candidates = append(candidates, "refs/remotes/origin/"+branch, target)
	} else {
		candidates = append(candidates, "refs/remotes/origin/"+target, target)
	}
	for _, c := range candidates {
		if _, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", c+"^{commit}"); err == nil {
			return c
		}
	}
	return ""
}

func loadActionMeta(dir string) (*ActionMeta, []byte, error) {
	for _, n := range []string{"action.yml", "action.yaml"} {
		if data, err := os.ReadFile(filepath.Join(dir, n)); err == nil {
			var m ActionMeta
			if err := yaml.Unmarshal(data, &m); err != nil {
				return nil, nil, err
			}
			return &m, data, nil
		}
	}
	return nil, nil, fmt.Errorf("no action.yml found in %s", dir)
}

func (jr *jobRunner) runCompositeAction(ctx context.Context, actionDir string, meta *ActionMeta, inputs, parentEnv map[string]string, sf *StepFiles, stepOutputs map[string]string) error {
	prevInputs := jr.evalCtx.Data["inputs"]
	jr.evalCtx.Data["inputs"] = strMapToAny(inputs)
	defer func() { jr.evalCtx.Data["inputs"] = prevInputs }()

	subSteps := map[string]any{}
	for i, sub := range meta.Runs.Steps {
		subCtx := &EvalContext{
			Data:      cloneAnyMap(jr.evalCtx.Data),
			WorkDir:   jr.workDir,
			JobStatus: jr.evalCtx.JobStatus,
			Cancelled: jr.evalCtx.Cancelled,
		}
		subCtx.Data["steps"] = subSteps
		if ok, err := EvalCondition(sub.If, subCtx); err != nil || !ok {
			continue
		}
		subEnv := copyStrMap(parentEnv)
		for k, v := range sub.Env {
			ev, _ := EvalString(v, subCtx)
			subEnv[k] = ev
		}
		subEnv["GITHUB_ACTION_PATH"] = actionDir
		subCtx.Data["env"] = strMapToAny(subEnv)
		subOut := map[string]string{}
		if sub.Run != "" {
			script, err := EvalString(sub.Run, subCtx)
			if err != nil {
				return err
			}
			sh := firstNonEmpty(sub.Shell, "bash")
			subContinue := sub.ContinueOnError.Eval(subCtx, false)
			if err := jr.execShell(ctx, i, script, sh, resolveDir(jr.workDir, sub.WorkingDirectory), subEnv, subOut); err != nil && !subContinue {
				return err
			}
			if outUpd, err := ParseKeyValueFile(sf.OutputFile); err == nil {
				for k, v := range outUpd {
					subOut[k] = v
				}
			}
		} else if sub.Uses != "" {
			subWith := map[string]string{}
			for k, v := range sub.With {
				ev, _ := EvalString(v, subCtx)
				subWith[k] = ev
			}
			subContinue := sub.ContinueOnError.Eval(subCtx, false)
			if handled, err := jr.tryBuiltin(ctx, sub.Uses, subWith, subEnv, subOut); handled {
				if err != nil && !subContinue {
					return err
				}
			} else if err := jr.runUsesAction(ctx, sub.Uses, subWith, subEnv, sf, subOut); err != nil && !subContinue {
				return err
			}
		}
		if sub.ID != "" {
			subSteps[sub.ID] = map[string]any{"outputs": strMapToAny(subOut), "outcome": "success", "conclusion": "success"}
		}
	}
	outCtx := &EvalContext{Data: cloneAnyMap(jr.evalCtx.Data), WorkDir: jr.workDir, JobStatus: jr.evalCtx.JobStatus}
	outCtx.Data["steps"] = subSteps
	for k, spec := range meta.Outputs {
		if spec.Value != "" {
			v, _ := EvalString(spec.Value, outCtx)
			stepOutputs[k] = v
		}
	}
	return nil
}

func (jr *jobRunner) runNodeAction(ctx context.Context, actionDir string, meta *ActionMeta, inputs, baseEnv map[string]string) error {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		return fmt.Errorf("node binary required for action %s: %w", meta.Name, err)
	}
	env := copyStrMap(baseEnv)
	for k, v := range inputs {
		env["INPUT_"+strings.ToUpper(strings.ReplaceAll(k, " ", "_"))] = v
	}
	env["GITHUB_ACTION_PATH"] = actionDir

	runJS := func(rctx context.Context, rel string, withLatestState bool) error {
		if rel == "" {
			return nil
		}
		runEnv := copyStrMap(env)
		if withLatestState {
			for k, v := range jr.jobEnv {
				runEnv[k] = v
			}
			if len(jr.extraPath) > 0 {
				runEnv["PATH"] = strings.Join(jr.extraPath, string(os.PathListSeparator)) + string(os.PathListSeparator) + runEnv["PATH"]
			}
			for k, v := range jr.stepStates {
				runEnv["STATE_"+k] = v
			}
		}
		cmd := exec.CommandContext(rctx, nodeBin, filepath.Join(actionDir, rel))
		cmd.Dir = jr.workDir
		return jr.runCmd(rctx, cmd, runEnv, nil)
	}
	if meta.Runs.Pre != "" {
		runPre := true
		if preIf := strings.TrimSpace(meta.Runs.PreIf); preIf != "" {
			if ok, err := EvalCondition(preIf, jr.evalCtx); err != nil || !ok {
				runPre = false
			}
		}
		if runPre {
			if err := runJS(ctx, meta.Runs.Pre, false); err != nil {
				return err
			}
		}
	}
	if meta.Runs.Post != "" {
		postRel := meta.Runs.Post
		postIf := strings.TrimSpace(meta.Runs.PostIf)
		jr.postHooks = append(jr.postHooks, func(pctx context.Context) error {
			if postIf != "" {
				if ok, err := EvalCondition(postIf, jr.evalCtx); err != nil || !ok {
					return nil
				}
			}
			return runJS(pctx, postRel, true)
		})
	}
	return runJS(ctx, meta.Runs.Main, false)
}

func (jr *jobRunner) runDockerAction(ctx context.Context, image string, args []string, inputs, baseEnv map[string]string) error {
	dockerArgs := []string{"run", "--rm", "-v", jr.workDir + ":/github/workspace", "-w", "/github/workspace"}
	for k, v := range inputs {
		dockerArgs = append(dockerArgs, "-e", "INPUT_"+strings.ToUpper(strings.ReplaceAll(k, " ", "_"))+"="+v)
	}
	dockerArgs = append(dockerArgs, image)
	dockerArgs = append(dockerArgs, args...)
	cmd := exec.CommandContext(ctx, "docker", dockerArgs...)
	cmd.Dir = jr.workDir
	return jr.runCmd(ctx, cmd, baseEnv, nil)
}

func (jr *jobRunner) execShell(ctx context.Context, idx int, script, shell, workDir string, env, stepOutputs map[string]string) error {
	scriptPath := filepath.Join(jr.tempDir, fmt.Sprintf("run-%03d-%d.sh", idx, time.Now().UnixNano()%10000))
	if err := os.WriteFile(scriptPath, []byte(script+"\n"), 0o700); err != nil {
		return err
	}
	shellArgs := buildShellCommand(shell, scriptPath)
	cmd := exec.CommandContext(ctx, shellArgs[0], shellArgs[1:]...)
	cmd.Dir = workDir
	return jr.runCmd(ctx, cmd, env, stepOutputs)
}

func (jr *jobRunner) runCmd(ctx context.Context, cmd *exec.Cmd, env, stepOutputs map[string]string) error {
	cmd.Env = flattenEnv(env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pgid := cmd.Process.Pid
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		time.Sleep(150 * time.Millisecond)
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}

	outR, outW, err := os.Pipe()
	if err != nil {
		return err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return err
	}
	cmd.Stdout = outW
	cmd.Stderr = errW

	if err := cmd.Start(); err != nil {
		_ = outR.Close()
		_ = outW.Close()
		_ = errR.Close()
		_ = errW.Close()
		return err
	}
	// Close the parent's write ends immediately so pipes reach EOF as soon as
	// the child (and any descendants holding the FDs) exit.
	_ = outW.Close()
	_ = errW.Close()

	var stopToken string
	var tokMu sync.Mutex
	var wg sync.WaitGroup
	pump := func(r io.Reader, dst io.Writer) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			tokMu.Lock()
			if wc, isCmd := ParseWorkflowCommand(line, stopToken); isCmd {
				switch wc.Name {
				case "stop-commands":
					stopToken = wc.Message
				case "__resume-commands__":
					stopToken = ""
				case "add-mask":
					jr.masker.Add(wc.Message)
				case "save-state":
					if n := wc.Params["name"]; n != "" {
						jr.stepStates[n] = wc.Message
					}
				case "set-output":
					if n := wc.Params["name"]; n != "" && stepOutputs != nil {
						stepOutputs[n] = wc.Message
					}
				case "error", "warning", "notice":
					jr.addAnnotation(Annotation{
						Level:   wc.Name,
						Title:   wc.Params["title"],
						Message: jr.masker.Mask(wc.Message),
						File:    wc.Params["file"],
						Line:    parseIntParam(wc.Params, "line"),
						Col:     parseIntParam(wc.Params, "col"),
					})
				}
			}
			tokMu.Unlock()

			jr.outMu.Lock()
			_, _ = fmt.Fprintln(dst, jr.masker.Mask(line))
			jr.outMu.Unlock()
		}
	}
	wg.Add(2)
	go pump(outR, jr.stdout)
	go pump(errR, jr.stderr)

	// Wait on the direct child process first rather than pipe EOF: cmd.Stdout
	// and cmd.Stderr are *os.File values, so Wait returns as soon as the step's
	// main process exits even if a background descendant inherited the pipes.
	waitErr := cmd.Wait()

	drained := make(chan struct{})
	go func() {
		wg.Wait()
		close(drained)
	}()
	timer := time.NewTimer(stepPipeDrainGrace)
	select {
	case <-drained:
		timer.Stop()
	case <-timer.C:
		// A background descendant kept stdout/stderr open past step exit.
		// Closing the read ends wakes the netpoller-backed pipes cleanly so
		// the pump goroutines exit without killing intentional cross-step
		// daemons (e.g. sccache or a background test server).
		_ = outR.Close()
		_ = errR.Close()
		<-drained
	}
	_ = outR.Close()
	_ = errR.Close()
	return waitErr
}

func (jr *jobRunner) printf(format string, args ...any) {
	jr.outMu.Lock()
	defer jr.outMu.Unlock()
	_, _ = fmt.Fprint(jr.stdout, jr.masker.Mask(fmt.Sprintf(format, args...)))
}

func buildGitHubEvent(spec JobSpec, resolvedSHA string, resolvedInputs map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range spec.EventPayload {
		out[k] = v
	}
	if spec.Event == "pull_request" {
		if _, ok := out["pull_request"]; !ok {
			prNum, _ := strconv.Atoi(spec.ExtraEnv["GITHUB_PR_NUMBER"])
			headSHA := spec.ExtraEnv["GITHUB_HEAD_SHA"]
			if headSHA == "" {
				headSHA = resolvedSHA
			}
			action := spec.ExtraEnv["GITHUB_EVENT_ACTION"]
			if action == "" {
				action = "synchronize"
			}
			out["action"] = action
			out["number"] = prNum
			out["pull_request"] = map[string]any{
				"number": prNum,
				"draft":  spec.ExtraEnv["GITHUB_PR_DRAFT"] == "true",
				"base": map[string]any{
					"ref": spec.ExtraEnv["GITHUB_BASE_REF"],
					"sha": spec.ExtraEnv["GITHUB_BASE_SHA"],
				},
				"head": map[string]any{
					"ref": spec.ExtraEnv["GITHUB_HEAD_REF"],
					"sha": headSHA,
				},
			}
		}
	} else if spec.Event == "push" && len(out) == 0 {
		out["ref"] = spec.Ref
		out["before"] = spec.ExtraEnv["GITHUB_EVENT_BEFORE"]
		out["after"] = resolvedSHA
	} else if spec.Event == "workflow_dispatch" && len(resolvedInputs) > 0 {
		if _, ok := out["inputs"]; !ok {
			strInputs := make(map[string]any, len(resolvedInputs))
			for k, v := range resolvedInputs {
				strInputs[k] = toString(v)
			}
			out["inputs"] = strInputs
		}
	}
	return out
}

func resolveGitHubURLs(repoURL string) (serverURL, apiURL, graphqlURL string) {
	serverURL = "https://github.com"
	apiURL = "https://api.github.com"
	graphqlURL = "https://api.github.com/graphql"
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return serverURL, apiURL, graphqlURL
	}
	if strings.EqualFold(u.Hostname(), "github.com") {
		return serverURL, apiURL, graphqlURL
	}
	serverURL = u.Scheme + "://" + u.Host
	apiURL = serverURL + "/api/v3"
	graphqlURL = serverURL + "/api/graphql"
	return serverURL, apiURL, graphqlURL
}

func buildJobEnv(spec JobSpec, wfName, ghRepo, repoOwner, serverURL, apiURL, graphqlURL, workDir, tempDir, toolCacheDir, eventPath string) map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			k := kv[:eq]
			if k == "HOTBED_CI_JOB_SPEC" {
				continue
			}
			env[k] = kv[eq+1:]
		}
	}
	env["CI"] = "true"
	env["HOTBED_CI"] = "true"
	env["GITHUB_ACTIONS"] = "true"
	env["GITHUB_WORKFLOW"] = wfName
	env["GITHUB_RUN_ID"] = spec.RunID
	env["GITHUB_JOB"] = spec.JobKey
	env["GITHUB_REPOSITORY"] = ghRepo
	if repoOwner != "" {
		env["GITHUB_REPOSITORY_OWNER"] = repoOwner
	}
	env["GITHUB_SERVER_URL"] = serverURL
	env["GITHUB_API_URL"] = apiURL
	env["GITHUB_GRAPHQL_URL"] = graphqlURL
	env["GITHUB_REF"] = spec.Ref
	env["GITHUB_REF_NAME"] = strings.TrimPrefix(strings.TrimPrefix(spec.Ref, "refs/heads/"), "refs/tags/")
	env["GITHUB_SHA"] = spec.SHA
	env["GITHUB_EVENT_NAME"] = spec.Event
	env["GITHUB_EVENT_PATH"] = eventPath
	env["GITHUB_ACTOR"] = spec.Actor
	env["GITHUB_WORKSPACE"] = workDir
	env["RUNNER_OS"] = runnerOS()
	env["RUNNER_ARCH"] = runnerArch()
	env["RUNNER_NAME"] = "hotbed"
	env["RUNNER_TEMP"] = tempDir
	env["RUNNER_TOOL_CACHE"] = toolCacheDir
	env["RUNNER_WORKSPACE"] = filepath.Dir(workDir)
	// Ensure USER/LOGNAME match the process's actual UID (like GitHub Actions
	// runners where $USER == id -un) so steps using `sudo chown "$USER"` or
	// `sudo setfacl -m "u:$USER:rw"` never see an empty or mismatched $USER (#16093).
	if u, err := user.LookupId(strconv.Itoa(os.Getuid())); err == nil && u.Username != "" {
		env["USER"] = u.Username
		env["LOGNAME"] = u.Username
	} else if u, err := user.Current(); err == nil && u.Username != "" {
		env["USER"] = u.Username
		env["LOGNAME"] = u.Username
	}
	return env
}

func buildShellCommand(shell, scriptPath string) []string {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "", "bash":
		return []string{"bash", "-e", "-o", "pipefail", scriptPath}
	case "sh":
		return []string{"sh", "-e", scriptPath}
	case "python", "python3":
		return []string{"python3", scriptPath}
	case "pwsh":
		return []string{"pwsh", "-File", scriptPath}
	default:
		if strings.Contains(shell, "{0}") {
			return strings.Fields(strings.ReplaceAll(shell, "{0}", scriptPath))
		}
		return []string{shell, scriptPath}
	}
}

func copyTreeCoW(ctx context.Context, src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return copyFile(src, dst, info.Mode())
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "cp", "-cR", src, dst)
	case "linux":
		cmd = exec.CommandContext(ctx, "cp", "-a", "--reflink=auto", src, dst)
	}
	if cmd != nil && cmd.Run() == nil {
		return nil
	}
	parent := filepath.Dir(dst)
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	var dirs directoryModes
	err = filepath.Walk(src, func(p string, fi os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if fi.IsDir() {
			return dirs.mkdir(root, filepath.Join(filepath.Base(dst), rel), fi.Mode().Perm())
		}
		return copyFile(p, target, fi.Mode())
	})
	return errors.Join(err, dirs.finish(parent))
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	if closeErr := out.Close(); cerr == nil {
		return closeErr
	}
	return cerr
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func sanitizeKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), "_.")
	if res == "" {
		return "default"
	}
	return res
}

func resolveDir(base, rel string) string {
	if rel == "" {
		return base
	}
	if filepath.IsAbs(rel) {
		return rel
	}
	return filepath.Join(base, rel)
}

func flattenEnv(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func copyStrMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func strMapToAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func max32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}

func runnerOS() string {
	switch runtime.GOOS {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return "Linux"
	}
}

func runnerArch() string {
	// The static runner stays native while its shell, actions and tools
	// execute inside the ARM64 root.
	if os.Getenv("HOTBED_EMULATED_ARCH") == "arm64" {
		return "ARM64"
	}
	switch runtime.GOARCH {
	case "amd64":
		return "X64"
	case "arm64":
		return "ARM64"
	default:
		return strings.ToUpper(runtime.GOARCH)
	}
}

// seedToolCacheFromPath populates RUNNER_TOOL_CACHE with symlinks to Go and
// self-contained Node installations already present on PATH (e.g. from a
// Hotbed VM base setup step), so actions/setup-go and actions/setup-node get
// instant local tool-cache hits instead of re-downloading tarballs every job.
func seedToolCacheFromPath(ctx context.Context, toolCacheDir string) {
	arch := strings.ToLower(runnerArch())
	seedToolCacheGo(ctx, toolCacheDir, arch)
	opt := ""
	if runtime.GOOS == "darwin" {
		opt = "/opt/homebrew/opt"
	}
	seedToolCacheNode(ctx, toolCacheDir, arch, opt)
}

func seedToolCacheEntry(toolCacheDir, tool, version, arch, targetDir string) {
	if tool == "" || version == "" || arch == "" || targetDir == "" {
		return
	}
	// Normalize two-part versions like "1.27" -> "1.27.0" for @actions/tool-cache semver matching.
	if strings.Count(version, ".") == 1 {
		version += ".0"
	}
	verDir := filepath.Join(toolCacheDir, tool, version)
	linkPath := filepath.Join(verDir, arch)
	completePath := filepath.Join(verDir, arch+".complete")
	if _, err := os.Lstat(linkPath); err == nil {
		return
	}
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		return
	}
	if err := os.Symlink(targetDir, linkPath); err != nil {
		return
	}
	_ = os.WriteFile(completePath, nil, 0o644)
}

func seedToolCacheGo(ctx context.Context, toolCacheDir, arch string) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, goBin, "env", "GOVERSION", "GOROOT").Output()
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return
	}
	goversion := strings.TrimSpace(lines[0])
	goroot := strings.TrimSpace(lines[1])
	if !strings.HasPrefix(goversion, "go") || goroot == "" {
		return
	}
	ver := strings.TrimPrefix(goversion, "go")
	if _, err := os.Stat(filepath.Join(goroot, "bin", "go")); err != nil {
		return
	}
	seedToolCacheEntry(toolCacheDir, "go", ver, arch, goroot)
}

func seedToolCacheNode(ctx context.Context, toolCacheDir, arch, opt string) {
	if nodeBin, err := exec.LookPath("node"); err == nil {
		seedNodeBinary(ctx, toolCacheDir, arch, nodeBin)
	}
	// Homebrew keeps versioned Node formulae off PATH. setup-node can
	// select a different installed major without downloading it again.
	if opt != "" {
		bins, _ := filepath.Glob(filepath.Join(opt, "node@[0-9]*", "bin", "node"))
		for _, bin := range bins {
			seedNodeBinary(ctx, toolCacheDir, arch, bin)
		}
	}
}

func seedNodeBinary(ctx context.Context, toolCacheDir, arch, nodeBin string) {
	realNode, err := filepath.EvalSymlinks(nodeBin)
	if err != nil {
		return
	}
	binDir := filepath.Dir(realNode)
	if filepath.Base(binDir) != "bin" {
		return
	}
	prefix := filepath.Dir(binDir)
	// Only seed self-contained prefixes (e.g. /work/.hotbed/node), never system trees.
	switch prefix {
	case "/", "/usr", "/usr/local", "/opt/homebrew":
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, realNode, "-v").Output()
	if err != nil {
		return
	}
	ver := strings.TrimPrefix(strings.TrimSpace(string(out)), "v")
	if ver == "" {
		return
	}
	seedToolCacheEntry(toolCacheDir, "node", ver, arch, prefix)
}
