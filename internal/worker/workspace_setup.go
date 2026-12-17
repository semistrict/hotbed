package worker

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"google.golang.org/protobuf/proto"
)

// A workspace has the setup steps its base ran (WorkspaceRecord.step_hashes)
// and gets the ones it lacks two ways, running them, preparing, before it is
// ready again:
//
//   - The steps its repos carry (.hotbed/steps) come with each sync, read from
//     the synced tree (SyncHeader.steps): a branch that adds or changes one
//     has it run in its session's workspace before its next command.
//   - The project's own steps are as of a revision (Workspace.setup_revision):
//     its base's when it forks. The controller keeps every revision's steps,
//     so when it hands a session's workspace out again after the setup moved
//     on, it sends the steps added or changed since.

// forkedSetupRevision is the setup revision a workspace of p forked from a
// base has: p's own when the base has every one of p's steps as p has it
// (has: step name -> script hash), else the base's (nil when unknown).
func forkedSetupRevision(p *pb.HostedProject, baseRevision *int64, has map[string]string) *int64 {
	for _, s := range p.GetSteps() {
		if has[s.GetName()] != s.GetHash() {
			return clonePtr(baseRevision)
		}
	}
	return proto.Int64(p.GetSetupRevision())
}

// resumeWorkspace hands the session's workspace req.Id out again
// (CreateWorkspaceRequest.resume): when it is behind the project's setup
// revision, it moves to it, and when it is idle with req.CatchUpSteps to run
// for that, runs them first, preparing until they end. A workspace in use
// keeps its revision until it is idle, and one whose catch-up to this
// revision failed already until the project's setup moves on; one preparing
// or failed is returned as it is.
func (e *Engine) resumeWorkspace(req *pb.CreateWorkspaceRequest) (*pb.Workspace, error) {
	p := req.GetProject()
	if p == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "workspace %s names no project", req.Id)
	}
	target := p.GetSetupRevision()
	e.mu.Lock()
	w, ok := e.workspaces[req.Id]
	if !ok || w.ws().State == released || w.releasing {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", req.Id)
	}
	ws := w.ws()
	if ws.SessionId != req.SessionId || ws.Project != p.GetName() {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s is session %s's, of project %s", req.Id, ws.SessionId, ws.Project)
	}
	e.vouched[p.GetName()] = e.now()
	switch {
	case ws.Runtime == runtime.KindHost:
		// Native host workspaces have no Linux base image and do not run project setup steps.
	case (ws.State != idle && ws.State != activeWS) || w.rec.SetupCommand != "":
	case ws.SetupRevision != nil && ws.GetSetupRevision() >= target:
	case len(req.CatchUpSteps) == 0:
		ws.SetupRevision = proto.Int64(target)
		e.saveWorkspace(w, change{what: "setup", detail: fmt.Sprintf("at setup revision %d, with no steps to run", target)})
	case ws.State != idle || e.workspaceBusy(ws.Id) || e.shellOpenLocked(ws.Id):
	case w.rec.SetupFailedRevision == target:
	default:
		if err := e.checkSetupSizeLocked(ws.Id, req.Placement); err != nil {
			e.mu.Unlock()
			return nil, err
		}
		e.startSetupLocked(w, req.CatchUpSteps, target, req.Placement)
	}
	e.mu.Unlock()
	return e.Workspace(req.Id)
}

func (e *Engine) checkSetupSizeLocked(id string, size *pb.Placement) error {
	return e.checkVMRequestLocked(&pb.RunCommandRequest{
		WorkspaceId: id, VmCpus: size.GetVmCpus(), VmMemoryBytes: size.GetVmMemoryBytes(),
	})
}

// A changed installer can be tiny compared to a whole base build (#18936).
// Reuse only a successful peak for the same ordered scripts and VM size.
// Every-pull builds depend on the checkout even when scripts are unchanged.
// Keep one observation per project. Restart or migration loses the hint
// and restores the conservative full-build reservation.
type setupKey struct {
	script [32]byte
	cpus   int32
	memory int64
}
type setupPeak struct {
	key  setupKey
	held int64
}

