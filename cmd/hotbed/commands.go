package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/alecthomas/kong"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/apicmd"
	"github.com/semistrict/hotbed/internal/setup"
	"github.com/semistrict/hotbed/internal/version"
	"github.com/semistrict/hotbed/internal/worker"
)

// deps is what commands use from the outside world, so tests can replace it.
type deps struct {
	// here is where the command runs: its environment and working directory.
	here
	// http calls the API; stream reads output, which has no deadline.
	http, stream *http.Client
	check        worker.Check
	// controller is the controller client commands call (localController).
	controller func() (string, error)
	stdin      io.Reader
	stdout     io.Writer
	stderr     io.Writer
	// rideOut is how long a call waits for the controller or a worker that
	// is out of reach, as when restarting, before failing; 0 not to wait.
	rideOut time.Duration
	// silence is how long a stream that sends keepalives (FollowLog,
	// WatchWorkspace) may say nothing before it is taken for dead and called
	// again; 0 not to listen for them.
	silence time.Duration
	// cache keeps cursors read on this machine: each session's polls', and
	// each review's responses'.
	cache string
	// sessionsFile maps T3CODE_THREAD_ID / git worktree roots to default sessions
	// (default ~/.hotbed/sessions.json).
	sessionsFile string
	// build is the client's build (0 for a dev build), exe its binary, and
	// reexec runs a binary: what following the controller's build needs.
	build         int64
	exe           func() (string, error)
	reexec        func(args ...string) error
	startDetached func(*exec.Cmd) error
	openURL       func(ctx context.Context, url string) error
	// cockpit makes the cockpit's URLs; run sets it for a command that
	// calls the controller.
	cockpit cockpit
	// output controls how a command prints structured output (--json, --jq,
	// or plain text); run sets it from the parsed global flags.
	output outputOpts
	// call is the record of this call of hotbed, for its session's history;
	// nil for none.
	call *callRecord
	// execve replaces the process with another program (syscall.Exec).
	execve func(path string, argv, env []string) error
	// localWorker finds the worker on this machine that serves its clients
	// on a Unix socket; nil for setup.LocalWorker's.
	localWorker func() (setup.LocalWorkerSocket, error)
	// isTTY reports whether r is an interactive terminal; nil for isTerminal.
	isTTY func(io.Reader) bool
}

func (d deps) interactive() bool {
	if d.isTTY != nil {
		return d.isTTY(d.stdin)
	}
	return isTerminal(d.stdin)
}

// dashDashCommand accepts passthrough arguments after "--", parsed before kong
// so optional positional arguments (like an inferred repo name) never swallow
// the command after "--". SetDashArgs returns what kong had passed through
// from before "--": an unknown flag there, and all after it, which would be
// dropped unnoticed.
type dashDashCommand interface {
	SetDashArgs(args []string) (before []string)
}

// takesDashArgs is cmd as one that takes the words after --, if it does: an
// API command does when it has a passthrough param.
func takesDashArgs(cmd command) (dashDashCommand, bool) {
	if ac, ok := cmd.(*apiCommand); ok && ac.passthrough() == nil {
		return nil, false
	}
	dd, ok := cmd.(dashDashCommand)
	return dd, ok
}

// command is a leaf of the command tree. Exec returns the envelope's data.
type command interface {
	Exec(ctx context.Context, d deps) (any, error)
}

// rawCommand is a command whose output is not an envelope: run, attached,
// prints its command's output and exits with its status. When it fails
// before the command starts, it prints an envelope like any other.
type rawCommand interface {
	Raw(ctx context.Context, d deps) (exitCode int, printed bool, err error)
}

const description = `Run builds, tests, and dev servers on a cluster of machines, each in a
copy-on-write fork of a repo whose main branch is already built.

For AI agents:
  hotbed skills get hotbed     Core workflow: sessions, run, poll, errors
  hotbed skills install        Install built-in guides into ~/.claude/skills
  hotbed <command> --help      Subcommands and flags for one command

Commands print concise plain text by default. Pass --json for one JSON
envelope, or --jq EXPR to filter the response JSON.`

type cliVersionFlag bool

func (cliVersionFlag) BeforeReset(app *kong.Kong, ctx *kong.Context) error {
	fmt.Fprintf(app.Stdout, "%s  %s/%s\n", version.String(), runtime.GOOS, runtime.GOARCH)
	ctx.Exit(0)
	return nil
}

