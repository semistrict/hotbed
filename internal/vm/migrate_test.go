package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/guestd"
)

type fakeMemMigrator struct {
	mu       sync.Mutex
	promoted []struct {
		cellID string
		token  uint64
	}
	synced []string
	forked []struct {
		tenant  uint64
		cell    uint64
		version uint64
	}
	served  []string
	deleted []string
}

func (f *fakeMemMigrator) CreateMemoryCell(_ context.Context, _ uint64) (string, error) {
	return "1/77", nil
}

func (f *fakeMemMigrator) ServeMemoryCell(_ context.Context, cellID, socketPath string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.served = append(f.served, cellID+"@"+socketPath)
	return nil
}

func (f *fakeMemMigrator) DeleteMemoryCell(_ context.Context, cellID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, cellID)
	return nil
}

func (f *fakeMemMigrator) PromoteMemoryCell(_ context.Context, cellID string, token uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.promoted = append(f.promoted, struct {
		cellID string
		token  uint64
	}{cellID, token})
	return nil
}

func (f *fakeMemMigrator) SyncMemoryCell(_ context.Context, cellID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced = append(f.synced, cellID)
	return nil
}

func (f *fakeMemMigrator) ForkMemoryVersion(_ context.Context, tenant, cell, version uint64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forked = append(f.forked, struct {
		tenant  uint64
		cell    uint64
		version uint64
	}{tenant, cell, version})
	return fmt.Sprintf("%d/%d", tenant, cell+100), nil
}

type fakeFCState struct {
	mu            sync.Mutex
	calls         []string
	vmStates      []string
	cladefsStates []string
	snapReqs      []map[string]any
	loadReqs      []map[string]any
}

