package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/macworker"
	"github.com/semistrict/hotbed/internal/statedir"
)

type fakeBuildCluster struct {
	hotbedv1connect.UnimplementedClusterServiceHandler
	build atomic.Pointer[pb.Build]
	calls atomic.Int32
}

func (f *fakeBuildCluster) GetBuild(_ context.Context, _ *pb.GetBuildRequest) (*pb.Build, error) {
	f.calls.Add(1)
	return f.build.Load(), nil
}

// runnableFakeBinary returns a small payload with the current test executable's
// ELF/Mach-O header so update.Install's platform check accepts it on any arch.
func runnableFakeBinary(t *testing.T, tag string) ([]byte, string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	hdr := make([]byte, 64)
	if _, err := io.ReadFull(f, hdr); err != nil {
		t.Fatal(err)
	}
	data := append(hdr, []byte(tag)...)
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

// board 14918: when the worker cannot start (e.g. error state on a broken
// supervisor build), the daemon follows the controller's build itself using
// the joined worker's controller config, installs the new binary, and requests
// a restart. While the worker is running, the daemon leaves upgrades to the
// worker's own safe-window loop.
func TestDaemonSelfUpgradesWhenWorkerNotRunning(t *testing.T) {
	oldBin, _ := runnableFakeBinary(t, "build-369")
	newBin, newSHA := runnableFakeBinary(t, "build-371")

	cluster := &fakeBuildCluster{}
	srv := connect.NewServer()
	hotbedv1connect.RegisterClusterServiceHandler(srv, cluster)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	mux.HandleFunc("/builds/371/hotbed", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(newBin)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	cluster.build.Store(&pb.Build{
		Number:      371,
		Sha256:      newSHA,
		DownloadUrl: ts.URL + "/builds/371/hotbed",
	})

	dir := t.TempDir()
	// Configure only the worker's statedir (no interactive login ControllerFunc),
	// matching a headless Mac worker node.
	p := macworker.NewPaths(dir)
	if err := statedir.Prepare(p.Worker); err != nil {
		t.Fatal(err)
	}
	if err := statedir.Commit(p.Worker, statedir.Config{
		Worker: &statedir.WorkerConfig{
			ClusterID:  "c1",
			Controller: ts.URL,
			Token:      "tok",
			NodeID:     "mac",
			Host:       "mac",
		},
	}); err != nil {
		t.Fatal(err)
	}

	exe := filepath.Join(dir, "hotbed")
	if err := os.WriteFile(exe, oldBin, 0o755); err != nil {
		t.Fatal(err)
	}

	d, err := New(Config{
		BaseDir:         dir,
		DisableT3Bridge: true,
		DisableWorker:   true,
		DisableMenubar:  true,
		HTTPClient:      ts.Client(),
		DownloadClient:  ts.Client(),
		Exe:             exe,
		SelfUpgrade:     true,
		Build:           369,
		UpgradeInterval: 20 * time.Millisecond,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. While the worker is running, the daemon must NOT touch the binary or
	// poll GetBuild.
	d.update(func(s *Snapshot) { s.Worker.State = "running" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	time.Sleep(80 * time.Millisecond)
	if got := cluster.calls.Load(); got != 0 {
		cancel()
		<-done
		t.Fatalf("GetBuild called %d times while worker was running, want 0", got)
	}
	if got, err := os.ReadFile(exe); err != nil || string(got) != string(oldBin) {
		cancel()
		<-done
		t.Fatalf("binary modified while worker was running")
	}

	// 2. Once the worker enters error state (e.g. machined crash-looping), the
	// daemon installs build 371 and triggers Restart (handoff=true).
	d.update(func(s *Snapshot) { s.Worker.State = "error" })
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after self-upgrade: %v", err)
		}
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for daemon to self-upgrade and restart")
	}
	if !d.handoff.Load() {
		t.Fatal("daemon self-upgrade did not mark handoff for restart")
	}
	if got, err := os.ReadFile(exe); err != nil || string(got) != string(newBin) {
		t.Fatalf("binary after self-upgrade did not match build 371 (err=%v)", err)
	}
}

func TestDaemonSelfUpgradeRejectsBadSHAAndSkipsOlderBuilds(t *testing.T) {
	oldBin, _ := runnableFakeBinary(t, "build-371")
	newBin, _ := runnableFakeBinary(t, "build-372")

	cluster := &fakeBuildCluster{}
	srv := connect.NewServer()
	hotbedv1connect.RegisterClusterServiceHandler(srv, cluster)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	mux.HandleFunc("/builds/372/hotbed", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(newBin)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "hotbed")
	if err := os.WriteFile(exe, oldBin, 0o755); err != nil {
		t.Fatal(err)
	}

	d, err := New(Config{
		BaseDir:         dir,
		DisableT3Bridge: true,
		DisableWorker:   true,
		DisableMenubar:  true,
		ControllerFunc:  func() (string, error) { return ts.URL, nil },
		HTTPClient:      ts.Client(),
		DownloadClient:  ts.Client(),
		Exe:             exe,
		SelfUpgrade:     true,
		Build:           371,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Same build -> no upgrade.
	cluster.build.Store(&pb.Build{Number: 371, Sha256: "deadbeef"})
	upgraded, err := d.checkSelfUpgrade(context.Background())
	if err != nil || upgraded {
		t.Fatalf("same build: upgraded=%v err=%v, want false, nil", upgraded, err)
	}

	// Newer build with bad sha256 -> error, binary untouched.
	cluster.build.Store(&pb.Build{
		Number:      372,
		Sha256:      "0000000000000000000000000000000000000000000000000000000000000000",
		DownloadUrl: ts.URL + "/builds/372/hotbed",
	})
	upgraded, err = d.checkSelfUpgrade(context.Background())
	if err == nil || upgraded {
		t.Fatalf("bad sha256: upgraded=%v err=%v, want false, error", upgraded, err)
	}
	if got, err := os.ReadFile(exe); err != nil || string(got) != string(oldBin) {
		t.Fatalf("binary modified on bad sha256")
	}
}
