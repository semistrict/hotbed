package worker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// diskEngine is an engine on a disk of size bytes, free of them free, as it
// measured them.
func diskEngine(t *testing.T, size, free int64) (*Engine, *fake.Store) {
	t.Helper()
	store := &fake.Store{Root: t.TempDir()}
	store.SetSpace(size, free)
	units := &fake.Units{}
	t.Cleanup(units.Close)
	e, err := NewEngine(t.Context(), EngineConfig{
		Dir: t.TempDir(), NodeID: "n", Host: "mac",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: fake.NewSystem(),
		AllowLocalRepos: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	e.MeasureDisk(t.Context())
	return e, store
}

// writeFile makes the file name of n bytes in the store's volume vol.
func writeFile(t *testing.T, store *fake.Store, vol, name string, n int) {
	t.Helper()
	p := filepath.Join(store.Path(vol), name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// sparseFile makes the file name in the store's volume vol, n bytes long
// with none of them written: the fake store counts its length.
func sparseFile(t *testing.T, store *fake.Store, vol, name string, n int64) {
	t.Helper()
	p := filepath.Join(store.Path(vol), name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(n); err != nil {
		t.Fatal(err)
	}
}

// A node refuses a new workspace it has not the disk for (issues 42, 44):
// its free disk, less the 5% it keeps free and what it keeps for its other
// workspaces to grow into, must hold what the new one is expected to need.
// It says NODES_BUSY, so the controller places the run elsewhere rather
// than leave it to wait here for disk until the queue limit cancels it, or
// start a build that runs out of disk midway. A node under its disk hold
// refuses even one that says nothing of its need.
func TestANodeRefusesAWorkspaceItHasNoDiskFor(t *testing.T) {
	t.Parallel()
	e, store := diskEngine(t, 100<<30, 40<<30) // keeps 5 GiB free
	// Made to need 30 GiB, holding 10 GiB of it so far: 20 GiB kept for it.
	sparseFile(t, store, "ws/a", "target/big", 10<<30)
	e.mu.Lock()
	e.workspaces["a"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace:        &pb.Workspace{Id: "a", Project: "app", State: idle},
		Volume:           "ws/a",
		DiskReserveBytes: 30 << 30,
	}}
	// Released ones keep nothing.
	e.workspaces["gone"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace:        &pb.Workspace{Id: "gone", Project: "app", State: released},
		DiskReserveBytes: 50 << 30,
	}}
	e.mu.Unlock()
	e.MeasureDisk(t.Context())
	proj := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: initTestOriginRepo(t)}}}

	_, err := e.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "b", Project: proj, Agent: "a", DiskReserveBytes: 16 << 30})
	want := "NODES_BUSY: too little disk for a new workspace: 40.0 GiB free, of which it keeps 5.0 GiB free, and it keeps 20.0 GiB for its workspaces to grow into; the new one is expected to need 16.0 GiB"
	if err == nil || err.Error() != want {
		t.Fatalf("CreateWorkspace needing 16 GiB of the 15 GiB room: %v, want %s", err, want)
	}
	var ae *api.Error
	if !errors.As(err, &ae) || !ae.Retryable {
		t.Errorf("the refusal %v is not retryable", err)
	}
	if _, ok := e.workspaces["b"]; ok {
		t.Error("the refused workspace was kept")
	}

	if _, err := e.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "c", Project: proj, Agent: "a", DiskReserveBytes: 15 << 30}); err != nil {
		t.Fatalf("CreateWorkspace needing the 15 GiB room: %v", err)
	}
	if got := e.Heartbeat("cl").DiskRoomBytes; got == nil || *got != 0 {
		t.Errorf("heartbeat room for a new workspace = %v, want 0 (35 GiB free past the 5 kept, 20 GiB kept for a, 15 GiB for c)", got)
	}

	store.SetSpace(100<<30, 4<<30)
	e.MeasureDisk(t.Context())
	_, err = e.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "d", Project: proj, Agent: "a"})
	want = "NODES_BUSY: too little disk for a new workspace: 4.0 GiB free, of which it keeps 5.0 GiB free, and it keeps 35.0 GiB for its workspaces to grow into"
	if err == nil || err.Error() != want {
		t.Fatalf("CreateWorkspace under the disk hold: %v, want %s", err, want)
	}
}

