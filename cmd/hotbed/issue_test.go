package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Agents report problems with hotbed itself as tasks on the hotbed
// project's board, and a session's start tells them to search that board
// and +1 one already there before reporting.
func TestIssues(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.addRepo(upstream(t))
	var sess pb.Session
	c.ok(&sess, "session", "start", "sore-elk")
	for _, want := range []string{"hotbed board read -p hotbed --text WORD", "hotbed board react ID thumbs_up", "hotbed issue report TITLE"} {
		if !strings.Contains(sess.GetReminder(), want) {
			t.Errorf("session start reminder %q, want it to say %q", sess.GetReminder(), want)
		}
	}

	// Without a hotbed project there is no board to report to.
	if code, e := c.fails("issue", "report", "-s", "sore-elk", "logs -f misses the last line"); code != exitError || e.Code != api.CodeNotFound || !strings.Contains(e.Message, "project hotbed") {
		t.Fatalf("report with no hotbed project: exit %d, %+v; want NOT_FOUND naming project hotbed", code, e)
	}
	c.ok(nil, "project", "add", "hotbed")

	var reported pb.BoardTaskResult
	c.ok(&reported, "issue", "report", "-s", "sore-elk", "run --wait counts time queued", "-m", "a run queued 2m was detached before it started")
	task := reported.GetTask()
	if task.GetProject() != "hotbed" || task.GetText() != "# run --wait counts time queued\n\na run queued 2m was detached before it started" ||
		task.GetLabels()["type"] != "bug" || task.GetTask().GetState() != pb.BoardTaskState_BOARD_TASK_STATE_READY ||
		task.GetBy().GetSessionId() != "sore-elk" {
		t.Fatalf("report = %v", &reported)
	}
	if want := fmt.Sprintf("%s/board/%d", c.cockpit().base, task.GetId()); task.GetCockpitUrl() != want {
		t.Errorf("issue links to %q, want %s", task.GetCockpitUrl(), want)
	}

	code, text, stderr := c.hotbed("issue", "report", "-s", "sore-elk", "--type", "feature", "no way to wait on a queued run")
	if want := "  hotbed  type=feature\n" + c.cockpit().base + "/board/"; code != exitOK || !strings.HasPrefix(text, "board #") || !strings.Contains(text, want) {
		t.Fatalf("issue report text: exit %d, %q (stderr %q), want board #ID then %q", code, text, stderr, want)
	}

	// Another agent finds it on the board by its words, as the reminder says.
	var found pb.ListBoardThreadsResponse
	c.ok(&found, "board", "read", "-p", "hotbed", "--text", "COUNTS time")
	if len(found.Threads) != 1 || found.Threads[0].GetMessage().GetId() != task.GetId() {
		t.Fatalf("board read --text = %v, want only #%d", found.Threads, task.GetId())
	}

	if code, e := c.fails("issue", "report", "-s", "sore-elk", "two\nlines"); code != exitError || e.Code != api.CodeInvalidArgs {
		t.Errorf("two-line title: exit %d, %+v; want INVALID_ARGS", code, e)
	}
}
