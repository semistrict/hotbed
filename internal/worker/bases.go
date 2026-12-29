package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitauth"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/reposteps"
	hotbedruntime "github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/shell"
	"github.com/semistrict/hotbed/internal/storage"
	"google.golang.org/protobuf/proto"
)

// errNoLocalBaseImage is a chroot base asked of a worker whose workspaces
// are all VMs: it keeps no local base image to clone one from.
var errNoLocalBaseImage = api.Errorf(api.CodePlatformNotSupported, "this worker keeps no local base image to build a chroot base from: its workspaces are all VMs").
	WithSuggestion("create the workspace with --runtime vm")

// setBaseImage records that base baseID was cloned from shared base image
// key.
func (e *Engine) setBaseImage(baseID, key string) {
	if baseID == "" || key == "" {
		return
	}
	e.baseImagesMu.Lock()
	defer e.baseImagesMu.Unlock()
	e.baseImages[baseID] = key
}

// baseImageOf is the shared base image base baseID was cloned from, if this
// worker built it.
func (e *Engine) baseImageOf(baseID string) (string, bool) {
	e.baseImagesMu.Lock()
	defer e.baseImagesMu.Unlock()
	k, ok := e.baseImages[baseID]
	return k, ok
}

func (e *Engine) forgetBaseImage(baseID string) {
	e.baseImagesMu.Lock()
	defer e.baseImagesMu.Unlock()
	delete(e.baseImages, baseID)
}

const (
	building = pb.BaseState_BASE_STATE_BUILDING
	warm     = pb.BaseState_BASE_STATE_WARM
	stale    = pb.BaseState_BASE_STATE_STALE
	broken   = pb.BaseState_BASE_STATE_FAILED
)

func baseVolume(project string, gen int32) string { return fmt.Sprintf("bases/%s/g%d", project, gen) }

func baseSnapshot(project string, gen int32) string { return fmt.Sprintf("%s-g%d", project, gen) }

// baseFor returns the base a new workspace of p forks: the newest warm base
// when it has every repo at its branch's head and has run the project's
// steps as they are, or the generation being built to bring it there,
// started now when none is. Bases are only ever brought up to date here,
// when a workspace asks: nothing builds in the background.
//
// When the newest generation already failed for the same commits and
// steps, nothing is built again: the workspace gets the newest warm base,
// and note says why it is not up to date.
func (e *Engine) baseFor(ctx context.Context, p *pb.HostedProject) (b *pb.Base, note string, err error) {
	b, note, _, err = e.baseForWithOpts(ctx, p, false, false)
	return b, note, err
}

func (e *Engine) baseForWithOpts(ctx context.Context, p *pb.HostedProject, allowBackground, background bool) (b *pb.Base, note string, deferBG bool, err error) {
	b, note, deferBG, _, err = e.baseForWithSetup(ctx, p, allowBackground, background)
	return b, note, deferBG, err
}

func (e *Engine) baseForWithSetup(ctx context.Context, p *pb.HostedProject, allowBackground, background bool) (b *pb.Base, note string, deferBG bool, setup projectSetup, err error) {
	setup, err = e.projectAt(ctx, p)
	if err != nil {
		return nil, "", false, projectSetup{}, err
	}
	p, h := setup.project, setup.heads
	if setup.configBase {
		// This node's base image (BaseImage) is its own, as built: a local
		// chroot base cannot take the one the config repo says.
		return nil, "", false, projectSetup{}, api.Errorf(api.CodeInvalidArgs, "project %s's bases build from the base image the cluster's config repo says, which this node's chroot workspaces cannot", p.Name).
			WithSuggestion("run it on a node with vm workspaces, or empty the config repo's base/")
	}
	baseImgKey := e.baseImageKey()
	want := recipe(p, h, baseImgKey)
	setupHash := projectSetupHash(p)
	e.mu.Lock()
	var newest, newestWarm, buildingWant *pb.Base
	for _, b := range e.bases {
		if b.Project != p.Name || isCladefsBase(b) {
			continue
		}
		if b.State == building && b.Recipe == want {
			buildingWant = b
		}
		if newest == nil || b.Generation > newest.Generation {
			newest = b
		}
		if b.State == warm && (newestWarm == nil || b.Generation > newestWarm.Generation) {
			newestWarm = b
		}
	}
	scratch := false
	coldReason := ""
	switch {
	case newestWarm == nil:
		coldReason = "no_previous_base"
	case p.ScratchEpoch > newestWarm.ScratchEpoch:
		scratch = true
		coldReason = "scratch_epoch"
	default:
		if got, ok := e.baseImageOf(newestWarm.Id); ok {
			if got != baseImgKey {
				scratch = true
				coldReason = "base_image_changed"
			}
		} else if !baseimage.MatchesKey(e.cfg.Store.Path(baseVolume(p.Name, newestWarm.Generation)), baseImgKey) {
			scratch = true
			coldReason = "base_image_changed"
		}
	}
	if !scratch && h.at(newestWarm) && len(toRun(p, newestWarm, h)) == 0 {
		defer e.mu.Unlock()
		return clone(newestWarm), "", false, setup, nil
	}
	required := localBaseHasStructuralDrift(p, newestWarm, scratch)
	if buildingWant != nil && (required || !allowBackground || newestWarm == nil) {
		out := clone(buildingWant)
		e.mu.Unlock()
		return out, "", false, setup, nil // already on its way
	}
	if newest != nil && newest.State == broken && newest.Recipe == want {
		defer e.mu.Unlock()
		why := baseFailure(newest)
		if newestWarm == nil {
			return nil, "", false, projectSetup{}, api.Errorf(api.CodeWorkspaceFailed, "%s", why).
				WithSuggestion(reposteps.FixFailed)
		}
		return clone(newestWarm), fmt.Sprintf("on %s, not up to date: %s", newestWarm.Id, why), false, setup, nil
	}
	prevID := ""
	if newestWarm != nil {
		prevID = newestWarm.Id
	}
	dec := e.freshenBudget.decide(
		e.now(), p.Name, hotbedruntime.KindCladefs, want, setupHash, p.ScratchEpoch,
		prevID, newestWarm != nil, required, allowBackground, background,
	)
	switch dec.action {
	case freshenActionSkip:
		defer e.mu.Unlock()
		if newestWarm != nil {
			if dec.throttledUntilMs > 0 {
				slog.Info("skipping optional base freshen (throttled)",
					"project", p.Name, "warmBase", newestWarm.Id,
					"nextAllowedAt", time.UnixMilli(dec.throttledUntilMs).Format(time.RFC3339))
			}
			return clone(newestWarm), dec.note, false, setup, nil
		}
		return nil, "", false, projectSetup{}, dec.err
	case freshenActionDeferBackground:
		defer e.mu.Unlock()
		return clone(newestWarm), "", true, setup, nil
	}
	gen := int32(1)
	if newest != nil {
		gen = newest.Generation + 1
	}
	var from *pb.Base
	if !scratch && newestWarm != nil {
		from = clone(newestWarm)
		coldReason = ""
	}
	e.mu.Unlock()
	if required {
		e.cancelBgFreshen(p.Name)
	}
	b, err = e.startFreshenWithOpts(ctx, p, gen, from, coldReason, h, want, !required)
	return b, "", false, setup, err
}

