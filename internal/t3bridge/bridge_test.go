package t3bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/encoding/protojson"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

type sentWake struct {
	ThreadID string
	Message  string
	At       time.Time
}

type fakeT3 struct {
	mu           sync.Mutex
	states       map[string]ThreadState
	statusErr    map[string]error
	sendErr      map[string]error
	statusCalls  map[string]int
	sent         []sentWake
	onStatusCall func(threadID string, callNum int)
	sentCh       chan sentWake
	// sendReturns, when set, holds each SendMessage back from returning,
	// its message delivered, until it is closed.
	sendReturns chan struct{}
}

func newFakeT3() *fakeT3 {
	return &fakeT3{
		states:      map[string]ThreadState{},
		statusErr:   map[string]error{},
		sendErr:     map[string]error{},
		statusCalls: map[string]int{},
		sentCh:      make(chan sentWake, 32),
	}
}

func (f *fakeT3) setState(threadID string, st ThreadState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[threadID] = st
	delete(f.statusErr, threadID)
}

func (f *fakeT3) setStatusErr(threadID string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.statusErr, threadID)
	} else {
		f.statusErr[threadID] = err
	}
}

func (f *fakeT3) setSendErr(threadID string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.sendErr, threadID)
	} else {
		f.sendErr[threadID] = err
	}
}

func (f *fakeT3) statusCount(threadID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statusCalls[threadID]
}

func (f *fakeT3) sentList() []sentWake {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sentWake, len(f.sent))
	copy(out, f.sent)
	return out
}

func (f *fakeT3) ThreadStatus(_ context.Context, threadID string) (ThreadState, error) {
	f.mu.Lock()
	f.statusCalls[threadID]++
	callNum := f.statusCalls[threadID]
	cb := f.onStatusCall
	err := f.statusErr[threadID]
	st, ok := f.states[threadID]
	f.mu.Unlock()

	if cb != nil {
		cb(threadID, callNum)
	}
	if err != nil {
		return ThreadState{}, err
	}
	if !ok {
		return ThreadState{Exists: false}, nil
	}
	return st, nil
}

func (f *fakeT3) SendMessage(_ context.Context, threadID string, message string) error {
	f.mu.Lock()
	if err := f.sendErr[threadID]; err != nil {
		f.mu.Unlock()
		return err
	}
	w := sentWake{ThreadID: threadID, Message: message, At: time.Now()}
	f.sent = append(f.sent, w)
	returns := f.sendReturns
	f.mu.Unlock()
	f.sentCh <- w
	if returns != nil {
		<-returns
	}
	return nil
}

func (f *fakeT3) StartThread(context.Context, NewThread) (string, error) {
	return "", errors.New("fakeT3 starts no threads")
}

func waitSent(t *testing.T, f *fakeT3, timeout time.Duration) sentWake {
	t.Helper()
	select {
	case w := <-f.sentCh:
		return w
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for wake message", timeout)
		return sentWake{}
	}
}

func assertNoSent(t *testing.T, f *fakeT3, wait time.Duration) {
	t.Helper()
	select {
	case w := <-f.sentCh:
		t.Fatalf("unexpected wake message sent to %s:\n%s", w.ThreadID, w.Message)
	case <-time.After(wait):
	}
}

func answeredQ(id int32, rev int64, threadID, header, question string, picked []string, other, notes string) *pb.Question {
	return &pb.Question{
		Id:             id,
		Revision:       rev,
		State:          pb.QuestionState_QUESTION_STATE_ANSWERED,
		T3CodeThreadId: threadID,
		Prompt: &pb.Prompt{
			Header:   header,
			Question: question,
		},
		Answer: &pb.Answer{
			Picked: picked,
			Other:  other,
			Notes:  notes,
		},
	}
}

func dismissedQ(id int32, rev int64, threadID, header, question, reason string) *pb.Question {
	return &pb.Question{
		Id:             id,
		Revision:       rev,
		State:          pb.QuestionState_QUESTION_STATE_DISMISSED,
		T3CodeThreadId: threadID,
		Prompt: &pb.Prompt{
			Header:   header,
			Question: question,
		},
		Dismissed: &pb.Stamp{Reason: reason},
	}
}

func stateQ(id int32, rev int64, threadID string, state pb.QuestionState) *pb.Question {
	return &pb.Question{
		Id:             id,
		Revision:       rev,
		State:          state,
		T3CodeThreadId: threadID,
	}
}

func startTestBridge(t *testing.T, cfg Config) (*Bridge, context.Context, func()) {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatalf("New bridge: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- b.RunLoop(ctx)
	}()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("RunLoop error: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return b, ctx, stop
}

func TestBridgeDebounceCoalescesMultipleAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("t-1", ThreadState{Exists: true, Status: "completed"})
		store := &StateStore{Path: filepath.Join(t.TempDir(), "state.json")}

		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     80 * time.Millisecond,
			PollInterval: 20 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{Kind: EventSnapshot})
		q1 := answeredQ(10, 2, "t-1", "Store", "Which DB?", []string{"SQLite"}, "", "fast")
		q2 := dismissedQ(11, 2, "t-1", "Cache", "Add Redis?", "not needed")

		b.Enqueue(ctx, Event{Kind: EventUpdate, EventName: "answered", Questions: []*pb.Question{q1}})
		time.Sleep(35 * time.Millisecond)
		// Second answer arrives before debounce expires -> extends window and coalesces.
		b.Enqueue(ctx, Event{Kind: EventUpdate, EventName: "dismissed", Questions: []*pb.Question{q2}})

		w := waitSent(t, t3, 2*time.Second)
		if w.ThreadID != "t-1" {
			t.Fatalf("thread = %q, want t-1", w.ThreadID)
		}
		for _, want := range []string{
			"#10 (Store)",
			"SQLite",
			"fast",
			"#11 (Cache)",
			"Dismissed:",
			"not needed",
			"hotbed question ack 10 11",
		} {
			if !strings.Contains(w.Message, want) {
				t.Errorf("wake message missing %q:\n%s", want, w.Message)
			}
		}
		// Only one coalesced message was sent.
		assertNoSent(t, t3, 120*time.Millisecond)
		if calls := t3.statusCount("t-1"); calls != 1 {
			t.Fatalf("expected exactly 1 status check (no polling after notify), got %d", calls)
		}
	})
}

func TestBridgeWaitsUntilIdleAndStopsPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("t-busy", ThreadState{Exists: true, Status: "running"})
		store := &StateStore{Path: filepath.Join(t.TempDir(), "state.json")}

		busyTransitions := []ThreadState{
			{Exists: true, Status: "running"},
			{Exists: true, Status: "preparing"},
			{Exists: true, Status: "starting"},
			{Exists: true, Status: "queued"},
			{Exists: true, Status: "waiting"},
			{Exists: true, Status: "idle", PendingRequestCount: 1},
			{Exists: true, Status: "completed", ActiveRunID: "run-99"},
			{Exists: true, Status: "completed", PendingRequestCount: 0},
		}
		t3.onStatusCall = func(tid string, callNum int) {
			if tid != "t-busy" {
				return
			}
			if callNum < len(busyTransitions) {
				t3.setState("t-busy", busyTransitions[callNum])
			}
		}

		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     20 * time.Millisecond,
			PollInterval: 15 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{
			Kind: EventSnapshot,
			Questions: []*pb.Question{
				answeredQ(1, 2, "t-busy", "API", "Use Connect?", []string{"Yes"}, "", ""),
			},
		})

		w := waitSent(t, t3, 2*time.Second)
		if w.ThreadID != "t-busy" || !strings.Contains(w.Message, "hotbed question ack 1") {
			t.Fatalf("unexpected wake: %+v", w)
		}
		gotCalls := t3.statusCount("t-busy")
		if gotCalls < len(busyTransitions) {
			t.Fatalf("expected at least %d status polls through busy states, got %d", len(busyTransitions), gotCalls)
		}
		// Verify zero polling after notification completes.
		time.Sleep(80 * time.Millisecond)
		synctest.Wait()
		if after := t3.statusCount("t-busy"); after != gotCalls {
			t.Fatalf("continued polling after notification: before=%d after=%d", gotCalls, after)
		}
	})
}

func TestBridgeSuppressesWhenAckedWhileBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("t-ack", ThreadState{Exists: true, Status: "running"})
		store := &StateStore{Path: filepath.Join(t.TempDir(), "state.json")}

		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     20 * time.Millisecond,
			PollInterval: 15 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{
			Kind: EventSnapshot,
			Questions: []*pb.Question{
				answeredQ(20, 2, "t-ack", "Port", "Which port?", []string{"8080"}, "", ""),
			},
		})

		// Advance fake clock past debounce so at least one busy status check occurs.
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		if t3.statusCount("t-ack") == 0 {
			t.Fatal("expected at least one busy status check before ack")
		}

		// Agent polls & acks question 20 during its busy turn, then thread becomes idle.
		b.Enqueue(ctx, Event{
			Kind:      EventUpdate,
			EventName: "handled",
			Questions: []*pb.Question{stateQ(20, 3, "t-ack", pb.QuestionState_QUESTION_STATE_HANDLED)},
		})
		synctest.Wait()
		t3.setState("t-ack", ThreadState{Exists: true, Status: "completed"})

		assertNoSent(t, t3, 120*time.Millisecond)
		callsAfterAck := t3.statusCount("t-ack")
		time.Sleep(80 * time.Millisecond)
		synctest.Wait()
		if t3.statusCount("t-ack") != callsAfterAck {
			t.Fatalf("expected zero polling after ack, got %d -> %d", callsAfterAck, t3.statusCount("t-ack"))
		}
	})
}

func TestBridgeSuppressesWhenAckedInFlightDuringStatusCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("t-race", ThreadState{Exists: true, Status: "completed"})
		store := &StateStore{Path: filepath.Join(t.TempDir(), "state.json")}

		inStatus := make(chan struct{}, 1)
		releaseStatus := make(chan struct{})
		t3.onStatusCall = func(tid string, _ int) {
			if tid == "t-race" {
				inStatus <- struct{}{}
				<-releaseStatus
			}
		}

		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     15 * time.Millisecond,
			PollInterval: 15 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{
			Kind: EventSnapshot,
			Questions: []*pb.Question{
				answeredQ(25, 2, "t-race", "Race", "Check race?", []string{"Yes"}, "", ""),
			},
		})

		select {
		case <-inStatus:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for ThreadStatus call")
		}

		// Ack arrives while ThreadStatus is in flight.
		b.Enqueue(ctx, Event{
			Kind:      EventUpdate,
			EventName: "handled",
			Questions: []*pb.Question{stateQ(25, 3, "t-race", pb.QuestionState_QUESTION_STATE_HANDLED)},
		})
		synctest.Wait()
		close(releaseStatus)

		assertNoSent(t, t3, 120*time.Millisecond)
	})
}

func TestBridgeSuppressesReopenedAndDeletedQuestions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("t-rd", ThreadState{Exists: true, Status: "completed"})
		store := &StateStore{Path: filepath.Join(t.TempDir(), "state.json")}

		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     60 * time.Millisecond,
			PollInterval: 20 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{
			Kind: EventSnapshot,
			Questions: []*pb.Question{
				answeredQ(30, 2, "t-rd", "Q1", "First?", []string{"A"}, "", ""),
				answeredQ(31, 2, "t-rd", "Q2", "Second?", []string{"B"}, "", ""),
			},
		})
		time.Sleep(15 * time.Millisecond)
		b.Enqueue(ctx, Event{
			Kind:      EventUpdate,
			EventName: "reopened",
			Questions: []*pb.Question{stateQ(30, 3, "t-rd", pb.QuestionState_QUESTION_STATE_OPEN)},
		})
		b.Enqueue(ctx, Event{
			Kind:      EventUpdate,
			EventName: "deleted",
			Questions: []*pb.Question{stateQ(31, 3, "t-rd", pb.QuestionState_QUESTION_STATE_DELETED)},
		})

		assertNoSent(t, t3, 150*time.Millisecond)
	})
}

func TestBridgeRevisionUpdatesAndRestartIdempotency(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "t3-bridge-state.json")
	store := &StateStore{Path: stateFile}

	// First bridge run: notifies Q40@rev2 and persists state.
	t3a := newFakeT3()
	t3a.setState("t-rev", ThreadState{Exists: true, Status: "completed"})
	b1, ctx1, stop1 := startTestBridge(t, Config{
		T3:           t3a,
		State:        store,
		Debounce:     15 * time.Millisecond,
		PollInterval: 15 * time.Millisecond,
	})

	q40v2 := answeredQ(40, 2, "t-rev", "Style", "Tabs or spaces?", []string{"Tabs"}, "", "")
	b1.Enqueue(ctx1, Event{Kind: EventSnapshot, Questions: []*pb.Question{q40v2}})
	w1 := waitSent(t, t3a, time.Second)
	if !strings.Contains(w1.Message, "Tabs") {
		t.Fatalf("first wake missing Tabs:\n%s", w1.Message)
	}
	stop1()

	// Second bridge run (simulating restart + reconnect snapshot with same rev2): MUST NOT double-notify.
	t3b := newFakeT3()
	t3b.setState("t-rev", ThreadState{Exists: true, Status: "completed"})
	b2, ctx2, _ := startTestBridge(t, Config{
		T3:           t3b,
		State:        store,
		Debounce:     15 * time.Millisecond,
		PollInterval: 15 * time.Millisecond,
	})
	b2.Enqueue(ctx2, Event{Kind: EventSnapshot, Questions: []*pb.Question{q40v2}})
	assertNoSent(t, t3b, 100*time.Millisecond)
	if t3b.statusCount("t-rev") != 0 {
		t.Fatalf("expected 0 status checks for already-notified rev2, got %d", t3b.statusCount("t-rev"))
	}

	// User revises answer to rev3 -> MUST trigger a new notification.
	q40v3 := answeredQ(40, 3, "t-rev", "Style", "Tabs or spaces?", []string{"Spaces"}, "", "changed my mind")
	b2.Enqueue(ctx2, Event{Kind: EventUpdate, EventName: "answered", Questions: []*pb.Question{q40v3}})
	w2 := waitSent(t, t3b, time.Second)
	if !strings.Contains(w2.Message, "Spaces") || !strings.Contains(w2.Message, "changed my mind") {
		t.Fatalf("revised wake missing updated answer:\n%s", w2.Message)
	}

	// New question Q41 on the same thread (while Q40@rev3 is still unacked in outbox) -> notifies ONLY Q41.
	q41v2 := answeredQ(41, 2, "t-rev", "Lint", "Run linter?", []string{"Yes"}, "", "")
	b2.Enqueue(ctx2, Event{Kind: EventUpdate, EventName: "answered", Questions: []*pb.Question{q41v2}})
	w3 := waitSent(t, t3b, time.Second)
	if !strings.Contains(w3.Message, "#41") || strings.Contains(w3.Message, "#40") {
		t.Fatalf("expected wake for only #41, got:\n%s", w3.Message)
	}
}

