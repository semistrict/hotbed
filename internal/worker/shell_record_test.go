package worker

import (
	"bytes"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// clientShell is a client's side of a shell it opened in a workspace.
type clientShell struct {
	conn *ssh.Client
	sess *ssh.Session
	in   io.WriteCloser
	id   string // the command it is recorded as
}

// openTestShell opens a shell running args (or the shell itself, with none)
// in workspace wsID, and waits until the engine has it.
func openTestShell(t *testing.T, eng *Engine, srv *ShellServer, wsID string, setup func(*ssh.Session), args ...string) *clientShell {
	t.Helper()
	signer, pub := genTestKey(t)
	resp, err := eng.OpenShell(t.Context(), &pb.OpenShellRequest{WorkspaceId: wsID, Repo: "app", Args: args, PublicKey: pub})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dialShellSSH(t, srv, resp, signer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	sess, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(sess)
	}
	in, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	before := commandIDs(eng)
	// The server answers once the shell has begun, and with it its record.
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	for _, id := range commandIDs(eng) {
		if !slices.Contains(before, id) {
			return &clientShell{conn: conn, sess: sess, in: in, id: id}
		}
	}
	t.Fatalf("the shell is none of the node's commands (%v)", commandIDs(eng))
	return nil
}

func commandIDs(e *Engine) []string {
	var ids []string
	for _, c := range e.Commands() {
		ids = append(ids, c.Id)
	}
	return ids
}

// endedCommand is the record of command id, once it has ended, and what the
// session's history is sent of it.
func endedCommand(t *testing.T, e *Engine, id string) (*pb.Command, *pb.FinishedCommand) {
	t.Helper()
	var ended *pb.Command
	eventuallyTrue(t, "the shell's command to end", func() bool {
		c, ok := e.Command(id)
		ended = c
		return ok && !api.Live(c.State)
	})
	events, err := e.Events(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var finished []*pb.FinishedCommand
	for _, ev := range events {
		if c := ev.GetCommand(); c != nil && c.Command.Id == id && c.Finished != nil {
			finished = append(finished, c.Finished)
		}
	}
	if len(finished) != 1 {
		t.Fatalf("history was sent %d ends of %s, want 1", len(finished), id)
	}
	return ended, finished[0]
}

// All a session runs in a shell is kept as what it runs with hotbed run is:
// its command line, when it started and ended, and its exit code. What it
// printed is its client's alone.
func TestShellIsRecordedAsACommandOfItsSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		args  []string
		pty   bool
		stdin string

		argv, input, printed string
		state                pb.CommandState
		exit                 int32
	}{
		{name: "a command", args: []string{"sh", "-c", "cat hello.txt; echo oops >&2; exit 3"},
			argv: "sh -c 'cat hello.txt; echo oops >&2; exit 3'", printed: "from-workspace\n", state: failed, exit: 3},
		{name: "a script piped into a shell", stdin: "cat hello.txt\necho done\n",
			argv: "/bin/bash", input: "cat hello.txt\necho done\n", printed: "from-workspace\ndone", state: succeeded},
		{name: "data piped into a command", args: []string{"wc", "-c"}, stdin: "secret",
			argv: "wc -c", printed: "6", state: succeeded},
		{name: "a terminal", pty: true, stdin: "stty -echo; echo in-$((40+2)); exit 0\n",
			argv: "/bin/bash", printed: "in-42", state: succeeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			eng, srv, wsID := startShellTestEngine(t, &now)
			var seen bytes.Buffer
			sh := openTestShell(t, eng, srv, wsID, func(s *ssh.Session) {
				s.Stdout = &seen
				if tc.pty {
					if err := s.RequestPty("xterm-256color", 33, 111, ssh.TerminalModes{}); err != nil {
						t.Fatal(err)
					}
				}
			}, tc.args...)
			if c, ok := eng.Command(sh.id); !ok || !c.Ssh || c.State != running && api.Live(c.State) || c.SessionId != "brave-otter" {
				t.Errorf("the open shell's command = %v, want one of session brave-otter, running", c)
			}
			if _, err := io.WriteString(sh.in, tc.stdin); err != nil && tc.stdin != "" {
				t.Fatal(err)
			}
			if !tc.pty {
				_ = sh.in.Close()
			}
			_ = sh.sess.Wait()

			c, fin := endedCommand(t, eng, sh.id)
			if c.State != tc.state || c.GetExitCode() != tc.exit || c.ExitCode == nil {
				t.Errorf("ended %v with exit %v, want %v with %d", c.State, c.ExitCode, tc.state, tc.exit)
			}
			if c.Argv != tc.argv || c.Input != tc.input || c.WorkspaceId != wsID || c.Repo != "app" || c.Tty != tc.pty {
				t.Errorf("recorded %v, want argv %q, input %q", c, tc.argv, tc.input)
			}
			if fin.Argv != tc.argv || fin.Input != tc.input || !fin.Ssh || fin.SessionId != "brave-otter" || fin.State != tc.state || fin.GetExitCode() != tc.exit {
				t.Errorf("history has %v, want argv %q, input %q", fin, tc.argv, tc.input)
			}
			if got := strings.ReplaceAll(seen.String(), "\r\n", "\n"); !strings.Contains(got, tc.printed) {
				t.Errorf("its client saw %q, want %q", got, tc.printed)
			}
			if _, err := eng.QueryOutput(t.Context(), &pb.QueryOutputRequest{Id: sh.id}); api.CodeOf(err) != api.CodeNotFound || !strings.Contains(err.Error(), "is not kept") {
				t.Errorf("reading its output = %v, want NOT_FOUND saying it is not kept", err)
			}
			if logs, err := os.ReadDir(eng.logsDir()); err == nil && len(logs) > 0 {
				t.Errorf("the worker kept %v of it", logs)
			}
		})
	}
}

