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
	"net/textproto"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/semistrict/hotbed/internal/api"
)

const (
	// httpProxyChunkBytes caps raw bytes per http_res_body frame (~341 KiB base64,
	// well under Cloudflare DO's 1 MiB WebSocket frame limit).
	httpProxyChunkBytes = 256 * 1024
	// wsProxyBinaryChunkBytes caps raw binary bytes per ws_msg frame (~512 KiB base64).
	wsProxyBinaryChunkBytes = 384 * 1024
	// wsProxyTextChunkBytes caps UTF-8 bytes per ws_msg text frame.
	wsProxyTextChunkBytes = 512 * 1024
	// maxWSErrBodyBytes caps the upstream HTTP error body forwarded on rejected WS upgrades.
	maxWSErrBodyBytes = 64 * 1024
)

// tunnelHeaderPairs converts an http.Header into wire [name, value] pairs,
// omitting hop-by-hop headers that should not cross the proxy boundary.
func tunnelHeaderPairs(h http.Header, strip map[string]bool) [][2]string {
	if len(h) == 0 {
		return nil
	}
	var out [][2]string
	for k, vals := range h {
		ck := textproto.CanonicalMIMEHeaderKey(k)
		if strip[ck] {
			continue
		}
		for _, v := range vals {
			out = append(out, [2]string{k, v})
		}
	}
	return out
}

var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

var wsHandshakeStripHeaders = map[string]bool{
	"Connection":               true,
	"Keep-Alive":               true,
	"Proxy-Authenticate":       true,
	"Proxy-Authorization":      true,
	"Te":                       true,
	"Trailer":                  true,
	"Transfer-Encoding":        true,
	"Upgrade":                  true,
	"Sec-Websocket-Key":        true,
	"Sec-Websocket-Version":    true,
	"Sec-Websocket-Extensions": true,
	"Sec-Websocket-Protocol":   true,
	"Sec-Websocket-Accept":     true,
}

func proxyHostFromHeaders(headers [][2]string, port int) string {
	for _, kv := range headers {
		if strings.EqualFold(kv[0], "Host") {
			h := strings.TrimSpace(kv[1])
			if h != "" && !strings.ContainsAny(h, "/\\@ \t\r\n") {
				return h
			}
		}
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func proxyPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}

// queueReader adapts a tunnelQueue of raw byte chunks into an io.ReadCloser.
type queueReader struct {
	ctx context.Context
	q   *tunnelQueue
	buf []byte
}

func (r *queueReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		chunk, ok, err := r.q.pop(r.ctx)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, io.EOF
		}
		r.buf = chunk
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *queueReader) Close() error {
	r.q.abort(context.Canceled)
	return nil
}

