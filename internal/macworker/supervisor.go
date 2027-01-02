package macworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	machinedv1 "github.com/semistrict/cladefs/go/machined/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	"github.com/semistrict/hotbed/internal/statedir"
)

// Supervisor runs a Mac's worker for hotbed's daemon: machined (connected to
// CladeFS.app's shared cladefsd at ~/.cladefs/cladefsd.sock), then the worker
// (hotbed serve) once machined serves. Whenever CladeFS.app is not running or
// starts draining, both the worker and machined are stopped cleanly and the
// Supervisor waits in the "waiting" state until CladeFS.app is serving again.
// Both are also stopped while the worker is held stopped (Paths.Stop) or
// unconfigured, and when Run returns — unless PreserveOnExit reports a daemon
// restart handoff, in which case machined and the worker stay running for the
// next daemon to adopt so active VMs survive hotbed upgrades.
type Supervisor struct {
	Paths   Paths
	Release Release
	// Exe is the hotbed binary the worker runs from (hotbed serve): one
	// that installs a newer build over itself execs it in place.
	Exe  string
	HTTP *http.Client
	Log  *slog.Logger
	// OnState hears each change in how the worker stands.
	OnState func(State)
	// Machined is the machined binary to run instead of Release's (tests).
	Machined string
	// Poll is how often it checks whether the worker is to run; 2 s if 0.
	Poll time.Duration
	// MachinedStop and WorkerStop are how long each may take to stop on
	// SIGTERM before it is killed: 90 s and 30 s if 0.
	MachinedStop, WorkerStop time.Duration
	// PreserveOnExit, when it returns true as Run exits, leaves machined
	// and the worker running for the restarted daemon to adopt rather than
	// tearing down active VMs.
	PreserveOnExit func() bool
	// MachinedIdle reports whether machined has no active VMs so it may be
	// restarted to move to a newly pinned Release. Defaults to querying
	// machined's ListMachines RPC on Paths.Socket.
	MachinedIdle func(context.Context) (bool, error)
	// MachinedMaxDefer is how long a newly pinned Release waits for
	// machined's VMs to end before it stops them: DefaultMachinedMaxDefer
	// if 0.
	MachinedMaxDefer time.Duration
	// CladefsAppInstalled overrides CladeFS.app bundle detection (tests).
	CladefsAppInstalled func() bool
}

// DefaultMachinedMaxDefer caps how long a newly pinned machined waits for
// the VMs of the one running to end. A Mac whose workspaces never all idle
// together would otherwise keep the old one for good: issue 38's fix, a
// machined that gives a VM all its vCPUs, reached one Mac at once and never
// the other, whose new VMs then failed hotbed-guestd's vCPU check. Stopping
// machined stops its VMs and the commands in them, as the worker's own
// upgrade cap stops its work (hotbed question 630).
const DefaultMachinedMaxDefer = 10 * time.Minute

// child is a process the Supervisor started or adopted from a prior daemon.
type child struct {
	name    string
	pidNum  int
	cmd     *exec.Cmd // nil when adopted
	pidFile string    // its pid file
	done    chan struct{}
	err     error // how it ended, once done is closed
	log     string
	// externalCladefs is true for a machined connected to CladeFS.app via
	// --cladefs-socket (false for a legacy embedded-cladefsd machined adopted
	// from an older daemon).
	externalCladefs bool
	cladefsSocket   string
	// bucket is the bucket CladeFS.app's daemon keeps its cells in.
	bucket string
	// secrets points at CladeFS.app's secrets + cladefsd.toml.
	secrets *cladefsconf.Files
	// kernel is, for machined started from Release, the paired guest kernel
	// path under p.Images; "" for an adopted machined or custom binary.
	kernel string
}

// maxLogBytes is how large a log grows before a start begins it anew.
const maxLogBytes = 64 << 20

