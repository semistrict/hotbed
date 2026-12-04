package guestd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultDockerSock is the standard Docker daemon Unix socket path exposed
	// inside Linux guest VMs for on-demand socket-activated dockerd.
	DefaultDockerSock = "/run/docker.sock"

	defaultDockerStateDir   = "/run/hotbed-docker"
	defaultContainerdSock   = "/run/containerd/containerd.sock"
	dockerStartupTimeout    = 20 * time.Second
	dockerShutdownGrace     = 5 * time.Second
	dockerReadyPollInterval = 50 * time.Millisecond
)

// DockerManagerConfig configures on-demand socket-activated containerd + dockerd
// inside a guest VM.
type DockerManagerConfig struct {
	PublicSock     string // Unix socket clients connect to (default /run/docker.sock)
	StateDir       string // runtime dir for internal dockerd socket, pidfile, exec-root, logs (default /run/hotbed-docker)
	ContainerdSock string // containerd Unix socket (default /run/containerd/containerd.sock)
	ContainerdBin  string // optional explicit containerd binary path (default exec.LookPath("containerd"))
	DockerdBin     string // optional explicit dockerd binary path (default exec.LookPath("dockerd"))
	Logger         *slog.Logger

	// Optional overrides for unit tests.
	startContainerd func(ctx context.Context, sockPath, logPath string) (*managedDaemon, error)
	startDockerd    func(ctx context.Context, sockPath, containerdSock, stateDir, logPath string) (*managedDaemon, error)
}

type managedDaemon struct {
	name string
	cmd  *exec.Cmd
	done chan struct{}
	logf *os.File
}

func (d *managedDaemon) alive() bool {
	if d == nil {
		return false
	}
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

func (d *managedDaemon) stop(grace time.Duration) {
	if d == nil || !d.alive() {
		return
	}
	if d.cmd != nil && d.cmd.Process != nil {
		// Signal the whole process group (Setpgid: true) when available.
		_ = syscall.Kill(-d.cmd.Process.Pid, syscall.SIGTERM)
		_ = d.cmd.Process.Signal(syscall.SIGTERM)
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-d.done:
	case <-timer.C:
		if d.cmd != nil && d.cmd.Process != nil {
			_ = syscall.Kill(-d.cmd.Process.Pid, syscall.SIGKILL)
			_ = d.cmd.Process.Kill()
		}
		<-d.done
	}
}

// DockerManager listens on PublicSock (/run/docker.sock) with zero boot-time
// overhead. The first connection starts containerd and dockerd on demand,
// waits for dockerd /_ping to succeed, and bridges every client connection to
// dockerd's internal Unix socket. Stop shuts down dockerd then containerd
// cleanly before filesystem quiesce/poweroff.
type DockerManager struct {
	cfg            DockerManagerConfig
	backendSock    string
	containerdBin  string
	dockerdBin     string
	log            *slog.Logger

	mu         sync.Mutex
	stopped    bool
	ln         net.Listener
	containerd *managedDaemon
	dockerd    *managedDaemon
}

// NewDockerManager constructs a DockerManager when containerd and dockerd are
// available on the guest. Returns (nil, nil) if neither binary is installed so
// minimal test images without Docker boot without error.
func NewDockerManager(cfg DockerManagerConfig) (*DockerManager, error) {
	if cfg.PublicSock == "" {
		cfg.PublicSock = DefaultDockerSock
	}
	if cfg.StateDir == "" {
		cfg.StateDir = defaultDockerStateDir
	}
	if cfg.ContainerdSock == "" {
		cfg.ContainerdSock = defaultContainerdSock
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	cBin := cfg.ContainerdBin
	if cBin == "" && cfg.startContainerd == nil {
		p, err := exec.LookPath("containerd")
		if err != nil {
			return nil, nil
		}
		cBin = p
	}
	dBin := cfg.DockerdBin
	if dBin == "" && cfg.startDockerd == nil {
		p, err := exec.LookPath("dockerd")
		if err != nil {
			return nil, nil
		}
		dBin = p
	}

	return &DockerManager{
		cfg:           cfg,
		backendSock:   filepath.Join(cfg.StateDir, "dockerd.sock"),
		containerdBin: cBin,
		dockerdBin:    dBin,
		log:           cfg.Logger,
	}, nil
}

// Serve listens on PublicSock and forwards each connection to the on-demand
// dockerd daemon until ctx is canceled or Stop is called.
func (m *DockerManager) Serve(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(m.cfg.PublicSock), 0o755); err != nil {
		return fmt.Errorf("mkdir docker socket dir: %w", err)
	}
	_ = os.Remove(m.cfg.PublicSock)
	ln, err := net.Listen("unix", m.cfg.PublicSock)
	if err != nil {
		return fmt.Errorf("listen %s: %w", m.cfg.PublicSock, err)
	}
	// Single-tenant VM: allow the non-root workspace user to reach dockerd
	// directly without needing sudo or re-login for supplementary groups.
	_ = os.Chmod(m.cfg.PublicSock, 0o666)
	m.ensureVarRunSymlink()

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		_ = ln.Close()
		_ = os.Remove(m.cfg.PublicSock)
		return nil
	}
	m.ln = ln
	m.mu.Unlock()

	go func() {
		<-ctx.Done()
		m.Stop(context.Background())
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			m.mu.Lock()
			stopped := m.stopped
			m.mu.Unlock()
			if stopped || ctx.Err() != nil {
				return nil
			}
			return err
		}
		go m.handleConn(ctx, conn)
	}
}

