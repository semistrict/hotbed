package worker

import (
	"log/slog"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/update"
	"github.com/semistrict/hotbed/internal/version"
)

// A worker restarts (to upgrade, or for a structural config change) once
// no work in flight would be lost by it, and at once when none would: work
// that outlives the worker never holds a restart back (issue 58). Commands
// run on through one (systemd units, or guest commands in VMs that run on,
// which the next worker re-attaches); so does a project base build whose
// freshen runs in a VM of its own, and a VM workspace waiting for its base,
// which the next worker carries on (base_resume.go). What does not outlive
// the worker holds the restart until it ends, however long that takes:
// interactive shells, a command being started, base builds still preparing
// and those of other runtimes (cladefs FUSE, local bases), background
// freshens not yet building such a VM build, workspaces forking or syncing,
// captures, and a system upgrade (hotbed system upgrade), which a restart
// once cut off after it installed cladefsd and Firecracker and before it
// restarted cladefsd: ubu1 was left running a cladefsd of wire version 19 that
// refused every new VM's Firecracker of 21.
// Restarts once cut work short after a minute's wait, and a cold base's
// freshen (7-40 minutes) never finished while main shipped a build every few
// minutes; then waited for the node to be idle, which a busy node never
// was, so it fell builds behind main. Nor does a restart waiting hold new
// work back: the node takes work as ever. Each heartbeat asks with the
// controller's build as it is then, so a worker that waited through several
// builds installs only the newest.

// restartHold is the work in flight a restart would cut short now.
type restartHold struct {
	sandboxes  int
	transfers  int // requests commands make of the worker under way
	bases      int // bases being built or finalized that do not outlive the worker
	freshens   int // background freshens not yet building a base that outlives it
	forks      int // workspaces forking, not waiting for a base
	commands   int // commands being started
	shells     int // interactive shells and pending SSH tickets
	captures   int // workspaces being captured or checked for auto-capture
	snapshots  int // workspaces being snapshotted
	retiring   int // workspaces stopping/flushing idle VMs (e.g. before auto-capture)
	migrations int // workspaces migrating or waiting for retirement to migrate
	releases   int // workspaces currently tearing down in ReleaseWorkspace
	syncs      int // workspaces checking out a sync, which a restart leaves unknown
	system     int // system upgrades or cladefsd secret syncs under way
	falsim     int // active L0 falsim shards, merges, or rootfs cell builds
}

func (h restartHold) none() bool {
	return h == restartHold{}
}

func (h restartHold) onlyTransfers() bool {
	return h.transfers > 0 && h == restartHold{transfers: h.transfers}
}

func (h restartHold) attrs() []any {
	return []any{"sandboxes", h.sandboxes, "transfers", h.transfers, "bases", h.bases, "freshens", h.freshens, "forks", h.forks, "commands", h.commands, "shells", h.shells,
		"captures", h.captures, "snapshots", h.snapshots, "retiring", h.retiring, "migrations", h.migrations, "releases", h.releases, "syncs", h.syncs, "system", h.system, "falsim", h.falsim}
}

// restartHold is the work a restart would cut short now.
func (e *Engine) restartHold() restartHold {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restartHoldLocked()
}

