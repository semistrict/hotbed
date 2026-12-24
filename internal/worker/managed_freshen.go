package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"google.golang.org/protobuf/proto"
)

// isCladefsBase reports whether b is an R2-backed cladefs base (Firecracker VM
// or cladefs host-FUSE) rather than a local ZFS/btrfs chroot base.
//
// Checking Runtime and managed base ID markers in addition to CladefsCell keeps
// a VM or cladefs-FUSE base classified as a cladefs base even after
// forgetCladefsCells clears CladefsCell on a bucket switch or wipe, so
// collectBases and MeasureDisk never treat it as a local ZFS/btrfs volume or
// leak stale rows forever.
func isCladefsBase(b *pb.Base) bool {
	if b == nil {
		return false
	}
	return b.GetCladefsCell() != nil ||
		b.Runtime == runtime.KindVM ||
		strings.Contains(b.Id, "-vm-") ||
		strings.Contains(b.Id, "-fuse-")
}

// isManagedFreshen reports whether c is a VM or cladefs-FUSE base freshen
// managed by startManagedFreshen rather than a chroot Engine.freshened build.
func (c *command) isManagedFreshen() bool {
	return c != nil && c.managedFreshen != nil
}

// isVMFreshen reports whether c is a Firecracker VM base freshen (runs inside a
// temporary guest VM rather than a host chroot with host tmpDir).
func (c *command) isVMFreshen() bool {
	return c != nil && c.managedFreshen != nil && c.managedFreshen.vmID != ""
}

type managedFreshen struct {
	// rootDir, when non-empty, is the host FUSE mount rootfs for a cladefs-FUSE
	// base build (used instead of e.volPath(c.rec.Volume)).
	rootDir string
	// vmID, when non-empty, is the temporary Firecracker VM ID ("base-<baseID>")
	// for a VM base build, which its command runs in (guestExecutor).
	vmID string
	// beforeStart, when non-nil, runs inside admit() after admission checks pass
	// and before its executor starts it (e.g. booting the temporary base VM).
	beforeStart func(ctx context.Context) error
	// onStartFail, when non-nil, runs if Units.Start fails or the command is
	// cancelled after beforeStart succeeded (e.g. stopping the temporary base VM).
	onStartFail func()
	// done closes once endBy() finishes the command (and dropTmp completes for
	// host-chroot FUSE builds).
	done chan struct{}
}

// managedFreshenSpec describes a VM or cladefs-FUSE project base build to be
// tracked in e.bases + e.commands and scheduled through Engine admission control.
type managedFreshenSpec struct {
	Project *pb.HostedProject
	BaseID  string
	// CommandID is the freshen command's ID: the one beginManagedBase gave
	// the base while it prepared, or "" for a new one.
	CommandID   string
	Recipe      string
	BaseKey     string
	Arch        string
	Runtime     string
	Cold        bool
	ColdReason  string
	FromBaseID  string
	Optional    bool
	CreatedAt   int64
	PrepSeconds float64
	PrepPhases  []*pb.FreshenPhase
	PrevBase    *projectBase
	StepsToRun  []*pb.Step
	Heads       map[string]string
	Script      string
	Env         []string
	// Cell is the cell it builds, unversioned.
	Cell cladefs.CellRef
	// Exactly one of RootDir (cladefs-FUSE chroot) or VMID (Firecracker VM)
	// is set. A VM's build carries on across a worker restart (its VM and
	// freshen command run on): the worker keeps a BaseBuildRecord of it,
	// with Home, its user's home in the VM.
	RootDir     string
	VMID        string
	Home        string
	BeforeStart func(ctx context.Context) error
	OnStartFail func()
}