// serveHTTPProxy forwards one HTTP request from the controller tunnel to a
// workspace's declared port via pipes.OpenPipe("port", workspace, port).
func serveHTTPProxy(
	ctx context.Context,
	pipes pipeOpener,
	req tunnelDownMessage,
	bodyQ *tunnelQueue,
	win *streamWindow,
	send func(tunnelUpMessage),
) {
	if pipes == nil {
		send(tunnelUpMessage{
			Type:    "http_err",
			ID:      req.ID,
			Status:  http.StatusServiceUnavailable,
			Code:    string(api.CodePlatformNotSupported),
			Message: "this worker does not support port proxying",
		})
		return
	}

	var dialErr error
	var dialErrMu sync.Mutex
	transport := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := openProxyPort(dctx, pipes, req)
			if err != nil {
				dialErrMu.Lock()
				dialErr = err
				dialErrMu.Unlock()
				return nil, err
			}
			return conn, nil
		},
		DisableCompression: true,
		DisableKeepAlives:  true,
		ForceAttemptHTTP2:  false,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	host := proxyHostFromHeaders(req.Headers, req.Port)
	targetURL := "http://" + host + proxyPath(req.Path)

	var bodyReader io.Reader
	if bodyQ != nil {
		qr := &queueReader{ctx: ctx, q: bodyQ}
		defer qr.Close()
		bodyReader = qr
	} else if req.Body != "" {
		b, err := base64.StdEncoding.DecodeString(req.Body)
		if err != nil {
			send(tunnelUpMessage{
				Type:    "http_err",
				ID:      req.ID,
				Status:  http.StatusBadRequest,
				Code:    string(api.CodeInvalidArgs),
				Message: "invalid base64 request body",
			})
			return
		}
		bodyReader = bytes.NewReader(b)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		send(tunnelUpMessage{
			Type:    "http_err",
			ID:      req.ID,
			Status:  http.StatusBadRequest,
			Code:    string(api.CodeInvalidArgs),
			Message: fmt.Sprintf("build proxy request: %v", err),
		})
		return
	}
	httpReq.Host = host
	for _, kv := range req.Headers {
		ck := textproto.CanonicalMIMEHeaderKey(kv[0])
		if hopByHopHeaders[ck] || ck == "Host" {
			continue
		}
		httpReq.Header.Add(kv[0], kv[1])
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil && !errors.Is(context.Cause(ctx), errTunnelQueueOverflow) {
			return
		}
		status := http.StatusBadGateway
		code := string(api.CodeWorkerUnreachable)
		msg := err.Error()
		dialErrMu.Lock()
		derr := dialErr
		dialErrMu.Unlock()
		if derr != nil {
			if ae, ok := errors.AsType[*api.Error](derr); ok {
				code = string(ae.Code)
				msg = ae.Message
				switch ae.Code {
				case api.CodeNotFound:
					status = http.StatusNotFound
				case api.CodeInvalidArgs:
					status = http.StatusBadRequest
				case api.CodePlatformNotSupported:
					status = http.StatusNotImplemented
				}
			}
		} else if errors.Is(context.Cause(ctx), errTunnelQueueOverflow) {
			status = http.StatusRequestEntityTooLarge
			code = string(api.CodeInvalidArgs)
			msg = "proxy request body buffer full"
		}
		send(tunnelUpMessage{
			Type:    "http_err",
			ID:      req.ID,
			Status:  status,
			Code:    code,
			Message: msg,
		})
		return
	}
	defer resp.Body.Close()

	respHeaders := tunnelHeaderPairs(resp.Header, hopByHopHeaders)

	// Fast path: empty body or small known-length response in one frame.
	if resp.ContentLength == 0 || method == http.MethodHead || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		send(tunnelUpMessage{
			Type:        "http_res",
			ID:          req.ID,
			Status:      resp.StatusCode,
			HeaderPairs: respHeaders,
			Done:        true,
		})
		return
	}
	if resp.ContentLength > 0 && resp.ContentLength <= httpProxyChunkBytes {
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, httpProxyChunkBytes+1))
		if rerr != nil {
			send(tunnelUpMessage{
				Type:    "http_err",
				ID:      req.ID,
				Status:  http.StatusBadGateway,
				Code:    string(api.CodeWorkerUnreachable),
				Message: fmt.Sprintf("read upstream response: %v", rerr),
			})
			return
		}
		if len(data) <= httpProxyChunkBytes {
			send(tunnelUpMessage{
				Type:        "http_res",
				ID:          req.ID,
				Status:      resp.StatusCode,
				HeaderPairs: respHeaders,
				Body:        base64.StdEncoding.EncodeToString(data),
				Done:        true,
			})
			return
		}
		// Upstream sent more than ContentLength: fall through to streaming with data as first chunk.
		send(tunnelUpMessage{
			Type:        "http_res",
			ID:          req.ID,
			Status:      resp.StatusCode,
			HeaderPairs: respHeaders,
			Done:        false,
		})
		for off := 0; off < len(data); off += httpProxyChunkBytes {
			chunk := data[off:min(off+httpProxyChunkBytes, len(data))]
			if win != nil {
				if err := win.take(ctx, int64(len(chunk))); err != nil {
					return
				}
			}
			send(tunnelUpMessage{
				Type: "http_res_body",
				ID:   req.ID,
				Body: base64.StdEncoding.EncodeToString(chunk),
			})
		}
	} else {
		// Streaming path (chunked, SSE, or >256 KiB): send headers immediately with zero buffering.
		send(tunnelUpMessage{
			Type:        "http_res",
			ID:          req.ID,
			Status:      resp.StatusCode,
			HeaderPairs: respHeaders,
			Done:        false,
		})
	}

	buf := make([]byte, httpProxyChunkBytes)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if win != nil {
				if err := win.take(ctx, int64(n)); err != nil {
					return
				}
			}
			send(tunnelUpMessage{
				Type: "http_res_body",
				ID:   req.ID,
				Body: base64.StdEncoding.EncodeToString(buf[:n]),
			})
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				send(tunnelUpMessage{Type: "http_res_end", ID: req.ID})
				return
			}
			if ctx.Err() == nil {
				send(tunnelUpMessage{
					Type:    "http_err",
					ID:      req.ID,
					Status:  http.StatusBadGateway,
					Code:    string(api.CodeWorkerUnreachable),
					Message: fmt.Sprintf("read upstream response: %v", rerr),
				})
			}
			return
		}
	}
}

