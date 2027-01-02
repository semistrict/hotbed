//go:build linux

package setup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/hostunit"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/update"
	"github.com/semistrict/hotbed/internal/vm"
	"github.com/semistrict/hotbed/internal/worker"
)

const defaultRootCommandUser = "hotbed"

// linuxProvisionEnv injects host-level side effects so Provision can be tested
// end to end without real root privileges, systemd, /dev/kvm, or /etc writes.
type linuxProvisionEnv struct {
	euid                  func() int
	arch                  string
	defaultBaseDir        string
	unitDir               string
	setupHostBin          string
	cladefsDir            string
	cladefsTOML           string
	cladefsEnv            string
	masterKeyFile         string
	machinedImages        string
	machinedSock          string
	installedHotbedBin    string
	defaultGuestdBin      string
	trustRoot             string
	expectedUID           uint32
	kvmDevPath            string
	defaultDataRoot       string
	lookupUser            func(string) (*user.User, error)
	lookupGroup           func(string) (*user.Group, error)
	lookPath              func(string) (string, error)
	run                   func(ctx context.Context, name string, args ...string) (string, error)
	runEnv                func(ctx context.Context, extraEnv []string, name string, args ...string) (string, error)
	chown                 func(path string, uid, gid int) error
	ensureKVM             func(ctx context.Context, vmUser string) error
	ensureUserfaultfd     func(ctx context.Context, username string) error
	checkGuestAddrSpace   func() error
	kernelRelease         func(ctx context.Context) (string, error)
	resolveFallbackBinary func(progress io.Writer) (string, error)
	waitMachinedSocket    func(ctx context.Context, sock string, timeout time.Duration) error
	caBundlePaths         []string
}

func defaultLinuxProvisionEnv() linuxProvisionEnv {
	return linuxProvisionEnv{
		euid:               os.Geteuid,
		arch:               goruntime.GOARCH,
		defaultBaseDir:     DefaultLinuxSystemDir,
		unitDir:            systemdUnitDir,
		setupHostBin:       hostunit.DefaultSetupHostBin,
		cladefsDir:         "/etc/cladefs",
		cladefsTOML:        hostunit.DefaultCladefsTOML,
		cladefsEnv:         hostunit.DefaultCladefsEnv,
		masterKeyFile:      hostunit.DefaultMasterKeyFile,
		machinedImages:     vm.DefaultLinuxMachinedImages,
		machinedSock:       vm.DefaultLinuxMachinedSock,
		installedHotbedBin: installedServiceBin,
		defaultGuestdBin:   vm.DefaultGuestdBin,
		trustRoot:          "/",
		expectedUID:        0,
		kvmDevPath:         "/dev/kvm",
		defaultDataRoot:    "/var/lib/cladefsd",
		lookupUser:         user.Lookup,
		lookupGroup:        user.LookupGroup,
		lookPath:           exec.LookPath,
		run:                runCmd,
		runEnv:             runCmdEnv,
		chown:              chownPath,
		ensureKVM:          worker.EnsureKVMAccess,
		ensureUserfaultfd:  worker.EnsureUserfaultfdAccess,
		checkGuestAddrSpace: vm.CheckGuestAddressSpace,
		kernelRelease: func(ctx context.Context) (string, error) {
			out, err := runCmd(ctx, "uname", "-r")
			return strings.TrimSpace(out), err
		},
		resolveFallbackBinary: resolveLinuxServiceBinary,
		waitMachinedSocket:    waitUnixSocket,
		caBundlePaths: []string{
			"/etc/ssl/certs/ca-certificates.crt",
			"/etc/pki/tls/certs/ca-bundle.crt",
			"/etc/ssl/ca-bundle.pem",
		},
	}
}

// Provision fully sets up a fresh Linux machine from scratch as a hotbed
// worker with machined, Firecracker, guest kernel, hotbed-guestd, cladefs
// secrets, systemd units, and automatic zero-intervention upgrades.
func Provision(ctx context.Context, o ProvisionOptions, hc *http.Client, check worker.Check) (Result, error) {
	return provisionLinux(ctx, o, hc, check, defaultLinuxProvisionEnv())
}

