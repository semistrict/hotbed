package worker

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

const (
	// hungTaskCheckInterval throttles VM console hung-task scans inside
	// Engine.step (which runs every second). Each scan does a single os.Stat on
	// console.log unless new bytes were written.
	hungTaskCheckInterval = 10 * time.Second
	guestHungTaskPrefix   = "warning: guest kernel hung task "
	// defaultWedgedVMTimeout is how long a running VM's hotbed-guestd must fail
	// every StatusMany poll continuously (while the Firecracker process stays
	// alive) before Engine kills the wedged VM (preserving its disk cell) and
	// fails its commands instead of leaving them RUNNING forever.
	defaultWedgedVMTimeout = 2 * time.Minute
)

// checkVMHungTasks scans the serial console logs of VMs currently running
// commands for Linux kernel hung_task reports (such as threads wedged in
// kvm_async_pf_task_wait_schedule from a lost host async page fault, board
// #19694). When detected, it logs the report alongside the VM's current host
// memory/swap usage and annotates the running command's Reason so agents and
// operators see the hang immediately instead of staring at a silent run.
func (e *Engine) checkVMHungTasks(ctx context.Context) {
	if e.cfg.VM == nil {
		return
	}
	mgr := e.cfg.VM.Manager()
	if mgr == nil {
		return
	}
	now := e.now()
	e.mu.Lock()
	if !e.lastHungTaskCheck.IsZero() && now.Sub(e.lastHungTaskCheck) < hungTaskCheckInterval {
		e.mu.Unlock()
		return
	}
	e.lastHungTaskCheck = now
	targets := make(map[string][]string)
	for _, c := range e.commands {
		if c.cmd().State != running || !e.runsInGuest(c) {
			continue
		}
		target := c.runtimeTarget()
		targets[target] = append(targets[target], c.cmd().Id)
	}
	e.mu.Unlock()

	for target, cmdIDs := range targets {
		reports := mgr.CheckHungTasks(target)
		if len(reports) == 0 {
			continue
		}
		var (
			hostMem unit.MemoryUse
			hasHost bool
		)
		if e.guest != nil {
			hctx, cancel := context.WithTimeout(ctx, time.Second)
			_, hostMem, hasHost = e.guest.vmHostMemory(hctx, target)
			cancel()
		}
		best := reports[0]
		for _, r := range reports {
			attrs := []any{
				"workspace", target,
				"task", r.Task,
				"pid", r.PID,
				"blockedSeconds", r.BlockedSeconds,
				"asyncPF", r.AsyncPF,
				"frame", r.Frame,
				"commands", cmdIDs,
			}
			if hasHost {
				attrs = append(attrs,
					"hostSwapBytes", hostMem.Swap,
					"hostAnonBytes", hostMem.Anon,
					"hostHeldBytes", hostMem.Held(),
				)
			}
			slog.Warn("guest kernel hung task detected", attrs...)
			if (r.AsyncPF && !best.AsyncPF) || (r.AsyncPF == best.AsyncPF && r.BlockedSeconds > best.BlockedSeconds) {
				best = r
			}
		}
		warn := formatGuestHungTaskWarning(best, hostMem, hasHost)
		e.mu.Lock()
		for _, c := range e.commands {
			cmd := c.cmd()
			if cmd.State != running || !e.runsInGuest(c) || c.runtimeTarget() != target {
				continue
			}
			if cmd.Reason != "" && !strings.HasPrefix(cmd.Reason, guestHungTaskPrefix) {
				continue
			}
			if !best.AsyncPF && strings.Contains(cmd.Reason, "kvm_async_pf_task_wait_schedule") {
				continue
			}
			if cmd.Reason == warn {
				continue
			}
			cmd.Reason = warn
			e.saveCommand(c, change{what: "warning", detail: warn})
		}
		e.mu.Unlock()
	}
}