// Run supervises the worker until ctx ends, then stops it.
func (s *Supervisor) Run(ctx context.Context) {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	poll := s.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()

	var (
		mach, work  *child
		machAdopted bool
		// When the running machined first waited for its VMs to end to
		// move to the pinned release or external CladeFS.app; zero while it
		// does not wait.
		deferredSince time.Time
		backoff       time.Duration
		retryAt       time.Time
		last          State
		detail        string // why the last start failed, waits, or ended
		release       string
		since         time.Time // when the worker last started
		// The machined whose config the worker was last written for.
		configured *child
		// Health/Watch subscription on CladeFS.app while mach runs against it.
		cladefsWatchCancel context.CancelFunc
		cladefsDown        <-chan string
	)
	// watchCtx bounds poll goroutines monitoring adopted processes and
	// CladeFS.app health; cancelled AFTER the shutdown/handoff defer runs
	// (LIFO) so stopAll can still wait on adopted children's done channels
	// during full shutdown.
	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()

	stopCladefsWatch := func() {
		if cladefsWatchCancel != nil {
			cladefsWatchCancel()
			cladefsWatchCancel = nil
		}
		cladefsDown = nil
	}
	startCladefsWatch := func(socket string) {
		stopCladefsWatch()
		wctx, wcancel := context.WithCancel(watchCtx)
		cladefsWatchCancel = wcancel
		cladefsDown = watchCladefsHealth(wctx, socket)
	}

	report := func(state string) {
		st := State{
			Configured: s.Paths.Configured(), Autostart: !s.Paths.stopped(), State: state,
			Detail: detail, Release: release,
		}
		if mach != nil {
			st.MachinedPID = mach.pidNum
		}
		if work != nil {
			st.WorkerPID = work.pidNum
		}
		if state == "running" {
			st.Detail = ""
		}
		cmp := st
		cmp.UpdatedAt = last.UpdatedAt
		if cmp == last {
			return
		}
		st.UpdatedAt = time.Now().UTC()
		last = st
		if err := s.Paths.writeState(st); err != nil {
			s.Log.Warn("macworker: record the worker's state", "err", err)
		}
		if s.OnState != nil {
			s.OnState(st)
		}
	}
	failed := func(what string, err error) {
		backoff = min(max(2*backoff, 2*time.Second), time.Minute)
		retryAt = time.Now().Add(backoff)
		detail = fmt.Sprintf("%s: %v", what, err)
		s.Log.Error("macworker: "+what, "err", err, "retryIn", backoff)
	}
	stopAll := func(parallel bool) {
		stopCladefsWatch()
		if parallel && work != nil && mach != nil {
			w, m := work, mach
			work, mach = nil, nil
			machAdopted = false
			deferredSince = time.Time{}
			configured = nil
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				s.stop(w, cmpOr(s.WorkerStop, 30*time.Second))
			}()
			go func() {
				defer wg.Done()
				s.stop(m, cmpOr(s.MachinedStop, 90*time.Second))
			}()
			wg.Wait()
			return
		}
		if work != nil {
			s.stop(work, cmpOr(s.WorkerStop, 30*time.Second))
			work = nil
		}
		if mach != nil {
			s.stop(mach, cmpOr(s.MachinedStop, 90*time.Second))
			mach = nil
			machAdopted = false
			deferredSince = time.Time{}
			configured = nil
		}
	}
	stopForCladefs := func(why string) {
		if mach != nil || work != nil {
			detail = why
			report("stopping")
			stopAll(true)
		}
		backoff = 0
		retryAt = time.Time{}
		if _, waitWhy, _ := s.probeCladefs(ctx); waitWhy != "" {
			detail = waitWhy
		} else {
			detail = why
		}
		report("waiting")
	}

	defer func() {
		stopCladefsWatch()
		if s.PreserveOnExit != nil && s.PreserveOnExit() && s.Paths.Configured() && !s.Paths.stopped() && (mach != nil || work != nil) {
			var mpid, wpid int
			if mach != nil {
				mpid = mach.pidNum
			}
			if work != nil {
				wpid = work.pidNum
			}
			s.Log.Info("macworker: handing off running processes for daemon restart", "machinedPid", mpid, "workerPid", wpid)
			return
		}
		if mach != nil || work != nil {
			report("stopping")
		}
		stopAll(false)
		detail = ""
		report("stopped")
	}()

	for {
		switch {
		case !s.Paths.Configured():
			stopAll(false)
			detail = ""
			report("unconfigured")
		case s.Paths.stopped():
			if mach != nil || work != nil {
				report("stopping")
			}
			stopAll(false)
			detail, backoff, retryAt = "", 0, time.Time{}
			report("stopped")
		case time.Now().Before(retryAt):
			report("error")
		case mach == nil:
			if m, rel := s.adoptMachined(watchCtx, poll); m != nil {
				if m.externalCladefs {
					ext, waitWhy, err := s.probeCladefs(ctx)
					if err != nil {
						if ctx.Err() != nil {
							return
						}
						failed("check CladeFS.app", err)
						report("error")
						break
					}
					if waitWhy != "" {
						// CladeFS.app stopped while the daemon was restarting;
						// clean up any adopted machined/worker cleanly.
						mach = m
						work = s.adoptWorker(watchCtx, poll)
						stopForCladefs(waitWhy)
						break
					}
					sec := ext.secrets
					m.bucket = ext.bucket
					m.secrets = &sec
					mach, release, machAdopted = m, rel, true
					startCladefsWatch(m.cladefsSocket)
					s.removeOwnBucket()
					s.removeLegacyCladefs()
					s.Log.Info("macworker: adopted running machined", "pid", m.pidNum, "release", rel)
				} else {
					mach, release, machAdopted = m, rel, true
					s.Log.Info("macworker: adopted legacy embedded machined", "pid", m.pidNum, "release", rel)
				}
			} else {
				ext, waitWhy, err := s.probeCladefs(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					failed("check CladeFS.app", err)
					report("error")
					break
				}
				if waitWhy != "" {
					detail, backoff, retryAt = waitWhy, 0, time.Time{}
					report("waiting")
					break
				}
				detail = ""
				report("starting")
				m, rel, err := s.startMachined(ctx, ext)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					if _, w, _ := s.probeCladefs(ctx); w != "" {
						detail, backoff, retryAt = w, 0, time.Time{}
						report("waiting")
						break
					}
					failed("start machined", err)
					report("error")
					break
				}
				mach, release, machAdopted = m, rel, false
				startCladefsWatch(m.cladefsSocket)
				s.removeOwnBucket()
				s.removeLegacyCladefs()
			}
			fallthrough
		case work == nil:
			if machAdopted {
				machAdopted = false
				if w := s.adoptWorker(watchCtx, poll); w != nil {
					work, since = w, time.Now()
					s.Log.Info("macworker: adopted running worker", "pid", w.pidNum)
					report("running")
					break
				}
			}
			if !mach.externalCladefs {
				// A legacy embedded-cladefsd machined with no worker beside it:
				// stop it right away and let the next iteration attach to
				// CladeFS.app (or wait for it).
				s.Log.Warn("macworker: stopping legacy embedded machined with no worker", "pid", mach.pidNum)
				stopAll(false)
				continue
			}
			if err := s.Paths.ensureConfig(mach.bucket, mach.kernel, mach.secrets); err != nil {
				failed("configure the worker", err)
				report("error")
				break
			}
			w, err := s.start(ctx, "worker", filepath.Join(s.Paths.Logs, "worker.log"),
				filepath.Join(s.Paths.Base, "worker.pid"), s.Exe, nil, "serve", s.Paths.Worker)
			if err != nil {
				failed("start the worker", err)
				report("error")
				break
			}
			work, since, configured = w, time.Now(), mach
			report("running")
		default:
			// Up a while: the next failure backs off from the start.
			if time.Since(since) > time.Minute {
				backoff = 0
			}
			report("running")
			// A worker it adopted, or one that installed a newer build over
			// itself in place, was started on a config an older daemon wrote:
			// it reads this one as it next starts (its next build).
			if configured != mach && mach.externalCladefs {
				if err := s.Paths.ensureConfig(mach.bucket, mach.kernel, mach.secrets); err != nil {
					s.Log.Warn("macworker: configure the running worker's next start", "err", err)
				} else {
					configured = mach
				}
			}
			why := machinedOutdated(mach, release, s.wantRelease())
			if why != "" {
				// Never tear down a running legacy embedded machined (or a
				// running release upgrade) before CladeFS.app is actually
				// serving — otherwise upgrading hotbed on a Mac without
				// CladeFS.app takes a working node offline into "waiting".
				if _, waitWhy, err := s.probeCladefs(ctx); err != nil || waitWhy != "" {
					if !mach.externalCladefs {
						// Reset deferral so once CladeFS.app becomes ready,
						// active VMs still get a full deferral window.
						deferredSince = time.Time{}
					}
					break
				}
				if s.machinedUpgradeDue(ctx, &deferredSince, why) {
					if s.Machined == "" {
						if _, err := s.ensureRelease(ctx); err != nil {
							s.Log.Warn("macworker: prefetch new machined release before upgrade", "want", s.Release.Tag, "err", err)
							break
						}
					}
					stopAll(false)
					continue
				}
			}
		}

		var machDone, workDone chan struct{}
		if mach != nil {
			machDone = mach.done
		}
		if work != nil {
			workDone = work.done
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case why := <-cladefsDown:
			s.Log.Info("macworker: CladeFS.app stopped; stopping worker and machined", "reason", why)
			stopForCladefs(why)
		case <-machDone:
			wasExternal := mach.externalCladefs
			err := endedHow(mach)
			mach = nil
			machAdopted = false
			deferredSince = time.Time{}
			configured = nil
			stopCladefsWatch()
			if wasExternal {
				if _, waitWhy, _ := s.probeCladefs(ctx); waitWhy != "" {
					s.Log.Info("macworker: machined stopped with CladeFS.app", "reason", waitWhy)
					stopForCladefs(waitWhy)
					continue
				}
			}
			// Its machines, the worker's VMs, ended with it: the worker
			// starts again beside the next machined, taking none back.
			failed("machined ended", err)
			if work != nil {
				s.stop(work, cmpOr(s.WorkerStop, 30*time.Second))
				work = nil
			}
		case <-workDone:
			err := endedHow(work)
			work = nil
			if mach != nil && mach.externalCladefs {
				if _, waitWhy, _ := s.probeCladefs(ctx); waitWhy != "" {
					s.Log.Info("macworker: worker stopped with CladeFS.app", "reason", waitWhy)
					stopForCladefs(waitWhy)
					continue
				}
			}
			failed("the worker ended", err)
		}
	}
}

