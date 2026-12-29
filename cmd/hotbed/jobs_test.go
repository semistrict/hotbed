package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

var runningID = regexp.MustCompile(`hotbed: ([A-Za-z0-9_-]+)(?: \([^)]*\))? running in `)

// A run that outlasts its --wait is left running, detached: its output
// past --max-output stops printing as it runs, and its last lines print
// as it is left; hotbed output reads all of it, kept whole.
func TestRunDetachesAfterItsWaitAndOutputReadsItAll(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "slow-owl")
	c.workspace("slow-owl", nil)

	script := `for i in $(seq 1 300); do echo line $i; done; echo error: boom; sleep 60`
	code, out, stderr := c.hotbed("run", "-s", "slow-owl", "-r", "app", "-d", "slow detach test", "--wait", "3s", "--max-output", "200", "--", "sh", "-c", script)
	if code != exitDetached {
		t.Fatalf("run past its wait: exit %d, want %d; stdout %q stderr %q", code, exitDetached, out, stderr)
	}
	m := runningID.FindStringSubmatch(stderr)
	if m == nil {
		t.Fatalf("no command ID in stderr %q", stderr)
	}
	id := m[1]
	for _, want := range []string{
		"line 1\n",
		"[hotbed: output past 200 B stops printing here as it runs",
		"[hotbed: its last 40 of 301 lines:]\nline 262\n",
		"error: boom\n[hotbed: all 301 lines are kept: hotbed output " + id,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "line 200\n") {
		t.Errorf("stdout printed past --max-output and before the tail:\n%s", out)
	}
	if !strings.Contains(stderr, "hotbed: "+id+" still runs after 3s, detached") {
		t.Errorf("stderr %q, want it to say it was left running", stderr)
	}
	if !strings.Contains(stderr, "output exceeded --max-output 200 B") || !strings.Contains(stderr, "--max-output 0") {
		t.Errorf("stderr %q, want truncation warning naming --max-output 0", stderr)
	}
	if got, ok := c.engine().Command(id); !ok || got.Attached || got.State != pb.CommandState_COMMAND_STATE_RUNNING {
		t.Fatalf("after the run: %v, want it running, detached", got)
	}

	// Its output, read as asked, with per-line received timestamps.
	var q pb.OutputQuery
	c.ok(&q, "output", id, "--grep", "^error", "-C", "1")
	if len(q.Lines) != 2 || q.Lines[0].Text != "line 300" || q.Lines[1].Text != "error: boom" || !q.Lines[1].Match || q.GetMatches() != 1 || q.TotalLines != 301 {
		t.Fatalf("output --grep = %v", &q)
	}
	if q.Lines[0].ReceivedAt <= 0 || q.Lines[1].ReceivedAt <= 0 {
		t.Fatalf("output lines missing received_at timestamps: %v", q.Lines)
	}
	code, text, stderr := c.hotbed("output", id, "--tail", "2")
	wantPlain := "300     line 300\n301     error: boom\n[" + id + " running · 301 lines · next --after 301]\n"
	if code != exitOK || !strings.HasPrefix(text, wantPlain) {
		t.Fatalf("output --tail 2: exit %d, %q (stderr %q), want prefix %q", code, text, stderr, wantPlain)
	}
	code, sessText, stderr := c.hotbed("output", "-s", "slow-owl", id, "--tail", "2")
	if code != exitOK || !strings.HasPrefix(sessText, wantPlain) {
		t.Fatalf("output -s slow-owl --tail 2: exit %d, %q (stderr %q), want prefix %q", code, sessText, stderr, wantPlain)
	}
	code, timedText, stderr := c.hotbed("output", id, "--tail", "2", "--timestamps")
	wantTimedRe := regexp.MustCompile(`^300     \d\d:\d\d:\d\d\.\d\d\d  line 300\n301     \d\d:\d\d:\d\d\.\d\d\d  error: boom\n\[` + regexp.QuoteMeta(id) + ` running · 301 lines · next --after 301\]\n`)
	if code != exitOK || !wantTimedRe.MatchString(timedText) {
		t.Fatalf("output --tail 2 --timestamps: exit %d, %q (stderr %q), want match %s", code, timedText, stderr, wantTimedRe)
	}
	c.ok(&q, "output", id, "--until", "never", "--after", "301", "--timeout", "1")
	if q.Waited != "timeout" {
		t.Fatalf("output --until past the end: waited %q, want timeout", q.Waited)
	}

	// Detaching it again changes nothing; it has no terminal to type into.
	var cmd pb.Command
	c.ok(&cmd, "detach", "-s", "slow-owl", id)
	if cmd.Attached {
		t.Fatalf("detach = %v, want it detached", &cmd)
	}
	if code, e := c.fails("send", "-s", "slow-owl", id, "yes"); code != exitError || e.Code != api.CodeConflict || !strings.Contains(e.Message, "does not read its input from a terminal") {
		t.Fatalf("send to a command with no terminal: exit %d, %+v; want CONFLICT saying so", code, e)
	}
	c.ok(nil, "stop", "-s", "slow-owl", id)
}

