package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/httpx"
)

// tunnelDownMessage is sent by the Cloudflare Workers controller DO to a worker
// over /ws/worker.
type tunnelDownMessage struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Procedure string `json:"procedure,omitempty"`
	Body      string `json:"body,omitempty"`
	Stream    bool   `json:"stream,omitempty"`
	// ClientStream: the call's request is a stream (Sync), its messages
	// following in rpc_send frames, rpc_close_send ending them.
	ClientStream bool `json:"clientStream,omitempty"`
	// Window, on a server-streaming rpc_req: send at most this many bytes
	// of its messages the controller has not acknowledged (rpc_ack's
	// Bytes) yet. 0 (a controller from before it) is no limit.
	Window int64 `json:"window,omitempty"`
	// Bytes is an rpc_ack's: how many bytes of the call's messages the
	// controller has passed on to its caller since its last.
	Bytes int64 `json:"bytes,omitempty"`
	// Kind, Workspace and Port are a pipe_open's: a byte stream between a
	// client and, on this worker, its shell server ("ssh") or a port a
	// command of Workspace's serves on ("port").
	Kind      string `json:"kind,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Port      int    `json:"port,omitempty"`
	// HTTP and WebSocket port proxy fields (http_req, ws_open, ws_msg, ws_close).
	Method      string      `json:"method,omitempty"`
	Path        string      `json:"path,omitempty"`
	Headers     [][2]string `json:"headers,omitempty"`
	HasBody     bool        `json:"hasBody,omitempty"`
	Protocols   []string    `json:"protocols,omitempty"`
	Binary      bool        `json:"binary,omitempty"`
	More        bool        `json:"more,omitempty"`
	CloseCode   int         `json:"closeCode,omitempty"`
	CloseReason string      `json:"closeReason,omitempty"`
}

// pipeOpener opens the worker's end of a pipe the controller relays a
// client's byte stream through.
type pipeOpener interface {
	OpenPipe(ctx context.Context, kind, workspace string, port int) (net.Conn, error)
}

// tunnelUpMessage is sent by a worker back to the Cloudflare Workers controller
// DO over /ws/worker.
type tunnelUpMessage struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	Body       string `json:"body,omitempty"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
	Retryable  bool   `json:"retryable,omitempty"`
	// Headers are the response headers the controller passes on to its
	// caller (api.ProgressHeader), on a call's first message.
	Headers map[string]string `json:"headers,omitempty"`
	// HTTP and WebSocket port proxy response fields.
	Status      int         `json:"status,omitempty"`
	HeaderPairs [][2]string `json:"headerPairs,omitempty"`
	Done        bool        `json:"done,omitempty"`
	Protocol    string      `json:"protocol,omitempty"`
	Binary      bool        `json:"binary,omitempty"`
	More        bool        `json:"more,omitempty"`
	CloseCode   int         `json:"closeCode,omitempty"`
	CloseReason string      `json:"closeReason,omitempty"`
}

// tunnelHeaders are the response headers of h the controller passes on.
func tunnelHeaders(h http.Header) map[string]string {
	if v := h.Get(api.ProgressHeader); v != "" {
		return map[string]string{api.ProgressHeader: v}
	}
	return nil
}

// Tunnel maintains an outbound persistent WebSocket connection to a remote
// Cloudflare Workers controller (/ws/worker) and dispatches incoming
// controller->worker WorkspaceService RPCs against eng until ctx is cancelled.
func Tunnel(
	ctx context.Context,
	eng *Engine,
	controllerBaseURL string,
	token string,
	self httpx.Peer,
	controllerNodeID string,
	owner string,
	hc *http.Client,
) error {
	return TunnelWithMiddleware(ctx, eng, controllerBaseURL, token, self, controllerNodeID, owner, hc, nil)
}

// TunnelWithMiddleware is Tunnel with an optional HTTP middleware around the
// incoming controller->worker WorkspaceService handler (used by tests for fault
// injection such as network partitions and workspace creation gates).
func TunnelWithMiddleware(
	ctx context.Context,
	eng *Engine,
	controllerBaseURL string,
	token string,
	self httpx.Peer,
	controllerNodeID string,
	owner string,
	hc *http.Client,
	wrap func(http.Handler) http.Handler,
) error {
	handler := Handler(httpx.Peer{
		NodeID:   controllerNodeID,
		Hostname: "controller",
		Login:    owner,
	}, eng)
	// Sandbox control is reachable exclusively from the authenticated reverse tunnel.
	mux := http.NewServeMux()
	mux.Handle("/", handler)
	mux.HandleFunc("POST /internal/sandbox", eng.sandboxRPC)
	mux.Handle("POST /internal/install-sandbox-image", eng.guardTransfer(http.HandlerFunc(eng.installSandboxImageRPC)))
	handler = mux
	if wrap != nil {
		handler = wrap(handler)
	}
	return runTunnelLoop(ctx, handler, eng, controllerBaseURL, token, self, hc)
}

