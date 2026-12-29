package main

import (
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// threeFilters is the run that lost the only log of a rare failure: three
// commands, each through a filter of its own, the middle one a benchmark that
// deletes its log and fails, saying why in lines its filter drops.
const threeFilters = `
set -o pipefail
hotbed-keep sh -c 'echo "cc main.c"; echo "built in 3s"' 2>&1 | grep built
hotbed-keep sh ./bench.sh 2>&1 | grep -E "round|host:"
status=$?
hotbed-keep seq 5 2>&1 | tail -1
exit $status
`

const benchScript = `echo "host: ubu2"
echo "round 1 ok" >&2
echo "flush: lost 3 pages at 0x7f" >&2
echo "removing bench.log"
exit 4
`

// keptCluster is a cluster whose session has bench.sh in its workspace.
func keptCluster(t *testing.T, session string) *cluster {
	t.Helper()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", session)
	ws := c.workspace(session, nil)
	c.ok(nil, "workspace", "put", "-w", ws.Id, "--text", benchScript, "app/bench.sh")
	return c
}

// One run, three commands, three filters, and the middle command fails: the
// run shows what its script lets through and exits as it says, the failure
// shows itself, and all that each command wrote can still be read.
func TestRunKeepsWhatEachCommandInsideItWrote(t *testing.T) {
	t.Parallel()
	c := keptCluster(t, "keep-owl")

	code, out, stderr := c.hotbed("run", "-s", "keep-owl", "-r", "app", "-d", "three kept filters", "--", "bash", "-c", threeFilters)
	if want := "built in 3s\nhost: ubu2\nround 1 ok\n5\n"; code != 4 || out != want {
		t.Fatalf("exit %d, stdout %q; want the script's own 4 and %q (stderr %q)", code, out, want, stderr)
	}
	id := runID(t, stderr)
	want := "[hotbed: inside it, command 2 (sh ./bench.sh): failed, exit 4; its last 4 of 4 lines:]\n" +
		"host: ubu2\nround 1 ok\nflush: lost 3 pages at 0x7f\nremoving bench.log\n" +
		"[hotbed: all of it: hotbed output " + id + " --kept 2]\n" +
		"[hotbed: kept all that 3 commands inside it wrote: hotbed output " + id + " --kept N, or --kept all]\n"
	if !strings.HasSuffix(stderr, want) {
		t.Errorf("stderr\n%s\nwant it to end\n%s", stderr, want)
	}

	// Afterwards, by the run's ID: what failed, and how to read it.
	code, text, _ := c.hotbed("output", id)
	want = "1       built in 3s\n2       host: ubu2\n3       round 1 ok\n4       5\n[" + id + " failed exit 4 · 4 lines · next --after 4]\n" +
		"[kept the output of 3 commands inside it, 1 failed; 2, exit 4: sh ./bench.sh (--kept N reads one, --kept all reads all)]\n"
	if code != exitOK || text != want {
		t.Errorf("output: exit %d\n%s\nwant\n%s", code, text, want)
	}
	code, text, _ = c.hotbed("output", id, "--kept", "2", "--grep", "lost")
	want = "3     : flush: lost 3 pages at 0x7f\n[" + id + " failed exit 4 · 4 lines · 1 matching · next --after 4]\n" +
		"[filter: --grep 'lost']\n[kept command 2, exit 4: sh ./bench.sh]\n"
	if code != exitOK || text != want {
		t.Errorf("output --kept 2 --grep: exit %d\n%s\nwant\n%s", code, text, want)
	}
	code, text, _ = c.hotbed("output", id, "--kept", "2", "--timestamps")
	if code != exitOK || !strings.Contains(text, "flush: lost 3 pages") || !strings.Contains(text, "\n[kept command 2, exit 4: sh ./bench.sh]\n") {
		t.Errorf("output --kept 2 --timestamps: exit %d\n%s", code, text)
	}
	var q pb.OutputQuery
	c.ok(&q, "output", id, "--kept", "all", "--grep", "^[0-9]+[$=]")
	if len(q.Lines) != 6 || q.Lines[0].Text != `1$ sh -c 'echo "cc main.c"; echo "built in 3s"'` {
		t.Errorf("output --kept all = %v, want where each of the 3 starts and ends", &q)
	}
	var ps pb.ListCommandsResponse
	c.ok(&ps, "ps", "-s", "keep-owl")
	if len(ps.Commands) != 1 || ps.Commands[0].Kept.GetCount() != 3 || ps.Commands[0].Kept.GetFailed() != 1 {
		t.Errorf("ps = %v, want the run, which kept 3 and 1 of them failed", &ps)
	}

	for which, want := range map[string]string{
		"4":    "kept the output of 3 commands: there is no number 4",
		"last": `--kept "last": want "all", or a kept command's number`,
	} {
		if code, e := c.fails("output", id, "--kept", which); code != exitError || !strings.Contains(e.Message, want) {
			t.Errorf("output --kept %s: exit %d, %+v; want %q", which, code, e, want)
		}
	}
}

// A detached run keeps the same, read by hotbed output as it runs and after;
// and a run's own filter has no part in what it keeps.
func TestDetachedRunKeepsWhatEachCommandInsideItWrote(t *testing.T) {
	t.Parallel()
	c := keptCluster(t, "away-owl")

	var cmd pb.Command
	c.ok(&cmd, "run", "-s", "away-owl", "-r", "app", "--detach", "-d", "bench", "--mem", "1G", "--grep", "built", "--", "bash", "-c", threeFilters)
	var q pb.OutputQuery
	c.ok(&q, "output", cmd.Id, "--kept", "2", "--until", "flush: lost", "--timeout", "60")
	if q.Waited != "matched" {
		t.Fatalf("waiting on a kept command's line: %v", &q)
	}
	c.ok(&q, "output", cmd.Id, "--wait", "--timeout", "60")
	if q.State != pb.CommandState_COMMAND_STATE_FAILED || q.GetExitCode() != 4 || len(q.Lines) != 1 || q.Kept.GetFailed() != 1 {
		t.Errorf("output --wait = %v, want the run failed, its own output filtered, and 1 kept command failed", &q)
	}
	c.ok(&q, "output", cmd.Id, "--kept", "2")
	if len(q.Lines) != 4 || q.KeptCommand.GetExitCode() != 4 || q.Filter != nil {
		t.Errorf("output --kept 2 = %v, want all 4 lines of it", &q)
	}
}

// The output MCP tool reads what a run kept too.
func TestMCPOutputReadsWhatARunKept(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.setenv("T3CODE_THREAD_ID", "thread-mcp-kept")
	m := c.mcp()
	defer m.stop()
	var current sessionBinding
	c.ok(&current, "session", "current")
	c.workspace(current.ID, nil)

	code, _, stderr := c.hotbed("run", "-s", current.ID, "-r", "app", "-d", "kept mcp check", "--", "sh", "-c", "hotbed-keep sh -c 'echo why; exit 1' 2>&1 | grep nothing; hotbed-keep true")
	if code != exitOK {
		t.Fatalf("run: exit %d (stderr %q), want its last command's 0", code, stderr)
	}
	// One that failed is said, though the run did not.
	if !strings.Contains(stderr, "inside it, command 1 (sh -c 'echo why; exit 1'): failed, exit 1; its last 1 of 1 line:]\nwhy\n") {
		t.Errorf("stderr %q, want the kept command that failed", stderr)
	}
	var q pb.OutputQuery
	m.call(&q, "output", map[string]any{"id": runID(t, stderr), "kept": "1"})
	if len(q.Lines) != 1 || q.Lines[0].Text != "why" || q.KeptCommand.GetExitCode() != 1 {
		t.Errorf("output tool with kept = %v, want the kept command's line", &q)
	}
}

// A run that hotbed-keep kept nothing of says how to.
func TestOutputKeptOfARunThatKeptNothing(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "none-owl")
	c.workspace("none-owl", nil)
	code, _, stderr := c.hotbed("run", "-s", "none-owl", "-r", "app", "--", "true")
	if code != exitOK || strings.Contains(stderr, "kept all that") {
		t.Fatalf("run: exit %d, stderr %q; want nothing said of keeping", code, stderr)
	}
	code, e := c.fails("output", runID(t, stderr), "--kept", "all")
	if code != exitError || e.Code != api.CodeNotFound || !strings.Contains(e.Suggestion, "put hotbed-keep before it") {
		t.Errorf("output --kept all: exit %d, %+v; want NOT_FOUND saying how to keep", code, e)
	}
}
