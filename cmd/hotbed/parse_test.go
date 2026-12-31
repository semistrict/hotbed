package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// noEnv is an empty environment.
func noEnv(string) string { return "" }

// A flag the command does not know, before "--", is refused: kong would pass
// it, and every flag after it, through as the command, which the args after
// "--" then replace, dropping them unnoticed (an older hotbed given a newer
// flag, such as --keep-idle, ran without it and without the --mem after it).
func TestUnknownFlagBeforeDashDashIsRefused(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"run", "--no-such-flag", "--mem", "8G", "--", "true"},
		{"shell", "--no-such-flag", "--", "true"},
	} {
		_, err := parse(args, io.Discard, noEnv)
		want := "INVALID_ARGS: unknown flag --no-such-flag of hotbed " + args[0] + " (before --)"
		if err == nil || err.Error() != want {
			t.Errorf("parse %q: err %v, want %q", args, err, want)
		}
	}
	if _, err := parse([]string{"run", "make", "--", "-j8"}, io.Discard, noEnv); err == nil || err.Error() != "INVALID_ARGS: unexpected argument make of hotbed run (before --)" {
		t.Errorf("parse run make -- -j8: err %v", err)
	}

	inv, err := parse([]string{"run", "--keep-idle", "--mem", "8G", "--", "make", "test"}, io.Discard, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	run := inv.cmd.(*runCmd)
	if !run.KeepIdle || run.Mem != "8G" || !slices.Equal(run.Args, []string{"make", "test"}) {
		t.Errorf("run --keep-idle --mem 8G -- make test = keepIdle %v, mem %q, args %q", run.KeepIdle, run.Mem, run.Args)
	}
}

// The variables kong's env tags name are the command's environment, never the
// process's: a command line gives a value over them, an empty one is none,
// and help still names them. (Not parallel: it sets the process's variables,
// to show that they are not read.)
func TestEnvTagsReadTheCommandsEnvironment(t *testing.T) {
	t.Setenv("HOTBED_SESSION", "from-process")
	t.Setenv("HOTBED_CONTROLLER", "https://from-process.example")
	env := newTestHere(t, map[string]string{"HOTBED_SESSION": "from-here", "HOTBED_CONTROLLER": "https://from-here.example"})

	session := func(getenv func(string) string, args ...string) string {
		t.Helper()
		inv, err := parse(args, io.Discard, getenv)
		if err != nil {
			t.Fatalf("parse %q: %v", args, err)
		}
		switch c := inv.cmd.(type) {
		case *runCmd:
			return c.Session
		case *apiCommand:
			return c.Args.Session
		}
		t.Fatalf("parse %q gave a %T", args, inv.cmd)
		return ""
	}
	for _, tc := range []struct{ args, given []string }{
		{[]string{"run", "--", "true"}, []string{"run", "-s", "given", "--", "true"}},
		{[]string{"question", "ls"}, []string{"question", "ls", "-s", "given"}},
	} {
		if got := session(env.getenv, tc.args...); got != "from-here" {
			t.Errorf("%q in an environment naming from-here: session %q", tc.args, got)
		}
		if got := session(noEnv, tc.args...); got != "" {
			t.Errorf("%q in an empty environment: session %q, want none (not the process's)", tc.args, got)
		}
		if got := session(env.getenv, tc.given...); got != "given" {
			t.Errorf("%q: session %q, want given", tc.given, got)
		}
	}

	// A positional argument's too.
	login, err := parse([]string{"login"}, io.Discard, env.getenv)
	if err != nil {
		t.Fatal(err)
	}
	if got := login.cmd.(*loginCmd).Controller; got != "https://from-here.example" {
		t.Errorf("login's controller = %q, want https://from-here.example", got)
	}

	var help bytes.Buffer
	if inv, _ := parse([]string{"run", "--help"}, &help, noEnv); inv.exitCode == nil {
		t.Fatal("run --help did not exit")
	}
	if !strings.Contains(help.String(), "($HOTBED_SESSION)") {
		t.Errorf("run --help does not name $HOTBED_SESSION:\n%s", help.String())
	}
}

