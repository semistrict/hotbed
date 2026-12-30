package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

// session start must reload-modify-write sessions.json after StartSession
// returns instead of overwriting concurrent edits with the pre-RPC snapshot
// (board 7894).
func TestSessionStartDoesNotClobberConcurrentSessionsFile(t *testing.T) {
	t.Parallel()
	sessionsFile := filepath.Join(t.TempDir(), "sessions.json")
	var once sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/StartSession") {
			// Simulate another thread binding a session while StartSession is in flight.
			once.Do(func() {
				if err := updateSessionMap(sessionsFile, func(m sessionMap) {
					m.bind(bindPlace{Source: "thread", Key: "other-thread"}, "other-fox")
				}); err != nil {
					t.Errorf("concurrent updateSessionMap: %v", err)
				}
			})
			b, err := proto.Marshal(&pb.Session{Id: "first-elk", Project: "app"})
			if err != nil {
				t.Fatal(err)
			}
			w.Header().Set("Content-Type", "application/proto")
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	d := deps{
		here:         newTestHere(t, map[string]string{"T3CODE_THREAD_ID": "my-thread"}).here(),
		http:         &http.Client{Timeout: 5 * time.Second},
		stream:       &http.Client{},
		stdin:        strings.NewReader(""),
		stdout:       &stdout,
		stderr:       &stderr,
		controller:   at(strings.TrimPrefix(srv.URL, "http://")),
		cache:        t.TempDir(),
		sessionsFile: sessionsFile,
	}
	code := run(t.Context(), []string{"--json", "session", "start", "first-elk", "-p", "app"}, d)
	if code != 0 {
		t.Fatalf("session start exited %d: stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	var env output
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil || !env.OK {
		t.Fatalf("session start envelope = %q (%v)", stdout.String(), err)
	}
	m, err := loadSessionMap(sessionsFile)
	if err != nil {
		t.Fatal(err)
	}
	if m.Threads["my-thread"] != "first-elk" {
		t.Errorf("my-thread = %q, want first-elk", m.Threads["my-thread"])
	}
	if m.Threads["other-thread"] != "other-fox" {
		t.Errorf("other-thread = %q, want other-fox (clobbered by pre-RPC map!)", m.Threads["other-thread"])
	}
}

type barrierRoundTripper struct {
	base    http.RoundTripper
	path    string
	mu      sync.Mutex
	waiting int
	need    int
	release chan struct{}
}

func (b *barrierRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, b.path) {
		b.mu.Lock()
		b.waiting++
		if b.waiting == b.need {
			close(b.release)
		}
		ch := b.release
		b.mu.Unlock()
		select {
		case <-ch:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return b.base.RoundTrip(req)
}

// Two concurrent `hotbed session start` calls in the same unbound thread must
// settle on one winning binding: the loser must not overwrite sessions.json,
// must best-effort end its losing session, and must return the winning live
// session. If the concurrent winner has already ended/disappeared, the caller
// cleanly re-claims the binding (board 8295).
func TestSessionStartConcurrentSamePlaceDoesNotOverwriteBinding(t *testing.T) {
	t.Parallel()
	t.Run("concurrent starts converge on one live binding without orphan", func(t *testing.T) {
		c := newCluster(t)
		c.addRepo(upstream(t))
		c.setenv("T3CODE_THREAD_ID", "race-thread")
		c.setenv("HOTBED_SESSION", "")

		base := c.cli.http.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		rt := &barrierRoundTripper{
			base:    base,
			path:    "/StartSession",
			need:    2,
			release: make(chan struct{}),
		}

		type result struct {
			code   int
			stdout string
			stderr string
			sess   *pb.Session
		}
		results := make([]result, 2)
		names := []string{"alpha-fox", "beta-owl"}

		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				var stdout, stderr bytes.Buffer
				d := c.cli
				d.http = &http.Client{Transport: rt, Timeout: 10 * time.Second}
				d.stdout = &stdout
				d.stderr = &stderr
				d.stdin = strings.NewReader("")
				code := run(t.Context(), []string{"--json", "session", "start", names[idx], "-p", "app"}, d)
				r := result{code: code, stdout: stdout.String(), stderr: stderr.String()}
				if code == 0 {
					var env output
					if err := json.Unmarshal(stdout.Bytes(), &env); err == nil && env.OK {
						var s pb.Session
						if protojson.Unmarshal(env.Data, &s) == nil {
							r.sess = &s
						}
					}
				}
				results[idx] = r
			}(i)
		}
		wg.Wait()

		for i, r := range results {
			if r.code != 0 || r.sess == nil || r.sess.Id == "" {
				t.Fatalf("caller %d (%s): code=%d sess=%v stdout=%q stderr=%q", i, names[i], r.code, r.sess, r.stdout, r.stderr)
			}
		}
		if results[0].sess.Id != results[1].sess.Id {
			t.Fatalf("concurrent starts returned different sessions: %q vs %q", results[0].sess.Id, results[1].sess.Id)
		}
		winner := results[0].sess.Id
		loser := names[0]
		if winner == loser {
			loser = names[1]
		}

		m, err := loadSessionMap(sessionsFilePath(c.cli))
		if err != nil {
			t.Fatal(err)
		}
		if m.Threads["race-thread"] != winner {
			t.Fatalf("sessions.json race-thread = %q, want %q", m.Threads["race-thread"], winner)
		}
		if s := c.session(winner); s.EndedAt != nil {
			t.Fatalf("winning session %s was ended: %+v", winner, s)
		}
		if s := c.session(loser); s.EndedAt == nil {
			t.Fatalf("losing session %s was left live (orphaned): %+v", loser, s)
		}

		var ls pb.ListSessionsResponse
		c.ok(&ls, "session", "ls", "-p", "app")
		if len(ls.Sessions) != 1 || ls.Sessions[0].Id != winner {
			t.Fatalf("live sessions = %+v, want only %s", ls.Sessions, winner)
		}
	})

	t.Run("re-claims binding cleanly when concurrent winner is already ended", func(t *testing.T) {
		c := newCluster(t)
		c.addRepo(upstream(t))
		// Create and immediately end a session on the real controller.
		c.ok(nil, "session", "start", "gone-fox", "-p", "app")
		c.ok(nil, "session", "end", "-s", "gone-fox")

		c.setenv("T3CODE_THREAD_ID", "reclaim-thread")
		c.setenv("HOTBED_SESSION", "")

		base := c.cli.http.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		var once sync.Once
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/StartSession") {
				once.Do(func() {
					// Simulate another start binding gone-fox (already ended) while StartSession is in flight.
					if err := updateSessionMap(sessionsFilePath(c.cli), func(m sessionMap) {
						m.bind(bindPlace{Source: "thread", Key: "reclaim-thread"}, "gone-fox")
					}); err != nil {
						t.Errorf("inject ended binding: %v", err)
					}
				})
			}
			return base.RoundTrip(req)
		})

		var stdout, stderr bytes.Buffer
		d := c.cli
		d.http = &http.Client{Transport: rt, Timeout: 10 * time.Second}
		d.stdout = &stdout
		d.stderr = &stderr
		d.stdin = strings.NewReader("")
		code := run(t.Context(), []string{"--json", "session", "start", "fresh-owl", "-p", "app"}, d)
		if code != 0 {
			t.Fatalf("session start exited %d: stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		var env output
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil || !env.OK {
			t.Fatalf("session start envelope = %q (%v)", stdout.String(), err)
		}
		var got pb.Session
		if err := protojson.Unmarshal(env.Data, &got); err != nil {
			t.Fatal(err)
		}
		if got.Id != "fresh-owl" {
			t.Fatalf("returned session = %q, want fresh-owl", got.Id)
		}
		m, err := loadSessionMap(sessionsFilePath(c.cli))
		if err != nil {
			t.Fatal(err)
		}
		if m.Threads["reclaim-thread"] != "fresh-owl" {
			t.Fatalf("reclaim-thread = %q, want fresh-owl", m.Threads["reclaim-thread"])
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// workspaceFor must call CreateWorkspace with d.stream (no short unary client
// timeout) rather than d.http so slow base preparation or heavy worker load
// does not fail with Client.Timeout exceeded while awaiting headers (board 7957).
func TestReachWorkspaceForUsesStreamClientNotShortHTTPTimeout(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.ok(nil, "session", "start", "slow-ws")

	// Hold CreateWorkspace on the worker longer than d.http's Timeout.
	gate := make(chan struct{})
	c.nodes[0].createGate.Store(&gate)
	go func() {
		time.Sleep(150 * time.Millisecond)
		c.nodes[0].createGate.Store(nil)
		close(gate)
	}()

	d := c.cli
	// Short d.http timeout (50ms) would abort CreateWorkspace (150ms+) if
	// workspaceFor used d.http, while still allowing fast unary calls (like
	// RunCommand / GetCommand) to succeed.
	d.http = &http.Client{Transport: c.cli.http.Transport, Timeout: 50 * time.Millisecond}
	d.stream = &http.Client{Transport: c.cli.stream.Transport}

	addr, err := d.controller()
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	d.stdout, d.stderr = &stdout, &stderr

	f := controllerClient{}
	f.callController(addr, d)
	ws, w, err := f.workspaceFor(t.Context(), d, &pb.CreateWorkspaceRequest{SessionId: "slow-ws", Repo: "app", Placement: &pb.Placement{}})
	if err != nil {
		t.Fatalf("workspaceFor with 50ms d.http timeout and 150ms CreateWorkspace failed: %v (stderr=%q)", err, stderr.String())
	}
	if ws == nil || ws.Id == "" {
		t.Fatalf("workspaceFor returned empty workspace: %+v", ws)
	}
	if _, err := waitReady(t.Context(), w, ws, &stderr); err != nil {
		t.Fatalf("waitReady after slow CreateWorkspace: %v", err)
	}
}

// CreateWorkspace runs on d.stream (no http.Client.Timeout), so workspaceFor
// must bound the call with createWorkspaceTimeout: a live-but-stuck controller
// must time out instead of hanging forever, and fall back to a cached workspace
// when one satisfies the placement.
//
// Only the stuck calls run under the short timeout: a setup that builds a
// real workspace (a base first) takes longer than it on a loaded host.
func TestReachWorkspaceForTimesOutOnStuckController(t *testing.T) {
	// stuckTimeout lowers createWorkspaceTimeout until the test ends.
	stuckTimeout := func(t *testing.T) {
		prev := createWorkspaceTimeout
		createWorkspaceTimeout = 150 * time.Millisecond
		t.Cleanup(func() { createWorkspaceTimeout = prev })
	}

	t.Run("stuck controller without cached workspace fails promptly", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer func() {
			close(unblock)
			srv.Close()
		}()

		var stdout, stderr bytes.Buffer
		d := deps{
			here:       newTestHere(t, nil).here(),
			http:       &http.Client{Timeout: 5 * time.Second},
			stream:     &http.Client{},
			stdin:      strings.NewReader(""),
			stdout:     &stdout,
			stderr:     &stderr,
			controller: at(strings.TrimPrefix(srv.URL, "http://")),
			cache:      t.TempDir(),
		}
		f := controllerClient{}
		f.callController(strings.TrimPrefix(srv.URL, "http://"), d)

		stuckTimeout(t)
		start := time.Now()
		_, _, err := f.workspaceFor(t.Context(), d, &pb.CreateWorkspaceRequest{SessionId: "stuck-elk", Repo: "app", Placement: &pb.Placement{}})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("workspaceFor against stuck controller succeeded, want CONTROLLER_UNREACHABLE")
		}
		if code := api.CodeOf(err); code != api.CodeControllerUnreachable {
			t.Fatalf("workspaceFor err = %v (code %s), want %s", err, code, api.CodeControllerUnreachable)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("workspaceFor took %v, expected prompt timeout around %v", elapsed, createWorkspaceTimeout)
		}
	})
}

type busyWorkspaceClient struct {
	hotbedv1connect.WorkspaceServiceClient
	calls int
	delay time.Duration
}

func (b *busyWorkspaceClient) CreateWorkspace(ctx context.Context, _ *pb.CreateWorkspaceRequest) (*pb.Workspace, error) {
	b.calls++
	if b.delay > 0 {
		select {
		case <-time.After(b.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, api.ToConnect(&api.Error{
		Code:      api.CodeNodesBusy,
		Message:   "all eligible nodes are currently full (ubu1, vm1); queued at controller, waiting for any to free up",
		Retryable: true,
	})
}

func TestCreateQueuedCancelsAfterMaxQueueWait(t *testing.T) {
	prev := maxQueueWait
	maxQueueWait = 60 * time.Millisecond
	t.Cleanup(func() { maxQueueWait = prev })

	var stderr bytes.Buffer
	client := &busyWorkspaceClient{delay: 25 * time.Millisecond}
	_, err := createQueued(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId:       "busy-fox",
		WaitForCapacity: true,
	})
	if err == nil {
		t.Fatal("createQueued succeeded while nodes stayed busy past maxQueueWait, want cancellation error")
	}
	// The cluster had no room in time: busy, and worth calling again, not
	// hotbed failing.
	if e := api.FromConnect(err); e.Code != api.CodeNodesBusy || !e.Retryable {
		t.Fatalf("createQueued error = %+v, want retryable %s", e, api.CodeNodesBusy)
	}
	if !strings.Contains(err.Error(), "nothing can queue for more than 15m") {
		t.Fatalf("createQueued error = %q, want mention of nothing can queue for more than 15m", err.Error())
	}
	if client.calls < 2 {
		t.Errorf("createQueued calls = %d, want >= 2 retries before maxQueueWait", client.calls)
	}
	if !strings.Contains(stderr.String(), "all eligible nodes are currently full") {
		t.Errorf("stderr = %q, want busy wait notice", stderr.String())
	}
	if count := strings.Count(stderr.String(), "all eligible nodes are currently full"); count != 1 {
		t.Errorf("stderr printed busy notice %d times, want 1 deduplicated notice", count)
	}
}

type changingBusyWorkspaceClient struct {
	hotbedv1connect.WorkspaceServiceClient
	msgs []string
	i    int
}

func (c *changingBusyWorkspaceClient) CreateWorkspace(context.Context, *pb.CreateWorkspaceRequest) (*pb.Workspace, error) {
	if c.i >= len(c.msgs) {
		return &pb.Workspace{Id: "ws-ready", NodeId: "n1", Node: "ubu1"}, nil
	}
	msg := c.msgs[c.i]
	c.i++
	return nil, api.ToConnect(&api.Error{
		Code:      api.CodeNodesBusy,
		Message:   msg,
		Retryable: true,
	})
}

func TestCreateQueuedPrintsUpdatedBusyReasons(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	client := &changingBusyWorkspaceClient{
		msgs: []string{
			"all eligible nodes are currently full; queued at controller, waiting for capacity:\n  mac: needs 16.0 GiB memory, 11.1 GiB usable free of 18.0 GiB",
			"all eligible nodes are currently full; queued at controller, waiting for capacity:\n  mac: needs 16.0 GiB memory, 11.2 GiB usable free of 18.0 GiB",
			"all eligible nodes are currently full; queued at controller, waiting for capacity:\n  mac: holding on cladefs-memory",
		},
	}
	ws, err := createQueued(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId: "busy-owl",
	})
	if err != nil {
		t.Fatalf("createQueued failed: %v", err)
	}
	if ws.Id != "ws-ready" {
		t.Fatalf("ws.Id = %q, want ws-ready", ws.Id)
	}
	got := stderr.String()
	if c := strings.Count(got, "needs 16.0 GiB memory"); c != 1 {
		t.Errorf("first busy reason printed %d times, want 1:\n%s", c, got)
	}
	if c := strings.Count(got, "holding on cladefs-memory"); c != 1 {
		t.Errorf("updated busy reason printed %d times, want 1:\n%s", c, got)
	}
}

func TestCreateQueuedWithWaitDetachedFailsFastOnNodesBusy(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	client := &busyWorkspaceClient{delay: 5 * time.Millisecond}
	_, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId:       "detach-fox",
		WaitForCapacity: false,
	}, -1)
	if err == nil {
		t.Fatal("createQueuedWithWait(detach) succeeded while nodes busy, want NODES_BUSY")
	}
	e := api.FromConnect(err)
	if e.Code != api.CodeNodesBusy || !e.Retryable {
		t.Fatalf("createQueuedWithWait(detach) error = %+v, want retryable NODES_BUSY", e)
	}
	if client.calls != 1 {
		t.Errorf("createQueuedWithWait(detach) calls = %d, want 1 (fail fast)", client.calls)
	}
	if !strings.Contains(e.Suggestion, "--wait") {
		t.Errorf("suggestion = %q, want mention of --wait", e.Suggestion)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty on fail-fast detach", stderr.String())
	}
}

func TestCreateQueuedWithWaitExtendsPastDefault15m(t *testing.T) {
	prev := maxQueueWait
	maxQueueWait = 30 * time.Millisecond
	t.Cleanup(func() { maxQueueWait = prev })

	var stderr bytes.Buffer
	client := &busyWorkspaceClient{delay: 20 * time.Millisecond}
	_, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId:       "wait-fox",
		WaitForCapacity: true,
	}, 90*time.Millisecond)
	if err == nil {
		t.Fatal("createQueuedWithWait succeeded while nodes stayed busy past extended wait, want cancellation error")
	}
	e := api.FromConnect(err)
	if e.Code != api.CodeNodesBusy || !e.Retryable {
		t.Fatalf("createQueuedWithWait error = %+v, want retryable NODES_BUSY", e)
	}
	if !strings.Contains(e.Message, "nothing can queue for more than 90ms") {
		t.Fatalf("error = %q, want mention of extended 90ms limit", e.Message)
	}
	if client.calls < 4 {
		t.Errorf("calls = %d, want >= 4 retries across 90ms extended wait", client.calls)
	}
}