// A long script is kept from its start, cut at a limit that says so, and runs
// whole.
func TestShellInputIsCutAtItsLimit(t *testing.T) {
	t.Parallel()
	now := time.Now()
	eng, srv, wsID := startShellTestEngine(t, &now)
	var seen bytes.Buffer
	sh := openTestShell(t, eng, srv, wsID, func(s *ssh.Session) { s.Stdout = &seen })
	script := "echo first\n" + strings.Repeat("# padding\n", 3*maxShellInput/10) + "echo last\n"
	if _, err := io.WriteString(sh.in, script); err != nil {
		t.Fatal(err)
	}
	_ = sh.in.Close()
	if err := sh.sess.Wait(); err != nil {
		t.Fatal(err)
	}
	c, _ := endedCommand(t, eng, sh.id)
	if want := script[:maxShellInput] + "\n… (more piped in, not kept)"; c.Input != want {
		t.Errorf("kept %d bytes of input ending %q, want %d", len(c.Input), c.Input[max(0, len(c.Input)-40):], len(want))
	}
	if got := seen.String(); got != "first\nlast\n" {
		t.Errorf("printed %q, want the whole script run", got)
	}
}

// A shell's record says when it started, when it ended and how long it ran.
func TestShellRecordsWhenItRan(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	eng, srv, wsID := startShellTestEngine(t, &now)
	sh := openTestShell(t, eng, srv, wsID, nil, "cat")
	started := now.UnixMilli()
	if c, ok := eng.Command(sh.id); !ok || c.State != running || c.GetStartedAt() != started || c.EndedAt != nil {
		t.Errorf("open shell = %v, want it running since %d", c, started)
	}
	now = now.Add(90 * time.Second)
	_ = sh.in.Close()
	if err := sh.sess.Wait(); err != nil {
		t.Fatal(err)
	}
	c, fin := endedCommand(t, eng, sh.id)
	if c.GetStartedAt() != started || c.GetEndedAt() != now.UnixMilli() {
		t.Errorf("ran from %d to %d, want %d to %d", c.GetStartedAt(), c.GetEndedAt(), started, now.UnixMilli())
	}
	if fin.EndedAt != now.UnixMilli() || fin.Seconds != 90 || fin.QueuedSeconds != 0 {
		t.Errorf("history has %v s to %d, want 90 s to %d", fin.Seconds, fin.EndedAt, now.UnixMilli())
	}
}

