package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/semistrict/hotbed/internal/daemon"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/t3bridge"
)

type bridgeTestSent struct {
	ThreadID string
	Message  string
}

type bridgeTestT3 struct {
	mu     sync.Mutex
	states map[string]t3bridge.ThreadState
	sent   []bridgeTestSent
	sentCh chan bridgeTestSent
	// down: T3 Code is not running, so starts no threads.
	down    bool
	started []t3bridge.NewThread
}

func newBridgeTestT3() *bridgeTestT3 {
	return &bridgeTestT3{
		states: map[string]t3bridge.ThreadState{},
		sentCh: make(chan bridgeTestSent, 16),
	}
}

func (f *bridgeTestT3) set(tid string, st t3bridge.ThreadState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[tid] = st
}

func (f *bridgeTestT3) ThreadStatus(_ context.Context, threadID string) (t3bridge.ThreadState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.states[threadID]
	if !ok {
		return t3bridge.ThreadState{Exists: false}, nil
	}
	return st, nil
}

func (f *bridgeTestT3) SendMessage(_ context.Context, threadID string, message string) error {
	f.mu.Lock()
	w := bridgeTestSent{ThreadID: threadID, Message: message}
	f.sent = append(f.sent, w)
	f.mu.Unlock()
	f.sentCh <- w
	return nil
}

func (f *bridgeTestT3) StartThread(_ context.Context, n t3bridge.NewThread) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return "", t3bridge.ErrT3NotRunning
	}
	f.started = append(f.started, n)
	id := fmt.Sprintf("started-%d", len(f.started))
	f.states[id] = t3bridge.ThreadState{Exists: true, Link: "https://t3.test/threads/" + id}
	return id, nil
}

