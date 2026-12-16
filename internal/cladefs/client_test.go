package cladefs

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/storage"
)

type fakeHealth struct {
	healthpb.HealthClient
	status healthpb.HealthCheckResponse_ServingStatus
	err    error
}

func (f *fakeHealth) Check(context.Context, *healthpb.HealthCheckRequest, ...grpc.CallOption) (*healthpb.HealthCheckResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &healthpb.HealthCheckResponse{Status: f.status}, nil
}

type cellKey struct {
	tenant uint64
	cell   uint64
}

type fakeCladefs struct {
	cladefsdv1.CladefsdClient
	mu          sync.Mutex
	grantReq    *cladefsdv1.GrantRequest
	grantSock   string
	createReqs  []*cladefsdv1.CreateCellRequest
	importReqs  []*cladefsdv1.ImportImageRequest
	serveReqs   []*cladefsdv1.ServeMemoryRequest
	cells        map[cellKey]bool
	cellKinds    map[cellKey]cladefsdv1.CellKind
	removedFxfs  map[cellKey]bool
	synced       map[cellKey]bool
	headTokens  map[cellKey]uint64
	daemonToken uint64
	peers       []string
	nextCell    uint64
	nextVer     uint64
	deleteBusy  map[cellKey]bool
}

func newFakeCladefs() *fakeCladefs {
	return &fakeCladefs{
		cells:       map[cellKey]bool{},
		cellKinds:   map[cellKey]cladefsdv1.CellKind{},
		removedFxfs: map[cellKey]bool{},
		synced:      map[cellKey]bool{},
		headTokens:  map[cellKey]uint64{},
		daemonToken: 1,
		deleteBusy:  map[cellKey]bool{},
		nextCell:    100,
		nextVer:     1,
	}
}

func (f *fakeCladefs) Grant(_ context.Context, req *cladefsdv1.GrantRequest, _ ...grpc.CallOption) (*cladefsdv1.GrantResponse, error) {
	f.grantReq = req
	return &cladefsdv1.GrantResponse{Socket: f.grantSock}, nil
}

func (f *fakeCladefs) ImportImage(_ context.Context, req *cladefsdv1.ImportImageRequest, _ ...grpc.CallOption) (*cladefsdv1.ImportImageResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.importReqs = append(f.importReqs, req)
	f.nextCell++
	f.cells[cellKey{req.Tenant, f.nextCell}] = true
	return &cladefsdv1.ImportImageResponse{Tenant: req.Tenant, Cell: f.nextCell}, nil
}

func (f *fakeCladefs) CreateCell(_ context.Context, req *cladefsdv1.CreateCellRequest, _ ...grpc.CallOption) (*cladefsdv1.CreateCellResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createReqs = append(f.createReqs, req)
	id := req.Cell
	if id == 0 {
		f.nextCell++
		id = f.nextCell
	}
	k := cellKey{req.Tenant, id}
	if req.Cell != 0 {
		if f.removedFxfs[k] {
			return nil, status.Error(codes.AlreadyExists, "EEXIST (errno 17): the cell is of kind fxfs")
		}
		if wantKind, ok := f.cellKinds[k]; ok && req.Kind != wantKind {
			return nil, status.Error(codes.AlreadyExists, "Errno(EEXIST)")
		}
		tok := f.daemonToken
		if req.Token != nil {
			tok = *req.Token
		}
		if headTok := f.headTokens[k]; headTok > tok {
			return nil, syscall.ESTALE
		}
		f.headTokens[k] = tok
	}
	f.cells[k] = true
	return &cladefsdv1.CreateCellResponse{Tenant: req.Tenant, Cell: id}, nil
}

