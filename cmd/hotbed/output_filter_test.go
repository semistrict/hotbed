package main

import (
	"context"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/worker"
)

// runID is the command ID an attached run's stderr names.
func runID(t *testing.T, stderr string) string {
	t.Helper()
	m := runningID.FindStringSubmatch(stderr)
	if m == nil {
		t.Fatalf("no command ID in stderr %q", stderr)
	}
	return m[1]
}

// A filtered run prints what its filter shows as it ends, exits with the
// command's status, and keeps all of its output: hotbed output reads it by
// the run's filter, unfiltered, or by a filter of its own, and says which.
func TestRunFilterShowsWhatItMatchesAndKeepsAll(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "sift-owl")
	c.workspace("sift-owl", nil)

	script := `echo ok 1; echo FAIL a; echo "thread x panicked, here"; echo ok 2; exit 2`
	code, out, stderr := c.hotbed("run", "-s", "sift-owl", "-r", "app", "-d", "filtered test", "--grep", "FAIL", "--grep", "panicked, here", "--", "sh", "-c", script)
	if code != 2 {
		t.Fatalf("filtered run: exit %d, want the command's 2; stdout %q stderr %q", code, out, stderr)
	}
	id := runID(t, stderr)
	wantOut := "FAIL a\nthread x panicked, here\n" +
		"[hotbed: filter --grep 'FAIL' --grep 'panicked, here' · 2 of its 4 lines matched]\n" +
		"[hotbed: it failed; its last 4 lines, unfiltered:]\nok 1\nFAIL a\nthread x panicked, here\nok 2\n" +
		"[hotbed: all 4 lines are kept: hotbed output " + id + " --unfiltered reads them, or --grep PATTERN filters them differently]\n"
	if out != wantOut {
		t.Errorf("stdout\n%s\nwant\n%s", out, wantOut)
	}
	if !strings.Contains(stderr, id+"'s output is filtered (--grep 'FAIL' --grep 'panicked, here')") {
		t.Errorf("stderr %q, want it to say the output is filtered", stderr)
	}

	// The run's filter, by default.
	code, text, _ := c.hotbed("output", id)
	want := "2     : FAIL a\n3     : thread x panicked, here\n[" + id + " failed exit 2 · 4 lines · 2 matching · next --after 4]\n" +
		"[filter: --grep 'FAIL' --grep 'panicked, here' (the run's; --unfiltered for all)]\n"
	if code != exitOK || text != want {
		t.Errorf("output: exit %d\n%s\nwant\n%s", code, text, want)
	}
	// All of it.
	var q pb.OutputQuery
	c.ok(&q, "output", id, "--unfiltered")
	if len(q.Lines) != 4 || q.Filter != nil || len(q.RunFilter.GetGrep()) != 2 {
		t.Errorf("output --unfiltered = %v, want all 4 lines and the run's filter beside them", &q)
	}
	code, text, _ = c.hotbed("output", id, "--unfiltered")
	if code != exitOK || !strings.HasSuffix(text, "[unfiltered (the run's filter: --grep 'FAIL' --grep 'panicked, here')]\n") {
		t.Errorf("output --unfiltered text:\n%s", text)
	}
	// Filtered again, as if the run's filter had missed.
	code, text, _ = c.hotbed("output", id, "--grep", "^ok", "--exclude", "2$")
	if code != exitOK || !strings.HasPrefix(text, "1     : ok 1\n") || strings.Contains(text, "ok 2") ||
		!strings.Contains(text, "[filter: --grep '^ok' --exclude '2$' (the run's: --grep 'FAIL' --grep 'panicked, here')]") {
		t.Errorf("output --grep --exclude:\n%s", text)
	}
	code, text, _ = c.hotbed("output", id, "--timestamps")
	if code != exitOK || !strings.Contains(text, "\n[filter: --grep 'FAIL' --grep 'panicked, here' (the run's; --unfiltered for all)]\n") {
		t.Errorf("output --timestamps does not name the filter:\n%s", text)
	}
	code, text, _ = c.hotbed("output", id, "--raw")
	if code != exitOK || !strings.Contains(text, "ok 2") || !strings.Contains(text, "[unfiltered (the run's filter:") {
		t.Errorf("output --raw: want all of it, as written:\n%s", text)
	}
	if code, e := c.fails("output", id, "--exclude", "("); code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, `--exclude "(" is not a regular expression`) {
		t.Errorf("output --exclude '(': exit %d, %+v; want INVALID_ARGS naming it", code, e)
	}
}