type cli struct {
	JSON        bool           `name:"json" help:"Print the response as one JSON envelope."`
	JQ          string         `name:"jq" help:"Filter the response JSON with a jq expression."`
	VersionFlag cliVersionFlag `name:"version" short:"V" help:"Show hotbed's version and exit."`

	Session   sessionCmd   `cmd:"" help:"Start, inspect, list, or end sessions."`
	Run       runCmd       `cmd:"" help:"Run a command on a cluster node (--arch, --runtime narrow placement), syncing local checkout edits first."`
	Shell     shellCmd     `cmd:"" help:"Open an interactive shell over SSH in the session's workspace."`
	Sync      syncCmd      `cmd:"" help:"Sync local checkout edits to the session's workspaces."`
	Pull      pullCmd      `cmd:"" help:"Pull modified, added, and deleted repo files from the session's workspace back into the local checkout."`
	Logs      logsCmd      `cmd:"" help:"Print or follow a command's raw output (-f re-attaches until it ends and exits with its status)."`
	Stop      stopCmd      `cmd:"" help:"Stop a running or queued command."`
	Pause     pauseCmd     `cmd:"" help:"Pause a running command until resumed."`
	Resume    resumeCmd    `cmd:"" help:"Resume a paused command."`
	Start     startCmd     `cmd:"" help:"Start a queued command now, bypassing node holds."`
	Inspect   inspectCmd   `cmd:"" help:"Take a non-invasive Linux snapshot of a running command."`
	Sample    sampleCmd    `cmd:"" help:"Capture an Activity Monitor-style sample of a running command."`
	Trace     traceCmd     `cmd:"" help:"Run an active Linux trace on a live command (strace, perf, stacks, bpf)."`
	Profile   profileCmd   `cmd:"" help:"Query continuous eBPF profiles for a command or node."`
	Workspace workspaceCmd `cmd:"" help:"Inspect, copy files, snapshot, capture, migrate, or release workspaces."`
	Step      stepCmd      `cmd:"" help:"Manage repository setup steps that keep warm bases up to date."`
	Falsim    falsimCmd    `cmd:"" help:"Run L0 bare-metal Falsim simulations and manage immutable CladeFS rootfs snapshots."`
	Board     boardCmd     `cmd:"" help:"Project message board and leased DAG task queue."`
	UI        uiCmd        `cmd:"" help:"Open the controller's cockpit UI in the default browser."`
	Login     loginCmd     `cmd:"" help:"Sign in to a Hotbed controller via one-time device code."`
	Logout    logoutCmd    `cmd:"" help:"Remove locally stored credentials for a Hotbed controller."`
	Whoami    whoamiCmd    `cmd:"" help:"Show the signed-in user, active organization, and role."`
	Token     tokenCmd     `cmd:"" help:"Print the bearer token hotbed sends the controller."`
	Org       orgCmd       `cmd:"" help:"Manage organizations, members, invitations, and tokens."`
	Admin     adminCmd     `cmd:"" help:"Admin Explorer tools for Durable Objects, SQLite, and tenant GC."`
	MCP       mcpCmd       `cmd:"" name:"mcp" help:"Serve Hotbed tools, skills and events over MCP stdio."`
	Daemon    daemonCmd    `cmd:"" name:"daemon" help:"Run or manage the local Hotbed background daemon."`
	Join      joinCmd      `cmd:"" hidden:"" help:"Join this machine to a cluster as a worker (low-level; prefer hotbed worker setup)."`
	Worker    workerCmd    `cmd:"" help:"Set up and manage a local worker node on this machine."`
	Serve     serveCmd     `cmd:"" hidden:"" help:"Run the worker whose state is in DIR, until stopped (used by service units)."`
	Sandbox   sandboxCmd   `cmd:"" help:"Manage leased microVMs using a sandbox service key. Read JSON requests from stdin."`
	Skills    skillsCmd    `cmd:"" aliases:"skill" help:"Manage Agent Skills stored in hotbed and built-in guides."`
	Version   versionCmd   `cmd:"" help:"Show hotbed's version, OS, and architecture."`
	Upgrade   upgradeCmd   `cmd:"" help:"Install the controller's build over this hotbed binary."`
	API       rawAPICmd    `cmd:"" name:"api" help:"Make an authenticated HTTP or ConnectRPC request to the controller."`
}

// exited is how parse learns that kong finished the run itself, as it does
// after printing --help.
type exited struct{ code int }

