package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
)

// Issue 49: a base's freshen stopped part way through no fault of its own,
// by the node, by hand, or by its caller going away, is not the step it was
// in failing. Its base is left stale and unbuilt, not failed, so nothing
// holds it against the project's steps. One that ran past its hard time
// limit, or whose step exited non-zero, failed at that step.
//
// The blind spot: tests only ever stubbed a failed freshen as a failed step,
// and a freshen's result counted any step it had begun and not finished as
// failed, however its command ended.
func TestAManagedFreshenStoppedPartWayLeavesItsBaseUnbuiltNotFailed(t *testing.T) {
	t.Parallel()
	const blocked = `echo "::hotbed:: step 1/1 guest-kernel"; exec sleep 300`
	for _, tc := range []struct {
		name   string
		script string
		// end ends the freshen, running, and waits for it.
		end         func(t *testing.T, e *Engine, now *time.Time, h *managedFreshenHandle) managedFreshenResult
		interrupted bool
	}{
		{"stopped by the node", blocked, func(t *testing.T, e *Engine, _ *time.Time, h *managedFreshenHandle) managedFreshenResult {
			if _, err := e.StopWith(t.Context(), h.CommandID(), Intervention{Comment: "idle", Host: "asahimbp", ByNode: true}); err != nil {
				t.Fatal(err)
			}
			return waitFreshen(t, e, h)
		}, true},
		{"stopped by hand", blocked, func(t *testing.T, e *Engine, _ *time.Time, h *managedFreshenHandle) managedFreshenResult {
			if _, err := e.Stop(t.Context(), h.CommandID(), "not now"); err != nil {
				t.Fatal(err)
			}
			return waitFreshen(t, e, h)
		}, true},
		{"its caller gone", blocked, func(t *testing.T, _ *Engine, _ *time.Time, h *managedFreshenHandle) managedFreshenResult {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			res, err := h.Wait(ctx)
			if err != context.Canceled {
				t.Fatalf("Wait with its caller gone = %v, want %v", err, context.Canceled)
			}
			return res
		}, true},
		{"past its hard time limit", blocked, func(t *testing.T, e *Engine, now *time.Time, h *managedFreshenHandle) managedFreshenResult {
			e.mu.Lock()
			e.commands[h.CommandID()].cmd().Limits.HardLimitSeconds = 60
			e.mu.Unlock()
			*now = now.Add(2 * time.Minute)
			e.limit(t.Context())
			return waitFreshen(t, e, h)
		}, false},
		{"its step failed", `echo "::hotbed:: step 1/1 guest-kernel"; exit 1`, func(t *testing.T, e *Engine, _ *time.Time, h *managedFreshenHandle) managedFreshenResult {
			return waitFreshen(t, e, h)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1795300000, 0)
			e := limited(t, &now)
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "work"), 0o755); err != nil {
				t.Fatal(err)
			}
			proj := &pb.HostedProject{
				Name:  "cladefs",
				Repos: []*pb.Repo{{Id: "cladefs", Url: "https://example.invalid/cladefs.git", Branch: "main"}},
				Steps: []*pb.Step{{Name: "guest-kernel", Hash: "h1", Script: "make"}},
			}
			const baseID = "cladefs-vm-0c681e46"
			h, err := e.startManagedFreshen(t.Context(), managedFreshenSpec{
				Project: proj, BaseID: baseID, Recipe: "r1", Arch: "amd64", Cold: true,
				StepsToRun: proj.Steps, Heads: map[string]string{"cladefs": "c1"}, Script: tc.script, RootDir: root,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = e.cfg.Units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+h.CommandID()) })
			e.admit(t.Context())
			if st := e.state(h.CommandID()); st != running {
				t.Fatalf("freshen is %v, want running", st)
			}
			if tc.interrupted || tc.name == "past its hard time limit" {
				stepUntil(t, e, "it begins step guest-kernel", func() bool {
					_, _, name, _ := e.commands[h.CommandID()].out.freshenStep()
					return name == "guest-kernel"
				})
			}

			res := tc.end(t, e, &now, h)
			summary := managedFreshenFailureSummary(baseID, h.CommandID(), res, res.Reason)
			h.Finish(false, res, cladefs.CellRef{}, res.Reason)
			e.mu.Lock()
			b := clone(e.bases[baseID])
			e.mu.Unlock()

			if tc.interrupted {
				if res.State != cancelled || !res.Interrupted || res.StepFailed {
					t.Fatalf("result = (%v, interrupted %v, step failed %v), want (cancelled, true, false)", res.State, res.Interrupted, res.StepFailed)
				}
				want := fmt.Sprintf("base %s was not built: stopped before it finished (%s); the next run freshens it again (its log is command %s)", baseID, res.Reason, h.CommandID())
				if summary != want {
					t.Fatalf("summary = %q, want %q", summary, want)
				}
				if b.State != stale || b.GetBuiltAt() != 0 || !unbuilt(b) || baseFailure(b) != want {
					t.Fatalf("base = (%v, built at %d, %q), want stale, unbuilt, %q", b.State, b.GetBuiltAt(), baseFailure(b), want)
				}
				return
			}
			if !res.StepFailed || res.Interrupted {
				t.Fatalf("result = (%v, interrupted %v, step failed %v), want a failed step", res.State, res.Interrupted, res.StepFailed)
			}
			want := fmt.Sprintf("base %s failed at step guest-kernel (its log is command %s)", baseID, h.CommandID())
			if summary != want {
				t.Fatalf("summary = %q, want %q", summary, want)
			}
			if b.State != broken || !unbuilt(b) {
				t.Fatalf("base is %v, want failed", b.State)
			}
			if tc.name == "its step failed" {
				if got := res.failureDetail(); got != "step guest-kernel exited 1" {
					t.Fatalf("failureDetail() = %q, want %q", got, "step guest-kernel exited 1")
				}
			} else if tc.name == "past its hard time limit" {
				if got := res.failureDetail(); !strings.HasPrefix(got, "step guest-kernel: ") {
					t.Fatalf("failureDetail() = %q, want prefix %q", got, "step guest-kernel: ")
				}
			}
		})
	}
}

