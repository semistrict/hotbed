package vm

import (
	"context"
	"fmt"
	"log/slog"
)

// SetMemoryBudget limits configured guest RAM across all boot paths. The
// worker sets it on Darwin, where even a sync can boot a full-size guest
// before any command reaches admission (#16823). Zero disables the limit.
func (m *Manager) SetMemoryBudget(mib int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.budgetMiB = mib
	m.memoryChangedLocked()
}

func (m *Manager) HasMemoryBudget() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.budgetMiB > 0
}

func (m *Manager) HasMemoryWaiters() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.memoryWaiters > 0
}

func (m *Manager) memoryChangedLocked() {
	if m.memoryChanged != nil {
		close(m.memoryChanged)
		m.memoryChanged = nil
	}
}

// committedExceptLocked counts a guest once through admission, boot and
// shutdown. During a resize reserve the larger of the two sizes until stop.
func (m *Manager) committedExceptLocked(id string) int {
	sizes := make(map[string]int)
	for name, inst := range m.instances {
		_, sizes[name] = m.cfg.size(LaunchSpec{MemMiB: inst.MemMiB})
	}
	for name, size := range m.starting {
		sizes[name] = max(sizes[name], size)
	}
	for name, size := range m.reservedMiB {
		sizes[name] = max(sizes[name], size)
	}
	delete(sizes, id)
	used := 0
	for _, size := range sizes {
		used += size
	}
	return used
}

// TryReserveBoot keeps the worker's admission loop nonblocking: that same
// loop must be free to retire idle guests to make room. Hold through Start
// so a concurrent sync cannot take the last slot in between. wait says why it
// cannot boot now, and full whether that is for want of room, which a smaller
// guest could take meanwhile.
func (m *Manager) TryReserveBoot(id string, requested int) (release func(), wait string, full bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.budgetMiB <= 0 {
		return nil, "", false
	}
	_, want := m.cfg.size(LaunchSpec{MemMiB: requested})
	if want > m.budgetMiB {
		// Start reports an impossible request rather than queuing it forever.
		return nil, "", false
	}
	if used := m.committedExceptLocked(id); want > m.budgetMiB-used {
		return nil, fmt.Sprintf("waiting for VM RAM: needs %d MiB, other guests committed %d of %d MiB", want, used, m.budgetMiB), true
	}
	if m.reservedMiB == nil {
		m.reservedMiB = make(map[string]int)
	}
	if m.reservedMiB[id] != 0 {
		return nil, "waiting for VM RAM: another command is starting in this guest", false
	}
	m.reservedMiB[id] = want
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.reservedMiB, id)
		m.memoryChangedLocked()
	}, "", false
}

// waitForMemoryLocked may drop and reacquire m.mu. Check the ID and reserve
// starting[id] under that same lock after this returns. Instances remain
// charged through shutdown, including failed stops and adopted guests.
func (m *Manager) waitForMemoryLocked(ctx context.Context, id string, requested int) error {
	for m.budgetMiB > 0 {
		if m.instances[id] != nil || m.starting[id] > 0 || m.stopping[id] != nil {
			return nil // reuse or return the normal same-ID conflict
		}
		_, want := m.cfg.size(LaunchSpec{MemMiB: requested})
		if want > m.budgetMiB {
			return fmt.Errorf("vm %s needs %d MiB, host guest budget is %d MiB; reduce --vm-mem", id, want, m.budgetMiB)
		}
		used := m.committedExceptLocked(id)
		if want <= m.budgetMiB-used {
			return nil
		}
		if m.memoryChanged == nil {
			m.memoryChanged = make(chan struct{})
		}
		changed := m.memoryChanged
		m.memoryWaiters++
		limit := m.budgetMiB
		m.mu.Unlock()
		slog.Info("waiting for VM RAM before boot", "vm", id, "need_mib", want, "used_mib", used, "budget_mib", limit)
		select {
		case <-ctx.Done():
		case <-changed:
		}
		m.mu.Lock()
		m.memoryWaiters--
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("vm %s waiting for VM RAM (%d MiB of %d MiB committed): %w", id, used, limit, err)
		}
	}
	return nil
}
