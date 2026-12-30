package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/filearchive"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/vm"
)

const released = pb.WorkspaceState_WORKSPACE_STATE_RELEASED

const (
	preparing = pb.WorkspaceState_WORKSPACE_STATE_PREPARING
	idle      = pb.WorkspaceState_WORKSPACE_STATE_IDLE
	failedWS  = pb.WorkspaceState_WORKSPACE_STATE_FAILED
	activeWS  = pb.WorkspaceState_WORKSPACE_STATE_ACTIVE
)

// CreateWorkspace gives a session a workspace of its project with every
// repo at its branch's head: a fork of the newest base when that is at the
// heads, or, while the base is brought up to date, a workspace that is
// preparing and becomes a fork of the new base when its freshen ends.
// wsVolume is workspace id's volume, which its commands write.
func wsVolume(id string) string { return "ws/" + id }

func (e *Engine) CreateWorkspace(ctx context.Context, req *pb.CreateWorkspaceRequest) (*pb.Workspace, error) {
	if req.Id == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "workspace has no ID")
	}
	if err := validateID(req.Id); err != nil {
		return nil, err
	}
	if req.Resume {
		return e.resumeWorkspace(req)
	}
	p := req.Project
	if p == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "workspace %s names no project", req.Id)
	}
	e.mu.Lock()
	if e.systemUpgrading {
		e.mu.Unlock()
		// Placement can race the heartbeat announcing the hold. Refuse before
		// reserving the ID so the controller can try another node or requeue CI.
		return nil, &api.Error{Code: api.CodeNodesBusy, Message: "node is upgrading cladefs; try again shortly", Retryable: true}
	}
	// The controller's word that this node keeps the project, newer than its
	// last heartbeat's.
	e.vouched[p.Name] = e.now()
	e.recordUserActivityLocked(e.now())
	_, dup := e.workspaces[req.Id]
	e.mu.Unlock()
	if dup {
		return nil, api.Errorf(api.CodeConflict, "workspace %s exists", req.Id)
	}
	wsRuntime, err := e.resolveWorkspaceRuntime(req)
	if err != nil {
		return nil, err
	}
	if wsRuntime == runtime.KindHost {
		return e.createNativeHostWorkspace(ctx, req)
	}
	if b := e.cladefs(); b != nil && wsRuntime == b.Kind() {
		return e.createCladefsWorkspace(ctx, req, b)
	}
	if req.GetFromSnapshot() != "" || req.GetFromSnapshotCell() != nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "workspace snapshots require a cladefs backend")
	}
	if req.GetResumeCapture() != "" || req.GetResumeCaptureTarget() != nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "resuming a workspace capture requires a cladefs backend")
	}
	lock := e.projectLock(p.Name)
	lock.Lock()
	base, note, deferBG, setup, err := e.baseForWithSetup(ctx, p, req.GetSyncDir() != "", false)
	lock.Unlock()
	if err != nil {
		return nil, err
	}
	if deferBG {
		e.scheduleOptionalFreshen(p, wsRuntime, nil)
	}
	now := e.nowMs()
	var cp *checkoutPending
	if req.GetCheckoutHead() && setup.project != nil && len(p.GetRepos()) > 0 {
		cp = &checkoutPending{project: setup.project, heads: setup.heads, placement: req.Placement}
	}
	w := &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{
				Id: req.Id, Project: p.Name, BaseId: base.Id, NodeId: e.cfg.NodeID, Agent: req.Agent,
				Repos: reposOf(base), State: preparing, CreatedAt: now, LastActiveAt: now,
				SessionId: req.SessionId, SyncHost: req.SyncHost, Runtime: wsRuntime, Throwaway: req.Throwaway,
				Reason: fmt.Sprintf("waiting for base %s to freshen", base.Id),
			},
			Volume: wsVolume(req.Id), BaseSnapshot: base.Id, Note: note,
			DiskReserveBytes: req.DiskReserveBytes,
		},
		checkoutPending: cp,
	}
	e.mu.Lock()
	if _, dup := e.workspaces[req.Id]; dup {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "workspace %s exists", req.Id)
	}
	if err := e.diskRoomForWorkspaceKind(req.DiskReserveBytes, false); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	e.workspaces[req.Id] = w
	e.saveWorkspace(w, change{what: "created", detail: w.ws().Reason})
	// The base's freshen may have ended between baseFor and now, before
	// this workspace was there to be forked or failed with it.
	state := base.State
	if b, ok := e.bases[base.Id]; ok {
		state = b.State
	}
	if b, ok := e.bases[base.Id]; ok && unbuilt(b) {
		e.baseFailed(b, baseFailure(b))
	}
	e.mu.Unlock()
	if state == warm {
		if err := e.fork(ctx, w); err != nil {
			return nil, err
		}
	}
	return e.Workspace(req.Id)
}

// reposOf is a new workspace's repos: each at its base's commit, nothing
// synced yet.
func reposOf(b *pb.Base) []*pb.WorkspaceRepo {
	out := make([]*pb.WorkspaceRepo, 0, len(b.Repos))
	for _, r := range b.Repos {
		out = append(out, &pb.WorkspaceRepo{Repo: r.Repo, Head: r.Commit, BaseCommit: r.Commit})
	}
	return out
}

// repoOf is one of a workspace's repos, or nil.
func repoOf(ws *pb.Workspace, repo string) *pb.WorkspaceRepo {
	for _, r := range ws.Repos {
		if r.Repo == repo {
			return r
		}
	}
	return nil
}

// fork makes a preparing workspace's volume from its base's snapshot. A
// note (such as why the base is not up to date) becomes its reason. Only one
// caller may fork a given workspace; if another fork is already in flight or
// the workspace is no longer preparing, fork is a no-op.
func (e *Engine) fork(ctx context.Context, w *workspace) error {
	e.mu.Lock()
	if w.forking || w.releasing || w.ws().State != preparing {
		e.mu.Unlock()
		return nil
	}
	w.forking = true
	done := make(chan struct{})
	w.forkDone = done
	snap, vol, note, wsID := w.rec.BaseSnapshot, w.rec.Volume, w.rec.Note, w.ws().Id
	e.mu.Unlock()
	start := e.now()
	err := e.cfg.Store.Clone(ctx, snap, vol)
	if err == nil && e.usesRuntime(wsID) {
		err = e.cfg.Runtime.EnsureReady(ctx, wsID)
	}
	forkMs := e.now().Sub(start).Milliseconds()
	e.mu.Lock()
	defer func() {
		w.forking = false
		w.forkDone = nil
		close(done)
		e.mu.Unlock()
	}()
	ws := w.ws()
	if ws.State == released {
		return nil
	}
	if w.releasing {
		// ReleaseWorkspace waits on forkDone before destroying the volume.
		// Record the completed outcome so that if ReleaseWorkspace fails and
		// rolls back, the workspace transitions cleanly instead of staying
		// stranded in PREPARING.
		w.pendingFork = &forkOutcome{snap: snap, note: note, forkMs: forkMs, err: err}
		return nil
	}
	if e.closing && errors.Is(err, context.Canceled) {
		return err
	}
	e.finishFork(w, snap, note, forkMs, err)
	return err
}

// finishFork applies the result of Store.Clone to a preparing workspace and
// wakes any waiting commands or watchers. Call with e.mu held.
func (e *Engine) finishFork(w *workspace, snap, note string, forkMs int64, err error) {
	ws := w.ws()
	cp := w.checkoutPending
	w.checkoutPending = nil
	if err != nil {
		e.failWorkspaceLocked(w, "could not fork its base: "+err.Error())
		return
	}
	ws.ForkMillis = forkMs
	if b, ok := e.bases[snap]; ok {
		ws.SharedBytes = b.SizeBytes
		// The base it forked, which may be an older one than it waited for
		// when that one failed (baseFailed).
		ws.SetupRevision = clonePtr(b.SetupRevision)
		w.rec.StepHashes = applied(b)
	}
	ws.LastActiveAt = e.nowMs()
	if cp != nil && e.maybeStartCheckoutHeadLocked(w, cp.project, cp.heads, cp.placement) {
		e.stepSoon()
		return
	}
	ws.State = idle
	if e.workspaceBusy(ws.Id) {
		ws.State = activeWS
	}
	ws.Reason = note
	e.saveWorkspace(w, change{
		what: "ready", detail: fmt.Sprintf("forked from %s in %d ms", snap, forkMs),
		feed: feed(feedFork, fmt.Sprintf("fork %s ← %s in %d ms · %s", ws.Id, snap, forkMs, ws.Agent), ref("workspace", ws.Id)),
	})
	e.stepSoon()
}

// forkPrepared forks every workspace that waited for base.
func (e *Engine) forkPrepared(ctx context.Context, base string) {
	e.mu.Lock()
	var waiting []*workspace
	for _, w := range e.workspaces {
		if w.ws().State == preparing && !w.forking && !w.releasing && w.ws().BaseId == base {
			waiting = append(waiting, w)
		}
	}
	e.mu.Unlock()
	for _, w := range waiting {
		if ctx.Err() != nil {
			return
		}
		if err := e.fork(ctx, w); err != nil && ctx.Err() == nil {
			slog.Error("fork prepared workspace", "workspace", w.ws().Id, "err", err)
		}
	}
}

// baseFailed deals with the workspaces that waited for base b, which was not
// built (unbuilt: it failed to freshen, or was stopped part way): they fork the project's newest warm base instead, with a note
// saying why it is not up to date, or fail when there is none. One broken
// step does not stop agents from working. Call with e.mu held.
func (e *Engine) baseFailed(b *pb.Base, why string) {
	var fallback *pb.Base
	for _, o := range e.bases {
		if o.Project == b.Project && !isCladefsBase(o) && o.State == warm && (fallback == nil || o.Generation > fallback.Generation) {
			fallback = o
		}
	}
	for _, w := range e.workspaces {
		ws := w.ws()
		if ws.State != preparing || w.forking || w.releasing || ws.BaseId != b.Id {
			continue
		}
		if fallback != nil {
			ws.BaseId, ws.Repos = fallback.Id, reposOf(fallback)
			w.rec.BaseSnapshot = fallback.Id
			w.rec.Note = fmt.Sprintf("on %s, not up to date: %s", fallback.Id, why)
			e.saveWorkspace(w, change{what: "rebased", detail: w.rec.Note})
			wsID, w := ws.Id, w
			e.startBgLocked(func(ctx context.Context) {
				if err := e.fork(ctx, w); err != nil && ctx.Err() == nil {
					slog.Error("fork workspace onto an older base", "workspace", wsID, "err", err)
				}
			})
			continue
		}
		e.failWorkspaceLocked(w, why)
	}
}