// A wake message delivered as the bridge stops is recorded all the same:
// the next bridge, from the same state, does not send it again.
func TestBridgeRecordsAWakeSentAsItStops(t *testing.T) {
	store := &StateStore{Path: filepath.Join(t.TempDir(), "t3-bridge-state.json")}
	t3 := newFakeT3()
	t3.setState("t-stop", ThreadState{Exists: true, Status: "completed"})
	t3.sendReturns = make(chan struct{})
	b, ctx, stop := startTestBridge(t, Config{
		T3:           t3,
		State:        store,
		Debounce:     time.Millisecond,
		PollInterval: time.Millisecond,
	})
	q := answeredQ(50, 2, "t-stop", "Ship", "Ship it?", []string{"Yes"}, "", "")
	b.Enqueue(ctx, Event{Kind: EventSnapshot, Questions: []*pb.Question{q}})
	waitSent(t, t3, time.Second)

	// The bridge is told to stop while the message's send has yet to return.
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	<-ctx.Done()
	close(t3.sendReturns)
	<-stopped

	got, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := map[int32]int64{50: 2}; !maps.Equal(got, want) {
		t.Fatalf("persisted notified = %v, want %v", got, want)
	}
}

func TestBridgeSkipsUnknownLocalThread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		// t-remote is NOT registered in fakeT3 -> Exists: false.
		store := &StateStore{Path: filepath.Join(t.TempDir(), "state.json")}

		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     15 * time.Millisecond,
			PollInterval: 15 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{
			Kind: EventSnapshot,
			Questions: []*pb.Question{
				answeredQ(50, 2, "t-remote", "Other", "On another machine?", []string{"Yes"}, "", ""),
			},
		})

		assertNoSent(t, t3, 120*time.Millisecond)
		if calls := t3.statusCount("t-remote"); calls != 1 {
			t.Fatalf("expected exactly 1 status check for unknown local thread (no polling), got %d", calls)
		}
	})
}

func TestBridgeRetriesTransientT3ServerErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setStatusErr("t-err", errors.New("No running T3 Code server"))
		store := &StateStore{Path: filepath.Join(t.TempDir(), "state.json")}

		b, ctx, _ := startTestBridge(t, Config{
			T3:              t3,
			State:           store,
			Debounce:        15 * time.Millisecond,
			PollInterval:    20 * time.Millisecond,
			MaxErrorBackoff: 40 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{
			Kind: EventSnapshot,
			Questions: []*pb.Question{
				answeredQ(60, 2, "t-err", "Retry", "Server back?", []string{"Yes"}, "", ""),
			},
		})

		// Advance fake clock past debounce (15ms) and multiple retry backoffs (<=40ms).
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if t3.statusCount("t-err") < 2 {
			t.Fatalf("expected retries on T3 error, got %d calls", t3.statusCount("t-err"))
		}

		// Server starts up and thread is idle -> bridge delivers.
		t3.setState("t-err", ThreadState{Exists: true, Status: "completed"})
		w := waitSent(t, t3, time.Second)
		if w.ThreadID != "t-err" || !strings.Contains(w.Message, "hotbed question ack 60") {
			t.Fatalf("unexpected wake after recovery: %+v", w)
		}
	})
}