// wsInboundFrame is one JSON-encoded controller->worker ws_msg or ws_close
// queued on a per-WebSocket tunnelQueue.
type wsInboundFrame struct {
	Close       bool   `json:"c,omitempty"`
	Binary      bool   `json:"b,omitempty"`
	Body        string `json:"d,omitempty"`
	More        bool   `json:"m,omitempty"`
	CloseCode   int    `json:"code,omitempty"`
	CloseReason string `json:"reason,omitempty"`
}

func encodeWSInboundFrame(f wsInboundFrame) []byte {
	b, _ := json.Marshal(f)
	return b
}

// serveWSProxy opens an upstream WebSocket to a workspace's declared port via
// pipes.OpenPipe("port", workspace, port) and bridges messages bidirectionally
// over the controller tunnel.
func serveWSProxy(
	ctx context.Context,
	pipes pipeOpener,
	req tunnelDownMessage,
	in *tunnelQueue,
	send func(tunnelUpMessage),
) {
	if pipes == nil {
		send(tunnelUpMessage{
			Type:    "ws_err",
			ID:      req.ID,
			Status:  http.StatusServiceUnavailable,
			Message: "this worker does not support port proxying",
		})
		return
	}

	var dialErr error
	var dialErrMu sync.Mutex
	transport := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := openProxyPort(dctx, pipes, req)
			if err != nil {
				dialErrMu.Lock()
				dialErr = err
				dialErrMu.Unlock()
				return nil, err
			}
			return conn, nil
		},
		DisableCompression: true,
		DisableKeepAlives:  true,
		ForceAttemptHTTP2:  false,
	}
	defer transport.CloseIdleConnections()

	host := proxyHostFromHeaders(req.Headers, req.Port)
	targetURL := "ws://" + host + proxyPath(req.Path)

	hdr := http.Header{}
	for _, kv := range req.Headers {
		ck := textproto.CanonicalMIMEHeaderKey(kv[0])
		if wsHandshakeStripHeaders[ck] || ck == "Host" {
			continue
		}
		hdr.Add(kv[0], kv[1])
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 15*time.Second)
	conn, resp, err := websocket.Dial(dialCtx, targetURL, &websocket.DialOptions{
		HTTPClient:   &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		HTTPHeader:   hdr,
		Subprotocols: req.Protocols,
	})
	dialCancel()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if resp != nil {
			var body []byte
			if resp.Body != nil {
				body, _ = io.ReadAll(io.LimitReader(resp.Body, maxWSErrBodyBytes))
				_ = resp.Body.Close()
			}
			send(tunnelUpMessage{
				Type:        "ws_err",
				ID:          req.ID,
				Status:      resp.StatusCode,
				HeaderPairs: tunnelHeaderPairs(resp.Header, wsHandshakeStripHeaders),
				Body:        base64.StdEncoding.EncodeToString(body),
				Message:     err.Error(),
			})
			return
		}
		status := http.StatusBadGateway
		msg := err.Error()
		dialErrMu.Lock()
		derr := dialErr
		dialErrMu.Unlock()
		if derr != nil {
			if ae, ok := errors.AsType[*api.Error](derr); ok {
				msg = ae.Message
				switch ae.Code {
				case api.CodeNotFound:
					status = http.StatusNotFound
				case api.CodeInvalidArgs:
					status = http.StatusBadRequest
				case api.CodePlatformNotSupported:
					status = http.StatusNotImplemented
				}
			}
		}
		send(tunnelUpMessage{
			Type:    "ws_err",
			ID:      req.ID,
			Status:  status,
			Message: msg,
		})
		return
	}
	conn.SetReadLimit(16 * 1024 * 1024)
	defer conn.CloseNow()

	var respHdrs [][2]string
	if resp != nil {
		respHdrs = tunnelHeaderPairs(resp.Header, wsHandshakeStripHeaders)
	}
	send(tunnelUpMessage{
		Type:        "ws_opened",
		ID:          req.ID,
		Protocol:    conn.Subprotocol(),
		HeaderPairs: respHdrs,
	})

	wsCtx, wsCancel := context.WithCancel(ctx)
	defer wsCancel()

	var closeOnce sync.Once
	sendClose := func(code int, reason string) {
		closeOnce.Do(func() {
			if code < 1000 || code == 1005 || code == 1006 || code == 1015 || code > 4999 {
				code = 1000
			}
			send(tunnelUpMessage{
				Type:        "ws_close",
				ID:          req.ID,
				CloseCode:   code,
				CloseReason: reason,
			})
		})
	}

	// Writer goroutine: controller -> upstream WS.
	doneWrite := make(chan struct{})
	go func() {
		defer close(doneWrite)
		var accum bytes.Buffer
		accumBinary := false
		accumulating := false
		for {
			raw, ok, qerr := in.pop(wsCtx)
			if qerr != nil {
				if errors.Is(context.Cause(ctx), errTunnelQueueOverflow) {
					_ = conn.Close(websocket.StatusPolicyViolation, "buffer overflow")
					sendClose(int(websocket.StatusPolicyViolation), "buffer overflow")
				}
				return
			}
			if !ok {
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return
			}
			var f wsInboundFrame
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			if f.Close {
				code := websocket.StatusCode(f.CloseCode)
				if code < 1000 || code == 1005 || code == 1006 || code == 1015 || code > 4999 {
					code = websocket.StatusNormalClosure
				}
				_ = conn.Close(code, f.CloseReason)
				return
			}
			var chunk []byte
			if f.Binary {
				var derr error
				chunk, derr = base64.StdEncoding.DecodeString(f.Body)
				if derr != nil {
					_ = conn.Close(websocket.StatusProtocolError, "invalid base64 frame")
					wsCancel()
					return
				}
			} else {
				chunk = []byte(f.Body)
			}
			if f.More {
				if !accumulating {
					accum.Reset()
					accumBinary = f.Binary
					accumulating = true
				}
				accum.Write(chunk)
				continue
			}
			payload := chunk
			isBinary := f.Binary
			if accumulating {
				accum.Write(chunk)
				payload = accum.Bytes()
				isBinary = accumBinary
				accumulating = false
			}
			msgType := websocket.MessageText
			if isBinary {
				msgType = websocket.MessageBinary
			}
			wctx, wcancel := context.WithTimeout(wsCtx, 30*time.Second)
			werr := conn.Write(wctx, msgType, payload)
			wcancel()
			if accumulating == false && accum.Len() > 0 {
				accum.Reset()
			}
			if werr != nil {
				wsCancel()
				return
			}
		}
	}()

	// Reader loop: upstream WS -> controller.
	for {
		msgType, data, rerr := conn.Read(wsCtx)
		if rerr != nil {
			wsCancel()
			<-doneWrite
			if ce, ok := errors.AsType[websocket.CloseError](rerr); ok {
				sendClose(int(ce.Code), ce.Reason)
			} else if ctx.Err() == nil {
				sendClose(int(websocket.StatusInternalError), rerr.Error())
			}
			return
		}
		if msgType == websocket.MessageBinary {
			if len(data) == 0 {
				send(tunnelUpMessage{Type: "ws_msg", ID: req.ID, Binary: true, Body: ""})
				continue
			}
			for off := 0; off < len(data); off += wsProxyBinaryChunkBytes {
				end := min(off+wsProxyBinaryChunkBytes, len(data))
				send(tunnelUpMessage{
					Type:   "ws_msg",
					ID:     req.ID,
					Binary: true,
					Body:   base64.StdEncoding.EncodeToString(data[off:end]),
					More:   end < len(data),
				})
			}
		} else {
			if len(data) == 0 {
				send(tunnelUpMessage{Type: "ws_msg", ID: req.ID, Binary: false, Body: ""})
				continue
			}
			for off := 0; off < len(data); {
				end := min(off+wsProxyTextChunkBytes, len(data))
				// Never split a multi-byte UTF-8 rune across chunks.
				if end < len(data) {
					for end > off && !utf8.RuneStart(data[end]) {
						end--
					}
					if end == off {
						// Fallback if data wasn't valid UTF-8.
						end = min(off+wsProxyTextChunkBytes, len(data))
					}
				}
				send(tunnelUpMessage{
					Type:   "ws_msg",
					ID:     req.ID,
					Binary: false,
					Body:   string(data[off:end]),
					More:   end < len(data),
				})
				off = end
			}
		}
	}
}