// record is what a restart needs to carry on spec's build, whose freshen
// is command cmdID; nil for one that cannot be (its freshen not in a VM).
func (spec *managedFreshenSpec) record(cmdID string) *pb.BaseBuildRecord {
	if spec.VMID == "" {
		return nil
	}
	return &pb.BaseBuildRecord{
		BaseId:      spec.BaseID,
		Project:     clone(spec.Project),
		Heads:       maps.Clone(spec.Heads),
		Recipe:      spec.Recipe,
		BaseKey:     spec.BaseKey,
		Required:    !spec.Optional,
		FromBaseId:  spec.FromBaseID,
		Cell:        &pb.CladefsCell{Tenant: spec.Cell.Tenant, Cell: spec.Cell.Cell, BaseId: spec.BaseID, Project: spec.Project.GetName(), Arch: spec.Arch, Recipe: spec.Recipe, Runtime: spec.Runtime},
		VmId:        spec.VMID,
		Home:        spec.Home,
		CommandId:   cmdID,
		PrepSeconds: spec.PrepSeconds,
		Steps:       int32(len(spec.StepsToRun)),
	}
}

// managedFreshenResult summarizes the completed managed freshen command.
type managedFreshenResult struct {
	BaseID           string
	CommandID        string
	RepoHeads        map[string]string
	Steps            []*pb.AppliedStep
	Baked            []string
	Units            int
	PeakMemory       int64
	Seconds          float64
	ActiveRunSeconds float64
	Started          bool
	StepFailed       bool
	// Interrupted is a freshen stopped before it finished through no fault
	// of its own (command.interrupted): no step failed, whatever it was in.
	Interrupted     bool
	GitSeconds      float64
	FinalizeSeconds float64
	State           pb.CommandState
	ExitCode        *int32
	Reason          string
}

// failedStepName returns the name of the setup step that ran and failed, if any.
func (r managedFreshenResult) failedStepName() string {
	for _, s := range r.Steps {
		if s.Ran && !s.Ok {
			return s.Name
		}
	}
	return ""
}

// failureDetail explains why an unsuccessful managed freshen failed, naming the
// failing setup step and exit code when the command did not carry a separate
// failure reason (e.g. a build step exiting 1).
func (r managedFreshenResult) failureDetail() string {
	if step := r.failedStepName(); step != "" {
		if r.Reason != "" {
			if strings.Contains(r.Reason, step) {
				return r.Reason
			}
			return fmt.Sprintf("step %s: %s", step, r.Reason)
		}
		if r.ExitCode != nil {
			return fmt.Sprintf("step %s exited %d", step, *r.ExitCode)
		}
		return fmt.Sprintf("step %s failed", step)
	}
	if r.Reason != "" {
		return r.Reason
	}
	if r.ExitCode != nil {
		return fmt.Sprintf("freshen %s (exit %d)", stateName(r.State), *r.ExitCode)
	}
	return "freshen " + stateName(r.State)
}

type managedFreshenRunner func(ctx context.Context, spec managedFreshenSpec) (*managedFreshenHandle, error)

type managedFreshenHandle struct {
	e      *Engine
	baseID string
	cmdID  string
	vmID   string
	done   chan struct{}
	// resumed is a handle on a freshen a restart left running: its output
	// is read from its log afresh once it ends.
	resumed    bool
	stubResult *managedFreshenResult
}

func (h *managedFreshenHandle) CommandID() string {
	if h == nil {
		return ""
	}
	return h.cmdID
}

// plannedManagedSteps builds the initial AppliedStep list for a VM or
// cladefs-FUSE base build from the previous projectBase (if any).
func plannedManagedSteps(p *pb.HostedProject, prev *projectBase, run []*pb.Step) []*pb.AppliedStep {
	var prevPB *pb.Base
	if prev != nil && len(prev.StepHashes) > 0 {
		prevPB = &pb.Base{}
		for name, hash := range prev.StepHashes {
			prevPB.Steps = append(prevPB.Steps, &pb.AppliedStep{Name: name, Hash: hash, Ok: true})
		}
	}
	return plannedSteps(p, prevPB, run)
}

// cladefsBaseRuntimeKind distinguishes VM and host-FUSE base IDs so warming a
// VM base does not mark a host-FUSE base stale (or vice versa) on the same node.
func cladefsBaseRuntimeKind(baseID string) string {
	switch {
	case strings.Contains(baseID, "-vm-"):
		return "vm"
	case strings.Contains(baseID, "-fuse-"):
		return "cladefs"
	default:
		return "r2"
	}
}

