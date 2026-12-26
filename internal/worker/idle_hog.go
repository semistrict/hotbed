package worker

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/semistrict/hotbed/internal/unit"
)

// A command that holds much of the node's memory while doing nothing with it
// keeps the work queued behind it waiting for nothing. One that, for
// idleHogWindow, holds over idleHogShare of the node's memory for work while
// keeping under idleHogCores of a CPU busy on average is stopped, its
// diagnostics taken first to show what it was doing, unless its run asked to
// be kept (--keep-idle).
//
// What counts is the memory it holds now, of its own (anonymous, in RAM or
// swap; for a VM command, its share of what its VM keeps from the host), not
// what admission reserves for it. A reservation says what a command may need
// (a guarantee asked for, an estimate, which overshoots, or the most it ever
// held, a build's last link), not what it keeps from other work now, and
// stopping a command that holds little frees little. Issue 37: two builds
// stopped in their link held 4.8 and 6.2 GiB of the 8 and 12 they reserved.
//
// Idle means near no CPU, whatever the memory. Work keeps at least one core
// busy: a large crate's last codegen unit and its link run single-threaded for
// minutes, and so does a serial test, holding much memory all the while (the
// same two builds ran at 0.92 and 1.23 cores, which a rule of a core for each
// 6 GiB held called idle). A command that keeps under half a core busy over
// five minutes spent most of them waiting, not computing: hung, deadlocked,
// asleep, or stalled on swap. So memory decides whether a command is worth
// watching, CPU alone whether it is idle; weighing one against the other
// stops the single-threaded work every build ends in.
const (
	// idleHogShare is the share of the node's memory for work (admitLimit)
	// a command must hold for its CPU use to be watched.
	idleHogShare = 0.25
	// idleHogCores is the CPU a command must keep busy, on average over
	// idleHogWindow, not to be idle.
	idleHogCores  = 0.5
	idleHogWindow = 5 * time.Minute
	// idleHogMark is how often the CPU time a command has used is marked,
	// so its average is taken over the last window to within that.
	idleHogMark = time.Minute
)

// cpuMark is the CPU time a command had used by a moment, and the memory it
// held then.
type cpuMark struct {
	at    time.Time
	nanos uint64
	held  int64
}

// idleWatch is what the engine has seen of a command since it began holding
// over idleHogShare of the node's memory without a break: marks of the CPU
// time it had used, idleHogMark or more apart and oldest first, back to the
// newest at least idleHogWindow old; and its latest sample. Guarded by e.mu.
type idleWatch struct {
	marks []cpuMark
	last  cpuMark
}

// see records a sample of a command: whether it holds enough to be watched
// (heavy), and m, what it holds and the CPU time it has used by m.at. A
// sample that does not hold enough, or whose CPU time went back (a new unit),
// starts the watch over.
func (w *idleWatch) see(heavy bool, m cpuMark) {
	if !heavy || m.nanos < w.last.nanos {
		*w = idleWatch{}
	}
	if !heavy {
		return
	}
	w.last = m
	if n := len(w.marks); n == 0 || m.at.Sub(w.marks[n-1].at) >= idleHogMark {
		w.marks = append(w.marks, m)
	}
	for len(w.marks) > 1 && m.at.Sub(w.marks[1].at) >= idleHogWindow {
		w.marks = slices.Delete(w.marks, 0, 1)
	}
}

// idle says whether the command has held enough for idleHogWindow while
// keeping under idleHogCores busy on average, and over how long, at what
// average, and the least it held meanwhile.
func (w *idleWatch) idle() (over time.Duration, cores float64, held int64, ok bool) {
	if len(w.marks) == 0 {
		return 0, 0, 0, false
	}
	base := w.marks[0]
	over = w.last.at.Sub(base.at)
	if over < idleHogWindow {
		return 0, 0, 0, false
	}
	held = w.last.held
	for _, m := range w.marks {
		held = min(held, m.held)
	}
	cores = float64(w.last.nanos-base.nanos) / 1e9 / over.Seconds()
	return over, cores, held, cores < idleHogCores
}