func TestBridgeEndToEndWebSocketReconnectAndIdempotency(t *testing.T) {
	var connCount atomic.Int32
	var mu sync.Mutex
	var activeConn *websocket.Conn

	q1 := answeredQ(70, 2, "t-ws", "WS", "Reconnect works?", []string{"Yes"}, "", "")
	q1Raw, err := protojson.Marshal(q1)
	if err != nil {
		t.Fatalf("marshal q1: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/questions" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-tok" {
			http.Error(w, "unauthorized", http.StatusForbidden)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()

		n := connCount.Add(1)
		mu.Lock()
		activeConn = c
		mu.Unlock()

		// Send initial snapshot with q1 on every connect (testing reconnect idempotency).
		snap, _ := json.Marshal(map[string]any{
			"type":      "snapshot",
			"questions": []json.RawMessage{q1Raw},
		})
		_ = c.Write(r.Context(), websocket.MessageText, snap)

		if n == 2 {
			// On second connection, also push a new question q2.
			q2 := answeredQ(71, 2, "t-ws", "WS2", "Second after reconnect?", []string{"Yep"}, "", "")
			q2Raw, _ := protojson.Marshal(q2)
			upd, _ := json.Marshal(map[string]any{
				"type":      "update",
				"event":     "answered",
				"questions": []json.RawMessage{q2Raw},
			})
			_ = c.Write(r.Context(), websocket.MessageText, upd)
		}

		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if string(data) == "ping" {
				_ = c.Write(r.Context(), websocket.MessageText, []byte("pong"))
			}
		}
	}))
	defer srv.Close()

	t3 := newFakeT3()
	t3.setState("t-ws", ThreadState{Exists: true, Status: "completed"})
	store := &StateStore{Path: filepath.Join(t.TempDir(), "ws-state.json")}

	bridge, err := New(Config{
		ControllerURL: srv.URL,
		TokenFunc:     func(context.Context) (string, error) { return "test-tok", nil },
		HTTPClient:    srv.Client(),
		T3:            t3,
		State:         store,
		Debounce:      20 * time.Millisecond,
		PollInterval:  15 * time.Millisecond,
		PingInterval:  100 * time.Millisecond,
		ReadTimeout:   500 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	// First connection delivers q1.
	w1 := waitSent(t, t3, 2*time.Second)
	if !strings.Contains(w1.Message, "#70") {
		t.Fatalf("expected #70 in first wake:\n%s", w1.Message)
	}

	// Force disconnect on server to trigger backoff + reconnect + snapshot resync.
	mu.Lock()
	c := activeConn
	mu.Unlock()
	if c != nil {
		_ = c.Close(websocket.StatusGoingAway, "simulated drop")
	}

	// Second connection sends snapshot(q1) + update(q2); bridge must NOT re-notify q1, only q2!
	w2 := waitSent(t, t3, 5*time.Second)
	if !strings.Contains(w2.Message, "#71") || strings.Contains(w2.Message, "#70") {
		t.Fatalf("expected only #71 after reconnect, got:\n%s", w2.Message)
	}
	assertNoSent(t, t3, 120*time.Millisecond)
}

func TestCLIClientWrapper(t *testing.T) {
	dir := t.TempDir()
	sentFile := filepath.Join(dir, "sent.txt")
	script := filepath.Join(dir, "fake-t3")
	src := `#!/bin/sh
if [ "$1" = "thread" ] && [ "$2" = "show" ]; then
  tid="$3"
  case "$tid" in
    idle-thread)
      echo '{"thread":{"threadId":"idle-thread","link":"https://app.t3.codes/threads/env-1/idle-thread","status":"completed","activeRunId":null,"pendingRequestCount":0,"blockedOnThreadWait":false,"archived":false,"settled":false,"pendingBackgroundTasks":[]},"messages":[],"error":null}'
      exit 0
      ;;
    busy-thread)
      echo '{"thread":{"threadId":"busy-thread","status":"running","activeRunId":"run-1","pendingRequestCount":1,"blockedOnThreadWait":false,"archived":false,"settled":false,"pendingBackgroundTasks":[]},"messages":[],"error":null}'
      exit 0
      ;;
    waiting-bg-thread)
      echo '{"thread":{"threadId":"waiting-bg-thread","status":"waiting","activeRunId":null,"pendingRequestCount":0,"blockedOnThreadWait":false,"archived":false,"settled":false,"pendingBackgroundTasks":[{"id":"bg-1"}]},"messages":[],"error":null}'
      exit 0
      ;;
    settled-thread)
      echo '{"thread":{"threadId":"settled-thread","status":"completed","activeRunId":null,"pendingRequestCount":0,"blockedOnThreadWait":false,"archived":false,"settled":true,"pendingBackgroundTasks":[]},"messages":[],"error":null}'
      exit 0
      ;;
    missing-thread)
      echo "Thread missing-thread is no longer available. Thread ids belong to one environment." >&2
      exit 1
      ;;
    down-thread)
      echo "No running T3 Code server uses /tmp/x. Start T3 Code, then retry." >&2
      exit 1
      ;;
  esac
fi
if [ "$1" = "thread" ] && [ "$2" = "start" ]; then
  if [ "$7" = "/down" ]; then
    echo "No running T3 Code server uses /tmp/x. Start T3 Code, then retry." >&2
    exit 1
  fi
  echo "$@" > "` + sentFile + `"
  cat >> "` + sentFile + `"
  echo '{"threadId":"new-thread","runId":"run-1"}'
  exit 0
fi
if [ "$1" = "thread" ] && [ "$2" = "send" ]; then
  cat > "` + sentFile + `"
  echo '{"ok":true}'
  exit 0
fi
exit 2
`
	if err := os.WriteFile(script, []byte(src), 0o755); err != nil {
		t.Fatalf("write fake t3: %v", err)
	}

	cli := &CLIClient{Binary: script}
	ctx := context.Background()

	st, err := cli.ThreadStatus(ctx, "idle-thread")
	if err != nil || !st.Exists || st.IsBusy() || st.IsRunning() || st.Link != "https://app.t3.codes/threads/env-1/idle-thread" {
		t.Fatalf("idle-thread = (%+v, %v), want exists+idle with its link", st, err)
	}

	st, err = cli.ThreadStatus(ctx, "busy-thread")
	if err != nil || !st.Exists || !st.IsBusy() || !st.IsRunning() || st.PendingRequestCount != 1 {
		t.Fatalf("busy-thread = (%+v, %v), want exists+busy+running", st, err)
	}

	st, err = cli.ThreadStatus(ctx, "waiting-bg-thread")
	if err != nil || !st.Exists || !st.IsBusy() || !st.IsRunning() || st.PendingBackgroundTasks != 1 {
		t.Fatalf("waiting-bg-thread = (%+v, %v), want exists+running with 1 bg task", st, err)
	}

	st, err = cli.ThreadStatus(ctx, "settled-thread")
	if err != nil || !st.Exists || !st.Settled || st.IsRunning() {
		t.Fatalf("settled-thread = (%+v, %v), want exists+settled+not running", st, err)
	}

	st, err = cli.ThreadStatus(ctx, "missing-thread")
	if err != nil || st.Exists {
		t.Fatalf("missing-thread = (%+v, %v), want Exists=false, err=nil", st, err)
	}

	if _, err := cli.ThreadStatus(ctx, "down-thread"); err == nil {
		t.Fatal("down-thread expected transient error, got nil")
	}

	if err := cli.SendMessage(ctx, "idle-thread", "hello from bridge\n"); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	got, err := os.ReadFile(sentFile)
	if err != nil {
		t.Fatalf("read sent file: %v", err)
	}
	if string(got) != "hello from bridge\n" {
		t.Fatalf("sent stdin = %q, want %q", string(got), "hello from bridge\n")
	}

	id, err := cli.StartThread(ctx, NewThread{
		ProjectDir: "/src/app", Base: "origin/main", Title: "nightly-failed", Message: "look",
		Provider: "codex", Model: "m", Options: []string{"effort=high"},
	})
	if err != nil || id != "new-thread" {
		t.Fatalf("StartThread = %q, %v", id, err)
	}
	got, _ = os.ReadFile(sentFile)
	want := "thread start --title nightly-failed --worktree origin/main --provider codex --model m --option effort=high /src/app - --json\nlook"
	if string(got) != want {
		t.Errorf("t3 was given %q, want %q", got, want)
	}
	if _, err := cli.StartThread(ctx, NewThread{ProjectDir: "/down", Base: "main", Title: "x"}); !errors.Is(err, ErrT3NotRunning) {
		t.Errorf("StartThread with no server = %v, want ErrT3NotRunning", err)
	}
}

func TestFormatWakeMessage(t *testing.T) {
	q1 := answeredQ(5, 2, "t1", "Auth", "Which auth?", []string{"WorkOS", "API Token"}, "custom", "use org tokens")
	msg := FormatWakeMessage([]*pb.Question{q1})
	for _, want := range []string{
		"Your Hotbed question was answered:",
		"#5 (Auth)",
		"Which auth?",
		"**Picked:** WorkOS, API Token",
		"**Other:** custom",
		"**Notes:** use org tokens",
		"`hotbed question ack 5`",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("single answered message missing %q:\n%s", want, msg)
		}
	}

	q2 := dismissedQ(3, 2, "t1", "Skip", "Do this?", "")
	msg2 := FormatWakeMessage([]*pb.Question{q2})
	if !strings.Contains(msg2, "question was dismissed:") || !strings.Contains(msg2, "(no reason given)") || !strings.Contains(msg2, "`hotbed question ack 3`") {
		t.Errorf("single dismissed message unexpected:\n%s", msg2)
	}
}