func tunnelWSURL(controllerBaseURL string) (string, error) {
	u, err := url.Parse(controllerBaseURL)
	if err != nil {
		return "", fmt.Errorf("parse controller URL %q: %w", controllerBaseURL, err)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported controller scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/worker"
	return u.String(), nil
}

func runTunnelLoop(
	ctx context.Context,
	handler http.Handler,
	pipes pipeOpener,
	controllerBaseURL string,
	token string,
	self httpx.Peer,
	hc *http.Client,
) error {
	wsURL, err := tunnelWSURL(controllerBaseURL)
	if err != nil {
		return err
	}
	const (
		quickReconnectDelay = 150 * time.Millisecond
		initialBackoff      = time.Second
		maxBackoff          = 30 * time.Second
	)
	backoff := initialBackoff
	for {
		if ctx.Err() != nil {
			return nil
		}
		connectedAt := time.Now()
		err := serveTunnelOnce(ctx, handler, pipes, wsURL, token, self, hc)
		if ctx.Err() != nil {
			return nil
		}
		delay := backoff
		if time.Since(connectedAt) > 15*time.Second {
			// A sustained tunnel dropped (e.g. edge reset or DO deploy);
			// reconnect promptly once before escalating to exponential backoff.
			delay = quickReconnectDelay
			backoff = initialBackoff
		} else {
			backoff = min(backoff*2, maxBackoff)
		}
		slog.Warn("controller WebSocket tunnel disconnected; reconnecting", "url", wsURL, "backoff", delay, "err", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}

// defaultTunnelPingInterval and defaultTunnelReadTimeout control WebSocket
// liveness detection. Cloudflare's WebSocket Auto-Response replies "pong" to
// every "ping" without waking the Durable Object; if no frame arrives within
// defaultTunnelReadTimeout (25s < controller WORKER_RPC_TIMEOUT_MS 30s), the
// socket is treated as half-open (e.g. after a Wi-Fi AP roam or NAT drop) and
// closed so runTunnelLoop reconnects before in-flight 30s RPCs time out.
//
// defaultClientStreamQueueBytes and defaultPipeQueueBytes cap how many unread
// bytes a single client-streaming RPC (Sync) or byte pipe may buffer while its
// consumer lags. The tunnel read loop never blocks on a single stream (doing so
// would head-of-line block every other RPC, rpc_cancel, rpc_ack, and ping/pong
// on the shared WebSocket); instead, only an overflowing stream is aborted.
const (
	defaultTunnelPingInterval     = 10 * time.Second
	defaultTunnelReadTimeout      = 25 * time.Second
	defaultClientStreamQueueBytes = 64 << 20
	defaultPipeQueueBytes         = 16 << 20
)

type tunnelOptions struct {
	pingInterval          time.Duration
	readTimeout           time.Duration
	clientStreamQueueSize int64
	pipeQueueSize         int64
}

func defaultTunnelOptions() tunnelOptions {
	return tunnelOptions{
		pingInterval:          defaultTunnelPingInterval,
		readTimeout:           defaultTunnelReadTimeout,
		clientStreamQueueSize: defaultClientStreamQueueBytes,
		pipeQueueSize:         defaultPipeQueueBytes,
	}
}

func serveTunnelOnce(
	ctx context.Context,
	handler http.Handler,
	pipes pipeOpener,
	wsURL string,
	token string,
	self httpx.Peer,
	hc *http.Client,
) error {
	return serveTunnelOnceWithOptions(ctx, handler, pipes, wsURL, token, self, hc, defaultTunnelOptions())
}

func serveTunnelOnceWithTimeouts(
	ctx context.Context,
	handler http.Handler,
	pipes pipeOpener,
	wsURL string,
	token string,
	self httpx.Peer,
	hc *http.Client,
	pingInterval time.Duration,
	readTimeout time.Duration,
) error {
	opts := defaultTunnelOptions()
	opts.pingInterval = pingInterval
	opts.readTimeout = readTimeout
	return serveTunnelOnceWithOptions(ctx, handler, pipes, wsURL, token, self, hc, opts)
}

func serveTunnelOnceWithOptions(
	ctx context.Context,
	handler http.Handler,
	pipes pipeOpener,
	wsURL string,
	token string,
	self httpx.Peer,
	hc *http.Client,
	tOpts tunnelOptions,
) error {
	pingInterval := tOpts.pingInterval
	if pingInterval <= 0 {
		pingInterval = defaultTunnelPingInterval
	}
	readTimeout := tOpts.readTimeout
	if readTimeout <= 0 {
		readTimeout = defaultTunnelReadTimeout
	}
	clientStreamQueueSize := tOpts.clientStreamQueueSize
	if clientStreamQueueSize <= 0 {
		clientStreamQueueSize = defaultClientStreamQueueBytes
	}
	pipeQueueSize := tOpts.pipeQueueSize
	if pipeQueueSize <= 0 {
		pipeQueueSize = defaultPipeQueueBytes
	}
	headers := http.Header{}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	if self.NodeID != "" {
		headers.Set("X-Hotbed-Node-Id", self.NodeID)
	}
	if self.Hostname != "" {
		headers.Set("X-Hotbed-Host", self.Hostname)
	}
	headers.Set("X-Hotbed-Tunnel-Caps", "tunnel-ping")
	dialCtx, dialCancel := context.WithTimeout(ctx, 20*time.Second)
	defer dialCancel()

	opts := &websocket.DialOptions{HTTPHeader: headers}
	if hc != nil {
		opts.HTTPClient = hc
	}
	conn, _, err := websocket.Dial(dialCtx, wsURL, opts)
	if err != nil {
		return fmt.Errorf("dial %s: %w", wsURL, err)
	}
	// Allow large WorkspaceService responses (e.g. GetLogLines up to 1 MiB + base64 overhead).
	conn.SetReadLimit(16 * 1024 * 1024)
	defer conn.CloseNow()

	slog.Info("controller WebSocket tunnel connected", "url", wsURL, "node", self.Hostname)

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	var writeMu sync.Mutex
	sendText := func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, cancel := context.WithTimeout(connCtx, 30*time.Second)
		defer cancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}
	sendMsg := func(msg tunnelUpMessage) {
		b, err := json.Marshal(msg)
		if err != nil {
			return
		}
		if err := sendText(b); err != nil && connCtx.Err() == nil {
			slog.Warn("write controller tunnel message", "id", msg.ID, "type", msg.Type, "err", err)
			// Tear down the broken tunnel immediately rather than dropping an
			// RPC reply and leaving the controller waiting for it.
			connCancel()
		}
	}

	// Keepalive "ping" frames handled by Cloudflare's WebSocket Auto-Response
	// ("ping" -> "pong") without waking the Durable Object from hibernation.
	go func() {
		t := time.NewTicker(pingInterval)
		defer t.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-t.C:
				if err := sendText([]byte("ping")); err != nil {
					connCancel()
					return
				}
			}
		}
	}()

	type activePipe struct {
		q      *tunnelQueue
		cancel context.CancelCauseFunc
	}
	var inflightMu sync.Mutex
	inflight := map[string]context.CancelCauseFunc{}
	// The windows of server-streaming calls under way, by ID.
	windows := map[string]*streamWindow{}
	// The request streams of client-streaming calls under way, by ID.
	sending := map[string]*tunnelQueue{}
	// The pipes open, by ID: what the client sends each, in order.
	piping := map[string]activePipe{}
	// The proxied WebSockets open, by ID.
	wsProxies := map[string]activePipe{}
	var wg sync.WaitGroup
	// As the connection ends, cancel every in-flight call and pipe and close
	// their queues so their goroutines exit promptly before wg.Wait returns.
	defer func() {
		connCancel()
		inflightMu.Lock()
		for _, q := range sending {
			q.closeEOF()
		}
		for _, p := range piping {
			p.q.closeEOF()
		}
		for _, p := range wsProxies {
			p.q.closeEOF()
		}
		inflightMu.Unlock()
		wg.Wait()
	}()

	for {
		readCtx, readCancel := context.WithTimeout(connCtx, readTimeout)
		_, data, err := conn.Read(readCtx)
		readCancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && connCtx.Err() == nil {
				return fmt.Errorf("tunnel read timeout after %s (no pong/frame received): %w", readTimeout, err)
			}
			return err
		}
		if bytes.Equal(data, []byte("pong")) || bytes.Equal(data, []byte("ping")) {
			continue
		}
		var req tunnelDownMessage
		if err := json.Unmarshal(data, &req); err != nil {
			slog.Warn("ignore malformed controller tunnel frame", "err", err)
			continue
		}
		switch req.Type {
		case "tunnel_ping":
			// Reply off the read loop so long-running RPCs cannot stall liveness probes (#19082).
			pingID := req.ID
			pongSend := whileLive(connCtx, sendMsg)
			go pongSend(tunnelUpMessage{Type: "tunnel_pong", ID: pingID})
		case "rpc_cancel", "http_cancel":
			inflightMu.Lock()
			cancel := inflight[req.ID]
			delete(inflight, req.ID)
			q := sending[req.ID]
			delete(sending, req.ID)
			delete(windows, req.ID)
			inflightMu.Unlock()
			if cancel != nil {
				cancel(context.Canceled)
			}
			if q != nil {
				q.abort(context.Canceled)
			}
		case "rpc_ack", "http_ack":
			inflightMu.Lock()
			win := windows[req.ID]
			inflightMu.Unlock()
			if win != nil {
				win.ack(req.Bytes)
			}
		case "rpc_send", "rpc_close_send", "http_req_body", "http_req_end":
			isClose := req.Type == "rpc_close_send" || req.Type == "http_req_end"
			inflightMu.Lock()
			q, ok := sending[req.ID]
			if ok && isClose {
				delete(sending, req.ID)
			}
			inflightMu.Unlock()
			if !ok {
				continue
			}
			if isClose {
				q.closeEOF()
				continue
			}
			msg, err := base64.StdEncoding.DecodeString(req.Body)
			if err != nil {
				slog.Warn("ignore a controller tunnel request message that is not base64", "id", req.ID, "err", err)
				continue
			}
			if _, overflow := q.push(msg); overflow {
				slog.Warn("aborting client-stream/proxy request after receive buffer overflow", "id", req.ID, "type", req.Type, "limit", clientStreamQueueSize)
				inflightMu.Lock()
				cancel := inflight[req.ID]
				delete(inflight, req.ID)
				delete(sending, req.ID)
				inflightMu.Unlock()
				if cancel != nil {
					cancel(errTunnelQueueOverflow)
				}
			}
		case "pipe_open":
			if pipes == nil {
				pipeSend := whileLive(connCtx, sendMsg)
				wg.Add(1)
				go func(id string) {
					defer wg.Done()
					pipeSend(tunnelUpMessage{Type: "pipe_close", ID: id, Message: "this worker opens no pipes"})
				}(req.ID)
				continue
			}
			in := newTunnelQueue(pipeQueueSize)
			pipeCtx, pipeCancel := context.WithCancelCause(connCtx)
			inflightMu.Lock()
			piping[req.ID] = activePipe{q: in, cancel: pipeCancel}
			inflightMu.Unlock()
			pipeSend := whileLive(connCtx, sendMsg)
			wg.Add(1)
			go func(r tunnelDownMessage) {
				defer wg.Done()
				defer func() {
					pipeCancel(nil)
					inflightMu.Lock()
					delete(piping, r.ID)
					inflightMu.Unlock()
				}()
				servePipe(pipeCtx, pipes, r, in, pipeSend)
			}(req)
		case "pipe_data", "pipe_close":
			inflightMu.Lock()
			p, ok := piping[req.ID]
			if ok && req.Type == "pipe_close" {
				delete(piping, req.ID)
			}
			inflightMu.Unlock()
			if !ok {
				continue
			}
			if req.Type == "pipe_close" {
				p.q.closeEOF()
				continue
			}
			b, err := base64.StdEncoding.DecodeString(req.Body)
			if err != nil {
				inflightMu.Lock()
				delete(piping, req.ID)
				inflightMu.Unlock()
				p.q.closeEOF()
				continue
			}
			if _, overflow := p.q.push(b); overflow {
				slog.Warn("closing pipe after receive buffer overflow", "id", req.ID, "limit", pipeQueueSize)
				inflightMu.Lock()
				delete(piping, req.ID)
				inflightMu.Unlock()
				p.cancel(errTunnelQueueOverflow)
			}
		case "rpc_req":
			callCtx, callCancel := context.WithCancelCause(connCtx)
			var win *streamWindow
			if req.Stream && req.Window > 0 {
				win = newStreamWindow(req.Window)
			}
			var reqs *tunnelQueue
			if req.ClientStream {
				reqs = newTunnelQueue(clientStreamQueueSize)
			}
			inflightMu.Lock()
			inflight[req.ID] = callCancel
			if win != nil {
				windows[req.ID] = win
			}
			if reqs != nil {
				sending[req.ID] = reqs
			}
			inflightMu.Unlock()
			callSend := whileLive(connCtx, sendMsg)
			wg.Add(1)
			go func(r tunnelDownMessage) {
				defer wg.Done()
				defer func() {
					callCancel(nil)
					inflightMu.Lock()
					delete(inflight, r.ID)
					delete(windows, r.ID)
					delete(sending, r.ID)
					inflightMu.Unlock()
				}()
				if reqs != nil {
					dispatchTunnelClientStream(callCtx, handler, r.ID, r.Procedure, reqs, callSend)
					return
				}
				dispatchTunnelRPC(callCtx, handler, r, win, callSend)
			}(req)
		case "http_req":
			callCtx, callCancel := context.WithCancelCause(connCtx)
			var win *streamWindow
			if req.Window > 0 {
				win = newStreamWindow(req.Window)
			}
			var bodyQ *tunnelQueue
			if req.HasBody {
				bodyQ = newTunnelQueue(clientStreamQueueSize)
			}
			inflightMu.Lock()
			inflight[req.ID] = callCancel
			if win != nil {
				windows[req.ID] = win
			}
			if bodyQ != nil {
				sending[req.ID] = bodyQ
			}
			inflightMu.Unlock()
			proxySend := whileLive(connCtx, sendMsg)
			wg.Add(1)
			go func(r tunnelDownMessage) {
				defer wg.Done()
				defer func() {
					callCancel(nil)
					inflightMu.Lock()
					delete(inflight, r.ID)
					delete(windows, r.ID)
					delete(sending, r.ID)
					inflightMu.Unlock()
				}()
				serveHTTPProxy(callCtx, pipes, r, bodyQ, win, proxySend)
			}(req)
		case "ws_open":
			in := newTunnelQueue(pipeQueueSize)
			wsCtx, wsCancel := context.WithCancelCause(connCtx)
			inflightMu.Lock()
			wsProxies[req.ID] = activePipe{q: in, cancel: wsCancel}
			inflightMu.Unlock()
			wsSend := whileLive(connCtx, sendMsg)
			wg.Add(1)
			go func(r tunnelDownMessage) {
				defer wg.Done()
				defer func() {
					wsCancel(nil)
					inflightMu.Lock()
					delete(wsProxies, r.ID)
					inflightMu.Unlock()
				}()
				serveWSProxy(wsCtx, pipes, r, in, wsSend)
			}(req)
		case "ws_msg", "ws_close":
			inflightMu.Lock()
			p, ok := wsProxies[req.ID]
			if ok && req.Type == "ws_close" {
				delete(wsProxies, req.ID)
			}
			inflightMu.Unlock()
			if !ok {
				continue
			}
			frame := encodeWSInboundFrame(wsInboundFrame{
				Close:       req.Type == "ws_close",
				Binary:      req.Binary,
				Body:        req.Body,
				More:        req.More,
				CloseCode:   req.CloseCode,
				CloseReason: req.CloseReason,
			})
			if _, overflow := p.q.push(frame); overflow {
				slog.Warn("closing proxied WebSocket after receive buffer overflow", "id", req.ID, "limit", pipeQueueSize)
				inflightMu.Lock()
				delete(wsProxies, req.ID)
				inflightMu.Unlock()
				p.cancel(errTunnelQueueOverflow)
			}
			if req.Type == "ws_close" {
				p.q.closeEOF()
			}
		}
	}
}

