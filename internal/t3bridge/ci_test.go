package t3bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/coder/websocket"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

func failedCIJob(id string) *pb.CIFailureBridgeNotice {
	return &pb.CIFailureBridgeNotice{
		CandidateThreadIds: []string{"owner", "unrelated", "archived", "settled", "remote"},
		GithubHost:         "github.com", GithubRepo: "acme/tools", GithubPrNumber: 42, Sha: "1234567890abcdef",
		RunId: "run", WorkflowName: "build", JobId: "run/" + id, JobName: id, Attempt: 1,
	}
}

func TestCIFailureWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		pr := PullRequest{Host: "GitHub.com", Repository: "ACME/Tools", Number: 42, State: "open"}
		t3.setState("owner", ThreadState{Exists: true, Status: "running", PullRequests: []PullRequest{{Number: 100}, pr}})
		t3.setState("unrelated", ThreadState{Exists: true, PullRequests: []PullRequest{
			{Host: "other.example", Repository: pr.Repository, Number: 42},
			{Host: pr.Host, Repository: "other/tools", Number: 42},
			{Host: pr.Host, Repository: pr.Repository, Number: 41},
			{Host: pr.Host, Repository: pr.Repository, Number: 42, State: "closed"},
		}})
		t3.setState("archived", ThreadState{Exists: true, Archived: true, PullRequests: []PullRequest{pr}})
		t3.setState("settled", ThreadState{Exists: true, Settled: true, PullRequests: []PullRequest{pr}})
		cfg := Config{T3: t3, ControllerURL: "https://hotbed.test", State: &StateStore{Path: filepath.Join(t.TempDir(), "state")}, TokenFunc: func(context.Context) (string, error) { return "", errors.New("details unavailable") }}
		b, ctx, stop := startTestBridge(t, cfg)
		b.Enqueue(ctx, Event{Kind: EventSnapshot})
		start := time.Now()
		for i := range 100 {
			ev := Event{Kind: EventCIFailure, CIFailure: failedCIJob(fmt.Sprintf("test-%d", i))}
			b.Enqueue(ctx, ev)
			b.Enqueue(ctx, ev)
			time.Sleep(295 * time.Millisecond)
		}
		synctest.Wait()
		if len(t3.sentList()) != 0 {
			t.Fatal("sent before the window closed")
		}
		b.Enqueue(ctx, Event{Kind: EventDisconnected})
		b.Enqueue(ctx, Event{Kind: EventSnapshot})
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		got := t3.sentList()
		if len(got) != 1 || got[0].ThreadID != "owner" || got[0].At.Sub(start) != 30*time.Second {
			t.Fatalf("want one steer at 30s, got %v", got)
		}
		if len(got[0].Message) > ciMaxBytes || strings.Count(got[0].Message, "https://hotbed.test/ci/run?tab=logs&job=run%2Ftest-") != 100 {
			t.Fatalf("missing job links or over budget: %s", got[0].Message)
		}
		stop()
		b, ctx, _ = startTestBridge(t, cfg)
		b.Enqueue(ctx, Event{Kind: EventSnapshot})
		b.Enqueue(ctx, Event{Kind: EventCIFailure, CIFailure: failedCIJob("test-0")})
		for i := range 31 {
			f := failedCIJob(fmt.Sprintf("test-%d", i))
			f.Attempt = 2
			b.Enqueue(ctx, Event{Kind: EventCIFailure, CIFailure: f})
			time.Sleep(time.Second)
		}
		synctest.Wait()
		got = t3.sentList()
		if len(got) != 2 || got[1].At.Sub(got[0].At) != 30*time.Second || strings.Contains(got[1].Message, "attempt 1") || !strings.Contains(got[1].Message, "attempt 2") {
			t.Fatalf("continuous failures, retry or replay mishandled: %v", got)
		}
	})
}

