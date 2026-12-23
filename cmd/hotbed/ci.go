package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/apicmd"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	maxLocalCIGitBundleBytes  = 16 * 1024 * 1024
	maxCIArtifactInlineBytes  = 64 * 1024 * 1024
)

// PrepareLocalCIRun populates req.Sha, req.Ref, and (for unpushed clean commits)
// req.LocalGitBundle from the current checkout so pre-PR interactive CI runs are
// tracked by commit SHA and reused when the commit is later pushed / opened as a PR.
func (h cliHooks) PrepareLocalCIRun(ctx context.Context, _ *apicmd.Call, req *pb.StartCIRunRequest) error {
	if strings.TrimSpace(req.Sha) != "" {
		req.TreeSha = h.localCITree(ctx, req.Sha)
		return nil
	}
	if r := strings.TrimSpace(req.Ref); r != "" && r != "refs/heads/main" {
		return nil
	}
	return h.prepareLocalCICommit(ctx, req.Project, req.CheckoutRemote, &req.Ref, &req.Sha, &req.TreeSha, &req.LocalGitBundle)
}

// PrepareLocalCITrigger populates req.Sha, req.Ref, and (for unpushed clean commits)
// req.LocalGitBundle from the current checkout when neither --sha nor --ref was passed.
func (h cliHooks) PrepareLocalCITrigger(ctx context.Context, _ *apicmd.Call, req *pb.TriggerCIWorkflowRequest) error {
	if strings.TrimSpace(req.Sha) != "" || strings.TrimSpace(req.Ref) != "" {
		req.TreeSha = h.localCITree(ctx, req.Sha)
		return nil
	}
	return h.prepareLocalCICommit(ctx, req.Project, req.CheckoutRemote, &req.Ref, &req.Sha, &req.TreeSha, &req.LocalGitBundle)
}

// PrepareLocalCISkip populates req.Sha and req.TreeSha from a clean local git
// checkout when neither --sha nor --run was given, and resolves req.TreeSha
// when --sha was passed explicitly. Refuses a dirty working tree so a skip
// never silently binds to the previous commit instead of uncommitted edits.
func (h cliHooks) PrepareLocalCISkip(ctx context.Context, _ *apicmd.Call, req *pb.SkipCIJobsRequest) error {
	if sha := strings.TrimSpace(req.Sha); sha != "" {
		if strings.TrimSpace(req.TreeSha) == "" {
			req.TreeSha = h.localCITree(ctx, sha)
		}
		return nil
	}
	if strings.TrimSpace(req.RunId) != "" {
		return nil
	}
	wd, err := h.here.getwd()
	if err != nil || wd == "" {
		return nil
	}
	top, ok := gitOutputQuiet(ctx, wd, "rev-parse", "--show-toplevel")
	if !ok || top == "" {
		return nil
	}
	if p := strings.TrimSpace(req.Project); p != "" && req.CheckoutRemote != "" {
		repoTail := req.CheckoutRemote
		if idx := strings.LastIndex(repoTail, "/"); idx >= 0 {
			repoTail = repoTail[idx+1:]
		}
		repoTail = strings.TrimSuffix(repoTail, ".git")
		if !strings.EqualFold(p, repoTail) {
			return nil
		}
	}
	statusOut, ok := gitOutputQuiet(ctx, top, "status", "--porcelain")
	if !ok {
		return nil
	}
	if statusOut != "" {
		return fmt.Errorf("working tree has uncommitted changes; commit first so `hotbed ci skip` binds to the exact commit/tree, or pass --sha / --run")
	}
	headSHA, ok := gitOutputQuiet(ctx, top, "rev-parse", "HEAD")
	if !ok || len(headSHA) != 40 {
		return nil
	}
	req.Sha = headSHA
	req.TreeSha = h.localCITree(ctx, headSHA)
	return nil
}

