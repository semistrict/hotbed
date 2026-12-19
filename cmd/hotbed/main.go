// Command hotbed is the client that agents use and the worker that runs on
// each machine of a hotbed cluster; the controller is the Cloudflare Worker
// in cf-controller/.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/itchyny/gojq"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cliauth"
	"github.com/semistrict/hotbed/internal/setup"
	"github.com/semistrict/hotbed/internal/version"
	"github.com/semistrict/hotbed/internal/worker"
)

func main() {
	// Internal worker subcommands (e.g. __sync-apply) exit here before anything else.
	worker.Main(os.Args[1:])
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
// stdout. It returns the exit status.
func run(ctx context.Context, args []string, d deps) int {
	cmd, name, opts, exitCode, err := parse(args, d.stdout, d.getenv)
	if exitCode != nil {
		return *exitCode
	}
	if err != nil {
		writeFailure(d.stdout, d.stderr, name, invalidArgs(name, err), opts)
		return exitInvalidArgs
	}
	if opts.JQ != "" {
		if _, err := gojq.Parse(opts.JQ); err != nil {
			writeFailure(d.stdout, d.stderr, name, api.Errorf(api.CodeInvalidArgs, "invalid --jq expression: %v", err), opts)
			return exitInvalidArgs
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
			writeFailure(d.stdout, d.stderr, name, toAPIError(err), opts)
			return exitError
		}
		c.callController(addr, d)
		if d.cockpit, err = newCockpit(addr); err != nil {
			writeFailure(d.stdout, d.stderr, name, toAPIError(err), opts)
			return exitError
		}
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
				return exitInterrupted
			}
			if printed {
				// The command's output is already on stdout; say what went
				// wrong where it cannot be mistaken for that output.
				fmt.Fprintf(d.stderr, "hotbed: %v\n", toAPIError(err))
				return exitError
			}
			writeFailure(d.stdout, d.stderr, name, toAPIError(err), opts)
			return exitError
		}
		return code
	}
	data, err := cmd.Exec(ctx, d)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return exitInterrupted
		}
		writeFailure(d.stdout, d.stderr, name, toAPIError(err), opts)
		return exitError
	}
	d.cockpit.fill(data)
	if err := writeOutput(d.stdout, name, cmd, data, opts); err != nil {
		writeFailure(d.stdout, d.stderr, name, toAPIError(err), opts)
		return exitError
	}
	return exitOK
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
	addr, err := setup.JoinedController(workerDir)
	if err != nil {
		return "", err
	}
	if addr != "" {
		return addr, nil
	}
	if dir, derr := authDir(); derr == nil {
		if def := cliauth.DefaultController(dir); def != "" {
			return def, nil
		}
	}
	return "", api.Errorf(api.CodeNotInitialized, "this machine has no controller").
		WithSuggestion("run `hotbed login https://...`, `hotbed worker init CONTROLLER`, or set HOTBED_CONTROLLER")
}
