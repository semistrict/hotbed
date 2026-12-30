package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

func TestBaseURLAndIsRemoteURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		remote  bool
		wantErr bool
	}{
		{in: "ubu1", want: "http://ubu1:7120", remote: false},
		{in: "ubu1:9000", want: "http://ubu1:9000", remote: false},
		{in: "https://hotbed.example.workers.dev/", want: "https://hotbed.example.workers.dev", remote: true},
		{in: "http://127.0.0.1:8787", want: "http://127.0.0.1:8787", remote: true},
		{in: "https://", wantErr: true, remote: true},
		{in: "", wantErr: true},
	}
	for _, tc := range cases {
		if got := IsRemoteURL(tc.in); got != tc.remote {
			t.Errorf("IsRemoteURL(%q) = %v, want %v", tc.in, got, tc.remote)
		}
		got, err := ControllerBaseURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ControllerBaseURL(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ControllerBaseURL(%q) error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ControllerBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAuthInterceptorAndRoundTripper(t *testing.T) {
	var gotAuth, gotNode, gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotNode = r.Header.Get("X-Hotbed-Node-Id")
		gotHost = r.Header.Get("X-Hotbed-Host")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Test AuthInterceptor on Connect RPC
	conn, err := Dial(srv.URL, DefaultPort, srv.Client(), AuthInterceptor("tok-1", "node-1", "ubu1"))
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	cl := hotbedv1connect.NewClusterServiceClient(conn)
	_, _ = cl.ListNodes(context.Background(), &pb.ListNodesRequest{})
	if gotAuth != "Bearer tok-1" || gotNode != "node-1" || gotHost != "ubu1" {
		t.Fatalf("AuthInterceptor headers = (%q, %q, %q)", gotAuth, gotNode, gotHost)
	}

	// Test AuthRoundTripper on plain HTTP GET
	gotAuth, gotNode, gotHost = "", "", ""
	hc := &http.Client{Transport: AuthRoundTripper(srv.Client().Transport, "tok-2", "node-2", "ws2")}
	resp, err := hc.Get(srv.URL + "/builds/1/hotbed-linux-amd64")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	resp.Body.Close()
	if gotAuth != "Bearer tok-2" || gotNode != "node-2" || gotHost != "ws2" {
		t.Fatalf("AuthRoundTripper headers = (%q, %q, %q)", gotAuth, gotNode, gotHost)
	}
}

// A controller given as a URL stays a URL; one given as a host name becomes
// host:port.
func TestControllerAddr(t *testing.T) {
	for in, want := range map[string]string{
		"https://hotbed-controller.example.workers.dev/": "https://hotbed-controller.example.workers.dev",
		"http://ubu1:7120": "http://ubu1:7120",
		"ubu1":             "ubu1:7120",
		"ubu1:9000":        "ubu1:9000",
	} {
		got, err := ControllerAddr(in)
		if err != nil || got != want {
			t.Errorf("ControllerAddr(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	if _, err := ControllerAddr("ubu1/path"); err == nil {
		t.Error("ControllerAddr accepted a host with a path")
	}
}

func TestFromConnectClassifiesHTTP2StreamResetRetryable(t *testing.T) {
	for _, msg := range []string{
		"stream error: stream ID 3; PROTOCOL_ERROR; received from peer",
		"stream error: stream ID 7; INTERNAL_ERROR; received from peer",
		"http2: client connection lost",
		"read tcp 1.2.3.4:1234->5.6.7.8:443: use of closed network connection",
	} {
		err := connect.NewError(connect.CodeInternal, msg)
		got := FromConnect(err)
		if got.Code != CodeControllerUnreachable || !got.Retryable {
			t.Errorf("FromConnect(%q) = {Code:%s Retryable:%t}, want retryable %s", msg, got.Code, got.Retryable, CodeControllerUnreachable)
		}
	}

	// Structured application ErrorInfo mentioning "stream error" must NOT be
	// reclassified as a transport disconnect.
	appErr := ToConnect(Errorf(CodeInternal, "application failed: stream error: bad input"))
	got := FromConnect(appErr)
	if got.Code != CodeInternal || got.Retryable {
		t.Errorf("FromConnect(app ErrorInfo) = {Code:%s Retryable:%t}, want non-retryable %s", got.Code, got.Retryable, CodeInternal)
	}
}
