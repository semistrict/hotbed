package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	goruntime "runtime"
	"sort"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/sysinfo"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

// isVMWorkspace reports whether workspace wsID was created with runtime="vm".
// It reads the lock-free vmWorkspaces index so it is safe to call both with and
// without e.mu held (e.g. from endBy/step/Exec as well as runtimeUnits).
func (e *Engine) isVMWorkspace(wsID string) bool {
	_, ok := e.vmWorkspaces.Load(wsID)
	return ok
}

// isVMQuiescent reports whether wsID's VM has no active workload running in
// it (no running command, no live server command, no interactive shell, no
// in-flight sync, and not preparing/releasing) so host cgroup reclaim can push
// cold VM RAM down to vmHostMinResidentBytes.
func (e *Engine) isVMQuiescent(wsID string) bool {
	if wsID == "" || !e.usesRuntime(wsID) {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if w, ok := e.workspaces[wsID]; ok && !vmWorkspaceSettled(w) {
		return false
	}
	if e.shellOpenLocked(wsID) {
		return false
	}
	for _, c := range e.commands {
		if c.runtimeTarget() != wsID || !api.Live(c.cmd().State) {
			continue
		}
		if c.cmd().State == running || c.cmd().Kind == "server" || c.admitting || c.stopping {
			return false
		}
	}
	return true
}

// vmWorkspaceSettled reports whether w is in a state its VM may be stopped or
// reclaimed in: not preparing its disk, forking, syncing, failed or being
// released (release stops the VM itself). One preparing for its setup
// command (rec.setup_command) has its disk, and its VMs come and go as any
// command's do. Call with e.mu held.
func vmWorkspaceSettled(w *workspace) bool {
	ws := w.ws()
	preparingDisk := ws.State == preparing && w.rec.SetupCommand == ""
	return !w.releasing && !w.forking && !w.capturing && !w.snapshotting && !w.migrating && !preparingDisk && ws.State != failedWS && ws.State != released && !w.isSyncingLocked()
}

// shellOpenLocked reports whether an interactive shell is open in wsID.
// Call with e.mu held.
func (e *Engine) shellOpenLocked(wsID string) bool {
	return len(e.shellsInLocked(wsID)) > 0
}

// commandInVMLocked is a command other than except that runs, is parked or
// paused, or is starting or stopping in VM wsID, or nil. Call with e.mu held.
func (e *Engine) commandInVMLocked(wsID string, except *command) *command {
	for _, c := range e.commands {
		if c == except || c.runtimeTarget() != wsID {
			continue
		}
		if started(c.cmd().State) || c.admitting || c.stopping {
			return c
		}
	}
	return nil
}

// hasRunningServerInVMLocked reports whether wsID currently has a live
// kind="server" command running in its VM (already admitted and not stopping),
// so short helper commands or additional servers may run concurrently inside
// the same live guest without rebooting or tearing down the VM. Call with e.mu
// held.
func (e *Engine) hasRunningServerInVMLocked(wsID string, except *command) bool {
	for _, c := range e.commands {
		if c == except || c.runtimeTarget() != wsID {
			continue
		}
		if c.cmd().Kind == "server" && c.cmd().State == running && !c.admitting && !c.stopping {
			return true
		}
	}
	return false
}

// vmBlockerLocked says why command c cannot start in its workspace's VM yet,
// or "": two VMs cannot share a workspace's disk, so c normally waits while
// another command holds the VM. When a kind="server" command is actively
// running in a non-measurement VM, non-bench commands whose requested VM size
// fits the running VM may run concurrently inside the same guest without
// rebooting or tearing it down on exit. When host RAM is plentiful
// (canKeepWarmLocked), a normal command reuses the workspace's warm idle VM
// directly without waiting for teardown/reboot; otherwise c waits until the
// previous command's VM stops. A VM no command has run in yet (booted to
// prepare the workspace, sync a checkout or open a shell) is fresh, and c may
// start in it. Call with e.mu held.
func (e *Engine) vmBlockerLocked(c *command, w *workspace) string {
	if w.migrating {
		return "waiting for its workspace: migrating to another node"
	}
	if w.capturing {
		return "waiting for its workspace: capturing project base"
	}
	if w.snapshotting {
		return "waiting for its workspace: snapshotting workspace"
	}
	if w.vmRetiring {
		return "waiting for its workspace: the VM an earlier command ran in is stopping"
	}
	// An asynchronous reclaim from the previous command targets the workspace
	// by ID. Let it drain before starting a measurement in a new guest.
	if c.cmd().Bench && e.vmCacheReclaim[w.ws().Id].inFlight {
		return "waiting for its workspace: guest cache reclaim is finishing"
	}
	if other := e.commandInVMLocked(w.ws().Id, c); other != nil {
		wantBoot := e.vmBoot(c)
		if !c.cmd().Bench && !w.vmMeasured && e.hasRunningServerInVMLocked(w.ws().Id, c) {
			if wantBoot == (unit.VMBoot{}) || wantBoot == w.vmBoot {
				return ""
			}
			return fmt.Sprintf("waiting for its workspace: server runs in its VM with a different VM size (command %s)", other.cmd().Id)
		}
		return fmt.Sprintf("waiting for its workspace: command %s runs in its VM", other.cmd().Id)
	}
	if !w.vmUsed {
		if e.shellOpenLocked(w.ws().Id) && e.vmBoot(c) != (unit.VMBoot{}) {
			// Booting it as c asks would take the shell's VM from under it.
			return "waiting for its workspace: a shell is open in its VM, and it asks a VM of its own (its size, or a measurement's)"
		}
		return ""
	}
	if e.canKeepWarmLocked(w) && !c.cmd().Bench && e.vmBoot(c) == w.vmBoot {
		return ""
	}
	if e.shellOpenLocked(w.ws().Id) {
		return "waiting for its workspace: a shell is open in the VM an earlier command ran in"
	}
	return "waiting for its workspace: the VM an earlier command ran in is stopping"
}

// freshVMGrace is how long a VM no command has run in yet (booted to prepare
// its workspace, sync a checkout or list its files) waits for the command it
// was booted ahead of before it is stopped too: long enough for hotbed run's
// command to follow its sync. A command still queued then, waiting for room,
// boots its own VM once admitted rather than keep this one idle meanwhile.
const freshVMGrace = 30 * time.Second

// warmVMIdleTTL is how long a workspace VM that ran a normal command stays
// warm between consecutive commands while the host has plentiful RAM headroom.
const warmVMIdleTTL = 10 * time.Minute

// ephemeralAutoPromoteIdleGrace is how long a warm VM with a deferred
// speculative ephemeral auto-promote stays warm before retiring to finalize
// capture when the project does not yet have a fresh held warm base. Once a
// project already has a fresh warm base, deferred auto-promote keeps the full
// warmVMIdleTTL so active interactive edit/compile/test loops are not
// interrupted with cold reboots just to republish incremental caches.
const ephemeralAutoPromoteIdleGrace = 5 * time.Minute

// warmVMMinHeadroom, warmVMMinHeadroomFloor, and warmVMMaxUsedPercent gate warm
// VM retention so both large-RAM hosts (e.g. 188 GiB vultr-ams-9926: >=24 GiB
// headroom) and medium-RAM hosts (e.g. 18.5 GiB ubu1 / Mac: >=25% of admit
// limit, floor 2 GiB) keep active VMs warm across consecutive commands while
// RAM is unpressured, and evict them LRU-first as soon as headroom shrinks or
// work waits for RAM.
const (
	warmVMMinHeadroom      int64 = 24 << 30
	warmVMMinHeadroomFloor int64 = 2 << 30
	warmVMMaxUsedPercent         = 80
)

// keepWarmVMsLocked reports whether this host currently has plentiful free
// memory headroom to keep idle workspace VMs warm across consecutive commands.
// Call with e.mu held.
func (e *Engine) keepWarmVMsLocked() bool {
	return e.keepWarmDenyReasonLocked() == ""
}

// acuteMemoryPressureOrUpgradeLocked reports why the worker must reclaim idle
// VM memory immediately rather than delaying teardown for speculative ephemeral
// auto-capture (which runs git repack + a full /work tree walk inside the guest
// and can deadlock cladefsd when host RAM/DAX cache is already tight).
// Call with e.mu held.
func (e *Engine) acuteMemoryPressureOrUpgradeLocked() string {
	if b := e.cfg.VM; b != nil && b.mgr != nil && b.mgr.HasMemoryWaiters() {
		return "VM memory waiters queued"
	}
	if e.held.kind == "memory" || e.held.kind == "cladefs-memory" {
		return "worker held: " + e.held.kind
	}
	if e.systemUpgrading {
		return "worker upgrading"
	}
	if e.memPressureHolding {
		return "memory pressure hold"
	}
	if p := e.usage.GetMemoryPressure(); p >= guestCacheReclaimPressure {
		return fmt.Sprintf("host memory pressure %.1f%%", p)
	}
	if tight, why := e.cladefsMemoryTight(); tight {
		return why
	}
	for _, c := range e.commands {
		if c.cmd().State == queued && (c.waiting == "memory" || c.waiting == "pressure" || c.waiting == "cladefs-memory") {
			return "command queued for " + c.waiting
		}
	}
	return ""
}

// hasCaptureRetiringLocked reports whether another workspace on this worker is
// currently running TeardownForCapture. Call with e.mu held.
func (e *Engine) hasCaptureRetiringLocked() bool {
	for _, w := range e.workspaces {
		if w.vmRetiringForCapture {
			return true
		}
	}
	return false
}

// keepWarmDenyReasonLocked returns "" when this host has plentiful actual RAM
// headroom to keep idle workspace VMs warm, or a concise reason why warm idle
// VMs should retire now. Checks actual host memory usage rather than
// speculative admission reservations (e.reserved()): conservative command
// estimates on large hosts can exceed 65% of limit while >100 GiB of actual
// RAM is free, and an idle warm VM holds negligible RAM while saving multi-
// second Firecracker reboots. Real pressure, actual RAM usage, or any queued
// memory waiter still evicts warm VMs immediately. Call with e.mu held.
func (e *Engine) keepWarmDenyReasonLocked() string {
	if b := e.cfg.VM; b != nil && b.mgr != nil && b.mgr.HasMemoryWaiters() {
		return "VM memory waiters queued"
	}
	limit := e.admitLimit()
	if limit <= 0 || e.lastMem.Total <= 0 {
		return "host memory not sampled"
	}
	if e.held.kind != "" {
		return "worker held: " + e.held.kind
	}
	if why := e.acuteMemoryPressureOrUpgradeLocked(); why != "" {
		return why
	}
	used := e.reportedMemUsedLocked(e.lastMem)
	headroom := limit - used
	minHeadroom := max(min(warmVMMinHeadroom, limit/4), warmVMMinHeadroomFloor)
	if headroom < minHeadroom || used*100 >= limit*warmVMMaxUsedPercent {
		return fmt.Sprintf("host memory used %s/%s", gib(used), gib(limit))
	}
	return ""
}

// canKeepWarmLocked reports whether workspace w's VM may remain booted and be
// reused for consecutive commands with the same VM size. Call with e.mu held.
func (e *Engine) canKeepWarmLocked(w *workspace) bool {
	return e.warmDenyReasonLocked(w) == ""
}

// warmDenyReasonLocked returns "" when w's VM may remain warm, or a concise
// reason why it should retire. Call with e.mu held.
func (e *Engine) warmDenyReasonLocked(w *workspace) string {
	ws := w.ws()
	// Explicit --capture-base workspaces (capturePending && !captureEphemeral)
	// retire immediately on exit 0 so the requested base publishes promptly.
	// Speculative ephemeral auto-promote (captureEphemeral) keeps the VM warm
	// while the user iterates (pre-copying sealed extents to R2 in the
	// background via PrepareEphemeralPromotion) and captures once the VM
	// retires on idle TTL or host RAM pressure.
	capturePending := w.capturePending
	if capturePending {
		if b := e.cladefs(); b != nil && e.autoCaptureIneligibleReasonLocked(w, b, w.rec.CaptureBase) != "" {
			capturePending = false
		}
	}
	if w.vmMeasured {
		return "measurement"
	}
	if capturePending && !w.captureEphemeral {
		return "capture pending"
	}
	if w.capturing {
		return "capturing base"
	}
	if w.snapshotting {
		return "snapshotting"
	}
	if ws.Throwaway {
		return "throwaway workspace"
	}
	if why := e.keepWarmDenyReasonLocked(); why != "" {
		return why
	}
	idleTTL := warmVMIdleTTL
	if capturePending && w.captureEphemeral {
		hasFreshBase := false
		if b := e.cladefs(); b != nil {
			held, fresh := b.heldBases().get(ws.Project)
			hasFreshBase = held != nil && fresh
		}
		if !hasFreshBase {
			idleTTL = ephemeralAutoPromoteIdleGrace
		}
	}
	if ws.LastActiveAt <= 0 {
		return "idle"
	}
	if idle := e.now().Sub(time.UnixMilli(ws.LastActiveAt)); idle >= idleTTL {
		if capturePending && w.captureEphemeral {
			return fmt.Sprintf("ephemeral auto-promote idle %s", idle.Round(time.Second))
		}
		return fmt.Sprintf("idle %s", idle.Round(time.Second))
	}
	for _, c := range e.commands {
		if c.cmd().State == queued && c.runtimeTarget() == ws.Id && (c.cmd().Bench || e.vmBoot(c) != w.vmBoot) {
			return "queued command needs different VM"
		}
	}
	return ""
}

// retireReasonLocked says why w's VM should stop now, or "" if it should not:
// at once when a workspace failed, ran a measurement or custom-sized command,
// needs base capture, is throwaway, or when host RAM is not plentiful; after
// warmVMIdleTTL idle when host RAM is plentiful; and after freshVMGrace unused
// when no command has run in it. Call with e.mu held.
func (e *Engine) retireReasonLocked(w *workspace) string {
	ws := w.ws()
	if e.restarting || !e.usesRuntime(ws.Id) || (!vmWorkspaceSettled(w) && ws.State != failedWS) || w.releasing || w.forking || w.vmRetiring {
		return ""
	}
	if !w.vmRetryAt.IsZero() && e.now().Before(w.vmRetryAt) {
		return ""
	}
	if e.commandInVMLocked(ws.Id, nil) != nil || (e.shellOpenLocked(ws.Id) && !w.vmMeasured) {
		return ""
	}
	if ws.State == failedWS {
		return "its workspace failed"
	}
	if w.vmMeasured {
		// On the measurement CPUs, in the measurement's slice: it is the
		// measurement's alone, and outlives it not even for a shell.
		return "the measurement that ran in it ended"
	}
	if w.vmUsed {
		if deny := e.warmDenyReasonLocked(w); deny != "" {
			return "the command that ran in it ended (" + deny + ")"
		}
		return ""
	}
	if ws.LastActiveAt > 0 && e.now().Sub(time.UnixMilli(ws.LastActiveAt)) < freshVMGrace {
		return ""
	}
	return "no command ran in it"
}

// retireVMs stops every workspace VM retireReasonLocked says to, keeping the
// workspace's disk: the next command boots a new VM on it.
func (e *Engine) retireVMs(ctx context.Context) {
	if e.guest == nil {
		return
	}
	vmUp := func(wsID string) bool {
		if r, ok := e.cfg.Runtime.(interface{ IsVMRunning(string) bool }); ok && r.IsVMRunning(wsID) {
			return true
		}
		return false
	}
	e.mu.Lock()
	var cands []*workspace
	for _, w := range e.workspaces {
		if e.retireReasonLocked(w) != "" {
			cands = append(cands, w)
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		return cands[i].ws().LastActiveAt < cands[j].ws().LastActiveAt
	})
	e.mu.Unlock()
	for _, w := range cands {
		if ctx.Err() != nil {
			return
		}
		wsID := w.ws().Id
		if !vmUp(wsID) {
			e.mu.Lock()
			w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{} // it is gone already: the next VM is new
			e.maybeStartCaptureLocked(w)
			e.mu.Unlock()
			continue
		}
		if !w.vm.TryLock() {
			continue // a sync, file read or shell is using it: next step
		}
		e.mu.Lock()
		b := e.cladefs()
		ineligible := b != nil && e.autoCaptureIneligibleReasonLocked(w, b, w.rec.CaptureBase) != ""
		if w.capturePending && ineligible {
			w.capturePending = false
			w.captureEphemeral = false
		}
		why := e.retireReasonLocked(w)
		if why == "" {
			e.mu.Unlock()
			w.vm.Unlock()
			continue
		}
		// Under acute memory/DAX pressure or a pending worker upgrade, drop
		// speculative ephemeral auto-capture so the VM runs plain Teardown and
		// frees host RAM immediately instead of running git repack + a full
		// /work crawl against an already-full cladefsd DAX cache.
		pressureWhy := ""
		if !w.rec.CaptureBase {
			pressureWhy = e.acuteMemoryPressureOrUpgradeLocked()
		}
		if pressureWhy != "" && (w.capturePending || w.captureEphemeral || w.promoteChecking) {
			if w.capturePending || w.captureEphemeral {
				slog.Info("skipping speculative auto-capture while retiring VM under host pressure",
					"workspace", wsID, "reason", pressureWhy)
			}
			w.capturePending = false
			w.captureEphemeral = false
		}
		// Only run TeardownForCapture when capture is actually pending/checking
		// (never merely because rec.CaptureBase is set while no command passed),
		// and serialize TeardownForCapture per worker so multiple idle VMs do
		// not fault cold R2 metadata into cladefsd simultaneously.
		forCapture := (w.capturePending || (w.promoteChecking && pressureWhy == "")) && (w.rec.PreserveCaptureCell || !ineligible)
		if forCapture && e.hasCaptureRetiringLocked() {
			e.mu.Unlock()
			w.vm.Unlock()
			continue
		}
		// Run VM teardown in a tracked background goroutine while holding w.vm
		// so a slow guest sync/shutdown (up to 3.5m for capture-eligible VMs)
		// never freezes Engine.step() for other workspaces (board #17038).
		w.vmRetiring = true
		w.vmRetiringForCapture = forCapture
		w.vmRetireDone = make(chan struct{})
		started := e.startBgLocked(func(bgCtx context.Context) {
			retireCtx, cancel := context.WithCancel(bgCtx)
			defer cancel()
			stop := context.AfterFunc(ctx, cancel)
			defer stop()
			e.retireOneVM(retireCtx, w, wsID, why, forCapture, vmUp)
		})
		if !started {
			w.finishRetirementLocked()
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
	}
}

// Release the exclusive lock before publishing completion under e.mu.
// Otherwise admission can observe an idle VM but fail its TryLock (#17201).
func (w *workspace) finishRetirementLocked() {
	w.vm.Unlock()
	w.vmRetiring = false
	w.vmRetiringForCapture = false
	if w.vmRetireDone != nil {
		close(w.vmRetireDone)
		w.vmRetireDone = nil
	}
}

// retireOneVM tears down a single workspace VM in the background while holding
// w.vm exclusively, then clears w.vmRetiring and wakes Engine.step().
func (e *Engine) retireOneVM(ctx context.Context, w *workspace, wsID, why string, forCapture bool, vmUp func(string) bool) {
	// Both Teardown and TeardownForCapture run guestd.Shutdown(SyncFs: true),
	// which has a SyncShutdownTimeout (3m) budget so dirty build outputs flush
	// cleanly even under host memory pressure, plus poweroff and unit cleanup.
	stopTimeout := vm.DefaultSyncShutdownTimeout + 30*time.Second
	tctx, cancel := context.WithTimeout(ctx, stopTimeout)
	var err error
	if forCapture {
		if capRT, ok := e.cfg.Runtime.(interface{ TeardownForCapture(context.Context, string) error }); ok {
			err = capRT.TeardownForCapture(tctx, wsID)
		} else {
			err = e.cfg.Runtime.Teardown(tctx, wsID)
		}
	} else {
		err = e.cfg.Runtime.Teardown(tctx, wsID)
	}
	cancel()
	teardownErr := err
	if err != nil && !vmUp(wsID) {
		// It is gone all the same (only its guest's sync failed): the
		// next command boots a new one.
		slog.Warn("workspace VM stopped with an error", "workspace", wsID, "why", why, "err", err)
		err = nil
	}
	if err != nil {
		slog.Error("stop workspace VM", "workspace", wsID, "why", why, "err", err, "retryIn", time.Minute)
		// Until it stops, at least give back the RAM it holds.
		e.guest.reclaimIdleVM(ctx, wsID)
		e.mu.Lock()
		w.finishRetirementLocked()
		w.vmRetryAt = e.now().Add(time.Minute)
		e.mu.Unlock()
		e.stepSoon()
		return
	}
	e.guest.forgetVMCgroup(wsID)
	e.mu.Lock()
	w.finishRetirementLocked()
	w.vmUsed, w.vmMeasured, w.vmBoot = false, false, unit.VMBoot{}
	w.vmRetryAt = time.Time{}
	if forCapture && teardownErr != nil {
		// Never auto-capture a cell whose guest sync or /work ownership
		// normalization failed (board 16443).
		if w.capturePending || w.captureEphemeral {
			slog.Warn("skipping auto-capture after VM teardown error", "workspace", wsID, "err", teardownErr)
			w.capturePending = false
			w.captureEphemeral = false
		}
	} else {
		e.maybeStartCaptureLocked(w)
	}
	e.mu.Unlock()
	slog.Info("stopped workspace VM", "workspace", wsID, "why", why)
	e.stepSoon()
}

// resolveWorkspaceRuntime picks "vm", "cladefs", or "host" for a CreateWorkspaceRequest.
func (e *Engine) resolveWorkspaceRuntime(req *pb.CreateWorkspaceRequest) (string, error) {
	rt := req.GetRuntime()
	if rt == "" && req.GetPlacement() != nil {
		rt = req.GetPlacement().GetRuntime()
	}
	// fuse: cladefs workspaces mount on the host; vms: workspaces may run
	// in VMs (by a VM backend, or a runtime of their own in tests).
	b := e.cladefs()
	fuse := b != nil && b.Kind() == runtime.KindCladefs
	vms := (b != nil && b.Kind() == runtime.KindVM) || e.cfg.Runtime != nil
	// A measurement runs in either: a VM's boots in the measurement's slice
	// (Engine.vmBoot), a host command's unit runs there.
	if rt == "" {
		if b != nil {
			return b.DefaultRuntime(), nil
		}
		if e.cfg.Runtime != nil && e.cfg.RuntimeFor == nil {
			return e.cfg.Runtime.Kind(), nil
		}
		return runtime.KindCladefs, nil
	}
	switch rt {
	case runtime.KindVM:
		if !vms {
			return "", api.Errorf(api.CodePlatformNotSupported, "vm runtime is not enabled on this worker")
		}
		return runtime.KindVM, nil
	case runtime.KindCladefs:
		if !fuse && vms {
			return "", api.Errorf(api.CodePlatformNotSupported, "cladefs host-FUSE runtime is not enabled on this worker")
		}
		return runtime.KindCladefs, nil
	case runtime.KindHost:
		if e.native == nil {
			return "", api.Errorf(api.CodePlatformNotSupported, "host runtime is not enabled on this worker")
		}
		return runtime.KindHost, nil
	default:
		return "", api.Errorf(api.CodeInvalidArgs, "unknown runtime %q (want vm, cladefs, or host)", rt)
	}
}

// applyCladefsHeartbeat forwards controller-provided cladefs peer addresses
// and retired host incarnations to the local cladefsd backend.
func (e *Engine) applyCladefsHeartbeat(ctx context.Context, reply *pb.HeartbeatResponse) {
	if reply == nil {
		return
	}
	if b := e.cladefs(); b != nil {
		b.ApplyHeartbeat(ctx, reply.GetCladefsScopedPeers(), reply.GetCladefsPeers(), reply.GetDecommissionIncarnations(), reply.GetRetireBases())
		if len(reply.GetAdoptBases()) > 0 {
			e.adoptPeerBases(b, reply.GetAdoptBases())
		}
	}
	if e.cfAuth != nil && reply.GetCloudflareAuth() != nil {
		e.cfAuth.SetStatus(reply.GetCloudflareAuth())
	}
}

// adoptPeerBases adopts any controller-advertised SharedBase that already
// satisfies a cladefs project base currently building on this node, and
// cancels the duplicate local freshen so RAM/swap/CPU are freed immediately.
func (e *Engine) adoptPeerBases(b cladefsBackend, bases []*pb.SharedBase) {
	createdAt := func(baseID string) int64 {
		e.mu.Lock()
		defer e.mu.Unlock()
		if base := e.bases[baseID]; base != nil {
			return base.CreatedAt
		}
		return 0
	}
	for _, sb := range bases {
		if rt := sb.GetCell().GetRuntime(); rt != "" && rt != b.Kind() {
			continue
		}
		baseID, proj, adopted, cancelBuild, ok := b.heldBases().adoptForBuild(sb, b.tenantID(), createdAt)
		if !ok {
			continue
		}
		// Inspect the active freshen command BEFORE recordWarmCladefsBaseLocked:
		// when a peer built the exact same recipe, adopted.BaseID == baseID, so
		// recording the warm base replaces e.bases[baseID] (clearing Command and
		// setting State=warm) and a later lookup would miss the duplicate command.
		var cmdID string
		e.mu.Lock()
		if base := e.bases[baseID]; base != nil && base.State == building && base.Command != "" {
			if c, exists := e.commands[base.Command]; exists && api.Live(c.cmd().State) && !c.stopping {
				cmdID = base.Command
			}
		}
		if cmdID == "" {
			if rec := e.baseBuilds[baseID]; rec != nil && rec.GetCommandId() != "" {
				if c, exists := e.commands[rec.GetCommandId()]; exists && api.Live(c.cmd().State) && !c.stopping {
					cmdID = rec.GetCommandId()
				}
			}
		}
		if proj != nil {
			e.recordWarmCladefsBaseLocked(proj, adopted, goruntime.GOARCH)
		}
		why := fmt.Sprintf("adopted base %s already published by a peer", adopted.BaseID)
		if cmdID != "" {
			stopCmdID := cmdID
			slog.Info("adopted peer base while local base build was running; cancelling duplicate freshen",
				"project", sb.GetCell().GetProject(), "buildingBase", baseID, "adoptedBase", adopted.BaseID,
				"cell", adopted.Ref.Cell, "command", stopCmdID)
			e.startBgLocked(func(bgCtx context.Context) {
				if _, err := e.Stop(bgCtx, stopCmdID, why); err != nil && bgCtx.Err() == nil {
					slog.Warn("stop duplicate base build after adopting peer base", "command", stopCmdID, "adoptedBase", adopted.BaseID, "err", err)
				}
			})
		} else if cancelBuild != nil {
			slog.Info("adopted peer base while local base build was preparing; cancelling duplicate build",
				"project", sb.GetCell().GetProject(), "buildingBase", baseID, "adoptedBase", adopted.BaseID,
				"cell", adopted.Ref.Cell)
		}
		e.mu.Unlock()
		if cancelBuild != nil {
			cancelBuild(&peerBaseAdoptedError{adoptedBaseID: adopted.BaseID})
		}
	}
}

// ApplyWorkerConfig hot-reloads non-structural controller-managed worker
// configuration (VM tuning, managed kernel/guestd paths, DNS, default runtime,
// FUSE disk/peer settings) onto active backends without restarting the worker.
func (e *Engine) ApplyWorkerConfig(cfg statedir.WorkerConfig) {
	if b := e.cladefs(); b != nil {
		b.applyConfig(cfg)
	}
	if e.freshenBudget != nil {
		e.freshenBudget.updateConfig(cfg.Freshen)
	}
}

// usesRuntime reports whether workspace wsID is executed via cfg.Runtime
// (e.g. a Firecracker microVM via hotbed-guestd) instead of host chroot.
func (e *Engine) usesRuntime(wsID string) bool {
	if e.cfg.Runtime == nil || wsID == "" || e.isNativeHostWorkspace(wsID) {
		return false
	}
	if e.cfg.RuntimeFor != nil {
		return e.cfg.RuntimeFor(wsID)
	}
	return true
}

// vmHostMinResidentBytes keeps Firecracker VMM, guest kernel, hotbed-guestd,
// and cladefsd DAX queues warm in host RAM when host-side cgroup memory.reclaim
// pushes a parked/paused VM command's cold anonymous heap out to host swap.
const vmHostMinResidentBytes int64 = 64 << 20

const (
	// guestCacheReclaimPressure triggers a non-disruptive guest-only cache
	// reclaim (sync -> drop_caches=3 -> compact_memory=1) when host memory PSI
	// (some avg10) reaches this percentage, well before admitPressure (22%) or
	// cgroup memory.high throttling.
	guestCacheReclaimPressure = 5.0
	// guestCacheReclaimMemRatio triggers guest cache reclaim once effective
	// memory usage reaches this fraction of admitLimit(), catching clean
	// cladefs page-cache buildup before it hits slice MemoryHigh/MemorySwapMax.
	guestCacheReclaimMemRatio = 0.80
	// guestCacheReclaimCooldown is the minimum interval between proactive
	// guest-cache reclaims on the same running VM.
	guestCacheReclaimCooldown = 30 * time.Second
)

type vmCacheReclaimState struct {
	inFlight bool
	lastAt   time.Time
}

// guestCacheReclaimReasonLocked returns a human-readable reason to proactively
// drop clean guest page cache on running VMs, or "" when the host has ample
// memory headroom. Call with e.mu held.
func (e *Engine) guestCacheReclaimReasonLocked(mem sysinfo.Mem, memP float64) string {
	if e.cfg.Runtime == nil {
		return ""
	}
	if memP >= guestCacheReclaimPressure {
		return fmt.Sprintf("host memory pressure %.1f%%", memP)
	}
	if tight, why := e.cladefsMemoryTight(); tight {
		return why
	}
	if limit := e.admitLimit(); limit > 0 && mem.Total > 0 {
		used := e.reportedMemUsedLocked(mem)
		if used >= int64(float64(limit)*guestCacheReclaimMemRatio) {
			return fmt.Sprintf("memory used %s/%s", gib(used), gib(limit))
		}
	}
	return ""
}

// scheduleGuestCacheReclaimLocked dispatches asynchronous guest-only Reclaim
// RPCs under host memory pressure. In active guests these drop clean file
// cache and may compact memory. Call with e.mu held.
func (e *Engine) scheduleGuestCacheReclaimLocked(now time.Time, mem sysinfo.Mem, memP float64) {
	if e.cfg.Runtime == nil {
		return
	}
	// Measurements have an exclusive guest (vmBlockerLocked). Evicting its
	// cache would perturb the timed workload even on reserved CPUs (#18106).
	// Host admission and holds still apply.
	activeWS := map[string]struct{}{}
	for _, c := range e.commands {
		if c.stopping || c.cmd().State != running || c.cmd().Bench || !e.runsInGuest(c) {
			continue
		}
		activeWS[c.runtimeTarget()] = struct{}{}
	}
	for wsID, st := range e.vmCacheReclaim {
		if _, ok := activeWS[wsID]; !ok && !st.inFlight {
			delete(e.vmCacheReclaim, wsID)
		}
	}
	if len(activeWS) == 0 {
		return
	}
	reason := e.guestCacheReclaimReasonLocked(mem, memP)
	if reason == "" {
		return
	}
	if e.vmCacheReclaim == nil {
		e.vmCacheReclaim = map[string]vmCacheReclaimState{}
	}
	for wsID := range activeWS {
		st := e.vmCacheReclaim[wsID]
		if st.inFlight || (!st.lastAt.IsZero() && now.Sub(st.lastAt) < guestCacheReclaimCooldown) {
			continue
		}
		prev := st
		e.vmCacheReclaim[wsID] = vmCacheReclaimState{inFlight: true, lastAt: now}
		wsID, reason := wsID, reason
		started := e.startBgLocked(func(bgCtx context.Context) {
			defer func() {
				e.mu.Lock()
				cur := e.vmCacheReclaim[wsID]
				cur.inFlight = false
				e.vmCacheReclaim[wsID] = cur
				e.mu.Unlock()
			}()
			rctx, cancel := context.WithTimeout(bgCtx, 10*time.Second)
			err := e.cfg.Runtime.Reclaim(rctx, wsID, "", 0)
			cancel()
			if err != nil {
				if bgCtx.Err() == nil {
					e.mu.Lock()
					stillRunning := e.commandInVMLocked(wsID, nil) != nil
					e.mu.Unlock()
					if errors.Is(err, os.ErrNotExist) || !stillRunning {
						slog.Debug("skipped guest page-cache reclaim: VM stopped", "workspace", wsID, "reason", reason, "err", err)
					} else {
						slog.Warn("proactive guest page-cache reclaim failed", "workspace", wsID, "reason", reason, "err", err)
					}
				}
				return
			}
			slog.Info("reclaimed guest page cache under host memory pressure", "workspace", wsID, "reason", reason)
		})
		if !started {
			e.vmCacheReclaim[wsID] = prev
		}
	}
}

// applyViaRuntime delegates git bundle application inside a VM workspace to
// hotbed-guestd over AF_VSOCK (Connect Sync stream), without touching host paths.
func (e *Engine) applyViaRuntime(ctx context.Context, wsID, repo, bundlePath, commit, baseCommit string, subs []gitops.SubCheckout, timings *runtime.SyncTimings) (int, error) {
	lockStart := time.Now()
	releaseVM, err := e.useVM(wsID)
	if timings != nil {
		timings.VMLockWait += time.Since(lockStart)
	}
	if err != nil {
		return 0, err
	}
	defer releaseVM()
	_, uid, gid := e.guestIdentity()
	spec := runtime.SyncSpec{
		Repo:       repo,
		AliasRepos: e.repoAliasesForWorkspace(wsID, repo),
		BundlePath: bundlePath,
		Commit:     commit,
		BaseCommit: baseCommit,
		Subs:       subs,
		Env:        e.sandboxEnv(),
		UID:        uid,
		GID:        gid,
		Timings:    timings,
	}
	// Sync may boot a stopped VM before command admission. Never replay a
	// sync after the guest could have received any of the bundle.
	var changed int
	err = retryCladefsdWhile(ctx, time.Now, func() (err error) {
		changed, err = e.cfg.Runtime.ApplySync(ctx, wsID, spec)
		return err
	}, func(reason string, err error) {
		slog.Info("workspace sync waiting for VM memory", "workspace", wsID, "reason", reason, "err", err)
	}, func(err error) (string, time.Duration, bool) {
		if !errors.Is(err, errBootMemoryFull) {
			return "", 0, false
		}
		return cladefsdWait(err)
	})
	return changed, err
}

// useVM holds wsID's VM up, booting it if need be, while something other
// than a command uses it, until the returned release: retireVMs stops no VM
// held so. It refuses one whose workspace is cut over to another node, which
// the wait for it may have outlasted: its disk is that node's now, and what
// is written here would be lost.
func (e *Engine) useVM(wsID string) (release func(), err error) {
	e.mu.Lock()
	w, ok := e.workspaces[wsID]
	e.mu.Unlock()
	if !ok {
		return func() {}, nil
	}
	w.vm.RLock()
	e.mu.Lock()
	err = w.cutOver()
	e.mu.Unlock()
	if err != nil {
		w.vm.RUnlock()
		return func() {}, err
	}
	return w.vm.RUnlock, nil
}

func (e *Engine) touchWorkspaceActive(wsID string) {
	e.mu.Lock()
	if w, ok := e.workspaces[wsID]; ok {
		w.ws().LastActiveAt = e.nowMs()
	}
	e.mu.Unlock()
}

func (e *Engine) filesViaRuntime(ctx context.Context, wsID string, repos []*pb.WorkspaceRepo) ([]*pb.FileEntry, error) {
	releaseVM, err := e.useVM(wsID)
	if err != nil {
		return nil, err
	}
	defer releaseVM()
	e.touchWorkspaceActive(wsID)
	refs := make([]runtime.RepoRef, len(repos))
	for i, r := range repos {
		refs[i] = runtime.RepoRef{Repo: r.Repo, BaseCommit: r.BaseCommit}
	}
	return e.cfg.Runtime.ListFiles(ctx, wsID, refs)
}

func (e *Engine) fileViaRuntime(ctx context.Context, wsID, path string, repos []*pb.WorkspaceRepo) (*pb.FileContent, error) {
	releaseVM, err := e.useVM(wsID)
	if err != nil {
		return nil, err
	}
	defer releaseVM()
	e.touchWorkspaceActive(wsID)
	r, rel, err := repoPath(path, repos)
	if err != nil {
		return nil, err
	}
	fc, err := e.cfg.Runtime.GetFile(ctx, wsID, r.Repo, r.BaseCommit, rel)
	if err != nil {
		var ae *api.Error
		if errors.As(err, &ae) {
			return nil, err
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, api.Errorf(api.CodeNotFound, "%s: %v", path, err)
		}
		return nil, api.Errorf(api.CodeInvalidArgs, "%s: %v", path, err)
	}
	fc.Path = path
	return fc, nil
}

func (e *Engine) putFileViaRuntime(ctx context.Context, wsID, absPath string, req *pb.PutFileRequest) (*pb.PutFileResponse, error) {
	releaseVM, err := e.useVM(wsID)
	if err != nil {
		return nil, err
	}
	defer releaseVM()
	e.touchWorkspaceActive(wsID)
	_, uid, gid := e.guestIdentity()
	return e.cfg.Runtime.PutFile(ctx, wsID, runtime.PutFileSpec{
		Path:         absPath,
		Data:         req.GetData(),
		Mode:         req.GetMode(),
		MkdirParents: req.GetMkdirParents(),
		Append:       req.GetAppend(),
		UID:          uid,
		GID:          gid,
	})
}

func (e *Engine) deleteFileViaRuntime(ctx context.Context, wsID, absPath string, recursive, force bool) (*pb.DeleteFileResponse, error) {
	releaseVM, err := e.useVM(wsID)
	if err != nil {
		return nil, err
	}
	defer releaseVM()
	e.touchWorkspaceActive(wsID)
	return e.cfg.Runtime.DeleteFile(ctx, wsID, absPath, recursive, force)
}
