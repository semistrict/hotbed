package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// tomorrowAt is tomorrow at hh:mm UTC. The tests' schedules are in UTC
// (CRON_TZ=UTC), so no daylight saving time moves their slots.
func tomorrowAt(hh, mm int) time.Time {
	y, m, d := time.Now().UTC().AddDate(0, 0, 1).Date()
	return time.Date(y, m, d, hh, mm, 0, 0, time.UTC)
}

const nightly = "CRON_TZ=UTC 0 2 * * *"

// waitFor is a shell command that waits until flag exists, then runs then.
func waitFor(flag, then string) string {
	return fmt.Sprintf(`while [ ! -e %q ]; do sleep 0.05; done; %s`, flag, then)
}

// schedule returns the scheduled command name as hotbed schedule show has it.
func (c *cluster) schedule(name string) *pb.ScheduledCommand {
	c.t.Helper()
	sc := &pb.ScheduledCommand{}
	c.ok(sc, "schedule", "show", name)
	return sc
}

// at moves the clock to t and has the worker send a heartbeat at once, so
// the controller, its clock jumped, still counts the worker online.
func (c *cluster) at(t time.Time) {
	c.t.Helper()
	c.clock.set(t)
	c.heartbeat()
}

// later moves the clock on by d, as at does.
func (c *cluster) later(d time.Duration) {
	c.t.Helper()
	c.at(c.clock.Now().Add(d))
}

