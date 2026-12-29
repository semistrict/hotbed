// Package worker is a node that runs work for the cluster: it keeps warm
// bases of the cluster's repos, forks them into workspaces, and runs
// agents' commands in them.
package worker

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"golang.org/x/sync/errgroup"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cfauth"
	"github.com/semistrict/hotbed/internal/daemonlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/httpx"
	"github.com/semistrict/hotbed/internal/inspect"
	"github.com/semistrict/hotbed/internal/profiler"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/version"
	"github.com/semistrict/hotbed/internal/vm"
)

// JoinOptions are how a new worker will run.
type JoinOptions struct {
	Dir            string
	Controller     string
	User           string
	UnitProperties []string
	Slice          string
	Token          string
}

// JoinResult describes a worker that joined.
type JoinResult struct {
	ClusterID  string   `json:"clusterId"`
	Dir        string   `json:"dir"`
	Controller string   `json:"controller"`
	Storage    string   `json:"storage"`
	User       string   `json:"user"`
	Node       string   `json:"node"`
	Next       []string `json:"next"`
}

// Check verifies a machine can be a worker and says which storage it has.
type Check func(ctx context.Context, o JoinOptions) (storage string, err error)

// lookupOSUser resolves a host username; swapped in tests to cover non-"root"
// accounts that resolve to uid 0 or gid 0.
var lookupOSUser = user.Lookup

// resolveCommandUser looks up the Unix user commands run as and rejects
// missing accounts or accounts resolving to uid 0 or gid 0.
func resolveCommandUser(name string) (uid, gid int, err error) {
	if name == "" {
		return 0, 0, api.Errorf(api.CodeInvalidArgs, "command user is required").
			WithSuggestion("pass a non-root user with --user")
	}
	u, err := lookupOSUser(name)
	if err != nil {
		return 0, 0, api.Errorf(api.CodeInvalidArgs, "no user %q to run commands as", name)
	}
	uid, err = strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("parse uid %q for user %q: %w", u.Uid, name, err)
	}
	gid, err = strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("parse gid %q for user %q: %w", u.Gid, name, err)
	}
	if uid == 0 {
		return 0, 0, api.Errorf(api.CodeInvalidArgs, "command user %q resolves to uid 0 (root); commands must run as a non-root user", name).
			WithSuggestion("pass a non-root user with --user")
	}
	if gid == 0 {
		return 0, 0, api.Errorf(api.CodeInvalidArgs, "command user %q resolves to gid 0 (root); commands must run as a non-root user", name).
			WithSuggestion("pass a non-root user with --user")
	}
	return uid, gid, nil
}

// CheckMachine is the real Check: Linux (as root) or macOS (non-root), a
// non-root user to run commands as, and a writable state directory. Workspaces
// live in VMs on cladefs, so the state directory works on any filesystem.
func CheckMachine(_ context.Context, o JoinOptions) (string, error) {
	switch runtime.GOOS {
	case "linux":
		if os.Geteuid() != 0 {
			return "", api.Errorf(api.CodeInvalidArgs, "a worker runs as root, to start VMs and systemd units").
				WithSuggestion("run it with sudo; commands still run as --user")
		}
		if o.Slice != "" {
			if err := unit.CheckSlice(o.Slice); err != nil {
				return "", api.Errorf(api.CodeInvalidArgs, "%v", err)
			}
		}
	case "darwin":
		// A Mac's worker runs as its user: every command is a VM of
		// machined's, which needs no root (internal/macworker).
		if os.Geteuid() == 0 {
			return "", api.Errorf(api.CodeInvalidArgs, "a macOS worker runs as the Mac's user, not root").
				WithSuggestion("run it without sudo")
		}
	default:
		return "", api.Errorf(api.CodePlatformNotSupported, "workers need Linux or macOS; this is %s", runtime.GOOS).
			WithSuggestion("run the controller or the client here, and workers on Linux machines or Macs")
	}
	if _, _, err := resolveCommandUser(o.User); err != nil {
		return "", err
	}
	if err := os.MkdirAll(o.Dir, 0o755); err != nil {
		return "", err
	}
	return "cladefs", nil
}

// runtimeEnabled says cfg enables the required VM + cladefs runtime.
func runtimeEnabled(cfg statedir.WorkerConfig) bool {
	return vmEnabled(cfg)
}

