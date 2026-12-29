package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// signalNotifyWriter notifies ch the first time want appears in written output.
type signalNotifyWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	want string
	done chan struct{}
	once sync.Once
}

func (w *signalNotifyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if strings.Contains(w.buf.String(), w.want) {
		w.once.Do(func() { close(w.done) })
	}
	return n, err
}

func TestRunClientTerminationLeavesJobRunningUnlessInteractiveCtrlC(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		sig         os.Signal
		interactive bool
		waitFlag    string
		wantCode    int
		wantStopped bool
	}{
		{
			name:        "SIGTERM non-TTY leaves job running",
			sig:         syscall.SIGTERM,
			interactive: false,
			waitFlag:    "0",
			wantCode:    128 + int(syscall.SIGTERM),
			wantStopped: false,
		},
		{
			name:        "SIGTERM interactive TTY leaves job running",
			sig:         syscall.SIGTERM,
			interactive: true,
			waitFlag:    "10m",
			wantCode:    128 + int(syscall.SIGTERM),
			wantStopped: false,
		},
		{
			name:        "SIGHUP leaves job running",
			sig:         syscall.SIGHUP,
			interactive: true,
			waitFlag:    "0",
			wantCode:    128 + int(syscall.SIGHUP),
			wantStopped: false,
		},
		{
			name:        "SIGINT non-TTY leaves job running",
			sig:         os.Interrupt,
			interactive: false,
			waitFlag:    "0",
			wantCode:    exitInterrupted,
			wantStopped: false,
		},
		{
			name:        "SIGINT interactive TTY stops job with session and reason",
			sig:         os.Interrupt,
			interactive: true,
			waitFlag:    "10m",
			wantCode:    exitInterrupted,
			wantStopped: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.addRepo(upstream(t))
			session := "sig-fox"
			c.ok(nil, "session", "start", session)
			c.workspace(session, nil)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			out := &signalNotifyWriter{want: "ready\n", done: make(chan struct{})}
			var stderr bytes.Buffer
			d := c.cli
			d.stdin = strings.NewReader("")
			d.stdout = out
			d.stderr = &stderr
			d.isTTY = func(io.Reader) bool { return tc.interactive }

			codeCh := make(chan int, 1)
			go func() {
				codeCh <- run(ctx, []string{
					"run", "-s", session, "-r", "app", "-d", "signal test",
					"--wait", tc.waitFlag, "--soft-limit", "0",
					"--", "sh", "-c", "echo ready; while [ ! -e finish ]; do sleep 0.05; done; echo finished; exit 7",
				}, d)
			}()

			select {
			case <-out.done:
			case code := <-codeCh:
				t.Fatalf("run exited before command became ready: exit %d, stderr %q", code, stderr.String())
			case <-time.After(30 * time.Second):
				t.Fatal("timed out waiting for command to print ready")
			}

			cancel(&signalCancelError{sig: tc.sig})

			var code int
			select {
			case code = <-codeCh:
			case <-time.After(15 * time.Second):
				t.Fatal("timed out waiting for run to exit after signal")
			}

			errText := stderr.String()
			m := runningID.FindStringSubmatch(errText)
			if m == nil {
				t.Fatalf("no command ID in stderr %q", errText)
			}
			id := m[1]

			if code != tc.wantCode {
				t.Errorf("exit code = %d, want %d (stderr=%q)", code, tc.wantCode, errText)
			}

			if tc.wantStopped {
				cmd := c.commandOf(session, id)
				if cmd.State != pb.CommandState_COMMAND_STATE_CANCELLED {
					t.Fatalf("after interactive Ctrl-C, state = %v, want CANCELLED", cmd.State)
				}
				if !strings.Contains(cmd.Reason, "interrupted by Ctrl-C") {
					t.Errorf("reason = %q, want it to mention %q", cmd.Reason, "interrupted by Ctrl-C")
				}
				if len(cmd.Interventions) == 0 {
					t.Fatalf("expected stop intervention on %s", id)
				}
				last := cmd.Interventions[len(cmd.Interventions)-1]
				if last.Kind != pb.InterventionKind_INTERVENTION_KIND_STOP || last.GetBy().GetSession() != session || last.Comment != "interrupted by Ctrl-C" {
					t.Errorf("intervention = %+v, want STOP by session %q with comment %q", last, session, "interrupted by Ctrl-C")
				}
				return
			}

			// Remote job must still be running and detached, with clear re-attach guidance.
			for _, want := range []string{
				"leaving " + id + " running on the node",
				"hotbed logs -f -s " + session + " " + id,
				"hotbed stop -s " + session + " " + id,
			} {
				if !strings.Contains(errText, want) {
					t.Errorf("stderr missing %q:\n%s", want, errText)
				}
			}
			got, ok := c.engine().Command(id)
			if !ok {
				t.Fatalf("command %s disappeared from worker", id)
			}
			if got.State != pb.CommandState_COMMAND_STATE_RUNNING || got.Attached {
				t.Fatalf("after %s, command = state %v attached %v (%q), want RUNNING and detached", tc.sig, got.State, got.Attached, got.Reason)
			}

			// Unblock the remote job and verify re-attaching with `logs -f` gets its exit code.
			c.ok(nil, "run", "-s", session, "-r", "app", "--detach", "-d", "unblock", "--mem", "1G", "--", "touch", "finish")
			reCode, reOut, reErr := c.hotbed("logs", "-f", "-s", session, id)
			if reCode != 7 || !strings.Contains(reOut, "finished\n") {
				t.Fatalf("re-attach logs -f: exit %d, stdout %q, stderr %q; want exit 7 and finished", reCode, reOut, reErr)
			}
		})
	}
}