func provisionLinux(
	ctx context.Context,
	o ProvisionOptions,
	hc *http.Client,
	check worker.Check,
	env linuxProvisionEnv,
) (Result, error) {
	if env.euid() != 0 {
		return Result{}, api.Errorf(api.CodeInvalidArgs, "setting up a Linux worker requires root privileges").
			WithSuggestion("run with sudo or as root: sudo hotbed worker setup " + o.Controller)
	}
	controller, err := api.ControllerAddr(o.Controller)
	if err != nil {
		return Result{}, err
	}
	ctrlBaseURL, err := api.ControllerBaseURL(controller)
	if err != nil {
		return Result{}, err
	}

	baseDir := strings.TrimSpace(o.Dir)
	if baseDir == "" {
		baseDir = env.defaultBaseDir
	} else {
		baseDir, err = ResolveDir(baseDir)
		if err != nil {
			return Result{}, err
		}
	}
	stateDir := filepath.Join(baseDir, "worker")

	if !o.SkipPackages {
		if err := ensureLinuxPackages(ctx, o.Progress, env); err != nil {
			return Result{}, err
		}
	}

	if err := checkLinuxVirtualization(env); err != nil {
		return Result{}, err
	}

	var warnings []string
	if rel, err := env.kernelRelease(ctx); err == nil && rel != "" && kernelOlderThan(rel, 6, 9) {
		msg := fmt.Sprintf("host kernel %s is older than 6.9 (pidfs); on Ubuntu 24.04 run `sudo apt-get install -y linux-generic-hwe-24.04 && sudo reboot` for full cladefsd memory-mapping support", rel)
		warnings = append(warnings, msg)
		progressf(o.Progress, "warning: %s", msg)
	}

	// Ensure cladefsd system user and KVM access.
	cladefsUser, err := ensureSystemUser(ctx, vm.DefaultVMUser, o.Progress, env)
	if err != nil {
		return Result{}, err
	}
	cladefsUID, err := strconv.Atoi(cladefsUser.Uid)
	if err != nil {
		return Result{}, fmt.Errorf("parse %s uid %q: %w", vm.DefaultVMUser, cladefsUser.Uid, err)
	}
	cladefsGID, err := strconv.Atoi(cladefsUser.Gid)
	if err != nil {
		return Result{}, fmt.Errorf("parse %s gid %q: %w", vm.DefaultVMUser, cladefsUser.Gid, err)
	}
	if err := env.ensureKVM(ctx, vm.DefaultVMUser); err != nil {
		return Result{}, fmt.Errorf("grant %s /dev/kvm access: %w", vm.DefaultVMUser, err)
	}

	// Resolve and create (if needed) the unprivileged command user.
	username, err := resolveProvisionCommandUser(o.User)
	if err != nil {
		return Result{}, err
	}
	cmdUser, err := ensureCommandUser(ctx, username, o.Progress, env)
	if err != nil {
		return Result{}, err
	}
	if err := env.ensureUserfaultfd(ctx, username); err != nil {
		return Result{}, fmt.Errorf("configure /dev/userfaultfd access for %s: %w", username, err)
	}

	// Prepare data roots (optionally formatting unused whole disks as XFS).
	roots, err := resolveDataRoots(o.DataDirs, env.defaultDataRoot)
	if err != nil {
		return Result{}, err
	}
	if o.FormatUnusedDisks {
		extra, err := formatAndMountUnusedDisks(ctx, o.Progress, env)
		if err != nil {
			return Result{}, err
		}
		roots = appendUniquePaths(roots, extra...)
	}

	progressf(o.Progress, "setting up Linux worker in %s (command user %s, data roots %s)", baseDir, username, strings.Join(roots, ", "))
	if err := prepareProvisionDirs(baseDir, stateDir, cmdUser, roots, cladefsUID, cladefsGID, env); err != nil {
		return Result{}, err
	}

	// Join cluster (idempotent when already joined to the same controller).
	joinRes, err := joinLinuxWorker(ctx, o.Options, stateDir, controller, username, hc, check)
	if err != nil {
		return Result{}, err
	}
	cfg, err := statedir.Load(stateDir)
	if err != nil {
		return Result{}, fmt.Errorf("load worker config after join: %w", err)
	}
	if cfg.Worker == nil {
		return Result{}, api.Errorf(api.CodeInternal, "worker config missing after join")
	}

	// Authenticated controller RPC and HTTP clients using the node-bound worker token.
	rpcHTTP := hc
	if rpcHTTP == nil {
		rpcHTTP = api.NewResilientHTTPClient(60 * time.Second)
	}
	baseTransport := rpcHTTP.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	authTransport := baseTransport
	if cfg.Worker.Token != "" {
		authTransport = api.AuthRoundTripper(baseTransport, cfg.Worker.Token, cfg.Worker.NodeID, cfg.Worker.Host)
	}
	authHTTP := &http.Client{Transport: authTransport, Timeout: 10 * time.Minute}
	cleanHTTP := &http.Client{Transport: baseTransport, Timeout: 10 * time.Minute}

	cluster, _, err := api.Controller(controller, rpcHTTP, api.AuthInterceptor(cfg.Worker.Token, cfg.Worker.NodeID, cfg.Worker.Host))
	if err != nil {
		return Result{}, err
	}

	// Install the controller's CI build of hotbed into /usr/local/bin/hotbed so
	// the worker starts on a CI build and automatically follows future builds.
	binPath, hotbedBuild, buildGuestd, err := installLinuxHotbedBuild(ctx, cluster, ctrlBaseURL, authHTTP, cleanHTTP, o.Progress, env)
	if err != nil {
		return Result{}, err
	}

	// Fetch effective worker config from controller and stage/install machined,
	// Firecracker, guest kernel, and hotbed-guestd.
	progressf(o.Progress, "fetching cluster worker configuration for %s", cfg.Worker.Host)
	cfgResp, err := cluster.GetWorkerConfig(ctx, &pb.GetWorkerConfigRequest{Node: cfg.Worker.Host})
	if err != nil {
		return Result{}, fmt.Errorf("fetch worker config from controller: %w", api.FromConnect(err))
	}
	remoteCfg := cfgResp.GetEffective()
	if err := worker.SaveControllerConfig(stateDir, remoteCfg); err != nil {
		return Result{}, fmt.Errorf("save controller config: %w", err)
	}

	sysCfg := remoteCfg.GetSystem()
	cladefsdBin := cmp.Or(strings.TrimSpace(sysCfg.GetCladefsdBin()), hostunit.DefaultMachinedBin)
	cladefsdSvc := cmp.Or(strings.TrimSpace(sysCfg.GetCladefsdService()), hostunit.DefaultMachinedService)
	fcBin := cmp.Or(strings.TrimSpace(sysCfg.GetFirecrackerBin()), hostunit.DefaultFirecrackerBin)

	artifacts := &worker.ArtifactStore{
		WorkerDir:      stateDir,
		ControllerURL:  ctrlBaseURL,
		AuthClient:     authHTTP,
		DownloadClient: cleanHTTP,
	}

	var cladefsdVer, fcVer, kernelVer string
	var kernelPath, guestdPath string

	if art := sysCfg.GetCladefsd()[env.arch]; art != nil && len(strings.TrimSpace(art.GetSha256())) == 64 {
		progressf(o.Progress, "installing machined (%s %s) to %s", env.arch, cmp.Or(art.GetVersion(), art.GetSha256()[:12]), cladefsdBin)
		staged, err := artifacts.EnsureCladefsd(ctx, env.arch, art)
		if err != nil {
			return Result{}, fmt.Errorf("download machined (%s): %w", env.arch, err)
		}
		if err := worker.SyncFileAtomically(staged, cladefsdBin, art.GetSha256(), 0o755); err != nil {
			return Result{}, fmt.Errorf("install machined to %s: %w", cladefsdBin, err)
		}
		_ = env.chown(cladefsdBin, 0, 0)
		cladefsdVer = cmp.Or(art.GetVersion(), art.GetSha256()[:12])
	} else if _, err := os.Stat(cladefsdBin); err != nil {
		return Result{}, api.Errorf(api.CodeNotInitialized, "cluster worker config names no system.cladefsd.%s and %s is not installed", env.arch, cladefsdBin).
			WithSuggestion(fmt.Sprintf("configure system.cladefsd.%s (url and sha256) with `hotbed config set`", env.arch))
	}

	if art := sysCfg.GetFirecracker()[env.arch]; art != nil && len(strings.TrimSpace(art.GetSha256())) == 64 {
		progressf(o.Progress, "installing firecracker (%s %s) to %s", env.arch, cmp.Or(art.GetVersion(), art.GetSha256()[:12]), fcBin)
		staged, err := artifacts.EnsureFirecracker(ctx, env.arch, art)
		if err != nil {
			return Result{}, fmt.Errorf("download firecracker (%s): %w", env.arch, err)
		}
		if err := worker.SyncFileAtomically(staged, fcBin, art.GetSha256(), 0o755); err != nil {
			return Result{}, fmt.Errorf("install firecracker to %s: %w", fcBin, err)
		}
		_ = env.chown(fcBin, 0, 0)
		fcVer = cmp.Or(art.GetVersion(), art.GetSha256()[:12])
	} else if _, err := os.Stat(fcBin); err != nil {
		return Result{}, api.Errorf(api.CodeNotInitialized, "cluster worker config names no system.firecracker.%s and %s is not installed", env.arch, fcBin).
			WithSuggestion(fmt.Sprintf("configure system.firecracker.%s (url and sha256) with `hotbed config set`", env.arch))
	}

	if kArt := remoteCfg.GetVm().GetKernels()[env.arch]; kArt != nil && len(strings.TrimSpace(kArt.GetSha256())) == 64 {
		progressf(o.Progress, "staging guest kernel (%s %s)", env.arch, cmp.Or(kArt.GetVersion(), kArt.GetSha256()[:12]))
		p, err := artifacts.EnsureKernel(ctx, env.arch, kArt)
		if err != nil {
			return Result{}, fmt.Errorf("download guest kernel (%s): %w", env.arch, err)
		}
		if err := artifacts.SaveActiveKernel(env.arch, p); err != nil {
			return Result{}, fmt.Errorf("record active guest kernel: %w", err)
		}
		kernelPath = p
		kernelVer = cmp.Or(kArt.GetVersion(), kArt.GetSha256()[:12])
	}

	gArt := remoteCfg.GetVm().GetGuestd()[env.arch]
	if gArt == nil || len(strings.TrimSpace(gArt.GetSha256())) != 64 {
		gArt = buildGuestd
	}
	if gArt != nil && len(strings.TrimSpace(gArt.GetSha256())) == 64 {
		progressf(o.Progress, "installing hotbed-guestd (%s %s)", env.arch, cmp.Or(gArt.GetVersion(), gArt.GetSha256()[:12]))
		p, err := artifacts.EnsureGuestd(ctx, env.arch, gArt)
		if err != nil {
			return Result{}, fmt.Errorf("download hotbed-guestd (%s): %w", env.arch, err)
		}
		if err := worker.SyncFileAtomically(p, env.defaultGuestdBin, gArt.GetSha256(), 0o755); err != nil {
			return Result{}, fmt.Errorf("install hotbed-guestd to %s: %w", env.defaultGuestdBin, err)
		}
		_ = env.chown(env.defaultGuestdBin, 0, 0)
		guestdPath = p
	}

	// Fetch cladefs secrets and write /etc/cladefs/{cladefsd.env,master-key,cladefs.toml}.
	if err := configureLinuxCladefs(ctx, cluster, cfg.Worker.ClusterID, roots, cladefsGID, o.Progress, env); err != nil {
		return Result{}, err
	}

	// Persist local VM, managed-host, and auto-upgrade configuration into hotbed.json
	// so the worker starts cleanly without requiring any per-node `hotbed config set`.
	if cfg.Worker.VM == nil {
		cfg.Worker.VM = &statedir.VMConfig{}
	}
	cfg.Worker.VM.Enabled = true
	cfg.Worker.VM.Default = true
	cfg.Worker.VM.MachinedSock = env.machinedSock
	cfg.Worker.VM.MachinedImages = env.machinedImages
	cfg.Worker.VM.CellRoot = hostunit.CellRoots(roots)
	cfg.Worker.VM.FirecrackerBin = fcBin
	cfg.Worker.VM.VMUser = vm.DefaultVMUser
	if kernelPath != "" {
		cfg.Worker.VM.KernelPath = kernelPath
	}
	if guestdPath != "" {
		cfg.Worker.VM.GuestdBin = guestdPath
	}
	cfg.Worker.AutoUpgradeSystem = !o.NoAutoUpgrade
	cfg.Worker.ManagedHost = &statedir.ManagedHostConfig{
		DataRoots:      roots,
		ServiceName:    linuxWorkerService,
		CladefsdBin:    cladefsdBin,
		CladefsdSvc:    cladefsdSvc,
		FirecrackerBin: fcBin,
	}
	if err := statedir.Rewrite(stateDir, cfg); err != nil {
		return Result{}, fmt.Errorf("save worker VM config: %w", err)
	}
	// Keep stateDir owned by root:root and traversable (0711) so cladefsd can
	// open staged artifacts under stateDir/artifacts while hotbed.json stays 0600.
	if err := env.chown(stateDir, 0, 0); err != nil {
		return Result{}, fmt.Errorf("chown %s: %w", stateDir, err)
	}
	if err := os.Chmod(stateDir, 0o711); err != nil {
		return Result{}, fmt.Errorf("chmod %s: %w", stateDir, err)
	}

	// Install managed host script and systemd units.
	progressf(o.Progress, "installing systemd units (%s, %s, %s, %s)", linuxCladefsSlice, cladefsdSvc, linuxWorkerSlice, linuxWorkerService)
	if err := writeFileAtomicOwned(env.setupHostBin, []byte(hostunit.SetupHostScript()), 0o755, 0, 0, env.chown); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", env.setupHostBin, err)
	}
	if err := writeFileAtomicOwned(filepath.Join(env.unitDir, linuxCladefsSlice), []byte(hostunit.SystemdCladefsSlice()), 0o644, 0, 0, env.chown); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", linuxCladefsSlice, err)
	}
	if err := writeFileAtomicOwned(filepath.Join(env.unitDir, linuxWorkerSlice), []byte(hostunit.SystemdWorkerSlice()), 0o644, 0, 0, env.chown); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", linuxWorkerSlice, err)
	}
	machinedUnit := hostunit.SystemdMachinedUnit(hostunit.MachinedUnitOptions{
		Binary:        cladefsdBin,
		Helper:        fcBin,
		Socket:        env.machinedSock,
		ImagesDir:     env.machinedImages,
		StateDir:      vm.DefaultLinuxMachinedState,
		CladefsConfig: env.cladefsTOML,
		EnvFile:       env.cladefsEnv,
		MasterKeyFile: env.masterKeyFile,
		CgroupBase:    vm.DefaultLinuxMachinedCgroupBase,
		DataRoots:     roots,
		SetupHostBin:  env.setupHostBin,
	})
	if err := writeFileAtomicOwned(filepath.Join(env.unitDir, cladefsdSvc), []byte(machinedUnit), 0o644, 0, 0, env.chown); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", cladefsdSvc, err)
	}
	workerUnit := hostunit.SystemdWorkerUnit(binPath, stateDir)
	if err := writeFileAtomicOwned(filepath.Join(env.unitDir, linuxWorkerService), []byte(workerUnit), 0o644, 0, 0, env.chown); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", linuxWorkerService, err)
	}

	meta := LinuxSetupMeta{
		StateDir:    stateDir,
		User:        username,
		Controller:  controller,
		StorageMode: "cladefs",
		ServiceName: linuxWorkerService,
		DataRoots:   roots,
		Managed:     true,
	}
	if err := validateLinuxMeta(meta, baseDir); err != nil {
		return Result{}, fmt.Errorf("invalid setup metadata: %w", err)
	}
	if err := writeTrustedJSONAtomic(linuxMetaPath(baseDir), meta, 0o644); err != nil {
		return Result{}, fmt.Errorf("save setup metadata: %w", err)
	}
	removeLegacyMetaIfRegular(baseDir)

	running, err := applyProvisionSystemdState(ctx, o.NoStart, cladefsdSvc, linuxWorkerService, env.machinedSock, o.Progress, env)
	if err != nil {
		return Result{}, err
	}

	return Result{
		Platform:           "linux",
		Dir:                baseDir,
		StateDir:           stateDir,
		Controller:         controller,
		User:               username,
		Node:               joinRes.Node,
		ClusterID:          joinRes.ClusterID,
		Storage:            "cladefs",
		Running:            running,
		Service:            linuxWorkerService,
		HotbedBuild:        hotbedBuild,
		CladefsdVersion:    cladefsdVer,
		FirecrackerVersion: fcVer,
		KernelVersion:      kernelVer,
		DataRoots:          roots,
		AutoUpgrade:        !o.NoAutoUpgrade,
		Warnings:           warnings,
		Next: []string{
			"hotbed worker status",
			"hotbed nodes",
		},
	}, nil
}

