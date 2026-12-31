package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/outq"
	"github.com/semistrict/hotbed/internal/worker"
	"golang.org/x/sys/unix"
)

// commandFlags are what a command is run with, by hotbed run and by a
// scheduled command alike.
type commandFlags struct {
	Priority    string   `default:"normal" help:"Scheduling priority: low (-10), normal (0), high (10), urgent (20), or an integer from -100 to 100. Higher priority is admitted first, among sessions of the same priority (hotbed session priority); nothing running is preempted for it."`
	Env         []string `help:"KEY=VALUE for the command. Repeatable."`
	Kind        string   `enum:",build,test,check,server,shell" default:"" help:"What it is, for history and build metrics: build, test, check, server or shell (default: server when --port is set, otherwise shell; pass build, test, check or server explicitly when classifying runs)."`
	Bench       bool     `help:"Run it as a measurement: alone among measurements on the node, once running work leaves it room, on the node's measurement CPUs, which no other command uses meanwhile, isolated for its whole run (cache, memory bandwidth, IRQs, others' clocks and disk IO where the node has them), never swapped or parked. It fails if the isolation was lost."`
	SoftLimit   string   `help:"Pause the command (freeze it, its memory to swap) once it has run this long without ending, such as 10m: counted from its start and again each time you wait on it (attached run, hotbed logs -f), which resumes it. 0 for none (default: 10m attached — raised to at least --expect/--wait when longer — none detached, scheduled or --bench)."`
	HardLimit   string   `help:"Stop the command this long after it started, paused or not, such as 2h; 0 for none, unless it has a soft limit (default: 2h attached or with a soft limit, else none)."`
	KeepIdle    bool     `help:"Keep the command running while it holds over a quarter of the node's memory for work and keeps under half a core busy, which otherwise stops it as idle after 5 minutes: for one that rightly holds much memory while idle."`
	VMCPUs      int      `name:"vm-cpus" help:"vCPUs its VM's guest sees (default: all usable host CPUs, up to 64 on Firecracker). It sizes the VM only: admission goes by what commands are measured to use. vm runtime only."`
	VMMem       string   `name:"vm-mem" default:"0" help:"Memory its VM's guest sees, such as 16G (default: up to 32G of usable host RAM, scaled up automatically when --mem or estimated memory exceeds it). It sizes the VM only, as --vm-cpus does. vm runtime only."`
	Description string   `name:"description" short:"d" help:"Short text description of what this command does (required for --detach / long-running commands, shell scripts over 20 chars, and single commands over 60 chars; displayed in ps/poll/cockpit and used to generate the command's ID slug)."`
}

// filterFlags are a run's output filter (pb.OutputFilter), given beside
// the command, never piped inside it: the command runs as written, all of
// its output is kept, and what reads it shows it filtered.
type filterFlags struct {
	Grep       []string `short:"g" sep:"none" help:"Show only the lines of its output matching this RE2 regular expression (repeatable: any of them), with --context lines around each. All of its output is kept: hotbed output ID --unfiltered reads it, or filters it again."`
	Exclude    []string `sep:"none" help:"Never show the lines of its output matching this RE2 regular expression, as matches or context (repeatable), as grep -v."`
	IgnoreCase bool     `name:"ignore-case" short:"i" help:"Match --grep and --exclude ignoring case."`
	Context    int      `short:"C" help:"Lines of context to show around each --grep match."`
	Head       int      `help:"Show only the first N lines of its output (or, with --grep, matches)."`
	Tail       int      `short:"n" help:"Show only the last N lines of its output (or, with --grep, matches)."`
}

// filter is the filter the flags give; nil for none.
func (f filterFlags) filter() (*pb.OutputFilter, error) {
	for _, n := range []struct {
		flag string
		v    int
	}{{"--context", f.Context}, {"--head", f.Head}, {"--tail", f.Tail}} {
		if n.v < 0 || n.v > math.MaxInt32 {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s %d: give a count from 0 to %d", n.flag, n.v, math.MaxInt32)
		}
	}
	out := &pb.OutputFilter{
		Grep: f.Grep, Exclude: f.Exclude, IgnoreCase: f.IgnoreCase,
		Context: int32(f.Context), Head: int32(f.Head), Tail: int32(f.Tail),
	}
	if outq.FilterEmpty(out) {
		if f.IgnoreCase {
			return nil, api.Errorf(api.CodeInvalidArgs, "--ignore-case widens --grep and --exclude: give one")
		}
		return nil, nil
	}
	if err := outq.CheckFilter(out); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err).
			WithSuggestion("--grep and --exclude take RE2 regular expressions (https://github.com/google/re2/wiki/Syntax); --head and --tail one count")
	}
	return out, nil
}

// args are the flags that give the filter again, for a command line to
// copy.
func (f filterFlags) args() []string {
	var parts []string
	for _, g := range f.Grep {
		parts = append(parts, "--grep", g)
	}
	for _, x := range f.Exclude {
		parts = append(parts, "--exclude", x)
	}
	if f.IgnoreCase {
		parts = append(parts, "-i")
	}
	for _, n := range []struct {
		flag string
		v    int
	}{{"--context", f.Context}, {"--head", f.Head}, {"--tail", f.Tail}} {
		if n.v != 0 {
			parts = append(parts, n.flag, strconv.Itoa(n.v))
		}
	}
	return parts
}

// The time limits of an attached hotbed run, unless it says otherwise: the
// agent waiting on it gets control back after the soft limit, with the
// command paused, and a command no one comes back for is stopped after the
// hard limit.
const (
	defaultSoftLimit = 10 * time.Minute
	defaultHardLimit = 2 * time.Hour
)

// placementFlags narrow where a run may go; the controller picks among
// the nodes left.
type placementFlags struct {
	Node    string `help:"Pin to one node by host name (discouraged: prefer --arch, --runtime, --bench, --vm-cpus, or --vm-mem so the controller can balance load and avoid offline nodes)."`
	Arch    string `enum:",amd64,arm64" default:"" help:"Run only on nodes of this architecture: amd64 or arm64."`
	Runtime string `enum:",vm,host" default:"" help:"Execution runtime: vm (microVM + cladefs) or host (native worker host OS, e.g. macOS)."`
}

func (p placementFlags) warnPinned(stderr io.Writer) {
	if p.Node != "" {
		fmt.Fprintf(stderr, "hotbed: warning: pinning --node %s is discouraged; prefer requirements (--arch, --runtime, --bench, --vm-cpus, --vm-mem) so the controller can balance load\n", p.Node)
	}
}

// warnCrossNodePlacement reports when placement either migrated the session's
// workspace onto a new node (preserving all files) or had to place a fresh
// workspace on another node (e.g. because the original workspace was busy or
// different-arch), so callers know whether untracked/gitignored build outputs
// were carried over (#17033).
func warnCrossNodePlacement(stderr io.Writer, ws *pb.Workspace, explicitFresh bool) {
	if ws == nil || ws.GetPlacement() == nil {
		return
	}
	if reason := ws.GetPlacement().GetReason(); strings.HasPrefix(reason, "moved workspace ") {
		fmt.Fprintf(stderr, "hotbed: %s\n", reason)
		return
	}
	if explicitFresh {
		return
	}
	var chosenMine bool
	var otherNodes []string
	for _, c := range ws.GetPlacement().GetCandidates() {
		if c.GetChosen() {
			chosenMine = c.GetMine()
			continue
		}
		if c.GetMine() && c.GetHostname() != "" {
			otherNodes = append(otherNodes, c.GetHostname())
		}
	}
	if chosenMine || len(otherNodes) == 0 {
		return
	}
	others := strings.Join(otherNodes, ", ")
	fmt.Fprintf(stderr, "hotbed: warning: placed in a fresh workspace %s on %s (session already has a workspace on %s); untracked/gitignored build outputs and installed packages from %s are not carried over — pass -w WORKSPACE_ID (see `hotbed session status`) to reuse it\n",
		ws.GetId(), ws.GetNode(), others, others)
}

