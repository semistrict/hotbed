package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/reposteps"
	"github.com/semistrict/hotbed/internal/shell"
	"google.golang.org/protobuf/encoding/protojson"
)

// A base runs its project's steps and, after them, the steps each repo
// carries in .hotbed/steps at the commit it checks out (internal/reposteps).
// Those must be known before the base is planned, as the project's are, so
// the node reads them here, on the host: each repo has a bare cache repo
// under the state directory, which fetches just the head commit, depth 1
// and without blobs (git fetches the step files' blobs when read). A
// commit's steps never change, so they are remembered by commit.

// repoStepsCache remembers the steps each repo carries, by repo, URL and
// commit, and what this node last read of each project's setup.
type repoStepsCache struct {
	mu sync.Mutex
	// byCommit is bounded: a node sees a handful of heads per repo a day.
	byCommit map[string][]*pb.Step
	// knowledge is what this node last read of each project's setup, and
	// refreshing the projects it reads again now.
	knowledge  map[string]projectKnown
	refreshing map[string]bool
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

// known is what this node last read of a project's setup (projectAt): the
// steps its config repo and repos carry at their heads, and the base image
// its bases build from; ok says it read it ever, fresh within knownFor. The
// paths that read no remote (a workspace's fast path) go by it, and read it
// again in the background once it is not fresh (Engine.refreshKnown), so a
// step or base image pushed reaches the workspaces after.
func (c *repoStepsCache) known(project string, now time.Time) (k projectKnown, fresh, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k, ok = c.knowledge[project]
	return k, ok && now.Sub(k.At) <= knownFor, ok
}

func (c *repoStepsCache) learn(project string, k projectKnown) map[string]projectKnown {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.knowledge == nil {
		c.knowledge = map[string]projectKnown{}
	}
	c.knowledge[project] = k
	return maps.Clone(c.knowledge)
}

func (c *repoStepsCache) allKnown() map[string]projectKnown {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.knowledge)
}

// startRefresh says whether a refresh of project's knowledge may start: none
// is running. done ends it.
func (c *repoStepsCache) startRefresh(project string) (done func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refreshing[project] {
		return nil, false
	}
	if c.refreshing == nil {
		c.refreshing = map[string]bool{}
	}
	c.refreshing[project] = true
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.refreshing, project)
	}, true
}

// knownFor is how long what a node read of a project's setup stands before
// it reads it again: a step or base image pushed is in the next workspaces
// after.
const knownFor = 10 * time.Minute

// projectKnown is what a node read of a project's setup, as it keeps it in
// its state directory (known.json) across restarts.
type projectKnown struct {
	At    time.Time      `json:"at"`
	Steps []*pb.Step     `json:"-"`
	Spec  baseimage.Spec `json:"spec"`
	// StepsJSON is Steps as protobuf JSON.
	StepsJSON []json.RawMessage `json:"steps"`
}

// knownFile is where a node keeps what it read of its projects' setups.
func (e *Engine) knownFile() string { return filepath.Join(e.cfg.Dir, "known.json") }

// saveKnown keeps what the node read of its projects' setups, for after a
// restart.
func (e *Engine) saveKnown(all map[string]projectKnown) {
	for name, k := range all {
		k.StepsJSON = nil
		for _, s := range k.Steps {
			b, err := protojson.Marshal(s)
			if err != nil {
				slog.Error("encode a known step", "project", name, "err", err)
				return
			}
			k.StepsJSON = append(k.StepsJSON, b)
		}
		all[name] = k
	}
	b, err := json.Marshal(all)
	if err == nil {
		err = writeFileAtomic(e.knownFile(), b, 0o600)
	}
	if err != nil {
		slog.Error("save what the node knows of its projects' setups", "err", err)
	}
}

// loadKnown reads what the node read of its projects' setups before it
// restarted.
func (e *Engine) loadKnown() error {
	b, err := os.ReadFile(e.knownFile())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var all map[string]projectKnown
	if err := json.Unmarshal(b, &all); err != nil {
		return fmt.Errorf("read %s: %w", e.knownFile(), err)
	}
	for name, k := range all {
		for _, raw := range k.StepsJSON {
			s := &pb.Step{}
			if err := protojson.Unmarshal(raw, s); err != nil {
				return fmt.Errorf("read %s: project %s: %w", e.knownFile(), name, err)
			}
			k.Steps = append(k.Steps, s)
		}
		k.StepsJSON = nil
		e.repoSteps.learn(name, k)
	}
	return nil
}