// PrepareLocalCICovers gives hotbed ci covers the workflow files of the
// checkout it runs in, unless --repo names a repo: CI runs the change's
// workflows as the checkout has them.
func (h cliHooks) PrepareLocalCICovers(ctx context.Context, _ *apicmd.Call, req *pb.FindCoveringCIJobsRequest) error {
	if strings.TrimSpace(req.Repo) != "" {
		return nil
	}
	wd, err := h.here.getwd()
	if err != nil || wd == "" {
		return nil
	}
	if top, ok := gitOutputQuiet(ctx, wd, "rev-parse", "--show-toplevel"); ok && top != "" {
		req.CheckoutWorkflows = checkoutWorkflows(top)
	}
	return nil
}

// Resolve the pinned object, even when HEAD moves during preparation.
func (h cliHooks) localCITree(ctx context.Context, sha string) string {
	if len(sha) != 40 || strings.Trim(sha, "0123456789abcdefABCDEF") != "" {
		return ""
	}
	wd, err := h.here.getwd()
	if err != nil {
		return ""
	}
	tree, _ := gitOutputQuiet(ctx, wd, "--no-replace-objects", "rev-parse", "--verify", sha+"^{tree}")
	return tree
}

func (h cliHooks) prepareLocalCICommit(
	ctx context.Context,
	project string,
	checkoutRemote string,
	refOut *string,
	shaOut, treeOut *string,
	bundleOut *[]byte,
) error {
	wd, err := h.here.getwd()
	if err != nil || wd == "" {
		return nil
	}
	top, ok := gitOutputQuiet(ctx, wd, "rev-parse", "--show-toplevel")
	if !ok || top == "" {
		return nil
	}
	// If the caller explicitly targeted a different project than this checkout's remote,
	// never attach this repo's local SHA or git bundle to that other project.
	if p := strings.TrimSpace(project); p != "" && checkoutRemote != "" {
		repoTail := checkoutRemote
		if idx := strings.LastIndex(repoTail, "/"); idx >= 0 {
			repoTail = repoTail[idx+1:]
		}
		repoTail = strings.TrimSuffix(repoTail, ".git")
		if !strings.EqualFold(p, repoTail) {
			return nil
		}
	}

	headSHA, ok := gitOutputQuiet(ctx, top, "rev-parse", "HEAD")
	if !ok || len(headSHA) != 40 {
		return nil
	}
	statusOut, ok := gitOutputQuiet(ctx, top, "status", "--porcelain")
	if !ok {
		return nil
	}
	if statusOut != "" {
		if h.stderr != nil {
			fmt.Fprintf(h.stderr, "hotbed ci: working tree has uncommitted changes; running remote ref instead (commit changes for reusable pre-PR CI)\n")
		}
		return nil
	}

	// Clean committed checkout! Attach its exact SHA and current branch ref.
	*shaOut = headSHA
	*treeOut = h.localCITree(ctx, headSHA)
	if sym, ok := gitOutputQuiet(ctx, top, "symbolic-ref", "-q", "HEAD"); ok && strings.HasPrefix(sym, "refs/heads/") {
		*refOut = sym
	}

	// If HEAD is already pushed to origin, workers can fetch it directly without a bundle.
	if branches, ok := gitOutputQuiet(ctx, top, "branch", "-r", "--contains", headSHA); ok {
		for _, line := range strings.Split(branches, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "origin/") {
				return nil
			}
		}
	}

	// Unpushed local commit: create a minimal incremental git bundle against origin refs.
	tmpDir, err := os.MkdirTemp("", "hotbed-ci-bundle-*")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(tmpDir)
	bundlePath := filepath.Join(tmpDir, "commit.bundle")

	// Try incremental bundle excluding commits already on origin; fall back to full HEAD bundle.
	cmd := exec.CommandContext(ctx, "git", "-C", top, "bundle", "create", bundlePath, "HEAD", "--not", "--remotes=origin")
	if err := cmd.Run(); err != nil {
		cmd = exec.CommandContext(ctx, "git", "-C", top, "bundle", "create", bundlePath, "HEAD")
		if err := cmd.Run(); err != nil {
			return nil
		}
	}
	data, err := os.ReadFile(bundlePath)
	if err != nil || len(data) == 0 {
		return nil
	}
	if len(data) > maxLocalCIGitBundleBytes {
		if h.stderr != nil {
			fmt.Fprintf(h.stderr, "hotbed ci: unpushed commit %s bundle is %.1f MiB (> 16 MiB limit); push your branch to test it on Hotbed CI\n",
				headSHA[:8], float64(len(data))/(1024*1024))
		}
		return nil
	}
	*bundleOut = data
	if h.stderr != nil {
		fmt.Fprintf(h.stderr, "hotbed ci: attached unpushed local commit %s (%.1f KiB bundle) for reusable pre-PR CI\n",
			headSHA[:8], float64(len(data))/1024)
	}
	return nil
}

