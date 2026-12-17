package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
)

// SQLite records admission after Start and its NORMAL WAL can lose recent
// commits on a host crash. Sync the launch intent separately before Start.
type hostBoot struct {
	ID         string
	Active     map[string]bool
	Quarantine string
}

func (e *Engine) bootPath() string { return filepath.Join(e.cfg.Dir, "host-boot.json") }

func (e *Engine) saveBootLocked() error {
	if err := writeJSONAtomic(e.bootPath(), e.boot); err != nil {
		return err
	}
	dir, err := os.Open(e.cfg.Dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (e *Engine) recordLaunch(ids ...string) error {
	if len(ids) == 0 || e.cfg.hostBootID == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, id := range ids {
		e.boot.Active[id] = true
	}
	if err := e.saveBootLocked(); err != nil {
		for _, id := range ids {
			delete(e.boot.Active, id)
		}
		return fmt.Errorf("record launch before starting %v: %w", ids, err)
	}
	return nil
}

func (e *Engine) forgetLaunchLocked(id string) {
	if !e.boot.Active[id] || e.boot.Quarantine != "" {
		return
	}
	delete(e.boot.Active, id)
	if err := e.saveBootLocked(); err != nil {
		slog.Error("clear host launch record", "command", id, "err", err)
	}
}

// Check before reattaching commands or resuming prepares. A boot change
// proves interruption, not its cause. To acknowledge a quarantine, stop
// the worker, investigate, then remove host-boot.json and restart. This
// never clears a controller drain.
func (e *Engine) checkHostBoot() error {
	if e.cfg.hostBootID == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	raw, err := os.ReadFile(e.bootPath())
	if err == nil {
		if err := json.Unmarshal(raw, &e.boot); err != nil {
			return err
		}
		if e.boot.ID == "" || e.boot.Active == nil {
			return errors.New("invalid host-boot.json")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else {
		e.boot.Active = make(map[string]bool)
	}
	if e.boot.Quarantine == "" {
		for id, c := range e.commands {
			if started(c.cmd().State) {
				e.boot.Active[id] = true
			} else if !api.Live(c.cmd().State) {
				delete(e.boot.Active, id)
			}
		}
		if e.boot.ID != "" && e.boot.ID != e.cfg.hostBootID && len(e.boot.Active) > 0 {
			ids := slices.Sorted(maps.Keys(e.boot.Active))
			e.boot.Quarantine = "host rebooted while running " + strings.Join(ids, ", ") + "; worker quarantined"
		}
	}
	e.boot.ID = e.cfg.hostBootID
	// Persist the hold before ending even the first command.
	if err := e.saveBootLocked(); err != nil {
		return err
	}
	why := e.boot.Quarantine
	if why == "" {
		return nil
	}
	e.note(feed(feedHold, why, ref("node", e.cfg.NodeID)))
	for _, c := range e.commands {
		cmd := c.cmd()
		if !api.Live(cmd.State) {
			continue
		}
		state := cancelled
		if e.boot.Active[cmd.Id] {
			if e.runsInGuest(c) {
				e.invalidateWorkspaceSyncLocked(cmd.WorkspaceId, why)
			}
			// A freshen interrupted by infrastructure should remain retryable.
			if cmd.Kind != "freshen" {
				state = failed
			}
		}
		e.end(c, state, nil, why)
	}
	if e.isDirty() {
		return errors.New("could not persist interrupted commands during host quarantine")
	}
	return nil
}
