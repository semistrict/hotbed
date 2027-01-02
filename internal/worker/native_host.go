package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/kept"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/workenv"
)

// nativeHostSpec describes a command executed directly on the worker host
// (used by macOS workers for `runtime=host`, e.g. `runs-on: macos-15` CI jobs).
type nativeHostSpec struct {
	Argv    []string
	Dir     string
	Env     []string
	LogPath string
}

type nativeProc struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	pid      int
	running  bool
	frozen   bool
	exited   bool
	exitCode int
	signal   int
	result   string
	done     chan struct{}
}

// nativeHostExecutor runs commands natively on the worker's host OS (primarily
// macOS Darwin workers for native macOS CI jobs) without booting a Linux VM.
// Each command runs in its own process group with stdout/stderr timestamped
// into its command log file so live output push and log queries work identically
// to VM commands.
type nativeHostExecutor struct {
	mu    sync.Mutex
	procs map[string]*nativeProc // unit name -> tracked process
}

func newNativeHostExecutor() *nativeHostExecutor {
	return &nativeHostExecutor{procs: map[string]*nativeProc{}}
}

func (n *nativeHostExecutor) Close() {
	n.mu.Lock()
	procs := make([]*nativeProc, 0, len(n.procs))
	for _, p := range n.procs {
		procs = append(procs, p)
	}
	n.mu.Unlock()
	for _, p := range procs {
		p.mu.Lock()
		pid, running := p.pid, p.running
		p.mu.Unlock()
		if running && pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
		}
	}
}

func (n *nativeHostExecutor) Start(_ context.Context, l launch) error {
	spec := l.native
	if len(spec.Argv) == 0 {
		return api.Errorf(api.CodeInvalidArgs, "native host command has no argv")
	}
	if spec.Dir != "" {
		if err := os.MkdirAll(spec.Dir, 0o755); err != nil {
			return fmt.Errorf("create native workspace dir %s: %w", spec.Dir, err)
		}
	}
	var logFile *os.File
	var logWriter io.Writer = io.Discard
	var tsWriter *cmdlog.TimestampWriter
	if spec.LogPath != "" {
		if err := os.MkdirAll(filepath.Dir(spec.LogPath), 0o755); err != nil {
			return fmt.Errorf("create log dir: %w", err)
		}
		f, err := os.OpenFile(spec.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("open command log %s: %w", spec.LogPath, err)
		}
		logFile = f
		tw := cmdlog.NewTimestampWriter(spec.LogPath, f)
		tsWriter = tw
		logWriter = tw
	}

	if spec.Dir != "" {
		if fi, err := os.Stat(spec.Dir); err != nil {
			if tsWriter != nil {
				_ = tsWriter.Close()
			}
			if logFile != nil {
				_ = logFile.Close()
			}
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("start native host command: working directory %s does not exist", spec.Dir)
			}
			return fmt.Errorf("start native host command: working directory %s: %w", spec.Dir, err)
		} else if !fi.IsDir() {
			if tsWriter != nil {
				_ = tsWriter.Close()
			}
			if logFile != nil {
				_ = logFile.Close()
			}
			return fmt.Errorf("start native host command: working directory %s is not a directory", spec.Dir)
		}
	}

	exe, err := lookPathInEnv(spec.Argv[0], spec.Env)
	if err != nil {
		if tsWriter != nil {
			_ = tsWriter.Close()
		}
		if logFile != nil {
			_ = logFile.Close()
		}
		return fmt.Errorf("start native host command: %w", err)
	}

	execBin, execArgs := wrapNativeHostCommand(exe, spec.Argv[1:])
	cmd := exec.Command(execBin, execArgs...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		if tsWriter != nil {
			_ = tsWriter.Close()
		}
		if logFile != nil {
			_ = logFile.Close()
		}
		return fmt.Errorf("start native host command: %w", err)
	}
	lowerNativeHostProcessPriority(cmd.Process.Pid)

	proc := &nativeProc{
		cmd:     cmd,
		pid:     cmd.Process.Pid,
		running: true,
		done:    make(chan struct{}),
	}
	n.mu.Lock()
	n.procs[l.ref.unit] = proc
	n.mu.Unlock()

	go func() {
		waitErr := cmd.Wait()
		if tsWriter != nil {
			_ = tsWriter.Close()
		}
		if logFile != nil {
			_ = logFile.Close()
		}
		exitCode := 0
		sig := 0
		result := "success"
		if waitErr != nil && !errors.Is(waitErr, exec.ErrWaitDelay) {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					sig = int(ws.Signal())
					result = "signal"
				} else {
					exitCode = ee.ExitCode()
					result = "exit-code"
				}
			} else {
				exitCode = 1
				result = "exit-code"
			}
		}
		proc.mu.Lock()
		proc.running = false
		proc.frozen = false
		proc.exited = true
		proc.exitCode = exitCode
		proc.signal = sig
		proc.result = result
		close(proc.done)
		proc.mu.Unlock()
	}()
	return nil
}

