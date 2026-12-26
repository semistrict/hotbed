package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/httpx"
)

type mapPipeOpener struct {
	mu      sync.Mutex
	targets map[string]string // "ws:port" -> addr
}

func (m *mapPipeOpener) OpenPipe(ctx context.Context, kind, workspace string, port int) (net.Conn, error) {
	if kind != "port" {
		return nil, api.Errorf(api.CodeInvalidArgs, "unsupported kind %q", kind)
	}
	m.mu.Lock()
	addr, ok := m.targets[fmt.Sprintf("%s:%d", workspace, port)]
	m.mu.Unlock()
	if !ok {
		return nil, api.Errorf(api.CodeNotFound, "no command in workspace %s serves on port %d", workspace, port)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

type mockControllerTunnel struct {
	t           *testing.T
	ctx         context.Context
	inbox       chan tunnelUpMessage
	done        chan struct{}
	srvReadDone chan struct{}

	mu            sync.Mutex
	srvWS         *websocket.Conn
	sent          int
	lastSentType  string
	lastSentID    string
	lastSentBytes int
	received      int
	lastRecvType  string
	lastRecvID    string
	lastRecvBytes int
	pings         int
	unmarshalErrs int
	srvReadErr    error
	tunnelErr     error
	diag          func() string
}

func (m *mockControllerTunnel) setDiag(fn func() string) {
	m.mu.Lock()
	m.diag = fn
	m.mu.Unlock()
}

func (m *mockControllerTunnel) status() string {
	m.mu.Lock()
	sent, lastSentType, lastSentID, lastSentBytes := m.sent, m.lastSentType, m.lastSentID, m.lastSentBytes
	received, lastRecvType, lastRecvID, lastRecvBytes := m.received, m.lastRecvType, m.lastRecvID, m.lastRecvBytes
	pings, unmarshalErrs := m.pings, m.unmarshalErrs
	srvReadErr, tunnelErr := m.srvReadErr, m.tunnelErr
	diag := m.diag
	m.mu.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "downSent=%d(last=%s/%s %dB) upRecv=%d(last=%s/%s %dB) inbox=%d pings=%d unmarshalErrs=%d srvReadErr=%v tunnelErr=%v",
		sent, lastSentType, lastSentID, lastSentBytes,
		received, lastRecvType, lastRecvID, lastRecvBytes,
		len(m.inbox), pings, unmarshalErrs, srvReadErr, tunnelErr,
	)
	if diag != nil {
		if extra := diag(); extra != "" {
			b.WriteString(" ")
			b.WriteString(extra)
		}
	}
	return b.String()
}

func (m *mockControllerTunnel) send(msg tunnelDownMessage) {
	m.t.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		m.t.Fatal(err)
	}
	m.mu.Lock()
	c := m.srvWS
	m.sent++
	m.lastSentType = msg.Type
	m.lastSentID = msg.ID
	m.lastSentBytes = len(b)
	m.mu.Unlock()
	if err := c.Write(m.ctx, websocket.MessageText, b); err != nil {
		m.t.Fatalf("write tunnel down %s: %v (%s)", msg.Type, err, m.status())
	}
}

func (m *mockControllerTunnel) recv(timeout time.Duration) tunnelUpMessage {
	m.t.Helper()
	select {
	case msg := <-m.inbox:
		return msg
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case msg := <-m.inbox:
		return msg
	case <-m.done:
		select {
		case msg := <-m.inbox:
			return msg
		default:
		}
		m.t.Fatalf("worker tunnel exited before tunnelUpMessage arrived: %s", m.status())
		return tunnelUpMessage{}
	case <-m.srvReadDone:
		select {
		case msg := <-m.inbox:
			return msg
		default:
		}
		m.t.Fatalf("mock controller read loop exited before tunnelUpMessage arrived: %s", m.status())
		return tunnelUpMessage{}
	case <-timer.C:
		m.t.Fatalf("timed out after %s waiting for tunnelUpMessage: %s", timeout, m.status())
		return tunnelUpMessage{}
	}
}

