package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/update"
	"github.com/semistrict/hotbed/internal/vm"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestVMBaseKeyDecoupledFromGuestdAndInvalidatesOnConfigChange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	guestd := filepath.Join(dir, "hotbed-guestd")
	if err := os.WriteFile(guestd, []byte("guestd-v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := newVMBackend(dir, statedir.VMConfig{
		GuestdBin:  guestd,
		DiskBytes:  64 << 30,
		DNSServers: []string{"1.1.1.1"},
	})
	spec := baseimage.Spec{User: "ramon", UID: 1000, GID: 1000}
	proj := &pb.HostedProject{Name: "cladefs"}

	key1 := b.baseKey(spec)
	recipe1 := projectRecipe(vmFlavor.recipeTag, key1, proj, nil)

	// hotbed-guestd lives on a separate read-only tools disk attached at VM boot,
	// so changing hotbed-guestd bytes must NOT invalidate vmBaseKey or vmProjectRecipe.
	if err := os.WriteFile(guestd, []byte("guestd-v2-with-dev-perms"), 0o755); err != nil {
		t.Fatal(err)
	}
	key2 := b.baseKey(spec)
	recipe2 := projectRecipe(vmFlavor.recipeTag, key2, proj, nil)
	if key2 != key1 {
		t.Fatalf("vmBaseKey changed when hotbed-guestd changed: %q -> %q", key1, key2)
	}
	if recipe2 != recipe1 {
		t.Fatalf("vmProjectRecipe changed when hotbed-guestd changed: %q -> %q", recipe1, recipe2)
	}

	// Changing DNSServers via UpdateConfig must still change vmBaseKey.
	cfg2 := b.configSnapshot()
	cfg2.DNSServers = []string{"8.8.8.8"}
	b.UpdateConfig(cfg2)
	key3 := b.baseKey(spec)
	if key3 == key2 {
		t.Fatalf("vmBaseKey did not change when DNSServers changed: %q", key2)
	}

	// loadCachedBases must index multiple baseimage-*.json files by exact key.
	cacheDir := filepath.Join(dir, "vm-bases")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for k, cell := range map[string]uint64{
		key2:           42,
		"zzzz-old-key": 99,
	} {
		raw, _ := json.Marshal(cladefs.CellRef{RelPath: "baseimages/vm-" + k, Tenant: 0, Cell: cell, Version: 1})
		if err := os.WriteFile(filepath.Join(cacheDir, "baseimage-"+k+".json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b.baseImages = map[string]cladefs.CellRef{}
	b.loadCachedBases()
	if got := b.baseImages[key2]; got.Cell != 42 {
		t.Fatalf("loaded baseImages[%q] = %+v, want cell 42", key2, got)
	}
}

func TestArtifactStoreEnsureAndVerify(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	payload := []byte("fake-vmlinux-with-nested-kvm-enabled")
	payloadSHA := sha256Hex(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/vmlinux":
			_, _ = w.Write(payload)
		case "/corrupt":
			_, _ = w.Write([]byte("corrupted"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	workerDir := filepath.Join(t.TempDir(), "worker")
	if err := os.MkdirAll(workerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := &ArtifactStore{
		WorkerDir:      workerDir,
		DownloadClient: srv.Client(),
	}

	art := &pb.ManagedArtifact{
		Url:     srv.URL + "/vmlinux",
		Sha256:  payloadSHA,
		Version: "cladefs-6.12-kvm",
	}
	p1, err := store.Ensure(context.Background(), artifactKernel, "amd64", art)
	if err != nil {
		t.Fatalf("Ensure kernel: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("downloads = %d, want 1", hits.Load())
	}
	got, err := os.ReadFile(p1)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("read cached kernel = %q (%v), want %q", got, err, payload)
	}
	// Worker dir must be traversable (0111) so VMUser can open vmlinux.
	info, err := os.Stat(workerDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 != 0o111 {
		t.Errorf("workerDir perm = %04o, want execute bits set for VMUser traversal", info.Mode().Perm())
	}
	// Second Ensure must hit cache with zero HTTP downloads.
	p2, err := store.Ensure(context.Background(), artifactKernel, "amd64", art)
	if err != nil || p2 != p1 {
		t.Fatalf("second Ensure = (%q, %v), want (%q, nil)", p2, err, p1)
	}
	if hits.Load() != 1 {
		t.Fatalf("downloads after cache hit = %d, want 1", hits.Load())
	}

	// Corrupted payload must fail SHA-256 verification.
	badArt := &pb.ManagedArtifact{
		Url:    srv.URL + "/corrupt",
		Sha256: sha256Hex([]byte("expected-other-bytes")),
	}
	if _, err := store.Ensure(context.Background(), artifactKernel, "amd64", badArt); err == nil {
		t.Fatal("expected sha256 mismatch error")
	}
}

func TestMergeWorkerConfigAndRequiresRestart(t *testing.T) {
	t.Parallel()
	local := statedir.WorkerConfig{
		ClusterID: "c1",
		User:      "ramon",
		Slice:     "user-1000-hotbed.slice",
		VM: &statedir.VMConfig{
			Enabled:        true,
			Default:        false,
			KernelPath:     "/var/lib/cladefs/vmlinux",
			GuestdBin:      "/usr/local/bin/hotbed-guestd",
			VCPUs:          4,
			MemMiB:         4096,
			DAXWindowBytes: 8 << 30,
			CacheType:      "Unsafe",
		},
	}

	remote := &pb.WorkerConfig{
		DefaultRuntime: proto.String(runtime.KindVM),
		Vm: &pb.WorkerVMConfig{
			Vcpus:          proto.Int32(8),
			MemMib:         proto.Int32(12288),
			NestedKvm:      proto.Bool(true),
			DaxWindowBytes: proto.Uint64(16 << 30),
			Nofile:         proto.Uint64(131072),
		},
	}
	merged := MergeWorkerConfig(local, remote)
	if !merged.VM.Default || merged.VM.VCPUs != 8 || merged.VM.MemMiB != 12288 || !merged.VM.NestedKVM || merged.VM.DAXWindowBytes != 16<<30 || merged.VM.Nofile != 131072 {
		t.Fatalf("merged VM = %+v", merged.VM)
	}
	if merged.VM.KernelPath != "/var/lib/cladefs/vmlinux" {
		t.Fatalf("unset kernelPath was overwritten: %q", merged.VM.KernelPath)
	}
	if RequiresConfigRestart(local, merged) {
		t.Fatal("hot-reloadable VM tuning change should NOT require restart")
	}

	// Structural change (slice or vm.enabled toggle) MUST require restart.
	structural := MergeWorkerConfig(local, &pb.WorkerConfig{
		Slice: proto.String("hotbed.slice"),
	})
	if !RequiresConfigRestart(local, structural) {
		t.Fatal("slice change must require restart")
	}
	vmDisabled := MergeWorkerConfig(local, &pb.WorkerConfig{
		Vm: &pb.WorkerVMConfig{Enabled: proto.Bool(false)},
	})
	if !RequiresConfigRestart(local, vmDisabled) {
		t.Fatal("toggling vm.enabled must require restart")
	}
}

func TestConfigSyncerHotReloadsManagedArtifactsAndRestartsOnStructuralChange(t *testing.T) {
	t.Parallel()
	kernelBytes := []byte("nested-kvm-vmlinux-v2")
	guestdBytes := []byte("hotbed-guestd-with-dev-0666")
	kernelSHA := sha256Hex(kernelBytes)
	guestdSHA := sha256Hex(guestdBytes)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vmlinux":
			_, _ = w.Write(kernelBytes)
		case "/guestd":
			_, _ = w.Write(guestdBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	workerDir := t.TempDir()
	customGuestd := filepath.Join(workerDir, "initial-guestd")
	if err := os.WriteFile(customGuestd, []byte("initial-guestd"), 0o755); err != nil {
		t.Fatal(err)
	}
	local := statedir.WorkerConfig{
		ClusterID: "c1",
		User:      "ramon",
		VM: &statedir.VMConfig{
			Enabled:    true,
			Default:    true,
			KernelPath: "/var/lib/cladefs/vmlinux",
			GuestdBin:  customGuestd,
			VCPUs:      4,
			MemMiB:     4096,
		},
	}

	mgr, err := vm.NewManager(vm.Config{
		RunDir:         filepath.Join(workerDir, "vms"),
		KernelPath:     local.VM.KernelPath,
		GuestdBin:      local.VM.GuestdBin,
		DefaultVCPUs:   4,
		DefaultMemMiB:  4096,
		DisableNetwork: true,
	}, vm.WithVMM(newFakeVMLauncher()))
	if err != nil {
		t.Fatal(err)
	}
	vmb := newVMBackend(workerDir, *local.VM)
	vmb.mgr = mgr
	eng := &Engine{
		cfg:           EngineConfig{VM: vmb},
		freshenBudget: newFreshenBudget(nil, nil),
	}
	artifacts := &ArtifactStore{WorkerDir: workerDir, DownloadClient: srv.Client()}
	syncer := NewConfigSyncer(workerDir, local, nil, local, artifacts)
	syncer.Arch = "amd64"

	// 1. Hot-reloadable update: new vCPUs, managed kernel, Build.guestd, and freshen caps.
	reply := &pb.HeartbeatResponse{
		Build: &pb.Build{
			Number: 178,
			Guestd: &pb.ManagedArtifact{
				Url:     srv.URL + "/guestd",
				Sha256:  guestdSHA,
				Version: "build-178",
			},
		},
		WorkerConfig: &pb.WorkerConfig{
			Revision: 1,
			Vm: &pb.WorkerVMConfig{
				Vcpus:  proto.Int32(8),
				MemMib: proto.Int32(12288),
				Kernels: map[string]*pb.ManagedArtifact{
					"amd64": {
						Url:     srv.URL + "/vmlinux",
						Sha256:  kernelSHA,
						Version: "cladefs-6.12-kvm",
					},
				},
			},
			Freshen: &pb.WorkerFreshenConfig{
				MaxDutyCycle:       proto.Float64(0.10),
				MinIntervalSeconds: proto.Int32(600),
				DisableOptional:    proto.Bool(true),
			},
		},
	}
	if needsRestart := syncer.Reconcile(context.Background(), eng, reply); needsRestart {
		t.Fatal("hot-reloadable config + artifacts should not require restart")
	}
	if gotPol := eng.freshenBudget.currentPolicy(); gotPol.MaxDutyCycle != 0.10 || gotPol.MinInterval != 600*1e9 || !gotPol.DisableOptional {
		t.Fatalf("hot-reloaded freshen policy = %+v, want duty=0.10 minInterval=600s disableOptional=true", gotPol)
	}

	// Verify VMBackend and vm.Manager received the new kernel, guestd, and vCPUs live.
	mc := mgr.Config()
	if mc.DefaultVCPUs != 8 || mc.DefaultMemMiB != 12288 {
		t.Fatalf("VM manager config = %+v, want 8 vcpus / 12288 MiB", mc)
	}
	gotKernel, err := os.ReadFile(mc.KernelPath)
	if err != nil || string(gotKernel) != string(kernelBytes) {
		t.Fatalf("VM manager kernel %q = %q (%v), want %q", mc.KernelPath, gotKernel, err, kernelBytes)
	}
	gotGuestd, err := os.ReadFile(vmb.configSnapshot().GuestdBin)
	if err != nil || string(gotGuestd) != string(guestdBytes) {
		t.Fatalf("VMBackend guestd %q = %q (%v), want %q", vmb.configSnapshot().GuestdBin, gotGuestd, err, guestdBytes)
	}

	// Verify controller-config.json was persisted on disk.
	loaded, err := LoadControllerConfig(workerDir)
	if err != nil || loaded == nil || loaded.GetRevision() != 1 {
		t.Fatalf("LoadControllerConfig = (%+v, %v), want rev 1", loaded, err)
	}

	// 2. Structural change (disabling VM) must request restart.
	reply2 := &pb.HeartbeatResponse{
		WorkerConfig: &pb.WorkerConfig{
			Revision: 2,
			Vm:       &pb.WorkerVMConfig{Enabled: proto.Bool(false)},
		},
	}
	if needsRestart := syncer.Reconcile(context.Background(), eng, reply2); !needsRestart {
		t.Fatal("disabling VM must request worker restart")
	}

	// 3. Follow.restartWhenSafe returns update.ErrRestart when nothing runs.
	f := &Follow{}
	if err := f.restartWhenSafe(nil, "config changed"); !errors.Is(err, update.ErrRestart) {
		t.Fatalf("restartWhenSafe = %v, want update.ErrRestart", err)
	}
}

// board 15023: moving vm.kernels alongside system.cladefsd/firecracker in
// cluster config must NOT switch a Firecracker worker's kernel until
// `hotbed system upgrade` installs the matching cladefsd and Firecracker.
func TestConfigSyncerDefersKernelPinUntilInstalledSystemMatches(t *testing.T) {
	t.Parallel()
	k1 := []byte("vmlinux-v1")
	k2 := []byte("vmlinux-v2")
	cladefsdV1 := []byte("cladefsd-v1")
	cladefsdV2 := []byte("cladefsd-v2")
	fcV1 := []byte("firecracker-v1")
	fcV2 := []byte("firecracker-v2")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/k1":
			_, _ = w.Write(k1)
		case "/k2":
			_, _ = w.Write(k2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	workerDir := t.TempDir()
	cladefsdBin := filepath.Join(workerDir, "cladefsd")
	fcBin := filepath.Join(workerDir, "firecracker")
	if err := os.WriteFile(cladefsdBin, cladefsdV1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fcBin, fcV1, 0o755); err != nil {
		t.Fatal(err)
	}

	local := statedir.WorkerConfig{
		ClusterID: "c1",
		User:      "ramon",
		VM: &statedir.VMConfig{
			Enabled:        true,
			Default:        true,
			KernelPath:     "/var/lib/cladefs/vmlinux",
			FirecrackerBin: fcBin,
		},
	}
	vmb := newVMBackend(workerDir, *local.VM)
	eng := &Engine{cfg: EngineConfig{VM: vmb}, freshenBudget: newFreshenBudget(nil, nil)}
	artifacts := &ArtifactStore{WorkerDir: workerDir, DownloadClient: srv.Client()}
	syncer := NewConfigSyncer(workerDir, local, nil, local, artifacts)
	syncer.Arch = "amd64"

	// 1. Config matches installed v1 -> kernel k1 activates and is persisted.
	cfgV1 := &pb.WorkerConfig{
		Revision: 1,
		Vm: &pb.WorkerVMConfig{
			Kernels: map[string]*pb.ManagedArtifact{
				"amd64": {Url: srv.URL + "/k1", Sha256: sha256Hex(k1), Version: "v1"},
			},
		},
		System: &pb.WorkerSystemConfig{
			CladefsdBin:    proto.String(cladefsdBin),
			FirecrackerBin: proto.String(fcBin),
			Cladefsd:       map[string]*pb.ManagedArtifact{"amd64": {Sha256: sha256Hex(cladefsdV1), Version: "v1"}},
			Firecracker:    map[string]*pb.ManagedArtifact{"amd64": {Sha256: sha256Hex(fcV1), Version: "v1"}},
		},
	}
	syncer.Reconcile(context.Background(), eng, &pb.HeartbeatResponse{WorkerConfig: cfgV1})
	k1Path := vmb.CurrentKernelPath()
	if got, err := os.ReadFile(k1Path); err != nil || string(got) != string(k1) {
		t.Fatalf("initial kernel = %q (%q, %v), want k1", k1Path, got, err)
	}

	// 2. Cluster config moves to v2 while node still runs v1 -> kernel MUST stay k1.
	cfgV2 := &pb.WorkerConfig{
		Revision: 2,
		Vm: &pb.WorkerVMConfig{
			Kernels: map[string]*pb.ManagedArtifact{
				"amd64": {Url: srv.URL + "/k2", Sha256: sha256Hex(k2), Version: "v2"},
			},
		},
		System: &pb.WorkerSystemConfig{
			CladefsdBin:    proto.String(cladefsdBin),
			FirecrackerBin: proto.String(fcBin),
			Cladefsd:       map[string]*pb.ManagedArtifact{"amd64": {Sha256: sha256Hex(cladefsdV2), Version: "v2"}},
			Firecracker:    map[string]*pb.ManagedArtifact{"amd64": {Sha256: sha256Hex(fcV2), Version: "v2"}},
		},
	}
	syncer.Reconcile(context.Background(), eng, &pb.HeartbeatResponse{WorkerConfig: cfgV2})
	if got := vmb.CurrentKernelPath(); got != k1Path {
		t.Fatalf("kernel changed to %q before cladefsd/firecracker upgraded, want %q", got, k1Path)
	}

	// 3. Even if k2 is cached and the worker restarts before system upgrade,
	// ApplyCachedArtifacts keeps k1 (via ActiveKernel) rather than activating k2.
	if _, err := artifacts.Ensure(context.Background(), artifactKernel, "amd64", cfgV2.Vm.Kernels["amd64"]); err != nil {
		t.Fatal(err)
	}
	startupCfg := ApplyCachedArtifacts(artifacts, "amd64", MergeWorkerConfig(local, cfgV2), cfgV2)
	if startupCfg.VM.KernelPath != k1Path {
		t.Fatalf("startup KernelPath = %q before system upgrade, want %q", startupCfg.VM.KernelPath, k1Path)
	}

	// 4. Once cladefsd and Firecracker on disk are upgraded to v2 -> kernel k2 activates.
	if err := os.WriteFile(cladefsdBin, cladefsdV2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fcBin, fcV2, 0o755); err != nil {
		t.Fatal(err)
	}
	syncer.Reconcile(context.Background(), eng, &pb.HeartbeatResponse{WorkerConfig: cfgV2})
	if got, err := os.ReadFile(vmb.CurrentKernelPath()); err != nil || string(got) != string(k2) {
		t.Fatalf("kernel after system upgrade = %q (%q, %v), want k2", vmb.CurrentKernelPath(), got, err)
	}
}

// board 15023 (machined half): a macOS machined worker pins its own paired
// arm64 guest kernel in local VM.KernelPath. Cluster vm.kernels[arm64] updates
// must not overwrite it during startup (ApplyCachedArtifacts) or heartbeats
// (ConfigSyncer.Reconcile).
func TestConfigSyncerKeepsMachinedPairedKernelPath(t *testing.T) {
	t.Parallel()
	remoteKernel := []byte("cluster-arm64-kernel-v2")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(remoteKernel)
	}))
	defer srv.Close()

	workerDir := t.TempDir()
	pairedKernel := filepath.Join(workerDir, "artifacts", "machined-kernels", "cladefs-v1", "Image")
	if err := os.MkdirAll(filepath.Dir(pairedKernel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pairedKernel, []byte("paired-v1-kernel"), 0o644); err != nil {
		t.Fatal(err)
	}

	local := statedir.WorkerConfig{
		ClusterID: "c1",
		User:      "ramon",
		VM: &statedir.VMConfig{
			Enabled:        true,
			Default:        true,
			MachinedSock:   filepath.Join(workerDir, "machined.sock"),
			MachinedImages: filepath.Join(workerDir, "artifacts"),
			MachinedBucket: "s3://cells",
			KernelPath:     pairedKernel,
		},
	}
	remote := &pb.WorkerConfig{
		Revision: 3,
		Vm: &pb.WorkerVMConfig{
			Kernels: map[string]*pb.ManagedArtifact{
				"arm64": {Url: srv.URL + "/Image", Sha256: sha256Hex(remoteKernel), Version: "v2"},
			},
		},
	}
	artifacts := &ArtifactStore{WorkerDir: workerDir, DownloadClient: srv.Client()}
	if _, err := artifacts.Ensure(context.Background(), artifactKernel, "arm64", remote.Vm.Kernels["arm64"]); err != nil {
		t.Fatal(err)
	}

	// Startup cached artifact application keeps the paired kernel.
	startupCfg := ApplyCachedArtifacts(artifacts, "arm64", MergeWorkerConfig(local, remote), remote)
	if startupCfg.VM.KernelPath != pairedKernel {
		t.Fatalf("ApplyCachedArtifacts overwrote machined paired kernel: got %q, want %q", startupCfg.VM.KernelPath, pairedKernel)
	}

	// Heartbeat reconciliation keeps the paired kernel.
	vmb := newVMBackend(workerDir, *local.VM)
	eng := &Engine{cfg: EngineConfig{VM: vmb}, freshenBudget: newFreshenBudget(nil, nil)}
	syncer := NewConfigSyncer(workerDir, local, nil, local, artifacts)
	syncer.Arch = "arm64"
	syncer.Reconcile(context.Background(), eng, &pb.HeartbeatResponse{WorkerConfig: remote})
	if got := vmb.CurrentKernelPath(); got != pairedKernel {
		t.Fatalf("ConfigSyncer.Reconcile overwrote machined paired kernel: got %q, want %q", got, pairedKernel)
	}

	// Legacy machined worker without a local paired kernel still uses cluster vm.kernels.
	legacyLocal := local
	legacyVM := *local.VM
	legacyVM.KernelPath = ""
	legacyLocal.VM = &legacyVM
	legacyStartup := ApplyCachedArtifacts(artifacts, "arm64", MergeWorkerConfig(legacyLocal, remote), remote)
	if legacyStartup.VM.KernelPath == "" || legacyStartup.VM.KernelPath == pairedKernel {
		t.Fatalf("legacy machined startup KernelPath = %q, want cached cluster kernel", legacyStartup.VM.KernelPath)
	}
}

func TestDefaultVMSizeAndHostDefaults(t *testing.T) {
	t.Parallel()
	const GiB = int64(1) << 30
	cases := []struct {
		name          string
		res           *pb.Resources
		onMachined    bool
		wantCPUs      int
		wantMemMiB    int
		wantBudgetMiB int
	}{
		{
			name:          "linux ubu1 16c 18.5G",
			res:           &pb.Resources{Cpus: 16, MemoryBytes: 18*GiB + 512<<20},
			wantCPUs:      16,
			wantMemMiB:    18*1024 + 512,
			wantBudgetMiB: 18*1024 + 512,
		},
		{
			name:          "linux vultr 48c 188.5G uses all 48 vCPUs and caps default RAM at 32G",
			res:           &pb.Resources{Cpus: 48, MemoryBytes: 188*GiB + 512<<20},
			wantCPUs:      48,
			wantMemMiB:    defaultVMMaxMemMiB,
			wantBudgetMiB: 188*1024 + 512,
		},
		{
			name:          "linux 64c 300G caps default RAM at 32G and host budget at Firecracker max",
			res:           &pb.Resources{Cpus: 64, MemoryBytes: 300 * GiB},
			wantCPUs:      64,
			wantMemMiB:    defaultVMMaxMemMiB,
			wantBudgetMiB: vm.MaxFirecrackerMemMiB,
		},
		{
			name:          "linux 96c 300G clamped to Firecracker max 64 vCPUs and 32G default RAM",
			res:           &pb.Resources{Cpus: 96, MemoryBytes: 300 * GiB},
			wantCPUs:      vm.MaxFirecrackerVCPUs,
			wantMemMiB:    defaultVMMaxMemMiB,
			wantBudgetMiB: vm.MaxFirecrackerMemMiB,
		},
		{
			name:          "macOS 11c 18G usable budget (13.5G after 1/4 OS+daemon headroom)",
			res:           &pb.Resources{Cpus: 11, MemoryBytes: darwinUsableMemory(18 * GiB)},
			onMachined:    true,
			wantCPUs:      11,
			wantMemMiB:    13824, // 18 GiB - 4.5 GiB = 13.5 GiB
			wantBudgetMiB: 13824,
		},
		{
			name:          "macOS 15c 48G caps default RAM at 32G while keeping 36G usable host budget",
			res:           &pb.Resources{Cpus: 15, MemoryBytes: darwinUsableMemory(48 * GiB)},
			onMachined:    true,
			wantCPUs:      15,
			wantMemMiB:    defaultVMMaxMemMiB,
			wantBudgetMiB: 36 * 1024, // 48 GiB - 12 GiB = 36 GiB
		},
		{
			name:          "macOS 8G caps headroom at half (4G usable)",
			res:           &pb.Resources{Cpus: 8, MemoryBytes: darwinUsableMemory(8 * GiB)},
			onMachined:    true,
			wantCPUs:      8,
			wantMemMiB:    4 * 1024,
			wantBudgetMiB: 4 * 1024,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotCPUs, gotMem := defaultVMSize(tc.res, tc.onMachined)
			if gotCPUs != tc.wantCPUs || gotMem != tc.wantMemMiB {
				t.Fatalf("defaultVMSize = (%d, %d MiB), want (%d, %d MiB)", gotCPUs, gotMem, tc.wantCPUs, tc.wantMemMiB)
			}
			if gotBudget := hostVMMemoryBudgetMiB(tc.res, tc.onMachined); gotBudget != tc.wantBudgetMiB {
				t.Fatalf("hostVMMemoryBudgetMiB = %d MiB, want %d MiB", gotBudget, tc.wantBudgetMiB)
			}
		})
	}

	workerDir := t.TempDir()
	mgr, err := vm.NewManager(vm.Config{
		RunDir:         filepath.Join(workerDir, "vms"),
		DisableNetwork: true,
	}, vm.WithVMM(newFakeVMLauncher()))
	if err != nil {
		t.Fatal(err)
	}
	vmb := newVMBackend(workerDir, statedir.VMConfig{Enabled: true, Default: true})
	vmb.mgr = mgr
	vmb.SetHostDefaults(32, defaultVMMaxMemMiB)
	if got := vmb.EffectiveMemMiB(); got != defaultVMMaxMemMiB {
		t.Fatalf("EffectiveMemMiB = %d, want %d", got, defaultVMMaxMemMiB)
	}
	mc := mgr.Config()
	if mc.DefaultVCPUs != 32 || mc.DefaultMemMiB != defaultVMMaxMemMiB {
		t.Fatalf("default VM config = (%d, %d MiB), want (32, %d MiB)", mc.DefaultVCPUs, mc.DefaultMemMiB, defaultVMMaxMemMiB)
	}

	// Hot-reloading config with unset vcpus/mem keeps host defaults.
	vmb.UpdateConfig(statedir.VMConfig{Enabled: true, Default: true})
	mc = mgr.Config()
	if mc.DefaultVCPUs != 32 || mc.DefaultMemMiB != defaultVMMaxMemMiB {
		t.Fatalf("after empty UpdateConfig = (%d, %d MiB), want (32, %d MiB)", mc.DefaultVCPUs, mc.DefaultMemMiB, defaultVMMaxMemMiB)
	}

	// Explicit per-node override (e.g. vm1 vcpus=6, mem_mib=65536) takes precedence over host defaults.
	vmb.UpdateConfig(statedir.VMConfig{Enabled: true, Default: true, VCPUs: 6, MemMiB: 65536})
	mc = mgr.Config()
	if mc.DefaultVCPUs != 6 || mc.DefaultMemMiB != 65536 {
		t.Fatalf("after override UpdateConfig = (%d, %d MiB), want (6, 65536 MiB)", mc.DefaultVCPUs, mc.DefaultMemMiB)
	}
}

func TestVMMemoryAutoScaling(t *testing.T) {
	t.Parallel()
	const GiB = int64(1) << 30
	const hostMaxMiB = 168 * 1024 // ~vultr-ord-b92f usable RAM

	cases := []struct {
		name       string
		explicit   int64
		need       int64
		defaultMiB int
		maxMiB     int
		wantMiB    int
	}{
		{name: "no estimate uses default 32G", defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 0},
		{name: "4G estimate stays on default 32G", need: 4 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 0},
		{name: "22G estimate stays on default 32G", need: 22 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 0},
		{name: "24G estimate fits in 32G with 8G headroom", need: 24 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 0},
		{name: "25G estimate scales up to 40G bucket", need: 25 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 40 * 1024},
		{name: "32G estimate scales up to 40G bucket", need: 32 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 40 * 1024},
		{name: "40G estimate scales up to 48G bucket", need: 40 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 48 * 1024},
		{name: "48G estimate scales up to 64G bucket", need: 48 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 64 * 1024},
		{name: "150G estimate clamps at host usable RAM", need: 150 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: hostMaxMiB},
		{name: "small host default==max never scales", need: 16 * GiB, defaultMiB: 18 * 1024, maxMiB: 18 * 1024, wantMiB: 0},
		{name: "explicit --vm-mem below default honored verbatim", explicit: 16 * GiB, need: 40 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 16 * 1024},
		{name: "explicit --vm-mem above default honored verbatim", explicit: 96 * GiB, need: 4 * GiB, defaultMiB: defaultVMMaxMemMiB, maxMiB: hostMaxMiB, wantMiB: 96 * 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := scaledVMMemMiB(tc.explicit, tc.need, tc.defaultMiB, tc.maxMiB); got != tc.wantMiB {
				t.Fatalf("scaledVMMemMiB(%d, %d, %d, %d) = %d MiB, want %d MiB",
					tc.explicit, tc.need, tc.defaultMiB, tc.maxMiB, got, tc.wantMiB)
			}
		})
	}

	// Verify Engine.vmBoot, HOTBED_MEMORY_BYTES (command & shell), and
	// Engine.workspaceInitVMBoot all agree on the scaled VM size.
	e, _, _, _ := parkEngine(t)
	vmb := &VMBackend{}
	vmb.SetHostDefaults(48, defaultVMMaxMemMiB)
	e.mu.Lock()
	e.cfg.VM = vmb
	runInVMs(t, e)
	e.resources.Os = "linux"
	e.resources.Cpus = 48
	e.resources.MemoryBytes = 168 * GiB
	e.vmWorkspaces.Store("ws-scale", struct{}{})

	smallCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id: "c-small", WorkspaceId: "ws-scale", Kind: "test", Args: []string{"true"},
			Estimate: &pb.CommandEstimate{MemoryBytes: 16 * GiB},
		},
		Dir: WorkPath,
	})
	if got := e.vmBoot(smallCmd); got.MemMiB != 0 {
		e.mu.Unlock()
		t.Fatalf("vmBoot(16G estimate) = %+v, want MemMiB 0 (default 32G)", got)
	}
	smallSpec, err := e.guestSpec(smallCmd)
	if err != nil {
		e.mu.Unlock()
		t.Fatalf("guestSpec(small): %v", err)
	}
	if got, want := envValue(smallSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(32*GiB, 10); got != want {
		e.mu.Unlock()
		t.Fatalf("small HOTBED_MEMORY_BYTES = %q, want %q (32 GiB default)", got, want)
	}

	bigCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id: "c-big", WorkspaceId: "ws-scale", Kind: "test", Args: []string{"true"},
			Estimate: &pb.CommandEstimate{MemoryBytes: 40 * GiB},
		},
		Dir: WorkPath,
	})
	if got := e.vmBoot(bigCmd); got.MemMiB != 48*1024 {
		e.mu.Unlock()
		t.Fatalf("vmBoot(40G estimate) = %+v, want MemMiB %d (48 GiB)", got, 48*1024)
	}
	bigSpec, err := e.guestSpec(bigCmd)
	if err != nil {
		e.mu.Unlock()
		t.Fatalf("guestSpec(big): %v", err)
	}
	if got, want := envValue(bigSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(48*GiB, 10); got != want {
		e.mu.Unlock()
		t.Fatalf("scaled HOTBED_MEMORY_BYTES = %q, want %q (48 GiB)", got, want)
	}

	// Shells opened inside an already-booted scaled VM inherit its guest RAM budget.
	scaledWS := &workspace{
		rec:    &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "ws-scale", SessionId: "s1"}},
		vmBoot: e.vmBoot(bigCmd),
	}
	shSpec := e.guestShellSpec(scaledWS, "", []string{"bash"}, nil, nil, false)
	e.mu.Unlock()
	if got, want := envValue(shSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(48*GiB, 10); got != want {
		t.Fatalf("scaled shell HOTBED_MEMORY_BYTES = %q, want %q (48 GiB)", got, want)
	}

	// CreateWorkspace with a 40G placement estimate boots once at 48 GiB (no double-boot).
	initBoot, skipBoot := e.workspaceInitVMBoot(&pb.CreateWorkspaceRequest{
		Placement: &pb.Placement{MemoryEstimateBytes: 40 * GiB},
	})
	if skipBoot || initBoot.MemMiB != 48*1024 {
		t.Fatalf("workspaceInitVMBoot(40G estimate) = (%+v, %v), want (MemMiB=49152, false)", initBoot, skipBoot)
	}
}