// A run within its wait prints all it wrote and exits with its status.
func TestRunWithinItsWaitPrintsItAll(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "fast-owl")
	c.workspace("fast-owl", nil)
	code, out, stderr := c.hotbed("run", "-s", "fast-owl", "-r", "app", "-d", "quick seq exit", "--", "sh", "-c", "seq 1 3; exit 3")
	if code != 3 || out != "1\n2\n3\n" {
		t.Fatalf("quick run: exit %d, stdout %q (stderr %q), want 3 and all of it", code, out, stderr)
	}
}

// A repeatable flag takes each value whole: --env with commas in its value
// gives the command that value, not the part before the first comma and
// stray entries (issue 36). An entry with no KEY= is refused, not run.
func TestRunEnvValuesAreTakenWhole(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "comma-owl")
	c.workspace("comma-owl", nil)
	code, out, stderr := c.hotbed("run", "-s", "comma-owl", "-r", "app", "-d", "print env vars",
		"--env", "GROUPS=io,metadata,build", "--env", "ONE=1", "--", "sh", "-c", `echo "$GROUPS|$ONE"`)
	if code != 0 || out != "io,metadata,build|1\n" {
		t.Fatalf("run --env with commas: exit %d, stdout %q (stderr %q), want io,metadata,build|1", code, out, stderr)
	}
	code, e := c.fails("run", "-s", "comma-owl", "-r", "app", "--env", "metadata", "--", "true")
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, `invalid --env "metadata"`) {
		t.Fatalf("run --env with no KEY=: exit %d, %+v; want INVALID_ARGS naming the entry", code, e)
	}
}

// A detached run says what it needs: --mem, or an earlier run of the same
// command's peak. Its estimate stays with it.
func TestDetachedRunsNeedAnEstimate(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "wise-elk")
	c.workspace("wise-elk", nil)

	code, e := c.fails("run", "-s", "wise-elk", "-r", "app", "--detach", "-d", "sleep job", "--", "sleep", "60")
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "a detached run needs --mem") {
		t.Fatalf("detached run with no estimate: exit %d, %+v; want INVALID_ARGS asking for --mem", code, e)
	}

	var first pb.Command
	c.ok(&first, "run", "-s", "wise-elk", "-r", "app", "--detach", "-d", "sleep job", "--mem", "2G", "--expect", "10m", "--", "sleep", "60")
	if est := first.Estimate; est.GetMemoryBytes() != 2<<30 || est.GetSeconds() != 600 || est.GetSource() != "given" {
		t.Fatalf("estimate = %v, want 2 GiB, 600s, given", est)
	}
	c.eventually("it runs", func() bool {
		got, ok := c.engine().Command(first.Id)
		return ok && got.State == pb.CommandState_COMMAND_STATE_RUNNING
	})
	c.nodes[0].units.SetAnon("hotbed-"+first.Id, 3<<30)
	c.eventually("its peak measured", func() bool {
		got, _ := c.engine().Command(first.Id)
		return got.GetMemoryBytes() == 3<<30
	})
	c.ok(nil, "stop", "-s", "wise-elk", first.Id)
	c.eventually("history to have it", func() bool {
		_, ok, err := c.store.Finished(t.Context(), first.Id)
		return err == nil && ok
	})

	var second pb.Command
	c.ok(&second, "run", "-s", "wise-elk", "-r", "app", "--detach", "-d", "sleep job", "--", "sleep", "60")
	if est := second.Estimate; est.GetMemoryBytes() != 3<<30 || est.GetSource() != "history" {
		t.Fatalf("estimate from history = %v, want the earlier run's 3 GiB peak", est)
	}
	if got := second.GetPlacement().GetRequest().GetMemoryEstimateBytes(); got != 3<<30 {
		t.Fatalf("placement memory estimate = %d, want history peak %d", got, 3<<30)
	}
	c.ok(nil, "stop", "-s", "wise-elk", second.Id)
}

