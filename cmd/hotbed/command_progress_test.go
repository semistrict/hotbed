package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/worker"
)

// TestCommandProgressEndToEnd verifies that a running command receives a
// per-command HOTBED_PROGRESS_URL, can update status and percent complete via
// HTTP (without credentials), stays isolated from concurrent commands, and
// propagates live progress to hotbed ps, hotbed session status, hotbed output,
// the controller snapshot, and finished command history.
func TestCommandProgressEndToEnd(t *testing.T) {
	t.Parallel()
	workerClock := &clock{}
	c := newCluster(t, func(cfg *worker.EngineConfig) { cfg.Now = workerClock.Now })
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "keen-elk")
	c.workspace("keen-elk", nil)

	// Start a long-running command that prints its HOTBED_PROGRESS_URL and
	// waits for a signal file before exiting.
	cmdA := &pb.Command{}
	c.ok(cmdA, "run", "-s", "keen-elk", "-r", "app", "--detach", "-d", "build chrome", "--mem", "1G", "--",
		"sh", "-c", `echo "URL=$HOTBED_PROGRESS_URL"; while [ ! -f /tmp/stop-a ]; do sleep 0.05; done; echo done-a`)
	t.Cleanup(func() { c.hotbed("stop", "-s", "keen-elk", cmdA.Id) })

	// Start a second concurrent command in the same session to verify scoping.
	cmdB := &pb.Command{}
	c.ok(cmdB, "run", "-s", "keen-elk", "-r", "app", "--detach", "-d", "run tests", "--mem", "1G", "--",
		"sh", "-c", `echo "URL=$HOTBED_PROGRESS_URL"; while [ ! -f /tmp/stop-b ]; do sleep 0.05; done; echo done-b`)
	t.Cleanup(func() { c.hotbed("stop", "-s", "keen-elk", cmdB.Id) })

	extractURL := func(id string) string {
		t.Helper()
		var out pb.OutputQuery
		c.ok(&out, "output", id, "--until", "^URL=", "--timeout", "15")
		for _, l := range out.Lines {
			if strings.HasPrefix(l.Text, "URL=") {
				u := strings.TrimPrefix(l.Text, "URL=")
				if u != "" {
					return u
				}
			}
		}
		t.Fatalf("command %s did not print HOTBED_PROGRESS_URL; lines=%+v", id, out.Lines)
		return ""
	}

	urlA := extractURL(cmdA.Id)
	urlB := extractURL(cmdB.Id)
	if urlA == urlB {
		t.Fatalf("concurrent commands got identical HOTBED_PROGRESS_URL: %q", urlA)
	}

	post := func(rawURL, body string) int {
		t.Helper()
		resp, err := http.Post(rawURL, "application/x-www-form-urlencoded", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", rawURL, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := post(urlA, `{"status":"Linking chrome","percent":92}`); code != http.StatusOK {
		t.Fatalf("POST cmdA progress = %d, want 200", code)
	}
	if code := post(urlB+"?status=Shard+3%2F8&done=3&total=8", ""); code != http.StatusOK {
		t.Fatalf("POST cmdB progress = %d, want 200", code)
	}

	// 1. hotbed ps (JSON and plain text) shows scoped progress for each command.
	var psRes pb.ListCommandsResponse
	c.ok(&psRes, "ps", "-s", "keen-elk")
	byID := map[string]*pb.Command{}
	for _, cmd := range psRes.Commands {
		byID[cmd.Id] = cmd
	}
	if p := byID[cmdA.Id].GetProgress(); p == nil || p.Status != "Linking chrome" || p.Percent == nil || *p.Percent != 92 {
		t.Fatalf("ps cmdA progress = %+v, want Linking chrome 92%%", p)
	}
	if p := byID[cmdB.Id].GetProgress(); p == nil || p.Status != "Shard 3/8" || p.Percent == nil || *p.Percent != 37.5 {
		t.Fatalf("ps cmdB progress = %+v, want Shard 3/8 37.5%%", p)
	}

	code, psPlain, stderr := c.hotbed("ps", "-s", "keen-elk")
	if code != 0 || !strings.Contains(psPlain, "[92% · Linking chrome]") || !strings.Contains(psPlain, "[37.5% (3/8) · Shard 3/8]") {
		t.Fatalf("ps plain (exit %d, stderr %q):\n%s", code, stderr, psPlain)
	}

	// 2. hotbed session status (JSON and plain text) includes progress.
	var sessStatus sessionStatusResult
	c.ok(&sessStatus, "session", "status", "-s", "keen-elk")
	foundA := false
	for _, sc := range sessStatus.Commands {
		if sc.ID == cmdA.Id && sc.Progress != nil && sc.Progress.Status == "Linking chrome" && sc.Progress.Percent != nil && *sc.Progress.Percent == 92 {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("session status missing cmdA progress: %+v", sessStatus.Commands)
	}
	code, stPlain, stderr := c.hotbed("session", "status", "-s", "keen-elk")
	if code != 0 || !strings.Contains(stPlain, "Linking chrome") {
		t.Fatalf("session status plain (exit %d, stderr %q):\n%s", code, stderr, stPlain)
	}

	// 3. hotbed output footer (default and --timestamps) displays progress.
	code, outPlain, stderr := c.hotbed("output", cmdA.Id)
	if code != 0 || !strings.Contains(outPlain, fmt.Sprintf("[%s running · 92%% · Linking chrome ·", cmdA.Id)) {
		t.Fatalf("output plain (exit %d, stderr %q):\n%s", code, stderr, outPlain)
	}
	code, outTS, stderr := c.hotbed("output", cmdA.Id, "--timestamps")
	if code != 0 || !strings.Contains(outTS, fmt.Sprintf("[%s running · 92%% · Linking chrome ·", cmdA.Id)) {
		t.Fatalf("output --timestamps (exit %d, stderr %q):\n%s", code, stderr, outTS)
	}

	// 4. Controller snapshot receives live progress via PushEvents.
	c.eventually("controller snapshot to carry cmdA progress", func() bool {
		var snap pb.Snapshot
		c.ok(&snap, "snapshot")
		for _, cmd := range snap.Commands {
			if cmd.Id == cmdA.Id && cmd.Progress != nil && cmd.Progress.Status == "Linking chrome" && cmd.Progress.Percent != nil && *cmd.Progress.Percent == 92 {
				return true
			}
		}
		return false
	})

	// 5. Finish cmdA, verify further updates return 409 Conflict, and verify
	// FinishedCommand history preserves the last reported progress even after
	// the worker forgets the command.
	c.hotbed("stop", "-s", "keen-elk", cmdA.Id)
	c.eventually("cmdA in history with progress", func() bool {
		f, ok, err := c.store.Finished(t.Context(), cmdA.Id)
		return err == nil && ok && f.Progress != nil && f.Progress.Status == "Linking chrome" && f.Progress.Percent != nil && *f.Progress.Percent == 92
	})
	if code := post(urlA, `{"percent":99}`); code != http.StatusConflict {
		t.Fatalf("POST to ended command = %d, want 409 Conflict", code)
	}

	workerClock.advance(3 * time.Minute)
	c.eventually("worker to forget cmdA", func() bool {
		_, ok := c.engine().Command(cmdA.Id)
		return !ok
	})
	var histPS pb.ListCommandsResponse
	c.ok(&histPS, "ps", "-s", "keen-elk", "--ended")
	foundHist := false
	for _, cmd := range histPS.Commands {
		if cmd.Id == cmdA.Id && cmd.Progress != nil && cmd.Progress.Status == "Linking chrome" {
			foundHist = true
		}
	}
	if !foundHist {
		t.Fatalf("ps --ended missing preserved progress for %s: %+v", cmdA.Id, histPS.Commands)
	}
}