// placement is where a run of req may go, and what it needs there.
func (p placementFlags) placement(req *pb.RunCommandRequest) *pb.Placement {
	runtime := p.Runtime
	if runtime == "" && (req.VmCpus != 0 || req.VmMemoryBytes != 0) {
		runtime = "vm" // only a VM is sized
	}
	return &pb.Placement{
		Node: p.Node, Arch: p.Arch, Bench: req.Bench, MemoryLowBytes: req.GetLimits().GetMemoryLowBytes(), Runtime: runtime,
		VmCpus: req.VmCpus, VmMemoryBytes: req.VmMemoryBytes,
	}
}

// request is the command args (kong's passthrough, with or without its
// leading --) run with these flags, in no workspace yet. An attached one
// has the default time limits.
func (f commandFlags) request(args []string, example string, attached bool) (*pb.RunCommandRequest, error) {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "no command to run").WithSuggestion(example)
	}
	if looksLikeUnsplitShellArg0(args[0]) {
		return nil, api.Errorf(api.CodeInvalidArgs, "argv[0] %q looks like a shell command string, not an executable name; hotbed run executes argv[0] directly without a shell", truncateArg0(args[0])).
			WithSuggestion(`pass separate arguments after -- (e.g. hotbed run -- cargo test), or run through bash with -c '...' (or -- bash -c '...')`)
	}
	if err := worker.ValidateEnv(f.Env); err != nil {
		return nil, err
	}
	desc, err := worker.ValidateDescription(f.Description)
	if err != nil {
		return nil, err
	}
	if desc == "" {
		if !attached {
			return nil, api.Errorf(api.CodeInvalidArgs, "a detached (long-running) command needs --description (-d): a short text description of what it does").
				WithSuggestion(`pass -d "short description" (e.g. -d "run integration tests" or -d "vite dev server")`)
		}
		if needed, limit, n := worker.NeedsCommandDescription(args); needed {
			return nil, api.Errorf(api.CodeInvalidArgs, "command is %d characters (over %d) and needs --description (-d): a short text description of what it does", n, limit).
				WithSuggestion(`pass -d "short description" (e.g. -d "run integration tests" or -d "build release binary")`)
		}
	}
	vmMem, err := parseSize(f.VMMem)
	if err != nil {
		return nil, err
	}
	if f.VMCPUs < 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "--vm-cpus %d: a VM needs at least 1", f.VMCPUs)
	}
	priority, err := parsePriority(f.Priority)
	if err != nil {
		return nil, err
	}
	var softDefault, hardDefault time.Duration
	if attached {
		hardDefault = defaultHardLimit
		if !f.Bench {
			softDefault = defaultSoftLimit
		}
	}
	soft, err := parseLimit("--soft-limit", f.SoftLimit, softDefault)
	if err != nil {
		return nil, err
	}
	if soft > 0 && f.Bench {
		return nil, api.Errorf(api.CodeInvalidArgs, "a measurement has no soft limit: pausing it would spoil its numbers").
			WithSuggestion("drop --soft-limit, and bound it with --hard-limit")
	}
	if soft > 0 {
		hardDefault = defaultHardLimit
	}
	hard, err := parseLimit("--hard-limit", f.HardLimit, hardDefault)
	if err != nil {
		return nil, err
	}
	if soft > 0 && hard == 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "a command with a soft limit needs a hard limit: paused, and no one coming back for it, it would hold its swap forever").
			WithSuggestion("give --hard-limit a duration, or drop it for the default 2h")
	}
	return &pb.RunCommandRequest{
		Args: args, Env: f.Env, Kind: f.Kind, Bench: f.Bench,
		Description: desc,
		VmCpus:      int32(f.VMCPUs), VmMemoryBytes: vmMem,
		Limits: &pb.CommandLimits{
			SoftLimitSeconds: int64(soft / time.Second), HardLimitSeconds: int64(hard / time.Second),
			Priority: priority, KeepIdle: f.KeepIdle,
		},
	}, nil
}

// parsePriority parses a scheduling priority: low (-10), normal (0), high (10),
// urgent (20), or an integer in [-100, 100]. Empty defaults to 0 (normal).
func parsePriority(s string) (int32, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	switch v {
	case "", "normal":
		return 0, nil
	case "low":
		return -10, nil
	case "high":
		return 10, nil
	case "urgent":
		return 20, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < -100 || n > 100 {
		return 0, api.Errorf(api.CodeInvalidArgs, "invalid priority %q", s).
			WithSuggestion("pass low (-10), normal (0), high (10), urgent (20), or an integer from -100 to 100")
	}
	return int32(n), nil
}

// parseLimit reads a time limit flag: a duration of whole seconds, 0 for
// none, or def when it was not given.
func parseLimit(flag, s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	d, err := parseDuration(s)
	if err != nil {
		return 0, api.Errorf(api.CodeInvalidArgs, "%s %q: %v", flag, s, err).
			WithSuggestion(flag + " takes a duration such as 30m or 2h, or 0 for none")
	}
	return d, nil
}

// parseDuration reads a duration of whole seconds, such as 30m or 2h.
func parseDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err == nil && (d < 0 || d%time.Second != 0) {
		err = errors.New("not whole seconds")
	}
	return d, err
}