// Refusing --detach without --mem (or invalid --expect) must happen BEFORE
// creating a throwaway workspace so no workspace/VM is forked and discarded.
func TestDetachedRunWithoutEstimateDoesNotCreateWorkspace(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "lean-elk")

	code, e := c.fails("run", "-s", "lean-elk", "-r", "app", "--fork", "--detach", "-d", "no mem", "--", "sleep", "60")
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "a detached run needs --mem") {
		t.Fatalf("detached --fork with no estimate: exit %d, %+v; want INVALID_ARGS asking for --mem", code, e)
	}
	// Refusing --detach without --mem (or invalid --expect) must happen BEFORE
	// creating a throwaway workspace so no workspace/VM is forked and discarded.
	var sessList pb.ListSessionsResponse
	c.ok(&sessList, "session", "ls", "-p", "app")
	var lean *pb.Session
	for _, s := range sessList.Sessions {
		if s.Id == "lean-elk" {
			lean = s
		}
	}
	if lean == nil {
		t.Fatalf("session lean-elk not listed in %v", sessList.Sessions)
	}
	if len(lean.Workspaces) != 0 {
		t.Fatalf("refused --detach --fork created %d workspaces (%v), want 0", len(lean.Workspaces), lean.Workspaces)
	}

	code, e = c.fails("run", "-s", "lean-elk", "-r", "app", "--fork", "--expect", "bogus", "--", "true")
	if code != exitError || e.Code != api.CodeInvalidArgs {
		t.Fatalf("invalid --expect: exit %d, %+v; want INVALID_ARGS", code, e)
	}
	sessList.Reset()
	c.ok(&sessList, "session", "ls", "-p", "app")
	for _, s := range sessList.Sessions {
		if s.Id == "lean-elk" && len(s.Workspaces) != 0 {
			t.Fatalf("invalid --expect created %d workspaces (%v), want 0", len(s.Workspaces), s.Workspaces)
		}
	}
}

// Detached (long-running) commands require a short text description (-d /
// --description), which is displayed in ps/poll/history and used to generate
// the command's slug ID. Attached commands may also pass -d optionally.
func TestDetachedRunsRequireDescriptionAndUseSlugID(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "desc-elk")
	c.workspace("desc-elk", nil)

	// Missing description on --detach is refused with INVALID_ARGS.
	code, e := c.fails("run", "-s", "desc-elk", "-r", "app", "--detach", "--mem", "1G", "--", "true")
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "--description") {
		t.Fatalf("detached run without description: exit %d, %+v; want INVALID_ARGS asking for --description", code, e)
	}

	// Invalid descriptions (multiline, punctuation-only, over 120 chars) are refused.
	for _, bad := range []string{"line1\nline2", "!!!", strings.Repeat("a", 121)} {
		code, e := c.fails("run", "-s", "desc-elk", "-r", "app", "--detach", "-d", bad, "--mem", "1G", "--", "true")
		if code != exitError || e.Code != api.CodeInvalidArgs {
			t.Fatalf("bad description %q: exit %d, %+v; want INVALID_ARGS", bad, code, e)
		}
	}

	// Valid description generates a slug-<4chars> command ID and is stored & displayed.
	var cmd pb.Command
	c.ok(&cmd, "run", "-s", "desc-elk", "-r", "app", "--detach", "-d", "Run Integration Tests!", "--mem", "1G", "--", "sh", "-c", "echo ok; sleep 60")
	slugIDRe := regexp.MustCompile(`^run-integration-[a-z2-7]{4}$`)
	if !slugIDRe.MatchString(cmd.Id) {
		t.Fatalf("command id = %q, want match %s", cmd.Id, slugIDRe)
	}
	if cmd.Description != "Run Integration Tests!" {
		t.Fatalf("command description = %q, want %q", cmd.Description, "Run Integration Tests!")
	}

	// Plain-text ps displays the description alongside the command.
	psCode, psOut, psErr := c.hotbed("ps", "-s", "desc-elk")
	if psCode != exitOK || !strings.Contains(psOut, cmd.Id) || !strings.Contains(psOut, "Run Integration Tests!") {
		t.Fatalf("ps plain output: exit %d out=%q err=%q, want id and description", psCode, psOut, psErr)
	}

	c.ok(nil, "stop", "-s", "desc-elk", cmd.Id)
	c.eventually("history has description", func() bool {
		fin, ok, err := c.store.Finished(t.Context(), cmd.Id)
		return err == nil && ok && fin.Description == "Run Integration Tests!"
	})

	// Poll displays the description too.
	pollCode, pollOut, pollErr := c.hotbed("poll", "-s", "desc-elk", "--after", "0", "--timeout", "0")
	if pollCode != exitOK || !strings.Contains(pollOut, "Run Integration Tests!") {
		t.Fatalf("poll plain output: exit %d out=%q err=%q, want description", pollCode, pollOut, pollErr)
	}

	// Attached run with optional -d also uses slug ID and prints description.
	attCode, _, attErr := c.hotbed("run", "-s", "desc-elk", "-r", "app", "-d", "Quick Check", "--", "true")
	if attCode != exitOK {
		t.Fatalf("attached run with -d: exit %d stderr=%q", attCode, attErr)
	}
	attRe := regexp.MustCompile(`hotbed: (quick-check-[a-z2-7]{4}) \(Quick Check\) running in `)
	if !attRe.MatchString(attErr) {
		t.Fatalf("attached run stderr = %q, want match %s", attErr, attRe)
	}
}