// tick has the controller start what is due, as its loop does.
func (c *cluster) tick() {
	c.t.Helper()
	if err := c.server.TickSchedules(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
}

// session is the session id as the cockpit's snapshot has it.
func (c *cluster) session(id string) *pb.Session {
	c.t.Helper()
	snap, err := c.asWorker.GetSnapshot(c.t.Context(), &pb.GetSnapshotRequest{})
	if err != nil {
		c.t.Fatal(err)
	}
	for _, s := range snap.Sessions {
		if s.Id == id {
			return s
		}
	}
	c.t.Fatalf("no session %s in the snapshot", id)
	return nil
}

// A scheduled command runs at its slot in a session of its own, in a fresh
// workspace, with its env; a run that succeeds ends its session.
func TestScheduledCommandRunsInItsOwnSession(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.at(tomorrowAt(1, 59))

	sc := &pb.ScheduledCommand{}
	c.ok(sc, "schedule", "add", "nightly", "-r", "app", "--cron", nightly, "--env", "WHO=nightly", "--",
		"sh", "-c", `echo "$WHO at $(cat target/src/keep.txt)"`)
	slot := tomorrowAt(2, 0)
	if sc.Name != "nightly" || sc.Cron != nightly || sc.Repo != "app" || sc.GetNextAt() != slot.UnixMilli() ||
		strings.Join(sc.Command.Args, " ") != `sh -c echo "$WHO at $(cat target/src/keep.txt)"` || strings.Join(sc.Command.Env, " ") != "WHO=nightly" {
		t.Fatalf("schedule add = %v", sc)
	}

	// Nothing is due before the slot.
	c.tick()
	if runs := c.schedule("nightly").Runs; len(runs) != 0 {
		t.Fatalf("runs before the slot: %v", runs)
	}

	c.at(slot.Add(10 * time.Second))
	c.tick()
	run := c.schedule("nightly").Runs[0]
	wantSession := "nightly-" + slot.Format("20060102-1504")
	if run.SessionId != wantSession || run.GetSlotAt() != slot.UnixMilli() {
		t.Fatalf("run = %v, want one in session %s", run, wantSession)
	}
	if s := c.session(wantSession); s.Schedule != "nightly" || s.Agent != "schedule:nightly" {
		t.Errorf("the run's session = %v", s)
	}

	// The worker's event of its end settles the run, without a tick.
	c.eventually("the run to succeed", func() bool {
		return c.schedule("nightly").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
	})
	sc = c.schedule("nightly")
	run = sc.Runs[0]
	// The tick reserves the session and slot. The asynchronous launch fills in both IDs.
	if run.CommandId == "" || run.WorkspaceId == "" || run.GetExitCode() != 0 || run.EndedAt == nil || len(sc.Runs) != 1 {
		t.Errorf("settled run = %v", run)
	}
	if sc.GetNextAt() != slot.AddDate(0, 0, 1).UnixMilli() {
		t.Errorf("next run at %v, want a day after the slot", time.UnixMilli(sc.GetNextAt()))
	}
	// Its session ends after the run is settled: ending it releases the
	// workspace on its worker, which no transaction with the run can hold.
	c.eventually("the succeeded run's session to end", func() bool {
		return c.session(wantSession).EndedAt != nil
	})
	if s := c.session(wantSession); s.EndReason != "its scheduled run succeeded" {
		t.Errorf("the succeeded run's session = %v", s)
	}
	_, out, _ := c.hotbed("logs", "-s", wantSession, run.CommandId)
	if out != "nightly at keep\n" {
		t.Errorf("the run's output = %q", out)
	}

	ls := &pb.ListSchedulesResponse{}
	c.ok(ls, "schedule", "ls")
	if len(ls.Schedules) != 1 || ls.Schedules[0].Name != "nightly" || len(ls.Schedules[0].Runs) != 1 {
		t.Errorf("schedule ls = %v", ls)
	}
}

// A run is never ended by the idle reaper while its command runs. One that
// fails keeps its session for the idle hour, for an agent to look inside.
func TestFailedScheduledRunLingers(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	flag := filepath.Join(t.TempDir(), "go")
	c.ok(nil, "schedule", "add", "flaky", "-r", "app", "--cron", nightly, "--", "sh", "-c", waitFor(flag, "exit 3"))
	run := &pb.ScheduledRun{}
	c.ok(run, "schedule", "run", "flaky")
	if run.Outcome != pb.RunOutcome_RUN_OUTCOME_RUNNING || run.SlotAt != nil || run.SessionId == "" {
		t.Fatalf("schedule run = %v", run)
	}
	if _, e := c.fails("schedule", "run", "flaky"); e.Code != api.CodeConflict {
		t.Errorf("a second run while one is in progress: %+v", e)
	}
	c.admitted(run.SessionId)

	c.later(3 * time.Hour)
	if err := c.server.ReapIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := c.session(run.SessionId); s.EndedAt != nil || !s.ScheduleRunning {
		t.Fatalf("the reaper ended a run in progress, or it does not say it runs: %v", s)
	}

	write(t, flag, "")
	c.eventually("the run to fail", func() bool {
		return c.schedule("flaky").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_FAILED
	})
	if got := c.schedule("flaky").Runs[0]; got.GetExitCode() != 3 || got.Reason != "exited 3" {
		t.Errorf("failed run = %v", got)
	}
	c.later(59 * time.Minute)
	if err := c.server.ReapIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := c.session(run.SessionId); s.EndedAt != nil || s.ScheduleRunning {
		t.Fatalf("a failed run's session ended before its idle hour, or says it runs: %v", s)
	}
	c.later(2 * time.Minute)
	if err := c.server.ReapIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := c.session(run.SessionId); s.EndedAt == nil || !strings.Contains(s.EndReason, "abandoned") {
		t.Errorf("a failed run's session after its idle hour: %v", s)
	}
}

// Runs never overlap: a slot that comes while the previous run is still in
// progress is skipped. A slot that passed while the controller was down is
// missed, not run late.
func TestScheduledRunsAreSkippedOrMissed(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	flag := filepath.Join(t.TempDir(), "go")
	first := tomorrowAt(2, 0)
	c.at(first.Add(-time.Minute))
	c.ok(nil, "schedule", "add", "hourly", "-r", "app", "--cron", "CRON_TZ=UTC 0 * * * *", "--", "sh", "-c", waitFor(flag, "true"))

	c.at(first.Add(5 * time.Second))
	c.tick()
	// tickSchedules launches the workspace and command asynchronously via waitUntil;
	// wait for the command to start before jumping the fake clock forward an hour
	// (otherwise finishStart's runCommand can observe the node offline between
	// clock.set and heartbeat).
	c.eventually("first scheduled run to start", func() bool {
		runs := c.schedule("hourly").Runs
		return len(runs) == 1 && runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_RUNNING && runs[0].CommandId != ""
	})
	c.at(first.Add(time.Hour + 5*time.Second))
	c.tick()
	runs := c.schedule("hourly").Runs
	if len(runs) != 2 || runs[0].Outcome != pb.RunOutcome_RUN_OUTCOME_SKIPPED || runs[0].GetSlotAt() != first.Add(time.Hour).UnixMilli() ||
		runs[0].Reason != "the run due at "+first.Format("15:04")+" ("+runs[1].SessionId+") was still in progress" ||
		runs[1].Outcome != pb.RunOutcome_RUN_OUTCOME_RUNNING {
		t.Fatalf("runs after a slot during a run: %v", runs)
	}

	write(t, flag, "")
	c.eventually("the run to succeed", func() bool {
		return c.schedule("hourly").Runs[1].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
	})

	// The controller is down from 03:01 to 05:30: the 04:00 and 05:00 slots
	// pass unseen.
	c.at(first.Add(3*time.Hour + 30*time.Minute))
	c.restart()
	c.tick()
	sc := c.schedule("hourly")
	if len(sc.Runs) != 3 || sc.Runs[0].Outcome != pb.RunOutcome_RUN_OUTCOME_MISSED || sc.Runs[0].GetSlotAt() != first.Add(3*time.Hour).UnixMilli() ||
		sc.Runs[0].Reason != "the controller was down: missed 2 slots since "+first.Add(2*time.Hour).Format("15:04") || sc.Runs[0].SessionId != "" {
		t.Fatalf("runs after the controller was down: %v", sc.Runs)
	}
	if sc.GetNextAt() != first.Add(4*time.Hour).UnixMilli() {
		t.Errorf("next run at %v, want 06:00", time.UnixMilli(sc.GetNextAt()))
	}

	// A slot seen a little late, as across a restart, still runs.
	c.at(first.Add(4*time.Hour + 3*time.Minute))
	c.tick()
	c.eventually("the late slot's run to succeed", func() bool {
		return c.schedule("hourly").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
	})
	if run := c.schedule("hourly").Runs[0]; run.GetSlotAt() != first.Add(4*time.Hour).UnixMilli() {
		t.Errorf("the late slot's run = %v", run)
	}
}

// A controller restarted while a run is in progress settles it from what is
// in its database.
func TestScheduledRunSurvivesRestart(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	flag := filepath.Join(t.TempDir(), "go")
	c.ok(nil, "schedule", "add", "soak", "-r", "app", "--cron", nightly, "--", "sh", "-c", waitFor(flag, "true"))
	run := &pb.ScheduledRun{}
	c.ok(run, "schedule", "run", "soak")
	c.admitted(run.SessionId)

	c.restart()
	if sc := c.schedule("soak"); sc.Cron != nightly || len(sc.Runs) != 1 || sc.Runs[0].Outcome != pb.RunOutcome_RUN_OUTCOME_RUNNING {
		t.Fatalf("after a restart: %v", sc)
	}
	write(t, flag, "")
	c.eventually("the run to succeed", func() bool {
		return c.schedule("soak").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
	})
}

// A run that cannot start says why, and leaves no session behind.
func TestScheduledRunThatCannotStart(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "schedule", "add", "pinned", "-r", "app", "--cron", nightly, "--arch", "amd64", "--", "true")
	run := &pb.ScheduledRun{}
	c.ok(run, "schedule", "run", "pinned")
	if run.SessionId == "" {
		t.Fatalf("schedule run returned no session: %v", run)
	}
	c.eventually("run to settle as not started", func() bool {
		runs := c.schedule("pinned").Runs
		return len(runs) > 0 && runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_NOT_STARTED
	})
	got := c.schedule("pinned").Runs[0]
	if got.Outcome != pb.RunOutcome_RUN_OUTCOME_NOT_STARTED || got.Reason != "no node can take the run: asahimbp is arm64, not amd64 (--arch)" || got.EndedAt == nil {
		t.Fatalf("run on an arch that is not there = %v", got)
	}
	if s := c.session(run.SessionId); s.EndedAt == nil || s.EndReason != "its scheduled run could not start" {
		t.Errorf("the run's session = %v", s)
	}
}

