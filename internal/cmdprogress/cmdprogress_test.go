package cmdprogress

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

type fakeHandler struct {
	mu       sync.Mutex
	nowMs    int64
	live     map[string]bool
	progress map[string]*pb.CommandProgress
}

func newFakeHandler() *fakeHandler {
	return &fakeHandler{
		nowMs:    1700000000000,
		live:     map[string]bool{},
		progress: map[string]*pb.CommandProgress{},
	}
}

func (f *fakeHandler) GetProgress(cmdID string) (*pb.CommandProgress, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.live[cmdID]; !ok {
		return nil, false, nil
	}
	return f.progress[cmdID], true, nil
}

func (f *fakeHandler) UpdateProgress(cmdID string, upd Update) (*pb.CommandProgress, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	isLive, ok := f.live[cmdID]
	if !ok {
		return nil, ErrNotFound
	}
	if !isLive {
		return nil, ErrNotLive
	}
	f.nowMs += 100
	next := Apply(f.progress[cmdID], upd, f.nowMs)
	f.progress[cmdID] = next
	return next, nil
}

func TestServerJSONFormQueryPartialAndScoping(t *testing.T) {
	t.Parallel()
	h := newFakeHandler()
	h.live["cmd-a"] = true
	h.live["cmd-b"] = true

	srv, err := Start(Config{StateDir: t.TempDir(), Handler: h})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	tokA := NewToken()
	tokB := NewToken()
	if tokA == tokB || len(tokA) != 32 {
		t.Fatalf("unexpected tokens: %q %q", tokA, tokB)
	}
	srv.Register(tokA, "cmd-a")
	srv.Register(tokB, "cmd-b")

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", srv.SockPath())
			},
		},
	}

	do := func(cl *http.Client, method, rawURL, ct, body string) (int, responseJSON) {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, rawURL, r)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, rawURL, err)
		}
		defer resp.Body.Close()
		var out responseJSON
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return resp.StatusCode, out
	}

	// 1. curl -d '{"status":"Linking chrome","percent":92}' (form Content-Type with JSON body) over host loopback TCP.
	code, res := do(http.DefaultClient, http.MethodPost, srv.HostURL(tokA), "application/x-www-form-urlencoded", `{"status":"Linking chrome","percent":92}`)
	if code != http.StatusOK || !res.OK || res.CommandID != "cmd-a" || res.Progress == nil || res.Progress.Status != "Linking chrome" || res.Progress.Percent == nil || *res.Progress.Percent != 92 {
		t.Fatalf("JSON post = %d %+v", code, res)
	}

	// 2. Partial update (status only) preserves percent.
	code, res = do(http.DefaultClient, http.MethodPost, srv.HostURL(tokA), "application/json", `{"status":"Stripping symbols"}`)
	if code != http.StatusOK || res.Progress.Status != "Stripping symbols" || res.Progress.Percent == nil || *res.Progress.Percent != 92 {
		t.Fatalf("partial status update = %d %+v", code, res.Progress)
	}

	// 3. Query params over Unix socket (matching vsock bridge path) for cmd-b: scoped independently.
	code, res = do(unixClient, http.MethodPost, srv.GuestURL(tokB)+"?status=Running+tests&done=3&total=8&eta_seconds=45", "", "")
	if code != http.StatusOK || res.CommandID != "cmd-b" || res.Progress == nil {
		t.Fatalf("query post over unix socket = %d %+v", code, res)
	}
	if res.Progress.Status != "Running tests" || res.Progress.Percent == nil || *res.Progress.Percent != 37.5 ||
		res.Progress.Done == nil || *res.Progress.Done != 3 || res.Progress.Total == nil || *res.Progress.Total != 8 ||
		res.Progress.ETASeconds == nil || *res.Progress.ETASeconds != 45 {
		t.Fatalf("cmd-b progress = %+v", res.Progress)
	}

	// Verify cmd-a was untouched by cmd-b.
	code, res = do(http.DefaultClient, http.MethodGet, srv.HostURL(tokA), "", "")
	if code != http.StatusOK || res.Progress == nil || res.Progress.Status != "Stripping symbols" || *res.Progress.Percent != 92 {
		t.Fatalf("cmd-a after cmd-b update = %d %+v", code, res)
	}

	// 4. Explicit percent clears stale done/total on cmd-b.
	code, res = do(unixClient, http.MethodPatch, srv.GuestURL(tokB), "", `{"percent":80}`)
	if code != http.StatusOK || res.Progress == nil || *res.Progress.Percent != 80 || res.Progress.Done != nil || res.Progress.Total != nil {
		t.Fatalf("explicit percent should clear stale done/total: %+v", res.Progress)
	}

	// 5. Form-encoded body + clamping percent > 100 and < 0.
	code, res = do(http.DefaultClient, http.MethodPost, srv.HostURL(tokA), "application/x-www-form-urlencoded", "status=Done&percent=145")
	if code != http.StatusOK || *res.Progress.Percent != 100 {
		t.Fatalf("clamp >100 = %d %+v", code, res.Progress)
	}
	code, res = do(http.DefaultClient, http.MethodPost, srv.HostURL(tokA), "application/x-www-form-urlencoded", "percent=-12.5")
	if code != http.StatusOK || *res.Progress.Percent != 0 {
		t.Fatalf("clamp <0 = %d %+v", code, res.Progress)
	}

	// 6. Plain-text body sets status.
	code, res = do(http.DefaultClient, http.MethodPut, srv.HostURL(tokA), "text/plain", "Finalizing\n\tstep  1")
	if code != http.StatusOK || res.Progress.Status != "Finalizing step 1" {
		t.Fatalf("text/plain = %d %+v", code, res.Progress)
	}

	// 7. DELETE clears progress.
	code, res = do(http.DefaultClient, http.MethodDelete, srv.HostURL(tokA), "", "")
	if code != http.StatusOK || res.Progress != nil {
		t.Fatalf("DELETE = %d %+v", code, res)
	}

	// 8. Ended command returns 409 Conflict.
	h.mu.Lock()
	h.live["cmd-a"] = false
	h.mu.Unlock()
	code, res = do(http.DefaultClient, http.MethodPost, srv.HostURL(tokA), "", `{"percent":50}`)
	if code != http.StatusConflict || res.OK {
		t.Fatalf("ended command = %d %+v, want 409", code, res)
	}

	// 9. Unknown token returns 404.
	code, res = do(http.DefaultClient, http.MethodPost, srv.HostURL("deadbeef"), "", `{"percent":50}`)
	if code != http.StatusNotFound || res.OK {
		t.Fatalf("unknown token = %d %+v, want 404", code, res)
	}
}