// Attached single commands longer than 60 characters and shell-wrapper scripts
// (`sh -c`, `bash -c`, `-c`) longer than 20 characters require -d / --description,
// while shorter self-describing commands do not. Unsplit shell strings in argv[0]
// are rejected client-side before placement.
func TestLongCommandsRequireDescription(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "long-elk")

	// Unsplit shell command string in argv[0] is rejected fast client-side.
	code, e := c.fails("run", "-s", "long-elk", "-r", "app", "--", "cargo clippy --all-targets")
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "without a shell") {
		t.Fatalf("unsplit argv[0]: exit %d, %+v; want INVALID_ARGS explaining no shell", code, e)
	}

	// 61-character single command without -d is refused before creating a workspace.
	over60 := strings.Repeat("a", 56) // "echo " (5) + 56 = 61 chars
	code, e = c.fails("run", "-s", "long-elk", "-r", "app", "--", "echo", over60)
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "--description") {
		t.Fatalf("61-char command without description: exit %d, %+v; want INVALID_ARGS asking for --description", code, e)
	}

	// Whitespace-only -d is also refused for >60-char commands.
	code, e = c.fails("run", "-s", "long-elk", "-r", "app", "-d", "   ", "--", "echo", over60)
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "--description") {
		t.Fatalf("61-char command with blank description: exit %d, %+v; want INVALID_ARGS asking for --description", code, e)
	}

	// Shell-wrapper command crossing 20 chars is refused without -d (via -- sh -c or -c).
	code, e = c.fails("run", "-s", "long-elk", "-r", "app", "--", "sh", "-c", "echo hello world")
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "--description") {
		t.Fatalf("long shell command without description: exit %d, %+v; want INVALID_ARGS asking for --description", code, e)
	}
	code, e = c.fails("run", "-s", "long-elk", "-r", "app", "-c", "echo hello world")
	if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "--description") {
		t.Fatalf("long -c script without description: exit %d, %+v; want INVALID_ARGS asking for --description", code, e)
	}

	// None of the refused runs should have created a workspace.
	var sessList pb.ListSessionsResponse
	c.ok(&sessList, "session", "ls")
	for _, s := range sessList.Sessions {
		if s.Id == "long-elk" && len(s.Workspaces) != 0 {
			t.Fatalf("refused long commands created %d workspaces (%v), want 0", len(s.Workspaces), s.Workspaces)
		}
	}

	// Self-describing single command up to 60 characters succeeds without -d.
	exact60 := strings.Repeat("a", 55) // "echo " (5) + 55 = 60 chars
	if code, out, stderr := c.hotbed("run", "-s", "long-elk", "-r", "app", "--", "echo", exact60); code != exitOK || out != exact60+"\n" {
		t.Fatalf("60-char command without description: exit %d out=%q stderr=%q", code, out, stderr)
	}

	// Passing -d with -c runs through bash -c and uses a slug ID.
	code, out, stderr := c.hotbed("run", "-s", "long-elk", "-r", "app", "-d", "Echo Long Greeting", "-c", "echo hello world")
	if code != exitOK || out != "hello world\n" {
		t.Fatalf("long command with -d -c: exit %d out=%q stderr=%q", code, out, stderr)
	}
	slugRe := regexp.MustCompile(`hotbed: (echo-long-[a-z2-7]{4}) \(Echo Long Greeting\) running in `)
	if !slugRe.MatchString(stderr) {
		t.Fatalf("long command with -d stderr = %q, want match %s", stderr, slugRe)
	}
}