// startMachined starts machined connected to CladeFS.app's external cladefsd
// socket (--cladefs-socket), fetching its release's binaries if needed, and
// returns once machined serves its socket.
func (s *Supervisor) startMachined(ctx context.Context, ext externalCladefs) (*child, string, error) {
	bin, release, kernel := s.Machined, s.wantRelease(), ""
	if bin == "" {
		var err error
		if bin, err = s.ensureRelease(ctx); err != nil {
			return nil, "", err
		}
		release = s.Release.Tag
		kernel = s.Release.KernelPath(s.Paths)
	}
	for _, d := range []string{s.Paths.Machined, s.Paths.Images} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, "", err
		}
	}
	// machined refuses a socket that is there: one a machined left that is
	// not running (stopStale stopped any that was).
	if err := os.Remove(s.Paths.Socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, "", err
	}
	c, err := s.start(ctx, "machined", filepath.Join(s.Paths.Logs, "machined.log"),
		filepath.Join(s.Paths.Machined, "machined.pid"), bin, nil,
		"--socket", s.Paths.Socket, "--images", s.Paths.Images, "--state", s.Paths.State,
		"--cladefs-socket", ext.socket)
	if err != nil {
		return nil, "", err
	}
	sec := ext.secrets
	c.externalCladefs = true
	c.cladefsSocket = ext.socket
	c.bucket = ext.bucket
	c.secrets = &sec
	c.kernel = kernel

	wait := time.NewTicker(20 * time.Millisecond)
	defer wait.Stop()
	for {
		if _, err := os.Stat(s.Paths.Socket); err == nil {
			_ = os.WriteFile(s.machinedReleasePath(), []byte(release+"\n"), 0o600)
			return c, release, nil
		}
		select {
		case <-c.done:
			return nil, "", fmt.Errorf("machined ended before serving: %v", endedHow(c))
		case <-ctx.Done():
			s.stop(c, cmpOr(s.MachinedStop, 90*time.Second))
			return nil, "", ctx.Err()
		case <-wait.C:
		}
	}
}

