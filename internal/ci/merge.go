package ci

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func readMergeSpec() (*pb.CIMergeSpec, error) {
	raw := os.Getenv("HOTBED_CI_MERGE_SPEC")
	if raw == "" {
		return nil, nil
	}
	// Bundle credentials belong only to checkout, never to workflow steps.
	os.Unsetenv("HOTBED_CI_MERGE_SPEC")
	var spec pb.CIMergeSpec
	if err := protojson.Unmarshal([]byte(raw), &spec); err != nil {
		return nil, err
	}
	if len(spec.GetGroup().GetMembers()) < 2 || spec.JobSpecBase64 == "" {
		return nil, fmt.Errorf("incomplete CI merge group")
	}
	return &spec, nil
}

// Report all conflicting heads together before any step runs.
type mergeConflict struct {
	error
	excluded *pb.CIMergeGroup
}

// Merge only pinned commits in the disposable workspace. Never advance a
// branch, resolve conflicts on behalf of the author, or push a synthetic ref.
func (jr *jobRunner) checkoutMerge(ctx context.Context) error {
	spec := jr.spec.merge
	group := spec.Group
	if group.Members[0].JobId != jr.spec.JobID || group.Members[0].Sha != jr.spec.SHA {
		return fmt.Errorf("merge group does not match job %s", jr.spec.JobID)
	}
	dir := jr.workDir
	git := func(args ...string) error {
		out, err := runGit(ctx, dir, args...)
		if err != nil {
			return fmt.Errorf("git %s: %w (%s)", args[0], err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); os.IsNotExist(err) {
		if err := git("init", "-q"); err != nil {
			return err
		}
		if err := git("remote", "add", "origin", jr.spec.RepoURL); err != nil {
			return err
		}
	}
	// A shallow checkout cannot reliably find the common ancestry.
	if _, err := os.Stat(filepath.Join(dir, ".git", "shallow")); err == nil {
		if err := git("fetch", "--unshallow", "origin"); err != nil {
			return err
		}
	}
	var heads []string
	if group.BaseSha != "" {
		heads = append(heads, group.BaseSha)
	}
	for _, m := range group.Members {
		jr.printf("[hotbed/ci/merge] %s %s %s\n", m.JobId, m.Ref, m.Sha)
		if b := spec.Bundles[m.JobId]; b != nil {
			if err := jr.fetchBundle(ctx, dir, m.Sha, b.Url, b.Token); err != nil {
				return err
			}
		}
		heads = append(heads, m.Sha)
	}
	for _, sha := range heads {
		if !isFullCommitSHA(sha) {
			return fmt.Errorf("invalid merge commit %q", sha)
		}
		if _, err := runGit(ctx, dir, "--no-lazy-fetch", "cat-file", "-e", sha+"^{commit}"); err != nil {
			if err := git("fetch", "origin", sha); err != nil {
				return err
			}
		}
	}
	if err := git("checkout", "--force", "--detach", heads[0]); err != nil {
		return err
	}
	var conflicts *mergeConflict
	for i, sha := range heads[1:] {
		if err := git("-c", "user.name=Hotbed CI", "-c", "user.email=ci@hotbed.invalid",
			"-c", "commit.gpgSign=false", "-c", "rerere.enabled=false",
			"merge", "--no-edit", "--no-ff", "--no-verify", sha); err != nil {
			// Only PR groups have a pinned base at heads[0]. A failed
			// fetch or an infrastructure error should split the trial.
			if group.BaseSha == "" {
				return err
			}
			unresolved, checkErr := runGit(ctx, dir, "ls-files", "-u")
			if checkErr != nil || len(unresolved) == 0 {
				return err
			}
			if abortErr := git("merge", "--abort"); abortErr != nil {
				return abortErr
			}
			if conflicts == nil {
				conflicts = &mergeConflict{err, &pb.CIMergeGroup{}}
			}
			jr.printf("[hotbed/ci/merge] conflict with %s\n", sha)
			conflicts.excluded.Members = append(conflicts.excluded.Members, group.Members[i])
		}
	}
	if conflicts != nil {
		return conflicts
	}
	head := gitHeadSHA(ctx, dir)
	if !isFullCommitSHA(head) {
		return fmt.Errorf("cannot resolve merge group HEAD")
	}
	jr.printf("[hotbed/ci/merge] testing %s\n", head)
	jr.setResolvedSHA(head)
	return nil
}