// A command every run would refuse is refused when it is scheduled, and
// leaves no schedule, nor changes the one it would have replaced.
func TestScheduleRefusesWhatItsRunsWould(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	add := func(name, description string) []string {
		return []string{"schedule", "add", name, "-r", "app", "--cron", nightly, "-d", description, "--", "true"}
	}
	c.ok(nil, add("kept", strings.Repeat("x", 120))...)
	for _, tt := range []struct{ description, want string }{
		{strings.Repeat("x", 121), "--description is 121 characters (max 120): keep it short"},
		{"two\nlines", "--description must be a single line"},
		{"!!!", "has no letters or digits"},
	} {
		for _, name := range []string{"new", "kept"} {
			if _, e := c.fails(add(name, tt.description)...); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, tt.want) {
				t.Errorf("schedule add %s -d %q = %+v, want %q", name, tt.description, e, tt.want)
			}
		}
	}
	for _, tt := range []struct {
		flags []string
		want  string
	}{
		{[]string{"--grep", "["}, `--grep "["`},
		{[]string{"--exclude", ""}, "an empty pattern matches every line"},
		{[]string{"--head", "1", "--tail", "1"}, "--head and --tail ask for both ends"},
		{[]string{"--context", "51"}, "--context 51: at most 50"},
		{[]string{"--vm-mem", "128M"}, "a VM takes at least 512M"},
		{[]string{"--vm-cpus=-1"}, "--vm-cpus -1 must not be negative"},
	} {
		args := append([]string{"schedule", "add", "new", "-r", "app", "--cron", nightly}, tt.flags...)
		if _, e := c.fails(append(args, "--", "true")...); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, tt.want) {
			t.Errorf("schedule add %q = %+v, want %q", tt.flags, e, tt.want)
		}
	}
	// RE2 syntax JavaScript has not is no reason to refuse a filter.
	c.ok(nil, "schedule", "add", "filtered", "-r", "app", "--cron", nightly, "--grep", `(?i)\Qa(b\E`, "--", "true")
	if _, e := c.fails("schedule", "show", "new"); e.Code != api.CodeNotFound {
		t.Errorf("show of the refused schedule: %+v", e)
	}
	if got := c.schedule("kept").Command.Description; got != strings.Repeat("x", 120) {
		t.Errorf("the schedule a refused add would have replaced now has description %q", got)
	}
}