func (s *Supervisor) ensureRelease(ctx context.Context) (string, error) {
	ctrlBase, authHC := s.controllerArtifactClient()
	return s.Release.EnsureFrom(ctx, s.Paths, s.HTTP, ctrlBase, authHC)
}

// controllerArtifactClient resolves the joined controller's base URL and an
// authenticated HTTP client so macOS machined binaries and kernels can be
// downloaded directly from the controller's R2-backed /artifacts/cladefs/
// route without touching GitHub.
func (s *Supervisor) controllerArtifactClient() (string, *http.Client) {
	cfg, err := statedir.Load(s.Paths.Worker)
	if err != nil || cfg.Worker == nil || strings.TrimSpace(cfg.Worker.Controller) == "" {
		return "", nil
	}
	w := cfg.Worker
	base, err := api.ControllerBaseURL(w.Controller)
	if err != nil {
		return "", nil
	}
	var baseClient http.Client
	if s.HTTP != nil {
		baseClient = *s.HTTP
	} else {
		baseClient = http.Client{Timeout: 10 * time.Minute}
	}
	baseClient.Transport = api.AuthRoundTripper(baseClient.Transport, w.Token, w.NodeID, w.Host)
	return base, &baseClient
}

func (s *Supervisor) machinedReleasePath() string {
	return filepath.Join(s.Paths.Machined, "machined.release")
}

