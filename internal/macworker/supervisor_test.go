package macworker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cladefsconf"
	"github.com/semistrict/hotbed/internal/statedir"
)

// fakeMachined serves its --socket (an empty file) until SIGTERM, having
// written its arguments to <socket>.args and its environment to
// <socket>.env.
const fakeMachined = `#!/bin/sh
args="$*"
while [ $# -gt 0 ]; do case $1 in --socket) sock=$2; shift;; esac; shift; done
printf '%s\n' "$args" > "$sock.args"
env > "$sock.env"
trap 'rm -f "$sock"; exit 0' TERM
: > "$sock"
while :; do sleep 0.05; done
`

// fakeHotbed is hotbed serve: it runs until SIGTERM.
const fakeHotbed = `#!/bin/sh
trap 'exit 0' TERM
while :; do sleep 0.05; done
`

// states records each State a Supervisor reports, for a test to wait on.
type states chan State

func (s states) await(t *testing.T, want func(State) bool, what string) State {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case st := <-s:
			if want(st) {
				return st
			}
		case <-timeout:
			t.Fatalf("no state %s within 20 s", what)
		}
	}
}

func running(st State) bool { return st.State == "running" && st.MachinedPID > 0 && st.WorkerPID > 0 }

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// The Supervisor runs machined connected to CladeFS.app (--cladefs-socket) and
// then the worker, restarts both when machined crashes unexpectedly, keeps both
// stopped while the worker is stopped, and stops both when Run returns.
func TestSupervisorRunsMachinedAndTheWorker(t *testing.T) {
	p, machined, hotbed, _ := handoffFixture(t)

	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		CladefsAppInstalled: func() bool { return true },
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()

	first := seen.await(t, running, "running")
	if got := p.ReadState(); got.State != "running" || got.WorkerPID != first.WorkerPID {
		t.Fatalf("ReadState = %+v, want the running state %+v", got, first)
	}

	// Verify machined uses --cladefs-socket (not --cladefs-config) and creates
	// no duplicate ~/.hotbed/machined/cladefs directory.
	args := readFile(t, p.Socket+".args")
	wantArgs := "--socket " + p.Socket + " --images " + p.Images + " --state " + p.State + " --cladefs-socket " + p.cladefsAppSocket() + "\n"
	if args != wantArgs {
		t.Fatalf("machined's arguments = %q, want %q", args, wantArgs)
	}
	if _, err := os.Stat(p.Cladefs); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy embedded cladefs dir %s should not be created (err=%v)", p.Cladefs, err)
	}
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.VM.CladefsControlSock != p.cladefsAppSocket() {
		t.Fatalf("vm.cladefsControlSock = %q, want %q", cfg.Worker.VM.CladefsControlSock, p.cladefsAppSocket())
	}
	if cfg.Worker.VM.MachinedBucket != "s3://cells/v1" {
		t.Fatalf("vm.machinedBucket = %q, want s3://cells/v1", cfg.Worker.VM.MachinedBucket)
	}
	wantSecrets := p.cladefsAppSecrets("")
	if cfg.Worker.VM.MachinedSecrets == nil || *cfg.Worker.VM.MachinedSecrets != wantSecrets {
		t.Fatalf("vm.machinedSecrets = %+v, want %+v", cfg.Worker.VM.MachinedSecrets, wantSecrets)
	}

	// machined crashes unexpectedly while CladeFS.app is still serving: both restart.
	if err := syscall.Kill(first.MachinedPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	second := seen.await(t, func(st State) bool { return running(st) && st.MachinedPID != first.MachinedPID }, "running on a new machined")
	if second.WorkerPID == first.WorkerPID || alive(first.WorkerPID) {
		t.Fatalf("worker %d still runs beside a new machined %d (was %d)", first.WorkerPID, second.MachinedPID, second.WorkerPID)
	}

	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	seen.await(t, func(st State) bool { return st.State == "stopped" && !st.Autostart }, "stopped")
	if alive(second.MachinedPID) || alive(second.WorkerPID) {
		t.Fatalf("machined %d or worker %d runs while stopped", second.MachinedPID, second.WorkerPID)
	}

	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	third := seen.await(t, running, "running after Start")

	cancel()
	<-done
	if alive(third.MachinedPID) || alive(third.WorkerPID) {
		t.Fatalf("machined %d or worker %d outlived the Supervisor", third.MachinedPID, third.WorkerPID)
	}
	if got := p.ReadState(); got.State != "stopped" {
		t.Fatalf("ReadState after Run = %+v, want stopped", got)
	}
}

