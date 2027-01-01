package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/falsimmount"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

type falsimCmd struct {
	Explore     falsimExploreCmd     `cmd:"" help:"Run L0 bare-metal Falsim cluster exploration (optionally sharded across bare-metal nodes)."`
	Run         falsimRunCmd         `cmd:"" help:"Run a single deterministic L0 Falsim cluster execution."`
	ReplayRepro falsimReplayReproCmd `cmd:"" name:"replay-repro" help:"Replay an archived Falsim repro.json artifact on L0 bare metal (resolving cladefs-snap:// rootfs references)."`
	Status      falsimStatusCmd      `cmd:"" help:"Inspect a Falsim run's state, shards, progress, and artifacts."`
	Ls          falsimLsCmd          `cmd:"" aliases:"list" help:"List recent Falsim runs."`
	Cancel      falsimCancelCmd      `cmd:"" help:"Cancel an in-progress Falsim run and all its active shards."`
	Download    falsimDownloadCmd    `cmd:"" help:"Download an archived artifact (report.json, report.html, repro.json, recordings.tar.zst) from a Falsim run."`
	Mount       falsimMountCmd       `cmd:"" help:"Publish a portable directory for Falsim file, directory and disk mounts."`
	Rootfs      falsimRootfsCmd      `cmd:"" help:"Manage immutable CladeFS rootfs snapshots for L0 Falsim runs."`
}

type falsimRootfsCmd struct {
	Sync    falsimRootfsSyncCmd    `cmd:"" help:"Incrementally sync a rootfs staging directory into an immutable CladeFS snapshot."`
	Publish falsimRootfsPublishCmd `cmd:"" help:"Publish a raw .ext4 or .erofs rootfs image as an immutable CladeFS snapshot."`
	Show    falsimRootfsShowCmd    `cmd:"" aliases:"get" help:"Resolve a rootfs snapshot by ID or latest (project, name)."`
	Ls      falsimRootfsLsCmd      `cmd:"" aliases:"list" help:"List immutable CladeFS rootfs snapshots."`
	Rm      falsimRootfsRmCmd      `cmd:"" aliases:"delete" help:"Delete a rootfs snapshot record."`
}

type falsimCommonFlags struct {
	controllerClient
	Project        string `short:"p" env:"HOTBED_PROJECT" help:"Project name (defaults to HOTBED_PROJECT or active session's project)."`
	Session        string `short:"s" env:"HOTBED_SESSION" help:"Session ID to associate with this run."`
	Spec           string `required:"" help:"Path to Falsim ClusterSpecFile JSON (- for stdin)."`
	OptionsFile    string `help:"Path to JSON file with ExploreRequestParams / run options."`
	OptionsJSON    string `name:"options-json" help:"Inline JSON with ExploreRequestParams / run options."`
	RootSnapshot   string `help:"Optional snapshot ID or variant name; replaces any node.root matching 'cladefs-snap://latest' or empty."`
	Arch           string `default:"amd64" help:"Target bare-metal CPU architecture."`
	Node           string `help:"Pin execution to a specific bare-metal node hostname or ID."`
	Mem            string `help:"Memory reservation per shard (e.g. 4G, 8192M)."`
	CPUs           int32  `name:"cpus" help:"Parallel worker jobs hint per shard (0 = auto)."`
	Timeout        string `help:"Hard wall-clock timeout (e.g. 15m, 1h)."`
	FalsimOverride string `help:"Override L0 falsim binary as URL,SHA256 or VERSION,URL,SHA256."`
	KernelOverride string `help:"Override L0 guest vmlinux as URL,SHA256 or VERSION,URL,SHA256."`
	InitrdOverride string `help:"Override L0 guest initrd as URL,SHA256 or VERSION,URL,SHA256."`
	ReportOut      string `help:"Download report.json to this local path when --wait completes."`
	Wait           bool   `default:"true" negatable:"" help:"Wait for the run to complete and stream progress (use --no-wait to detach)."`
}

type falsimExploreCmd struct {
	falsimCommonFlags
	Shards           int32    `default:"1" help:"Number of parallel shards across L0 bare-metal nodes."`
	Mode             string   `help:"Exploration mode (guided or flat)."`
	Branches         *int     `help:"Maximum exploration branches (total across shards)."`
	TimeBudget       string   `help:"Exploration time budget (e.g. 5m, 30m)."`
	SampleMs         *int64   `help:"Coverage sampling interval in virtual milliseconds."`
	Jobs             *int     `help:"Per-shard Falsim worker threads."`
	Seed             *uint64  `help:"Base RNG seed."`
	Epoch            *uint64  `help:"Deterministic guest Unix epoch timestamp (seconds)."`
	MemMiB           *int     `name:"mem-mib" help:"Guest VM memory in MiB."`
	Cores            *int     `help:"Guest VM vCPUs."`
	MaxVirtualMs     *int64   `help:"Maximum virtual time per branch (ms)."`
	Nemesis          bool     `help:"Enable network/clock/process nemesis faults."`
	Buggify          bool     `help:"Enable buggify fault injection."`
	All              bool     `help:"Keep exploring after the first failure."`
	Minimize         bool     `help:"Minimize discovered failure reproducers."`
	StrictProperties bool     `help:"Fail on unmet property checks."`
	RecordFailure    bool     `help:"Record keyframes/logs for failing branches."`
	SchedFuzzPPM     *uint32  `name:"sched-fuzz-ppm" help:"Deterministic guest kernel scheduler perturbation rate in ppm (0..=1000000)."`
	TriggerProbe     []string `name:"trigger-probe" help:"Watched probe/syscall name triggering targeted fault forks (repeatable)."`
	KnownProbesFile  string   `help:"Path to JSON array of pre-extracted guest probe names."`
	ReportHTML       string   `name:"report-html" help:"Request and download report.html to this path."`
	ReproOut         string   `help:"Request and download repro.json to this path."`
	KnownProbes      []string `hidden:""`
}