func TestFileMatchesSHA256StatCache(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "binary")
	v1 := []byte("alpha-binary-payload-v1")
	v2 := []byte("bravo-binary-payload-v2") // identical length to v1
	sum1 := sha256Hex(v1)
	sum2 := sha256Hex(v2)

	if err := os.WriteFile(p, v1, 0o755); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(p, t0, t0); err != nil {
		t.Fatal(err)
	}

	var hashes int
	prev := onFileSHA256Computed
	onFileSHA256Computed = func(path string) {
		if path == p {
			hashes++
		}
	}
	t.Cleanup(func() { onFileSHA256Computed = prev })

	// First check computes SHA-256; second check on unchanged file hits stat cache.
	if ok, err := fileMatchesSHA256(p, sum1); err != nil || !ok {
		t.Fatalf("first check = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := fileMatchesSHA256(p, sum1); err != nil || !ok {
		t.Fatalf("cached check = (%v, %v), want (true, nil)", ok, err)
	}
	if hashes != 1 {
		t.Fatalf("hashes after cached check = %d, want 1", hashes)
	}

	// Atomic rename with identical size AND identical mtime must invalidate via inode.
	tmp := filepath.Join(dir, "binary.tmp")
	if err := os.WriteFile(tmp, v2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, t0, t0); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	if ok, err := fileMatchesSHA256(p, sum1); err != nil || ok {
		t.Fatalf("after atomic replace with v2: match sum1 = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := fileMatchesSHA256(p, sum2); err != nil || !ok {
		t.Fatalf("after atomic replace with v2: match sum2 = (%v, %v), want (true, nil)", ok, err)
	}
	if hashes != 2 {
		t.Fatalf("hashes after atomic replace = %d, want 2", hashes)
	}
}

func TestNestedKVMHeartbeatFollowsWorkerConfig(t *testing.T) {
	t.Parallel()
	if goruntime.GOOS != "linux" || goruntime.GOARCH != "amd64" {
		t.Skip("Linux amd64 only")
	}
	b, _ := newTestVMBackend(t, newStrictVMCladefsClient(), newFakeVMLauncher())
	units := &fake.Units{}
	t.Cleanup(units.Close)
	e, err := NewEngine(t.Context(), EngineConfig{Dir: t.TempDir(), NodeID: "test", Host: "vm-test", ControllerNodeID: "controller", Store: &fake.Store{Root: t.TempDir()}, VM: b, Units: units, System: fake.NewSystem()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	for _, enabled := range []bool{false, true, false} {
		e.ApplyWorkerConfig(statedir.WorkerConfig{VM: &statedir.VMConfig{NestedKVM: enabled}})
		caps := e.Heartbeat("cluster").Resources.Capabilities
		if slices.Contains(caps, CapGuestKVM) != enabled {
			t.Fatalf("nestedKvm=%v, capabilities %v", enabled, caps)
		}
	}
}

func TestConfigSyncerSyncsManagedFalsimBPFToolchain(t *testing.T) {
	t.Parallel()
	if goruntime.GOOS != "linux" {
		t.Skip("managed falsim sync runs on Linux workers")
	}
	tcTar := buildTestTarGz(t, []testTarEntry{
		{name: "bin/cargo", body: "#!/bin/sh\n", mode: 0o755},
		{name: "bin/rustc", body: "#!/bin/sh\n", mode: 0o755},
		{name: "bin/bpf-linker", body: "#!/bin/sh\n", mode: 0o755},
		{name: "vendor/aya-ebpf/Cargo.toml", body: "[package]\n", mode: 0o644},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tc.tar.gz" {
			_, _ = w.Write(tcTar)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	workerDir := t.TempDir()
	local := statedir.WorkerConfig{ClusterID: "c1", User: "ramon"}
	artifacts := &ArtifactStore{WorkerDir: workerDir, DownloadClient: srv.Client()}
	syncer := NewConfigSyncer(workerDir, local, nil, local, artifacts)
	syncer.Arch = "amd64"
	eng := &Engine{
		cfg: EngineConfig{
			Dir:               workerDir,
			Store:             &fake.Store{Root: t.TempDir()},
			Artifacts:         artifacts,
			SystemUpgradeArch: "amd64",
			FalsimRunner:      &fakeFalsimRunner{},
		},
		resources: &pb.Resources{Arch: "amd64", MemoryBytes: 16 << 30},
	}

	reply := &pb.HeartbeatResponse{
		WorkerConfig: &pb.WorkerConfig{
			Revision: 1,
			System: &pb.WorkerSystemConfig{
				FalsimBpfToolchain: map[string]*pb.ManagedArtifact{
					"amd64": {
						Url:     srv.URL + "/tc.tar.gz",
						Sha256:  sha256Hex(tcTar),
						Version: "v0.11.0",
					},
				},
			},
		},
	}
	if restart := syncer.Reconcile(t.Context(), eng, reply); restart {
		t.Fatal("managed BPF toolchain sync must not require worker restart")
	}
	if !hasCap(eng.Heartbeat("c1").GetResources().GetCapabilities(), CapFalsimEbpfRust) {
		t.Fatalf("expected %s after config sync", CapFalsimEbpfRust)
	}
	if artifacts.ActivePath(artifactFalsimBPFToolchain, "amd64") == "" {
		t.Fatal("expected persisted active BPF toolchain path after config sync")
	}

	// Clearing system.falsim_bpf_toolchain withdraws the capability and active marker.
	clearReply := &pb.HeartbeatResponse{
		WorkerConfig: &pb.WorkerConfig{
			Revision: 2,
			System:   &pb.WorkerSystemConfig{},
		},
	}
	syncer.Reconcile(t.Context(), eng, clearReply)
	if hasCap(eng.Heartbeat("c1").GetResources().GetCapabilities(), CapFalsimEbpfRust) {
		t.Fatalf("did not expect %s after clearing config", CapFalsimEbpfRust)
	}
	if artifacts.ActivePath(artifactFalsimBPFToolchain, "amd64") != "" {
		t.Fatal("expected active BPF toolchain path cleared")
	}
}