func (f *fakeCladefs) ForkCell(_ context.Context, req *cladefsdv1.ForkCellRequest, _ ...grpc.CallOption) (*cladefsdv1.ForkCellResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextCell++
	tenant := req.Tenant
	if req.TargetTenant != nil && *req.TargetTenant != 0 {
		tenant = *req.TargetTenant
	}
	f.cells[cellKey{tenant, f.nextCell}] = true
	return &cladefsdv1.ForkCellResponse{Tenant: tenant, Cell: f.nextCell}, nil
}

func (f *fakeCladefs) MakeVersion(_ context.Context, req *cladefsdv1.MakeVersionRequest, _ ...grpc.CallOption) (*cladefsdv1.MakeVersionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.cells[cellKey{req.Tenant, req.Cell}] {
		return nil, status.Error(codes.NotFound, "missing")
	}
	v := f.nextVer
	f.nextVer++
	return &cladefsdv1.MakeVersionResponse{Version: v}, nil
}

func (f *fakeCladefs) SyncCell(_ context.Context, req *cladefsdv1.SyncCellRequest, _ ...grpc.CallOption) (*cladefsdv1.SyncCellResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced[cellKey{req.Tenant, req.Cell}] = true
	return &cladefsdv1.SyncCellResponse{}, nil
}

func (f *fakeCladefs) DeleteCell(_ context.Context, req *cladefsdv1.DeleteCellRequest, _ ...grpc.CallOption) (*cladefsdv1.DeleteCellResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := cellKey{req.Tenant, req.Cell}
	if f.deleteBusy[k] {
		return nil, syscall.EBUSY
	}
	if !f.cells[k] {
		return nil, status.Error(codes.NotFound, "gone")
	}
	delete(f.cells, k)
	return &cladefsdv1.DeleteCellResponse{}, nil
}

func (f *fakeCladefs) DropCell(_ context.Context, req *cladefsdv1.DropCellRequest, _ ...grpc.CallOption) (*cladefsdv1.DropCellResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.cells, cellKey{req.Tenant, req.Cell})
	return &cladefsdv1.DropCellResponse{}, nil
}

func (f *fakeCladefs) SetPeers(_ context.Context, req *cladefsdv1.SetPeersRequest, _ ...grpc.CallOption) (*cladefsdv1.SetPeersResponse, error) {
	f.peers = append([]string(nil), req.Addresses...)
	return &cladefsdv1.SetPeersResponse{}, nil
}

func (f *fakeCladefs) SetScopedPeers(_ context.Context, req *cladefsdv1.SetScopedPeersRequest, _ ...grpc.CallOption) (*cladefsdv1.SetPeersResponse, error) {
	f.peers = f.peers[:0]
	for _, p := range req.GetPeers() {
		f.peers = append(f.peers, p.GetSite()+"@"+p.GetAddress())
	}
	return &cladefsdv1.SetPeersResponse{}, nil
}

func (f *fakeCladefs) ShrinkMemory(_ context.Context, req *cladefsdv1.ShrinkMemoryRequest, _ ...grpc.CallOption) (*cladefsdv1.ShrinkMemoryResponse, error) {
	return &cladefsdv1.ShrinkMemoryResponse{Bytes: req.TargetBytes}, nil
}

func (f *fakeCladefs) ServeMemory(_ context.Context, req *cladefsdv1.ServeMemoryRequest, _ ...grpc.CallOption) (*cladefsdv1.ServeMemoryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serveReqs = append(f.serveReqs, req)
	return &cladefsdv1.ServeMemoryResponse{}, nil
}

