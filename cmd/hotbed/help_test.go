package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/alecthomas/kong"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestTopLevelHelpIsCompactGroupedAndHidesPlumbing(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"--help"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
	if code != exitOK {
		t.Fatalf("--help: exit %d, stderr %q", code, stderr.String())
	}
	help := stdout.String()
	if strings.Contains(help, "Other commands:") {
		t.Errorf("every visible top-level command should belong to a curated section in help.go:\n%s", help)
	}
	if n := strings.Count(help, "\n"); n > 140 {
		t.Errorf("top-level --help has %d lines; expected compact non-expanded help (<= 140 lines)", n)
	}
	for _, want := range []string{"Core workflow:", "Command control:", "Debugging & profiling:", "Cluster & infrastructure:", "Account, auth & admin:", "Local host & CLI:"} {
		if !strings.Contains(help, want) {
			t.Errorf("top-level --help missing section %q", want)
		}
	}
	// Subcommands must not be expanded into top-level help.
	for _, expanded := range []string{"session start", "board task", "workspace snapshot-rm", "agent takeover"} {
		if strings.Contains(help, expanded) {
			t.Errorf("top-level --help should not expand subcommand %q", expanded)
		}
	}
	// Low-level worker plumbing commands are hidden from top-level help,
	// while remaining callable with their own --help.
	for _, hidden := range []string{"join", "serve"} {
		for _, line := range strings.Split(help, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), hidden+"  ") {
				t.Errorf("top-level --help should hide low-level command %q: %s", hidden, line)
			}
		}
		var subOut, subErr bytes.Buffer
		if c := run(t.Context(), []string{hidden, "--help"}, deps{here: newTestHere(t, nil).here(), stdout: &subOut, stderr: &subErr}); c != exitOK {
			t.Errorf("%s --help: exit %d, stderr %q", hidden, c, subErr.String())
		}
	}
}

func TestBareGroupPrintsHelpUnlessMachineMode(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"node"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
	if code != exitOK {
		t.Fatalf("hotbed node: exit %d, stderr %q", code, stderr.String())
	}
	for _, want := range []string{"Usage: hotbed node <command> [flags]", "ls", "show", "drain", "uncordon", "retire"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("hotbed node help missing %q:\n%s", want, stdout.String())
		}
	}

	// Machine mode (--json) still returns a structured error envelope and exit 2.
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"node", "--json"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
	if code != exitInvalidArgs {
		t.Fatalf("hotbed node --json: exit %d, want %d", code, exitInvalidArgs)
	}
	var env output
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("hotbed node --json invalid JSON %q: %v", stdout.String(), err)
	}
	if env.OK || env.Error == nil {
		t.Errorf("hotbed node --json = %+v, want error envelope", env)
	}
}

func TestVersionFlagAndNoDuplicateCommit(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--version", "-V"} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{flag}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
		if code != exitOK {
			t.Fatalf("hotbed %s: exit %d, stderr %q", flag, code, stderr.String())
		}
		out := strings.TrimSpace(stdout.String())
		if !strings.Contains(out, "/") {
			t.Errorf("hotbed %s = %q, want os/arch", flag, out)
		}
	}
	// Plain `hotbed version` must not duplicate the parenthesized commit hash.
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"version"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
	if code != exitOK {
		t.Fatalf("hotbed version: exit %d, stderr %q", code, stderr.String())
	}
	if n := strings.Count(stdout.String(), "("); n > 1 {
		t.Errorf("hotbed version duplicated commit hash: %q", stdout.String())
	}
}

