package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2/connecthttp"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/httpx"
)

type stubTunnelService struct {
	hotbedv1connect.UnimplementedWorkspaceServiceHandler
}

func (stubTunnelService) GetWorkspace(ctx context.Context, req *pb.GetWorkspaceRequest) (*pb.Workspace, error) {
	if req.Id == "missing" {
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s", req.Id).WithSuggestion("check id")
	}
	return &pb.Workspace{
		Id:   req.Id,
		Node: httpx.PeerFrom(ctx).NodeID,
	}, nil
}

func (stubTunnelService) TraceCommand(ctx context.Context, req *pb.TraceCommandRequest, stream hotbedv1connect.WorkspaceServiceTraceCommandServerStream) error {
	if req.Id == "block" {
		<-ctx.Done()
		return ctx.Err()
	}
	for _, line := range []string{"line-1", "line-2"} {
		if err := stream.Send(&pb.TraceCommandChunk{Text: line}); err != nil {
			return err
		}
	}
	return nil
}

func TestWorkerWebSocketTunnel(t *testing.T) {
	srv := httpx.NewServer()
	hotbedv1connect.RegisterWorkspaceServiceHandler(srv, stubTunnelService{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	handler := httpx.WithStaticPeer(httpx.Peer{
		NodeID:   "cf:cluster-1",
		Hostname: "controller",
		Login:    "ramon",
	}, mux)

	done := make(chan error, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/worker" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sec-tok" {
			http.Error(w, "bad auth", http.StatusForbidden)
			return
		}
		if got := r.Header.Get("X-Hotbed-Node-Id"); got != "node-1" {
			http.Error(w, "bad node", http.StatusBadRequest)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			done <- err
			return
		}
		defer c.CloseNow()

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		sendReq := func(msg tunnelDownMessage) {
			b, _ := json.Marshal(msg)
			if err := c.Write(ctx, websocket.MessageText, b); err != nil {
				t.Errorf("write %s: %v", msg.ID, err)
			}
		}
		readUp := func() tunnelUpMessage {
			for {
				_, data, err := c.Read(ctx)
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if string(data) == "ping" {
					_ = c.Write(ctx, websocket.MessageText, []byte("pong"))
					continue
				}
				var m tunnelUpMessage
				if err := json.Unmarshal(data, &m); err != nil {
					t.Fatalf("unmarshal %q: %v", data, err)
				}
				return m
			}
		}

		// 1. Unary success
		reqBytes, _ := proto.Marshal(&pb.GetWorkspaceRequest{Id: "ws-42"})
		sendReq(tunnelDownMessage{
			Type:      "rpc_req",
			ID:        "call-1",
			Procedure: "/hotbed.v1.WorkspaceService/GetWorkspace",
			Body:      base64.StdEncoding.EncodeToString(reqBytes),
			Stream:    false,
		})
		up := readUp()
		if up.Type != "rpc_msg" || up.ID != "call-1" {
			t.Fatalf("unary reply = %+v", up)
		}
		raw, err := base64.StdEncoding.DecodeString(up.Body)
		if err != nil {
			t.Fatalf("decode body: %v", err)
		}
		var ws pb.Workspace
		if err := proto.Unmarshal(raw, &ws); err != nil {
			t.Fatalf("unmarshal ws: %v", err)
		}
		if ws.Id != "ws-42" || ws.Node != "cf:cluster-1" {
			t.Fatalf("ws = %+v, want id=ws-42 node=cf:cluster-1", &ws)
		}

		// 2. Unary error preserves Hotbed ErrorInfo code + suggestion
		missBytes, _ := proto.Marshal(&pb.GetWorkspaceRequest{Id: "missing"})
		sendReq(tunnelDownMessage{
			Type:      "rpc_req",
			ID:        "call-2",
			Procedure: "/hotbed.v1.WorkspaceService/GetWorkspace",
			Body:      base64.StdEncoding.EncodeToString(missBytes),
			Stream:    false,
		})
		up = readUp()
		if up.Type != "rpc_err" || up.Code != string(api.CodeNotFound) || up.Suggestion != "check id" {
			t.Fatalf("unary err = %+v", up)
		}

		// 3. Server-streaming RPC emits each chunk then rpc_end
		traceBytes, _ := proto.Marshal(&pb.TraceCommandRequest{Id: "cmd-1"})
		sendReq(tunnelDownMessage{
			Type:      "rpc_req",
			ID:        "call-3",
			Procedure: "/hotbed.v1.WorkspaceService/TraceCommand",
			Body:      base64.StdEncoding.EncodeToString(traceBytes),
			Stream:    true,
		})
		var lines []string
		for {
			m := readUp()
			if m.ID != "call-3" {
				t.Fatalf("unexpected id %+v", m)
			}
			if m.Type == "rpc_end" {
				break
			}
			if m.Type != "rpc_msg" {
				t.Fatalf("unexpected stream frame %+v", m)
			}
			raw, _ := base64.StdEncoding.DecodeString(m.Body)
			var ch pb.TraceCommandChunk
			if err := proto.Unmarshal(raw, &ch); err != nil {
				t.Fatalf("unmarshal chunk: %v", err)
			}
			lines = append(lines, ch.Text)
		}
		if len(lines) != 2 || lines[0] != "line-1" || lines[1] != "line-2" {
			t.Fatalf("stream lines = %v, want [line-1 line-2]", lines)
		}

		// 4. rpc_cancel cancels an in-flight streaming RPC
		blockBytes, _ := proto.Marshal(&pb.TraceCommandRequest{Id: "block"})
		sendReq(tunnelDownMessage{
			Type:      "rpc_req",
			ID:        "call-4",
			Procedure: "/hotbed.v1.WorkspaceService/TraceCommand",
			Body:      base64.StdEncoding.EncodeToString(blockBytes),
			Stream:    true,
		})
		sendReq(tunnelDownMessage{Type: "rpc_cancel", ID: "call-4"})
		up = readUp()
		if up.ID != "call-4" || (up.Type != "rpc_err" && up.Type != "rpc_end") {
			t.Fatalf("cancel reply = %+v", up)
		}

		done <- nil
		_ = c.Close(websocket.StatusNormalClosure, "done")
	}))
	defer wsSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wsURL, err := tunnelWSURL(wsSrv.URL)
	if err != nil {
		t.Fatalf("tunnelWSURL: %v", err)
	}
	go func() {
		_ = serveTunnelOnce(ctx, handler, nil, wsURL, "sec-tok", httpx.Peer{
			NodeID:   "node-1",
			Hostname: "ubu1",
		}, wsSrv.Client())
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for tunnel test")
	}
}

