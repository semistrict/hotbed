package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// TestNodeDrainUncordonAndWorkspaceMigrateCLI exercises `hotbed node drain`,
// `hotbed node uncordon`, `hotbed workspace migrate`, and `hotbed nodes`
// draining output through the CLI against the real Cloudflare DO controller.
func TestNodeDrainUncordonAndWorkspaceMigrateCLI(t *testing.T) {
	t.Parallel()
	c := newMixedArchFleet(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "migrate-cli"
	c.ok(nil, "session", "start", S)
	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	c.chdir(agent)

	// Drain an empty node -> cordoned cleanly, visible in `hotbed nodes`, and
	// excluded from placement until uncordoned.
	var drainRes pb.DrainNodeResponse
	c.ok(&drainRes, "node", "drain", "mini", "--reason", "kernel maintenance")
	if drainRes.Node != "mini" || !drainRes.Draining || drainRes.MigratedCount != 0 || drainRes.FailedCount != 0 {
		t.Fatalf("node drain empty mini = %+v", &drainRes)
	}
	if code, out, stderr := c.hotbed("nodes"); code != 0 || !strings.Contains(out, "mini") || !strings.Contains(out, "draining") {
		t.Fatalf("hotbed nodes while draining: exit %d, stdout %q, stderr %q", code, out, stderr)
	}

	// Placement explicitly asking for the drained node fails with draining reason.
	if _, e := c.fails("run", "-s", S, "--node", "mini", "--", "echo", "hi"); e == nil || !strings.Contains(e.Message, "draining") {
		t.Fatalf("run on drained node = %+v, want draining refusal", e)
	}

	// Uncordon clears draining and allows work on mini again.
	var uncNode pb.Node
	c.ok(&uncNode, "node", "uncordon", "mini")
	if uncNode.Draining {
		t.Fatalf("uncordon left draining=true: %+v", &uncNode)
	}
	if code, out, stderr := c.hotbed("nodes"); code != 0 || strings.Contains(out, "draining") {
		t.Fatalf("hotbed nodes after uncordon: exit %d, stdout %q, stderr %q", code, out, stderr)
	}

	// Run a command on mini to create a workspace, then invoke `hotbed workspace migrate`.
	// Fake-store workers do not advertise live-migrate, so the controller fails
	// hard with PlatformNotSupported (verifying CLI -> MigrateWorkspace RPC wiring
	// and no silent fallback).
	node, _ := c.ranOn(S, "hello\n", "--arch", "amd64", "--", "echo", "hello")
	if node != "mini" {
		t.Fatalf("ran on %s, want mini", node)
	}
	var wss pb.ListWorkspacesResponse
	c.ok(&wss, "workspace", "ls", "-s", S)
	if len(wss.Workspaces) == 0 {
		t.Fatal("expected at least 1 workspace for session")
	}
	wsID := wss.Workspaces[0].Id
	if _, e := c.fails("workspace", "migrate", wsID); e == nil || (e.Code != api.CodePlatformNotSupported && e.Code != api.CodeConflict) {
		t.Fatalf("workspace migrate on non-VM worker = %+v, want PLATFORM_NOT_SUPPORTED or CONFLICT", e)
	}

	// Start a long-running detached command on mini, then cancel all work on
	// mini via `hotbed node stop-work mini --cordon`.
	var started pb.Command
	c.ok(&started, "run", "-s", S, "-d", "long sleep", "--detach", "--mem", "256M", "--arch", "amd64", "--", "sleep", "60")
	var stopRes pb.StopNodeWorkResponse
	c.ok(&stopRes, "node", "stop-work", "mini", "--comment", "desktop busy", "--cordon")
	if stopRes.Node != "mini" || stopRes.StoppedCount < 1 || stopRes.FailedCount != 0 || !stopRes.Draining {
		t.Fatalf("node stop-work mini = %+v, want stoppedCount>=1 failedCount=0 draining=true", &stopRes)
	}
	var uncAfterStop pb.Node
	c.ok(&uncAfterStop, "node", "uncordon", "mini")
	if uncAfterStop.Draining {
		t.Fatalf("uncordon after stop-work left draining=true: %+v", &uncAfterStop)
	}
}