func startMockControllerTunnel(t *testing.T, pipes pipeOpener) *mockControllerTunnel {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	m := &mockControllerTunnel{
		t:           t,
		ctx:         ctx,
		inbox:       make(chan tunnelUpMessage, 128),
		done:        make(chan struct{}),
		srvReadDone: make(chan struct{}),
	}
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			m.mu.Lock()
			m.srvReadErr = fmt.Errorf("accept: %w", err)
			m.mu.Unlock()
			close(m.srvReadDone)
			return
		}
		defer close(m.srvReadDone)
		c.SetReadLimit(16 * 1024 * 1024)
		m.mu.Lock()
		m.srvWS = c
		m.mu.Unlock()
		close(ready)
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				m.mu.Lock()
				m.srvReadErr = err
				m.mu.Unlock()
				return
			}
			if bytes.Equal(data, []byte("ping")) {
				m.mu.Lock()
				m.pings++
				m.mu.Unlock()
				_ = c.Write(r.Context(), websocket.MessageText, []byte("pong"))
				continue
			}
			var msg tunnelUpMessage
			if err := json.Unmarshal(data, &msg); err != nil {
				m.mu.Lock()
				m.unmarshalErrs++
				m.mu.Unlock()
				continue
			}
			m.mu.Lock()
			m.received++
			m.lastRecvType = msg.Type
			m.lastRecvID = msg.ID
			m.lastRecvBytes = len(data)
			m.mu.Unlock()
			m.inbox <- msg
		}
	}))
	t.Cleanup(srv.Close)

	go func() {
		defer close(m.done)
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"
		err := serveTunnelOnceWithOptions(ctx, http.NotFoundHandler(), pipes, wsURL, "tok", httpx.Peer{NodeID: "n1", Hostname: "h1"}, srv.Client(), defaultTunnelOptions())
		m.mu.Lock()
		m.tunnelErr = err
		m.mu.Unlock()
	}()
	t.Cleanup(func() {
		cancel()
		<-m.done
	})

	readyTimer := time.NewTimer(15 * time.Second)
	defer readyTimer.Stop()
	select {
	case <-ready:
	case <-m.done:
		t.Fatalf("worker tunnel exited before connecting: %s", m.status())
	case <-readyTimer.C:
		t.Fatalf("timed out waiting for worker tunnel connection: %s", m.status())
	}

	return m
}

