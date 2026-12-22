package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// fakeCladefsd is what a node's cladefsd counts of its bucket, as the
// engine samples it, or the error it does not answer with.
type fakeCladefsd struct {
	requests, failures, moved uint64
	err                       error
}

func (f *fakeCladefsd) sample(context.Context) (*pb.ObjectStoreStats, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pb.ObjectStoreStats{GetRequests: f.requests, FailedRequests: f.failures, DownloadedBytes: f.moved}, nil
}

// issue 55: ubu1's cladefsd could not reach its bucket for 50 minutes, every
// request failing and none answered, while the node kept taking work. A
// bucket failing for cladefsdWindow holds new work, says so, and releases
// it by itself once the bucket answers again.
func TestCladefsdBucketFailingHoldsNewWork(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	d := &fakeCladefsd{requests: 100, moved: 1 << 20}
	e.sampleObjectStore = d.sample
	e.Sample()

	// Every request fails, nothing moves: not yet a window of it, timed from
	// the first sample that saw a failure.
	for range 6 {
		now = now.Add(30 * time.Second)
		d.requests += 10
		d.failures += 10
		e.Sample()
	}
	if e.cladefsd.holding {
		t.Fatal("2m30s of failing bucket requests held new work, before the window")
	}
	now = now.Add(30 * time.Second)
	d.requests += 10
	d.failures += 10
	e.Sample()
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "c-bucket", WorkspaceId: "w", Args: []string{"sleep", "300"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.cfg.Units.Stop(context.WithoutCancel(t.Context()), "hotbed-c-bucket") })
	e.admit(t.Context())

	const why = "cladefsd's bucket requests have failed for 3m0s (70 of 70 failed, no data moved); new work starts again once the bucket answers"
	if c := e.commands["c-bucket"].cmd(); c.State != queued || c.Reason != "waiting: "+why {
		t.Fatalf("c-bucket while the bucket fails = %v: %q, want queued: %q", c.State, c.Reason, "waiting: "+why)
	}
	if got, want := feedOf(t, e, "hold"), []string{"hold new work: " + why}; !slices.Equal(got, want) {
		t.Errorf("hold events = %q, want %q", got, want)
	}
	a := e.Heartbeat("c").Admission
	sig := signal(a, "cladefsd")
	if !a.Holding || a.Reason != why || sig == nil || !sig.Holding || sig.Value != 180 || sig.Limit != 180 || sig.Unit != "s" || sig.Waiting != 1 {
		t.Fatalf("admission while the bucket fails = %+v (signal %+v)", a, sig)
	}
	// The command already running when it started holding keeps running.
	if s := e.state("c-1"); s != running {
		t.Errorf("c-1, running as the hold began, is %v", s)
	}

	// The bucket answers: bytes move, and work starts again at once.
	now = now.Add(5 * time.Second)
	d.requests += 3
	d.moved += 4096
	e.Sample()
	e.admit(t.Context())
	if s := e.state("c-bucket"); s != running {
		t.Fatalf("c-bucket once the bucket answers is %v, want running", s)
	}
	if got, want := feedOf(t, e, "unhold"), []string{"start new work again after holding it 5s (cladefsd)"}; !slices.Equal(got, want) {
		t.Errorf("unhold events = %q, want %q", got, want)
	}
	if a := e.Heartbeat("c").Admission; a.Holding || signal(a, "cladefsd").Holding || signal(a, "cladefsd").Value != 0 {
		t.Errorf("admission once the bucket answers = %+v", a)
	}
}

// A cladefsd whose control API does not answer for cladefsdWindow (its
// socket gone, or hung) holds new work; one that answers again releases it.
func TestCladefsdNotAnsweringHoldsNewWork(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	d := &fakeCladefsd{requests: 100, moved: 1 << 20}
	e.sampleObjectStore = d.sample
	e.Sample()

	d.err = errors.New(`dial unix /run/cladefsd/control.sock: connect: no such file or directory`)
	now = now.Add(5 * time.Second)
	e.Sample()
	now = now.Add(cladefsdWindow - time.Second)
	e.Sample()
	if e.cladefsd.holding {
		t.Fatal("cladefsd unanswered for less than the window holds new work")
	}
	now = now.Add(time.Second)
	e.Sample()
	const why = "cladefsd has not answered for 3m0s (dial unix /run/cladefsd/control.sock: connect: no such file or directory); new work starts again once it does"
	if a := e.Heartbeat("c").Admission; !a.Holding || a.Reason != why || !signal(a, "cladefsd").Holding {
		t.Fatalf("admission while cladefsd does not answer = %+v, want holding: %q", a, why)
	}

	// The next cladefsd answers, its counters starting over.
	d.err = nil
	d.requests, d.failures, d.moved = 1, 0, 0
	now = now.Add(5 * time.Second)
	e.Sample()
	if a := e.Heartbeat("c").Admission; a.Holding {
		t.Errorf("admission once cladefsd answers = %+v", a)
	}
}