// parse returns the command args name, its name, and its output options;
// what the command line does not give, the variables its env tags name in
// getenv do. When kong handled args itself (--help), cmd is nil and exitCode
// is set.
func parse(args []string, stdout io.Writer, getenv func(string) string) (invocation, error) {
	if len(args) == 0 {
		args = []string{"--help"}
	}
	if sep := slices.Index(args, "--"); sep >= 0 {
		inv, err := parseOnce(args[:sep], stdout, getenv)
		if err == nil && inv.exitCode == nil {
			if dd, ok := takesDashArgs(inv.cmd); ok {
				if before := dd.SetDashArgs(args[sep+1:]); len(before) > 0 {
					what := "unexpected argument"
					if strings.HasPrefix(before[0], "-") {
						what = "unknown flag"
					}
					inv.cmd = nil
					return inv, api.Errorf(api.CodeInvalidArgs, "%s %s of hotbed %s (before --)", what, before[0], inv.name).
						WithSuggestion(fmt.Sprintf("hotbed %s --help lists its flags; the command goes after --", inv.name))
				}
				return inv, nil
			}
		}
	}
	return parseOnce(args, stdout, getenv)
}

// invocation is what a command line says to run.
type invocation struct {
	cmd  command // nil when nothing is to run
	name string  // such as "board task claim"; empty when args name none
	opts outputOpts
	// flags is the names of those given.
	flags []string
	// exitCode is set when parsing was all there was to do: it printed help,
	// or the version.
	exitCode *int
}

// flagsGiven is the names of the flags kctx's command line gave.
func flagsGiven(kctx *kong.Context) []string {
	if kctx == nil {
		return nil
	}
	var names []string
	for _, p := range kctx.Path {
		if p.Flag != nil && !slices.Contains(names, p.Flag.Name) {
			names = append(names, p.Flag.Name)
		}
	}
	return names
}

// cliParser holds a built *kong.Kong grammar and its backing cli struct so
// repeated parseOnce calls (such as "--" retry and tests) reuse the compiled
// grammar instead of re-running kong.New's reflection and regex interpolation
// on every parse.
type cliParser struct {
	c         cli
	generated *apicmd.Kong
	parser    *kong.Kong
	envs      envFlags
	valueFmt  kong.HelpValueFormatter
	nodes     []*kong.Node
	flags     []*kong.Flag
	values    []*kong.Value
	required  []bool
	printed   invocation // what printing help or the version, which ends parsing, was
}

// Bounded free list of built parsers so GC cycles under heavy load (such as
// parallel race tests) do not repeatedly evict and rebuild the ~150-command
// kong grammar.
var cliParserPool = make(chan *cliParser, 8)

func acquireCLIParser() (*cliParser, error) {
	select {
	case p := <-cliParserPool:
		return p, nil
	default:
		return newCLIParser()
	}
}

func releaseCLIParser(p *cliParser) {
	p.reset()
	select {
	case cliParserPool <- p:
	default:
	}
}

func newCLIParser() (*cliParser, error) {
	generated, err := apiCommands()
	if err != nil {
		return nil, api.Errorf(api.CodeInternal, "%v", err)
	}
	p := &cliParser{generated: generated}
	p.valueFmt = func(v *kong.Value) string { return p.envs.helpValue(v) }
	parser, err := kong.New(&p.c, append([]kong.Option{
		kong.Name("hotbed"),
		kong.Description(description),
		kong.Writers(io.Discard, io.Discard),
		kong.Exit(func(code int) { panic(exited{code}) }),
		kong.ValueFormatter(p.valueFmt),
		kong.Help(func(o kong.HelpOptions, ctx *kong.Context) error {
			p.printed = invocation{name: commandName(ctx.Selected()), flags: []string{"help"}}
			return helpPrinter(o, ctx)
		}),
		kong.PostBuild(wholeListValues),
	}, generated.Options()...)...)
	if err != nil {
		return nil, err
	}
	p.parser = parser
	p.envs = takeEnvs(parser.Model)
	_ = kong.Visit(parser.Model.Node, func(node kong.Visitable, next kong.Next) error {
		switch n := node.(type) {
		case *kong.Node:
			p.nodes = append(p.nodes, n)
		case *kong.Flag:
			p.flags = append(p.flags, n)
		case *kong.Value:
			p.values = append(p.values, n)
			p.required = append(p.required, n.Required)
		}
		return next(nil)
	})
	return p, nil
}

