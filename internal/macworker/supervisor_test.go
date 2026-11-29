package macworker

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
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

// testCladefsEnv is the cladefsd-env the fake controller gives.
const testCladefsEnv = "CLADEFSD_BUCKET=s3://cells/v1\nCLADEFSD_TOKEN=7\n# the bucket's credentials\nAWS_ACCESS_KEY_ID=\"AKID\"\nAWS_SECRET_ACCESS_KEY=secret\n"

// fakeCluster is a controller giving its workers the cladefs secrets, to
// the worker token "tok" alone, or refusing them all with refuse.
type fakeCluster struct {
	hotbedv1connect.UnimplementedClusterServiceHandler
	refuse *api.Error
	asked  atomic.Int32
	// env, if set, is the cladefsd-env it gives in place of testCladefsEnv.
	env atomic.Pointer[string]
}

func (f *fakeCluster) GetCladefsSecrets(ctx context.Context, req *pb.GetCladefsSecretsRequest) (*pb.CladefsSecrets, error) {
	f.asked.Add(1)
	if f.refuse != nil {
		return nil, api.ToConnect(f.refuse)
	}
	if info, ok := connect.CallInfoForServerContext(ctx); !ok || info.RequestHeader().Get("Authorization") != "Bearer tok" || req.GetClusterId() != "c" {
		return nil, api.ToConnect(api.Errorf(api.CodeNotAuthorized, "not the worker's token, or cluster"))
	}
	env := testCladefsEnv
	if e := f.env.Load(); e != nil {
		env = *e
	}
	return &pb.CladefsSecrets{CladefsdEnv: env, MasterKey: "0123abcd\n"}, nil
}

// serveCluster serves f as the controller, at the URL it returns.
func serveCluster(t *testing.T, f *fakeCluster) string {
	t.Helper()
	srv := connect.NewServer()
	hotbedv1connect.RegisterClusterServiceHandler(srv, f)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts.URL
}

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