// whileLive is send for the calls of a connection whose context is ctx,
// saying nothing once the connection is ending (the worker halting): its
// calls are canceled with it, and their handlers return as ones whose
// client went away do, often cleanly, so an rpc_end would tell the
// controller that a call ended as it should, ending its client's stream as
// if it had. The controller fails the calls of a connection that closed as
// WorkerUnreachable, which their clients ride out.
func whileLive(ctx context.Context, send func(tunnelUpMessage)) func(tunnelUpMessage) {
	return func(m tunnelUpMessage) {
		if ctx.Err() == nil {
			send(m)
		}
	}
}

// dispatchTunnelRPC serves a call whose request is one message; win, for a
// server-streaming one, holds its messages back (nil: never).
func dispatchTunnelRPC(
	ctx context.Context,
	handler http.Handler,
	req tunnelDownMessage,
	win *streamWindow,
	send func(tunnelUpMessage),
) {
	bodyBytes, err := base64.StdEncoding.DecodeString(req.Body)
	if err != nil {
		send(tunnelUpMessage{
			Type:    "rpc_err",
			ID:      req.ID,
			Code:    string(api.CodeInvalidArgs),
			Message: "invalid base64 request body: " + err.Error(),
		})
		return
	}
	if req.Stream {
		dispatchTunnelStream(ctx, handler, req.ID, req.Procedure, bodyBytes, win, send)
		return
	}
	dispatchTunnelUnary(ctx, handler, req.ID, req.Procedure, bodyBytes, send)
}

