package kept

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/pty"
)

func TestMain(m *testing.M) {
	ExitIfInvoked()
	got := make(chan os.Signal, 8)
	switch filepath.Base(os.Args[0]) {
	case interrupted:
		// Like perf record or tcpdump, it ends as it is interrupted, though
		// its script started it ignoring that, in the background.
		signal.Notify(got, os.Interrupt)
		fmt.Println("up")
		<-got
		fmt.Println("interrupted")
		os.Exit(0)
	case untilClosed:
		signal.Ignore(syscall.SIGPIPE)
		block, n := bytes.Repeat([]byte("0123456\n"), 512), 0
		for {
			if _, err := os.Stdout.Write(block); err != nil {
				break
			}
			n++
		}
		if err := os.WriteFile("wrote", fmt.Append(nil, n*len(block)), 0o644); err != nil {
			panic(err)
		}
		os.Exit(0)
	case interrupts:
		signal.Notify(got, os.Interrupt)
		fmt.Fprintln(os.Stderr, "ready")
		<-got
		time.Sleep(500 * time.Millisecond) // for one too many
		fmt.Println(1 + len(got))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// Programs on a testRun's PATH: one runs until it is interrupted, another
// also says how often it was, and the last writes until it cannot, leaving
// how much it could in a file.
const (
	interrupted = "until-interrupted"
	interrupts  = "count-interrupts"
	untilClosed = "write-until-closed"
)

// A testRun is a run hotbed-keep keeps output for: its worker's side, and a
// PATH with hotbed-keep on it.
type testRun struct {
	log      *Log
	endpoint string
	env      []string
	// before, when set, sees each request first, and says whether it goes on.
	before atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]
	// failing is how many more times recording what is kept is to fail.
	failing atomic.Int32

	mu     sync.Mutex
	ended  map[int32]*pb.KeptCommand
	failed []int32
}

func newTestRun(t *testing.T) *testRun {
	t.Helper()
	exe, err := os.Executable()
	must(t, err)
	bin := t.TempDir()
	must(t, Install(bin, exe))
	for _, name := range []string{interrupted, interrupts, untilClosed} {
		must(t, os.Symlink(exe, filepath.Join(bin, name)))
	}
	r := &testRun{log: newTestLog(t, cmdlog.Limit{Head: 16 << 20, Tail: 16 << 20}), ended: map[int32]*pb.KeptCommand{}}
	h := &Handler{Log: r.log,
		Started: func(n int32, _, command string) error {
			if err := r.recording(); err != nil {
				return err
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			r.ended[n] = &pb.KeptCommand{Number: n, Command: command}
			return nil
		},
		Ended: func(n int32, end End) error {
			if err := r.recording(); err != nil {
				return err
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			r.ended[n].ExitCode, r.ended[n].Lost, r.ended[n].Ended = end.Code, end.Lost, true
			if end.Failed() {
				r.failed = append(r.failed, n)
			}
			return nil
		}}
	srv := httptest.NewServer(http.StripPrefix("/run"+Path, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if before := r.before.Load(); before != nil && !(*before)(w, req) {
			return
		}
		h.ServeHTTP(w, req)
	})))
	t.Cleanup(srv.Close)
	r.endpoint = srv.URL + "/run"
	r.env = append(os.Environ(),
		cmdprogress.EnvVar+"="+r.endpoint,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return r
}

func (r *testRun) recording() error {
	if r.failing.Add(-1) >= 0 {
		return errors.New("disk full")
	}
	return nil
}

// bash runs script as hotbed does, with no terminal, and returns what it
// wrote and its exit status.
func (r *testRun) bash(t *testing.T, script string) (stdout, stderr string, exit int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	// Files, as a run's are: a pipe's reader would wait for what the script
	// left running too.
	logs := [2]*os.File{}
	for i := range logs {
		f, err := os.Create(filepath.Join(t.TempDir(), "log"))
		must(t, err)
		defer f.Close()
		logs[i] = f
	}
	cmd.Env, cmd.Stdout, cmd.Stderr = r.env, logs[0], logs[1]
	cmd.Dir, cmd.SysProcAttr = t.TempDir(), &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	var wrote [2]string
	for i, f := range logs {
		b, err := os.ReadFile(f.Name())
		must(t, err)
		wrote[i] = string(b)
	}
	return wrote[0], wrote[1], cmd.ProcessState.ExitCode()
}

// count is how many commands were kept.
func (r *testRun) count() int32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return int32(len(r.ended))
}

// kept is what command n wrote, as it was kept.
func (r *testRun) kept(t *testing.T, n int32) string {
	t.Helper()
	out, _ := read(t, r.log.path, n, 4096)
	return out
}

// Put before a command, or in its pipe, hotbed-keep changes nothing a script
// can see, and keeps all the command wrote.
func TestScriptRunsAsWritten(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		script string // with KEEP where hotbed-keep goes: with it and without
		kept   string
		code   int32 // of the kept command; -1 for a pipe
	}{
		{"filter", `KEEP sh -c 'echo one; echo two' | grep two`, "one\ntwo\n", 0},
		{"failure", `KEEP sh -c 'echo gone; exit 7' | grep nothing; echo "${PIPESTATUS[*]}"`, "gone\n", 7},
		{"errors in order", `KEEP sh -c 'for i in 1 2 3; do echo out $i; echo err $i >&2; done' 2>&1 | tail -1`, "out 1\nerr 1\nout 2\nerr 2\nout 3\nerr 3\n", 0},
		{"errors apart", `KEEP sh -c 'echo out; echo err >&2' | cat`, "out\n", 0},
		{"errors alone", `KEEP sh -c 'echo out; echo err >&2' 2>&1 >/dev/null | cat`, "out\n", 0},
		{"no newline at the end", `KEEP printf 'a\nb' | cat`, "a\nb", 0},
		{"nothing written", `KEEP true | cat`, "", 0},
		{"stdin", `echo in | KEEP cat | cat`, "in\n", 0},
		{"arguments", `KEEP printf '%s|' 'a b' '' '*' '$x' | cat`, "a b||*|$x|", 0},
		{"after --", `KEEP2 echo x | cat`, "x\n", 0},
		{"variable", `X=1 KEEP sh -c 'echo $X' | cat`, "1\n", 0},
		{"substitution", `x=$(KEEP echo hi); echo "[$x]"`, "hi\n", 0},
		{"no pipe", `KEEP echo x`, "x\n", 0},
		{"killed", `KEEP sh -c 'echo x; kill -9 $$' | cat; echo "${PIPESTATUS[*]}"`, "x\n", 137},
		{"head", `set -o pipefail; KEEP sh -c 'echo 1; sleep 0.3; echo 2; sleep 0.3; echo 3; echo never > ran' | head -1; echo $?; cat ran`, "1\n", 141},
		{"no #! line", `echo 'echo as a script $1' > s; chmod +x s; KEEP ./s x | cat`, "as a script x\n", 0},
		{"not executable", `touch s; KEEP ./s 2>/dev/null; echo $?`, "hotbed-keep: ./s: permission denied\n", 126},
		{"not found", `KEEP no-such-program 2>/dev/null; echo $?`, "", 127},
		{"function, piped", `f() { echo a; echo b >&2; }; f 2>&1 INTO | grep a`, "a\nb\n", -1},
		{"loop, piped", `for i in 1 2 3; do echo $i; done INTO | tail -1`, "1\n2\n3\n", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			with := newTestRun(t)
			out, errs, exit := with.bash(t, strings.NewReplacer("KEEP2", Name+" --", "KEEP", Name, "INTO", "| "+Name).Replace(tc.script))
			wantOut, wantErrs, wantExit := with.bash(t, strings.NewReplacer("KEEP2 ", "", "KEEP ", "", "INTO", "").Replace(tc.script))
			if out != wantOut || errs != wantErrs || exit != wantExit {
				t.Errorf("with %s: %q, %q, exit %d\nwithout: %q, %q, exit %d", Name, out, errs, exit, wantOut, wantErrs, wantExit)
			}
			if got := with.kept(t, 1); tc.kept != "" && got != tc.kept {
				t.Errorf("kept %q, want %q", got, tc.kept)
			}
			c := with.ended[1]
			switch {
			case c == nil:
				t.Error("nothing was kept")
			case tc.code < 0 && c.ExitCode != nil:
				t.Errorf("a pipe ended with an exit status, %d", c.GetExitCode())
			case tc.code >= 0 && (c.ExitCode == nil || c.GetExitCode() != tc.code):
				t.Errorf("kept command ended with %v, want %d", c.ExitCode, tc.code)
			}
		})
	}
}

