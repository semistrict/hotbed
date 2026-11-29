package worker

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sort"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"google.golang.org/protobuf/proto"
)

// A worker restart (an upgrade, a config change, a crash) carries on the
// project base builds the worker ran, rather than throw them away (issue
// 58). A build whose freshen runs in a VM of its own keeps a
// BaseBuildRecord in worker.db from when its freshen command is queued: the
// command runs on in its VM through the restart, as every guest command
// does, vm.Manager.Reconnect adopts the VM, and the new worker re-attaches
// the command, reopens the build's cell and finishes the build, holding the
// project's lock meanwhile so workspaces asking for its base wait for it.
//
// What does not outlive a restart: a build still preparing (forking the
// base it builds on, readying its cell, provisioning the base image), whose
// steps run in the worker itself, and a cladefs FUSE build, whose freshen
// runs in the worker's own mount. A restart marks those unbuilt, and the
// next run builds them again.

// errWorkerStopping is why the engine's background work ends as the
// worker stops (Close): work that outlives the worker leaves its state as
// it is then, for the next worker to carry on, rather than give up on it.
var errWorkerStopping = errors.New("the worker is stopping")

// workerStopping says whether ctx ended because the worker is stopping.
func workerStopping(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errWorkerStopping)
}

const baseBuildRecordKind = "base_build"

// keepBaseBuildLocked keeps rec, in memory and in worker.db. Call with
// e.mu held.
func (e *Engine) keepBaseBuildLocked(rec *pb.BaseBuildRecord) {
	e.baseBuilds[rec.GetBaseId()] = rec
	if err := e.db.keep(baseBuildRecordKind, rec.GetBaseId(), rec); err != nil {
		slog.Error("save base build record", "base", rec.GetBaseId(), "err", err)
	}
}

// forgetBaseBuildLocked drops the record of base id's build: it is built,
// or given up. Call with e.mu held.
func (e *Engine) forgetBaseBuildLocked(id string) {
	delete(e.baseBuilds, id)
	if err := e.db.keep(baseBuildRecordKind, id, nil); err != nil {
		slog.Error("delete base build record", "base", id, "err", err)
	}
}

// loadBaseBuilds reads the records of the base builds the worker ran when
// it last stopped.
func (e *Engine) loadBaseBuilds() error {
	return e.db.all(baseBuildRecordKind, func() proto.Message { return &pb.BaseBuildRecord{} }, func(m proto.Message) {
		rec := m.(*pb.BaseBuildRecord)
		e.baseBuilds[rec.GetBaseId()] = rec
	})
}

// resumedBaseBuild is a base build a restart left running, which the new
// worker carries on.
type resumedBaseBuild struct {
	rec   *pb.BaseBuildRecord
	build *baseBuild
}

// resumeBaseBuildLocked takes up base b's build, under way when the worker
// last stopped, if it can carry it on, and says whether it did: its
// freshen command, its cell and the VM the command runs in are made the
// build's again, for startResumedBaseBuilds to finish. A command that had
// started in a VM that did not outlive the restart ended with it: it is
// interrupted, which leaves the base unbuilt, not failed. Call with e.mu
// held, before the guest executor re-attaches the commands.
func (e *Engine) resumeBaseBuildLocked(b *pb.Base) bool {
	rec := e.baseBuilds[b.Id]
	backend := e.cladefs()
	if rec == nil || backend == nil || rec.GetCommandId() != b.Command || rec.GetProject() == nil {
		return false
	}
	c, ok := e.commands[rec.GetCommandId()]
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, 30*time.Second)
	cell, running, err := backend.reopenBaseBuild(ctx, rec)
	cancel()
	if err != nil {
		slog.Warn("cannot carry on a base build across the worker's restart", "base", b.Id, "err", err)
		return false
	}
	var spec managedFreshenSpec
	cell.freshen(&spec)
	done := make(chan struct{})
	c.managedFreshen = &managedFreshen{vmID: spec.VMID, beforeStart: spec.BeforeStart, onStartFail: spec.OnStartFail, done: done}
	e.vmWorkspaces.Store(spec.VMID, struct{}{})
	switch st := c.cmd().State; {
	case !api.Live(st):
		close(done)
	case started(st) && !running:
		e.end(c, cancelled, nil, "its build VM did not outlive the worker's restart")
	}
	e.resumed = append(e.resumed, resumedBaseBuild{rec: rec, build: &baseBuild{
		baseID: b.Id,
		cell:   cell,
		handle: &managedFreshenHandle{
			e: e, baseID: b.Id, cmdID: c.cmd().Id, vmID: spec.VMID, done: done, resumed: true,
		},
		prepSeconds:   rec.GetPrepSeconds(),
		steps:         int(rec.GetSteps()),
		syncedVersion: rec.GetSyncedVersion(),
	}})
	slog.Info("carrying on a base build across the worker's restart",
		"base", b.Id, "command", c.cmd().Id, "state", c.cmd().State, "vm", spec.VMID, "vmRunning", running,
		"synced", rec.GetSyncedVersion() != 0)
	return true
}

// resumingBaseLocked says whether resumeBaseBuildLocked took up base id's
// build. Call with e.mu held.
func (e *Engine) resumingBaseLocked(id string) bool {
	for _, rb := range e.resumed {
		if rb.build.baseID == id {
			return true
		}
	}
	return false
}