// nextCladefsBaseGenLocked returns the next monotonically increasing generation
// number for R2 bases of project on this node (starting at 1). Call with e.mu held.
func (e *Engine) nextCladefsBaseGenLocked(project string) int32 {
	var newest int32
	for _, b := range e.bases {
		if b.Project == project && isCladefsBase(b) && b.Generation > newest {
			newest = b.Generation
		}
	}
	return newest + 1
}

// setPreparingWorkspaceBase links a preparing VM or cladefs-FUSE workspace to
// the target baseID so workspaceView and WorkspaceFreshenCommand expose live
// queue reasons, step progress, and the freshen command's log URL immediately.
func (e *Engine) setPreparingWorkspaceBase(wsID, baseID string) {
	if wsID == "" || baseID == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.workspaces[wsID]
	if !ok || w.ws().State != preparing || w.releasing {
		return
	}
	if w.ws().BaseId == baseID {
		return
	}
	w.ws().BaseId = baseID
	w.rec.BaseSnapshot = baseID
	w.ws().Reason = fmt.Sprintf("waiting for base %s to freshen", baseID)
	e.notify()
}

// recordWarmCladefsBase ensures an adopted or cached warm R2 project base has a
// warm record in e.bases so project bases listings and workspace views know it.
func (e *Engine) recordWarmCladefsBase(p *pb.HostedProject, pbBase *projectBase, arch string) {
	if p == nil || pbBase == nil || pbBase.BaseID == "" || pbBase.Ref.Cell == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recordWarmCladefsBaseLocked(p, pbBase, arch)
}

// recordWarmCladefsBaseLocked is recordWarmCladefsBase with e.mu already held.
func (e *Engine) recordWarmCladefsBaseLocked(p *pb.HostedProject, pbBase *projectBase, arch string) {
	if p == nil || pbBase == nil || pbBase.BaseID == "" || pbBase.Ref.Cell == 0 {
		return
	}
	if cur, ok := e.bases[pbBase.BaseID]; ok && cur.State == warm {
		return
	}
	now := e.nowMs()
	gen := e.nextCladefsBaseGenLocked(p.Name)
	b := &pb.Base{
		Id:            pbBase.BaseID,
		Project:       p.Name,
		NodeId:        e.cfg.NodeID,
		Generation:    gen,
		Runtime:       cladefsBaseRuntimeKind(pbBase.BaseID),
		State:         warm,
		Progress:      1,
		BuiltAt:       &now,
		CreatedAt:     now,
		ScratchEpoch:  pbBase.ScratchEpoch,
		SetupRevision: clonePtr(pbBase.SetupRevision),
		Recipe:        pbBase.Recipe,
		CladefsCell: &pb.CladefsCell{
			Tenant:  pbBase.Ref.Tenant,
			Cell:    pbBase.Ref.Cell,
			Version: pbBase.Ref.Version,
			BaseId:  pbBase.BaseID,
			Project: p.Name,
			Arch:    arch,
			Recipe:  pbBase.Recipe,
			Runtime: cladefsBaseRuntimeKind(pbBase.BaseID),
		},
	}
	repoSpecs := p.GetRepos()
	if len(repoSpecs) == 0 {
		if proj := e.projects[p.Name]; proj != nil {
			repoSpecs = proj.GetRepos()
		}
	}
	seenRepos := make(map[string]bool, len(repoSpecs)+len(pbBase.Repos))
	for _, r := range repoSpecs {
		seenRepos[r.GetId()] = true
		b.Repos = append(b.Repos, &pb.BaseRepo{Repo: r.GetId(), Commit: pbBase.Repos[r.GetId()]})
	}
	for _, id := range slices.Sorted(maps.Keys(pbBase.Repos)) {
		if !seenRepos[id] {
			b.Repos = append(b.Repos, &pb.BaseRepo{Repo: id, Commit: pbBase.Repos[id]})
		}
	}
	// The steps it ran, as it recorded them: p's in p's order, then any
	// others (a repo's that p, unresolved here, does not list).
	ran := maps.Clone(pbBase.StepHashes)
	add := func(name string) {
		b.Baked = append(b.Baked, name)
		b.Steps = append(b.Steps, &pb.AppliedStep{Name: name, Hash: ran[name], Ok: true})
		delete(ran, name)
	}
	for _, s := range p.GetSteps() {
		if _, ok := ran[s.GetName()]; ok {
			add(s.GetName())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ran)) {
		add(name)
	}
	e.bases[b.Id] = b
	e.markSupersededCladefsBasesLocked(b)
	e.saveBase(b, change{what: "warm", detail: "adopted from R2"})
	e.collectSoon()
}

