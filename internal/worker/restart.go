package worker

import (
	"log/slog"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/update"
	"github.com/semistrict/hotbed/internal/version"
)

// A worker restarts (to upgrade, or for a structural config change) only
// once it is idle: never while it runs work, however long that takes.
// Restarts once cut work short after a minute's wait, and a cold base's
// freshen (7-15 minutes, its steps finishing inside the worker) never
// finished while main shipped a build every few minutes (issue 58). Nor
// does a restart waiting hold new work back: the node takes work as ever,
// and restarts at its next idle moment. Each heartbeat asks with the
// controller's build as it is then, so a worker that waited through several
// builds installs only the newest.

// restartHold is the work in flight a restart would disrupt now.
type restartHold struct {
	bases    int // bases being built or finalized
	freshens int // background freshens
	forks    int // workspaces being forked
	commands int // commands queued, being started, running or parked
	shells   int // interactive shells
	captures int // workspaces being captured as a project's base
}

func (h restartHold) none() bool {
	return h.bases == 0 && h.freshens == 0 && h.forks == 0 && h.commands == 0 && h.shells == 0 && h.captures == 0
}

func (h restartHold) attrs() []any {
	return []any{"bases", h.bases, "freshens", h.freshens, "forks", h.forks, "commands", h.commands, "shells", h.shells, "captures", h.captures}
}

// restartHold is the work a restart would disrupt now (activityLocked).
func (e *Engine) restartHold() restartHold {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activityLocked().restartHold
}

// activity is the work in flight on the node: what a restart would disrupt
// (restartHold) and, besides it, what runs on through one: paused and server
// commands, which a restart keeps. A cloud node's server stays while any of
// it is there (HeartbeatRequest.activity).
type activity struct {
	restartHold
	lasting int // paused and server commands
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
		if w.capturing {
			a.captures++
		}
	}
	return a
}

// restartReady says whether a restart waits and eng is idle now, so the
// next heartbeat should come at once.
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

// mayUpgrade says whether the worker may restart now to upgrade to b: once
// eng is idle. Until then it remembers b.
func (f *Follow) mayUpgrade(eng *Engine, b *pb.Build) bool {
	if eng == nil {
		return true
	}
	h := eng.restartHold()
	if h.none() {
		return true
	}
	f.mu.Lock()
	prev := f.deferredBuild
	f.deferredBuild = b.Number
	f.mu.Unlock()
	if prev != b.Number {
		slog.Info("deferring worker upgrade until the node is idle",
			append([]any{"target_build", b.Number, "was", version.String()}, h.attrs()...)...)
	}
	return false
}

// restartWhenIdle returns update.ErrRestart once eng is idle, so structural
// controller config changes take effect via re-exec without disrupting work.
func (f *Follow) restartWhenIdle(eng *Engine, reason string) error {
	if eng != nil {
		if h := eng.restartHold(); !h.none() {
			f.mu.Lock()
			wasPending := f.wantRestart
			f.wantRestart = true
			f.mu.Unlock()
			if !wasPending {
				slog.Info("deferring worker restart until the node is idle", append([]any{"reason", reason}, h.attrs()...)...)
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
