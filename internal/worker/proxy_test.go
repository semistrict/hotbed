package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

func startMockControllerTunnel(t *testing.T, pipes pipeOpener) (send func(tunnelDownMessage), recv func(timeout time.Duration) tunnelUpMessage) {
	t.Helper()
	var (
		connMu sync.Mutex
		srvWS  *websocket.Conn
		ready  = make(chan struct{})
		inbox  = make(chan tunnelUpMessage, 128)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(16 * 1024 * 1024)
		connMu.Lock()
		srvWS = c
		connMu.Unlock()
		close(ready)
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if bytes.Equal(data, []byte("ping")) {
				_ = c.Write(r.Context(), websocket.MessageText, []byte("pong"))
				continue
			}
			var msg tunnelUpMessage
			if json.Unmarshal(data, &msg) == nil {
				inbox <- msg
			}
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/worker"
		_ = serveTunnelOnceWithOptions(ctx, http.NotFoundHandler(), pipes, wsURL, "tok", httpx.Peer{NodeID: "n1", Hostname: "h1"}, srv.Client(), defaultTunnelOptions())
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker tunnel connection")
	}

	send = func(m tunnelDownMessage) {
		t.Helper()
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		connMu.Lock()
		c := srvWS
		connMu.Unlock()
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatalf("write tunnel down %s: %v", m.Type, err)
		}
	}
	recv = func(timeout time.Duration) tunnelUpMessage {
		t.Helper()
		select {
		case m := <-inbox:
			return m
		case <-time.After(timeout):
			t.Fatalf("timed out waiting for tunnelUpMessage")
			return tunnelUpMessage{}
		}
	}
	return send, recv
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
	send, recv := startMockControllerTunnel(t, pipes)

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
	res := recv(5 * time.Second)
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
	redir := recv(5 * time.Second)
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
	hdr := recv(5 * time.Second)
	if hdr.Type != "http_res" || hdr.Status != 200 || hdr.Done {
		t.Fatalf("stream headers = %+v, want 200 streaming", hdr)
	}
	var streamBuf bytes.Buffer
	for {
		m := recv(5 * time.Second)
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
	errMsg := recv(5 * time.Second)
	if errMsg.Type != "http_err" || errMsg.Status != 404 || errMsg.Code != string(api.CodeNotFound) {
		t.Fatalf("unserved port err = %+v, want 404 NOT_FOUND", errMsg)
	}
}

func TestWorkerWSProxyOverTunnel(t *testing.T) {
	t.Parallel()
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
			return
		}
		c.SetReadLimit(4 * 1024 * 1024)
		defer c.CloseNow()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if typ == websocket.MessageText && string(data) == "bye" {
				_ = c.Close(websocket.StatusGoingAway, "server shutting down")
				return
			}
			if err := c.Write(r.Context(), typ, data); err != nil {
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)

	pipes := &mapPipeOpener{
		targets: map[string]string{
			"ws1:3773": strings.TrimPrefix(upstream.URL, "http://"),
		},
	}
	send, recv := startMockControllerTunnel(t, pipes)

	// 1. Upstream 401 rejection propagates as ws_err with status 401 and body.
	send(tunnelDownMessage{
		Type:      "ws_open",
		ID:        "w-unauth",
		Workspace: "ws1",
		Port:      3773,
		Path:      "/auth-fail",
	})
	unauth := recv(5 * time.Second)
	if unauth.Type != "ws_err" || unauth.Status != http.StatusUnauthorized {
		t.Fatalf("ws 401 = %+v, want ws_err 401", unauth)
	}
	body, _ := base64.StdEncoding.DecodeString(unauth.Body)
	if string(body) != "unauthorized daemon token" {
		t.Fatalf("ws 401 body = %q", string(body))
	}

	// 2. Successful WS upgrade with subprotocol, text + binary echo, large chunked message, and close code.
	send(tunnelDownMessage{
		Type:      "ws_open",
		ID:        "w1",
		Workspace: "ws1",
		Port:      3773,
		Path:      "/ws",
		Protocols: []string{"t3.v1"},
	})
	opened := recv(5 * time.Second)
	if opened.Type != "ws_opened" || opened.Protocol != "t3.v1" {
		t.Fatalf("ws_opened = %+v, want protocol t3.v1", opened)
	}

	// Text frame.
	send(tunnelDownMessage{Type: "ws_msg", ID: "w1", Binary: false, Body: "hello-ws"})
	echoText := recv(5 * time.Second)
	if echoText.Type != "ws_msg" || echoText.Binary || echoText.Body != "hello-ws" {
		t.Fatalf("text echo = %+v", echoText)
	}

	// Large binary frame (>384 KiB so worker chunks response with more=true).
	bigBin := bytes.Repeat([]byte{0xab, 0xcd, 0xef, 0x01}, 120_000) // 480 KiB
	mid := len(bigBin) / 2
	send(tunnelDownMessage{Type: "ws_msg", ID: "w1", Binary: true, Body: base64.StdEncoding.EncodeToString(bigBin[:mid]), More: true})
	send(tunnelDownMessage{Type: "ws_msg", ID: "w1", Binary: true, Body: base64.StdEncoding.EncodeToString(bigBin[mid:]), More: false})
	var gotBin bytes.Buffer
	chunks := 0
	for {
		m := recv(5 * time.Second)
		if m.Type != "ws_msg" || !m.Binary {
			t.Fatalf("expected binary ws_msg, got %+v", m)
		}
		b, err := base64.StdEncoding.DecodeString(m.Body)
		if err != nil {
			t.Fatal(err)
		}
		gotBin.Write(b)
		chunks++
		if !m.More {
			break
		}
	}
	if chunks < 2 || !bytes.Equal(gotBin.Bytes(), bigBin) {
		t.Fatalf("large binary echo: chunks=%d len=%d (want %d)", chunks, gotBin.Len(), len(bigBin))
	}

	// Upstream close code + reason forwarded.
	send(tunnelDownMessage{Type: "ws_msg", ID: "w1", Binary: false, Body: "bye"})
	closed := recv(5 * time.Second)
	if closed.Type != "ws_close" || closed.CloseCode != int(websocket.StatusGoingAway) || closed.CloseReason != "server shutting down" {
		t.Fatalf("ws_close = %+v, want 1001 'server shutting down'", closed)
	}
}