// workspaceView returns a clone of w's workspace enriched with live status
// of what it waits on while it is preparing: its setup steps, or its base's
// freshen. Call with e.mu held.
func (e *Engine) workspaceView(w *workspace) *pb.Workspace {
	ws := clone(w.ws())
	c, setup := e.preparingCommandLocked(w)
	if c == nil {
		if doing := e.preparingBases[ws.BaseId]; ws.State == preparing && doing != "" {
			ws.Reason = fmt.Sprintf("preparing base %s to freshen: %s", ws.BaseId, doing)
		}
		return ws
	}
	what := "base " + ws.BaseId
	if setup {
		what = "its setup steps (command " + c.cmd().Id + ")"
	}
	switch cmd := c.cmd(); {
	case cmd.State == queued && cmd.Reason != "":
		ws.Reason = fmt.Sprintf("%s queued: %s", what, cmd.Reason)
	case cmd.State == parked && cmd.Reason != "":
		ws.Reason = fmt.Sprintf("%s parked: %s", what, cmd.Reason)
	default:
		step, steps, name, allDone := c.out.freshenStep()
		switch {
		case setup && step > 0 && !allDone:
			ws.Reason = fmt.Sprintf("running setup step %d/%d %s (command %s)", step, steps, name, cmd.Id)
		case setup:
			if gs, _, _ := c.out.gitLive(); gs != "" {
				ws.Reason = fmt.Sprintf("updating checkout: %s (command %s)", gs, cmd.Id)
			}
		case allDone && isCladefsBase(e.bases[ws.BaseId]):
			ws.Reason = fmt.Sprintf("syncing base %s to R2", ws.BaseId)
		case allDone:
			ws.Reason = fmt.Sprintf("snapshotting base %s", ws.BaseId)
		case step > 0:
			ws.Reason = fmt.Sprintf("freshening base %s: step %d/%d %s", ws.BaseId, step, steps, name)
		default:
			if gs, _, _ := c.out.gitLive(); gs != "" {
				ws.Reason = fmt.Sprintf("freshening base %s: %s", ws.BaseId, gs)
			}
		}
	}
	return ws
}

// preparingCommandLocked is the command preparing workspace w waits on, and
// whether that is its setup command rather than its base's freshen; nil when
// it is not preparing or waits on no command. Call with e.mu held.
func (e *Engine) preparingCommandLocked(w *workspace) (c *command, setup bool) {
	if w.ws().State != preparing {
		return nil, false
	}
	if id := w.rec.SetupCommand; id != "" {
		return e.commands[id], true
	}
	if b, ok := e.bases[w.ws().BaseId]; ok && b.Command != "" {
		return e.commands[b.Command], false
	}
	return nil, false
}

// PreparingCommand returns the ID of the command a preparing workspace waits
// on (its setup steps, or its base's freshen), or "" if it waits on none.
func (e *Engine) PreparingCommand(id string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.workspaces[id]
	if !ok {
		return ""
	}
	if c, _ := e.preparingCommandLocked(w); c != nil {
		return c.cmd().Id
	}
	return ""
}

// Workspace returns a workspace this node has.
func (e *Engine) Workspace(id string) (*pb.Workspace, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.workspaces[id]
	if !ok {
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", id)
	}
	return e.workspaceView(w), nil
}

// WatchWorkspace returns the workspace now and a channel closed when it, or
// anything else of the engine's, next changes.
func (e *Engine) WatchWorkspace(id string) (*pb.Workspace, <-chan struct{}, error) {
	if err := validateID(id); err != nil {
		return nil, nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.workspaces[id]
	if !ok {
		return nil, nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", id)
	}
	return e.workspaceView(w), e.updated, nil
}

// Workspaces lists the workspaces this node has, released ones included for a while.
func (e *Engine) Workspaces() []*pb.Workspace {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]*pb.Workspace, 0, len(e.workspaces))
	for _, w := range e.workspaces {
		out = append(out, e.workspaceView(w))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Id < out[j].Id })
	return out
}

// ReleaseWorkspace stops the workspace's commands and deletes its volume.
// ReleaseWorkspaceAsync schedules ReleaseWorkspace in a tracked background
// goroutine so heartbeat replies never block on a workspace that is still
// waiting on an in-flight fork/base build or slow storage teardown.
func (e *Engine) ReleaseWorkspaceAsync(id string) {
	if err := validateID(id); err != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.releaseWorkspaceAsyncLocked(id)
}

// releaseWorkspaceAsyncLocked is ReleaseWorkspaceAsync, called with e.mu
// held.
func (e *Engine) releaseWorkspaceAsyncLocked(id string) {
	w, ok := e.workspaces[id]
	if !ok || w.ws().State == released || w.releasing || w.releaseQueued {
		return
	}
	w.releaseQueued = true
	started := e.startBgLocked(func(bgCtx context.Context) {
		defer func() {
			e.mu.Lock()
			w.releaseQueued = false
			e.mu.Unlock()
		}()
		if err := e.ReleaseWorkspace(bgCtx, id); err != nil && api.CodeOf(err) != api.CodeNotFound && bgCtx.Err() == nil {
			slog.Error("release workspace in the background", "workspace", id, "err", err)
		}
	})
	if !started {
		w.releaseQueued = false
	}
}