func gitOutputQuiet(ctx context.Context, dir string, args ...string) (string, bool) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", false
	}
	return strings.TrimSpace(stdout.String()), true
}

func formatCIDurationMs(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
	}
	totalSec := ms / 1000
	h := totalSec / 3600
	m := (totalSec % 3600) / 60
	s := totalSec % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	}
	return fmt.Sprintf("%dm%02ds", m, s)
}

func formatCIRunListReport(res *pb.ListCIRunsResponse) string {
	if res == nil || len(res.Runs) == 0 {
		return "(no CI runs)\n"
	}
	var b strings.Builder
	for _, r := range res.Runs {
		wf := apicmd.Short(20, r.WorkflowName)
		fmt.Fprintf(&b, "%-14s  %-20s  %-12s  %-10s  %-10s  %-9s",
			r.Id, wf, r.Project, r.Status, r.Conclusion, formatCIDurationMs(r.DurationMs))
		var meta []string
		if r.GithubPrNumber > 0 {
			meta = append(meta, fmt.Sprintf("#%d", r.GithubPrNumber))
		}
		if len(r.Sha) >= 7 {
			meta = append(meta, r.Sha[:7])
		} else if r.Sha != "" {
			meta = append(meta, r.Sha)
		}
		if r.JobsTotal > 0 {
			jobsNote := fmt.Sprintf("%d/%d jobs", r.JobsCompleted, r.JobsTotal)
			var flags []string
			if r.JobsFailed > 0 {
				flags = append(flags, fmt.Sprintf("%d failed", r.JobsFailed))
			}
			if r.JobsRunning > 0 {
				flags = append(flags, fmt.Sprintf("%d running", r.JobsRunning))
			}
			if r.JobsReused > 0 {
				flags = append(flags, fmt.Sprintf("%d reused", r.JobsReused))
			}
			if r.JobsSkipped > 0 {
				flags = append(flags, fmt.Sprintf("%d skipped", r.JobsSkipped))
			}
			if len(flags) > 0 {
				jobsNote += " (" + strings.Join(flags, ", ") + ")"
			}
			meta = append(meta, jobsNote)
		}
		if len(meta) > 0 {
			b.WriteString("  ")
			b.WriteString(strings.Join(meta, "  "))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func formatCIRunDetailReport(detail *pb.CIRunDetail) string {
	if detail == nil || detail.Run == nil {
		return "(no CI run)\n"
	}
	r := detail.Run
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s  [%s]  %s", r.Id, r.WorkflowName, r.Project, r.Status)
	if r.Conclusion != "" {
		fmt.Fprintf(&b, " (%s)", r.Conclusion)
	}
	if r.DurationMs > 0 {
		fmt.Fprintf(&b, "  %s", formatCIDurationMs(r.DurationMs))
	}
	b.WriteByte('\n')

	var hdr []string
	if r.Event != "" {
		hdr = append(hdr, "event="+r.Event)
	}
	if r.GithubPrNumber > 0 {
		hdr = append(hdr, fmt.Sprintf("pr=#%d", r.GithubPrNumber))
	}
	if r.Ref != "" {
		hdr = append(hdr, "ref="+strings.TrimPrefix(r.Ref, "refs/heads/"))
	}
	if len(r.Sha) >= 10 {
		hdr = append(hdr, "sha="+r.Sha[:10])
	} else if r.Sha != "" {
		hdr = append(hdr, "sha="+r.Sha)
	}
	if r.Actor != "" {
		hdr = append(hdr, "actor="+r.Actor)
	}
	if len(hdr) > 0 {
		fmt.Fprintf(&b, "  %s\n", strings.Join(hdr, "  "))
	}

	if p := detail.Perf; p != nil && (p.WallClockMs > 0 || p.TotalJobWorkMs > 0 || p.EstimatedRemainingMs > 0) {
		var perf []string
		if p.WallClockMs > 0 {
			perf = append(perf, "wall="+formatCIDurationMs(p.WallClockMs))
		}
		if p.TotalJobWorkMs > 0 {
			perf = append(perf, "work="+formatCIDurationMs(p.TotalJobWorkMs))
		}
		if p.ParallelismRatio > 0 {
			perf = append(perf, fmt.Sprintf("parallel=%.1fx", p.ParallelismRatio))
		}
		if p.EstimatedRemainingMs > 0 {
			perf = append(perf, "eta="+formatCIDurationMs(p.EstimatedRemainingMs))
		}
		if len(perf) > 0 {
			fmt.Fprintf(&b, "  perf: %s\n", strings.Join(perf, "  "))
		}
	}

	if len(detail.Jobs) > 0 {
		jobs := slices.Clone(detail.Jobs)
		slices.SortFunc(jobs, func(a, b *pb.CIJob) int {
			if c := cmp.Compare(a.Layer, b.Layer); c != 0 {
				return c
			}
			return cmp.Compare(a.Id, b.Id)
		})
		idW, nameW := 0, 0
		for _, j := range jobs {
			if len(j.Id) > idW {
				idW = len(j.Id)
			}
			n := apicmd.Short(36, cmp.Or(j.Name, j.JobKey))
			if len(n) > nameW {
				nameW = len(n)
			}
		}
		fmt.Fprintf(&b, "\nJobs (%d):\n", len(jobs))
		for _, j := range jobs {
			n := apicmd.Short(36, cmp.Or(j.Name, j.JobKey))
			outcome := cmp.Or(j.Conclusion, j.Status)
			fmt.Fprintf(&b, "  %-*s  %-*s  %-10s  %-8s",
				idW, j.Id, nameW, n, outcome, formatCIDurationMs(j.DurationMs))
			var tags []string
			if j.Attempt > 1 {
				tags = append(tags, fmt.Sprintf("attempt=%d", j.Attempt))
			}
			if j.ReusedFromRunId != "" {
				tags = append(tags, "reused="+j.ReusedFromRunId)
			}
			if j.SkipReason != "" {
				tags = append(tags, "skip="+apicmd.Short(48, j.SkipReason))
			}
			if j.CommandId != "" {
				tags = append(tags, "cmd="+j.CommandId)
			}
			if j.ErrorMsg != "" {
				tags = append(tags, "err="+apicmd.Short(60, j.ErrorMsg))
			}
			if len(tags) > 0 {
				b.WriteString("  ")
				b.WriteString(strings.Join(tags, "  "))
			}
			b.WriteByte('\n')
		}
	}

	if len(detail.Annotations) > 0 {
		const maxCLIAnnotations = 50
		fmt.Fprintf(&b, "\nAnnotations (%d):\n", len(detail.Annotations))
		shown := detail.Annotations
		if len(shown) > maxCLIAnnotations {
			shown = shown[:maxCLIAnnotations]
		}
		for _, a := range shown {
			loc := a.File
			if loc != "" && a.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, a.Line)
			}
			if loc != "" {
				fmt.Fprintf(&b, "  [%s] %s: %s\n", a.Level, loc, apicmd.Short(100, a.Message))
			} else {
				fmt.Fprintf(&b, "  [%s] %s\n", a.Level, apicmd.Short(100, a.Message))
			}
		}
		if len(detail.Annotations) > maxCLIAnnotations {
			fmt.Fprintf(&b, "  ... and %d more annotations (use --json to inspect all)\n", len(detail.Annotations)-maxCLIAnnotations)
		}
	}

	if len(detail.Artifacts) > 0 {
		fmt.Fprintf(&b, "\nArtifacts (%d):\n", len(detail.Artifacts))
		nameW := 0
		for _, a := range detail.Artifacts {
			if len(a.Name) > nameW {
				nameW = len(a.Name)
			}
		}
		for _, a := range detail.Artifacts {
			fmt.Fprintf(&b, "  %-*s  %-10s  (hotbed ci download %s %s)\n",
				nameW, a.Name, formatBytes(a.SizeBytes), r.Id, a.Name)
		}
	}

	if len(detail.Blobs) > 0 {
		fmt.Fprintf(&b, "\nBlobs: %d archived (use `hotbed ci log %s --job-id JOB` or `--json`)\n", len(detail.Blobs), r.Id)
	}
	return b.String()
}

// DownloadCIArtifact fetches the artifact tar stream from the controller's
// /ci-artifacts/ endpoint and extracts it (or lists entries / reads one file /
// writes the raw tar) according to the CLI's local flags.
func (h cliHooks) DownloadCIArtifact(ctx context.Context, _ *apicmd.Call, req *pb.GetCIArtifactRequest, res *pb.GetCIArtifactResponse) error {
	modes := 0
	if req.List {
		modes++
	}
	if strings.TrimSpace(req.File) != "" {
		modes++
	}
	if req.Raw {
		modes++
	}
	if modes > 1 {
		return api.Errorf(api.CodeInvalidArgs, "--list, --file, and --raw are mutually exclusive")
	}
	art := res.GetArtifact()
	if art == nil || strings.TrimSpace(art.GetDownloadUrl()) == "" {
		return api.Errorf(api.CodeInternal, "controller returned no download URL for CI artifact")
	}

	dlURL := strings.TrimSpace(art.GetDownloadUrl())
	if strings.HasPrefix(dlURL, "/") {
		if strings.TrimSpace(h.controllerBaseURL) == "" {
			return api.Errorf(api.CodeInternal, "cannot resolve relative artifact download URL %q without controller base URL", dlURL)
		}
		dlURL = strings.TrimRight(h.controllerBaseURL, "/") + dlURL
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return fmt.Errorf("build artifact download request: %w", err)
	}
	if tok := strings.TrimSpace(art.GetDownloadToken()); tok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	hc := h.streamHTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		return fmt.Errorf("download CI artifact %q: %w", art.GetName(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusNotFound {
			return api.Errorf(api.CodeNotFound, "CI artifact %q not found (%s)", art.GetName(), strings.TrimSpace(string(body)))
		}
		return fmt.Errorf("download CI artifact %q: HTTP %d: %s", art.GetName(), resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// Scrub the short-lived bearer token once fetched so --json output never leaks it.
	art.DownloadToken = ""

	resolveOutPath := func(given, fallbackName string) (string, error) {
		p := strings.TrimSpace(given)
		if p == "" {
			p = fallbackName
		}
		if filepath.IsAbs(p) {
			return filepath.Clean(p), nil
		}
		wd, err := h.here.getwd()
		if err != nil {
			return "", err
		}
		return filepath.Join(wd, p), nil
	}

	safeName := sanitizeArtifactDirName(cmp.Or(art.GetName(), req.GetName()))

	if req.Raw {
		outPath, err := resolveOutPath(req.Output, safeName+".tar")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}
		f, err := os.Create(outPath)
		if err != nil {
			return fmt.Errorf("create %s: %w", outPath, err)
		}
		n, copyErr := io.Copy(f, resp.Body)
		closeErr := f.Close()
		if copyErr != nil {
			return fmt.Errorf("write %s: %w", outPath, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close %s: %w", outPath, closeErr)
		}
		res.OutputDir = outPath
		res.Entries = []*pb.CIArtifactEntry{{Path: filepath.Base(outPath), SizeBytes: n, Type: "file"}}
		return nil
	}

	if req.List {
		entries, err := listCIArtifactTar(resp.Body)
		if err != nil {
			return fmt.Errorf("read CI artifact %q tar: %w", art.GetName(), err)
		}
		res.Entries = entries
		return nil
	}

	if wantFile := cleanTarEntryPath(req.File); wantFile != "" {
		entry, content, seen, err := readCIArtifactTarFile(resp.Body, wantFile)
		if err != nil {
			return err
		}
		if entry == nil {
			hint := fmt.Sprintf("run `hotbed ci download %s %s --list` to list files in the archive", req.GetRunId(), art.GetName())
			if len(seen) > 0 {
				sample := seen
				if len(sample) > 8 {
					sample = sample[:8]
				}
				hint = fmt.Sprintf("available files include: %s (use --list for all)", strings.Join(sample, ", "))
			}
			return api.Errorf(api.CodeNotFound, "file %q not found in CI artifact %q", req.File, art.GetName()).WithSuggestion(hint)
		}
		res.Entries = []*pb.CIArtifactEntry{entry}
		res.FileContent = content
		return nil
	}

	outDir, err := resolveOutPath(req.Output, safeName)
	if err != nil {
		return err
	}
	entries, err := extractCIArtifactTar(resp.Body, outDir)
	if err != nil {
		return fmt.Errorf("extract CI artifact %q to %s: %w", art.GetName(), outDir, err)
	}
	res.OutputDir = outDir
	res.Entries = entries
	return nil
}

func sanitizeArtifactDirName(name string) string {
	s := strings.TrimSpace(name)
	s = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, s)
	s = strings.Trim(s, ".-")
	if s == "" {
		return "artifact"
	}
	return s
}

func cleanTarEntryPath(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if s == "" {
		return ""
	}
	c := path.Clean("/" + s)
	c = strings.TrimPrefix(c, "/")
	if c == "" || c == "." {
		return ""
	}
	return c
}

func safeTarRelPath(raw string) (string, error) {
	s := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("archive entry %q is absolute", raw)
	}
	c := path.Clean(s)
	if c == "." || c == "" {
		return "", nil
	}
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("archive entry %q escapes destination directory", raw)
	}
	return c, nil
}

func tarEntryType(tf byte) string {
	switch tf {
	case tar.TypeDir:
		return "dir"
	case tar.TypeSymlink:
		return "symlink"
	default:
		return "file"
	}
}

func listCIArtifactTar(r io.Reader) ([]*pb.CIArtifactEntry, error) {
	tr := tar.NewReader(r)
	var entries []*pb.CIArtifactEntry
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return nil, err
		}
		rel, err := safeTarRelPath(hdr.Name)
		if err != nil {
			return nil, err
		}
		if rel == "" {
			continue
		}
		entries = append(entries, &pb.CIArtifactEntry{
			Path:      rel,
			SizeBytes: hdr.Size,
			Type:      tarEntryType(hdr.Typeflag),
		})
	}
}