// A filter that matches nothing says so, with how to read the rest, and
// leaves the command's status alone.
func TestRunFilterThatMatchesNothingSaysSo(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "miss-owl")
	c.workspace("miss-owl", nil)

	code, out, stderr := c.hotbed("run", "-s", "miss-owl", "-r", "app", "-d", "passing tests", "--grep", "test result:", "--", "sh", "-c", "echo running 3 tests; echo PASS a; echo PASS b")
	if code != exitOK {
		t.Fatalf("exit %d, want 0: a filter never fails a run; stdout %q stderr %q", code, out, stderr)
	}
	id := runID(t, stderr)
	for _, want := range []string{
		"[hotbed: filter --grep 'test result:' · 0 of its 3 lines matched]\n",
		"[hotbed: the filter --grep 'test result:' matched none of its 3 lines: --unfiltered reads them all",
		"hotbed output " + id + " --unfiltered",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "PASS") {
		t.Errorf("stdout printed lines the filter left out:\n%s", out)
	}
}

// A detached run keeps its filter, and hotbed output reads by it, its tail
// included.
func TestDetachedRunKeepsItsFilter(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "tail-owl")
	c.workspace("tail-owl", nil)

	var cmd pb.Command
	c.ok(&cmd, "run", "-s", "tail-owl", "-r", "app", "--detach", "-d", "count", "--mem", "1G", "--tail", "2", "--", "seq", "1", "10")
	if cmd.Filter.GetTail() != 2 {
		t.Fatalf("detached run's filter = %v, want --tail 2", cmd.Filter)
	}
	var q pb.OutputQuery
	c.ok(&q, "output", cmd.Id, "--wait", "--timeout", "60")
	if len(q.Lines) != 2 || q.Lines[0].Text != "9" || q.Lines[1].Text != "10" || q.Filter.GetTail() != 2 {
		t.Errorf("output --wait = %v, want its last 2 lines by the run's filter", &q)
	}
}