func TestWorkerWebSocketTunnelReadTimeoutOnSilentServer(t *testing.T) {
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		// Blackhole: read pings silently without replying "pong" to simulate a half-open socket.
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer wsSrv.Close()

	wsURL, err := tunnelWSURL(wsSrv.URL)
	if err != nil {
		t.Fatalf("tunnelWSURL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	err = serveTunnelOnceWithTimeouts(ctx, http.NotFoundHandler(), nil, wsURL, "tok", httpx.Peer{
		NodeID:   "node-1",
		Hostname: "ubu1",
	}, wsSrv.Client(), 40*time.Millisecond, 150*time.Millisecond)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected read timeout error on silent server, got nil")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("serveTunnelOnce took %s, expected fast reconnect on missed pongs", elapsed)
	}
}

// heldPipes opens pipes whose far end no one uses: they stay open until the
// worker's end closes.
type heldPipes struct{ far chan net.Conn }

func (h heldPipes) OpenPipe(context.Context, string, string, int) (net.Conn, error) {
	near, far := net.Pipe()
	h.far <- far
	return near, nil
}

// A tunnel connection that ends while a pipe is open returns, its pipe
// closed, so the worker dials again: the pipe drains what the client sent
// until the read loop closes it, which it must do before waiting for it.
func TestTunnelEndsWithAPipeOpen(t *testing.T) {
	opened := make(chan struct{})
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer c.CloseNow()
		b, _ := json.Marshal(tunnelDownMessage{Type: "pipe_open", ID: "p1", Kind: "ssh", Workspace: "w1"})
		if err := c.Write(r.Context(), websocket.MessageText, b); err != nil {
			t.Errorf("write pipe_open: %v", err)
			return
		}
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				t.Errorf("read: %v", err)
				return
			}
			var m tunnelUpMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "pipe_opened" {
				close(opened)
				_ = c.Close(websocket.StatusGoingAway, "controller restarting")
				return
			}
		}
	}))
	defer wsSrv.Close()
	wsURL, err := tunnelWSURL(wsSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	pipes := heldPipes{far: make(chan net.Conn, 1)}
	served := make(chan error, 1)
	go func() {
		served <- serveTunnelOnce(t.Context(), http.NotFoundHandler(), pipes, wsURL, "tok", httpx.Peer{NodeID: "node-1", Hostname: "ubu1"}, wsSrv.Client())
	}()
	<-opened
	far := <-pipes.far
	defer far.Close()
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("serveTunnelOnce never returned after its connection ended with a pipe open")
	}
}