// A detached run with --ready returns once its output says it is ready,
// and fails, saying so, if it ends first.
func TestDetachedRunWaitsUntilReady(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "keen-bat")
	c.workspace("keen-bat", nil)
	code, out, stderr := c.hotbed("run", "-s", "keen-bat", "-r", "app", "--detach", "-d", "dev server", "--mem", "1G", "--ready", "^listening", "--",
		"sh", "-c", "echo booting; sleep 1; echo listening on 3000; sleep 60")
	m := regexp.MustCompile(`([A-Za-z0-9_-]+) is ready: its output says so`).FindStringSubmatch(stderr)
	if code != exitOK || m == nil {
		t.Fatalf("run --ready: exit %d, stdout %q, stderr %q; want it ready", code, out, stderr)
	}
	c.ok(nil, "stop", "-s", "keen-bat", m[1])
	code, e := c.fails("run", "-s", "keen-bat", "-r", "app", "--detach", "-d", "failing server", "--mem", "1G", "--ready", "^listening", "--", "sh", "-c", "echo no port; exit 1")
	if code != exitError || e.Code != api.CodeNotReady || !strings.Contains(e.Message, "ended before writing a line matching") {
		t.Fatalf("run --ready of one that exits: exit %d, %+v; want NOT_READY saying it ended", code, e)
	}
}

// A port proxy that accepts and closes at once (its VM's server not up) is
// not serving; a server that holds the connection, or answers, is.
func TestServesSeesThroughAPortProxy(t *testing.T) {
	t.Parallel()
	listen := func(handle func(net.Conn)) string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go handle(c)
			}
		}()
		return ln.Addr().String()
	}
	closes := listen(func(c net.Conn) { c.Close() })
	holds := listen(func(c net.Conn) { time.Sleep(3 * time.Second); c.Close() })
	answers := listen(func(c net.Conn) { _, _ = c.Write([]byte("hello")); c.Close() })
	serving := func(addr string) bool {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		return serves(conn)
	}
	if serving(closes) {
		t.Error("a proxy closing at once counts as serving")
	}
	if !serving(holds) || !serving(answers) {
		t.Error("a server holding or answering a connection does not count as serving")
	}
}

// A wedged QueryOutput --wait HTTP stream (e.g. silent edge/proxy drop after
// the command already finished) must not hang past its slice deadline: the
// client gives up on that slice at its own deadline, recycles the transport,
// re-issues the bounded slice, and returns the completed output well within
// the wait's timeout. What is asserted is that the wedged slice carried the
// slice's deadline and ended by it, not how fast the rest went: a slice a
// loaded machine answers slowly is not wedged (board 14516, where a 250ms
// grace had healthy slices abandoned and retried four times).
func TestOutputWaitRecoversFromWedgedHTTPStream(t *testing.T) {
	origSlice, origGrace, origRetry := queryOutputSlice, queryOutputSliceGrace, queryOutputRetryDelay
	queryOutputSlice = time.Second
	queryOutputSliceGrace = 2 * time.Second
	queryOutputRetryDelay = 50 * time.Millisecond
	t.Cleanup(func() {
		queryOutputSlice, queryOutputSliceGrace, queryOutputRetryDelay = origSlice, origGrace, origRetry
	})
	sliceDeadline := queryOutputSlice + queryOutputSliceGrace
	const waitTimeout = 30 * time.Second

	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "keen-owl")
	c.workspace("keen-owl", nil)

	var cmd pb.Command
	c.ok(&cmd, "run", "-s", "keen-owl", "-r", "app", "--detach", "-d", "wedged output job", "--mem", "256M", "--", "sh", "-c", "echo line1; echo line2")
	c.eventually("command finishes", func() bool {
		got, ok := c.engine().Command(cmd.Id)
		return ok && got.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})

	// Blackhole the first QueryOutput HTTP request (never send headers until
	// the client cancels it) to simulate a wedged/silently dropped HTTP stream
	// after the command already finished.
	var calls atomic.Int32
	// The deadline the client gave the wedged slice, once it gave up on it.
	wedgedTimeout := make(chan string, 1)
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })
	origHandler := *c.handler.Load()
	var wrapped http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hotbed.v1.WorkspaceService/QueryOutput" && calls.Add(1) == 1 {
			// Read to its end, the request's context ends when the client
			// hangs up: net/http watches the connection only once the body
			// is read.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
				wedgedTimeout <- r.Header.Get("Connect-Timeout-Ms")
			case <-time.After(waitTimeout):
				// It is the wait's deadline that passed, not the slice's.
				t.Errorf("the client still held the wedged slice when the wait's %v timeout ran out, want it given up by the slice's deadline %v", waitTimeout, sliceDeadline)
				wedgedTimeout <- r.Header.Get("Connect-Timeout-Ms")
			case <-unblock:
			}
			return
		}
		origHandler.ServeHTTP(w, r)
	})
	c.handler.Store(&wrapped)

	// The wait's timeout is far past the slice's deadline: a client that
	// waited on the wedged slice past its deadline would end the wait with
	// no answer, and one that never gave up on it would never get here.
	var q pb.OutputQuery
	c.ok(&q, "output", cmd.Id, "--wait", "--timeout", strconv.Itoa(int(waitTimeout/time.Second)), "--tail", "2")
	if calls.Load() < 2 {
		t.Fatalf("expected retry after wedged first slice, got %d calls", calls.Load())
	}
	if q.State != pb.CommandState_COMMAND_STATE_SUCCEEDED || q.Waited != "ended" || q.TotalLines != 2 {
		t.Fatalf("output --wait = %+v, want SUCCEEDED, waited=ended, 2 lines", &q)
	}
	timeout := <-wedgedTimeout
	if ms, err := strconv.Atoi(timeout); err != nil || ms <= 0 || time.Duration(ms)*time.Millisecond > sliceDeadline {
		t.Errorf("the wedged slice's Connect-Timeout-Ms = %q, want at most the slice's deadline %v", timeout, sliceDeadline)
	}
}