func TestCLIHelpDoesNotLeakInternalRPCNames(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args  []string
		avoid []string
	}{
		{[]string{"diagnostics", "--help"}, []string{"GetCommandDiagnostics"}},
		{[]string{"samples", "--help"}, []string{"The controller: membership"}},
		{[]string{"samples", "ls", "--help"}, []string{"ListCommandSamples"}},
		{[]string{"samples", "show", "--help"}, []string{"GetCommandSample"}},
		{[]string{"output", "--help"}, []string{"QueryOutput"}},
		{[]string{"detach", "--help"}, []string{"DetachCommand"}},
		{[]string{"send", "--help"}, []string{"SendInput"}},
		{[]string{"daemon-logs", "--help"}, []string{"GetDaemonLogs"}},
		{[]string{"issue", "--help"}, []string{"IssueService", "ISSUE_PROJECT"}},
		{[]string{"agent", "--help"}, []string{"AgentService"}},
		{[]string{"bench", "--help"}, []string{"BenchmarkService"}},
	}
	for _, tc := range cases {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), tc.args, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
		if code != exitOK {
			t.Fatalf("hotbed %v: exit %d, stderr %q", tc.args, code, stderr.String())
		}
		for _, bad := range tc.avoid {
			if strings.Contains(stdout.String(), bad) {
				t.Errorf("hotbed %v help leaked internal symbol %q:\n%s", tc.args, bad, stdout.String())
			}
		}
	}
}

// Every command that takes a command's ID takes -s too: an agent that names
// its session on run, logs and stop names it on the rest, and one that
// refused it (output, once) failed hundreds of times in a loop.
func TestEveryCommandTakingACommandIDTakesASession(t *testing.T) {
	t.Parallel()
	p, err := acquireCLIParser()
	if err != nil {
		t.Fatal(err)
	}
	defer releaseCLIParser(p)
	var checked []string
	for _, leaf := range p.parser.Model.Leaves(false) {
		if !slices.ContainsFunc(leaf.Positional, func(v *kong.Positional) bool {
			help := strings.ToLower(v.Help)
			return strings.Contains(help, "command's id") || strings.Contains(help, "command id")
		}) {
			continue
		}
		name := commandName(leaf)
		checked = append(checked, name)
		if !slices.ContainsFunc(leaf.Flags, func(f *kong.Flag) bool { return f.Name == "session" && f.Short == 's' }) {
			t.Errorf("hotbed %s takes a command's ID but no -s", name)
		}
	}
	for _, name := range []string{"output", "logs", "stop", "diagnostics", "samples show", "freshen show"} {
		if !slices.Contains(checked, name) {
			t.Errorf("hotbed %s was not checked, only %q", name, checked)
		}
	}
}

func TestBoardLsAliasAndActionableParseErrorSuggestions(t *testing.T) {
	t.Parallel()
	for _, alias := range []string{"ls", "list"} {
		inv, err := parse([]string{"board", alias, "-p", "hotbed"}, &bytes.Buffer{}, noEnv)
		if err != nil {
			t.Fatalf("parse board %s: %v", alias, err)
		}
		if _, ok := inv.cmd.(*boardReadCmd); !ok {
			t.Fatalf("board %s parsed as %T, want *boardReadCmd", alias, inv.cmd)
		}
	}

	// Mistyped group subcommand names valid subcommands and the exact help command.
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"board", "nope"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
	if code != exitInvalidArgs {
		t.Fatalf("hotbed board nope: exit %d, want %d", code, exitInvalidArgs)
	}
	for _, want := range []string{"valid subcommands:", "read", "post", "task", "see hotbed board --help"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("hotbed board nope stderr missing %q:\n%s", want, stderr.String())
		}
	}

	// Unknown flag on a leaf command points to that command's --help rather than generic COMMAND.
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"ci", "ls", "--no-such-flag"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
	if code != exitInvalidArgs {
		t.Fatalf("hotbed ci ls --no-such-flag: exit %d, want %d", code, exitInvalidArgs)
	}
	if !strings.Contains(stderr.String(), "see hotbed ci ls --help") {
		t.Errorf("hotbed ci ls --no-such-flag stderr missing specific help hint:\n%s", stderr.String())
	}
}