// markSupersededCladefsBasesLocked marks older warm R2 bases of the same
// project and runtime kind as stale. Call with e.mu held.
func (e *Engine) markSupersededCladefsBasesLocked(b *pb.Base) {
	kind := cladefsBaseRuntimeKind(b.Id)
	for _, o := range e.bases {
		if o == b || o.Project != b.Project || !isCladefsBase(o) || o.State != warm {
			continue
		}
		if cladefsBaseRuntimeKind(o.Id) != kind {
			continue
		}
		o.State = stale
		e.saveBase(o, change{what: "stale", detail: "superseded by " + b.Id})
	}
}

func newFreshenCommandID(baseID string) string {
	return fmt.Sprintf("f-%s-%s", baseID, randomHex(3))
}

// preparingBase is a VM or cladefs-FUSE base build this node has begun but
// not yet queued the freshen command of, while it prepares (provisions the
// base image, forks the base it builds on, readies the fork): a base the
// node has, building, under the ID its command will have, so freshen ls
// lists it and a workspace never waits on a base the node knows nothing of
// (issue 47). A nil one, as tests without an engine have, tracks nothing.
type preparingBase struct {
	e      *Engine
	baseID string
	cmdID  string
}

// beginManagedBase registers spec's base as building on this node, before
// its build prepares.
func (e *Engine) beginManagedBase(spec managedFreshenSpec) *preparingBase {
	now := e.nowMs()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return nil
	}
	rtKind := cmp.Or(spec.Runtime, cladefsBaseRuntimeKind(spec.BaseID))
	b := &pb.Base{
		Id:            spec.BaseID,
		Project:       spec.Project.GetName(),
		NodeId:        e.cfg.NodeID,
		Generation:    e.nextCladefsBaseGenLocked(spec.Project.GetName()),
		Runtime:       rtKind,
		State:         building,
		Cold:          spec.Cold,
		ColdReason:    spec.ColdReason,
		FromBaseId:    spec.FromBaseID,
		CreatedAt:     cmp.Or(spec.CreatedAt, now),
		Command:       newFreshenCommandID(spec.BaseID),
		ScratchEpoch:  spec.Project.GetScratchEpoch(),
		SetupRevision: proto.Int64(spec.Project.GetSetupRevision()),
		Recipe:        spec.Recipe,
		CladefsCell: &pb.CladefsCell{
			BaseId: spec.BaseID, Project: spec.Project.GetName(), Arch: spec.Arch, Recipe: spec.Recipe, Runtime: rtKind,
		},
	}
	for _, r := range spec.Project.GetRepos() {
		b.Repos = append(b.Repos, &pb.BaseRepo{Repo: r.GetId(), Commit: spec.Heads[r.GetId()]})
	}
	e.bases[b.Id] = b
	e.saveBase(b, change{what: "building", detail: "preparing"})
	return &preparingBase{e: e, baseID: b.Id, cmdID: b.Command}
}

// commandID is the ID the base's freshen command is to have; "" for a nil p.
func (p *preparingBase) commandID() string {
	if p == nil {
		return ""
	}
	return p.cmdID
}

// baseLocked is the base while it is p's and still preparing (its command
// not yet queued); nil once it is not. Call with p.e.mu held.
func (p *preparingBase) baseLocked() *pb.Base {
	b, ok := p.e.bases[p.baseID]
	if !ok || b.Command != p.cmdID || b.State != building {
		return nil
	}
	if _, queued := p.e.commands[p.cmdID]; queued {
		return nil
	}
	return b
}

