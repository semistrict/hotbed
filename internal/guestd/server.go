package guestd

import (
	"bytes"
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
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/semistrict/hotbed/internal/api"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/gen/guestd/v1/guestdv1connect"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/inspect"
	"github.com/semistrict/hotbed/internal/profiler"
	"github.com/semistrict/hotbed/internal/pty"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/workenv"
)

const (
	maxFileBytes       = 1 << 20
	maxSyncBundleBytes = 2 << 30
	maxControlMsgBytes = 16 << 20
)

var (
	validCmdID      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	errSyncTooLarge = errors.New("sync bundle exceeds size limit")
)

var _ guestdv1connect.GuestServiceHandler = (*Server)(nil)

// ServerConfig configures a guestd.Server.
type ServerConfig struct {
	WorkDir   string // workspace root containing repo checkouts (default /work)
	StateDir  string // runtime dir for logs and temp sync bundles (default /run/hotbed-guestd)
	RunDir    string // base directory for per-user XDG_RUNTIME_DIR (<RunDir>/user/<uid>, default /run)
	Logger    *slog.Logger
	Inspector inspect.Inspector // defaults to inspect.Linux{}
	Profiler  profiler.Profiler // optional always-on in-guest eBPF continuous profiler
	// AllowPowerOff permits host-affecting kernel syscalls (Shutdown power-off,
	// syscall.Sync, /proc/sys/vm/drop_caches, /proc/sys/vm/compact_memory).
	// Must only be enabled by the in-VM hotbed-guestd daemon (never in-process
	// host tests, which would otherwise reboot the host, drop host page caches,
	// or stall parallel tests with global syscall.Sync storms).
	AllowPowerOff  bool
	PowerOff       func() error                                          // optional override for powerOffGuest (tests)
	QuiesceFS      func() func()                                         // optional override for quiesceRootFS (tests)
	CopyDisk         CopyDiskFunc                                          // optional override for copyAttachedDisk (tests)
	ApplyRootfsDelta ApplyRootfsDeltaFunc                                  // optional override for applyAttachedRootfsDelta (tests)
	BeforeSync       func(context.Context)                                 // optional hook run during Shutdown before syncFilesystems (e.g. stop dockerd)
	ReconfigureNet func(ctx context.Context, cidr, gateway string) error // optional override for eth0 IP reconfiguration (tests)

	// Optional tuning for WatchFileCache (zero values use production defaults).
	FileCacheThreshold     int64
	FileCacheCheckInterval time.Duration
	FileCacheMinCooldown   time.Duration
	FileCacheMaxCooldown   time.Duration
	FileCacheMinFreed      int64

	// MemorySampleInterval controls how often guestd samples each running
	// command's cgroup memory.stat anon+swap to track MemoryAnonPeak (default 1s).
	MemorySampleInterval time.Duration
}

// CopyDiskFunc makes one disk attached to a VM hold what another does.
type CopyDiskFunc func(context.Context, *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error)

// Server runs inside a workspace VM and handles requests from hotbed-worker.
type Server struct {
	workDir       string
	stateDir      string
	runDir        string
	logDir        string
	syncDir       string
	log           *slog.Logger
	inspector     inspect.Inspector
	profiler      profiler.Profiler
	allowPowerOff bool
	powerOff      func() error
	customPower   bool
	quiesceFS     func() func()
	copyDisk         CopyDiskFunc
	applyRootfsDelta ApplyRootfsDeltaFunc
	beforeSync       func(context.Context)

	fileCacheThreshold     int64
	fileCacheCheckInterval time.Duration
	fileCacheMinCooldown   time.Duration
	fileCacheMaxCooldown   time.Duration
	fileCacheMinFreed      int64
	memSampleInterval      time.Duration

	// Optional test hooks overriding Linux /proc & syscall operations.
	syncFS              func()
	dropCaches          func(includeSlab bool) error
	compactMem          func() error
	cleanFileBytes      func() int64
	reconfigureNet      func(ctx context.Context, cidr, gateway string) error
	nowFn               func() time.Time
	passwdPath          string
	workDirOwner        func() (int, int, bool)
	workOwnerNeedsChown func(path string, st *syscall.Stat_t) bool
	workOwnerChown      func(path string, uid, gid int) error
	workDiskUsage       func(dir string) (total, avail uint64)

	reclaimMu sync.Mutex
	// syncSem serializes git sync operations in /work. Even though hotbed-worker
	// holds a per-workspace sync mutex, a canceled Sync RPC returns to the worker
	// immediately while guestd may still be finishing rollbackApply under
	// context.WithoutCancel; acquiring syncSem ensures a retry waits for the prior
	// apply/rollback to complete instead of racing on git lock files.
	syncSem chan struct{}

	mu   sync.Mutex
	cmds map[string]*managedCmd
}

type managedCmd struct {
	mu            sync.Mutex
	id            string
	group         *unit.ProcGroup // its process group, signalled only until reaped
	cg            *cmdCgroup
	unfollow      func() // Profiler.Follow's, nil if no profiler follows it
	logPath       string
	logFile       *os.File
	state         guestdv1.CommandState
	exit          int
	signal        int
	oomKilled     bool
	result        string
	peakAnon      int64
	peakMem       int64
	peakSwap      int64
	finalCPUUsec  int64
	workDiskTotal uint64
	workDiskAvail uint64
	mainPID       int
	started       int64
	exited        int64
	errMsg        string
	done          chan struct{}
	// master is its terminal, when it runs in one (tty); pumped is closed
	// once all it wrote there is in its log. slave is guestd's own hold on
	// the terminal's other end, kept until the command has exited
	// (releaseTerminal).
	master   *os.File
	slave    *os.File
	pumped   chan struct{}
	ttyInput bool
	// input serializes writes to master (SendInput) with its close
	// (waitCommand), which sets inputClosed first: no write ever reaches a
	// terminal that is closed, or one whose fd was reused. It is not mu,
	// which waitCommand holds while it waits for the terminal to drain.
	input       sync.Mutex
	inputClosed bool
}