// Three commands of one run, each through a filter of its own: what the
// middle one's filter dropped as it failed is still there (board 20007).
func TestEachFilterOfARunLosesNothing(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	out, _, _ := r.bash(t, `
hotbed-keep sh -c 'echo building; echo built ok' 2>&1 | grep ok
hotbed-keep sh -c 'echo round 1 FAILED; echo "panic: the rare one" >&2; exit 1' 2>&1 | grep -E 'round|host:'
hotbed-keep sh -c 'echo "# header"; echo 90% spin' 2>&1 | grep -v '^#' | head -90`)
	if want := "built ok\nround 1 FAILED\n90% spin\n"; out != want {
		t.Errorf("the run shows %q, want %q", out, want)
	}
	for n, want := range map[int32]string{1: "building\nbuilt ok\n", 2: "round 1 FAILED\npanic: the rare one\n", 3: "# header\n90% spin\n"} {
		if got := r.kept(t, n); got != want {
			t.Errorf("command %d kept %q, want %q", n, got, want)
		}
	}
	if c := r.ended[2]; c.GetExitCode() != 1 || !strings.HasPrefix(c.GetCommand(), "sh -c") {
		t.Errorf("the one that failed is recorded as %v", c)
	}
}

// A signal sent to hotbed-keep reaches the command, whose last words are
// kept.
func TestSignalReachesTheCommand(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	out, _, _ := r.bash(t, `
hotbed-keep sh -c 'trap "echo stopping; exit 3" TERM; echo up > up; while :; do sleep 0.05; done' > out &
while [ ! -s up ]; do sleep 0.05; done
kill -TERM $!; wait $!; echo $?; cat out`)
	if out != "3\nstopping\n" || r.kept(t, 1) != "stopping\n" {
		t.Errorf("the script shows %q, and %q was kept", out, r.kept(t, 1))
	}
}