// What must not hold: a cladefsd restart, a passing failure on an idle
// node, and a busy bucket's occasional failures; and what releases a hold
// besides the bucket answering: no failure for the window, and a cladefsd
// started again.
func TestCladefsdGate(t *testing.T) {
	t.Parallel()
	step := 30 * time.Second
	type sample struct {
		requests, failures, moved uint64 // added since the previous sample
		err                       bool
		restart                   bool // a cladefsd started again, its counters from nothing
	}
	failing := sample{requests: 10, failures: 10}
	quiet := sample{}
	for _, tc := range []struct {
		name    string
		samples []sample
		want    []bool // holding after each sample
		// cleared: nothing failing at the end, the signal at 0.
		cleared bool
	}{
		{
			name:    "a cladefsd restart: unanswered for a minute",
			samples: []sample{{err: true}, {err: true}, {err: true}, {requests: 1}},
			want:    []bool{false, false, false, false},
		},
		{
			name:    "one failure on an idle node, its retry answered by a request that moves nothing",
			samples: []sample{{requests: 2, failures: 1}, quiet, quiet, quiet, quiet, quiet, quiet, quiet},
			want:    []bool{false, false, false, false, false, false, false, false},
		},
		{
			name: "a busy bucket's occasional failures: most requests answered, though nothing moved",
			samples: []sample{
				{requests: 100, failures: 1}, {requests: 100, failures: 1}, {requests: 100, failures: 1}, {requests: 100, failures: 1},
				{requests: 100, failures: 1}, {requests: 100, failures: 1}, {requests: 100, failures: 1}, {requests: 100, failures: 1},
			},
			want: []bool{false, false, false, false, false, false, false, false},
		},
		{
			name: "stuck requests piling up count as made before they fail: held once most of them did",
			samples: []sample{
				{requests: 50, failures: 1}, {requests: 50, failures: 5}, {requests: 10, failures: 10}, {requests: 10, failures: 10},
				{requests: 10, failures: 10}, {requests: 10, failures: 10}, {requests: 10, failures: 20}, {requests: 10, failures: 70},
			},
			want: []bool{false, false, false, false, false, false, false, true},
		},
		{
			name:    "held, then no failure for the window: released",
			samples: []sample{failing, failing, failing, failing, failing, failing, failing, quiet, quiet, quiet, quiet, quiet, quiet},
			want:    []bool{false, false, false, false, false, false, true, true, true, true, true, true, false},
		},
		{
			name:    "a failure, the window quiet, then failures again: a new run, not held at once",
			samples: []sample{failing, quiet, quiet, quiet, quiet, quiet, quiet, failing, failing},
			want:    []bool{false, false, false, false, false, false, false, false, false},
		},
		{
			name:    "held, then failing without an answer from a cladefsd started again: released",
			samples: []sample{failing, failing, failing, failing, failing, failing, failing, {err: true}, {restart: true, requests: 1}},
			want:    []bool{false, false, false, false, false, false, true, true, false},
			cleared: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1795300000, 0)
			var g cladefsdGate
			c := &pb.ObjectStoreStats{GetRequests: 1000, DownloadedBytes: 1 << 30}
			g.weigh(now, c, nil)
			var got []bool
			for _, s := range tc.samples {
				now = now.Add(step)
				if s.err {
					got = append(got, g.weigh(now, nil, errors.New("Unavailable: the extent daemon drains, as it is about to exit")))
					continue
				}
				if s.restart {
					c = &pb.ObjectStoreStats{}
				}
				c = &pb.ObjectStoreStats{GetRequests: c.GetRequests + s.requests, FailedRequests: c.FailedRequests + s.failures, DownloadedBytes: c.DownloadedBytes + s.moved}
				got = append(got, g.weigh(now, c, nil))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("holding = %v, want %v", got, tc.want)
			}
			if v := g.signal(now, 0).Value; tc.cleared && v != 0 {
				t.Errorf("signal value at the end = %v, want 0", v)
			}
			if r := g.reason(now); g.holding != (r != "") || (g.holding && !strings.Contains(r, "cladefsd")) {
				t.Errorf("reason %q while holding=%v", r, g.holding)
			}
		})
	}
}