func (c *falsimExploreCmd) Exec(ctx context.Context, d deps) (any, error) {
	return c.executeFalsimRun(ctx, d, "explore")
}

type falsimRunCmd struct {
	falsimCommonFlags
	Seed         *uint64 `help:"Deterministic RNG seed."`
	Schedule     *uint64 `help:"Deterministic schedule seed."`
	Epoch        *uint64 `help:"Deterministic guest Unix epoch timestamp (seconds)."`
	MemMiB       *int    `name:"mem-mib" help:"Guest VM memory in MiB."`
	Cores        *int    `help:"Guest VM vCPUs."`
	MaxVirtualMs *int64  `help:"Maximum virtual time (ms)."`
	Nemesis      bool    `help:"Enable nemesis faults."`
	Buggify      bool    `help:"Enable buggify fault injection."`
}

func (c *falsimRunCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	specJSON, err := loadSpecJSON(ctx, cl, d, c.Spec, c.Project, c.RootSnapshot)
	if err != nil {
		return nil, err
	}
	opts, err := loadBaseOptions(d, c.OptionsFile, c.OptionsJSON)
	if err != nil {
		return nil, err
	}
	if c.Seed != nil {
		opts["seed"] = *c.Seed
	}
	if c.Schedule != nil {
		opts["schedule"] = *c.Schedule
	}
	if c.Epoch != nil {
		opts["epoch"] = *c.Epoch
	}
	if c.MemMiB != nil {
		opts["mem_mib"] = *c.MemMiB
	}
	if c.Cores != nil {
		opts["cores"] = *c.Cores
	}
	if c.MaxVirtualMs != nil {
		opts["max_virtual_ms"] = *c.MaxVirtualMs
	}
	if c.Nemesis {
		opts["nemesis_enabled"] = true
	}
	if c.Buggify {
		opts["buggify"] = true
	}
	req, err := c.buildStartRequest(ctx, d, "run", specJSON, opts, 1, nil, false, false)
	if err != nil {
		return nil, err
	}
	run, err := cl.falsim.StartFalsimRun(ctx, req)
	if err != nil {
		return nil, err
	}
	if !c.Wait {
		return run, nil
	}
	run, err = c.waitFalsimRun(ctx, cl, d, run)
	if err != nil {
		return nil, err
	}
	if c.ReportOut != "" {
		if err := c.downloadRunArtifact(ctx, d, run, "report.json", c.ReportOut, run.GetState() == "completed"); err != nil {
			return nil, err
		}
	}
	if err := falsimTerminalError(run); err != nil {
		return nil, err
	}
	return run, nil
}

type falsimReplayReproCmd struct {
	falsimCommonFlags
	Record bool `help:"Record full keyframes into FALSIM_HOME/clusters/ when the failure reproduces."`
}

func (c *falsimReplayReproCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	specJSON, err := loadSpecJSON(ctx, cl, d, c.Spec, c.Project, c.RootSnapshot)
	if err != nil {
		return nil, err
	}
	opts, err := loadBaseOptions(d, c.OptionsFile, c.OptionsJSON)
	if err != nil {
		return nil, err
	}
	if c.Record {
		opts["record"] = true
	}
	req, err := c.buildStartRequest(ctx, d, "replay-repro", specJSON, opts, 1, nil, false, false)
	if err != nil {
		return nil, err
	}
	run, err := cl.falsim.StartFalsimRun(ctx, req)
	if err != nil {
		return nil, err
	}
	if !c.Wait {
		return run, nil
	}
	run, err = c.waitFalsimRun(ctx, cl, d, run)
	if err != nil {
		return nil, err
	}
	if c.ReportOut != "" {
		if err := c.downloadRunArtifact(ctx, d, run, "report.json", c.ReportOut, run.GetState() == "completed"); err != nil {
			return nil, err
		}
	}
	if err := falsimTerminalError(run); err != nil {
		return nil, err
	}
	return run, nil
}