// An interrupt meant for the command, sent to hotbed-keep in its stead,
// reaches it, also where its script has it start out ignoring one.
func TestInterruptReachesTheCommand(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"in the foreground": `bash -c 'echo $$ > pid; exec hotbed-keep until-interrupted' > out & while [ ! -s out ]; do sleep 0.05; done; kill -INT $(cat pid); wait $!; echo $?; cat out`,
		"in the background": `hotbed-keep until-interrupted > out & while [ ! -s out ]; do sleep 0.05; done; kill -INT $!; wait $!; echo $?; cat out`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRun(t)
			if name == "in the foreground" {
				script = "set -m; " + script // jobs of its own do not ignore interrupts
			}
			out, errs, _ := r.bash(t, script)
			if out != "0\nup\ninterrupted\n" {
				t.Errorf("the script shows %q (%q), want the command interrupted", out, errs)
			}
		})
	}
}

// A signal to all of a run's processes, as hotbed stop sends, reaches a
// command once, as it does without hotbed-keep: many a program takes a second
// for an order to drop everything.
func TestSignalToAllReachesTheCommandOnce(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	const script = `trap : TERM
KEEP bash -c 'n=0; trap "n=\$((n+1))" TERM; echo up > up; while [ ! -e done ]; do sleep 0.05; done; echo $n' > out &
while [ ! -s up ]; do sleep 0.05; done
kill -TERM 0; sleep 0.5; touch done; while [ ! -s out ]; do sleep 0.05; done; cat out`
	for _, keep := range []string{"", Name} {
		if out, errs, _ := r.bash(t, strings.Replace(script, "KEEP", keep, 1)); out != "1\n" {
			t.Errorf("with %q the command got %q signals (%q), want 1", keep, out, errs)
		}
	}
}