func (e *Engine) ReleaseWorkspace(ctx context.Context, id string) (retErr error) {
	if err := validateID(id); err != nil {
		return err
	}
	var w *workspace
	var releaseDone, forkDone, captureDone, snapshotDone chan struct{}
	var forkCancel context.CancelFunc
	var running []string
	var shells []*activeShell
	for {
		e.mu.Lock()
		var ok bool
		w, ok = e.workspaces[id]
		if !ok || w.ws().State == released {
			e.mu.Unlock()
			return api.Errorf(api.CodeNotFound, "no workspace %s on this node", id)
		}
		if err := w.cutOver(); err != nil {
			// Some of its cells may be another node's by now.
			e.mu.Unlock()
			return err
		}
		if w.releasing {
			done := w.releaseDone
			e.mu.Unlock()
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
			e.mu.Lock()
			if w.ws().State == released {
				e.mu.Unlock()
				return api.Errorf(api.CodeNotFound, "no workspace %s on this node", id)
			}
			err := w.releaseErr
			releasingAgain := w.releasing
			e.mu.Unlock()
			if err != nil {
				return err
			}
			if releasingAgain {
				continue
			}
			return api.Errorf(api.CodeInternal, "release of workspace %s did not complete", id)
		}
		w.releasing = true
		releaseDone = make(chan struct{})
		w.releaseDone = releaseDone
		w.releaseErr = nil
		forkDone = w.forkDone
		forkCancel = w.forkCancel
		captureDone = w.captureDone
		snapshotDone = w.snapshotDone
		for _, c := range e.commands {
			if c.cmd().WorkspaceId == id && api.Live(c.cmd().State) {
				running = append(running, c.cmd().Id)
			}
		}
		shells = e.shellsInLocked(id)
		e.mu.Unlock()
		break
	}

	releasedOK := false
	defer func() {
		refork := false
		e.mu.Lock()
		if !releasedOK {
			w.releasing = false
			w.releaseErr = retErr
			if w.releaseErr == nil {
				w.releaseErr = errors.New("workspace release aborted")
			}
			if pf := w.pendingFork; pf != nil {
				w.pendingFork = nil
				if w.ws().State == preparing {
					e.finishFork(w, pf.snap, pf.note, pf.forkMs, pf.err)
				}
			} else if w.ws().State == preparing && !w.forking {
				if b, ok := e.bases[w.ws().BaseId]; ok {
					switch {
					case b.State == warm:
						refork = true
					case unbuilt(b):
						e.baseFailed(b, baseFailure(b))
					}
				}
			}
			if w.ws().State != preparing && e.workspaceBusy(id) {
				e.stepSoon()
			}
		} else {
			w.releaseErr = nil
		}
		if w.releaseDone == releaseDone {
			w.releaseDone = nil
		}
		close(releaseDone)
		if refork {
			e.startBgLocked(func(ctx context.Context) {
				if err := e.fork(ctx, w); err != nil && ctx.Err() == nil {
					slog.Error("fork workspace after failed release", "workspace", id, "err", err)
				}
			})
		}
		e.mu.Unlock()
	}()

	// Cancel any in-flight cladefs prepare and wait for Store.Clone or base
	// capture on this workspace before destroying its volume.
	if forkCancel != nil {
		forkCancel()
	}
	if forkDone != nil {
		select {
		case <-forkDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if captureDone != nil {
		select {
		case <-captureDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if snapshotDone != nil {
		select {
		case <-snapshotDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, cid := range running {
		if _, err := e.Stop(ctx, cid, "workspace released"); err != nil {
			return err
		}
	}
	if err := e.stopShells(ctx, shells, "workspace released", nil); err != nil {
		return err
	}
	// A mount left in a command's tmp would keep the volume busy.
	if err := e.tmpsGone(ctx, id); err != nil {
		return err
	}
	// Coordinate volume teardown with any in-flight Sync so we never destroy
	// a volume mid-gitops.Apply, and with any in-flight VM retire or file read
	// holding w.vm so teardown never races retireVMs or deletes a cell while
	// its VM is still stopping (lock order: w.sync -> w.vm).
	w.sync.Lock()
	defer w.sync.Unlock()
	w.vm.Lock()
	defer w.vm.Unlock()

	e.mu.Lock()
	if w.ws().State == released {
		e.mu.Unlock()
		return api.Errorf(api.CodeNotFound, "no workspace %s on this node", id)
	}
	vol := w.rec.Volume
	wsRT := w.ws().Runtime
	e.mu.Unlock()

	// What it holds as it goes is often the most it held: what it built is
	// still there. Its project's next workspaces are expected to need as
	// much (Workspace.disk_peak_bytes).
	if own, ok := e.measureWorkspace(ctx, w); ok {
		e.mu.Lock()
		noteWorkspaceDisk(w.ws(), own)
		e.mu.Unlock()
	}
	if wsRT == runtime.KindHost {
		e.dropNativeHostWorkspace(id)
		vol = ""
	} else if b := e.cladefs(); b != nil && wsRT == b.Kind() {
		e.dropCladefsWorkspace(ctx, b, id)
		vol = "" // its cladefs cell is deleted directly; it has no ZFS/btrfs volume
	} else if e.usesRuntime(id) {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		if err := e.teardownForDiscard(tctx, id); err != nil {
			slog.Warn("teardown workspace runtime on release", "workspace", id, "err", err)
		}
		cancel()
	}

	freed := true
	if vol != "" {
		var err error
		freed, err = e.destroyVolume(ctx, vol)
		if err != nil {
			return err
		}
		if !freed {
			slog.Warn("workspace volume busy on release; collection retries it", "workspace", id, "volume", vol)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if w.ws().State == released {
		return api.Errorf(api.CodeNotFound, "no workspace %s on this node", id)
	}
	w.ws().State = released
	w.releasing = false
	w.pendingFork = nil
	releasedOK = true
	w.ws().LastActiveAt = e.nowMs()
	if freed {
		w.rec.Volume = ""
	}
	e.saveWorkspace(w, change{
		what: "released",
		feed: feed(feedRelease, fmt.Sprintf("release %s · %s · %s freed", id, w.ws().Agent, gib(w.ws().ExclusiveBytes)), ref("workspace", id)),
	})
	e.dropSuperseded(w.ws().Project)
	e.collectSoon()
	return nil
}

const workspaceBootTimeoutRetireThreshold = 2

const syncInProgressPrefix = "syncing "

func syncInProgressReason(repo string) string { return syncInProgressPrefix + repo }

func isSyncInProgress(reason string) bool { return strings.HasPrefix(reason, syncInProgressPrefix) }

// isSyncingLocked reports whether a Sync RPC is currently in flight on w
// (including bundle streaming and capture wait) or a persisted sync-apply
// marker is active on w. Call with e.mu held.
func (w *workspace) isSyncingLocked() bool {
	return w.syncing || isSyncInProgress(w.ws().Reason)
}

func syncInProgressRepo(reason string) string {
	return strings.TrimPrefix(reason, syncInProgressPrefix)
}

// reconcileLoaded resolves persisted crash-window states on worker startup:
//   - Workspaces whose sync was interrupted mid-Apply (still marked with
//     syncInProgressPrefix) are transitioned to WORKSPACE_STATE_FAILED with
//     cleared repo metadata so no command runs on an unknown checkout and no
//     equal-tree sync is skipped (board 8890).
//   - Queued commands belonging to failed, released, or missing workspaces are
//     ended immediately so they can never be admitted after restart (board 8892).
func (e *Engine) reconcileLoaded() {
	e.mu.Lock()
	defer e.mu.Unlock()
	baseIDs := make([]string, 0, len(e.bases))
	for id := range e.bases {
		baseIDs = append(baseIDs, id)
	}
	sort.Strings(baseIDs)
	for _, id := range baseIDs {
		b := e.bases[id]
		if !isCladefsBase(b) || b.State != building {
			continue
		}
		// A build whose freshen runs in a VM of its own carries on
		// (base_resume.go).
		if e.resumeBaseBuildLocked(b) {
			continue
		}
		// Any other managed VM / cladefs-FUSE base build finalizes inside an
		// in-memory EnsureProjectBase goroutine that does not survive a
		// worker restart: stopped part way, which is no failure of the base's.
		e.baseInterruptedLocked(b, "interrupted by worker restart")
		if b.Command != "" {
			if c, ok := e.commands[b.Command]; ok && api.Live(c.cmd().State) {
				e.end(c, cancelled, nil, "interrupted by worker restart")
			}
		}
	}
	// A record of a build no longer under way is left over. If its freshen
	// command is still live (e.g. a peer base superseded e.bases[id] to warm
	// right before the worker restarted, before Stop finished), cancel it
	// cleanly now so reaping its VM does not record a false systemd failure.
	buildIDs := make([]string, 0, len(e.baseBuilds))
	for id := range e.baseBuilds {
		buildIDs = append(buildIDs, id)
	}
	sort.Strings(buildIDs)
	for _, id := range buildIDs {
		rec := e.baseBuilds[id]
		b := e.bases[id]
		if b == nil || b.State != building || !e.resumingBaseLocked(id) {
			if cmdID := rec.GetCommandId(); cmdID != "" {
				if c, ok := e.commands[cmdID]; ok && api.Live(c.cmd().State) {
					why := "interrupted by worker restart"
					if b != nil && b.State == warm {
						why = "superseded before worker restart"
					}
					e.end(c, cancelled, nil, why)
				}
			}
			e.forgetBaseBuildLocked(id)
		}
	}
	wsIDs := make([]string, 0, len(e.workspaces))
	for id := range e.workspaces {
		wsIDs = append(wsIDs, id)
	}
	sort.Strings(wsIDs)
	for _, id := range wsIDs {
		w := e.workspaces[id]
		ws := w.ws()
		if ws.State == preparing && w.rec.SetupCommand != "" {
			// Catching up on its setup: it is ready once that command ends.
			c, ok := e.commands[w.rec.SetupCommand]
			if ok && api.Live(c.cmd().State) {
				continue
			}
			needsCheckout := w.rec.SetupCheckoutRequired || (ok && len(c.rec.SetupCheckoutHeads) > 0)
			w.rec.SetupCommand = ""
			w.rec.SetupCheckoutRequired = false
			if needsCheckout {
				e.failWorkspaceLocked(w, "branch-head checkout was interrupted by a worker restart")
				continue
			}
			ws.State = idle
			ws.Reason = "its setup steps were interrupted by a worker restart; they run when it is next handed out"
			e.saveWorkspace(w, change{what: "idle", detail: ws.Reason})
			continue
		}
		if ws.State == preparing && (ws.Runtime == runtime.KindVM || ws.Runtime == runtime.KindCladefs) {
			// A VM workspace prepares again (base_resume.go).
			if e.resumePrepareLocked(w) {
				continue
			}
			// Other cladefs-FUSE workspace preparation runs in a background
			// goroutine that died with the previous worker process.
			ws.State = failedWS
			ws.Reason = "interrupted by worker restart while preparing workspace"
			ws.LastActiveAt = e.nowMs()
			e.saveWorkspace(w, change{what: "failed", detail: ws.Reason})
			continue
		}
		if ws.State == released || ws.State == failedWS || !isSyncInProgress(ws.Reason) {
			continue
		}
		repo := syncInProgressRepo(ws.Reason)
		if cur := repoOf(ws, repo); cur != nil {
			cur.Tree = ""
			cur.Head = ""
			cur.FilesChanged = 0
		} else {
			for _, r := range ws.Repos {
				r.Tree = ""
				r.Head = ""
				r.FilesChanged = 0
			}
		}
		ws.State = failedWS
		if repo != "" {
			ws.Reason = fmt.Sprintf("interrupted during sync of %s; checkout state is unknown", repo)
		} else {
			ws.Reason = "interrupted during sync; checkout state is unknown"
		}
		ws.LastActiveAt = e.nowMs()
		e.saveWorkspace(w, change{what: "failed", detail: ws.Reason})
	}
	cmdIDs := make([]string, 0, len(e.commands))
	for id := range e.commands {
		cmdIDs = append(cmdIDs, id)
	}
	sort.Strings(cmdIDs)
	for _, id := range cmdIDs {
		c := e.commands[id]
		if c.cmd().State != queued {
			continue
		}
		if state, why, terminal := e.terminalWorkspaceForCommand(c); terminal {
			e.end(c, state, nil, why)
		}
	}
}

func (e *Engine) maxSyncBundleBytes() int64 {
	if e.cfg.MaxSyncBundleBytes > 0 {
		return e.cfg.MaxSyncBundleBytes
	}
	return DefaultMaxSyncBundleBytes
}

// activeSyncBlockersLocked returns the sorted IDs of non-server, non-shell
// commands currently running, held, paused, or mid-admit in workspace wsID.
// Call with e.mu held.
func (e *Engine) activeSyncBlockersLocked(wsID string) []string {
	var ids []string
	for _, c := range e.commands {
		cmd := c.cmd()
		if cmd.WorkspaceId != wsID || cmd.Kind == "server" || cmd.Kind == "shell" {
			continue
		}
		if started(cmd.State) || (cmd.State == queued && c.admitting) {
			ids = append(ids, cmd.Id)
		}
	}
	sort.Strings(ids)
	return ids
}

func syncConflictError(wsID, sessionID string, ids []string) *api.Error {
	label := "command " + ids[0]
	if len(ids) > 1 {
		label = "commands " + strings.Join(ids, ", ")
	}
	return (&api.Error{
		Code:      api.CodeConflict,
		Message:   fmt.Sprintf("cannot sync workspace %s while %s is active", wsID, label),
		Retryable: true,
	}).WithSuggestion("wait for it to finish, stop it (`" + sessionScopedCmd("stop", sessionID, ids[0]) + "`), or pass --no-sync")
}

// Sync checks out a snapshot of an agent's worktree, carried by git
// bundles (the repo's, and its submodules' where they changed), in the
// workspace's checkout of its repo. One sync per workspace
// errSyncSuperseded aborts an in-flight Sync still in its receive phase when a
// newer Sync for the same workspace and repo arrives (for example after the
// previous client was interrupted mid-upload).
var errSyncSuperseded = errors.New("superseded by a newer sync")

type abortableReader interface {
	Abort(error)
}

// runs at a time.
func (e *Engine) Sync(ctx context.Context, h *pb.SyncHeader, bundle io.Reader) (_ *pb.SyncResponse, syncErr error) {
	syncStart := time.Now()
	var snapshotWait, syncLockWait, receiveDur, captureWait, applyDur time.Duration
	var syncTimings runtime.SyncTimings
	var total int64
	var skipped bool
	defer func() {
		totalDur := time.Since(syncStart)
		if totalDur >= 5*time.Second {
			guestAccounted := syncTimings.GuestStream + syncTimings.GuestUnbundle + syncTimings.GuestCheckout +
				syncTimings.GuestSubmodules + syncTimings.GuestDiff + syncTimings.GuestCompact
			guestOther := max(syncTimings.GuestApply-guestAccounted, 0)
			attrs := []any{
				"workspace", h.GetWorkspaceId(),
				"repo", h.GetRepo(),
				"total", totalDur.Round(time.Millisecond),
				"snapshotWait", snapshotWait.Round(time.Millisecond),
				"syncLockWait", syncLockWait.Round(time.Millisecond),
				"receive", receiveDur.Round(time.Millisecond),
				"captureWait", captureWait.Round(time.Millisecond),
				"apply", applyDur.Round(time.Millisecond),
				"vmLockWaitMs", syncTimings.VMLockWait.Milliseconds(),
				"vmBootMs", syncTimings.VMBoot.Milliseconds(),
				"guestApplyMs", syncTimings.GuestApply.Milliseconds(),
				"guestOtherMs", guestOther.Milliseconds(),
				"guestStreamMs", syncTimings.GuestStream.Milliseconds(),
				"guestUnbundleMs", syncTimings.GuestUnbundle.Milliseconds(),
				"guestCheckoutMs", syncTimings.GuestCheckout.Milliseconds(),
				"guestSubmodulesMs", syncTimings.GuestSubmodules.Milliseconds(),
				"guestDiffMs", syncTimings.GuestDiff.Milliseconds(),
				"guestCompactMs", syncTimings.GuestCompact.Milliseconds(),
				"packsBefore", syncTimings.PacksBefore,
				"packsAfter", syncTimings.PacksAfter,
				"bundleBytes", total,
				"skipped", skipped,
			}
			if syncErr != nil {
				attrs = append(attrs, "err", syncErr)
			}
			slog.Warn("slow workspace sync", attrs...)
		}
	}()
	if err := validateID(h.WorkspaceId); err != nil {
		return nil, err
	}
	var w *workspace
	for {
		e.mu.Lock()
		var ok bool
		w, ok = e.workspaces[h.WorkspaceId]
		if !ok || w.ws().State == released || w.releasing {
			e.mu.Unlock()
			return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", h.WorkspaceId)
		}
		if err := w.moving(); err != nil {
			e.mu.Unlock()
			return nil, err
		}
		if sd := w.snapshotDone; sd != nil {
			e.mu.Unlock()
			snapStart := time.Now()
			select {
			case <-sd:
				snapshotWait += time.Since(snapStart)
			case <-ctx.Done():
				snapshotWait += time.Since(snapStart)
				return nil, ctx.Err()
			}
			continue
		}
		e.recordUserActivityLocked(e.now())
		e.mu.Unlock()
		break
	}
	// If an earlier Sync for the same repo is still receiving its bundle over
	// the network (before any disk mutation or apply has started), supersede it
	// so a stalled or interrupted upload never blocks the next sync on w.sync.
	e.mu.Lock()
	var supersededCancel context.CancelCauseFunc
	if w.syncRecvCancel != nil && w.syncRecvRepo == h.Repo {
		supersededCancel = w.syncRecvCancel
		w.syncRecvCancel = nil
		w.syncRecvRepo = ""
	}
	e.mu.Unlock()
	if supersededCancel != nil {
		slog.Info("superseding in-flight workspace sync upload", "workspace", h.WorkspaceId, "repo", h.Repo)
		supersededCancel(errSyncSuperseded)
	}
	lockStart := time.Now()
	if err := w.sync.LockContext(ctx); err != nil {
		syncLockWait = time.Since(lockStart)
		return nil, err
	}
	syncLockWait = time.Since(lockStart)
	defer w.sync.Unlock()
	e.mu.Lock()
	if w.ws().State == released || w.releasing {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", h.WorkspaceId)
	}
	if err := w.moving(); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	if err := e.checkSetupSizeLocked(h.WorkspaceId, h.SetupPlacement); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	w.syncing = true
	w.ws().LastActiveAt = e.nowMs()
	ws := clone(w.ws())
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		w.syncing = false
		e.mu.Unlock()
		e.stepSoon()
	}()
	switch ws.State {
	case preparing:
		return nil, &api.Error{Code: api.CodeConflict, Message: "workspace " + ws.Id + " is still preparing: " + ws.Reason, Retryable: true}
	case failedWS:
		return nil, api.Errorf(api.CodeWorkspaceFailed, "workspace %s failed: %s", ws.Id, ws.Reason)
	}
	if err := checkSyncedSteps(h.Repo, h.Steps); err != nil {
		return nil, err
	}
	r := repoOf(ws, h.Repo)
	if r == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "workspace %s of project %s has no repo %q", ws.Id, ws.Project, h.Repo).
			WithSuggestion("hotbed project ls shows each project's repos; hotbed repo add puts a repo in one")
	}
	if h.StepsOnly && (h.Tree == "" || h.Tree != r.Tree) {
		return nil, &api.Error{Code: api.CodeConflict, Message: fmt.Sprintf("workspace %s's checkout of %s is not at tree %s: it needs a full sync", ws.Id, r.Repo, short(h.Tree)), Retryable: true}
	}
	maxBytes := e.maxSyncBundleBytes()
	recvCtx, recvCancel := context.WithCancelCause(ctx)
	defer recvCancel(nil)
	tunnelAbort := tunnelStreamAbortOf(ctx)
	abReader, _ := bundle.(abortableReader)
	var recvGen uint64
	startSyncReceive := func() {
		e.mu.Lock()
		w.syncRecvGen++
		recvGen = w.syncRecvGen
		w.syncRecvRepo = h.Repo
		w.syncRecvCancel = func(cause error) {
			recvCancel(cause)
			if tunnelAbort != nil {
				tunnelAbort(cause)
			}
			if abReader != nil {
				abReader.Abort(cause)
			}
		}
		e.mu.Unlock()
	}
	clearSyncReceive := func() {
		e.mu.Lock()
		if recvGen != 0 && w.syncRecvGen == recvGen {
			w.syncRecvCancel = nil
			w.syncRecvRepo = ""
			recvGen = 0
		}
		e.mu.Unlock()
	}
	defer clearSyncReceive()
	supersededErr := func(err error) error {
		if errors.Is(context.Cause(recvCtx), errSyncSuperseded) || errors.Is(err, errSyncSuperseded) {
			return api.Errorf(api.CodeConflict, "sync of %s/%s superseded by a newer sync", ws.Id, h.Repo).
				WithSuggestion("if you intentionally ran parallel commands in the same session, pass --fork")
		}
		return err
	}
	if h.Tree != "" && h.Tree == r.Tree {
		startSyncReceive()
		receiveStart := time.Now()
		src := bundle
		if maxBytes < math.MaxInt64 {
			src = io.LimitReader(bundle, maxBytes+1)
		}
		n, err := io.Copy(io.Discard, src)
		clearSyncReceive()
		receiveDur = time.Since(receiveStart)
		total = n
		if err != nil {
			return nil, supersededErr(err)
		}
		if n > maxBytes {
			return nil, api.Errorf(api.CodeInvalidArgs, "sync bundle exceeds maximum size of %d bytes", maxBytes)
		}
		skipped = true
		res := &pb.SyncResponse{WorkspaceId: ws.Id, Head: r.Head, Tree: r.Tree, FilesChanged: r.FilesChanged, Skipped: true}
		e.mu.Lock()
		if w.ws().State != released && !w.releasing {
			w.ws().LastActiveAt = e.nowMs()
			res.SetupCommand, res.StepsWaiting = e.syncedStepsLocked(w, h)
		}
		e.mu.Unlock()
		return res, nil
	}
	// Reject a sync whose tree differs while a non-server, non-shell command
	// is running, held, paused, or mid-admit in the workspace, so git
	// checkout --force cannot pull files out from under an active or frozen
	// build or test (board 7919, board 9782).
	e.mu.Lock()
	if blockers := e.activeSyncBlockersLocked(ws.Id); len(blockers) > 0 {
		e.mu.Unlock()
		return nil, syncConflictError(ws.Id, ws.SessionId, blockers)
	}
	e.mu.Unlock()
	// Start booting a stopped VM in parallel with receiving the git bundle so
	// Firecracker startup overlaps with network transfer instead of adding 3-5s
	// serially after receiveBundle finishes. Skip if capture/snapshot is active
	// or if w.vm.TryRLock fails so bundle draining is never blocked.
	var prewarmDone chan struct{}
	if !e.isNativeHostWorkspace(ws.Id) && e.usesRuntime(ws.Id) {
		if prewarmer, ok := e.cfg.Runtime.(interface {
			PrewarmVM(context.Context, string) error
		}); ok {
			e.mu.Lock()
			canPrewarm := w.moving() == nil && w.captureDone == nil && !w.capturing && w.snapshotDone == nil && !w.releasing && w.ws().State != released
			e.mu.Unlock()
			if canPrewarm && w.vm.TryRLock() {
				prewarmCtx, prewarmCancel := context.WithCancel(ctx)
				prewarmDone = make(chan struct{})
				go func() {
					defer close(prewarmDone)
					defer w.vm.RUnlock()
					_ = prewarmer.PrewarmVM(prewarmCtx, ws.Id)
				}()
				defer func() {
					prewarmCancel()
					<-prewarmDone
				}()
			}
		}
	}
	// Drain the incoming bundle into temp files BEFORE waiting on any in-flight
	// background auto-capture (w.captureDone) so large bundles cannot overflow
	// the worker's tunnel receive queue while capture uploads to R2.
	// The stream holds each submodule's bundle, its size given, then the
	// repo's own to the end. Enforce the total byte cap across all bundles.
	startSyncReceive()
	receiveStart := time.Now()
	var subs []gitops.SubCheckout
	for _, sm := range h.Submodules {
		if sm.BundleBytes < 0 {
			clearSyncReceive()
			return nil, api.Errorf(api.CodeInvalidArgs, "submodule %s has negative bundle size %d", sm.Path, sm.BundleBytes)
		}
		if sm.BundleBytes > maxBytes-total {
			clearSyncReceive()
			return nil, api.Errorf(api.CodeInvalidArgs, "sync bundle exceeds maximum size of %d bytes", maxBytes)
		}
		f, n, err := e.receiveBundle(ws.Id, io.LimitReader(bundle, sm.BundleBytes), sm.BundleBytes)
		if f != "" {
			defer os.Remove(f)
		}
		if err == nil && n != sm.BundleBytes {
			err = fmt.Errorf("stream ended %d bytes into submodule %s's %d", n, sm.Path, sm.BundleBytes)
		}
		if err != nil {
			clearSyncReceive()
			receiveDur = time.Since(receiveStart)
			return nil, supersededErr(err)
		}
		total += n
		subs = append(subs, gitops.SubCheckout{Path: sm.Path, Commit: sm.Commit, Bundle: f})
	}
	f, n, err := e.receiveBundle(ws.Id, bundle, maxBytes-total)
	clearSyncReceive()
	receiveDur = time.Since(receiveStart)
	if f != "" {
		defer os.Remove(f)
	}
	if err != nil {
		return nil, supersededErr(err)
	}
	total += n
	if n > 0 {
		capStart := time.Now()
		for {
			e.mu.Lock()
			if w.ws().State == released || w.releasing {
				e.mu.Unlock()
				captureWait = time.Since(capStart)
				return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", h.WorkspaceId)
			}
			cd := w.captureDone
			if cd == nil {
				e.mu.Unlock()
				break
			}
			e.mu.Unlock()
			select {
			case <-cd:
			case <-ctx.Done():
				captureWait = time.Since(capStart)
				return nil, ctx.Err()
			}
		}
		captureWait = time.Since(capStart)
	}
	e.mu.Lock()
	isHost := e.isNativeHostWorkspace(h.WorkspaceId)
	if w.ws().State == released || w.releasing || (!isHost && w.rec.Volume == "") {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", h.WorkspaceId)
	}
	if w.ws().State == failedWS {
		reason := w.ws().Reason
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeWorkspaceFailed, "workspace %s failed: %s", h.WorkspaceId, reason)
	}
	var dir, volPath string
	if isHost {
		dir = filepath.Join(e.nativeHostWorkspaceDir(ws.Id), r.Repo)
	} else {
		dir = filepath.Join(e.workRoot(w.rec.Volume), r.Repo)
		volPath = e.volPath(w.rec.Volume)
	}
	aliasRepos := e.repoAliasesLocked(ws.Project, r.Repo)
	needsAliasRename := len(aliasRepos) > 0 && r.Head == ""
	var prevTree, prevReason string
	if n > 0 {
		// Re-check under e.mu before setting sync-in-progress and mutating disk,
		// closing the race where a command was admitted while the bundle streamed.
		if blockers := e.activeSyncBlockersLocked(ws.Id); len(blockers) > 0 {
			e.mu.Unlock()
			return nil, syncConflictError(ws.Id, ws.SessionId, blockers)
		}
		// A mutating sync changes the checkout before the next command runs:
		// clear any deferred speculative ephemeral auto-promote so we wait for
		// a command on the new checkout to pass before capturing.
		if w.captureEphemeral && !w.capturing {
			w.capturePending = false
			w.captureEphemeral = false
		}
		// Persist the apply intent and invalidate the cached tree BEFORE
		// gitops.Apply can mutate disk so a crash or restart mid-apply never
		// leaves a stale healthy tree behind (board 8890).
		cur := repoOf(w.ws(), r.Repo)
		prevTree = cur.Tree
		prevReason = w.ws().Reason
		cur.Tree = ""
		w.ws().Reason = syncInProgressReason(r.Repo)
		w.ws().LastActiveAt = e.nowMs()
		dirtyBefore := e.dirtyGen
		e.saveWorkspace(w, change{what: "syncing", detail: r.Repo})
		if e.dirtyGen != dirtyBefore {
			cur.Tree = prevTree
			w.ws().Reason = prevReason
			e.mu.Unlock()
			return nil, api.Errorf(api.CodeInternal, "persist sync intent for %s/%s failed", ws.Id, r.Repo)
		}
	}
	e.mu.Unlock()
	commit, changed := h.Commit, 0
	if n > 0 || needsAliasRename {
		applyStart := time.Now()
		var c int
		var err error
		if isHost {
			renameLocalRepoAlias(dir, aliasRepos)
			if n > 0 {
				c, err = e.applyNativeHost(ctx, dir, f, commit, r.BaseCommit, subs)
			}
		} else if e.usesRuntime(ws.Id) {
			if prewarmDone != nil {
				pwWait := time.Now()
				<-prewarmDone
				syncTimings.VMBoot += time.Since(pwWait)
			}
			c, err = e.applyViaRuntime(ctx, ws.Id, r.Repo, f, commit, r.BaseCommit, subs, &syncTimings)
		} else {
			renameLocalRepoAlias(dir, aliasRepos)
			if n > 0 {
				c, err = e.apply(ctx, volPath, dir, f, commit, r.BaseCommit, subs)
			}
		}
		applyDur = time.Since(applyStart)
		if err != nil {
			if errors.Is(err, vm.ErrCellBusy) || errors.Is(err, errNoWorkspaceCell) {
				e.mu.Lock()
				if w.ws().State != released {
					why := fmt.Sprintf("workspace %s's cladefs cell is wedged EBUSY; rerun to get a fresh workspace (%v)", ws.Id, err)
					if errors.Is(err, errNoWorkspaceCell) {
						why = fmt.Sprintf("this node lost the cladefs cell of workspace %s, so nothing can run in it again", ws.Id)
					}
					e.failWorkspaceLocked(w, why)
				}
				e.mu.Unlock()
				return nil, api.Errorf(api.CodeSyncRefused, "apply sync: %v", err).
					WithSuggestion(fmt.Sprintf("workspace %s has been retired; rerun your command to get a fresh workspace", ws.Id))
			}
			if errors.Is(err, vm.ErrGuestdBootTimeout) {
				e.mu.Lock()
				retired := false
				if w.ws().State != released {
					w.bootTimeouts++
					if w.bootTimeouts >= workspaceBootTimeoutRetireThreshold {
						e.failWorkspaceLocked(w, fmt.Sprintf("workspace %s failed to boot %d times in a row (hotbed-guestd timed out); rerun to get a fresh workspace (%v)", ws.Id, w.bootTimeouts, err))
						retired = true
					}
				}
				e.mu.Unlock()
				if retired {
					return nil, api.Errorf(api.CodeSyncRefused, "apply sync: %v", err).
						WithSuggestion(fmt.Sprintf("workspace %s has been retired after repeated boot timeouts; rerun your command to get a fresh workspace", ws.Id))
				}
			}
			var missingErr *gitops.MissingObjectsError
			if errors.As(err, &missingErr) && len(missingErr.OIDs) > 0 {
				e.restoreUnmutatedSync(w, r.Repo, prevTree, prevReason, err)
				if h.HydrateMissingObjects {
					return &pb.SyncResponse{
						WorkspaceId:    ws.Id,
						MissingObjects: missingErr.OIDs,
					}, nil
				}
				return nil, api.Errorf(api.CodeSyncRefused, "apply sync: %v", err)
			}
			var applyErr *gitops.ApplyError
			if errors.As(err, &applyErr) && applyErr.Mutated {
				e.recordFailedSync(w, r.Repo, prevReason, applyErr)
			} else if syncErrorMayHaveMutated(ctx, err) {
				// The RPC was canceled or its transport dropped mid-apply, so we
				// cannot prove disk stayed at prevTree; clear syncing reason so the
				// retry can proceed, but keep cur.Tree cleared so an equal-tree
				// sync is never falsely skipped.
				e.restoreUnmutatedSync(w, r.Repo, "", prevReason, err)
			} else {
				e.restoreUnmutatedSync(w, r.Repo, prevTree, prevReason, err)
			}
			return nil, api.Errorf(api.CodeSyncRefused, "apply sync: %v", err)
		}
		changed = c
	} else if len(subs) > 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "sync carries submodules but no bundle of the repo")
	} else {
		// An empty bundle carries nothing beyond the base.
		commit = r.BaseCommit
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if w.ws().State == released {
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", h.WorkspaceId)
	}
	cur := repoOf(w.ws(), r.Repo)
	cur.Head, cur.Tree, cur.FilesChanged, cur.SyncDir = commit, h.Tree, int32(changed), h.Dir
	if cur.BaseCommit == "" && commit != "" {
		cur.BaseCommit = commit
	}
	if h.HasAnchor && h.AnchorCommit != "" {
		cur.AnchorCommit = h.AnchorCommit
	} else if !h.HasAnchor && commit != "" && commit != cur.AnchorCommit {
		// Tree-only sync moved the checkout away from any inherited anchor
		// commit (e.g. a warm base captured from an earlier orphan "hotbed sync"
		// commit); drop the stale AnchorCommit so workspace capture records
		// the updated Head instead of re-publishing the old base SHA (#19823).
		cur.AnchorCommit = ""
	}
	if h.AnchorCommitTime > 0 {
		cur.BaseCommitTime = h.AnchorCommitTime
	}
	if n > 0 {
		w.bootTimeouts = 0
		w.ws().Reason = prevReason
	}
	if h.GetDirty() && !w.rec.PreserveCaptureCell {
		// Any sync carrying uncommitted edits taints the workspace against
		// automatic project-base capture/promotion for its lifetime (#20218).
		w.rec.NoCapture = true
		w.capturePending = false
		w.captureEphemeral = false
	}
	w.ws().LastActiveAt = e.nowMs()
	refreshWorkspaceCaptureMetaLocked(w)
	e.saveWorkspace(w, change{what: "synced", detail: fmt.Sprintf("%s: %d files changed", r.Repo, changed)})
	if changed > 0 {
		// What its running commands (a dev server) write from here on came
		// after this edit: output --since-sync.
		e.markSyncedLocked(w.ws().Id)
	}
	if n > 0 {
		e.stepSoon()
	}
	if w.releasing {
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", h.WorkspaceId)
	}
	res := &pb.SyncResponse{WorkspaceId: ws.Id, Head: commit, Tree: h.Tree, FilesChanged: int32(changed), BundleBytes: total}
	res.SetupCommand, res.StepsWaiting = e.syncedStepsLocked(w, h)
	return res, nil
}

// syncErrorMayHaveMutated reports whether a non-ApplyError failure from
// apply/applyViaRuntime could have left the guest checkout mutated (e.g. the
// RPC context was canceled or the vsock/HTTP transport dropped mid-apply).
func syncErrorMayHaveMutated(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch connect.CodeOf(err) {
	case connect.CodeCanceled, connect.CodeDeadlineExceeded, connect.CodeUnavailable:
		return true
	}
	return false
}

// restoreUnmutatedSync clears the persisted sync-in-progress marker and
// restores the previous cached tree when gitops.Apply failed before mutating
// the checkout on disk.
func (e *Engine) restoreUnmutatedSync(w *workspace, repo, prevTree, prevReason string, applyErr error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ws := w.ws()
	if ws.State == released || ws.State == failedWS {
		return
	}
	if cur := repoOf(ws, repo); cur != nil {
		cur.Tree = prevTree
	}
	ws.Reason = prevReason
	ws.LastActiveAt = e.nowMs()
	e.saveWorkspace(w, change{what: "sync refused", detail: fmt.Sprintf("%s: %v", repo, applyErr)})
	e.stepSoon()
}

// recordFailedSync updates workspace metadata after a gitops.Apply failure that
// mutated the checkout on disk. Even when rollback restored the previous
// checkout, keeping the cached tree cleared ensures the next sync for the old
// tree is never skipped. When rollback failed, the checkout is left
// inconsistent so the workspace is marked failed (blocking commands, shells,
// and further syncs until replaced).
// failWorkspaceLocked fails w for why, and the commands queued in it with
// it: the controller hands the session a new workspace in its place. Call
// with e.mu held.
func (e *Engine) failWorkspaceLocked(w *workspace, why string) {
	ws := w.ws()
	ws.State = failedWS
	ws.Reason = why
	ws.LastActiveAt = e.nowMs()
	e.saveWorkspace(w, change{what: "failed", detail: why})
	for _, c := range e.commands {
		if c.cmd().WorkspaceId == ws.Id && c.cmd().State == queued {
			e.end(c, failed, nil, api.WorkspaceFailedReason(why))
		}
	}
}

func (e *Engine) recordFailedSync(w *workspace, repo, prevReason string, applyErr *gitops.ApplyError) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ws := w.ws()
	if ws.State == released {
		return
	}
	if cur := repoOf(ws, repo); cur != nil {
		cur.Tree = ""
		if applyErr.Inconsistent() {
			cur.Head = ""
			cur.FilesChanged = 0
		}
	}
	ws.LastActiveAt = e.nowMs()
	if applyErr.Inconsistent() {
		e.failWorkspaceLocked(w, fmt.Sprintf("sync of %s failed and left checkout inconsistent: %v", repo, applyErr))
		return
	}
	ws.Reason = prevReason
	e.saveWorkspace(w, change{what: "sync rolled back", detail: fmt.Sprintf("%s: %v", repo, applyErr)})
	e.stepSoon()
}

// receiveBundle writes a bundle from r to a file in the bundles directory,
// readable by what applies it (bundleOwner), and returns its path (to remove, even on
// error) and size. If r yields more than limit bytes, it removes the temp
// file and returns an InvalidArgs error.
func (e *Engine) receiveBundle(workspace string, r io.Reader, limit int64) (string, int64, error) {
	if err := validateID(workspace); err != nil {
		return "", 0, err
	}
	f, err := os.CreateTemp(filepath.Join(e.cfg.Dir, "bundles"), workspace+"-*.bundle")
	if err != nil {
		return "", 0, err
	}
	src := r
	if limit < math.MaxInt64 {
		src = io.LimitReader(r, limit+1)
	}
	n, err := io.Copy(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return f.Name(), n, fmt.Errorf("receive bundle: %w", err)
	}
	if n > limit {
		_ = os.Remove(f.Name())
		return "", n, api.Errorf(api.CodeInvalidArgs, "sync bundle exceeds maximum size of %d bytes", e.maxSyncBundleBytes())
	}
	if uid, gid, ok := e.bundleOwner(); ok {
		if err := os.Chown(f.Name(), uid, gid); err != nil {
			return f.Name(), n, err
		}
	}
	return f.Name(), n, nil
}

// bundleOwner is who a sync's bundle must be owned by on disk for what
// applies it to read it (it is 0600): the rootfs's user, or false when the
// worker's own uid already owns it.
func (e *Engine) bundleOwner() (uid, gid int, ok bool) {
	return e.bundleOwnerAs(os.Geteuid())
}

// bundleOwnerAs is bundleOwner for a worker running as euid.
func (e *Engine) bundleOwnerAs(euid int) (uid, gid int, ok bool) {
	if euid != 0 || e.cfg.User == "" {
		return 0, 0, false
	}
	spec := e.cfg.BaseSpec.Normalized()
	return spec.UID, spec.GID, true
}

// openWorkRoot opens the volume's /work root anchored at the trusted volume
// path volPath via os.OpenRoot, verifying "work" is a real directory (not a
// symlink) before descending into it.
func openWorkRoot(volPath string) (workRoot *os.Root, workDir string, err error) {
	volRoot, err := os.OpenRoot(volPath)
	if err != nil {
		return nil, "", err
	}
	defer volRoot.Close()
	fi, err := volRoot.Lstat("work")
	if err != nil {
		return nil, "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, "", fmt.Errorf("work in %s is not a directory", volPath)
	}
	wRoot, err := volRoot.OpenRoot("work")
	if err != nil {
		return nil, "", err
	}
	dotFi, err := wRoot.Stat(".")
	if err != nil {
		wRoot.Close()
		return nil, "", err
	}
	if !os.SameFile(fi, dotFi) {
		wRoot.Close()
		return nil, "", fmt.Errorf("work in %s changed while opening", volPath)
	}
	return wRoot, filepath.Join(volPath, "work"), nil
}

// openRepoFromWorkRoot opens repo beneath an already-confined workRoot,
// verifying via Lstat + SameFile that repo is a real directory and not a symlink.
func openRepoFromWorkRoot(workRoot *os.Root, workDir, repo string) (*os.Root, string, error) {
	if repo == "" || repo == "." || repo == ".." || strings.ContainsAny(repo, `/\`) {
		return nil, "", fmt.Errorf("invalid repo name %q", repo)
	}
	fi, err := workRoot.Lstat(repo)
	if err != nil {
		return nil, "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, "", fmt.Errorf("repo %q is not a directory", repo)
	}
	repoRoot, err := workRoot.OpenRoot(repo)
	if err != nil {
		return nil, "", err
	}
	dotFi, err := repoRoot.Stat(".")
	if err != nil {
		repoRoot.Close()
		return nil, "", err
	}
	if !os.SameFile(fi, dotFi) {
		repoRoot.Close()
		return nil, "", fmt.Errorf("repo %q changed while opening", repo)
	}
	return repoRoot, filepath.Join(workDir, repo), nil
}

// openRepoRoot opens a repo checkout confined from the trusted volume root
// volPath through "work" and repo.
func openRepoRoot(volPath, repo string) (repoRoot *os.Root, repoDir string, err error) {
	workRoot, workDir, err := openWorkRoot(volPath)
	if err != nil {
		return nil, "", err
	}
	defer workRoot.Close()
	return openRepoFromWorkRoot(workRoot, workDir, repo)
}

// verifyCheckoutPath verifies that no component beneath volPath is a symlink
// and that dir still refers to the same directory opened as repoRoot before
// handing dir to a git subprocess.
func verifyCheckoutPath(volPath string, repoRoot *os.Root, dir string) error {
	rootFi, err := repoRoot.Stat(".")
	if err != nil {
		return err
	}
	workFi, err := os.Lstat(filepath.Join(volPath, "work"))
	if err != nil {
		return err
	}
	if workFi.Mode()&os.ModeSymlink != 0 || !workFi.IsDir() {
		return fmt.Errorf("workspace work directory is not a real directory")
	}
	dirFi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if dirFi.Mode()&os.ModeSymlink != 0 || !dirFi.IsDir() {
		return fmt.Errorf("checkout %q is not a real directory", dir)
	}
	if !os.SameFile(rootFi, dirFi) {
		return fmt.Errorf("checkout %q changed while opening", dir)
	}
	return nil
}

// Files lists every repo's tracked files, below /work (so each path starts
// with its repo), marked by how they differ from the workspace's base.
func (e *Engine) Files(ctx context.Context, id string) ([]*pb.FileEntry, error) {
	volPath, repos, err := e.checkouts(id)
	if err != nil {
		return nil, err
	}
	if e.usesRuntime(id) {
		return e.filesViaRuntime(ctx, id, repos)
	}
	isHost := e.isNativeHostWorkspace(id)
	var workRoot *os.Root
	var workDir string
	if isHost {
		workDir = e.nativeHostWorkspaceDir(id)
		workRoot, err = os.OpenRoot(workDir)
	} else {
		workRoot, workDir, err = openWorkRoot(volPath)
	}
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer workRoot.Close()
	var out []*pb.FileEntry
	for _, r := range repos {
		repoRoot, dir, err := openRepoFromWorkRoot(workRoot, workDir, r.Repo)
		if err != nil {
			return nil, fmt.Errorf("open repo %s: %w", r.Repo, err)
		}
		var files []*pb.FileEntry
		if isHost {
			if _, statErr := repoRoot.Stat(".git"); statErr == nil {
				files, err = gitops.ListRepoFiles(ctx, e.nativeHostGit(dir), repoRoot, r.BaseCommit)
			}
		} else {
			files, err = e.repoFiles(ctx, volPath, repoRoot, dir, r.BaseCommit)
		}
		repoRoot.Close()
		if err != nil {
			return nil, fmt.Errorf("list %s's files: %w", r.Repo, err)
		}
		out = append(out, &pb.FileEntry{Path: r.Repo, Kind: "dir"})
		for _, f := range files {
			f.Path = r.Repo + "/" + f.Path
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// repoFiles lists one checkout's tracked files, relative to it, marked by
// how they differ from base.
func (e *Engine) repoFiles(ctx context.Context, volPath string, repoRoot *os.Root, dir, base string) ([]*pb.FileEntry, error) {
	if err := verifyCheckoutPath(volPath, repoRoot, dir); err != nil {
		return nil, err
	}
	g, err := e.gitIn(volPath, dir)
	if err != nil {
		return nil, err
	}
	return gitops.ListRepoFiles(ctx, g, repoRoot, base)
}

const maxFileBytes = 1 << 20

// File reads one file of the workspace, by its path below /work, and the
// lines it changed against its base.
func (e *Engine) File(ctx context.Context, id, path string) (*pb.FileContent, error) {
	volPath, repos, err := e.checkouts(id)
	if err != nil {
		return nil, err
	}
	if e.usesRuntime(id) {
		return e.fileViaRuntime(ctx, id, path, repos)
	}
	r, rel, err := repoPath(path, repos)
	if err != nil {
		return nil, err
	}
	isHost := e.isNativeHostWorkspace(id)
	var repoRoot *os.Root
	var dir string
	if isHost {
		wsDir := e.nativeHostWorkspaceDir(id)
		workRoot, werr := os.OpenRoot(wsDir)
		if werr != nil {
			return nil, fmt.Errorf("open workspace root: %w", werr)
		}
		repoRoot, dir, err = openRepoFromWorkRoot(workRoot, wsDir, r.Repo)
		workRoot.Close()
	} else {
		repoRoot, dir, err = openRepoRoot(volPath, r.Repo)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, api.Errorf(api.CodeNotFound, "%s: %v", path, err)
		}
		return nil, api.Errorf(api.CodeInvalidArgs, "%s: %v", path, err)
	}
	defer repoRoot.Close()
	data, err := gitops.ReadRepoFile(repoRoot, rel, maxFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, api.Errorf(api.CodeNotFound, "%s: %v", path, err)
		}
		if errors.Is(err, gitops.ErrNotRegularFile) {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s is not a regular file", path)
		}
		return nil, api.Errorf(api.CodeInvalidArgs, "%s: %v", path, err)
	}
	var changed []int32
	if isHost {
		if _, statErr := repoRoot.Stat(".git"); statErr == nil {
			changed, err = gitops.FileChangedLines(ctx, e.nativeHostGit(dir), rel, r.BaseCommit, data)
			if err != nil {
				return nil, err
			}
		}
	} else {
		if err := verifyCheckoutPath(volPath, repoRoot, dir); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s: %v", path, err)
		}
		g, err := e.gitIn(volPath, dir)
		if err != nil {
			return nil, err
		}
		changed, err = gitops.FileChangedLines(ctx, g, rel, r.BaseCommit, data)
		if err != nil {
			return nil, err
		}
	}
	return &pb.FileContent{Path: path, Text: string(data), ChangedLines: changed}, nil
}

// downloadRawArchive streams an uncompressed tar archive of files and
// directories of the workspace, as filearchive.Sources names them, to send:
// from its VM's guest, or its volume, the root its commands see.
func (e *Engine) downloadRawArchive(ctx context.Context, id string, paths []string, send func(*pb.FileArchiveChunk) error) error {
	volPath, _, err := e.checkouts(id)
	if err != nil {
		return err
	}
	srcs, err := filearchive.Sources(paths)
	if err != nil {
		return err
	}
	if e.usesRuntime(id) {
		releaseVM, err := e.useVM(id)
		if err != nil {
			return err
		}
		defer releaseVM()
		e.touchWorkspaceActive(id)
		abs := make([]string, len(srcs))
		for i, s := range srcs {
			abs[i] = s.Path
		}
		return e.cfg.Runtime.DownloadFiles(ctx, id, abs, send)
	}
	if e.isNativeHostWorkspace(id) {
		root, err := os.OpenRoot(e.nativeHostWorkspaceDir(id))
		if err != nil {
			return fmt.Errorf("open host workspace %s: %w", id, err)
		}
		defer root.Close()
		for i := range srcs {
			rel, err := nativeHostRelPath(srcs[i].Path)
			if err != nil {
				return err
			}
			srcs[i].Path = rel
		}
		return filearchive.Stream(ctx, root, srcs, send)
	}
	root, err := os.OpenRoot(volPath)
	if err != nil {
		return fmt.Errorf("open workspace %s's volume: %w", id, err)
	}
	defer root.Close()
	for i := range srcs {
		srcs[i].Path = filearchive.RootRelative(srcs[i].Path)
	}
	return filearchive.Stream(ctx, root, srcs, send)
}

// resolveWorkspaceFilePath normalizes a file path in a workspace: relative
// paths resolve under /work, absolute paths are cleaned, and "/" is refused.
func resolveWorkspaceFilePath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", api.Errorf(api.CodeInvalidArgs, "file path is empty or invalid")
	}
	abs := raw
	if !path.IsAbs(abs) {
		abs = filearchive.WorkDir + "/" + abs
	}
	abs = path.Clean(abs)
	if abs == "/" {
		return "", api.Errorf(api.CodeInvalidArgs, "refusing to modify workspace filesystem root /")
	}
	return abs, nil
}

// liveWorkspaceForFileOp checks that workspace id exists and is ready for file
// reads/writes, returning its host volume path.
func (e *Engine) liveWorkspaceForFileOp(id string) (string, error) {
	if err := validateID(id); err != nil {
		return "", err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.workspaces[id]
	if !ok || w.ws().State == released || w.releasing {
		return "", api.Errorf(api.CodeNotFound, "no workspace %s on this node", id)
	}
	if w.snapshotting {
		return "", &api.Error{Code: api.CodeConflict, Message: "workspace " + id + " is being snapshotted", Retryable: true}
	}
	if err := w.cutOver(); err != nil {
		return "", err
	}
	switch w.ws().State {
	case preparing:
		return "", &api.Error{Code: api.CodeConflict, Message: "workspace " + id + " is still preparing: " + w.ws().Reason, Retryable: true}
	case failedWS:
		return "", api.Errorf(api.CodeWorkspaceFailed, "workspace %s failed: %s", id, w.ws().Reason)
	}
	e.recordUserActivityLocked(e.now())
	w.ws().LastActiveAt = e.nowMs()
	return e.volPath(w.rec.Volume), nil
}

// PutFile writes or appends raw bytes to a file inside a live workspace.
// For VM workspaces it writes inside the live guest via hotbed-guestd; for
// host-mounted workspaces it confines writes inside os.OpenRoot(volPath).
func (e *Engine) PutFile(ctx context.Context, req *pb.PutFileRequest) (*pb.PutFileResponse, error) {
	absPath, err := resolveWorkspaceFilePath(req.GetPath())
	if err != nil {
		return nil, err
	}
	if req.GetAppend() && req.Offset != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "cannot set both append and offset")
	}
	if req.Offset != nil && req.GetOffset() < 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "offset must be non-negative")
	}
	if req.GetRenameTo() != "" && req.Offset == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "rename_to requires offset")
	}
	var renameAbs string
	if req.GetRenameTo() != "" {
		renameAbs, err = resolveWorkspaceFilePath(req.GetRenameTo())
		if err != nil {
			return nil, err
		}
		if path.Dir(renameAbs) != path.Dir(absPath) {
			return nil, api.Errorf(api.CodeInvalidArgs, "rename_to %q must share directory with %q", renameAbs, absPath)
		}
	}
	volPath, err := e.liveWorkspaceForFileOp(req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if e.usesRuntime(req.GetWorkspaceId()) {
		return e.putFileViaRuntime(ctx, req.GetWorkspaceId(), absPath, renameAbs, req)
	}
	rootPath, rel := volPath, filearchive.RootRelative(absPath)
	var renameRel string
	if renameAbs != "" {
		renameRel = filearchive.RootRelative(renameAbs)
	}
	if e.isNativeHostWorkspace(req.GetWorkspaceId()) {
		rootPath = e.nativeHostWorkspaceDir(req.GetWorkspaceId())
		rel, err = nativeHostRelPath(absPath)
		if err != nil {
			return nil, err
		}
		if rel == "." {
			return nil, api.Errorf(api.CodeInvalidArgs, "refusing to modify workspace root %s", WorkPath)
		}
		if renameAbs != "" {
			renameRel, err = nativeHostRelPath(renameAbs)
			if err != nil {
				return nil, err
			}
			if renameRel == "." {
				return nil, api.Errorf(api.CodeInvalidArgs, "refusing to modify workspace root %s", WorkPath)
			}
		}
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, fmt.Errorf("open workspace %s's volume: %w", req.GetWorkspaceId(), err)
	}
	defer root.Close()
	mode := os.FileMode(req.GetMode() & 0o7777)
	if mode == 0 {
		mode = 0o644
	}
	parent := path.Dir(rel)
	if req.GetMkdirParents() && parent != "." && parent != "" {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "mkdir %s: %v", path.Dir(absPath), err)
		}
	}
	if req.Offset != nil {
		off := req.GetOffset()
		var finalSize int64
		if off == 0 {
			f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, api.Errorf(api.CodeNotFound, "%s: %v", absPath, err)
				}
				return nil, api.Errorf(api.CodeInvalidArgs, "open %s: %v", absPath, err)
			}
			_, werr := f.Write(req.GetData())
			cerr := f.Close()
			if werr != nil {
				return nil, fmt.Errorf("write %s: %w", absPath, werr)
			}
			if cerr != nil {
				return nil, fmt.Errorf("close %s: %w", absPath, cerr)
			}
			if err := root.Chmod(rel, mode); err != nil {
				return nil, fmt.Errorf("chmod %s: %w", absPath, err)
			}
			if e.cred != nil {
				_ = root.Chown(rel, int(e.cred.Uid), int(e.cred.Gid))
			}
			finalSize = int64(len(req.GetData()))
		} else {
			f, err := root.OpenFile(rel, os.O_WRONLY, 0)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, api.Errorf(api.CodeNotFound, "%s: %v", absPath, err)
				}
				return nil, api.Errorf(api.CodeInvalidArgs, "open %s: %v", absPath, err)
			}
			info, serr := f.Stat()
			if serr != nil {
				_ = f.Close()
				return nil, fmt.Errorf("stat %s: %w", absPath, serr)
			}
			if len(req.GetData()) == 0 && renameRel != "" {
				cerr := f.Close()
				if cerr != nil {
					return nil, fmt.Errorf("close %s: %w", absPath, cerr)
				}
				if info.Size() != off {
					return nil, api.Errorf(api.CodeConflict, "staged file %s has %d bytes, expected %d before commit", absPath, info.Size(), off)
				}
				finalSize = info.Size()
			} else {
				if info.Size() < off {
					_ = f.Close()
					return nil, api.Errorf(api.CodeConflict, "file %s has %d bytes, cannot write at offset %d", absPath, info.Size(), off)
				}
				_, werr := f.WriteAt(req.GetData(), off)
				wantSize := off + int64(len(req.GetData()))
				var terr error
				if werr == nil {
					terr = f.Truncate(wantSize)
				}
				cerr := f.Close()
				if werr != nil {
					return nil, fmt.Errorf("write %s: %w", absPath, werr)
				}
				if terr != nil {
					return nil, fmt.Errorf("truncate %s: %w", absPath, terr)
				}
				if cerr != nil {
					return nil, fmt.Errorf("close %s: %w", absPath, cerr)
				}
				finalSize = wantSize
			}
		}
		if renameRel != "" {
			if err := root.Chmod(rel, mode); err != nil {
				return nil, fmt.Errorf("chmod %s: %w", absPath, err)
			}
			if e.cred != nil {
				_ = root.Chown(rel, int(e.cred.Uid), int(e.cred.Gid))
			}
			if err := root.Rename(rel, renameRel); err != nil {
				return nil, api.Errorf(api.CodeInvalidArgs, "replace %s: %v", renameAbs, err)
			}
			return &pb.PutFileResponse{Path: renameAbs, SizeBytes: finalSize, SupportsStagedPut: true}, nil
		}
		return &pb.PutFileResponse{Path: absPath, SizeBytes: finalSize, SupportsStagedPut: true}, nil
	}
	if req.GetAppend() {
		f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_APPEND, mode)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, api.Errorf(api.CodeNotFound, "%s: %v", absPath, err)
			}
			return nil, api.Errorf(api.CodeInvalidArgs, "open %s: %v", absPath, err)
		}
		_, werr := f.Write(req.GetData())
		cerr := f.Close()
		if werr != nil {
			return nil, fmt.Errorf("write %s: %w", absPath, werr)
		}
		if cerr != nil {
			return nil, fmt.Errorf("close %s: %w", absPath, cerr)
		}
		if e.cred != nil {
			_ = root.Chown(rel, int(e.cred.Uid), int(e.cred.Gid))
		}
		info, err := root.Stat(rel)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", absPath, err)
		}
		return &pb.PutFileResponse{Path: absPath, SizeBytes: info.Size(), SupportsStagedPut: true}, nil
	}
	tmpName := ".hotbed-put-" + randomHex(8) + ".tmp"
	tmpRel := tmpName
	if parent != "." && parent != "" {
		tmpRel = parent + "/" + tmpName
	}
	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, api.Errorf(api.CodeNotFound, "%s: %v", absPath, err)
		}
		return nil, api.Errorf(api.CodeInvalidArgs, "create temp file for %s: %v", absPath, err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err := f.Write(req.GetData()); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write %s: %w", absPath, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close %s: %w", absPath, err)
	}
	if err := root.Chmod(tmpRel, mode); err != nil {
		return nil, fmt.Errorf("chmod %s: %w", absPath, err)
	}
	if e.cred != nil {
		_ = root.Chown(tmpRel, int(e.cred.Uid), int(e.cred.Gid))
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "replace %s: %v", absPath, err)
	}
	cleanupTmp = false
	return &pb.PutFileResponse{Path: absPath, SizeBytes: int64(len(req.GetData())), SupportsStagedPut: true}, nil
}

// DeleteFile removes a file or (when recursive is true) directory inside a
// live workspace.
func (e *Engine) DeleteFile(ctx context.Context, req *pb.DeleteFileRequest) (*pb.DeleteFileResponse, error) {
	absPath, err := resolveWorkspaceFilePath(req.GetPath())
	if err != nil {
		return nil, err
	}
	volPath, err := e.liveWorkspaceForFileOp(req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if e.usesRuntime(req.GetWorkspaceId()) {
		return e.deleteFileViaRuntime(ctx, req.GetWorkspaceId(), absPath, req.GetRecursive(), req.GetForce())
	}
	rootPath, rel := volPath, filearchive.RootRelative(absPath)
	if e.isNativeHostWorkspace(req.GetWorkspaceId()) {
		rootPath = e.nativeHostWorkspaceDir(req.GetWorkspaceId())
		rel, err = nativeHostRelPath(absPath)
		if err != nil {
			return nil, err
		}
		if rel == "." {
			return nil, api.Errorf(api.CodeInvalidArgs, "refusing to modify workspace root %s", WorkPath)
		}
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, fmt.Errorf("open workspace %s's volume: %w", req.GetWorkspaceId(), err)
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if req.GetForce() {
				return &pb.DeleteFileResponse{Path: absPath, Deleted: false}, nil
			}
			return nil, api.Errorf(api.CodeNotFound, "%s: %v", absPath, err)
		}
		return nil, api.Errorf(api.CodeInvalidArgs, "stat %s: %v", absPath, err)
	}
	if info.IsDir() && !req.GetRecursive() {
		return nil, api.Errorf(api.CodeInvalidArgs, "%s is a directory (pass recursive to delete)", absPath)
	}
	if req.GetRecursive() {
		if err := root.RemoveAll(rel); err != nil {
			return nil, fmt.Errorf("remove %s: %w", absPath, err)
		}
	} else {
		if err := root.Remove(rel); err != nil {
			if errors.Is(err, os.ErrNotExist) && req.GetForce() {
				return &pb.DeleteFileResponse{Path: absPath, Deleted: false}, nil
			}
			return nil, fmt.Errorf("remove %s: %w", absPath, err)
		}
	}
	return &pb.DeleteFileResponse{Path: absPath, Deleted: true}, nil
}

// repoPath splits path, below /work, into the repo of repos it is in and
// its path in that repo, cleaned so it never climbs out of it.
func repoPath(path string, repos []*pb.WorkspaceRepo) (*pb.WorkspaceRepo, string, error) {
	clean := strings.TrimPrefix(filepath.Clean("/"+path), "/")
	name, rel, _ := strings.Cut(clean, "/")
	for _, r := range repos {
		if r.Repo == name && rel != "" {
			return r, rel, nil
		}
	}
	return nil, "", api.Errorf(api.CodeInvalidArgs, "path %q is in none of the workspace's repos", path).
		WithSuggestion("paths start with the repo, such as hotbed/go.mod; hotbed workspace files lists them")
}

// checkouts is a live workspace's trusted volume path and its repos.
func (e *Engine) checkouts(id string) (string, []*pb.WorkspaceRepo, error) {
	if err := validateID(id); err != nil {
		return "", nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.workspaces[id]
	if !ok || w.ws().State == released || w.releasing {
		return "", nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", id)
	}
	return e.volPath(w.rec.Volume), clone(w.ws()).Repos, nil
}

// forgetReleased drops workspaces released a while ago, once their volume is
// gone: a record still naming one is how collection finds it. Call with e.mu
// held.
func (e *Engine) forgetReleased() {
	for id, w := range e.workspaces {
		if w.ws().State != released || w.rec.Volume != "" {
			continue
		}
		if time.Duration(e.nowMs()-w.ws().LastActiveAt)*time.Millisecond > keepReleased {
			delete(e.workspaces, id)
			e.vmWorkspaces.Delete(id)
			e.deleteWorkspace(w)
		}
	}
}

// destroyVolume deletes a workspace's volume. It reports false, with no
// error, when the kernel still holds the volume busy (a mount namespace that
// has not let go of it yet): the workspace keeps naming the volume, and
// collectWorkspaces tries again. A workspace that never got its fork has no
// volume, which counts as freed.
func (e *Engine) destroyVolume(ctx context.Context, vol string) (bool, error) {
	err := e.cfg.Store.Destroy(ctx, vol)
	switch {
	case err == nil, errors.Is(err, storage.ErrNotFound):
		return true, nil
	case errors.Is(err, storage.ErrBusy):
		return false, nil
	default:
		return false, err
	}
}

// collectWorkspaces deletes the volumes released workspaces still name:
// those the kernel held busy on release.
func (e *Engine) collectWorkspaces(ctx context.Context) {
	e.mu.Lock()
	vols := map[string]string{}
	for id, w := range e.workspaces {
		if w.ws().State == released && w.rec.Volume != "" {
			vols[id] = w.rec.Volume
		}
	}
	e.mu.Unlock()
	for id, vol := range vols {
		freed, err := e.destroyVolume(ctx, vol)
		if err != nil {
			slog.Error("delete released workspace volume", "workspace", id, "volume", vol, "err", err)
			continue
		}
		if !freed {
			slog.Warn("released workspace volume still busy", "workspace", id, "volume", vol)
			continue
		}
		e.mu.Lock()
		if w, ok := e.workspaces[id]; ok && w.rec.Volume == vol {
			w.rec.Volume = ""
			e.saveWorkspace(w, change{what: "volume freed"})
		}
		e.mu.Unlock()
	}
}

// renameLocalRepoAlias moves a pre-rename checkout (<parent>/<alias>) into dir
// when dir does not exist yet and <parent>/<alias>/.git is a directory.
func renameLocalRepoAlias(dir string, aliasRepos []string) {
	if len(aliasRepos) == 0 {
		return
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		return
	}
	parent := filepath.Dir(dir)
	targetBase := filepath.Base(dir)
	for _, alias := range aliasRepos {
		if alias == "" || alias == targetBase || validateID(alias) != nil {
			continue
		}
		aliasDir := filepath.Join(parent, alias)
		if st, err := os.Stat(filepath.Join(aliasDir, ".git")); err == nil && st.IsDir() {
			if err := os.Rename(aliasDir, dir); err == nil {
				return
			}
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
