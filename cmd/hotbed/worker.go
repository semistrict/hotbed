package main

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cliauth"
	"github.com/semistrict/hotbed/internal/setup"
	"github.com/semistrict/hotbed/internal/t3bridge"
)

type workerCmd struct {
	Setup   workerSetupCmd   `cmd:"" help:"Fully set up this machine from scratch as a self-upgrading hotbed worker (run with sudo or as root on Linux; without sudo on macOS)."`
	Init    workerInitCmd    `cmd:"" help:"Initialize and start a worker node on this machine in ~/.hotbed: directly on Linux; on macOS natively too, every command in a VM of machined's, which hotbed's daemon runs beside the worker."`
	Status  workerStatusCmd  `cmd:"" help:"Show the local worker's state."`
	Start   workerStartCmd   `cmd:"" help:"Start the local worker (its systemd service on Linux; on macOS, the worker and machined, through hotbed's daemon)."`
	Stop    workerStopCmd    `cmd:"" help:"Gracefully stop the local worker (on macOS, machined and its VMs too, until worker start)."`
	Destroy workerDestroyCmd `cmd:"" help:"Stop and remove the local worker setup."`
}

type workerSetupCmd struct {
	Controller        string   `arg:"" optional:"" env:"HOTBED_CONTROLLER" help:"The hotbed server (controller) HTTPS URL (or set HOTBED_CONTROLLER)."`
	Token             string   `env:"HOTBED_TOKEN" help:"Bearer or org join token (hbj_...) for authenticating to the controller. If omitted and not signed in, starts one-time device login."`
	Org               string   `name:"org" help:"Organization ID (org_...) the worker joins, when starting device login."`
	Dir               string   `type:"path" help:"Base directory for worker state (default /var/lib/hotbed on Linux, ~/.hotbed on macOS)."`
	User              string   `help:"Unix user commands run as (Linux default: SUDO_USER, or 'hotbed' created automatically when run as root)."`
	DataDirs          []string `name:"data-dir" help:"Linux: cladefs data root directory (repeatable; default /var/lib/cladefsd)."`
	FormatUnusedDisks bool     `name:"format-unused-disks" help:"Linux: format unused whole block devices as XFS under /mnt/cladefsN and add them to cladefs."`
	SkipPackages      bool     `name:"skip-packages" help:"Linux: skip installing missing OS packages (git, xfsprogs, ca-certificates, curl)."`
	UnitProperties    []string `name:"unit-property" help:"Linux: systemd property every command gets (repeatable)."`
	Slice             string   `help:"Linux: systemd slice commands run in (default hotbed.slice)."`
	Hostname          string   `help:"Linux: the node name to report for a worker already joined that records none."`
	NoStart           bool     `name:"no-start" help:"Set up the worker without starting its services."`
	NoAutoUpgrade     bool     `name:"no-auto-upgrade" help:"Linux: disable automatic background upgrades of machined, firecracker, guest kernel, and managed systemd units."`
	NoLogin           bool     `name:"no-login" help:"Fail if no token or stored login is available instead of starting interactive device login."`
}

func (c *workerSetupCmd) Exec(ctx context.Context, d deps) (any, error) {
	if strings.TrimSpace(c.Controller) == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "controller address is required").
			WithSuggestion("pass the hotbed server URL (`sudo hotbed worker setup https://YOUR-SERVER`) or set HOTBED_CONTROLLER")
	}
	// Check root before starting an interactive browser device login on Linux.
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "setting up a Linux worker requires root privileges").
			WithSuggestion("run with sudo or as root: sudo hotbed worker setup " + c.Controller)
	}
	token := strings.TrimSpace(c.Token)
	if token == "" {
		token = controllerAuthToken(d.getenv, c.Controller)
	}
	if token == "" && !c.NoLogin && !setup.IsJoinedTo(c.Dir, c.Controller) {
		base, err := api.ControllerBaseURL(c.Controller)
		if err != nil {
			return nil, err
		}
		// Only a Mac sets itself up where its user sits; a Linux server prints the URL.
		opener := browserOpener(d, runtime.GOOS != "darwin")
		creds, err := cliauth.LoginDevice(ctx, base, opener, d.stderr, d.http)
		if err != nil {
			return nil, err
		}
		if org := strings.TrimSpace(c.Org); org != "" {
			if creds, err = cliauth.SwitchSession(ctx, base, creds.Session, org, d.http); err != nil {
				return nil, err
			}
		}
		token = creds.Session
	}
	res, err := setup.Provision(ctx, setup.ProvisionOptions{
		Options: setup.Options{
			Controller:     c.Controller,
			Token:          token,
			Dir:            c.Dir,
			User:           c.User,
			UnitProperties: c.UnitProperties,
			Slice:          c.Slice,
			NoStart:        c.NoStart,
			Hostname:       c.Hostname,
			Progress:       d.stderr,
		},
		DataDirs:          c.DataDirs,
		FormatUnusedDisks: c.FormatUnusedDisks,
		SkipPackages:      c.SkipPackages,
		NoAutoUpgrade:     c.NoAutoUpgrade,
	}, cmp.Or(d.stream, d.http), d.check)
	if err != nil || runtime.GOOS != "darwin" || c.NoStart {
		return res, err
	}
	if _, err := (&daemonInstallCmd{daemonCommonFlags: daemonCommonFlags{
		Dir: c.Dir, Debounce: t3bridge.DefaultDebounce, PollInterval: t3bridge.DefaultPollInterval,
	}}).Exec(ctx, d); err != nil {
		return res, fmt.Errorf("install hotbed's daemon, which runs the worker: %w", err)
	}
	res.Next = nil
	return res, nil
}