// Whatever terminal its script has, a signal sent to hotbed-keep reaches the
// command, and one the terminal sends reaches it once.
func TestSignalsInATerminal(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		script, typed string
		want          string
	}{
		"sent to it alone": {script: `KEEP until-interrupted > out & while [ ! -s out ]; do sleep 0.05; done; kill -INT $!; wait $!; cat out`,
			want: "up\r\ninterrupted\r\n"},
		"typed": {script: `trap : INT; KEEP count-interrupts | (trap '' INT; exec cat)`,
			typed: "\x03", want: "ready\r\n^C1\r\n"},
	} {
		for _, keep := range []string{"", Name} {
			t.Run(name+" "+keep, func(t *testing.T) {
				t.Parallel()
				r := newTestRun(t)
				master, slave, _, err := pty.Open()
				must(t, err)
				defer master.Close()
				script := strings.Replace(tc.script, "KEEP", keep, 1)
				cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
				cmd.Dir, cmd.Env = t.TempDir(), r.env
				cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
				must(t, cmd.Start())
				slave.Close()
				var out bytes.Buffer
				buf := make([]byte, 4096)
				for typed := tc.typed == ""; ; {
					n, err := master.Read(buf)
					out.Write(buf[:n])
					if !typed && strings.Contains(out.String(), "ready") {
						typed = true
						_, err := master.WriteString(tc.typed)
						must(t, err)
					}
					if err != nil {
						break // EIO on Linux, once no one has the terminal
					}
				}
				_ = cmd.Wait()
				if out.String() != tc.want {
					t.Errorf("the terminal shows %q, want %q", out.String(), tc.want)
				}
			})
		}
	}
}

// Whichever end of the pipe closes, the other learns so while the command
// runs on, as it would have without hotbed-keep between them.
func TestLetsGoOfThePipes(t *testing.T) {
	t.Parallel()
	const until = `while [ ! -e done ]; do sleep 0.05; done; echo ran on > ran`
	for name, script := range map[string]string{
		"its output": `KEEP sh -c 'echo ready; exec 1>&-; ` + until + `' | (cat; touch done)`,
		"both":       `KEEP sh -c 'echo ready; exec 1>&- 2>&-; ` + until + `' 2>&1 | (cat; touch done)`,
		"its input":  `(trap '' PIPE; echo ready; while echo more 2>/dev/null; do sleep 0.05; done; touch done) | KEEP sh -c 'read x; echo $x; exec 0<&-; ` + until + `'`,
		"a pipe":     `sh -c 'echo ready; exec 1>&-; ` + until + `' | PIPE (cat; touch done)`,
		"its errors": `KEEP sh -c 'echo ready >&2; exec 2>&-; ` + until + `' 2>&1 >/dev/null | (cat; touch done)`,
		// Nor does it wait for what a command left behind, silent, once no one
		// reads what that might yet say.
		"one left running":           `KEEP sh -c '(` + until + `) & echo ready' 2>&1 | head -1; touch done; while [ ! -s ran ]; do sleep 0.05; done`,
		"one left running in a pipe": `sh -c '(` + until + `) & echo ready' | PIPE (head -1); touch done; while [ ! -s ran ]; do sleep 0.05; done`,
	} {
		for _, keep := range []string{"", Name} {
			t.Run(name+" "+keep, func(t *testing.T) {
				t.Parallel()
				r := newTestRun(t)
				pipe := ""
				if keep != "" {
					pipe = keep + " |"
				}
				out, errs, _ := r.bash(t, strings.Replace(strings.Replace(script, "KEEP", keep, 1), "PIPE (", pipe+" (", 1)+"; cat ran")
				if out != "ready\nran on\n" {
					t.Errorf("the script shows %q (%q)", out, errs)
				}
			})
		}
	}
}

