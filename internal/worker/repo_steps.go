package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/reposteps"
	"github.com/semistrict/hotbed/internal/shell"
)

// A base runs its project's steps and, after them, the steps each repo
// carries in .hotbed/steps at the commit it checks out (internal/reposteps).
// Those must be known before the base is planned, as the project's are, so
// the node reads them here, on the host: each repo has a bare cache repo
// under the state directory, which fetches just the head commit, depth 1
// and without blobs (git fetches the step files' blobs when read). A
// commit's steps never change, so they are remembered by commit.

// repoStepsCache remembers the steps each repo carries, by repo, URL and
// commit, and which projects' repos carry any.
type repoStepsCache struct {
	mu sync.Mutex
	// byCommit is bounded: a node sees a handful of heads per repo a day.
	byCommit map[string][]*pb.Step
	// stepped says, of each project this node read the repos of, whether
	// they carried steps then.
	stepped map[string]bool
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

func (c *repoStepsCache) setStepped(project string, stepped bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stepped == nil {
		c.stepped = map[string]bool{}
	}
	c.stepped[project] = stepped
}

// mayHaveSteps says whether project's repos may carry steps: unless this
// node read them and found none, they may.
func (c *repoStepsCache) mayHaveSteps(project string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	stepped, known := c.stepped[project]
	return stepped || !known
}

// knownStepped says whether this node read project's repos and found steps.
func (c *repoStepsCache) knownStepped(project string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stepped[project]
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
	return e.projectAtHeads(ctx, p, h)
}

// projectAtHeads is p with the steps its repos carry at heads h.
func (e *Engine) projectAtHeads(ctx context.Context, p *pb.HostedProject, h heads) (*pb.HostedProject, heads, error) {
	out := clone(p)
	stepped := false
	for _, r := range p.GetRepos() {
		steps, err := e.repoStepsAt(ctx, r, h[r.GetId()])
		if err != nil {
			return nil, nil, err
		}
		stepped = stepped || len(steps) > 0
		out.Steps = append(out.Steps, steps...)
	}
	e.repoSteps.setStepped(p.GetName(), stepped)
	return out, h, nil
}

// repoStepsAt is the steps repo r carries at commit. Step files a base
// cannot run (reposteps.Steps refuses them) are one step that fails, saying
// why: a base fails at it as at any broken step, and workspaces get the
// newest warm base meanwhile.
func (e *Engine) repoStepsAt(ctx context.Context, r *pb.Repo, commit string) ([]*pb.Step, error) {
	key := r.GetId() + "\x00" + r.GetUrl() + "\x00" + commit
	if s, ok := e.repoSteps.get(key); ok {
		return s, nil
	}
	dir := e.stepsCacheDir(r.GetUrl())
	l := e.repoSteps.lock(dir)
	l.Lock()
	defer l.Unlock()
	g, err := e.stepsCacheAt(ctx, dir, r, commit)
	if err != nil {
		return nil, (&api.Error{Code: api.CodeRepoUnreachable, Message: fmt.Sprintf("cannot fetch %s at %s to read its %s: %v", r.GetId(), short(commit), reposteps.Dir, err), Retryable: true}).
			WithSuggestion("check that this node can reach the repo (hotbed repo ls); retry once it can")
	}
	files, err := reposteps.FromTree(ctx, g, commit)
	var steps []*pb.Step
	if err == nil {
		steps, err = reposteps.Steps(r.GetId(), files)
	}
	switch {
	case api.CodeOf(err) == api.CodeInvalidArgs:
		bad := api.FromConnect(err)
		why := fmt.Sprintf("%s at %s: %s (%s)", r.GetId(), short(commit), bad.Message, bad.Suggestion)
		script := "cd " + shell.Quote(r.GetId()) + "\necho " + shell.Quote(why) + " >&2\nexit 1\n"
		steps = []*pb.Step{{Name: r.GetId() + "/invalid-steps", Script: script, Hash: api.StepHash(script)}}
	case err != nil:
		return nil, fmt.Errorf("read %s's %s at %s: %w", r.GetId(), reposteps.Dir, short(commit), err)
	}
	e.repoSteps.put(key, steps)
	return steps, nil
}

// stepsCacheDir is the cache repo of the repo at url.
func (e *Engine) stepsCacheDir(url string) string {
	sum := sha256.Sum256([]byte(url))
	return filepath.Join(e.cfg.Dir, "repo-steps", hex.EncodeToString(sum[:8])+".git")
}

// stepsCacheAt is r's cache repo in dir, holding commit. A cache that cannot
// fetch it (a fetch killed part way leaves locks behind) is made again,
// once: it holds nothing that cannot be fetched again.
func (e *Engine) stepsCacheAt(ctx context.Context, dir string, r *pb.Repo, commit string) (gitops.Git, error) {
	g := e.git(dir)
	err := e.ensureStepsCacheRepo(ctx, dir, r.GetUrl())
	if err == nil {
		if err = e.fetchCommit(ctx, g, r, commit); err == nil {
			return g, nil
		}
	}
	if ctx.Err() != nil {
		return g, err
	}
	slog.Warn("making a repo's step cache again", "repo", r.GetId(), "dir", dir, "err", err)
	if rerr := os.RemoveAll(dir); rerr != nil {
		return g, errors.Join(err, rerr)
	}
	if err := e.ensureStepsCacheRepo(ctx, dir, r.GetUrl()); err != nil {
		return g, err
	}
	return g, e.fetchCommit(ctx, g, r, commit)
}

// fetchCommit has the cache repo g hold commit of r, depth 1 and without
// blobs: by its hash, or, from a server that refuses that, as the branch it
// was read from (ls-remote), as a freshen fetches. A fetched commit gets a
// ref, refs/fetched/<commit>, which says it is here: asking for the commit
// itself would have git fetch it, as the cache is a partial clone, with
// every commit and tree before it.
func (e *Engine) fetchCommit(ctx context.Context, g gitops.Git, r *pb.Repo, commit string) error {
	ref := "refs/fetched/" + commit
	if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", ref); err == nil {
		return nil
	}
	_, byHash := g.Run(ctx, "fetch", "--quiet", "--depth=1", "--filter=blob:none", "origin", "+"+commit+":"+ref)
	if byHash == nil {
		return nil
	}
	branch := "HEAD"
	if r.GetBranch() != "" {
		branch = "refs/heads/" + r.GetBranch()
	}
	if _, err := g.Run(ctx, "fetch", "--quiet", "--depth=1", "--filter=blob:none", "origin", "+"+branch+":"+ref); err != nil {
		return errors.Join(byHash, err)
	}
	if got, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", ref); err != nil || got != commit {
		if _, err := g.Run(ctx, "update-ref", "-d", ref); err != nil {
			return err
		}
		return fmt.Errorf("%s moved past %s while it was read", branch, short(commit))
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