type runCmd struct {
	Emulate string `enum:",arm64" default:"" help:"Run in an isolated ARM64 Linux userspace under QEMU on an amd64 VM. Slower than native. Use --arch arm64 for native hardware."`
	KVM     bool   `name:"kvm" help:"Require nested KVM (/dev/kvm) in a workspace VM before starting work."`
	controllerClient
	sessionFlag
	repoFlag
	Args          []string `arg:"" optional:"" passthrough:"" help:"The command, after --."`
	Sh            string   `name:"sh" short:"c" help:"Run a bash script string (shorthand for -- bash -c SCRIPT)."`
	NoSync        bool     `help:"Do not sync the checkout this is run in: the run then stays in the workspace the session has, whose state lives on its node alone."`
	SyncBack      bool     `name:"sync-back" help:"Pull modified, added, and deleted repo files from the workspace back into the local checkout after the command succeeds (excludes gitignored files and refuses to overwrite conflicting local edits)."`
	SyncBackPath  []string `name:"sync-back-path" help:"Limit --sync-back to specific repo-relative file or directory paths (repeatable; implies --sync-back)."`
	NoCapture     bool     `name:"no-capture" xor:"capture" help:"Do not auto-capture this run's disk state as the project's shared warm base."`
	CaptureBase   bool     `name:"capture-base" xor:"capture" help:"Start a persistent bucket-backed capture workspace that uploads incrementally to R2 and publishes its disk as the project's shared warm base once this run succeeds. If it fails or crashes partway through, prints a --resume-capture command to pick up where it left off."`
	ResumeCapture string   `name:"resume-capture" help:"Resume an interrupted persistent capture workspace (by its capture ID, as printed on failure or listed by hotbed workspace captures) on any compatible node and capture it as the project's shared warm base once this run succeeds."`
	Fresh         bool     `help:"Ignore the project's cached warm base and start from the bare OS base image (no setup steps; use 'hotbed project rebuild' to rebuild a project's warm base from scratch)."`
	FromSnapshot  string   `name:"from-snapshot" help:"Fork a new ephemeral workspace from this durable workspace snapshot ID (hotbed workspace snapshots lists them)."`
	Workspace     string   `name:"workspace" short:"w" xor:"where" help:"Run in this workspace of the session's (its ID, as hotbed run printed it): keeps the same workspace and its files, moving it automatically across compatible nodes when idle if another node is a better fit."`
	Fork          bool     `xor:"where" help:"Run in a throwaway workspace of its own: a new one, forked from the project's base with this checkout synced in, and deleted, with whatever the command left in it, once the command ends. It neither waits for the session's workspace nor changes it."`
	Detach        bool     `help:"Return once the command is queued; it runs until it ends, hotbed stop, or a time limit given. For dev servers and long jobs: it needs --mem (unless an earlier run of the same command says), and runs in a terminal in a VM; read it with hotbed output."`
	Port          int      `help:"Port a dev server listens on, for its URL."`
	Wait          string   `help:"How long to wait on the command before leaving it running, detached (exit 125): it runs on, its output kept whole for hotbed output to read. Such as 10m; 0 to wait until it ends (default: 5m; with --soft-limit, until that pauses it)."`
	// MaxOutput bounds what prints as the command runs.
	MaxOutput string `name:"max-output" help:"Print at most this much of its output as it runs, such as 64K; past it, the rest is kept whole, its last lines print as it ends, and hotbed output reads all of it. 0 to print it all (default: 32K to a terminal; all of it when stdout is a pipe or file, which reads it as data)."`
	TTY       bool   `name:"tty" xor:"tty" help:"Run it in a terminal for its input too: it reads what hotbed send types, and a prompt waits for an answer. vm runtime only. (By default a detached run in a VM gets a terminal for its output only: tools draw progress and color, hotbed output settles what they redraw, and a prompt fails at once.)"`
	NoTTY     bool   `name:"no-tty" xor:"tty" help:"Run it without a terminal: output to a file, input from /dev/null."`
	Mem       string `help:"The memory it is expected to hold at its peak, such as 4G: the node reserves it for it. A detached run needs it, unless an earlier run of the same command says."`
	Expect    string `help:"How long it is expected to take, such as 20m: its end says how it compared."`
	Ready     string `help:"With --detach, return once a line of its output matches this regular expression (it is ready): a dev server's \"listening\". Waits at most --ready-timeout."`
	ReadyPort bool   `name:"ready-port" help:"With --detach and --port, return once its port takes connections."`
	// ReadyTimeout bounds --ready and --ready-port.
	ReadyTimeout string `name:"ready-timeout" default:"2m" help:"How long --ready and --ready-port wait at most."`
	// AllowCIStep runs what refuseCIStep would refuse.
	AllowCIStep bool `name:"allow-ci-step" help:"Run it even though it is, word for word, a step of a CI job that the repo's CI runs anyway on the change's pull request or branch push (hotbed ci covers), which run otherwise refuses (CI_RUNS_THIS): for a run that must differ from CI's, such as in another environment or a debugging loop."`
	// AllowLossyPipe runs what refuseLossyPipes would refuse.
	AllowLossyPipe bool `name:"allow-lossy-pipe" help:"Run it even though its script pipes a command's output, errors too, through a filter (2>&1 | grep, rg, head, tail) that drops the rest for good, which run otherwise refuses (PIPE_DROPS_OUTPUT): for output no one will want. To keep all of it, put hotbed-keep before the command instead."`
	commandFlags
	placementFlags
	filterFlags
}

// Keep placement native and send a command that fails closed even when
// an older controller, worker or already-running guest handles the request.
func (c *runCmd) emulateARM64(req *pb.RunCommandRequest) error {
	if c.Arch != "" && c.Arch != "amd64" || c.Runtime == "host" || c.Bench || c.KVM {
		return api.Errorf(api.CodeInvalidArgs, "--emulate arm64 requires an amd64 VM without --bench or --kvm")
	}
	if c.SyncBack || len(c.SyncBackPath) != 0 || c.CaptureBase || c.ResumeCapture != "" {
		return api.Errorf(api.CodeInvalidArgs, "--emulate arm64 uses a separate checkout and cannot sync back or capture a native base")
	}
	c.Arch, c.Runtime, c.NoCapture = "amd64", "vm", true
	mode := "run"
	if c.NoSync {
		mode = "reuse"
	} else if c.Fresh {
		mode = "fresh"
	}
	req.Args = append([]string{guestd.ToolsBinary, guestd.EmulateARM64Flag, mode}, req.Args...)
	return nil
}

func (c *runCmd) prepareRunSync(ctx context.Context, repo, dir string) *preparedSync {
	// The ARM launcher owns setup. Send the files in the snapshot, but
	// never schedule their scripts on x86 first (even for a fresh VM).
	if c.Emulate != "" {
		snap, err := gitops.Snapshot(ctx, dir)
		return &preparedSync{snap: snap, err: err}
	}
	return prepareSync(ctx, repo, dir, "", 0, false)
}

func (c *runCmd) SetDashArgs(args []string) (before []string) {
	before, c.Args = c.Args, args
	return before
}

// warnRedirectedStdin warns when hotbed run is invoked with a non-empty
// redirected file or pipe on stdin, since hotbed run does not forward local
// stdin to the remote command (#17317).
func warnRedirectedStdin(stdin io.Reader, stderr io.Writer) {
	f, ok := stdin.(*os.File)
	if !ok || stderr == nil {
		return
	}
	st, err := f.Stat()
	if err != nil {
		return
	}
	switch {
	case st.Mode().IsRegular() && st.Size() > 0:
		fmt.Fprintf(stderr, "hotbed: warning: stdin is a redirected file (%s) and is not forwarded by hotbed run; use `hotbed workspace put -f FILE DEST` to upload files\n", formatBytes(st.Size()))
	case st.Mode()&os.ModeNamedPipe != 0 && pipeHasReadableBytes(f):
		fmt.Fprintf(stderr, "hotbed: warning: stdin is a pipe with buffered input and is not forwarded by hotbed run; use `hotbed workspace put -f - DEST` to upload piped data\n")
	}
}

func pipeHasReadableBytes(f *os.File) bool {
	sc, err := f.SyscallConn()
	if err != nil {
		return false
	}
	var ready bool
	_ = sc.Control(func(fd uintptr) {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, perr := unix.Poll(fds, 0)
		ready = perr == nil && n > 0 && fds[0].Revents&unix.POLLIN != 0
	})
	return ready
}