func TestLimitFlagShortAliasConsistent(t *testing.T) {
	t.Parallel()
	cases := [][]string{
		{"ps", "-n", "5"},
		{"freshen", "ls", "-n", "5"},
		{"daemon-logs", "-n", "5"},
		{"node", "show", "ubu1", "-n", "5"},
		{"placements", "-n", "5"},
		{"events", "-n", "5"},
		{"question", "ls", "-n", "5"},
		{"review", "ls", "-n", "5"},
		{"memory", "ls", "-n", "5"},
		{"skills", "ls", "-n", "5"},
		{"session", "search", "thread-1", "-n", "5"},
		{"agent", "ls", "-n", "5"},
		{"agent", "messages", "hotbed-fixer", "-n", "5"},
		{"ci", "ls", "-n", "5"},
		{"ci", "skips", "-n", "5"},
		{"board", "ls", "-n", "5"},
		{"board", "read", "-n", "5"},
		{"board", "wait", "-n", "5"},
		{"board", "task", "ls", "-n", "5"},
		{"profile", "cmd-1", "-n", "5"},
		{"admin", "discover", "-n", "5"},
	}
	for _, args := range cases {
		if _, err := parse(args, &bytes.Buffer{}, noEnv); err != nil {
			t.Errorf("parse %v failed: %v", args, err)
		}
	}
}

// Every `ls` subcommand in the CLI (both proto-generated and hand-written) must
// accept `list` as an alias, and natural aliases like `session show` and
// `workspace snapshot-ls` must resolve to their canonical subcommands.
func TestEveryLsSubcommandAcceptsListAlias(t *testing.T) {
	t.Parallel()
	p, err := acquireCLIParser()
	if err != nil {
		t.Fatal(err)
	}
	defer releaseCLIParser(p)
	var checked []string
	for _, leaf := range p.parser.Model.Leaves(false) {
		if leaf.Name != "ls" {
			continue
		}
		name := commandName(leaf)
		checked = append(checked, name)
		if !slices.Contains(leaf.Aliases, "list") {
			t.Errorf("hotbed %s does not accept `list` as an alias (aliases=%v)", name, leaf.Aliases)
		}
	}
	for _, want := range []string{"cloud ls", "session ls", "memory ls", "workspace ls", "ci ls", "review ls", "question ls", "board task ls", "step ls"} {
		if !slices.Contains(checked, want) {
			t.Errorf("expected %q among checked ls commands, got %v", want, checked)
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"cloud", "list"}, "cloud ls"},
		{[]string{"session", "list"}, "session ls"},
		{[]string{"session", "show"}, "session status"},
		{[]string{"memory", "list"}, "memory ls"},
		{[]string{"workspace", "list"}, "workspace ls"},
		{[]string{"workspace", "snapshot-ls"}, "workspace snapshots"},
		{[]string{"ci", "list"}, "ci ls"},
	} {
		inv, err := parse(tc.args, &bytes.Buffer{}, noEnv)
		if err != nil {
			t.Errorf("parse %v failed: %v", tc.args, err)
			continue
		}
		if inv.name != tc.want {
			t.Errorf("parse %v resolved to %q, want %q", tc.args, inv.name, tc.want)
		}
	}
}