func (s *Supervisor) wantRelease() string {
	if s.Machined != "" {
		if s.Release.Tag != "" {
			return s.Release.Tag
		}
		return "local"
	}
	return s.Release.Tag
}

// machinedUpgradeDue says whether machined, outdated as why says, is to stop
// now: once none of its VMs runs, or once it has waited MachinedMaxDefer for
// them since *deferredSince, which the first wait sets.
func (s *Supervisor) machinedUpgradeDue(ctx context.Context, deferredSince *time.Time, why string) bool {
	idle, err := s.isMachinedIdle(ctx)
	if err == nil && idle {
		s.Log.Info("macworker: upgrading machined while no VMs run", "why", why)
		return true
	}
	first := deferredSince.IsZero()
	if first {
		*deferredSince = time.Now()
	}
	maxDefer := cmpOr(s.MachinedMaxDefer, DefaultMachinedMaxDefer)
	if waited := time.Since(*deferredSince); waited >= maxDefer {
		s.Log.Warn("macworker: machined upgrade deferral cap reached; stopping its VMs to upgrade",
			"why", why, "deferred_for", waited, "idle_err", err)
		return true
	}
	if first {
		if err != nil {
			s.Log.Warn("macworker: check machined idle before upgrade", "why", why, "err", err)
		} else {
			s.Log.Info("macworker: deferring machined upgrade while VMs run", "why", why, "max", maxDefer)
		}
	}
	return false
}

func (s *Supervisor) isMachinedIdle(ctx context.Context) (bool, error) {
	if s.MachinedIdle != nil {
		return s.MachinedIdle(ctx)
	}
	return defaultMachinedIdle(ctx, s.Paths.Socket)
}