func TestBridgeDeliversExternalInterventionImmediatelyAndDeduplicatesAcrossRestart(t *testing.T) {
	t3 := newFakeT3()
	t3.setState("t-iv", ThreadState{Exists: true, Status: "completed"})
	storePath := filepath.Join(t.TempDir(), "iv-state.json")
	store := &StateStore{Path: storePath}

	// Serve one intervention frame over /ws/questions and verify end-to-end WS
	// parsing, immediate wake (well under the 2s question debounce), and state
	// persistence.
	var conns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		conns.Add(1)
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"snapshot","questions":[]}`))
		frame, _ := json.Marshal(map[string]any{
			"type": "intervention",
			"intervention": map[string]any{
				"commandId":      "2unymhaqoe",
				"seq":            1,
				"kind":           "stop",
				"sessionId":      "serene-skink",
				"t3codeThreadId": "t-iv",
				"argv":           "cargo test -p cladefs",
				"by":             "ramon@mac",
				"comment":        "taking too long; run just unit tests",
				"diagnosed":      true,
				"at":             1795738800000,
			},
		})
		_ = c.Write(r.Context(), websocket.MessageText, frame)
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if string(data) == "ping" {
				_ = c.Write(r.Context(), websocket.MessageText, []byte("pong"))
			}
		}
	}))
	defer srv.Close()

	bridge1, err := New(Config{
		ControllerURL: srv.URL,
		TokenFunc:     func(context.Context) (string, error) { return "test-tok", nil },
		HTTPClient:    srv.Client(),
		T3:            t3,
		State:         store,
		Debounce:      2 * time.Second, // interventions must bypass this debounce
		PollInterval:  15 * time.Millisecond,
		PingInterval:  100 * time.Millisecond,
		ReadTimeout:   500 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New bridge1: %v", err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	start := time.Now()
	go func() { done1 <- bridge1.Run(ctx1) }()

	w := waitSent(t, t3, 1*time.Second)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("intervention wake took %s, expected immediate delivery bypassing 2s debounce", elapsed)
	}
	for _, want := range []string{
		"2unymhaqoe",
		"ramon@mac",
		"taking too long; run just unit tests",
		"hotbed diagnostics 2unymhaqoe",
		"hotbed output 2unymhaqoe",
	} {
		if !strings.Contains(w.Message, want) {
			t.Errorf("intervention wake missing %q:\n%s", want, w.Message)
		}
	}
	cancel1()
	<-done1

	// Restart a second bridge using the same StateStore: replaying the same
	// intervention (commandId + seq) must NOT re-send it.
	bridge2, err := New(Config{
		ControllerURL: srv.URL,
		TokenFunc:     func(context.Context) (string, error) { return "test-tok", nil },
		HTTPClient:    srv.Client(),
		T3:            t3,
		State:         &StateStore{Path: storePath},
		Debounce:      20 * time.Millisecond,
		PollInterval:  15 * time.Millisecond,
		PingInterval:  100 * time.Millisecond,
		ReadTimeout:   500 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New bridge2: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- bridge2.Run(ctx2) }()
	defer func() {
		cancel2()
		<-done2
	}()
	assertNoSent(t, t3, 200*time.Millisecond)
}

func memoryNotice(id int32, rev int64, slug, project, summary, event string, supersedes []int32, targets ...*pb.MemoryBridgeTarget) *pb.MemoryBridgeNotice {
	scope := pb.MemoryScope_MEMORY_SCOPE_GLOBAL
	if project != "" {
		scope = pb.MemoryScope_MEMORY_SCOPE_PROJECT
	}
	return &pb.MemoryBridgeNotice{
		Memory: &pb.MemoryIndexEntry{
			Id:        id,
			Slug:      slug,
			Scope:     scope,
			Project:   project,
			Summary:   summary,
			Revision:  rev,
			UpdatedAt: 1796400000000,
		},
		Targets:       targets,
		Event:         event,
		SupersedesIds: supersedes,
	}
}

func TestBridgeNotifiesRunningThreadsForMemoriesAndSkipsNonRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("t-running", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-1"})
		t3.setState("t-waiting-bg", ThreadState{Exists: true, Status: "waiting", PendingBackgroundTasks: 2})
		t3.setState("t-idle", ThreadState{Exists: true, Status: "completed"})
		t3.setState("t-archived", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-2", Archived: true})
		t3.setState("t-settled", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-3", Settled: true})
		// t-remote is not registered -> Exists: false.

		store := &StateStore{Path: filepath.Join(t.TempDir(), "mem-state.json")}
		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     25 * time.Millisecond,
			PollInterval: 15 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{Kind: EventSnapshot})
		b.Enqueue(ctx, Event{
			Kind: EventMemory,
			Memory: memoryNotice(
				90, 1, "no-mac-tests", "", "Never run tests in the Mac shell.", "created", []int32{12},
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-running", Ref: "no-mac-tests"},
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-waiting-bg", Ref: "global/no-mac-tests"},
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-idle", Ref: "no-mac-tests"},
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-archived", Ref: "no-mac-tests"},
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-settled", Ref: "no-mac-tests"},
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-remote", Ref: "no-mac-tests"},
			),
		})

		got := map[string]string{}
		for range 2 {
			w := waitSent(t, t3, 2*time.Second)
			got[w.ThreadID] = w.Message
		}
		assertNoSent(t, t3, 150*time.Millisecond)

		if msg, ok := got["t-running"]; !ok {
			t.Fatalf("expected t-running to be notified; got %v", got)
		} else {
			for _, want := range []string{
				"A new memory was added",
				"`no-mac-tests`",
				"(global, #90, supersedes #12)",
				"Never run tests in the Mac shell.",
				"`hotbed memory get no-mac-tests`",
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("t-running message missing %q:\n%s", want, msg)
				}
			}
		}

		if msg, ok := got["t-waiting-bg"]; !ok {
			t.Fatalf("expected t-waiting-bg to be notified; got %v", got)
		} else if !strings.Contains(msg, "`hotbed memory get global/no-mac-tests`") {
			t.Errorf("t-waiting-bg message missing qualified ref:\n%s", msg)
		}
	})
}

func TestBridgeMemoryCoalescesAndDeduplicatesAcrossRestart(t *testing.T) {
	t3 := newFakeT3()
	t3.setState("t-mem-ws", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-9"})
	storePath := filepath.Join(t.TempDir(), "mem-ws-state.json")

	n1 := memoryNotice(101, 1, "rule-one", "", "First rule.", "created", nil,
		&pb.MemoryBridgeTarget{T3CodeThreadId: "t-mem-ws", Ref: "rule-one"},
	)
	n2 := memoryNotice(102, 1, "rule-two", "hotbed", "Second rule.", "created", nil,
		&pb.MemoryBridgeTarget{T3CodeThreadId: "t-mem-ws", Ref: "hotbed/rule-two"},
	)
	n1Raw, err := protojson.Marshal(n1)
	if err != nil {
		t.Fatalf("marshal n1: %v", err)
	}
	n2Raw, err := protojson.Marshal(n2)
	if err != nil {
		t.Fatalf("marshal n2: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"snapshot","questions":[]}`))
		for _, raw := range []json.RawMessage{n1Raw, n2Raw} {
			frame, _ := json.Marshal(map[string]any{"type": "memory", "memory": raw})
			_ = c.Write(r.Context(), websocket.MessageText, frame)
		}
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if string(data) == "ping" {
				_ = c.Write(r.Context(), websocket.MessageText, []byte("pong"))
			}
		}
	}))
	defer srv.Close()

	runBridge := func() (*Bridge, context.CancelFunc, chan error) {
		br, err := New(Config{
			ControllerURL: srv.URL,
			TokenFunc:     func(context.Context) (string, error) { return "test-tok", nil },
			HTTPClient:    srv.Client(),
			T3:            t3,
			State:         &StateStore{Path: storePath},
			Debounce:      50 * time.Millisecond,
			PollInterval:  15 * time.Millisecond,
			PingInterval:  100 * time.Millisecond,
			ReadTimeout:   500 * time.Millisecond,
			Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatalf("New bridge: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- br.Run(ctx) }()
		return br, cancel, done
	}

	_, cancel1, done1 := runBridge()
	w := waitSent(t, t3, 2*time.Second)
	if w.ThreadID != "t-mem-ws" {
		t.Fatalf("thread = %q, want t-mem-ws", w.ThreadID)
	}
	for _, want := range []string{
		"2 new memories apply to this session:",
		"`rule-one`",
		"`hotbed/rule-two`",
		"`hotbed memory get rule-one hotbed/rule-two`",
	} {
		if !strings.Contains(w.Message, want) {
			t.Errorf("coalesced memory message missing %q:\n%s", want, w.Message)
		}
	}
	assertNoSent(t, t3, 120*time.Millisecond)
	cancel1()
	<-done1

	// Restarting with the same StateStore must NOT re-notify the replayed frames.
	_, cancel2, done2 := runBridge()
	defer func() {
		cancel2()
		<-done2
	}()
	assertNoSent(t, t3, 200*time.Millisecond)
}

func TestBridgeMemoryAndQuestionCoexistOnBusyThread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("t-both", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-both"})
		store := &StateStore{Path: filepath.Join(t.TempDir(), "both-state.json")}

		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     25 * time.Millisecond,
			PollInterval: 20 * time.Millisecond,
		})

		b.Enqueue(ctx, Event{
			Kind: EventSnapshot,
			Questions: []*pb.Question{
				answeredQ(88, 2, "t-both", "DB", "Use SQLite?", []string{"Yes"}, "", ""),
			},
		})
		b.Enqueue(ctx, Event{
			Kind: EventMemory,
			Memory: memoryNotice(
				105, 1, "hot-rule", "hotbed", "Check this right away.", "promoted", nil,
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-both", Ref: "hot-rule"},
			),
		})

		// Memory must be delivered while the thread is still running, without leaking the question.
		w1 := waitSent(t, t3, 2*time.Second)
		if !strings.Contains(w1.Message, "promoted to global") || !strings.Contains(w1.Message, "hot-rule") {
			t.Fatalf("expected memory notice while busy, got:\n%s", w1.Message)
		}
		if strings.Contains(w1.Message, "#88") {
			t.Fatalf("memory notice should not include question #88 while busy:\n%s", w1.Message)
		}

		// Question still waits for idle.
		assertNoSent(t, t3, 100*time.Millisecond)
		t3.setState("t-both", ThreadState{Exists: true, Status: "completed"})

		w2 := waitSent(t, t3, 2*time.Second)
		if !strings.Contains(w2.Message, "#88") || !strings.Contains(w2.Message, "hotbed question ack 88") {
			t.Fatalf("expected question #88 after idle, got:\n%s", w2.Message)
		}
		assertNoSent(t, t3, 100*time.Millisecond)
	})
}