func (e *Engine) recordSetupPeakLocked(c *command, state pb.CommandState) {
	if c.setupKey == nil {
		return
	}
	project := c.rec.Project
	prior, ok := e.setupPeaks[project]
	if state != succeeded {
		if ok && prior.key == *c.setupKey {
			delete(e.setupPeaks, project)
		}
		return
	}
	held := max(c.rec.PeakHeldBytes, c.rec.PeakMemoryBytes)
	if held <= 0 {
		return
	}
	if ok && prior.key == *c.setupKey {
		held = max(held, prior.held)
	}
	if e.setupPeaks == nil {
		e.setupPeaks = make(map[string]setupPeak)
	}
	e.setupPeaks[project] = setupPeak{key: *c.setupKey, held: held}
}

// startSetupLocked queues a command that runs steps in w, which prepares
// until it ends, bringing w to setup revision revision (0: the steps a sync
// brought, which move no revision), and returns its ID. Call with e.mu held.
func (e *Engine) startSetupLocked(w *workspace, steps []*pb.Step, revision int64, size *pb.Placement) string {
	ws := w.ws()
	names := make([]string, len(steps))
	hashes := make(map[string]string, len(steps))
	for i, s := range steps {
		names[i] = s.GetName()
		hashes[s.GetName()] = s.GetHash()
	}
	script := setupScript(steps)
	id := newID()
	now := e.nowMs()
	why := fmt.Sprintf("running the setup steps it lacks (%s) as command %s", strings.Join(names, ", "), id)
	detail := "to run the steps its sync brought"
	if revision > 0 {
		detail = fmt.Sprintf("to bring %s to setup revision %d", ws.Id, revision)
	}
	c := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id: id, WorkspaceId: ws.Id, NodeId: e.cfg.NodeID,
			Argv: "setup " + strings.Join(names, " "), Args: []string{"/bin/bash", "-c", script}, Kind: "setup",
			// A base build's hard limit: the same steps, and what bounds the
			// commands that wait for it (uncountedWait).
			State: queued, QueuedAt: now, Limits: &pb.CommandLimits{CpuWeight: 100, HardLimitSeconds: e.freshenBudget.hardLimitSeconds(false)},
			SessionId: ws.SessionId, Runtime: e.workspaceRuntime(w),
			// Setup tools size their parallelism from the guest (#17883). Only
			// inherit its dimensions, never measurement mode or command limits.
			VmCpus: size.GetVmCpus(), VmMemoryBytes: size.GetVmMemoryBytes(),
			Timeline: []*pb.CommandEvent{{At: now, What: "queued", Detail: detail}},
		},
		Project: ws.Project, Agent: ws.Agent, Volume: w.rec.Volume, Dir: WorkPath,
		SetupRevision: revision, SetupStepHashes: hashes,
	})
	// A sync or catch-up can run the same build as a freshen. Reserving just
	// the default until the first RSS samples lets another large guest start
	// beside it (#14974). Use the project's measured peak for admission only,
	// capped by the node budget and any smaller guest requested by the caller.
	if c.cmd().Runtime == runtime.KindVM {
		peak := e.freshenGuarantee(ws.Project)
		if !slices.ContainsFunc(steps, (*pb.Step).GetEveryPull) {
			key := setupKey{script: sha256.Sum256([]byte(script)), cpus: size.GetVmCpus(), memory: size.GetVmMemoryBytes()}
			c.setupKey = &key
			if prev, ok := e.setupPeaks[ws.Project]; ok && prev.key == key {
				peak = prev.held
				if limit := e.admitLimit(); limit > 0 {
					peak = min(peak, limit)
				}
			}
		}
		if ram := c.cmd().VmMemoryBytes; ram > 0 {
			peak = min(peak, ram)
		}
		if peak > defaultReservation {
			c.cmd().Limits.MemoryLowBytes = peak
		}
	}
	ws.State, ws.Reason = preparing, why
	w.rec.SetupCommand = id
	e.queueLocked(w, c, change{what: "preparing", detail: why})
	return id
}

// checkSyncedSteps refuses steps a sync of repo carries that are not as the
// CLI makes them (reposteps.Steps): each named <repo>/..., its hash its
// script's. The worker records them as run, and a base captured from the
// workspace claims them.
func checkSyncedSteps(repo string, steps []*pb.Step) error {
	for _, s := range steps {
		if !strings.HasPrefix(s.GetName(), repo+"/") {
			return api.Errorf(api.CodeInvalidArgs, "a sync of %s carries step %s, not one of %s's", repo, s.GetName(), repo)
		}
		if s.GetHash() != api.StepHash(s.GetScript()) {
			return api.Errorf(api.CodeInvalidArgs, "step %s's hash %s is not its script's", s.GetName(), s.GetHash())
		}
	}
	return nil
}

