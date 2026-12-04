package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
)

func TestSyncSystemUpgradeAutomaticallyUpgradesBinariesAndKernel(t *testing.T) {
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}

	oldMachined := []byte("machined-v1")
	newMachined := []byte("machined-v2")
	oldFC := []byte("firecracker-v1")
	newFC := []byte("firecracker-v2")
	newKernel := []byte("vmlinux-v2")

	cladefsdBin := filepath.Join(dir, "bin", "machined")
	fcBin := filepath.Join(dir, "bin", "firecracker")
	if err := os.MkdirAll(filepath.Dir(cladefsdBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cladefsdBin, oldMachined, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fcBin, oldFC, 0o755); err != nil {
		t.Fatal(err)
	}

	srv := newTestUpgradeServer(t, map[string][]byte{
		"/machined":    newMachined,
		"/firecracker": newFC,
		"/vmlinux":     newKernel,
	})

	var restarts atomic.Int32
	done := make(chan struct{}, 1)
	vmb := newVMBackend(dir, statedir.VMConfig{
		Enabled:        true,
		Default:        true,
		FirecrackerBin: fcBin,
		KernelPath:     filepath.Join(dir, "old-vmlinux"),
	})

	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "box1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		VM:                    vmb,
		Artifacts:             &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		AutoUpgradeSystem:     true,
		SystemUpgradeMaxDefer: 100 * time.Millisecond,
		SystemUpgradeIdlePoll: 5 * time.Millisecond,
		SystemUpgradeOps: &SystemUpgradeOps{
			CladefsdBin: cladefsdBin,
			RestartService: func(_ context.Context, _ string) error {
				restarts.Add(1)
				return nil
			},
			Reconnect: func(_ context.Context) (uint64, error) {
				select {
				case done <- struct{}{}:
				default:
				}
				return 42, nil
			},
			ServiceStartedAt: func(_ context.Context, _ string) (time.Time, error) {
				return time.Now().Add(-time.Hour), nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	arch := runtime.GOARCH
	remote := &pb.WorkerConfig{
		Revision: 5,
		System: &pb.WorkerSystemConfig{
			CladefsdBin:    proto.String(cladefsdBin),
			FirecrackerBin: proto.String(fcBin),
			Cladefsd: map[string]*pb.ManagedArtifact{
				arch: {Url: srv.URL + "/machined", Sha256: sha256HexBytes(newMachined), Version: "v2"},
			},
			Firecracker: map[string]*pb.ManagedArtifact{
				arch: {Url: srv.URL + "/firecracker", Sha256: sha256HexBytes(newFC), Version: "v2"},
			},
		},
		Vm: &pb.WorkerVMConfig{
			Kernels: map[string]*pb.ManagedArtifact{
				arch: {Url: srv.URL + "/vmlinux", Sha256: sha256HexBytes(newKernel), Version: "v2"},
			},
		},
	}

	eng.syncSystemUpgrade(remote)

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for automatic system upgrade")
	}

	if got, err := os.ReadFile(cladefsdBin); err != nil || string(got) != string(newMachined) {
		t.Fatalf("cladefsdBin = %q (%v), want %q", got, err, newMachined)
	}
	if got, err := os.ReadFile(fcBin); err != nil || string(got) != string(newFC) {
		t.Fatalf("fcBin = %q (%v), want %q", got, err, newFC)
	}
	if got, err := os.ReadFile(vmb.CurrentKernelPath()); err != nil || string(got) != string(newKernel) {
		t.Fatalf("kernel = %q (%q, %v), want %q", vmb.CurrentKernelPath(), got, err, newKernel)
	}
	if restarts.Load() != 1 {
		t.Fatalf("restarts = %d, want 1", restarts.Load())
	}
}

func TestSyncSystemUpgradeRestartsOnUpdatedManagedUnit(t *testing.T) {
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}

	cladefsdBin := filepath.Join(dir, "machined")
	if err := os.WriteFile(cladefsdBin, []byte("machined-v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	unitFile := filepath.Join(dir, "machined.service")
	if err := os.WriteFile(unitFile, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	newTime := time.Now().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(cladefsdBin, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(unitFile, newTime, newTime); err != nil {
		t.Fatal(err)
	}

	var serviceStarted atomic.Int64
	serviceStarted.Store(oldTime.Add(time.Minute).Unix())
	var restarts atomic.Int32
	restartedCh := make(chan struct{}, 2)

	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "box1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		AutoUpgradeSystem:     true,
		SystemUpgradeMaxDefer: 100 * time.Millisecond,
		SystemUpgradeIdlePoll: 5 * time.Millisecond,
		SystemUpgradeOps: &SystemUpgradeOps{
			CladefsdBin:      cladefsdBin,
			ManagedUnitFiles: []string{unitFile},
			RestartService: func(_ context.Context, _ string) error {
				restarts.Add(1)
				serviceStarted.Store(time.Now().Unix())
				restartedCh <- struct{}{}
				return nil
			},
			Reconnect: func(_ context.Context) (uint64, error) { return 7, nil },
			ServiceStartedAt: func(_ context.Context, _ string) (time.Time, error) {
				return time.Unix(serviceStarted.Load(), 0), nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	eng.syncSystemUpgrade(nil)

	select {
	case <-restartedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for managed unit restart")
	}

	// Wait for background goroutine to clear systemSyncing.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		eng.mu.Lock()
		syncing := eng.systemSyncing
		eng.mu.Unlock()
		if !syncing {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Second call now sees serviceStarted >= unitFile mtime -> no-op.
	eng.syncSystemUpgrade(nil)
	time.Sleep(30 * time.Millisecond)
	if restarts.Load() != 1 {
		t.Fatalf("restarts = %d, want 1", restarts.Load())
	}
}

func TestSyncSystemUpgradeDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}

	cladefsdBin := filepath.Join(dir, "machined")
	if err := os.WriteFile(cladefsdBin, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	var restarts atomic.Int32
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "box1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		AutoUpgradeSystem: false,
		SystemUpgradeOps: &SystemUpgradeOps{
			CladefsdBin: cladefsdBin,
			RestartService: func(_ context.Context, _ string) error {
				restarts.Add(1)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	eng.syncSystemUpgrade(&pb.WorkerConfig{
		System: &pb.WorkerSystemConfig{
			CladefsdBin: proto.String(cladefsdBin),
			Cladefsd: map[string]*pb.ManagedArtifact{
				runtime.GOARCH: {Url: "http://127.0.0.1:1/machined", Sha256: sha256HexBytes([]byte("v2"))},
			},
		},
	})
	time.Sleep(30 * time.Millisecond)
	if restarts.Load() != 0 {
		t.Fatalf("restarts = %d, want 0 when AutoUpgradeSystem=false", restarts.Load())
	}
}