// recordLocked runs f on the base while it is p's and still preparing (its
// command not yet queued), and saves it as ch says. Call with p.e.mu held.
func (p *preparingBase) recordLocked(f func(*pb.Base), ch change) {
	b := p.baseLocked()
	if b == nil {
		return
	}
	f(b)
	p.e.saveBase(b, ch)
	p.e.notify()
}

// phase records that the base's preparation is doing phase name now.
func (p *preparingBase) phase(name string) {
	if p == nil {
		return
	}
	p.e.mu.Lock()
	defer p.e.mu.Unlock()
	p.recordLocked(func(*pb.Base) { p.e.preparingBases[p.baseID] = name }, change{what: "preparing", detail: name})
}

// done records phase ph of the base's preparation as ended.
func (p *preparingBase) done(ph *pb.FreshenPhase) {
	if p == nil {
		return
	}
	p.e.mu.Lock()
	defer p.e.mu.Unlock()
	p.recordLocked(func(b *pb.Base) { b.Phases = append(b.Phases, ph) }, change{what: "preparing", detail: ph.Name + " done"})
}

// fail records that the base's preparation failed for why, before its
// freshen command was queued (once queued, the command's end says).
func (p *preparingBase) fail(why string) {
	if p == nil {
		return
	}
	p.e.mu.Lock()
	defer p.e.mu.Unlock()
	now := p.e.nowMs()
	p.recordLocked(func(b *pb.Base) {
		delete(p.e.preparingBases, p.baseID)
		b.State = broken
		b.BuiltAt = &now
		b.FailureReason = why
	}, change{what: "failed", detail: why, feed: feed(feedFail, why, nil)})
}

// interrupt records that the base's preparation was stopped before it
// finished, through no fault of its own (its build was cancelled): it is
// unbuilt, not failed (baseInterruptedLocked).
func (p *preparingBase) interrupt(why string) {
	if p == nil {
		return
	}
	p.e.mu.Lock()
	defer p.e.mu.Unlock()
	b := p.baseLocked()
	if b == nil {
		return
	}
	delete(p.e.preparingBases, p.baseID)
	p.e.baseInterruptedLocked(b, why)
	p.e.notify()
}