func (n *nativeHostExecutor) lookup(unitName string) *nativeProc {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.procs[unitName]
}

func (p *nativeProc) state() unit.State {
	p.mu.Lock()
	defer p.mu.Unlock()
	return unit.State{
		Loaded:   true,
		Running:  p.running,
		Frozen:   p.frozen,
		Exited:   p.exited,
		ExitCode: p.exitCode,
		Signal:   p.signal,
		Result:   p.result,
		PID:      p.pid,
	}
}

func (n *nativeHostExecutor) Status(_ context.Context, r cmdRef) (unit.State, error) {
	p := n.lookup(r.unit)
	if p == nil {
		return unit.State{Loaded: false}, nil
	}
	return p.state(), nil
}

func (n *nativeHostExecutor) StatusMany(_ context.Context, refs []cmdRef) (map[string]unit.State, time.Time, error) {
	out := make(map[string]unit.State, len(refs))
	for _, r := range refs {
		if p := n.lookup(r.unit); p != nil {
			out[r.unit] = p.state()
		} else {
			out[r.unit] = unit.State{Loaded: false}
		}
	}
	return out, time.Now(), nil
}

func (n *nativeHostExecutor) Freeze(_ context.Context, r cmdRef) error {
	p := n.lookup(r.unit)
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running || p.pid <= 0 {
		return nil
	}
	if err := syscall.Kill(-p.pid, syscall.SIGSTOP); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	p.frozen = true
	return nil
}

func (n *nativeHostExecutor) Thaw(_ context.Context, r cmdRef) error {
	p := n.lookup(r.unit)
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running || p.pid <= 0 {
		return nil
	}
	if err := syscall.Kill(-p.pid, syscall.SIGCONT); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	p.frozen = false
	return nil
}

