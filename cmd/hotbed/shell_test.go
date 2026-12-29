package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/sysinfo"
)

func TestShellCommandEndToEnd(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	// The base's freshen lasts until the shell watches its workspace, so the
	// watch finds it preparing, however slow the shell is to get there.
	freshen := filepath.Join(t.TempDir(), "freshen")
	c.ok(nil, "step", "set", "-p", "app", "hold", "--", `while [ ! -e '`+freshen+`' ]; do sleep 0.05; done`)
	var once sync.Once
	hook := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/WatchWorkspace") {
				once.Do(func() { write(t, freshen, "") })
			}
			next.ServeHTTP(w, r)
		})
	}
	c.nodes[0].tunnelHook.Store(&hook)
	var sess pb.Session
	c.ok(&sess, "session", "start")

	// 1. Run an interactive shell script over stdin (piped) in repo app.
	// Since app is the project's only repo, hotbed shell starts in /work/app
	// even without -r, and streams the Hotbed-Progress URL while freshening.
	code, out, stderr := c.hotbedIn("echo hi-from-shell\npwd\nexit 0\n", "shell", "-s", sess.Id)
	if code != 0 {
		t.Fatalf("hotbed shell exited %d (out=%q stderr=%q)", code, out, stderr)
	}
	if !strings.Contains(out, "hi-from-shell") {
		t.Errorf("shell stdout = %q, want hi-from-shell", out)
	}
	if !strings.Contains(stderr, "hotbed: watch progress at http://") || !strings.Contains(stderr, "/commands/f-app-g1-") {
		t.Errorf("shell stderr = %q, want Hotbed-Progress URL for base freshen command", stderr)
	}
	if !strings.Contains(stderr, "hotbed: shell in ") || !strings.Contains(stderr, "(/work/app)") {
		t.Errorf("shell stderr = %q, want banner in /work/app", stderr)
	}

	// 2. Run a command after -- with --env and verify exit code propagation.
	code, out, stderr = c.hotbed("shell", "-s", sess.Id, "-r", "app", "--env", "GREETING=ahoy", "--", "sh", "-c", "echo $GREETING; exit 7")
	if code != 7 {
		t.Fatalf("hotbed shell -- exit 7 returned %d (out=%q stderr=%q)", code, out, stderr)
	}
	if strings.TrimSpace(out) != "ahoy" {
		t.Errorf("stdout = %q, want ahoy", out)
	}

	// 2b. -w targets a specific workspace by ID.
	var ws pb.Workspace
	c.ok(&ws, "workspace", "show", "-s", sess.Id)
	code, out, stderr = c.hotbed("shell", "-s", sess.Id, "-w", ws.Id, "--", "echo", "by-id")
	if code != 0 || strings.TrimSpace(out) != "by-id" {
		t.Fatalf("hotbed shell -w %s: code=%d out=%q stderr=%q", ws.Id, code, out, stderr)
	}

	// 3. Default does NOT overwrite remote workspace from local checkout; --sync does.
	work := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(work), "clone", "--quiet", origin, work)
	if err := os.WriteFile(filepath.Join(work, "local-edit.txt"), []byte("synced-for-shell\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.chdir(work)
	code, out, stderr = c.hotbed("shell", "-s", sess.Id, "--", "sh", "-c", "test ! -e local-edit.txt && echo untouched")
	if code != 0 || strings.TrimSpace(out) != "untouched" {
		t.Fatalf("hotbed shell without --sync: code=%d out=%q stderr=%q", code, out, stderr)
	}
	code, out, stderr = c.hotbed("shell", "-s", sess.Id, "--sync", "--", "cat", "local-edit.txt")
	if code != 0 || strings.TrimSpace(out) != "synced-for-shell" {
		t.Fatalf("hotbed shell --sync: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// Each of these is in the session's history, when it ran and how it ended.
	type ran struct {
		argv, input string
		state       pb.CommandState
		exit        int32
	}
	var got []ran
	c.eventually("the session's history to have its shells", func() bool {
		var ps pb.ListCommandsResponse
		c.ok(&ps, "ps", "-e", "-s", sess.Id)
		got = nil
		for _, cmd := range ps.Commands {
			if !cmd.Ssh || cmd.EndedAt == nil {
				continue
			}
			if cmd.GetStartedAt() == 0 || cmd.GetEndedAt() < cmd.GetStartedAt() {
				t.Errorf("%s ran from %d to %d", cmd.Id, cmd.GetStartedAt(), cmd.GetEndedAt())
			}
			got = append(got, ran{cmd.Argv, cmd.Input, cmd.State, cmd.GetExitCode()})
		}
		return len(got) == 5
	})
	for _, want := range []ran{
		{"/bin/bash", "echo hi-from-shell\npwd\nexit 0\n", pb.CommandState_COMMAND_STATE_SUCCEEDED, 0},
		{"sh -c 'echo $GREETING; exit 7'", "", pb.CommandState_COMMAND_STATE_FAILED, 7},
		{"echo by-id", "", pb.CommandState_COMMAND_STATE_SUCCEEDED, 0},
		{"sh -c 'test ! -e local-edit.txt && echo untouched'", "", pb.CommandState_COMMAND_STATE_SUCCEEDED, 0},
		{"cat local-edit.txt", "", pb.CommandState_COMMAND_STATE_SUCCEEDED, 0},
	} {
		if !slices.Contains(got, want) {
			t.Errorf("the session's commands are %+v, want %+v among them", got, want)
		}
	}

	// 4. Shelling into a session from an unrelated git checkout does not fail.
	other := filepath.Join(t.TempDir(), "unrelated")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, other, "init", "--quiet")
	gitIn(t, other, "remote", "add", "origin", "https://github.com/example/unrelated-repo.git")
	c.chdir(other)
	code, out, stderr = c.hotbed("shell", "-s", sess.Id, "--", "cat", "local-edit.txt")
	if code != 0 || strings.TrimSpace(out) != "synced-for-shell" {
		t.Fatalf("hotbed shell from unrelated repo: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// 5. Invalid --env fails before reaching the server.
	code, apiErr := c.fails("shell", "-s", sess.Id, "--env", "BROKEN")
	if code != exitError || apiErr.Code != api.CodeInvalidArgs {
		t.Errorf("bad --env: code=%d err=%+v, want INVALID_ARGS", code, apiErr)
	}
}

func TestShellPrefersExistingWorkspaceOverBusyPlacement(t *testing.T) {
	t.Parallel()
	c := newFleet(t, 2) // asahimbp and mini
	origin := upstream(t)
	c.addRepo(origin)
	var sess pb.Session
	c.ok(&sess, "session", "start")

	// Start a workspace on asahimbp.
	code, _, stderr := c.hotbed("run", "-s", sess.Id, "-r", "app", "--arch", "arm64", "-d", "write marker", "--", "sh", "-c", "echo on-asahi > /work/app/marker.txt")
	if code != 0 {
		t.Fatalf("seed run on asahimbp failed: %d %q", code, stderr)
	}

	// Make asahimbp look heavily loaded so normal load-based placement would
	// migrate a new workspace to idle mini.
	c.nodes[0].system.SetCPU(sysinfo.CPUShare{Busy: 0.99})
	c.nodes[0].system.SetCPUPressure(80)
	c.nodes[0].eng().Sample()
	c.heartbeat()

	// hotbed shell without --node must stay on asahimbp's existing workspace
	// instead of creating a cold workspace on mini.
	code, out, stderr := c.hotbed("shell", "-s", sess.Id, "--", "cat", "marker.txt")
	if code != 0 || strings.TrimSpace(out) != "on-asahi" {
		t.Fatalf("hotbed shell migrated away from existing workspace: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if !strings.Contains(stderr, "on asahimbp") {
		t.Errorf("stderr = %q, want on asahimbp", stderr)
	}

	var list pb.ListWorkspacesResponse
	c.ok(&list, "workspace", "ls", "-s", sess.Id)
	if len(list.Workspaces) != 1 || list.Workspaces[0].Node != "asahimbp" {
		t.Errorf("workspaces = %v, want only existing workspace on asahimbp", list.Workspaces)
	}

	// Explicit --node mini creates a workspace on mini and warns that --node is discouraged.
	code, out, stderr = c.hotbed("shell", "-s", sess.Id, "--node", "mini", "--", "echo", "on-mini")
	if code != 0 || strings.TrimSpace(out) != "on-mini" {
		t.Fatalf("hotbed shell --node mini: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if !strings.Contains(stderr, "on mini") || !strings.Contains(stderr, "discouraged") {
		t.Errorf("shell --node mini stderr = %q, want on mini and discouragement warning", stderr)
	}
}

func TestWaitReadyPrintsProgressHeaderAndStepsOnRun(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addProject(origin)
	// A slow two-step freshen so WatchWorkspace observes step transitions.
	c.ok(nil, "step", "set", "-p", "app", "step-one", "--every-pull", "--", "sleep 1.2")
	c.ok(nil, "step", "set", "-p", "app", "step-two", "--every-pull", "--", "sleep 1.2")
	var sess pb.Session
	c.ok(&sess, "session", "start")

	code, out, stderr := c.hotbed("run", "-s", sess.Id, "-r", "app", "--", "echo", "done")
	if code != 0 || strings.TrimSpace(out) != "done" {
		t.Fatalf("run failed: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if !strings.Contains(stderr, "hotbed: watch progress at http://") || !strings.Contains(stderr, "/commands/f-app-g1-") {
		t.Errorf("run stderr missing progress URL:\n%s", stderr)
	}
	if !strings.Contains(stderr, "on asahimbp") {
		t.Errorf("run stderr missing node name:\n%s", stderr)
	}
	if !strings.Contains(stderr, "step 1/2 step-one") && !strings.Contains(stderr, "step 2/2 step-two") {
		t.Errorf("run stderr missing live freshen step progress:\n%s", stderr)
	}
}

// --runtime names where the shell runs, so it never reuses the session's
// existing workspace, which was made without that runtime: it asks for one
// of that runtime, as --arch does. The test cluster's workers have no
// "vm" runtime, so the request fails where the reuse would have succeeded.
func TestShellRuntimeDoesNotReuseExistingWorkspace(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	var sess pb.Session
	c.ok(&sess, "session", "start")
	if code, _, stderr := c.hotbed("run", "-s", sess.Id, "-r", "app", "--", "true"); code != 0 {
		t.Fatalf("seed run failed: %d %q", code, stderr)
	}

	code, out, stderr := c.hotbed("shell", "-s", sess.Id, "-r", "app", "--runtime", "vm", "--", "echo", "reused")
	if code == 0 || strings.Contains(out, "reused") {
		t.Fatalf("shell --runtime vm reused the existing workspace: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	if !strings.Contains(stderr, "vm") {
		t.Errorf("shell --runtime vm: stderr %q does not say what is wrong with the runtime", stderr)
	}
}

func TestLocalPipeReportsRemoteDisconnect(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	runCase := func(t *testing.T, status websocket.StatusCode, reason string) (bool, error) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			_ = ws.Write(r.Context(), websocket.MessageText, []byte(`{"type":"opened"}`))
			_ = ws.Close(status, reason)
		}))
		defer srv.Close()

		var stderr bytes.Buffer
		d := deps{
			here:   here{getenv: func(string) string { return "" }, getwd: os.Getwd},
			stream: srv.Client(),
			stderr: &stderr,
		}
		cc := controllerClient{Controller: srv.URL}
		p, err := cc.localPipe(ctx, d, "ws-1", "ssh", 0)
		if err != nil {
			t.Fatalf("localPipe: %v", err)
		}
		conn, err := net.Dial("tcp", p.addr)
		if err != nil {
			t.Fatalf("dial localPipe: %v", err)
		}
		_, _ = io.ReadAll(conn)
		_ = conn.Close()
		return p.remoteInterrupt()
	}

	// Abnormal 1011 / rollout tunnel close reports remoteInterrupt=true with reason.
	dropped, err := runCase(t, websocket.StatusInternalError, "worker tunnel closed")
	if !dropped || err == nil || !strings.Contains(err.Error(), "worker tunnel closed") {
		t.Fatalf("abnormal pipe close = (dropped=%v, err=%v), want dropped=true with reason", dropped, err)
	}

	// Clean 1000 close does NOT report an abnormal remote interrupt.
	dropped, err = runCase(t, websocket.StatusNormalClosure, "")
	if dropped {
		t.Fatalf("clean pipe close = (dropped=%v, err=%v), want dropped=false", dropped, err)
	}
}