// Every `show` subcommand in the CLI whose group has no distinct `get` sibling
// must accept `get` as an alias, while groups that have both (`memory`, `skills`)
// must keep their distinct `get` subcommand intact.
func TestEveryShowSubcommandAcceptsGetAlias(t *testing.T) {
	t.Parallel()
	p, err := acquireCLIParser()
	if err != nil {
		t.Fatal(err)
	}
	defer releaseCLIParser(p)
	var checked []string
	for _, leaf := range p.parser.Model.Leaves(false) {
		if leaf.Name != "show" {
			continue
		}
		hasSiblingGet := false
		if leaf.Parent != nil {
			for _, sib := range leaf.Parent.Children {
				if sib != leaf && (sib.Name == "get" || slices.Contains(sib.Aliases, "get")) {
					hasSiblingGet = true
					break
				}
			}
		}
		name := commandName(leaf)
		if hasSiblingGet {
			if slices.Contains(leaf.Aliases, "get") {
				t.Errorf("hotbed %s should not take alias `get` when a sibling already owns it", name)
			}
			continue
		}
		checked = append(checked, name)
		if !slices.Contains(leaf.Aliases, "get") {
			t.Errorf("hotbed %s does not accept `get` as an alias (aliases=%v)", name, leaf.Aliases)
		}
	}
	for _, want := range []string{"question show", "review show", "schedule show", "freshen show", "project show", "node show", "workspace show", "board task show", "step show"} {
		if !slices.Contains(checked, want) {
			t.Errorf("expected %q among checked show commands, got %v", want, checked)
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"question", "get", "1"}, "question show"},
		{[]string{"review", "get", "1"}, "review show"},
		{[]string{"schedule", "get", "nightly"}, "schedule show"},
		{[]string{"freshen", "get", "f-1"}, "freshen show"},
		{[]string{"project", "get", "hotbed"}, "project show"},
		{[]string{"node", "get", "ubu1"}, "node show"},
		{[]string{"session", "get"}, "session status"},
		{[]string{"workspace", "get"}, "workspace show"},
		{[]string{"workspace", "snapshot-get", "snap-1"}, "workspace snapshot-show"},
		{[]string{"board", "get", "1"}, "board read"},
		{[]string{"board", "task", "get", "1"}, "board task show"},
		{[]string{"memory", "get", "1"}, "memory get"},
		{[]string{"skills", "get", "hotbed"}, "skills get"},
	} {
		inv, err := parse(tc.args, &bytes.Buffer{}, noEnv)
		if err != nil {
			t.Errorf("parse %v failed: %v", tc.args, err)
			continue
		}
		if inv.name != tc.want {
			t.Errorf("parse %v resolved to %q, want %q", tc.args, inv.name, tc.want)
		}
	}
}

func TestParseBoardTaskStates(t *testing.T) {
	t.Parallel()
	open, all, err := parseBoardTaskStates("open")
	if err != nil || all {
		t.Fatalf("parseBoardTaskStates(open) = (%v, %v, %v)", open, all, err)
	}
	wantOpen := []pb.BoardTaskState{
		pb.BoardTaskState_BOARD_TASK_STATE_WAITING,
		pb.BoardTaskState_BOARD_TASK_STATE_READY,
		pb.BoardTaskState_BOARD_TASK_STATE_CLAIMED,
		pb.BoardTaskState_BOARD_TASK_STATE_BLOCKED,
	}
	if !slices.Equal(open, wantOpen) {
		t.Fatalf("open = %v, want %v", open, wantOpen)
	}
	closed, all, err := parseBoardTaskStates("closed")
	if err != nil || all {
		t.Fatalf("parseBoardTaskStates(closed) = (%v, %v, %v)", closed, all, err)
	}
	wantClosed := []pb.BoardTaskState{
		pb.BoardTaskState_BOARD_TASK_STATE_COMPLETED,
		pb.BoardTaskState_BOARD_TASK_STATE_FAILED,
		pb.BoardTaskState_BOARD_TASK_STATE_CANCELED,
	}
	if !slices.Equal(closed, wantClosed) {
		t.Fatalf("closed = %v, want %v", closed, wantClosed)
	}
	states, all, err := parseBoardTaskStates("ALL")
	if err != nil || !all || len(states) != 0 {
		t.Fatalf("parseBoardTaskStates(ALL) = (%v, %v, %v), want (nil, true, nil)", states, all, err)
	}
	if _, _, err := parseBoardTaskStates("bogus"); err == nil {
		t.Fatal("expected error for bogus state")
	}
}