func TestWorkerHTTPProxyOverTunnel(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			body, _ := io.ReadAll(r.Body)
			w.Header().Add("Set-Cookie", "a=1")
			w.Header().Add("Set-Cookie", "b=2")
			w.Header().Set("X-Got-Auth", r.Header.Get("Authorization"))
			w.Header().Set("X-Got-Query", r.URL.RawQuery)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(body)
		case "/redirect":
			w.Header().Set("Location", "https://example.test/next")
			w.WriteHeader(http.StatusFound)
		case "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			for i := range 3 {
				fmt.Fprintf(w, "data: chunk-%d\n\n", i)
				flusher.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	pipes := &mapPipeOpener{
		targets: map[string]string{
			"ws1:3773": strings.TrimPrefix(upstream.URL, "http://"),
		},
	}
	tunnel := startMockControllerTunnel(t, pipes)
	send, recv := tunnel.send, tunnel.recv

	// 1. POST with inline body, custom Authorization, query string, and multi-value Set-Cookie.
	payload := []byte("hello-proxy-\x00\xff")
	send(tunnelDownMessage{
		Type:      "http_req",
		ID:        "h1",
		Workspace: "ws1",
		Port:      3773,
		Method:    http.MethodPost,
		Path:      "/echo?foo=bar",
		Headers:   [][2]string{{"Authorization", "Bearer t3-secret"}},
		Body:      base64.StdEncoding.EncodeToString(payload),
		Window:    1 << 20,
	})
	res := recv(10 * time.Second)
	if res.Type != "http_res" || res.ID != "h1" || res.Status != 200 || !res.Done {
		t.Fatalf("unexpected http_res: %+v", res)
	}
	gotBody, err := base64.StdEncoding.DecodeString(res.Body)
	if err != nil || !bytes.Equal(gotBody, payload) {
		t.Fatalf("echo body = %x, %v; want %x", gotBody, err, payload)
	}
	var cookies []string
	var gotAuth, gotQuery string
	for _, kv := range res.HeaderPairs {
		switch strings.ToLower(kv[0]) {
		case "set-cookie":
			cookies = append(cookies, kv[1])
		case "x-got-auth":
			gotAuth = kv[1]
		case "x-got-query":
			gotQuery = kv[1]
		}
	}
	if gotAuth != "Bearer t3-secret" || gotQuery != "foo=bar" || len(cookies) != 2 {
		t.Fatalf("headers mismatch: auth=%q query=%q cookies=%v", gotAuth, gotQuery, cookies)
	}

	// 2. 302 redirect is returned verbatim, never followed inside worker.
	send(tunnelDownMessage{
		Type:      "http_req",
		ID:        "h2",
		Workspace: "ws1",
		Port:      3773,
		Method:    http.MethodGet,
		Path:      "/redirect",
		Window:    1 << 20,
	})
	redir := recv(10 * time.Second)
	if redir.Type != "http_res" || redir.Status != http.StatusFound || !redir.Done {
		t.Fatalf("redirect res = %+v, want 302 done", redir)
	}

	// 3. Chunked/SSE streaming response with small window + http_ack.
	send(tunnelDownMessage{
		Type:      "http_req",
		ID:        "h3",
		Workspace: "ws1",
		Port:      3773,
		Method:    http.MethodGet,
		Path:      "/stream",
		Window:    16,
	})
	hdr := recv(10 * time.Second)
	if hdr.Type != "http_res" || hdr.Status != 200 || hdr.Done {
		t.Fatalf("stream headers = %+v, want 200 streaming", hdr)
	}
	var streamBuf bytes.Buffer
	for {
		m := recv(10 * time.Second)
		if m.Type == "http_res_end" {
			break
		}
		if m.Type != "http_res_body" {
			t.Fatalf("unexpected stream frame: %+v", m)
		}
		chunk, err := base64.StdEncoding.DecodeString(m.Body)
		if err != nil {
			t.Fatal(err)
		}
		streamBuf.Write(chunk)
		send(tunnelDownMessage{Type: "http_ack", ID: "h3", Bytes: int64(len(chunk))})
	}
	if !strings.Contains(streamBuf.String(), "data: chunk-0") || !strings.Contains(streamBuf.String(), "data: chunk-2") {
		t.Fatalf("stream output = %q", streamBuf.String())
	}

	// 4. Unserved port returns http_err with 404 NOT_FOUND.
	send(tunnelDownMessage{
		Type:      "http_req",
		ID:        "h4",
		Workspace: "ws1",
		Port:      9999,
		Method:    http.MethodGet,
		Path:      "/",
	})
	errMsg := recv(10 * time.Second)
	if errMsg.Type != "http_err" || errMsg.Status != 404 || errMsg.Code != string(api.CodeNotFound) {
		t.Fatalf("unserved port err = %+v, want 404 NOT_FOUND", errMsg)
	}
}