// syncedStepsLocked runs, in w just synced, the steps its tree carries
// (SyncHeader.steps) that w lacks, in their order, stopping before one whose
// script already failed in it (the steps after it may need it), as a base
// stops at a failed step. It returns the setup command it started, if it
// started one, or the steps that wait because a command or shell is running
// in w (steps rewrite what those use), which the next sync once w is idle
// runs; w with steps running already looks again at the next sync. Call
// with e.mu held.
func (e *Engine) syncedStepsLocked(w *workspace, h *pb.SyncHeader) (setup string, waiting []string) {
	ws := w.ws()
	if ws.Runtime == runtime.KindHost || w.rec.SetupCommand != "" || (ws.State != idle && ws.State != activeWS) {
		return "", nil
	}
	var lack []*pb.Step
	for _, s := range h.Steps {
		h := s.GetHash()
		if w.rec.FailedStepHashes[s.GetName()] == h {
			break
		}
		if w.rec.StepHashes[s.GetName()] != h {
			lack = append(lack, s)
		}
	}
	if len(lack) == 0 {
		return "", nil
	}
	if ws.State != idle || e.workspaceBusy(ws.Id) || e.shellOpenLocked(ws.Id) {
		for _, s := range lack {
			waiting = append(waiting, s.GetName())
		}
		return "", waiting
	}
	return e.startSetupLocked(w, lack, 0, h.SetupPlacement), nil
}

// setupScript runs steps as a base does, stopping at the first that fails,
// in the command's directory: /work.
func setupScript(steps []*pb.Step) string {
	return "set -euo pipefail\n" + stepsScript(steps)
}

// setupEndedLocked finishes w's setup, whose command c ended in state: w is
// ready again, with the steps that ran to their end, and at c's setup
// revision if all did. A failed step is not run again in w until the
// project's setup moves on (a revision's) or its script changes (a sync's);
// steps that did not finish otherwise run again when it is next handed out
// (a revision's) or synced (a sync's). One no longer preparing (released or
// failed meanwhile) stays as it is. Call with e.mu held.
func (e *Engine) setupEndedLocked(w *workspace, c *command, state pb.CommandState) {
	ws := w.ws()
	target, id := c.rec.SetupRevision, c.cmd().Id
	e.recordSetupPeakLocked(c, state)
	w.rec.SetupCommand = ""
	if ws.State != preparing || w.releasing {
		return
	}
	ran := maps.Clone(c.rec.SetupStepHashes)
	if state != succeeded {
		for name := range ran {
			if !c.out.stepDone(name) {
				delete(ran, name)
			}
		}
	}
	again := "it is next handed out"
	if target == 0 {
		again = "its next sync"
	}
	switch state {
	case succeeded:
		if target > 0 {
			ws.SetupRevision = proto.Int64(target)
		}
		ws.Reason = ""
	case failed:
		_, _, step, done := c.out.freshenStep()
		if step == "" || done {
			step = "?"
		}
		if target > 0 {
			w.rec.SetupFailedRevision = target
			ws.Reason = fmt.Sprintf("setup step %s failed in it (command %s), so it lacks the steps from there on; they run again once the project's steps change", step, id)
		} else if h, ok := c.rec.SetupStepHashes[step]; ok {
			if w.rec.FailedStepHashes == nil {
				w.rec.FailedStepHashes = map[string]string{}
			}
			w.rec.FailedStepHashes[step] = h
			ws.Reason = fmt.Sprintf("setup step %s failed in it (command %s), so it lacks the steps from there on; they run again once its script changes", step, id)
		} else {
			ws.Reason = fmt.Sprintf("its setup steps failed (command %s), so it lacks the steps from there on; they run again at %s", id, again)
		}
	default:
		ws.Reason = fmt.Sprintf("its setup steps did not finish (command %s: %s); the rest run at %s", id, c.cmd().Reason, again)
	}
	if len(ran) > 0 {
		// It is no longer as its base was: a base captured from it says what
		// it has by its step hashes, not its base's setup hash, which leaves
		// out what ran here.
		w.rec.SetupHash = ""
	}
	for name, h := range ran {
		if w.rec.StepHashes == nil {
			w.rec.StepHashes = map[string]string{}
		}
		w.rec.StepHashes[name] = h
		delete(w.rec.FailedStepHashes, name)
	}
	refreshWorkspaceCaptureMetaLocked(w)
	ws.State = idle
	if e.workspaceBusy(ws.Id) {
		ws.State = activeWS
	}
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
