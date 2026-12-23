package worker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/daemonlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

type outputCaptureCluster struct {
	hotbedv1connect.ClusterServiceClient
	mu      sync.Mutex
	failOne bool
	failID  string
	reqs    []*pb.PushCommandOutputRequest
	chunks  map[string]map[int64]*pb.CommandOutputChunk
	eof     map[string]bool
}

func (c *outputCaptureCluster) PushCommandOutput(_ context.Context, req *pb.PushCommandOutputRequest) (*pb.PushCommandOutputResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failOne {
		c.failOne = false
		return nil, connect.NewError(connect.CodeUnavailable, "transient controller error")
	}
	if c.failID != "" && req.CommandId == c.failID {
		return nil, connect.NewError(connect.CodeUnavailable, "command-specific failure")
	}
	c.reqs = append(c.reqs, req)
	if c.chunks == nil {
		c.chunks = map[string]map[int64]*pb.CommandOutputChunk{}
		c.eof = map[string]bool{}
	}
	byOff := c.chunks[req.CommandId]
	if byOff == nil {
		byOff = map[int64]*pb.CommandOutputChunk{}
		c.chunks[req.CommandId] = byOff
	}
	var maxNext int64
	for _, ch := range req.Chunks {
		if _, dup := byOff[ch.Offset]; !dup {
			byOff[ch.Offset] = ch
		}
		if ch.NextOffset > maxNext {
			maxNext = ch.NextOffset
		}
	}
	for _, ch := range byOff {
		if ch.NextOffset > maxNext {
			maxNext = ch.NextOffset
		}
	}
	if req.Eof {
		c.eof[req.CommandId] = true
	}
	return &pb.PushCommandOutputResponse{AckedOffset: maxNext}, nil
}