func (p *cliParser) reset() {
	p.printed = invocation{}
	for _, n := range p.nodes {
		n.Active = false
	}
	for _, f := range p.flags {
		f.Negated = false
	}
	for i, v := range p.values {
		v.Set = false
		v.Active = false
		v.Required = p.required[i]
		if v.Target.IsValid() && v.Target.CanSet() {
			v.Target.SetZero()
		}
	}
	p.parser.Stdout = io.Discard
	p.parser.Stderr = io.Discard
}

func parseOnce(args []string, stdout io.Writer, getenv func(string) string) (inv invocation, err error) {
	p, err := acquireCLIParser()
	if err != nil {
		return invocation{}, err
	}
	reusable := false
	defer func() {
		if reusable {
			releaseCLIParser(p)
		}
	}()
	p.parser.Stdout = stdout
	p.parser.Stderr = stdout
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(exited)
			if !ok {
				panic(r)
			}
			inv, err = p.printed, nil
			inv.exitCode = &e.code
			reusable = true
		}
	}()
	kctx, perr := p.parser.Parse(args)
	if perr == nil {
		perr = p.envs.fill(kctx, getenv)
	}
	inv.opts = outputOpts{JSON: p.c.JSON, JQ: p.c.JQ}
	if perr != nil && !inv.opts.JSON {
		inv.opts.JSON = slices.Contains(args, "--json")
	}
	var pe *kong.ParseError
	if perr != nil && !inv.opts.machine() && errors.As(perr, &pe) && isMissingSubcommand(pe.Context, perr) {
		if herr := helpPrinter(kong.HelpOptions{ValueFormatter: p.valueFmt}, pe.Context); herr == nil {
			code := exitOK
			reusable = true
			inv.name, inv.exitCode = commandName(pe.Context.Selected()), &code
			return inv, nil
		}
	}
	if kctx == nil && pe != nil {
		kctx = pe.Context // as far as it was parsed, which names the command
	}
	inv.flags = flagsGiven(kctx)
	inv.cmd, inv.name, err = selected(p.generated, kctx, perr)
	reusable = true
	return inv, err
}

// wholeListValues takes each value of a repeatable flag or argument whole:
// kong otherwise splits one at its commas, so --env GROUPS=io,build gave a
// command GROUPS=io and a stray "build" (issue 36). Each is repeated
// instead, one value a time. An empty default, split, was no values; whole,
// it would be one empty value, so it is dropped.
func wholeListValues(k *kong.Kong) error {
	whole := func(v *kong.Value) {
		if !v.IsSlice() {
			return
		}
		v.Tag.Sep = -1
		if v.HasDefault && v.Default == "" {
			v.HasDefault = false
		}
	}
	return kong.Visit(k.Model, func(node kong.Visitable, next kong.Next) error {
		switch n := node.(type) {
		case *kong.Flag:
			whole(n.Value)
		case *kong.Value:
			whole(n)
		}
		return next(nil)
	})
}

func selected(generated *apicmd.Kong, kctx *kong.Context, err error) (command, string, error) {
	name := ""
	if kctx != nil && kctx.Selected() != nil {
		name = commandName(kctx.Selected())
	}
	if err != nil {
		// Materialize *api.Error before the pooled kong.Context is reset/reused.
		return nil, name, invalidArgs(name, err)
	}
	if p, ok := generated.Selected(kctx.Selected()); ok {
		return &apiCommand{Parsed: p}, name, nil
	}
	// Copy the selected command struct out of the pooled cli before reset().
	target := kctx.Selected().Target
	cp := reflect.New(target.Type())
	cp.Elem().Set(target)
	cmd, ok := cp.Interface().(command)
	if !ok {
		return nil, name, fmt.Errorf("%q is not a command", name)
	}
	return cmd, name, nil
}

func commandName(n *kong.Node) string {
	var parts []string
	for ; n != nil && n.Type != kong.ApplicationNode; n = n.Parent {
		parts = append([]string{n.Name}, parts...)
	}
	return strings.Join(parts, " ")
}

type versionCmd struct{}

type versionResult struct {
	Version string `json:"version"`
	Build   int64  `json:"build"` // 0 for a dev build
	Commit  string `json:"commit,omitempty"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
}

func (c *versionCmd) Exec(context.Context, deps) (any, error) {
	return versionResult{Version: version.String(), Build: version.Number(), Commit: version.Commit(), OS: runtime.GOOS, Arch: runtime.GOARCH}, nil
}
