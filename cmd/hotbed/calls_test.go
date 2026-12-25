package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// calls is the calls hotbed call ls lists of session, oldest first.
func (c *cluster) calls(session string) []*pb.SessionCall {
	c.t.Helper()
	var res pb.ListCallsResponse
	c.ok(&res, "call", "ls", "--by-session", session)
	slices.Reverse(res.Calls)
	return res.Calls
}

// unsent is the files of calls waiting on this machine to be sent.
func (c *cluster) unsent() []string {
	c.t.Helper()
	files, err := filepath.Glob(filepath.Join(c.cli.cache, "calls", "*", "*"))
	if err != nil {
		c.t.Fatal(err)
	}
	return files
}

// Every hotbed command of a session is recorded: which, with which flags but
// never their values, when, and how it ended, one refused before it reached
// the controller too.
func TestCallsOfASessionAreRecorded(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	before := time.Now().UnixMilli()
	c.ok(nil, "session", "start", "busy-owl")
	c.where.setenv("HOTBED_SESSION", "busy-owl")
	c.workspace("busy-owl", nil)

	if code, _, stderr := c.hotbed("run", "-r", "app", "-d", "secret words", "--mem", "1G", "--", "sh", "-c", "exit 3"); code != 3 {
		t.Fatalf("run exited %d, want 3 (stderr %q)", code, stderr)
	}
	c.hotbed("run", "--mem", "1G", "--no-such-flag", "--", "true")
	c.hotbed("board", "task", "nope")
	c.hotbed("output", "no-such-command")
	c.hotbed("output", "--help")
	var ps pb.ListCommandsResponse
	c.ok(&ps, "ps", "-e")

	got := c.calls("busy-owl")
	type call struct {
		command, flags string
		outcome        pb.CallOutcome
		exit           int32
		code           string
	}
	want := []call{
		{"session start", "json", pb.CallOutcome_CALL_OUTCOME_OK, 0, ""},
		{"run", "repo description mem", pb.CallOutcome_CALL_OUTCOME_COMMAND_FAILED, 3, ""},
		{"run", "mem", pb.CallOutcome_CALL_OUTCOME_ERROR, exitInvalidArgs, "INVALID_ARGS"},
		{"board task", "", pb.CallOutcome_CALL_OUTCOME_ERROR, exitInvalidArgs, "INVALID_ARGS"},
		{"output", "", pb.CallOutcome_CALL_OUTCOME_ERROR, exitError, "NOT_FOUND"},
		{"output", "help", pb.CallOutcome_CALL_OUTCOME_OK, 0, ""},
		{"ps", "json ended", pb.CallOutcome_CALL_OUTCOME_OK, 0, ""},
	}
	var have []call
	for _, g := range got {
		have = append(have, call{g.Command, strings.Join(g.Flags, " "), g.Outcome, g.ExitCode, g.ErrorCode})
		if g.SessionId != "busy-owl" || g.Project != "app" || g.Client != pb.CallClient_CALL_CLIENT_CLI {
			t.Errorf("%s is of session %q, project %q, client %v", g.Command, g.SessionId, g.Project, g.Client)
		}
		if g.StartedAt < before || g.GetEndedAt() < g.StartedAt || g.GetEndedAt() > time.Now().UnixMilli() {
			t.Errorf("%s ran from %d to %d, want within the test, from %d", g.Command, g.StartedAt, g.GetEndedAt(), before)
		}
		if strings.Contains(g.String(), "secret words") {
			t.Errorf("%s keeps a flag's value: %v", g.Command, g)
		}
		if (g.ErrorCode != "") != (g.Error != "") {
			t.Errorf("%s failed with code %q but says %q", g.Command, g.ErrorCode, g.Error)
		}
	}
	// c.workspace's own calls are between the first two.
	if i := slices.IndexFunc(have, func(h call) bool { return h == want[1] }); i > 0 {
		have = slices.Delete(have, 1, i)
	}
	if !slices.Equal(have, want) {
		t.Errorf("recorded calls:\n %+v\nwant\n %+v", have, want)
	}
	run := got[slices.IndexFunc(got, func(g *pb.SessionCall) bool { return g.Command == "run" && g.ExitCode == 3 })]
	if len(ps.Commands) == 0 || run.CommandId != ps.Commands[len(ps.Commands)-1].Id {
		t.Errorf("run's command is %q, want the one ps -e lists: %v", run.CommandId, ps.Commands)
	}
}

// A call that was killed is recorded once it is gone, with no end; one still
// going on is not yet.
func TestAKilledCallIsRecordedWithoutAnEnd(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.ok(nil, "session", "start", "cut-crab")
	c.where.setenv("HOTBED_SESSION", "cut-crab")

	r := beginCall(t.Context(), c.cli, time.Now(), pb.CallClient_CALL_CLIENT_CLI, "poll", nil)
	poll := func() *pb.SessionCall {
		for _, g := range c.calls("cut-crab") {
			if g.Command == "poll" {
				return g
			}
		}
		return nil
	}
	if g := poll(); g != nil {
		t.Fatalf("a call going on was sent: %v", g)
	}
	r.file.Close() // as the kernel does for a process killed
	if g := poll(); g == nil || g.Outcome != pb.CallOutcome_CALL_OUTCOME_KILLED || g.EndedAt != nil {
		t.Fatalf("the killed call was recorded as %v, want it killed, with no end", g)
	}
}