// startManagedFreshen registers a VM or cladefs-FUSE project base build in
// e.bases and queues its freshen command in e.commands so it passes through
// normal admission control, parking/thawing, live logging, and telemetry.
func (e *Engine) startManagedFreshen(ctx context.Context, spec managedFreshenSpec) (*managedFreshenHandle, error) {
	if spec.Project == nil || spec.BaseID == "" {
		return nil, fmt.Errorf("managed freshen missing project or base ID")
	}
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}
	cmdID := spec.CommandID
	if cmdID == "" {
		cmdID = newFreshenCommandID(spec.BaseID)
	}
	if err := validateID(cmdID); err != nil {
		return nil, err
	}
	now := e.nowMs()
	done := make(chan struct{})

	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return nil, fmt.Errorf("worker is shutting down")
	}
	if err := ctx.Err(); err != nil {
		e.mu.Unlock()
		return nil, context.Cause(ctx)
	}
	gen := e.nextCladefsBaseGenLocked(spec.Project.Name)
	createdAt := spec.CreatedAt
	if createdAt <= 0 {
		createdAt = now
	}
	if prep, ok := e.bases[spec.BaseID]; ok && spec.CommandID != "" && prep.Command == spec.CommandID {
		// The record beginManagedBase made while the build prepared.
		gen = prep.Generation
	}
	rtKind := cmp.Or(spec.Runtime, cladefsBaseRuntimeKind(spec.BaseID))
	fromBaseID := spec.FromBaseID
	if fromBaseID == "" && !spec.Cold && spec.PrevBase != nil {
		fromBaseID = spec.PrevBase.BaseID
	}
	b := &pb.Base{
		Id:            spec.BaseID,
		Project:       spec.Project.Name,
		NodeId:        e.cfg.NodeID,
		Generation:    gen,
		Runtime:       rtKind,
		State:         building,
		Cold:          spec.Cold,
		ColdReason:    spec.ColdReason,
		FromBaseId:    fromBaseID,
		CreatedAt:     createdAt,
		PrepSeconds:   spec.PrepSeconds,
		TotalSteps:    int32(len(spec.StepsToRun)),
		Phases:        spec.PrepPhases,
		Command:       cmdID,
		ScratchEpoch:  spec.Project.ScratchEpoch,
		SetupRevision: proto.Int64(spec.Project.GetSetupRevision()),
		Steps:         plannedManagedSteps(spec.Project, spec.PrevBase, spec.StepsToRun),
		Recipe:        spec.Recipe,
		CladefsCell: &pb.CladefsCell{
			BaseId:  spec.BaseID,
			Project: spec.Project.Name,
			Arch:    spec.Arch,
			Recipe:  spec.Recipe,
			Runtime: rtKind,
		},
	}
	for _, r := range spec.Project.GetRepos() {
		b.Repos = append(b.Repos, &pb.BaseRepo{Repo: r.GetId(), Commit: spec.Heads[r.GetId()]})
	}
	cmdRuntime := runtime.KindCladefs
	if spec.VMID != "" {
		cmdRuntime = runtime.KindVM
	}
	limits := &pb.CommandLimits{
		CpuWeight:        100,
		HardLimitSeconds: e.freshenBudget.hardLimitSeconds(spec.Optional),
	}
	if spec.Optional {
		limits.Priority = optionalFreshenPriority
		limits.CpuWeight = optionalFreshenCPUWeight
	}
	c := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id:       cmdID,
			NodeId:   e.cfg.NodeID,
			Argv:     fmt.Sprintf("freshen %s", spec.BaseID),
			Project:  spec.Project.Name,
			Args:     []string{"/bin/bash", "-c", spec.Script},
			Kind:     "freshen",
			Runtime:  cmdRuntime,
			State:    queued,
			QueuedAt: now,
			Limits:   limits,
			Timeline: []*pb.CommandEvent{{At: now, What: "queued", Detail: "base " + b.Id}},
		},
		Project: spec.Project.Name,
		Agent:   "hotbed",
		Dir:     WorkPath,
		Env:     spec.Env,
		BaseId:  b.Id,
	})
	c.managedFreshen = &managedFreshen{
		rootDir:     spec.RootDir,
		vmID:        spec.VMID,
		beforeStart: spec.BeforeStart,
		onStartFail: spec.OnStartFail,
		done:        done,
	}
	guarantee := e.freshenGuarantee(spec.Project.Name)
	if spec.VMID != "" {
		vmCPUs, vmMem := e.freshenVMSizeLocked()
		c.cmd().VmCpus = vmCPUs
		c.cmd().VmMemoryBytes = vmMem
		if vmMem > 0 && guarantee > vmMem {
			guarantee = vmMem
		}
		e.vmWorkspaces.Store(spec.VMID, struct{}{})
	}
	c.cmd().Limits.MemoryLowBytes = guarantee
	from := "from nothing"
	if !spec.Cold && spec.PrevBase != nil {
		from = "from " + spec.PrevBase.BaseID
	}
	e.bases[b.Id] = b
	delete(e.preparingBases, b.Id)
	e.saveBase(b, change{
		what:   "building",
		detail: from,
		feed:   feed(feedBase, fmt.Sprintf("base %s building %s at %s", b.Id, from, describeHeads(b.Repos)), ref("command", cmdID)),
	})
	e.commands[cmdID] = c
	e.saveCommand(c, change{what: "queued", detail: "base " + b.Id})
	if rec := spec.record(cmdID); rec != nil {
		e.keepBaseBuildLocked(rec)
	}
	e.stepSoon()
	e.mu.Unlock()

	return &managedFreshenHandle{
		e:      e,
		baseID: b.Id,
		cmdID:  cmdID,
		vmID:   spec.VMID,
		done:   done,
	}, nil
}

// outlivesWorker says whether h's freshen runs on through a worker restart
// (in a VM of its own), for the next worker to finish its build.
func (h *managedFreshenHandle) outlivesWorker() bool {
	return h != nil && h.vmID != ""
}