func dispatchTunnelUnary(
	ctx context.Context,
	handler http.Handler,
	id, procedure string,
	bodyBytes []byte,
	send func(tunnelUpMessage),
) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://tunnel.local"+procedure, bytes.NewReader(bodyBytes))
	if err != nil {
		send(tunnelUpMessage{Type: "rpc_err", ID: id, Code: string(api.CodeInternal), Message: err.Error()})
		return
	}
	httpReq.Header.Set("Content-Type", "application/proto")
	httpReq.Header.Set("Connect-Protocol-Version", "1")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httpReq)
	resp := rec.Result()
	respBody := rec.Body.Bytes()

	if resp.StatusCode == http.StatusOK {
		send(tunnelUpMessage{
			Type:    "rpc_msg",
			ID:      id,
			Body:    base64.StdEncoding.EncodeToString(respBody),
			Headers: tunnelHeaders(resp.Header),
		})
		return
	}
	send(connectJSONToTunnelErr(id, respBody, resp.Status))
}

func dispatchTunnelStream(
	ctx context.Context,
	handler http.Handler,
	id, procedure string,
	bodyBytes []byte,
	win *streamWindow,
	send func(tunnelUpMessage),
) {
	// Wrap the single unary request message in a Connect 5-byte envelope frame.
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(bodyBytes)))
	bodyReader := io.MultiReader(bytes.NewReader(hdr[:]), bytes.NewReader(bodyBytes))

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://tunnel.local"+procedure, bodyReader)
	if err != nil {
		send(tunnelUpMessage{Type: "rpc_err", ID: id, Code: string(api.CodeInternal), Message: err.Error()})
		return
	}
	httpReq.Header.Set("Content-Type", "application/connect+proto")
	httpReq.Header.Set("Connect-Protocol-Version", "1")
	asHTTP2(httpReq)

	w := &tunnelStreamWriter{
		ctx:    ctx,
		header: make(http.Header),
		id:     id,
		send:   send,
		window: win,
	}
	handler.ServeHTTP(w, httpReq)
	w.finish()
}