func resolveProvisionCommandUser(explicit string) (string, error) {
	if u := strings.TrimSpace(explicit); u != "" {
		if u == "root" {
			return "", api.Errorf(api.CodeInvalidArgs, "command user cannot be root").
				WithSuggestion("omit --user (defaults to SUDO_USER or 'hotbed') or pass a non-root username")
		}
		return u, nil
	}
	if sudoUser := strings.TrimSpace(os.Getenv("SUDO_USER")); sudoUser != "" && sudoUser != "root" {
		return sudoUser, nil
	}
	return defaultRootCommandUser, nil
}

func ensureSystemUser(ctx context.Context, name string, progress io.Writer, env linuxProvisionEnv) (*user.User, error) {
	if u, err := env.lookupUser(name); err == nil {
		return u, nil
	}
	progressf(progress, "creating system user %s", name)
	if _, err := env.run(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--shell", "/usr/sbin/nologin", name); err != nil {
		return nil, fmt.Errorf("create system user %s: %w", name, err)
	}
	u, err := env.lookupUser(name)
	if err != nil {
		return nil, fmt.Errorf("look up system user %s after creation: %w", name, err)
	}
	return u, nil
}

func ensureCommandUser(ctx context.Context, name string, progress io.Writer, env linuxProvisionEnv) (*user.User, error) {
	u, err := env.lookupUser(name)
	if err != nil {
		progressf(progress, "creating command user %s", name)
		if _, rerr := env.run(ctx, "useradd", "--create-home", "--shell", "/bin/bash", name); rerr != nil {
			return nil, fmt.Errorf("create user %s: %w", name, rerr)
		}
		u, err = env.lookupUser(name)
		if err != nil {
			return nil, fmt.Errorf("look up user %s after creation: %w", name, err)
		}
	}
	if u.Uid == "0" || u.Gid == "0" {
		return nil, api.Errorf(api.CodeInvalidArgs, "command user %q resolves to root (uid=%s gid=%s); commands must run as a non-root user", name, u.Uid, u.Gid)
	}
	return u, nil
}