func TestT3BridgeEndToEndWithControllerDO(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.ok(nil, "project", "add", "bridgeproj")

	// Start a T3-linked session and an unlinked session.
	c.setenv("T3CODE_THREAD_ID", "thread-e2e-1")
	c.ok(nil, "session", "start", "s-t3", "-p", "bridgeproj")

	c.setenv("T3CODE_THREAD_ID", "thread-e2e-remote")
	c.ok(nil, "session", "start", "s-remote", "-p", "bridgeproj")

	c.setenv("T3CODE_THREAD_ID", "")
	c.ok(nil, "session", "start", "s-plain", "-p", "bridgeproj")

	addQ := func(sess, header, q string) int32 {
		t.Helper()
		payload := fmt.Sprintf(`{"questions":[{"question":%q,"header":%q,"options":[{"label":"Yes","description":"Do it","implemented":true},{"label":"No","description":"Skip it"}]}]}`, q, header)
		qs := c.ask(sess, payload)
		if len(qs) != 1 {
			t.Fatalf("expected 1 question, got %d", len(qs))
		}
		return qs[0].Id
	}

	q1 := addQ("s-t3", "DB", "Use SQLite?")
	q2 := addQ("s-t3", "Cache", "Add cache?")
	qRemote := addQ("s-remote", "Remote", "Hosted elsewhere?")
	qPlain := addQ("s-plain", "Plain", "No T3 thread?")

	// A single thread can migrate one question while keeping the old bridge
	// for the rest. Replacing a queued dismissal must also remove its wake.
	migratedReq := &pb.AddQuestionsRequest{}
	if err := protojson.Unmarshal([]byte(storeQuestion), migratedReq); err != nil {
		t.Fatal(err)
	}
	migratedReq.SessionId = "s-t3"
	migratedReq.NoAnswerWake = true
	watched := fmt.Sprint(c.askReq(migratedReq)[0].Id)

	t3 := newBridgeTestT3()
	// thread-e2e-1 starts busy; thread-e2e-remote does not exist on this machine.
	t3.set("thread-e2e-1", t3bridge.ThreadState{Exists: true, Status: "running"})

	stateFile := filepath.Join(t.TempDir(), "t3-bridge-state.json")
	store := &t3bridge.StateStore{Path: stateFile}

	bridge, err := t3bridge.New(t3bridge.Config{
		ControllerURL: c.ctrlSrv.URL,
		TokenFunc:     func(context.Context) (string, error) { return c.harness.Token(), nil },
		HTTPClient:    c.cli.stream,
		T3:            t3,
		State:         store,
		Debounce:      60 * time.Millisecond,
		PollInterval:  25 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("t3bridge.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	var stop1Once sync.Once
	stop1 := func() {
		stop1Once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("bridge.Run: %v", err)
			}
		})
	}
	defer stop1()

	// Wait until the bridge WebSocket is connected to ControllerDO.
	c.eventually("question bridge connected", func() bool {
		var res struct {
			Count int `json:"count"`
		}
		if err := c.harness.DoJSON(context.Background(), c.doName, "GET", "/__test/inspect?kind=connectedQuestionBridges", nil, &res); err != nil {
			return false
		}
		return res.Count == 1
	})

	c.ok(nil, "question", "dismiss", watched, "--reason", "later")
	c.ok(nil, "question", "answer", watched, "--pick", "SQLite")

	// 1. Answer q1, q2, qRemote, and qPlain while thread-e2e-1 is busy.
	c.ok(nil, "question", "answer", fmt.Sprintf("%d", q1), "--pick", "Yes", "--notes", "ship it")
	c.ok(nil, "question", "dismiss", fmt.Sprintf("%d", q2), "--reason", "handled differently")
	c.ok(nil, "question", "answer", fmt.Sprintf("%d", qRemote), "--pick", "No")
	c.ok(nil, "question", "answer", fmt.Sprintf("%d", qPlain), "--pick", "Yes")

	// While busy, no wake message is sent.
	select {
	case w := <-t3.sentCh:
		t.Fatalf("unexpected wake while thread is busy: %+v", w)
	case <-time.After(150 * time.Millisecond):
	}

	// 2. Agent polls and acks q2 during its busy turn -> only q1 remains when idle!
	c.ok(nil, "question", "ack", "-s", "s-t3", fmt.Sprintf("%d", q2))
	time.Sleep(50 * time.Millisecond)

	// Transition thread-e2e-1 to idle -> bridge sends wake message for q1 only.
	t3.set("thread-e2e-1", t3bridge.ThreadState{Exists: true, Status: "completed"})

	select {
	case w := <-t3.sentCh:
		if w.ThreadID != "thread-e2e-1" {
			t.Fatalf("wake thread = %q, want thread-e2e-1", w.ThreadID)
		}
		if !strings.Contains(w.Message, fmt.Sprintf("#%d (DB)", q1)) || !strings.Contains(w.Message, "ship it") {
			t.Fatalf("wake message missing q1 details:\n%s", w.Message)
		}
		if strings.Contains(w.Message, "#"+watched) {
			t.Fatalf("daemon also woke for a question using MCP Events:\n%s", w.Message)
		}
		if strings.Contains(w.Message, fmt.Sprintf("#%d", q2)) {
			t.Fatalf("wake message should have suppressed acked q2:\n%s", w.Message)
		}
		if !strings.Contains(w.Message, fmt.Sprintf("hotbed question ack %d", q1)) {
			t.Fatalf("wake message missing ack instruction:\n%s", w.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for wake message after thread became idle")
	}

	// 3. Revise q1's answer -> higher revision triggers a new wake message once idle.
	c.ok(nil, "question", "answer", fmt.Sprintf("%d", q1), "--pick", "No", "--notes", "actually skip")
	select {
	case w := <-t3.sentCh:
		if !strings.Contains(w.Message, "**Picked:** No") || !strings.Contains(w.Message, "actually skip") {
			t.Fatalf("revised answer wake missing updated pick/notes:\n%s", w.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for revised answer wake message")
	}

	// 4. Restart bridge with same persisted state file -> snapshot resync must NOT double-notify q1.
	stop1()

	t3Restart := newBridgeTestT3()
	t3Restart.set("thread-e2e-1", t3bridge.ThreadState{Exists: true, Status: "completed"})
	bridge2, err := t3bridge.New(t3bridge.Config{
		ControllerURL: c.ctrlSrv.URL,
		TokenFunc:     func(context.Context) (string, error) { return c.harness.Token(), nil },
		HTTPClient:    c.cli.stream,
		T3:            t3Restart,
		State:         store,
		Debounce:      40 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("t3bridge.New (restart): %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- bridge2.Run(ctx2) }()
	defer func() {
		cancel2()
		<-done2
	}()

	select {
	case w := <-t3Restart.sentCh:
		t.Fatalf("unexpected duplicate notification after bridge restart: %+v", w)
	case <-time.After(250 * time.Millisecond):
	}
}

func TestDaemonCLICommands(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	dir := t.TempDir()

	// Status works in JSON and plain text modes.
	var st daemon.ServiceStatus
	c.ok(&st, "daemon", "status", "--dir", dir)
	if want := filepath.Join(dir, "daemon-status.json"); st.StatusFile != want {
		t.Fatalf("status statusFile = %q, want %q", st.StatusFile, want)
	}

	code, plain, stderr := c.hotbed("daemon", "status", "--dir", dir)
	if code != exitOK || !strings.Contains(plain, "installed=") {
		t.Fatalf("plain daemon status: code=%d stdout=%q stderr=%q", code, plain, stderr)
	}

	// Default subcommand ("run") parses flags directly on `hotbed daemon`.
	code, _, stderr = c.hotbed("daemon", "--debounce", "0s")
	if code == exitOK || !strings.Contains(stderr, "--debounce must be positive") {
		t.Fatalf("expected --debounce validation error, got code=%d stderr=%q", code, stderr)
	}
}

func TestT3BridgeMemoryNotificationsWithControllerDO(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.ok(nil, "project", "add", "proj-a")
	c.ok(nil, "project", "add", "proj-b")

	c.setenv("T3CODE_THREAD_ID", "thread-a-run")
	c.ok(nil, "session", "start", "s-a-run", "-p", "proj-a")

	c.setenv("T3CODE_THREAD_ID", "thread-a-idle")
	c.ok(nil, "session", "start", "s-a-idle", "-p", "proj-a")

	c.setenv("T3CODE_THREAD_ID", "thread-a-author")
	c.ok(nil, "session", "start", "s-a-author", "-p", "proj-a")

	c.setenv("T3CODE_THREAD_ID", "thread-b-run")
	c.ok(nil, "session", "start", "s-b-run", "-p", "proj-b")

	c.setenv("T3CODE_THREAD_ID", "")

	t3 := newBridgeTestT3()
	t3.set("thread-a-run", t3bridge.ThreadState{Exists: true, Status: "running", ActiveRunID: "run-a"})
	t3.set("thread-a-idle", t3bridge.ThreadState{Exists: true, Status: "completed"})
	t3.set("thread-a-author", t3bridge.ThreadState{Exists: true, Status: "running", ActiveRunID: "run-author"})
	t3.set("thread-b-run", t3bridge.ThreadState{Exists: true, Status: "waiting", PendingBackgroundTasks: 1})

	store := &t3bridge.StateStore{Path: filepath.Join(t.TempDir(), "mem-e2e-state.json")}
	bridge, err := t3bridge.New(t3bridge.Config{
		ControllerURL: c.ctrlSrv.URL,
		TokenFunc:     func(context.Context) (string, error) { return c.harness.Token(), nil },
		HTTPClient:    c.cli.stream,
		T3:            t3,
		State:         store,
		Debounce:      40 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("t3bridge.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("bridge.Run: %v", err)
		}
	}()

	c.eventually("question bridge connected", func() bool {
		var res struct {
			Count int `json:"count"`
		}
		if err := c.harness.DoJSON(context.Background(), c.doName, "GET", "/__test/inspect?kind=connectedQuestionBridges", nil, &res); err != nil {
			return false
		}
		return res.Count == 1
	})

	// 1. Author in proj-a adds a proj-a memory -> ONLY thread-a-run is notified
	// (author thread excluded, idle thread skipped, proj-b out of scope).
	var projMem struct {
		Id int32 `json:"id"`
	}
	c.ok(&projMem, "memory", "add", "-s", "s-a-author",
		"--slug", "proj-a-rule",
		"--summary", "Always check proj-a invariants.",
		"--body", "Detailed proj-a rule body.",
		"--rationale", "learned during proj-a work",
	)

	select {
	case w := <-t3.sentCh:
		if w.ThreadID != "thread-a-run" {
			t.Fatalf("project memory wake thread = %q, want thread-a-run", w.ThreadID)
		}
		if !strings.Contains(w.Message, "`proj-a-rule`") || !strings.Contains(w.Message, "Always check proj-a invariants.") {
			t.Fatalf("project memory wake missing details:\n%s", w.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for project memory notification on thread-a-run")
	}
	select {
	case w := <-t3.sentCh:
		t.Fatalf("unexpected extra notification for project memory: %+v", w)
	case <-time.After(200 * time.Millisecond):
	}

	// 2. Promote proj-a-rule to global -> ONLY thread-b-run is notified (proj-a sessions already had it).
	c.ok(nil, "memory", "promote", fmt.Sprintf("%d", projMem.Id))
	select {
	case w := <-t3.sentCh:
		if w.ThreadID != "thread-b-run" {
			t.Fatalf("promoted memory wake thread = %q, want thread-b-run", w.ThreadID)
		}
		if !strings.Contains(w.Message, "promoted to global") || !strings.Contains(w.Message, "`proj-a-rule`") {
			t.Fatalf("promoted memory wake unexpected:\n%s", w.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for promoted memory notification on thread-b-run")
	}
	select {
	case w := <-t3.sentCh:
		t.Fatalf("unexpected extra notification for promoted memory: %+v", w)
	case <-time.After(200 * time.Millisecond):
	}

	// 3. User (no session) adds a global memory -> all three running threads
	// (thread-a-run, thread-a-author, thread-b-run) receive it; thread-a-idle does not.
	var globalMem struct {
		Id int32 `json:"id"`
	}
	c.ok(&globalMem, "memory", "add", "--global",
		"--slug", "global-rule",
		"--summary", "Applies to every project.",
		"--body", "Detailed global rule body.",
	)
	got := map[string]string{}
	for range 3 {
		select {
		case w := <-t3.sentCh:
			got[w.ThreadID] = w.Message
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for 3 global memory notifications; got %v", got)
		}
	}
	for _, tid := range []string{"thread-a-run", "thread-a-author", "thread-b-run"} {
		if !strings.Contains(got[tid], "`global-rule`") {
			t.Fatalf("thread %s missing global-rule notification; got %v", tid, got)
		}
	}
	select {
	case w := <-t3.sentCh:
		t.Fatalf("idle thread or extra thread should not be notified: %+v", w)
	case <-time.After(200 * time.Millisecond):
	}

	// 4. Author archives global-rule with a reason -> running threads that saw
	// it (thread-a-run and thread-b-run) get the revocation notice; author and
	// idle thread do not.
	c.ok(nil, "memory", "archive", "-s", "s-a-author", fmt.Sprintf("%d", globalMem.Id), "--reason", "bug is fixed")
	gotArchive := map[string]string{}
	for range 2 {
		select {
		case w := <-t3.sentCh:
			gotArchive[w.ThreadID] = w.Message
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for 2 archive revocation notifications; got %v", gotArchive)
		}
	}
	for _, tid := range []string{"thread-a-run", "thread-b-run"} {
		msg := gotArchive[tid]
		if !strings.Contains(msg, "was archived (revoked)") || !strings.Contains(msg, "`global-rule`") || !strings.Contains(msg, "bug is fixed") {
			t.Fatalf("thread %s archive revocation unexpected:\n%s", tid, msg)
		}
	}
	select {
	case w := <-t3.sentCh:
		t.Fatalf("unexpected extra archive notification: %+v", w)
	case <-time.After(200 * time.Millisecond):
	}

	// 5. User deletes proj-a-rule (now global) -> all 3 running threads get
	// the deletion revocation notice; idle thread does not.
	c.ok(nil, "memory", "rm", fmt.Sprintf("%d", projMem.Id))
	gotDelete := map[string]string{}
	for range 3 {
		select {
		case w := <-t3.sentCh:
			gotDelete[w.ThreadID] = w.Message
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for 3 delete revocation notifications; got %v", gotDelete)
		}
	}
	for _, tid := range []string{"thread-a-run", "thread-a-author", "thread-b-run"} {
		msg := gotDelete[tid]
		if !strings.Contains(msg, "was deleted (revoked)") || !strings.Contains(msg, "`proj-a-rule`") {
			t.Fatalf("thread %s delete revocation unexpected:\n%s", tid, msg)
		}
	}
	select {
	case w := <-t3.sentCh:
		t.Fatalf("unexpected extra delete notification: %+v", w)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestT3BridgePersistentAgentRosterAndDirectMessages(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.ok(nil, "project", "add", "proj-a")
	c.ok(nil, "project", "add", "proj-b")

	// Three T3-linked live sessions:
	// - thread-agent: the persistent agent (starts idle!)
	// - thread-running: another running thread in proj-b
	// - thread-idle: another idle thread in proj-a (must NOT receive roster updates)
	c.setenv("T3CODE_THREAD_ID", "thread-agent")
	c.ok(nil, "session", "start", "s-agent", "-p", "proj-a")

	c.setenv("T3CODE_THREAD_ID", "thread-running")
	c.ok(nil, "session", "start", "s-running", "-p", "proj-b")

	c.setenv("T3CODE_THREAD_ID", "thread-idle")
	c.ok(nil, "session", "start", "s-idle", "-p", "proj-a")
	c.setenv("T3CODE_THREAD_ID", "")

	t3 := newBridgeTestT3()
	t3.set("thread-agent", t3bridge.ThreadState{Exists: true, Status: "completed"})
	t3.set("thread-running", t3bridge.ThreadState{Exists: true, Status: "running"})
	t3.set("thread-idle", t3bridge.ThreadState{Exists: true, Status: "completed"})

	stateFile := filepath.Join(t.TempDir(), "t3-bridge-agent-state.json")
	store := &t3bridge.StateStore{Path: stateFile}

	bridge, err := t3bridge.New(t3bridge.Config{
		ControllerURL: c.ctrlSrv.URL,
		TokenFunc:     func(context.Context) (string, error) { return c.harness.Token(), nil },
		HTTPClient:    c.cli.stream,
		T3:            t3,
		State:         store,
		Debounce:      60 * time.Millisecond,
		PollInterval:  25 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("t3bridge.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("bridge.Run: %v", err)
		}
	}()

	c.eventually("question bridge connected", func() bool {
		var res struct {
			Count int `json:"count"`
		}
		if err := c.harness.DoJSON(context.Background(), c.doName, "GET", "/__test/inspect?kind=connectedQuestionBridges", nil, &res); err != nil {
			return false
		}
		return res.Count == 1
	})

	// 1. Register thread-agent as a persistent agent from s-agent ->
	//    thread-running (running) gets <persistent_agents_update>, while
	//    thread-idle (idle) and thread-agent (caller + idle) do not.
	c.setenv("T3CODE_THREAD_ID", "thread-agent")
	c.ok(nil, "agent", "set", "-s", "s-agent",
		"--name", "Storage Expert",
		"-d", "Owns CladeFS storage and ZFS pools.",
	)
	c.setenv("T3CODE_THREAD_ID", "")
	select {
	case w := <-t3.sentCh:
		if w.ThreadID != "thread-running" {
			t.Fatalf("expected roster update for thread-running, got %+v", w)
		}
		if !strings.Contains(w.Message, "<persistent_agents_update>") || !strings.Contains(w.Message, "`storage-expert`") || !strings.Contains(w.Message, "thread-agent") {
			t.Fatalf("unexpected roster update message:\n%s", w.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for persistent agent roster update")
	}
	select {
	case w := <-t3.sentCh:
		t.Fatalf("idle thread should not receive roster update: %+v", w)
	case <-time.After(180 * time.Millisecond):
	}

	// 2. Send a direct message to storage-expert while thread-agent is IDLE ->
	//    bridge MUST wake thread-agent and deliver the message!
	c.ok(nil, "agent", "send", "-s", "s-running", "storage-expert", "Can you inspect pool wear on ubu1?")
	select {
	case w := <-t3.sentCh:
		if w.ThreadID != "thread-agent" {
			t.Fatalf("expected direct message for thread-agent, got %+v", w)
		}
		if !strings.Contains(w.Message, "Can you inspect pool wear on ubu1?") || !strings.Contains(w.Message, "s-running") {
			t.Fatalf("unexpected direct agent message:\n%s", w.Message)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for direct agent message delivery")
	}

	// 3. A new T3 session takes over storage-expert while thread-agent is running ->
	//    thread-agent gets <your_persistent_identity_update> (taken over) and
	//    thread-running gets <persistent_agents_update> pointing to thread-agent-v2.
	t3.set("thread-agent", t3bridge.ThreadState{Exists: true, Status: "running"})
	t3.set("thread-agent-v2", t3bridge.ThreadState{Exists: true, Status: "running"})
	c.setenv("T3CODE_THREAD_ID", "thread-agent-v2")
	c.ok(nil, "session", "start", "s-agent-v2", "-p", "proj-a")
	c.ok(nil, "agent", "takeover", "-s", "s-agent-v2", "storage-expert", "--reason", "fresh session")
	c.setenv("T3CODE_THREAD_ID", "")
	gotTakeover := map[string]string{}
	for range 2 {
		select {
		case w := <-t3.sentCh:
			gotTakeover[w.ThreadID] = w.Message
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for 2 takeover notifications; got %v", gotTakeover)
		}
	}
	if !strings.Contains(gotTakeover["thread-agent"], "<your_persistent_identity_update>") || !strings.Contains(gotTakeover["thread-agent"], "has taken over your persistent agent identity") {
		t.Fatalf("unexpected displaced self notice:\n%s", gotTakeover["thread-agent"])
	}
	if !strings.Contains(gotTakeover["thread-running"], "<persistent_agents_update>") || !strings.Contains(gotTakeover["thread-running"], "thread-agent-v2") {
		t.Fatalf("unexpected other takeover notice:\n%s", gotTakeover["thread-running"])
	}

	// 4. Archive storage-expert externally -> thread-agent-v2 gets <your_persistent_identity_update>
	//    (cleared) and thread-running + thread-agent get <persistent_agents_update> (no longer active).
	c.ok(nil, "agent", "archive", "storage-expert", "--reason", "done")
	gotArchive := map[string]string{}
	for range 3 {
		select {
		case w := <-t3.sentCh:
			gotArchive[w.ThreadID] = w.Message
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for 3 archive notifications; got %v", gotArchive)
		}
	}
	if !strings.Contains(gotArchive["thread-agent-v2"], "<your_persistent_identity_update>") || !strings.Contains(gotArchive["thread-agent-v2"], "has been cleared") {
		t.Fatalf("unexpected self archive notice:\n%s", gotArchive["thread-agent-v2"])
	}
	if !strings.Contains(gotArchive["thread-running"], "<persistent_agents_update>") || !strings.Contains(gotArchive["thread-running"], "no longer active") {
		t.Fatalf("unexpected other archive notice:\n%s", gotArchive["thread-running"])
	}
}

func TestT3BridgeReviewSubmitWakesThreadWithControllerDO(t *testing.T) {
	t.Parallel()
	c, _, _ := reviewCluster(t)
	c.setenv("T3CODE_THREAD_ID", "thread-pr-owner")
	c.ok(nil, "session", "start", "pr-author")
	c.ok(nil, "review", "request", "-s", "pr-author", "--model", "gemini-4-neon", "--title", "Unified PR review wakeup")
	c.setenv("T3CODE_THREAD_ID", "")

	t3 := newBridgeTestT3()
	t3.set("thread-pr-owner", t3bridge.ThreadState{Exists: true, Status: "completed"})

	store := &t3bridge.StateStore{Path: filepath.Join(t.TempDir(), "review-e2e-state.json")}
	bridge, err := t3bridge.New(t3bridge.Config{
		ControllerURL: c.ctrlSrv.URL,
		TokenFunc:     func(context.Context) (string, error) { return c.harness.Token(), nil },
		HTTPClient:    c.cli.stream,
		T3:            t3,
		State:         store,
		Debounce:      5 * time.Second,
		PollInterval:  20 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("t3bridge.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	stop1 := func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("bridge.Run: %v", err)
		}
	}
	stopped := false
	defer func() {
		if !stopped {
			stop1()
		}
	}()

	c.eventually("question bridge connected", func() bool {
		var res struct {
			Count int `json:"count"`
		}
		if err := c.harness.DoJSON(context.Background(), c.doName, "GET", "/__test/inspect?kind=connectedQuestionBridges", nil, &res); err != nil {
			return false
		}
		return res.Count == 1
	})

	commentsJSON := `[{"path":"a.go","line_side":"additions","start_line":2,"end_line":4,"walkthrough_step":1,"text":"Rename helper for clarity."}]`
	c.ok(nil, "review", "submit", "1", "--as-user", "--verdict", "request_changes", "--comment", "Ready once this helper is renamed.", "--comments-json", commentsJSON)

	select {
	case w := <-t3.sentCh:
		if w.ThreadID != "thread-pr-owner" {
			t.Fatalf("wake thread = %q, want thread-pr-owner", w.ThreadID)
		}
		for _, want := range []string{
			"PR review feedback on **#1** (Request changes)",
			"Unified PR review wakeup",
			"Ready once this helper is renamed.",
			"`a.go:2-4` (step 1)",
			"Rename helper for clarity.",
		} {
			if !strings.Contains(w.Message, want) {
				t.Errorf("review wake message missing %q:\n%s", want, w.Message)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PR review wakeup on thread-pr-owner")
	}

	// Restart bridge with same persisted StateStore -> snapshot replay must NOT double-send.
	stopped = true
	stop1()

	t3Restart := newBridgeTestT3()
	t3Restart.set("thread-pr-owner", t3bridge.ThreadState{Exists: true, Status: "completed"})
	bridge2, err := t3bridge.New(t3bridge.Config{
		ControllerURL: c.ctrlSrv.URL,
		TokenFunc:     func(context.Context) (string, error) { return c.harness.Token(), nil },
		HTTPClient:    c.cli.stream,
		T3:            t3Restart,
		State:         store,
		Debounce:      40 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("t3bridge.New (restart): %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- bridge2.Run(ctx2) }()
	defer func() {
		cancel2()
		<-done2
	}()

	select {
	case w := <-t3Restart.sentCh:
		t.Fatalf("unexpected duplicate review notification after restart: %+v", w)
	case <-time.After(250 * time.Millisecond):
	}
}
