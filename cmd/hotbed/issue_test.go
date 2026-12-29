package main

import (
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// The hotbed board is closed to new issues: session start tells agents to add
// tasks to the Hotbed Fixer workstream in Dockyard 7 instead, and issue report
// plus new-thread/task/schedule writes on project hotbed fail with
// PLATFORM_NOT_SUPPORTED pointing there.
func TestIssues(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.addRepo(upstream(t))
	var sess pb.Session
	c.ok(&sess, "session", "start", "sore-elk")
	for _, want := range []string{"hotbed board is closed to new issues", "Hotbed Fixer workstream", "hotbed board read -p hotbed --text WORD"} {
		if !strings.Contains(sess.GetReminder(), want) {
			t.Errorf("session start reminder %q, want it to say %q", sess.GetReminder(), want)
		}
	}

	c.ok(nil, "project", "add", "hotbed")
	c.ok(nil, "project", "add", "demo")

	assertClosed := func(args ...string) {
		t.Helper()
		code, e := c.fails(args...)
		if code != exitError || e.Code != api.CodePlatformNotSupported {
			t.Fatalf("hotbed %s: exit %d, %+v; want PLATFORM_NOT_SUPPORTED", strings.Join(args, " "), code, e)
		}
		if !strings.Contains(e.Message, "closed to new issues") || !strings.Contains(e.Message, "Hotbed Fixer workstream") {
			t.Errorf("hotbed %s message = %q, want closed-to-new-issues + Hotbed Fixer workstream", strings.Join(args, " "), e.Message)
		}
		if !strings.Contains(e.Suggestion, "Hotbed Fixer workstream") {
			t.Errorf("hotbed %s suggestion = %q, want Hotbed Fixer workstream", strings.Join(args, " "), e.Suggestion)
		}
	}

	assertClosed("issue", "report", "-s", "sore-elk", "run --wait counts time queued", "-m", "details")
	assertClosed("board", "post", "-p", "hotbed", "new thread on hotbed")
	assertClosed("board", "task", "create", "-p", "hotbed", "new task on hotbed")
	assertClosed("board", "schedule", "add", "-p", "hotbed", "--in", "60s", "scheduled thread on hotbed")

	// Other project boards remain open for new posts and tasks.
	var demoPost pb.BoardMessageResult
	c.ok(&demoPost, "board", "post", "-p", "demo", "still open on demo")
	if demoPost.GetMessage().GetProject() != "demo" {
		t.Fatalf("demo post = %v", &demoPost)
	}
	var demoTask pb.BoardTaskResult
	c.ok(&demoTask, "board", "task", "create", "-p", "demo", "task on demo")
	if demoTask.GetTask().GetProject() != "demo" {
		t.Fatalf("demo task = %v", &demoTask)
	}
}