func (m *DockerManager) ensureVarRunSymlink() {
	if m.cfg.PublicSock != DefaultDockerSock {
		return
	}
	fi, err := os.Lstat("/var/run")
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		// Debian symlinks /var/run -> /run already.
		return
	}
	const legacy = "/var/run/docker.sock"
	if _, err := os.Lstat(legacy); errors.Is(err, os.ErrNotExist) {
		_ = os.Symlink(DefaultDockerSock, legacy)
	}
}

func (m *DockerManager) handleConn(ctx context.Context, client net.Conn) {
	defer client.Close()
	if err := m.ensureStarted(ctx); err != nil {
		m.log.Warn("on-demand dockerd startup failed", "err", err)
		return
	}
	backend, err := net.DialTimeout("unix", m.backendSock, 5*time.Second)
	if err != nil {
		m.log.Warn("dial backend dockerd socket failed", "sock", m.backendSock, "err", err)
		return
	}
	defer backend.Close()
	BridgeConns(client, backend)
}

func (m *DockerManager) ensureStarted(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return errors.New("docker manager is shutting down")
	}
	if m.dockerd.alive() && m.containerd.alive() && dockerPing(m.backendSock) == nil {
		return nil
	}

	if err := os.MkdirAll(m.cfg.StateDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", m.cfg.StateDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(m.cfg.ContainerdSock), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(m.cfg.ContainerdSock), err)
	}

	startCtx, cancel := context.WithTimeout(ctx, dockerStartupTimeout)
	defer cancel()

	if !m.containerd.alive() {
		// If dockerd was somehow still around without containerd, stop it first.
		if m.dockerd.alive() {
			m.dockerd.stop(dockerShutdownGrace)
			m.dockerd = nil
		}
		_ = os.Remove(m.cfg.ContainerdSock)
		cLog := filepath.Join(m.cfg.StateDir, "containerd.log")
		var (
			cd  *managedDaemon
			err error
		)
		if m.cfg.startContainerd != nil {
			cd, err = m.cfg.startContainerd(startCtx, m.cfg.ContainerdSock, cLog)
		} else {
			cd, err = m.spawnDaemon("containerd", cLog, m.containerdBin, "--address", m.cfg.ContainerdSock)
		}
		if err != nil {
			return fmt.Errorf("start containerd: %w", err)
		}
		m.containerd = cd
		if err := waitForUnixSocket(startCtx, m.cfg.ContainerdSock, cd); err != nil {
			cd.stop(dockerShutdownGrace)
			m.containerd = nil
			return fmt.Errorf("wait for containerd socket %s: %w", m.cfg.ContainerdSock, err)
		}
		m.log.Info("started on-demand containerd", "sock", m.cfg.ContainerdSock)
	}

	if !m.dockerd.alive() {
		_ = os.Remove(m.backendSock)
		dLog := filepath.Join(m.cfg.StateDir, "dockerd.log")
		var (
			dd  *managedDaemon
			err error
		)
		if m.cfg.startDockerd != nil {
			dd, err = m.cfg.startDockerd(startCtx, m.backendSock, m.cfg.ContainerdSock, m.cfg.StateDir, dLog)
		} else {
			execRoot := filepath.Join(m.cfg.StateDir, "exec")
			pidFile := filepath.Join(m.cfg.StateDir, "dockerd.pid")
			_ = os.Remove(pidFile)
			dd, err = m.spawnDaemon("dockerd", dLog, m.dockerdBin,
				"--host=unix://"+m.backendSock,
				"--containerd="+m.cfg.ContainerdSock,
				"--exec-root="+execRoot,
				"--pidfile="+pidFile,
			)
		}
		if err != nil {
			return fmt.Errorf("start dockerd: %w", err)
		}
		m.dockerd = dd
		if err := waitForDockerPing(startCtx, m.backendSock, dd); err != nil {
			dd.stop(dockerShutdownGrace)
			m.dockerd = nil
			return fmt.Errorf("wait for dockerd ready on %s: %w", m.backendSock, err)
		}
		m.log.Info("started on-demand dockerd", "sock", m.backendSock)
	}

	return nil
}