// The Supervisor runs machined and then the worker, restarts both when
// machined ends (its machines, the worker's VMs, end with it), keeps both
// stopped while the worker is stopped, and stops both when it returns.
func TestSupervisorRunsMachinedAndTheWorker(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "hbmw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	p := NewPaths(base)
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	machined, hotbed := filepath.Join(bin, "machined"), filepath.Join(bin, "hotbed")
	for path, script := range map[string]string{machined: fakeMachined, hotbed: fakeHotbed} {
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	joinWorker(t, p, serveCluster(t, &fakeCluster{}))

	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		OnState: func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()

	first := seen.await(t, running, "running")
	if got := p.ReadState(); got.State != "running" || got.WorkerPID != first.WorkerPID {
		t.Fatalf("ReadState = %+v, want the running state %+v", got, first)
	}

	// machined ends: both start again, the worker beside the new machined.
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

// A daemon upgrade hands off machined and the worker so active VMs survive,
// the next daemon adopts both PIDs, a newly pinned machined release waits
// until machined has no active VMs before restarting, and a full shutdown
// stops the adopted processes cleanly.
func TestSupervisorHandoffPreservesMachinedAndWorker(t *testing.T) {
	p, machined, hotbed := handoffFixture(t)

	// 1. Daemon #1 exits for an upgrade handoff: machined and worker stay alive.
	first := handOff(t, p, machined, hotbed)

	// 2. Daemon #2 starts on the same release and adopts both PIDs untouched,
	// removing what an older daemon's machined left of its own bucket: the
	// machined it adopts is on the cluster's.
	makeOwnBucket(t, p)
	// The worker's config as an older daemon wrote it: no secrets files.
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Worker.VM.MachinedSecrets = nil
	if err := statedir.Rewrite(p.Worker, cfg); err != nil {
		t.Fatal(err)
	}
	seen2 := make(states, 64)
	sup2 := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		PreserveOnExit: func() bool { return true },
		OnState:        func(st State) { seen2 <- st },
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	done2 := make(chan struct{})
	go func() { sup2.Run(ctx2); close(done2) }()

	second := seen2.await(t, running, "adopted on daemon 2")
	if second.MachinedPID != first.MachinedPID || second.WorkerPID != first.WorkerPID {
		t.Fatalf("daemon 2 did not adopt running processes: got (%d, %d), want (%d, %d)",
			second.MachinedPID, second.WorkerPID, first.MachinedPID, first.WorkerPID)
	}
	if ownBucketThere(t, p) {
		t.Fatalf("%s outlived daemon 2's adopting a machined on the cluster's bucket", p.ownBucket())
	}
	// The worker it adopted reads where machined's secrets are as it next
	// starts (its next build, installed over itself in place).
	for deadline := time.Now().Add(10 * time.Second); ; {
		cfg, err := statedir.Load(p.Worker)
		if err != nil {
			t.Fatal(err)
		}
		if f := cfg.Worker.VM.MachinedSecrets; f != nil && *f == p.secretsFiles() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the adopted worker's vm.machinedSecrets = %+v, want %+v", cfg.Worker.VM.MachinedSecrets, p.secretsFiles())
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
		MachinedIdle: func(context.Context) (bool, error) { return idle.Load(), nil },
		OnState:      func(st State) { seen3 <- st },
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

// A newly pinned machined release that its VMs never let idle stops them
// once it has waited MachinedMaxDefer, not before: else a busy Mac keeps
// the old machined for good (issue 38).
func TestSupervisorUpgradesMachinedPastItsDeferralCap(t *testing.T) {
	p, machined, hotbed := handoffFixture(t)
	first := handOff(t, p, machined, hotbed)

	const maxDefer = 500 * time.Millisecond
	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v2"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle:     func(context.Context) (bool, error) { return false, nil },
		MachinedMaxDefer: maxDefer,
		OnState:          func(st State) { seen <- st },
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

// handoffFixture is a Mac worker's paths, configured, and fake machined and
// hotbed binaries.
func handoffFixture(t *testing.T) (p Paths, machined, hotbed string) {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "hbmw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	p = NewPaths(base)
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
	joinWorker(t, p, serveCluster(t, &fakeCluster{}))
	return p, machined, hotbed
}

// joinWorker makes p's worker state, as hotbed worker init does, joined to
// the controller at url.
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
		PreserveOnExit: func() bool { return true },
		OnState:        func(st State) { seen <- st },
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

// machined runs on the cluster's cladefs bucket: the daemon asks the
// controller for the cladefs secrets as the worker, keeps them for its owner
// alone, starts machined on the configuration they make, the bucket's
// credentials in its environment, and tells the worker the bucket.
func TestSupervisorStartsMachinedOnTheClustersBucket(t *testing.T) {
	p, machined, hotbed := handoffFixture(t)
	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		OnState: func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	seen.await(t, running, "running")

	args := readFile(t, p.Socket+".args")
	if want := "--socket " + p.Socket + " --images " + p.Images + " --state " + p.State + " --cladefs-config " + p.cladefsConfig() + "\n"; args != want {
		t.Fatalf("machined's arguments = %q, want %q", args, want)
	}
	env := readFile(t, p.Socket+".env")
	for _, kv := range []string{"CLADEFSD_BUCKET=s3://cells/v1\n", "CLADEFSD_TOKEN=7\n", "AWS_ACCESS_KEY_ID=AKID\n", "AWS_SECRET_ACCESS_KEY=secret\n"} {
		if !strings.Contains(env, kv) {
			t.Fatalf("machined's environment lacks %q:\n%s", kv, env)
		}
	}
	for path, want := range map[string]string{p.cladefsEnv(): testCladefsEnv, p.cladefsMasterKey(): "0123abcd\n"} {
		if got := readFile(t, path); got != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s's mode = %v (%v), want 0600", path, info.Mode(), err)
		}
	}
	vars, err := cladefsconf.ParseEnv(testCladefsEnv)
	if err != nil {
		t.Fatal(err)
	}
	size := diskSize(t, p.cladefsDisk())
	wantTOML, err := cladefsTOML(p, vars, size)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, p.cladefsConfig()); got != wantTOML {
		t.Fatalf("cladefsd.toml =\n%s\nwant\n%s", got, wantTOML)
	}
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Worker.VM.MachinedBucket; got != "s3://cells/v1" {
		t.Fatalf("the worker's vm.machinedBucket = %q, want s3://cells/v1", got)
	}
}

// A controller that has no cladefs secrets leaves machined unstarted, the
// worker in error saying why: never on a bucket of its own.
func TestSupervisorStartsNoMachinedWithoutTheCladefsSecrets(t *testing.T) {
	p, machined, hotbed := handoffFixture(t)
	f := &fakeCluster{refuse: api.Errorf(api.CodeNotInitialized, "this cluster has no cladefs secrets for its nodes' cladefs daemons")}
	joinAgain(t, p, serveCluster(t, f))
	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		OnState: func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	st := seen.await(t, func(st State) bool { return st.State == "error" }, "error")
	if want := "start machined: the cladefs secrets machined runs with: NOT_INITIALIZED: this cluster has no cladefs secrets for its nodes' cladefs daemons"; st.Detail != want {
		t.Fatalf("detail = %q, want %q", st.Detail, want)
	}
	if _, err := os.Stat(p.Socket + ".args"); err == nil {
		t.Fatal("machined started without the cladefs secrets")
	}
}

// A controller out of reach leaves machined to start on the secrets it gave
// last; one never reached before starts none.
func TestSupervisorStartsMachinedOnTheSecretsGivenLast(t *testing.T) {
	p, machined, hotbed := handoffFixture(t)
	first := handOff(t, p, machined, hotbed)
	_ = syscall.Kill(first.WorkerPID, syscall.SIGKILL)
	_ = syscall.Kill(first.MachinedPID, syscall.SIGKILL)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	joinAgain(t, p, gone.URL)

	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		OnState: func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	st := seen.await(t, func(st State) bool { return running(st) && st.MachinedPID != first.MachinedPID }, "running on the secrets given last")
	t.Cleanup(func() {
		_ = syscall.Kill(st.WorkerPID, syscall.SIGKILL)
		_ = syscall.Kill(st.MachinedPID, syscall.SIGKILL)
	})
	if env := readFile(t, p.Socket+".env"); !strings.Contains(env, "AWS_ACCESS_KEY_ID=AKID\n") {
		t.Fatalf("machined's environment lacks the bucket's credentials given last:\n%s", env)
	}
}

// A machined an older daemon started keeps its cells in a bucket of its own:
// the daemon adopting it moves it onto the cluster's once its VMs end, as it
// would a machined of an older release.
func TestSupervisorMovesAnOlderDaemonsMachinedOntoTheClustersBucket(t *testing.T) {
	p, machined, hotbed := handoffFixture(t)
	oldMachined := startLegacyMachined(t, p, machined)
	makeOwnBucket(t, p)
	oldWorker := startProcess(t, hotbed, filepath.Join(p.Base, "worker.pid"), "serve", p.Worker)

	var idle atomic.Bool
	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle: func(context.Context) (bool, error) { return idle.Load(), nil },
		OnState:      func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	adopted := seen.await(t, running, "adopted")
	if adopted.MachinedPID != oldMachined || adopted.WorkerPID != oldWorker {
		t.Fatalf("adopted (%d, %d), want the running (%d, %d)", adopted.MachinedPID, adopted.WorkerPID, oldMachined, oldWorker)
	}
	time.Sleep(100 * time.Millisecond)
	if !alive(oldMachined) {
		t.Fatal("the older daemon's machined was stopped while its VMs ran")
	}
	if !ownBucketThere(t, p) {
		t.Fatal("the older daemon's machined's bucket of its own was removed while it ran on it")
	}
	idle.Store(true)
	seen.await(t, func(st State) bool { return running(st) && st.MachinedPID != oldMachined }, "moved onto the cluster's bucket")
	if alive(oldMachined) || alive(oldWorker) {
		t.Fatalf("the older daemon's machined (%d) or worker (%d) survived the move", oldMachined, oldWorker)
	}
	if args := readFile(t, p.Socket+".args"); !strings.Contains(args, "--cladefs-config "+p.cladefsConfig()) {
		t.Fatalf("the new machined runs without the cluster's bucket: %q", args)
	}
	if ownBucketThere(t, p) {
		t.Fatalf("%s outlived its machined's move onto the cluster's bucket", p.ownBucket())
	}
}

// An older daemon's machined whose worker is gone serves no worker (a new
// worker refuses a machined off the cluster's bucket), so it starts again on
// the cluster's at once, its VMs or not.
func TestSupervisorRestartsAnOlderDaemonsMachinedWithNoWorker(t *testing.T) {
	p, machined, hotbed := handoffFixture(t)
	oldMachined := startLegacyMachined(t, p, machined)
	makeOwnBucket(t, p)

	seen := make(states, 64)
	sup := &Supervisor{
		Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
		Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle: func(context.Context) (bool, error) { return false, nil },
		OnState:      func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	seen.await(t, func(st State) bool { return running(st) && st.MachinedPID != oldMachined }, "running on a new machined")
	if alive(oldMachined) {
		t.Fatalf("the older daemon's machined %d still runs", oldMachined)
	}
	if args := readFile(t, p.Socket+".args"); !strings.Contains(args, "--cladefs-config "+p.cladefsConfig()) {
		t.Fatalf("the new machined runs without the cluster's bucket: %q", args)
	}
	if ownBucketThere(t, p) {
		t.Fatalf("%s outlived its machined's move onto the cluster's bucket", p.ownBucket())
	}
}

// startLegacyMachined starts machined as a daemon before the cluster's
// cladefs bucket did, with no --cladefs-config, on release cladefs-v1, and
// waits for it to serve; it returns its pid.
func startLegacyMachined(t *testing.T, p Paths, machined string) int {
	t.Helper()
	for _, d := range []string{p.Machined, p.Images} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	pid := startProcess(t, machined, filepath.Join(p.Machined, "machined.pid"), "--socket", p.Socket, "--images", p.Images, "--state", p.State)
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

// startProcess starts bin with args in a process group of its own, its pid
// in pidFile, as a daemon that is gone left it; it is killed as the test ends.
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

// joinAgain points p's worker at the controller at url.
func joinAgain(t *testing.T, p Paths, url string) {
	t.Helper()
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Worker.Controller = url
	if err := statedir.Rewrite(p.Worker, cfg); err != nil {
		t.Fatal(err)
	}
}

// makeOwnBucket makes in p what a machined an older daemon started keeps
// its cells in: a bucket of its own and its disk (Paths.ownBucket).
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

func ownBucketThere(t *testing.T, p Paths) bool {
	t.Helper()
	_, err := os.Lstat(p.ownBucket())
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

// A machined to be moved onto the cluster's bucket keeps running while the
// controller gives no cladefs secrets: stopping it first would leave the
// node with no machined at all.
func TestSupervisorKeepsMachinedRunningWithoutTheNextOnesSecrets(t *testing.T) {
	for _, withWorker := range []bool{true, false} {
		t.Run(map[bool]string{true: "upgrade", false: "no worker"}[withWorker], func(t *testing.T) {
			p, machined, hotbed := handoffFixture(t)
			joinAgain(t, p, serveCluster(t, &fakeCluster{refuse: api.Errorf(api.CodeNotInitialized, "no cladefs secrets")}))
			oldMachined := startLegacyMachined(t, p, machined)
			if withWorker {
				startProcess(t, hotbed, filepath.Join(p.Base, "worker.pid"), "serve", p.Worker)
			}
			seen := make(states, 256)
			sup := &Supervisor{
				Paths: p, Release: Release{Tag: "cladefs-v1"}, Exe: hotbed, Machined: machined,
				Poll: 20 * time.Millisecond, MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
				MachinedIdle: func(context.Context) (bool, error) { return true, nil },
				OnState:      func(st State) { seen <- st },
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { sup.Run(ctx); close(done) }()
			// Its polls, the upgrade due each, for 25 of them.
			time.Sleep(500 * time.Millisecond)
			if !alive(oldMachined) {
				t.Fatalf("machined %d was stopped with no secrets for the next one", oldMachined)
			}
			cancel()
			<-done
		})
	}
}

// A machined runs with the cluster's cladefs secrets as they are now: once
// the controller gives others (another bucket), the daemon starts machined
// again on them, and tells the worker where they are kept.
func TestSupervisorMovesMachinedOntoTheClustersNewSecrets(t *testing.T) {
	p, machined, hotbed := handoffFixture(t)
	cluster := &fakeCluster{}
	joinAgain(t, p, serveCluster(t, cluster))
	seen := make(states, 256)
	sup := &Supervisor{
		Paths: p, Exe: hotbed, Machined: machined, Poll: 20 * time.Millisecond, SecretsPoll: 50 * time.Millisecond,
		MachinedStop: 5 * time.Second, WorkerStop: 5 * time.Second,
		MachinedIdle: func(context.Context) (bool, error) { return true, nil },
		OnState:      func(st State) { seen <- st },
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	first := seen.await(t, running, "running")

	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Worker.VM.MachinedSecrets, (cladefsconf.Files{Env: p.cladefsEnv(), MasterKey: p.cladefsMasterKey()}); got == nil || *got != want {
		t.Fatalf("the worker's vm.machinedSecrets = %+v, want %+v", got, want)
	}
	// A few polls, the secrets unchanged: the same machined.
	for asked := cluster.asked.Load(); cluster.asked.Load() < asked+3; {
		time.Sleep(10 * time.Millisecond)
	}
	if !alive(first.MachinedPID) {
		t.Fatalf("machined %d stopped while the cluster's secrets stayed its", first.MachinedPID)
	}

	next := strings.Replace(testCladefsEnv, "s3://cells/v1", "s3://cells/v2", 1)
	cluster.env.Store(&next)
	second := seen.await(t, func(st State) bool { return running(st) && st.MachinedPID != first.MachinedPID }, "running on the new secrets")
	if alive(first.MachinedPID) {
		t.Fatalf("machined %d on the old secrets still runs beside %d", first.MachinedPID, second.MachinedPID)
	}
	if got := readFile(t, p.cladefsEnv()); got != next {
		t.Fatalf("the secrets machined runs with = %q, want %q", got, next)
	}
	cfg, err = statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Worker.VM.MachinedBucket; got != "s3://cells/v2" {
		t.Fatalf("the worker's vm.machinedBucket = %q, want s3://cells/v2", got)
	}
}