// restartHoldLocked is the work a restart would cut short now. Call with e.mu held.
func (e *Engine) restartHoldLocked() restartHold {
	h := restartHold{transfers: e.transfers, sandboxes: len(e.sandboxes)}
	for _, c := range e.commands {
		if c.admitting || (e.runsOnNativeHost(c) && api.Live(c.cmd().State)) {
			h.commands++
		}
	}
	h.shells = len(e.shells)
	now := e.now()
	for _, t := range e.shellTickets {
		if now.Before(t.expiresAt) {
			h.shells++
		}
	}
	h.system = e.systemUpgradeRuns
	h.falsim = len(e.falsimShards) + e.falsimMerges + e.falsimRootfsOps
	if (e.systemUpgrading || e.systemSyncing || e.cladefsSyncing) && h.system == 0 {
		// Hold worker restarts across multi-phase system upgrades (e.g.
		// --wipe-data between Phase 1 stopOnly and Phase 3 restart), background
		// auto-system upgrades, and cladefsd secret migrations so an auto-update
		// cannot restart the worker mid-operation.
		h.system = 1
	}
	outliving := map[string]bool{} // projects with a base build that outlives the worker
	for _, b := range e.bases {
		if b.State != building && !e.finalizingBases[b.Id] {
			continue
		}
		if e.outlivesWorkerLocked(b) {
			outliving[b.Project] = true
		} else {
			h.bases++
		}
	}
	for project := range e.bgFreshenCancels {
		if !outliving[project] {
			h.freshens++
		}
	}
	for _, w := range e.workspaces {
		if w.forking && !(w.awaitingBase && w.rec.GetPrepare() != nil) {
			h.forks++
		}
		if w.capturing || w.promoteChecking {
			h.captures++
		}
		if w.snapshotting {
			h.snapshots++
		}
		if w.vmRetiring {
			h.retiring++
		}
		if w.migrating && !w.movedAway() || w.migrationWaiters > 0 {
			h.migrations++
		}
		if w.releasing {
			h.releases++
		}
		if ws := w.ws(); ws.State != released && ws.State != failedWS && w.isSyncingLocked() {
			h.syncs++
		}
	}
	return h
}

// tryBeginRestart atomically checks restartHold under e.mu and, when empty,
// latches e.restarting so admit() stops starting new commands before ctx is
// canceled for the re-exec (#16091).
func (e *Engine) tryBeginRestart() (restartHold, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.restartHoldLocked()
	if !h.none() {
		return h, false
	}
	e.restarting = true
	e.drainingTransfers = false
	return h, true
}

// canUpgradeOrDrain reports whether eng is clear to start an upgrade now; if
// only in-flight /kept or /cache transfers are holding it, it latches
// drainingTransfers so new transfers receive 503 until the existing ones finish
// (#20140). Non-transfer holds clear drainingTransfers so routine work is not
// disrupted while a long sync or fork runs.
func (e *Engine) canUpgradeOrDrain() (restartHold, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.restartHoldLocked()
	if h.none() {
		return h, true
	}
	e.drainingTransfers = h.onlyTransfers()
	return h, false
}

// tryBeginRestartOrDrain atomically commits e.restarting when idle, or latches
// drainingTransfers when only /kept or /cache transfers remain (#20140).
func (e *Engine) tryBeginRestartOrDrain() (restartHold, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.restartHoldLocked()
	if h.none() {
		e.restarting = true
		e.drainingTransfers = false
		return h, true
	}
	e.drainingTransfers = h.onlyTransfers()
	return h, false
}

// cancelTransferDrain clears drainingTransfers when a pending upgrade is no
// longer needed or staging failed.
func (e *Engine) cancelTransferDrain() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.drainingTransfers = false
	e.mu.Unlock()
}

