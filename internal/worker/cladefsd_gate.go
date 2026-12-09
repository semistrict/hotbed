package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// cladefsdWindow is how long the node's cladefsd must fail before the node
// holds new work for it (issue 55): long enough that a cladefsd restart (its
// control API gone for about a minute while it drains and starts again) or a
// bucket's passing errors, each request retried until it is answered, hold
// nothing; short enough that a cladefsd that cannot reach its bucket stops
// taking work minutes after it starts failing, not an hour later, as ubu1's
// did on 2026-11-29.
const (
	cladefsdWindow               = 3 * time.Minute
	cladefsdForkHoldTTL          = 5 * time.Minute
	cladefsdForkTimeoutThreshold = 2
)

// cladefsdGate holds new work while the node's cladefsd cannot do its job:
// every workspace is a cell it forks, from parts in the bucket it reaches,
// so work started while it cannot waits in "preparing" until someone
// restarts it.
//
// It holds on either of two signs, each judged over cladefsdWindow from
// what cladefsd itself counts:
//
//   - Its bucket fails: requests to the bucket kept failing for the window
//     (failures counted at both its ends), most of the requests it made
//     since the first of them failed, and not a byte moved to or from the
//     bucket. cladefsd counts a request as it starts and a failure as it
//     ends unanswered, and counts no answers, so an answer is not counted
//     as such: but every answered GET downloads bytes and every answered PUT
//     uploads them, and fetching parts and uploading segments is the
//     bucket's whole job, so a bucket that answers moves bytes. Requests
//     still in flight count as made and not failed, so "most failed" rather
//     than "all", and measured from the run's start, where a long run's
//     stuck requests, each failing in turn and retried, bring the share to
//     nearly all. "Most failed" is what keeps a busy healthy bucket's
//     occasional throttled LIST from holding an idle node.
//   - It does not answer: its control API (GetCounters, which reads only
//     its memory) failed every sample for the window: its socket is gone
//     (issue 55's "dial unix /run/cladefsd/control.sock") or it hangs.
//
// The worker's own calls to cladefsd timing out (a take, fork or drop of a
// cell) are not a sign: they time out for what is wrong with one cell, too,
// and a retire loop retries the same cell every 15 seconds, so one stuck
// cell would hold a node whose cladefsd serves every other cell well (ubu1,
// at 13:50Z on 2026-11-29, timing out taking two retired base cells while
// it took new work fine).
//
// It releases by itself: the first sample in which bytes moved to or from
// the bucket, cladefsd answering again, or its counters starting over (a
// restarted cladefsd starts from nothing), or once no request has failed
// for the window, when nothing says the bucket fails any more: holding a
// node on no evidence would keep it idle, and idle, asking its bucket
// nothing, forever. If the bucket still fails, the work that comes asks it
// again, and the gate holds again a window later.
type cladefsdGate struct {
	holding bool
	// last is the previous answered sample's counters; have says there is
	// one.
	last bucketCounts
	have bool
	// failingSince is when requests started failing with nothing moved
	// since, zero when they are not; failingFrom is the counters just
	// before, lastFailure the latest sample whose failures rose.
	failingSince time.Time
	failingFrom  bucketCounts
	lastFailure  time.Time
	// unansweredSince is the first sample cladefsd did not answer, since it
	// last did, zero while it answers; unanswered is why it did not.
	unansweredSince time.Time
	unanswered      error
	// binaryStaleSince is when the installed cladefsd binary on disk was first
	// seen newer than the running cladefsd.service (e.g. after an interrupted
	// system upgrade); zero when the running daemon matches disk.
	binaryStaleSince  time.Time
	binaryStaleDetail string
	// wireMismatchSince is when a Firecracker VM first failed with a wire
	// version refusal (EPROTONOSUPPORT) from cladefsd; cleared when cladefsd
	// restarts, a system upgrade finishes, or a VM boots cleanly.
	wireMismatchSince  time.Time
	wireMismatchDetail string
	// forkTimeoutCount tracks consecutive new-workspace ForkVersion timeouts
	// within cladefsdForkHoldTTL. Reaching cladefsdForkTimeoutThreshold holds
	// admissions for cladefsdForkHoldTTL so placement steers new runs to
	// healthy nodes instead of piling onto a wedged cladefsd (#16930).
	forkTimeoutCount  int
	forkTimeoutLast   time.Time
	forkStalledSince  time.Time
	forkStalledUntil  time.Time
	forkStalledDetail string
}

// isForkTimeout reports whether err is a cladefsd ForkVersion timeout
// (DeadlineExceeded or gRPC Canceled: Timeout expired).
func isForkTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "DeadlineExceeded") || strings.Contains(msg, "Timeout expired")
}

// isWireVersionMismatch reports whether err is a cladefsd/Firecracker wire
// version refusal (EPROTONOSUPPORT), which will fail every new VM on this node
// until cladefsd and Firecracker are aligned by a system upgrade.
func isWireVersionMismatch(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "EPROTONOSUPPORT") || strings.Contains(msg, "refused this VM process's wire version")
}