func ensureLinuxPackages(ctx context.Context, progress io.Writer, env linuxProvisionEnv) error {
	need := false
	for _, bin := range []string{"git", "mkfs.xfs", "curl"} {
		if _, err := env.lookPath(bin); err != nil {
			need = true
			break
		}
	}
	if !need && len(env.caBundlePaths) > 0 {
		hasCA := false
		for _, p := range env.caBundlePaths {
			if _, err := os.Stat(p); err == nil {
				hasCA = true
				break
			}
		}
		if !hasCA {
			need = true
		}
	}
	if !need {
		return nil
	}

	progressf(progress, "installing required packages (git, xfsprogs, ca-certificates, curl)")
	switch {
	case hasCmd(env, "apt-get"):
		aptEnv := []string{"DEBIAN_FRONTEND=noninteractive"}
		if _, err := env.runEnv(ctx, aptEnv, "apt-get", "-o", "DPkg::Lock::Timeout=300", "update", "-qq"); err != nil {
			return fmt.Errorf("apt-get update: %w", err)
		}
		if _, err := env.runEnv(ctx, aptEnv, "apt-get", "-o", "DPkg::Lock::Timeout=300", "install", "-y", "-qq", "git", "xfsprogs", "ca-certificates", "curl"); err != nil {
			return fmt.Errorf("apt-get install: %w", err)
		}
	case hasCmd(env, "dnf"):
		if _, err := env.run(ctx, "dnf", "install", "-y", "-q", "git", "xfsprogs", "ca-certificates", "curl"); err != nil {
			return fmt.Errorf("dnf install: %w", err)
		}
	case hasCmd(env, "pacman"):
		if _, err := env.run(ctx, "pacman", "-Sy", "--noconfirm", "--needed", "git", "xfsprogs", "ca-certificates", "curl"); err != nil {
			return fmt.Errorf("pacman install: %w", err)
		}
	default:
		return api.Errorf(api.CodeNotInitialized, "missing required host tools (git, mkfs.xfs, curl, ca-certificates) and no supported package manager (apt-get, dnf, pacman) found").
			WithSuggestion("install git, xfsprogs, curl, and ca-certificates manually and re-run with --skip-packages")
	}
	return nil
}