// Terminal size a command run in a terminal gets when its start names none:
// wide, so lines a tool fits to its width are seldom cut.
const (
	defaultTTYCols = 200
	defaultTTYRows = 50
)

// NewServer constructs a guestd Server and prepares its state directories.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.WorkDir == "" {
		cfg.WorkDir = "/work"
	}
	if cfg.StateDir == "" {
		cfg.StateDir = "/run/hotbed-guestd"
	}
	if cfg.RunDir == "" {
		cfg.RunDir = "/run"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	insp := cfg.Inspector
	if insp == nil {
		insp = inspect.Linux{}
	}
	logDir := filepath.Join(cfg.StateDir, "logs")
	syncDir := filepath.Join(cfg.StateDir, "sync")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, fmt.Errorf("create guestd log dir: %w", err)
	}
	if err := os.MkdirAll(syncDir, 0o755); err != nil {
		return nil, fmt.Errorf("create guestd sync dir: %w", err)
	}
	powerOffFn := cfg.PowerOff
	customPower := powerOffFn != nil
	if powerOffFn == nil {
		powerOffFn = powerOffGuest
	}
	quiesceFn := cfg.QuiesceFS
	if quiesceFn == nil {
		quiesceFn = quiesceRootFS
	}
	copyDiskFn := cfg.CopyDisk
	if copyDiskFn == nil {
		copyDiskFn = copyAttachedDisk
	}
	applyRootfsDeltaFn := cfg.ApplyRootfsDelta
	if applyRootfsDeltaFn == nil {
		applyRootfsDeltaFn = applyAttachedRootfsDelta
	}
	return &Server{
		workDir:                cfg.WorkDir,
		stateDir:               cfg.StateDir,
		runDir:                 cfg.RunDir,
		logDir:                 logDir,
		syncDir:                syncDir,
		log:                    cfg.Logger,
		inspector:              insp,
		profiler:               cfg.Profiler,
		allowPowerOff:          cfg.AllowPowerOff,
		powerOff:               powerOffFn,
		customPower:            customPower,
		quiesceFS:              quiesceFn,
		copyDisk:               copyDiskFn,
		applyRootfsDelta:       applyRootfsDeltaFn,
		beforeSync:             cfg.BeforeSync,
		reconfigureNet:         cfg.ReconfigureNet,
		fileCacheThreshold:     cfg.FileCacheThreshold,
		fileCacheCheckInterval: cfg.FileCacheCheckInterval,
		fileCacheMinCooldown:   cfg.FileCacheMinCooldown,
		fileCacheMaxCooldown:   cfg.FileCacheMaxCooldown,
		fileCacheMinFreed:      cfg.FileCacheMinFreed,
		memSampleInterval:      cfg.MemorySampleInterval,
		syncSem:                make(chan struct{}, 1),
		cmds:                   map[string]*managedCmd{},
	}, nil
}

func (s *Server) acquireSync(ctx context.Context) (func(), error) {
	if s.syncSem == nil {
		return func() {}, nil
	}
	select {
	case s.syncSem <- struct{}{}:
		return func() { <-s.syncSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// guestErrorInterceptor sends every error with its message, and those of
// hotbed's own (api.Error) with their code and suggestion too. Connect would
// tell the worker only "unknown" of an error that is not one of its own.
func guestErrorInterceptor(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		err := next(ctx, spec, stream)
		var ce *connect.Error
		if err == nil || errors.As(err, &ce) {
			return err
		}
		var ae *api.Error
		if !errors.As(err, &ae) && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return err // Connect has codes for these
		}
		return api.ToConnect(err)
	}
}

// Handler returns the Connect HTTP handler for ControlPort.
func (s *Server) Handler() http.Handler {
	cs := connect.NewServer(guestErrorInterceptor)
	guestdv1connect.RegisterGuestServiceHandler(cs, s)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs, connecthttp.WithReadMaxBytes(maxControlMsgBytes))
	return mux
}