func TestFormatMemoryMessage(t *testing.T) {
	cases := []struct {
		event     string
		reason    string
		want      string
		forbidGet bool
	}{
		{"created", "", "A new memory was added", false},
		{"promoted", "", "promoted to global", false},
		{"moved", "", "moved to this project", false},
		{"restored", "", "was restored", false},
		{"archived", "bug fixed", "was archived (revoked)", true},
		{"deleted", "", "was deleted (revoked)", true},
		{"unscoped", "", "no longer applies to this session's project", true},
		{"superseded", "", "was superseded and no longer applies here", true},
	}
	for _, tc := range cases {
		msg := FormatMemoryMessage([]*MemoryDelivery{{
			ThreadID: "t1",
			Ref:      "my-slug",
			Event:    tc.event,
			Reason:   tc.reason,
			Memory:   &pb.MemoryIndexEntry{Id: 7, Slug: "my-slug", Project: "hotbed", Summary: "Use this."},
		}})
		if !strings.Contains(msg, tc.want) {
			t.Errorf("event=%q: missing %q in:\n%s", tc.event, tc.want, msg)
		}
		if tc.reason != "" && !strings.Contains(msg, "**Reason:** "+tc.reason) {
			t.Errorf("event=%q: missing reason in:\n%s", tc.event, msg)
		}
		if tc.forbidGet && strings.Contains(msg, "hotbed memory get") {
			t.Errorf("event=%q: revocation should not suggest memory get:\n%s", tc.event, msg)
		}
	}

	// Mixed revocation + addition in one batch renders both sections cleanly.
	mixed := FormatMemoryMessage([]*MemoryDelivery{
		{
			ThreadID: "t1",
			Ref:      "old-rule",
			Event:    "archived",
			Reason:   "obsolete",
			Memory:   &pb.MemoryIndexEntry{Id: 5, Slug: "old-rule", Summary: "Old summary."},
		},
		{
			ThreadID: "t1",
			Ref:      "new-rule",
			Event:    "created",
			Memory:   &pb.MemoryIndexEntry{Id: 9, Slug: "new-rule", Summary: "New summary."},
		},
	})
	for _, want := range []string{"was archived (revoked)", "**Reason:** obsolete", "---", "A new memory was added", "`hotbed memory get new-rule`"} {
		if !strings.Contains(mixed, want) {
			t.Errorf("mixed message missing %q:\n%s", want, mixed)
		}
	}

	// Agent-scoped memory notices label scope as agent:<slug> and use agent-memory wording.
	agentAdded := FormatMemoryMessage([]*MemoryDelivery{{
		ThreadID: "t1",
		Ref:      "gc-notes",
		Event:    "created",
		Memory: &pb.MemoryIndexEntry{
			Id:        11,
			Slug:      "gc-notes",
			Scope:     pb.MemoryScope_MEMORY_SCOPE_AGENT,
			AgentId:   1,
			AgentSlug: "storage-expert",
			Summary:   "GC invariants.",
		},
	}})
	for _, want := range []string{"A new persistent agent memory was added for you", "(agent:storage-expert, #11)", "`hotbed memory get gc-notes`"} {
		if !strings.Contains(agentAdded, want) {
			t.Errorf("agent added message missing %q:\n%s", want, agentAdded)
		}
	}
}

func TestBridgeMemoryRevocationAndDebounceCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t3 := newFakeT3()
		t3.setState("t-rev", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-rev"})
		store := &StateStore{Path: filepath.Join(t.TempDir(), "rev-state.json")}

		b, ctx, _ := startTestBridge(t, Config{
			T3:           t3,
			State:        store,
			Debounce:     60 * time.Millisecond,
			PollInterval: 15 * time.Millisecond,
		})
		b.Enqueue(ctx, Event{Kind: EventSnapshot})

		// 1. Add memory #200 at rev=1, let it deliver, then DELETE #200 at the SAME
		// rev=1 (delete does not bump revision) -> deletion MUST still be delivered.
		b.Enqueue(ctx, Event{
			Kind: EventMemory,
			Memory: memoryNotice(200, 1, "temp-rule", "", "Temporary workaround.", "created", nil,
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-rev", Ref: "temp-rule"},
			),
		})
		w1 := waitSent(t, t3, 2*time.Second)
		if !strings.Contains(w1.Message, "A new memory was added") || !strings.Contains(w1.Message, "`temp-rule`") {
			t.Fatalf("expected add notice, got:\n%s", w1.Message)
		}

		b.Enqueue(ctx, Event{
			Kind: EventMemory,
			Memory: memoryNotice(200, 1, "temp-rule", "", "Temporary workaround.", "deleted", nil,
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-rev", Ref: "temp-rule"},
			),
		})
		w2 := waitSent(t, t3, 2*time.Second)
		if !strings.Contains(w2.Message, "was deleted (revoked)") || !strings.Contains(w2.Message, "Do not follow this memory anymore") {
			t.Fatalf("expected delete revocation notice, got:\n%s", w2.Message)
		}

		// 2. Create #201 then immediately archive #201 within the debounce window ->
		// they cancel each other out cleanly (zero messages sent).
		b.Enqueue(ctx, Event{
			Kind: EventMemory,
			Memory: memoryNotice(201, 1, "typo-rule", "", "Mistake.", "created", nil,
				&pb.MemoryBridgeTarget{T3CodeThreadId: "t-rev", Ref: "typo-rule"},
			),
		})
		time.Sleep(15 * time.Millisecond)
		arch := memoryNotice(201, 2, "typo-rule", "", "Mistake.", "archived", nil,
			&pb.MemoryBridgeTarget{T3CodeThreadId: "t-rev", Ref: "typo-rule"},
		)
		arch.Reason = "added by mistake"
		b.Enqueue(ctx, Event{Kind: EventMemory, Memory: arch})
		assertNoSent(t, t3, 150*time.Millisecond)
	})
}

