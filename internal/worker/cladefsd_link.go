package worker

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/daemonlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// cladefsdStartWait bounds how long an upgrade waits for a restarted
// cladefsd to answer. cladefsd recovers its cells before it serves its
// control socket: 32s on vm1 (2026-11-26). It only bounds what the upgrade
// reports: a daemon that answers later is still picked up, since every
// heartbeat follows its incarnation (cladefsdLink.sync).
const (
	cladefsdStartWait        = 2 * time.Minute
	decommissionRetryInitial = 30 * time.Second
	decommissionRetryMax     = 15 * time.Minute
)

type decommissionRetry struct {
	nextAttempt time.Time
	backoff     time.Duration
}

// cladefsdLink is a worker's view of the cladefsd it talks to: the daemon's
// incarnation, the peer mesh applied to it, and the retired hosts it has
// decommissioned. A daemon that restarts, in an upgrade or by systemd after
// it died, comes back with a new incarnation and none of that applied, so
// sync reads the incarnation on every heartbeat and starts afresh on a
// change. Its zero value is a link to a daemon of incarnation 0.
type cladefsdLink struct {
	mu                  sync.Mutex
	incarnation         uint64
	diskProbe           diskUsageProbe
	peers               []cladefs.PeerEndpoint // as last applied (SetScopedPeers), sorted
	decommissioned      map[uint64]bool
	decommissionBackoff map[uint64]decommissionRetry
	incarnationWarn     daemonlog.RepeatLimiter
	now                 func() time.Time
}

func (l *cladefsdLink) nowTime() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *cladefsdLink) Incarnation() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.incarnation
}

// Peers returns the peer addresses last applied to this incarnation, sorted.
func (l *cladefsdLink) Peers() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.peers) == 0 {
		return nil
	}
	out := make([]string, len(l.peers))
	for i, p := range l.peers {
		out[i] = p.Address
	}
	slices.Sort(out)
	return out
}

func (l *cladefsdLink) scopedPeers() []cladefs.PeerEndpoint {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.peers)
}

// restarted records the daemon's incarnation, forgetting what was applied
// to an earlier one.
func (l *cladefsdLink) restarted(incarnation uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if incarnation == l.incarnation {
		return
	}
	slog.Info("cladefsd restarted: applying the peer mesh to it again", "incarnation", incarnation, "was", l.incarnation)
	l.incarnation = incarnation
	l.diskProbe = diskUsageProbe{}
	l.peers = nil
	l.decommissioned = nil
	l.decommissionBackoff = nil
}

func normalizeScopedPeers(scoped []*pb.CladefsPeerEndpoint, legacy []string, fallbackSite string) []cladefs.PeerEndpoint {
	var out []cladefs.PeerEndpoint
	if len(scoped) > 0 {
		out = make([]cladefs.PeerEndpoint, 0, len(scoped))
		for _, p := range scoped {
			addr := strings.TrimSpace(p.GetAddress())
			if addr == "" {
				continue
			}
			out = append(out, cladefs.PeerEndpoint{
				Address: addr,
				Site:    strings.TrimSpace(p.GetSite()),
			})
		}
	} else if len(legacy) > 0 {
		site := strings.TrimSpace(fallbackSite)
		out = make([]cladefs.PeerEndpoint, 0, len(legacy))
		for _, raw := range legacy {
			addr := strings.TrimSpace(raw)
			if addr == "" {
				continue
			}
			out = append(out, cladefs.PeerEndpoint{
				Address: addr,
				Site:    site,
			})
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b cladefs.PeerEndpoint) int {
		if c := cmp.Compare(a.Site, b.Site); c != 0 {
			return c
		}
		return cmp.Compare(a.Address, b.Address)
	})
	return slices.Compact(out)
}