// ServeControl serves the Connect control API on ln until ctx is cancelled.
func (s *Server) ServeControl(ctx context.Context, ln net.Listener) error {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Handler:           s.Handler(),
		Protocols:         protocols,
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// resolveWorkDir maps "/work" (and "/work/<subpath>") onto s.workDir when
// running in a custom work directory (e.g. non-root host tests). Inside a VM
// where s.workDir == "/work", this is an identity mapping.
func (s *Server) resolveWorkDir(dir string) string {
	if dir == "" {
		return s.workDir
	}
	if s.workDir != "/work" {
		if dir == "/work" {
			return s.workDir
		}
		if rest, ok := strings.CutPrefix(dir, "/work/"); ok {
			return filepath.Join(s.workDir, rest)
		}
	}
	return dir
}

func (s *Server) Health(_ context.Context, _ *guestdv1.HealthRequest) (*guestdv1.HealthResponse, error) {
	host, _ := os.Hostname()
	return &guestdv1.HealthResponse{
		Hostname:   host,
		Kernel:     kernelRelease(),
		Arch:       runtime.GOARCH,
		Pid1:       os.Getpid() == 1,
		CgroupV2:   hasCgroupV2(),
		WorkDir:    s.workDir,
		HotbedKeep: s.hasKeep(),
	}, nil
}

// ensureRuntimeDir creates <runDir>/user/<uid> (0700, owned by uid:gid when
// running as root) so rootless podman and other XDG-aware tools have a valid
// XDG_RUNTIME_DIR inside minimal Firecracker VMs without systemd-logind.
func (s *Server) ensureRuntimeDir(uid, gid int) string {
	if uid <= 0 || s.runDir == "" {
		return ""
	}
	userRoot := filepath.Join(s.runDir, "user")
	if err := os.MkdirAll(userRoot, 0o755); err != nil {
		s.log.Warn("create runtime user root failed", "path", userRoot, "err", err)
		return ""
	}
	_ = os.Chmod(userRoot, 0o755)

	dir := filepath.Join(userRoot, strconv.Itoa(uid))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.log.Warn("create runtime user dir failed", "path", dir, "err", err)
		return ""
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(dir, uid, gid); err != nil {
			s.log.Warn("chown runtime user dir failed", "path", dir, "uid", uid, "gid", gid, "err", err)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		s.log.Warn("chmod runtime user dir failed", "path", dir, "err", err)
	}
	return dir
}

// withDefaultRuntimeEnv returns env with XDG_RUNTIME_DIR=runtimeDir set when
// runtimeDir is non-empty and env does not already specify XDG_RUNTIME_DIR.
func withDefaultRuntimeEnv(env []string, runtimeDir string) []string {
	if runtimeDir == "" {
		return env
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") {
			return env
		}
	}
	if len(env) == 0 {
		base := os.Environ()
		out := make([]string, 0, len(base)+1)
		for _, kv := range base {
			if !strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") {
				out = append(out, kv)
			}
		}
		return append(out, "XDG_RUNTIME_DIR="+runtimeDir)
	}
	out := make([]string, len(env), len(env)+1)
	copy(out, env)
	return append(out, "XDG_RUNTIME_DIR="+runtimeDir)
}

func (s *Server) StartCommand(_ context.Context, req *guestdv1.StartCommandRequest) (*guestdv1.CommandStatus, error) {
	if !validCmdID.MatchString(req.GetId()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid command id %q", req.GetId()))
	}
	if len(req.GetArgv()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "argv is required")
	}

	// Idempotent start: if ID already exists, return its current status.
	s.mu.Lock()
	if existing, ok := s.cmds[req.Id]; ok {
		s.mu.Unlock()
		return existing.snapshot(), nil
	}

	if err := os.MkdirAll(s.logDir, 0o755); err != nil {
		s.mu.Unlock()
		return nil, connect.NewError(connect.CodeInternal, "create log dir: "+err.Error())
	}
	logPath := filepath.Join(s.logDir, req.Id+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		s.mu.Unlock()
		return nil, connect.NewError(connect.CodeInternal, "open log file: "+err.Error())
	}

	dir := s.resolveWorkDir(req.Dir)
	if err := checkWorkDir(dir); err != nil {
		_ = logFile.Close()
		s.mu.Unlock()
		return nil, connect.NewError(connect.CodeFailedPrecondition, "start command: "+err.Error())
	}
	if exp := strings.TrimSpace(req.GetExpectedHead()); exp != "" && req.GetRepo() != "" {
		repoDir := filepath.Join(s.workDir, req.GetRepo())
		if actual, ok := gitops.VerifyHead(repoDir, exp); !ok {
			_ = logFile.Close()
			s.mu.Unlock()
			if actual == "" {
				actual = "missing"
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Sprintf("sync mismatch: /work/%s HEAD is %s, want %s (refusing to run on stale files)", req.GetRepo(), actual, exp))
		}
	}
	uid, gid := s.resolveIdentity(req.GetUser(), int(req.Uid), int(req.Gid))
	runtimeDir := s.ensureRuntimeDir(uid, gid)
	env := s.withResolvedRuntimeEnv(req.Env, int(req.Uid), uid, runtimeDir)
	// The ARM launcher loads the target's environment after switching roots.
	if len(req.Argv) < 2 || req.Argv[0] != ToolsBinary || req.Argv[1] != EmulateARM64Flag {
		env = workenv.MergeDefaults(env, workenv.Load(s.workDir))
	}
	if u := req.GetUser(); u != "" {
		env = withEnvDefault(env, "USER", u)
		env = withEnvDefault(env, "LOGNAME", u)
	}
	cmd, err := commandWithEnv(req.Argv, env)
	if err != nil {
		_ = logFile.Close()
		s.mu.Unlock()
		return nil, startCommandError(req.Argv, err)
	}
	cmd.Dir = dir
	var master, slave *os.File
	attr := &syscall.SysProcAttr{Setpgid: true}
	if req.GetTty() {
		if master, slave, _, err = pty.Open(); err != nil {
			_ = logFile.Close()
			s.mu.Unlock()
			return nil, connect.NewError(connect.CodeInternal, "open a terminal: "+err.Error())
		}
		cols, rows := uint16(defaultTTYCols), uint16(defaultTTYRows)
		if req.GetCols() > 0 && req.GetRows() > 0 {
			cols, rows = uint16(req.GetCols()), uint16(req.GetRows())
		}
		_ = pty.Resize(master, cols, rows)
		cmd.Env = withEnvDefault(cmd.Env, "TERM", "xterm-256color")
		cmd.Stdout, cmd.Stderr = slave, slave
		if req.GetTtyInput() {
			// Its input too: its own session, the terminal its controlling
			// one; a session leader leads its process group too, so no
			// Setpgid.
			cmd.Stdin = slave
			attr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		}
		// Else input stays /dev/null, and with no controlling terminal
		// /dev/tty fails too: a prompt fails at once.
	} else {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if uid > 0 || gid > 0 {
		if os.Geteuid() == 0 {
			attr.Credential = &syscall.Credential{
				Uid: uint32(uid),
				Gid: uint32(gid),
			}
		}
	}
	cmd.SysProcAttr = attr

	cg := createCmdCgroup(req.Id, req, uid, gid)
	var unfollow func()
	if s.profiler != nil && cg != nil {
		unfollow = s.profiler.Follow(req.Id, cg.path)
	}
	usedCgroupFD, closeCgroupFD := attachCgroupAttr(attr, cg)
	err = cmd.Start()
	closeCgroupFD()
	if err != nil {
		_ = logFile.Close()
		if master != nil {
			_ = slave.Close()
			_ = master.Close()
		}
		if cg != nil {
			cg.remove()
		}
		if unfollow != nil {
			unfollow()
		}
		s.mu.Unlock()
		return nil, startCommandError(req.Argv, err)
	}
	pid := cmd.Process.Pid
	if cg != nil && !usedCgroupFD {
		_ = cg.addPID(pid)
	}
	setCmdOOMScoreAdj(pid, 1000)

	mc := &managedCmd{
		id:       req.Id,
		group:    unit.NewProcGroup(cmd),
		cg:       cg,
		unfollow: unfollow,
		logPath:  logPath,
		logFile:  logFile,
		state:    guestdv1.CommandState_COMMAND_STATE_RUNNING,
		mainPID:  pid,
		started:  time.Now().UnixMilli(),
		done:     make(chan struct{}),
	}
	if master != nil {
		mc.master, mc.slave, mc.pumped, mc.ttyInput = master, slave, make(chan struct{}), req.GetTtyInput()
		go func() {
			// Ends with EIO once every holder of the terminal has exited.
			_, _ = io.Copy(logFile, master)
			close(mc.pumped)
		}()
	}
	s.cmds[req.Id] = mc
	s.mu.Unlock()

	if mc.cg != nil {
		go s.sampleCommandStats(mc)
	}
	go s.waitCommand(mc)

	return mc.snapshot(), nil
}

