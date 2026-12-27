package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/t3bridge"
)

// checkoutOf clones origin and moves the CLI there, as in its T3 project.
func (c *cluster) checkoutOf(origin string) string {
	c.t.Helper()
	dir := filepath.Join(filepath.Dir(upstream(c.t)), "app-checkout")
	gitIn(c.t, origin, "clone", "--quiet", origin, dir)
	c.chdir(dir)
	return dir
}

// daemon runs the T3 bridge, as the hotbed daemon does, until the returned
// func is called or the test ends.
func (c *cluster) daemon(t3 *bridgeTestT3) (stop func()) {
	c.t.Helper()
	b, err := t3bridge.New(t3bridge.Config{
		ControllerURL: c.ctrlSrv.URL,
		TokenFunc:     func(context.Context) (string, error) { return c.harness.Token(), nil },
		HTTPClient:    c.cli.stream,
		T3:            t3,
		State:         &t3bridge.StateStore{Path: filepath.Join(c.t.TempDir(), "state.json")},
		LaunchRetry:   50 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		c.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = b.Run(ctx) }()
	stop = func() { cancel(); <-done }
	c.t.Cleanup(stop)
	return stop
}

func (c *cluster) watch(name string) *pb.FailureWatch {
	c.t.Helper()
	w := &pb.FailureWatch{}
	c.ok(w, "on-failure", "show", name)
	return w
}

// failAt has the scheduled command fail in its slot at t.
func (c *cluster) failAt(schedule string, t time.Time) *pb.ScheduledRun {
	c.t.Helper()
	c.at(t.Add(time.Second))
	c.tick()
	var run *pb.ScheduledRun
	c.eventually("the run to fail", func() bool {
		run = c.schedule(schedule).Runs[0]
		return run.GetSlotAt() == t.UnixMilli() && run.Outcome == pb.RunOutcome_RUN_OUTCOME_FAILED
	})
	return run
}

func (f *bridgeTestT3) threads() []t3bridge.NewThread {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]t3bridge.NewThread(nil), f.started...)
}

// A scheduled command that fails starts a T3 Code thread in the project the
// watch names, told what failed and what to do. One failed while the machine
// was away starts it when its daemon is back, once.
func TestFailedNightlyStartsAThread(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	dir := c.checkoutOf(origin)
	c.at(tomorrowAt(1, 0))
	c.ok(nil, "schedule", "add", "nightly", "-r", "app", "--cron", nightly, "--", "sh", "-c", "exit 3")

	w := &pb.FailureWatch{}
	c.ok(w, "on-failure", "add", "fix-nightly", "--schedule", "nightly", "--prompt", "Fix it and push.")
	if w.Dir != dir || w.Base != "origin/main" || w.Project != "app" || w.Host == "" || strings.Join(w.Events, " ") != "schedule" {
		t.Fatalf("on-failure add = %v", w)
	}

	// A run by hand is no scheduled one.
	c.ok(nil, "schedule", "run", "nightly")
	c.eventually("the run by hand to fail", func() bool {
		return c.schedule("nightly").Runs[0].Outcome == pb.RunOutcome_RUN_OUTCOME_FAILED
	})
	if l := c.watch("fix-nightly").Launches; len(l) != 0 {
		t.Fatalf("a run by hand was counted: %v", l)
	}

	// Two nights fail with no daemon: the later gets the thread.
	first := c.failAt("nightly", tomorrowAt(2, 0))
	second := c.failAt("nightly", tomorrowAt(2, 0).AddDate(0, 0, 1))
	l := c.watch("fix-nightly").Launches
	if len(l) != 2 || l[0].State != pb.ThreadLaunchState_THREAD_LAUNCH_STATE_PENDING || l[1].State != pb.ThreadLaunchState_THREAD_LAUNCH_STATE_SUPERSEDED {
		t.Fatalf("launches while no daemon runs = %v", l)
	}

	// The daemon comes before T3 Code does.
	t3 := newBridgeTestT3()
	t3.down = true
	stop := c.daemon(t3)
	c.eventually("the daemon to find T3 Code not running", func() bool {
		return strings.Contains(c.watch("fix-nightly").Launches[0].Error, "not running")
	})
	t3.mu.Lock()
	t3.down = false
	t3.mu.Unlock()
	c.eventually("the thread to start", func() bool {
		return c.watch("fix-nightly").Launches[0].State == pb.ThreadLaunchState_THREAD_LAUNCH_STATE_STARTED
	})
	started := t3.threads()
	if len(started) != 1 || started[0].ProjectDir != dir || started[0].Base != "origin/main" {
		t.Fatalf("started %+v", started)
	}
	for _, want := range []string{"nightly", "exited 3", "hotbed logs " + second.CommandId, "Fix it and push.", "It also failed in " + strconv.FormatInt(first.Id, 10)} {
		if !strings.Contains(started[0].Message, want) {
			t.Errorf("the message lacks %q:\n%s", want, started[0].Message)
		}
	}
	if got := c.watch("fix-nightly").Launches[0]; got.ThreadId != "started-1" || got.ThreadUrl != "https://t3.test/threads/started-1" || got.Error != "" {
		t.Errorf("launch = %v", got)
	}

	// Another daemon, a restart, starts no second thread for it; the next
	// failure, live, gets one that names the first.
	stop()
	c.daemon(t3)
	c.failAt("nightly", tomorrowAt(2, 0).AddDate(0, 0, 2))
	c.eventually("the next night's thread", func() bool { return len(t3.threads()) == 2 })
	if msg := t3.threads()[1].Message; !strings.Contains(msg, "https://t3.test/threads/started-1") {
		t.Errorf("the message does not name the earlier thread:\n%s", msg)
	}
	c.eventually("its launch to be reported", func() bool {
		return c.watch("fix-nightly").Launches[0].State == pb.ThreadLaunchState_THREAD_LAUNCH_STATE_STARTED
	})
	if _, e := c.fails("on-failure", "launch", "fix-nightly"); e.Code != api.CodeConflict {
		t.Errorf("a second thread for one run: %+v", e)
	}
}