// Whoever reads a command's output may leave before the command is done, with
// some of what it wrote on its way to them. All of that is kept, and its next
// write fails, as it would have.
func TestKeepsWhatWasWrittenAsTheReaderLeft(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"a command":            `hotbed-keep write-until-closed 2>&1 | sleep 0.5; cat wrote`,
		"a pipe":               `write-until-closed 2>&1 | hotbed-keep | sleep 0.5; cat wrote`,
		"a command, at once":   `hotbed-keep write-until-closed 2>&1 | head -c 1 >/dev/null; cat wrote`,
		"a command, under way": `hotbed-keep write-until-closed 2>&1 | head -c 1000000 >/dev/null; cat wrote`,
		// The shell has the pipe to read as well, so it takes more until that
		// is done with it: how much, hotbed-keep cannot know.
		"a pipe the shell has too": `write-until-closed 2>&1 | { hotbed-keep | head -c 1 >/dev/null; }; cat wrote`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRun(t)
			out, errs, _ := r.bash(t, script)
			c := r.ended[1]
			if got := len(r.kept(t, 1)); out == "" || c.Lost == "" && fmt.Sprint(got) != out {
				t.Errorf("of the %s bytes it wrote, %d are kept (%q)", out, got, errs)
			}
			if known := runtime.GOOS == "linux" && !strings.Contains(name, "shell"); !c.Ended || (c.Lost == "") != known {
				t.Errorf("it is recorded as %v", c)
			}
		})
	}
}

// A command that its filter ends, having seen enough, did not fail, though it
// has the exit status of its signal; one that fails some other way did.
func TestEndedByItsFilterIsNoFailure(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	out, errs, _ := r.bash(t, `
hotbed-keep seq 1000000 | head -1; echo ${PIPESTATUS[0]}
hotbed-keep sh -c 'seq 1000000; exit $?' | head -1; echo ${PIPESTATUS[0]}
hotbed-keep sh -c 'echo 1; sleep 0.3; exit 3' | head -1; echo ${PIPESTATUS[0]}
hotbed-keep sh -c 'echo 1; kill -PIPE $$' | cat; echo ${PIPESTATUS[0]}
# Its filter leaves only once it is gone, and what it left running is not.
hotbed-keep sh -c 'while [ ! -e done ]; do sleep 0.05; done & echo $$ >pid; kill -PIPE $$' |
  (until [ -s pid ]; do sleep 0.05; done; while kill -0 $(cat pid) 2>/dev/null; do sleep 0.05; done)
echo ${PIPESTATUS[0]}; touch done`)
	if want := "1\n141\n1\n141\n1\n3\n1\n141\n141\n"; out != want {
		t.Errorf("the script shows %q (%q), want %q", out, errs, want)
	}
	if !slices.Equal(r.failed, []int32{3, 4, 5}) {
		t.Errorf("%v failed, want 3, on its own, and 4 and 5, whose filters were still there", r.failed)
	}
}

