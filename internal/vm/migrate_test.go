package vm

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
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
	onServe func(cellID, socketPath string, deadline time.Duration) error
}

func (f *fakeMemMigrator) CreateMemoryCell(_ context.Context, _ uint64) (string, error) {
	return "1/77", nil
}

func (f *fakeMemMigrator) ServeMemoryCell(_ context.Context, cellID, socketPath string, deadline time.Duration) error {
	f.mu.Lock()
	f.served = append(f.served, cellID+"@"+socketPath)
	hook := f.onServe
	f.mu.Unlock()
	if hook != nil {
		return hook(cellID, socketPath, deadline)
	}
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

func TestManagerLiveMigrationFreezeAbortAndRestore(t *testing.T) {
	ctx := t.Context()
	runDir := shortSockDir(t)
	images := t.TempDir()
	sockDir := shortSockDir(t)
	kernelPath := filepath.Join(images, "vmlinux")
	guestdPath := filepath.Join(images, "hotbed-guestd")
	writeTestFile(t, kernelPath, "fake-kernel")
	writeTestFile(t, guestdPath, "fake-guestd")

	// Start a real in-process guestd server for health checks.
	ctrlSock := filepath.Join(shortSockDir(t), "ctrl.sock")
	ln, err := net.Listen("unix", ctrlSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeControl(ctx, ln) }()
	dialer := func(_ string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrlSock})
	}

	memStore := &fakeMemMigrator{}
	srcClient := newFakeMachinedClient()
	srcVMM := NewMachined(srcClient, images, WithMachinedGOOS("linux"), WithMachinedMemoryCells(memStore, sockDir))
	m, err := NewManager(Config{
		RunDir:      runDir,
		KernelPath:  kernelPath,
		GuestdBin:   guestdPath,
		CPUTemplate: "T2A",
	}, WithVMM(srcVMM), WithDialerFactory(dialer))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if !m.SupportsLiveMigration() {
		t.Fatal("SupportsLiveMigration() = false, want true")
	}

	if _, err := m.Start(ctx, LaunchSpec{ID: "ws-mig", CellHostPath: "1/50", VCPUs: 2, MemMiB: 1024}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 1. PromoteMemoryCell + PreCopySnapshot + SyncMemoryCell
	if err := m.PromoteMemoryCell(ctx, "ws-mig", 10); err != nil {
		t.Fatalf("PromoteMemoryCell: %v", err)
	}
	mem, err := m.PreCopySnapshot(ctx, "ws-mig")
	if err != nil {
		t.Fatalf("PreCopySnapshot: %v", err)
	}
	if mem.Tenant != 1 || mem.Cell != 77 || mem.Version != 5 {
		t.Fatalf("PreCopySnapshot mem = %+v, want 1/77@5", mem)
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

	// 2. FreezeForMigration + AbortFrozenMigration
	frozen, inst, err := m.FreezeForMigration(ctx, "ws-mig")
	if err != nil {
		t.Fatalf("FreezeForMigration: %v", err)
	}
	gotState, gotMeta := unpackMachinedSnapshot(frozen.VMStateBytes)
	if string(gotState) != "fake-machined-vmstate" || string(gotMeta) != `{"version":1,"cpu_fingerprint":"test-fp"}` {
		t.Fatalf("unpacked snapshot = (%q, %q)", string(gotState), string(gotMeta))
	}
	if entries, _ := filepath.Glob(filepath.Join(sockDir, "*machined-meta*")); len(entries) != 0 {
		t.Fatalf("leaked snapshot metadata files in %s: %v", sockDir, entries)
	}
	if inst.VCPUs != 2 || inst.MemMiB != 1024 {
		t.Fatalf("frozen inst = (%d, %d), want (2, 1024)", inst.VCPUs, inst.MemMiB)
	}
	if err := m.AbortFrozenMigration(ctx, "ws-mig"); err != nil {
		t.Fatalf("AbortFrozenMigration: %v", err)
	}
	wantCalls := []string{
		"DeleteMachine:hotbed-vm-ws-mig",
		"CreateMachine:hotbed-vm-ws-mig",
		"StartMachine:hotbed-vm-ws-mig",
		"PauseMachine:hotbed-vm-ws-mig",
		"SnapshotMachine:hotbed-vm-ws-mig",
		"ResumeMachine:hotbed-vm-ws-mig",
		"PauseMachine:hotbed-vm-ws-mig",
		"SnapshotMachine:hotbed-vm-ws-mig",
		"ReleaseMachineCells:hotbed-vm-ws-mig",
		"ReopenMachineCells:hotbed-vm-ws-mig",
		"ResumeMachine:hotbed-vm-ws-mig",
	}
	if !slices.Equal(srcClient.calls, wantCalls) {
		t.Fatalf("src machined calls =\n%v\nwant =\n%v", srcClient.calls, wantCalls)
	}

	// 3. RestoreMigratedVM on target machined
	dstClient := newFakeMachinedClient()
	dstMem := &fakeMemMigrator{}
	dstSockDir := shortSockDir(t)
	dstVMM := NewMachined(dstClient, images, WithMachinedGOOS("linux"), WithMachinedMemoryCells(dstMem, dstSockDir))
	dstMgr, err := NewManager(Config{
		RunDir:     shortSockDir(t),
		KernelPath: kernelPath,
		GuestdBin:  guestdPath,
	}, WithVMM(dstVMM), WithDialerFactory(dialer))
	if err != nil {
		t.Fatalf("NewManager target: %v", err)
	}

	restored, err := dstMgr.RestoreMigratedVM(ctx, RestoreSpec{
		ID:           "ws-mig",
		CellHostPath: cladefs.FormatCellID(1, 50),
		VMStateBytes: frozen.VMStateBytes,
		MemTenant:    1,
		MemCell:      77,
		MemVersion:   5,
		VCPUs:        2,
		MemMiB:       1024,
		CPUTemplate:  "T2A",
	})
	if err != nil {
		t.Fatalf("RestoreMigratedVM: %v", err)
	}
	if restored.MemoryCell != "1/177" || restored.VCPUs != 2 || restored.MemMiB != 1024 {
		t.Fatalf("restored = %+v", restored)
	}
	if len(dstClient.restoreReqs) != 1 {
		t.Fatalf("restoreReqs = %d, want 1", len(dstClient.restoreReqs))
	}
	rreq := dstClient.restoreReqs[0]
	if !rreq.GetResume() || rreq.GetRoot().GetTenant() != 1 || rreq.GetRoot().GetCell() != 50 || rreq.GetMemoryBackendSocket() == "" {
		t.Fatalf("RestoreMachineRequest = %+v", rreq)
	}
	if !slices.Equal(rreq.GetVsockListenPorts(), guestd.HostBridgePorts()) {
		t.Fatalf("RestoreMachineRequest.VsockListenPorts = %v, want %v", rreq.GetVsockListenPorts(), guestd.HostBridgePorts())
	}
	if entries, _ := filepath.Glob(filepath.Join(dstSockDir, "*machined-meta*")); len(entries) != 0 {
		t.Fatalf("leaked restore metadata files in %s: %v", dstSockDir, entries)
	}

	// 4. KillMigratedVM tears down source VM and deletes its memory cell.
	if err := m.KillMigratedVM(ctx, "ws-mig"); err != nil {
		t.Fatalf("KillMigratedVM: %v", err)
	}
	if m.Get("ws-mig") != nil {
		t.Fatal("source VM still tracked after KillMigratedVM")
	}
	if !slices.Equal(memStore.deleted, []string{"1/77"}) {
		t.Fatalf("deleted source memory cells = %v, want [1/77]", memStore.deleted)
	}
}

func TestMachinedWithoutMemoryCellsReportsNoLiveMigration(t *testing.T) {
	fc := newFakeMachinedClient()
	vmm := NewMachined(fc, t.TempDir(), WithMachinedGOOS("linux"))
	m, err := NewManager(Config{RunDir: t.TempDir()}, WithVMM(vmm))
	if err != nil {
		t.Fatal(err)
	}
	if m.SupportsLiveMigration() {
		t.Fatal("SupportsLiveMigration() = true without MemoryCellMigrator, want false")
	}
}
