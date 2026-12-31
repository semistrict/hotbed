// Command hotbed-guestd runs inside each workspace Firecracker microVM (either
// as PID 1 or a service), exposing control, interactive shell, TCP proxy, and
// host-bound git-auth bridging over virtio-vsock.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sync/errgroup"

	"github.com/semistrict/hotbed/internal/ci"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/kept"
	"github.com/semistrict/hotbed/internal/profiler"
)

func main() {
	kept.ExitIfInvoked()
	if len(os.Args) > 1 && (os.Args[1] == guestd.EmulateARM64Flag || os.Args[1] == "--inside-arm64") {
		if err := arm64Main(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "hotbed: ARM64 emulation:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == ci.ExecSubcommand {
		os.Exit(ci.RunExecMain(os.Args[2:]))
	}
	var (
		workDir      = flag.String("work-dir", "/work", "workspace root directory")
		stateDir     = flag.String("state-dir", "/run/hotbed-guestd", "runtime state directory for logs and sync bundles")
		listenDir    = flag.String("listen-dir", "", "if set, listen on Unix sockets in this directory instead of AF_VSOCK (for tests)")
		gitAuthSock  = flag.String("git-auth-sock", "/run/hotbed/git-auth/git-cred.sock", "guest Unix socket path bridged to host git-auth over vsock (empty disables)")
		cfAuthAddr   = flag.String("cf-auth-addr", "127.0.0.1:8981", "guest TCP address bridged to host Cloudflare v4 API proxy over vsock (empty disables)")
		progressAddr = flag.String("progress-addr", "127.0.0.1:8982", "guest TCP address bridged to host command progress HTTP server over vsock (empty disables)")
		dockerSock   = flag.String("docker-sock", guestd.DefaultDockerSock, "guest Unix socket path for on-demand socket-activated dockerd (empty disables)")
		nofileFlag   = flag.Uint64("nofile", 0, "RLIMIT_NOFILE soft and hard limit for guestd and spawned commands (0 = HOTBED_NOFILE or default 65536)")
		pid1         = flag.Bool("pid1", false, "mount Linux API filesystems and supervise child when running as PID 1")
		noPID1       = flag.Bool("no-pid1", false, "run server directly without PID 1 supervisor wrapper")
	)
	flag.Parse()

	// The Linux kernel boots PID 1 with a minimal PATH (often missing /usr/bin),
	// which breaks exec.Command("git", ...) in GuestService.Sync and ListFiles/GetFile.
	if p := os.Getenv("PATH"); p == "" || !strings.Contains(p, "/usr/bin") {
		_ = os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	nofile := resolveNofileLimit(*nofileFlag)
	if !*noPID1 && (*pid1 || os.Getpid() == 1) {
		if runPID1Supervisor(log, nofile) {
			return
		}
	}
	if _, err := applyNofileLimit(log, nofile); err != nil {
		log.Warn("set RLIMIT_NOFILE failed", "limit", nofile, "err", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The profiler loads in the background: loading its eBPF programs takes
	// a fraction of a second on bare metal but far longer in a nested
	// VM, and the worker's boot deadline waits on the Health RPC, not on
	// profiling. Until it is loaded, profile queries report it inactive.
	var prof profiler.Profiler
	if *listenDir == "" {
		noWaits := ""
		if os.Getenv("HOTBED_MEASURED") != "" {
			noWaits = "waits are not sampled in a VM booted for a measurement, which it would slow a little"
			_ = os.Unsetenv("HOTBED_MEASURED") // no command's business
		}
		otelProf := profiler.NewOTel(profiler.DefaultSampleHz, noWaits)
		go func() {
			if err := otelProf.Start(ctx); err != nil {
				log.Warn("always-on OpenTelemetry eBPF profiler could not start in guest; continuing without continuous profiling", "err", err)
			}
		}()
		defer otelProf.Stop()
		prof = otelProf
	}

	var dockerMgr *guestd.DockerManager
	if *dockerSock != "" && *listenDir == "" {
		dm, derr := guestd.NewDockerManager(guestd.DockerManagerConfig{
			PublicSock: *dockerSock,
			Logger:     log,
		})
		if derr != nil {
			log.Warn("init on-demand docker manager failed; continuing without docker", "err", derr)
		} else {
			dockerMgr = dm
		}
	}

	srv, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:       *workDir,
		StateDir:      *stateDir,
		Logger:        log,
		Profiler:      prof,
		AllowPowerOff: *listenDir == "",
		BeforeSync: func(sctx context.Context) {
			if dockerMgr != nil {
				dockerMgr.Stop(sctx)
			}
		},
	})
	if err != nil {
		log.Error("init guestd server failed", "err", err)
		os.Exit(1)
	}

	listenPort := func(port uint32) (net.Listener, error) {
		if *listenDir != "" {
			if err := os.MkdirAll(*listenDir, 0o755); err != nil {
				return nil, err
			}
			p := filepath.Join(*listenDir, fmt.Sprintf("port-%d.sock", port))
			_ = os.Remove(p)
			return net.Listen("unix", p)
		}
		return guestd.ListenVsock(port)
	}

	ctrlLn, err := listenPort(guestd.ControlPort)
	if err != nil {
		log.Error("listen control port failed", "port", guestd.ControlPort, "err", err)
		os.Exit(1)
	}
	shellLn, err := listenPort(guestd.ShellPort)
	if err != nil {
		log.Error("listen shell port failed", "port", guestd.ShellPort, "err", err)
		os.Exit(1)
	}
	tcpLn, err := listenPort(guestd.TCPProxyPort)
	if err != nil {
		log.Error("listen tcp proxy port failed", "port", guestd.TCPProxyPort, "err", err)
		os.Exit(1)
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return srv.ServeControl(gctx, ctrlLn) })
	g.Go(func() error { return srv.ServeShell(gctx, shellLn) })
	g.Go(func() error { return srv.ServeTCPProxy(gctx, tcpLn) })

	if *gitAuthSock != "" && *listenDir == "" {
		g.Go(func() error {
			return guestd.StartGitAuthBridge(gctx, *gitAuthSock, func() (net.Conn, error) {
				return guestd.DialVsock(guestd.HostCID, guestd.GitAuthPort)
			})
		})
	}
	if *cfAuthAddr != "" && *listenDir == "" {
		g.Go(func() error {
			return guestd.StartTCPBridge(gctx, *cfAuthAddr, func() (net.Conn, error) {
				return guestd.DialVsock(guestd.HostCID, guestd.CloudflareAuthPort)
			})
		})
	}
	if *progressAddr != "" && *listenDir == "" {
		g.Go(func() error {
			return guestd.StartTCPBridge(gctx, *progressAddr, func() (net.Conn, error) {
				return guestd.DialVsock(guestd.HostCID, guestd.ProgressPort)
			})
		})
	}
	if dockerMgr != nil {
		g.Go(func() error {
			return dockerMgr.Serve(gctx)
		})
	}
	if *listenDir == "" {
		// Provision guest zram swap and systemd-udevd asynchronously once the
		// control plane is listening: allocating zram or loading systemd-udevd +
		// udev rules from cold CladeFS extents can take several seconds and must
		// not block VM boot Health or trip the 30s silent-boot timeout. Running
		// inside PID 2 also avoids racing PID 1's Wait4(-1) reaper.
		go configureGuestZramSwap(log)
		go startGuestUdevd(log)
		g.Go(func() error {
			srv.WatchFileCache(gctx)
			return nil
		})
	}

	log.Info("hotbed-guestd ready",
		"workDir", *workDir,
		"stateDir", *stateDir,
		"listenDir", *listenDir,
		"pid1", os.Getpid() == 1,
	)

	if err := g.Wait(); err != nil {
		log.Error("hotbed-guestd exited with error", "err", err)
		os.Exit(1)
	}
}