func TestBridgeInFlightMemoryAndAgentDeliveriesNotCancelled(t *testing.T) {
	t.Run("memory_revocation_while_create_in_flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t3 := newFakeT3()
			t3.setState("t-rev", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-rev"})
			t3.sendReturns = make(chan struct{})
			store := &StateStore{Path: filepath.Join(t.TempDir(), "in-flight-mem.json")}

			b, ctx, _ := startTestBridge(t, Config{
				T3:           t3,
				State:        store,
				Debounce:     60 * time.Millisecond,
				PollInterval: 15 * time.Millisecond,
			})
			b.Enqueue(ctx, Event{Kind: EventSnapshot})

			b.Enqueue(ctx, Event{
				Kind: EventMemory,
				Memory: memoryNotice(200, 1, "temp-rule", "", "Temporary workaround.", "created", nil,
					&pb.MemoryBridgeTarget{T3CodeThreadId: "t-rev", Ref: "temp-rule"},
				),
			})
			w1 := waitSent(t, t3, 2*time.Second)
			if !strings.Contains(w1.Message, "A new memory was added") {
				t.Fatalf("expected add notice, got:\n%s", w1.Message)
			}

			// SendMessage for "created" is still in flight; an arriving revocation
			// must NOT cancel against the already-dispatched create.
			b.Enqueue(ctx, Event{
				Kind: EventMemory,
				Memory: memoryNotice(200, 1, "temp-rule", "", "Temporary workaround.", "deleted", nil,
					&pb.MemoryBridgeTarget{T3CodeThreadId: "t-rev", Ref: "temp-rule"},
				),
			})
			synctest.Wait()

			close(t3.sendReturns)
			w2 := waitSent(t, t3, 2*time.Second)
			if !strings.Contains(w2.Message, "was deleted (revoked)") {
				t.Fatalf("expected delete revocation notice after in-flight create, got:\n%s", w2.Message)
			}
			assertNoSent(t, t3, 150*time.Millisecond)
		})
	})

	t.Run("agent_removal_while_create_in_flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t3 := newFakeT3()
			t3.setState("t-ag", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-ag"})
			t3.sendReturns = make(chan struct{})
			store := &StateStore{Path: filepath.Join(t.TempDir(), "in-flight-agent.json")}

			b, ctx, _ := startTestBridge(t, Config{
				T3:           t3,
				State:        store,
				Debounce:     60 * time.Millisecond,
				PollInterval: 15 * time.Millisecond,
			})
			b.Enqueue(ctx, Event{Kind: EventSnapshot})

			ag := &pb.AgentIndexEntry{
				Id:             7,
				Revision:       1,
				Slug:           "ops-bot",
				Name:           "Ops Bot",
				Project:        "hotbed",
				Description:    "Handles ops.",
				T3CodeThreadId: "t-other",
				UpdatedAt:      1000,
			}
			b.Enqueue(ctx, Event{
				Kind: EventAgent,
				Agent: &pb.AgentBridgeNotice{
					Agent:   ag,
					Event:   "created",
					Targets: []*pb.AgentBridgeTarget{{T3CodeThreadId: "t-ag"}},
				},
			})
			w1 := waitSent(t, t3, 2*time.Second)
			if !strings.Contains(w1.Message, "Ops Bot") {
				t.Fatalf("expected agent create notice, got:\n%s", w1.Message)
			}

			// SendMessage for agent "created" is still in flight; an arriving removal
			// must NOT cancel against the already-dispatched create.
			b.Enqueue(ctx, Event{
				Kind: EventAgent,
				Agent: &pb.AgentBridgeNotice{
					Agent:   ag,
					Event:   "deleted",
					Targets: []*pb.AgentBridgeTarget{{T3CodeThreadId: "t-ag"}},
				},
			})
			synctest.Wait()

			close(t3.sendReturns)
			w2 := waitSent(t, t3, 2*time.Second)
			if !strings.Contains(w2.Message, "ops-bot") || !strings.Contains(w2.Message, "no longer active") {
				t.Fatalf("expected agent removal notice after in-flight create, got:\n%s", w2.Message)
			}
			assertNoSent(t, t3, 150*time.Millisecond)
		})
	})

	t.Run("failed_memory_send_retries_after_error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t3 := newFakeT3()
			t3.setState("t-retry", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-retry"})
			t3.setSendErr("t-retry", errors.New("t3 temporarily unavailable"))
			store := &StateStore{Path: filepath.Join(t.TempDir(), "retry-mem.json")}

			b, ctx, _ := startTestBridge(t, Config{
				T3:           t3,
				State:        store,
				Debounce:     25 * time.Millisecond,
				PollInterval: 15 * time.Millisecond,
			})
			b.Enqueue(ctx, Event{Kind: EventSnapshot})

			b.Enqueue(ctx, Event{
				Kind: EventMemory,
				Memory: memoryNotice(202, 1, "retry-rule", "", "Must survive transient send failure.", "created", nil,
					&pb.MemoryBridgeTarget{T3CodeThreadId: "t-retry", Ref: "retry-rule"},
				),
			})
			// Let the first send attempt fail and enter backoff.
			assertNoSent(t, t3, 40*time.Millisecond)

			t3.setSendErr("t-retry", nil)
			w := waitSent(t, t3, 2*time.Second)
			if !strings.Contains(w.Message, "`retry-rule`") {
				t.Fatalf("expected retried memory notice, got:\n%s", w.Message)
			}
			assertNoSent(t, t3, 150*time.Millisecond)
		})
	})

	t.Run("failed_agent_send_retries_after_error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t3 := newFakeT3()
			t3.setState("t-ag-retry", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-ag-retry"})
			t3.setSendErr("t-ag-retry", errors.New("t3 temporarily unavailable"))
			store := &StateStore{Path: filepath.Join(t.TempDir(), "retry-agent.json")}

			b, ctx, _ := startTestBridge(t, Config{
				T3:           t3,
				State:        store,
				Debounce:     25 * time.Millisecond,
				PollInterval: 15 * time.Millisecond,
			})
			b.Enqueue(ctx, Event{Kind: EventSnapshot})

			b.Enqueue(ctx, Event{
				Kind: EventAgent,
				Agent: &pb.AgentBridgeNotice{
					Agent: &pb.AgentIndexEntry{
						Id:             8,
						Revision:       1,
						Slug:           "retry-bot",
						Name:           "Retry Bot",
						Project:        "hotbed",
						Description:    "Retries cleanly.",
						T3CodeThreadId: "t-other-2",
						UpdatedAt:      2000,
					},
					Event:   "created",
					Targets: []*pb.AgentBridgeTarget{{T3CodeThreadId: "t-ag-retry"}},
				},
			})
			assertNoSent(t, t3, 40*time.Millisecond)

			t3.setSendErr("t-ag-retry", nil)
			w := waitSent(t, t3, 2*time.Second)
			if !strings.Contains(w.Message, "retry-bot") {
				t.Fatalf("expected retried agent notice, got:\n%s", w.Message)
			}
			assertNoSent(t, t3, 150*time.Millisecond)
		})
	})
}