func defaultMachinedIdle(ctx context.Context, socket string) (bool, error) {
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	conn, err := grpc.NewClient("passthrough:///machined",
		grpc.WithContextDialer(dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return false, err
	}
	defer conn.Close()
	got, err := machinedv1.NewMachinedClient(conn).ListMachines(dctx, &machinedv1.ListMachinesRequest{})
	if err != nil {
		return false, err
	}
	for _, m := range got.GetMachines() {
		switch m.GetStatus().GetState() {
		case machinedv1.MachineState_MACHINE_STATE_STARTING,
			machinedv1.MachineState_MACHINE_STATE_RUNNING,
			machinedv1.MachineState_MACHINE_STATE_SUSPENDED,
			machinedv1.MachineState_MACHINE_STATE_STOPPING:
			return false, nil
		}
	}
	return true, nil
}

// adoptMachined reconnects to a live machined handed off by a prior daemon so
// active VMs survive daemon upgrades and restarts.
func (s *Supervisor) adoptMachined(watchCtx context.Context, poll time.Duration) (*child, string) {
	pidPath := filepath.Join(s.Paths.Machined, "machined.pid")
	pid, args, ok := liveProcess(pidPath, s.Paths.Socket)
	if !ok {
		return nil, ""
	}
	if _, err := os.Stat(s.Paths.Socket); err != nil {
		return nil, ""
	}
	rel := s.adoptedMachinedRelease(args)
	if err := lowerProcessPriority(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
		s.Log.Debug("macworker: lower adopted machined priority", "pid", pid, "err", err)
	}
	c := watchAdopted(watchCtx, "machined", pid, pidPath, filepath.Join(s.Paths.Logs, "machined.log"), poll)
	if sock := s.Paths.cladefsAppSocket(); sock != "" && strings.Contains(args, "--cladefs-socket "+sock) {
		c.externalCladefs = true
		c.cladefsSocket = sock
	}
	return c, rel
}

// machinedOutdated says why mach, of release, is to make way for another:
// a legacy embedded-cladefsd machined moving onto CladeFS.app, or one of
// release != want; "" if it is current.
func machinedOutdated(mach *child, release, want string) string {
	switch {
	case !mach.externalCladefs:
		return "it runs an embedded cladefsd instead of sharing CladeFS.app"
	case want != "" && release != want:
		return fmt.Sprintf("it runs release %s, not %s", release, want)
	}
	return ""
}

func (s *Supervisor) adoptedMachinedRelease(args string) string {
	if b, err := os.ReadFile(s.machinedReleasePath()); err == nil {
		if rel := strings.TrimSpace(string(b)); rel != "" {
			return rel
		}
	}
	// Backwards compatibility with daemons that ran before machined.release was
	// written: the binary path is <Machined>/bin/<release>/machined.
	prefix := filepath.Join(s.Paths.Machined, "bin") + string(filepath.Separator)
	if _, after, ok := strings.Cut(args, prefix); ok {
		if rel, _, ok := strings.Cut(after, string(filepath.Separator)); ok && rel != "" {
			return rel
		}
	}
	return s.wantRelease()
}

// adoptWorker reconnects to a live worker handed off beside an adopted
// machined so active commands, shells, and base freshens suffer no disconnect.
func (s *Supervisor) adoptWorker(watchCtx context.Context, poll time.Duration) *child {
	pidPath := filepath.Join(s.Paths.Base, "worker.pid")
	pid, _, ok := liveProcess(pidPath, s.Paths.Worker)
	if !ok {
		return nil
	}
	if err := lowerProcessPriority(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
		s.Log.Debug("macworker: lower adopted worker priority", "pid", pid, "err", err)
	}
	return watchAdopted(watchCtx, "worker", pid, pidPath, filepath.Join(s.Paths.Logs, "worker.log"), poll)
}

func liveProcess(pidPath, wantArg string) (int, string, bool) {
	b, err := os.ReadFile(pidPath)
	if err != nil {
		return 0, "", false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 || syscall.Kill(pid, 0) != nil {
		return 0, "", false
	}
	out, err := exec.Command("/bin/ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, "", false
	}
	args := strings.TrimSpace(string(out))
	if args == "" || !strings.Contains(args, wantArg) {
		return 0, "", false
	}
	return pid, args, true
}

func watchAdopted(watchCtx context.Context, name string, pid int, pidPath, logPath string, poll time.Duration) *child {
	c := &child{name: name, pidNum: pid, pidFile: pidPath, done: make(chan struct{}), log: logPath}
	interval := min(poll, 250*time.Millisecond)
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-t.C:
				if syscall.Kill(pid, 0) != nil {
					c.err = errors.New("exited")
					close(c.done)
					return
				}
			}
		}
	}()
	return c
}

