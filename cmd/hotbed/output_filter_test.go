package main

import (
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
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
	code, out, stderr := c.hotbed("run", "-s", "sift-owl", "-r", "app", "--grep", "FAIL", "--grep", "panicked, here", "--", "sh", "-c", script)
	if code != 2 {
		t.Fatalf("filtered run: exit %d, want the command's 2; stdout %q stderr %q", code, out, stderr)
	}
	id := runID(t, stderr)
	wantOut := "FAIL a\nthread x panicked, here\n" +
		"[hotbed: filter --grep 'FAIL' --grep 'panicked, here' · 2 of its 4 lines matched]\n" +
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

	code, out, stderr := c.hotbed("run", "-s", "miss-owl", "-r", "app", "--grep", "test result:", "--", "sh", "-c", "echo running 3 tests; echo PASS a; echo PASS b")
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

// hotbed run warns of a filter piped inside the command, and runs the
// command as written all the same.
func TestRunWarnsOfAFilterInsideTheCommand(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "pipe-owl")
	c.workspace("pipe-owl", nil)

	code, out, stderr := c.hotbed("run", "-s", "pipe-owl", "-r", "app", "--", "sh", "-c", "seq 1 5 2>&1 | grep 3 | head -1")
	if code != exitOK || out != "3\n" {
		t.Fatalf("exit %d, stdout %q (stderr %q), want the command run as written", code, out, stderr)
	}
	if !strings.Contains(stderr, "hotbed: warning: the command pipes its output through grep, head inside its script") ||
		!strings.Contains(stderr, "hotbed run --grep PATTERN") {
		t.Errorf("stderr %q, want a warning naming grep and head and the flags to use instead", stderr)
	}
	_, _, stderr = c.hotbed("run", "-s", "pipe-owl", "-r", "app", "--", "sh", "-c", "echo 'a | grep b'")
	if strings.Contains(stderr, "warning") {
		t.Errorf("a pipe inside quotes warned: %q", stderr)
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

	code, _, stderr := c.hotbed("run", "-s", current.ID, "-r", "app", "--grep", "FAIL", "--", "sh", "-c", "echo ok; echo FAIL a; echo warn b; echo FAIL c")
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
	m.call(&q, "output", map[string]any{"id": id, "grep": []any{"FAIL", "warn"}, "exclude": []any{"c$"}})
	if got := len(q.Lines); got != 2 || q.Lines[0].Text != "FAIL a" || q.Lines[1].Text != "warn b" {
		t.Errorf("output tool grep+exclude = %v, want FAIL a and warn b", &q)
	}
}