// asHTTP2 has a tunneled streaming call's request say HTTP/2, which a
// tunnel stream is as much as a request can be: a streaming procedure this
// worker has no handler for (one newer than its build) is then refused as
// unimplemented, which the controller explains, not with the 505 Connect
// gives a stream of unknown type over HTTP/1.1, which said nothing
// (cf-controller workerRpcError still reads that from older workers).
func asHTTP2(r *http.Request) {
	r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
}

var errTunnelQueueOverflow = errors.New("tunnel stream receive buffer full")

// tunnelQueue is a non-blocking, byte-bounded FIFO queue fed by the tunnel's
// single WebSocket read loop and drained by one client-streaming RPC or byte
// pipe. push never blocks the read loop; if a slow consumer lets unread frames
// exceed maxBytes, push aborts only this queue and drops its buffered bytes so
// unrelated RPCs, rpc_cancel, rpc_ack, and keepalive pings keep flowing.
type tunnelQueue struct {
	mu       sync.Mutex
	maxBytes int64
	queued   int64
	items    [][]byte
	head     int
	eof      bool
	aborted  bool
	abortErr error
	wake     chan struct{}
}

func newTunnelQueue(maxBytes int64) *tunnelQueue {
	return &tunnelQueue{
		maxBytes: maxBytes,
		wake:     make(chan struct{}, 1),
	}
}

