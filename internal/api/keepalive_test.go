package api_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

// pipeListener is an in-memory net.Listener backed by net.Pipe so HTTP
// streaming tests run deterministically inside testing/synctest without
// real TCP sockets or host CPU scheduling noise (#17882).
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns: make(chan net.Conn),
		done:  make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.conns <- c2:
		return c1, nil
	case <-l.done:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// streamer serves FollowLog and TraceCommand: each sends one message, then
// keeps the stream open saying nothing (a stream whose relay died without
// a word), or, with keepalive set, sends an empty message that often until
// it has kept the stream open for hold, and ends it.
type streamer struct {
	hotbedv1connect.UnimplementedWorkspaceServiceHandler
	keepalive, hold        time.Duration
	silentBeforeFirst      bool
	silentBeforeFirstCount int32 // if >0, only the first N calls stall before headers; subsequent calls succeed immediately
	calls                  atomic.Int32
}

func (s *streamer) serve(ctx context.Context, send func() error) error {
	call := s.calls.Add(1)
	if s.silentBeforeFirst || (s.silentBeforeFirstCount > 0 && call <= s.silentBeforeFirstCount) {
		<-ctx.Done()
		return ctx.Err()
	}
	if err := send(); err != nil {
		return err
	}
	if s.silentBeforeFirstCount > 0 && s.keepalive == 0 {
		return nil
	}
	// A caller's deadline reaches the server too: ending with its error,
	// not cleanly, keeps a stream whose relay died from looking finished
	// whichever side sees the deadline first.
	if s.keepalive == 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	end := time.After(s.hold)
	tick := time.NewTicker(s.keepalive)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-end:
			return nil
		case <-tick.C:
			if err := send(); err != nil {
				return err
			}
		}
	}
}

func (s *streamer) FollowLog(ctx context.Context, _ *pb.FollowLogRequest, stream hotbedv1connect.WorkspaceServiceFollowLogServerStream) error {
	return s.serve(ctx, func() error { return stream.Send(&pb.LogChunk{}) })
}

func (s *streamer) TraceCommand(ctx context.Context, _ *pb.TraceCommandRequest, stream hotbedv1connect.WorkspaceServiceTraceCommandServerStream) error {
	return s.serve(ctx, func() error { return stream.Send(&pb.TraceCommandChunk{}) })
}

// listeningClient is a WorkspaceService client of s that takes a
// keepalive stream silent for silence for dead.
func listeningClient(t *testing.T, s *streamer, silence time.Duration) (hotbedv1connect.WorkspaceServiceClient, func()) {
	t.Helper()
	cs := connect.NewServer()
	hotbedv1connect.RegisterWorkspaceServiceHandler(cs, s)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	ln := newPipeListener()
	srv := &http.Server{Handler: mux}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()
	tr := &http.Transport{DialContext: ln.dial}
	hc := &http.Client{Transport: tr}
	conn, err := api.Dial("127.0.0.1:1", api.WorkerPort, hc, api.HearKeepalives(silence))
	if err != nil {
		_ = srv.Close()
		_ = ln.Close()
		<-serveDone
		t.Fatal(err)
	}
	cleanup := func() {
		tr.CloseIdleConnections()
		_ = srv.Close()
		_ = ln.Close()
		<-serveDone
	}
	return hotbedv1connect.NewWorkspaceServiceClient(conn), cleanup
}

// receiveAll reads stream to its end, returning how many messages came
// and why it ended (nil at a clean end).
func receiveAll[T any](stream interface {
	Receive() (T, error)
	Close() error
}) (int, error) {
	defer stream.Close()
	n := 0
	for {
		if _, err := stream.Receive(); err != nil {
			if errors.Is(err, io.EOF) {
				return n, nil
			}
			return n, err
		}
		n++
	}
}