// `output ID -s SESSION --wait 30m`, as agents write it, waits past one
// slice for the command's end, and a time given to --wait bounds the wait.
func TestOutputWaitsAsLongAsWaitIsGiven(t *testing.T) {
	origSlice := queryOutputSlice
	queryOutputSlice = time.Second
	t.Cleanup(func() { queryOutputSlice = origSlice })

	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "swift-elk")
	c.workspace("swift-elk", nil)
	start := func(script string) string {
		var cmd pb.Command
		c.ok(&cmd, "run", "-s", "swift-elk", "-r", "app", "--detach", "-d", "timed wait", "--mem", "256M", "--", "sh", "-c", script)
		return cmd.Id
	}

	var q pb.OutputQuery
	c.ok(&q, "output", start("sleep 3; echo done"), "-s", "swift-elk", "--wait", "30m")
	if q.State != pb.CommandState_COMMAND_STATE_SUCCEEDED || q.Waited != "ended" || q.TotalLines != 1 {
		t.Errorf("output --wait 30m = %+v, want the command waited for, past a slice, to its end", &q)
	}

	endless := start("sleep 600")
	began := time.Now()
	c.ok(&q, "output", endless, "-s", "swift-elk", "--wait", "2s")
	if took := time.Since(began); q.Waited != "timeout" || took < 2*time.Second || took > 30*time.Second {
		t.Errorf("output --wait 2s = %+v after %v, want a timeout after 2s, not the default 60", &q, took)
	}
	c.ok(nil, "stop", "-s", "swift-elk", endless)
}

// A server-side Connect-Timeout-Ms deadline or transient retryable
// WORKER_UNREACHABLE on QueryOutput (both --wait and plain reads like
// --after N) must be retried by queryOutputBounded rather than aborting the
// command immediately (issue #22).
func TestOutputBoundedRetriesServerDeadlineAndPlainWorkerUnreachable(t *testing.T) {
	origSlice, origGrace, origRetry := queryOutputSlice, queryOutputSliceGrace, queryOutputRetryDelay
	queryOutputSlice = time.Second
	queryOutputSliceGrace = 2 * time.Second
	queryOutputRetryDelay = 20 * time.Millisecond
	t.Cleanup(func() {
		queryOutputSlice, queryOutputSliceGrace, queryOutputRetryDelay = origSlice, origGrace, origRetry
	})

	c := newCluster(t)
	c.cli.rideOut = 5 * time.Second
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "swift-elk")
	c.workspace("swift-elk", nil)

	var cmd pb.Command
	c.ok(&cmd, "run", "-s", "swift-elk", "-r", "app", "--detach", "-d", "deadline output job", "--mem", "256M", "--", "sh", "-c", "echo first; echo second")
	c.eventually("command finishes", func() bool {
		got, ok := c.engine().Command(cmd.Id)
		return ok && got.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})

	// 1. Waiting QueryOutput: first request gets Connect deadline_exceeded
	// directly from the server before the client's local sliceCtx expires.
	var waitCalls atomic.Int32
	origHandler := *c.handler.Load()
	var deadlineHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hotbed.v1.WorkspaceService/QueryOutput" && waitCalls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestTimeout)
			_, _ = w.Write([]byte(`{"code":"deadline_exceeded","message":"slice deadline exceeded"}`))
			return
		}
		origHandler.ServeHTTP(w, r)
	})
	c.handler.Store(&deadlineHandler)

	var q pb.OutputQuery
	c.ok(&q, "output", cmd.Id, "--wait", "--timeout", "10")
	if waitCalls.Load() < 2 {
		t.Fatalf("expected retry after server deadline_exceeded, got %d calls", waitCalls.Load())
	}
	if q.State != pb.CommandState_COMMAND_STATE_SUCCEEDED || q.TotalLines != 2 {
		t.Fatalf("output --wait = %+v, want SUCCEEDED with 2 lines", &q)
	}

	// 2. Plain read (--after 1): first request gets retryable WORKER_UNREACHABLE
	// timed out; client retries and returns the trailing line.
	var plainCalls atomic.Int32
	detailBytes, err := proto.Marshal(&pb.ErrorInfo{
		Code:      string(api.CodeWorkerUnreachable),
		Retryable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	errPayload := fmt.Sprintf(
		`{"code":"unavailable","message":"mac: /hotbed.v1.WorkspaceService/QueryOutput timed out","details":[{"type":"hotbed.v1.ErrorInfo","value":%q}]}`,
		base64.RawStdEncoding.EncodeToString(detailBytes),
	)
	var unreachableHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hotbed.v1.WorkspaceService/QueryOutput" && plainCalls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(errPayload))
			return
		}
		origHandler.ServeHTTP(w, r)
	})
	c.handler.Store(&unreachableHandler)

	var q2 pb.OutputQuery
	c.ok(&q2, "output", cmd.Id, "--after", "1")
	if plainCalls.Load() < 2 {
		t.Fatalf("expected plain QueryOutput retry after WORKER_UNREACHABLE, got %d calls", plainCalls.Load())
	}
	if len(q2.Lines) != 1 || q2.Lines[0].Text != "second" {
		t.Fatalf("output --after 1 = %+v, want [second]", q2.Lines)
	}
}