// What LossyPipes says to run instead shows what the script did, and keeps
// what its filters drop.
func TestKeepingWorks(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ script, lost string }{
		"a heredoc":            {"cd /\ncat 2>&1 <<'X' | tail -1\nwhy\nlast\nX\necho $PWD", "why"},
		"dropped twice":        {"sh -c 'echo why; echo FAIL' 2>&1 | grep FAIL | sh -c 'cat; echo end' 2>&1 | tail -1", "why"},
		"a filter's own":       {"sh -c 'echo why; echo FAIL' 2>&1 | grep FAIL |& tail", "why"},
		"a pipe in a pipe":     {"(sh -c 'echo why; echo FAIL' 2>&1 | grep FAIL; echo end) 2>&1 | tail -1", "why"},
		"a builtin":            {"shopt 2>&1 | grep extglob", "nullglob"},
		"a function":           {"f() { echo why; ls /none; echo FAIL; }; f 2>&1 | grep FAIL", "/none"},
		"a sourced function":   {"echo 'f() { echo why; echo FAIL; }' >f.sh; . ./f.sh; f 2>&1 | grep FAIL", "why"},
		"a PATH of its own":    {"PATH=/usr/bin:/bin sh -c 'echo why; echo FAIL' 2>&1 | grep FAIL", "why"},
		"commands counted":     {"echo >e.sh; . ./e.sh; sh -c 'echo why; exit 3' 2>&1 | grep FAIL | cat; echo ${PIPESTATUS[@]}", "why"},
		"a filter in a group":  {"set -o pipefail; sh -c 'echo why; echo FAIL' 2>&1 | { grep NONE || echo none; }", "why"},
		"a quoted name":        {`"sh" -c 'echo why; echo FAIL' 2>&1 | "grep" "FAIL"`, "why"},
		"a filter run by env":  {"sh -c 'echo why; echo FAIL' 2>&1 | env LC_ALL=C grep FAIL", "why"},
		"errors alone":         {"sh -c 'echo out; echo why >&2; echo FAIL >&2' 2>&1 >/dev/null | grep FAIL", "why"},
		"errors past its keep": {"hotbed-keep sh -c 'echo out; echo why >&2; echo FAIL >&2' 2>&1 >/dev/null | grep FAIL", "why"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRun(t)
			want, _, wantExit := r.bash(t, tc.script)
			if strings.Contains(want, tc.lost) {
				t.Fatalf("%q loses nothing: it shows %q", tc.script, want)
			}
			before := r.count()
			args := []string{"bash", "-c", tc.script}
			_, keeping := LossyPipes(args)
			script := changed(args, keeping)
			if out, errs, exit := r.bash(t, script); out != want || exit != wantExit {
				t.Errorf("%q shows %q (%q), exit %d, want %q, exit %d", script, out, errs, exit, want, wantExit)
			}
			var kept string
			for n := before + 1; n <= r.count(); n++ {
				kept += r.kept(t, n)
			}
			if !strings.Contains(kept, tc.lost) {
				t.Errorf("%q keeps %q, without %q", script, kept, tc.lost)
			}
		})
	}
}

// Whenever a pipe is cut off, and whatever is just being written to it, what
// its writer was told went in is there, or it is not called whole.
func TestCutOff(t *testing.T) {
	t.Parallel()
	for name, cut := range map[string]func(*os.File) ([]byte, bool){"cutOff": cutOff, "readLast": readLast} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const rounds = 300
			var unsure []string // the rounds not called whole
			for i := range rounds {
				// A program that another test starts would, for a moment, have
				// the pipe to read as well.
				syscall.ForkLock.RLock()
				r, w, err := os.Pipe()
				must(t, err)
				// Lines and blocks, small or past what a pipe takes at once,
				// with pauses or without: some ended, some under way, some
				// held up by the full pipe.
				size, pause, writes := []int{7, 4096, 100_000}[i%3], time.Duration(i%7)*10*time.Microsecond, []int{0, 1, 3, 1 << 30}[i%4]
				wrote := make(chan int)
				go func() {
					defer w.Close()
					total := 0
					for range writes {
						n, err := w.Write(make([]byte, size))
						total += n
						if err != nil {
							break
						}
						if pause > 0 {
							time.Sleep(pause)
						}
					}
					wrote <- total
				}()
				time.Sleep(time.Duration(i%11) * 20 * time.Microsecond)
				shared := i%5 == 4
				if shared {
					// Another may have the pipe to read too, for a while yet.
					fd, err := unix.FcntlInt(r.Fd(), unix.F_DUPFD_CLOEXEC, 0)
					must(t, err)
					other := os.NewFile(uintptr(fd), "other")
					go func() {
						time.Sleep(time.Duration(i%4) * time.Millisecond)
						other.Close()
					}()
				}
				start := time.Now()
				rest, whole := cut(r)
				syscall.ForkLock.RUnlock()
				if !whole {
					unsure = append(unsure, fmt.Sprintf("round %d (shared: %v) after %v", i, shared, time.Since(start)))
				}
				total := <-wrote
				if len(rest) > total || whole && len(rest) != total {
					t.Fatalf("round %d: of the %d bytes written, %d are there, called whole: %v", i, total, len(rest), whole)
				}
			}
			if name == "cutOff" && runtime.GOOS == "linux" && len(unsure) > 0 {
				t.Errorf("%d of %d are not called whole: %v", len(unsure), rounds, unsure)
			}
		})
	}
}