func (m *DockerManager) spawnDaemon(name, logPath, bin string, args ...string) (*managedDaemon, error) {
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open %s log %s: %w", name, logPath, err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return nil, err
	}
	// Reset oom_score_adj from guestd's -1000 shield back to 0 so containerd,
	// dockerd, and every Dockerfile RUN child are OOM-killable before guestd.
	setCmdOOMScoreAdj(cmd.Process.Pid, 0)

	d := &managedDaemon{
		name: name,
		cmd:  cmd,
		done: make(chan struct{}),
		logf: logf,
	}
	go func() {
		err := cmd.Wait()
		_ = logf.Close()
		close(d.done)
		if err != nil {
			m.log.Debug("on-demand daemon exited", "daemon", name, "err", err)
		}
	}()
	return d, nil
}

// Stop closes the public Docker socket and gracefully stops dockerd followed
// by containerd so overlay2 mounts and containerd metadata flush cleanly before
// guest filesystem quiesce and shutdown. Safe to call multiple times.
func (m *DockerManager) Stop(_ context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.stopped = true
	ln := m.ln
	m.ln = nil
	dd := m.dockerd
	m.dockerd = nil
	cd := m.containerd
	m.containerd = nil
	m.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	_ = os.Remove(m.cfg.PublicSock)

	if dd != nil {
		dd.stop(dockerShutdownGrace)
	}
	if cd != nil {
		cd.stop(dockerShutdownGrace)
	}
	_ = os.Remove(m.backendSock)
}

func waitForUnixSocket(ctx context.Context, sockPath string, d *managedDaemon) error {
	ticker := time.NewTicker(dockerReadyPollInterval)
	defer ticker.Stop()
	for {
		if !d.alive() {
			return fmt.Errorf("%s exited before opening %s", d.name, sockPath)
		}
		conn, err := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func waitForDockerPing(ctx context.Context, sockPath string, d *managedDaemon) error {
	ticker := time.NewTicker(dockerReadyPollInterval)
	defer ticker.Stop()
	for {
		if !d.alive() {
			return fmt.Errorf("%s exited before answering /_ping", d.name)
		}
		if dockerPing(sockPath) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func dockerPing(sockPath string) error {
	client := &http.Client{
		Timeout: 1 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
	}
	resp, err := client.Get("http://docker/_ping")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/_ping returned HTTP %d", resp.StatusCode)
	}
	return nil
}