func (mc *managedCmd) recordStatsLocked(st cmdCgroupStats) {
	mc.peakAnon = max(mc.peakAnon, st.memAnon+st.memSwap)
	mc.peakMem = max(mc.peakMem, st.memPeak, st.memAnon)
	mc.peakSwap = max(mc.peakSwap, st.swapPeak, st.memSwap)
	mc.finalCPUUsec = max(mc.finalCPUUsec, st.cpuUsec)
}

func (s *Server) sampleCommandStats(mc *managedCmd) {
	interval := s.memSampleInterval
	if interval <= 0 {
		interval = time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-mc.done:
			return
		case <-t.C:
			mc.mu.Lock()
			if mc.state == guestdv1.CommandState_COMMAND_STATE_EXITED || mc.cg == nil {
				mc.mu.Unlock()
				return
			}
			mc.recordStatsLocked(mc.cg.stats())
			mc.mu.Unlock()
		}
	}
}

func (s *Server) waitCommand(mc *managedCmd) {
	err := mc.group.Wait(false)
	code, sig := exitStatusOf(err)
	mc.mu.Lock()
	var finalStats cmdCgroupStats
	if mc.cg != nil {
		// Read final memory.events (oom_kill), memory.peak, memory.swap.peak,
		// and cpu.stat BEFORE killing/removing the cgroup directory.
		finalStats = mc.cg.stats()
		mc.cg.killAll()
		mc.cg.remove()
	}
	if mc.unfollow != nil {
		mc.unfollow() // before the worker learns it exited, and reads its profile
	}
	mc.state = guestdv1.CommandState_COMMAND_STATE_EXITED
	mc.exit = code
	mc.signal = sig
	mc.oomKilled = finalStats.oomKilled
	mc.result = classifyExitResult(code, sig, finalStats.oomKilled)
	mc.recordStatsLocked(finalStats)
	if s.workDiskUsage != nil {
		mc.workDiskTotal, mc.workDiskAvail = s.workDiskUsage(s.workDir)
	} else {
		mc.workDiskTotal, mc.workDiskAvail = readWorkDiskUsage(s.workDir)
	}
	mc.exited = time.Now().UnixMilli()
	if err != nil && code == 0 && sig == 0 {
		mc.errMsg = err.Error()
	}
	if mc.master != nil {
		// What it wrote last is still in its terminal: the pump reads it
		// before guestd lets go.
		if unread := releaseTerminal(mc.master, mc.slave, mc.pumped); unread > 0 {
			s.log.Warn("a command's terminal output went unread after it exited", "id", mc.id, "unreadBytes", unread)
		}
		// Everything else holding the terminal is killed with its cgroup,
		// so the pump ends; one outside any cgroup is given a moment.
		select {
		case <-mc.pumped:
		case <-time.After(terminalDrainPatience):
			s.log.Warn("terminal still held after the command exited; closing it", "id", mc.id)
		}
		// A write blocked on a terminal no one reads would hold input
		// forever: the deadline ends it (the master is pollable).
		_ = mc.master.SetWriteDeadline(time.Now())
		mc.input.Lock()
		mc.inputClosed = true
		_ = mc.master.Close()
		mc.input.Unlock()
		<-mc.pumped
	}
	_ = mc.logFile.Close()
	close(mc.done)
	mc.mu.Unlock()
}