// Reusing pooled kong parsers must never leak flags, slice values, --json,
// --help, or parse-error context across consecutive calls.
func TestPooledParserResetsStateAcrossCalls(t *testing.T) {
	t.Parallel()

	// 1. Hand-written command with flags, slices, and global --json.
	inv1, err := parse([]string{"--json", "run", "--keep-idle", "--mem", "8G", "--env", "A=1", "--env", "B=2", "--", "echo", "hi"}, io.Discard, noEnv)
	if err != nil {
		t.Fatalf("first run parse: %v", err)
	}
	r1 := inv1.cmd.(*runCmd)
	if !inv1.opts.JSON || !r1.KeepIdle || r1.Mem != "8G" || !slices.Equal(r1.Env, []string{"A=1", "B=2"}) || !slices.Equal(r1.Args, []string{"echo", "hi"}) {
		t.Fatalf("first run parse mismatch: opts=%+v cmd=%+v", inv1.opts, r1)
	}

	// 2. Subsequent minimal parse of the same command must see clean defaults and
	//    must NOT mutate r1's struct fields or slices.
	inv2, err := parse([]string{"run", "--", "true"}, io.Discard, noEnv)
	if err != nil {
		t.Fatalf("second run parse: %v", err)
	}
	r2 := inv2.cmd.(*runCmd)
	if inv2.opts.JSON || r2.KeepIdle || r2.Mem != "" || len(r2.Env) != 0 || !slices.Equal(r2.Args, []string{"true"}) {
		t.Fatalf("second run parse leaked prior state: opts=%+v cmd=%+v", inv2.opts, r2)
	}
	if !r1.KeepIdle || r1.Mem != "8G" || !slices.Equal(r1.Env, []string{"A=1", "B=2"}) {
		t.Fatalf("second run parse mutated first parsed command: %+v", r1)
	}

	// 3. --help / --version exit panics must still reset and return cleanly.
	var helpBuf bytes.Buffer
	if inv, err := parse([]string{"--help"}, &helpBuf, noEnv); err != nil || inv.exitCode == nil || *inv.exitCode != 0 {
		t.Fatalf("--help: %+v err=%v", inv, err)
	}
	var verBuf bytes.Buffer
	if inv, err := parse([]string{"-V"}, &verBuf, noEnv); err != nil || inv.exitCode == nil || *inv.exitCode != 0 {
		t.Fatalf("-V: %+v err=%v", inv, err)
	}

	// 4. Generated API command after a flag-heavy parse must not leak prior Set flags.
	inv3, err := parse([]string{"ci", "ls", "-a", "-n", "7", "--sha", "abc123", "-r", "myrepo"}, io.Discard, noEnv)
	if err != nil {
		t.Fatalf("ci ls (flags): %v", err)
	}
	if len(inv3.cmd.(*apiCommand).Args.Given) < 4 {
		t.Fatalf("ci ls expected >=4 given params, got %d", len(inv3.cmd.(*apiCommand).Args.Given))
	}
	inv4, err := parse([]string{"ci", "ls"}, io.Discard, noEnv)
	if err != nil {
		t.Fatalf("ci ls (bare): %v", err)
	}
	for p := range inv4.cmd.(*apiCommand).Args.Given {
		if p.Name == "all" || p.Name == "sha" || p.Name == "repo" {
			t.Fatalf("bare ci ls leaked flag %q from previous parse", p.Name)
		}
	}

	// 5. output accepts -s / --session without requiring it.
	inv5, err := parse([]string{"output", "-s", "brave-otter", "cmd-123"}, io.Discard, noEnv)
	if err != nil {
		t.Fatalf("output -s: %v", err)
	}
	if got := inv5.cmd.(*apiCommand).Args.Session; got != "brave-otter" {
		t.Fatalf("output -s session = %q, want brave-otter", got)
	}
	inv6, err := parse([]string{"output", "cmd-123"}, io.Discard, noEnv)
	if err != nil {
		t.Fatalf("output bare: %v", err)
	}
	if got := inv6.cmd.(*apiCommand).Args.Session; got != "" {
		t.Fatalf("output bare leaked session %q", got)
	}
}

// Commands read their environment and working directory from deps.here
// alone: one that read the process's would see another test's, or the
// developer's shell's, when tests run side by side.
func TestCommandsReadNoProcessEnvironment(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "here.go" {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "os" && slices.Contains([]string{"Getenv", "LookupEnv", "Getwd", "Chdir"}, sel.Sel.Name) {
				t.Errorf("%s: os.%s; read deps.here (here.go) instead", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
}

func TestRunEmulateARM64(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		flags []string
		mode  string
	}{
		{nil, "run"}, {[]string{"--no-sync"}, "reuse"}, {[]string{"--fresh"}, "fresh"},
		{[]string{"--arch", "arm64"}, ""}, {[]string{"--runtime", "host"}, ""},
		{[]string{"--bench"}, ""}, {[]string{"--kvm"}, ""},
		{[]string{"--sync-back-path", "foo"}, ""}, {[]string{"--capture-base"}, ""},
	} {
		args := append([]string{"run", "--emulate", "arm64"}, tc.flags...)
		inv, err := parse(append(args, "--", "echo", "a * b"), io.Discard, noEnv)
		if err != nil {
			t.Fatal(err)
		}
		c := inv.cmd.(*runCmd)
		if c.Emulate != "arm64" {
			t.Fatal("missing emulation target")
		}
		req, err := c.request(c.Args, "", true)
		if err != nil {
			t.Fatal(err)
		}
		err = c.emulateARM64(req)
		if tc.mode == "" {
			if err == nil {
				t.Errorf("accepted %v", tc.flags)
			}
			continue
		}
		pl := c.placement(req)
		want := []string{"/run/hotbed-tools/hotbed-guestd", "--emulate-arm64", tc.mode, "echo", "a * b"}
		if err != nil || !slices.Equal(req.Args, want) || pl.Arch != "amd64" || pl.Runtime != "vm" || !c.NoCapture {
			t.Errorf("run %v: argv %q placement %v, noCapture %v, err %v", tc.flags, req.Args, pl, c.NoCapture, err)
		}
	}
}