type workerInitCmd struct {
	Controller     string   `arg:"" optional:"" env:"HOTBED_CONTROLLER" help:"The controller's HTTPS URL (or set HOTBED_CONTROLLER)."`
	Token          string   `env:"HOTBED_TOKEN" help:"Bearer or org join token (hbj_...) for authenticating to a remote HTTPS controller."`
	Dir            string   `type:"path" help:"Base directory for worker state (default ~/.hotbed)."`
	User           string   `help:"Unix user commands run as (default: invoking user)."`
	UnitProperties []string `name:"unit-property" help:"Linux: systemd property every command gets (repeatable)."`
	Slice          string   `help:"Linux: systemd slice commands run in (default hotbed.slice)."`
	Hostname       string   `help:"Linux: the node name to report for a worker already joined that records none."`
	NoStart        bool     `name:"no-start" help:"Set up the worker without leaving it running."`
}

func (c *workerInitCmd) Exec(ctx context.Context, d deps) (any, error) {
	if strings.TrimSpace(c.Controller) == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "controller address is required").
			WithSuggestion("pass the controller as an argument (`hotbed worker init CONTROLLER`) or set HOTBED_CONTROLLER")
	}
	token := strings.TrimSpace(c.Token)
	if token == "" {
		token = controllerAuthToken(d.getenv, c.Controller)
	}
	res, err := setup.Setup(ctx, setup.Options{
		Controller:     c.Controller,
		Token:          token,
		Dir:            c.Dir,
		User:           c.User,
		UnitProperties: c.UnitProperties,
		Slice:          c.Slice,
		NoStart:        c.NoStart,
		Hostname:       c.Hostname,
		Progress:       d.stderr,
	}, cmp.Or(d.stream, d.http), d.check)
	if err != nil || runtime.GOOS != "darwin" || c.NoStart {
		return res, err
	}
	// A Mac's worker and machined run under hotbed's daemon: install it,
	// or reinstall it, to run them.
	if _, err := (&daemonInstallCmd{daemonCommonFlags: daemonCommonFlags{
		Dir: c.Dir, Debounce: t3bridge.DefaultDebounce, PollInterval: t3bridge.DefaultPollInterval,
	}}).Exec(ctx, d); err != nil {
		return res, fmt.Errorf("install hotbed's daemon, which runs the worker: %w", err)
	}
	res.Next = nil
	return res, nil
}

type workerStatusCmd struct {
	Dir string `type:"path" help:"Base directory (default ~/.hotbed)."`
}

func (c *workerStatusCmd) Exec(ctx context.Context, _ deps) (any, error) {
	return setup.GetStatus(ctx, c.Dir)
}

type workerStartCmd struct {
	Dir string `type:"path" help:"Base directory (default ~/.hotbed)."`
}

func (c *workerStartCmd) Exec(ctx context.Context, _ deps) (any, error) {
	return setup.Start(ctx, c.Dir)
}

type workerStopCmd struct {
	Dir string `type:"path" help:"Base directory (default ~/.hotbed)."`
}

func (c *workerStopCmd) Exec(ctx context.Context, _ deps) (any, error) {
	return setup.Stop(ctx, c.Dir)
}

type workerDestroyCmd struct {
	Dir string `type:"path" help:"Base directory (default ~/.hotbed)."`
}

func (c *workerDestroyCmd) Exec(ctx context.Context, d deps) (any, error) {
	return setup.Destroy(ctx, setup.DestroyOptions{
		Dir:      c.Dir,
		Progress: d.stderr,
	})
}