func (q *tunnelQueue) signalLocked() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func tunnelFrameCost(b []byte) int64 {
	// Charge at least 64 bytes per frame so many empty frames still hit maxBytes.
	return max(int64(len(b)), 64)
}

func (q *tunnelQueue) push(b []byte) (accepted bool, overflow bool) {
	cost := tunnelFrameCost(b)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.eof || q.aborted {
		return false, false
	}
	if q.maxBytes > 0 && q.queued+cost > q.maxBytes {
		q.aborted = true
		q.abortErr = errTunnelQueueOverflow
		q.items = nil
		q.head = 0
		q.queued = 0
		q.signalLocked()
		return false, true
	}
	q.items = append(q.items, b)
	q.queued += cost
	q.signalLocked()
	return true, false
}

func (q *tunnelQueue) closeEOF() {
	q.mu.Lock()
	q.eof = true
	q.signalLocked()
	q.mu.Unlock()
}

func (q *tunnelQueue) abort(err error) {
	q.mu.Lock()
	if !q.aborted {
		q.aborted = true
		q.abortErr = err
	}
	q.items = nil
	q.head = 0
	q.queued = 0
	q.signalLocked()
	q.mu.Unlock()
}

func (q *tunnelQueue) pop(ctx context.Context) ([]byte, bool, error) {
	for {
		q.mu.Lock()
		if q.aborted {
			err := q.abortErr
			q.mu.Unlock()
			return nil, false, err
		}
		if q.head < len(q.items) {
			b := q.items[q.head]
			q.items[q.head] = nil
			q.head++
			q.queued -= tunnelFrameCost(b)
			if q.head == len(q.items) {
				q.items = nil
				q.head = 0
			} else if q.head >= 64 && q.head*2 >= len(q.items) {
				q.items = append([][]byte(nil), q.items[q.head:]...)
				q.head = 0
			}
			q.mu.Unlock()
			return b, true, nil
		}
		if q.eof {
			q.mu.Unlock()
			return nil, false, nil
		}
		q.mu.Unlock()
		select {
		case <-q.wake:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

// servePipe opens the worker's end of pipe r and copies bytes both ways
// until either end closes: in is what the client sends, in order; what the
// worker's end writes goes back in pipe_data frames, pipe_close last, with why
// if it failed.
func servePipe(ctx context.Context, pipes pipeOpener, r tunnelDownMessage, in *tunnelQueue, send func(tunnelUpMessage)) {
	pipeCtx, pipeCancel := context.WithCancel(ctx)
	defer pipeCancel()
	defer in.abort(io.ErrClosedPipe)

	conn, err := pipes.OpenPipe(pipeCtx, r.Kind, r.Workspace, r.Port)
	if err != nil {
		msg := err.Error()
		if errors.Is(context.Cause(ctx), errTunnelQueueOverflow) {
			msg = "pipe receive buffer full: consumer too slow"
		}
		send(tunnelUpMessage{Type: "pipe_close", ID: r.ID, Message: msg})
		return
	}
	// Close conn as soon as pipeCtx ends so a blocked conn.Write or conn.Read
	// unblocks promptly instead of stalling tunnel teardown.
	stopClose := context.AfterFunc(pipeCtx, func() { _ = conn.Close() })
	defer func() {
		stopClose()
		_ = conn.Close()
	}()

	send(tunnelUpMessage{Type: "pipe_opened", ID: r.ID})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pipeCancel()
		buf := make([]byte, 64<<10)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				send(tunnelUpMessage{Type: "pipe_data", ID: r.ID, Body: base64.StdEncoding.EncodeToString(buf[:n])})
			}
			if err != nil {
				return
			}
		}
	}()
	var closeReason string
	for {
		b, ok, err := in.pop(pipeCtx)
		if err != nil {
			if errors.Is(err, errTunnelQueueOverflow) {
				closeReason = "pipe receive buffer full: consumer too slow"
			}
			break
		}
		if !ok {
			break
		}
		if _, err := conn.Write(b); err != nil {
			break
		}
	}
	pipeCancel()
	_ = conn.Close()
	<-done
	if closeReason == "" && errors.Is(context.Cause(ctx), errTunnelQueueOverflow) {
		closeReason = "pipe receive buffer full: consumer too slow"
	}
	send(tunnelUpMessage{Type: "pipe_close", ID: r.ID, Message: closeReason})
}