func formatGuestHungTaskWarning(r vm.HungTask, hostMem unit.MemoryUse, hasHost bool) string {
	swapNote := ""
	if hasHost && hostMem.Swap > 0 {
		swapNote = fmt.Sprintf(", host VM swap %s", shortBytes(uint64(hostMem.Swap)))
	}
	if r.AsyncPF {
		frame := r.Frame
		if frame == "" {
			frame = "kvm_async_pf_task_wait_schedule"
		}
		return fmt.Sprintf("%s%s:%d blocked >%ds in %s (possible lost host KVM async page fault%s); the VM may be wedged",
			guestHungTaskPrefix, r.Task, r.PID, r.BlockedSeconds, frame, swapNote)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s:%d blocked >%ds", guestHungTaskPrefix, r.Task, r.PID, r.BlockedSeconds)
	if r.Frame != "" {
		fmt.Fprintf(&b, " in %s", r.Frame)
	}
	if hasHost && hostMem.Swap > 0 {
		fmt.Fprintf(&b, " (host VM swap %s)", shortBytes(uint64(hostMem.Swap)))
	}
	return b.String()
}

// teardownWedgedVM kills wsID's wedged Firecracker VM without waiting for guest
// SyncFS while preserving its cladefs disk cell so the next command can boot a
// fresh VM onto the workspace's files.
func (e *Engine) teardownWedgedVM(ctx context.Context, wsID string) error {
	if e.cfg.Runtime == nil {
		return nil
	}
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var err error
	if w, ok := e.cfg.Runtime.(interface {
		TeardownWedged(context.Context, string) error
	}); ok {
		err = w.TeardownWedged(tctx, wsID)
	} else {
		err = e.cfg.Runtime.Teardown(tctx, wsID)
	}
	if e.guest != nil {
		e.guest.clearUnreachable(wsID)
		e.guest.forgetVMCgroup(wsID)
	}
	e.mu.Lock()
	if w, ok := e.workspaces[wsID]; ok {
		w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{}
		w.vmRetryAt = time.Time{}
	}
	e.invalidateWorkspaceSyncLocked(wsID, "VM wedged and killed; sync state unknown")
	e.mu.Unlock()
	return err
}

// checkWedgedVMs kills any VM whose hotbed-guestd has stopped answering
// StatusMany polls continuously past wedgedVMTimeout while Firecracker remains
// alive, failing its commands cleanly and preserving its workspace disk cell.
func (e *Engine) checkWedgedVMs(ctx context.Context) {
	if e.guest == nil || e.cfg.Runtime == nil {
		return
	}
	threshold := cmp.Or(e.wedgedVMTimeout, defaultWedgedVMTimeout)
	wedged := e.guest.wedgedVMs(threshold)
	if len(wedged) == 0 {
		return
	}
	now := e.now()
	for _, wv := range wedged {
		e.mu.Lock()
		if e.restarting {
			e.mu.Unlock()
			return
		}
		if w, ok := e.workspaces[wv.wsID]; ok && (w.migrating || w.migrationFrozen || w.releasing || w.capturing || w.snapshotting) {
			e.mu.Unlock()
			continue
		}
		var cmds []*command
		for _, c := range e.commands {
			if started(c.cmd().State) && !c.stopping && e.runsInGuest(c) && c.runtimeTarget() == wv.wsID {
				cmds = append(cmds, c)
			}
		}
		e.mu.Unlock()
		if len(cmds) == 0 {
			e.guest.clearUnreachable(wv.wsID)
			continue
		}
		dur := now.Sub(wv.since).Round(time.Second)
		slog.Error("killing wedged VM whose guestd stopped answering",
			"workspace", wv.wsID, "unreachableFor", dur, "commands", len(cmds), "err", wv.lastErr)
		if err := e.teardownWedgedVM(ctx, wv.wsID); err != nil {
			slog.Warn("teardown wedged VM returned error", "workspace", wv.wsID, "err", err)
		}
		baseReason := fmt.Sprintf("VM wedged: hotbed-guestd stopped answering for %s (%v); killed VM (workspace disk preserved)", dur, wv.lastErr)
		e.failCommandsInKilledWedgedVM(cmds, baseReason)
	}
}

func (e *Engine) failCommandsInKilledWedgedVM(cmds []*command, baseReason string) {
	for _, c := range cmds {
		if e.guest != nil {
			e.guest.unregister(c.unitName())
		}
		// Skip snapshotVMProfile: the wedged VM has already been killed and its
		// guestd is dead, so calling CommandProfile would just time out.
		e.compactLog(c)
		c.out.finish()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range cmds {
		cmd := c.cmd()
		if !api.Live(cmd.State) || c.stopping {
			continue
		}
		reason := baseReason
		if strings.HasPrefix(cmd.Reason, guestHungTaskPrefix) {
			reason = baseReason + "; prior " + cmd.Reason
		}
		c.failure = "vm"
		e.end(c, failed, nil, reason)
	}
}
