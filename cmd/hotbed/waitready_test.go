package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

// A workspace that failed says what to do about it: its worker's suggestion
// when it knows the cause is not a setup step (board 14866: a cladefsd that
// did not come back), else to fix the failing step.
func TestWaitReadyFailedWorkspaceSuggestion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ suggestion, want string }{
		{"", "fix the failing step (hotbed step ls shows them; a repo's are the files in its .hotbed/steps, to commit), then run again"},
		{"cladefsd on ubu1 does not answer: check it (systemctl status cladefsd, journalctl -u cladefsd), then run again", "cladefsd on ubu1 does not answer: check it (systemctl status cladefsd, journalctl -u cladefsd), then run again"},
	} {
		ws := &pb.Workspace{Id: "ws1", State: pb.WorkspaceState_WORKSPACE_STATE_FAILED, Reason: "could not start Firecracker VM: ...", Suggestion: tc.suggestion}
		_, err := waitReady(t.Context(), workerClients{}, ws, io.Discard)
		var e *api.Error
		if !errors.As(err, &e) || e.Code != api.CodeWorkspaceFailed || e.Suggestion != tc.want {
			t.Errorf("waitReady(failed, suggestion %q) = %v, want %s suggesting %q", tc.suggestion, err, api.CodeWorkspaceFailed, tc.want)
		}
	}
}

type fakeReconnectWatchHandler struct {
	hotbedv1connect.UnimplementedWorkspaceServiceHandler
	calls atomic.Int32
}

func (h *fakeReconnectWatchHandler) WatchWorkspace(_ context.Context, req *pb.WatchWorkspaceRequest, stream hotbedv1connect.WorkspaceServiceWatchWorkspaceServerStream) error {
	n := h.calls.Add(1)
	if n == 1 {
		if err := stream.Send(&pb.Workspace{
			Id:     req.Id,
			State:  pb.WorkspaceState_WORKSPACE_STATE_PREPARING,
			Reason: "running setup step 1/1 cladefs/160-bazel-build (command 2vpjdmntmt)",
		}); err != nil {
			return err
		}
		return api.Errorf(api.CodeWorkerUnreachable, "connection reset by peer")
	}
	if err := stream.Send(&pb.Workspace{
		Id:     req.Id,
		State:  pb.WorkspaceState_WORKSPACE_STATE_PREPARING,
		Reason: "running setup step 1/1 cladefs/160-bazel-build (command 2vpjdmntmt)",
	}); err != nil {
		return err
	}
	return stream.Send(&pb.Workspace{
		Id:    req.Id,
		State: pb.WorkspaceState_WORKSPACE_STATE_IDLE,
	})
}

// Re-establishing a dropped WatchWorkspace stream must re-announce the active
// workspace reason and keep runStartup's periodic phase updated with it (#20858).
func TestWaitReadyReconnectAndStartupPhaseShowReason(t *testing.T) {
	t.Parallel()
	h := &fakeReconnectWatchHandler{}
	cs := connect.NewServer()
	hotbedv1connect.RegisterWorkspaceServiceHandler(cs, h)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cl, err := api.Dial(strings.TrimPrefix(srv.URL, "http://"), api.WorkerPort, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	w := workerClients{
		stream: hotbedv1connect.NewWorkspaceServiceClient(cl),
	}
	var buf bytes.Buffer
	startup := &runStartup{out: &buf, started: time.Now(), last: time.Now()}
	ws := &pb.Workspace{
		Id:     "7pvx3itd",
		Node:   "vultr-ord-b92f",
		State:  pb.WorkspaceState_WORKSPACE_STATE_PREPARING,
		Reason: "forking workspace from cladefs-vm-cap-ofqejpww",
	}

	got, err := waitReady(t.Context(), w, ws, startup)
	if err != nil {
		t.Fatalf("waitReady: %v", err)
	}
	if got.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("final state = %v, want IDLE", got.State)
	}
	out := buf.String()
	const setupReason = "running setup step 1/1 cladefs/160-bazel-build (command 2vpjdmntmt)"
	if count := strings.Count(out, "hotbed: 7pvx3itd on vultr-ord-b92f is preparing: "+setupReason); count != 2 {
		t.Fatalf("expected setup reason announced before and after watch reconnect (2 times), got %d in:\n%s", count, out)
	}
	if !strings.Contains(out, "hotbed: lost the watch of 7pvx3itd") {
		t.Fatalf("expected watch drop notice in:\n%s", out)
	}
	startup.mu.Lock()
	phase := startup.phase
	startup.mu.Unlock()
	if !strings.Contains(phase, setupReason) {
		t.Fatalf("startup.phase = %q, want it to include %q", phase, setupReason)
	}
}