func readCIArtifactTarFile(r io.Reader, want string) (*pb.CIArtifactEntry, string, []string, error) {
	tr := tar.NewReader(r)
	var seen []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, "", seen, nil
		}
		if err != nil {
			return nil, "", seen, fmt.Errorf("read artifact tar: %w", err)
		}
		rel, err := safeTarRelPath(hdr.Name)
		if err != nil {
			return nil, "", seen, err
		}
		if rel == "" {
			continue
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			seen = append(seen, rel)
		}
		if rel != want {
			continue
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			return nil, "", seen, api.Errorf(api.CodeInvalidArgs, "archive entry %q is a %s, not a regular file", rel, tarEntryType(hdr.Typeflag))
		}
		if hdr.Size > maxCIArtifactInlineBytes {
			return nil, "", seen, api.Errorf(api.CodeInvalidArgs, "file %q is %s, exceeding --file inline limit (%s)", rel, formatBytes(hdr.Size), formatBytes(maxCIArtifactInlineBytes)).
				WithSuggestion("extract the artifact to disk with -o DIR instead")
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxCIArtifactInlineBytes+1))
		if err != nil {
			return nil, "", seen, fmt.Errorf("read %q from artifact: %w", rel, err)
		}
		if int64(len(data)) > maxCIArtifactInlineBytes {
			return nil, "", seen, api.Errorf(api.CodeInvalidArgs, "file %q exceeds --file inline limit (%s)", rel, formatBytes(maxCIArtifactInlineBytes)).
				WithSuggestion("extract the artifact to disk with -o DIR instead")
		}
		return &pb.CIArtifactEntry{Path: rel, SizeBytes: int64(len(data)), Type: "file"}, string(data), seen, nil
	}
}