func hasCmd(env linuxProvisionEnv, name string) bool {
	_, err := env.lookPath(name)
	return err == nil
}

func checkLinuxVirtualization(env linuxProvisionEnv) error {
	if _, err := os.Stat(env.kvmDevPath); err != nil {
		return api.Errorf(api.CodePlatformNotSupported, "KVM device %s is unavailable: %v", env.kvmDevPath, err).
			WithSuggestion("enable hardware virtualization (VT-x/AMD-V or nested KVM) and ensure the kvm kernel module is loaded")
	}
	if env.checkGuestAddrSpace != nil {
		if err := env.checkGuestAddrSpace(); err != nil {
			return api.Errorf(api.CodePlatformNotSupported, "host cannot run Firecracker VMs: %v", err)
		}
	}
	return nil
}

func kernelOlderThan(release string, wantMajor, wantMinor int) bool {
	parts := strings.SplitN(strings.TrimSpace(release), ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	minorStr := parts[1]
	for i := 0; i < len(minorStr); i++ {
		if minorStr[i] < '0' || minorStr[i] > '9' {
			minorStr = minorStr[:i]
			break
		}
	}
	minor, err := strconv.Atoi(minorStr)
	if err != nil {
		return false
	}
	return major < wantMajor || (major == wantMajor && minor < wantMinor)
}

func resolveDataRoots(dirs []string, defaultRoot string) ([]string, error) {
	if len(dirs) == 0 {
		return []string{filepath.Clean(defaultRoot)}, nil
	}
	var out []string
	for _, raw := range dirs {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			return nil, api.Errorf(api.CodeInvalidArgs, "--data-dir %q must be an absolute path", raw)
		}
		clean := filepath.Clean(p)
		if clean == "/" {
			return nil, api.Errorf(api.CodeInvalidArgs, "--data-dir cannot be /")
		}
		out = appendUniquePaths(out, clean)
	}
	if len(out) == 0 {
		return []string{filepath.Clean(defaultRoot)}, nil
	}
	return out, nil
}

