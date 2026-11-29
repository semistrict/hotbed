package unit

import (
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ProcGroup is a started command that leads a process group of its own
// (Setpgid or Setsid). It signals the group only while its leader is not
// yet reaped: a reaped leader's ID, and so its group's, may name another
// process by the time a late signal is sent, which would hit it. A caller
// that must still reach the group after the leader exits (what it left
// behind holds its output, say) waits with WaitExited and reaps later with
// Reap.
type ProcGroup struct {
	cmd       *exec.Cmd
	mu        sync.Mutex
	exitKnown bool // WaitExited saw the leader exit, unreaped
	reaped    bool // Reap began reaping the leader: no more signals
}

// NewProcGroup tracks cmd, which has started.
func NewProcGroup(cmd *exec.Cmd) *ProcGroup { return &ProcGroup{cmd: cmd} }

// killPatience is how long SIGKILL may take to empty a group before Signal
// gives up on it and names the survivors.
const killPatience = 10 * time.Second

// Signal sends sig to the group, and nothing once its leader is reaped. A
// group already gone is no error, nor is one with no live member left (its
// leader exited but not reaped: macOS answers EPERM for it). SIGKILL is
// sent until no live process is left in the group: one is not enough on
// macOS, whose killpg misses a child a member forks while it runs (Linux
// restarts such a fork), and the child then runs on outside anyone's reach
// once the leader is reaped (issue 52).
func (g *ProcGroup) Signal(sig syscall.Signal) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return nil
	}
	if sig == syscall.SIGKILL {
		return g.killAllLocked()
	}
	return g.signalLocked(sig)
}

// signalLocked sends sig to the group once. A group gone, or with no live
// member left, is no error; one whose live members refuse it is.
func (g *ProcGroup) signalLocked(sig syscall.Signal) error {
	pgid := g.cmd.Process.Pid
	err := syscall.Kill(-pgid, sig)
	switch {
	case err == nil, errors.Is(err, syscall.ESRCH):
		return nil
	case errors.Is(err, syscall.EPERM):
		live, lerr := groupMembers(pgid)
		if lerr != nil {
			return fmt.Errorf("signal %v to process group %d: %w (and listing it: %v)", sig, pgid, err, lerr)
		}
		if len(live) == 0 {
			return nil
		}
		return fmt.Errorf("signal %v to process group %d, whose processes %v live on: %w", sig, pgid, live, err)
	default:
		return fmt.Errorf("signal %v to process group %d: %w", sig, pgid, err)
	}
}

// killAllLocked sends SIGKILL to the group until no live process is left
// in it, and fails naming the survivors if some outlive killPatience. The
// unreaped leader keeps the group's ID its own throughout.
func (g *ProcGroup) killAllLocked() error {
	pgid := g.cmd.Process.Pid
	deadline := time.Now().Add(killPatience)
	for pause := time.Millisecond; ; pause = min(2*pause, 50*time.Millisecond) {
		if err := g.signalLocked(syscall.SIGKILL); err != nil {
			return err
		}
		live, err := groupMembers(pgid)
		if err != nil {
			return fmt.Errorf("list process group %d after SIGKILL: %w", pgid, err)
		}
		if len(live) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("processes %v of group %d outlived SIGKILL for %v", live, pgid, killPatience)
		}
		// Killed processes take a moment to exit; a child forked as the
		// last SIGKILL went out takes another.
		time.Sleep(pause)
	}
}

// WaitExited returns once the leader has exited, leaving it unreaped, so
// Signal still reaches what is left of its group until Reap. Where it
// cannot wait so (neither Linux nor macOS) it returns an error at once, and
// Reap reaps the leader whenever it exits, without killing the rest.
func (g *ProcGroup) WaitExited() error {
	err := waitExited(g.cmd.Process.Pid)
	if err != nil {
		slog.Warn("wait for a process to exit without reaping it", "pid", g.cmd.Process.Pid, "err", err)
	}
	g.mu.Lock()
	g.exitKnown = err == nil
	g.mu.Unlock()
	return err
}

// Reap reaps the leader, as cmd.Wait does, once WaitExited has returned.
// With killRest it first kills what is left of the group, while the
// unreaped leader still holds the group's ID. From then on Signal sends
// nothing.
func (g *ProcGroup) Reap(killRest bool) error {
	g.mu.Lock()
	if !g.exitKnown {
		// Not knowing it exited, refusing signals now could leave it
		// running unstoppable: reap first, then refuse them.
		g.mu.Unlock()
		werr := g.cmd.Wait()
		g.mu.Lock()
		g.reaped = true
		g.mu.Unlock()
		return werr
	}
	if killRest {
		if err := g.killAllLocked(); err != nil {
			slog.Error("kill what a process left in its group", "pid", g.cmd.Process.Pid, "err", err)
		}
	}
	g.reaped = true
	g.mu.Unlock()
	return g.cmd.Wait()
}

// Wait waits for the leader to exit and reaps it: WaitExited, then Reap.
func (g *ProcGroup) Wait(killRest bool) error {
	_ = g.WaitExited() // logged; Reap copes
	return g.Reap(killRest)
}