type scriptedWorkspaceClient struct {
	hotbedv1connect.WorkspaceServiceClient
	errs  []error
	calls int
}

func (s *scriptedWorkspaceClient) CreateWorkspace(context.Context, *pb.CreateWorkspaceRequest) (*pb.Workspace, error) {
	i := s.calls
	s.calls++
	if i < len(s.errs) && s.errs[i] != nil {
		return nil, s.errs[i]
	}
	return &pb.Workspace{Id: "ws-recovered", NodeId: "n1", Node: "ubu1"}, nil
}

func TestCreateQueuedRidesOutTransientAllOfflineBlip(t *testing.T) {
	prevRetry, prevMax := createRetryDelay, maxCreateRetryDelay
	createRetryDelay, maxCreateRetryDelay = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { createRetryDelay, maxCreateRetryDelay = prevRetry, prevMax })

	var stderr bytes.Buffer
	client := &scriptedWorkspaceClient{
		errs: []error{
			api.ToConnect(&api.Error{
				Code:      api.CodeNodesBusy,
				Message:   "all eligible nodes are currently full (ubu1, ubu2, vultr-ord-b92f); queued at controller, waiting for any to free up",
				Retryable: true,
			}),
			api.ToConnect(&api.Error{
				Code:      api.CodeWorkerUnreachable,
				Message:   "no node can take the run: mac is offline; ubu1 is offline; ubu2 is offline; vultr-ord-b92f is offline",
				Retryable: true,
			}),
			api.ToConnect(&api.Error{
				Code:      api.CodeWorkerUnreachable,
				Message:   "no node can take the run: mac is offline; ubu1 is offline; ubu2 is offline; vultr-ord-b92f is offline",
				Retryable: true,
			}),
		},
	}
	ws, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId:       "lucky-rabbit",
		WaitForCapacity: true,
	}, 0)
	if err != nil {
		t.Fatalf("createQueuedWithWait failed across transient all-offline blip: %v", err)
	}
	if ws.Id != "ws-recovered" {
		t.Fatalf("ws.Id = %q, want ws-recovered", ws.Id)
	}
	if client.calls != 4 {
		t.Errorf("calls = %d, want 4", client.calls)
	}
	if c := strings.Count(stderr.String(), "waiting for an eligible node to come back online"); c != 1 {
		t.Errorf("offline notice printed %d times, want 1:\n%s", c, stderr.String())
	}
}