func appendUniquePaths(base []string, more ...string) []string {
	seen := make(map[string]bool, len(base))
	for _, p := range base {
		seen[filepath.Clean(p)] = true
	}
	for _, p := range more {
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			base = append(base, clean)
		}
	}
	return base
}

func formatAndMountUnusedDisks(ctx context.Context, progress io.Writer, env linuxProvisionEnv) ([]string, error) {
	out, err := env.run(ctx, "lsblk", "-dnpo", "NAME,TYPE")
	if err != nil {
		return nil, fmt.Errorf("list block devices: %w", err)
	}
	var roots []string
	idx := 0
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[1] != "disk" {
			continue
		}
		dev := fields[0]
		if strings.Contains(dev, "zram") || strings.Contains(dev, "loop") {
			continue
		}
		children, err := env.run(ctx, "lsblk", "-nro", "NAME", dev)
		if err != nil || len(strings.Fields(children)) != 1 {
			continue
		}
		mounts, err := env.run(ctx, "lsblk", "-nro", "MOUNTPOINTS", dev)
		if err != nil || strings.TrimSpace(mounts) != "" {
			continue
		}
		if _, err := env.run(ctx, "blkid", "-p", dev); err == nil {
			continue // already has a filesystem or partition signature
		}
		for {
			mnt := fmt.Sprintf("/mnt/cladefs%d", idx)
			idx++
			if _, statErr := os.Stat(mnt); errors.Is(statErr, fs.ErrNotExist) {
				progressf(progress, "formatting unused disk %s as XFS at %s", dev, mnt)
				if _, err := env.run(ctx, "mkfs.xfs", "-f", "-q", dev); err != nil {
					return nil, fmt.Errorf("mkfs.xfs %s: %w", dev, err)
				}
				if err := os.MkdirAll(mnt, 0o755); err != nil {
					return nil, fmt.Errorf("create %s: %w", mnt, err)
				}
				uuidOut, err := env.run(ctx, "blkid", "-s", "UUID", "-o", "value", dev)
				if err != nil {
					return nil, fmt.Errorf("read UUID of %s: %w", dev, err)
				}
				uuid := strings.TrimSpace(uuidOut)
				if uuid != "" {
					f, err := os.OpenFile("/etc/fstab", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
					if err != nil {
						return nil, fmt.Errorf("open /etc/fstab: %w", err)
					}
					_, werr := fmt.Fprintf(f, "UUID=%s %s xfs defaults,noatime,nofail 0 2\n", uuid, mnt)
					cerr := f.Close()
					if werr != nil || cerr != nil {
						return nil, fmt.Errorf("append /etc/fstab for %s: %w", mnt, cmp.Or(werr, cerr))
					}
				}
				if _, err := env.run(ctx, "mount", mnt); err != nil {
					return nil, fmt.Errorf("mount %s: %w", mnt, err)
				}
				roots = append(roots, filepath.Join(mnt, "cladefsd"))
				break
			}
		}
	}
	return roots, nil
}