type tunnelStreamAbortKey struct{}

// tunnelStreamAbortOf returns a callback that aborts the incoming request
// stream of a client-streaming tunnel RPC (e.g. WorkspaceService/Sync) without
// canceling the outer RPC response context, allowing the handler to unblock
// stream.Receive() and return a typed error (such as CodeConflict when
// superseded by a newer sync).
func tunnelStreamAbortOf(ctx context.Context) func(error) {
	fn, _ := ctx.Value(tunnelStreamAbortKey{}).(func(error))
	return fn
}

// dispatchTunnelClientStream serves a client-streaming call (Sync), its
// request messages arriving on reqs until EOF, and sends its one response
// message, or its error.
func dispatchTunnelClientStream(
	ctx context.Context,
	handler http.Handler,
	id, procedure string,
	reqs *tunnelQueue,
	send func(tunnelUpMessage),
) {
	body, feed := io.Pipe()
	feedDone := make(chan struct{})
	go func() {
		defer close(feedDone)
		for {
			msg, ok, err := reqs.pop(ctx)
			if err != nil {
				_ = feed.CloseWithError(err)
				return
			}
			if !ok {
				_ = feed.Close()
				return
			}
			var hdr [5]byte
			binary.BigEndian.PutUint32(hdr[1:5], uint32(len(msg)))
			if _, err := feed.Write(hdr[:]); err != nil {
				return
			}
			if len(msg) > 0 {
				if _, err := feed.Write(msg); err != nil {
					return
				}
			}
		}
	}()
	reqCtx := context.WithValue(ctx, tunnelStreamAbortKey{}, func(cause error) {
		if cause == nil {
			cause = context.Canceled
		}
		reqs.abort(cause)
	})
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://tunnel.local"+procedure, body)
	if err != nil {
		_ = body.CloseWithError(err)
		reqs.abort(err)
		<-feedDone
		send(tunnelUpMessage{Type: "rpc_err", ID: id, Code: string(api.CodeInternal), Message: err.Error()})
		return
	}
	httpReq.Header.Set("Content-Type", "application/connect+proto")
	httpReq.Header.Set("Connect-Protocol-Version", "1")
	asHTTP2(httpReq)
	w := &tunnelStreamWriter{ctx: ctx, header: make(http.Header), id: id, send: send}
	handler.ServeHTTP(w, httpReq)
	_ = body.Close()
	reqs.abort(io.ErrClosedPipe)
	<-feedDone
	w.finish()
}

type tunnelStreamWriter struct {
	ctx      context.Context
	header   http.Header
	status   int
	id       string
	send     func(tunnelUpMessage)
	buf      bytes.Buffer
	ended    bool
	errBytes bytes.Buffer
	// sentAny: a message went, with the headers.
	sentAny bool
	// window, when the controller gave one, holds Write back until the
	// controller has passed on enough of what went before.
	window *streamWindow
}

func (w *tunnelStreamWriter) Header() http.Header { return w.header }

func (w *tunnelStreamWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *tunnelStreamWriter) Flush() {}

func (w *tunnelStreamWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status != http.StatusOK {
		return w.errBytes.Write(p)
	}
	n, _ := w.buf.Write(p)
	if err := w.drainFrames(); err != nil {
		return 0, err
	}
	return n, nil
}