// quitOnCancel serves FollowLog as the worker's does when its client goes:
// it returns cleanly once its context is canceled, saying it has started.
type quitOnCancel struct {
	hotbedv1connect.UnimplementedWorkspaceServiceHandler
	started chan struct{}
}

func (q quitOnCancel) FollowLog(ctx context.Context, _ *pb.FollowLogRequest, _ hotbedv1connect.WorkspaceServiceFollowLogServerStream) error {
	close(q.started)
	<-ctx.Done()
	return nil
}

// A call canceled while its handler runs by its tunnel connection ending
// (the worker halting) sends nothing more: its handler returning cleanly
// must not reach the controller as an rpc_end, which ended the client's
// stream as if it had ended as it should instead of failing it as
// WorkerUnreachable for the client to ride out.
func TestTunnelEndingConnectionSendsNothingMore(t *testing.T) {
	svc := quitOnCancel{started: make(chan struct{})}
	srv := httpx.NewServer()
	hotbedv1connect.RegisterWorkspaceServiceHandler(srv, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	handler := httpx.WithStaticPeer(httpx.Peer{NodeID: "cf:cluster-1", Hostname: "controller"}, mux)

	connCtx, endConn := context.WithCancel(t.Context())
	callCtx, cancelCall := context.WithCancel(connCtx)
	defer cancelCall()
	body, _ := proto.Marshal(&pb.FollowLogRequest{Id: "c-1", Follow: true})
	var sent []tunnelUpMessage
	done := make(chan struct{})
	go func() {
		defer close(done)
		dispatchTunnelRPC(callCtx, handler, tunnelDownMessage{
			Type: "rpc_req", ID: "s1", Procedure: hotbedv1connect.WorkspaceServiceFollowLogProcedure,
			Body: base64.StdEncoding.EncodeToString(body), Stream: true,
		}, nil, whileLive(connCtx, func(m tunnelUpMessage) { sent = append(sent, m) }))
	}()
	<-svc.started
	endConn()
	<-done
	if len(sent) != 0 {
		t.Errorf("the worker sent %+v about the canceled call, want nothing", sent)
	}
}

// chunky serves DownloadFiles as n chunks of size bytes each.
type chunky struct {
	hotbedv1connect.UnimplementedWorkspaceServiceHandler
	n, size int
}

func (c chunky) DownloadFiles(_ context.Context, _ *pb.DownloadFilesRequest, stream hotbedv1connect.WorkspaceServiceDownloadFilesServerStream) error {
	for range c.n {
		if err := stream.Send(&pb.FileArchiveChunk{Data: make([]byte, c.size)}); err != nil {
			return err
		}
	}
	return nil
}

func chunkyHandler(n, size int) http.Handler {
	srv := httpx.NewServer()
	hotbedv1connect.RegisterWorkspaceServiceHandler(srv, chunky{n: n, size: size})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	return httpx.WithStaticPeer(httpx.Peer{NodeID: "cf:cluster-1", Hostname: "controller"}, mux)
}

func downloadReq(window int64) tunnelDownMessage {
	body, _ := proto.Marshal(&pb.DownloadFilesRequest{WorkspaceId: "w-1", Paths: []string{"x"}})
	return tunnelDownMessage{
		Type: "rpc_req", ID: "d1", Procedure: hotbedv1connect.WorkspaceServiceDownloadFilesProcedure,
		Body: base64.StdEncoding.EncodeToString(body), Stream: true, Window: window,
	}
}

// A server-streaming call the controller gave a window sends no more of
// its messages than the window holds until the controller acknowledges
// those before: the controller keeps a stream's unread messages, and a
// download of gigabytes outran its buffer.
func TestTunnelStreamWindowHoldsMessagesUntilAcked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var msgs []int
		ended := false
		send := func(m tunnelUpMessage) {
			mu.Lock()
			defer mu.Unlock()
			switch m.Type {
			case "rpc_msg":
				b, _ := base64.StdEncoding.DecodeString(m.Body)
				msgs = append(msgs, len(b))
			case "rpc_end":
				ended = true
			default:
				t.Errorf("unexpected %+v", m)
			}
		}
		sent := func() (int, int64, bool) {
			mu.Lock()
			defer mu.Unlock()
			var total int64
			for _, n := range msgs {
				total += int64(n)
			}
			return len(msgs), total, ended
		}
		win := newStreamWindow(250 << 10)
		go dispatchTunnelRPC(t.Context(), chunkyHandler(6, 100<<10), downloadReq(250<<10), win, send)

		synctest.Wait()
		n, bytes, done := sent()
		if n != 2 || done {
			t.Fatalf("before any ack: %d messages (%d bytes) sent, ended %v; want the 2 that fit 250 KiB", n, bytes, done)
		}
		win.ack(bytes)
		synctest.Wait()
		if n, _, done = sent(); n != 4 || done {
			t.Fatalf("after acking the first 2: %d messages sent, ended %v; want 4", n, done)
		}
		win.ack(1 << 30)
		synctest.Wait()
		if n, _, done = sent(); n != 6 || !done {
			t.Fatalf("after acking all: %d messages sent, ended %v; want 6 and the end", n, done)
		}
	})
}