func (c *falsimExploreCmd) executeFalsimRun(ctx context.Context, d deps, kind string) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	specJSON, err := loadSpecJSON(ctx, cl, d, c.Spec, c.Project, c.RootSnapshot)
	if err != nil {
		return nil, err
	}
	opts, err := loadBaseOptions(d, c.OptionsFile, c.OptionsJSON)
	if err != nil {
		return nil, err
	}
	if c.Mode != "" {
		opts["mode"] = c.Mode
	}
	if c.Branches != nil {
		opts["branches"] = *c.Branches
	}
	if c.TimeBudget != "" {
		dur, err := time.ParseDuration(c.TimeBudget)
		if err != nil || dur <= 0 {
			return nil, api.Errorf(api.CodeInvalidArgs, "invalid --time-budget %q", c.TimeBudget)
		}
		opts["time_budget_ms"] = dur.Milliseconds()
	}
	if c.SampleMs != nil {
		opts["sample_ms"] = *c.SampleMs
	}
	if c.Jobs != nil {
		opts["jobs"] = *c.Jobs
	}
	if c.Seed != nil {
		opts["seed"] = *c.Seed
	}
	if c.Epoch != nil {
		opts["epoch"] = *c.Epoch
	}
	if c.MemMiB != nil {
		opts["mem_mib"] = *c.MemMiB
	}
	if c.Cores != nil {
		opts["cores"] = *c.Cores
	}
	if c.MaxVirtualMs != nil {
		opts["max_virtual_ms"] = *c.MaxVirtualMs
	}
	if c.Nemesis {
		opts["nemesis_enabled"] = true
	}
	if c.Buggify {
		opts["buggify"] = true
	}
	if c.All {
		opts["all"] = true
	}
	if c.Minimize {
		opts["minimize"] = true
	}
	if c.StrictProperties {
		opts["strict_properties"] = true
	}
	if c.RecordFailure {
		opts["record_failure"] = true
	}
	if c.SchedFuzzPPM != nil && *c.SchedFuzzPPM > 0 {
		opts["sched_fuzz_ppm"] = *c.SchedFuzzPPM
	}
	if len(c.TriggerProbe) > 0 {
		opts["trigger_probes"] = slices.Clone(c.TriggerProbe)
	}

	knownProbes := slices.Clone(c.KnownProbes)
	if c.KnownProbesFile != "" {
		raw, err := d.readFile(c.KnownProbesFile)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "read --known-probes-file: %v", err)
		}
		var parsed []string
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "parse --known-probes-file as JSON string array: %v", err)
		}
		knownProbes = append(knownProbes, parsed...)
	}

	shards := c.Shards
	if shards <= 0 {
		shards = 1
	}
	req, err := c.buildStartRequest(ctx, d, kind, specJSON, opts, shards, knownProbes, c.ReportHTML != "", c.ReproOut != "")
	if err != nil {
		return nil, err
	}
	run, err := cl.falsim.StartFalsimRun(ctx, req)
	if err != nil {
		return nil, err
	}
	if !c.Wait {
		return run, nil
	}
	run, err = c.waitFalsimRun(ctx, cl, d, run)
	if err != nil {
		return nil, err
	}
	completed := run.GetState() == "completed"
	if c.ReportOut != "" {
		if err := c.downloadRunArtifact(ctx, d, run, "report.json", c.ReportOut, completed); err != nil {
			return nil, err
		}
	}
	if c.ReportHTML != "" {
		if err := c.downloadRunArtifact(ctx, d, run, "report.html", c.ReportHTML, completed); err != nil {
			return nil, err
		}
	}
	if c.ReproOut != "" {
		// repro.json is only produced when a failure was discovered, so optional on pass.
		if err := c.downloadRunArtifact(ctx, d, run, "repro.json", c.ReproOut, false); err != nil {
			return nil, err
		}
	}
	if err := falsimTerminalError(run); err != nil {
		return nil, err
	}
	return run, nil
}

func (c *falsimCommonFlags) buildStartRequest(
	ctx context.Context,
	d deps,
	kind, specJSON string,
	opts map[string]any,
	shards int32,
	knownProbes []string,
	wantHTML, wantRepro bool,
) (*pb.StartFalsimRunRequest, error) {
	var memBytes int64
	if strings.TrimSpace(c.Mem) != "" {
		n, err := parseSize(c.Mem)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "invalid --mem %q: %v", c.Mem, err)
		}
		memBytes = n
	}
	var timeoutSecs int32
	if strings.TrimSpace(c.Timeout) != "" {
		dur, err := time.ParseDuration(c.Timeout)
		if err != nil || dur <= 0 {
			return nil, api.Errorf(api.CodeInvalidArgs, "invalid --timeout %q", c.Timeout)
		}
		timeoutSecs = int32((dur + time.Second - 1) / time.Second)
	}
	override, err := parseFalsimOverrides(c.FalsimOverride, c.KernelOverride, c.InitrdOverride)
	if err != nil {
		return nil, err
	}
	var optsJSON string
	if len(opts) > 0 {
		b, err := json.Marshal(opts)
		if err != nil {
			return nil, err
		}
		optsJSON = string(b)
	}
	sessionID := c.Session
	if sessionID == "" {
		if b, _, err := (sessionFlag{}).lookupBinding(ctx, d); err == nil {
			sessionID = b.ID
		}
	}
	return &pb.StartFalsimRunRequest{
		Project:        c.Project,
		SessionId:      sessionID,
		Kind:           kind,
		SpecJson:       specJSON,
		OptionsJson:    optsJSON,
		KnownProbes:    knownProbes,
		Shards:         shards,
		Arch:           c.Arch,
		Node:           c.Node,
		MemBytes:       memBytes,
		Cpus:           c.CPUs,
		TimeoutSeconds: timeoutSecs,
		Override:       override,
		WantReportHtml: wantHTML,
		WantRepro:      wantRepro,
	}, nil
}