func TestOutputPusherStreamsIncrementallyRetriesAndFlushesEOF(t *testing.T) {
	t.Parallel()
	eng, _ := outputEngine(t, cmdlog.Limit{})
	id := "c-push-out"
	logPath := filepath.Join(eng.logsDir(), id+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// Seed a running command in the engine.
	eng.mu.Lock()
	eng.commands[id] = &command{
		rec: &pb.CommandRecord{Command: &pb.Command{Id: id, State: pb.CommandState_COMMAND_STATE_RUNNING}},
	}
	eng.mu.Unlock()

	appendTimed := func(s string, ts int64) {
		t.Helper()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		if _, err := cmdlog.RecordIfGrown(logPath, ts); err != nil {
			t.Fatal(err)
		}
	}

	cluster := &outputCaptureCluster{}
	p := newOutputPusher(eng, cluster)

	// Write line 1 while running -> pushed immediately with timestamp and eof=false.
	const ts1 = int64(1_700_000_010_000)
	appendTimed("line one\n", ts1)
	if more, err := p.once(t.Context()); err != nil || more {
		t.Fatalf("first push: more=%v err=%v", more, err)
	}
	if len(cluster.reqs) != 1 || cluster.reqs[0].Eof || len(cluster.reqs[0].Chunks) != 1 {
		t.Fatalf("first push reqs = %+v", cluster.reqs)
	}
	ch0 := cluster.reqs[0].Chunks[0]
	if string(ch0.Data) != "line one\n" || ch0.Offset != 0 || ch0.NextOffset != 9 || ch0.ReceivedAt != ts1 {
		t.Fatalf("first chunk = %+v", ch0)
	}

	// Write line 2 at a later timestamp; simulate a transient controller error then retry.
	const ts2 = int64(1_700_000_020_000)
	appendTimed("line two\n", ts2)
	cluster.failOne = true
	if _, err := p.once(t.Context()); err == nil {
		t.Fatal("expected transient error on push")
	}
	// Offset must NOT have advanced past line 1.
	if p.streams[id].offset != 9 {
		t.Fatalf("offset advanced on failed push: %d, want 9", p.streams[id].offset)
	}
	if more, err := p.once(t.Context()); err != nil || more {
		t.Fatalf("retry push: more=%v err=%v", more, err)
	}
	if len(cluster.reqs) != 2 || len(cluster.reqs[1].Chunks) != 1 {
		t.Fatalf("retry push reqs = %+v", cluster.reqs)
	}
	ch1 := cluster.reqs[1].Chunks[0]
	if string(ch1.Data) != "line two\n" || ch1.Offset != 9 || ch1.NextOffset != 18 || ch1.ReceivedAt != ts2 {
		t.Fatalf("second chunk = %+v", ch1)
	}

	// Command finishes with a final line -> pushed with eof=true, and subsequent passes are no-ops.
	const ts3 = int64(1_700_000_030_000)
	appendTimed("done\n", ts3)
	eng.mu.Lock()
	eng.commands[id].cmd().State = pb.CommandState_COMMAND_STATE_SUCCEEDED
	eng.mu.Unlock()

	if more, err := p.once(t.Context()); err != nil || more {
		t.Fatalf("final push: more=%v err=%v", more, err)
	}
	if len(cluster.reqs) != 3 || !cluster.reqs[2].Eof || len(cluster.reqs[2].Chunks) != 1 {
		t.Fatalf("final push reqs = %+v", cluster.reqs)
	}
	ch2 := cluster.reqs[2].Chunks[0]
	if string(ch2.Data) != "done\n" || ch2.Offset != 18 || ch2.NextOffset != 23 || ch2.ReceivedAt != ts3 {
		t.Fatalf("third chunk = %+v", ch2)
	}
	if !p.streams[id].eofSent || p.hasActiveWork() {
		t.Fatalf("after eof: eofSent=%v hasActiveWork=%v", p.streams[id].eofSent, p.hasActiveWork())
	}

	// Subsequent once() does not re-send.
	if more, err := p.once(t.Context()); err != nil || more || len(cluster.reqs) != 3 {
		t.Fatalf("post-eof push: more=%v err=%v reqs=%d", more, err, len(cluster.reqs))
	}
}

// A live command's bytes written but not yet stamped (a recorder writes
// the byte before its timestamp) wait for their timestamp: CommandDO keeps
// a chunk's timestamp for good, so one pushed early reads as unstamped
// forever (TestLogsTimestampsOption's tail lost a line's time on CI).
// Once the command ended, what is left goes as it is.
func TestOutputPusherHoldsBytesUntilStamped(t *testing.T) {
	t.Parallel()
	eng, _ := outputEngine(t, cmdlog.Limit{})
	id := "c-push-stamp"
	logPath := filepath.Join(eng.logsDir(), id+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.commands[id] = &command{
		rec: &pb.CommandRecord{Command: &pb.Command{Id: id, State: pb.CommandState_COMMAND_STATE_RUNNING}},
	}
	eng.mu.Unlock()
	cluster := &outputCaptureCluster{}
	p := newOutputPusher(eng, cluster)
	type pushed struct {
		data string
		ts   int64
		eof  bool
	}
	pushes := func() []pushed {
		var out []pushed
		for _, r := range cluster.reqs {
			if len(r.Chunks) == 0 {
				out = append(out, pushed{eof: r.Eof})
			}
			for _, ch := range r.Chunks {
				out = append(out, pushed{data: string(ch.Data), ts: ch.ReceivedAt, eof: r.Eof})
			}
		}
		return out
	}

	const ts1, ts2 = int64(1_700_000_010_000), int64(1_700_000_020_000)
	if err := os.WriteFile(logPath, []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Written, not yet stamped: nothing goes.
	if _, err := p.once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := pushes(); len(got) != 0 {
		t.Fatalf("pushed before its timestamp: %+v", got)
	}
	if err := cmdlog.RecordTimestamp(logPath, 6, ts1); err != nil {
		t.Fatal(err)
	}
	// "second\n" written, its timestamp not yet: only the stamped line goes.
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("second\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := cmdlog.RecordTimestamp(logPath, 13, ts2); err != nil {
		t.Fatal(err)
	}
	if _, err := p.once(t.Context()); err != nil {
		t.Fatal(err)
	}
	// It ends with a line never stamped (none of the recorders saw it):
	// that goes too, unstamped, with the end.
	if _, err := f.WriteString("tail\n"); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.commands[id].cmd().State = pb.CommandState_COMMAND_STATE_SUCCEEDED
	eng.mu.Unlock()
	if _, err := p.once(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []pushed{{data: "first\n", ts: ts1}, {data: "second\n", ts: ts2}, {data: "tail\n", ts: 0, eof: true}}
	if got := pushes(); !slices.Equal(got, want) {
		t.Fatalf("pushed %+v, want %+v", got, want)
	}
}

func TestOutputPusherSkipsGracefullyWhenControllerUnimplemented(t *testing.T) {
	t.Parallel()
	eng, _ := outputEngine(t, cmdlog.Limit{})
	id := "c-old-ctrl"
	eng.mu.Lock()
	eng.commands[id] = &command{
		rec: &pb.CommandRecord{Command: &pb.Command{Id: id, State: pb.CommandState_COMMAND_STATE_SUCCEEDED}},
	}
	eng.mu.Unlock()

	p := newOutputPusher(eng, unimplementedOutputCluster{})
	if more, err := p.once(t.Context()); err != nil || more || !p.unsupported {
		t.Fatalf("unimplemented push: more=%v err=%v unsupported=%v", more, err, p.unsupported)
	}
}

type unimplementedOutputCluster struct {
	hotbedv1connect.ClusterServiceClient
}

func (unimplementedOutputCluster) PushCommandOutput(context.Context, *pb.PushCommandOutputRequest) (*pb.PushCommandOutputResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("unimplemented").Error())
}

func TestOutputPusherIsolatesPerCommandErrorsAndCoalescesSameMsChunks(t *testing.T) {
	t.Parallel()
	eng, _ := outputEngine(t, cmdlog.Limit{})
	logsDir := eng.logsDir()
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const ts = int64(1_700_000_050_000)
	// c-aaa fails to push; c-bbb must still stream in the same once() pass,
	// and 20 burst writes at the same ms coalesce into 1 chunk.
	for _, id := range []string{"c-aaa", "c-bbb"} {
		logPath := filepath.Join(logsDir, id+".log")
		f, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		var off int64
		for i := 0; i < 20; i++ {
			n, err := f.WriteString("line\n")
			if err != nil {
				t.Fatal(err)
			}
			off += int64(n)
			if err := cmdlog.RecordTimestamp(logPath, off, ts); err != nil {
				t.Fatal(err)
			}
		}
		_ = f.Close()
		eng.mu.Lock()
		eng.commands[id] = &command{
			rec: &pb.CommandRecord{Command: &pb.Command{Id: id, State: pb.CommandState_COMMAND_STATE_RUNNING}},
		}
		eng.mu.Unlock()
	}

	cluster := &outputCaptureCluster{failID: "c-aaa"}
	p := newOutputPusher(eng, cluster)
	_, err := p.once(t.Context())
	if err != nil {
		t.Fatalf("once returned global err %v when healthy c-bbb succeeded, want nil (per-command backoff for c-aaa)", err)
	}
	if got := p.streams["c-aaa"].failures; got != 1 {
		t.Fatalf("c-aaa failures = %d, want 1", got)
	}
	if p.streams["c-aaa"].retryAfter.IsZero() {
		t.Fatal("c-aaa retryAfter was not set after failure")
	}
	// c-bbb must have been pushed despite c-aaa failing, coalesced into 1 chunk.
	if len(cluster.reqs) != 1 || cluster.reqs[0].CommandId != "c-bbb" {
		t.Fatalf("pushed reqs = %+v, want 1 push for c-bbb", cluster.reqs)
	}
	if len(cluster.reqs[0].Chunks) != 1 {
		t.Fatalf("c-bbb chunks = %d, want 1 coalesced chunk", len(cluster.reqs[0].Chunks))
	}
	if !p.streams["c-bbb"].tsIdx.Empty() || p.streams["c-bbb"].tsIdx.MaxOffset() != 100 {
		t.Fatalf("c-bbb tsIdx not trimmed cleanly after ack: empty=%v maxOffset=%d",
			p.streams["c-bbb"].tsIdx.Empty(), p.streams["c-bbb"].tsIdx.MaxOffset())
	}
}

type logCaptureCluster struct {
	hotbedv1connect.ClusterServiceClient
	mu      sync.Mutex
	batches [][]*pb.DaemonLogEntry
	pushed  chan struct{}
}

func (c *logCaptureCluster) PushDaemonLogs(_ context.Context, req *pb.PushDaemonLogsRequest) (*pb.PushDaemonLogsResponse, error) {
	c.mu.Lock()
	c.batches = append(c.batches, req.Entries)
	var ack int64
	if len(req.Entries) > 0 {
		ack = req.Entries[len(req.Entries)-1].GetSeq()
	}
	c.mu.Unlock()
	select {
	case c.pushed <- struct{}{}:
	default:
	}
	return &pb.PushDaemonLogsResponse{AckedSeq: ack}, nil
}

func TestRunLogPusherDebouncesInfoIgnoresHealthyWakeAndFlushesErrorImmediately(t *testing.T) {
	prev := logPushDebounceWait
	logPushDebounceWait = 200 * time.Millisecond
	t.Cleanup(func() { logPushDebounceWait = prev })

	logs, err := daemonlog.Open(t.TempDir(), daemonlog.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logs.Close() })
	logger := slog.New(logs.Handler(slog.DiscardHandler))

	cl := &logCaptureCluster{pushed: make(chan struct{}, 4)}
	p := &logPusher{logs: logs, cluster: cl, clusterID: "cl"}
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runLogPusher(ctx, p, wake, nil)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// 1. INFO record starts debounce; a healthy heartbeat wake must NOT break debounce early.
	logger.Info("routine info")
	time.Sleep(20 * time.Millisecond)
	wake <- struct{}{}
	select {
	case <-cl.pushed:
		t.Fatal("healthy wake prematurely flushed debounced INFO log")
	case <-time.After(50 * time.Millisecond):
	}

	// 2. An ERROR arriving mid-debounce must flush both INFO and ERROR immediately.
	logger.Error("urgent error")
	select {
	case <-cl.pushed:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("ERROR did not flush immediately during active INFO debounce")
	}
	cl.mu.Lock()
	if len(cl.batches) != 1 || len(cl.batches[0]) != 2 {
		t.Fatalf("batches after urgent flush = %+v, want 1 batch of 2 entries", cl.batches)
	}
	cl.mu.Unlock()

	// 3. Another INFO alone flushes once debounce elapses.
	logger.Info("later info")
	select {
	case <-cl.pushed:
	case <-time.After(time.Second):
		t.Fatal("debounced INFO log did not flush after debounce window")
	}
}

func TestRunLogPusherFlushesBufferedLogsOnShutdown(t *testing.T) {
	prev := logPushDebounceWait
	logPushDebounceWait = 10 * time.Second
	t.Cleanup(func() { logPushDebounceWait = prev })

	logs, err := daemonlog.Open(t.TempDir(), daemonlog.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logs.Close() })
	logger := slog.New(logs.Handler(slog.DiscardHandler))

	cl := &logCaptureCluster{pushed: make(chan struct{}, 4)}
	p := &logPusher{logs: logs, cluster: cl, clusterID: "cl"}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runLogPusher(ctx, p, nil, nil)
	}()

	// Log a debounced INFO entry and immediately cancel ctx before debounce elapses.
	logger.Info("final shutdown info")
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runLogPusher returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runLogPusher did not exit after cancel")
	}
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if len(cl.batches) != 1 || len(cl.batches[0]) != 1 || cl.batches[0][0].GetMsg() != "final shutdown info" {
		t.Fatalf("pushed batches on shutdown = %+v, want 1 batch containing final shutdown info", cl.batches)
	}
	if rem, _ := logs.StreamStats(); rem != 0 {
		t.Fatalf("remaining buffered logs = %d, want 0", rem)
	}
}

