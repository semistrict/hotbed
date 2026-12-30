// Command hotbed is the client that agents use and the worker that runs on
// each machine of a hotbed cluster; the controller is the Cloudflare Worker
// in cf-controller/.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/itchyny/gojq"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cliauth"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/setup"
	"github.com/semistrict/hotbed/internal/version"
	"github.com/semistrict/hotbed/internal/worker"
)

func main() {
	// Internal worker subcommands (e.g. __sync-apply) exit here before anything else.
	worker.Main(os.Args[1:])
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signalContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	h := processHere()
	code := run(ctx, os.Args[1:], deps{
		here:          h,
		http:          api.NewResilientHTTPClient(60 * time.Second),
		stream:        api.NewResilientStreamClient(),
		rideOut:       peerRideOut,
		silence:       api.StreamSilence,
		check:         worker.CheckMachine,
		stdin:         os.Stdin,
		controller:    func() (string, error) { return localController(h.getenv) },
		stdout:        os.Stdout,
		stderr:        os.Stderr,
		cache:         cacheDir(),
		sessionsFile:  defaultSessionsFile(),
		build:         version.Number(),
		exe:           os.Executable,
		reexec:        reexec,
		startDetached: startDetached,
		execve:        syscall.Exec,
	})
	stop()
	os.Exit(code)
}

// run parses args, runs the command they name, and prints its output to
// stdout, recording the call for its session. It returns the exit status.
func run(ctx context.Context, args []string, d deps) int {
	started := time.Now()
	inv, err := parse(args, d.stdout, d.getenv)
	if recordsItsCall(inv.cmd) {
		d.call = beginCall(ctx, d, started, pb.CallClient_CALL_CLIENT_CLI, inv.name, inv.flags)
	}
	code := exitInvalidArgs
	switch {
	case err != nil:
		err = invalidArgs(inv.name, err)
		writeFailure(d.stdout, d.stderr, inv.name, toAPIError(err), inv.opts)
	case inv.exitCode != nil:
		code = *inv.exitCode
	default:
		code, err = execute(ctx, inv, d)
	}
	d.call.end(ctx, code, err)
	return code
}

// execute runs the command inv names, printing its output or why it failed,
// and returns its exit status and that failure.
func execute(ctx context.Context, inv invocation, d deps) (int, error) {
	cmd, name, opts := inv.cmd, inv.name, inv.opts
	fail := func(code int, err error) (int, error) {
		writeFailure(d.stdout, d.stderr, name, toAPIError(err), opts)
		return code, err
	}
	if opts.JQ != "" {
		if _, err := gojq.Parse(opts.JQ); err != nil {
			return fail(exitInvalidArgs, api.Errorf(api.CodeInvalidArgs, "invalid --jq expression: %v", err))
		}
	}
	d.output = opts
	if _, ok := cmd.(*runCmd); ok && d.stderr != nil {
		// Install before clients capture stderr, but only time run startup.
		d.stderr = &runStartup{out: d.stderr}
	}
	if c, ok := cmd.(interface{ callController(addr string, d deps) }); ok {
		addr, err := d.controller()
		if err != nil {
			return fail(exitError, err)
		}
		c.callController(addr, d)
		if d.cockpit, err = newCockpit(addr); err != nil {
			return fail(exitError, err)
		}
		stopSend, err := sendEarlierCalls(ctx, d, addr, name)
		if err != nil {
			return fail(exitError, err)
		}
		defer stopSend()
		d = watchProgress(d)
		if name != "upgrade" {
			var seen atomic.Int64
			d = watchBuild(d, &seen)
			defer func() { followController(d, addr, seen.Load()) }()
		}
	}
	if raw, ok := cmd.(rawCommand); ok {
		code, printed, err := raw.Raw(ctx, d)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return signalExitCode(cancelSignal(ctx)), err
			}
			if printed {
				// The command's output is already on stdout; say what went
				// wrong where it cannot be mistaken for that output.
				ae := toAPIError(err)
				fmt.Fprintf(d.stderr, "hotbed: %v\n", ae)
				if ae.Suggestion != "" && !strings.Contains(ae.Message, ae.Suggestion) {
					fmt.Fprintf(d.stderr, "  %s\n", ae.Suggestion)
				}
				return exitError, err
			}
			return fail(exitError, err)
		}
		return code, nil
	}
	data, err := cmd.Exec(ctx, d)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return signalExitCode(cancelSignal(ctx)), err
		}
		return fail(exitError, err)
	}
	d.cockpit.fill(data)
	if err := writeOutput(d.stdout, name, cmd, data, opts); err != nil {
		return fail(exitError, err)
	}
	return exitOK, nil
}

