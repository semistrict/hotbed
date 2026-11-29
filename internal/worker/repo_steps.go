package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/reposteps"
)

// A base runs its project's steps and, after them, the steps each repo
// carries in .hotbed/steps at the commit it checks out (internal/reposteps).
// Those must be known before the base is planned, as the project's are, so
// the node reads them here, on the host: each repo has a bare cache repo
// under the state directory, which fetches just the head commit, depth 1
// and without blobs (git fetches the step files' blobs when read). A
// commit's steps never change, so they are remembered by commit.

// repoStepsCache remembers the steps each repo carries, by URL and commit.
type repoStepsCache struct {
	mu sync.Mutex
	// byCommit is bounded: a node sees a handful of heads per repo a day.
	byCommit map[string][]*pb.Step
	// repoLocks serializes fetches into one repo's cache.
	repoLocks map[string]*sync.Mutex
}

const repoStepsCacheMax = 1024

func (c *repoStepsCache) get(key string) ([]*pb.Step, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.byCommit[key]
	return s, ok
}

func (c *repoStepsCache) put(key string, steps []*pb.Step) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byCommit == nil || len(c.byCommit) >= repoStepsCacheMax {
		c.byCommit = map[string][]*pb.Step{}
	}
	c.byCommit[key] = steps
}

func (c *repoStepsCache) lock(dir string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.repoLocks == nil {
		c.repoLocks = map[string]*sync.Mutex{}
	}
	l, ok := c.repoLocks[dir]
	if !ok {
		l = &sync.Mutex{}
		c.repoLocks[dir] = l
	}
	return l
}

// projectAt is p as a base of it is built now: the commit each repo's
// branch is at, and p with every repo's steps at that commit after its own.
func (e *Engine) projectAt(ctx context.Context, p *pb.HostedProject) (*pb.HostedProject, heads, error) {
	h, err := e.remoteHeads(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	out := clone(p)
	for _, r := range p.GetRepos() {
		steps, err := e.repoStepsAt(ctx, r, h[r.GetId()])
		if err != nil {
			return nil, nil, err
		}
		out.Steps = append(out.Steps, steps...)
	}
	return out, h, nil
}

// repoStepsAt is the steps repo r carries at commit.
func (e *Engine) repoStepsAt(ctx context.Context, r *pb.Repo, commit string) ([]*pb.Step, error) {
	key := r.GetUrl() + "\x00" + commit
	if s, ok := e.repoSteps.get(key); ok {
		return s, nil
	}
	sum := sha256.Sum256([]byte(r.GetUrl()))
	dir := filepath.Join(e.cfg.Dir, "repo-steps", hex.EncodeToString(sum[:8])+".git")
	l := e.repoSteps.lock(dir)
	l.Lock()
	defer l.Unlock()
	if err := e.ensureStepsCacheRepo(ctx, dir, r.GetUrl()); err != nil {
		return nil, fmt.Errorf("make %s's step cache: %w", r.GetId(), err)
	}
	g := e.git(dir)
	if err := e.fetchCommit(ctx, g, r, commit); err != nil {
		return nil, (&api.Error{Code: api.CodeRepoUnreachable, Message: fmt.Sprintf("cannot fetch %s at %s to read its %s: %v", r.GetId(), short(commit), reposteps.Dir, err), Retryable: true}).
			WithSuggestion("check that this node can reach the repo (hotbed repo ls); retry once it can")
	}
	files, err := reposteps.FromTree(ctx, g, commit)
	if err != nil {
		return nil, fmt.Errorf("read %s's %s at %s: %w", r.GetId(), reposteps.Dir, short(commit), err)
	}
	steps, err := reposteps.Steps(r.GetId(), files)
	if err != nil {
		return nil, err
	}
	e.repoSteps.put(key, steps)
	return steps, nil
}

// fetchCommit has the cache repo g hold commit of r, depth 1 and without
// blobs: by its hash, or, from a server that refuses that, as the branch it
// was read from (ls-remote), as a freshen fetches.
func (e *Engine) fetchCommit(ctx context.Context, g gitops.Git, r *pb.Repo, commit string) error {
	has := func() bool {
		_, err := g.Run(ctx, "cat-file", "-e", commit+"^{commit}")
		return err == nil
	}
	if has() {
		return nil
	}
	_, byHash := g.Run(ctx, "fetch", "--quiet", "--depth=1", "--filter=blob:none", "origin", commit)
	if byHash == nil && has() {
		return nil
	}
	ref := "HEAD"
	if r.GetBranch() != "" {
		ref = "refs/heads/" + r.GetBranch()
	}
	if _, err := g.Run(ctx, "fetch", "--quiet", "--depth=1", "--filter=blob:none", "origin", ref); err != nil {
		return errors.Join(byHash, err)
	}
	if !has() {
		return fmt.Errorf("%s moved past %s while it was read", ref, short(commit))
	}
	return nil
}

// ensureStepsCacheRepo makes dir a bare partial clone of url's, fetching
// nothing yet, owned by the user git runs as.
func (e *Engine) ensureStepsCacheRepo(ctx context.Context, dir, url string) error {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		// The repo's URL may have been rewritten since (same remote, new form).
		_, err := e.git(dir).Run(ctx, "remote", "set-url", "origin", url)
		return err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o711); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if e.cred != nil {
		if err := os.Chown(tmp, int(e.cred.Uid), int(e.cred.Gid)); err != nil {
			return err
		}
	}
	g := e.git(tmp)
	for _, args := range [][]string{
		{"init", "--quiet", "--bare", "--template="},
		{"remote", "add", "origin", url},
		{"config", "remote.origin.promisor", "true"},
		{"config", "remote.origin.partialclonefilter", "blob:none"},
	} {
		if _, err := g.Run(ctx, args...); err != nil {
			return err
		}
	}
	return os.Rename(tmp, dir)
}