// cancelRestart clears e.restarting if a committed restart fails before
// returning update.ErrRestart (e.g. os.Rename error) and wakes admission.
func (e *Engine) cancelRestart() {
	e.mu.Lock()
	e.restarting = false
	e.drainingTransfers = false
	e.mu.Unlock()
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// outlivesWorkerLocked says whether base b's build, under way, runs on
// through a worker restart, for the next worker to finish: its freshen,
// queued, runs in a VM of its own. Call with e.mu held.
func (e *Engine) outlivesWorkerLocked(b *pb.Base) bool {
	rec := e.baseBuilds[b.Id]
	return rec != nil && b.State == building && !e.finalizingBases[b.Id] && rec.GetCommandId() == b.Command
}

// activity is the work in flight on the node, whether or not it outlives
// the worker: a cloud node's server stays while any of it is there
// (HeartbeatRequest.activity).
type activity struct {
	commands int // commands queued, being started, running or parked
	lasting  int // paused and server commands
	shells   int
	bases    int // bases being built or finalized
	freshens int // background freshens
	forks    int // workspaces being forked
	captures int // workspaces being captured as a project's base
}

func (a activity) proto() *pb.NodeActivity {
	return &pb.NodeActivity{
		Commands: int32(a.commands + a.lasting), Shells: int32(a.shells), Bases: int32(a.bases),
		Freshens: int32(a.freshens), Forks: int32(a.forks), Captures: int32(a.captures),
	}
}

// activityLocked counts the work in flight now. Call with e.mu held.
func (e *Engine) activityLocked() activity {
	var a activity
	for _, c := range e.commands {
		cmd := c.cmd()
		switch {
		case c.admitting || (api.Live(cmd.State) && cmd.State != paused && cmd.Kind != "server"):
			a.commands++
		case api.Live(cmd.State):
			a.lasting++
		}
	}
	a.shells = len(e.shells)
	for _, b := range e.bases {
		if b.State == building || e.finalizingBases[b.Id] {
			a.bases++
		}
	}
	a.freshens = len(e.bgFreshenCancels)
	for _, w := range e.workspaces {
		if w.forking {
			a.forks++
		}
		if w.capturing || w.promoteChecking || w.snapshotting || w.vmRetiring || w.migrating {
			a.captures++
		}
	}
	a.commands += len(e.falsimShards) + e.falsimMerges + e.falsimRootfsOps
	return a
}

// restartReady says whether a restart waits and nothing it would cut short
// runs now, so the next heartbeat should come at once.
func (f *Follow) restartReady(eng *Engine) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	waiting := f.deferredBuild != 0 || f.wantRestart
	f.mu.Unlock()
	return waiting && eng.restartHold().none()
}

func (f *Follow) deferred() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deferredBuild
}

func (f *Follow) restartPending() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wantRestart
}

// clearDeferred forgets a deferred upgrade.
func (f *Follow) clearDeferred() {
	f.mu.Lock()
	f.deferredBuild = 0
	f.mu.Unlock()
}

// mayUpgrade says whether the worker may start downloading b now: once nothing
// a restart would cut short runs on eng. Until then it remembers b, and if
// only transfers are holding it, stops admitting new ones so they drain (#20140).
func (f *Follow) mayUpgrade(eng *Engine, b *pb.Build) bool {
	if eng == nil {
		return true
	}
	h, ok := eng.canUpgradeOrDrain()
	if ok {
		return true
	}
	f.recordDeferredUpgrade(b, h)
	return false
}

// commitUpgrade atomically checks restartHold and latches eng.restarting so no
// new command can enter Start() between this check and update.ErrRestart (#16091).
func (f *Follow) commitUpgrade(eng *Engine, b *pb.Build) bool {
	if eng == nil {
		return true
	}
	h, ok := eng.tryBeginRestartOrDrain()
	if ok {
		return true
	}
	f.recordDeferredUpgrade(b, h)
	return false
}

func (f *Follow) recordDeferredUpgrade(b *pb.Build, h restartHold) {
	f.mu.Lock()
	prev := f.deferredBuild
	f.deferredBuild = b.Number
	f.mu.Unlock()
	if prev != b.Number {
		slog.Info("deferring worker upgrade until work a restart would cut short ends",
			append([]any{"target_build", b.Number, "was", version.String()}, h.attrs()...)...)
	}
}

// restartWhenSafe returns update.ErrRestart once nothing a restart would
// cut short runs on eng, so structural controller config changes take
// effect via re-exec without disrupting work.
func (f *Follow) restartWhenSafe(eng *Engine, reason string) error {
	if eng != nil {
		if h, ok := eng.tryBeginRestartOrDrain(); !ok {
			f.mu.Lock()
			wasPending := f.wantRestart
			f.wantRestart = true
			f.mu.Unlock()
			if !wasPending {
				slog.Info("deferring worker restart until work it would cut short ends", append([]any{"reason", reason}, h.attrs()...)...)
			}
			return nil
		}
	}
	f.mu.Lock()
	f.wantRestart = false
	f.mu.Unlock()
	slog.Info("restarting worker", "reason", reason)
	return update.ErrRestart
}