func TestUnlinkedPRDoesNotShortenFailureWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("owner", ThreadState{Exists: true, PullRequests: []PullRequest{{URL: "https://github.com/acme/tools/pull/42"}}})
		b, ctx, _ := startTestBridge(t, Config{T3: t3, TokenFunc: func(context.Context) (string, error) { return "", errors.New("no log") }})
		unrelated := failedCIJob("unrelated")
		unrelated.GithubPrNumber = 43
		b.Enqueue(ctx, Event{Kind: EventSnapshot})
		b.Enqueue(ctx, Event{Kind: EventCIFailure, CIFailure: unrelated})
		time.Sleep(29 * time.Second)
		start := time.Now()
		b.Enqueue(ctx, Event{Kind: EventCIFailure, CIFailure: failedCIJob("one")})
		time.Sleep(10 * time.Second)
		b.Enqueue(ctx, Event{Kind: EventCIFailure, CIFailure: failedCIJob("two")})
		w := waitSent(t, t3, 21*time.Second)
		if w.At.Sub(start) != 30*time.Second || !strings.Contains(w.Message, "two") || strings.Contains(w.Message, "unrelated") {
			t.Fatalf("an unrelated PR split the batch: %v", w)
		}
	})
}

func TestCIFailureWaitsForHumanAndPreservesInFlightArrivals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		st := ThreadState{Exists: true, PendingRequestCount: 1, PullRequests: []PullRequest{{URL: "https://github.com/acme/tools/pull/42"}}}
		t3.setState("owner", st)
		t3.sendReturns = make(chan struct{})
		b, ctx, _ := startTestBridge(t, Config{T3: t3, TokenFunc: func(context.Context) (string, error) { return "", errors.New("no log") }})
		b.Enqueue(ctx, Event{Kind: EventSnapshot})
		b.Enqueue(ctx, Event{Kind: EventCIFailure, CIFailure: failedCIJob("first")})
		time.Sleep(31 * time.Second)
		if len(t3.sentList()) != 0 {
			t.Fatal("answered a human question with CI output")
		}
		st.PendingRequestCount = 0
		t3.setState("owner", st)
		first := waitSent(t, t3, 5*time.Second)
		b.Enqueue(ctx, Event{Kind: EventCIFailure, CIFailure: failedCIJob("second")})
		synctest.Wait()
		close(t3.sendReturns)
		second := waitSent(t, t3, 31*time.Second)
		if second.At.Sub(first.At) != 30*time.Second || !strings.Contains(second.Message, "second") || strings.Contains(second.Message, "first") {
			t.Fatalf("wrong next batch: %v", second)
		}
	})
}

type ciTestReader struct {
	hotbedv1connect.UnimplementedCIServiceHandler
	run *pb.CIRunDetail
	log string
}

func (r ciTestReader) GetCIRun(context.Context, *pb.GetCIRunRequest) (*pb.CIRunDetail, error) {
	return r.run, nil
}
func (r ciTestReader) GetCILog(_ context.Context, req *pb.GetCILogRequest) (*pb.GetCILogResponse, error) {
	return &pb.GetCILogResponse{Text: strings.ToValidUTF8(r.log[req.AfterOffset:], "�"), Eof: true}, nil
}

func TestCIFailureDetails(t *testing.T) {
	f := failedCIJob("linux + mac")
	job := &pb.CIJob{Id: f.JobId, Attempt: 1, Conclusion: "failure", CommandId: "cmd", Steps: []*pb.CIStep{{Name: "unit tests", ExitCode: 2, Conclusion: "failure"}}, ErrorMsg: "step failed", Summary: "two errors"}
	reader := ciTestReader{run: &pb.CIRunDetail{Jobs: []*pb.CIJob{job}, Annotations: []*pb.CIAnnotation{{JobId: f.JobId, Level: "error", File: "a.go", Line: 9, Message: "invalid type"}}}, log: "full log\nlast line"}
	format := func() string {
		job.LogBytesRaw = int64(len(reader.log))
		return formatCIFailures(t.Context(), reader, "https://hotbed.test/", []*pb.CIFailureBridgeNotice{f})
	}
	msg := format()
	for _, part := range []string{"acme/tools#42", "1234567890ab", "https://hotbed.test/ci/run?tab=logs&job=run%2Flinux+%2B+mac", "unit tests (exit 2)", "step failed", "two errors", "a.go:9", "invalid type", reader.log} {
		if !strings.Contains(msg, part) {
			t.Errorf("missing %q in %s", part, msg)
		}
	}
	reader.log = strings.Repeat("漢", ciMaxBytes) + "final error"
	msg = format()
	if len(msg) > ciMaxBytes || !utf8.ValidString(msg) || !strings.Contains(msg, "truncated") || !strings.HasSuffix(msg, "final error") {
		t.Fatalf("invalid truncated report (%d bytes)", len(msg))
	}
	job.Attempt++
	if format() != "" {
		t.Fatal("steered a superseded attempt")
	}
	job.Attempt--
	reader.run.Run = &pb.CIRun{Conclusion: "cancelled"}
	if format() != "" {
		t.Fatal("steered a cancelled run")
	}
}

