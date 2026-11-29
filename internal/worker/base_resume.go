package worker

import (
	"context"
	"errors"
	"log/slog"
	"sort"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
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
	cell, running, err := backend.reopenBaseBuild(rec)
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
				_, err := backend.resumeProjectBase(ctx, rb.rec, rb.build, ensureBaseOpts{
					Budget: e.freshenBudget, Now: e.now, Background: true,
				})
				if err != nil && !workerStopping(ctx) {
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