// Raw asks the controller where to run, syncs the checkout it is run in
// there, runs the command, and streams its output to stdout. Interrupting
// stops it.
func (c *runCmd) Raw(ctx context.Context, d deps) (int, bool, error) {
	progress, _ := d.stderr.(*runStartup)
	if progress != nil {
		progress.start()
		defer progress.stop() // Also stop on errors, before the CLI follows a new build.
	}
	warnRedirectedStdin(d.stdin, d.stderr)
	runArgs := c.Args
	if c.Sh != "" {
		trimmed := runArgs
		if len(trimmed) > 0 && trimmed[0] == "--" {
			trimmed = trimmed[1:]
		}
		if len(trimmed) > 0 {
			return 0, false, api.Errorf(api.CodeInvalidArgs, "cannot combine -c/--sh with positional command arguments").
				WithSuggestion("pass either -c 'SCRIPT' or -- CMD...")
		}
		runArgs = []string{"bash", "-c", c.Sh}
	}
	wantsSyncBack := c.SyncBack || len(c.SyncBackPath) > 0
	if wantsSyncBack {
		if c.Detach {
			return 0, false, api.Errorf(api.CodeInvalidArgs, "--sync-back applies files after an attached command finishes and cannot be combined with --detach").
				WithSuggestion("drop --detach, or run `hotbed pull` once the detached command finishes")
		}
		if c.Fork {
			return 0, false, api.Errorf(api.CodeInvalidArgs, "--sync-back needs the workspace alive after the command ends and cannot be combined with --fork").
				WithSuggestion("drop --fork so the session's workspace stays alive to pull changes back")
		}
		if c.NoSync {
			return 0, false, api.Errorf(api.CodeInvalidArgs, "--sync-back requires a synced local checkout and cannot be combined with --no-sync").
				WithSuggestion("drop --no-sync so hotbed syncs and pulls changes against your local checkout")
		}
	}
	req, err := c.request(runArgs, "hotbed run -- cargo test", !c.Detach)
	if err != nil {
		return 0, false, err
	}
	wait, err := c.runWait()
	if err != nil {
		return 0, false, err
	}
	if err := c.applyExpectedSoftLimit(req, wait); err != nil {
		return 0, false, err
	}
	maxOutput, err := parseSize(c.maxOutput(d.stdout))
	if err != nil {
		return 0, false, err
	}
	readyTimeout, err := parseLimit("--ready-timeout", c.ReadyTimeout, 2*time.Minute)
	if err != nil {
		return 0, false, err
	}
	if (c.Ready != "" || c.ReadyPort) && !c.Detach {
		return 0, false, api.Errorf(api.CodeInvalidArgs, "--ready and --ready-port wait for a detached run to be ready").
			WithSuggestion("add --detach")
	}
	if c.ReadyPort && c.Port == 0 {
		return 0, false, api.Errorf(api.CodeInvalidArgs, "--ready-port waits for --port: give the port it listens on")
	}
	if req.Filter, err = c.filter(); err != nil {
		return 0, false, err
	}
	if req.Filter != nil && c.MaxOutput != "" {
		return 0, false, api.Errorf(api.CodeInvalidArgs, "--max-output bounds unfiltered output as it prints: a filtered run prints what its filter shows as it ends").
			WithSuggestion("drop --max-output, or the filter")
	}
	if !c.AllowLossyPipe {
		if err := refuseLossyPipes(req.Args); err != nil {
			return 0, false, err
		}
	}
	if c.Emulate != "" {
		if err := c.emulateARM64(req); err != nil {
			return 0, false, err
		}
	}
	if c.ResumeCapture != "" {
		if c.NoCapture || c.Bench || c.Fresh || c.FromSnapshot != "" {
			return 0, false, api.Errorf(api.CodeInvalidArgs, "--resume-capture cannot be combined with --no-capture, --bench, --fresh, or --from-snapshot")
		}
	}
	if c.KVM {
		if c.Runtime != "" && c.Runtime != "vm" {
			return 0, false, api.Errorf(api.CodeInvalidArgs, "--kvm requires --runtime vm")
		}
		c.Runtime = "vm"
	}
	if c.Runtime == "host" {
		if req.VmCpus != 0 || req.VmMemoryBytes != 0 {
			return 0, false, api.Errorf(api.CodeInvalidArgs, "--vm-cpus and --vm-mem require the vm runtime, not --runtime host").
				WithSuggestion("drop --vm-cpus/--vm-mem for --runtime host, or run with --runtime vm")
		}
		if c.CaptureBase || c.ResumeCapture != "" || c.FromSnapshot != "" {
			return 0, false, api.Errorf(api.CodeInvalidArgs, "--capture-base, --resume-capture, and --from-snapshot are not supported with --runtime host")
		}
	}
	req.Tty = c.ttyMode()
	startupPhase(d.stderr, "resolving the session")
	session, err := c.sessionFlag.resolve(ctx, d)
	if err != nil {
		return 0, false, err
	}
	startupPhase(d.stderr, "identifying the checkout for session %s", session)
	repo, err := c.runRepo(ctx, d, session)
	if err != nil {
		return 0, false, err
	}
	if c.Fresh && c.NoSync && repo != "" {
		return 0, false, api.Errorf(api.CodeInvalidArgs, "--fresh with --no-sync cannot run in repo %s: a --fresh workspace starts from the bare OS base image without /work/%s or project setup steps", repo, repo).
			WithSuggestion("drop --no-sync to sync your local checkout into the fresh workspace, or run `hotbed project rebuild` to rebuild the project's warm base from scratch (cloning repos and running .hotbed/steps)")
	}
	var dir string
	var baseCommit string
	var baseCommitTime int64
	if !c.NoSync && repo != "" {
		startupPhase(d.stderr, "locating the Git checkout for %s", repo)
		if dir, err = c.checkoutOf(ctx, d, session, c.Repo, repo); err != nil {
			return 0, false, err
		}
	}
	if wantsSyncBack && dir == "" {
		return 0, false, api.Errorf(api.CodeInvalidArgs, "--sync-back requires running inside a local git checkout of the repo").
			WithSuggestion("run from your local git checkout, or use `hotbed pull --dir CHECKOUT`")
	}
	req.Estimate, err = c.givenEstimate()
	if err != nil {
		return 0, false, err
	}
	// Resolve detached runs' history-inferred estimate BEFORE snapshotting git
	// or creating a workspace: refusing a missing --mem avoids forking and
	// discarding a throwaway workspace/VM, and feeding a historical peak into
	// placement ensures the controller picks a node with enough RAM.
	if c.Detach && req.Estimate == nil {
		if cl, cerr := c.clients(d.http); cerr == nil {
			if sres, serr := cl.sessions.GetSession(ctx, &pb.GetSessionRequest{Id: session}); serr == nil && sres.GetSession().GetProject() != "" {
				startupPhase(d.stderr, "estimating resources for detached run in %s", sres.Session.Project)
				if req.Estimate, err = c.estimate(ctx, d, sres.Session.Project, repo, req.Args); err != nil {
					return 0, false, err
				}
			}
		}
	}
	memEst := req.Estimate.GetMemoryBytes()
	// Overlap independent pre-placement work: AnchorCommit (local git),
	// prepareSync (local read-only snapshot + setup steps), and refuseCIStep
	// (FindCoveringCIJobs RPC).
	// prepareSync keeps running into workspace placement so its snapshot is
	// already ready when Sync begins; any error cancels it cleanly.
	var (
		preparedSyncRes *preparedSync
		prepWG          sync.WaitGroup
		waitPrepared    func() *preparedSync
	)
	prepCtx, cancelPrep := context.WithCancel(ctx)
	defer func() {
		cancelPrep()
		prepWG.Wait()
	}()
	if dir != "" {
		prepWG.Go(func() {
			preparedSyncRes = c.prepareRunSync(prepCtx, repo, dir)
		})
	}
	anchorCtx, cancelAnchor := context.WithCancel(ctx)
	var (
		preWG         sync.WaitGroup
		worktreeDirty bool
	)
	if dir != "" {
		preWG.Go(func() {
			baseCommit, baseCommitTime = gitops.AnchorCommit(anchorCtx, dir)
		})
		preWG.Go(func() {
			worktreeDirty = gitops.WorktreeDirty(anchorCtx, dir)
		})
	}
	startupPhase(d.stderr, "checking CI coverage for %s", repo)
	ciErr := c.refuseCIStep(ctx, d, session, repo, dir, req.Args)
	if ciErr != nil {
		cancelAnchor()
		cancelPrep()
		preWG.Wait()
		return 0, false, ciErr
	}
	preWG.Wait()
	cancelAnchor()
	pl := c.placement(req)
	pl.Kvm = c.KVM
	pl.MemoryEstimateBytes = memEst
	noCapture := c.NoCapture || c.Bench
	req.NoCapture = noCapture
	var queueWait time.Duration
	if c.Detach {
		// --detach returns once the command is queued; when no node can even
		// fork a workspace right now, fail fast with NODES_BUSY instead of
		// blocking for 15m without returning a command ID.
		queueWait = -1
	} else if c.Wait != "" {
		if wait > maxQueueWait {
			queueWait = wait
			if req.Limits == nil {
				req.Limits = &pb.CommandLimits{}
			}
			req.Limits.QueueLimitSeconds = int64(wait / time.Second)
		} else if wait > 0 {
			queueWait = wait
		} else {
			queueWait = maxQueueWait
		}
	}
	if dir != "" {
		waitPrepared = func() *preparedSync {
			prepWG.Wait()
			if preparedSyncRes == nil {
				return nil
			}
			cp := *preparedSyncRes
			cp.anchor = baseCommit
			cp.anchorTime = baseCommitTime
			cp.anchorKnown = true
			return &cp
		}
	}
	var (
		ws         *pb.Workspace
		w          workerClients
		cmd        *pb.Command
		syncedHead string
	)
	for attempt := 0; ; attempt++ {
		startupPhase(d.stderr, "waiting for workspace placement for session %s", session)
		placeStartMs := time.Now().UnixMilli()
		ws, w, err = c.workspaceForWait(ctx, d, &pb.CreateWorkspaceRequest{
			Id:              c.Workspace,
			SessionId:       session,
			Repo:            repo,
			Placement:       pl,
			SyncDir:         dir,
			Throwaway:       c.Fork,
			WaitForCapacity: !c.Detach,
			NoCapture:       noCapture,
			CaptureBase:     c.CaptureBase || c.ResumeCapture != "",
			ResumeCapture:   c.ResumeCapture,
			Fresh:           c.Fresh,
			FromSnapshot:    c.FromSnapshot,
			BaseCommit:      baseCommit,
			BaseCommitTime:  baseCommitTime,
			Dirty:           worktreeDirty,
		}, queueWait)
		if err != nil {
			return 0, false, err
		}
		if c.Workspace != "" && ws.Id != c.Workspace {
			return 0, false, api.Errorf(api.CodeConflict, "%s gave workspace %s, not %s", ws.Node, ws.Id, c.Workspace).
				WithSuggestion("hotbed session status lists the session's workspaces")
		}
		// An older controller may ignore a new placement field. Verify
		// the chosen worker before syncing or starting an expensive build.
		if c.KVM {
			cl, err := c.clients(d.http)
			if err != nil {
				return 0, false, err
			}
			nodes, err := cl.cluster.ListNodes(ctx, &pb.ListNodesRequest{})
			if err != nil {
				return 0, false, err
			}
			if ws.Runtime != "vm" || !workspaceSupports(nodes.Nodes, ws, worker.CapGuestKVM) {
				if ws.Throwaway {
					c.discard(ctx, d, ws)
				}
				return 0, false, api.Errorf(api.CodePlatformNotSupported, "worker %s does not offer /dev/kvm in a workspace VM (--kvm)", ws.Node)
			}
		}
		c.warnPinned(d.stderr)
		warnCrossNodePlacement(d.stderr, ws, c.Fork || c.Fresh || c.Workspace != "")
		req.Placement = ws.Placement
		if req.Placement == nil {
			req.Placement = &pb.PlacementDecision{
				SessionId: session,
				Project:   ws.Project,
				Repo:      repo,
				NodeId:    ws.NodeId,
				Hostname:  ws.Node,
				Reason:    "controller unreachable; reused cached workspace",
				Request:   pl,
				NoSync:    dir == "",
				Throwaway: c.Fork,
			}
		}
		if req.Estimate == nil && c.Detach {
			startupPhase(d.stderr, "estimating resources for workspace %s on %s", ws.Id, ws.Node)
			if req.Estimate, err = c.estimate(ctx, d, ws.Project, repo, req.Args); err != nil {
				if ws.Throwaway {
					c.discard(ctx, d, ws)
				}
				return 0, false, err
			}
		}
		cmd, ws, syncedHead, err = c.start(ctx, d, w, ws, req, repo, dir, waitPrepared)
		if err == nil {
			break
		}
		var sc *setupCancelledError
		canReschedule := attempt == 0 &&
			errors.As(err, &sc) &&
			c.Workspace == "" && c.Node == "" && c.ResumeCapture == "" &&
			(ws.Throwaway || ws.GetCreatedAt() >= placeStartMs-5000)
		if canReschedule {
			fmt.Fprintf(d.stderr, "hotbed: setup %s on %s was cancelled (%s); releasing unstarted workspace %s and retrying placement\n",
				sc.commandID, cmp.Or(sc.node, ws.Node), sc.reason, ws.Id)
			c.discard(ctx, d, ws)
			continue
		}
		if ws.Throwaway {
			c.discard(ctx, d, ws)
		}
		c.maybePrintCaptureResume(d.stderr, ws, req.Args)
		return 0, false, err
	}
	if progress != nil {
		progress.stop()
	}
	d.call.ran(cmd.Id)
	if cmd.Project == "" {
		cmd.Project = ws.Project
	}
	if c.Detach {
		if c.Ready != "" || c.ReadyPort {
			serving := func(ctx context.Context, workspace string, port int) bool {
				return c.portServing(ctx, d, workspace, port)
			}
			if err := waitServing(ctx, w, d, cmd, c.Ready, c.ReadyPort, readyTimeout, serving); err != nil {
				c.maybePrintCaptureResume(d.stderr, ws, req.Args)
				return 0, false, err
			}
		}
		if ws.GetCaptureId() != "" {
			fmt.Fprintf(d.stderr, "hotbed: capture %s saving incrementally; if it fails or crashes, resume with:\n  %s\n",
				ws.GetCaptureId(), formatCaptureResumeCmd(c, ws.GetCaptureId(), req.Args))
		}
		d.cockpit.fill(cmd)
		if err := writeOutput(d.stdout, "run", c, cmd, d.output); err != nil {
			return 0, false, err
		}
		return exitOK, true, nil
	}
	where := ws.Id
	if ws.Throwaway {
		where = "throwaway workspace " + ws.Id
	}
	capSuffix := ""
	if ws.GetCaptureId() != "" {
		capSuffix = "capture " + ws.GetCaptureId() + "; "
	}
	if cmd.Description != "" {
		fmt.Fprintf(d.stderr, "hotbed: %s (%s) running in %s on %s (%shotbed stop -s %s %s)\n", cmd.Id, cmd.Description, where, ws.Node, capSuffix, session, cmd.Id)
	} else {
		fmt.Fprintf(d.stderr, "hotbed: %s running in %s on %s (%shotbed stop -s %s %s)\n", cmd.Id, where, ws.Node, capSuffix, session, cmd.Id)
	}
	out := &outputBudget{w: d.stdout, stderr: d.stderr, cmdID: cmd.Id, limit: maxOutput}
	var sink io.Writer = out
	if req.Filter != nil {
		// Follow until the command ends, pauses, or detaches, then print the filtered result.
		sink = io.Discard
		fmt.Fprintf(d.stderr, "hotbed: %s's output is filtered (%s): what the filter shows prints as it ends, pauses or detaches; all of it is kept (hotbed output %s --unfiltered)\n",
			cmd.Id, outq.DescribeFilter(req.Filter), cmd.Id)
	}
	ended, code, detached, err := attachFor(ctx, w, cmd.Id, session, d.interactive(), wait, sink, d.stderr)
	if ctx.Err() != nil {
		return code, true, nil
	}
	if err == nil || detached {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		switch {
		case req.Filter != nil:
			if terr := printFiltered(tctx, w, cmd.Id, ended.GetState() == pb.CommandState_COMMAND_STATE_FAILED, d.stdout); terr != nil {
				fmt.Fprintf(d.stderr, "hotbed: could not read %s's filtered output: %v; hotbed output %s reads it\n", cmd.Id, api.FromConnect(terr), cmd.Id)
			}
		case out.held > 0:
			if terr := printTail(tctx, w, cmd.Id, d.stdout); terr != nil {
				fmt.Fprintf(d.stderr, "hotbed: could not read %s's last lines: %v; hotbed output %s reads them\n", cmd.Id, api.FromConnect(terr), cmd.Id)
			}
		}
		printKept(tctx, w, ended, d.stderr)
	}
	if detached {
		fmt.Fprintln(d.stderr, detachedHelp(cmd.Id, wait))
		return exitDetached, true, nil
	}
	if err != nil || (code != exitOK && code != exitPaused) {
		c.maybePrintCaptureResume(d.stderr, ws, req.Args)
		if wantsSyncBack && err == nil && code != exitPaused {
			fmt.Fprintf(d.stderr, "hotbed: command exited %d; skipping --sync-back (run `hotbed pull` to pull changes anyway)\n", code)
		}
	}
	if err == nil && code == exitOK {
		if wantsSyncBack {
			// A reused workspace can have a different commit for the same
			// tree. Use the local snapshot for conflict checks in that case.
			if prepared := waitPrepared(); prepared != nil {
				syncedHead = prepared.snap.Commit
			}
			pullRes, perr := pullRepoChangesToCheckout(ctx, d, w, ws, repo, dir, c.SyncBackPath, syncedHead, false, false)
			if perr != nil {
				return exitError, true, perr
			}
			if pullRes.Files > 0 || pullRes.Symlinks > 0 || pullRes.Deleted > 0 {
				var parts []string
				if pullRes.Files > 0 {
					parts = append(parts, fmt.Sprintf("%d files (%s)", pullRes.Files, formatBytes(pullRes.Bytes)))
				}
				if pullRes.Symlinks > 0 {
					parts = append(parts, fmt.Sprintf("%d symlinks", pullRes.Symlinks))
				}
				if pullRes.Deleted > 0 {
					parts = append(parts, fmt.Sprintf("%d deleted", pullRes.Deleted))
				}
				fmt.Fprintf(d.stderr, "hotbed: synced back %s from %s into %s\n", strings.Join(parts, ", "), ws.Id, dir)
			} else {
				fmt.Fprintf(d.stderr, "hotbed: --sync-back: no repo files changed in %s\n", ws.Id)
			}
		}
		if looksLikeAdHocInstall(req.Args) {
			fmt.Fprintln(d.stderr, "hotbed: tip: if future workspaces need this tool or dependency, add it to .hotbed/steps with `hotbed step add NAME -- ...` (workspace-wide env vars go in $HOTBED_ENV_DIR/NAME.env)")
		}
	}
	if c.Bench && err == nil && code == exitOK {
		fmt.Fprintf(d.stderr, "hotbed: measurement %s finished; record it with `hotbed bench record --command-id %s --description \"...\" --expectations \"...\" --interpretation \"...\"` (or `--file run.json`; see `hotbed skills get hotbed-benchmarks`)\n", cmd.Id, cmd.Id)
	}
	return code, true, err
}