// SendInput writes to the terminal of a command run in one.
func (s *Server) SendInput(_ context.Context, req *guestdv1.SendInputRequest) (*guestdv1.SendInputResponse, error) {
	s.mu.Lock()
	mc, ok := s.cmds[req.GetId()]
	s.mu.Unlock()
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("no command %s", req.GetId()))
	}
	if mc.master == nil || !mc.ttyInput {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("command %s does not read its input from a terminal", req.GetId()))
	}
	mc.input.Lock()
	defer mc.input.Unlock()
	if mc.inputClosed {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("command %s has exited", req.GetId()))
	}
	if _, err := mc.master.Write(req.GetData()); err != nil {
		// EIO: nothing holds the terminal's other end, the command having
		// exited; a deadline: waitCommand, which alone sets one, closes it.
		if errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("command %s has exited", req.GetId()))
		}
		return nil, connect.NewError(connect.CodeInternal, "write to its terminal: "+err.Error())
	}
	return &guestdv1.SendInputResponse{}, nil
}

// withEnvDefault sets key=value in env unless env sets key. An empty env
// means the process's own, as exec.Cmd takes it.
func withEnvDefault(env []string, key, value string) []string {
	if len(env) == 0 {
		env = os.Environ()
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			return env
		}
	}
	return append(slices.Clip(env), key+"="+value)
}

func (mc *managedCmd) snapshot() *guestdv1.CommandStatus {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	var logBytes int64
	if st, err := os.Stat(mc.logPath); err == nil {
		logBytes = st.Size()
	}
	var cgPath string
	var memAnon, memAnonPeak, memSwap, memPeak, swapPeak, cpuUsec int64
	if mc.cg != nil {
		cgPath = mc.cg.path
		if mc.state != guestdv1.CommandState_COMMAND_STATE_EXITED {
			st := mc.cg.stats()
			memAnon, memSwap, cpuUsec = st.memAnon, st.memSwap, st.cpuUsec
			mc.recordStatsLocked(st)
			memAnonPeak, memPeak, swapPeak = mc.peakAnon, mc.peakMem, mc.peakSwap
		} else {
			memAnonPeak = mc.peakAnon
			memPeak = mc.peakMem
			swapPeak = mc.peakSwap
			cpuUsec = mc.finalCPUUsec
		}
	}
	return &guestdv1.CommandStatus{
		Id:                 mc.id,
		State:              mc.state,
		ExitCode:           int32(mc.exit),
		Signal:             int32(mc.signal),
		OomKilled:          mc.oomKilled,
		Result:             mc.result,
		MainPid:            int32(mc.mainPID),
		Cgroup:             cgPath,
		MemoryAnon:         memAnon,
		MemoryAnonPeak:     memAnonPeak,
		MemorySwap:         memSwap,
		MemoryPeak:         memPeak,
		MemorySwapPeak:     swapPeak,
		WorkDiskTotalBytes: mc.workDiskTotal,
		WorkDiskAvailBytes: mc.workDiskAvail,
		CpuUsec:            cpuUsec,
		LogBytes:           logBytes,
		StartedMs:          mc.started,
		ExitedMs:           mc.exited,
		Error:              mc.errMsg,
	}
}

func (s *Server) Status(_ context.Context, req *guestdv1.StatusRequest) (*guestdv1.StatusResponse, error) {
	s.mu.Lock()
	var list []*managedCmd
	if len(req.GetIds()) == 0 {
		for _, mc := range s.cmds {
			list = append(list, mc)
		}
	} else {
		for _, id := range req.GetIds() {
			if mc, ok := s.cmds[id]; ok {
				list = append(list, mc)
			}
		}
	}
	s.mu.Unlock()

	out := make(map[string]*guestdv1.CommandStatus, len(list))
	for _, mc := range list {
		out[mc.id] = mc.snapshot()
	}
	return &guestdv1.StatusResponse{Commands: out}, nil
}

func (s *Server) getCmd(id string) (*managedCmd, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mc, ok := s.cmds[id]
	return mc, ok
}

func (s *Server) StopCommand(_ context.Context, req *guestdv1.StopCommandRequest) (*guestdv1.CommandStatus, error) {
	mc, ok := s.getCmd(req.GetId())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown command "+req.GetId())
	}
	grace := time.Duration(req.GetGraceMs()) * time.Millisecond
	if grace <= 0 {
		grace = 3 * time.Second
	}
	s.stopManagedCmd(mc, grace)
	return mc.snapshot(), nil
}

func (s *Server) stopManagedCmd(mc *managedCmd, grace time.Duration) {
	mc.mu.Lock()
	if mc.state == guestdv1.CommandState_COMMAND_STATE_EXITED {
		mc.mu.Unlock()
		return
	}
	cg := mc.cg
	wasFrozen := mc.state == guestdv1.CommandState_COMMAND_STATE_FROZEN
	mc.mu.Unlock()

	if wasFrozen {
		if cg != nil {
			_ = cg.thaw()
		} else {
			_ = mc.group.Signal(syscall.SIGCONT)
		}
	}
	_ = mc.group.Signal(syscall.SIGTERM)

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-mc.done:
		return
	case <-timer.C:
		if cg != nil {
			cg.killAll()
		}
		_ = mc.group.Signal(syscall.SIGKILL)
		<-mc.done
	}
}

func (s *Server) FreezeCommand(_ context.Context, req *guestdv1.FreezeCommandRequest) (*guestdv1.CommandStatus, error) {
	mc, ok := s.getCmd(req.GetId())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown command "+req.GetId())
	}
	mc.mu.Lock()
	if mc.state == guestdv1.CommandState_COMMAND_STATE_EXITED {
		mc.mu.Unlock()
		return mc.snapshot(), nil
	}
	var err error
	if mc.cg != nil {
		err = mc.cg.freeze()
	} else {
		err = mc.group.Signal(syscall.SIGSTOP)
	}
	if err == nil {
		mc.state = guestdv1.CommandState_COMMAND_STATE_FROZEN
	}
	mc.mu.Unlock()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "freeze command: "+err.Error())
	}
	return mc.snapshot(), nil
}