// A keepalive stream that goes silent ends, once silent for its silence,
// with a retryable CONTROLLER_UNREACHABLE error its caller can call again
// on, instead of waiting forever (issues #20, #21).
func TestHearKeepalivesEndsASilentStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cl, cleanup := listeningClient(t, &streamer{}, api.StreamSilence)
		defer cleanup()
		ctx, cancel := context.WithTimeout(t.Context(), 5*api.StreamSilence)
		defer cancel()
		stream, err := cl.FollowLog(ctx, &pb.FollowLogRequest{Id: "c-1", Follow: true})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		n, err := receiveAll[*pb.LogChunk](stream)
		took := time.Since(start)
		e := api.FromConnect(err)
		if n != 1 || e == nil || e.Code != api.CodeControllerUnreachable || !e.Retryable {
			t.Fatalf("silent FollowLog: %d messages, then %v; want 1, then a retryable CONTROLLER_UNREACHABLE", n, err)
		}
		if took != api.StreamSilence {
			t.Errorf("silent FollowLog ended after %s, want %s", took, api.StreamSilence)
		}
	})
}

// A keepalive stream whose server/relay dies before flushing HTTP response
// headers blocks inside connect-go v2's Send (duplexHTTPCall.makeRequest)
// rather than Receive. HearKeepalives must arm its silence timer around Send
// as well, both standalone and when wrapped by RideOut, so FollowLog never
// hangs forever waiting on a dead controller deploy.
func TestHearKeepalivesEndsStreamSilentBeforeResponseHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cl, cleanup := listeningClient(t, &streamer{silentBeforeFirst: true}, api.StreamSilence)
		defer cleanup()
		ctx, cancel := context.WithTimeout(t.Context(), 5*api.StreamSilence)
		defer cancel()
		start := time.Now()
		stream, err := cl.FollowLog(ctx, &pb.FollowLogRequest{Id: "c-1", Follow: true})
		if err == nil {
			_, err = receiveAll[*pb.LogChunk](stream)
		}
		took := time.Since(start)
		e := api.FromConnect(err)
		if e == nil || e.Code != api.CodeControllerUnreachable || !e.Retryable {
			t.Fatalf("pre-header silent FollowLog: err = %v, want retryable CONTROLLER_UNREACHABLE", err)
		}
		if took != api.StreamSilence {
			t.Errorf("pre-header silent FollowLog ended after %s, want %s", took, api.StreamSilence)
		}
	})
}

func TestHearKeepalivesWithRideOutRecoversFromPreHeaderSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &streamer{silentBeforeFirstCount: 1}
		cs := connect.NewServer()
		hotbedv1connect.RegisterWorkspaceServiceHandler(cs, s)
		mux := http.NewServeMux()
		connecthttp.Mount(mux, cs)
		ln := newPipeListener()
		srv := &http.Server{Handler: mux}
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			_ = srv.Serve(ln)
		}()
		tr := &http.Transport{DialContext: ln.dial}
		hc := &http.Client{Transport: tr}
		var resets atomic.Int32
		conn, err := api.Dial(
			"127.0.0.1:1",
			api.WorkerPort,
			hc,
			api.RideOutWithReset(5*api.StreamSilence, func(error) {}, func() { resets.Add(1) }),
			api.HearKeepalives(api.StreamSilence),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			tr.CloseIdleConnections()
			_ = srv.Close()
			_ = ln.Close()
			<-serveDone
		}()
		cl := hotbedv1connect.NewWorkspaceServiceClient(conn)
		ctx, cancel := context.WithTimeout(t.Context(), 5*api.StreamSilence)
		defer cancel()
		stream, err := cl.FollowLog(ctx, &pb.FollowLogRequest{Id: "c-1", Follow: true})
		if err != nil {
			t.Fatalf("FollowLog: %v", err)
		}
		n, err := receiveAll[*pb.LogChunk](stream)
		if err != nil || n != 1 {
			t.Fatalf("FollowLog with RideOut + HearKeepalives: n=%d err=%v, want n=1 err=nil", n, err)
		}
		if got := s.calls.Load(); got != 2 {
			t.Errorf("server calls = %d, want 2 (1 stalled pre-header + 1 recovered retry)", got)
		}
		if got := resets.Load(); got != 1 {
			t.Errorf("transport resets = %d, want 1", got)
		}
	})
}