func TestFailureWatchCommands(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	c.checkoutOf(origin)
	c.at(tomorrowAt(1, 0))
	c.ok(nil, "schedule", "add", "nightly", "-r", "app", "--cron", nightly, "--", "sh", "-c", "exit 3")

	for _, bad := range [][]string{
		{"on-failure", "add", "w"},
		{"on-failure", "add", "w", "--schedule", "nightly", "--event", "hourly"},
		{"on-failure", "add", "w", "--schedule", "nightly", "--model", "m"},
		{"on-failure", "add", "w", "--schedule", "nightly", "--d7-thread", "t", "--d7-environment", "env", "--dir", "/tmp"},
		// Another repo's checkout: the threads would look at the wrong code.
		{"on-failure", "add", "w", "--schedule", "nightly", "--dir", upstream(t)},
	} {
		if _, e := c.fails(bad...); e.Code != api.CodeInvalidArgs {
			t.Errorf("hotbed %v: %+v", bad, e)
		}
	}
	if _, e := c.fails("on-failure", "add", "w", "--workflow", "none"); e.Code != api.CodeNotFound {
		t.Errorf("a watch of no workflow: %+v", e)
	}

	// In a T3 Code thread, a folder that is no T3 project is refused now, not
	// when a run fails at night.
	t3 := filepath.Join(t.TempDir(), "t3")
	if err := os.WriteFile(t3, []byte("#!/bin/sh\necho \"No T3 Code project matches '$4'.\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c.setenv("T3CODE_CLI_PATH", t3)
	if _, e := c.fails("on-failure", "add", "w", "--schedule", "nightly"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "No T3 Code project matches") {
		t.Errorf("a watch in no T3 project: %+v", e)
	}
	c.setenv("T3CODE_CLI_PATH", "")

	c.ok(nil, "on-failure", "add", "w", "--schedule", "nightly")
	if _, e := c.fails("on-failure", "launch", "w"); e.Code != api.CodeNotFound {
		t.Errorf("a launch with no failed run: %+v", e)
	}
	c.ok(nil, "on-failure", "pause", "w")
	c.failAt("nightly", tomorrowAt(2, 0))
	if l := c.watch("w").Launches; len(l) != 0 {
		t.Errorf("a paused watch recorded %v", l)
	}
	c.ok(nil, "on-failure", "resume", "w")
	launch := &pb.ThreadLaunch{}
	c.ok(launch, "on-failure", "launch", "w")
	if launch.State != pb.ThreadLaunchState_THREAD_LAUNCH_STATE_PENDING {
		t.Errorf("on-failure launch = %v", launch)
	}
	var ls pb.ListFailureWatchesResponse
	c.ok(&ls, "on-failure", "ls")
	if len(ls.Watches) != 1 || len(ls.Watches[0].Launches) != 1 {
		t.Errorf("on-failure ls = %v", &ls)
	}
	c.ok(nil, "on-failure", "rm", "w")
	if _, e := c.fails("on-failure", "show", "w"); e.Code != api.CodeNotFound {
		t.Errorf("a removed watch: %+v", e)
	}
}
