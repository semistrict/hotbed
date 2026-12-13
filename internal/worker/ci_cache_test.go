package worker

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/cicache"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Two CI commands have different tokens and workspaces. Only the project
// and controller-supplied repository should determine cache visibility.
func TestCIWorkerCacheAcrossWorkspaces(t *testing.T) {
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
	url := launch("first", "p", "demo")
	req, err := http.NewRequest(http.MethodPut, url, strings.NewReader("result"))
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
		if err != nil || resp.StatusCode != tc.status || (tc.status == 200 && string(body) != "result") {
			t.Fatalf("%s: %s %q %v", tc.id, resp.Status, body, err)
		}
	}
}