func prepareProvisionDirs(
	baseDir, stateDir string,
	cmdUser *user.User,
	roots []string,
	cladefsUID, cladefsGID int,
	env linuxProvisionEnv,
) error {
	// Only chown baseDir to the command user when baseDir is under that user's
	// home directory; system directories like /var/lib/hotbed stay root:root 0755.
	var baseOwner *user.User
	if cmdUser != nil && cmdUser.HomeDir != "" && isStrictSubpath(cmdUser.HomeDir, baseDir) {
		baseOwner = cmdUser
	}
	if err := prepareLinuxDirs(baseDir, stateDir, baseOwner, env.chown); err != nil {
		return err
	}
	if err := enforceRootStateDir(stateDir, env.chown); err != nil {
		return err
	}
	for _, r := range roots {
		if err := mkdirOwned(r, 0o711, cladefsUID, cladefsGID, env.chown); err != nil {
			return err
		}
		for _, sub := range []string{"cells", filepath.Join("cells", "hotbed"), "part-cache"} {
			if err := mkdirOwned(filepath.Join(r, sub), 0o700, cladefsUID, cladefsGID, env.chown); err != nil {
				return err
			}
		}
	}
	if err := mkdirOwned(filepath.Join(roots[0], "ephemeral"), 0o700, cladefsUID, cladefsGID, env.chown); err != nil {
		return err
	}
	for _, d := range []string{env.machinedImages, filepath.Join(env.machinedImages, "hotbed")} {
		if err := mkdirOwned(d, 0o755, 0, cladefsGID, env.chown); err != nil {
			return err
		}
	}
	if err := mkdirOwned(env.cladefsDir, 0o750, 0, cladefsGID, env.chown); err != nil {
		return err
	}
	return nil
}

func mkdirOwned(path string, perm fs.FileMode, uid, gid int, chown func(string, int, int) error) error {
	if err := os.MkdirAll(path, perm); err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if chown != nil {
		if err := chown(path, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", path, err)
		}
	}
	return nil
}

type buildFetcher interface {
	GetBuild(context.Context, *pb.GetBuildRequest) (*pb.Build, error)
}

func installLinuxHotbedBuild(
	ctx context.Context,
	cluster buildFetcher,
	ctrlBaseURL string,
	authHTTP, cleanHTTP *http.Client,
	progress io.Writer,
	env linuxProvisionEnv,
) (binPath string, buildNum int64, guestd *pb.ManagedArtifact, err error) {
	b, berr := cluster.GetBuild(ctx, &pb.GetBuildRequest{Os: "linux", Arch: env.arch})
	if berr != nil {
		ae := api.FromConnect(berr)
		if ae.Code == api.CodeNotFound {
			// Dev controller without build distributor: install current executable.
			p, rerr := env.resolveFallbackBinary(progress)
			return p, 0, nil, rerr
		}
		return "", 0, nil, fmt.Errorf("query controller build: %w", ae)
	}
	if err := ensureTrustedInstallDir(filepath.Dir(env.installedHotbedBin), env.trustRoot, env.expectedUID); err != nil {
		return "", 0, nil, api.Errorf(api.CodeInvalidArgs, "refusing to install hotbed binary to %s: %v", env.installedHotbedBin, err)
	}
	if update.Matches(env.installedHotbedBin, b.GetSha256()) {
		progressf(progress, "hotbed build %d is already installed at %s", b.GetNumber(), env.installedHotbedBin)
		return env.installedHotbedBin, b.GetNumber(), b.GetGuestd(), nil
	}
	var downloadURL string
	var client *http.Client
	if u := strings.TrimSpace(b.GetDownloadUrl()); u != "" {
		downloadURL = u
		client = cleanHTTP
	} else if p := strings.TrimSpace(b.GetPath()); p != "" {
		downloadURL = strings.TrimRight(ctrlBaseURL, "/") + p
		client = authHTTP
	} else {
		return "", 0, nil, fmt.Errorf("controller build %d has neither downloadUrl nor path", b.GetNumber())
	}
	progressf(progress, "installing hotbed build %d (%s) to %s", b.GetNumber(), env.arch, env.installedHotbedBin)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", 0, nil, err
	}
	req.Header.Set("User-Agent", "hotbed-worker-setup")
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, nil, fmt.Errorf("download hotbed build %d: %w", b.GetNumber(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, nil, fmt.Errorf("GET %s: %s", downloadURL, resp.Status)
	}
	if err := update.Install(resp.Body, b.GetSha256(), env.installedHotbedBin); err != nil {
		return "", 0, nil, fmt.Errorf("install hotbed build %d to %s: %w", b.GetNumber(), env.installedHotbedBin, err)
	}
	_ = env.chown(env.installedHotbedBin, 0, 0)
	return env.installedHotbedBin, b.GetNumber(), b.GetGuestd(), nil
}