func (n *nativeHostExecutor) Stop(ctx context.Context, r cmdRef) error {
	p := n.lookup(r.unit)
	if p == nil {
		return nil
	}
	p.mu.Lock()
	pid, running, done := p.pid, p.running, p.done
	p.mu.Unlock()
	if !running || pid <= 0 {
		return nil
	}
	_ = syscall.Kill(-pid, syscall.SIGCONT)
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func (n *nativeHostExecutor) Wait(ctx context.Context, r cmdRef) error {
	p := n.lookup(r.unit)
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (n *nativeHostExecutor) Memory(_ context.Context, _ cmdRef) (unit.MemoryUse, error) {
	return unit.MemoryUse{}, nil
}

func (n *nativeHostExecutor) Reclaim(_ context.Context, _ cmdRef, _ int64) error {
	return nil
}

func (e *Engine) nativeHostWorkspaceDir(wsID string) string {
	return filepath.Join(e.cfg.Dir, "host-workspaces", wsID)
}

func (e *Engine) isNativeHostWorkspace(wsID string) bool {
	if wsID == "" {
		return false
	}
	_, ok := e.hostWorkspaces.Load(wsID)
	return ok
}

func (e *Engine) createNativeHostWorkspace(ctx context.Context, req *pb.CreateWorkspaceRequest) (*pb.Workspace, error) {
	if e.native == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "host runtime is not enabled on this worker")
	}
	p := req.Project
	var checkoutSetup projectSetup
	if req.GetCheckoutHead() && len(p.GetRepos()) > 0 {
		var err error
		checkoutSetup, err = e.projectAt(ctx, p)
		if err != nil {
			return nil, err
		}
	}
	wsDir := e.nativeHostWorkspaceDir(req.Id)
	if err := os.MkdirAll(filepath.Join(wsDir, ".tmp"), 0o755); err != nil {
		return nil, fmt.Errorf("create native host workspace dir: %w", err)
	}
	var repos []*pb.WorkspaceRepo
	for _, r := range p.GetRepos() {
		repos = append(repos, &pb.WorkspaceRepo{Repo: r.GetId()})
		if err := os.MkdirAll(filepath.Join(wsDir, r.GetId()), 0o755); err != nil {
			_ = os.RemoveAll(wsDir)
			return nil, fmt.Errorf("create native host repo dir %s: %w", r.GetId(), err)
		}
	}
	now := e.nowMs()
	w := &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id: req.Id, Project: p.Name, BaseId: "host", NodeId: e.cfg.NodeID, Agent: req.Agent,
			Repos: repos, State: idle, CreatedAt: now, LastActiveAt: now,
			SessionId: req.SessionId, SyncHost: req.SyncHost, Runtime: runtime.KindHost, Throwaway: req.Throwaway,
		},
		Volume: "", BaseSnapshot: "", NoCapture: true, ScratchEpoch: p.GetScratchEpoch(),
	}}
	e.mu.Lock()
	if _, dup := e.workspaces[req.Id]; dup {
		e.mu.Unlock()
		_ = os.RemoveAll(wsDir)
		return nil, api.Errorf(api.CodeConflict, "workspace %s exists", req.Id)
	}
	e.hostWorkspaces.Store(req.Id, struct{}{})
	e.workspaces[req.Id] = w
	e.saveWorkspace(w, change{what: "created", detail: "native host workspace"})
	if req.GetCheckoutHead() && checkoutSetup.project != nil {
		if e.maybeStartCheckoutHeadLocked(w, checkoutSetup.project, checkoutSetup.heads, req.Placement) {
			e.stepSoon()
		}
	}
	e.mu.Unlock()
	return e.Workspace(req.Id)
}

func (e *Engine) dropNativeHostWorkspace(wsID string) {
	e.hostWorkspaces.Delete(wsID)
	_ = os.RemoveAll(e.nativeHostWorkspaceDir(wsID))
}

func (e *Engine) nativeHostBaseEnv() map[string]string {
	envMap := map[string]string{}
	for _, kv := range os.Environ() {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			envMap[kv[:eq]] = kv[eq+1:]
		}
	}
	// Ensure user toolchains (rustup-init ~/.cargo/bin, Homebrew keg-only
	// rustup/openjdk shims, mise shims, ~/.local/bin), Homebrew, and this
	// worker's own hotbed binary directory come ahead of launchd's minimal
	// /usr/bin:/bin:/usr/sbin:/sbin on PATH.
	var exeDir string
	if exe, err := os.Executable(); err == nil && exe != "" {
		envMap["HOTBED_BIN"] = exe
		exeDir = filepath.Dir(exe)
	}
	home, _ := os.UserHomeDir()
	if home != "" && envMap["HOME"] == "" {
		envMap["HOME"] = home
	}
	envMap["PATH"] = buildNativeHostPath(envMap["PATH"], exeDir, home)
	return envMap
}

func buildNativeHostPath(curPath, exeDir, home string) string {
	var parts []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		parts = append(parts, p)
	}
	add(exeDir)
	if home != "" {
		add(filepath.Join(home, ".cargo", "bin"))
		add(filepath.Join(home, ".local", "share", "mise", "shims"))
		add(filepath.Join(home, ".local", "bin"))
	}
	for _, p := range []string{
		"/opt/homebrew/opt/rustup/bin",
		"/usr/local/opt/rustup/bin",
		"/opt/homebrew/opt/openjdk/bin",
		"/usr/local/opt/openjdk/bin",
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/local/sbin",
	} {
		add(p)
	}
	for _, p := range filepath.SplitList(curPath) {
		add(p)
	}
	for _, p := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(p)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func mapToEnviron(envMap map[string]string) []string {
	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	return env
}

func (e *Engine) nativeHostGit(dir string) gitops.Git {
	return gitops.Git{
		Dir: dir,
		Env: mapToEnviron(e.nativeHostBaseEnv()),
	}
}