// applyExpectedSoftLimit raises the default attached soft limit (10m) to at
// least --expect and --wait when the caller didn't pass --soft-limit explicitly,
// so long runs like `--wait 90m --expect 60m` do not pause at 10m.
func (c *runCmd) applyExpectedSoftLimit(req *pb.RunCommandRequest, wait time.Duration) error {
	if c.SoftLimit != "" || c.Detach || c.Bench || req.Limits == nil || req.Limits.SoftLimitSeconds <= 0 {
		return nil
	}
	var expect time.Duration
	if c.Expect != "" {
		var err error
		if expect, err = parseLimit("--expect", c.Expect, 0); err != nil {
			return err
		}
	}
	soft := time.Duration(req.Limits.SoftLimitSeconds) * time.Second
	if expect > soft {
		soft = expect
	}
	if wait > soft {
		soft = wait
	}
	if secs := int64(soft / time.Second); secs > req.Limits.SoftLimitSeconds {
		req.Limits.SoftLimitSeconds = secs
		if c.HardLimit == "" && req.Limits.HardLimitSeconds > 0 && secs > req.Limits.HardLimitSeconds {
			req.Limits.HardLimitSeconds = secs
		}
	}
	return nil
}

// maybePrintCaptureResume prints a copy-pasteable resume command to stderr when
// a persistent capture run (--capture-base / --resume-capture) fails, crashes,
// or is interrupted partway through.
func (c *runCmd) maybePrintCaptureResume(stderr io.Writer, ws *pb.Workspace, args []string) {
	if ws == nil || stderr == nil {
		return
	}
	capID := ws.GetCaptureId()
	if capID == "" {
		capID = c.ResumeCapture
	}
	if capID == "" {
		return
	}
	if ws.GetCladefsCell().GetCell() == 0 && c.ResumeCapture == "" {
		return
	}
	printCaptureResumeHint(stderr, capID, ws.GetCladefsCell(), formatCaptureResumeCmd(c, capID, args))
}