// hotbed-keep goes on only once the run's record has what it said: a worker
// that cannot save it is asked again.
func TestRecordedBeforeItIsAnswered(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	r.failing.Store(2)
	rec, err := record(r.endpoint, "make", time.Minute, time.Minute, func(string, ...any) {})
	must(t, err)
	if c := r.ended[1]; c.GetCommand() != "make" {
		t.Fatalf("hotbed-keep went on with the record saying %v of its command", c)
	}
	_, _ = rec.Write([]byte("out\n"))
	r.failing.Store(2)
	exit := int32(3)
	must(t, rec.finish(End{Code: &exit}))
	if c := r.ended[1]; c.GetExitCode() != 3 || !c.Ended {
		t.Errorf("hotbed-keep ended with the record saying %v of its command", c)
	}
	if got, want := contents(t, r.log), "1$ make\n1| out\n1= exited 3\n"; got != want {
		t.Errorf("log %q, want %q", got, want)
	}
	r.failing.Store(1 << 30)
	if _, err := record(r.endpoint, "make", 300*time.Millisecond, time.Minute, func(string, ...any) {}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("a command nothing records started: %v", err)
	}
}

// What the worker refuses is missing from what is kept, and the run's record
// says so, out of any filter's reach: the command runs on as if nothing were.
func TestRefusedOutputIsSaid(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	refuse := func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Query().Has("offset") {
			http.Error(w, "no room", http.StatusBadRequest)
			return false
		}
		return true
	}
	r.before.Store(&refuse)
	out, _, exit := r.bash(t, `set -o pipefail; hotbed-keep sh -c 'echo OK; echo why' 2>&1 | grep '^OK'`)
	if out != "OK\n" || exit != 0 {
		t.Errorf("the script shows %q, exit %d, want it as written", out, exit)
	}
	if c := r.ended[1]; c.ExitCode == nil || c.GetExitCode() != 0 || !strings.Contains(c.GetLost(), "no room") {
		t.Errorf("the record says %v, want that its output was lost, and why", c)
	}
	if got := r.kept(t, 1); !strings.Contains(got, "[hotbed: the rest of its output was not kept: 400 Bad Request: no room]") {
		t.Errorf("kept %q, want it to say that the rest is missing", got)
	}
}

// A worker that takes nothing for too long is given up, by a command that has
// ended and by one with more to say than waits for it.
func TestWorkerThatTakesNothingIsGivenUp(t *testing.T) {
	t.Parallel()
	for name, size := range map[string]int{"a few bytes": 10, "more than waits": buffered + 1<<20} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRun(t)
			full := func(w http.ResponseWriter, req *http.Request) bool {
				if req.URL.Query().Has("offset") {
					http.Error(w, "no space left on device", http.StatusServiceUnavailable)
					return false
				}
				return true
			}
			r.before.Store(&full)
			rec, err := record(r.endpoint, "make", time.Minute, 200*time.Millisecond, func(string, ...any) {})
			must(t, err)
			for range size / 1000 {
				_, _ = rec.Write([]byte(strings.Repeat("x", 999) + "\n"))
			}
			_, _ = rec.Write([]byte("the end\n"))
			exit := int32(1)
			if err := rec.finish(End{Code: &exit}); err == nil || !strings.Contains(err.Error(), "no space left on device") {
				t.Errorf("finish = %v, want why the output was not kept", err)
			}
			if c := r.ended[1]; c.GetExitCode() != 1 || !strings.Contains(c.GetLost(), "did not take it for 200ms") {
				t.Errorf("the record says %v, want how it ended and that its output was lost", c)
			}
		})
	}
}