// stopping says whether ctx ended because the worker is stopping, and h's
// build is to be left as it is then, for the next worker to finish.
func (h *managedFreshenHandle) stopping(ctx context.Context) bool {
	return h.outlivesWorker() && workerStopping(ctx)
}

// Wait blocks until the managed freshen command finishes (including tmp cleanup
// for host-chroot FUSE builds) or ctx is cancelled, which stops it, unless
// the worker is stopping and the freshen outlives it (errWorkerStopping).
func (h *managedFreshenHandle) Wait(ctx context.Context) (managedFreshenResult, error) {
	if h.e == nil && h.stubResult != nil {
		return *h.stubResult, nil
	}
	select {
	case <-h.done:
	case <-ctx.Done():
		if h.stopping(ctx) {
			return managedFreshenResult{BaseID: h.baseID, CommandID: h.cmdID}, errWorkerStopping
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		reason := "base build cancelled"
		if cause := context.Cause(ctx); errors.Is(cause, errPeerBaseAdopted) {
			reason = cause.Error()
		}
		if _, err := h.e.Stop(stopCtx, h.cmdID, reason); err != nil && api.CodeOf(err) != api.CodeNotFound {
			slog.Warn("stop cancelled managed freshen command", "command", h.cmdID, "base", h.baseID, "err", err)
		}
		cancel()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		}
		return h.collectResult(), ctx.Err()
	}
	if h.resumed {
		h.e.mu.Lock()
		c := h.e.commands[h.cmdID]
		h.e.mu.Unlock()
		if c != nil {
			c.out.finish()
		}
	}
	return h.collectResult(), nil
}

// Synced records that the build's cell is synced to the bucket at version
// ver, so a restart finishing it does not version it again.
func (h *managedFreshenHandle) Synced(ver uint64) {
	if h == nil || h.e == nil {
		return
	}
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if rec := h.e.baseBuilds[h.baseID]; rec != nil && rec.CommandId == h.cmdID {
		rec.SyncedVersion = ver
		h.e.keepBaseBuildLocked(rec)
	}
}

func (h *managedFreshenHandle) collectResult() managedFreshenResult {
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	res := managedFreshenResult{
		BaseID:    h.baseID,
		CommandID: h.cmdID,
		RepoHeads: map[string]string{},
	}
	c, ok := h.e.commands[h.cmdID]
	if !ok {
		res.State = failed
		res.Reason = "freshen command disappeared"
		return res
	}
	cmd := c.cmd()
	res.State = cmd.State
	if cmd.ExitCode != nil {
		code := *cmd.ExitCode
		res.ExitCode = &code
	}
	res.Reason = cmd.Reason
	res.Interrupted = c.interrupted()
	res.PeakMemory = c.rec.PeakHeldBytes
	startedAt := cmd.QueuedAt
	if cmd.StartedAt != nil {
		startedAt = *cmd.StartedAt
		res.Started = true
	}
	endedAt := h.e.nowMs()
	if cmd.EndedAt != nil {
		endedAt = *cmd.EndedAt
	}
	res.Seconds = max(0, float64(endedAt-startedAt)/1000)
	if res.Started {
		res.ActiveRunSeconds = commandActiveSeconds(cmd, endedAt)
	}
	res.Units, _ = c.out.result(cmd.State, cmd.ExitCode, cmd.Kind)
	res.GitSeconds = c.out.gitSeconds()
	res.RepoHeads = c.out.repoHeads()
	if b, ok := h.e.bases[h.baseID]; ok && b.Command == h.cmdID {
		res.Steps = c.out.settle(b.Steps)
		for _, s := range res.Steps {
			if s.Ok {
				res.Baked = append(res.Baked, s.Name)
			} else if s.Ran && !res.Interrupted {
				res.StepFailed = true
			}
		}
	}
	return res
}

// RecordPhase appends a completed phase timing (e.g. vm_boot, vm_stop,
// mount_detach, r2_sync) to the managed freshen's Base record.
func (h *managedFreshenHandle) RecordPhase(name string, startedAt, endedAt int64, seconds float64, detail string) {
	if h == nil || h.e == nil || name == "" {
		return
	}
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	b, found := h.e.bases[h.baseID]
	if !found || b.Command != h.cmdID {
		return
	}
	b.Phases = append(b.Phases, &pb.FreshenPhase{
		Name:      name,
		StartedAt: startedAt,
		EndedAt:   &endedAt,
		Seconds:   seconds,
		Detail:    detail,
	})
}