func (e *Engine) applyNativeHost(ctx context.Context, dir, bundle, commit, base string, subs []gitops.SubCheckout) (int, error) {
	return gitops.Apply(ctx, e.nativeHostGit(dir), bundle, commit, base, subs)
}

// nativeHostRelPath maps a workspace path (already cleaned and absolute,
// e.g. "/work/repo/file") onto a path relative to the native host workspace
// directory. Paths outside /work are rejected so file operations can never
// escape the host workspace directory.
func nativeHostRelPath(absPath string) (string, error) {
	if absPath == WorkPath {
		return ".", nil
	}
	prefix := WorkPath + "/"
	if !strings.HasPrefix(absPath, prefix) {
		return "", api.Errorf(api.CodeInvalidArgs, "path %q is outside workspace root %s (host runtime confines file access to %s)", absPath, WorkPath, WorkPath)
	}
	return strings.TrimPrefix(absPath, prefix), nil
}

// nativeKeepDir is where a native host command finds hotbed-keep: a dir of
// its own, as what else is in it would go on the command's PATH too.
func (e *Engine) nativeKeepDir() string { return filepath.Join(e.cfg.Dir, "keep-bin") }

func (e *Engine) installNativeKeep() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return kept.Install(e.nativeKeepDir(), exe)
}

func (e *Engine) nativeSpec(c *command) (nativeHostSpec, error) {
	cmd := c.cmd()
	logPath, err := e.logPath(cmd.Id)
	if err != nil {
		return nativeHostSpec{}, err
	}
	wsDir := e.nativeHostWorkspaceDir(cmd.WorkspaceId)
	dir := wsDir
	if cmd.Repo != "" {
		dir = filepath.Join(wsDir, cmd.Repo)
	}
	tmpDir := filepath.Join(wsDir, ".tmp")
	_ = os.MkdirAll(tmpDir, 0o755)

	envMap := e.nativeHostBaseEnv()
	envMap["TMPDIR"] = tmpDir
	envMap["HOTBED_WORKSPACE"] = cmd.WorkspaceId
	envMap["HOTBED_COMMAND"] = cmd.Id
	envMap["HOTBED_ENV_DIR"] = filepath.Join(wsDir, workenv.EnvDirRel)
	if u := e.progressURL(c); u != "" {
		envMap[cmdprogress.EnvVar] = u
	}
	delete(envMap, "HOTBED_BENCH")
	// Load workspace-wide env files before explicit caller --env overrides.
	if entries := workenv.Load(wsDir); len(entries) > 0 {
		for _, ent := range entries {
			val := ent.Value
			if ent.Key == "PATH" {
				cur := envMap["PATH"]
				val = strings.ReplaceAll(val, "${PATH}", cur)
				val = strings.ReplaceAll(val, "$PATH", cur)
			}
			envMap[ent.Key] = val
		}
	}
	for _, kv := range c.launchEnv() {
		if eq := strings.IndexByte(kv, '='); eq > 0 {
			envMap[kv[:eq]] = kv[eq+1:]
		}
	}
	envMap["PATH"] += string(os.PathListSeparator) + e.nativeKeepDir()
	return nativeHostSpec{
		Argv:    cmd.Args,
		Dir:     dir,
		Env:     mapToEnviron(envMap),
		LogPath: logPath,
	}, nil
}

// lookPathInEnv resolves a bare executable name (containing no path separator)
// against the PATH entry in env, falling back to exec.LookPath when env carries
// no PATH. On macOS, launchd starts hotbed worker with a minimal PATH
// (/usr/bin:/bin:/usr/sbin:/sbin), while native host commands carry a richer
// PATH in spec.Env (including /opt/homebrew/bin and ~/.cargo/bin). Because
// exec.Command resolves bare argv[0] against the parent's os.Getenv("PATH")
// rather than cmd.Env, resolving against spec.Env here ensures bare commands
// like `brew` or `cargo` work directly without wrapping in `bash -c`.
func lookPathInEnv(file string, env []string) (string, error) {
	if strings.ContainsRune(file, filepath.Separator) {
		return file, nil
	}
	var pathVal string
	var hasPath bool
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], "PATH="); ok {
			pathVal = v
			hasPath = true
			break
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
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", &exec.Error{Name: file, Err: exec.ErrNotFound}
}