func extractCIArtifactTar(r io.Reader, destDir string) ([]*pb.CIArtifactEntry, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(r)
	var entries []*pb.CIArtifactEntry
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return nil, err
		}
		rel, err := safeTarRelPath(hdr.Name)
		if err != nil {
			return nil, err
		}
		if rel == "" {
			continue
		}
		target := filepath.Join(absDest, filepath.FromSlash(rel))
		if target != absDest && !strings.HasPrefix(target, absDest+string(os.PathSeparator)) {
			return nil, fmt.Errorf("archive entry %q escapes %s", hdr.Name, absDest)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
		case tar.TypeSymlink:
			if filepath.IsAbs(hdr.Linkname) {
				return nil, fmt.Errorf("symlink %q points outside destination (%q)", rel, hdr.Linkname)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), hdr.Linkname))
			if resolved != absDest && !strings.HasPrefix(resolved, absDest+string(os.PathSeparator)) {
				return nil, fmt.Errorf("symlink %q target %q escapes %s", rel, hdr.Linkname, absDest)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return nil, err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			mode := os.FileMode(hdr.Mode).Perm()
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return nil, err
			}
			n, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return nil, copyErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			hdr.Size = n
		default:
			continue
		}
		entries = append(entries, &pb.CIArtifactEntry{
			Path:      rel,
			SizeBytes: hdr.Size,
			Type:      tarEntryType(hdr.Typeflag),
		})
	}
}

