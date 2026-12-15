package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/semistrict/hotbed/internal/apicmd"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const maxLocalCIGitBundleBytes = 16 * 1024 * 1024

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