func (s *Server) ThawCommand(_ context.Context, req *guestdv1.ThawCommandRequest) (*guestdv1.CommandStatus, error) {
	mc, ok := s.getCmd(req.GetId())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown command "+req.GetId())
	}
	mc.mu.Lock()
	if mc.state == guestdv1.CommandState_COMMAND_STATE_EXITED {
		mc.mu.Unlock()
		return mc.snapshot(), nil
	}
	var err error
	if mc.cg != nil {
		err = mc.cg.thaw()
	} else {
		err = mc.group.Signal(syscall.SIGCONT)
	}
	if err == nil {
		mc.state = guestdv1.CommandState_COMMAND_STATE_RUNNING
	}
	mc.mu.Unlock()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "thaw command: "+err.Error())
	}
	return mc.snapshot(), nil
}

func (s *Server) hasRunningCommand() bool {
	s.mu.Lock()
	cmds := make([]*managedCmd, 0, len(s.cmds))
	for _, mc := range s.cmds {
		cmds = append(cmds, mc)
	}
	s.mu.Unlock()
	for _, mc := range cmds {
		mc.mu.Lock()
		running := mc.state == guestdv1.CommandState_COMMAND_STATE_RUNNING
		mc.mu.Unlock()
		if running {
			return true
		}
	}
	return false
}

var syncFilesystemsFn = syncFilesystems

func (s *Server) doSyncFS() {
	if s.syncFS != nil {
		s.syncFS()
		return
	}
	if !s.allowPowerOff {
		return
	}
	syncFilesystemsFn()
}

func (s *Server) doDropCaches(includeSlab bool) error {
	if s.dropCaches != nil {
		return s.dropCaches(includeSlab)
	}
	if !s.allowPowerOff {
		return nil
	}
	return dropPageCaches(includeSlab)
}

func (s *Server) doCompactMemory() error {
	if s.compactMem != nil {
		return s.compactMem()
	}
	if !s.allowPowerOff {
		return nil
	}
	return compactMemory()
}

func (s *Server) readCleanFileBytes() int64 {
	if s.cleanFileBytes != nil {
		return s.cleanFileBytes()
	}
	return guestCleanFileBytes()
}

func (s *Server) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Server) Reclaim(_ context.Context, req *guestdv1.ReclaimRequest) (*guestdv1.ReclaimResponse, error) {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	// Flush dirty pages, drop slab/dentry/inode caches (drop_caches=3), and
	// run unconditional memory compaction only when the VM is quiescent (idle
	// or all commands frozen/exited). While a build/test is actively running:
	// - global sync() blocks behind active cladefs writers;
	// - drop_caches=3 evicts dentry/inode caches and invokes synchronize_rcu_normal,
	//   colliding with stat-heavy workloads (e.g. Bazel action cache checks)
	//   and causing kernel spin storms under vCPU overcommit (board #17086);
	// - unconditional compact_memory=1 triggers synchronous multi-vCPU page
	//   migration even when no clean page cache was freed.
	running := s.hasRunningCommand()
	if !running {
		s.doSyncFS()
	}
	var before int64
	if running {
		before = s.readCleanFileBytes()
	}
	_ = s.doDropCaches(!running)
	if req.GetId() != "" && req.GetBytes() > 0 {
		if mc, ok := s.getCmd(req.GetId()); ok && mc.cg != nil {
			_ = mc.cg.reclaim(req.GetBytes())
		}
	}
	if !running || before-s.readCleanFileBytes() >= defaultFileCacheMinFreed {
		_ = s.doCompactMemory()
	}
	return &guestdv1.ReclaimResponse{}, nil
}

func (s *Server) inspectTarget(id string) (inspect.Target, error) {
	if id == "" {
		return inspect.Target{}, api.Errorf(api.CodeInvalidArgs, "command id is required")
	}
	mc, ok := s.getCmd(id)
	if !ok {
		return inspect.Target{}, api.Errorf(api.CodeNotFound, "command %s not found in guest VM", id)
	}
	mc.mu.Lock()
	state := mc.state
	mainPID := mc.mainPID
	var cgPath string
	if mc.cg != nil {
		cgPath = strings.TrimPrefix(mc.cg.path, "/sys/fs/cgroup")
	}
	mc.mu.Unlock()

	if state == guestdv1.CommandState_COMMAND_STATE_EXITED {
		return inspect.Target{}, api.Errorf(api.CodeConflict, "command %s has already ended; live inspection only applies while running", id)
	}
	host, _ := os.Hostname()
	t := inspect.Target{
		CommandID: id,
		UnitName:  "hotbed-" + id,
		Cgroup:    cgPath,
		MainPID:   mainPID,
		Hostname:  host,
		Kernel:    kernelRelease(),
		Arch:      runtime.GOARCH,
	}
	if s.profiler != nil {
		t.ProfileWindow = func(fromMs, toMs int64) *pb.CommandProfile {
			return s.profiler.Query(id, &pb.GetProfileRequest{
				Target: &pb.GetProfileRequest_CommandId{CommandId: id},
				FromMs: fromMs,
				ToMs:   toMs,
				Limit:  100,
			}, true)
		}
	}
	return t, nil
}

func (s *Server) InspectCommand(ctx context.Context, req *pb.InspectCommandRequest) (*pb.InspectCommandResponse, error) {
	target, err := s.inspectTarget(req.GetId())
	if err != nil {
		return nil, err
	}
	return s.inspector.Inspect(ctx, target, req)
}