// One that keeps sending keepalives lives as long as it is open, however
// much longer than its silence.
func TestHearKeepalivesKeepsAStreamThatSendsKeepalives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cl, cleanup := listeningClient(t, &streamer{keepalive: api.StreamKeepalive, hold: 4 * api.StreamSilence}, api.StreamSilence)
		defer cleanup()
		stream, err := cl.FollowLog(t.Context(), &pb.FollowLogRequest{Id: "c-1", Follow: true})
		if err != nil {
			t.Fatal(err)
		}
		n, err := receiveAll[*pb.LogChunk](stream)
		if err != nil || n < 10 {
			t.Fatalf("FollowLog with keepalives: %d messages, then %v; want at least 10, then its clean end", n, err)
		}
	})
}

// A stream that promises no keepalives is never taken for dead: TraceCommand
// says nothing until its trace is done.
func TestHearKeepalivesLeavesOtherStreamsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cl, cleanup := listeningClient(t, &streamer{}, 100*time.Millisecond)
		defer cleanup()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		stream, err := cl.TraceCommand(ctx, &pb.TraceCommandRequest{Id: "c-1"})
		if err != nil {
			t.Fatal(err)
		}
		n, err := receiveAll[*pb.TraceCommandChunk](stream)
		if n != 1 || connect.CodeOf(err) != connect.CodeDeadlineExceeded {
			t.Fatalf("silent TraceCommand: %d messages, then %v; want 1, then its caller's deadline", n, err)
		}
	})
}

// A caller slow to take what came (its output piped to a pager no one
// scrolls) does not make a live stream look dead: only time spent waiting
// in Receive counts.
func TestHearKeepalivesCountsOnlyTimeSpentWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cl, cleanup := listeningClient(t, &streamer{keepalive: api.StreamKeepalive, hold: 4 * api.StreamSilence}, api.StreamSilence)
		defer cleanup()
		stream, err := cl.FollowLog(t.Context(), &pb.FollowLogRequest{Id: "c-1", Follow: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Receive(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * api.StreamSilence) // the caller busy elsewhere, past its silence
		n, err := receiveAll[*pb.LogChunk](stream)
		if err != nil || n < 1 {
			t.Fatalf("FollowLog after a slow caller: %d more messages, then %v; want more, then its clean end", n, err)
		}
	})
}

func TestFromConnectTreatsNetworkConnectionLostAsRetryable(t *testing.T) {
	err := connect.NewError(connect.CodeUnknown, "Network connection lost.")
	got := api.FromConnect(err)
	if got.Code != api.CodeControllerUnreachable || !got.Retryable {
		t.Fatalf("FromConnect(Network connection lost) = %+v, want retryable CONTROLLER_UNREACHABLE", got)
	}
}

func TestNetworkLossPreservesApplicationErrors(t *testing.T) {
	for _, e := range []*api.Error{
		api.Errorf(api.CodeCommandStopped, "Network connection lost."),
		api.Errorf(api.CodeNotAuthorized, "Network connection lost."),
		api.Errorf(api.CodeInternal, "command failed: Network connection lost."),
	} {
		if got := api.FromConnect(e); got.Code != e.Code || got.Retryable {
			t.Errorf("FromConnect(%v) = %+v, want original non-retryable error", e, got)
		}
	}
	e := api.Errorf(api.CodeInternal, "Network connection lost.")
	if got := api.FromConnect(e); got.Code != api.CodeControllerUnreachable || !got.Retryable || e.Code != api.CodeInternal || e.Retryable {
		t.Errorf("FromConnect should classify a disconnect without mutating the source: got %+v, source %+v", got, e)
	}
}