// cacheDir is where the CLI keeps per-session state, such as wait cursors.
func cacheDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "hotbed")
	}
	return filepath.Join(dir, "hotbed")
}

// localController is the controller this machine's client commands call:
// HOTBED_CONTROLLER, the controller `hotbed worker init` joined it to, or the
// default controller recorded by `hotbed login`.
func localController(getenv func(string) string) (string, error) {
	return localControllerIn(getenv, "", defaultHotbedDir)
}

func localControllerIn(getenv func(string) string, workerDir string, authDir func() (string, error)) (string, error) {
	if addr := getenv("HOTBED_CONTROLLER"); addr != "" {
		return addr, nil
	}
	joined, err := setup.JoinedController(workerDir)
	if err != nil {
		return "", err
	}
	var loginDefault string
	if dir, derr := authDir(); derr == nil {
		loginDefault = cliauth.DefaultController(dir)
	}
	return selectLocalController("", joined, loginDefault)
}

func selectLocalController(envAddr, joined, loginDefault string) (string, error) {
	if envAddr != "" {
		return envAddr, nil
	}
	// Prefer a non-workers.dev login default over a legacy *.workers.dev worker
	// join URL so machines initialized before the custom domain do not keep
	// hitting *.workers.dev when HOTBED_CONTROLLER is unset (#20754).
	if loginDefault != "" && isWorkersDevURL(joined) && !isWorkersDevURL(loginDefault) {
		return loginDefault, nil
	}
	if joined != "" {
		return joined, nil
	}
	if loginDefault != "" {
		return loginDefault, nil
	}
	return "", api.Errorf(api.CodeNotInitialized, "this machine has no controller").
		WithSuggestion("run `hotbed login https://...`, `hotbed worker init CONTROLLER`, or set HOTBED_CONTROLLER")
}

func isWorkersDevURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(u.Hostname()), ".workers.dev")
}

// signalCancelError is the context cause set by signalContext when an OS
// signal terminates the CLI. Its Unwrap returns context.Canceled so callers
// checking errors.Is(err, context.Canceled) keep working.
type signalCancelError struct {
	sig os.Signal
}

func (e *signalCancelError) Error() string { return fmt.Sprintf("received signal %s", e.sig) }
func (e *signalCancelError) Unwrap() error { return context.Canceled }

// signalContext returns a copy of parent that is cancelled with a
// *signalCancelError cause when any of sigs arrives. Calling the returned stop
// function unregisters the signal handler and releases resources.
func signalContext(parent context.Context, sigs ...os.Signal) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, sigs...)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-ch:
			cancel(&signalCancelError{sig: sig})
		case <-done:
		case <-parent.Done():
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
			cancel(nil)
		})
	}
}

// cancelSignal returns the OS signal recorded in context.Cause(ctx), if any.
func cancelSignal(ctx context.Context) os.Signal {
	var se *signalCancelError
	if errors.As(context.Cause(ctx), &se) {
		return se.sig
	}
	return nil
}

// signalExitCode maps a terminating signal to the conventional shell exit
// status (128 + signal number), defaulting to exitInterrupted (130).
func signalExitCode(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok && s > 0 {
		return 128 + int(s)
	}
	return exitInterrupted
}