// A schedule may explicitly pin --node (though discouraged): PutSchedule
// returns a discouragement reminder, runs go to the pinned node despite load,
// and an unknown node fails with NOT_STARTED.
func TestScheduledRunPinnedToNodeIsAllowedButDiscouraged(t *testing.T) {
	t.Parallel()
	c := newFleet(t, 2) // asahimbp and mini
	c.addRepo(upstream(t))
	c.load(map[string]float64{"asahimbp": 0.9})

	sc := &pb.ScheduledCommand{}
	c.ok(sc, "schedule", "add", "on-asahi", "-r", "app", "--cron", nightly, "--node", "asahimbp", "--", "true")
	if sc.Node != "asahimbp" {
		t.Fatalf("schedule add --node asahimbp: node=%q, want asahimbp", sc.Node)
	}
	if !strings.Contains(sc.GetReminder(), "discouraged") {
		t.Errorf("schedule add --node reminder = %q, want discouragement warning", sc.GetReminder())
	}

	run := &pb.ScheduledRun{}
	c.ok(run, "schedule", "run", "on-asahi")
	c.eventually("pinned run succeeds", func() bool {
		runs := c.schedule("on-asahi").Runs
		return len(runs) > 0 && runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
	})
	if got := c.schedule("on-asahi").Runs[0]; got.NodeId != c.nodes[0].peer.NodeID {
		t.Fatalf("pinned schedule ran on node %q, want asahimbp (%q)", got.NodeId, c.nodes[0].peer.NodeID)
	}

	c.ok(nil, "schedule", "add", "missing-node", "-r", "app", "--cron", nightly, "--node", "nowhere", "--", "true")
	badRun := &pb.ScheduledRun{}
	c.ok(badRun, "schedule", "run", "missing-node")
	c.eventually("missing-node run settles as not started", func() bool {
		runs := c.schedule("missing-node").Runs
		return len(runs) > 0 && runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_NOT_STARTED
	})
	if got := c.schedule("missing-node").Runs[0]; got.Outcome != pb.RunOutcome_RUN_OUTCOME_NOT_STARTED || got.Reason != "no node is called nowhere" || got.EndedAt == nil {
		t.Fatalf("run on missing node = %v", got)
	}
}