// baseInterruptedLocked settles b, whose freshen was stopped before it
// finished through no fault of its own (why, as its command's reason says):
// it is not failed but stale, unbuilt, so nothing holds it against the
// project's steps and the next run freshens again (issue 49). Its steps are
// kept, the one it was stopped in not ok, to show how far it got. Call with
// e.mu held.
func (e *Engine) baseInterruptedLocked(b *pb.Base, why string) {
	b.State = stale
	b.BuiltAt = nil
	b.CurrentStep, b.CurrentStepIndex, b.CurrentStepStartedAt = "", 0, 0
	b.FailureReason = fmt.Sprintf("stopped before it finished (%s); the next run freshens it again", cmp.Or(why, "cancelled"))
	why = baseFailure(b)
	e.saveBase(b, change{what: "stale", detail: why, feed: feed(feedBase, why, ref("command", b.Command))})
}

// unbuilt says whether b's freshen ended without building it: failed, or
// stopped part way (stale with no build time). Workspaces waiting on it
// must give up on it (baseFailed).
func unbuilt(b *pb.Base) bool {
	return b.State == broken || b.State == stale && b.GetBuiltAt() == 0
}

// baseFailure says why an unbuilt base was not built.
func baseFailure(b *pb.Base) string {
	if b.State == stale {
		return fmt.Sprintf("base %s was not built: %s (its log is command %s)", b.Id, b.FailureReason, b.Command)
	}
	if s := failedStep(b); s != "" {
		return fmt.Sprintf("base %s failed at step %s (its log is command %s)", b.Id, s, b.Command)
	}
	return fmt.Sprintf("base %s failed to freshen (its log is command %s)", b.Id, b.Command)
}

// remoteHeads asks each of the project's remotes for the commit its branch
// is at.
func (e *Engine) remoteHeads(ctx context.Context, p *pb.HostedProject) (heads, error) {
	h := heads{}
	for _, r := range p.Repos {
		commit, err := e.remoteHead(ctx, r)
		if err != nil {
			return nil, err
		}
		h[r.Id] = commit
	}
	return h, nil
}

func (e *Engine) validateRepoURL(raw string) error {
	if e.cfg.AllowLocalRepos {
		return gitops.ValidateRepoURLAllowLocal(raw)
	}
	return gitops.ValidateRepoURL(raw)
}