func startFakeFCServer(t *testing.T, sock string) *fakeFCState {
	t.Helper()
	st := &fakeFCState{}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		st.mu.Lock()
		st.calls = append(st.calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"state":"Running"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/vm":
			st.vmStates = append(st.vmStates, body["state"].(string))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/cladefs/"):
			st.cladefsStates = append(st.cladefsStates, r.URL.Path+"="+body["state"].(string))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut && r.URL.Path == "/snapshot/create":
			snapPath := body["snapshot_path"].(string)
			_ = os.WriteFile(snapPath, []byte("fake-vmstate-bytes"), 0o600)
			st.snapReqs = append(st.snapReqs, body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"tenant":1,"cell":77,"version":5}`))
		case r.Method == http.MethodPut && r.URL.Path == "/snapshot/load":
			st.loadReqs = append(st.loadReqs, body)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		st.mu.Unlock()
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return st
}

func TestManagerLiveMigrationFreezeAbortAndRestore(t *testing.T) {
	ctx := t.Context()
	runDir := shortSockDir(t)
	vmDir := filepath.Join(runDir, "ws-mig")
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	apiSock := filepath.Join(vmDir, "api.sock")
	fcState := startFakeFCServer(t, apiSock)

	memStore := &fakeMemMigrator{}
	launcher := newFakeLauncher()
	m, err := NewManager(Config{
		RunDir:         runDir,
		FirecrackerBin: filepath.Join(runDir, "missing-fc"), // absent binary -> test mode
		CPUTemplate:    "T2A",
	}, WithLauncher(launcher), WithMemoryCells(memStore))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if !m.SupportsLiveMigration() {
		t.Fatal("SupportsLiveMigration() = false, want true")
	}

	// Seed a running instance in Manager.
	inst := &Instance{
		ID:          "ws-mig",
		UnitName:    "hotbed-vm-ws-mig.service",
		Dir:         vmDir,
		ConsoleLog:  filepath.Join(vmDir, "console.log"),
		APISock:     apiSock,
		VsockUDS:    filepath.Join(vmDir, "vsock.sock"),
		MemoryCell:  "1/77",
		VCPUs:       2,
		MemMiB:      1024,
		CPUTemplate: "T2A",
		Net: NetAlloc{
			TAPName:   "hbtap1",
			GatewayIP: "10.200.0.9",
			GuestIP:   "10.200.0.10",
			Netmask:   "255.255.255.252",
			GuestMAC:  "02:fc:00:00:00:0a",
		},
	}
	m.mu.Lock()
	m.instances["ws-mig"] = inst
	m.mu.Unlock()

	// 1. PromoteMemoryCell + PreCopySnapshot + SyncMemoryCell
	if err := m.PromoteMemoryCell(ctx, "ws-mig", 10); err != nil {
		t.Fatalf("PromoteMemoryCell: %v", err)
	}
	if _, err := m.PreCopySnapshot(ctx, "ws-mig"); err != nil {
		t.Fatalf("PreCopySnapshot: %v", err)
	}
	if err := m.SyncMemoryCell(ctx, "ws-mig"); err != nil {
		t.Fatalf("SyncMemoryCell: %v", err)
	}
	if len(memStore.promoted) != 1 || memStore.promoted[0].cellID != "1/77" || memStore.promoted[0].token != 10 {
		t.Fatalf("promoted = %+v, want 1/77 token 10", memStore.promoted)
	}
	if len(memStore.synced) != 1 || memStore.synced[0] != "1/77" {
		t.Fatalf("synced = %+v, want [1/77]", memStore.synced)
	}

	// 2. FreezeForMigration pauses VM, snapshots, and releases rootfs.
	frozen, gotInst, err := m.FreezeForMigration(ctx, "ws-mig")
	if err != nil {
		t.Fatalf("FreezeForMigration: %v", err)
	}
	if gotInst.ID != "ws-mig" {
		t.Fatalf("gotInst.ID = %q, want ws-mig", gotInst.ID)
	}
	if string(frozen.VMStateBytes) != "fake-vmstate-bytes" {
		t.Fatalf("VMStateBytes = %q, want fake-vmstate-bytes", string(frozen.VMStateBytes))
	}
	if frozen.Memory.Tenant != 1 || frozen.Memory.Cell != 77 || frozen.Memory.Version != 5 {
		t.Fatalf("frozen.Memory = %+v, want {1 77 5}", frozen.Memory)
	}

	// 3. AbortFrozenMigration reopens rootfs and resumes VM.
	if err := m.AbortFrozenMigration(ctx, "ws-mig"); err != nil {
		t.Fatalf("AbortFrozenMigration: %v", err)
	}
	fcState.mu.Lock()
	gotStates := append([]string(nil), fcState.vmStates...)
	gotCladefs := append([]string(nil), fcState.cladefsStates...)
	fcState.mu.Unlock()
	// PreCopy: Paused -> Resumed; Freeze: Paused; Abort: Resumed
	if len(gotStates) != 4 || gotStates[0] != "Paused" || gotStates[1] != "Resumed" || gotStates[2] != "Paused" || gotStates[3] != "Resumed" {
		t.Fatalf("vmStates = %v, want [Paused Resumed Paused Resumed]", gotStates)
	}
	if len(gotCladefs) != 2 || gotCladefs[0] != "/cladefs/rootfs=Released" || gotCladefs[1] != "/cladefs/rootfs=Open" {
		t.Fatalf("cladefsStates = %v, want [Released Open]", gotCladefs)
	}

	// 4. RestoreMigratedVM on a target Manager forks memory, serves memory, calls
	//    /snapshot/load, and dials guestd cleanly.
	dstRunDir := shortSockDir(t)
	dstLauncher := newFakeLauncher()
	dstMem := &fakeMemMigrator{}
	var dstFCState *fakeFCState
	dstLauncher.onStart = func(spec ProcessSpec) error {
		for i, a := range spec.Args {
			if a == "--api-sock" && i+1 < len(spec.Args) {
				dstFCState = startFakeFCServer(t, spec.Args[i+1])
			}
		}
		return nil
	}

	gsSock := filepath.Join(shortSockDir(t), "guestd.sock")
	gsLn, err := net.Listen("unix", gsSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gsLn.Close() })
	gs, err := guestd.NewServer(guestd.ServerConfig{
		WorkDir:  t.TempDir(),
		StateDir: t.TempDir(),
		RunDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("guestd.NewServer: %v", err)
	}
	ghs := &http.Server{Handler: gs.Handler()}
	go func() { _ = ghs.Serve(gsLn) }()
	t.Cleanup(func() { _ = ghs.Close() })

	dstMgr, err := NewManager(Config{
		RunDir:         dstRunDir,
		FirecrackerBin: filepath.Join(dstRunDir, "missing-fc"),
		DisableNetwork: true,
	},
		WithLauncher(dstLauncher),
		WithMemoryCells(dstMem),
		WithDialerFactory(func(_ string) guestd.DialFunc {
			return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: gsSock})
		}),
	)
	if err != nil {
		t.Fatalf("dst NewManager: %v", err)
	}

	restored, err := dstMgr.RestoreMigratedVM(ctx, RestoreSpec{
		ID:            "ws-mig",
		CellHostPath:  "1/99",
		CladefsVMSock: filepath.Join(dstRunDir, "vm.sock"),
		VMStateBytes:  frozen.VMStateBytes,
		MemTenant:     frozen.Memory.Tenant,
		MemCell:       frozen.Memory.Cell,
		MemVersion:    frozen.Memory.Version,
		VCPUs:         2,
		MemMiB:        1024,
		CPUTemplate:   "T2A",
		DisableNet:    true,
	})
	if err != nil {
		t.Fatalf("RestoreMigratedVM: %v", err)
	}
	if restored.MemoryCell != "1/177" {
		t.Fatalf("restored.MemoryCell = %q, want 1/177", restored.MemoryCell)
	}
	if len(dstMem.forked) != 1 || dstMem.forked[0].cell != 77 || dstMem.forked[0].version != 5 {
		t.Fatalf("dstMem.forked = %+v, want cell 77 version 5", dstMem.forked)
	}
	if dstFCState == nil || len(dstFCState.loadReqs) != 1 {
		t.Fatalf("expected 1 /snapshot/load call on target Firecracker, got %+v", dstFCState)
	}
}