func formatCIArtifactDownload(res *pb.GetCIArtifactResponse) string {
	if res == nil {
		return ""
	}
	if res.FileContent != "" || (len(res.Entries) == 1 && res.OutputDir == "" && res.Entries[0].Type == "file" && res.Entries[0].SizeBytes == 0 && res.Artifact != nil && res.Artifact.DownloadToken == "") {
		return res.FileContent
	}
	art := res.Artifact
	var b strings.Builder
	if res.OutputDir != "" {
		files := 0
		for _, e := range res.Entries {
			if e.Type != "dir" {
				files++
			}
		}
		name := ""
		var size int64
		if art != nil {
			name = art.Name
			size = art.SizeBytes
		}
		fmt.Fprintf(&b, "%s (%s, %d file(s)) -> %s\n", name, formatBytes(size), files, res.OutputDir)
		const maxShown = 20
		shown := 0
		for _, e := range res.Entries {
			if e.Type == "dir" {
				continue
			}
			if shown < maxShown {
				fmt.Fprintf(&b, "  %-10s  %s\n", formatBytes(e.SizeBytes), e.Path)
			}
			shown++
		}
		if shown > maxShown {
			fmt.Fprintf(&b, "  ... and %d more file(s)\n", shown-maxShown)
		}
		return b.String()
	}
	if len(res.Entries) > 0 {
		for _, e := range res.Entries {
			fmt.Fprintf(&b, "%-7s  %-10s  %s\n", e.Type, formatBytes(e.SizeBytes), e.Path)
		}
		return b.String()
	}
	if art != nil {
		fmt.Fprintf(&b, "%s  %s  %s\n", art.Name, formatBytes(art.SizeBytes), art.DownloadUrl)
	}
	return b.String()
}