// A workspace keeps the most disk it held of its own, measured as the node
// measures its disk and once more as it is released, when what it built is
// still there: its project's next workspaces are expected to need as much
// (issue 44). Its release says so, for the controller to learn it.
func TestAWorkspaceKeepsTheMostDiskItHeld(t *testing.T) {
	t.Parallel()
	e, store := diskEngine(t, 100<<30, 60<<30)
	e.mu.Lock()
	e.workspaces["w"] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "w", Project: "app", State: idle}, Volume: "ws/w"}}
	e.mu.Unlock()

	writeFile(t, store, "ws/w", "target/big", 3<<20)
	e.MeasureDisk(t.Context())
	if ws := e.workspaces["w"].ws(); ws.ExclusiveBytes != 3<<20 || ws.DiskPeakBytes != 3<<20 {
		t.Fatalf("holding 3 MiB: exclusive %d, peak %d", ws.ExclusiveBytes, ws.DiskPeakBytes)
	}
	if err := os.Remove(filepath.Join(store.Path("ws/w"), "target/big")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, store, "ws/w", "target/small", 1<<20)
	e.MeasureDisk(t.Context())
	if ws := e.workspaces["w"].ws(); ws.ExclusiveBytes != 1<<20 || ws.DiskPeakBytes != 3<<20 {
		t.Fatalf("down to 1 MiB: exclusive %d, peak %d, want the 3 MiB peak kept", ws.ExclusiveBytes, ws.DiskPeakBytes)
	}

	writeFile(t, store, "ws/w", "target/bigger", 4<<20)
	if err := e.ReleaseWorkspace(t.Context(), "w"); err != nil {
		t.Fatal(err)
	}
	evs, err := e.Events(0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	var peak int64 = -1
	for _, ev := range evs {
		if wc := ev.GetWorkspace(); wc != nil && wc.What == "released" && wc.Workspace.GetId() == "w" {
			peak = wc.Workspace.DiskPeakBytes
		}
	}
	if want := int64(5 << 20); peak != want {
		t.Errorf("the release says the workspace held at most %d, want %d (as measured at release)", peak, want)
	}
}

// Where cladefsd keeps the VMs' cells, its disk governor refuses their
// writes, ENOSPC to the guest, once they commit what it allows them: what
// they hold, and three times what they hold unframed or in open extents, so
// a build fails with tens of GiB of the disk still free (issue 44). The room
// a new workspace gets is the governor's when it is less, a node whose
// governor allows nothing more holds new work, and both say which limit.
func TestCladefsDiskGovernorLimitsANewWorkspace(t *testing.T) {
	t.Parallel()
	e, _ := diskEngine(t, 500<<30, 60<<30) // keeps 25 GiB free: 35 GiB past it
	e.mu.Lock()
	e.governed = &governedDisk{allowance: 34 << 30, committed: 24 << 30}
	room, _, _ := e.diskRoom()
	err := e.diskRoomForWorkspace(12 << 30)
	e.mu.Unlock()
	if room != 10<<30 {
		t.Errorf("room = %d, want cladefsd's 10 GiB spare", room)
	}
	want := "NODES_BUSY: too little disk for a new workspace: cladefsd's disk governor allows the cells 34.0 GiB and they commit 24.0 GiB of it (what they hold, and three times what they hold unframed or in open extents), and it keeps 0.0 GiB for its workspaces to grow into; the new one is expected to need 12.0 GiB"
	if err == nil || err.Error() != want {
		t.Fatalf("a workspace needing 12 GiB of the governor's 10: %v, want %s", err, want)
	}

	e.mu.Lock()
	e.governed = &governedDisk{allowance: 34 << 30, committed: 34 << 30}
	e.weighHold(e.now())
	a := e.admission()
	e.mu.Unlock()
	wantHold := "cladefsd's disk governor refuses the VMs' writes (ENOSPC): the cells commit 34.0 GiB of the 34.0 GiB it allows them (what they hold, and three times what they hold unframed or in open extents)"
	if !a.Holding || a.Reason != wantHold {
		t.Errorf("admission holding %v: %q, want held: %q", a.Holding, a.Reason, wantHold)
	}
	if s := signal(a, "cladefs-disk"); s == nil || !s.Holding || s.Value != 34<<30 || s.Limit != 34<<30 {
		t.Errorf("cladefs-disk signal = %v, want holding at 34 GiB of 34 GiB", s)
	}
}