// drainFrames sends each whole message buffered, waiting for the window to
// take it; it fails only when the call's context ends while it waits.
func (w *tunnelStreamWriter) drainFrames() error {
	for w.buf.Len() >= 5 {
		b := w.buf.Bytes()
		flags := b[0]
		length := int(binary.BigEndian.Uint32(b[1:5]))
		if w.buf.Len() < 5+length {
			return nil
		}
		w.buf.Next(5)
		payload := w.buf.Next(length)

		if flags&0x02 != 0 {
			// End-of-stream envelope: JSON object with optional "error" field.
			w.ended = true
			var endEnv struct {
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(payload, &endEnv) == nil && len(endEnv.Error) > 0 && string(endEnv.Error) != "null" {
				if errors.Is(context.Cause(w.ctx), errTunnelQueueOverflow) {
					w.send(tunnelQueueOverflowMsg(w.id))
				} else {
					w.send(connectJSONToTunnelErr(w.id, endEnv.Error, "stream error"))
				}
			} else if errors.Is(context.Cause(w.ctx), errTunnelQueueOverflow) && !w.sentAny {
				w.send(tunnelQueueOverflowMsg(w.id))
			} else {
				w.send(tunnelUpMessage{Type: "rpc_end", ID: w.id})
			}
			return nil
		}
		if w.window != nil {
			if err := w.window.take(w.ctx, int64(length)); err != nil {
				return err
			}
		}
		msg := tunnelUpMessage{
			Type: "rpc_msg",
			ID:   w.id,
			Body: base64.StdEncoding.EncodeToString(payload),
		}
		if !w.sentAny {
			msg.Headers = tunnelHeaders(w.header)
			w.sentAny = true
		}
		w.send(msg)
	}
	return nil
}

func tunnelQueueOverflowMsg(id string) tunnelUpMessage {
	return tunnelUpMessage{
		Type:      "rpc_err",
		ID:        id,
		Code:      string(api.CodeWorkerUnreachable),
		Message:   "request stream receive buffer full: handler stalled",
		Retryable: true,
	}
}

func (w *tunnelStreamWriter) finish() {
	if w.ended {
		return
	}
	if w.status != 0 && w.status != http.StatusOK {
		if errors.Is(context.Cause(w.ctx), errTunnelQueueOverflow) {
			w.send(tunnelQueueOverflowMsg(w.id))
			return
		}
		w.send(connectJSONToTunnelErr(w.id, w.errBytes.Bytes(), http.StatusText(w.status)))
		return
	}
	if err := w.drainFrames(); err != nil {
		// The call ended (its caller gone, or the connection) with
		// messages the window held back: nobody hears more of it.
		return
	}
	if !w.ended {
		if errors.Is(context.Cause(w.ctx), errTunnelQueueOverflow) && !w.sentAny {
			w.send(tunnelQueueOverflowMsg(w.id))
			return
		}
		w.send(tunnelUpMessage{Type: "rpc_end", ID: w.id})
	}
}

// streamWindow holds a server-streaming call's messages back once size
// bytes of them are unacknowledged: the controller relays a stream at the
// pace its caller reads it, and keeps no more of it than that meanwhile
// (a download of gigabytes passes through it).
type streamWindow struct {
	size    int64
	mu      sync.Mutex
	unacked int64
	// wake tells the call's one writer an ack came.
	wake chan struct{}
}

func newStreamWindow(size int64) *streamWindow {
	return &streamWindow{size: size, wake: make(chan struct{}, 1)}
}

// take waits until n more bytes fit in the window (a message larger than
// it goes alone), or ctx ends.
func (w *streamWindow) take(ctx context.Context, n int64) error {
	for {
		w.mu.Lock()
		if w.unacked == 0 || w.unacked+n <= w.size {
			w.unacked += n
			w.mu.Unlock()
			return nil
		}
		w.mu.Unlock()
		select {
		case <-w.wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ack frees n bytes of the window.
func (w *streamWindow) ack(n int64) {
	w.mu.Lock()
	w.unacked = max(0, w.unacked-n)
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func connectJSONToTunnelErr(id string, raw []byte, fallback string) tunnelUpMessage {
	var parsed struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"details"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = fallback
		}
		return tunnelUpMessage{Type: "rpc_err", ID: id, Code: string(api.CodeInternal), Message: msg}
	}
	out := tunnelUpMessage{
		Type:    "rpc_err",
		ID:      id,
		Code:    connectCodeStringToHotbed(parsed.Code),
		Message: parsed.Message,
	}
	for _, d := range parsed.Details {
		if d.Type != "hotbed.v1.ErrorInfo" {
			continue
		}
		b, err := base64.RawStdEncoding.DecodeString(d.Value)
		if err != nil {
			b, err = base64.StdEncoding.DecodeString(d.Value)
		}
		if err != nil {
			continue
		}
		var info pb.ErrorInfo
		if proto.Unmarshal(b, &info) == nil && info.Code != "" {
			out.Code = info.Code
			out.Suggestion = info.Suggestion
			out.Retryable = info.Retryable
			break
		}
	}
	if out.Message == "" {
		out.Message = fallback
	}
	return out
}

func connectCodeStringToHotbed(c string) string {
	switch c {
	case "invalid_argument":
		return string(api.CodeInvalidArgs)
	case "permission_denied", "unauthenticated":
		return string(api.CodeNotAuthorized)
	case "not_found":
		return string(api.CodeNotFound)
	case "already_exists":
		return string(api.CodeConflict)
	case "unavailable", "deadline_exceeded":
		return string(api.CodeWorkerUnreachable)
	case "unimplemented":
		return string(api.CodePlatformNotSupported)
	case "aborted":
		return string(api.CodeCommandStopped)
	default:
		return string(api.CodeInternal)
	}
}

// errUnused keeps errors import documented if refactored.
var _ = errors.Is