// A transient worker/controller disconnect that arrives right as --timeout
// expires (e.g. a controller deploy or worker upgrade on the final slice)
// must still be retried within queryOutputFinalGrace to return the final
// snapshot, while a persistently unreachable worker still fails promptly
// once queryOutputFinalGrace elapses rather than stalling for peerRideOut.
func TestOutputWaitRidesOutWorkerDisconnectAtDeadline(t *testing.T) {
	origSlice, origGrace, origFinal, origRetry := queryOutputSlice, queryOutputSliceGrace, queryOutputFinalGrace, queryOutputRetryDelay
	queryOutputSlice = time.Second
	queryOutputSliceGrace = 2 * time.Second
	queryOutputFinalGrace = 2 * time.Second
	queryOutputRetryDelay = 20 * time.Millisecond
	t.Cleanup(func() {
		queryOutputSlice, queryOutputSliceGrace, queryOutputFinalGrace, queryOutputRetryDelay = origSlice, origGrace, origFinal, origRetry
	})

	c := newCluster(t)
	c.cli.rideOut = 10 * time.Second
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "grace-elk")
	c.workspace("grace-elk", nil)

	var cmd pb.Command
	c.ok(&cmd, "run", "-s", "grace-elk", "-r", "app", "--detach", "-d", "final-slice disconnect job", "--mem", "256M", "--", "sh", "-c", "echo alpha; echo beta")
	c.eventually("command finishes", func() bool {
		got, ok := c.engine().Command(cmd.Id)
		return ok && got.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})

	detailBytes, err := proto.Marshal(&pb.ErrorInfo{
		Code:      string(api.CodeWorkerUnreachable),
		Retryable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	errPayload := fmt.Sprintf(
		`{"code":"unavailable","message":"vultr-ord-b92f disconnected","details":[{"type":"hotbed.v1.ErrorInfo","value":%q}]}`,
		base64.RawStdEncoding.EncodeToString(detailBytes),
	)

	// 1. Transient disconnect arrives after the 1s --timeout has elapsed:
	// queryOutputBounded must retry once within queryOutputFinalGrace and succeed.
	var calls atomic.Int32
	origHandler := *c.handler.Load()
	var transientHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hotbed.v1.WorkspaceService/QueryOutput" && calls.Add(1) == 1 {
			time.Sleep(1100 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(errPayload))
			return
		}
		origHandler.ServeHTTP(w, r)
	})
	c.handler.Store(&transientHandler)

	var q pb.OutputQuery
	c.ok(&q, "output", cmd.Id, "--wait", "--timeout", "1")
	if calls.Load() < 2 {
		t.Fatalf("expected post-deadline retry after worker disconnect, got %d calls", calls.Load())
	}
	if q.State != pb.CommandState_COMMAND_STATE_SUCCEEDED || q.TotalLines != 2 {
		t.Fatalf("output --wait = %+v, want SUCCEEDED with 2 lines", &q)
	}

	// 2. Persistent disconnect must fail once queryOutputFinalGrace elapses,
	// not hang for the full 10s rideOut.
	queryOutputFinalGrace = 150 * time.Millisecond
	var persistentHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hotbed.v1.WorkspaceService/QueryOutput" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(errPayload))
			return
		}
		origHandler.ServeHTTP(w, r)
	})
	c.handler.Store(&persistentHandler)

	start := time.Now()
	code, ae := c.fails("output", cmd.Id, "--wait", "--timeout", "1")
	elapsed := time.Since(start)
	if code != exitError || ae.Code != api.CodeWorkerUnreachable {
		t.Fatalf("persistent disconnect: exit %d, %+v; want WORKER_UNREACHABLE", code, ae)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("persistent disconnect took %v, expected bounded failure well before 10s rideOut", elapsed)
	}
}