// A script that drops output for good is refused, before anything is asked of
// the controller, with the script that keeps it, which shows the same; a flag
// runs it as it is. So is a scheduled command's.
func TestLossyPipeIsRefused(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "pipe-owl")
	c.workspace("pipe-owl", nil)

	const lossy, fixed = "seq 1 5 2>&1 | grep 3 | head -1", "hotbed-keep seq 1 5 2>&1 | grep 3 | head -1"
	run := func(flags ...string) []string {
		return append([]string{"run", "-s", "pipe-owl", "-r", "app", "-d", "pipe check"}, flags...)
	}
	add := func(flags ...string) []string {
		return append([]string{"schedule", "add", "nightly", "-r", "app", "--cron", nightly}, flags...)
	}
	for what, args := range map[string][]string{"run": run(), "schedule add": add()} {
		code, e := c.fails(append(args, "--", "sh", "-c", "cd app; "+lossy+"; make 2>&1 | tail -3")...)
		if code != exitError || e.Code != api.CodePipeDropsOutput || e.Retryable ||
			!strings.Contains(e.Message, "\n    grep drops the rest of: "+lossy+"\n    tail drops the rest of: make 2>&1 | tail -3") ||
			!strings.Contains(e.Suggestion, "\n    cd app; "+fixed+"; hotbed-keep make 2>&1 | tail -3\n") || !strings.Contains(e.Suggestion, "--allow-lossy-pipe") {
			t.Errorf("%s of a lossy pipe: exit %d, %+v; want it refused, naming both pipes and what keeps their output", what, code, e)
		}
	}
	if _, e := c.fails(append(run(), "--", "sh", "-c", "cd app\n"+lossy+"\necho done")...); !strings.Contains(e.Suggestion, ":\n    line 2: "+fixed+"\n") {
		t.Errorf("a script of three lines gets %+v, want only the one to change", e)
	}
	var ps pb.ListCommandsResponse
	if c.ok(&ps, "ps", "-s", "pipe-owl"); len(ps.Commands) != 0 {
		t.Errorf("refused, it still ran: %v", &ps)
	}

	code, out, stderr := c.hotbed(append(run(), "--", "sh", "-c", fixed)...)
	if code != exitOK || out != "3\n" {
		t.Fatalf("the pipe it shows: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	var q pb.OutputQuery
	c.ok(&q, "output", runID(t, stderr), "--kept", "1")
	if q.TotalLines != 5 {
		t.Errorf("the pipe it shows kept %v, want all 5 lines", &q)
	}
	if code, out, stderr := c.hotbed(append(run("--allow-lossy-pipe"), "--", "sh", "-c", lossy)...); code != exitOK || out != "3\n" {
		t.Errorf("--allow-lossy-pipe: exit %d, stdout %q, stderr %q; want it run as written", code, out, stderr)
	}
	var sc pb.ScheduledCommand
	if c.ok(&sc, append(add("--allow-lossy-pipe"), "--", "sh", "-c", lossy)...); sc.Command.GetArgs()[2] != lossy {
		t.Errorf("schedule add --allow-lossy-pipe = %v, want it as written", &sc)
	}
}

func TestWarnCrossNodePlacement(t *testing.T) {
	t.Parallel()
	ws := &pb.Workspace{
		Id:   "j3wuttqh",
		Node: "ubu2",
		Placement: &pb.PlacementDecision{
			NodeId:   "n2",
			Hostname: "ubu2",
			Candidates: []*pb.PlacementCandidate{
				{NodeId: "n1", Hostname: "ubu1", Mine: true, Chosen: false},
				{NodeId: "n2", Hostname: "ubu2", Mine: false, Chosen: true},
			},
		},
	}
	var buf strings.Builder
	warnCrossNodePlacement(&buf, ws, false)
	if got := buf.String(); !strings.Contains(got, "fresh workspace j3wuttqh on ubu2") || !strings.Contains(got, "ubu1") {
		t.Fatalf("warnCrossNodePlacement = %q, want warning naming j3wuttqh, ubu2, and ubu1", got)
	}
	// Explicit --fresh/--fork/-w suppresses the warning.
	buf.Reset()
	warnCrossNodePlacement(&buf, ws, true)
	if buf.Len() != 0 {
		t.Fatalf("explicitFresh=true should not warn, got %q", buf.String())
	}
	// Reusing an existing workspace on the chosen node does not warn.
	ws.Placement.Candidates[1].Mine = true
	buf.Reset()
	warnCrossNodePlacement(&buf, ws, false)
	if buf.Len() != 0 {
		t.Fatalf("chosenMine=true should not warn, got %q", buf.String())
	}
	// Automatic workspace migration prints an informational move line, never
	// the fresh-workspace warning (including when -w set explicitFresh=true).
	ws.Placement.Candidates[1].Mine = false
	ws.Placement.Reason = "moved workspace j3wuttqh from ubu1 to ubu2 (the least costly node)"
	buf.Reset()
	warnCrossNodePlacement(&buf, ws, true)
	if got := buf.String(); !strings.Contains(got, "hotbed: moved workspace j3wuttqh from ubu1 to ubu2") || strings.Contains(got, "fresh workspace") {
		t.Fatalf("moved workspace output = %q, want move notice without fresh-workspace warning", got)
	}
}

// A filter that cannot be applied is refused before anything runs.
func TestRunRefusesAFilterItCannotApply(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "bad-owl")
	c.workspace("bad-owl", nil)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--grep", "("}, `--grep "(" is not a regular expression`},
		{[]string{"--head", "1", "--tail", "1"}, "--head and --tail ask for both ends"},
		{[]string{"-i"}, "--ignore-case widens --grep and --exclude"},
		{[]string{"--grep", "x", "--max-output", "1K"}, "--max-output bounds unfiltered output"},
		{[]string{"--tail", "4294967297"}, "--tail 4294967297: give a count from 0"},
	} {
		args := append(append([]string{"run", "-s", "bad-owl", "-r", "app"}, tc.args...), "--", "true")
		code, e := c.fails(args...)
		if code != exitError || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, tc.want) {
			t.Errorf("run %q: exit %d, %+v; want INVALID_ARGS saying %q", tc.args, code, e, tc.want)
		}
	}
}

// The output MCP tool takes the same filter: the run's by default,
// unfiltered, or its own, several greps and excludes included.
func TestMCPOutputTakesFilters(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.setenv("T3CODE_THREAD_ID", "thread-mcp-filter")
	m := c.mcp()
	defer m.stop()
	var current sessionBinding
	c.ok(&current, "session", "current")
	c.workspace(current.ID, nil)

	code, _, stderr := c.hotbed("run", "-s", current.ID, "-r", "app", "-d", "mcp filter test", "--grep", "FAIL", "--", "sh", "-c", "echo ok; echo FAIL a; echo warn b; echo FAIL c")
	if code != exitOK {
		t.Fatalf("run: exit %d (stderr %q)", code, stderr)
	}
	id := runID(t, stderr)
	var q pb.OutputQuery
	m.call(&q, "output", map[string]any{"id": id})
	if len(q.Lines) != 2 || q.Filter.GetGrep()[0] != "FAIL" {
		t.Errorf("output tool = %v, want the 2 lines the run's filter shows", &q)
	}
	m.call(&q, "output", map[string]any{"id": id, "unfiltered": true})
	if len(q.Lines) != 4 || q.Filter != nil {
		t.Errorf("output tool unfiltered = %v, want all 4 lines", &q)
	}
	// One pattern as a string, as grep took before it was repeatable.
	m.call(&q, "output", map[string]any{"id": id, "unfiltered": true, "grep": "warn"})
	if len(q.Lines) != 1 || q.Lines[0].Text != "warn b" {
		t.Errorf("output tool with grep as one string = %v, want warn b", &q)
	}
	m.call(&q, "output", map[string]any{"id": id, "grep": []any{"FAIL", "warn"}, "exclude": []any{"c$"}})
	if got := len(q.Lines); got != 2 || q.Lines[0].Text != "FAIL a" || q.Lines[1].Text != "warn b" {
		t.Errorf("output tool grep+exclude = %v, want FAIL a and warn b", &q)
	}
}