// idleHogWatched says whether c is one the stop applies to: running (one
// frozen, held or paused, uses no CPU by design), not being stopped, paused
// or resumed already, not asked to be kept, and not a dev server, an
// interactive command or a measurement, which may rightly sit on what they
// hold while idle, nor a base's freshen. A freshen is the node's own work,
// which no one launched and no one can rerun with --keep-idle; its hard time
// limit bounds one that hangs, and a freshen stopped part way is lost work
// that the next run only starts over (issue 49). Call with e.mu held.
func idleHogWatched(c *command) bool {
	cmd := c.cmd()
	return cmd.State == running && !c.stopping && !c.intervening && !c.deactivating &&
		!cmd.Limits.GetKeepIdle() && cmd.Kind != "server" && cmd.Kind != "freshen" && !cmd.TtyInput && !cmd.Bench
}

// watchIdle records in c's idle watch its sample st, taken at at, with held,
// the memory it holds of its own then (0 if unknown). A unit seen frozen uses
// no CPU by design: it starts the watch over. Call with e.mu held.
func (e *Engine) watchIdle(c *command, st unit.State, held int64, at time.Time) {
	limit := e.admitLimit()
	heavy := !st.Frozen && limit > 0 && float64(held) > idleHogShare*float64(limit) && idleHogWatched(c)
	c.idle.see(heavy, cpuMark{at: at, nanos: st.CPUNanos, held: held})
}

// formatIdleCores formats an idle command's average CPU cores so values just
// below idleHogCores (e.g. 0.498) never round up to "0.50" next to "under 0.5".
func formatIdleCores(cores float64) string {
	s := fmt.Sprintf("%.2f", cores)
	if cores < idleHogCores && s == fmt.Sprintf("%.2f", idleHogCores) {
		return fmt.Sprintf("%.3f", math.Min(cores, idleHogCores-0.001))
	}
	return s
}

// stopIdleHogs stops each command that held over idleHogShare of the node's
// memory for work for idleHogWindow while keeping under idleHogCores busy.
// Each stop is the node's own intervention, so its diagnostics are taken
// first and kept with it (hotbed diagnostics), and runs in the background:
// the diagnostics take seconds, which step must not wait on. A stop someone
// else began first wins.
func (e *Engine) stopIdleHogs() {
	e.mu.Lock()
	defer e.mu.Unlock()
	limit := e.admitLimit()
	for _, c := range e.commands {
		if !idleHogWatched(c) {
			continue
		}
		over, cores, held, ok := c.idle.idle()
		if !ok {
			continue
		}
		id := c.cmd().Id
		why := fmt.Sprintf(
			"for %s it held %s of the %s this node has for work, over %.0f%%, while using %s CPU cores on average, under %.1f: stopped as idle to free that memory for the work queued behind it (hotbed run --keep-idle keeps a command that rightly holds much memory while idle)",
			over.Round(time.Second), gib(held), gib(limit), idleHogShare*100, formatIdleCores(cores), idleHogCores)
		// Watched afresh, should its stop not come to pass.
		c.idle = idleWatch{}
		e.idleStops.Add(1)
		if !e.startBgLocked(func(ctx context.Context) {
			defer e.idleStops.Done()
			// StopWith goes on whoever asked it gone, but the engine closing
			// should not wait out its diagnostics.
			defer context.AfterFunc(ctx, func() {
				e.mu.Lock()
				defer e.mu.Unlock()
				if c.cancelDiag != nil {
					c.cancelDiag()
				}
			})()
			slog.Warn("stop a command idle on much memory", "command", id, "why", why)
			if _, err := e.StopWith(ctx, id, Intervention{Comment: why, Diagnose: true, Host: e.cfg.Host, ByNode: true}); err != nil {
				slog.Warn("stop a command idle on much memory", "command", id, "err", err)
			}
		}) {
			e.idleStops.Done() // the engine is closing
		}
	}
}