func printCaptureResumeHint(stderr io.Writer, capID string, cell *pb.CladefsCell, resumeCmd string) {
	if cell != nil && cell.GetCell() > 0 {
		fmt.Fprintf(stderr, "hotbed: capture %s preserved in R2 (cell %d/%d); to resume and capture:\n  %s\n",
			capID, cell.GetTenant(), cell.GetCell(), resumeCmd)
		return
	}
	fmt.Fprintf(stderr, "hotbed: capture %s preserved in R2; to resume and capture:\n  %s\n", capID, resumeCmd)
}

func formatCaptureResumeCmd(c *runCmd, capID string, args []string) string {
	parts := []string{"hotbed", "run", "--resume-capture", capID}
	if c.Repo != "" {
		parts = append(parts, "-r", shellQuoteArg(c.Repo))
	}
	if c.NoSync {
		parts = append(parts, "--no-sync")
	}
	if c.Wait != "" {
		parts = append(parts, "--wait", shellQuoteArg(c.Wait))
	}
	if c.Detach {
		parts = append(parts, "--detach")
		if c.Mem != "" {
			parts = append(parts, "--mem", shellQuoteArg(c.Mem))
		}
	}
	if c.Description != "" {
		parts = append(parts, "-d", shellQuoteArg(c.Description))
	}
	if c.Kind != "" {
		parts = append(parts, "--kind", shellQuoteArg(c.Kind))
	}
	if c.KVM {
		parts = append(parts, "--kvm")
	}
	if c.VMCPUs > 0 {
		parts = append(parts, "--vm-cpus", strconv.Itoa(c.VMCPUs))
	}
	if c.VMMem != "" && c.VMMem != "0" {
		parts = append(parts, "--vm-mem", shellQuoteArg(c.VMMem))
	}
	for _, e := range c.Env {
		parts = append(parts, "--env", shellQuoteArg(e))
	}
	for _, a := range c.filterFlags.args() {
		parts = append(parts, shellQuoteArg(a))
	}
	if len(args) > 0 {
		parts = append(parts, "--")
		for _, a := range args {
			parts = append(parts, shellQuoteArg(a))
		}
	}
	return strings.Join(parts, " ")
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.' || ch == '/' || ch == ':' || ch == '=' || ch == '+' || ch == ',' || ch == '@') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// start runs req in ws, once it is ready and dir, a checkout of repo, is
// synced to it. It returns the updated workspace and synced HEAD alongside the
// command so callers see the ready workspace's cell, capture_id, and sync base
// even on error.
func (c *runCmd) start(ctx context.Context, d deps, w workerClients, ws *pb.Workspace, req *pb.RunCommandRequest, repo, dir string, waitPrepared func() *preparedSync) (*pb.Command, *pb.Workspace, string, error) {
	// A run waits for its workspace to be ready (its base pulled and
	// freshened), saying so; a detached one that syncs nothing is queued
	// in it at once instead.
	var err error
	if dir != "" || !c.Detach {
		readyWS, werr := waitReady(ctx, w, ws, d.stderr)
		if werr != nil {
			if readyWS != nil {
				ws = readyWS
			}
			return nil, ws, "", werr
		}
		ws = readyWS
	}
	var setup *pb.Placement
	if req.VmCpus != 0 || req.VmMemoryBytes != 0 {
		setup = &pb.Placement{VmCpus: req.VmCpus, VmMemoryBytes: req.VmMemoryBytes}
	}
	var prepared *preparedSync
	var syncedHead string
	if dir != "" {
		// An attached run waits for the steps its sync brought, saying so;
		// a detached one is queued behind them.
		if waitPrepared != nil {
			startupPhase(d.stderr, "snapshotting the local Git checkout for %s", repo)
			prepared = waitPrepared()
		}
		syncedWS, head, serr := syncSayingPreparedWithHead(ctx, w, ws, repo, dir, setup, !c.Detach, d.stderr, prepared)
		if serr != nil {
			if syncedWS != nil {
				ws = syncedWS
			}
			return nil, ws, head, serr
		}
		ws = syncedWS
		syncedHead = head
	}
	req.WorkspaceId, req.Attached, req.Port, req.Repo, req.ExpectedHead = ws.Id, !c.Detach, int32(c.Port), repo, syncedHead
	if req.Filter != nil && w.direct {
		startupPhase(d.stderr, "checking output filters on %s", ws.Node)
		if err := c.requireOutputFilters(ctx, d, ws); err != nil {
			return nil, ws, syncedHead, err
		}
	}
	startupPhase(d.stderr, "submitting the command to workspace %s on %s", ws.Id, ws.Node)
	cmd, err := runCommandWithRetry(ctx, d, w, req)
	if err != nil && dir != "" && api.CodeOf(err) == api.CodeSyncRefused {
		// On-disk HEAD in the workspace drifted from the cached synced commit
		// (e.g. an earlier command mutated git HEAD and sync had been skipped).
		// Clear the client-side cached tree and re-sync once before failing hard (#12637).
		for _, r := range ws.Repos {
			if r.Repo == repo {
				r.Tree = ""
				r.Head = ""
			}
		}
		fmt.Fprintf(d.stderr, "hotbed: workspace %s checkout drifted from synced commit; re-syncing %s...\n", ws.Id, repo)
		syncedWS, head, serr := syncSayingPreparedWithHead(ctx, w, ws, repo, dir, setup, !c.Detach, d.stderr, prepared)
		if serr != nil {
			if syncedWS != nil {
				ws = syncedWS
			}
			return nil, ws, head, serr
		}
		ws = syncedWS
		syncedHead = head
		req.Id = ""
		req.ExpectedHead = syncedHead
		cmd, err = runCommandWithRetry(ctx, d, w, req)
	}
	if err == nil {
		err = keptFilter(ctx, w, req, cmd, ws.Node, d.stderr)
	}
	return cmd, ws, syncedHead, err
}

// looksLikeUnsplitShellArg0 catches the common mistake of passing an entire
// quoted command line as a single argument (e.g. `hotbed run -- "cargo clippy"`
// or `hotbed run -- "cmd1 && cmd2"`), failing fast client-side before placement
// and VM boot.
func looksLikeUnsplitShellArg0(arg0 string) bool {
	if arg0 == "" {
		return false
	}
	if strings.ContainsAny(arg0, "\n;|") || strings.Contains(arg0, "&&") {
		return true
	}
	if strings.ContainsAny(arg0, " \t") && !strings.HasPrefix(arg0, "/") && !strings.HasPrefix(arg0, "./") {
		return true
	}
	return false
}

func truncateArg0(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 60 {
		return s[:57] + "..."
	}
	return s
}

// looksLikeAdHocInstall reports whether args appears to invoke an ad-hoc
// package or toolchain install directly inside `hotbed run` so we can surface
// a one-line non-blocking tip pointing to `.hotbed/steps` and `$HOTBED_ENV_DIR`.
func looksLikeAdHocInstall(args []string) bool {
	if len(args) == 0 {
		return false
	}
	joined := strings.ToLower(strings.Join(args, " "))
	for _, pat := range []string{
		"apt-get install",
		"apt install",
		"pip install",
		"pip3 install",
		"uv pip install",
		"pnpm install",
		"pnpm i ",
		"npm install",
		"npm ci",
		"vp i ",
		"vp install",
		"cargo install",
	} {
		if strings.Contains(joined, pat) {
			return true
		}
	}
	return joined == "pnpm i" || joined == "vp i"
}

// requireOutputFilters refuses a filtered run on this machine's own worker,
// called directly past the controller (which refuses the others), unless
// its build keeps output filters, as the controller lists it: checked before
// the run, since a worker that ignores the filter may start the command at
// once.
func (c *runCmd) requireOutputFilters(ctx context.Context, d deps, ws *pb.Workspace) error {
	cl, err := c.clients(d.http)
	if err != nil {
		return err
	}
	nodes, err := cl.cluster.ListNodes(ctx, &pb.ListNodesRequest{})
	if err != nil {
		return err
	}
	if workspaceSupports(nodes.Nodes, ws, worker.CapOutputFilter) {
		return nil
	}
	return api.Errorf(api.CodePlatformNotSupported, "worker %s does not support output filters (--grep, --exclude, --head, --tail) yet", ws.Node).
		WithSuggestion("wait for the worker to auto-upgrade to the controller's build (hotbed nodes), or run without the filter")
}

func workspaceSupports(nodes []*pb.Node, ws *pb.Workspace, capability string) bool {
	for _, n := range nodes {
		if n.Id == ws.NodeId || (ws.NodeId == "" && n.Hostname == ws.Node) {
			return slices.Contains(n.GetResources().GetCapabilities(), capability)
		}
	}
	return false
}

// keptFilter fails a run whose worker did not keep its filter: one built
// before output filters ignores the field, and would show all of the
// output as if filtered. The controller, and requireOutputFilters for this
// machine's own worker, refuse such a worker before the run; this is what
// catches one that slipped past them. The command is stopped first.
func keptFilter(ctx context.Context, w workerClients, req *pb.RunCommandRequest, cmd *pb.Command, node string, stderr io.Writer) error {
	if req.Filter == nil || cmd.Filter != nil {
		return nil
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := w.calls.StopCommand(sctx, &pb.StopCommandRequest{Id: cmd.Id}); err != nil {
		fmt.Fprintf(stderr, "hotbed: could not stop %s: %v\n", cmd.Id, api.FromConnect(err))
	}
	return api.Errorf(api.CodePlatformNotSupported, "worker %s does not support output filters yet: it ignored --grep/--exclude/--head/--tail, so %s was stopped", node, cmd.Id).
		WithSuggestion("wait for the worker to auto-upgrade to the controller's build (hotbed nodes), or run without the filter")
}

// runCommandWithRetry calls RunCommand with a client-generated ID and recovers
// from transient transport failures (such as http2: timeout awaiting response
// headers on an idle connection after waitReady/syncTo) by recycling the HTTP
// pool and checking whether the first attempt already landed via GetCommand
// before retrying RunCommand with the same ID.
func runCommandWithRetry(ctx context.Context, d deps, w workerClients, req *pb.RunCommandRequest) (*pb.Command, error) {
	if req.Id == "" {
		req.Id = worker.NewCommandID(req.Description)
	}
	// A command ID can collide independently of transport failures. Only
	// recover after an ambiguous attempt and verify the worker's identity
	// fields. Finished history may no longer carry the argument vector.
	recoverStart := func() *pb.Command {
		got, err := w.command(ctx, req.Id)
		if err != nil || got.GetId() != req.Id || got.WorkspaceId != req.WorkspaceId || (len(got.Args) > 0 && !slices.Equal(got.Args, req.Args)) {
			return nil
		}
		return got
	}
	var since time.Time
	var noticed bool
	for {
		cmd, err := w.calls.RunCommand(ctx, req)
		if err == nil {
			return cmd, nil
		}
		if ctx.Err() != nil || d.rideOut <= 0 {
			return nil, err
		}
		ae := api.FromConnect(err)
		if ae.Code == api.CodeConflict && !since.IsZero() {
			if got := recoverStart(); got != nil {
				return got, nil
			}
			return nil, err
		}
		if !ae.Retryable || (ae.Code != api.CodeControllerUnreachable && ae.Code != api.CodeWorkerUnreachable) {
			return nil, err
		}
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since) > d.rideOut {
			return nil, err
		}
		if !noticed {
			fmt.Fprintf(d.stderr, "hotbed: starting command %s hit %s; retrying\n", req.Id, ae.Message)
			noticed = true
		}
		api.ResetClientTransport(d.http)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Second):
		}
		// Check whether the previous attempt actually landed before resending.
		if got := recoverStart(); got != nil {
			return got, nil
		}
	}
}

