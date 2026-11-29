package worker

import (
	"fmt"
	"maps"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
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
	case (ws.State != idle && ws.State != activeWS) || w.rec.SetupCommand != "":
	case ws.SetupRevision != nil && ws.GetSetupRevision() >= target:
	case len(req.CatchUpSteps) == 0:
		ws.SetupRevision = proto.Int64(target)
		e.saveWorkspace(w, change{what: "setup", detail: fmt.Sprintf("at setup revision %d, with no steps to run", target)})
	case ws.State != idle || e.workspaceBusy(ws.Id) || e.shellOpenLocked(ws.Id):
	case w.rec.SetupFailedRevision == target:
	default:
		e.startSetupLocked(w, req.CatchUpSteps, target, projectSetupHash(p))
	}
	e.mu.Unlock()
	return e.Workspace(req.Id)
}

// startSetupLocked queues a command that runs steps in w, which prepares
// until it ends, bringing w to setup revision revision (0: the steps a sync
// brought, which move no revision) with setup hash setupHash (empty: w keeps
// its own). Call with e.mu held.
func (e *Engine) startSetupLocked(w *workspace, steps []*pb.Step, revision int64, setupHash string) {
	ws := w.ws()
	names := make([]string, len(steps))
	hashes := make(map[string]string, len(steps))
	for i, s := range steps {
		names[i] = s.GetName()
		hashes[s.GetName()] = s.GetHash()
	}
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
			Argv: "setup " + strings.Join(names, " "), Args: []string{"/bin/bash", "-c", setupScript(steps)}, Kind: "setup",
			// A base build's hard limit: the same steps, and what bounds the
			// commands that wait for it (uncountedWait).
			State: queued, QueuedAt: now, Limits: &pb.CommandLimits{CpuWeight: 100, HardLimitSeconds: e.freshenBudget.hardLimitSeconds(false)},
			SessionId: ws.SessionId, Runtime: e.workspaceRuntime(w),
			Timeline: []*pb.CommandEvent{{At: now, What: "queued", Detail: detail}},
		},
		Project: ws.Project, Agent: ws.Agent, Volume: w.rec.Volume, Dir: WorkPath,
		SetupRevision: revision, SetupStepHashes: hashes, SetupHash: setupHash,
	})
	ws.State, ws.Reason = preparing, why
	w.rec.SetupCommand = id
	e.queueLocked(w, c, change{what: "preparing", detail: why})
}

// syncedStepsLocked runs, in w just synced, the steps its tree carries
// (SyncHeader.steps) that w lacks: those whose script it has not run, and
// has not failed either. While steps already run in it, the next sync looks
// again. Call with e.mu held.
func (e *Engine) syncedStepsLocked(w *workspace, steps []*pb.Step) {
	ws := w.ws()
	if w.rec.SetupCommand != "" || (ws.State != idle && ws.State != activeWS) {
		return
	}
	var lack []*pb.Step
	for _, s := range steps {
		if h := s.GetHash(); w.rec.StepHashes[s.GetName()] != h && w.rec.FailedStepHashes[s.GetName()] != h {
			lack = append(lack, s)
		}
	}
	if len(lack) == 0 {
		return
	}
	e.startSetupLocked(w, lack, 0, "")
}

// setupScript runs steps as a base does, stopping at the first that fails,
// in the command's directory: /work.
func setupScript(steps []*pb.Step) string {
	return "set -euo pipefail\n" + stepsScript(steps)
}

// setupEndedLocked finishes w's catch-up, whose command c ended in state:
// w is ready again, at c's setup revision if it succeeded. A failed step is
// not run again in w until the project's setup moves on. One no longer
// preparing (released or failed meanwhile) stays as it is. Call with e.mu
// held.
func (e *Engine) setupEndedLocked(w *workspace, c *command, state pb.CommandState) {
	ws := w.ws()
	target, id := c.rec.SetupRevision, c.cmd().Id
	w.rec.SetupCommand = ""
	if ws.State != preparing || w.releasing {
		return
	}
	ran := maps.Clone(c.rec.SetupStepHashes)
	switch state {
	case succeeded:
		if target > 0 {
			ws.SetupRevision = proto.Int64(target)
		}
		if c.rec.SetupHash != "" {
			w.rec.SetupHash = c.rec.SetupHash
		}
		ws.Reason = ""
	case failed:
		_, _, step, done := c.out.freshenStep()
		if step == "" || done {
			step = "?"
		}
		// The steps before the one that failed ran; it and those after did not.
		for name := range ran {
			if !c.out.stepDone(name) {
				delete(ran, name)
			}
		}
		if target > 0 {
			w.rec.SetupFailedRevision = target
			ws.Reason = fmt.Sprintf("setup step %s failed in it (command %s), so it lacks the steps from there on; they run again once the project's steps change", step, id)
		} else {
			if h, ok := c.rec.SetupStepHashes[step]; ok {
				if w.rec.FailedStepHashes == nil {
					w.rec.FailedStepHashes = map[string]string{}
				}
				w.rec.FailedStepHashes[step] = h
			}
			ws.Reason = fmt.Sprintf("setup step %s failed in it (command %s), so it lacks the steps from there on; they run again once its script changes", step, id)
		}
	default:
		ran = nil
		ws.Reason = fmt.Sprintf("its setup steps did not finish (command %s: %s); they run when it is next handed out", id, c.cmd().Reason)
	}
	for name, h := range ran {
		if w.rec.StepHashes == nil {
			w.rec.StepHashes = map[string]string{}
		}
		w.rec.StepHashes[name] = h
		delete(w.rec.FailedStepHashes, name)
	}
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