// sync follows the daemon's incarnation, applies the controller's topology-aware
// peer mesh via SetScopedPeers (only when this host has a local [peers].address
// listener; standalone zero-ingress nodes omit peerAddr and need no call), and
// decommissions the retired hosts not yet done.
func (l *cladefsdLink) sync(ctx context.Context, st *cladefs.Store, peerAddr, peerSite string, scopedPeers []*pb.CladefsPeerEndpoint, legacyPeers []string, decommission []uint64) {
	inc, err := st.Incarnation(ctx)
	if err != nil {
		l.mu.Lock()
		l.diskProbe = diskUsageProbe{}
		l.mu.Unlock()
		l.incarnationWarn.WarnAt(l.nowTime(), "read cladefsd incarnation", err)
		return
	}
	l.incarnationWarn.RecoverAt(l.nowTime(), "cladefsd incarnation recovered", "incarnation", inc)
	l.restarted(inc)
	l.probeDiskUsage(st, inc)
	if strings.TrimSpace(peerAddr) != "" {
		desired := normalizeScopedPeers(scopedPeers, legacyPeers, peerSite)
		if len(desired) > 0 && !slices.Equal(l.scopedPeers(), desired) {
			if err := st.SetScopedPeers(ctx, desired); err != nil {
				slog.Warn("cladefsd SetScopedPeers failed", "peers", desired, "err", err)
			} else {
				l.mu.Lock()
				l.peers = desired
				l.mu.Unlock()
				slog.Info("updated cladefsd scoped peer mesh", "site", peerSite, "peers", desired)
			}
		}
	}
	for _, inc := range decommission {
		now := l.nowTime()
		l.mu.Lock()
		retry := l.decommissionBackoff[inc]
		skip := inc == 0 || inc == l.incarnation || l.decommissioned[inc] || (!retry.nextAttempt.IsZero() && now.Before(retry.nextAttempt))
		l.mu.Unlock()
		if skip {
			continue
		}
		if err := st.DecommissionHost(ctx, inc); err != nil {
			l.mu.Lock()
			if l.decommissionBackoff == nil {
				l.decommissionBackoff = map[uint64]decommissionRetry{}
			}
			nextBackoff := retry.backoff * 2
			if nextBackoff <= 0 {
				nextBackoff = decommissionRetryInitial
			} else if nextBackoff > decommissionRetryMax {
				nextBackoff = decommissionRetryMax
			}
			l.decommissionBackoff[inc] = decommissionRetry{
				nextAttempt: l.nowTime().Add(nextBackoff),
				backoff:     nextBackoff,
			}
			l.mu.Unlock()
			slog.Warn("cladefsd DecommissionHost failed", "incarnation", inc, "retryIn", nextBackoff, "err", err)
			continue
		}
		slog.Info("decommissioned retired cladefs host", "incarnation", inc)
		l.mu.Lock()
		delete(l.decommissionBackoff, inc)
		if l.decommissioned == nil {
			l.decommissioned = map[uint64]bool{}
		}
		l.decommissioned[inc] = true
		l.mu.Unlock()
	}
}

// Only publish a result after another heartbeat confirms the same daemon.
// Dropping the buffered channel on disconnect also discards late results.
type diskUsageProbe struct {
	store     *cladefs.Store
	pending   <-chan codes.Code
	supported bool
	retryAt   time.Time
}

func (l *cladefsdLink) probeDiskUsage(st *cladefs.Store, inc uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if inc != l.incarnation {
		return
	}
	p := &l.diskProbe
	if p.store != st {
		*p = diskUsageProbe{store: st}
	} else if p.pending != nil {
		select {
		case code := <-p.pending:
			p.pending = nil
			p.supported = code == codes.OK || code == codes.NotFound
			if !p.supported && code != codes.Unimplemented {
				p.retryAt = l.nowTime().Add(30 * time.Second)
			}
			slog.Info("cladefsd GetCellDiskUsage probe", "incarnation", strconv.FormatUint(inc, 10), "supported", p.supported, "code", code.String())
		default:
		}
		return
	} else if p.retryAt.IsZero() || l.nowTime().Before(p.retryAt) {
		return
	}
	done := make(chan codes.Code, 1)
	p.pending = done
	p.retryAt = time.Time{}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done <- st.ProbeDiskUsage(ctx)
	}()
}