// A run with --max-output 0 streams output well past the 32 KiB default
// verbatim without inserting truncation banners, and `hotbed logs` resumes
// from its byte offset if the FollowLog stream fails with a retryable error.
// Output read as data (stdout a pipe or file, not a terminal) prints whole
// by default: --max-output cuts only what a terminal shows (issue 34, where
// a tar archive piped through base64 came back cut at 32 KiB).
func TestRunPrintsAllOfItsOutputToAPipeByDefault(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "pipe-fox")
	c.workspace("pipe-fox", nil)
	code, out, stderr := c.hotbed("run", "-s", "pipe-fox", "-r", "app", "-d", "emit 1000 rows", "--",
		"sh", "-c", `i=1; while [ $i -le 1000 ]; do printf 'row-%04d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n' "$i"; i=$((i+1)); done`)
	if code != exitOK || strings.Contains(stderr, "truncated") {
		t.Fatalf("run to a pipe: exit %d, stderr %q; want it whole", code, stderr)
	}
	if len(out) != 1000*66 || !strings.HasSuffix(out, "row-1000-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n") {
		t.Fatalf("stdout to a pipe: %d bytes ending %q; want all 66000", len(out), out[max(0, len(out)-70):])
	}
}

func TestRunMaxOutputZeroAndLogsResumeOnRetryableStreamBreak(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.cli.rideOut = 5 * time.Second
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "wide-fox")
	c.workspace("wide-fox", nil)

	// 64 KiB of deterministic lines (> defaultMaxOutput = 32 KiB).
	code, out, stderr := c.hotbed("run", "-s", "wide-fox", "-r", "app", "-d", "emit 64k output", "--max-output", "0", "--",
		"sh", "-c", `i=1; while [ $i -le 1000 ]; do printf 'row-%04d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n' "$i"; i=$((i+1)); done`)
	if code != exitOK {
		t.Fatalf("run --max-output 0: exit %d, stderr %q", code, stderr)
	}
	if len(out) < 60*1024 {
		t.Fatalf("stdout len = %d, want > 60 KiB", len(out))
	}
	if strings.Contains(out, "[hotbed: output past") {
		t.Fatalf("stdout with --max-output 0 must not contain truncation banner")
	}
	if !strings.HasPrefix(out, "row-0001-") || !strings.HasSuffix(out, "row-1000-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n") {
		t.Fatalf("stdout boundaries corrupted: prefix=%q suffix=%q", out[:min(32, len(out))], out[max(0, len(out)-70):])
	}

	m := runningID.FindStringSubmatch(stderr)
	if m == nil {
		t.Fatalf("no command ID in stderr %q", stderr)
	}
	id := m[1]

	// Force the first FollowLog call for `hotbed logs` to fail with a retryable
	// WORKER_UNREACHABLE error; `hotbed logs` must retry and return the exact same bytes.
	var logCalls atomic.Int32
	detailBytes, err := proto.Marshal(&pb.ErrorInfo{
		Code:      string(api.CodeWorkerUnreachable),
		Retryable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	errPayload := fmt.Sprintf(
		`{"code":"unavailable","message":"worker stream exceeded controller buffer limit","details":[{"type":"hotbed.v1.ErrorInfo","value":%q}]}`,
		base64.RawStdEncoding.EncodeToString(detailBytes),
	)
	origHandler := *c.handler.Load()
	var flaky http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hotbed.v1.WorkspaceService/FollowLog" && logCalls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(errPayload))
			return
		}
		origHandler.ServeHTTP(w, r)
	})
	c.handler.Store(&flaky)

	code, logsOut, logsErr := c.hotbed("logs", id)
	if code != exitOK {
		t.Fatalf("hotbed logs %s: exit %d, stderr %q", id, code, logsErr)
	}
	if logCalls.Load() < 2 {
		t.Fatalf("expected FollowLog retry in hotbed logs, got %d calls", logCalls.Load())
	}
	if logsOut != out {
		t.Fatalf("hotbed logs len=%d != run stdout len=%d", len(logsOut), len(out))
	}
}