// A schedule's runs go only to nodes of its architecture.
func TestScheduledRunKeepsToItsArchitecture(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	sc := &pb.ScheduledCommand{}
	c.ok(sc, "schedule", "add", "x86", "-r", "app", "--cron", nightly, "--arch", "amd64", "--", "true")
	if sc.Arch != "amd64" {
		t.Fatalf("schedule add --arch amd64 = %v", sc)
	}
	run := &pb.ScheduledRun{}
	c.ok(run, "schedule", "run", "x86")
	c.eventually("x86 run settles as not started", func() bool {
		runs := c.schedule("x86").Runs
		return len(runs) > 0 && runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_NOT_STARTED
	})
	if got := c.schedule("x86").Runs[0]; got.Outcome != pb.RunOutcome_RUN_OUTCOME_NOT_STARTED || got.Reason != "no node can take the run: asahimbp is arm64, not amd64 (--arch)" {
		t.Errorf("run with no amd64 node = %v", got)
	}
}

// A schedule that sizes its runs' VM keeps the size, and its runs go only to
// nodes with the vm runtime.
func TestScheduledSizedRunNeedsAVMNode(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	sc := &pb.ScheduledCommand{}
	c.ok(sc, "schedule", "add", "big", "-r", "app", "--cron", nightly, "--vm-cpus", "2", "--vm-mem", "2G", "--", "true")
	if sc.Command.VmCpus != 2 || sc.Command.VmMemoryBytes != 2<<30 {
		t.Fatalf("schedule add --vm-cpus 2 --vm-mem 2G = %v", sc.Command)
	}
	scMem := &pb.ScheduledCommand{}
	c.ok(scMem, "schedule", "add", "with-mem", "-r", "app", "--cron", nightly, "--mem", "10G", "--", "true")
	if scMem.Command.GetEstimate().GetMemoryBytes() != 10<<30 {
		t.Fatalf("schedule add --mem 10G estimate = %v, want 10 GiB", scMem.Command.GetEstimate())
	}
	run := &pb.ScheduledRun{}
	c.ok(run, "schedule", "run", "big")
	c.eventually("sized run settles as not started", func() bool {
		runs := c.schedule("big").Runs
		return len(runs) > 0 && runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_NOT_STARTED
	})
	if got := c.schedule("big").Runs[0]; got.Outcome != pb.RunOutcome_RUN_OUTCOME_NOT_STARTED || got.Reason != noVMNodeReason() {
		t.Errorf("sized run with no vm node = %v", got)
	}
}

// A paused schedule starts nothing until resumed, and then not the slots it
// slept through.
func TestPausedScheduleRunsNothing(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.at(tomorrowAt(1, 0))
	c.ok(nil, "schedule", "add", "nightly", "-r", "app", "--cron", nightly, "--", "true")
	paused := &pb.ScheduledCommand{}
	c.ok(paused, "schedule", "pause", "nightly")
	if !paused.Paused || paused.NextAt != nil {
		t.Fatalf("paused = %v", paused)
	}
	c.at(tomorrowAt(2, 1))
	c.tick()
	resumed := &pb.ScheduledCommand{}
	c.ok(resumed, "schedule", "resume", "nightly")
	if resumed.Paused || len(resumed.Runs) != 0 || resumed.GetNextAt() != tomorrowAt(2, 0).AddDate(0, 0, 1).UnixMilli() {
		t.Errorf("resumed = %v", resumed)
	}
	c.ok(nil, "schedule", "rm", "nightly")
	if _, e := c.fails("schedule", "show", "nightly"); e.Code != api.CodeNotFound {
		t.Errorf("show after rm: %+v", e)
	}
}

