package main

import (
	"errors"
	"io"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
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
