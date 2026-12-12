//go:build darwin

package setup

import (
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/macworker"
)

// Regression test for board 16297: on a non-worker Mac where ~/.hotbed/worker
// has never been initialized, JoinedController and LocalWorker must return
// empty/zero without error (so client commands fall back to the login default),
// and GetStatus must report CodeNotInitialized with the worker-init suggestion.
func TestDarwinNonWorkerDirQueries(t *testing.T) {
	baseDir := t.TempDir()

	ctrl, err := JoinedController(baseDir)
	if err != nil || ctrl != "" {
		t.Fatalf("JoinedController(uninitialized) = (%q, %v), want (\"\", nil)", ctrl, err)
	}

	lw, err := LocalWorker(baseDir)
	if err != nil || lw != (LocalWorkerSocket{}) {
		t.Fatalf("LocalWorker(uninitialized) = (%+v, %v), want (zero, nil)", lw, err)
	}

	_, err = GetStatus(t.Context(), baseDir)
	if api.CodeOf(err) != api.CodeNotInitialized {
		t.Fatalf("GetStatus(uninitialized) err = %v, want CodeNotInitialized", err)
	}
	ae := api.FromConnect(err)
	if !strings.Contains(ae.Suggestion, "hotbed worker init") {
		t.Fatalf("GetStatus(uninitialized) suggestion = %q, want hotbed worker init", ae.Suggestion)
	}
}

func TestStartStateObservedIgnoresStaleWaitingUntilSupervisorPolls(t *testing.T) {
	started := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	stale := macworker.State{State: "waiting", UpdatedAt: started.Add(-10 * time.Second)}
	if startStateObserved(stale, started, started.Add(500*time.Millisecond), 3*time.Second) {
		t.Fatal("treated stale pre-Start waiting state as terminal before supervisor poll grace")
	}
	if !startStateObserved(stale, started, started.Add(3*time.Second), 3*time.Second) {
		t.Fatal("failed to confirm persistent waiting state after supervisor poll grace")
	}
	fresh := macworker.State{State: "waiting", UpdatedAt: started.Add(200 * time.Millisecond)}
	if !startStateObserved(fresh, started, started.Add(250*time.Millisecond), 3*time.Second) {
		t.Fatal("failed to accept fresh post-Start waiting state immediately")
	}
}