// However a shell is cut short, its command says how.
func TestShellCutShortSaysWhy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cut  func(t *testing.T, eng *Engine, srv *ShellServer, sh *clientShell, wsID string)
		want string
	}{
		{"its client leaves", func(t *testing.T, _ *Engine, _ *ShellServer, sh *clientShell, _ string) {
			_ = sh.conn.Close()
		}, "its client disconnected"},
		{"it is stopped", func(t *testing.T, eng *Engine, _ *ShellServer, sh *clientShell, _ string) {
			if _, err := eng.StopWith(t.Context(), sh.id, Intervention{Comment: "wrong database"}); err != nil {
				t.Fatal(err)
			}
		}, "wrong database"},
		{"its workspace is released", func(t *testing.T, eng *Engine, _ *ShellServer, _ *clientShell, wsID string) {
			if err := eng.ReleaseWorkspace(t.Context(), wsID); err != nil {
				t.Fatal(err)
			}
		}, "workspace released"},
		{"its worker stops", func(t *testing.T, _ *Engine, srv *ShellServer, _ *clientShell, _ string) {
			if err := srv.Close(); err != nil {
				t.Fatal(err)
			}
		}, shellWorkerGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			eng, srv, wsID := startShellTestEngine(t, &now)
			sh := openTestShell(t, eng, srv, wsID, nil, "sleep", "600")
			tc.cut(t, eng, srv, sh, wsID)
			c, fin := endedCommand(t, eng, sh.id)
			if c.State != cancelled || !strings.Contains(c.Reason, tc.want) || fin.Reason != c.Reason {
				t.Errorf("ended %v (%q; history %q), want cancelled: %q", c.State, c.Reason, fin.Reason, tc.want)
			}
		})
	}
}

// A worker that died with a shell open ends its command as it starts again:
// the connection went with it, and nothing else will say how it ended.
func TestShellOpenAsItsWorkerDiedIsEnded(t *testing.T) {
	t.Parallel()
	now := time.Now()
	eng, srv, wsID := startShellTestEngine(t, &now)
	sh := openTestShell(t, eng, srv, wsID, nil, "sleep", "600")

	again, err := NewEngine(t.Context(), eng.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { again.Close() })
	c, fin := endedCommand(t, again, sh.id)
	if c.State != cancelled || c.Reason != shellWorkerGone || fin.Reason != shellWorkerGone {
		t.Errorf("ended %v (%q; history %q), want cancelled: %q", c.State, c.Reason, fin.Reason, shellWorkerGone)
	}
}

// A shell runs with its client, so what is done to a detached run is refused
// of it, and leaves it running.
func TestShellRefusesWhatOnlyARunCanHave(t *testing.T) {
	t.Parallel()
	now := time.Now()
	eng, srv, wsID := startShellTestEngine(t, &now)
	sh := openTestShell(t, eng, srv, wsID, nil, "cat")
	for what, do := range map[string]func() error{
		"pause":   func() error { _, err := eng.Pause(t.Context(), sh.id, Intervention{}); return err },
		"detach":  func() error { _, err := eng.Detach(sh.id); return err },
		"input":   func() error { return eng.SendInput(t.Context(), sh.id, []byte("x")) },
		"inspect": func() error { _, err := eng.resolveLiveCommand(sh.id); return err },
	} {
		if err := do(); api.CodeOf(err) != api.CodeConflict || !strings.Contains(err.Error(), "is a shell") {
			t.Errorf("%s = %v, want CONFLICT saying it is a shell", what, err)
		}
	}
	_ = sh.in.Close()
	if err := sh.sess.Wait(); err != nil {
		t.Errorf("the shell ended %v, want untouched", err)
	}
	if c, _ := endedCommand(t, eng, sh.id); c.State != succeeded {
		t.Errorf("ended %v, want succeeded", c.State)
	}
}