func TestBridgeDeliversReviewBatchOverWSAndDeduplicatesAcrossRestart(t *testing.T) {
	t3 := newFakeT3()
	t3.setState("t-rev-idle", ThreadState{Exists: true, Status: "completed"})
	t3.setState("t-rev-running", ThreadState{Exists: true, Status: "running", ActiveRunID: "run-1"})
	t3.setState("t-rev-archived", ThreadState{Exists: true, Status: "completed", Archived: true})
	// t-rev-remote does not exist on this machine -> skipped without persisting notified.

	storePath := filepath.Join(t.TempDir(), "review-ws-state.json")
	notice := &pb.ReviewBridgeNotice{
		Batch: &pb.ReviewBatch{
			Id:             7,
			ReviewId:       1043,
			Verdict:        pb.ReviewVerdict_REVIEW_VERDICT_REQUEST_CHANGES,
			Body:           "Please tighten error handling and avoid double-notifying.",
			By:             &pb.Stamp{At: 1796500000000, ActorKind: pb.ActorKind_ACTOR_KIND_USER},
			T3CodeThreadId: "t-rev-idle",
			ReviewTitle:    "Batched PR review commenting",
			Project:        "hotbed",
			CockpitUrl:     "https://hotbed.semistrict.com/reviews/1043",
			Comments: []*pb.ReviewEvent{
				{
					Seq:             11,
					ReviewId:        1043,
					Path:            "internal/t3bridge/bridge.go",
					LineSide:        "additions",
					StartLine:       42,
					EndLine:         48,
					WalkthroughStep: 2,
					Text:            "Check archived threads here before sending.",
				},
				{
					Seq:       12,
					ReviewId:  1043,
					Path:      "internal/t3bridge/ws.go",
					LineSide:  "deletions",
					StartLine: 19,
					EndLine:   19,
					Text:      "Keep backwards-compatible snapshot decoding.",
				},
			},
		},
		TargetT3CodeThreadIds: []string{"t-rev-idle", "t-rev-running", "t-rev-archived", "t-rev-remote"},
	}
	rawNotice, err := protojson.Marshal(notice)
	if err != nil {
		t.Fatalf("marshal review notice: %v", err)
	}

	var connects atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		if connects.Add(1) == 1 {
			_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"snapshot","questions":[]}`))
			frame, _ := json.Marshal(map[string]any{"type": "review", "review": json.RawMessage(rawNotice)})
			_ = c.Write(r.Context(), websocket.MessageText, frame)
		} else {
			// On reconnect/restart, controller replays the recent batch in snapshot.
			snap, _ := json.Marshal(map[string]any{
				"type":          "snapshot",
				"questions":     []any{},
				"reviewBatches": []json.RawMessage{rawNotice},
			})
			_ = c.Write(r.Context(), websocket.MessageText, snap)
		}
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if string(data) == "ping" {
				_ = c.Write(r.Context(), websocket.MessageText, []byte("pong"))
			}
		}
	}))
	defer srv.Close()

	runBridge := func() (context.CancelFunc, chan error) {
		br, err := New(Config{
			ControllerURL: srv.URL,
			TokenFunc:     func(context.Context) (string, error) { return "test-tok", nil },
			HTTPClient:    srv.Client(),
			T3:            t3,
			State:         &StateStore{Path: storePath},
			Debounce:      5 * time.Second, // Reviews must deliver immediately, NOT wait for 5s debounce.
			PollInterval:  15 * time.Millisecond,
			PingInterval:  100 * time.Millisecond,
			ReadTimeout:   500 * time.Millisecond,
			Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatalf("New bridge: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- br.Run(ctx) }()
		return cancel, done
	}

	cancel1, done1 := runBridge()
	got := map[string]string{}
	for range 2 {
		w := waitSent(t, t3, 2*time.Second)
		got[w.ThreadID] = w.Message
	}
	assertNoSent(t, t3, 150*time.Millisecond)

	for _, tid := range []string{"t-rev-idle", "t-rev-running"} {
		msg, ok := got[tid]
		if !ok {
			t.Fatalf("expected review delivery to %s; got %v", tid, got)
		}
		for _, want := range []string{
			"PR review feedback on **#1043** (Request changes)",
			"Batched PR review commenting",
			"https://hotbed.semistrict.com/reviews/1043",
			"Please tighten error handling and avoid double-notifying.",
			"Inline comments (2):",
			"`internal/t3bridge/bridge.go:42-48` (step 2)",
			"Check archived threads here before sending.",
			"`internal/t3bridge/ws.go:19` (old)",
			"Keep backwards-compatible snapshot decoding.",
			"`hotbed review responses 1043`",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s message missing %q:\n%s", tid, want, msg)
			}
		}
	}
	cancel1()
	<-done1

	// Restart bridge with the same StateStore: replayed snapshot MUST NOT re-send
	// to t-rev-idle, t-rev-running, or t-rev-archived.
	cancel2, done2 := runBridge()
	defer func() {
		cancel2()
		<-done2
	}()
	assertNoSent(t, t3, 200*time.Millisecond)
}

func TestResolveT3BinaryPrefersD7OverLegacyT3(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("T3_BIN", "")
	t.Setenv("T3CODE_CLI_PATH", "")
	t.Setenv("PATH", t.TempDir())

	t3Path := filepath.Join(home, ".t3", "bin", "t3")
	if err := os.MkdirAll(filepath.Dir(t3Path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t3Path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveT3Binary("")
	if err != nil {
		t.Fatalf("ResolveT3Binary with only legacy t3: %v", err)
	}
	if got != t3Path {
		t.Fatalf("ResolveT3Binary = %q, want %q", got, t3Path)
	}

	d7Path := filepath.Join(home, ".d7", "bin", "d7")
	if err := os.MkdirAll(filepath.Dir(d7Path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d7Path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = ResolveT3Binary("")
	if err != nil {
		t.Fatalf("ResolveT3Binary with both d7 and t3: %v", err)
	}
	if got != d7Path {
		t.Fatalf("ResolveT3Binary = %q, want %q (d7 must take precedence over legacy t3)", got, d7Path)
	}

	if !isServerDownOutput("No running Dockyard 7 server uses /Users/ramon/.d7.") {
		t.Error("isServerDownOutput should recognize Dockyard 7 server-down messages")
	}
	if isThreadNotFoundOutput("No running Dockyard 7 server uses /Users/ramon/.d7.") {
		t.Error("isThreadNotFoundOutput must not treat server-down as thread-not-found")
	}
}