func TestRunOutputPusherSleepsUntilKickedWhenIdle(t *testing.T) {
	t.Parallel()
	eng, _ := outputEngine(t, cmdlog.Limit{})
	cl := &outputCaptureCluster{}
	p := newOutputPusher(eng, cl)
	kicked := make(chan struct{}, 1)
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runOutputPusher(ctx, p, kicked, wake, nil)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// Add an ended command with output and verify wake alone does not trigger a scan
	// when healthy/idle, while kicked immediately flushes its EOF.
	time.Sleep(20 * time.Millisecond)
	id := "c-idle-kick"
	logPath := filepath.Join(eng.logsDir(), id+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.commands[id] = &command{
		rec: &pb.CommandRecord{Command: &pb.Command{Id: id, State: pb.CommandState_COMMAND_STATE_SUCCEEDED}},
	}
	eng.mu.Unlock()

	wake <- struct{}{}
	time.Sleep(40 * time.Millisecond)
	cl.mu.Lock()
	beforeKick := len(cl.reqs)
	cl.mu.Unlock()
	if beforeKick != 0 {
		t.Fatalf("healthy wake triggered %d pushes while idle, want 0", beforeKick)
	}

	kicked <- struct{}{}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cl.mu.Lock()
		got := len(cl.reqs)
		cl.mu.Unlock()
		if got == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("output pusher did not flush after kick")
}

func TestOutputPusherPaginatesAtChunkLimitAndSkipsQuietStat(t *testing.T) {
	t.Parallel()
	eng, _ := outputEngine(t, cmdlog.Limit{})
	id := "c-push-limit"
	logPath := filepath.Join(eng.logsDir(), id+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	eng.mu.Lock()
	eng.commands[id] = &command{
		rec: &pb.CommandRecord{Command: &pb.Command{Id: id, State: pb.CommandState_COMMAND_STATE_RUNNING}},
	}
	eng.mu.Unlock()

	// Write outputPushMaxChunks + 15 distinct timestamped lines within a single 256 KiB read.
	const totalLines = outputPushMaxChunks + 15
	var want []byte
	for i := range totalLines {
		line := []byte("x\n")
		if _, err := f.Write(line); err != nil {
			t.Fatal(err)
		}
		want = append(want, line...)
		if err := cmdlog.RecordTimestamp(logPath, int64(len(want)), int64(1_700_000_000_000+i)); err != nil {
			t.Fatal(err)
		}
	}

	cl := &outputCaptureCluster{}
	p := newOutputPusher(eng, cl)

	// Pass 1 stops cleanly at outputPushMaxChunks and reports more=true.
	more, err := p.once(t.Context())
	if err != nil || !more {
		t.Fatalf("pass 1: more=%v err=%v, want more=true", more, err)
	}
	if len(cl.reqs) != 1 || len(cl.reqs[0].Chunks) != outputPushMaxChunks || cl.reqs[0].Eof {
		t.Fatalf("pass 1 reqs: count=%d chunks=%d eof=%v", len(cl.reqs), len(cl.reqs[0].Chunks), cl.reqs[0].Eof)
	}

	// Pass 2 flushes the remaining 15 chunks and reports more=false.
	more, err = p.once(t.Context())
	if err != nil || more {
		t.Fatalf("pass 2: more=%v err=%v, want more=false", more, err)
	}
	if len(cl.reqs) != 2 || len(cl.reqs[1].Chunks) != 15 || cl.reqs[1].Eof {
		t.Fatalf("pass 2 reqs: count=%d chunks=%d eof=%v", len(cl.reqs), len(cl.reqs[1].Chunks), cl.reqs[1].Eof)
	}

	// Pass 3 on quiet live log (fileSize == offset) sends no RPC.
	more, err = p.once(t.Context())
	if err != nil || more || len(cl.reqs) != 2 {
		t.Fatalf("quiet pass: more=%v err=%v reqs=%d", more, err, len(cl.reqs))
	}

	// Command ends with no further output -> sends EOF-only RPC.
	eng.mu.Lock()
	eng.commands[id].cmd().State = pb.CommandState_COMMAND_STATE_SUCCEEDED
	eng.mu.Unlock()
	more, err = p.once(t.Context())
	if err != nil || more || len(cl.reqs) != 3 || !cl.reqs[2].Eof || len(cl.reqs[2].Chunks) != 0 {
		t.Fatalf("eof pass: more=%v err=%v reqs=%d", more, err, len(cl.reqs))
	}

	// Verify exact byte-for-byte reassembly.
	var got []byte
	for _, r := range cl.reqs {
		for _, ch := range r.Chunks {
			got = append(got, ch.Data...)
		}
	}
	if string(got) != string(want) {
		t.Fatalf("reassembled len=%d, want len=%d", len(got), len(want))
	}
}

func TestOutputPusherPerCommandBackoffAndRecovery(t *testing.T) {
	t.Parallel()
	eng, _ := outputEngine(t, cmdlog.Limit{})
	logsDir := eng.logsDir()
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeLog := func(id, body string) {
		t.Helper()
		p := filepath.Join(logsDir, id+".log")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeLog("c-bad", "bad output\n")
	writeLog("c-good", "good-1\n")
	eng.mu.Lock()
	eng.commands["c-bad"] = &command{
		rec: &pb.CommandRecord{Command: &pb.Command{Id: "c-bad", State: pb.CommandState_COMMAND_STATE_SUCCEEDED}},
	}
	eng.commands["c-good"] = &command{
		rec: &pb.CommandRecord{Command: &pb.Command{Id: "c-good", State: pb.CommandState_COMMAND_STATE_RUNNING}},
	}
	eng.mu.Unlock()
	if err := cmdlog.RecordTimestamp(filepath.Join(logsDir, "c-good.log"), int64(len("good-1\n")), 1_700_000_000_001); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	badAttempts := 0
	failBad := true
	cl := &outputCaptureCluster{}
	wrapped := &funcOutputCluster{
		fn: func(ctx context.Context, req *pb.PushCommandOutputRequest) (*pb.PushCommandOutputResponse, error) {
			mu.Lock()
			if req.CommandId == "c-bad" {
				badAttempts++
				shouldFail := failBad
				mu.Unlock()
				if shouldFail {
					return nil, connect.NewError(connect.CodeInternal, "wedged CommandDO")
				}
				return cl.PushCommandOutput(ctx, req)
			}
			mu.Unlock()
			return cl.PushCommandOutput(ctx, req)
		},
	}

	now := time.Unix(1_700_000_000, 0)
	p := newOutputPusher(eng, wrapped)
	p.now = func() time.Time { return now }

	// Pass 1: c-bad fails (enters 1s per-command backoff), c-good pushes cleanly -> no global err.
	if _, err := p.once(t.Context()); err != nil {
		t.Fatalf("pass 1 err = %v, want nil", err)
	}
	if badAttempts != 1 {
		t.Fatalf("pass 1 badAttempts = %d, want 1", badAttempts)
	}

	// Pass 2 (200ms later, still within c-bad's 1s backoff): c-good finishes and pushes
	// more output + EOF immediately without retrying c-bad.
	now = now.Add(200 * time.Millisecond)
	writeLog("c-good", "good-1\ngood-2\n")
	eng.mu.Lock()
	eng.commands["c-good"].cmd().State = pb.CommandState_COMMAND_STATE_SUCCEEDED
	eng.mu.Unlock()
	if _, err := p.once(t.Context()); err != nil {
		t.Fatalf("pass 2 err = %v, want nil", err)
	}
	if badAttempts != 1 {
		t.Fatalf("pass 2 retried backed-off c-bad early: badAttempts = %d, want 1", badAttempts)
	}
	if !p.streams["c-good"].eofSent {
		t.Fatal("c-good did not finish EOF while c-bad was backed off")
	}

	// Pass 3 (still within backoff, no healthy commands left): returns nil and keeps p.active=true.
	if _, err := p.once(t.Context()); err != nil {
		t.Fatalf("pass 3 err = %v, want nil", err)
	}
	if !p.active {
		t.Fatal("p.active = false while backed-off c-bad still has pending output")
	}
	if badAttempts != 1 {
		t.Fatalf("pass 3 badAttempts = %d, want 1", badAttempts)
	}

	// Pass 4 (after backoff expires, still failing, no other command succeeds):
	// returns global err without double-arming per-command retryAfter.
	now = now.Add(time.Second)
	if _, err := p.once(t.Context()); err == nil {
		t.Fatal("pass 4 err = nil when only attempted command failed, want error")
	}
	if badAttempts != 2 {
		t.Fatalf("pass 4 badAttempts=%d, want 2", badAttempts)
	}

	// Pass 5: once c-bad recovers, the next pass completes EOF and clears failures.
	mu.Lock()
	failBad = false
	mu.Unlock()
	if _, err := p.once(t.Context()); err != nil {
		t.Fatalf("pass 5 err = %v, want nil", err)
	}
	if !p.streams["c-bad"].eofSent || p.streams["c-bad"].failures != 0 {
		t.Fatalf("c-bad after recovery: eofSent=%v failures=%d, want true/0", p.streams["c-bad"].eofSent, p.streams["c-bad"].failures)
	}
}

type funcOutputCluster struct {
	hotbedv1connect.ClusterServiceClient
	fn func(context.Context, *pb.PushCommandOutputRequest) (*pb.PushCommandOutputResponse, error)
}

func (f *funcOutputCluster) PushCommandOutput(ctx context.Context, req *pb.PushCommandOutputRequest) (*pb.PushCommandOutputResponse, error) {
	return f.fn(ctx, req)
}