// discard releases a throwaway workspace no command got to run in, which
// its worker would otherwise keep until the session ends. It runs on after
// an interrupt, which is what stopped the run.
func (c *runCmd) discard(ctx context.Context, d deps, ws *pb.Workspace) {
	startupPhase(d.stderr, "releasing workspace %s on %s", ws.Id, ws.Node)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	cl, err := c.clients(d.http)
	if err == nil {
		_, err = cl.workspaces.ReleaseWorkspace(ctx, &pb.ReleaseWorkspaceRequest{Id: ws.Id})
	}
	if err != nil {
		fmt.Fprintf(d.stderr, "hotbed: could not release throwaway workspace %s: %v; the session's end releases it\n", ws.Id, api.FromConnect(err))
	}
}

// attach prints an attached command's output to w until it ends or is
// paused, and returns its exit status (follow). When ctx is cancelled, only an
// interactive Ctrl-C (SIGINT on a terminal) stops the remote command; SIGTERM,
// SIGHUP, non-TTY SIGINT, or a vanished client leaves the job running on the
// node and prints how to re-attach or stop it.
func attach(ctx context.Context, wk workerClients, id, session string, interactive bool, w, stderr io.Writer) (c *pb.Command, code int, err error) {
	c, code, err = followAttached(ctx, wk, id, w, stderr)
	if ctx.Err() != nil {
		return nil, handleAttachCancel(ctx, wk, id, session, interactive, stderr), nil
	}
	return c, code, err
}

