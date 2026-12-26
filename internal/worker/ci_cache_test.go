package worker

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/cicache"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Two CI commands have different tokens and workspaces. Only the project
// and controller-supplied repository should determine cache visibility.
func TestCIWorkerCacheAcrossWorkspaces(t *testing.T) {
	t.Parallel()
	e := &Engine{ciCache: cicache.New(t.TempDir())}
	p, err := cmdprogress.Start(cmdprogress.Config{StateDir: t.TempDir(), Handler: engineProgressHandler{e: e}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	e.progress = p
	launch := func(id, project, repo string) string {
		t.Helper()
		c := &command{rec: &pb.CommandRecord{Command: &pb.Command{Id: id, WorkspaceId: "ws-" + id, State: queued}, ProgressToken: cmdprogress.NewToken(), Project: project}}
		if repo != "" {
			c.rec.Env = []string{"HOTBED_CI_CACHE_REPO=" + repo}
		}
		e.registerProgress(c)
		for _, kv := range e.commandEnv(c) {
			if endpoint, ok := strings.CutPrefix(kv, "HOTBED_CI_CACHE_URL="); ok {
				return endpoint + "/ac/" + strings.Repeat("a", 64)
			}
		}
		return ""
	}
	if launch("normal", "p", "") != "" {
		t.Fatal("unscoped command received build cache")
	}
	// ActionResult{stdout_raw: "result"} (field 5, bytes, length 6).
	const actionResult = "\x2a\x06result"
	url := launch("first", "p", "demo")
	req, err := http.NewRequest(http.MethodPut, url, strings.NewReader(actionResult))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
	for _, tc := range []struct {
		id, project, repo string
		status            int
	}{
		{"second", "p", "demo", 200}, {"third", "p", "other", 404}, {"fourth", "other", "demo", 404},
	} {
		resp, err := http.Get(launch(tc.id, tc.project, tc.repo))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status || (tc.status == 200 && string(body) != actionResult) {
			t.Fatalf("%s: %s %q %v", tc.id, resp.Status, body, err)
		}
	}
}

// The guest survives re-exec, but the HTTP server streaming its build inputs
// does not. Attempt the restart inside the response, without timing a socket.
type cacheRestartRecorder struct {
	*httptest.ResponseRecorder
	onResponse func()
}

func (w cacheRestartRecorder) WriteHeader(code int) {
	w.onResponse()
	w.ResponseRecorder.WriteHeader(code)
}

func (w cacheRestartRecorder) Write(data []byte) (int, error) {
	w.onResponse()
	return w.ResponseRecorder.Write(data)
}

func TestCIWorkerCacheRestart(t *testing.T) {
	t.Parallel()
	e := &Engine{ciCache: cicache.New(t.TempDir())}
	p, err := cmdprogress.Start(cmdprogress.Config{StateDir: t.TempDir(), Handler: engineProgressHandler{e: e}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	e.progress = p
	token := cmdprogress.NewToken()
	e.registerProgress(&command{rec: &pb.CommandRecord{Command: &pb.Command{Id: "build", State: running}, ProgressToken: token, Project: "p", Env: []string{"HOTBED_CI_CACHE_REPO=demo"}}})
	const actionResult = "\x2a\x06result"
	url := p.HostURL(token) + "/cache/ac/" + strings.Repeat("a", 64)
	for _, method := range []string{http.MethodPut, http.MethodGet} {
		checked := false
		w := cacheRestartRecorder{httptest.NewRecorder(), func() {
			checked = true
			if _, ok := e.tryBeginRestart(); ok {
				t.Fatalf("restart committed during cache %s", method)
			}
		}}
		p.ServeHTTP(w, httptest.NewRequest(method, url, strings.NewReader(actionResult)))
		if !checked || w.Code != http.StatusOK {
			t.Fatalf("%s: checked=%v status=%d", method, checked, w.Code)
		}
	}
	if _, ok := e.tryBeginRestart(); !ok {
		t.Fatal("completed cache requests held restart")
	}
	check := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
		if w.Code != want {
			t.Fatalf("cache GET got %d, want %d", w.Code, want)
		}
	}
	check(http.StatusServiceUnavailable)
	e.cancelRestart()
	check(http.StatusOK)
}

// Regression test for #20140: when a worker upgrade or config restart is
// waiting solely on in-flight /kept or /cache transfers, drainingTransfers
// refuses new /kept and /cache requests with 503 + Retry-After so overlapping
// guest connections (slow /cache uploads or unread pipelined /kept replies)
// cannot hold off a restart indefinitely.
func TestPendingRestartDrainsOverlappingKeptAndCacheTransfers(t *testing.T) {
	t.Parallel()
	e := &Engine{
		ciCache:    cicache.New(t.TempDir()),
		commands:   map[string]*command{},
		workspaces: map[string]*workspace{},
		cfg:        EngineConfig{Dir: t.TempDir()},
	}
	p, err := cmdprogress.Start(cmdprogress.Config{StateDir: t.TempDir(), Handler: engineProgressHandler{e: e}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	e.progress = p
	token := cmdprogress.NewToken()
	cmd := &command{rec: &pb.CommandRecord{
		Command:       &pb.Command{Id: "build", WorkspaceId: "ws-vm", State: running},
		ProgressToken: token,
		Project:       "p",
		Env:           []string{"HOTBED_CI_CACHE_REPO=demo"},
	}}
	e.commands["build"] = cmd
	e.workspaces["ws-vm"] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "ws-vm", Runtime: "vm"}}}
	e.vmWorkspaces.Store("ws-vm", struct{}{})
	e.registerProgress(cmd)

	cacheURL := p.HostURL(token) + "/cache/ac/" + strings.Repeat("b", 64)
	keptURL := p.HostURL(token) + "/kept?id=k1"

	// Simulate one in-flight transfer (e.g., slow /cache PUT or blocked /kept Flush).
	e.mu.Lock()
	e.transfers = 1
	e.systemUpgradeRuns = 1 // non-transfer hold present too
	e.mu.Unlock()

	f := &Follow{Build: 1}
	target := &pb.Build{Number: 2}

	const actionResult = "\x2a\x06result"
	// Non-transfer hold present: must NOT start draining transfers.
	if f.mayUpgrade(e, target) {
		t.Fatal("mayUpgrade returned true while transfer + system hold active")
	}
	if w := httptest.NewRecorder(); func() int {
		p.ServeHTTP(w, httptest.NewRequest(http.MethodPut, cacheURL, strings.NewReader(actionResult)))
		return w.Code
	}() != http.StatusOK {
		t.Fatalf("cache PUT while non-transfer hold active = %d, want 200", w.Code)
	}

	// Clear the non-transfer hold so transfers are the sole blocker:
	// mayUpgrade latches drainingTransfers and refuses new /cache and /kept requests.
	e.mu.Lock()
	e.systemUpgradeRuns = 0
	e.mu.Unlock()

	if f.mayUpgrade(e, target) {
		t.Fatal("mayUpgrade returned true while transfer active")
	}
	for _, tc := range []struct {
		name   string
		method string
		url    string
		body   string
	}{
		{"cache", http.MethodGet, cacheURL, ""},
		{"kept", http.MethodPost, keptURL, "echo hi"},
	} {
		w := httptest.NewRecorder()
		p.ServeHTTP(w, httptest.NewRequest(tc.method, tc.url, strings.NewReader(tc.body)))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s while drainingTransfers = %d, want 503", tc.name, w.Code)
		}
		if w.Header().Get("Retry-After") == "" {
			t.Errorf("%s missing Retry-After header on 503", tc.name)
		}
	}

	// Once the in-flight transfer finishes, mayUpgrade + commitUpgrade succeed.
	e.mu.Lock()
	e.transfers = 0
	e.mu.Unlock()
	if !f.mayUpgrade(e, target) {
		t.Fatal("mayUpgrade returned false after in-flight transfer drained")
	}
	if !f.commitUpgrade(e, target) {
		t.Fatal("commitUpgrade returned false after in-flight transfer drained")
	}
	e.cancelRestart()
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, cacheURL, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("cache GET after cancelRestart = %d, want 200", w.Code)
	}
}