// prepareProject is the project w prepares for, with the steps its repos
// carry, at the repo heads it prepares for (projectAt): those it resolved
// before the worker restarted, so that it asks for the base a build the
// restart left running makes, else the remotes' now, which it keeps for a
// restart to come.
func (e *Engine) prepareProject(ctx context.Context, w *workspace, p *pb.HostedProject) (projectSetup, error) {
	e.mu.Lock()
	kept := maps.Clone(w.rec.GetPrepareHeads())
	e.mu.Unlock()
	if kept != nil {
		return e.projectAtHeads(ctx, p, kept)
	}
	setup, err := e.projectAt(ctx, p)
	if err != nil {
		return projectSetup{}, err
	}
	e.mu.Lock()
	if w.rec.Prepare != nil && w.ws().State == preparing && !w.releasing {
		w.rec.PrepareHeads = maps.Clone(setup.heads)
		e.saveWorkspace(w, change{what: "preparing", detail: "resolved its repos' heads"})
	}
	e.mu.Unlock()
	return setup, nil
}

// awaitBase says w waits (or no longer waits) for its project's base,
// which may be building, to fork it: what it does meanwhile is the base's.
func (e *Engine) awaitBase(w *workspace, waiting bool) {
	e.mu.Lock()
	w.awaitingBase = waiting
	e.mu.Unlock()
}

// resumePrepareLocked takes up w's preparation, under way when the worker
// last stopped, to start it again once the engine is up, and says whether
// it did: a VM workspace's, which keeps its request. Call with e.mu held.
func (e *Engine) resumePrepareLocked(w *workspace) bool {
	if w.rec.GetPrepare() == nil || e.cfg.VM == nil || w.ws().Runtime != runtime.KindVM {
		return false
	}
	e.resumedPrepares = append(e.resumedPrepares, w)
	return true
}

// startResumedPrepares prepares again the workspaces resumePrepareLocked
// took up, after a VM one's preparation booted before the restart is gone,
// so that each starts clean: one that waited for a base build the restart
// left running gets the base it makes.
func (e *Engine) startResumedPrepares(ctx context.Context) {
	e.mu.Lock()
	ws := e.resumedPrepares
	e.resumedPrepares = nil
	e.mu.Unlock()
	for _, w := range ws {
		id := w.ws().Id
		if err := e.cfg.VM.abandonPreparedVM(ctx, id); err != nil {
			e.mu.Lock()
			w.rec.Prepare, w.rec.PrepareHeads = nil, nil
			e.failWorkspaceLocked(w, "its preparation, interrupted by a worker restart, could not start again: "+err.Error())
			e.mu.Unlock()
			continue
		}
		slog.Info("preparing a workspace again after the worker's restart", "workspace", id)
		if _, err := e.startCladefsPrepare(w, w.rec.GetPrepare(), e.cfg.VM); err != nil {
			slog.Warn("prepare a workspace again after the worker's restart", "workspace", id, "err", err)
		}
	}
}

// resumedBuildContext is what project's resumed build rec runs in, under
// ctx: an optional one is a background freshen, which a build the project
// needs cancels (cancelBgFreshen), as it would have before the restart.
// done ends it.
func (e *Engine) resumedBuildContext(ctx context.Context, project string, rec *pb.BaseBuildRecord) (context.Context, func()) {
	if rec.GetRequired() {
		return ctx, func() {}
	}
	runCtx, cancel := context.WithCancel(ctx)
	handle := &bgFreshenHandle{cancel: cancel}
	e.mu.Lock()
	e.bgFreshenCancels[project] = handle
	e.mu.Unlock()
	return runCtx, func() {
		cancel()
		e.mu.Lock()
		if e.bgFreshenCancels[project] == handle {
			delete(e.bgFreshenCancels, project)
		}
		e.mu.Unlock()
	}
}

// startResumedBaseBuilds finishes the base builds resumeBaseBuildLocked
// took up, each project's in turn, holding the project's lock from now on
// until they settle.
func (e *Engine) startResumedBaseBuilds() {
	backend := e.cladefs()
	e.mu.Lock()
	resumed := e.resumed
	e.resumed = nil
	e.mu.Unlock()
	if backend == nil || len(resumed) == 0 {
		return
	}
	byProject := map[string][]resumedBaseBuild{}
	for _, rb := range resumed {
		name := rb.rec.GetProject().GetName()
		byProject[name] = append(byProject[name], rb)
	}
	names := make([]string, 0, len(byProject))
	for name := range byProject {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		lock := backend.heldBases().lock(name)
		lock.Lock()
		builds := byProject[name]
		e.mu.Lock()
		started := e.startBgLocked(func(ctx context.Context) {
			defer lock.Unlock()
			for _, rb := range builds {
				runCtx, done := e.resumedBuildContext(ctx, name, rb.rec)
				_, err := backend.resumeProjectBase(runCtx, rb.rec, rb.build, ensureBaseOpts{
					Budget: e.freshenBudget, Now: e.now, Background: true,
				})
				done()
				if err != nil && !workerStopping(runCtx) {
					slog.Warn("a base build carried on across the worker's restart failed",
						"project", name, "base", rb.rec.GetBaseId(), "err", err)
				}
			}
		})
		e.mu.Unlock()
		if !started {
			lock.Unlock()
		}
	}
}