// While the worker is away the output waits, and then the command does:
// none is given up, nor kept twice where only an answer was lost.
func TestWorkerAwayLosesNothing(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	var requests atomic.Int32
	flaky := func(w http.ResponseWriter, req *http.Request) bool {
		switch requests.Add(1) % 3 {
		case 0: // away
			http.Error(w, "worker restarting", http.StatusServiceUnavailable)
			return false
		case 1: // it takes the request, and its answer is lost
			rec := httptest.NewRecorder()
			(&Handler{Log: r.log}).ServeHTTP(rec, req)
			panic(http.ErrAbortHandler)
		}
		return true
	}
	r.before.Store(&flaky)
	const script = `for i in $(seq 200000); do echo "line $i of the output of a command"; done`
	out, errs, exit := r.bash(t, `hotbed-keep bash -c '`+script+`' | tail -1`)
	if out != "line 200000 of the output of a command\n" || errs != "" || exit != 0 {
		t.Errorf("the script shows %q, %q, exit %d", out, errs, exit)
	}
	want, err := exec.Command("bash", "-c", script).Output()
	must(t, err)
	if got := r.kept(t, 1); got != string(want) {
		t.Errorf("kept %d bytes, want the %d it wrote", len(got), len(want))
	}
}

// Output shows up as it is written: a command that hangs has kept what it
// said, the line it hangs in too.
func TestKeptAsItIsWritten(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	cmd := exec.CommandContext(t.Context(), "bash", "-c", `hotbed-keep sh -c 'echo first; printf "waiting for the lock"; read x' | grep nothing`)
	cmd.Env = r.env
	hold, err := cmd.StdinPipe()
	must(t, err)
	must(t, cmd.Start())
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(r.log.path); err == nil && r.kept(t, 1) == "first\nwaiting for the lock" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("20 s on, it kept %q", contents(t, r.log))
		}
	}
	must(t, hold.Close())
	_ = cmd.Wait()
}

// Nothing runs unkept: a command whose output has nowhere to go does not
// start, and says why.
func TestNothingRunsUnkept(t *testing.T) {
	t.Parallel()
	r := newTestRun(t)
	out, errs, exit := r.bash(t, `unset HOTBED_PROGRESS_URL; hotbed-keep touch ran; code=$?; ls; exit $code`)
	if out != "" || exit != exitCannot || !strings.Contains(errs, cmdprogress.EnvVar+" is not set") {
		t.Errorf("outside a run: %q, %q, exit %d", out, errs, exit)
	}
	must(t, r.log.Close()) // the run has ended
	out, errs, exit = r.bash(t, `hotbed-keep touch ran; code=$?; ls; exit $code`)
	if out != "" || exit != exitCannot || !strings.Contains(errs, "the run has ended") {
		t.Errorf("after its run: %q, %q, exit %d", out, errs, exit)
	}
	if _, errs, exit = r.bash(t, `hotbed-keep --grep x ls`); exit != exitCannot || !strings.Contains(errs, "unknown flag --grep") {
		t.Errorf("a flag it does not have: %q, exit %d", errs, exit)
	}
	if out, _, exit = r.bash(t, `hotbed-keep --help`); exit != 0 || !strings.HasPrefix(out, "Usage: hotbed-keep") {
		t.Errorf("--help: %q, exit %d", out, exit)
	}
}

func TestInstallReplaces(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "bin")
	for _, exe := range []string{"/old/hotbed", "/new/hotbed"} {
		must(t, Install(dir, exe))
		if got, err := os.Readlink(filepath.Join(dir, Name)); err != nil || got != exe {
			t.Errorf("%s links to %q, %v, want %s", Name, got, err, exe)
		}
	}
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 1 {
		t.Errorf("left in %s: %v, %v", dir, ents, err)
	}
}
