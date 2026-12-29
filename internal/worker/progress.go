package worker

import (
	"net/http"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// progressSaveMinInterval bounds how frequently rapid progress updates for one
// command commit to worker.db and push events to the controller. In-memory
// Command.Progress updates immediately; bursts coalesce into a trailing flush.
const progressSaveMinInterval = 500 * time.Millisecond

type engineProgressHandler struct {
	e *Engine
}

func (h engineProgressHandler) GetProgress(cmdID string) (*pb.CommandProgress, bool, error) {
	return h.e.GetCommandProgress(cmdID)
}

func (h engineProgressHandler) UpdateProgress(cmdID string, upd cmdprogress.Update) (*pb.CommandProgress, error) {
	return h.e.UpdateCommandProgress(cmdID, upd)
}

// GetCommandProgress returns the latest progress for cmdID.
func (e *Engine) GetCommandProgress(cmdID string) (*pb.CommandProgress, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.commands[cmdID]
	if !ok {
		return nil, false, nil
	}
	return clone(c.cmd().Progress), true, nil
}

// UpdateCommandProgress merges upd into cmdID's live progress, updating memory
// immediately and coalescing durable event pushes to the controller.
func (e *Engine) UpdateCommandProgress(cmdID string, upd cmdprogress.Update) (*pb.CommandProgress, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return nil, cmdprogress.ErrNotLive
	}
	c, ok := e.commands[cmdID]
	if !ok {
		return nil, cmdprogress.ErrNotFound
	}
	cmd := c.cmd()
	if !api.Live(cmd.State) {
		return nil, cmdprogress.ErrNotLive
	}
	now := e.now()
	next := cmdprogress.Apply(cmd.Progress, upd, now.UnixMilli())
	cmd.Progress = next

	e.saveProgressLocked(c)
	return clone(next), nil
}

// saveProgressLocked saves what c's own processes said of it over its
// endpoint, now or, when it saved some just before, soon. Call with e.mu held.
func (e *Engine) saveProgressLocked(c *command) {
	now := e.now()
	if c.lastProgressSave.IsZero() || now.Sub(c.lastProgressSave) >= progressSaveMinInterval {
		c.stopProgressTimerLocked()
		c.progressDirty = false
		c.lastProgressSave = now
		e.saveCommand(c, change{what: "progress"})
		return
	}
	c.progressDirty = true
	if c.progressFlushTimer == nil {
		delay := progressSaveMinInterval - now.Sub(c.lastProgressSave)
		if delay <= 0 {
			delay = time.Millisecond
		}
		id := c.cmd().Id
		c.progressFlushTimer = time.AfterFunc(delay, func() {
			e.flushCommandProgress(id)
		})
	}
}

func (e *Engine) flushCommandProgress(cmdID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closing {
		return
	}
	c, ok := e.commands[cmdID]
	if !ok {
		return
	}
	c.progressFlushTimer = nil
	if !c.progressDirty || !api.Live(c.cmd().State) {
		c.progressDirty = false
		return
	}
	c.progressDirty = false
	c.lastProgressSave = e.now()
	e.saveCommand(c, change{what: "progress"})
}

func (c *command) stopProgressTimerLocked() {
	if c.progressFlushTimer != nil {
		c.progressFlushTimer.Stop()
		c.progressFlushTimer = nil
	}
}

// progressURL returns the HOTBED_PROGRESS_URL value for c, or "" if unavailable.
// Call with e.mu held.
func (e *Engine) progressURL(c *command) string {
	if e.progress == nil || c.rec.ProgressToken == "" {
		return ""
	}
	if e.runsInGuest(c) {
		return e.progress.GuestURL(c.rec.ProgressToken)
	}
	return e.progress.HostURL(c.rec.ProgressToken)
}

// ProgressServer returns the worker's command progress HTTP server (used by tests).
func (e *Engine) ProgressServer() *cmdprogress.Server {
	return e.progress
}

// Read only the command envelope, never environment supplied by a workflow.
func ciCacheRepo(c *command) string {
	for _, kv := range c.rec.Env {
		if repo, ok := strings.CutPrefix(kv, "HOTBED_CI_CACHE_REPO="); ok {
			return repo
		}
	}
	return ""
}

func (e *Engine) registerProgress(c *command) {
	tok := c.rec.ProgressToken
	e.progress.Register(tok, c.cmd().Id)
	if repo := ciCacheRepo(c); repo != "" && e.ciCache != nil && api.Live(c.cmd().State) {
		c.cacheSession = e.ciCache.Handler(c.rec.Project, repo)
		e.progress.Mount(tok, "cache", e.guardTransfer(c.cacheSession))
	}
	e.registerKept(c)
	e.registerFalsimBridge(c)
}

// A guest command survives worker re-exec, but its in-flight Bazel HTTP
// transfers do not (#18492), nor would the answer to output hotbed-keep sent
// (which it would then send twice). Serialize admission with
// tryBeginRestart, and release the engine lock before doing any network or
// disk I/O.
func (e *Engine) guardTransfer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		if e.restarting || e.drainingTransfers {
			e.mu.Unlock()
			w.Header().Set("Retry-After", "1")
			http.Error(w, "worker restarting", http.StatusServiceUnavailable)
			return
		}
		e.transfers++
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			e.transfers--
			e.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
		// net/http may still have the tail of a small response buffered.
		_ = http.NewResponseController(w).Flush()
	})
}