// board 15041 / 15042: an interrupted system upgrade replaced /usr/local/bin/cladefsd
// without restarting cladefsd.service, so ubu1 kept accepting placements and failing
// every VM with EPROTONOSUPPORT. Either a binary newer than cladefsd.service or a
// wire-version refusal holds the cladefsd admission signal immediately until cladefsd
// restarts.
func TestCladefsdStaleBinaryAndWireMismatchHoldNewWork(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	binPath := filepath.Join(t.TempDir(), "cladefsd")
	if err := os.WriteFile(binPath, []byte("cladefsd-v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	binTime := now.Add(-10 * time.Second)
	if err := os.Chtimes(binPath, binTime, binTime); err != nil {
		t.Fatal(err)
	}
	serviceStarted := binTime.Add(-time.Hour)

	e := limited(t, &now)
	e.cfg.SystemUpgradeOps = &SystemUpgradeOps{
		CladefsdBin: binPath,
		ServiceStartedAt: func(context.Context, string) (time.Time, error) {
			return serviceStarted, nil
		},
	}
	d := &fakeCladefsd{requests: 100, moved: 1 << 20}
	e.sampleObjectStore = d.sample

	// Binary on disk is newer than cladefsd.service -> immediate hold.
	e.Sample()
	a := e.Heartbeat("c").Admission
	sig := signal(a, "cladefsd")
	if !a.Holding || sig == nil || !sig.Holding || !strings.Contains(a.Reason, "newer than running") {
		t.Fatalf("admission with stale cladefsd binary = %+v (signal %+v), want immediate cladefsd hold", a, sig)
	}

	// Once cladefsd.service restarts after binTime -> unholds immediately.
	serviceStarted = binTime.Add(5 * time.Second)
	now = now.Add(5 * time.Second)
	e.Sample()
	if a := e.Heartbeat("c").Admission; a.Holding || signal(a, "cladefsd").Holding {
		t.Fatalf("admission after cladefsd restart = %+v, want unheld", a)
	}

	// A wire-version mismatch (EPROTONOSUPPORT) also holds immediately, even if
	// binary mtime wasn't newer (e.g. only Firecracker changed).
	now = now.Add(5 * time.Second)
	e.mu.Lock()
	e.cladefsd.noteWireMismatch(now, errors.New("the extent daemon refused this VM process's wire version 21: EPROTONOSUPPORT (errno 93)"))
	e.weighHold(now)
	e.mu.Unlock()
	a = e.Heartbeat("c").Admission
	sig = signal(a, "cladefsd")
	if !a.Holding || sig == nil || !sig.Holding || !strings.Contains(a.Reason, "EPROTONOSUPPORT") {
		t.Fatalf("admission after wire mismatch = %+v (signal %+v), want immediate cladefsd hold", a, sig)
	}

	// Restarting cladefsd (counters reset) clears the wire-mismatch hold.
	d.requests, d.failures, d.moved = 1, 0, 0
	now = now.Add(5 * time.Second)
	e.Sample()
	if a := e.Heartbeat("c").Admission; a.Holding || signal(a, "cladefsd").Holding {
		t.Fatalf("admission after cladefsd counters reset = %+v, want unheld", a)
	}
}

func TestCladefsdGateHoldsAfterConsecutiveForkTimeouts(t *testing.T) {
	t.Parallel()
	var g cladefsdGate
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

	// One fork timeout does not hold (avoids false positives on one-cell blips).
	if g.noteForkTimeout(now, context.DeadlineExceeded) {
		t.Fatal("single fork timeout held node, want unheld")
	}

	// Second consecutive fork timeout holds new work for cladefsdForkHoldTTL.
	now = now.Add(30 * time.Second)
	if !g.noteForkTimeout(now, errors.New("rpc error: code = Canceled desc = Timeout expired")) {
		t.Fatal("second consecutive fork timeout did not hold node")
	}
	if r := g.reason(now); !strings.Contains(r, "2 consecutive workspace forks") {
		t.Fatalf("reason = %q, want consecutive workspace forks message", r)
	}

	// Hold expires automatically after cladefsdForkHoldTTL so the node can be probed again.
	if g.recomputeHolding(now.Add(cladefsdForkHoldTTL)) {
		t.Fatal("fork stall hold did not expire after cladefsdForkHoldTTL")
	}

	// Successful fork immediately clears an active hold.
	g.noteForkTimeout(now, context.DeadlineExceeded)
	g.noteForkTimeout(now.Add(time.Second), context.DeadlineExceeded)
	if !g.holding {
		t.Fatal("expected hold after 2 consecutive fork timeouts")
	}
	if g.clearForkStalled(now.Add(2 * time.Second)) {
		t.Fatal("clearForkStalled left node held")
	}
}