func (g *cladefsdGate) recomputeHolding(now time.Time) bool {
	if !g.forkStalledUntil.IsZero() && !now.Before(g.forkStalledUntil) {
		g.forkTimeoutCount = 0
		g.forkTimeoutLast = time.Time{}
		g.forkStalledSince = time.Time{}
		g.forkStalledUntil = time.Time{}
		g.forkStalledDetail = ""
	}
	g.holding = !g.binaryStaleSince.IsZero() ||
		!g.wireMismatchSince.IsZero() ||
		(!g.forkStalledUntil.IsZero() && now.Before(g.forkStalledUntil)) ||
		g.bucketHolds() ||
		(!g.unansweredSince.IsZero() && now.Sub(g.unansweredSince) >= cladefsdWindow)
	return g.holding
}

// noteForkTimeout records a new-workspace ForkVersion timeout; once
// cladefsdForkTimeoutThreshold consecutive timeouts occur within
// cladefsdForkHoldTTL, the node holds new work for cladefsdForkHoldTTL.
func (g *cladefsdGate) noteForkTimeout(now time.Time, err error) bool {
	if !g.forkTimeoutLast.IsZero() && now.Sub(g.forkTimeoutLast) > cladefsdForkHoldTTL {
		g.forkTimeoutCount = 0
	}
	g.forkTimeoutCount++
	g.forkTimeoutLast = now
	if g.forkTimeoutCount >= cladefsdForkTimeoutThreshold {
		if g.forkStalledSince.IsZero() {
			g.forkStalledSince = now
		}
		g.forkStalledUntil = now.Add(cladefsdForkHoldTTL)
		if err != nil {
			g.forkStalledDetail = err.Error()
		}
	}
	return g.recomputeHolding(now)
}

// clearForkStalled clears any consecutive fork-timeout hold once a workspace
// forks cleanly or cladefsd restarts.
func (g *cladefsdGate) clearForkStalled(now time.Time) bool {
	g.forkTimeoutCount = 0
	g.forkTimeoutLast = time.Time{}
	g.forkStalledSince = time.Time{}
	g.forkStalledUntil = time.Time{}
	g.forkStalledDetail = ""
	return g.recomputeHolding(now)
}

// weighBinaryStale records whether cladefsd's on-disk binary is newer than the
// running cladefsd.service, holding new work immediately until it restarts.
func (g *cladefsdGate) weighBinaryStale(now time.Time, stale bool, detail string) bool {
	if stale {
		if g.binaryStaleSince.IsZero() {
			g.binaryStaleSince = now
		}
		g.binaryStaleDetail = detail
	} else {
		g.binaryStaleSince = time.Time{}
		g.binaryStaleDetail = ""
	}
	return g.recomputeHolding(now)
}

// noteWireMismatch holds new work immediately after cladefsd refuses a VM's
// Firecracker wire version so placement stops sending runs to a broken node.
func (g *cladefsdGate) noteWireMismatch(now time.Time, err error) bool {
	if g.wireMismatchSince.IsZero() {
		g.wireMismatchSince = now
	}
	if err != nil {
		g.wireMismatchDetail = err.Error()
	}
	return g.recomputeHolding(now)
}

// clearWireMismatch clears any wire-mismatch hold (e.g. after a system upgrade
// restarts cladefsd or a fresh VM boots cleanly).
func (g *cladefsdGate) clearWireMismatch(now time.Time) bool {
	g.wireMismatchSince = time.Time{}
	g.wireMismatchDetail = ""
	return g.recomputeHolding(now)
}

// bucketCounts is what cladefsd counts of its bucket, from its start.
type bucketCounts struct {
	requests, failures, moved uint64
}

func bucketCountsOf(s *pb.ObjectStoreStats) bucketCounts {
	return bucketCounts{
		requests: s.GetGetRequests() + s.GetPutRequests() + s.GetOtherRequests(),
		failures: s.GetFailedRequests(),
		moved:    s.GetDownloadedBytes() + s.GetUploadedBytes(),
	}
}

// weigh takes a sample of cladefsd, or err when it did not answer, and says
// whether the gate now holds new work.
func (g *cladefsdGate) weigh(now time.Time, s *pb.ObjectStoreStats, err error) bool {
	if err != nil {
		if g.unansweredSince.IsZero() {
			g.unansweredSince = now
		}
		g.unanswered = err
		return g.recomputeHolding(now)
	}
	g.unansweredSince, g.unanswered = time.Time{}, nil
	c := bucketCountsOf(s)
	prev, had := g.last, g.have
	g.last, g.have = c, true
	switch {
	case !had || c.requests < prev.requests || c.failures < prev.failures || c.moved < prev.moved:
		// A first sample, or a cladefsd started again: nothing to compare.
		g.failingSince = time.Time{}
		if had {
			// cladefsd restarted; any prior wire mismatch or fork stall may now be resolved.
			g.wireMismatchSince, g.wireMismatchDetail = time.Time{}, ""
			g.forkTimeoutCount = 0
			g.forkTimeoutLast = time.Time{}
			g.forkStalledSince = time.Time{}
			g.forkStalledUntil = time.Time{}
			g.forkStalledDetail = ""
		}
	case c.moved > prev.moved:
		// The bucket answered.
		g.failingSince = time.Time{}
	case c.failures > prev.failures:
		if g.failingSince.IsZero() {
			g.failingSince, g.failingFrom = now, prev
		}
		g.lastFailure = now
	case !g.failingSince.IsZero() && now.Sub(g.lastFailure) >= cladefsdWindow:
		// Nothing failed for the window: nothing says it fails any more.
		g.failingSince = time.Time{}
	}
	return g.recomputeHolding(now)
}