func TestCreateQueuedWithWaitRidesOutInitialOfflineAndControllerRestart(t *testing.T) {
	prevRetry, prevMax := createRetryDelay, maxCreateRetryDelay
	createRetryDelay, maxCreateRetryDelay = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { createRetryDelay, maxCreateRetryDelay = prevRetry, prevMax })

	var stderr bytes.Buffer
	client := &scriptedWorkspaceClient{
		errs: []error{
			api.ToConnect(&api.Error{
				Code:      api.CodeWorkerUnreachable,
				Message:   "no node can take the run: ubu1 is offline; ubu2 is offline",
				Retryable: true,
			}),
			api.ToConnect(&api.Error{
				Code:      api.CodeControllerUnreachable,
				Message:   "Network connection lost.",
				Retryable: true,
			}),
		},
	}
	ws, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId:       "lucky-rabbit",
		WaitForCapacity: true,
	}, 60*time.Minute)
	if err != nil {
		t.Fatalf("createQueuedWithWait(--wait 60m) failed on transient offline + controller restart: %v", err)
	}
	if ws.Id != "ws-recovered" {
		t.Fatalf("ws.Id = %q, want ws-recovered", ws.Id)
	}
	if client.calls != 3 {
		t.Errorf("calls = %d, want 3", client.calls)
	}
}