// handleAttachCancel decides whether a cancelled attach stops the remote
// command or leaves it running. Only an explicit interactive Ctrl-C (SIGINT at
// a TTY) stops the command; SIGTERM, SIGHUP, non-TTY SIGINT, or a generic
// cancellation detaches best-effort and leaves the job running.
func handleAttachCancel(ctx context.Context, wk workerClients, id, session string, interactive bool, stderr io.Writer) int {
	sig := cancelSignal(ctx)
	if interactive && sig == os.Interrupt {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, err := wk.calls.StopCommand(stopCtx, &pb.StopCommandRequest{
			Id:        id,
			SessionId: session,
			Comment:   "interrupted by Ctrl-C",
		}); err != nil {
			fmt.Fprintf(stderr, "hotbed: could not stop %s: %v\n", id, api.FromConnect(err))
		}
		return exitInterrupted
	}
	// Best-effort detach: harmless on current workers (which never reap
	// unwatched commands), protects the command on older workers during a
	// rolling upgrade, and clears the attached soft-limit pause so the
	// unattended job runs to completion.
	detachCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if _, err := wk.calls.DetachCommand(detachCtx, &pb.DetachCommandRequest{
		Id:        id,
		SessionId: session,
	}); err != nil && api.CodeOf(err) != api.CodeConflict {
		slog.Debug("detach on client signal failed", "command", id, "err", err)
	}
	why := "client cancelled"
	if sig != nil {
		why = fmt.Sprintf("local client received %s", sig)
	}
	if session != "" {
		fmt.Fprintf(stderr, "hotbed: %s; leaving %s running on the node. Re-attach: hotbed logs -f -s %s %s (or hotbed output %s --wait); stop: hotbed stop -s %s %s\n",
			why, id, session, id, id, session, id)
	} else {
		fmt.Fprintf(stderr, "hotbed: %s; leaving %s running on the node. Re-attach: hotbed logs -f %s (or hotbed output %s --wait); stop: hotbed stop %s\n",
			why, id, id, id, id)
	}
	return signalExitCode(sig)
}

func (c *runCmd) Exec(context.Context, deps) (any, error) { return nil, errors.New("run is raw") }

// runRepo is the project's repo a run syncs and runs in: the one named, or
// the one this checkout is of. Outside any checkout, with none named, it is
// none: the run starts in /work, where every repo of the project is.
func (c *runCmd) runRepo(ctx context.Context, d deps, session string) (string, error) {
	if c.Repo == "" {
		if in, err := d.inCheckout(ctx); err != nil || !in {
			return "", err
		}
	}
	return c.resolveRepo(ctx, d, session, c.Repo, "")
}

// parseSize reads 512M, 2G, 1.5G or a plain byte count.
func parseSize(s string) (int64, error) {
	s = strings.TrimSuffix(strings.TrimSpace(strings.ToUpper(s)), "B")
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		m      int64
	}{{"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"T", 1 << 40}} {
		if v, ok := strings.CutSuffix(s, u.suffix); ok {
			s, mult = v, u.m
			break
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, api.Errorf(api.CodeInvalidArgs, "size %q is not like 512M or 2G", s)
	}
	return int64(f * float64(mult)), nil
}
