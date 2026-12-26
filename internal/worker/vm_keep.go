package worker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/semistrict/hotbed/internal/kept"
	"github.com/semistrict/hotbed/internal/vm"
)

// giveKeep puts hotbed-keep into inst, a running VM whose hotbed-guestd,
// older than this worker, says it has none: VMs outlive upgrades, and moves
// between workers. inst's directory notes that it has it, for the next worker
// here too. A VM that cannot have it is asked no more; its commands run, only
// without hotbed-keep. Call with its boot lock held.
func (b *VMBackend) giveKeep(ctx context.Context, inst *vm.Instance) {
	if inst == nil {
		return
	}
	given := filepath.Join(inst.Dir, kept.Name)
	if _, err := os.Stat(given); err == nil {
		return
	}
	b.mu.Lock()
	tried := b.noKeep[inst.ID].Equal(inst.StartedAt) && !inst.StartedAt.IsZero()
	b.mu.Unlock()
	if tried {
		return
	}
	guestdBin := b.mgr.Config().GuestdBin
	bin, err := os.ReadFile(guestdBin)
	if err == nil {
		err = inst.Client.InstallKeep(ctx, bin)
	}
	if err == nil {
		err = os.WriteFile(given, nil, 0o644)
	}
	if err == nil {
		slog.Info("gave a VM from before "+kept.Name+" one", "workspace", inst.ID)
		return
	}
	if ctx.Err() != nil {
		return // the caller left; the next one goes on
	}
	slog.Warn("a run in this VM cannot use "+kept.Name, "workspace", inst.ID, "guestd", guestdBin, "err", err)
	b.mu.Lock()
	b.noKeep[inst.ID] = inst.StartedAt
	b.mu.Unlock()
}