// Regression test for multi-NVMe cladefs nodes (e.g. vultr-cdg-e019 with a
// 400 GiB OS root disk vs a 3.6 TiB cladefsd pool): cladefs workspace
// reservations must be accounted against cladefsd's governed disk pool rather
// than subtracted from the smaller OS root filesystem, which previously caused
// vultr-cdg-e019 to reject new workspaces with NODES_BUSY despite 3 TiB free.
func TestMultiDiskCladefsNodeMeasuresRoomFromGovernedPool(t *testing.T) {
	t.Parallel()
	// Small OS root filesystem: 400 GiB total, 350 GiB free (20 GiB kept -> 330 GiB).
	e, _ := diskEngine(t, 400<<30, 350<<30)
	e.mu.Lock()
	// Multi-NVMe cladefsd pool: 3600 GiB allowance, 600 GiB committed (3000 GiB spare).
	e.governed = &governedDisk{allowance: 3600 << 30, committed: 600 << 30}
	// Existing cladefs workspaces reserving 320 GiB total (more than the OS root's 330 GiB - 30 GiB!).
	for i := range 16 {
		id := fmt.Sprintf("ws-%d", i)
		e.workspaces[id] = &workspace{rec: &pb.WorkspaceRecord{
			Workspace: &pb.Workspace{
				Id:          id,
				Project:     "cladefs",
				State:       activeWS,
				Runtime:     "vm",
				CladefsCell: &pb.CladefsCell{Tenant: 0, Cell: uint64(i + 1)},
			},
			DiskReserveBytes: 20 << 30,
		}}
	}
	room, _, ok := e.diskRoom()
	err := e.diskRoomForWorkspaceKind(30<<30, true)
	// A local store workspace must NOT have cladefs workspace reservations subtracted from it either.
	localRoom, _, localOK := e.diskRoomFor(false)
	e.mu.Unlock()

	if !ok {
		t.Fatal("diskRoom ok = false, want true")
	}
	if want := int64(2680 << 30); room != want {
		t.Fatalf("cladefs diskRoom = %d (%s), want %d (%s)", room, gib(room), want, gib(want))
	}
	if err != nil {
		t.Fatalf("new 30 GiB cladefs workspace refused despite 2.68 TiB cladefs room: %v", err)
	}
	if !localOK || localRoom != 330<<30 {
		t.Fatalf("local diskRoom = %d (ok=%v), want 330 GiB (cladefs reservations must not consume local root room)", localRoom, localOK)
	}
}

// Stale DiskReserveBytes on idle workspaces must expire after idleDiskReserveTTL
// so an idle workspace created under an earlier larger estimate does not lock
// out the node (board #16822).
func TestStaleDiskReserveExpiresWhenIdle(t *testing.T) {
	t.Parallel()
	e, _ := diskEngine(t, 400<<30, 350<<30)
	now := e.nowMs()
	e.mu.Lock()
	e.governed = &governedDisk{allowance: 200 << 30, committed: 1 << 30}
	// Stale workspace created under an old 195 GiB estimate, idle for 10 minutes.
	e.workspaces["old-idle"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id:           "old-idle",
			Project:      "cladefs",
			State:        idle,
			Runtime:      "vm",
			LastActiveAt: now - int64((10*time.Minute)/time.Millisecond),
			CladefsCell:  &pb.CladefsCell{Tenant: 0, Cell: 1},
		},
		DiskReserveBytes: 195 << 30,
	}}
	// Freshly idle workspace (1 minute ago) keeps its 32 GiB reserve.
	e.workspaces["fresh-idle"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id:           "fresh-idle",
			Project:      "cladefs",
			State:        idle,
			Runtime:      "vm",
			LastActiveAt: now - int64((1*time.Minute)/time.Millisecond),
			CladefsCell:  &pb.CladefsCell{Tenant: 0, Cell: 2},
		},
		DiskReserveBytes: 32 << 30,
	}}
	// Active workspace keeps its reserve regardless of age.
	e.workspaces["old-active"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{
			Id:           "old-active",
			Project:      "cladefs",
			State:        activeWS,
			Runtime:      "vm",
			LastActiveAt: now - int64((10*time.Minute)/time.Millisecond),
			CladefsCell:  &pb.CladefsCell{Tenant: 0, Cell: 3},
		},
		DiskReserveBytes: 20 << 30,
	}}
	// Only fresh-idle (32 GiB) + old-active (20 GiB) = 52 GiB are reserved; old-idle's 195 GiB expired.
	if got := e.reservedDisk(); got != 52<<30 {
		e.mu.Unlock()
		t.Fatalf("reservedDisk = %s, want 52.0 GiB", gib(got))
	}
	room, _, ok := e.diskRoom()
	e.mu.Unlock()
	if !ok || room != (200-1-52)<<30 {
		t.Fatalf("diskRoom = %s (ok=%v), want 147.0 GiB", gib(room), ok)
	}
}