func TestThreadStatusReadsT3PRLinks(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "t3")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
echo '{"thread":{"threadId":"owner","pullRequests":[{"host":"github.com","repository":"acme/tools","number":42,"state":"open","watching":false}],"linkedPullRequest":null}}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	st, err := (&CLIClient{Binary: bin}).ThreadStatus(t.Context(), "owner")
	if err != nil || len(st.PullRequests) != 1 || !st.PullRequests[0].matches(failedCIJob("test")) {
		t.Fatalf("T3 links: %+v, %v", st, err)
	}
}

// Keep the Connect calls inside the virtual clock used for the 30-second window.
type ciTransport struct{ handler http.Handler }

func (c ciTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") != "Bearer test" {
		return nil, errors.New("missing bridge auth")
	}
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, req)
	return w.Result(), nil
}

func TestCIBridgeWireDelivery(t *testing.T) {
	const notice = `{"candidateThreadIds":["owner"],"githubHost":"github.com","githubRepo":"acme/tools","githubPrNumber":42,"runId":"run","jobId":"run/test","jobName":"unit","attempt":1,"sha":"1234567"}`
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for _, frame := range []string{`{"type":"snapshot","ciFailures":[` + notice + `]}`, `{"type":"ci_failure","ciFailure":` + notice + `}`} {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(frame)); err != nil {
				return
			}
		}
	}))
	defer ws.Close()
	var events []Event
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_ = serveWSOnce(t.Context(), "ws"+strings.TrimPrefix(ws.URL, "http"), nil, nil, time.Minute, 5*time.Second, func(ev Event) { events = append(events, ev) }, logger)
	if len(events) != 3 || events[1].CIFailure == nil || events[2].CIFailure == nil {
		t.Fatalf("snapshot and live notices: %v", events)
	}
	synctest.Test(t, func(t *testing.T) {
		reader := ciTestReader{run: &pb.CIRunDetail{Jobs: []*pb.CIJob{{Id: "run/test", Attempt: 1, CommandId: "cmd", Conclusion: "failure"}}}, log: "actual error output"}
		server := connect.NewServer()
		hotbedv1connect.RegisterCIServiceHandler(server, &reader)
		mux := http.NewServeMux()
		connecthttp.Mount(mux, server)
		t3 := newFakeT3()
		t3.setState("owner", ThreadState{Exists: true, PullRequests: []PullRequest{{Host: "github.com", Repository: "acme/tools", Number: 42}}})
		b, ctx, _ := startTestBridge(t, Config{ControllerURL: "https://hotbed.test", T3: t3, HTTPClient: &http.Client{Transport: ciTransport{mux}}, TokenFunc: func(context.Context) (string, error) { return "test", nil }})
		for _, ev := range events {
			b.Enqueue(ctx, ev)
		}
		w := waitSent(t, t3, 31*time.Second)
		if !strings.Contains(w.Message, reader.log) || strings.Count(w.Message, "?tab=logs") != 1 {
			t.Fatalf("missing authenticated log or duplicate job: %s", w.Message)
		}
		assertNoSent(t, t3, time.Minute)
	})
}
