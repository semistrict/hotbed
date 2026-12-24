package worker

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

const (
	// hungTaskCheckInterval throttles VM console hung-task scans inside
	// Engine.step (which runs every second). Each scan does a single os.Stat on
	// console.log unless new bytes were written.
	hungTaskCheckInterval = 10 * time.Second
	guestHungTaskPrefix   = "warning: guest kernel hung task "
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