// SetFinalizing marks the managed base as entering a post-script finalization
// phase (such as vm_stop, mount_detach, or r2_sync) and notifies the controller.
func (h *managedFreshenHandle) SetFinalizing(phase string) {
	if h == nil || h.e == nil {
		return
	}
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	b, found := h.e.bases[h.baseID]
	if !found || b.Command != h.cmdID || b.State != building {
		return
	}
	b.Progress = 1
	b.CurrentStep = ""
	b.CurrentStepIndex = 0
	b.CurrentStepStartedAt = 0
	h.e.saveBase(b, change{what: "finalizing", detail: phase})
}

// Finish records the final warm or failed state of the managed R2 base after
// post-command sync/cleanup completes, and releases the temporary VM routing
// entry if this was a VM base build.
func (h *managedFreshenHandle) Finish(ok bool, res managedFreshenResult, cell cladefs.CellRef, failDetail string) {
	if h == nil || h.e == nil {
		return
	}
	if h.vmID != "" {
		h.e.vmWorkspaces.Delete(h.vmID)
	}
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if rec := h.e.baseBuilds[h.baseID]; rec != nil && rec.CommandId == h.cmdID {
		h.e.forgetBaseBuildLocked(h.baseID)
	}
	b, found := h.e.bases[h.baseID]
	if !found || b.Command != h.cmdID {
		return
	}
	now := h.e.nowMs()
	b.PeakMemoryBytes = max(b.PeakMemoryBytes, res.PeakMemory)
	h.e.freshenBudget.recordHeld(b.Project, b.PeakMemoryBytes, ok)
	b.GitSeconds = max(b.GitSeconds, res.GitSeconds)
	b.FinalizeSeconds = max(b.FinalizeSeconds, res.FinalizeSeconds)
	b.CurrentStep = ""
	b.CurrentStepIndex = 0
	b.CurrentStepStartedAt = 0
	if len(res.Steps) > 0 {
		b.Steps = res.Steps
	}
	b.Baked = res.Baked
	if !ok && res.Interrupted {
		h.e.baseInterruptedLocked(b, cmp.Or(res.Reason, failDetail))
		return
	}
	if !ok {
		b.State = broken
		b.BuiltAt = &now
		b.BuildSeconds = res.Seconds
		why := baseFailure(b)
		if failDetail != "" && failedStep(b) == "" {
			why = fmt.Sprintf("base %s failed: %s (its log is command %s)", b.Id, failDetail, h.cmdID)
		}
		b.FailureReason = cmp.Or(failDetail, res.Reason, why)
		h.e.saveBase(b, change{what: "failed", detail: why, feed: feed(feedFail, why, ref("command", h.cmdID))})
		h.e.collectSoon()
		return
	}
	b.State = warm
	b.BuiltAt = &now
	b.BuildSeconds = res.Seconds
	b.Progress = 1
	if b.Cold {
		b.Units = int32(res.Units)
	}
	if b.CladefsCell == nil {
		b.CladefsCell = &pb.CladefsCell{BaseId: b.Id, Project: b.Project, Recipe: b.Recipe}
	}
	b.CladefsCell.Tenant = cell.Tenant
	b.CladefsCell.Cell = cell.Cell
	b.CladefsCell.Version = cell.Version
	for _, r := range b.Repos {
		if head, has := res.RepoHeads[r.Repo]; has && head != "" {
			r.Commit = head
		}
	}
	h.e.markSupersededCladefsBasesLocked(b)
	if h.e.projectRemoved(b.Project) {
		b.State = stale
	}
	what := "warm"
	if b.State == stale {
		what = "stale"
	}
	h.e.saveBase(b, change{
		what: what,
		feed: feed(feedBase, fmt.Sprintf("base %s warm · built in %s", b.Id, dur(res.Seconds)), nil),
	})
	h.e.collectSoon()
}