func TestCreateQueuedWithWaitFailsFastOnPermanentMismatch(t *testing.T) {
	prevRetry, prevMax := createRetryDelay, maxCreateRetryDelay
	createRetryDelay, maxCreateRetryDelay = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { createRetryDelay, maxCreateRetryDelay = prevRetry, prevMax })

	var stderr bytes.Buffer
	client := &scriptedWorkspaceClient{
		errs: []error{
			api.ToConnect(&api.Error{
				Code:      api.CodeInvalidArgs,
				Message:   "no node can take the run: ubu1 is amd64, not arm64 (--arch)",
				Retryable: false,
			}),
		},
	}
	_, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId:       "bad-arch",
		WaitForCapacity: true,
	}, 60*time.Minute)
	if err == nil {
		t.Fatal("expected permanent mismatch error, got nil")
	}
	if e := api.FromConnect(err); e.Code != api.CodeInvalidArgs {
		t.Fatalf("error = %+v, want %s", e, api.CodeInvalidArgs)
	}
	if client.calls != 1 {
		t.Errorf("calls = %d, want 1 (fail fast on permanent mismatch)", client.calls)
	}
}

func TestCreateQueuedWithoutWaitFailsFastWhenInitiallyOffline(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	client := &scriptedWorkspaceClient{
		errs: []error{
			api.ToConnect(&api.Error{
				Code:      api.CodeWorkerUnreachable,
				Message:   "no node can take the run: mac is offline",
				Retryable: true,
			}),
		},
	}
	_, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId:       "plain-run",
		WaitForCapacity: true,
	}, 0)
	if err == nil {
		t.Fatal("expected offline error, got nil")
	}
	if e := api.FromConnect(err); e.Code != api.CodeWorkerUnreachable || !e.Retryable {
		t.Fatalf("error = %+v, want retryable %s", e, api.CodeWorkerUnreachable)
	}
	if client.calls != 1 {
		t.Errorf("calls = %d, want 1 (plain run without --wait fails immediately when initially offline)", client.calls)
	}
}