func (c *falsimCommonFlags) waitFalsimRun(ctx context.Context, cl clients, d deps, run *pb.FalsimRun) (*pb.FalsimRun, error) {
	lastStatus := ""
	for {
		switch run.GetState() {
		case "completed", "failed", "cancelled":
			return run, nil
		}
		if !d.output.machine() && d.stderr != nil {
			if st := run.GetProgress().GetStatus(); st != "" && st != lastStatus {
				fmt.Fprintf(d.stderr, "falsim %s [%s]: %s\n", run.GetId(), run.GetState(), st)
				lastStatus = st
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		next, err := cl.falsim.GetFalsimRun(ctx, &pb.GetFalsimRunRequest{Id: run.GetId()})
		if err != nil {
			return nil, err
		}
		run = next
	}
}

func falsimTerminalError(run *pb.FalsimRun) error {
	switch run.GetState() {
	case "failed":
		msg := run.GetError()
		if msg == "" {
			msg = "falsim run failed"
		}
		return api.Errorf(api.CodeInternal, "falsim run %s failed: %s", run.GetId(), msg)
	case "cancelled":
		msg := run.GetError()
		if msg == "" {
			msg = "cancelled"
		}
		return api.Errorf(api.CodeCommandStopped, "falsim run %s cancelled: %s", run.GetId(), msg)
	case "completed":
		// Even when orchestration completed and artifacts were downloaded, return
		// non-zero if the simulation report itself recorded failed branches, unmet
		// strict properties, or a negative verdict (#8088).
		if reason := falsimSummaryFailureReason(run.GetSummaryJson()); reason != "" {
			return api.Errorf(api.CodeInternal, "falsim run %s reported failure: %s", run.GetId(), reason)
		}
		return nil
	default:
		return nil
	}
}

func falsimSummaryFailureReason(summaryJSON string) string {
	if strings.TrimSpace(summaryJSON) == "" {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(summaryJSON))
	dec.UseNumber()
	var s map[string]any
	if err := dec.Decode(&s); err != nil {
		return ""
	}
	// Handle both string verdict ("failed" / "fail" / "error" from explore) and
	// tagged object ClusterVerdict ({"state":"failed","reasons":[...]} from cluster run) (#8126).
	switch v := s["verdict"].(type) {
	case string:
		lv := strings.ToLower(v)
		if lv == "fail" || lv == "failed" || lv == "error" || lv == "unfinished" {
			if msg, _ := s["error"].(string); msg != "" {
				return fmt.Sprintf("verdict=%s (%s)", v, msg)
			}
			return fmt.Sprintf("verdict=%s", v)
		}
	case map[string]any:
		state, _ := v["state"].(string)
		ls := strings.ToLower(state)
		if ls == "fail" || ls == "failed" || ls == "error" || ls == "unfinished" {
			var reasons []string
			if rawReasons, ok := v["reasons"].([]any); ok {
				for _, r := range rawReasons {
					if str, ok := r.(string); ok && str != "" {
						reasons = append(reasons, str)
					}
				}
			}
			if len(reasons) > 0 {
				return fmt.Sprintf("verdict=%s (%s)", state, strings.Join(reasons, "; "))
			}
			return fmt.Sprintf("verdict=%s", state)
		}
	}
	if n, ok := s["failed"].(json.Number); ok {
		if v, err := n.Int64(); err == nil && v > 0 {
			return fmt.Sprintf("%d failed branch(es)", v)
		}
	}
	// Only treat unmet_properties as a failure when Falsim flagged properties_failed
	// (strict properties mode); non-strict explorations report unmet_properties with verdict="passed" (#8127).
	if pf, ok := s["properties_failed"].(bool); ok && pf {
		if unmet, ok := s["unmet_properties"].([]any); ok && len(unmet) > 0 {
			return fmt.Sprintf("%d unmet property check(s) (strict)", len(unmet))
		}
		return "strict property check(s) failed"
	}
	// replay-repro reports {"reproduced": bool, "passed": bool, "failure_reasons": [...]} (#8128).
	if reproduced, ok := s["reproduced"].(bool); ok && !reproduced {
		if passed, _ := s["passed"].(bool); passed {
			return "reproducer did not reproduce expected failure (passed)"
		}
		return "reproducer produced a different failure than expected"
	}
	if ar, _ := s["aborted_reason"].(string); ar != "" {
		return "aborted: " + ar
	}
	return ""
}

func findRunArtifact(run *pb.FalsimRun, name string) *pb.FalsimArtifact {
	for _, a := range run.GetArtifacts() {
		if a.GetName() == name {
			return a
		}
	}
	for _, s := range run.GetShards() {
		for _, a := range s.GetArtifacts() {
			if a.GetName() == name {
				return a
			}
		}
	}
	return nil
}

func (c *falsimCommonFlags) downloadRunArtifact(ctx context.Context, d deps, run *pb.FalsimRun, name, dst string, required bool) error {
	found := findRunArtifact(run, name)
	if found == nil {
		if required {
			return api.Errorf(api.CodeNotFound, "completed falsim run %s did not produce requested artifact %q", run.GetId(), name)
		}
		return nil
	}
	_, err := c.downloadFalsimArtifact(ctx, d, run, found, dst)
	return err
}

func (f controllerClient) downloadFalsimArtifact(ctx context.Context, d deps, run *pb.FalsimRun, art *pb.FalsimArtifact, dst string) (int64, error) {
	base, err := api.ControllerBaseURL(f.Controller)
	if err != nil {
		return 0, err
	}
	path := art.GetPath()
	if path == "" {
		path = "/falsim-artifacts/" + run.GetId() + "/" + art.GetName()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return 0, err
	}
	if tok := run.GetArtifactToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if err := f.authorize(ctx, d, req.Header); err != nil {
		return 0, err
	}
	hc := d.stream
	if hc == nil {
		hc = d.http
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, api.Errorf(api.CodeInternal, "GET %s: %s (%s)", path, resp.Status, strings.TrimSpace(string(body)))
	}
	if dir := filepath.Dir(dst); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	}
	out, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	return n, nil
}

type falsimStatusCmd struct {
	controllerClient
	ID string `arg:"" help:"Falsim run ID (fsim-...)."`
}

func (c *falsimStatusCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.falsim.GetFalsimRun(ctx, &pb.GetFalsimRunRequest{Id: c.ID})
}

type falsimLsCmd struct {
	controllerClient
	Project string `short:"p" env:"HOTBED_PROJECT" help:"Filter by project."`
	Session string `short:"s" help:"Filter by session ID."`
	State   string `help:"Filter by state (queued, running, merging, completed, failed, cancelled)."`
	Limit   int32  `short:"n" default:"20" help:"Maximum runs to return."`
}

func (c *falsimLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.falsim.ListFalsimRuns(ctx, &pb.ListFalsimRunsRequest{
		Project:   c.Project,
		SessionId: c.Session,
		State:     c.State,
		Limit:     c.Limit,
	})
}

type falsimCancelCmd struct {
	controllerClient
	ID string `arg:"" help:"Falsim run ID (fsim-...)."`
}

func (c *falsimCancelCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.falsim.CancelFalsimRun(ctx, &pb.CancelFalsimRunRequest{Id: c.ID})
}

type falsimDownloadCmd struct {
	controllerClient
	ID   string `arg:"" help:"Falsim run ID (fsim-...)."`
	Name string `arg:"" help:"Artifact name (e.g. report.json, report.html, repro.json, recordings.tar.zst)."`
	Out  string `short:"o" help:"Destination file path (defaults to ./<name>)."`
}

type falsimDownloadResult struct {
	RunID     string `json:"runId"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
}

func (c *falsimDownloadCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	run, err := cl.falsim.GetFalsimRun(ctx, &pb.GetFalsimRunRequest{Id: c.ID})
	if err != nil {
		return nil, err
	}
	art := findRunArtifact(run, c.Name)
	if art == nil {
		return nil, api.Errorf(api.CodeNotFound, "run %s has no artifact %q", c.ID, c.Name)
	}
	dst := c.Out
	if dst == "" {
		dst = filepath.Base(c.Name)
	}
	n, err := c.downloadFalsimArtifact(ctx, d, run, art, dst)
	if err != nil {
		return nil, err
	}
	return falsimDownloadResult{
		RunID:     c.ID,
		Name:      c.Name,
		Path:      dst,
		SizeBytes: n,
	}, nil
}

type falsimRootfsSyncCmd struct {
	controllerClient
	Project string `short:"p" env:"HOTBED_PROJECT" help:"Project owning the rootfs snapshot."`
	Name    string `required:"" help:"Rootfs variant name (e.g. cladefs-falsim-base)."`
	Dir     string `required:"" help:"Local staging directory to sync into an immutable CladeFS ext4 snapshot."`
	SizeMiB int32  `name:"size-mib" default:"512" help:"Target ext4 image size in MiB."`
	Arch    string `default:"amd64" help:"Target node architecture for building the snapshot."`
	Node    string `help:"Pin snapshot build to a specific node."`
}

func (c *falsimRootfsSyncCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	entries, err := scanRootfsDir(c.Dir)
	if err != nil {
		return nil, err
	}
	plan, err := cl.falsim.PlanFalsimRootfs(ctx, &pb.PlanFalsimRootfsRequest{
		Project: c.Project,
		Name:    c.Name,
		SizeMib: c.SizeMiB,
		Files:   entries,
	})
	if err != nil {
		return nil, err
	}
	if plan.GetUpToDate() && plan.GetSnapshot() != nil {
		return plan.GetSnapshot(), nil
	}
	// Spool delta tar to a temp file so large cold rootfs syncs never buffer
	// hundreds of MiB in CLI memory, and stream via R2 multipart if > 64 MiB (#8066).
	tarFile, tarSize, err := buildDeltaTarFile(c.Dir, plan.GetUploadPaths())
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tarFile) }()

	commitReq := &pb.CommitFalsimRootfsRequest{
		Project:        c.Project,
		Name:           c.Name,
		SizeMib:        c.SizeMiB,
		BaseSnapshotId: plan.GetBaseSnapshotId(),
		Files:          entries,
		DeletePaths:    plan.GetDeletePaths(),
		ManifestSha256: plan.GetManifestSha256(),
		Arch:           c.Arch,
		Node:           c.Node,
	}
	const maxInlineTar = 4 << 20
	if tarSize > 0 && plan.GetUploadUrl() != "" {
		tf, oerr := os.Open(tarFile)
		if oerr != nil {
			return nil, oerr
		}
		uerr := c.uploadStagedRootfsPayload(ctx, d, plan.GetUploadUrl(), plan.GetUploadToken(), tf, tarSize)
		_ = tf.Close()
		if uerr != nil {
			return nil, uerr
		}
		commitReq.PayloadUrl = plan.GetUploadUrl()
		commitReq.PayloadToken = plan.GetUploadToken()
	} else if tarSize > maxInlineTar {
		return nil, api.Errorf(api.CodeInvalidArgs, "rootfs delta tar (%d bytes) exceeds inline limit and controller provided no upload_url", tarSize)
	} else if tarSize > 0 {
		raw, rerr := os.ReadFile(tarFile)
		if rerr != nil {
			return nil, rerr
		}
		commitReq.TarData = raw
	}
	// Use d.stream (no 35s response-header timeout) for the potentially multi-minute build/sync RPC (#8069).
	longCl, err := c.clients(d.stream)
	if err != nil {
		return nil, err
	}
	commitCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	return longCl.falsim.CommitFalsimRootfs(commitCtx, commitReq)
}

type falsimRootfsPublishCmd struct {
	controllerClient
	Project string `short:"p" env:"HOTBED_PROJECT" help:"Project owning the rootfs snapshot."`
	Name    string `required:"" help:"Rootfs variant name."`
	Image   string `required:"" help:"Path to raw .ext4 or .erofs rootfs image file."`
	Format  string `help:"Raw image format (ext4 or erofs; inferred from extension when omitted)."`
	Arch    string `default:"amd64" help:"Target node architecture."`
	Node    string `help:"Pin snapshot import to a specific node."`
}

func (c *falsimRootfsPublishCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(c.Image)
	if err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "open --image %q: %v", c.Image, err)
	}
	defer f.Close()
	h := sha256.New()
	sizeBytes, err := io.Copy(h, f)
	if err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "hash --image %q: %v", c.Image, err)
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	format := strings.ToLower(strings.TrimSpace(c.Format))
	if format == "" {
		switch strings.ToLower(filepath.Ext(c.Image)) {
		case ".erofs":
			format = "erofs"
		case ".ext4", ".img":
			format = "ext4"
		default:
			format = "erofs"
		}
	}

	// Request a staged R2 upload URL so large raw images stream straight to R2
	// instead of crossing the 16 MiB worker WebSocket tunnel.
	plan, err := cl.falsim.PlanFalsimRootfs(ctx, &pb.PlanFalsimRootfsRequest{
		Project:        c.Project,
		Name:           c.Name,
		RawImageFormat: format,
	})
	if err != nil {
		return nil, err
	}
	commitReq := &pb.CommitFalsimRootfsRequest{
		Project:        c.Project,
		Name:           c.Name,
		ManifestSha256: digest,
		RawImageFormat: format,
		SizeBytes:      sizeBytes,
		Arch:           c.Arch,
		Node:           c.Node,
	}
	if plan.GetUploadUrl() != "" {
		if err := c.uploadStagedRootfsPayload(ctx, d, plan.GetUploadUrl(), plan.GetUploadToken(), f, sizeBytes); err != nil {
			return nil, err
		}
		commitReq.PayloadUrl = plan.GetUploadUrl()
		commitReq.PayloadToken = plan.GetUploadToken()
	} else {
		raw, rerr := io.ReadAll(f)
		if rerr != nil {
			return nil, rerr
		}
		commitReq.TarData = raw
	}
	longCl, err := c.clients(d.stream)
	if err != nil {
		return nil, err
	}
	commitCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	return longCl.falsim.CommitFalsimRootfs(commitCtx, commitReq)
}

const (
	cliMultipartThreshold = 64 << 20
	cliMultipartChunkSize = 32 << 20
)

func (f controllerClient) uploadStagedRootfsPayload(ctx context.Context, d deps, uploadURL, token string, body io.Reader, contentLength int64) error {
	hc := d.stream
	if hc == nil {
		hc = d.http
	}
	if contentLength > cliMultipartThreshold {
		return uploadStagedMultipart(ctx, hc, uploadURL, token, body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, body)
	if err != nil {
		return err
	}
	req.ContentLength = contentLength
	req.Header.Set("Content-Type", "application/octet-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return api.Errorf(api.CodeInternal, "PUT %s: %s (%s)", uploadURL, resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func uploadStagedMultipart(ctx context.Context, hc *http.Client, uploadURL, token string, r io.Reader) error {
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL+"?action=create", nil)
	if err != nil {
		return err
	}
	createReq.Header.Set("Content-Type", "application/octet-stream")
	if token != "" {
		createReq.Header.Set("Authorization", "Bearer "+token)
	}
	cResp, err := hc.Do(createReq)
	if err != nil {
		return err
	}
	var created struct {
		UploadID string `json:"uploadId"`
	}
	decErr := json.NewDecoder(cResp.Body).Decode(&created)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK || decErr != nil || created.UploadID == "" {
		return api.Errorf(api.CodeInternal, "create multipart upload %s: status=%s err=%v", uploadURL, cResp.Status, decErr)
	}
	abortUpload := func() {
		aCtx, aCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer aCancel()
		if req, err := http.NewRequestWithContext(aCtx, http.MethodDelete, uploadURL+"?uploadId="+neturl.QueryEscape(created.UploadID), nil); err == nil {
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			if resp, err := hc.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
	}

	type mpPart struct {
		PartNumber int    `json:"partNumber"`
		ETag       string `json:"etag"`
	}
	var parts []mpPart
	buf := make([]byte, cliMultipartChunkSize)
	for partNum := 1; ; partNum++ {
		n, rerr := io.ReadFull(r, buf)
		if n == 0 && rerr == io.EOF {
			break
		}
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			abortUpload()
			return rerr
		}
		pURL := fmt.Sprintf("%s?uploadId=%s&partNumber=%d", uploadURL, neturl.QueryEscape(created.UploadID), partNum)
		pReq, err := http.NewRequestWithContext(ctx, http.MethodPut, pURL, bytes.NewReader(buf[:n]))
		if err != nil {
			abortUpload()
			return err
		}
		pReq.ContentLength = int64(n)
		if token != "" {
			pReq.Header.Set("Authorization", "Bearer "+token)
		}
		pResp, err := hc.Do(pReq)
		if err != nil {
			abortUpload()
			return err
		}
		var pr struct {
			PartNumber int    `json:"partNumber"`
			ETag       string `json:"etag"`
		}
		perr := json.NewDecoder(pResp.Body).Decode(&pr)
		_ = pResp.Body.Close()
		if pResp.StatusCode != http.StatusOK || perr != nil || pr.ETag == "" {
			abortUpload()
			return api.Errorf(api.CodeInternal, "upload part %d of %s: status=%s err=%v", partNum, uploadURL, pResp.Status, perr)
		}
		parts = append(parts, mpPart{PartNumber: pr.PartNumber, ETag: pr.ETag})
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
	}
	body, _ := json.Marshal(map[string]any{"parts": parts})
	compReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL+"?action=complete&uploadId="+neturl.QueryEscape(created.UploadID), bytes.NewReader(body))
	if err != nil {
		abortUpload()
		return err
	}
	compReq.Header.Set("Content-Type", "application/json")
	if token != "" {
		compReq.Header.Set("Authorization", "Bearer "+token)
	}
	compResp, err := hc.Do(compReq)
	if err != nil {
		abortUpload()
		return err
	}
	defer compResp.Body.Close()
	if compResp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(compResp.Body, 512))
		return api.Errorf(api.CodeInternal, "complete multipart %s: %s (%s)", uploadURL, compResp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

type falsimRootfsShowCmd struct {
	controllerClient
	Ref     string `arg:"" optional:"" help:"Snapshot ID (fsnap-...), cladefs-snap://<id>, or variant name."`
	Project string `short:"p" env:"HOTBED_PROJECT" help:"Project name when looking up by variant name."`
	Name    string `help:"Rootfs variant name when looking up latest snapshot."`
}

func (c *falsimRootfsShowCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	req := &pb.GetFalsimRootfsRequest{Project: c.Project, Name: c.Name}
	if strings.HasPrefix(c.Ref, "fsnap-") || strings.HasPrefix(c.Ref, "cladefs-snap://") {
		req.Id = c.Ref
	} else if c.Ref != "" && req.Name == "" {
		req.Name = c.Ref
	}
	return cl.falsim.GetFalsimRootfs(ctx, req)
}

type falsimRootfsLsCmd struct {
	controllerClient
	Project string `short:"p" env:"HOTBED_PROJECT" help:"Filter by project."`
	Name    string `help:"Filter by rootfs variant name."`
	Limit   int32  `short:"n" default:"50" help:"Maximum snapshots to return."`
}

func (c *falsimRootfsLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.falsim.ListFalsimRootfs(ctx, &pb.ListFalsimRootfsRequest{
		Project: c.Project,
		Name:    c.Name,
		Limit:   c.Limit,
	})
}

type falsimRootfsRmCmd struct {
	controllerClient
	ID string `arg:"" help:"Snapshot ID (fsnap-...)."`
}

func (c *falsimRootfsRmCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.falsim.DeleteFalsimRootfs(ctx, &pb.DeleteFalsimRootfsRequest{Id: c.ID})
}

func loadSpecJSON(ctx context.Context, cl clients, d deps, specPath, project, rootSnapshot string) (string, error) {
	var raw []byte
	var err error
	if specPath == "-" {
		raw, err = io.ReadAll(d.stdin)
	} else {
		raw, err = d.readFile(specPath)
	}
	if err != nil {
		return "", api.Errorf(api.CodeInvalidArgs, "read --spec %q: %v", specPath, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var spec map[string]any
	if err := dec.Decode(&spec); err != nil {
		return "", api.Errorf(api.CodeInvalidArgs, "parse --spec JSON: %v", err)
	}
	if rootSnapshot != "" {
		var resolved *pb.FalsimRootfsSnapshot
		if strings.HasPrefix(rootSnapshot, "fsnap-") || strings.HasPrefix(rootSnapshot, "cladefs-snap://") {
			resolved, err = cl.falsim.GetFalsimRootfs(ctx, &pb.GetFalsimRootfsRequest{Id: rootSnapshot})
		} else {
			resolved, err = cl.falsim.GetFalsimRootfs(ctx, &pb.GetFalsimRootfsRequest{Project: project, Name: rootSnapshot})
		}
		if err != nil {
			return "", err
		}
		if nodes, ok := spec["nodes"].([]any); ok {
			for _, nAny := range nodes {
				node, ok := nAny.(map[string]any)
				if !ok {
					continue
				}
				rootVal, _ := node["root"].(string)
				if rootVal == "" || rootVal == "cladefs-snap://latest" {
					node["root"] = resolved.GetRootRef()
					if resolved.GetRootHash() != "" {
						node["root_hash"] = resolved.GetRootHash()
					}
				}
			}
		}
		out, err := json.Marshal(spec)
		if err != nil {
			return "", err
		}
		return string(out), nil
	}
	return string(raw), nil
}

func loadBaseOptions(d deps, file, inline string) (map[string]any, error) {
	opts := map[string]any{}
	if file != "" {
		raw, err := d.readFile(file)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "read --options-file: %v", err)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&opts); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "parse --options-file JSON: %v", err)
		}
	}
	if inline != "" {
		dec := json.NewDecoder(strings.NewReader(inline))
		dec.UseNumber()
		if err := dec.Decode(&opts); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "parse --options-json: %v", err)
		}
	}
	return opts, nil
}

func parseFalsimOverrides(binSpec, kernelSpec, initrdSpec string) (*pb.FalsimArtifactOverride, error) {
	if binSpec == "" && kernelSpec == "" && initrdSpec == "" {
		return nil, nil
	}
	parseOne := func(flagName, raw string) (*pb.ManagedArtifact, error) {
		if strings.TrimSpace(raw) == "" {
			return nil, nil
		}
		parts := strings.Split(raw, ",")
		switch len(parts) {
		case 2:
			return &pb.ManagedArtifact{Url: strings.TrimSpace(parts[0]), Sha256: strings.TrimSpace(parts[1])}, nil
		case 3:
			return &pb.ManagedArtifact{Version: strings.TrimSpace(parts[0]), Url: strings.TrimSpace(parts[1]), Sha256: strings.TrimSpace(parts[2])}, nil
		default:
			return nil, api.Errorf(api.CodeInvalidArgs, "%s must be URL,SHA256 or VERSION,URL,SHA256", flagName)
		}
	}
	binArt, err := parseOne("--falsim-override", binSpec)
	if err != nil {
		return nil, err
	}
	kernelArt, err := parseOne("--kernel-override", kernelSpec)
	if err != nil {
		return nil, err
	}
	initrdArt, err := parseOne("--initrd-override", initrdSpec)
	if err != nil {
		return nil, err
	}
	return &pb.FalsimArtifactOverride{
		Falsim: binArt,
		Kernel: kernelArt,
		Initrd: initrdArt,
	}, nil
}

func posixModeBits(m os.FileMode) uint32 {
	out := uint32(m.Perm())
	if m&os.ModeSetuid != 0 {
		out |= 0o4000
	}
	if m&os.ModeSetgid != 0 {
		out |= 0o2000
	}
	if m&os.ModeSticky != 0 {
		out |= 0o1000
	}
	return out
}

func scanRootfsDir(dir string) ([]*pb.FalsimRootfsEntry, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "stat --dir %q: %v", dir, err)
	}
	if !info.IsDir() {
		return nil, api.Errorf(api.CodeInvalidArgs, "--dir %q is not a directory", dir)
	}
	var entries []*pb.FalsimRootfsEntry
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		mode := posixModeBits(fi.Mode())
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entries = append(entries, &pb.FalsimRootfsEntry{
				Path:    rel,
				Mode:    0o777,
				Symlink: target,
			})
		case fi.IsDir():
			entries = append(entries, &pb.FalsimRootfsEntry{
				Path:  rel,
				Mode:  mode,
				IsDir: true,
			})
		case fi.Mode().IsRegular():
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			h := sha256.New()
			n, cerr := io.Copy(h, f)
			_ = f.Close()
			if cerr != nil {
				return cerr
			}
			entries = append(entries, &pb.FalsimRootfsEntry{
				Path:   rel,
				Sha256: hex.EncodeToString(h.Sum(nil)),
				Mode:   mode,
				Size:   n,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, nil
}

func buildDeltaTarFile(dir string, paths []string) (string, int64, error) {
	f, err := os.CreateTemp("", "hotbed-falsim-delta-*.tar")
	if err != nil {
		return "", 0, err
	}
	tmpPath := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	tw := tar.NewWriter(f)
	sorted := slices.Clone(paths)
	sort.Strings(sorted)
	for _, rel := range sorted {
		clean := filepath.Clean(rel)
		if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			_ = tw.Close()
			_ = f.Close()
			return "", 0, api.Errorf(api.CodeInvalidArgs, "invalid relative path %q in upload plan", rel)
		}
		full := filepath.Join(dir, clean)
		fi, err := os.Lstat(full)
		if err != nil {
			_ = tw.Close()
			_ = f.Close()
			return "", 0, err
		}
		var link string
		if fi.Mode()&os.ModeSymlink != 0 {
			link, err = os.Readlink(full)
			if err != nil {
				_ = tw.Close()
				_ = f.Close()
				return "", 0, err
			}
		}
		hdr, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			_ = tw.Close()
			_ = f.Close()
			return "", 0, err
		}
		hdr.Name = filepath.ToSlash(clean)
		hdr.Uid, hdr.Gid = 0, 0
		hdr.Uname, hdr.Gname = "root", "root"
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = f.Close()
			return "", 0, err
		}
		if fi.Mode().IsRegular() {
			rf, err := os.Open(full)
			if err != nil {
				_ = tw.Close()
				_ = f.Close()
				return "", 0, err
			}
			_, cerr := io.Copy(tw, rf)
			_ = rf.Close()
			if cerr != nil {
				_ = tw.Close()
				_ = f.Close()
				return "", 0, cerr
			}
		}
	}
	if err := tw.Close(); err != nil {
		_ = f.Close()
		return "", 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return "", 0, err
	}
	if err := f.Close(); err != nil {
		return "", 0, err
	}
	ok = true
	return tmpPath, fi.Size(), nil
}

type falsimMountCmd struct {
	controllerClient
	Project string `short:"p" env:"HOTBED_PROJECT" required:"" help:"Project owning the immutable mount."`
	Dir     string `xor:"input" required:"" help:"Portable input directory. Materialize external symlinks first."`
	Tar     string `xor:"input" required:"" help:"Uncompressed tar of a portable directory."`
}

func (c *falsimMountCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.stream)
	if err != nil {
		return nil, err
	}
	var f *os.File
	if c.Dir != "" {
		f, err = os.CreateTemp("", "hotbed-falsim-mount-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(f.Name())
		defer f.Close()
		if err := falsimmount.Pack(c.Dir, f); err != nil {
			return nil, err
		}
	} else {
		f, err = os.Open(c.Tar)
		if err != nil {
			return nil, err
		}
		defer f.Close()
	}
	return falsimmount.Publish(ctx, cl.falsim, c.Project, f, func(url, token string, size int64) error {
		return c.uploadStagedRootfsPayload(ctx, d, url, token, f, size)
	})
}
