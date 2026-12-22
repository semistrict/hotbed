package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/vm"
)

// A macOS worker on daemon-managed machined runs only on the cluster's cladefs
// bucket: one told none refuses to start, before it reaches machined, rather
// than keep cells in a bucket of machined's own.
func TestOpenVMBackendRefusesMachinedOffTheClustersBucket(t *testing.T) {
	t.Parallel()
	_, err := openVMBackendForOS(t.Context(), t.TempDir(), statedir.VMConfig{
		Enabled: true, MachinedSock: "/nonexistent/machined.sock", MachinedImages: t.TempDir(),
	}, "", "", "darwin")
	if api.CodeOf(err) != api.CodeNotInitialized {
		t.Fatalf("openVMBackendForOS(darwin) without vm.machinedBucket: %v, want NOT_INITIALIZED", err)
	}
}

func TestMachinedVMConfigDisablesDAXOnlyOnDarwin(t *testing.T) {
	t.Parallel()
	linuxCfg := machinedVMConfig(statedir.VMConfig{Enabled: true}, "linux")
	if linuxCfg.DisableDAX {
		t.Fatal("machinedVMConfig(linux) must keep DAX enabled")
	}
	if len(linuxCfg.DNSServers) != 1 || linuxCfg.DNSServers[0] != "10.0.2.1" {
		t.Fatalf("machinedVMConfig(linux) DNSServers = %v, want [10.0.2.1]", linuxCfg.DNSServers)
	}
	if linuxCfg.MachinedSock != vm.DefaultLinuxMachinedSock {
		t.Fatalf("machinedVMConfig(linux) MachinedSock = %q, want %q", linuxCfg.MachinedSock, vm.DefaultLinuxMachinedSock)
	}
	if linuxCfg.MachinedImages != vm.DefaultLinuxMachinedImages {
		t.Fatalf("machinedVMConfig(linux) MachinedImages = %q, want %q", linuxCfg.MachinedImages, vm.DefaultLinuxMachinedImages)
	}
	storeCfg := machinedStoreConfig(t.TempDir(), statedir.VMConfig{
		Enabled:            true,
		CladefsControlSock: "/run/cladefsd/control.sock",
	}, "linux")
	if storeCfg.ControlSock != vm.DefaultLinuxMachinedSock || storeCfg.VMSock != vm.DefaultLinuxMachinedSock {
		t.Fatalf("machinedStoreConfig(linux) socks = (%q, %q), want %q (must ignore stale CladefsControlSock)", storeCfg.ControlSock, storeCfg.VMSock, vm.DefaultLinuxMachinedSock)
	}
	extCfg := machinedStoreConfig(t.TempDir(), statedir.VMConfig{
		Enabled:            true,
		MachinedSock:       "/tmp/machined.sock",
		CladefsControlSock: "/Users/u/.cladefs/cladefsd.sock",
	}, "darwin")
	if extCfg.ControlSock != "/Users/u/.cladefs/cladefsd.sock" || extCfg.VMSock != "/tmp/machined.sock" {
		t.Fatalf("machinedStoreConfig(darwin external) socks = (%q, %q), want (/Users/u/.cladefs/cladefsd.sock, /tmp/machined.sock)", extCfg.ControlSock, extCfg.VMSock)
	}
	darwinCfg := machinedVMConfig(statedir.VMConfig{Enabled: true, DiskBytes: 256 << 30}, "darwin")
	if !darwinCfg.DisableDAX {
		t.Fatal("machinedVMConfig(darwin) must set DisableDAX = true")
	}
	if darwinCfg.DiskBytes != vm.MaxDarwinMachinedDiskBytes {
		t.Fatalf("machinedVMConfig(darwin) must clamp DiskBytes (%d) to MaxDarwinMachinedDiskBytes (%d)", darwinCfg.DiskBytes, vm.MaxDarwinMachinedDiskBytes)
	}
	linux256 := machinedVMConfig(statedir.VMConfig{Enabled: true, DiskBytes: 256 << 30}, "linux")
	if linux256.DiskBytes != 256<<30 {
		t.Fatalf("machinedVMConfig(linux) must preserve 256 GiB DiskBytes, got %d", linux256.DiskBytes)
	}
	linuxTooBig := machinedVMConfig(statedir.VMConfig{Enabled: true, DiskBytes: 1024 << 30}, "linux")
	if linuxTooBig.DiskBytes != vm.MaxLinuxMachinedDiskBytes {
		t.Fatalf("machinedVMConfig(linux) must clamp 1 TiB DiskBytes (%d) to MaxLinuxMachinedDiskBytes (%d)", linuxTooBig.DiskBytes, vm.MaxLinuxMachinedDiskBytes)
	}
}