func TestQueuedForkAcrossControllerDeploy(t *testing.T) {
	prev := createRetryDelay
	createRetryDelay = time.Millisecond
	t.Cleanup(func() { createRetryDelay = prev })

	// The edge can wrap a lost controller connection in INTERNAL ErrorInfo
	// instead of returning a bare transport error (#17850).
	busy := api.ToConnect(api.Errorf(api.CodeNodesBusy, "queued"))
	for _, tc := range []struct {
		name    string
		code    api.Code
		message string
		retry   bool
	}{
		{"deploy", api.CodeInternal, "Network connection lost.", true},
		{"application error", api.CodeInternal, "setup failed: Network connection lost.", false},
		{"permanent", api.CodeInvalidArgs, "Network connection lost.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := api.ToConnect(api.Errorf(tc.code, "%s", tc.message))
			client := &scriptedWorkspaceClient{errs: []error{busy, failure}}
			ws, err := createQueuedWithWait(t.Context(), deps{}, client, &pb.CreateWorkspaceRequest{
				WaitForCapacity: true, Throwaway: true,
			}, 90*time.Minute)
			if tc.retry {
				if err != nil || ws.GetId() != "ws-recovered" || client.calls != 3 {
					t.Fatalf("queued fork lost after deploy: workspace %v, err %v, calls %d", ws, err, client.calls)
				}
			} else if err != failure || client.calls != 2 {
				t.Fatalf("want original failure after two calls, got %v after %d", err, client.calls)
			}
		})
	}
}