// A run whose session ends under it (by hand, or abandoned with its worker
// gone, so its command's end may never be reported) ends with it, and the
// next run may start.
func TestScheduledRunEndsWithItsSession(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	flag := filepath.Join(t.TempDir(), "go")
	c.ok(nil, "schedule", "add", "soak", "-r", "app", "--cron", nightly, "--", "sh", "-c", waitFor(flag, "true"))
	run := &pb.ScheduledRun{}
	c.ok(run, "schedule", "run", "soak")
	c.admitted(run.SessionId) // its base built, so nothing is left building when the test ends
	c.ok(nil, "session", "end", "-s", run.SessionId)
	got := c.schedule("soak").Runs[0]
	if got.Outcome != pb.RunOutcome_RUN_OUTCOME_CANCELLED || got.Reason != "its session ended: ended by its agent" || got.EndedAt == nil {
		t.Fatalf("run after its session ended = %v", got)
	}
	again := &pb.ScheduledRun{}
	c.ok(again, "schedule", "run", "soak")
	if again.Outcome != pb.RunOutcome_RUN_OUTCOME_RUNNING || again.SessionId == run.SessionId {
		t.Errorf("the next run = %v", again)
	}
	write(t, flag, "")
	c.eventually("the next run to succeed", func() bool {
		return c.schedule("soak").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
	})
}

// admitted waits for a session's command to be admitted: its workspace is
// ready, its base built.
func (c *cluster) admitted(session string) {
	c.t.Helper()
	var events []*pb.SessionEvent
	c.eventually("a command of "+session+" to be admitted", func() bool {
		res := &pb.SessionEvents{}
		c.ok(res, "poll", "-s", session, "--timeout", "1")
		events = append(events, res.Events...)
		return countWhat(events, "admitted") > 0
	})
}