// bucketHolds says whether the bucket's failures, as last sampled, hold new
// work: failing for the window, most requests since failed. (weigh ends the
// run once nothing failed for the window.)
func (g *cladefsdGate) bucketHolds() bool {
	if g.failingSince.IsZero() {
		return false
	}
	made := g.last.requests - g.failingFrom.requests
	failed := g.last.failures - g.failingFrom.failures
	return g.lastFailure.Sub(g.failingSince) >= cladefsdWindow && 2*failed >= made
}

// sampled says whether the gate has weighed any sample of cladefsd.
func (g *cladefsdGate) sampled() bool {
	return g.have || !g.unansweredSince.IsZero() || !g.binaryStaleSince.IsZero() || !g.wireMismatchSince.IsZero() || !g.forkStalledSince.IsZero()
}

// failing is how long the sign that holds, or comes nearest to holding, has
// lasted.
func (g *cladefsdGate) failing(now time.Time) time.Duration {
	var d time.Duration
	if !g.unansweredSince.IsZero() {
		d = now.Sub(g.unansweredSince)
	}
	if !g.failingSince.IsZero() {
		d = max(d, now.Sub(g.failingSince))
	}
	if !g.binaryStaleSince.IsZero() {
		d = max(d, now.Sub(g.binaryStaleSince))
	}
	if !g.wireMismatchSince.IsZero() {
		d = max(d, now.Sub(g.wireMismatchSince))
	}
	if !g.forkStalledSince.IsZero() {
		d = max(d, now.Sub(g.forkStalledSince))
	}
	return d
}

// reason says why the gate holds, for the node's hold; "" when it does not.
func (g *cladefsdGate) reason(now time.Time) string {
	switch {
	case !g.holding:
		return ""
	case !g.wireMismatchSince.IsZero():
		return "cladefsd refused Firecracker's wire version (EPROTONOSUPPORT); run `hotbed system upgrade` to align cladefsd and Firecracker"
	case !g.binaryStaleSince.IsZero():
		return g.binaryStaleDetail
	case !g.forkStalledUntil.IsZero() && now.Before(g.forkStalledUntil):
		return fmt.Sprintf("cladefsd timed out %d consecutive workspace forks (%s); holding new work for %s until it recovers or restarts",
			g.forkTimeoutCount, g.forkStalledDetail, g.forkStalledUntil.Sub(now).Round(time.Second))
	case !g.unansweredSince.IsZero() && now.Sub(g.unansweredSince) >= cladefsdWindow:
		return fmt.Sprintf("cladefsd has not answered for %s (%v); new work starts again once it does", now.Sub(g.unansweredSince).Round(time.Second), g.unanswered)
	}
	return fmt.Sprintf("cladefsd's bucket requests have failed for %s (%d of %d failed, no data moved); new work starts again once the bucket answers",
		now.Sub(g.failingSince).Round(time.Second), g.last.failures-g.failingFrom.failures, g.last.requests-g.failingFrom.requests)
}

// signal is the gate as an admission signal.
func (g *cladefsdGate) signal(now time.Time, waiting int32) *pb.AdmissionSignal {
	detail := "answering, its bucket too"
	switch {
	case !g.wireMismatchSince.IsZero():
		detail = "refused Firecracker's wire version (EPROTONOSUPPORT); run hotbed system upgrade"
	case !g.binaryStaleSince.IsZero():
		detail = g.binaryStaleDetail
	case !g.forkStalledUntil.IsZero() && now.Before(g.forkStalledUntil):
		detail = fmt.Sprintf("timed out %d consecutive workspace forks (retrying in %s)", g.forkTimeoutCount, g.forkStalledUntil.Sub(now).Round(time.Second))
	case !g.unansweredSince.IsZero():
		detail = fmt.Sprintf("not answering since %s: %v", now.Sub(g.unansweredSince).Round(time.Second), g.unanswered)
	case !g.failingSince.IsZero():
		detail = fmt.Sprintf("bucket requests failing, no data moved: %d of %d failed in %s", g.last.failures-g.failingFrom.failures, g.last.requests-g.failingFrom.requests, now.Sub(g.failingSince).Round(time.Second))
	}
	return &pb.AdmissionSignal{
		Name: "cladefsd", Value: g.failing(now).Seconds(), Limit: cladefsdWindow.Seconds(), Unit: "s",
		Holding: g.holding, Waiting: waiting, Detail: detail,
	}
}