func TestStoreLifecycleAndCellIDFormat(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	api := newFakeCladefs()
	api.grantSock = "/run/cladefsd/tenants/7.sock"

	st, err := NewStore(ctx, Config{
		CellRoot: root,
		TenantID: 7,
		VMUID:    999,
		VMGID:    999,
	}, api, &fakeHealth{status: healthpb.HealthCheckResponse_SERVING}, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if st.VMSock() != "/run/cladefsd/tenants/7.sock" {
		t.Fatalf("VMSock = %q, want granted tenant socket", st.VMSock())
	}
	if api.grantReq == nil || api.grantReq.Tenant != 7 || api.grantReq.GetUid() != 999 {
		t.Fatalf("unexpected GrantRequest: %+v", api.grantReq)
	}

	// FormatCellID / ParseCellID round-trip
	idStr := FormatCellID(7, 123456)
	gotT, gotC, ok := ParseCellID(idStr)
	if !ok || gotT != 7 || gotC != 123456 {
		t.Fatalf("ParseCellID(%q) = (%d, %d, %v), want (7, 123456, true)", idStr, gotT, gotC, ok)
	}
	if _, _, ok := ParseCellID("/abs/path"); ok {
		t.Fatal("ParseCellID accepted host path")
	}

	// Import -> MakeVersion -> SyncCell -> ForkVersion -> DeleteCell
	base, err := st.ImportImage(ctx, "/tmp/img.tar", 4<<30)
	if err != nil {
		t.Fatalf("ImportImage: %v", err)
	}
	if base.Cell == 0 || base.Version == 0 || !api.synced[cellKey{base.Tenant, base.Cell}] {
		t.Fatalf("unexpected imported CellRef: %+v", base)
	}
	if base.HostPath != FormatCellID(base.Tenant, base.Cell) {
		t.Fatalf("base.HostPath = %q, want %q", base.HostPath, FormatCellID(base.Tenant, base.Cell))
	}
	if len(api.importReqs) != 1 || api.importReqs[0].GetFilesystem() != cladefsdv1.ImportFilesystem_IMPORT_FILESYSTEM_XFS {
		t.Fatalf("ImportImage filesystem = %v, want IMPORT_FILESYSTEM_XFS", api.importReqs)
	}

	raw, err := st.ImportRawImage(ctx, "/tmp/img.xfs", 4<<30)
	if err != nil {
		t.Fatalf("ImportRawImage: %v", err)
	}
	if raw.Cell == 0 || raw.Version == 0 || !api.synced[cellKey{raw.Tenant, raw.Cell}] {
		t.Fatalf("unexpected raw imported CellRef: %+v", raw)
	}
	if len(api.importReqs) != 2 || api.importReqs[1].GetFilesystem() != cladefsdv1.ImportFilesystem_IMPORT_FILESYSTEM_RAW {
		t.Fatalf("ImportRawImage filesystem = %v, want IMPORT_FILESYSTEM_RAW", api.importReqs)
	}

	ws, err := st.ForkVersion(ctx, base, true)
	if err != nil {
		t.Fatalf("ForkVersion: %v", err)
	}
	if ws.HostPath != FormatCellID(ws.Tenant, ws.Cell) {
		t.Fatalf("ws.HostPath = %q", ws.HostPath)
	}

	// Busy delete maps to storage.ErrBusy
	api.deleteBusy[cellKey{ws.Tenant, ws.Cell}] = true
	if err := st.DeleteCell(ctx, ws.Tenant, ws.Cell); !errors.Is(err, storage.ErrBusy) {
		t.Fatalf("busy DeleteCell err = %v, want storage.ErrBusy", err)
	}
	delete(api.deleteBusy, cellKey{ws.Tenant, ws.Cell})

	// Delete + idempotent second delete
	if err := st.DeleteCell(ctx, ws.Tenant, ws.Cell); err != nil {
		t.Fatalf("DeleteCell: %v", err)
	}
	if err := st.DeleteCell(ctx, ws.Tenant, ws.Cell); err != nil {
		t.Fatalf("idempotent DeleteCell: %v", err)
	}

	if err := st.SetPeers(ctx, []string{"100.73.156.10:9185"}); err != nil {
		t.Fatalf("SetPeers: %v", err)
	}
	if len(api.peers) != 1 || api.peers[0] != "100.73.156.10:9185" {
		t.Fatalf("peers = %v", api.peers)
	}
	if err := st.SetScopedPeers(ctx, []PeerEndpoint{{Address: "100.73.156.10:9185", Site: "home-lan"}}); err != nil {
		t.Fatalf("SetScopedPeers: %v", err)
	}
	if len(api.peers) != 1 || api.peers[0] != "home-lan@100.73.156.10:9185" {
		t.Fatalf("scoped peers = %v", api.peers)
	}
	got, err := st.ShrinkMemory(ctx, 1<<30)
	if err != nil || got != 1<<30 {
		t.Fatalf("ShrinkMemory = (%d, %v)", got, err)
	}
}

func TestStoreRefusesUnhealthyDaemon(t *testing.T) {
	_, err := NewStore(context.Background(), Config{CellRoot: t.TempDir()}, newFakeCladefs(),
		&fakeHealth{status: healthpb.HealthCheckResponse_NOT_SERVING}, nil)
	if err == nil {
		t.Fatal("expected error when cladefsd is NOT_SERVING")
	}
}

func TestStoreUploadIntervalMsPlumbing(t *testing.T) {
	ctx := context.Background()
	api := newFakeCladefs()
	st, err := NewStore(ctx, Config{CellRoot: t.TempDir()}, api, nil, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Zero duration leaves UploadIntervalMs nil (daemon default).
	if _, err := st.CreateCell(ctx, 1<<30, nil, 0); err != nil {
		t.Fatalf("CreateCell(0): %v", err)
	}
	if _, err := st.TakeCell(ctx, 0, 101, 1<<30, nil, 0); err != nil {
		t.Fatalf("TakeCell(0): %v", err)
	}

	// Explicit duration sets UploadIntervalMs in milliseconds.
	if _, err := st.CreateCell(ctx, 1<<30, nil, 15*time.Second); err != nil {
		t.Fatalf("CreateCell(15s): %v", err)
	}
	if _, err := st.TakeCell(ctx, 0, 102, 1<<30, nil, 15*time.Second); err != nil {
		t.Fatalf("TakeCell(15s): %v", err)
	}

	// Sub-millisecond positive duration clamps up to 1 ms (cladefsd rejects 0).
	if _, err := st.CreateCell(ctx, 1<<30, nil, 500*time.Microsecond); err != nil {
		t.Fatalf("CreateCell(500us): %v", err)
	}

	if len(api.createReqs) != 5 {
		t.Fatalf("createReqs = %d, want 5", len(api.createReqs))
	}
	if api.createReqs[0].UploadIntervalMs != nil {
		t.Fatalf("CreateCell(0) UploadIntervalMs = %v, want nil", *api.createReqs[0].UploadIntervalMs)
	}
	if api.createReqs[0].Kind != cladefsdv1.CellKind_CELL_KIND_DISK {
		t.Fatalf("CreateCell(0) Kind = %v, want CELL_KIND_DISK", api.createReqs[0].Kind)
	}
	if api.createReqs[1].UploadIntervalMs != nil {
		t.Fatalf("TakeCell(0) UploadIntervalMs = %v, want nil", *api.createReqs[1].UploadIntervalMs)
	}
	if api.createReqs[2].UploadIntervalMs == nil || api.createReqs[2].GetUploadIntervalMs() != 15000 {
		t.Fatalf("CreateCell(15s) UploadIntervalMs = %v, want 15000", api.createReqs[2].UploadIntervalMs)
	}
	if api.createReqs[3].UploadIntervalMs == nil || api.createReqs[3].GetUploadIntervalMs() != 15000 {
		t.Fatalf("TakeCell(15s) UploadIntervalMs = %v, want 15000", api.createReqs[3].UploadIntervalMs)
	}
	if api.createReqs[4].UploadIntervalMs == nil || api.createReqs[4].GetUploadIntervalMs() != 1 {
		t.Fatalf("CreateCell(500us) UploadIntervalMs = %v, want 1", api.createReqs[4].UploadIntervalMs)
	}
}

func TestStoreStagingRoots(t *testing.T) {
	ctx := context.Background()
	rootA := t.TempDir()
	rootB := t.TempDir()
	api := newFakeCladefs()

	st, err := NewStore(ctx, Config{
		CellRoot: rootA + string(filepath.ListSeparator) + rootB,
	}, api, &fakeHealth{status: healthpb.HealthCheckResponse_SERVING}, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if len(st.CellRoots()) != 2 {
		t.Fatalf("CellRoots = %v, want 2", st.CellRoots())
	}
	if got := st.PickRoot(); got != rootA && got != rootB {
		t.Fatalf("PickRoot = %q, want %q or %q", got, rootA, rootB)
	}
}

func TestCreateEphemeralMemoryCell(t *testing.T) {
	ctx := context.Background()
	api := newFakeCladefs()
	st, err := NewStore(ctx, Config{
		CellRoot: t.TempDir(),
	}, api, &fakeHealth{status: healthpb.HealthCheckResponse_SERVING}, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	const memBytes = uint64(4) << 30 // 4 GiB
	ref, err := st.CreateEphemeralMemoryCell(ctx, memBytes)
	if err != nil {
		t.Fatalf("CreateEphemeralMemoryCell: %v", err)
	}
	if ref.Tenant != 0 || ref.Cell == 0 || ref.CellID() != FormatCellID(0, ref.Cell) {
		t.Fatalf("ref = %+v, want tenant=0 non-zero cell", ref)
	}
	if len(api.createReqs) != 1 {
		t.Fatalf("createReqs = %d, want 1", len(api.createReqs))
	}
	req := api.createReqs[0]
	if req.GetKind() != cladefsdv1.CellKind_CELL_KIND_MEMORY {
		t.Fatalf("Kind = %v, want CELL_KIND_MEMORY", req.GetKind())
	}
	if !req.GetEphemeral() {
		t.Fatal("Ephemeral = false, want true")
	}
	if req.GetCell() != 0 || req.Token != nil || req.UploadIntervalMs != nil ||
		req.GetFsync() != cladefsdv1.FsyncLevel_FSYNC_LEVEL_ORDERED || req.GetForceDropWal() {
		t.Fatalf("ephemeral CreateCellRequest needs ordered fsync and no cell/token/upload_interval/force_drop_wal: %+v", req)
	}
	if got, want := req.GetCapacity(), MemoryCellCapacity(memBytes); got != want {
		t.Fatalf("Capacity = %d, want %d", got, want)
	}
}

func TestDeleteBucketCellFencingToken(t *testing.T) {
	ctx := context.Background()
	api := newFakeCladefs()
	api.daemonToken = 10
	st, err := NewStore(ctx, Config{
		CellRoot: t.TempDir(),
	}, api, &fakeHealth{status: healthpb.HealthCheckResponse_SERVING}, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// 1. Cell promoted under controller fencing token 77 > daemonToken (10):
	//    deleting without token fails ESTALE; deleting with token 77 succeeds.
	api.headTokens[cellKey{0, 501}] = 77
	if err := st.DeleteBucketCell(ctx, 0, 501, 0); !errors.Is(err, syscall.ESTALE) {
		t.Fatalf("DeleteBucketCell(token=0) err = %v, want ESTALE", err)
	}
	if err := st.DeleteBucketCell(ctx, 0, 501, 77); err != nil {
		t.Fatalf("DeleteBucketCell(token=77) err = %v", err)
	}
	if api.cells[cellKey{0, 501}] {
		t.Fatal("cell 0/501 should have been deleted")
	}

	// 2. Cell created with daemonToken (10) when controller counter is lower (3):
	//    retries once with daemon default token (nil) and succeeds.
	api.headTokens[cellKey{0, 502}] = 10
	if err := st.DeleteBucketCell(ctx, 0, 502, 3); err != nil {
		t.Fatalf("DeleteBucketCell(token=3 < daemonToken=10) err = %v", err)
	}
	if api.cells[cellKey{0, 502}] {
		t.Fatal("cell 0/502 should have been deleted")
	}

	// 3. Cell held by a newer placement (99) above both caller token (50) and
	//    daemonToken (10) still fails ESTALE.
	api.headTokens[cellKey{0, 503}] = 99
	if err := st.DeleteBucketCell(ctx, 0, 503, 50); !errors.Is(err, syscall.ESTALE) {
		t.Fatalf("DeleteBucketCell(token=50 < head=99) err = %v, want ESTALE", err)
	}
}

func TestDeleteBucketCellLegacyFXFSKind(t *testing.T) {
	ctx := context.Background()
	api := newFakeCladefs()
	api.daemonToken = 10
	st, err := NewStore(ctx, Config{
		CellRoot: t.TempDir(),
	}, api, &fakeHealth{status: healthpb.HealthCheckResponse_SERVING}, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Legacy pre-XFS base cell created as CELL_KIND_FXFS: taking as CELL_KIND_DISK
	// returns AlreadyExists (Error::OtherKind -> Errno(EEXIST)); DeleteBucketCell
	// retries as CELL_KIND_FXFS (including daemon-token ESTALE fallback) and deletes it.
	api.cellKinds[cellKey{0, 601}] = cladefsdv1.CellKind_CELL_KIND_FXFS
	api.headTokens[cellKey{0, 601}] = 10
	if err := st.DeleteBucketCell(ctx, 0, 601, 3); err != nil {
		t.Fatalf("DeleteBucketCell(legacy FXFS) err = %v", err)
	}
	if api.cells[cellKey{0, 601}] {
		t.Fatal("legacy FXFS cell 0/601 should have been deleted")
	}

	// A cell whose kind matches neither DISK nor FXFS (e.g. MEMORY) still fails ErrExists.
	api.cellKinds[cellKey{0, 602}] = cladefsdv1.CellKind_CELL_KIND_MEMORY
	if err := st.DeleteBucketCell(ctx, 0, 602, 0); !errors.Is(err, storage.ErrExists) {
		t.Fatalf("DeleteBucketCell(MEMORY) err = %v, want ErrExists", err)
	}

	// Current cladefsd builds removed Fxfs (mapping proto3 default CELL_KIND_FXFS
	// to Disk on take), permanently rejecting legacy fxfs cells with
	// "the cell is of kind fxfs". DeleteBucketCell surfaces ErrRemovedCellKind.
	api.removedFxfs[cellKey{0, 603}] = true
	if err := st.DeleteBucketCell(ctx, 0, 603, 0); !errors.Is(err, ErrRemovedCellKind) {
		t.Fatalf("DeleteBucketCell(removed FXFS) err = %v, want ErrRemovedCellKind", err)
	}
}

func TestServeMemory(t *testing.T) {
	ctx := context.Background()
	api := newFakeCladefs()
	st, err := NewStore(ctx, Config{
		CellRoot: t.TempDir(),
		VMUID:    998,
		VMGID:    997,
	}, api, &fakeHealth{status: healthpb.HealthCheckResponse_SERVING}, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := st.ServeMemory(ctx, 0, 123, "/run/vms/ws/mem.sock", 15*time.Second); err != nil {
		t.Fatalf("ServeMemory: %v", err)
	}
	if len(api.serveReqs) != 1 {
		t.Fatalf("serveReqs = %d, want 1", len(api.serveReqs))
	}
	req := api.serveReqs[0]
	if req.GetTenant() != 0 || req.GetCell() != 123 || req.GetSocket() != "/run/vms/ws/mem.sock" ||
		req.GetConnectDeadlineMs() != 15000 || req.GetUid() != 998 || req.GetGid() != 997 {
		t.Fatalf("unexpected ServeMemoryRequest: %+v", req)
	}
}