// stopRecorder is a worker client that records the commands it is asked to
// stop.
type stopRecorder struct {
	hotbedv1connect.WorkspaceServiceClient
	stopped []string
}

func (s *stopRecorder) StopCommand(_ context.Context, req *pb.StopCommandRequest) (*pb.Command, error) {
	s.stopped = append(s.stopped, req.Id)
	return &pb.Command{Id: req.Id}, nil
}

// A worker that answers a filtered run without its filter (one built before
// output filters, called directly as this machine's own worker is) would
// show all of the output as if filtered: the run fails, its command
// stopped.
func TestRunFailsWhenItsWorkerDropsTheFilter(t *testing.T) {
	t.Parallel()
	rec := &stopRecorder{}
	w := workerClients{calls: rec}
	req := &pb.RunCommandRequest{Filter: &pb.OutputFilter{Grep: []string{"FAIL"}}}
	var stderr strings.Builder
	err := keptFilter(t.Context(), w, req, &pb.Command{Id: "c-old"}, "laptop", &stderr)
	if api.CodeOf(err) != api.CodePlatformNotSupported || !strings.Contains(err.Error(), "worker laptop does not support output filters") {
		t.Fatalf("keptFilter = %v, want PLATFORM_NOT_SUPPORTED naming the worker", err)
	}
	if len(rec.stopped) != 1 || rec.stopped[0] != "c-old" {
		t.Errorf("stopped %q, want c-old", rec.stopped)
	}
	// It kept it, or there was none to keep: nothing to do.
	for _, tc := range []struct {
		req *pb.RunCommandRequest
		cmd *pb.Command
	}{
		{req, &pb.Command{Id: "c-new", Filter: req.Filter}},
		{&pb.RunCommandRequest{}, &pb.Command{Id: "c-plain"}},
	} {
		if err := keptFilter(t.Context(), w, tc.req, tc.cmd, "laptop", &stderr); err != nil {
			t.Errorf("keptFilter(%v) = %v", tc.cmd, err)
		}
	}
	if len(rec.stopped) != 1 {
		t.Errorf("stopped %q, want only c-old", rec.stopped)
	}
}

// What a run says is kept is what is kept: past its log's limit, not all.
func TestKeptNoteSaysWhatTheLogDropped(t *testing.T) {
	t.Parallel()
	if got := keptNote(&pb.OutputQuery{TotalLines: 40}); got != "all 40 lines are kept" {
		t.Errorf("whole log: %q", got)
	}
	got := keptNote(&pb.OutputQuery{TotalLines: 40, DroppedBytes: 3 << 20})
	if strings.HasPrefix(got, "all") || !strings.Contains(got, "dropped past its limit") {
		t.Errorf("compacted log: %q", got)
	}
}

// A filtered run on this machine's own worker, called past the controller,
// is refused before it runs unless the controller lists that worker as
// keeping output filters.
func TestKeepsOutputFiltersReadsTheWorkspacesNode(t *testing.T) {
	t.Parallel()
	nodes := []*pb.Node{
		{Id: "n-old", Hostname: "old", Resources: &pb.Resources{Capabilities: []string{"http-proxy"}}},
		{Id: "n-new", Hostname: "new", Resources: &pb.Resources{Capabilities: []string{"http-proxy", worker.CapOutputFilter}}},
	}
	for _, tc := range []struct {
		ws   *pb.Workspace
		want bool
	}{
		{&pb.Workspace{NodeId: "n-new", Node: "new"}, true},
		{&pb.Workspace{NodeId: "n-old", Node: "old"}, false},
		{&pb.Workspace{Node: "new"}, true},
		{&pb.Workspace{NodeId: "n-gone", Node: "gone"}, false},
	} {
		if got := workspaceSupports(nodes, tc.ws, worker.CapOutputFilter); got != tc.want {
			t.Errorf("workspaceSupports(%v, output-filter) = %v, want %v", tc.ws, got, tc.want)
		}
	}
}
