package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Raising a session's priority takes the user's approval, and puts its
// commands ahead on a full node, one queued already before it was raised too,
// whatever priority others gave their own.
func TestSessionPriority(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	for _, s := range []string{"early-owl", "late-elk"} {
		c.ok(nil, "session", "start", s)
		c.workspace(s, nil)
	}
	n := c.nodes[0]
	n.system.SetCPUPressure(75)
	n.engine.Sample()

	var early, late pb.Command
	c.ok(&early, "run", "-s", "early-owl", "-r", "app", "--detach", "-d", "test job", "--mem", "1G", "--priority", "urgent", "--", "true")
	c.ok(&late, "run", "-s", "late-elk", "-r", "app", "--detach", "-d", "test job", "--mem", "1G", "--", "true")
	waits := func(session, id, reason string) {
		t.Helper()
		c.eventually(fmt.Sprintf("%s's command to wait: %s", session, reason), func() bool {
			return strings.HasPrefix(c.commandOf(session, id).Reason, reason)
		})
	}
	waits("early-owl", early.Id, "waiting: CPU pressure 75%")
	waits("late-elk", late.Id, "waiting: CPU pressure 75%")

	if code, e := c.fails("session", "priority", "high", "-s", "late-elk"); code != exitError || e.Code != api.CodeInvalidArgs ||
		!strings.Contains(e.Message, "takes the user's approval") || !strings.Contains(e.Suggestion, "ask the user") {
		t.Errorf("raising it unapproved: exit %d, %v; want a refusal that says to ask the user", code, e)
	}
	if code, e := c.fails("session", "priority", "101", "-s", "late-elk", "--approved", "yes"); code != exitError || e.Code != api.CodeInvalidArgs {
		t.Errorf("priority 101: exit %d, %v; want %s", code, e, api.CodeInvalidArgs)
	}
	waits("early-owl", early.Id, "waiting: CPU pressure 75%")

	var sess pb.Session
	c.ok(&sess, "session", "priority", "high", "-s", "late-elk", "--approved", "yes, bump it")
	if sess.Priority != 10 || sess.PriorityApproval != "yes, bump it" {
		t.Errorf("raised: priority %d approved by %q, want 10 by the user's words", sess.Priority, sess.PriorityApproval)
	}
	var status sessionStatusResult
	c.ok(&status, "session", "status", "-s", "late-elk")
	if status.Priority != 10 || status.PriorityApproval != "yes, bump it" {
		t.Errorf("session status: priority %d approved by %q", status.Priority, status.PriorityApproval)
	}
	waits("early-owl", early.Id, "waiting behind "+late.Id+", which waits for room: its session late-elk has a higher priority")
	waits("late-elk", late.Id, "waiting: CPU pressure 75%")

	// Giving it up takes no one's word.
	c.ok(&sess, "session", "priority", "normal", "-s", "late-elk")
	waits("early-owl", early.Id, "waiting: CPU pressure 75%")
}