// A message larger than the window goes alone, once nothing is
// unacknowledged, rather than never.
func TestTunnelStreamWindowPassesAMessageLargerThanIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var types []string
		win := newStreamWindow(10 << 10)
		go dispatchTunnelRPC(t.Context(), chunkyHandler(2, 100<<10), downloadReq(10<<10), win, func(m tunnelUpMessage) {
			mu.Lock()
			types = append(types, m.Type)
			mu.Unlock()
		})
		synctest.Wait()
		mu.Lock()
		got := slices.Clone(types)
		mu.Unlock()
		if !slices.Equal(got, []string{"rpc_msg"}) {
			t.Fatalf("before any ack: sent %q, want one rpc_msg", got)
		}
		win.ack(1 << 30)
		synctest.Wait()
		mu.Lock()
		got = slices.Clone(types)
		mu.Unlock()
		if !slices.Equal(got, []string{"rpc_msg", "rpc_msg", "rpc_end"}) {
			t.Fatalf("after the ack: sent %q", got)
		}
	})
}

// A call whose caller goes while its window is full ends, its handler
// told so, rather than waiting for an ack that never comes.
func TestTunnelStreamWindowEndsWithItsCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			dispatchTunnelRPC(ctx, chunkyHandler(100, 100<<10), downloadReq(150<<10), newStreamWindow(150<<10), func(tunnelUpMessage) {})
		}()
		synctest.Wait()
		cancel()
		<-done
	})
}

// A worker refuses a procedure it has no handler for (one newer than its
// build) as unimplemented, unary or streaming: cf-controller's
// workerRpcError knows a worker older than the controller by it, as the
// controller deploys first and calls new procedures on old workers. (Before
// asHTTP2 a stream got INTERNAL "HTTP Version Not Supported".)
func TestTunnelUnknownProcedureIsUnimplemented(t *testing.T) {
	handler := Handler(httpx.Peer{NodeID: "cf:cluster-1", Hostname: "controller"}, nil)
	for _, stream := range []bool{false, true} {
		var got []tunnelUpMessage
		dispatchTunnelRPC(t.Context(), handler, tunnelDownMessage{
			Type: "rpc_req", ID: "x1", Procedure: "/hotbed.v1.WorkspaceService/NoSuchProcedure", Stream: stream,
		}, nil, func(m tunnelUpMessage) { got = append(got, m) })
		want := []tunnelUpMessage{{Type: "rpc_err", ID: "x1", Code: string(api.CodePlatformNotSupported),
			Message: `procedure "/hotbed.v1.WorkspaceService/NoSuchProcedure" not registered`}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("stream %v: sent %+v, want %+v", stream, got, want)
		}
	}
}
