package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/update"
)

// A client follows the controller's build as workers do: from the
// controller, which keeps it. One on a CI build notices the controller's
// build on every answer (api.BuildHeader) and, after the command it
// ran, starts a detached installer; a dev build is left alone, as someone
// building hotbed runs it. `hotbed upgrade` installs it whatever the client
// runs.

type upgradeCmd struct {
	controllerClient
	Automatic int64 `hidden:""`
}

type upgradeResult struct {
	Build    int64 `json:"build"`
	Upgraded bool  `json:"upgraded"`
	From     int64 `json:"from,omitempty"`
}

func (c *upgradeCmd) Exec(ctx context.Context, d deps) (any, error) {
	if c.Automatic > 0 {
		// The executable may have been replaced since the caller started.
		if d.build == 0 || d.build >= c.Automatic {
			return upgradeResult{Build: d.build}, nil
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
	}
	getBuild := func() (*pb.Build, error) {
		cl, err := c.clients(d.http)
		if err != nil {
			return nil, err
		}
		return cl.cluster.GetBuild(ctx, &pb.GetBuildRequest{Os: runtime.GOOS, Arch: runtime.GOARCH})
	}
	// An explicit check must also work on a read-only installation. Report a
	// missing build or an already-current CLI before touching the executable.
	// If installation is needed, recheck under the lock in case another
	// process installed a later release in the meantime.
	if c.Automatic == 0 {
		b, err := getBuild()
		if err != nil {
			return nil, err
		}
		if d.build > 0 && d.build >= b.Number {
			return upgradeResult{Build: d.build}, nil
		}
	}
	return c.install(ctx, d, c.Automatic == 0, getBuild)
}

// Take the lock before selecting the build to install. Otherwise a delayed response
// could overwrite a newer installation, and each status call during a slow
// download would leave another process waiting on the controller.
func (f controllerClient) install(ctx context.Context, d deps, explicit bool, getBuild func() (*pb.Build, error)) (upgradeResult, error) {
	exe, err := d.exe()
	if err != nil {
		return upgradeResult{}, err
	}
	// A link (~/.local/bin/hotbed) is replaced where it points.
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return upgradeResult{}, err
	}
	// The executable is replaced by rename, so lock a stable sibling. Never
	// unlink it: a waiter could still hold the previous inode. Automatic
	// followers have already answered their caller and can leave the
	// download to another process. An explicit upgrade waits and rechecks.
	lock, err := os.OpenFile(exe+".upgrade.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return upgradeResult{}, err
	}
	defer lock.Close()
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Explicitly unlock before closing: close() alone leaves an flock
			// held while any concurrently forked child hasn't called execve yet.
			defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return upgradeResult{}, err
		}
		if !explicit {
			return upgradeResult{Build: d.build}, nil
		}
		select {
		case <-ctx.Done():
			return upgradeResult{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	b, err := getBuild()
	if err != nil {
		return upgradeResult{}, err
	}
	if d.build > 0 && d.build >= b.Number {
		return upgradeResult{Build: d.build}, nil
	}
	// A long-running process can still be on an older build after another
	// installer has already updated the executable.
	if update.Matches(exe, b.Sha256) {
		return upgradeResult{Build: b.Number}, nil
	}
	downloadURL := b.DownloadUrl
	fromController := downloadURL == ""
	if fromController {
		base, err := api.ControllerBaseURL(f.Controller)
		if err != nil {
			return upgradeResult{}, err
		}
		downloadURL = base + b.Path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return upgradeResult{}, err
	}
	if fromController {
		if err := f.authorize(ctx, d, req.Header); err != nil {
			return upgradeResult{}, err
		}
	}
	resp, err := d.stream.Do(req)
	if err != nil {
		return upgradeResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return upgradeResult{}, api.Errorf(api.CodeInternal, "GET %s: %s", req.URL, resp.Status)
	}
	if err := update.Install(resp.Body, b.Sha256, exe); err != nil {
		return upgradeResult{}, err
	}
	if err := d.reexec(exe, "skills", "install"); err != nil {
		return upgradeResult{}, err
	}
	return upgradeResult{Build: b.Number, Upgraded: true, From: d.build}, nil
}

// reexec runs a binary, its output dropped unless it fails.
func reexec(args ...string) error {
	out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %w: %s", args, err, out)
	}
	return nil
}

// buildSeen records the controller's build and canonical origin from its answers.
type buildSeen struct {
	base    http.RoundTripper
	n       *atomic.Int64
	cockpit cockpit
}

func (b buildSeen) Unwrap() http.RoundTripper { return b.base }

func (b buildSeen) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := b.base.RoundTrip(r)
	if err == nil {
		if b.n != nil {
			if n, perr := strconv.ParseInt(resp.Header.Get(api.BuildHeader), 10, 64); perr == nil && n > 0 {
				b.n.Store(n)
			}
		}
		if origin := resp.Header.Get(api.OriginHeader); origin != "" {
			b.cockpit.setCanonicalBase(origin)
		}
	}
	return resp, err
}

// watchBuild has d's clients record the controller's build in seen (when non-nil)
// and canonical public origin in d.cockpit.
func watchBuild(d deps, seen *atomic.Int64) deps {
	wrap := func(c *http.Client) *http.Client {
		if c == nil {
			return nil
		}
		base := c.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		w := *c
		w.Transport = buildSeen{base: base, n: seen, cockpit: d.cockpit}
		return &w
	}
	d.http, d.stream = wrap(d.http), wrap(d.stream)
	return d
}

// followController must never wait for a controller RPC or download once the
// command has answered (#18284). Even inheriting an output pipe would leave
// the caller waiting for EOF, so the installer owns its own session and log.
func followController(d deps, addr string, seen int64) {
	if d.build == 0 || seen <= d.build {
		return
	}
	if err := launchUpgrade(d, addr, seen); err != nil {
		fmt.Fprintf(d.stderr, "hotbed: could not start background upgrade to build %d: %v; run hotbed upgrade\n", seen, err)
	}
}

func launchUpgrade(d deps, addr string, seen int64) error {
	exe, err := d.exe()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(d.cache, 0700); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(d.cache, "upgrade.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(exe, "upgrade", "--automatic="+strconv.FormatInt(seen, 10))
	cmd.Env = append(os.Environ(), "HOTBED_CONTROLLER="+addr)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stderr = log
	return d.startDetached(cmd)
}

func startDetached(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
