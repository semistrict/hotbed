package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/setup"
)

// A command on a workspace of this machine's own worker goes to that worker's
// Unix socket, whichever command it is: sync once looked the worker up by
// the workspace's address instead of its node, and went through the
// controller. The socket here answers 503 to everything, so a call that
// reaches it fails, and one that does not would succeed.
func TestSyncReachesThisMachinesWorkerOnItsSocket(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	var sess pb.Session
	c.ok(&sess, "session", "start")
	ws := c.workspace(sess.Id, nil)

	// A Unix socket's path is at most about 100 bytes: t.TempDir's is too
	// long on macOS.
	sockDir, err := os.MkdirTemp("/tmp", "hb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "w.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "this is the local worker's socket", http.StatusServiceUnavailable)
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	c.cli.localWorker = func() (setup.LocalWorkerSocket, error) {
		return setup.LocalWorkerSocket{NodeID: ws.NodeId, Socket: sock}, nil
	}

	checkout := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(checkout), "clone", "--quiet", origin, checkout)
	c.chdir(checkout)
	if code, out, stderr := c.hotbed("sync", "-s", sess.Id, "-r", "app"); code == 0 {
		t.Errorf("sync with the local worker's socket answering 503 succeeded: stdout %q, stderr %q", out, stderr)
	}
	if hits.Load() == 0 {
		t.Error("sync never called this machine's worker on its socket")
	}
}

func TestPrepareSyncReusesSnapshotAndAnchor(t *testing.T) {
	t.Parallel()
	origin := upstream(t)
	checkout := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(checkout), "clone", "--quiet", origin, checkout)

	const anchorSHA = "0123456789abcdef0123456789abcdef01234567"
	prep := prepareSync(context.Background(), "app", checkout, anchorSHA, 12345, true)
	if prep.err != nil {
		t.Fatalf("prepareSync: %v", prep.err)
	}
	if prep.snap.Tree == "" || prep.snap.Commit == "" {
		t.Fatalf("prepareSync returned empty snapshot: %+v", prep.snap)
	}
	if prep.anchor != anchorSHA || prep.anchorTime != 12345 || !prep.anchorKnown {
		t.Fatalf("prepareSync did not keep precomputed anchor: %+v", prep)
	}

	// Matching tree with no steps skips network sync immediately using prepared snapshot.
	ws := &pb.Workspace{
		Id:      "ws-prep",
		Project: "app",
		Repos: []*pb.WorkspaceRepo{{
			Repo:         "app",
			Head:         prep.snap.Commit,
			Tree:         prep.snap.Tree,
			FilesChanged: 2,
		}},
	}
	res, err := syncToPrepared(context.Background(), workerClients{}, ws, "app", checkout, nil, prep)
	if err != nil {
		t.Fatalf("syncToPrepared skipped path: %v", err)
	}
	if !res.Skipped || res.Tree != prep.snap.Tree {
		t.Fatalf("syncToPrepared = %+v, want Skipped=true with tree %s", res, prep.snap.Tree)
	}

	// Error from prepareSync surfaces directly from syncToPrepared.
	wantErr := errors.New("boom")
	if _, err := syncToPrepared(context.Background(), workerClients{}, ws, "app", checkout, nil, &preparedSync{err: wantErr}); !errors.Is(err, wantErr) {
		t.Fatalf("syncToPrepared error = %v, want %v", err, wantErr)
	}
}

func TestEmulatedSyncLeavesSetupToTarget(t *testing.T) {
	t.Parallel()
	checkout := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(checkout), "clone", "--quiet", upstream(t), checkout)
	write(t, filepath.Join(checkout, ".hotbed/steps/10-arm.sh"), "test \"$(uname -m)\" = aarch64\n")
	native := (&runCmd{}).prepareRunSync(t.Context(), "app", checkout)
	if native.err != nil || len(native.steps) != 1 {
		t.Fatalf("native setup: %v, %v", native.steps, native.err)
	}
	for _, fresh := range []bool{false, true} {
		arm := (&runCmd{Emulate: "arm64", Fresh: fresh}).prepareRunSync(t.Context(), "app", checkout)
		if arm.err != nil || arm.snap.Tree != native.snap.Tree || len(arm.steps) != 0 {
			t.Fatalf("emulated sync (fresh=%t): tree %s, want %s, native steps %v, err %v", fresh, arm.snap.Tree, native.snap.Tree, arm.steps, arm.err)
		}
	}
}