// workerBaseSpec is the OS base image the worker's VM workspaces start from.
// Its build user is part of its key, and so of every project base's: in a VM
// the user is always the guest's own (baseimage.Spec's default, hotbed, uid
// 1000), so nodes of an arch share their bases whatever user their worker runs
// as (a cloud node's worker running as uid 1001 once built every base from
// nothing beside ubu1's uid 1000).
func workerBaseSpec(_ statedir.WorkerConfig, _, _ int) baseimage.Spec {
	return baseimage.Spec{}
}

// vmEnabled says cfg runs workspaces in VMs on cladefs.
func vmEnabled(cfg statedir.WorkerConfig) bool { return cfg.VM != nil && cfg.VM.Enabled }

// refreshControllerConfig fetches the controller's effective config for
// this worker and caches it in dir, as a heartbeat does.
func refreshControllerConfig(ctx context.Context, cluster hotbedv1connect.ClusterServiceClient, dir, hostname string) (*pb.WorkerConfig, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := cluster.GetWorkerConfig(cctx, &pb.GetWorkerConfigRequest{Node: hostname})
	if err != nil {
		return nil, err
	}
	fresh := resp.GetEffective()
	if err := SaveControllerConfig(dir, fresh); err != nil {
		return nil, err
	}
	return fresh, nil
}

// Join makes o.Dir the state directory of a worker in the cluster that the
// controller at o.Controller runs.
func Join(ctx context.Context, o JoinOptions, hc *http.Client, check Check) (JoinResult, error) {
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return JoinResult{}, err
	}
	o.Dir = dir
	if !api.IsRemoteURL(o.Controller) {
		return JoinResult{}, api.Errorf(api.CodeInvalidArgs, "the controller is a URL (https://...): %q is none", o.Controller)
	}
	controller, err := api.ControllerAddr(o.Controller)
	if err != nil {
		return JoinResult{}, err
	}
	if _, _, err := resolveCommandUser(o.User); err != nil {
		return JoinResult{}, err
	}
	if err := statedir.Prepare(dir); err != nil {
		return JoinResult{}, err
	}
	kind, err := check(ctx, o)
	if err != nil {
		return JoinResult{}, err
	}
	// The node's own ID and name, which the controller binds its worker
	// token to.
	nodeID, err := newNodeID()
	if err != nil {
		return JoinResult{}, err
	}
	host := hostName()
	cluster, _, err := api.Controller(controller, hc, api.AuthInterceptor(o.Token, nodeID, host))
	if err != nil {
		return JoinResult{}, err
	}
	joined, err := cluster.Join(ctx, &pb.JoinRequest{})
	if err != nil {
		return JoinResult{}, api.FromConnect(err)
	}
	workerToken := o.Token
	if joined.WorkerToken != "" {
		workerToken = joined.WorkerToken
	}
	cfg := statedir.WorkerConfig{
		ClusterID: joined.ClusterId, Controller: controller, User: o.User,
		UnitProperties: o.UnitProperties, Slice: o.Slice, ControllerNodeID: "cf:" + joined.ClusterId,
		Token: workerToken, NodeID: nodeID, Host: host,
	}
	if err := statedir.Commit(dir, statedir.Config{Worker: &cfg}); err != nil {
		return JoinResult{}, err
	}
	return JoinResult{
		ClusterID: joined.ClusterId, Dir: dir, Controller: controller, Storage: kind, User: o.User,
		Node: joined.Node.GetHostname(), Next: []string{"sudo hotbed serve " + dir},
	}, nil
}