func TestWorkerWSProxyOverTunnel(t *testing.T) {
	t.Parallel()
	var (
		upMu         sync.Mutex
		upAccepts    int
		upReads      int
		upReadBytes  int
		upWrites     int
		upWriteBytes int
		upLastErr    error
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth-fail" {
			w.Header().Set("X-Why", "bad-token")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized daemon token"))
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{"t3.v1"},
		})
		if err != nil {
			upMu.Lock()
			upLastErr = fmt.Errorf("accept: %w", err)
			upMu.Unlock()
			return
		}
		upMu.Lock()
		upAccepts++
		upMu.Unlock()
		c.SetReadLimit(4 * 1024 * 1024)
		defer c.CloseNow()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				upMu.Lock()
				upLastErr = fmt.Errorf("read: %w", err)
				upMu.Unlock()
				return
			}
			upMu.Lock()
			upReads++
			upReadBytes += len(data)
			upMu.Unlock()
			if typ == websocket.MessageText && string(data) == "bye" {
				_ = c.Close(websocket.StatusGoingAway, "server shutting down")
				return
			}
			if err := c.Write(r.Context(), typ, data); err != nil {
				upMu.Lock()
				upLastErr = fmt.Errorf("write: %w", err)
				upMu.Unlock()
				return
			}
			upMu.Lock()
			upWrites++
			upWriteBytes += len(data)
			upMu.Unlock()
		}
	}))
	t.Cleanup(upstream.Close)

	pipes := &mapPipeOpener{
		targets: map[string]string{
			"ws1:3773": strings.TrimPrefix(upstream.URL, "http://"),
		},
	}
	tunnel := startMockControllerTunnel(t, pipes)
	var (
		clientMu       sync.Mutex
		clientStage    = "init"
		clientBinChunk int
		clientBinBytes int
	)
	setStage := func(stage string) {
		clientMu.Lock()
		clientStage = stage
		clientMu.Unlock()
	}
	tunnel.setDiag(func() string {
		upMu.Lock()
		accepts, reads, readBytes, writes, writeBytes, lastErr := upAccepts, upReads, upReadBytes, upWrites, upWriteBytes, upLastErr
		upMu.Unlock()
		clientMu.Lock()
		stage, binChunks, binBytes := clientStage, clientBinChunk, clientBinBytes
		clientMu.Unlock()
		return fmt.Sprintf("stage=%s clientBin=%dchunks/%dB upstream(accepts=%d reads=%d/%dB writes=%d/%dB err=%v)",
			stage, binChunks, binBytes, accepts, reads, readBytes, writes, writeBytes, lastErr)
	})
	send, recv := tunnel.send, tunnel.recv

	// 1. Upstream 401 rejection propagates as ws_err with status 401 and body.
	setStage("unauth")
	send(tunnelDownMessage{
		Type:      "ws_open",
		ID:        "w-unauth",
		Workspace: "ws1",
		Port:      3773,
		Path:      "/auth-fail",
	})
	unauth := recv(10 * time.Second)
	if unauth.Type != "ws_err" || unauth.Status != http.StatusUnauthorized {
		t.Fatalf("ws 401 = %+v, want ws_err 401", unauth)
	}
	body, _ := base64.StdEncoding.DecodeString(unauth.Body)
	if string(body) != "unauthorized daemon token" {
		t.Fatalf("ws 401 body = %q", string(body))
	}

	// 2. Successful WS upgrade with subprotocol, text + binary echo, large chunked message, and close code.
	setStage("open")
	send(tunnelDownMessage{
		Type:      "ws_open",
		ID:        "w1",
		Workspace: "ws1",
		Port:      3773,
		Path:      "/ws",
		Protocols: []string{"t3.v1"},
	})
	opened := recv(10 * time.Second)
	if opened.Type != "ws_opened" || opened.Protocol != "t3.v1" {
		t.Fatalf("ws_opened = %+v, want protocol t3.v1", opened)
	}

	// Text frame.
	setStage("text-echo")
	send(tunnelDownMessage{Type: "ws_msg", ID: "w1", Binary: false, Body: "hello-ws"})
	echoText := recv(10 * time.Second)
	if echoText.Type != "ws_msg" || echoText.Binary || echoText.Body != "hello-ws" {
		t.Fatalf("text echo = %+v", echoText)
	}

	// Large binary frame (>384 KiB so worker chunks response with more=true).
	setStage("binary-echo")
	bigBin := bytes.Repeat([]byte{0xab, 0xcd, 0xef, 0x01}, 120_000) // 480 KiB
	mid := len(bigBin) / 2
	send(tunnelDownMessage{Type: "ws_msg", ID: "w1", Binary: true, Body: base64.StdEncoding.EncodeToString(bigBin[:mid]), More: true})
	send(tunnelDownMessage{Type: "ws_msg", ID: "w1", Binary: true, Body: base64.StdEncoding.EncodeToString(bigBin[mid:]), More: false})
	var gotBin bytes.Buffer
	chunks := 0
	for {
		// Under -race on a memory-constrained node, echoing and base64-chunking
		// 480 KiB across two WebSockets can take several seconds; recv still
		// fails immediately if either tunnel side exits and reports exact stage
		// progress on timeout (#20070).
		m := recv(15 * time.Second)
		if m.Type != "ws_msg" || !m.Binary {
			t.Fatalf("expected binary ws_msg, got %+v (%s)", m, tunnel.status())
		}
		b, err := base64.StdEncoding.DecodeString(m.Body)
		if err != nil {
			t.Fatal(err)
		}
		gotBin.Write(b)
		chunks++
		clientMu.Lock()
		clientBinChunk = chunks
		clientBinBytes = gotBin.Len()
		clientMu.Unlock()
		if !m.More {
			break
		}
	}
	if chunks < 2 || !bytes.Equal(gotBin.Bytes(), bigBin) {
		t.Fatalf("large binary echo: chunks=%d len=%d (want %d)", chunks, gotBin.Len(), len(bigBin))
	}

	// Upstream close code + reason forwarded.
	setStage("close")
	send(tunnelDownMessage{Type: "ws_msg", ID: "w1", Binary: false, Body: "bye"})
	closed := recv(10 * time.Second)
	if closed.Type != "ws_close" || closed.CloseCode != int(websocket.StatusGoingAway) || closed.CloseReason != "server shutting down" {
		t.Fatalf("ws_close = %+v, want 1001 'server shutting down'", closed)
	}
}