func TestValidationAndLimits(t *testing.T) {
	t.Parallel()
	h := newFakeHandler()
	h.live["cmd-1"] = true

	srv, err := Start(Config{StateDir: t.TempDir(), Handler: h})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	tok := NewToken()
	srv.Register(tok, "cmd-1")

	cases := []struct {
		name   string
		method string
		query  string
		body   string
		want   int
	}{
		{"empty body", http.MethodPost, "", "", http.StatusBadRequest},
		{"bad json", http.MethodPost, "", `{"status":`, http.StatusBadRequest},
		{"non-numeric percent", http.MethodPost, "", `{"percent":"abc"}`, http.StatusBadRequest},
		{"nan percent", http.MethodPost, "?percent=NaN", "", http.StatusBadRequest},
		{"inf percent", http.MethodPost, "?percent=Inf", "", http.StatusBadRequest},
		{"negative done", http.MethodPost, "", `{"done":-1,"total":10}`, http.StatusBadRequest},
		{"zero total", http.MethodPost, "", `{"done":1,"total":0}`, http.StatusBadRequest},
		{"negative eta", http.MethodPost, "", `{"eta_seconds":-5}`, http.StatusBadRequest},
		{"body too large", http.MethodPost, "", `{"status":"` + strings.Repeat("a", maxBodyBytes+100) + `"}`, http.StatusRequestEntityTooLarge},
		{"bad method", http.MethodHead, "", "", http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.HostURL(tok)+tc.query, bytes.NewBufferString(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d (body: %s)", resp.StatusCode, tc.want, string(b))
			}
		})
	}

	// Status length capping preserves valid UTF-8 runes.
	longStatus := strings.Repeat("🚀", MaxStatusRunes+20)
	got := NormalizeStatus("  " + longStatus + "\x1b\n\t ")
	if n := len([]rune(got)); n != MaxStatusRunes {
		t.Fatalf("NormalizeStatus rune count = %d, want %d", n, MaxStatusRunes)
	}
}

func TestCacheRegistrationFollowsCommandLifetime(t *testing.T) {
	s, err := Start(Config{StateDir: t.TempDir(), Handler: newFakeHandler()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tok := NewToken()
	s.Register(tok, "c")
	check := func(status int) {
		t.Helper()
		resp, err := http.Get(s.HostURL(tok) + "/cache/ac/obj")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("got %d, want %d", resp.StatusCode, status)
		}
	}
	check(404)
	s.Mount(tok, "cache", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ac/obj" {
			t.Errorf("path %q", r.URL.Path)
		}
		w.WriteHeader(204)
	}))
	check(204)
	s.Unregister(tok)
	check(404)
}