func TestVMBackendUpdateConfigPreservesMachinedPaths(t *testing.T) {
	t.Parallel()
	b := newVMBackend(t.TempDir(), statedir.VMConfig{
		Enabled:            true,
		CladefsControlSock: "/Users/u/.cladefs/cladefsd.sock",
		MachinedSock:       "/custom/machined.sock",
		MachinedImages:     "/custom/images",
		MachinedBucket:     "s3://cluster-bucket",
	})
	// Controller hot-reload supplies VM tuning without node-local machined fields.
	b.UpdateConfig(statedir.VMConfig{
		Enabled:   true,
		VCPUs:     8,
		DiskBytes: 48 << 30,
	})
	got := b.configSnapshot()
	if got.CladefsControlSock != "/Users/u/.cladefs/cladefsd.sock" {
		t.Fatalf("UpdateConfig wiped CladefsControlSock: got %q, want /Users/u/.cladefs/cladefsd.sock", got.CladefsControlSock)
	}
	if got.MachinedSock != "/custom/machined.sock" {
		t.Fatalf("UpdateConfig wiped MachinedSock: got %q, want /custom/machined.sock", got.MachinedSock)
	}
	if got.MachinedImages != "/custom/images" {
		t.Fatalf("UpdateConfig wiped MachinedImages: got %q, want /custom/images", got.MachinedImages)
	}
	if got.MachinedBucket != "s3://cluster-bucket" {
		t.Fatalf("UpdateConfig wiped MachinedBucket: got %q, want s3://cluster-bucket", got.MachinedBucket)
	}
	if got.VCPUs != 8 || got.DiskBytes != 48<<30 {
		t.Fatalf("UpdateConfig dropped updated fields: %+v", got)
	}
	// DiskBytes above machined's per-OS DAX ceiling is clamped.
	b.UpdateConfig(statedir.VMConfig{
		Enabled:   true,
		VCPUs:     8,
		DiskBytes: 1024 << 30,
	})
	wantMax := vm.MaxMachinedDiskBytesForOS(runtime.GOOS)
	if clamped := b.configSnapshot().DiskBytes; clamped != wantMax {
		t.Fatalf("UpdateConfig must clamp DiskBytes (%d) to %d", clamped, wantMax)
	}
}

// A worker whose machined moved onto the cluster's bucket forgets every cell
// it recorded in the bucket machined kept before: its workspaces on one fail
// with no cell, its bases' cells are no longer held, and none is deleted (the
// ID may be another node's cell in the cluster's bucket). It does so once:
// what it holds on the new bucket stays across its restarts.
func TestWorkerForgetsTheCellsOfTheBucketItsDaemonLeft(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cl := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, cl, newFakeVMLauncher())
	dir := t.TempDir()
	open := func() *Engine {
		t.Helper()
		eng, err := NewEngine(ctx, EngineConfig{
			Dir: dir, NodeID: "mac-node", Host: "mac",
			Store: &fake.Store{Root: filepath.Join(dir, "volumes")}, Units: &fake.Units{}, System: fake.NewSystem(),
			VM: vmb, Runtime: vmb.Runtime(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}

	// Before: machined on a bucket of its own (the worker told none), a
	// workspace forked from a base it holds.
	eng := open()
	baseKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	cl.mu.Lock()
	cl.cells[777] = true
	cl.mu.Unlock()
	shared := &pb.SharedBase{
		Cell:    &pb.CladefsCell{Tenant: 0, Cell: 777, Version: 12, BaseId: "cladefs-vm-cap-1", Project: "cladefs", Arch: "arm64", Runtime: "vm"},
		BaseKey: baseKey, AutoCaptured: true,
	}
	proj := &pb.HostedProject{Name: "cladefs", Repos: []*pb.Repo{{Id: "cladefs", Url: "https://example.invalid/cladefs.git", Branch: "main"}}}
	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id: "macws1", SessionId: "s", Agent: "a", Repo: "cladefs", SyncDir: "/local/cladefs", SyncHost: "laptop",
		Runtime: "vm", Project: proj, SharedBase: shared,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := eng.Workspace(ws.Id); got.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE || got.GetCladefsCell() == nil {
		t.Fatalf("workspace before the move = %+v, want IDLE on a cell", got)
	}
	if held, _ := vmb.heldBases().get("cladefs"); held == nil || held.Ref.Cell != 777 {
		t.Fatalf("held before the move = %+v, want cell 777", held)
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	cl.mu.Lock()
	deletedBefore := len(cl.deleted)
	cl.mu.Unlock()

	// Another tenant's cache, as a machined forced to tenant 0 before
	// left hers beside the cluster tenant's.
	otherTenant := filepath.Join(vmb.workerDir, vmb.cacheName+"-t5")
	if err := os.MkdirAll(otherTenant, 0o755); err != nil {
		t.Fatal(err)
	}

	// machined moves onto the cluster's bucket.
	onMachined(vmb)
	eng = open()
	got, err := eng.Workspace(ws.Id)
	if err != nil {
		t.Fatal(err)
	}
	if want := "its cell was in the cladefs bucket this node's daemon left; a new workspace forks the cluster's base"; got.State != pb.WorkspaceState_WORKSPACE_STATE_FAILED || got.GetCladefsCell() != nil || got.Reason != want {
		t.Fatalf("workspace after the move = (%v, cell %v, %q), want FAILED, no cell, %q", got.State, got.GetCladefsCell(), got.Reason, want)
	}
	if held, _ := vmb.heldBases().get("cladefs"); held != nil {
		t.Fatalf("still holds %+v after the move", held)
	}
	for _, dir := range []string{vmb.cacheDir(), otherTenant} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("the cache of the cells left is still at %s: %v", dir, err)
		}
	}
	cl.mu.Lock()
	deleted := cl.deleted[deletedBefore:]
	cl.mu.Unlock()
	if len(deleted) != 0 {
		t.Fatalf("deleted cells %v of the bucket left", deleted)
	}
	if b, err := eng.db.meta(cladefsBucketMeta); err != nil || b != "s3://cells" {
		t.Fatalf("recorded bucket = %q (%v), want s3://cells", b, err)
	}

	// On the cluster's bucket, a base held survives the worker's restart.
	vmb.heldBases().hold("cladefs", &projectBase{Ref: cladefs.CellRef{Tenant: 0, Cell: 888, Version: 3}, BaseID: "cladefs-vm-cap-2", BaseKey: baseKey, AutoCaptured: true}, true, true)
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	eng = open()
	defer eng.Close()
	if held, _ := vmb.heldBases().get("cladefs"); held == nil || held.Ref.Cell != 888 {
		t.Fatalf("held after a restart on the same bucket = %+v, want cell 888", held)
	}
}
