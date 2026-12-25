package cfauth

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

type fakeCFClient struct {
	creds []*pb.CloudflareCredential
}

func (f *fakeCFClient) ListCloudflareCredentials(_ context.Context, _ *pb.ListCloudflareCredentialsRequest) (*pb.ListCloudflareCredentialsResponse, error) {
	return &pb.ListCloudflareCredentialsResponse{Credentials: f.creds}, nil
}

func TestServerProxiesStreamingBinaryAndStripsGuestAuth(t *testing.T) {
	var (
		gotMethod      string
		gotPath        string
		gotQuery       string
		gotAuth        string
		gotContentType string
		gotBody        []byte
	)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "secret=dropme")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"success":true,"result":{"id":"ver-1"}}`))
	}))
	defer controller.Close()

	// Wrap transport to simulate worker Bearer auth toward controller.
	hc := controller.Client()
	origRT := hc.Transport
	hc.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cloned := r.Clone(r.Context())
		cloned.Header.Set("Authorization", "Bearer worker-secret-token")
		return origRT.RoundTrip(cloned)
	})

	srv, err := Start(Config{
		StateDir:          t.TempDir(),
		ControllerBaseURL: controller.URL,
		HTTPClient:        hc,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", srv.SockPath())
			},
		},
	}

	// Send binary multipart payload with guest placeholder Authorization header.
	payload := []byte("--bound\r\nContent-Type: application/wasm\r\n\r\n\x00asm\x01\x00\x00\x00\r\n--bound--\r\n")
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:8981/client/v4/accounts/acc123/workers/scripts/demo/versions?include=metadata", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer hotbed-proxied")
	req.Header.Set("Content-Type", "multipart/form-data; boundary=bound")
	req.Header.Set("Cookie", "should-not-forward=1")

	resp, err := unixClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", resp.StatusCode, string(respBody))
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("Set-Cookie was not stripped: %q", resp.Header.Get("Set-Cookie"))
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/cf-api/accounts/acc123/workers/scripts/demo/versions" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotQuery != "include=metadata" {
		t.Fatalf("query = %q", gotQuery)
	}
	if gotAuth != "Bearer worker-secret-token" {
		t.Fatalf("upstream Authorization = %q, want worker Bearer token", gotAuth)
	}
	if gotContentType != "multipart/form-data; boundary=bound" {
		t.Fatalf("Content-Type = %q", gotContentType)
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("binary multipart body corrupted: got %x want %x", gotBody, payload)
	}
}

func TestWorkspaceEnvRespectsStatusAndOverrides(t *testing.T) {
	srv, err := Start(Config{
		StateDir:          t.TempDir(),
		ControllerBaseURL: "https://controller.example",
		Client: &fakeCFClient{
			creds: []*pb.CloudflareCredential{
				{Name: "cloudflare", AccountId: "acc999"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	// Unconfigured -> no env injected.
	srv.SetStatus(&pb.CloudflareAuthStatus{Configured: false})
	if env := srv.WorkspaceEnv(nil); len(env) != 0 {
		t.Fatalf("unconfigured WorkspaceEnv = %v, want empty", env)
	}

	// Configured -> proxy URL, placeholder token, and account ID injected.
	srv.SetStatus(&pb.CloudflareAuthStatus{Configured: true, Credential: "cloudflare", AccountId: "acc999"})
	env := srv.WorkspaceEnv(nil)
	for _, want := range []string{
		"CLOUDFLARE_API_BASE_URL=" + DefaultGuestAPIBaseURL,
		"CLOUDFLARE_API_TOKEN=" + ProxyTokenPlaceholder,
		"CLOUDFLARE_ACCOUNT_ID=acc999",
	} {
		if !slices.Contains(env, want) {
			t.Errorf("WorkspaceEnv missing %q in %v", want, env)
		}
	}

	// Explicit CLOUDFLARE_API_TOKEN in user env -> proxy env is NOT injected.
	if env := srv.WorkspaceEnv([]string{"CLOUDFLARE_API_TOKEN=user-own-token"}); len(env) != 0 {
		t.Fatalf("WorkspaceEnv with explicit token = %v, want empty", env)
	}

	// Explicit CLOUDFLARE_ACCOUNT_ID -> keep proxy URL + token, do not overwrite account ID.
	env = srv.WorkspaceEnv([]string{"CLOUDFLARE_ACCOUNT_ID=custom-acc"})
	if slices.Contains(env, "CLOUDFLARE_ACCOUNT_ID=acc999") {
		t.Fatalf("WorkspaceEnv overwrote explicit CLOUDFLARE_ACCOUNT_ID: %v", env)
	}
	if !slices.Contains(env, "CLOUDFLARE_API_BASE_URL="+DefaultGuestAPIBaseURL) {
		t.Fatalf("WorkspaceEnv missing proxy base URL: %v", env)
	}
}

// heldCFClient answers each call only when released.
type heldCFClient struct {
	fakeCFClient
	asked, release chan struct{}
}

func (h *heldCFClient) ListCloudflareCredentials(ctx context.Context, req *pb.ListCloudflareCredentialsRequest) (*pb.ListCloudflareCredentialsResponse, error) {
	h.asked <- struct{}{}
	<-h.release
	return h.fakeCFClient.ListCloudflareCredentials(ctx, req)
}

// A heartbeat's status that comes while a refresh asks the controller is
// newer than the refresh's answer, which must not bring a removed credential
// back.
func TestRefreshDoesNotOverwriteANewerStatus(t *testing.T) {
	c := &heldCFClient{
		fakeCFClient: fakeCFClient{creds: []*pb.CloudflareCredential{{Name: "cloudflare", AccountId: "acc999"}}},
		asked:        make(chan struct{}),
		release:      make(chan struct{}),
	}
	srv := &Server{rpcClient: c}
	refresh := func(during func()) {
		done := make(chan struct{})
		go func() { defer close(done); srv.Refresh(t.Context()) }()
		<-c.asked
		during()
		c.release <- struct{}{}
		<-done
	}
	refresh(func() { srv.SetStatus(&pb.CloudflareAuthStatus{Configured: false}) })
	if env := srv.WorkspaceEnv(nil); len(env) != 0 {
		t.Fatalf("an overtaken refresh set %v, want the heartbeat's status", env)
	}
	refresh(func() {})
	if env := srv.WorkspaceEnv(nil); len(env) == 0 {
		t.Fatal("a refresh nothing overtook set no status")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