// start starts name's process, its output appended to logPath and its pid
// recorded in pidPath, after stopping any process of its a daemon that died
// left running.
func (s *Supervisor) start(_ context.Context, name, logPath, pidPath, bin string, env []string, args ...string) (*child, error) {
	stopStale(pidPath, filepath.Base(bin), s.Log)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return nil, err
	}
	if info, err := os.Stat(logPath); err == nil && info.Size() > maxLogBytes {
		_ = os.Rename(logPath, logPath+".1")
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(log, "--- %s: starting %s %s\n", time.Now().UTC().Format(time.RFC3339), bin, strings.Join(args, " "))
	// Not the daemon's context: the Supervisor stops it, with SIGTERM
	// first, as the daemon stops.
	execBin, execArgs := wrapLowPriorityCommand(bin, args)
	cmd := exec.Command(execBin, execArgs...)
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdout, cmd.Stderr = log, log
	// Its own process group: a signal to the daemon's (a terminal's ^C)
	// leaves it to the Supervisor to stop.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		log.Close()
		return nil, err
	}
	if err := lowerProcessPriority(cmd.Process.Pid); err != nil && !errors.Is(err, syscall.ESRCH) {
		s.Log.Debug("macworker: lower process priority", "process", name, "pid", cmd.Process.Pid, "err", err)
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600); err != nil {
		s.Log.Warn("macworker: record a pid", "process", name, "err", err)
	}
	c := &child{name: name, pidNum: cmd.Process.Pid, cmd: cmd, pidFile: pidPath, done: make(chan struct{}), log: logPath}
	go func() {
		c.err = cmd.Wait()
		log.Close()
		close(c.done)
	}()
	s.Log.Info("macworker: started", "process", name, "pid", cmd.Process.Pid)
	return c, nil
}

// stop stops c: SIGTERM, then SIGKILL if it takes longer than grace.
func (s *Supervisor) stop(c *child, grace time.Duration) {
	_ = syscall.Kill(c.pidNum, syscall.SIGTERM)
	select {
	case <-c.done:
	case <-time.After(grace):
		s.Log.Warn("macworker: killing a process that did not stop", "process", c.name, "grace", grace)
		_ = syscall.Kill(c.pidNum, syscall.SIGKILL)
		<-c.done
	}
	_ = os.Remove(c.pidFile)
	if c.name == "machined" {
		_ = os.Remove(s.machinedReleasePath())
	}
	s.Log.Info("macworker: stopped", "process", c.name, "how", c.err)
}

// stopStale kills the process pidPath names if it still runs comm: one a
// daemon that died left behind, which would hold the worker's ports or
// machined's state.
func stopStale(pidPath, comm string, log *slog.Logger) {
	b, err := os.ReadFile(pidPath)
	if err != nil {
		return
	}
	defer os.Remove(pidPath)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return
	}
	out, err := exec.Command("/bin/ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil || filepath.Base(strings.TrimSpace(string(out))) != comm {
		return
	}
	log.Warn("macworker: stopping a process a daemon before left running", "pid", pid, "comm", comm)
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for range 300 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// endedHow is how c ended, with its log's last lines.
func endedHow(c *child) error {
	err := c.err
	if err == nil {
		err = errors.New("exited 0")
	}
	if tail := logTail(c.log, 1024); tail != "" {
		return fmt.Errorf("%w; its log (%s) ends:\n%s", err, c.log, tail)
	}
	return err
}

func logTail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > n {
		_, _ = f.Seek(-n, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	return string(bytes.TrimSpace(b))
}

func cmpOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