func (s *Server) TraceCommand(ctx context.Context, req *pb.TraceCommandRequest, stream guestdv1connect.GuestServiceTraceCommandServerStream) error {
	target, err := s.inspectTarget(req.GetId())
	if err != nil {
		return err
	}
	var sendMu sync.Mutex
	return s.inspector.Trace(ctx, target, req, func(ch *pb.TraceCommandChunk) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(ch)
	})
}

func (s *Server) SampleCommand(ctx context.Context, req *pb.SampleCommandRequest, stream guestdv1connect.GuestServiceSampleCommandServerStream) error {
	target, err := s.inspectTarget(req.GetId())
	if err != nil {
		return err
	}
	var sendMu sync.Mutex
	return s.inspector.Sample(ctx, target, req, func(ch *pb.SampleCommandChunk) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(ch)
	})
}

func (s *Server) GetProfile(_ context.Context, req *pb.GetProfileRequest) (*pb.CommandProfile, error) {
	if node := req.GetNode(); node != "" {
		if s.profiler == nil {
			return &pb.CommandProfile{
				Node:       node,
				Kind:       req.GetKind(),
				Profiler:   profiler.EngineName,
				Live:       true,
				Active:     false,
				StatusNote: "continuous profiler not configured in guest VM",
			}, nil
		}
		return s.profiler.QueryNode(node, req), nil
	}
	cmdID := req.GetCommandId()
	if cmdID == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "command_id or node is required")
	}
	mc, ok := s.getCmd(cmdID)
	if !ok {
		return nil, api.Errorf(api.CodeNotFound, "command %s not found in guest VM", cmdID)
	}
	mc.mu.Lock()
	isLive := mc.state != guestdv1.CommandState_COMMAND_STATE_EXITED
	mc.mu.Unlock()

	if s.profiler == nil {
		return &pb.CommandProfile{
			CommandId:  cmdID,
			Kind:       req.GetKind(),
			Profiler:   profiler.EngineName,
			Live:       isLive,
			Active:     false,
			StatusNote: "continuous profiler not configured in guest VM",
		}, nil
	}
	return s.profiler.Query(cmdID, req, isLive), nil
}

func (s *Server) ForgetCommandProfile(_ context.Context, req *guestdv1.ForgetCommandProfileRequest) (*guestdv1.ForgetCommandProfileResponse, error) {
	if s.profiler != nil && req.GetId() != "" {
		s.profiler.Forget(req.GetId())
	}
	return &guestdv1.ForgetCommandProfileResponse{}, nil
}

func (s *Server) StreamLogs(ctx context.Context, req *guestdv1.StreamLogsRequest, stream guestdv1connect.GuestServiceStreamLogsServerStream) error {
	mc, ok := s.getCmd(req.GetId())
	if !ok {
		return connect.NewError(connect.CodeNotFound, "unknown command "+req.GetId())
	}
	offset := req.GetOffset()
	if offset < 0 {
		offset = 0
	}
	follow := req.GetFollow()

	f, err := os.Open(mc.logPath)
	if err != nil {
		return connect.NewError(connect.CodeInternal, "open log: "+err.Error())
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, "seek log: "+err.Error())
		}
	}

	buf := make([]byte, 32<<10)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			if err := stream.Send(&guestdv1.StreamLogsResponse{Data: bytes.Clone(buf[:n])}); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			if !follow {
				return nil
			}
			select {
			case <-mc.done:
				// Drain any final bytes written before close.
				for {
					n, err := f.Read(buf)
					if n > 0 {
						if serr := stream.Send(&guestdv1.StreamLogsResponse{Data: bytes.Clone(buf[:n])}); serr != nil {
							return serr
						}
					}
					if err != nil {
						return nil
					}
				}
			case <-ctx.Done():
				return nil
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		if rerr != nil {
			return connect.NewError(connect.CodeInternal, "read log: "+rerr.Error())
		}
	}
}

func (s *Server) ReconfigureNetwork(ctx context.Context, req *guestdv1.ReconfigureNetworkRequest) (*guestdv1.ReconfigureNetworkResponse, error) {
	ip := net.ParseIP(strings.TrimSpace(req.GetIp())).To4()
	if ip == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "invalid guest IPv4 %q", req.GetIp())
	}
	maskIP := net.ParseIP(strings.TrimSpace(req.GetNetmask())).To4()
	if maskIP == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "invalid guest netmask %q", req.GetNetmask())
	}
	ones, bits := net.IPMask(maskIP).Size()
	if bits != 32 || ones == 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "non-contiguous guest netmask %q", req.GetNetmask())
	}
	gw := net.ParseIP(strings.TrimSpace(req.GetGateway())).To4()
	if gw == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "invalid guest gateway %q", req.GetGateway())
	}
	cidr := fmt.Sprintf("%s/%d", ip.String(), ones)
	fn := s.reconfigureNet
	if fn == nil {
		fn = applyEth0Network
	}
	if err := fn(ctx, cidr, gw.String()); err != nil {
		return nil, connect.NewError(connect.CodeInternal, "reconfigure eth0: "+err.Error())
	}
	return &guestdv1.ReconfigureNetworkResponse{}, nil
}