func TestCreateQueuedDetachRidesOutController503AndStillFailsFastOnBusy(t *testing.T) {
	prevRetry, prevMax := createRetryDelay, maxCreateRetryDelay
	createRetryDelay, maxCreateRetryDelay = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { createRetryDelay, maxCreateRetryDelay = prevRetry, prevMax })

	// 1. --detach (queueWait < 0) rides out transient HTTP 503 Service Unavailable
	//    when d.rideOut > 0, instead of failing immediately.
	var stderr bytes.Buffer
	client := &scriptedWorkspaceClient{
		errs: []error{
			connect.NewError(connect.CodeUnavailable, "503 Service Unavailable"),
		},
	}
	ws, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr, rideOut: 500 * time.Millisecond}, client, &pb.CreateWorkspaceRequest{
		SessionId: "happy-sparrow",
		Id:        "uhgsnfpp",
	}, -1)
	if err != nil {
		t.Fatalf("detach CreateWorkspace failed on transient 503: %v", err)
	}
	if ws.GetId() != "ws-recovered" || client.calls != 2 {
		t.Fatalf("detach CreateWorkspace = (ws=%v, calls=%d), want ws-recovered after 2 calls", ws, client.calls)
	}

	// 2. --detach still fails fast on NODES_BUSY without queueing for capacity.
	busyClient := &scriptedWorkspaceClient{
		errs: []error{
			api.ToConnect(&api.Error{Code: api.CodeNodesBusy, Message: "all eligible nodes are currently full", Retryable: true}),
		},
	}
	if _, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr, rideOut: 500 * time.Millisecond}, busyClient, &pb.CreateWorkspaceRequest{
		SessionId: "happy-sparrow",
	}, -1); api.CodeOf(err) != api.CodeNodesBusy || busyClient.calls != 1 {
		t.Fatalf("detach on NODES_BUSY = (%v, calls=%d), want NODES_BUSY after 1 call", err, busyClient.calls)
	}

	// 3. --detach stops retrying once d.rideOut is exhausted (never loops forever).
	downClient := &scriptedWorkspaceClient{
		errs: []error{
			connect.NewError(connect.CodeUnavailable, "503 Service Unavailable"),
			connect.NewError(connect.CodeUnavailable, "503 Service Unavailable"),
			connect.NewError(connect.CodeUnavailable, "503 Service Unavailable"),
			connect.NewError(connect.CodeUnavailable, "503 Service Unavailable"),
			connect.NewError(connect.CodeUnavailable, "503 Service Unavailable"),
		},
	}
	if _, err := createQueuedWithWait(t.Context(), deps{stderr: &stderr, rideOut: 15 * time.Millisecond}, downClient, &pb.CreateWorkspaceRequest{
		SessionId: "happy-sparrow",
	}, -1); api.CodeOf(err) != api.CodeControllerUnreachable || downClient.calls < 2 {
		t.Fatalf("detach past rideOut = (%v, calls=%d), want CONTROLLER_UNREACHABLE after >= 2 calls", err, downClient.calls)
	}
}