// refreshKnown reads p's setup again in the background, unless a read of it
// is running already.
func (e *Engine) refreshKnown(p *pb.HostedProject) {
	done, ok := e.repoSteps.startRefresh(p.GetName())
	if !ok {
		return
	}
	p = clone(p)
	e.mu.Lock()
	started := e.startBgLocked(func(ctx context.Context) {
		defer done()
		if _, err := e.projectAt(ctx, p); err != nil && ctx.Err() == nil {
			slog.Warn("could not read a project's setup again", "project", p.GetName(), "err", err)
		}
	})
	e.mu.Unlock()
	if !started {
		done()
	}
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

// projectSetup is a project as a base of it is built now (projectAt).
type projectSetup struct {
	// project is the project with, after its own steps, those its config
	// repo keeps for it, then every repo's at its head.
	project *pb.HostedProject
	heads   heads
	// spec is the base image its bases build from: the node's own, as the
	// config repo says to change it.
	spec baseimage.Spec
	// configBase says the config repo changes the base image.
	configBase bool
}

// projectAt reads p's setup as a base of it is built now: the commit each
// repo's branch is at, the steps p's config repo keeps for it and its repos
// carry there, and the base image the config repo says. The node knows it
// from then (repoStepsCache.known).
func (e *Engine) projectAt(ctx context.Context, p *pb.HostedProject) (projectSetup, error) {
	h, err := e.remoteHeads(ctx, p)
	if err != nil {
		return projectSetup{}, err
	}
	return e.projectAtHeads(ctx, p, h)
}

// projectAtHeads is projectAt with its repos at heads h (those a build the
// worker's restart left running was for: base_resume.go); its config repo
// is read at its head now.
func (e *Engine) projectAtHeads(ctx context.Context, p *pb.HostedProject, h heads) (projectSetup, error) {
	out := projectSetup{project: clone(p), heads: h, spec: e.cfg.BaseSpec}
	var known []*pb.Step
	if cr := p.GetConfigRepo(); cr != nil {
		head, err := e.remoteHead(ctx, cr)
		if err != nil {
			if ae := api.FromConnect(err); ae != nil && ae.Code != api.CodeInternal {
				ae.Suggestion = "check the cluster's config repo (hotbed config show: controller.configRepo) and that this node can reach it; retry once it can"
				return projectSetup{}, ae
			}
			return projectSetup{}, err
		}
		cfg, err := e.configAt(ctx, cr, head, p.GetName())
		if err != nil {
			return projectSetup{}, err
		}
		if cfg.image != "" {
			out.spec.Image = cfg.image
		}
		out.spec.Extra = cfg.provision
		out.configBase = cfg.image != "" || cfg.provision != ""
		known = append(known, cfg.steps...)
	}
	for _, r := range p.GetRepos() {
		steps, err := e.stepsAt(ctx, r, h[r.GetId()], repoStepsSource(r.GetId()))
		if err != nil {
			return projectSetup{}, err
		}
		known = append(known, steps...)
	}
	out.project.Steps = append(out.project.Steps, known...)
	at := e.now()
	e.saveKnown(e.repoSteps.learn(p.GetName(), projectKnown{At: at, Steps: known, Spec: out.spec}))
	e.saveProjectSteps(p.GetName(), at, known)
	return out, nil
}

// stepsSource is where in a repo steps are and what they are made of.
type stepsSource struct {
	dir   string
	owner string // the steps' names' prefix: <owner>/<name>
	cd    string // what a step's script starts with, to run where it runs
	steps func(files []reposteps.File) ([]*pb.Step, error)
}

func repoStepsSource(repo string) stepsSource {
	return stepsSource{dir: reposteps.Dir, owner: repo, cd: "cd " + shell.Quote(repo) + "\n",
		steps: func(files []reposteps.File) ([]*pb.Step, error) { return reposteps.Steps(repo, files) }}
}

func configStepsSource(project string) stepsSource {
	return stepsSource{dir: reposteps.ConfigDir(project), owner: reposteps.ConfigRepo,
		steps: func(files []reposteps.File) ([]*pb.Step, error) { return reposteps.ConfigSteps(project, files) }}
}

// configAt is what the cluster's config repo says at a commit, for a
// project: its steps, and the base image every project's bases build from.
type configAt struct {
	steps     []*pb.Step
	image     string // base/image: an OCI reference; empty for hotbed's own
	provision string // base/provision.sh; empty for none
}

// configAt reads the cluster's config repo r at commit, for project.
func (e *Engine) configAt(ctx context.Context, r *pb.Repo, commit, project string) (configAt, error) {
	steps, err := e.stepsAt(ctx, r, commit, configStepsSource(project))
	if err != nil {
		return configAt{}, err
	}
	out := configAt{steps: steps}
	err = e.withCacheAt(ctx, r, commit, func(g gitops.Git) error {
		var err error
		if out.image, err = blobAt(ctx, g, commit, "base/image"); err != nil {
			return err
		}
		out.image = strings.TrimSpace(out.image)
		if strings.ContainsAny(out.image, " \t\n") {
			return api.Errorf(api.CodeInvalidArgs, "the config repo's base/image at %s is not one image reference: %q", short(commit), out.image).
				WithSuggestion("write one OCI reference in it, pinned by digest")
		}
		out.provision, err = blobAt(ctx, g, commit, "base/provision.sh")
		return err
	})
	return out, err
}

// blobAt is the file at path of commit, or "" when it has none.
func blobAt(ctx context.Context, g gitops.Git, commit, path string) (string, error) {
	entry, err := g.Raw(ctx, "ls-tree", commit, "--", path)
	if err != nil || strings.TrimSpace(entry) == "" {
		return "", err
	}
	return g.Raw(ctx, "cat-file", "blob", commit+":"+path)
}

// stepsAt is the steps r carries at commit, where src says. Step files a
// base cannot run (src refuses them) are one step that fails, saying why: a
// base fails at it as at any broken step, and workspaces get the newest warm
// base meanwhile.
func (e *Engine) stepsAt(ctx context.Context, r *pb.Repo, commit string, src stepsSource) ([]*pb.Step, error) {
	key := src.owner + "\x00" + src.dir + "\x00" + r.GetUrl() + "\x00" + commit
	if s, ok := e.repoSteps.get(key); ok {
		return s, nil
	}
	var steps []*pb.Step
	err := e.withCacheAt(ctx, r, commit, func(g gitops.Git) error {
		files, err := reposteps.FromTreeDir(ctx, g, commit, src.dir)
		if err == nil {
			steps, err = src.steps(files)
		}
		if api.CodeOf(err) == api.CodeInvalidArgs {
			bad := api.FromConnect(err)
			why := fmt.Sprintf("%s at %s: %s (%s)", r.GetId(), short(commit), bad.Message, bad.Suggestion)
			script := src.cd + "echo " + shell.Quote(why) + " >&2\nexit 1\n"
			steps, err = []*pb.Step{{Name: src.owner + "/invalid-steps", Script: script, Hash: api.StepHash(script)}}, nil
		}
		if err != nil {
			return fmt.Errorf("read %s's %s at %s: %w", r.GetId(), src.dir, short(commit), err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.repoSteps.put(key, steps)
	return steps, nil
}

// withCacheAt runs read in r's cache repo once it holds commit, holding the
// cache's lock.
func (e *Engine) withCacheAt(ctx context.Context, r *pb.Repo, commit string, read func(gitops.Git) error) error {
	dir := e.stepsCacheDir(r.GetUrl())
	l := e.repoSteps.lock(dir)
	l.Lock()
	defer l.Unlock()
	g, err := e.stepsCacheAt(ctx, dir, r, commit)
	if err != nil {
		return (&api.Error{Code: api.CodeRepoUnreachable, Message: fmt.Sprintf("cannot fetch %s at %s to read its setup: %v", r.GetId(), short(commit), err), Retryable: true}).
			WithSuggestion("check that this node can reach the repo (hotbed repo ls; the config repo: hotbed config show); retry once it can")
	}
	return read(g)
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
