package worker

import (
	"fmt"
	"maps"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"google.golang.org/protobuf/proto"
)

// A workspace has its project's setup as of a revision
// (Workspace.setup_revision): its base's when it forks. The controller keeps
// every revision's steps, so when it hands a session's workspace out again
// after the setup moved on, it sends the steps added or changed since, and
// the workspace runs them, preparing, before it is ready again.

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
		e.startSetupLocked(w, p, req.CatchUpSteps)
	}
	e.mu.Unlock()
	return e.Workspace(req.Id)
}

// startSetupLocked queues a command that runs steps in w, which prepares
// until it ends. Call with e.mu held.
func (e *Engine) startSetupLocked(w *workspace, p *pb.HostedProject, steps []*pb.Step) {
	ws := w.ws()
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = s.GetName()
	}
	id := newID()
	now := e.nowMs()
	why := fmt.Sprintf("running the setup steps it lacks (%s) as command %s", strings.Join(names, ", "), id)
	c := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id: id, WorkspaceId: ws.Id, NodeId: e.cfg.NodeID,
			Argv: "setup " + strings.Join(names, " "), Args: []string{"/bin/bash", "-c", setupScript(steps)}, Kind: "setup",
			// A base build's hard limit: the same steps, and what bounds the
			// commands that wait for it (uncountedWait).
			State: queued, QueuedAt: now, Limits: &pb.CommandLimits{CpuWeight: 100, HardLimitSeconds: e.freshenBudget.hardLimitSeconds(false)},
			SessionId: ws.SessionId, Runtime: e.workspaceRuntime(w),
			Timeline: []*pb.CommandEvent{{At: now, What: "queued", Detail: fmt.Sprintf("to bring %s to setup revision %d", ws.Id, p.GetSetupRevision())}},
		},
		Project: ws.Project, Agent: ws.Agent, Volume: w.rec.Volume, Dir: WorkPath,
		SetupRevision: p.GetSetupRevision(), SetupStepHashes: projectStepHashes(p), SetupHash: projectSetupHash(p),
	})
	ws.State, ws.Reason = preparing, why
	w.rec.SetupCommand = id
	e.queueLocked(w, c, change{what: "preparing", detail: why})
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
	switch state {
	case succeeded:
		ws.SetupRevision = proto.Int64(target)
		ws.Reason = ""
		w.baseStepHashes, w.baseSetupHash = maps.Clone(c.rec.SetupStepHashes), c.rec.SetupHash
	case failed:
		w.rec.SetupFailedRevision = target
		_, _, step, done := c.out.freshenStep()
		if step == "" || done {
			step = "?"
		}
		ws.Reason = fmt.Sprintf("setup step %s failed in it (command %s), so it lacks the steps from there on; they run again once the project's steps change", step, id)
	default:
		ws.Reason = fmt.Sprintf("its setup steps did not finish (command %s: %s); they run when it is next handed out", id, c.cmd().Reason)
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