// waitFreshen waits for the freshen h to end, stepping e so it sees its
// unit exit.
func waitFreshen(t *testing.T, e *Engine, h *managedFreshenHandle) managedFreshenResult {
	t.Helper()
	stepUntil(t, e, "the freshen ends", func() bool { return !api.Live(e.commands[h.CommandID()].cmd().State) })
	res, err := h.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// stepUntil steps e until cond, called with e.mu held, holds: what a real
// process does takes real time.
func stepUntil(t *testing.T, e *Engine, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		e.step(t.Context())
		e.mu.Lock()
		ok := cond()
		e.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Issue 49 through a base's whole build: a freshen interrupted is no
// failure, so the run waiting on a cold project's base is told to run again,
// and the next run builds the base at once rather than failing on the step
// the freshen was stopped in.
func TestAnInterruptedBaseBuildIsBuiltAgainByTheNextRun(t *testing.T) {
	t.Parallel()
	b, spec := stubbedVMBackend(t, &fakeRetireCladefsClient{nextCell: 1000, nextVersion: 10}, 900)
	now := time.Unix(1795600000, 0)
	opts := ensureBaseOpts{Budget: newFreshenBudget(nil, nil), Now: func() time.Time { return now }}
	proj := &pb.HostedProject{
		Name:  "cladefs",
		Repos: []*pb.Repo{{Id: "cladefs", Url: "https://example.invalid/cladefs.git", Branch: "main"}},
		Steps: []*pb.Step{{Name: "guest-kernel", Hash: "h1", Script: "make"}},
	}
	heads := map[string]string{"cladefs": "c1"}
	var runs []string // the bases it built
	runFreshen := func(_ context.Context, s managedFreshenSpec) (*managedFreshenHandle, error) {
		runs = append(runs, s.BaseID)
		if len(runs) == 1 {
			return &managedFreshenHandle{baseID: s.BaseID, cmdID: "f-1", stubResult: &managedFreshenResult{
				BaseID: s.BaseID, CommandID: "f-1", State: cancelled, Interrupted: true, Started: true, ActiveRunSeconds: 300,
				Reason: `stopped by the node vultr-ewr-f797: "idle"`,
				Steps:  []*pb.AppliedStep{{Name: "guest-kernel", Hash: "h1", Ran: true}},
			}}, nil
		}
		return &managedFreshenHandle{baseID: s.BaseID, cmdID: "f-2", stubResult: &managedFreshenResult{
			BaseID: s.BaseID, CommandID: "f-2", State: succeeded, Started: true, RepoHeads: s.Heads, ActiveRunSeconds: 300,
		}}, nil
	}

	_, err := b.ensureProjectBase(t.Context(), proj, heads, nil, spec, nil, nil, nil, runFreshen, opts)
	if len(runs) != 1 {
		t.Fatalf("freshens run = %d, want 1", len(runs))
	}
	want := fmt.Sprintf(`base %s was not built: stopped before it finished (stopped by the node vultr-ewr-f797: "idle"); the next run freshens it again (its log is command f-1)`, runs[0])
	if ae := api.FromConnect(err); ae.Code != api.CodeWorkspaceFailed || !ae.Retryable || ae.Message != want {
		t.Fatalf("interrupted build = %v (retryable %v), want retryable %s: %s", err, ae.Retryable, api.CodeWorkspaceFailed, want)
	}

	res, err := b.ensureProjectBase(t.Context(), proj, heads, nil, spec, nil, nil, nil, runFreshen, opts)
	if err != nil || len(runs) != 2 || res.Base == nil || res.Base.BaseID != runs[1] {
		t.Fatalf("next run = (%+v, %v) after %d freshens, want the base built by a second", res, err, len(runs))
	}
}

// Issue 49 on a node's own store, the same: a local base's freshen stopped
// part way leaves its base stale and unbuilt, failing the workspace waiting
// on it (whose run is told why) without holding the step against the next
// run; one stopped by its hard time limit failed at its step.
func TestALocalFreshenStoppedPartWayLeavesItsBaseUnbuiltNotFailed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		timedOut bool
	}{
		{"stopped by the node", false},
		{"past its hard time limit", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, _, now := parkEngine(t)
			b := &pb.Base{
				Id: "app-g2", Project: "app", Generation: 2, State: building, Command: "f-2", Recipe: "r2", Runtime: runtime.KindCladefs,
				Steps: []*pb.AppliedStep{{Name: "build", Hash: "h1", Ran: true}},
			}
			c := e.newCommand(&pb.CommandRecord{
				Command: &pb.Command{Id: "f-2", Kind: "freshen", State: cancelled, Reason: "stopped by the node asahimbp", Limits: &pb.CommandLimits{}},
				Project: "app", BaseId: b.Id,
			})
			c.out.add([]byte("::hotbed:: step 1/1 build"))
			c.timedOut = tc.timedOut
			e.mu.Lock()
			e.bases[b.Id] = b
			e.commands["f-2"] = c
			ws := e.workspaces["a"].ws()
			ws.State, ws.BaseId = preparing, b.Id
			e.mu.Unlock()

			e.freshened(t.Context(), c, false, 60, 0)

			e.mu.Lock()
			defer e.mu.Unlock()
			dec := e.freshenBudget.decide(*now, "app", runtime.KindCladefs, "r2", "", 0, "", false, true, false, false)
			if !tc.timedOut {
				want := "base app-g2 was not built: stopped before it finished (stopped by the node asahimbp); the next run freshens it again (its log is command f-2)"
				if b.State != stale || b.GetBuiltAt() != 0 || ws.State != failedWS || ws.Reason != want {
					t.Fatalf("base %v built at %d, workspace (%v, %q), want stale unbuilt, (failed, %q)", b.State, b.GetBuiltAt(), ws.State, ws.Reason, want)
				}
				if dec.action != freshenActionRunForeground || dec.err != nil {
					t.Fatalf("next freshen = %+v, want it run", dec)
				}
				return
			}
			want := "base app-g2 failed at step build (its log is command f-2)"
			if b.State != broken || ws.State != failedWS || ws.Reason != want {
				t.Fatalf("base %v, workspace (%v, %q), want failed, (failed, %q)", b.State, ws.State, ws.Reason, want)
			}
			if dec.action != freshenActionSkip || api.CodeOf(dec.err) != api.CodeWorkspaceFailed {
				t.Fatalf("next freshen = %+v, want it refused: its step failed", dec)
			}
		})
	}
}