func TestCreateQueuedPrintsMovingProgressStagesAndPeriodicUpdates(t *testing.T) {
	prevDelay := createRetryDelay
	prevMax := maxCreateRetryDelay
	prevRepeat := movingProgressRepeatInterval
	createRetryDelay = 5 * time.Millisecond
	maxCreateRetryDelay = 10 * time.Millisecond
	movingProgressRepeatInterval = 15 * time.Millisecond
	t.Cleanup(func() {
		createRetryDelay = prevDelay
		maxCreateRetryDelay = prevMax
		movingProgressRepeatInterval = prevRepeat
	})

	var stderr bytes.Buffer
	client := &scriptedWorkspaceClient{
		errs: []error{
			api.ToConnect(&api.Error{
				Code:      api.CodeNodesBusy,
				Message:   "moving workspace xnhu5ncu from vultr-ord-b92f to ubu1 (pre-copy pass 1, 2.0 GiB, 15s elapsed); waiting for transfer to finish",
				Retryable: true,
			}),
			api.ToConnect(&api.Error{
				Code:      api.CodeNodesBusy,
				Message:   "moving workspace xnhu5ncu from vultr-ord-b92f to ubu1 (transferring cells, pre-copied 1.5 GiB / 2.0 GiB, 30s elapsed); waiting for transfer to finish",
				Retryable: true,
			}),
		},
	}
	ws, err := createQueued(t.Context(), deps{stderr: &stderr}, client, &pb.CreateWorkspaceRequest{
		SessionId:       "modern-lizard",
		Id:              "xnhu5ncu",
		WaitForCapacity: true,
	})
	if err != nil {
		t.Fatalf("createQueued failed: %v", err)
	}
	if ws.GetId() != "ws-recovered" {
		t.Fatalf("ws = %v, want ws-recovered", ws)
	}
	out := stderr.String()
	for _, want := range []string{
		"pre-copy pass 1, 2.0 GiB, 15s elapsed",
		"transferring cells, pre-copied 1.5 GiB / 2.0 GiB, 30s elapsed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stderr = %q, missing progress update %q", out, want)
		}
	}
}