func TestTunnelQueueNoLostWakeup(t *testing.T) {
	t.Parallel()
	const count = 2000
	q := newTunnelQueue(defaultPipeQueueBytes)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range count {
			ok, overflow := q.push([]byte(strconv.Itoa(i)))
			if !ok || overflow {
				t.Errorf("push %d: ok=%v overflow=%v", i, ok, overflow)
				return
			}
			// Frequently yield so the consumer hits empty->sleep->wake transitions.
			if i%3 == 0 {
				runtime.Gosched()
			}
		}
		q.closeEOF()
	}()

	for i := range count {
		b, ok, err := q.pop(ctx)
		if err != nil || !ok {
			t.Fatalf("pop %d: ok=%v err=%v", i, ok, err)
		}
		want := strconv.Itoa(i)
		if string(b) != want {
			t.Fatalf("pop %d = %q, want %q", i, string(b), want)
		}
	}
	if b, ok, err := q.pop(ctx); err != nil || ok || b != nil {
		t.Fatalf("post-EOF pop = (%q, %v, %v), want (nil, false, nil)", b, ok, err)
	}
	wg.Wait()

	// Verify abort wakes a blocked consumer with the abort error.
	q2 := newTunnelQueue(defaultPipeQueueBytes)
	wantErr := errors.New("boom")
	abortCh := make(chan error, 1)
	go func() {
		_, _, err := q2.pop(ctx)
		abortCh <- err
	}()
	runtime.Gosched()
	q2.abort(wantErr)
	select {
	case err := <-abortCh:
		if !errors.Is(err, wantErr) {
			t.Fatalf("abort pop err = %v, want %v", err, wantErr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for abort to wake blocked pop")
	}
}