// A call stopped by a signal, such as its caller's time limit, says so.
func TestAnInterruptedCallSaysSo(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.ok(nil, "session", "start", "slow-newt")
	c.where.setenv("HOTBED_SESSION", "slow-newt")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	time.AfterFunc(300*time.Millisecond, stop)
	d := c.cli
	d.stdin, d.stdout, d.stderr = strings.NewReader(""), &strings.Builder{}, &strings.Builder{}
	if code := run(ctx, []string{"poll"}, d); code == exitOK {
		t.Fatal("poll was not interrupted")
	}
	got := c.calls("slow-newt")
	if last := got[len(got)-1]; last.Command != "poll" || last.Outcome != pb.CallOutcome_CALL_OUTCOME_INTERRUPTED || last.EndedAt == nil {
		t.Fatalf("the last call was recorded as %v, want poll, interrupted", last)
	}
}

// What a controller out of reach did not take is kept, and sent once.
func TestCallsWaitForTheController(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.ok(nil, "session", "start", "lost-ibis")
	c.where.setenv("HOTBED_SESSION", "lost-ibis")
	c.calls("lost-ibis") // sends what the start left

	if err := sendCalls(t.Context(), c.cli, "http://127.0.0.1:1"); err == nil {
		t.Fatal("sending to no controller succeeded")
	}
	if len(c.unsent()) == 0 {
		t.Fatal("a call the controller never took is gone")
	}
	first := len(c.calls("lost-ibis"))
	if again := len(c.calls("lost-ibis")); again != first+1 {
		t.Fatalf("listing calls went from %d calls to %d, want one more: each is sent once", first, again)
	}
	if n := len(c.unsent()); n != 1 {
		t.Errorf("%d calls wait to be sent, want only the last", n)
	}
}

// A tool called through hotbed mcp is recorded as the command it is, and the
// server itself, which runs as long as its agent, is not.
func TestMCPToolCallsAreRecorded(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.ok(nil, "session", "start", "tool-yak")
	c.where.setenv("HOTBED_SESSION", "tool-yak")
	m := c.mcp()
	m.call(&pb.ListQuestionsResponse{}, "question_ls", map[string]any{"all_projects": true})
	m.fails("question_show", map[string]any{"id": 987654})
	m.stop()

	var mcp []*pb.SessionCall
	for _, g := range c.calls("tool-yak") {
		if g.Command == "mcp" {
			t.Errorf("the MCP server is itself recorded: %v", g)
		}
		if g.Client == pb.CallClient_CALL_CLIENT_MCP {
			mcp = append(mcp, g)
		}
	}
	if len(mcp) != 2 ||
		mcp[0].Command != "question ls" || !slices.Equal(mcp[0].Flags, []string{"all_projects"}) || mcp[0].Outcome != pb.CallOutcome_CALL_OUTCOME_OK ||
		mcp[1].Command != "question show" || mcp[1].ErrorCode != "NOT_FOUND" {
		t.Fatalf("recorded tool calls %v, want question ls, then question show not found", mcp)
	}
}

// hotbed call stats counts calls, by command unless asked for something else.
func TestCallStats(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.ok(nil, "session", "start", "count-hen", "--model", "model-x")
	c.where.setenv("HOTBED_SESSION", "count-hen")
	c.ok(nil, "ps")
	c.ok(nil, "ps")
	c.hotbed("ps", "--nope")

	var res pb.SummarizeCallsResponse
	c.ok(&res, "call", "stats")
	if len(res.Groups) < 2 || res.Groups[0].Key != "ps" || res.Groups[0].Calls != 3 || res.Groups[0].Ok != 2 || res.Groups[0].Errors != 1 || res.Groups[0].Sessions != 1 {
		t.Fatalf("call stats = %v, want ps first: 3 calls, 2 ok, 1 error", res.Groups)
	}
	c.ok(&res, "call", "stats", "--by", "model")
	if len(res.Groups) != 1 || res.Groups[0].Key != "model-x" || res.Groups[0].Calls != res.Total.Calls {
		t.Fatalf("call stats --by model = %v, want all of model-x", res.Groups)
	}
	c.ok(&res, "call", "stats", "--by", "error")
	if len(res.Groups) != 1 || res.Groups[0].Key != "INVALID_ARGS" {
		t.Fatalf("call stats --by error = %v, want only INVALID_ARGS", res.Groups)
	}
	if code, out, stderr := c.hotbed("call", "stats"); code != 0 || !strings.Contains(out, "cmd failed") || !strings.Contains(out, "\nps ") || !strings.Contains(out, "\ntotal ") {
		t.Errorf("call stats printed (exit %d, stderr %q):\n%s", code, stderr, out)
	}
	if code, out, _ := c.hotbed("call", "ls"); code != 0 || !strings.Contains(out, "INVALID_ARGS: unknown flag --nope") {
		t.Errorf("call ls printed (exit %d):\n%s", code, out)
	}
}
