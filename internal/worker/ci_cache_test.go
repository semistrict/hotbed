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