type cladefsSecretsClient interface {
	GetCladefsSecrets(context.Context, *pb.GetCladefsSecretsRequest) (*pb.CladefsSecrets, error)
}

func configureLinuxCladefs(
	ctx context.Context,
	cluster cladefsSecretsClient,
	clusterID string,
	roots []string,
	cladefsGID int,
	progress io.Writer,
	env linuxProvisionEnv,
) error {
	progressf(progress, "configuring cladefs secrets and %s", env.cladefsTOML)
	secrets, err := cluster.GetCladefsSecrets(ctx, &pb.GetCladefsSecretsRequest{ClusterId: clusterID})
	if err != nil {
		ae := api.FromConnect(err)
		// If the controller has no cladefs secrets configured yet, allow using
		// pre-existing local /etc/cladefs files when all three exist; otherwise fail.
		if ae.Code == api.CodeNotInitialized {
			if _, e1 := os.Stat(env.cladefsEnv); e1 == nil {
				if _, e2 := os.Stat(env.masterKeyFile); e2 == nil {
					if _, e3 := os.Stat(env.cladefsTOML); e3 == nil {
						progressf(progress, "controller has no cladefs secrets; keeping existing %s", env.cladefsDir)
						return nil
					}
				}
			}
		}
		return fmt.Errorf("fetch cladefs secrets: %w", ae)
	}

	envText := secrets.GetCladefsdEnv()
	if existingEnv, rerr := os.ReadFile(env.cladefsEnv); rerr == nil && len(existingEnv) > 0 {
		envText = cladefsconf.Merge(string(existingEnv), envText)
	} else if !strings.HasSuffix(envText, "\n") {
		envText += "\n"
	}
	masterKey := []byte(secrets.GetMasterKey())
	parsedEnv, err := cladefsconf.ParseEnv(envText)
	if err != nil {
		return fmt.Errorf("parse cladefsd-env: %w", err)
	}
	bucket := strings.TrimSpace(parsedEnv.Get("CLADEFSD_BUCKET"))
	if bucket == "" {
		return api.Errorf(api.CodeNotInitialized, "cladefsd-env secret sets no CLADEFSD_BUCKET")
	}

	if err := writeFileAtomicOwned(env.cladefsEnv, []byte(envText), 0o600, 0, 0, env.chown); err != nil {
		return fmt.Errorf("write %s: %w", env.cladefsEnv, err)
	}
	if err := writeFileAtomicOwned(env.masterKeyFile, masterKey, 0o600, 0, 0, env.chown); err != nil {
		return fmt.Errorf("write %s: %w", env.masterKeyFile, err)
	}
	tomlText, err := hostunit.RenderCladefsTOML(hostunit.CladefsTOMLOptions{
		BucketURL: bucket,
		DataRoots: roots,
	})
	if err != nil {
		return fmt.Errorf("render %s: %w", env.cladefsTOML, err)
	}
	if err := writeFileAtomicOwned(env.cladefsTOML, []byte(tomlText), 0o640, 0, cladefsGID, env.chown); err != nil {
		return fmt.Errorf("write %s: %w", env.cladefsTOML, err)
	}
	return nil
}

func applyProvisionSystemdState(
	ctx context.Context,
	noStart bool,
	machinedSvc, workerSvc, machinedSock string,
	progress io.Writer,
	env linuxProvisionEnv,
) (bool, error) {
	if _, err := env.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return false, err
	}
	if noStart {
		return false, nil
	}
	progressf(progress, "enabling and starting %s", machinedSvc)
	if _, err := env.run(ctx, "systemctl", "enable", machinedSvc, workerSvc); err != nil {
		return false, err
	}
	if _, err := env.run(ctx, "systemctl", "restart", machinedSvc); err != nil {
		return false, err
	}
	if err := env.waitMachinedSocket(ctx, machinedSock, 90*time.Second); err != nil {
		statusOut, _ := env.run(ctx, "systemctl", "status", "--no-pager", machinedSvc)
		journalOut, _ := env.run(ctx, "journalctl", "-u", machinedSvc, "--no-pager", "-n", "20")
		return false, fmt.Errorf("%s did not create %s: %w\n%s\n%s", machinedSvc, machinedSock, err, strings.TrimSpace(statusOut), strings.TrimSpace(journalOut))
	}
	progressf(progress, "starting %s", workerSvc)
	if _, err := env.run(ctx, "systemctl", "restart", workerSvc); err != nil {
		return false, err
	}
	return isSystemdActiveWith(ctx, env.run, workerSvc), nil
}

func writeFileAtomicOwned(path string, data []byte, perm fs.FileMode, uid, gid int, chown func(string, int, int) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return err
	}
	if chown != nil {
		if err := chown(tmpPath, uid, gid); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	ok = true
	return nil
}

func waitUnixSocket(ctx context.Context, path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for %s", timeout, path)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func runCmdEnv(ctx context.Context, extraEnv []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
