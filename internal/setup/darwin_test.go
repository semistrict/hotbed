//go:build darwin

package setup

import (
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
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