// Run runs the worker in dir until ctx ends: the engine, the server the
// controller calls, and the reports to the controller.
func Run(ctx context.Context, dir string, cfg statedir.WorkerConfig, hc *http.Client) error {
	uid, gid, err := resolveCommandUser(cfg.User)
	if err != nil {
		return err
	}
	if !api.IsRemoteURL(cfg.Controller) {
		return api.Errorf(api.CodeInvalidArgs, "this worker joined a controller by host name (%s), which is retired", cfg.Controller).
			WithSuggestion("join the Cloudflare controller: hotbed worker init https://...")
	}
	ctrlBaseURL, err := api.ControllerBaseURL(cfg.Controller)
	if err != nil {
		return err
	}
	if cfg.NodeID == "" || cfg.Host == "" || cfg.ControllerNodeID == "" {
		return api.Errorf(api.CodeInvalidArgs, "this worker's %s records no node ID, host or controller node: it joined before workers named themselves", statedir.Path(dir)).
			WithSuggestion("join again: hotbed worker init " + cfg.Controller)
	}

	dlogs, err := daemonlog.Open(filepath.Join(dir, "daemon-logs"), daemonlog.DefaultConfig())
	if err != nil {
		return err
	}
	restoreLogs := daemonlog.Install(dlogs)
	defer func() {
		restoreLogs()
		_ = dlogs.Close()
	}()

	self := httpx.Peer{NodeID: cfg.NodeID, Hostname: cfg.Host, Login: cfg.Owner}
	if hc == nil {
		hc = api.NewResilientHTTPClient(60 * time.Second)
	} else if hc.Transport == nil {
		cloned := *hc
		cloned.Transport = api.NewResilientTransport(nil)
		hc = &cloned
	}
	var ctrlInterceptors []connect.ClientInterceptor
	if cfg.Token != "" {
		ctrlInterceptors = append(ctrlInterceptors, api.AuthInterceptor(cfg.Token, self.NodeID, self.Hostname))
	}
	cluster, _, err := api.Controller(cfg.Controller, hc, ctrlInterceptors...)
	if err != nil {
		return err
	}
	// Flush any final logs emitted during shutdown/upgrade teardown (after
	// eng.Close(), vmb.Close(), and prof.Stop() run via later defers, and
	// before dlogs.Close() runs via the earlier defer). Zero-RPC no-op when empty.
	defer (&logPusher{logs: dlogs, cluster: cluster, clusterID: cfg.ClusterID}).flush(context.Background())
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	// A binary takes longer than an API call's minute over a slow network.
	// Direct GitHub downloads use a clean client with no controller auth headers.
	followTransport := hc.Transport
	if cfg.Token != "" {
		followTransport = api.AuthRoundTripper(followTransport, cfg.Token, self.NodeID, self.Hostname)
	}
	follow := &Follow{
		URL:            ctrlBaseURL,
		Client:         &http.Client{Transport: followTransport, Timeout: 10 * time.Minute},
		DownloadClient: &http.Client{Timeout: 10 * time.Minute},
		Exe:            exe,
		Build:          version.Number(),
	}
	artifacts := &ArtifactStore{
		WorkerDir:      dir,
		ControllerURL:  ctrlBaseURL,
		AuthClient:     follow.Client,
		DownloadClient: follow.DownloadClient,
	}
	cachedRemote, cerr := LoadControllerConfig(dir)
	if cerr != nil {
		slog.Warn("load cached controller worker config failed; using local hotbed.json", "err", cerr)
	}
	effCfg := ApplyCachedArtifacts(artifacts, runtime.GOARCH, MergeWorkerConfig(cfg, cachedRemote), cachedRemote)
	if !runtimeEnabled(effCfg) {
		// The cached config enables no runtime, which a worker cannot serve
		// without, and heartbeats bring the controller's config only once it
		// serves: ask the controller for its config now, so turning a runtime
		// on with hotbed config set reaches a worker that had none.
		if fresh, err := refreshControllerConfig(ctx, cluster, dir, self.Hostname); err != nil {
			slog.Warn("fetch controller worker config for a worker with no runtime failed", "err", err)
		} else {
			cachedRemote = fresh
			effCfg = ApplyCachedArtifacts(artifacts, runtime.GOARCH, MergeWorkerConfig(cfg, cachedRemote), cachedRemote)
		}
	}
	follow.ConfigSync = NewConfigSyncer(dir, cfg, cachedRemote, effCfg, artifacts)

	if !runtimeEnabled(effCfg) {
		return api.Errorf(api.CodePlatformNotSupported, "worker requires the vm + cladefs runtime to be enabled").
			WithSuggestion("enable vm in hotbed.json or via hotbed config set")
	}
	baseSpec := workerBaseSpec(effCfg, uid, gid)
	store := storage.NewDir(dir)
	prof := profiler.NewOTel(profiler.DefaultSampleHz,
		// Nothing but VMs does the work here, and it would cost them all a little
		// at every switch of a vCPU's thread, those of measurements too.
		"a node's own waits are not sampled, only those inside its VMs")
	if err := prof.Start(ctx); err != nil {
		slog.Warn("always-on OpenTelemetry eBPF profiler could not start; continuing without continuous profiling", "err", err)
	}
	defer prof.Stop()

	workSlice := cmp.Or(effCfg.Slice, unit.DefaultSlice)
	var inspector inspect.Linux

	gitInterceptors := append(append([]connect.ClientInterceptor{}, ctrlInterceptors...), api.RideOut(30*time.Second, func(err error) {
		slog.Warn("waiting for controller to mint git token", "err", err)
	}))
	ctrlConn, err := api.Dial(effCfg.Controller, api.DefaultPort, hc, gitInterceptors...)
	if err != nil {
		return err
	}
	gitAuth := hotbedv1connect.NewGitAuthServiceClient(ctrlConn)
	cfAuthClient := hotbedv1connect.NewCloudflareAuthServiceClient(ctrlConn)
	falsimClient := hotbedv1connect.NewFalsimServiceClient(ctrlConn)
	cfAuthHTTP := &http.Client{Transport: followTransport, Timeout: 5 * time.Minute}

	ecfg := EngineConfig{
		Dir: dir, NodeID: self.NodeID, Host: self.Hostname, User: effCfg.User,
		Slice: effCfg.Slice, UnitProperties: effCfg.UnitProperties, Store: store,
		BaseSpec: baseSpec, GitAuth: gitAuth,
		CFAuth: &cfauth.Config{
			ControllerBaseURL: ctrlBaseURL,
			HTTPClient:        cfAuthHTTP,
			Client:            cfAuthClient,
		},
		ControllerURL: ctrlBaseURL,
		FalsimClient:  falsimClient,
		FalsimHTTPClient: cfAuthHTTP,
		Inspector: inspector, Profiler: prof,
		Units: hostUnits(), System: hostSystem(effCfg.Slice),
		DaemonLogs: dlogs, ControllerNodeID: effCfg.ControllerNodeID, RequireController: true,
		Artifacts: artifacts, Freshen: effCfg.Freshen,
		AutoUpgradeSystem: effCfg.AutoUpgradeSystem,
		ManagedHost:       effCfg.ManagedHost,
	}
	if effCfg.Bench != nil {
		ecfg.ScratchDisk = effCfg.Bench.Disk
	}
	if err := EnsureKVMAccess(ctx, cmp.Or(effCfg.VM.VMUser, vm.DefaultVMUser)); err != nil {
		return fmt.Errorf("give machined/Firecracker /dev/kvm: %w", err)
	}
	if err := vm.CheckGuestAddressSpace(); err != nil {
		return fmt.Errorf("the VM runtime cannot run on this host: %w", err)
	}
	if err := reconcileManagedHost(ctx, dir, exe, effCfg.ManagedHost, *effCfg.VM); err != nil {
		return fmt.Errorf("reconcile managed Linux host units: %w", err)
	}
	if updatedRemote, err := ensureLinuxMachined(ctx, cluster, dir, self.Hostname, artifacts, cachedRemote, *effCfg.VM); err != nil {
		return fmt.Errorf("prepare Linux machined service: %w", err)
	} else if updatedRemote != cachedRemote {
		cachedRemote = updatedRemote
		effCfg = ApplyCachedArtifacts(artifacts, runtime.GOARCH, MergeWorkerConfig(cfg, cachedRemote), cachedRemote)
		follow.ConfigSync = NewConfigSyncer(dir, cfg, cachedRemote, effCfg, artifacts)
	}
	vmb, err := OpenVMBackend(ctx, dir, *effCfg.VM, workSlice, "")
	if err != nil {
		return fmt.Errorf("start machined VM backend: %w", err)
	}
	defer vmb.Close()
	if osBaseClient, _, berr := api.Controller(cfg.Controller, &http.Client{Transport: hc.Transport, Timeout: 5 * time.Minute}, ctrlInterceptors...); berr == nil {
		vmb.SetOSBaseImageFetcher(func(ctx context.Context, req *pb.EnsureOSBaseImageRequest) (*pb.CladefsCell, error) {
			req.ClusterId = cfg.ClusterID
			resp, err := osBaseClient.EnsureOSBaseImage(ctx, req)
			if err != nil {
				return nil, err
			}
			return resp.GetCell(), nil
		})
	}
	ecfg.VM = vmb
	slog.Info("machined VM runtime enabled",
		"defaultRuntime", vmb.DefaultRuntime(),
		"peerAddr", effCfg.VM.CladefsPeerAddr,
		"machinedSock", cmp.Or(effCfg.VM.MachinedSock, vm.DefaultLinuxMachinedSock),
	)
	if err := prepareHost(ctx, hostPrep{cfg: cfg, effCfg: effCfg, ecfg: &ecfg, workSlice: workSlice}); err != nil {
		return err
	}
	ecfg.hostBootID, err = hostBootID()
	if err != nil {
		return fmt.Errorf("read host boot ID: %w", err)
	}
	if ecfg.hostBootID == "" {
		return errors.New("empty host boot ID")
	}
	eng, err := NewEngine(ctx, ecfg)
	if err != nil {
		return err
	}
	defer eng.Close()
	if eng.boot.Quarantine != "" {
		// Publish terminal events only. No listener, tunnel, heartbeat or
		// scheduler may accept work until an operator acknowledges the reboot.
		slog.Error(eng.boot.Quarantine, "marker", eng.bootPath())
		p := &pusher{eng: eng, cluster: cluster, clusterID: cfg.ClusterID}
		return keep(ctx, "push events", eng.Kicked(), nil, nil, p.once)
	}

	// Clients reach the worker only through the controller, over the
	// worker's own tunnel to it; on its machine, through its Unix socket too,
	// if it has one, whose file mode says who may connect: its callers are
	// this node itself.
	srv := &http.Server{Handler: Handler(self, eng), ReadHeaderTimeout: 10 * time.Second, Protocols: httpx.Protocols()}
	srv.RegisterOnShutdown(eng.DrainStreams)
	// Serves the shells the controller relays (OpenPipe "ssh").
	shellSrv := NewShellServer(eng)
	eng.SetShellServer(shellSrv)
	var listeners []net.Listener
	if cfg.Socket != "" {
		l, err := listenUnix(cfg.Socket)
		if err != nil {
			return err
		}
		slog.Info("worker listening", "socket", cfg.Socket, "storage", store.Kind())
		listeners = append(listeners, l)
	}

	eng.HoldUntilHeard()
	g, gctx := errgroup.WithContext(ctx)
	for _, l := range listeners {
		g.Go(func() error {
			if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
	}
	g.Go(func() error {
		eng.Run(gctx)
		return nil
	})
	// Its update.ErrRestart ends the others, and Run with it.
	g.Go(func() error {
		return connectWithReset(gctx, eng, cluster, cfg.ClusterID, follow, func() {
			if api.ResetClientTransport(hc) {
				slog.Warn("reset controller HTTP transport after RPC failure")
			}
		})
	})
	g.Go(func() error {
		return Tunnel(gctx, eng, ctrlBaseURL, cfg.Token, self, cfg.ControllerNodeID, cfg.Owner, hc)
	})
	g.Go(func() error {
		<-gctx.Done()
		_ = shellSrv.Close()
		eng.DrainStreams()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	})
	return g.Wait()
}

// listenUnix listens on the Unix socket at path, its owner's alone (0600):
// clients on this machine call the worker there.
func listenUnix(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("remove the worker's old socket: %w", err)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on the worker's socket: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return nil, fmt.Errorf("make the worker's socket its owner's alone: %w", err)
	}
	return l, nil
}

// newNodeID is a new worker's node ID, the controller's name for it: random,
// as no two may share one.
func newNodeID() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "w" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)), nil
}

// hostName is this machine's name, without its domain.
func hostName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "worker"
	}
	h, _, _ = strings.Cut(h, ".")
	return strings.ToLower(h)
}

// Handler serves an engine's WorkspaceService to callers who are all peer:
// the controller over the worker's tunnel, or this node over its Unix socket.
func Handler(peer httpx.Peer, eng *Engine) http.Handler {
	server := httpx.NewServer()
	hotbedv1connect.RegisterWorkspaceServiceHandler(server, &Service{E: eng})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	return httpx.WithStaticPeer(peer, mux)
}