func validateBranchName(branch string) error {
	if branch == "" {
		return nil
	}
	if strings.HasPrefix(branch, "-") ||
		strings.HasPrefix(branch, "/") ||
		strings.HasSuffix(branch, "/") ||
		strings.HasSuffix(branch, ".") ||
		strings.HasSuffix(branch, ".lock") ||
		strings.Contains(branch, "..") ||
		strings.Contains(branch, "//") ||
		strings.Contains(branch, "@{") ||
		strings.ContainsAny(branch, `*?[]~^:\`) {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	for _, r := range branch {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("invalid branch name %q", branch)
		}
	}
	return nil
}

// parseLSRemote extracts the single exact commit SHA matching ref from
// `git ls-remote` output, rejecting missing, malformed, or ambiguous matches.
func parseLSRemote(out, url, ref string) (string, error) {
	var commit string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, gotRef, ok := strings.Cut(line, "\t")
		if !ok {
			return "", fmt.Errorf("unexpected ls-remote output from %s for %s", url, ref)
		}
		if gotRef != ref {
			continue
		}
		if gitops.ValidateSHA(sha) != nil {
			return "", fmt.Errorf("%s returned invalid commit %q for %s", url, sha, ref)
		}
		if commit != "" {
			return "", fmt.Errorf("%s returned ambiguous matches for %s", url, ref)
		}
		commit = sha
	}
	if commit == "" {
		return "", fmt.Errorf("%s has no %s", url, ref)
	}
	return commit, nil
}

const (
	defaultRemoteHeadTimeout = 30 * time.Second
	defaultRemoteHeadBackoff = time.Second
)

// remoteHead asks the remote for the commit the repo's branch is at.
// Each attempt is bounded so a blackholed TCP SYN does not stall for
// libcurl's 300s default connect timeout before retrying once on transient
// transport failures.
func (e *Engine) remoteHead(ctx context.Context, r *pb.Repo) (string, error) {
	if err := e.validateRepoURL(r.Url); err != nil {
		return "", api.Errorf(api.CodeInvalidArgs, "invalid repo URL for %s: %v", r.Id, err)
	}
	if err := validateBranchName(r.Branch); err != nil {
		return "", api.Errorf(api.CodeInvalidArgs, "invalid branch for %s: %v", r.Id, err)
	}
	ref := "HEAD"
	if r.Branch != "" {
		ref = "refs/heads/" + r.Branch
	}
	attemptTimeout := e.remoteHeadTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = defaultRemoteHeadTimeout
	}
	backoff := e.remoteHeadBackoff
	if backoff <= 0 {
		backoff = defaultRemoteHeadBackoff
	}
	lsRemote := e.lsRemoteFn
	if lsRemote == nil {
		lsRemote = func(callCtx context.Context, url, ref string) (string, error) {
			return e.git("").Run(callCtx, "ls-remote", "--", url, ref)
		}
	}

	var (
		out string
		err error
	)
	for attempt := 0; attempt < 2; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		out, err = lsRemote(callCtx, r.Url, ref)
		cancel()
		if err == nil {
			return parseLSRemote(out, r.Url, ref)
		}
		if reason, ok := gitauth.ExtractError(err); ok {
			return "", api.Errorf(api.CodeNotAuthorized, "cannot authenticate %s (%s): %s", r.Id, r.Url, reason).
				WithSuggestion("configure centralized git credentials on the controller: hotbed auth login (or gh auth token | hotbed auth set github --token-file -)")
		}
		if s := err.Error(); strings.Contains(s, "Authentication failed") || strings.Contains(s, "Invalid username or token") || strings.Contains(s, "Invalid username or password") {
			return "", api.Errorf(api.CodeNotAuthorized, "remote rejected git credentials for %s (%s): %v", r.Id, r.Url, err).
				WithSuggestion("update centralized git credentials on the controller with: hotbed auth login (or hotbed auth set)")
		}
		if attempt == 1 || ctx.Err() != nil {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			err = ctx.Err()
			attempt = 2
		case <-timer.C:
		}
	}
	return "", (&api.Error{Code: api.CodeRepoUnreachable, Message: fmt.Sprintf("cannot read %s's remote: %v", r.Id, err), Retryable: true}).
		WithSuggestion("check the repo's URL (hotbed repo ls) and that this node can reach it; retry once it can")
}

// startFreshen makes generation gen's volume, as a fork of prev (the newest
// warm base) when there is one, and queues the freshen that checks out each
// repo at its head and builds it: incrementally, unless there is nothing to
// fork.
func (e *Engine) startFreshen(ctx context.Context, p *pb.HostedProject, gen int32, prev *pb.Base, coldReason string, h heads, recipe string) (*pb.Base, error) {
	return e.startFreshenWithOpts(ctx, p, gen, prev, coldReason, h, recipe, false)
}

func (e *Engine) startFreshenWithOpts(ctx context.Context, p *pb.HostedProject, gen int32, prev *pb.Base, coldReason string, h heads, recipe string, optional bool) (*pb.Base, error) {
	if prev == nil && e.cfg.BaseImage == nil {
		return nil, errNoLocalBaseImage
	}
	createdAt := e.nowMs()
	prepStart := e.now()
	var phases []*pb.FreshenPhase
	cold := true
	vol := baseVolume(p.Name, gen)
	// No record names generation gen, but its snapshot and volume may be
	// there: left by a build that stopped midway, or by a database since
	// lost. Nothing uses them; they go first.
	snap := baseSnapshot(p.Name, gen)
	if err := e.cfg.Store.DestroySnapshot(ctx, snap); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, fmt.Errorf("clear leftover snapshot %s (workspaces of a lost worker database may still be its clones): %w", snap, err)
	}
	if err := e.cfg.Store.Destroy(ctx, vol); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, fmt.Errorf("clear leftover %s: %w", vol, err)
	}
	var baseImgKey, fromBaseID string
	if prev != nil {
		cloneStartMs := e.nowMs()
		cloneStart := e.now()
		if err := e.cfg.Store.Clone(ctx, prev.Id, vol); err != nil {
			return nil, err
		}
		cloneEndMs := e.nowMs()
		phases = append(phases, &pb.FreshenPhase{
			Name:      "clone",
			StartedAt: cloneStartMs,
			EndedAt:   &cloneEndMs,
			Seconds:   e.now().Sub(cloneStart).Seconds(),
			Detail:    "from " + prev.Id,
		})
		cold = false
		fromBaseID = prev.Id
		if k, ok := e.baseImageOf(prev.Id); ok {
			baseImgKey = k
		} else if k, ok := readBaseImageMarkerSafe(e.cfg.Store.Path(baseVolume(prev.Project, prev.Generation))); ok {
			baseImgKey = k
		}
	} else {
		imgStartMs := e.nowMs()
		imgStart := e.now()
		baseSnap, _, err := e.cfg.BaseImage.Ensure(ctx)
		if err != nil {
			return nil, fmt.Errorf("ensure shared base image: %w", err)
		}
		imgEndMs := e.nowMs()
		phases = append(phases, &pb.FreshenPhase{
			Name:      "base_image",
			StartedAt: imgStartMs,
			EndedAt:   &imgEndMs,
			Seconds:   e.now().Sub(imgStart).Seconds(),
			Detail:    baseSnap,
		})
		cloneStartMs := e.nowMs()
		cloneStart := e.now()
		if err := e.cfg.Store.Clone(ctx, baseSnap, vol); err != nil {
			return nil, fmt.Errorf("clone base image %s into %s: %w", baseSnap, vol, err)
		}
		cloneEndMs := e.nowMs()
		phases = append(phases, &pb.FreshenPhase{
			Name:      "clone",
			StartedAt: cloneStartMs,
			EndedAt:   &cloneEndMs,
			Seconds:   e.now().Sub(cloneStart).Seconds(),
			Detail:    "from " + baseSnap,
		})
		baseImgKey = baseSnap
	}
	prepSeconds := e.now().Sub(prepStart).Seconds()
	id := fmt.Sprintf("f-%s-g%d-%s", p.Name, gen, randomHex(3))
	now := e.nowMs()
	run := toRun(p, prev, h)
	b := &pb.Base{
		Id: snap, Project: p.Name, NodeId: e.cfg.NodeID, Generation: gen,
		State: building, Cold: cold, ColdReason: coldReason, FromBaseId: fromBaseID,
		Runtime: hotbedruntime.KindCladefs, CreatedAt: createdAt, PrepSeconds: prepSeconds,
		TotalSteps: int32(len(run)), Phases: phases,
		Command: id, ScratchEpoch: p.ScratchEpoch, Steps: plannedSteps(p, prev, run), Recipe: recipe,
		SetupRevision: proto.Int64(p.SetupRevision),
	}
	for _, r := range p.Repos {
		b.Repos = append(b.Repos, &pb.BaseRepo{Repo: r.Id, Commit: h[r.Id]})
	}
	limits := &pb.CommandLimits{
		CpuWeight:        100,
		HardLimitSeconds: e.freshenBudget.hardLimitSeconds(optional),
	}
	if optional {
		limits.Priority = optionalFreshenPriority
		limits.CpuWeight = optionalFreshenCPUWeight
	}
	c := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id: id, NodeId: e.cfg.NodeID, Argv: fmt.Sprintf("freshen %s g%d", p.Name, gen), Project: p.Name,
			Args: []string{"/bin/bash", "-c", freshenScript(p.Repos, h, repoIDs(prev), run)}, Kind: "freshen",
			Runtime: hotbedruntime.KindCladefs,
			State:   queued, QueuedAt: now, Limits: limits,
			Timeline: []*pb.CommandEvent{{At: now, What: "queued", Detail: "base " + b.Id}},
		},
		Project: p.Name, Agent: "hotbed", Volume: vol, Dir: WorkPath, BaseId: b.Id,
	})
	c.freshenSetupHash = projectSetupHash(p)
	e.mu.Lock()
	defer e.mu.Unlock()
	c.cmd().Limits.MemoryLowBytes = e.freshenGuarantee(p.Name)
	from := "from nothing"
	if !cold {
		from = fmt.Sprintf("from g%d", prev.Generation)
	}
	if baseImgKey != "" {
		e.setBaseImage(b.Id, baseImgKey)
	}
	e.bases[b.Id] = b
	e.saveBase(b, change{
		what: "building", detail: from,
		feed: feed(feedBase, fmt.Sprintf("base %s g%d building %s at %s", p.Name, gen, from, describeHeads(b.Repos)), ref("command", id)),
	})
	e.commands[id] = c
	e.saveCommand(c, change{what: "queued", detail: "base " + b.Id})
	e.dropSuperseded(p.Name)
	e.stepSoon()
	return clone(b), nil
}

const (
	// defaultFreshenMaxVCPUs and defaultFreshenMaxMemoryBytes bound temporary
	// VM base-freshen guests so large hosts (e.g. 48-64 core, 168 GiB nodes)
	// do not hand the whole node to a base build. Without this ceiling,
	// self-sizing build scripts expand parallelism to full host RAM, push
	// sibling VMs into swap, and ratchet the freshen memory reservation up to
	// ~68 GiB.
	defaultFreshenMaxVCPUs       = 16
	defaultFreshenMaxMemoryBytes = 24 << 30 // 24 GiB
)

// freshenVMSizeLocked returns the vCPU count and guest RAM budget for a VM
// base freshen on this worker, capped at defaultFreshenMaxVCPUs and
// defaultFreshenMaxMemoryBytes. Call with e.mu held.
func (e *Engine) freshenVMSizeLocked() (vcpus int32, memBytes int64) {
	if e.cfg.VM != nil {
		if v := e.cfg.VM.EffectiveVCPUs(); v > 0 {
			vcpus = int32(v)
		}
		if mib := e.cfg.VM.EffectiveMemMiB(); mib > 0 {
			memBytes = int64(mib) << 20
		}
	}
	if vcpus <= 0 && e.resources.GetCpus() > 0 {
		vcpus = e.resources.GetCpus()
	}
	if memBytes <= 0 && e.resources.GetMemoryBytes() > 0 {
		memBytes = e.resources.GetMemoryBytes()
	}
	if vcpus > defaultFreshenMaxVCPUs {
		vcpus = defaultFreshenMaxVCPUs
	}
	if memBytes > defaultFreshenMaxMemoryBytes {
		memBytes = defaultFreshenMaxMemoryBytes
	}
	return vcpus, memBytes
}

// freshenGuarantee is the memory a freshen of project is guaranteed: the
// last local measurement (or retained base peak when unmeasured), capped at
// the current node budget so a drained node can always start the build.
// Call with e.mu held.
func (e *Engine) freshenGuarantee(project string) int64 {
	peak := e.freshenPeak(project)
	if lim := e.admitLimit(); lim > 0 {
		peak = min(peak, lim)
	}
	return peak
}

// freshenPeak returns the project's measured local freshen peak. Once a
// completed local build has recorded HeldBytes, trust it so a smaller completed
// build can shrink the reservation instead of staying pinned forever to an
// older retained base row in e.bases. Call with e.mu held.
func (e *Engine) freshenPeak(project string) int64 {
	if peak, ok := e.freshenBudget.authoritativeHeldBytes(project); ok {
		return peak
	}
	peak := e.freshenBudget.heldBytes(project)
	for _, b := range e.bases {
		if b.Project == project {
			peak = max(peak, b.PeakMemoryBytes)
		}
	}
	return peak
}

// describeHeads names each repo's commit, shortened: hotbed 1a2b3c4d5e.
func describeHeads(repos []*pb.BaseRepo) string {
	if len(repos) == 0 {
		return "no repos"
	}
	parts := make([]string, len(repos))
	for i, r := range repos {
		parts[i] = r.Repo + " " + short(r.Commit)
	}
	return strings.Join(parts, ", ")
}

// freshenScript checks out each of repos at its head, detached, with its
// submodules, in /work/<repo>, prints a ::hotbed-head:: line naming the
// commit each holds, removes the checkouts of the repos in had that repos no
// longer names, and runs the steps the generation needs in /work. Every
// value that reaches bash (URLs, commits, paths) is single-quoted: a URL is
// whatever the project's owner wrote.
func freshenScript(repos []*pb.Repo, h heads, had []string, run []*pb.Step) string {
	var b strings.Builder
	q := shell.Quote
	fmt.Fprintf(&b, "set -euo pipefail\nmkdir -p %s\n", q(WorkPath))
	held := map[string]bool{}
	for _, r := range repos {
		held[r.GetId()] = true
		if validateID(r.GetId()) != nil {
			continue
		}
		for _, alias := range r.GetAliasIds() {
			if alias == "" || alias == r.GetId() || validateID(alias) != nil {
				continue
			}
			// Preserve an existing checkout under a pre-rename repo ID (keeping
			// its git objects and build cache) before removing retired dirs.
			oldDir := q(WorkPath + "/" + alias)
			newDir := q(WorkPath + "/" + r.GetId())
			fmt.Fprintf(&b, "if [ ! -e %s ] && [ -d %s/.git ]; then mv %s %s; fi\n", newDir, oldDir, oldDir, newDir)
		}
	}
	for _, id := range had {
		// A repo ID is one path element (validateID); never let one that is
		// not reach rm -rf.
		if !held[id] && validateID(id) == nil {
			fmt.Fprintf(&b, "rm -rf %s\n", q(WorkPath+"/"+id))
		}
	}
	b.WriteString("t_git=${EPOCHREALTIME//[!0-9]/}\n")
	writeCheckoutReposScript(&b, WorkPath, repos, h, true)
	b.WriteString("printf '::hotbed:: phase-done git %d\\n' \"$(( ${EPOCHREALTIME//[!0-9]/} - t_git ))\"\n")
	fmt.Fprintf(&b, "cd %s\n", q(WorkPath))
	b.WriteString(stepsScript(run))
	return b.String()
}

// writeCheckoutReposScript appends bash commands that clone (if missing),
// fetch, detach-checkout, and update submodules for each repo in repos at its
// commit in h under workDir. When includeGC is true (base freshens), it also
// compacts accumulated non-promisor sync packs and ensures a default rustup
// toolchain.
func writeCheckoutReposScript(b *strings.Builder, workDir string, repos []*pb.Repo, h heads, includeGC bool) {
	q := shell.Quote
	for _, r := range repos {
		id, commit := q(r.GetId()), q(h[r.GetId()])
		fmt.Fprintf(b, "cd %s\n", q(workDir))
		// Blobless: a base needs the files of the commits it checks out, not every version of
		// every file (cladefs's history is 2.5 GiB of packs); git fetches others when asked for.
		// --progress streams live object/checkout counts into the freshen log so workspace
		// status and Cockpit show progress on huge monorepos (board 16940).
		fmt.Fprintf(b, "if [ ! -d %s/.git ]; then printf '::hotbed:: git-phase %%s\\n' %s; git clone --progress --filter=blob:none --no-checkout -- %s %s; fi\n", id, q("cloning "+r.GetId()), q(r.GetUrl()), id)
		fmt.Fprintf(b, "cd %s\n", id)
		if u := r.GetUrl(); u != "" {
			// An incremental freshen forked from an auto-captured workspace base
			// (e.g. one initialized by sync without cloning) may lack an origin
			// remote or point it elsewhere; ensure origin targets the repo URL.
			fmt.Fprintf(b, "git remote set-url origin %s 2>/dev/null || git remote add origin %s\n", q(u), q(u))
		}
		// --no-lazy-fetch keeps cat-file -e strictly local: on a blobless partial
		// clone, plain `git cat-file -e <missing-sha>^{commit}` silently runs an
		// unfiltered promisor fetch from origin (downloading blobs without
		// --filter=blob:none and hiding progress in /dev/null).
		fmt.Fprintf(b, "if ! git --no-lazy-fetch cat-file -e %s 2>/dev/null; then printf '::hotbed:: git-phase %%s\\n' %s; git fetch --progress --force --no-tags --filter=blob:none origin %s || git fetch --progress --force --no-tags --filter=blob:none origin; fi\n", q(h[r.GetId()]+"^{commit}"), q("fetching "+r.GetId()), commit)
		fmt.Fprintf(b, "printf '::hotbed:: git-phase %%s\\n' %s\n", q("checking out "+r.GetId()))
		fmt.Fprintf(b, "git checkout --progress --detach --force %s\n", commit)
		if includeGC {
			// Incremental freshens built on auto-captured workspace bases can inherit
			// dozens of overlapping non-promisor sync packfiles and dead sync reflogs.
			// Count only non-promisor packs so blobless partial clones (which keep
			// multiple .promisor packs permanently) do not run git gc on every freshen.
			b.WriteString(`non_prom=0; for p in .git/objects/pack/*.pack; do [ -e "$p" ] || break; [ -e "${p%.pack}.promisor" ] || non_prom=$((non_prom+1)); done; if [ "$non_prom" -ge 8 ]; then git update-ref -d refs/hotbed/sync 2>/dev/null || true; git update-ref -d refs/hotbed/base 2>/dev/null || true; git reflog expire --expire=now --expire-unreachable=now --all 2>/dev/null || true; git gc --prune=now --quiet 2>/dev/null || true; fi` + "\n")
		}
		fmt.Fprintf(b, "if [ -f .gitmodules ]; then printf '::hotbed:: git-phase %%s\\n' %s; git submodule update --progress --init --recursive --force --filter=blob:none --jobs=8; fi\n", q("updating submodules of "+r.GetId()))
		if includeGC {
			// A workspace's own toolchain home starts empty; give rustup a default
			// when the repo does not pin one.
			b.WriteString(`if [ -f Cargo.toml ] && [ ! -f rust-toolchain.toml ] && [ ! -f rust-toolchain ] && command -v rustup >/dev/null; then rustup show active-toolchain >/dev/null 2>&1 || rustup default stable; fi` + "\n")
		}
		fmt.Fprintf(b, "printf '%%s %%s\\n' %s \"$(git rev-parse HEAD)\"\n", q("::hotbed-head:: "+r.GetId()))
		fmt.Fprintf(b, "printf '%%s %%s\\n' %s \"$(git show -s --format=%%ct HEAD 2>/dev/null || echo 0)\"\n", q("::hotbed-head-time:: "+r.GetId()))
	}
}

// repoIDs names the repos base b holds.
func repoIDs(b *pb.Base) []string {
	ids := make([]string, 0, len(b.GetRepos()))
	for _, r := range b.GetRepos() {
		ids = append(ids, r.Repo)
	}
	return ids
}

// freshened finishes a base whose freshen ended: a snapshot makes it warm.
// Call without e.mu held; Store.Snapshot, git log, and toolchain inspection
// run outside e.mu while b.State stays building so worker RPCs do not stall
// and no CreateWorkspace can race cloning an unfinished snapshot.
func (e *Engine) freshened(ctx context.Context, c *command, ok bool, seconds float64, units int) {
	e.mu.Lock()
	b, found := e.bases[c.rec.BaseId]
	if !found || b.State != building || e.finalizingBases[b.Id] {
		e.mu.Unlock()
		return // dropped as superseded while it built, or already finalizing
	}
	b.PeakMemoryBytes = c.rec.PeakHeldBytes
	e.freshenBudget.recordHeld(b.Project, b.PeakMemoryBytes, ok)
	b.Steps = c.out.settle(b.Steps)
	b.GitSeconds = c.out.gitSeconds()
	b.CurrentStep = ""
	b.CurrentStepIndex = 0
	b.CurrentStepStartedAt = 0
	b.Baked = nil
	for _, s := range b.Steps {
		if s.Ok {
			b.Baked = append(b.Baked, s.Name)
		}
	}
	var activeRunSecs float64
	if c.cmd().StartedAt != nil {
		endedAt := e.nowMs()
		if c.cmd().EndedAt != nil {
			endedAt = *c.cmd().EndedAt
		}
		activeRunSecs = commandActiveSeconds(c.cmd(), endedAt)
	}
	hasWarmLocal := false
	for _, o := range e.bases {
		if o.Project == b.Project && !isCladefsBase(o) && o.State == warm {
			hasWarmLocal = true
			break
		}
	}
	setupHash := c.freshenSetupHash
	if setupHash == "" {
		if proj := e.projects[b.Project]; proj != nil {
			setupHash = projectSetupHash(proj)
		}
	}
	if !ok && (e.closing || c.interrupted()) {
		activeDur := time.Duration((b.PrepSeconds + activeRunSecs) * float64(time.Second))
		e.freshenBudget.recordInterrupted(e.now(), b.Project, hotbedruntime.KindCladefs, activeDur)
		e.baseInterruptedLocked(b, c.cmd().Reason)
		e.baseFailed(b, baseFailure(b))
		e.mu.Unlock()
		return
	}
	if !ok {
		now := e.nowMs()
		b.State = broken
		b.BuiltAt = &now
		b.BuildSeconds = seconds
		why := baseFailure(b)
		if c.cmd().Reason != "" && failedStep(b) == "" {
			why = fmt.Sprintf("base %s failed: %s (its log is command %s)", b.Id, c.cmd().Reason, c.cmd().Id)
		}
		b.FailureReason = cmp.Or(c.cmd().Reason, why)
		stepFailed := failedStep(b) != ""
		activeDur := time.Duration((b.PrepSeconds + activeRunSecs) * float64(time.Second))
		e.freshenBudget.recordFailure(
			e.now(), b.Project, hotbedruntime.KindCladefs, b.Recipe, setupHash,
			b.ScratchEpoch, b.Id, c.cmd().Id, why,
			stepFailed, hasWarmLocal, activeDur,
		)
		e.saveBase(b, change{what: "failed", detail: why, feed: feed(feedFail, why, ref("command", c.cmd().Id))})
		e.baseFailed(b, why)
		e.mu.Unlock()
		return
	}
	baseID := b.Id
	vol := baseVolume(b.Project, b.Generation)
	volPath := e.cfg.Store.Path(vol)
	repoNames := make([]string, len(b.Repos))
	for i, r := range b.Repos {
		repoNames[i] = r.Repo
	}
	e.finalizingBases[baseID] = true
	snapStartMs := e.nowMs()
	snapStart := e.now()
	b.Progress = 1
	e.saveBase(b, change{what: "finalizing", detail: "snapshot"})
	e.mu.Unlock()

	snapErr := e.cfg.Store.Snapshot(ctx, vol, baseID)
	type repoMetadata struct {
		message   string
		toolchain string
	}
	var repoMeta map[string]repoMetadata
	if snapErr == nil {
		repoMeta = make(map[string]repoMetadata, len(repoNames))
		for _, repo := range repoNames {
			repoRoot, src, err := openRepoRoot(volPath, repo)
			if err != nil {
				slog.Warn("open base repo", "base", baseID, "repo", repo, "err", err)
				continue
			}
			var meta repoMetadata
			if err := verifyCheckoutPath(volPath, repoRoot, src); err != nil {
				slog.Warn("verify base repo path", "base", baseID, "repo", repo, "err", err)
			} else if g, err := e.gitIn(volPath, src); err != nil {
				slog.Warn("read base commit message", "base", baseID, "repo", repo, "err", err)
			} else if msg, err := runWithin(ctx, gitDeadline, func(ctx context.Context) (string, error) {
				return g.Run(ctx, "log", "-1", "--format=%s")
			}); err == nil {
				meta.message = msg
			} else if ctx.Err() == nil {
				slog.Warn("read base commit message", "base", baseID, "repo", repo, "err", err)
			}
			meta.toolchain = toolchainFromRoot(repoRoot)
			repoRoot.Close()
			repoMeta[repo] = meta
		}
	}

	e.mu.Lock()
	delete(e.finalizingBases, baseID)
	snapEndMs := e.nowMs()
	snapSecs := e.now().Sub(snapStart).Seconds()
	b, found = e.bases[baseID]
	if !found || b.State != building {
		e.mu.Unlock()
		if !found && snapErr == nil {
			if err := e.cfg.Store.DestroySnapshot(ctx, baseID); err != nil && !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, storage.ErrInUse) && ctx.Err() == nil {
				slog.Warn("delete orphaned base snapshot", "base", baseID, "err", err)
			}
		} else if found {
			e.collectSoon()
		}
		return
	}
	b.FinalizeSeconds = snapSecs
	b.Phases = append(b.Phases, &pb.FreshenPhase{
		Name:      "snapshot",
		StartedAt: snapStartMs,
		EndedAt:   &snapEndMs,
		Seconds:   snapSecs,
	})
	if snapErr != nil {
		if e.closing && errors.Is(snapErr, context.Canceled) {
			e.mu.Unlock()
			return
		}
		slog.Error("snapshot base", "base", b.Id, "err", snapErr)
		b.State = broken
		why := fmt.Sprintf("base %s could not be snapshotted: %v", b.Id, snapErr)
		b.FailureReason = why
		activeDur := time.Duration((b.PrepSeconds + activeRunSecs + snapSecs) * float64(time.Second))
		e.freshenBudget.recordFailure(
			e.now(), b.Project, hotbedruntime.KindCladefs, b.Recipe, setupHash,
			b.ScratchEpoch, b.Id, c.cmd().Id, why,
			false, hasWarmLocal, activeDur,
		)
		e.saveBase(b, change{what: "failed", detail: why, feed: feed(feedFail, why, nil)})
		e.baseFailed(b, why)
		e.mu.Unlock()
		return
	}
	now := e.nowMs()
	b.State = warm
	b.BuiltAt = &now
	b.BuildSeconds = seconds
	b.Progress = 1
	activeDur := time.Duration((b.PrepSeconds + activeRunSecs + snapSecs) * float64(time.Second))
	e.freshenBudget.recordSuccess(e.now(), b.Project, hotbedruntime.KindCladefs, activeDur)
	if b.Cold {
		b.Units = int32(units)
	} else if prev := e.previousBase(b); prev != nil {
		b.Units = prev.Units
	}
	for _, r := range b.Repos {
		if m, ok := repoMeta[r.Repo]; ok {
			r.Message = m.message
			r.Toolchain = m.toolchain
		}
	}
	// It takes over from older generations; one that finished behind a
	// newer warm one is stale itself.
	for _, o := range e.bases {
		if o == b || o.Project != b.Project || isCladefsBase(o) || o.State != warm {
			continue
		}
		if o.Generation < b.Generation {
			o.State = stale
			e.saveBase(o, change{what: "stale", detail: "superseded by " + b.Id})
		} else {
			b.State = stale
		}
	}
	if e.projectRemoved(b.Project) {
		b.State = stale // the node stopped keeping its project while it freshened
	}
	what := "warm"
	if b.State == stale {
		what = "stale"
	}
	e.saveBase(b, change{what: what, feed: feed(feedBase, fmt.Sprintf("base %s g%d warm · built in %s", b.Project, b.Generation, dur(seconds)), nil)})
	e.collectSoon()
	e.startBgLocked(func(ctx context.Context) {
		e.forkPrepared(ctx, baseID)
	})
	e.mu.Unlock()
}

func (e *Engine) previousBase(b *pb.Base) *pb.Base {
	var prev *pb.Base
	for _, o := range e.bases {
		if o.Project == b.Project && !isCladefsBase(o) && o.Generation < b.Generation && (prev == nil || o.Generation > prev.Generation) {
			prev = o
		}
	}
	return prev
}

// collectBases deletes generations that are stale or failed and that no
// live workspace was forked from. A project's newest generation stays
// recorded even when it failed, so the same commits are not built again and
// again; only its volume goes. The records of a project the node no longer
// keeps go too.
func (e *Engine) collectBases(ctx context.Context) {
	type cladefsBaseKey struct {
		project string
		kind    string
	}
	e.mu.Lock()
	newest := map[string]int32{}
	newestCladefs := map[cladefsBaseKey]int32{}
	for _, b := range e.bases {
		if isCladefsBase(b) {
			key := cladefsBaseKey{b.Project, cladefsBaseRuntimeKind(b.Id)}
			newestCladefs[key] = max(newestCladefs[key], b.Generation)
			continue
		}
		newest[b.Project] = max(newest[b.Project], b.Generation)
	}
	// A VM-only cladefs worker (no local base image, runtime list excludes
	// chroot/cladefs) cannot use or supersede legacy local ZFS/btrfs chroot
	// bases (e.g. hotbed-g70, cladefs-g80 left behind after migrating a node
	// to VM-only). Collect unused legacy local bases even if marked warm.
	vmOnly := e.cladefs() != nil && e.cfg.BaseImage == nil && !slices.Contains(e.resources.GetRuntimes(), hotbedruntime.KindCladefs)
	var dead []*pb.Base
	for _, b := range e.bases {
		if e.finalizingBases[b.Id] {
			continue
		}
		legacyChrootOnVMOnly := vmOnly && !isCladefsBase(b) && b.State != building
		if b.State != stale && b.State != broken && !legacyChrootOnVMOnly {
			continue
		}
		used := false
		for _, w := range e.workspaces {
			if w.ws().BaseId == b.Id && w.ws().State != pb.WorkspaceState_WORKSPACE_STATE_RELEASED {
				used = true
				break
			}
		}
		if isCladefsBase(b) {
			// R2 cell retirement is owned by VMBackend/CladefsFUSEBackend baseRetirer;
			// remove stale, removed-project, or superseded failed records from e.bases
			// once unused (keeping only the newest failed generation per project and
			// runtime kind so the latest failure stays visible without accumulating
			// dead failed rows forever).
			key := cladefsBaseKey{b.Project, cladefsBaseRuntimeKind(b.Id)}
			supersededFail := b.State == broken && b.Generation < newestCladefs[key]
			if !used && (b.State == stale || supersededFail || e.projectRemoved(b.Project)) {
				delete(e.bases, b.Id)
				e.deleteBase(b, "collected")
			}
			continue
		}
		if !used {
			dead = append(dead, b)
		}
	}
	e.mu.Unlock()
	for _, b := range dead {
		if err := e.cfg.Store.Destroy(ctx, baseVolume(b.Project, b.Generation)); err != nil && !errors.Is(err, storage.ErrNotFound) {
			slog.Error("delete base volume", "base", b.Id, "err", err)
			continue
		}
		if err := e.cfg.Store.DestroySnapshot(ctx, b.Id); err != nil && !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, storage.ErrInUse) {
			slog.Error("delete base snapshot", "base", b.Id, "err", err)
			continue
		}
		e.mu.Lock()
		if vmOnly || b.Generation < newest[b.Project] || e.projectRemoved(b.Project) {
			delete(e.bases, b.Id)
			e.forgetBaseImage(b.Id)
			e.deleteBase(b, "collected")
		}
		e.mu.Unlock()
	}
}

const maxBaseImageMarkerBytes = 256

// readBaseImageMarkerSafe reads the shared base-image key from
// <volPath>/.hotbed-baseimage-ready without following symlinks, without
// blocking on FIFOs or device nodes, and with a strict size cap.
func readBaseImageMarkerSafe(volPath string) (string, bool) {
	r, err := os.OpenRoot(volPath)
	if err != nil {
		return "", false
	}
	defer r.Close()

	lfi, err := r.Lstat(baseimage.ReadyMarker)
	if err != nil || !lfi.Mode().IsRegular() {
		return "", false
	}
	f, err := r.OpenFile(baseimage.ReadyMarker, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer f.Close()

	ffi, err := f.Stat()
	if err != nil || !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBaseImageMarkerBytes+1))
	if err != nil || len(b) > maxBaseImageMarkerBytes {
		return "", false
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", false
	}
	return key, true
}

// collectBaseImages removes superseded shared base-image volumes and snapshots
// under baseimages/ that are neither the worker's current base image nor still
// referenced by any warm, building, or finalizing project base. Snapshots that
// still have storage clones (e.g. on ZFS) are skipped until those clones go.
func (e *Engine) collectBaseImages(ctx context.Context) {
	if ctx.Err() != nil || e.cfg.BaseImage == nil {
		return
	}
	entries, err := os.ReadDir(e.cfg.Store.Path("baseimages"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("list base images", "err", err)
		}
		return
	}
	if len(entries) == 0 {
		return
	}

	live := map[string]bool{}
	if cur := e.baseImageKey(); cur != "" {
		live[cur] = true
	}

	type liveBase struct {
		id      string
		volPath string
	}
	e.mu.Lock()
	var liveBases []liveBase
	for _, b := range e.bases {
		if isCladefsBase(b) {
			continue
		}
		if b.State == warm || b.State == building || e.finalizingBases[b.Id] {
			liveBases = append(liveBases, liveBase{
				id:      b.Id,
				volPath: e.cfg.Store.Path(baseVolume(b.Project, b.Generation)),
			})
		}
	}
	e.mu.Unlock()

	for _, lb := range liveBases {
		if k, ok := e.baseImageOf(lb.id); ok {
			live[k] = true
			continue
		}
		k, ok := readBaseImageMarkerSafe(lb.volPath)
		if !ok {
			slog.Warn("skip base-image gc: cannot safely determine parent base image for live base",
				"base", lb.id, "volume", lb.volPath)
			return
		}
		live[k] = true
	}

	for _, ent := range entries {
		if ctx.Err() != nil {
			return
		}
		key := ent.Name()
		if !ent.IsDir() || !strings.HasPrefix(key, "baseimg-") {
			continue
		}
		if live[key] {
			continue
		}
		if key == e.baseImageKey() {
			continue
		}
		// Destroy the snapshot before the backing volume so ZFS never promotes
		// a dependent clone and orphans the snapshot; if clones still depend on
		// it, ErrInUse skips both until those clones are collected.
		if err := e.cfg.Store.DestroySnapshot(ctx, key); err != nil && !errors.Is(err, storage.ErrNotFound) {
			if errors.Is(err, storage.ErrInUse) || errors.Is(err, storage.ErrBusy) {
				slog.Debug("skip superseded base image snapshot still in use", "key", key, "err", err)
			} else {
				slog.Info("skip superseded base image snapshot", "key", key, "err", err)
			}
			continue
		}
		if err := e.cfg.Store.Destroy(ctx, "baseimages/"+key); err != nil && !errors.Is(err, storage.ErrNotFound) {
			if errors.Is(err, storage.ErrInUse) || errors.Is(err, storage.ErrBusy) {
				slog.Debug("skip superseded base image volume still in use", "key", key, "err", err)
			} else {
				slog.Info("skip superseded base image volume", "key", key, "err", err)
			}
			continue
		}
		slog.Info("collected superseded base image", "key", key)
	}
}

// baseProgress reads how far a building base's freshen got from its log.
// Call with e.mu held.
func (e *Engine) baseProgress(b *pb.Base) float64 {
	c, ok := e.commands[b.Command]
	if !ok {
		return 0
	}
	return c.out.progress()
}

var (
	channel = regexp.MustCompile(`channel\s*=\s*"([^"]+)"`)
	goLine  = regexp.MustCompile(`(?m)^go (\S+)`)
)

const maxToolchainBytes = 64 << 10

// toolchain names what the checkout builds with, from its pin files, anchored
// at the trusted volume root volPath so symlinked work/ or repo dirs are rejected.
func toolchain(volPath, repo string) string {
	root, _, err := openRepoRoot(volPath, repo)
	if err != nil {
		return ""
	}
	defer root.Close()
	return toolchainFromRoot(root)
}

func toolchainFromRoot(root *os.Root) string {
	for _, f := range []string{"rust-toolchain.toml", "rust-toolchain"} {
		if b, err := gitops.ReadRepoFile(root, f, maxToolchainBytes); err == nil {
			if m := channel.FindSubmatch(b); m != nil {
				return "rust " + string(m[1])
			}
			return "rust " + strings.TrimSpace(string(b))
		}
	}
	if b, err := gitops.ReadRepoFile(root, "go.mod", maxToolchainBytes); err == nil {
		if m := goLine.FindSubmatch(b); m != nil {
			return "go " + string(m[1])
		}
	}
	if fi, err := root.Stat("Cargo.toml"); err == nil && fi.Mode().IsRegular() {
		return "rust stable"
	}
	if fi, err := root.Stat("package.json"); err == nil && fi.Mode().IsRegular() {
		return "node"
	}
	return ""
}

func short(commit string) string {
	if len(commit) > 10 {
		return commit[:10]
	}
	return commit
}

// git runs git as the commands' user, in dir.
func (e *Engine) git(dir string) gitops.Git {
	env := []string{
		"HOME=" + e.home,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_HTTP_LOW_SPEED_LIMIT=1000",
		"GIT_HTTP_LOW_SPEED_TIME=60",
	}
	if e.gitAuth != nil {
		env = append(env, e.gitAuth.HostEnv()...)
	}
	return gitops.Git{Dir: dir, Cred: e.cred, Env: env}
}

// dropSuperseded stops the base builds of a project that no workspace waits
// for any more and that a newer generation follows: they would only hold
// memory and CPUs, or, parked on a full machine, never finish. Call with
// e.mu held.
func (e *Engine) dropSuperseded(project string) {
	var newest int32
	for _, b := range e.bases {
		if b.Project == project && !isCladefsBase(b) {
			newest = max(newest, b.Generation)
		}
	}
	for _, b := range e.bases {
		if b.Project != project || isCladefsBase(b) || b.State != building || b.Generation >= newest || e.waitedFor(b.Id) {
			continue
		}
		b.State = stale
		b.FailureReason = "superseded, and no workspace waits for it"
		e.saveBase(b, change{
			what: "dropped", detail: "superseded, and no workspace waits for it",
			feed: feed(feedBase, fmt.Sprintf("base %s g%d dropped: superseded, and no workspace waits for it", b.Project, b.Generation), ref("command", b.Command)),
		})
		cmdID := b.Command
		e.startBgLocked(func(ctx context.Context) {
			if _, err := e.Stop(ctx, cmdID, "its base was superseded"); err != nil && ctx.Err() == nil {
				slog.Warn("stop a superseded base build", "command", cmdID, "err", err)
			}
			e.collectSoon()
		})
	}
}

// waitedFor says whether a workspace is preparing on base. Call with e.mu held.
func (e *Engine) waitedFor(base string) bool {
	for _, w := range e.workspaces {
		if w.ws().State == preparing && w.ws().BaseId == base {
			return true
		}
	}
	return false
}