func applyEth0Network(ctx context.Context, cidr, gateway string) error {
	ipBin, err := exec.LookPath("ip")
	if err != nil {
		for _, p := range []string{"/sbin/ip", "/usr/sbin/ip", "/bin/ip", "/usr/bin/ip"} {
			if _, serr := os.Stat(p); serr == nil {
				ipBin = p
				err = nil
				break
			}
		}
		if err != nil {
			return fmt.Errorf("ip binary not found: %w", err)
		}
	}
	steps := [][]string{
		{"addr", "flush", "dev", "eth0", "scope", "global"},
		{"addr", "add", cidr, "dev", "eth0"},
		{"link", "set", "eth0", "up"},
		{"route", "replace", "default", "via", gateway, "dev", "eth0"},
	}
	for _, args := range steps {
		if out, err := exec.CommandContext(ctx, ipBin, args...).CombinedOutput(); err != nil {
			return fmt.Errorf("ip %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func (s *Server) Shutdown(ctx context.Context, req *guestdv1.ShutdownRequest) (*guestdv1.ShutdownResponse, error) {
	if req.GetStopCommands() {
		s.mu.Lock()
		all := make([]*managedCmd, 0, len(s.cmds))
		for _, mc := range s.cmds {
			all = append(all, mc)
		}
		s.mu.Unlock()
		for _, mc := range all {
			s.stopManagedCmd(mc, 2*time.Second)
		}
	}
	if s.beforeSync != nil && (req.GetSyncFs() || req.GetPowerOff()) {
		s.beforeSync(ctx)
	}
	var (
		normErr   error
		repoHeads []*guestdv1.RepoHead
	)
	if req.GetNormalizeWorkOwner() {
		// Compact accumulated git sync packs before ownership normalization so
		// captured warm bases start with <= 1 non-promisor pack and any newly
		// written pack/idx files are chowned to the workspace user before sync.
		s.compactWorkReposBeforeCapture(ctx)
		t0 := time.Now()
		chowned, err := s.normalizeWorkDirOwner(ctx)
		if err != nil {
			s.log.Warn("normalize /work ownership before capture failed", "chowned", chowned, "elapsed", time.Since(t0).Round(time.Millisecond), "err", err)
			normErr = err
		} else {
			if chowned > 0 || time.Since(t0) >= time.Second {
				s.log.Info("normalized /work ownership before capture", "chowned", chowned, "elapsed", time.Since(t0).Round(time.Millisecond))
			}
			repoHeads = s.probeCaptureRepoHeads(ctx)
		}
	}
	if req.GetSyncFs() {
		s.doSyncFS()
	}
	// Quiesce the root XFS filesystem (MS_REMOUNT|MS_RDONLY or FIFREEZE)
	// synchronously BEFORE returning ShutdownResponse so the flush runs inside
	// the host's 3m SyncShutdownTimeout rather than racing the 5s post-RPC
	// ShutdownTimeout (board 16942). Only quiesce when powering off cleanly
	// without a normalization error so a failed capture leaves the guest live.
	var thaw func()
	quiesced := false
	if req.GetSyncFs() && req.GetPowerOff() && s.allowPowerOff && normErr == nil {
		thaw = s.quiesceFS()
		quiesced = true
	}
	if req.GetPowerOff() && s.allowPowerOff {
		go func() {
			time.Sleep(50 * time.Millisecond)
			if quiesced && !s.customPower {
				if err := rebootGuest(); err != nil && thaw != nil {
					thaw()
				}
				return
			}
			if err := s.powerOff(); err != nil && thaw != nil {
				thaw()
			}
		}()
	}
	if normErr != nil {
		return nil, connect.NewError(connect.CodeInternal, "normalize /work ownership: "+normErr.Error())
	}
	return &guestdv1.ShutdownResponse{RepoHeads: repoHeads}, nil
}

func exitCodeOf(err error) int {
	code, _ := exitStatusOf(err)
	return code
}

// checkWorkDir validates cmd.Dir before fork/exec so a missing or non-directory
// working directory reports that directly instead of Go's misleading
// "fork/exec <binary>: no such file or directory" from chdir(2) ENOENT.
func checkWorkDir(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("working directory %s does not exist", dir)
		}
		return fmt.Errorf("working directory %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("working directory %s is not a directory", dir)
	}
	return nil
}

// commandWithEnv constructs an *exec.Cmd resolving a bare argv[0] against the
// PATH in env rather than guestd's own PID-1 PATH (which lacks workspace tool
// directories such as /work/.hotbed/bin).
func startCommandError(argv []string, err error) error {
	if errors.Is(err, exec.ErrNotFound) ||
		errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ENAMETOOLONG) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.ENOEXEC) ||
		errors.Is(err, syscall.EISDIR) ||
		errors.Is(err, syscall.ENOTDIR) {
		msg := "start command: " + err.Error()
		if len(argv) > 0 &&
			(errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENAMETOOLONG)) &&
			looksLikeShellCommand(argv[0]) {
			msg += "; argv[0] is executed directly without a shell — pass e.g. sh -c '...' to run shell syntax"
		}
		return connect.NewError(connect.CodeFailedPrecondition, msg)
	}
	return connect.NewError(connect.CodeInternal, "start command: "+err.Error())
}

func looksLikeShellCommand(arg0 string) bool {
	return strings.ContainsAny(arg0, " \t\n;|") || strings.Contains(arg0, "&&")
}

func commandWithEnv(argv, env []string) (*exec.Cmd, error) {
	name := argv[0]
	path := name
	if !strings.Contains(name, "/") {
		resolved, err := lookPathInEnv(name, env)
		if err != nil {
			return nil, err
		}
		path = resolved
	}
	cmd := &exec.Cmd{
		Path: path,
		Args: append([]string(nil), argv...),
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	return cmd, nil
}

func lookPathInEnv(file string, env []string) (string, error) {
	pathVal, hasPath := "", false
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = v
			hasPath = true
		}
	}
	if !hasPath {
		return exec.LookPath(file)
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, file)
		fi, err := os.Stat(candidate)
		if err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
}