// When CladeFS.app drains (NOT_SERVING) or stops, the Supervisor immediately
// stops both hotbed serve and machined cleanly, reports "waiting" (not
// "error"), and resumes automatically as soon as CladeFS.app is serving again.
func TestSupervisorStopsWhenCladefsStopsAndResumes(t *testing.T) {
	p, machined, hotbed, app := handoffFixture(t)

	seen := make(states, 128)
	sup := &Supervisor{
		Paths: p, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		CladefsAppInstalled: func() bool { return true },
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	first := seen.await(t, running, "running initially")

	// CladeFS.app starts draining (menu bar Quit).
	app.setNotServing()
	waitSt := seen.await(t, func(st State) bool { return st.State == "waiting" }, "waiting when CladeFS.app drains")
	if alive(first.MachinedPID) || alive(first.WorkerPID) {
		t.Fatalf("machined (%d) or worker (%d) survived CladeFS.app drain", first.MachinedPID, first.WorkerPID)
	}
	if waitSt.Detail == "" {
		t.Fatalf("waiting state has empty Detail")
	}

	// CladeFS.app finishes exiting, then the user reopens it (with a new bucket!).
	app.stop()
	writeFakeCladefsConfig(t, p.CladefsApp, "s3://cells/v2")
	app.start(t)

	resumed := seen.await(t, func(st State) bool {
		return running(st) && st.MachinedPID != first.MachinedPID && st.WorkerPID != first.WorkerPID
	}, "running after CladeFS.app restarts")
	if !alive(resumed.MachinedPID) || !alive(resumed.WorkerPID) {
		t.Fatalf("resumed processes not alive: %+v", resumed)
	}
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.VM.MachinedBucket != "s3://cells/v2" {
		t.Fatalf("worker bucket after CladeFS.app restart = %q, want s3://cells/v2", cfg.Worker.VM.MachinedBucket)
	}
}

// Race check: if machined exits on its own due to CladeFS.app stopping BEFORE
// the Supervisor's own Health/Watch event arrives, the Supervisor stops the
// worker cleanly and enters "waiting" (never "error" with backoff).
func TestSupervisorMachinedExitWithCladefsTransitionsToWaiting(t *testing.T) {
	p, machined, hotbed, app := handoffFixture(t)

	seen := make(states, 128)
	var sawError atomic.Bool
	sup := &Supervisor{
		Paths: p, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		CladefsAppInstalled: func() bool { return true },
		OnState: func(st State) {
			if st.State == "error" {
				sawError.Store(true)
			}
			seen <- st
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	first := seen.await(t, running, "running")

	// Stop CladeFS.app and simultaneously terminate machined as real machined does.
	app.stop()
	_ = syscall.Kill(first.MachinedPID, syscall.SIGTERM)

	seen.await(t, func(st State) bool { return st.State == "waiting" }, "waiting after simultaneous exit")
	if alive(first.WorkerPID) {
		t.Fatalf("worker %d still alive after CladeFS.app + machined stopped", first.WorkerPID)
	}
	if sawError.Load() {
		t.Fatal("Supervisor entered error state when machined stopped alongside CladeFS.app")
	}

	// Reopening CladeFS.app resumes immediately (no error backoff).
	app.start(t)
	seen.await(t, func(st State) bool { return running(st) && st.MachinedPID != first.MachinedPID }, "resumed without backoff")
}

// When CladeFS.app is not installed, configured, or running, the Supervisor
// starts neither machined nor the worker and reports a clear waiting detail;
// once CladeFS.app starts serving, it brings both up cleanly.
func TestSupervisorWaitsUntilCladefsAppIsReady(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "hbmw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	p := NewPaths(base)
	p.CladefsApp = filepath.Join(base, "cladefs-app")
	machined, hotbed := makeFakeBinaries(t, base)
	joinWorker(t, p, "https://controller.example.test")

	var installed atomic.Bool
	seen := make(states, 128)
	sup := &Supervisor{
		Paths: p, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		CladefsAppInstalled: installed.Load,
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	st1 := seen.await(t, func(st State) bool { return st.State == "waiting" }, "waiting not installed")
	if !strings.Contains(st1.Detail, "Install and open CladeFS.app") {
		t.Fatalf("detail = %q, want install guidance", st1.Detail)
	}
	if _, err := os.Stat(p.Socket + ".args"); err == nil {
		t.Fatal("machined started while CladeFS.app was not installed")
	}

	installed.Store(true)
	st2 := seen.await(t, func(st State) bool { return st.State == "waiting" && strings.Contains(st.Detail, "Configure CladeFS.app") }, "waiting not configured")
	if st2.MachinedPID != 0 || st2.WorkerPID != 0 {
		t.Fatalf("unexpected running pids while unconfigured: %+v", st2)
	}

	writeFakeCladefsConfig(t, p.CladefsApp, "s3://cells/v1")
	seen.await(t, func(st State) bool { return st.State == "waiting" && strings.Contains(st.Detail, "Open CladeFS.app") }, "waiting not running")

	// Start CladeFS.app -> worker comes up cleanly.
	app := startFakeCladefsApp(t, p.CladefsApp, "s3://cells/v1")
	defer app.stop()
	seen.await(t, running, "running once CladeFS.app starts")
}

// A daemon upgrade hands off machined and the worker so active VMs survive,
// the next daemon adopts both PIDs, removes legacy local cache dirs, defers a
// newly pinned machined release until idle, and stops cleanly on full shutdown.
func TestSupervisorHandoffPreservesMachinedAndWorker(t *testing.T) {
	p, machined, hotbed, _ := handoffFixture(t)

	// 1. Daemon #1 exits for an upgrade handoff: machined and worker stay alive.
	first := handOff(t, p, machined, hotbed)

	// 2. Daemon #2 starts on the same release and adopts both PIDs untouched,
	// removing legacy ownBucket and legacy embedded cladefsd dir.
	makeOwnBucket(t, p)
	makeLegacyCladefs(t, p)
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Worker.VM.MachinedSecrets = nil
	cfg.Worker.VM.CladefsControlSock = ""
	if err := statedir.Rewrite(p.Worker, cfg); err != nil {
		t.Fatal(err)
	}
	seen2 := make(states, 64)
	sup2 := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		PreserveOnExit:      func() bool { return true },
		CladefsAppInstalled: func() bool { return true },
		OnState:             func(st State) { seen2 <- st },
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	done2 := make(chan struct{})
	go func() { sup2.Run(ctx2); close(done2) }()

	second := seen2.await(t, running, "adopted on daemon 2")
	if second.MachinedPID != first.MachinedPID || second.WorkerPID != first.WorkerPID {
		t.Fatalf("daemon 2 did not adopt running processes: got (%d, %d), want (%d, %d)",
			second.MachinedPID, second.WorkerPID, first.MachinedPID, first.WorkerPID)
	}
	if dirExists(t, p.ownBucket()) {
		t.Fatalf("%s outlived daemon 2 adopting external machined", p.ownBucket())
	}
	if dirExists(t, p.Cladefs) {
		t.Fatalf("%s outlived daemon 2 adopting external machined", p.Cladefs)
	}
	wantSecrets := p.cladefsAppSecrets("")
	for deadline := time.Now().Add(10 * time.Second); ; {
		cfg, err := statedir.Load(p.Worker)
		if err != nil {
			t.Fatal(err)
		}
		if f := cfg.Worker.VM.MachinedSecrets; f != nil && *f == wantSecrets && cfg.Worker.VM.CladefsControlSock == p.cladefsAppSocket() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("adopted worker config = (sock=%q, secrets=%+v), want (sock=%q, secrets=%+v)",
				cfg.Worker.VM.CladefsControlSock, cfg.Worker.VM.MachinedSecrets, p.cladefsAppSocket(), wantSecrets)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel2()
	<-done2

	// 3. Daemon #3 pins a newer machined release: defers while busy, upgrades once idle.
	var idle atomic.Bool
	seen3 := make(states, 64)
	sup3 := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v2"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle:        func(context.Context) (bool, error) { return idle.Load(), nil },
		CladefsAppInstalled: func() bool { return true },
		OnState:             func(st State) { seen3 <- st },
	}
	ctx3, cancel3 := context.WithCancel(t.Context())
	done3 := make(chan struct{})
	go func() { sup3.Run(ctx3); close(done3) }()

	adopted := seen3.await(t, running, "adopted on daemon 3 before machined upgrade")
	if adopted.MachinedPID != first.MachinedPID || adopted.Release != "cladefs-v1" {
		t.Fatalf("daemon 3 initial state = %+v, want adopted pid %d release cladefs-v1", adopted, first.MachinedPID)
	}
	time.Sleep(100 * time.Millisecond)
	if !alive(first.MachinedPID) {
		t.Fatalf("daemon 3 killed machined %d while VMs were active", first.MachinedPID)
	}

	idle.Store(true)
	upgraded := seen3.await(t, func(st State) bool {
		return running(st) && st.MachinedPID != first.MachinedPID && st.Release == "cladefs-v2"
	}, "upgraded to cladefs-v2 once idle")
	t.Cleanup(func() {
		_ = syscall.Kill(upgraded.WorkerPID, syscall.SIGKILL)
		_ = syscall.Kill(upgraded.MachinedPID, syscall.SIGKILL)
	})
	if alive(first.MachinedPID) || alive(first.WorkerPID) {
		t.Fatalf("old machined (%d) or worker (%d) survived machined upgrade", first.MachinedPID, first.WorkerPID)
	}

	// 4. Full shutdown (PreserveOnExit nil) stops both processes cleanly.
	cancel3()
	<-done3
	if alive(upgraded.MachinedPID) || alive(upgraded.WorkerPID) {
		t.Fatalf("full shutdown left machined (%d) or worker (%d) running", upgraded.MachinedPID, upgraded.WorkerPID)
	}
}

// If CladeFS.app stopped while the daemon was restarting, the new daemon stops
// the handed-off machined and worker cleanly and enters "waiting".
func TestSupervisorHandoffStopsProcessesIfCladefsStopped(t *testing.T) {
	p, machined, hotbed, app := handoffFixture(t)
	first := handOff(t, p, machined, hotbed)
	app.stop()

	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		CladefsAppInstalled: func() bool { return true },
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	seen.await(t, func(st State) bool { return st.State == "waiting" }, "waiting after CladeFS.app stopped during handoff")
	if alive(first.MachinedPID) || alive(first.WorkerPID) {
		t.Fatalf("handed-off machined (%d) or worker (%d) stayed alive after CladeFS.app stopped", first.MachinedPID, first.WorkerPID)
	}
}

// A newly pinned machined release that its VMs never let idle stops them
// once it has waited MachinedMaxDefer, not before: else a busy Mac keeps
// the old machined for good (issue 38).
func TestSupervisorUpgradesMachinedPastItsDeferralCap(t *testing.T) {
	p, machined, hotbed, _ := handoffFixture(t)
	first := handOff(t, p, machined, hotbed)

	const maxDefer = 500 * time.Millisecond
	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v2"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle:        func(context.Context) (bool, error) { return false, nil },
		MachinedMaxDefer:    maxDefer,
		CladefsAppInstalled: func() bool { return true },
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	adopted := seen.await(t, running, "adopted before the machined upgrade")
	began := time.Now()
	if adopted.MachinedPID != first.MachinedPID || adopted.Release != "cladefs-v1" {
		t.Fatalf("initial state = %+v, want adopted pid %d release cladefs-v1", adopted, first.MachinedPID)
	}
	upgraded := seen.await(t, func(st State) bool {
		return running(st) && st.MachinedPID != first.MachinedPID && st.Release == "cladefs-v2"
	}, "upgraded to cladefs-v2 past its deferral cap")
	if waited := time.Since(began); waited < maxDefer-100*time.Millisecond {
		t.Fatalf("upgraded %s after adopting, before its %s cap", waited, maxDefer)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(upgraded.WorkerPID, syscall.SIGKILL)
		_ = syscall.Kill(upgraded.MachinedPID, syscall.SIGKILL)
	})
	if alive(first.MachinedPID) || alive(first.WorkerPID) {
		t.Fatalf("old machined (%d) or worker (%d) survived the machined upgrade", first.MachinedPID, first.WorkerPID)
	}
}

// An older daemon's embedded-cladefsd machined (--cladefs-config) is drained
// once its VMs go idle, replaced by machined --cladefs-socket against
// CladeFS.app, and its duplicate ~/.hotbed/machined/cladefs cache is deleted
// only AFTER the new machined is running.
func TestSupervisorMigratesLegacyEmbeddedMachinedToCladefsApp(t *testing.T) {
	p, machined, hotbed, _ := handoffFixture(t)
	makeOwnBucket(t, p)
	makeLegacyCladefs(t, p)
	oldMachined := startLegacyEmbeddedMachined(t, p, machined)
	oldWorker := startProcess(t, hotbed, filepath.Join(p.Base, "worker.pid"), "serve", p.Worker)

	var idle atomic.Bool
	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle:        func(context.Context) (bool, error) { return idle.Load(), nil },
		CladefsAppInstalled: func() bool { return true },
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	adopted := seen.await(t, running, "adopted legacy embedded machined")
	if adopted.MachinedPID != oldMachined || adopted.WorkerPID != oldWorker {
		t.Fatalf("adopted (%d, %d), want (%d, %d)", adopted.MachinedPID, adopted.WorkerPID, oldMachined, oldWorker)
	}
	time.Sleep(100 * time.Millisecond)
	if !alive(oldMachined) {
		t.Fatal("legacy embedded machined was stopped while its VMs were active")
	}
	if !dirExists(t, p.Cladefs) || !dirExists(t, p.ownBucket()) {
		t.Fatal("legacy cladefs dirs were deleted while legacy embedded machined was still running")
	}

	idle.Store(true)
	seen.await(t, func(st State) bool { return running(st) && st.MachinedPID != oldMachined }, "migrated to CladeFS.app")
	if alive(oldMachined) || alive(oldWorker) {
		t.Fatalf("legacy machined (%d) or worker (%d) survived migration", oldMachined, oldWorker)
	}
	if args := readFile(t, p.Socket+".args"); !strings.Contains(args, "--cladefs-socket "+p.cladefsAppSocket()) {
		t.Fatalf("new machined args = %q, want --cladefs-socket %s", args, p.cladefsAppSocket())
	}
	if dirExists(t, p.Cladefs) || dirExists(t, p.ownBucket()) {
		t.Fatalf("legacy dirs (%s, %s) outlived migration to CladeFS.app", p.Cladefs, p.ownBucket())
	}
}

// An adopted legacy embedded-cladefsd machined + worker stays running while
// CladeFS.app is not installed or not serving (even when VMs are idle), so
// upgrading hotbed never takes a working Mac offline before CladeFS.app is
// ready; once CladeFS.app starts serving, it migrates onto --cladefs-socket
// and cleans up ~/.hotbed/machined/cladefs.
func TestSupervisorKeepsAdoptedLegacyMachinedRunningUntilCladefsAppReady(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "hbmw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	p := NewPaths(base)
	p.CladefsApp = filepath.Join(base, "cladefs-app")
	machined, hotbed := makeFakeBinaries(t, base)
	joinWorker(t, p, "https://controller.example.test")
	makeOwnBucket(t, p)
	makeLegacyCladefs(t, p)
	oldMachined := startLegacyEmbeddedMachined(t, p, machined)
	oldWorker := startProcess(t, hotbed, filepath.Join(p.Base, "worker.pid"), "serve", p.Worker)

	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle:        func(context.Context) (bool, error) { return true, nil },
		MachinedMaxDefer:    50 * time.Millisecond,
		CladefsAppInstalled: func() bool { return false },
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	adopted := seen.await(t, running, "adopted legacy embedded machined")
	if adopted.MachinedPID != oldMachined || adopted.WorkerPID != oldWorker {
		t.Fatalf("adopted (%d, %d), want (%d, %d)", adopted.MachinedPID, adopted.WorkerPID, oldMachined, oldWorker)
	}
	// Even past MachinedMaxDefer with idle VMs, the legacy worker stays up
	// while CladeFS.app is unavailable.
	time.Sleep(200 * time.Millisecond)
	if !alive(oldMachined) || !alive(oldWorker) {
		t.Fatalf("legacy machined (%d) or worker (%d) was stopped before CladeFS.app was ready", oldMachined, oldWorker)
	}
	if !dirExists(t, p.Cladefs) {
		t.Fatalf("legacy dir %s deleted while still in use", p.Cladefs)
	}

	// Now start CladeFS.app: migration proceeds cleanly.
	app := startFakeCladefsApp(t, p.CladefsApp, "s3://cells/v1")
	defer app.stop()
	migrated := seen.await(t, func(st State) bool { return running(st) && st.MachinedPID != oldMachined }, "migrated once CladeFS.app started")
	if alive(oldMachined) || alive(oldWorker) {
		t.Fatalf("legacy machined (%d) or worker (%d) survived migration to %+v", oldMachined, oldWorker, migrated)
	}
	if dirExists(t, p.Cladefs) || dirExists(t, p.ownBucket()) {
		t.Fatalf("legacy dirs (%s, %s) outlived migration", p.Cladefs, p.ownBucket())
	}
}

// A legacy embedded-cladefsd machined with no worker beside it stops right
// away; if CladeFS.app is not running yet, the Supervisor enters "waiting" and
// preserves ~/.hotbed/machined/cladefs so the user can import it into CladeFS.app.
func TestSupervisorStopsLegacyMachinedWithNoWorkerAndKeepsLegacyDirUntilMigrated(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "hbmw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	p := NewPaths(base)
	p.CladefsApp = filepath.Join(base, "cladefs-app")
	machined, hotbed := makeFakeBinaries(t, base)
	joinWorker(t, p, "https://controller.example.test")
	makeLegacyCladefs(t, p)
	oldMachined := startLegacyEmbeddedMachined(t, p, machined)

	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle:        func(context.Context) (bool, error) { return false, nil },
		CladefsAppInstalled: func() bool { return false },
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	seen.await(t, func(st State) bool { return st.State == "waiting" }, "waiting after stopping orphan legacy machined")
	if alive(oldMachined) {
		t.Fatalf("orphan legacy machined %d still runs", oldMachined)
	}
	if !dirExists(t, p.Cladefs) {
		t.Fatalf("legacy dir %s was deleted before CladeFS.app was running", p.Cladefs)
	}
}

func makeFakeBinaries(t *testing.T, base string) (machined, hotbed string) {
	t.Helper()
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	machined, hotbed = filepath.Join(bin, "machined"), filepath.Join(bin, "hotbed")
	for path, script := range map[string]string{machined: fakeMachined, hotbed: fakeHotbed} {
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return machined, hotbed
}

// handoffFixture is a Mac worker's paths, configured, with a running fake
// CladeFS.app and fake machined and hotbed binaries.
func handoffFixture(t *testing.T) (p Paths, machined, hotbed string, app *fakeCladefsApp) {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "hbmw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	p = NewPaths(base)
	p.CladefsApp = filepath.Join(base, "cladefs-app")
	machined, hotbed = makeFakeBinaries(t, base)
	joinWorker(t, p, "https://controller.example.test")
	app = startFakeCladefsApp(t, p.CladefsApp, "s3://cells/v1")
	return p, machined, hotbed, app
}

// joinWorker makes p's worker state, as hotbed worker init does.
func joinWorker(t *testing.T, p Paths, url string) {
	t.Helper()
	if err := statedir.Prepare(p.Worker); err != nil {
		t.Fatal(err)
	}
	w := &statedir.WorkerConfig{ClusterID: "c", Controller: url, Token: "tok", NodeID: "n1", Host: "mac", VM: p.VMConfig("")}
	if err := statedir.Commit(p.Worker, statedir.Config{Worker: w}); err != nil {
		t.Fatal(err)
	}
}

// handOff runs a daemon on machined release cladefs-v1 until machined and
// the worker run, then exits it for an upgrade handoff, leaving both running
// for the next daemon to adopt; it returns how they ran.
func handOff(t *testing.T, p Paths, machined, hotbed string) State {
	t.Helper()
	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		PreserveOnExit:      func() bool { return true },
		CladefsAppInstalled: func() bool { return true },
		OnState:             func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()

	first := seen.await(t, running, "running on the first daemon")
	t.Cleanup(func() {
		_ = syscall.Kill(first.WorkerPID, syscall.SIGKILL)
		_ = syscall.Kill(first.MachinedPID, syscall.SIGKILL)
	})
	cancel()
	<-done
	if !alive(first.MachinedPID) || !alive(first.WorkerPID) {
		t.Fatalf("handoff killed machined (%d alive=%v) or worker (%d alive=%v)",
			first.MachinedPID, alive(first.MachinedPID), first.WorkerPID, alive(first.WorkerPID))
	}
	if got := p.ReadState(); got.State != "running" {
		t.Fatalf("ReadState after handoff = %+v, want running", got)
	}
	return first
}

// startLegacyEmbeddedMachined starts machined as an older daemon did, with
// --cladefs-config under ~/.hotbed/machined/cladefs, and waits for it to serve.
func startLegacyEmbeddedMachined(t *testing.T, p Paths, machined string) int {
	t.Helper()
	for _, d := range []string{p.Machined, p.Images} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	pid := startProcess(t, machined, filepath.Join(p.Machined, "machined.pid"),
		"--socket", p.Socket, "--images", p.Images, "--state", p.State,
		"--cladefs-config", filepath.Join(p.Cladefs, "cladefsd.toml"))
	if err := os.WriteFile(filepath.Join(p.Machined, "machined.release"), []byte("cladefs-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(p.Socket); err == nil {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatal("the legacy machined never served")
		}
	}
}

func startProcess(t *testing.T, bin, pidFile string, args ...string) int {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return pid
}

func makeOwnBucket(t *testing.T, p Paths) {
	t.Helper()
	for _, d := range []string{"bucket/v1", "disk/parts"} {
		dir := filepath.Join(p.ownBucket(), d)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a331800001"), []byte("cell"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func makeLegacyCladefs(t *testing.T, p Paths) {
	t.Helper()
	for _, d := range []string{"secrets", "disk/part-cache"} {
		dir := filepath.Join(p.Cladefs, d)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(p.Cladefs, "cladefsd.toml"), []byte("[bucket]\nurl = \"s3://old\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func dirExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Verify cladefsAppSecrets compiles against cladefsconf.Files.
var _ cladefsconf.Files = NewPaths("/tmp").cladefsAppSecrets("")
