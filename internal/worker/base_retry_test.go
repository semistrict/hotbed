package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
)

// baseRetryRig asks a node with no base of a project for one, built by
// build, on a clock a retry's wait moves on to the retry.
type baseRetryRig struct {
	h      heldBases
	budget *freshenBudget
	now    time.Time
	builds int
	waits  []time.Duration // each wait's retry, from the first ask
	whys   []string
	start  time.Time
}

func newBaseRetryRig() *baseRetryRig {
	start := time.Unix(1795320000, 0)
	return &baseRetryRig{budget: newFreshenBudget(nil, nil), now: start, start: start}
}

// ask asks for the base, waiting through its retries when wait says so;
// build fails each build whose number fail says.
func (r *baseRetryRig) ask(t *testing.T, wait bool, fail func(n int) *baseBuildError) (ensureBaseResult, error) {
	t.Helper()
	p := &pb.HostedProject{Name: "demo", Repos: []*pb.Repo{{Id: "app"}}, Steps: []*pb.Step{{Name: "build", Hash: "h1"}}}
	opts := ensureBaseOpts{Budget: r.budget, Now: func() time.Time { return r.now }}
	if wait {
		opts.OnRetryWait = func(why error, at time.Time) {
			r.waits = append(r.waits, at.Sub(r.start))
			r.whys = append(r.whys, why.Error())
			r.now = at
		}
	}
	return r.h.ensure(t.Context(), baseRequest{
		project: p, heads: map[string]string{"app": "c1"}, runtime: runtime.KindVM,
		baseKey: "key", recipe: "recipe-1", baseID: "demo-vm-recipe1",
		opts: opts,
		build: func(context.Context, basePlan) (builtBase, error) {
			r.builds++
			if be := fail(r.builds); be != nil {
				return builtBase{}, be
			}
			return builtBase{ref: cladefs.CellRef{Tenant: 1, Cell: 7, Version: 1}}, nil
		},
	})
}

func bootTimedOut(int) *baseBuildError {
	err := errors.New("could not start Firecracker VM: timed out waiting for hotbed-guestd: the guest's console has been silent for 30s\nconsole tail:\n...")
	return &baseBuildError{summary: "base demo-vm-recipe1 failed: " + err.Error(), err: err}
}

// A base whose build failed for no step's fault is built again after a
// backoff: a run waiting for it waits for that retry rather than fail with
// the first attempt's error (issue 39).
func TestRunWaitsThroughItsBaseRetries(t *testing.T) {
	t.Parallel()
	t.Run("the run whose build failed waits for the retry", func(t *testing.T) {
		r := newBaseRetryRig()
		res, err := r.ask(t, true, func(n int) *baseBuildError {
			if n == 1 {
				return bootTimedOut(n)
			}
			return nil
		})
		if err != nil || res.Base.BaseID != "demo-vm-recipe1" || r.builds != 2 {
			t.Fatalf("ensure = (%+v, %v) after %d builds, want the base after 2", res.Base, err, r.builds)
		}
		if len(r.waits) != 1 || r.waits[0] != 2*time.Minute || r.whys[0] != bootTimedOut(1).err.Error() {
			t.Fatalf("waits = %v (%q), want one of 2m for the boot's timeout", r.waits, r.whys)
		}
	})

	t.Run("a run arriving during the backoff waits for the retry too", func(t *testing.T) {
		r := newBaseRetryRig()
		fail := func(n int) *baseBuildError {
			if n == 1 {
				return bootTimedOut(n)
			}
			return nil
		}
		// What asks without waiting (a background freshen) fails at once.
		if _, err := r.ask(t, false, fail); err == nil || err.Error() != bootTimedOut(1).err.Error() {
			t.Fatalf("ensure without waiting = %v, want the boot's timeout", err)
		}
		r.now = r.now.Add(30 * time.Second)
		res, err := r.ask(t, true, fail)
		if err != nil || res.Base.BaseID != "demo-vm-recipe1" || r.builds != 2 {
			t.Fatalf("ensure during the backoff = (%+v, %v) after %d builds, want the base after 2", res.Base, err, r.builds)
		}
		if len(r.waits) != 1 || r.waits[0] != 2*time.Minute {
			t.Fatalf("waits = %v, want one until the retry, 2m after the failure", r.waits)
		}
	})

	t.Run("a step's failure is not waited through", func(t *testing.T) {
		r := newBaseRetryRig()
		_, err := r.ask(t, true, func(int) *baseBuildError {
			return &baseBuildError{summary: "base demo-vm-recipe1 failed at step build", stepFailed: true, err: errors.New("step build exited 1")}
		})
		if err == nil || err.Error() != "step build exited 1" || r.builds != 1 || len(r.waits) != 0 {
			t.Fatalf("ensure of a failing step = %v after %d builds and waits %v, want its failure at once", err, r.builds, r.waits)
		}
	})

	t.Run("the wait is bounded", func(t *testing.T) {
		r := newBaseRetryRig()
		_, err := r.ask(t, true, bootTimedOut)
		// Retries 2, 4 and 8 minutes apart fit in baseRetryWait (15m); the
		// next, 16 minutes on, does not.
		want := []time.Duration{2 * time.Minute, 6 * time.Minute, 14 * time.Minute}
		if err == nil || err.Error() != bootTimedOut(4).err.Error() || r.builds != 4 || len(r.waits) != 3 ||
			r.waits[0] != want[0] || r.waits[1] != want[1] || r.waits[2] != want[2] {
			t.Fatalf("ensure of a base that keeps failing = %v after %d builds, waits %v; want its failure after 4 builds, waits %v", err, r.builds, r.waits, want)
		}
	})
}