// losesReply leaves the worker's first call of method without a reply (made
// says whether the worker carries it out all the same), as when the
// controller stops while waiting for it. The next call, of any method, is
// refused, as by a worker that has not reconnected yet; later ones go
// through. The channel closes once the first call has come.
//
// answer ends the first call, with an error, as a timeout would.
func (nd *node) losesReply(t *testing.T, method string, made bool) (reached <-chan struct{}, answer func()) {
	t.Helper()
	came, done := make(chan struct{}), make(chan struct{})
	answer = sync.OnceFunc(func() { close(done) })
	t.Cleanup(answer) // before the worker's halt, which waits for its calls
	var lost, refused atomic.Bool
	unavailable := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"unavailable","message":"network is unreachable"}`))
	}
	hook := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, method) && lost.CompareAndSwap(false, true):
				if made {
					next.ServeHTTP(httptest.NewRecorder(), r)
				}
				close(came)
				<-done
				unavailable(w)
			case lost.Load() && refused.CompareAndSwap(false, true):
				unavailable(w)
			default:
				next.ServeHTTP(w, r)
			}
		})
	}
	nd.tunnelHook.Store(&hook)
	return came, answer
}

// A run whose start the controller's restart interrupts, however far it got,
// is taken up again by the next one: in the same session, and its command
// runs once, even if a worker had it already.
func TestInterruptedStartIsTakenUpAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method string
		made         bool
	}{
		{"before its workspace is made", "/CreateWorkspace", false},
		{"after its workspace is made", "/CreateWorkspace", true},
		{"before its command is queued", "/RunCommand", false},
		{"after its command is queued", "/RunCommand", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.addRepo(upstream(t))
			dir := t.TempDir()
			log, flag := filepath.Join(dir, "log"), filepath.Join(dir, "go")
			slot := tomorrowAt(2, 0)
			c.at(slot.Add(-time.Minute))
			c.ok(nil, "schedule", "add", "half", "-r", "app", "--cron", nightly, "--",
				"sh", "-c", fmt.Sprintf("echo ran >> %q; ", log)+waitFor(flag, "true"))
			reached, answer := c.nodes[0].losesReply(t, tc.method, tc.made)

			c.at(slot.Add(5 * time.Second))
			c.tick()
			select {
			case <-reached:
			case <-time.After(30 * time.Second):
				t.Fatalf("the start never called %s", tc.method)
			}
			before := c.schedule("half").Runs[0]
			if before.CommandId != "" || before.Outcome != pb.RunOutcome_RUN_OUTCOME_RUNNING {
				t.Fatalf("run in mid-start = %v", before)
			}

			// Later than a slot may be seen late, as on 2026-12-19 and 24.
			c.at(slot.Add(7 * time.Minute))
			c.restart()
			c.eventually("the start to be taken up again", func() bool {
				c.tick()
				run := c.schedule("half").Runs[0]
				if run.Outcome != pb.RunOutcome_RUN_OUTCOME_RUNNING {
					t.Fatalf("interrupted run = %v", run)
				}
				return run.CommandId != ""
			})
			// The stopped controller's call ending changes nothing.
			answer()
			c.tick()
			if run := c.schedule("half").Runs[0]; run.Outcome != pb.RunOutcome_RUN_OUTCOME_RUNNING {
				t.Fatalf("resumed run = %v", run)
			}
			write(t, flag, "")
			c.eventually("the run to succeed", func() bool {
				return c.schedule("half").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
			})
			runs := c.schedule("half").Runs
			if len(runs) != 1 || runs[0].SessionId != before.SessionId || runs[0].GetSlotAt() != slot.UnixMilli() || runs[0].StartingCommandId != "" {
				t.Errorf("runs = %v, want just the interrupted one, in session %s", runs, before.SessionId)
			}
			if got, err := os.ReadFile(log); err != nil || string(got) != "ran\n" {
				t.Errorf("the command's runs = %q, %v, want one", got, err)
			}
		})
	}
}

// An interrupted start is not taken up again once it is too late, or its
// schedule was paused or deleted meanwhile: the run is recorded as not
// started, and its session ends. It is too late once its queue limit, 15
// minutes unless the schedule says longer, has passed.
func TestInterruptedStartIsGivenUp(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	store, now := c.store, c.clock.Now()
	if _, err := store.AddProject(t.Context(), "app", nil, &pb.Stamp{At: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	interrupted := func(name string, flags ...string) {
		t.Helper()
		sc := &pb.ScheduledCommand{}
		c.ok(sc, slices.Concat([]string{"schedule", "add", name, "-r", "app", "--cron", nightly}, flags, []string{"--", "true"})...)
		if _, err := store.StartSession(t.Context(), name+"-1", "schedule:"+name, "app", "", now); err != nil {
			t.Fatal(err)
		}
		at := sc.CreatedAt
		if err := store.AddRun(t.Context(), &pb.ScheduledRun{
			Schedule: name, SlotAt: &at, StartedAt: at, Outcome: pb.RunOutcome_RUN_OUTCOME_RUNNING, SessionId: name + "-1",
		}); err != nil {
			t.Fatal(err)
		}
	}
	givenUp := func(name, reason string) {
		t.Helper()
		run := c.schedule(name).Runs[0]
		if run.Outcome != pb.RunOutcome_RUN_OUTCOME_NOT_STARTED || run.Reason != reason || run.EndedAt == nil {
			t.Errorf("%s = %v, want it not started: %s", name, run, reason)
		}
		if s := c.session(name + "-1"); s.EndedAt == nil || s.EndReason != "its scheduled run could not start" || s.ScheduleRunning {
			t.Errorf("the session of %s = %v", name, s)
		}
	}

	interrupted("paused")
	interrupted("deleted")
	interrupted("replaced")
	c.later(time.Second)
	c.restart()
	c.ok(nil, "schedule", "pause", "paused")
	c.ok(nil, "schedule", "rm", "deleted")
	c.ok(nil, "schedule", "rm", "replaced")
	c.ok(nil, "schedule", "add", "replaced", "-r", "app", "--cron", nightly, "--", "false")
	c.tick()
	givenUp("replaced", "schedule replaced was deleted while starting")
	givenUp("paused", "schedule paused was paused while starting")
	if s := c.session("deleted-1"); s.EndedAt == nil {
		t.Errorf("the deleted schedule's session = %v", s)
	}

	interrupted("late")
	interrupted("patient", "--queue-limit", "3h")
	c.later(16 * time.Minute)
	c.restart()
	c.tick()
	givenUp("late", "the controller stopped while starting it, and was not back within its queue limit")
	c.eventually("the start with a longer queue limit to be taken up again", func() bool {
		return c.schedule("patient").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
	})
}

// A schedule keeps the project it was added in, so a repo that another
// project takes in later does not leave its runs not knowing which.
func TestScheduleKeepsItsProject(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.setenv("HOTBED_PROJECT", "")
	origin := upstream(t)
	c.addRepo(origin)
	sc := &pb.ScheduledCommand{}
	c.ok(sc, "schedule", "add", "nightly", "-r", "app", "--cron", nightly, "--", "true")
	if sc.Project == "" {
		t.Fatalf("schedule add: no project in %v", sc)
	}
	c.ok(nil, "project", "add", "elsewhere", "--repo", origin, "--shared")

	run := &pb.ScheduledRun{}
	c.ok(run, "schedule", "run", "nightly")
	if run.Outcome == pb.RunOutcome_RUN_OUTCOME_NOT_STARTED {
		t.Fatalf("run of a schedule whose repo two projects hold: not started: %s", run.Reason)
	}
	if s := c.session(run.SessionId); s.Project != sc.Project {
		t.Errorf("the run's session is in %q, want the schedule's %q", s.Project, sc.Project)
	}
	c.eventually("the run to succeed", func() bool {
		return c.schedule("nightly").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_SUCCEEDED
	})
}

// Schedules belong to a project: schedule ls lists the active project's by
// default, -p narrows to another, --all-projects lists every project's, and
// project ls counts them.
func TestSchedulesBelongToAProject(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	c.ok(nil, "project", "add", "other", "--repo", origin, "--shared")

	c.ok(nil, "schedule", "add", "in-test", "-r", "app", "-p", "app", "--cron", nightly, "--", "true")
	c.ok(nil, "schedule", "add", "in-other", "-r", "app", "-p", "other", "--cron", nightly, "--", "true")

	names := func(res *pb.ListSchedulesResponse) []string {
		var out []string
		for _, sc := range res.Schedules {
			out = append(out, sc.Name)
		}
		return out
	}

	ls := &pb.ListSchedulesResponse{}
	c.ok(ls, "schedule", "ls")
	if got := names(ls); !slices.Equal(got, []string{"in-test"}) {
		t.Errorf("schedule ls (default project app) = %v, want [in-test]", got)
	}
	c.ok(ls, "schedule", "ls", "-p", "other")
	if got := names(ls); !slices.Equal(got, []string{"in-other"}) {
		t.Errorf("schedule ls -p other = %v, want [in-other]", got)
	}
	c.ok(ls, "schedule", "ls", "--all-projects")
	if got := names(ls); !slices.Equal(got, []string{"in-other", "in-test"}) {
		t.Errorf("schedule ls --all-projects = %v, want [in-other in-test]", got)
	}

	projects := &pb.ListProjectsResponse{}
	c.ok(projects, "project", "ls")
	counts := map[string]int32{}
	for _, p := range projects.Projects {
		counts[p.Name] = p.Schedules
	}
	if counts["app"] != 1 || counts["other"] != 1 {
		t.Errorf("project ls schedule counts = %v, want app=1 other=1", counts)
	}
}
