package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/httpx"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/sysinfo"
	"github.com/semistrict/hotbed/internal/unit"
)

func forkReqEphemeral(req *cladefsdv1.ForkCellRequest) bool {
	return req != nil && req.Persistent != nil && !*req.Persistent
}

func TestVMBackendTwoTierR2CaptureAndEphemeralSwap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)

	baseRef := cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}

	// 1. Routine workspace (captureBase=false): strictly ephemeral, zero R2 sync/take.
	ephemCell, err := b.PrepareWorkspace(ctx, "ws-ephem", baseRef, 1, false)
	if err != nil {
		t.Fatalf("PrepareWorkspace ephemeral: %v", err)
	}
	if ephemCell.GetCell() == 0 {
		t.Fatal("expected non-zero ephemeral cell")
	}
	api.mu.Lock()
	if len(api.forkReqs) != 1 || !forkReqEphemeral(api.forkReqs[0]) {
		t.Fatalf("routine workspace fork must be ephemeral (persistent=false), got %+v", api.forkReqs)
	}
	if len(api.createReqs) != 0 {
		t.Fatalf("routine workspace must not call TakeCell, got %+v", api.createReqs)
	}
	api.mu.Unlock()

	// 2. Capture-enabled workspace (captureBase=true): bucket-backed with
	// incremental upload interval (15s) and fencing token so progress streams
	// to R2 while commands run.
	capCell, err := b.PrepareWorkspace(ctx, "ws-cap", baseRef, 2, true)
	if err != nil {
		t.Fatalf("PrepareWorkspace capture: %v", err)
	}
	api.mu.Lock()
	if len(api.forkReqs) != 2 || forkReqEphemeral(api.forkReqs[1]) {
		t.Fatalf("capture workspace fork must be persistent, got %+v", api.forkReqs[1])
	}
	if len(api.createReqs) != 1 || api.createReqs[0].UploadIntervalMs == nil {
		t.Fatalf("capture workspace must re-open with upload interval, got %+v", api.createReqs)
	}
	if captureUploadInterval != baseBuildUploadInterval {
		t.Fatalf("captureUploadInterval = %v, want %v (incremental)", captureUploadInterval, baseBuildUploadInterval)
	}
	wantInterval := uint64(captureUploadInterval / time.Millisecond)
	if got := *api.createReqs[0].UploadIntervalMs; got != wantInterval {
		t.Fatalf("capture workspace upload interval = %d ms, want %d ms", got, wantInterval)
	}
	if api.createReqs[0].Token == nil || api.createReqs[0].GetToken() != 2 {
		t.Fatalf("capture workspace fencing token = %v, want 2", api.createReqs[0].Token)
	}
	api.mu.Unlock()

	// Stop the VM before capturing (as retireVMs does after a command exits 0).
	if err := b.StopVM(ctx, "ws-cap"); err != nil {
		t.Fatalf("StopVM: %v", err)
	}

	// 3. CaptureWorkspaceBase versions & syncs the cell, updates heldBases,
	// drops the bucket cell, and swaps ws-cap onto a local-only ephemeral fork.
	repos := map[string]string{"hotbed": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}
	steps := map[string]string{"go-toolchain": "h-go", "node": "h-node"}
	captured, newWsCell, err := b.CaptureWorkspaceBase(ctx, "ws-cap", "hotbed", 0, &projectBase{
		BaseKey: "base-key-1", SetupHash: "setup-h1", StepHashes: steps, SetupRevision: proto.Int64(7),
		ScratchEpoch: 3, Repos: repos, BaseCommitTime: 1700000000, CapturedAt: 1700000500000,
	})
	if err != nil {
		t.Fatalf("CaptureWorkspaceBase: %v", err)
	}
	if captured.SetupHash != "setup-h1" || captured.StepHashes["go-toolchain"] != "h-go" || captured.StepHashes["node"] != "h-node" || captured.SetupRevision == nil || *captured.SetupRevision != 7 {
		t.Fatalf("CaptureWorkspaceBase dropped step metadata: setup=%q steps=%v revision=%v", captured.SetupHash, captured.StepHashes, captured.SetupRevision)
	}
	if !captured.AutoCaptured || captured.BaseCommitTime != 1700000000 || captured.CapturedAt != 1700000500000 {
		t.Fatalf("captured metadata mismatch: %+v", captured)
	}
	if captured.Ref.Cell != capCell.GetCell() || captured.Ref.Version == 0 {
		t.Fatalf("captured ref = %+v, want cell %d with non-zero version", captured.Ref, capCell.GetCell())
	}
	if newWsCell == nil || newWsCell.GetCell() == capCell.GetCell() {
		t.Fatalf("expected ws-cap swapped to a fresh ephemeral cell, got %+v (old %d)", newWsCell, capCell.GetCell())
	}
	api.mu.Lock()
	if len(api.forkReqs) != 3 || !forkReqEphemeral(api.forkReqs[2]) || api.forkReqs[2].GetCell() != captured.Ref.Cell || api.forkReqs[2].GetVersion() != captured.Ref.Version {
		t.Fatalf("post-capture swap must fork ephemeral from captured version, got %+v", api.forkReqs[2])
	}
	api.mu.Unlock()

	held, fresh := b.heldBases().get("hotbed")
	if held == nil || !fresh || held.Ref != captured.Ref {
		t.Fatalf("heldBases after capture = (%+v, fresh=%v), want %+v", held, fresh, captured.Ref)
	}

	// 4. Releasing an uncaptured capture-enabled workspace deletes its cell.
	uncapCell, err := b.PrepareWorkspace(ctx, "ws-uncap", baseRef, 3, true)
	if err != nil {
		t.Fatalf("PrepareWorkspace uncaptured: %v", err)
	}
	_ = b.StopVM(ctx, "ws-uncap")
	if err := b.DeleteWorkspace(ctx, "ws-uncap"); err != nil {
		t.Fatalf("DeleteWorkspace uncaptured: %v", err)
	}
	api.mu.Lock()
	foundDelete := false
	for _, id := range api.deleted {
		if id == uncapCell.GetCell() {
			foundDelete = true
			break
		}
	}
	api.mu.Unlock()
	if !foundDelete {
		t.Fatalf("expected DeleteCell for uncaptured workspace cell %d, got %+v", uncapCell.GetCell(), api.deleted)
	}
}

func TestPickAutoCaptureBase(t *testing.T) {
	t.Parallel()
	p := &pb.HostedProject{Name: "hotbed", ScratchEpoch: 2}
	oldEpoch := &projectBase{Ref: cladefs.CellRef{Tenant: 1, Cell: 1, Version: 1}, BaseKey: "k1", ScratchEpoch: 1, CapturedAt: 500}
	wrongKey := &projectBase{Ref: cladefs.CellRef{Tenant: 1, Cell: 2, Version: 1}, BaseKey: "k2", ScratchEpoch: 2, CapturedAt: 600}
	held := &projectBase{Ref: cladefs.CellRef{Tenant: 1, Cell: 3, Version: 1}, BaseKey: "k1", ScratchEpoch: 2, CapturedAt: 1000}
	sharedNewer := &projectBase{Ref: cladefs.CellRef{Tenant: 1, Cell: 4, Version: 1}, BaseKey: "k1", ScratchEpoch: 2, CapturedAt: 2000}

	if got := pickAutoCaptureBase(held, sharedNewer, true, false, p, "k1"); got != nil {
		t.Fatalf("fresh=true must return nil, got %+v", got)
	}
	if got := pickAutoCaptureBase(oldEpoch, wrongKey, false, false, p, "k1"); got != nil {
		t.Fatalf("incompatible held & shared must return nil, got %+v", got)
	}
	if got := pickAutoCaptureBase(held, sharedNewer, false, false, p, "k1"); got == nil || got.Ref.Cell != 4 {
		t.Fatalf("expected newer shared cell 4, got %+v", got)
	}
	if got := pickAutoCaptureBase(held, sharedNewer, false, true, p, "k1"); got == nil || got.Ref.Cell != 3 {
		t.Fatalf("expected locally fresh held cell 3 to win, got %+v", got)
	}

	// Issue #23: a project with setup steps must reject any captured base whose
	// StepHashes are empty (bare OS image) or stale, and accept one that ran all steps.
	pStepped := &pb.HostedProject{
		Name:         "hotbed",
		ScratchEpoch: 2,
		Steps: []*pb.Step{
			{Name: "go-toolchain", Hash: "h-go"},
			{Name: "node", Hash: "h-node"},
		},
	}
	poisoned := &projectBase{Ref: cladefs.CellRef{Tenant: 1, Cell: 5, Version: 1}, BaseKey: "k1", ScratchEpoch: 2, CapturedAt: 5000, AutoCaptured: true}
	staleStep := &projectBase{Ref: cladefs.CellRef{Tenant: 1, Cell: 6, Version: 1}, BaseKey: "k1", ScratchEpoch: 2, CapturedAt: 4000, StepHashes: map[string]string{"go-toolchain": "h-go", "node": "old"}}
	validStepped := &projectBase{Ref: cladefs.CellRef{Tenant: 1, Cell: 7, Version: 1}, BaseKey: "k1", ScratchEpoch: 2, CapturedAt: 3000, StepHashes: map[string]string{"go-toolchain": "h-go", "node": "h-node"}}
	if got := pickAutoCaptureBase(poisoned, staleStep, false, false, pStepped, "k1"); got != nil {
		t.Fatalf("unstepped/stale bases must be rejected when project has steps, got %+v", got)
	}
	if got := pickAutoCaptureBase(poisoned, validStepped, false, true, pStepped, "k1"); got == nil || got.Ref.Cell != 7 {
		t.Fatalf("expected valid stepped base cell 7 over poisoned held base, got %+v", got)
	}
}

func TestEngineAutoCapturesAfterSuccessAndSwapsToEphemeral(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, api, fl)

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		NodeID:  "node-1",
		Host:    "node-1",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:   &fake.Units{},
		System:  fake.NewSystem(),
		VM:      vmb,
		Runtime: vmb.Runtime(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	go eng.Run(ctx)

	// Seed a warm shared base matching this backend's tenant and OS base key
	// so CreateWorkspace forks it immediately without building a base image tar.
	shared := &pb.SharedBase{
		Cell: &pb.CladefsCell{
			Tenant:  vmb.tenantID(),
			Cell:    100,
			Version: 5,
			BaseId:  "hotbed-vm-seed",
			Project: "hotbed",
			Runtime: "vm",
		},
		BaseKey:      vmb.baseKeyFor(eng.cfg.BaseSpec),
		ScratchEpoch: 1,
		Repos:        map[string]string{"hotbed": "1111111111111111111111111111111111111111"},
		CapturedAt:   1000,
	}

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:             "capws001",
		SessionId:      "test-sess",
		Agent:          "test",
		Repo:           "hotbed",
		SyncDir:        "/local/hotbed",
		SyncHost:       "laptop",
		Runtime:        "vm",
		Project:        &pb.HostedProject{Name: "hotbed", ScratchEpoch: 1, Repos: []*pb.Repo{{Id: "hotbed"}}},
		SharedBase:     shared,
		CaptureBase:    true,
		BaseCommit:     "2222222222222222222222222222222222222222",
		BaseCommitTime: 1700000100,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	eventuallyTrue(t, "workspace ready", func() bool {
		got, err := eng.Workspace(ws.Id)
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	gotWS, err := eng.Workspace(ws.Id)
	if err != nil {
		t.Fatal(err)
	}
	if !gotWS.CaptureBase {
		t.Fatal("expected ready workspace to have CaptureBase=true")
	}
	initialCell := gotWS.GetCladefsCell().GetCell()

	// 1. A failing command must NOT trigger auto-capture.
	failCmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "exit 1"},
		Kind:        "test",
	})
	if err != nil {
		t.Fatalf("Exec failing: %v", err)
	}
	eventuallyTrue(t, "failing command ended", func() bool {
		c, ok := eng.Command(failCmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_FAILED
	})
	eng.retireVMs(ctx)
	if held, fresh := vmb.heldBases().get("hotbed"); fresh || held.Ref.Cell != 100 {
		t.Fatalf("failing command should not capture base; held=(%+v, fresh=%v)", held, fresh)
	}

	// 2. A succeeding command with --no-capture must NOT trigger auto-capture.
	noCapCmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "shell",
		NoCapture:   true,
	})
	if err != nil {
		t.Fatalf("Exec no-capture: %v", err)
	}
	eventuallyTrue(t, "no-capture command ended", func() bool {
		c, ok := eng.Command(noCapCmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	eng.retireVMs(ctx)
	if held, fresh := vmb.heldBases().get("hotbed"); fresh || held.Ref.Cell != 100 {
		t.Fatalf("--no-capture command should not capture base; held=(%+v, fresh=%v)", held, fresh)
	}

	// 3. A succeeding command triggers auto-capture once its VM stops, holds the
	// captured base, clears CaptureBase, and swaps the workspace to an ephemeral cell.
	okCmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "test",
	})
	if err != nil {
		t.Fatalf("Exec succeeding: %v", err)
	}
	eventuallyTrue(t, "succeeding command ended", func() bool {
		c, ok := eng.Command(okCmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	eng.retireVMs(ctx)

	eventuallyTrue(t, "workspace base captured and swapped to ephemeral", func() bool {
		cur, err := eng.Workspace(ws.Id)
		return err == nil && !cur.CaptureBase && cur.GetCladefsCell().GetCell() != initialCell
	})
	held, fresh := vmb.heldBases().get("hotbed")
	if held == nil || !fresh || !held.AutoCaptured || held.Ref.Cell != initialCell || held.Ref.Version == 0 {
		t.Fatalf("expected captured base on cell %d, got (%+v, fresh=%v)", initialCell, held, fresh)
	}
}

// On machined, as on every node, a captured base is in the bucket every
// node's cells are: the workspace that may be captured runs on a
// bucket-backed fork, capture drops its local copy and moves the workspace
// onto an ephemeral child, and releasing it deletes the child alone.
func TestVMBackendOnMachinedCapturesIntoTheBucket(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)
	onMachined(b)

	baseRef := cladefs.CellRef{Tenant: 0, Cell: 100, Version: 5}
	capCell, err := b.PrepareWorkspace(ctx, "ws-mac-cap", baseRef, 1, true)
	if err != nil {
		t.Fatalf("PrepareWorkspace machined capture: %v", err)
	}
	api.mu.Lock()
	if first := api.forkReqs[0]; forkReqEphemeral(first) {
		api.mu.Unlock()
		t.Fatalf("a workspace that may be captured forked an ephemeral cell: %+v", first)
	}
	api.mu.Unlock()
	if err := b.StopVM(ctx, "ws-mac-cap"); err != nil {
		t.Fatalf("StopVM: %v", err)
	}

	captured, newWsCell, err := b.CaptureWorkspaceBase(ctx, "ws-mac-cap", "hotbed", 0, &projectBase{
		BaseKey: "base-key-mac", SetupHash: "setup-mac", StepHashes: map[string]string{"go": "h1"},
		ScratchEpoch: 1, Repos: map[string]string{"hotbed": "aaaa"}, BaseCommitTime: 1700000000, CapturedAt: 1700000500000,
	})
	if err != nil {
		t.Fatalf("CaptureWorkspaceBase machined: %v", err)
	}
	if captured.Ref.Cell != capCell.GetCell() {
		t.Fatalf("captured base cell = %d, want %d", captured.Ref.Cell, capCell.GetCell())
	}
	if newWsCell == nil || newWsCell.GetCell() == capCell.GetCell() {
		t.Fatalf("machined workspace must fork onto a distinct child cell after capture, got %+v (base %d)", newWsCell, capCell.GetCell())
	}
	api.mu.Lock()
	// Dropped twice: the fork's local copy, synced, before it is taken again
	// with its upload interval; and the captured base's, once it is versioned.
	if len(api.dropped) != 2 || api.dropped[0] != captured.Ref.Cell || api.dropped[1] != captured.Ref.Cell {
		t.Fatalf("dropped %v, want the captured cell %d's local copy twice", api.dropped, captured.Ref.Cell)
	}
	lastFork := api.forkReqs[len(api.forkReqs)-1]
	if !forkReqEphemeral(lastFork) || lastFork.GetCell() != captured.Ref.Cell || lastFork.GetVersion() != captured.Ref.Version {
		t.Fatalf("machined post-capture fork must be ephemeral from captured version, got %+v", lastFork)
	}
	api.mu.Unlock()

	// Releasing the original workspace must delete only its child cell and
	// preserve the held base cell.
	if err := b.DeleteWorkspace(ctx, "ws-mac-cap"); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.deleted) != 1 || api.deleted[0] != newWsCell.GetCell() {
		t.Fatalf("releasing the workspace deleted %v, want its child cell %d alone, never the held base %d", api.deleted, newWsCell.GetCell(), captured.Ref.Cell)
	}
}

// onMachined makes b a backend on machined, whose daemon keeps its cells in
// the cluster's bucket.
func onMachined(b *VMBackend) {
	b.machined = &grpc.ClientConn{}
	b.mu.Lock()
	b.cfg.MachinedBucket = "s3://cells"
	b.mu.Unlock()
}

// Issue #23: a project with setup steps preserves StepHashes/SetupHash across
// auto-capture, and a --fresh workspace forked from the bare OS image must
// never auto-capture and poison the project's warm base.
func TestSteppedProjectPreservesStepsOnCaptureAndRefusesBareOSCapture(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, api, fl)

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		NodeID:  "node-1",
		Host:    "node-1",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:   &fake.Units{},
		System:  fake.NewSystem(),
		VM:      vmb,
		Runtime: vmb.Runtime(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	go eng.Run(ctx)

	baseKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	proj := &pb.HostedProject{
		Name:          "hotbed",
		ScratchEpoch:  1,
		SetupRevision: 6,
		Repos:         []*pb.Repo{{Id: "hotbed"}},
		Steps: []*pb.Step{
			{Name: "go-toolchain", Hash: "h-go"},
			{Name: "node", Hash: "h-node"},
		},
	}
	wantSteps := map[string]string{"go-toolchain": "h-go", "node": "h-node"}
	shared := &pb.SharedBase{
		Cell: &pb.CladefsCell{
			Tenant:  vmb.tenantID(),
			Cell:    200,
			Version: 5,
			BaseId:  "hotbed-vm-stepped",
			Project: "hotbed",
			Runtime: "vm",
		},
		BaseKey:      baseKey,
		SetupHash:    "setup-hash-1",
		ScratchEpoch: 1,
		Repos:        map[string]string{"hotbed": "1111111111111111111111111111111111111111"},
		StepHashes:   wantSteps,
		CapturedAt:   1000,
		// Built at an older revision (hosts changed since), with every step.
		SetupRevision: proto.Int64(4),
	}

	// 1. Fork from a valid stepped base and auto-capture: the captured base
	// must keep SetupHash and StepHashes so pickAutoCaptureBase accepts it.
	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:             "stepcap1",
		SessionId:      "test-sess",
		Agent:          "test",
		Repo:           "hotbed",
		SyncDir:        "/local/hotbed",
		SyncHost:       "laptop",
		Runtime:        "vm",
		Project:        proj,
		SharedBase:     shared,
		CaptureBase:    true,
		BaseCommit:     "2222222222222222222222222222222222222222",
		BaseCommitTime: 1700000100,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace stepped: %v", err)
	}
	eventuallyTrue(t, "stepped workspace ready", func() bool {
		got, err := eng.Workspace(ws.Id)
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	if got, _ := eng.Workspace(ws.Id); got.SetupRevision == nil || *got.SetupRevision != 6 {
		t.Fatalf("workspace forked from a base with every step: setup revision %v, want the project's, 6", got.SetupRevision)
	}
	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "test",
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	eventuallyTrue(t, "command succeeded", func() bool {
		c, ok := eng.Command(cmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	eng.retireVMs(ctx)
	eventuallyTrue(t, "stepped workspace captured", func() bool {
		held, fresh := vmb.heldBases().get("hotbed")
		return fresh && held != nil && held.AutoCaptured
	})
	held, _ := vmb.heldBases().get("hotbed")
	if held.SetupHash != "setup-hash-1" || held.StepHashes["go-toolchain"] != "h-go" || held.StepHashes["node"] != "h-node" ||
		held.SetupRevision == nil || *held.SetupRevision != 6 {
		t.Fatalf("captured stepped base lost step metadata: %+v", held)
	}
	if picked := pickAutoCaptureBase(held, nil, false, true, proj, baseKey); picked == nil || picked.BaseID != held.BaseID {
		t.Fatalf("pickAutoCaptureBase rejected newly captured stepped base: %+v", picked)
	}

	// 2. A --fresh workspace on a stepped project forks from the bare OS image
	// and must NEVER set CaptureBase=true even when requested.
	vmb.imagesMu.Lock()
	vmb.baseImages[baseKey] = cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 99, Version: 1}
	vmb.imagesMu.Unlock()
	freshWS, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:          "freshst1",
		SessionId:   "test-sess",
		Agent:       "test",
		Repo:        "hotbed",
		SyncDir:     "/local/hotbed",
		SyncHost:    "laptop",
		Runtime:     "vm",
		Project:     proj,
		Fresh:       true,
		CaptureBase: true,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace --fresh: %v", err)
	}
	eventuallyTrue(t, "fresh workspace ready", func() bool {
		got, err := eng.Workspace(freshWS.Id)
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	gotFresh, err := eng.Workspace(freshWS.Id)
	if err != nil {
		t.Fatal(err)
	}
	if gotFresh.SetupRevision == nil || *gotFresh.SetupRevision != 0 {
		t.Fatalf("--fresh workspace from the bare OS image: setup revision %v, want 0 (none of the steps)", gotFresh.SetupRevision)
	}
	if gotFresh.CaptureBase {
		t.Fatalf("--fresh workspace on stepped project must not be capture-eligible (would poison warm base)")
	}
}

// A Mac's machined keeps its cells in the bucket every node's are: its
// worker reports the bases it holds, as every node's does, and forks the
// one the controller hands it from another node.
func TestVMBackendOnMachinedReportsAndAdoptsSharedBases(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, baseKey := newTestVMBackend(t, api, fl)
	onMachined(vmb)

	vmb.heldBases().hold("localproj", &projectBase{
		Ref:          cladefs.CellRef{Tenant: 0, Cell: 100, Version: 5},
		BaseID:       "localproj-vm-cap-1",
		BaseKey:      baseKey,
		AutoCaptured: true,
	}, true, true)
	if _, _, held, _ := vmb.HeartbeatMeta(); len(held) != 1 || held[0].GetCell().GetCell() != 100 {
		t.Fatalf("machined HeartbeatMeta held = %+v, want the base on cell 100", held)
	}

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		NodeID:  "mac-node",
		Host:    "mac",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:   &fake.Units{},
		System:  fake.NewSystem(),
		VM:      vmb,
		Runtime: vmb.Runtime(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	baseKey = vmb.baseKeyFor(eng.cfg.BaseSpec)

	// The controller hands down another node's SharedBase (cell 777).
	remoteShared := &pb.SharedBase{
		Cell: &pb.CladefsCell{
			Tenant:  0,
			Cell:    777,
			Version: 12,
			BaseId:  "other-mac-cap",
			Project: "cladefs",
			Arch:    "arm64",
			Runtime: "vm",
		},
		BaseKey:      baseKey,
		AutoCaptured: true,
	}
	api.mu.Lock()
	api.cells[777] = true
	api.mu.Unlock()
	proj := &pb.HostedProject{
		Name:  "cladefs",
		Repos: []*pb.Repo{{Id: "cladefs", Url: "https://example.invalid/cladefs.git", Branch: "main"}},
	}
	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:         "macws1",
		SessionId:  "sess-mac",
		Agent:      "agent",
		Repo:       "cladefs",
		SyncDir:    "/local/cladefs",
		SyncHost:   "laptop",
		Runtime:    "vm",
		Project:    proj,
		SharedBase: remoteShared,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace on machined: %v", err)
	}
	if ws.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("fork of the shared base returned state %v, want IDLE", ws.State)
	}
	api.mu.Lock()
	forked := len(api.forkReqs) == 1 && api.forkReqs[0].GetCell() == 777 && api.forkReqs[0].GetVersion() == 12 && forkReqEphemeral(api.forkReqs[0])
	reqs := api.forkReqs
	api.mu.Unlock()
	if !forked {
		t.Fatalf("machined forks = %+v, want one ephemeral fork of the shared base, cell 777 version 12", reqs)
	}
	if held, _ := vmb.heldBases().get("cladefs"); held == nil || held.Ref.Cell != 777 {
		t.Fatalf("machined holds %+v for cladefs, want the shared base on cell 777", held)
	}
}

// Releasing a PREPARING cladefs workspace (e.g. a losing 2-host race) must
// cancel its in-flight prepare context immediately instead of hanging until
// ReleaseWorkspace times out.
func TestReleaseCancelsSlowCladefsPrepareAndDoesNotPoisonHeldBase(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	forkStarted := make(chan struct{}, 1)
	api.forkHook = func(fctx context.Context, _ *cladefsdv1.ForkCellRequest) error {
		select {
		case forkStarted <- struct{}{}:
		default:
		}
		<-fctx.Done()
		return fctx.Err()
	}
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, api, fl)

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		NodeID:  "node-slow",
		Host:    "slow",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:   &fake.Units{},
		System:  fake.NewSystem(),
		VM:      vmb,
		Runtime: vmb.Runtime(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	baseKey := vmb.baseKeyFor(eng.cfg.BaseSpec)

	shared := &pb.SharedBase{
		Cell: &pb.CladefsCell{
			Tenant:  0,
			Cell:    555,
			Version: 3,
			BaseId:  "demo-vm-shared",
			Project: "demo",
			Arch:    "arm64",
			Runtime: "vm",
		},
		BaseKey:      baseKey,
		AutoCaptured: true,
	}
	proj := &pb.HostedProject{
		Name:  "demo",
		Repos: []*pb.Repo{{Id: "demo", Url: "https://example.invalid/demo.git", Branch: "main"}},
	}

	// Start CreateWorkspace with a short caller context; prepare stays running
	// in the background until ReleaseWorkspace cancels forkCtx.
	createCtx, cancelCreate := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelCreate()
	_, _ = eng.CreateWorkspace(createCtx, &pb.CreateWorkspaceRequest{
		Id:         "slowws1",
		SessionId:  "sess-race",
		Agent:      "agent",
		Repo:       "demo",
		SyncDir:    "/local/demo",
		SyncHost:   "laptop",
		Runtime:    "vm",
		Project:    proj,
		SharedBase: shared,
	})
	select {
	case <-forkStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("ForkVersion never started")
	}

	relCtx, cancelRel := context.WithTimeout(ctx, 2*time.Second)
	defer cancelRel()
	if err := eng.ReleaseWorkspace(relCtx, "slowws1"); err != nil {
		t.Fatalf("ReleaseWorkspace blocked or failed on hung prepare: %v", err)
	}
	if held, _ := vmb.heldBases().get("demo"); held != nil {
		t.Fatalf("failed/canceled prepare poisoned heldBases with %+v", held)
	}
}

// A workspace's fast path goes by what the node knows of its project beyond
// what the controller sends (repo_steps.go known): a shared base lacking a
// step the project's config repo or repos are known to carry, or built from
// another base image than the one the config repo is known to say, is not
// forked; the workspace's base build reads the project again instead (here
// it cannot: its repo has no URL, which the failure says).
func TestFastPathGoesByWhatTheNodeKnowsOfTheProject(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		known func(e *Engine) projectKnown
	}{
		{"a known step the base lacks", func(e *Engine) projectKnown {
			return projectKnown{At: e.now(), Spec: e.cfg.BaseSpec, Steps: []*pb.Step{{Name: ".hotbed/10-deps", Hash: "h-deps"}}}
		}},
		{"another known base image", func(e *Engine) projectKnown {
			spec := e.cfg.BaseSpec
			spec.Extra = "apt-get install -y -qq ripgrep"
			return projectKnown{At: e.now(), Spec: spec}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			api := newStrictVMCladefsClient()
			fl := newFakeVMLauncher()
			vmb, _ := newTestVMBackend(t, api, fl)
			dir := t.TempDir()
			eng, err := NewEngine(ctx, EngineConfig{
				Dir: dir, NodeID: "node-1", Host: "node-1",
				Store: &fake.Store{Root: filepath.Join(dir, "volumes")}, Units: &fake.Units{}, System: fake.NewSystem(),
				VM: vmb, Runtime: vmb.Runtime(),
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}
			t.Cleanup(func() { eng.Close() })
			go eng.Run(ctx)
			eng.repoSteps.learn("hotbed", tc.known(eng))

			shared := &pb.SharedBase{
				Cell:         &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 100, Version: 5, BaseId: "hotbed-vm-seed", Project: "hotbed", Runtime: "vm"},
				BaseKey:      vmb.baseKeyFor(eng.cfg.BaseSpec),
				ScratchEpoch: 1,
				Repos:        map[string]string{"hotbed": "1111111111111111111111111111111111111111"},
				StepHashes:   map[string]string{"go": "h-go"},
				CapturedAt:   1000,
			}
			// A step of the project's own, which the shared base ran: the
			// project has steps, so its workspaces never start bare.
			if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
				Id: "fastws01", SessionId: "s", Agent: "a", Repo: "hotbed", SyncDir: "/local/hotbed", Runtime: "vm",
				Project:    &pb.HostedProject{Name: "hotbed", ScratchEpoch: 1, Repos: []*pb.Repo{{Id: "hotbed"}}, Steps: []*pb.Step{{Name: "go", Hash: "h-go"}}},
				SharedBase: shared,
			}); err != nil {
				t.Fatalf("CreateWorkspace: %v", err)
			}
			var got *pb.Workspace
			eventuallyTrue(t, "workspace to fail", func() bool {
				got, err = eng.Workspace("fastws01")
				return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_FAILED
			})
			if got.BaseId == "hotbed-vm-seed" || !strings.Contains(got.Reason, "repo URL must not be empty") {
				t.Fatalf("workspace = base %q, reason %q; want no fork of the shared base, and its base build reading the project", got.BaseId, got.Reason)
			}
		})
	}
}

// What the node knows, the shared base agrees with: it is forked, reading
// no remote.
func TestFastPathForksABaseThatHasWhatTheNodeKnows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, api, fl)
	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir: dir, NodeID: "node-1", Host: "node-1",
		Store: &fake.Store{Root: filepath.Join(dir, "volumes")}, Units: &fake.Units{}, System: fake.NewSystem(),
		VM: vmb, Runtime: vmb.Runtime(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	go eng.Run(ctx)
	eng.repoSteps.learn("hotbed", projectKnown{At: eng.now(), Spec: eng.cfg.BaseSpec, Steps: []*pb.Step{{Name: ".hotbed/10-deps", Hash: "h-deps"}}})
	shared := &pb.SharedBase{
		Cell:         &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 100, Version: 5, BaseId: "hotbed-vm-seed", Project: "hotbed", Runtime: "vm"},
		BaseKey:      vmb.baseKeyFor(eng.cfg.BaseSpec),
		ScratchEpoch: 1,
		Repos:        map[string]string{"hotbed": "1111111111111111111111111111111111111111"},
		StepHashes:   map[string]string{"go": "h-go", ".hotbed/10-deps": "h-deps"},
		CapturedAt:   1000,
	}
	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id: "fastws02", SessionId: "s", Agent: "a", Repo: "hotbed", SyncDir: "/local/hotbed", Runtime: "vm",
		Project:    &pb.HostedProject{Name: "hotbed", ScratchEpoch: 1, Repos: []*pb.Repo{{Id: "hotbed"}}, Steps: []*pb.Step{{Name: "go", Hash: "h-go"}}},
		SharedBase: shared,
	}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	eventuallyTrue(t, "workspace forked from the shared base", func() bool {
		got, err := eng.Workspace("fastws02")
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE && got.BaseId == "hotbed-vm-seed"
	})
}

// board 15057: when a stepped project takes the slow path (no warm base yet or
// warm base lacks newer setup steps, so ensureProjectBase runs first),
// CaptureBase=true (--capture-base or controller auto-capture) MUST still be
// honored on the resulting workspace fork rather than silently creating an
// ephemeral cell that can never capture.
func TestCaptureBaseHonoredOnSlowPathAfterEnsureProjectBase(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, api, fl)
	guests := newGuestTable()

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:             dir,
		NodeID:          "node-1",
		Host:            "node-1",
		Store:           &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:           &fake.Units{},
		System:          fake.NewSystem(),
		VM:              vmb,
		Runtime:         &guestRuntime{WorkspaceRuntime: vmb.Runtime(), g: guests},
		AllowLocalRepos: true,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	go eng.Run(ctx)

	baseKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	vmb.imagesMu.Lock()
	vmb.baseImages[baseKey] = cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 99, Version: 1}
	vmb.imagesMu.Unlock()

	proj := &pb.HostedProject{
		Name:          "unkernel",
		ScratchEpoch:  1,
		SetupRevision: 3,
		Steps: []*pb.Step{
			{Name: "apt-deps", Hash: "h-apt", Script: "true"},
			{Name: "wasi-sdk", Hash: "h-wasi", Script: "true"},
		},
	}

	// Seed a stale warm base lacking "wasi-sdk" so pickAutoCaptureBase returns
	// nil and CreateWorkspace enters the !fastPath -> ensureProjectBase branch.
	vmb.heldBases().hold("unkernel", &projectBase{
		Ref:           cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 150, Version: 1},
		BaseID:        "unkernel-vm-cap-stale",
		BaseKey:       baseKey,
		ScratchEpoch:  1,
		StepHashes:    map[string]string{"apt-deps": "h-apt"},
		SetupRevision: proto.Int64(1),
		AutoCaptured:  true,
		CapturedAt:    1000,
	}, false, true)

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:          "slowcap1",
		SessionId:   "mild-lemur",
		Agent:       "test",
		Repo:        "unkernel",
		SyncDir:     "/local/unkernel",
		SyncHost:    "laptop",
		Runtime:     "vm",
		Project:     proj,
		CaptureBase: true,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace slow path: %v", err)
	}

	// Complete the managed freshen command in the fake guest runtime without
	// touching host /work (absent on GitHub Actions runners).
	var freshenID string
	eventuallyTrue(t, "managed freshen command started", func() bool {
		guests.mu.Lock()
		defer guests.mu.Unlock()
		for id, c := range guests.cmds {
			if strings.HasPrefix(c.vm, "base-unkernel-vm-") && !c.exited {
				freshenID = id
				return true
			}
		}
		return false
	})
	guests.write(freshenID, "::hotbed:: step 1/2 apt-deps\n::hotbed:: step-done apt-deps 1000\n::hotbed:: step 2/2 wasi-sdk\n::hotbed:: step-done wasi-sdk 1000\n")
	guests.end(freshenID, 0)

	eventuallyTrue(t, "slow-path capture workspace ready", func() bool {
		got, err := eng.Workspace(ws.Id)
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	gotWS, err := eng.Workspace(ws.Id)
	if err != nil {
		t.Fatal(err)
	}
	if !gotWS.CaptureBase {
		t.Fatalf("slow-path workspace CaptureBase = false, want true (baseId=%s)", gotWS.BaseId)
	}
	if gotWS.BaseId == "unkernel-vm-cap-stale" {
		t.Fatalf("slow-path workspace fell back to stale base instead of newly freshened stepped base")
	}

	// Run a build command that exits 0, retire the VM, and verify the workspace
	// is captured as the project's new warm base.
	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	eventuallyTrue(t, "build command started in guest runtime", func() bool {
		return guests.started(ws.Id) == cmd.Id
	})
	guests.end(cmd.Id, 0)
	eventuallyTrue(t, "build command succeeded", func() bool {
		c, ok := eng.Command(cmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	eng.retireVMs(ctx)
	eventuallyTrue(t, "slow-path workspace auto-captured", func() bool {
		held, fresh := vmb.heldBases().get("unkernel")
		return fresh && held != nil && held.AutoCaptured && held.BaseID == "unkernel-vm-cap-slowcap1"
	})
	held, _ := vmb.heldBases().get("unkernel")
	if held.StepHashes["apt-deps"] != "h-apt" || held.StepHashes["wasi-sdk"] != "h-wasi" {
		t.Fatalf("captured base missing step hashes: %+v", held.StepHashes)
	}
}

func TestCompilerCacheEnvAndPath(t *testing.T) {
	t.Parallel()
	env := cacheEnv()
	for _, want := range []string{
		"CCACHE_DIR=/work/.hotbed/ccache",
		"CCACHE_MAXSIZE=20G",
		"CCACHE_NODISABLE=1",
		"SCCACHE_DIR=/work/.hotbed/sccache",
		"SCCACHE_CACHE_SIZE=20G",
		"SCCACHE_IDLE_TIMEOUT=0",
	} {
		found := false
		for _, kv := range env {
			if kv == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("cacheEnv() missing %q: %v", want, env)
		}
	}
	foundCcachePath := false
	for _, d := range cachePath {
		if d == "/usr/lib/ccache" {
			foundCcachePath = true
			break
		}
	}
	if !foundCcachePath {
		t.Errorf("cachePath missing /usr/lib/ccache: %v", cachePath)
	}
}

func TestEngineExplicitCaptureAndAutoPromoteEphemeralWorkspace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	guests := newGuestTable()
	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-cap",
		Host:             "vm-cap",
		ControllerNodeID: "ctrl-1",
		Store:            store,
		VM:               vmb,
		Runtime:          &guestRuntime{WorkspaceRuntime: vmb.Runtime(), g: guests},
		Units:            units,
		System:           fake.NewSystem(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	go eng.Run(ctx)

	baseKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	vmb.imagesMu.Lock()
	vmb.baseImages[baseKey] = cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 10, Version: 1}
	vmb.imagesMu.Unlock()

	if !hasCap(eng.resources.GetCapabilities(), "capture-base") {
		t.Fatalf("capabilities = %v, want capture-base", eng.resources.GetCapabilities())
	}

	// 1. Create a routine ephemeral workspace (captureBase=false).
	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-bigbuild",
		SessionId: "s1",
		Agent:     "agent-1",
		Project:   &pb.HostedProject{Name: "browsish"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if ws.CaptureBase {
		t.Fatal("routine workspace should start ephemeral (captureBase=false)")
	}
	ws = waitForWorkspaceIdle(t, eng, ws) // it has its cell only then
	origCell := ws.CladefsCell.GetCell()

	// 2. Small build (own < 64 MiB): stays strictly ephemeral, no capture.
	smallCmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec small: %v", err)
	}
	eventuallyTrue(t, "small cmd started", func() bool { return guests.started(ws.Id) == smallCmd.Id })
	guests.end(smallCmd.Id, 0)
	eventuallyTrue(t, "small cmd succeeded", func() bool {
		c, ok := eng.Command(smallCmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	eng.retireVMs(ctx)
	time.Sleep(50 * time.Millisecond)
	if held, _ := vmb.heldBases().get("browsish"); held != nil {
		t.Fatalf("small ephemeral build unexpectedly captured: %+v", held)
	}

	// 3. Large build writing >= 64 MiB (e.g. warmed ccache/sccache): automatically
	// captured as the project's new warm base.
	capi.mu.Lock()
	if capi.cellOwn == nil {
		capi.cellOwn = map[uint64]uint64{}
	}
	capi.cellOwn[origCell] = 128 << 20
	capi.mu.Unlock()

	bigCmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec big: %v", err)
	}
	eventuallyTrue(t, "big cmd started", func() bool { return guests.started(ws.Id) == bigCmd.Id })
	guests.end(bigCmd.Id, 0)
	eventuallyTrue(t, "big cmd succeeded", func() bool {
		c, ok := eng.Command(bigCmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	eventuallyTrue(t, "auto-promote scheduled", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		w := eng.workspaces[ws.Id]
		return w != nil && (w.capturePending || w.capturing || w.ws().CladefsCell.GetCell() != origCell)
	})
	// Advance workspace idle age past ephemeralAutoPromoteIdleGrace so retireVMs
	// finalizes the deferred ephemeral auto-promote on an abundant-RAM host.
	eng.mu.Lock()
	if w := eng.workspaces[ws.Id]; w != nil {
		w.ws().LastActiveAt = eng.now().Add(-(ephemeralAutoPromoteIdleGrace + time.Second)).UnixMilli()
	}
	eng.mu.Unlock()
	eng.retireVMs(ctx)
	eventuallyTrue(t, "ephemeral workspace auto-promoted as warm base", func() bool {
		held, fresh := vmb.heldBases().get("browsish")
		if !fresh || held == nil || !held.AutoCaptured || held.Ref.Cell == origCell {
			return false
		}
		eng.mu.Lock()
		defer eng.mu.Unlock()
		w := eng.workspaces[ws.Id]
		return w != nil && !w.capturing && w.ws().CladefsCell.GetCell() != origCell
	})

	// 4. Explicit CaptureWorkspaceBase RPC captures the swapped ephemeral child
	// on demand, even within the automatic cooldown window, and forwards fencingToken.
	afterAuto, err := eng.Workspace(ws.Id)
	if err != nil {
		t.Fatal(err)
	}
	secondCell := afterAuto.CladefsCell.GetCell()
	if secondCell == origCell {
		t.Fatalf("expected swapped ephemeral child after auto-promote, still on %d", origCell)
	}
	shared, err := eng.CaptureWorkspaceBase(ctx, &pb.CaptureWorkspaceBaseRequest{
		WorkspaceId:  ws.Id,
		FencingToken: 123,
	})
	if err != nil {
		t.Fatalf("explicit CaptureWorkspaceBase: %v", err)
	}
	if shared.GetCell().GetCell() == secondCell || shared.GetCell().GetVersion() == 0 || shared.GetCell().GetFencingToken() != 123 {
		t.Fatalf("explicit CaptureWorkspaceBase = %+v, want a copy of cell %d, token 123", shared, secondCell)
	}
	held, _ := vmb.heldBases().get("browsish")
	if held == nil || held.Ref.Cell != shared.GetCell().GetCell() || held.FencingToken != 123 {
		t.Fatalf("held base after explicit capture = %+v, want cell %d token 123", held, shared.GetCell().GetCell())
	}
}

func TestVMBackendPreservedCaptureDropAndResume(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	b, _ := newTestVMBackend(t, api, fl)

	baseRef := cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}
	capCell, err := b.PrepareWorkspace(ctx, "ws-cap1", baseRef, 10, true)
	if err != nil {
		t.Fatalf("PrepareWorkspace capture: %v", err)
	}
	b.SetPreserveCaptureCell("ws-cap1", true)

	// Releasing a preserved uncaptured workspace must drop locally and NEVER delete from R2.
	_ = b.StopVM(ctx, "ws-cap1")
	if err := b.DeleteWorkspace(ctx, "ws-cap1"); err != nil {
		t.Fatalf("DeleteWorkspace preserved: %v", err)
	}
	api.mu.Lock()
	for _, id := range api.deleted {
		if id == capCell.GetCell() {
			api.mu.Unlock()
			t.Fatalf("DeleteWorkspace deleted preserved capture cell %d from R2", capCell.GetCell())
		}
	}
	api.mu.Unlock()

	// ResumeCaptureWorkspace takes over the exact same cell at a higher fencing token
	// with incremental upload interval (15s) and fences via PlaceCell.
	resumedCell, err := b.ResumeCaptureWorkspace(ctx, "ws-cap2", cladefs.CellRef{Tenant: capCell.GetTenant(), Cell: capCell.GetCell()}, 20)
	if err != nil {
		t.Fatalf("ResumeCaptureWorkspace: %v", err)
	}
	if resumedCell.GetCell() != capCell.GetCell() || resumedCell.GetFencingToken() != 20 {
		t.Fatalf("resumedCell = %+v, want cell %d token 20", resumedCell, capCell.GetCell())
	}
	api.mu.Lock()
	lastCreate := api.createReqs[len(api.createReqs)-1]
	wantMs := uint64(captureUploadInterval / time.Millisecond)
	if lastCreate.GetCell() != capCell.GetCell() || lastCreate.GetToken() != 20 || lastCreate.GetUploadIntervalMs() != wantMs {
		api.mu.Unlock()
		t.Fatalf("ResumeCaptureWorkspace TakeCell req = %+v, want cell=%d token=20 uploadInterval=%d", lastCreate, capCell.GetCell(), wantMs)
	}
	api.mu.Unlock()

	// Completing CaptureWorkspaceBase publishes the base, swaps to an ephemeral child,
	// and clears preserve so subsequent DeleteWorkspace deletes only the ephemeral child.
	_ = b.StopVM(ctx, "ws-cap2")
	captured, ephemChild, err := b.CaptureWorkspaceBase(ctx, "ws-cap2", "hotbed", 20, &projectBase{
		BaseKey: "base-key-1", SetupHash: "sh1", StepHashes: map[string]string{"deps": "hd"},
		ScratchEpoch: 1, CapturedAt: 1700000600000,
	})
	if err != nil {
		t.Fatalf("CaptureWorkspaceBase after resume: %v", err)
	}
	if captured.Ref.Cell != capCell.GetCell() || captured.FencingToken != 20 {
		t.Fatalf("captured = %+v, want cell %d token 20", captured, capCell.GetCell())
	}
	if err := b.DeleteWorkspace(ctx, "ws-cap2"); err != nil {
		t.Fatalf("DeleteWorkspace post-capture ephemeral child: %v", err)
	}
	api.mu.Lock()
	deletedChild, deletedCap := false, false
	for _, id := range api.deleted {
		if id == ephemChild.GetCell() {
			deletedChild = true
		}
		if id == capCell.GetCell() {
			deletedCap = true
		}
	}
	api.mu.Unlock()
	if !deletedChild || deletedCap {
		t.Fatalf("post-capture DeleteWorkspace deletedChild=%v deletedCap=%v, want true/false", deletedChild, deletedCap)
	}
}

func TestEngineResumableCaptureAcrossCrashAndRelease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	guests := newGuestTable()
	units := &fake.Units{}
	t.Cleanup(units.Close)

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              dir,
		NodeID:           "node-1",
		Host:             "node-1",
		ControllerNodeID: "ctrl-1",
		Store:            &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:            units,
		System:           fake.NewSystem(),
		VM:               vmb,
		Runtime:          &guestRuntime{WorkspaceRuntime: vmb.Runtime(), g: guests},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	go eng.Run(ctx)

	if !hasCap(eng.resources.GetCapabilities(), "capture-resume") {
		t.Fatalf("capabilities = %v, want capture-resume", eng.resources.GetCapabilities())
	}

	shared := &pb.SharedBase{
		Cell: &pb.CladefsCell{
			Tenant:  vmb.tenantID(),
			Cell:    100,
			Version: 5,
			BaseId:  "hotbed-vm-seed",
			Project: "hotbed",
			Runtime: "vm",
		},
		BaseKey:       vmb.baseKeyFor(eng.cfg.BaseSpec),
		SetupHash:     "setup-h1",
		StepHashes:    map[string]string{"go": "h-go"},
		SetupRevision: proto.Int64(3),
		ScratchEpoch:  2,
		Repos:         map[string]string{"hotbed": "1111111111111111111111111111111111111111"},
		CapturedAt:    1000,
	}

	// 1. Start a persistent resumable capture workspace.
	ws1, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:                  "capws-a1",
		SessionId:           "sess-1",
		Agent:               "agent",
		Repo:                "hotbed",
		SyncDir:             "/local/hotbed",
		SyncHost:            "laptop",
		Runtime:             "vm",
		Project:             &pb.HostedProject{Name: "hotbed", ScratchEpoch: 2, SetupRevision: 3, Steps: []*pb.Step{{Name: "go", Hash: "h-go"}}, Repos: []*pb.Repo{{Id: "hotbed"}}},
		SharedBase:          shared,
		FencingToken:        11,
		CaptureBase:         true,
		CaptureId:           "cap-abcd1234",
		PreserveCaptureCell: true,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace capture 1: %v", err)
	}
	eventuallyTrue(t, "ws1 ready", func() bool {
		got, err := eng.Workspace(ws1.Id)
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	ready1, err := eng.Workspace(ws1.Id)
	if err != nil {
		t.Fatal(err)
	}
	if ready1.CaptureId != "cap-abcd1234" || !ready1.CaptureBase || ready1.CaptureMeta == nil {
		t.Fatalf("ws1 capture fields = id=%q base=%v meta=%+v", ready1.CaptureId, ready1.CaptureBase, ready1.CaptureMeta)
	}
	if ready1.CaptureMeta.StepHashes["go"] != "h-go" || ready1.CaptureMeta.GetSetupRevision() != 3 {
		t.Fatalf("ws1 capture meta = %+v, want step go=h-go rev=3", ready1.CaptureMeta)
	}
	origCell := ready1.GetCladefsCell().GetCell()

	// 2. Failing command leaves capture uncaptured; releasing ws1 drops local copy
	// WITHOUT deleting the persistent bucket cell from R2.
	failCmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws1.Id,
		Args:        []string{"sh", "-c", "false"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec failing: %v", err)
	}
	eventuallyTrue(t, "failCmd started", func() bool { return guests.started(ws1.Id) == failCmd.Id })
	guests.end(failCmd.Id, 1)
	eventuallyTrue(t, "failCmd failed", func() bool {
		c, ok := eng.Command(failCmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_FAILED
	})
	if err := eng.ReleaseWorkspace(ctx, ws1.Id); err != nil {
		t.Fatalf("ReleaseWorkspace ws1: %v", err)
	}
	capi.mu.Lock()
	for _, id := range capi.deleted {
		if id == origCell {
			capi.mu.Unlock()
			t.Fatalf("ReleaseWorkspace deleted preserved capture cell %d from R2", origCell)
		}
	}
	capi.mu.Unlock()

	// 3. Resume the capture in a brand-new workspace using ResumeCaptureTarget,
	// run a succeeding build, and verify it captures with restored StepHashes.
	ws2, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:                  "capws-a2",
		SessionId:           "sess-2",
		Agent:               "agent",
		Repo:                "hotbed",
		SyncDir:             "/local/hotbed",
		SyncHost:            "laptop",
		Runtime:             "vm",
		Project:             &pb.HostedProject{Name: "hotbed", ScratchEpoch: 2, SetupRevision: 3, Steps: []*pb.Step{{Name: "go", Hash: "h-go"}}, Repos: []*pb.Repo{{Id: "hotbed"}}},
		FencingToken:        22,
		CaptureBase:         true,
		CaptureId:           "cap-abcd1234",
		PreserveCaptureCell: true,
		ResumeCapture:       "cap-abcd1234",
		ResumeCaptureTarget: &pb.WorkspaceCapture{
			Id:      "cap-abcd1234",
			Project: "hotbed",
			Runtime: "vm",
			Cell:    ready1.CladefsCell,
			Meta:    ready1.CaptureMeta,
		},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace resume capture: %v", err)
	}
	eventuallyTrue(t, "ws2 ready", func() bool {
		got, err := eng.Workspace(ws2.Id)
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	ready2, err := eng.Workspace(ws2.Id)
	if err != nil {
		t.Fatal(err)
	}
	if ready2.GetCladefsCell().GetCell() != origCell || ready2.CaptureId != "cap-abcd1234" || !ready2.CaptureBase {
		t.Fatalf("ws2 = cell=%d captureId=%q captureBase=%v, want cell=%d", ready2.GetCladefsCell().GetCell(), ready2.CaptureId, ready2.CaptureBase, origCell)
	}

	okCmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws2.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec succeeding: %v", err)
	}
	eventuallyTrue(t, "okCmd started", func() bool { return guests.started(ws2.Id) == okCmd.Id })
	guests.end(okCmd.Id, 0)
	eventuallyTrue(t, "okCmd succeeded", func() bool {
		c, ok := eng.Command(okCmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	eng.retireVMs(ctx)
	eventuallyTrue(t, "resumed capture published as warm base", func() bool {
		held, fresh := vmb.heldBases().get("hotbed")
		return fresh && held != nil && held.Ref.Cell == origCell && held.StepHashes["go"] == "h-go" && held.FencingToken == 22
	})
	afterCap, err := eng.Workspace(ws2.Id)
	if err != nil {
		t.Fatal(err)
	}
	if afterCap.CaptureBase || afterCap.CaptureId != "" || afterCap.GetCladefsCell().GetCell() == origCell {
		t.Fatalf("ws2 after capture = captureBase=%v captureId=%q cell=%d, want swapped ephemeral", afterCap.CaptureBase, afterCap.CaptureId, afterCap.GetCladefsCell().GetCell())
	}

	// 4. DeleteWorkspaceCapture via Service refuses non-controller callers and deletes for controller.
	svc := &Service{E: eng}
	nonCtrlCtx := httpx.WithPeer(ctx, httpx.Peer{NodeID: "other", Login: "someone"})
	if _, err := svc.DeleteWorkspaceCapture(nonCtrlCtx, &pb.DeleteWorkspaceCaptureRequest{Id: "cap-del", Cell: &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 999}}); api.CodeOf(err) != api.CodeNotAuthorized {
		t.Fatalf("non-controller DeleteWorkspaceCapture err = %v, want CodeNotAuthorized", err)
	}
	ctrlCtx := httpx.WithPeer(ctx, httpx.Peer{NodeID: "ctrl-1", Login: "owner"})
	if resp, err := svc.DeleteWorkspaceCapture(ctrlCtx, &pb.DeleteWorkspaceCaptureRequest{Id: "cap-del", Cell: &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 999}}); err != nil || !resp.Deleted {
		t.Fatalf("controller DeleteWorkspaceCapture = %+v, %v", resp, err)
	}
}

func TestEngineThrowawayCaptureBaseCapturesBeforeRelease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	guests := newGuestTable()
	units := &fake.Units{}
	t.Cleanup(units.Close)

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		NodeID:  "node-1",
		Host:    "node-1",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:   units,
		System:  fake.NewSystem(),
		VM:      vmb,
		Runtime: &guestRuntime{WorkspaceRuntime: vmb.Runtime(), g: guests},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	go eng.Run(ctx)

	baseKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	vmb.imagesMu.Lock()
	vmb.baseImages[baseKey] = cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 10, Version: 1}
	vmb.imagesMu.Unlock()

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:                  "capfork1",
		SessionId:           "sess-fork",
		Agent:               "agent",
		Runtime:             "vm",
		Throwaway:           true,
		CaptureBase:         true,
		CaptureId:           "cap-fork1",
		PreserveCaptureCell: true,
		FencingToken:        31,
		Project:             &pb.HostedProject{Name: "scratch"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace throwaway capture: %v", err)
	}
	eventuallyTrue(t, "throwaway capture ws ready", func() bool {
		got, err := eng.Workspace(ws.Id)
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})
	ready, err := eng.Workspace(ws.Id)
	if err != nil {
		t.Fatal(err)
	}
	origCell := ready.GetCladefsCell().GetCell()

	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	eventuallyTrue(t, "cmd started", func() bool { return guests.started(ws.Id) == cmd.Id })
	guests.end(cmd.Id, 0)
	eventuallyTrue(t, "cmd succeeded", func() bool {
		c, ok := eng.Command(cmd.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	// Before retireVMs runs capture, throwawaySpentLocked must hold off releasing ws.
	eng.mu.Lock()
	why := eng.throwawaySpentLocked(eng.workspaces[ws.Id])
	eng.mu.Unlock()
	if why != "" {
		t.Fatalf("throwawaySpentLocked while capturePending = %q, want empty", why)
	}

	eng.retireVMs(ctx)
	eventuallyTrue(t, "throwaway capture published as warm base", func() bool {
		held, fresh := vmb.heldBases().get("scratch")
		return fresh && held != nil && held.Ref.Cell == origCell && held.FencingToken == 31
	})
}

func TestAutoCaptureRefusesStaleEpochOrBaseKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	guests := newGuestTable()
	units := &fake.Units{}
	t.Cleanup(units.Close)

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		NodeID:  "node-1",
		Host:    "node-1",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:   units,
		System:  fake.NewSystem(),
		VM:      vmb,
		Runtime: &guestRuntime{WorkspaceRuntime: vmb.Runtime(), g: guests},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	curKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	heldBase := &projectBase{
		Ref:          cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 900, Version: 1},
		BaseID:       "cladefs-vm-cur",
		BaseKey:      curKey,
		ScratchEpoch: 8,
		StepHashes:   map[string]string{"deps": "h1"},
		CapturedAt:   1000,
	}
	vmb.heldBases().hold("cladefs", heldBase, false, false)

	// 1. Workspace forked under an older scratchEpoch (7) must never promote or
	// capture over heldBase (epoch 8), even with >64 MiB own bytes.
	oldEpochWS := &workspace{
		rec: &pb.WorkspaceRecord{
			BaseKey:      curKey,
			ScratchEpoch: 7,
			StepHashes:   map[string]string{"deps": "h1"},
			CaptureBase:  true,
			Workspace: &pb.Workspace{
				Id:          "old-ep-ws",
				Project:     "cladefs",
				Runtime:     "vm",
				State:       idle,
				CaptureBase: true,
				CladefsCell: &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 901},
			},
		},
	}
	// 2. Workspace forked from an older baseKey (e.g. 64 GiB base) must never
	// promote or capture over heldBase (256 GiB base), even at the same epoch.
	oldKeyWS := &workspace{
		rec: &pb.WorkspaceRecord{
			BaseKey:      "baseimg-old-64g",
			ScratchEpoch: 8,
			StepHashes:   map[string]string{"deps": "h1"},
			Workspace: &pb.Workspace{
				Id:          "old-key-ws",
				Project:     "cladefs",
				Runtime:     "vm",
				State:       idle,
				CladefsCell: &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 902, ForkedFrom: &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 900, Version: 1}},
			},
		},
	}

	capi.mu.Lock()
	if capi.cellOwn == nil {
		capi.cellOwn = map[uint64]uint64{}
	}
	capi.cellOwn[901] = 128 << 20
	capi.cellOwn[902] = 128 << 20
	capi.mu.Unlock()

	eng.mu.Lock()
	eng.workspaces[oldEpochWS.ws().Id] = oldEpochWS
	eng.workspaces[oldKeyWS.ws().Id] = oldKeyWS
	// Check both retroactive promotion (oldKeyWS) and direct capture (oldEpochWS).
	eng.maybePromoteCaptureLocked(oldKeyWS)
	if oldKeyWS.promoteChecking || oldKeyWS.capturePending {
		eng.mu.Unlock()
		t.Fatalf("stale BaseKey workspace must not schedule retroactive promotion")
	}
	oldEpochWS.capturePending = true
	eng.mu.Unlock()

	done := make(chan struct{})
	eng.runWorkspaceCapture(ctx, oldEpochWS, vmb, done)

	got, _ := vmb.heldBases().get("cladefs")
	if got == nil || got.Ref.Cell != 900 || got.ScratchEpoch != 8 || got.BaseKey != curKey {
		t.Fatalf("held base was overwritten by stale workspace: %+v", got)
	}
	eng.mu.Lock()
	if oldEpochWS.capturePending {
		eng.mu.Unlock()
		t.Fatalf("runWorkspaceCapture should clear capturePending on stale workspace")
	}
	eng.mu.Unlock()
}

func TestSyncDrainsBundleBeforeCaptureWaitAndSkipsWithoutBlocking(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              dir,
		Host:             "test-node",
		NodeID:           "node-1",
		EnableNativeHost: true,
		System:           fake.NewSystem(),
		Store:            store,
		Units:            &fake.Units{},
		BaseImage:        fake.BaseImage(store),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-cap-sync",
		SessionId: "sess-1",
		Agent:     "agent",
		Repo:      "app",
		Runtime:   runtime.KindHost,
		Project: &pb.HostedProject{
			Name:  "app",
			Repos: []*pb.Repo{{Id: "app", Url: "https://example.com/app.git"}},
		},
	}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	// Pretend a background auto-capture is running on ws-cap-sync.
	capDone := make(chan struct{})
	eng.mu.Lock()
	w := eng.workspaces["ws-cap-sync"]
	w.capturing = true
	w.captureDone = capDone
	w.ws().Repos[0].Tree = "tree-same"
	w.ws().Repos[0].Head = "commit-same"
	eng.mu.Unlock()

	// 1. A matching-tree skip sync must return immediately without blocking on captureDone.
	res, err := eng.Sync(ctx, &pb.SyncHeader{
		WorkspaceId: "ws-cap-sync",
		Repo:        "app",
		Tree:        "tree-same",
	}, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("skip Sync while capturing: %v", err)
	}
	if !res.GetSkipped() {
		t.Fatalf("skip Sync = %+v, want Skipped=true", res)
	}

	// 2. A bundle-bearing sync must drain the incoming bundle stream BEFORE
	// blocking on captureDone so large bundles cannot overflow tunnelQueue.
	drained := make(chan struct{})
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("not-a-real-git-bundle"))
		_ = pw.Close()
		close(drained)
	}()

	syncCtx, syncCancel := context.WithCancel(ctx)
	syncDone := make(chan error, 1)
	go func() {
		_, serr := eng.Sync(syncCtx, &pb.SyncHeader{
			WorkspaceId: "ws-cap-sync",
			Repo:        "app",
			Commit:      "commit-new",
			Tree:        "tree-new",
		}, pr)
		syncDone <- serr
	}()

	select {
	case <-drained:
		// Bundle was completely drained even while captureDone is still open!
	case <-time.After(3 * time.Second):
		syncCancel()
		close(capDone)
		t.Fatal("Sync did not drain bundle before waiting on captureDone")
	}

	// Sync should now be waiting on captureDone; canceling syncCtx unblocks it cleanly.
	syncCancel()
	select {
	case err := <-syncDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Sync err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		close(capDone)
		t.Fatal("Sync did not unblock when context was canceled while waiting on captureDone")
	}
	close(capDone)
}

// Regression test for board 16443: CaptureWorkspaceBase must normalize /work
// ownership even when the workspace's VM was already stopped without
// NormalizeWorkOwner (e.g. normal idle retire or explicit capture after a
// non-capturing command), while skipping any extra boot when StopVMForCapture
// already normalized that exact cell.
func TestVMBackendCaptureWorkspaceBaseNormalizesAlreadyStoppedVM(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()

	var mu sync.Mutex
	var shutdownReqs []*guestdv1.ShutdownRequest
	var failShutdown bool

	sockDir, err := os.MkdirTemp("/tmp", "hb-capnorm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "guestd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/guestd.v1.GuestService/Health", func(w http.ResponseWriter, r *http.Request) {
		b, _ := proto.Marshal(&guestdv1.HealthResponse{})
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/guestd.v1.GuestService/Shutdown", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req guestdv1.ShutdownRequest
		_ = proto.Unmarshal(body, &req)
		mu.Lock()
		shutdownReqs = append(shutdownReqs, &req)
		fail := failShutdown
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"internal","message":"normalize /work ownership: eperm"}`))
			return
		}
		var resp guestdv1.ShutdownResponse
		if req.GetNormalizeWorkOwner() {
			resp.RepoHeads = []*guestdv1.RepoHead{{
				Repo:         "d7",
				Head:         "bf73d28bd0000000000000000000000000000001",
				AnchorCommit: "bf73d28bd0000000000000000000000000000001",
				CommitTime:   1_798_204_800,
			}}
		}
		b, _ := proto.Marshal(&resp)
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/guestd.v1.GuestService/CopyDisk", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	dialer := func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: sock})
	}

	runDir, err := os.MkdirTemp("/tmp", "hb-caprun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	b := newTestVMBackendAt(t, capi, fl, t.TempDir(), runDir, dialer)
	baseRef := cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}

	// 1. VM stopped via normal StopVM (NormalizeWorkOwner=false): CaptureWorkspaceBase
	// must boot the VM and run StopForCapture (NormalizeWorkOwner=true) before publishing.
	if _, err := b.PrepareWorkspace(ctx, "ws-unnorm", baseRef, 1, false); err != nil {
		t.Fatalf("PrepareWorkspace ws-unnorm: %v", err)
	}
	if _, err := b.EnsureVM(ctx, "ws-unnorm", unit.VMBoot{}); err != nil {
		t.Fatalf("EnsureVM ws-unnorm: %v", err)
	}
	if err := b.StopVM(ctx, "ws-unnorm"); err != nil {
		t.Fatalf("StopVM ws-unnorm: %v", err)
	}
	mu.Lock()
	if len(shutdownReqs) != 1 || shutdownReqs[0].GetNormalizeWorkOwner() {
		mu.Unlock()
		t.Fatalf("after normal StopVM: reqs = %+v, want 1 req with NormalizeWorkOwner=false", shutdownReqs)
	}
	mu.Unlock()

	capturedUnnorm, _, err := b.CaptureWorkspaceBase(ctx, "ws-unnorm", "cladefs", 10, &projectBase{
		BaseKey:       "k",
		Repos:         map[string]string{"d7": "21fe729da3ad078066bc16b9a617fdb68ec2fdf8"},
		CheckoutHeads: map[string]string{"d7": "21fe729da3ad078066bc16b9a617fdb68ec2fdf8"},
	})
	if err != nil {
		t.Fatalf("CaptureWorkspaceBase ws-unnorm: %v", err)
	}
	if got := capturedUnnorm.Repos["d7"]; got != "bf73d28bd0000000000000000000000000000001" {
		t.Fatalf("ws-unnorm captured Repos[d7] = %q, want probed guest HEAD", got)
	}
	mu.Lock()
	if len(shutdownReqs) != 2 || !shutdownReqs[1].GetNormalizeWorkOwner() || !shutdownReqs[1].GetSyncFs() {
		mu.Unlock()
		t.Fatalf("after CaptureWorkspaceBase on un-normalized stopped VM: reqs = %+v, want second req with NormalizeWorkOwner=true SyncFs=true", shutdownReqs)
	}
	mu.Unlock()

	// 2. VM already stopped cleanly via StopVMForCapture: CaptureWorkspaceBase
	// must NOT boot a second VM and must still apply the repo HEADs probed by
	// StopVMForCapture (#19823).
	if _, err := b.PrepareWorkspace(ctx, "ws-norm", baseRef, 2, false); err != nil {
		t.Fatalf("PrepareWorkspace ws-norm: %v", err)
	}
	if _, err := b.EnsureVM(ctx, "ws-norm", unit.VMBoot{}); err != nil {
		t.Fatalf("EnsureVM ws-norm: %v", err)
	}
	if err := b.StopVMForCapture(ctx, "ws-norm"); err != nil {
		t.Fatalf("StopVMForCapture ws-norm: %v", err)
	}
	mu.Lock()
	beforeCap := len(shutdownReqs)
	mu.Unlock()
	capturedNorm, _, err := b.CaptureWorkspaceBase(ctx, "ws-norm", "cladefs", 11, &projectBase{
		BaseKey:       "k",
		Repos:         map[string]string{"d7": "21fe729da3ad078066bc16b9a617fdb68ec2fdf8"},
		CheckoutHeads: map[string]string{"d7": "21fe729da3ad078066bc16b9a617fdb68ec2fdf8"},
	})
	if err != nil {
		t.Fatalf("CaptureWorkspaceBase ws-norm: %v", err)
	}
	if got := capturedNorm.Repos["d7"]; got != "bf73d28bd0000000000000000000000000000001" || capturedNorm.BaseCommitTime != 1_798_204_800 {
		t.Fatalf("ws-norm captured = (%q, %d), want probed guest HEAD and commit time", got, capturedNorm.BaseCommitTime)
	}
	mu.Lock()
	afterCap := len(shutdownReqs)
	mu.Unlock()
	if afterCap != beforeCap {
		t.Fatalf("CaptureWorkspaceBase re-booted already-normalized VM: shutdown reqs grew from %d to %d", beforeCap, afterCap)
	}

	// 3. When StopVMForCapture fails (e.g. guest normalization error), the cell
	// must NOT be marked normalized, and CaptureWorkspaceBase must fail if
	// normalization still fails rather than publishing an un-normalized base.
	if _, err := b.PrepareWorkspace(ctx, "ws-fail", baseRef, 3, false); err != nil {
		t.Fatalf("PrepareWorkspace ws-fail: %v", err)
	}
	if _, err := b.EnsureVM(ctx, "ws-fail", unit.VMBoot{}); err != nil {
		t.Fatalf("EnsureVM ws-fail: %v", err)
	}
	mu.Lock()
	failShutdown = true
	mu.Unlock()
	if err := b.StopVMForCapture(ctx, "ws-fail"); err == nil {
		t.Fatal("StopVMForCapture with failing guestd Shutdown should fail")
	}
	if _, _, err := b.CaptureWorkspaceBase(ctx, "ws-fail", "cladefs", 12, &projectBase{BaseKey: "k"}); err == nil {
		t.Fatal("CaptureWorkspaceBase must fail when guest normalization fails")
	}
}

// A zero-file sync can still install a synthetic commit. Auto-capture must
// leave the next skipped sync expecting that commit, not the upstream anchor.
func TestCapturePreservesCheckoutIdentity(t *testing.T) {
	t.Parallel()
	const anchor = "4ef10691b2df40992d4573c2b197adc8c311f249"
	const syncHead = "651cd141b10544c8885ba5abcd21253e1d55548e"
	const tree = "81b55d7920426e246083144fd582508bee6def66"
	repo := &pb.WorkspaceRepo{Repo: "cladefs", Head: syncHead, Tree: tree, AnchorCommit: anchor}
	w := &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Repos: []*pb.WorkspaceRepo{repo}}}}
	for _, probe := range []string{"", syncHead} {
		captured, _ := workspaceCaptureMetaLocked(w, 0)
		applyCaptureRepoHeads(captured, []*guestdv1.RepoHead{{Repo: repo.Repo, Head: probe}})
		applyCapturedReposLocked(w, captured)
		if repo.Head != syncHead || repo.Tree != tree || repo.BaseCommit != anchor || captured.Repos[repo.Repo] != anchor {
			t.Fatalf("probe %q: capture confused checkout and upstream: %v", probe, repo)
		}
	}

	// A real in-guest checkout makes the previous tree unsafe to skip.
	captured, _ := workspaceCaptureMetaLocked(w, 0)
	applyCaptureRepoHeads(captured, []*guestdv1.RepoHead{{Repo: repo.Repo, Head: anchor}})
	applyCapturedReposLocked(w, captured)
	if repo.Head != anchor || repo.Tree != "" {
		t.Fatalf("changed checkout kept stale sync metadata: %v", repo)
	}
}

func TestApplyCaptureRepoHeads(t *testing.T) {
	t.Parallel()
	const (
		oldBase  = "21fe729da3ad078066bc16b9a617fdb68ec2fdf8"
		newHead  = "bf73d28bd0000000000000000000000000000001"
		snapHead = "dddddddddddddddddddddddddddddddddddddddd"
		laptopMB = "cccccccccccccccccccccccccccccccccccccccc"
		staleRef = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	// 1. In-guest git fetch/checkout moved HEAD away from the inherited base:
	// capture must publish the new HEAD and commit time (#19823).
	moved := &projectBase{
		Repos:          map[string]string{"d7": oldBase},
		CheckoutHeads:  map[string]string{"d7": oldBase},
		BaseCommitTime: 1_700_000_000,
	}
	applyCaptureRepoHeads(moved, []*guestdv1.RepoHead{{
		Repo:         "d7",
		Head:         newHead,
		AnchorCommit: newHead,
		CommitTime:   1_798_204_800,
	}})
	if moved.Repos["d7"] != newHead || moved.BaseCommitTime != 1_798_204_800 {
		t.Fatalf("moved capture = (%q, %d), want (%q, 1798204800)", moved.Repos["d7"], moved.BaseCommitTime, newHead)
	}

	// 2. Dirty synced workspace whose HEAD did NOT move inside the guest:
	// preserve the caller-derived upstream anchor commit instead of regressing
	// to an older in-VM origin/main ref.
	synced := &projectBase{
		Repos:          map[string]string{"hotbed": laptopMB},
		CheckoutHeads:  map[string]string{"hotbed": snapHead},
		BaseCommitTime: 1_798_200_000,
	}
	applyCaptureRepoHeads(synced, []*guestdv1.RepoHead{{
		Repo:         "hotbed",
		Head:         snapHead,
		AnchorCommit: staleRef,
		CommitTime:   1_700_000_000,
	}})
	if synced.Repos["hotbed"] != laptopMB || synced.BaseCommitTime != 1_798_200_000 {
		t.Fatalf("unchanged synced capture regressed: (%q, %d), want (%q, 1798200000)", synced.Repos["hotbed"], synced.BaseCommitTime, laptopMB)
	}
}

func TestVMBackendStopVMForDiscardRespectsPreservedCell(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()

	var mu sync.Mutex
	var shutdownReqs []*guestdv1.ShutdownRequest

	sockDir, err := os.MkdirTemp("/tmp", "hb-discard-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "guestd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/guestd.v1.GuestService/Health", func(w http.ResponseWriter, r *http.Request) {
		b, _ := proto.Marshal(&guestdv1.HealthResponse{})
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/guestd.v1.GuestService/Shutdown", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req guestdv1.ShutdownRequest
		_ = proto.Unmarshal(body, &req)
		mu.Lock()
		shutdownReqs = append(shutdownReqs, &req)
		mu.Unlock()
		var resp guestdv1.ShutdownResponse
		if req.GetNormalizeWorkOwner() {
			resp.RepoHeads = []*guestdv1.RepoHead{{
				Repo:         "d7",
				Head:         "bf73d28bd0000000000000000000000000000001",
				AnchorCommit: "bf73d28bd0000000000000000000000000000001",
				CommitTime:   1_798_204_800,
			}}
		}
		b, _ := proto.Marshal(&resp)
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(b)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	dialer := func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: sock})
	}

	runDir, err := os.MkdirTemp("/tmp", "hb-discrun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	b := newTestVMBackendAt(t, capi, fl, t.TempDir(), runDir, dialer)
	baseRef := cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}

	// 1. Ephemeral workspace (preserve=false): StopVMForDiscard skips guest
	// Shutdown completely so releasing a workspace does not flush throwaway
	// dirty pages to cladefs right before deleting the cell.
	if _, err := b.PrepareWorkspace(ctx, "ws-ephem", baseRef, 1, false); err != nil {
		t.Fatalf("PrepareWorkspace ws-ephem: %v", err)
	}
	if _, err := b.EnsureVM(ctx, "ws-ephem", unit.VMBoot{}); err != nil {
		t.Fatalf("EnsureVM ws-ephem: %v", err)
	}
	if err := b.StopVMForDiscard(ctx, "ws-ephem"); err != nil {
		t.Fatalf("StopVMForDiscard ws-ephem: %v", err)
	}
	mu.Lock()
	gotEphem := len(shutdownReqs)
	mu.Unlock()
	if gotEphem != 0 {
		t.Fatalf("StopVMForDiscard on ephemeral workspace sent %d guest Shutdown RPCs, want 0", gotEphem)
	}

	// 2. Preserved resumable capture workspace (preserve=true):
	// StopVMForDiscard must still run guest Shutdown(SyncFs=true) so the
	// preserved R2 cell stays clean for future resume.
	if _, err := b.PrepareWorkspace(ctx, "ws-pres", baseRef, 2, true); err != nil {
		t.Fatalf("PrepareWorkspace ws-pres: %v", err)
	}
	b.SetPreserveCaptureCell("ws-pres", true)
	if _, err := b.EnsureVM(ctx, "ws-pres", unit.VMBoot{}); err != nil {
		t.Fatalf("EnsureVM ws-pres: %v", err)
	}
	if err := b.StopVMForDiscard(ctx, "ws-pres"); err != nil {
		t.Fatalf("StopVMForDiscard ws-pres: %v", err)
	}
	mu.Lock()
	reqs := append([]*guestdv1.ShutdownRequest(nil), shutdownReqs...)
	mu.Unlock()
	if len(reqs) != 1 || !reqs[0].GetSyncFs() {
		t.Fatalf("StopVMForDiscard on preserved workspace sent reqs=%+v, want 1 req with SyncFs=true", reqs)
	}
}

type failingCaptureTeardownRuntime struct {
	runtime.WorkspaceRuntime
	mu            sync.Mutex
	running       bool
	teardownCalls int
	teardownErr   error
}

func (f *failingCaptureTeardownRuntime) IsVMRunning(string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *failingCaptureTeardownRuntime) TeardownForCapture(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teardownCalls++
	f.running = false // VM exited even though guest sync/normalization failed
	return f.teardownErr
}

// Regression test for board 16443: if TeardownForCapture fails while retiring
// a workspace VM (even though the VM stopped), retireVMs must NOT proceed to
// auto-capture the potentially un-normalized/unsynced cell.
func TestRetireVMsSkipsAutoCaptureWhenTeardownForCaptureFails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	baseRef := cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}
	vmb.heldBases().hold("cladefs", &projectBase{
		BaseID: "cladefs-vm-seed",
		Ref:    baseRef,
		Repos:  map[string]string{"cladefs": "1111111111111111111111111111111111111111"},
	}, false, false)

	rt := &failingCaptureTeardownRuntime{
		WorkspaceRuntime: vmb.Runtime(),
		running:          true,
		teardownErr:      errors.New("guest shutdown/sync failed: normalize /work ownership: eperm"),
	}
	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		NodeID:  "node-1",
		Host:    "node-1",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:   &fake.Units{},
		System:  fake.NewSystem(),
		VM:      vmb,
		Runtime: rt,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	go eng.Run(ctx)

	shared := &pb.SharedBase{
		Cell: &pb.CladefsCell{
			Tenant:  vmb.tenantID(),
			Cell:    baseRef.Cell,
			Version: baseRef.Version,
			BaseId:  "cladefs-vm-seed",
			Project: "cladefs",
			Runtime: "vm",
		},
		BaseKey:      vmb.baseKeyFor(eng.cfg.BaseSpec),
		ScratchEpoch: 1,
		Repos:        map[string]string{"cladefs": "1111111111111111111111111111111111111111"},
		CapturedAt:   1000,
	}
	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:          "ws-retire-fail",
		SessionId:   "sess-1",
		Agent:       "agent",
		Repo:        "cladefs",
		Runtime:     runtime.KindVM,
		CaptureBase: true,
		SharedBase:  shared,
		Project: &pb.HostedProject{
			Name:         "cladefs",
			ScratchEpoch: 1,
			Repos:        []*pb.Repo{{Id: "cladefs", Url: "https://example.com/cladefs.git"}},
		},
		BaseCommit:     "2222222222222222222222222222222222222222",
		BaseCommitTime: 1700000100,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	eventuallyTrue(t, "workspace ready", func() bool {
		got, err := eng.Workspace(ws.Id)
		return err == nil && got.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE
	})

	eng.mu.Lock()
	w := eng.workspaces[ws.Id]
	w.vmUsed = true
	w.capturePending = true
	eng.mu.Unlock()

	eng.retireVMs(ctx)

	eventuallyTrue(t, "TeardownForCapture completed and skipped auto-capture", func() bool {
		rt.mu.Lock()
		calls := rt.teardownCalls
		rt.mu.Unlock()
		eng.mu.Lock()
		retiring := w.vmRetiring
		eng.mu.Unlock()
		return calls == 1 && !retiring
	})
	eng.mu.Lock()
	pending := w.capturePending
	capturing := w.capturing
	eng.mu.Unlock()
	if pending || capturing {
		t.Fatalf("expected auto-capture skipped after TeardownForCapture error, got pending=%v capturing=%v", pending, capturing)
	}
	if held, fresh := vmb.heldBases().get("cladefs"); fresh || held.Ref.Cell != baseRef.Cell {
		t.Fatalf("base should remain untouched after failed TeardownForCapture, got (%+v, fresh=%v)", held, fresh)
	}
}

// Ephemeral auto-promote on an abundant-RAM host must keep the VM warm for
// active iteration (zero captureWait stall between consecutive commands), cancel deferred promote
// if a subsequent command fails, and finalize capture once warmVMIdleTTL elapses.
// Explicit --capture-base workspaces must still retire and capture immediately.
func TestEphemeralAutoPromoteKeepsWarmVMUntilIdle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	guests := newGuestTable()
	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	const hostRAM int64 = 192 << 30
	sys := fake.NewSystem()
	sys.CPUs = 48
	sys.Mem = sysinfo.Mem{Total: hostRAM, Available: hostRAM - (32 << 30)}

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-warm-promo",
		Host:             "vm-warm-promo",
		ControllerNodeID: "ctrl-1",
		Store:            store,
		VM:               vmb,
		Runtime:          &guestRuntime{WorkspaceRuntime: vmb.Runtime(), g: guests},
		Units:            units,
		System:           sys,
		Now:              nowFn,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	eng.Sample()
	go eng.Run(ctx)

	baseKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	vmb.imagesMu.Lock()
	vmb.baseImages[baseKey] = cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 10, Version: 1}
	vmb.imagesMu.Unlock()

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-warm-ephem",
		SessionId: "s-warm",
		Agent:     "agent-1",
		Project:   &pb.HostedProject{Name: "cladefs"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	ws = waitForWorkspaceIdle(t, eng, ws) // it has its cell only then
	origCell := ws.CladefsCell.GetCell()
	capi.mu.Lock()
	capi.cellOwn = map[uint64]uint64{origCell: 128 << 20}
	capi.mu.Unlock()

	// 1. Big build succeeds: schedules deferred ephemeral auto-promote, while
	// keeping the VM warm!
	c1, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec c1: %v", err)
	}
	eventuallyTrue(t, "c1 started", func() bool { return guests.started(ws.Id) == c1.Id })
	guests.end(c1.Id, 0)
	eventuallyTrue(t, "c1 succeeded and scheduled ephemeral promote", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		w := eng.workspaces[ws.Id]
		return w != nil && w.capturePending && w.captureEphemeral && !w.promoteChecking
	})

	// On an abundant-RAM host, retireVMs must keep the warm VM alive (no stall!).
	eng.retireVMs(ctx)
	eng.mu.Lock()
	w := eng.workspaces[ws.Id]
	stillWarm := w.vmUsed && !w.capturing && vmb.mgr.Get(ws.Id) != nil
	eng.mu.Unlock()
	if !stillWarm {
		t.Fatalf("expected warm VM kept alive for deferred ephemeral auto-promote")
	}

	// 2. A subsequent failing command cancels the deferred ephemeral auto-promote
	// so idling out does NOT publish a broken state.
	advance(30 * time.Second)
	c2, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "false"},
		Kind:        "test",
	})
	if err != nil {
		t.Fatalf("Exec c2: %v", err)
	}
	eventuallyTrue(t, "c2 started", func() bool { return guests.started(ws.Id) == c2.Id })
	guests.end(c2.Id, 1)
	eventuallyTrue(t, "c2 failed", func() bool {
		c, ok := eng.Command(c2.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_FAILED
	})
	eng.mu.Lock()
	pendingAfterFail := w.capturePending || w.captureEphemeral
	eng.mu.Unlock()
	if pendingAfterFail {
		t.Fatalf("deferred ephemeral auto-promote should clear after failing command")
	}

	// 3. Another succeeding command re-arms deferred auto-promote; once
	// warmVMIdleTTL elapses, retireVMs stops the VM and completes capture cleanly.
	advance(30 * time.Second)
	c3, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "test",
	})
	if err != nil {
		t.Fatalf("Exec c3: %v", err)
	}
	eventuallyTrue(t, "c3 started", func() bool { return guests.started(ws.Id) == c3.Id })
	guests.end(c3.Id, 0)
	eventuallyTrue(t, "c3 re-armed deferred promote", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return w.capturePending && w.captureEphemeral && !w.promoteChecking
	})

	advance(ephemeralAutoPromoteIdleGrace + time.Second)
	eng.retireVMs(ctx)
	capturedFrom := func(wsID string) bool {
		held, fresh := vmb.heldBases().get("cladefs")
		return fresh && held != nil && strings.HasSuffix(held.BaseID, "-cap-"+wsID)
	}
	eventuallyTrue(t, "ephemeral workspace captured after ephemeralAutoPromoteIdleGrace", func() bool {
		return capturedFrom(ws.Id)
	})

	// 3b. Once the project already has a fresh held warm base, a subsequent
	// deferred ephemeral auto-promote must NOT cut an active VM's idle grace
	// in half to 5m: it stays warm past ephemeralAutoPromoteIdleGrace and only
	// retires to capture once warmVMIdleTTL elapses.
	advance(autoPromoteSameCommitCooldown + time.Second)
	ws2, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-warm-ephem-2",
		SessionId: "s-warm-2",
		Agent:     "agent-1",
		Project:   &pb.HostedProject{Name: "cladefs"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace ws2: %v", err)
	}
	ws2 = waitForWorkspaceIdle(t, eng, ws2)
	secondCell := ws2.CladefsCell.GetCell()
	capi.mu.Lock()
	capi.cellOwn[secondCell] = 640 << 20
	capi.mu.Unlock()
	c3b, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: ws2.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec c3b: %v", err)
	}
	eventuallyTrue(t, "c3b started", func() bool { return guests.started(ws2.Id) == c3b.Id })
	guests.end(c3b.Id, 0)
	eventuallyTrue(t, "c3b armed deferred promote", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		w2 := eng.workspaces[ws2.Id]
		return w2 != nil && w2.capturePending && w2.captureEphemeral && !w2.promoteChecking
	})
	advance(ephemeralAutoPromoteIdleGrace + time.Second)
	eng.retireVMs(ctx)
	eng.mu.Lock()
	w2 := eng.workspaces[ws2.Id]
	warmPast5m := w2 != nil && w2.vmUsed && !w2.capturing && vmb.mgr.Get(ws2.Id) != nil
	eng.mu.Unlock()
	if !warmPast5m {
		t.Fatalf("expected warm VM kept alive past ephemeralAutoPromoteIdleGrace when project already has a fresh warm base")
	}
	advance(warmVMIdleTTL - ephemeralAutoPromoteIdleGrace)
	eng.retireVMs(ctx)
	eventuallyTrue(t, "second ephemeral capture completed after warmVMIdleTTL", func() bool {
		return capturedFrom(ws2.Id)
	})

	// 4. Explicit --capture-base workspace must STILL retire immediately on exit 0
	// even when host RAM is plentiful.
	wsExplicit, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:          "ws-explicit-cap",
		SessionId:   "s-warm",
		Agent:       "agent-1",
		CaptureBase: true,
		Project:     &pb.HostedProject{Name: "browsish"},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace explicit: %v", err)
	}
	wsExplicit = waitForWorkspaceIdle(t, eng, wsExplicit)
	explicitCell := wsExplicit.CladefsCell.GetCell()
	c4, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: wsExplicit.Id,
		Args:        []string{"sh", "-c", "true"},
		Kind:        "build",
	})
	if err != nil {
		t.Fatalf("Exec c4: %v", err)
	}
	eventuallyTrue(t, "c4 started", func() bool { return guests.started(wsExplicit.Id) == c4.Id })
	guests.end(c4.Id, 0)
	eventuallyTrue(t, "c4 succeeded", func() bool {
		c, ok := eng.Command(c4.Id)
		return ok && c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED
	})
	eng.retireVMs(ctx)
	eventuallyTrue(t, "explicit --capture-base captured immediately without waiting warmVMIdleTTL", func() bool {
		held, fresh := vmb.heldBases().get("browsish")
		return fresh && held != nil && held.Ref.Cell == explicitCell
	})
}

func TestWorkDiskTooFullForAutoCapture(t *testing.T) {
	t.Parallel()
	const gib = uint64(1 << 30)
	if workDiskTooFullForAutoCapture(0, 0) {
		t.Fatal("unknown disk size must not block auto-capture")
	}
	if workDiskTooFullForAutoCapture(256*gib, 55*gib) {
		t.Fatal("201/256 GiB (78%, 55 GiB free) must allow auto-capture")
	}
	// Board 16509: 238/256 GiB (93%) and 231/256 GiB (90%) must be refused so
	// nearly-full workspaces cannot poison future project forks.
	if !workDiskTooFullForAutoCapture(256*gib, 18*gib) {
		t.Fatal("238/256 GiB (93%) must block auto-capture")
	}
	if !workDiskTooFullForAutoCapture(256*gib, 25*gib) {
		t.Fatal("231/256 GiB (90%) must block auto-capture")
	}
}

func TestAutoPromoteSkipsNearlyFullWorkDisk(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, _, _, _ := parkEngine(t)

	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	e.mu.Lock()
	e.cfg.VM = vmb
	w := e.workspaces["a"]
	w.ws().Runtime = vmb.Kind()
	w.ws().CladefsCell = &pb.CladefsCell{Tenant: 0, Cell: 999, ForkedFrom: &pb.CladefsCell{Cell: 1, Version: 1}}
	w.workDiskTotalBytes = 256 << 30
	w.workDiskAvailBytes = 18 << 30 // 238/256 GiB used (93%)
	e.maybePromoteCaptureLocked(w)
	promoteChecking := w.promoteChecking
	capturePending := w.capturePending
	e.mu.Unlock()

	if promoteChecking || capturePending {
		t.Fatalf("bloated 238/256 GiB workspace scheduled auto-promote: checking=%v pending=%v", promoteChecking, capturePending)
	}
	_ = ctx
}

// A stale controller advertisement can outlive the worker that built it.
// Only the first workspace should attempt to fork the missing version.
func TestMissingCaptureSkippedAcrossWorkspaceRequests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := newStrictVMCladefsClient()
	var attempts atomic.Int32
	api.forkHook = func(_ context.Context, req *cladefsdv1.ForkCellRequest) error {
		if req.GetCell() == 555 {
			attempts.Add(1)
			return status.Error(codes.NotFound, "Errno(ENOENT)")
		}
		return nil
	}
	vmb, _ := newTestVMBackend(t, api, newFakeVMLauncher())
	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir: dir, NodeID: "node-1", Host: "node-1",
		Store: &fake.Store{Root: filepath.Join(dir, "volumes")}, Units: &fake.Units{}, System: fake.NewSystem(),
		VM: vmb, Runtime: vmb.Runtime(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	key := vmb.baseKeyFor(eng.cfg.BaseSpec)
	vmb.imagesMu.Lock()
	vmb.baseImages[key] = cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 99, Version: 1}
	vmb.imagesMu.Unlock()
	go eng.Run(ctx)
	shared := &pb.SharedBase{
		Cell:    &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 555, Version: 3, BaseId: "demo-vm-cap-gone", Project: "demo", Runtime: "vm"},
		BaseKey: key, AutoCaptured: true,
	}
	for _, id := range []string{"lostcap1", "lostcap2"} {
		_, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
			Id: id, SessionId: "s", Agent: "a", Repo: "demo", SyncDir: "/local/demo", Runtime: "vm",
			Project: &pb.HostedProject{Name: "demo"}, SharedBase: shared,
		})
		if err != nil {
			t.Fatal(err)
		}
		eventuallyTrue(t, "workspace ready from OS image", func() bool {
			ws, err := eng.Workspace(id)
			return err == nil && ws.State == pb.WorkspaceState_WORKSPACE_STATE_IDLE && ws.BaseId == "baseimage-"+key
		})
		// Keep the engine's missing-capture record, but return the single
		// Mac VM boot slot without racing the idle shutdown timer (#18547).
		if err := eng.ReleaseWorkspace(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("forked missing capture %d times, want once", got)
	}
}

// Regression test for live cladefs incident where a 3-hour-old workspace
// (zzsxmwgt, forked before a step hash update) went idle and auto-captured
// over a newer warm base (fhdngris), regressing the cluster's shared base back
// to a stale step hash and forcing another full freshen.
func TestAutoCaptureRejectsStaleStepHashes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	vmb, _ := newTestVMBackend(t, newStrictVMCladefsClient(), newFakeVMLauncher())
	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir: dir, NodeID: "node-1", Host: "node-1",
		Store: &fake.Store{Root: filepath.Join(dir, "volumes")}, Units: &fake.Units{}, System: fake.NewSystem(),
		VM: vmb, Runtime: vmb.Runtime(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	key := vmb.baseKeyFor(eng.cfg.BaseSpec)

	// Held warm base has the new 160-bazel-build hash.
	vmb.heldBases().hold("cladefs", &projectBase{
		Ref:          cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 500, Version: 2},
		BaseID:       "cladefs-vm-cap-fresh",
		BaseKey:      key,
		ScratchEpoch: 9,
		SetupHash:    "setup-new",
		StepHashes:   map[string]string{"cladefs/160-bazel-build": "new-hash"},
	}, true, true)

	staleWS := &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace:    &pb.Workspace{Id: "stalews", Project: "cladefs", Runtime: runtime.KindVM},
			BaseKey:      key,
			ScratchEpoch: 9,
			SetupHash:    "setup-old",
			StepHashes:   map[string]string{"cladefs/160-bazel-build": "old-hash"},
		},
	}
	freshWS := &workspace{
		rec: &pb.WorkspaceRecord{
			Workspace:    &pb.Workspace{Id: "freshws", Project: "cladefs", Runtime: runtime.KindVM},
			BaseKey:      key,
			ScratchEpoch: 9,
			SetupHash:    "setup-new",
			StepHashes:   map[string]string{"cladefs/160-bazel-build": "new-hash"},
		},
	}

	eng.mu.Lock()
	defer eng.mu.Unlock()

	if reason := eng.autoCaptureStaleReasonLocked(staleWS, vmb, false); reason == "" {
		t.Fatal("staleWS was allowed to auto-promote over newer held SetupHash/StepHashes")
	}
	if reason := eng.autoCaptureStaleReasonLocked(freshWS, vmb, false); reason != "" {
		t.Fatalf("freshWS rejected for auto-promote: %q", reason)
	}

	// Even when held has no SetupHash (only StepHashes), stale step hash is rejected.
	vmb.heldBases().hold("cladefs", &projectBase{
		Ref:          cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 501, Version: 2},
		BaseID:       "cladefs-vm-cap-fresh2",
		BaseKey:      key,
		ScratchEpoch: 9,
		StepHashes:   map[string]string{"cladefs/160-bazel-build": "new-hash"},
	}, true, true)
	if reason := eng.autoCaptureStaleReasonLocked(staleWS, vmb, false); reason != "step_hashes_behind_held:cladefs/160-bazel-build" {
		t.Fatalf("staleWS reason = %q, want step_hashes_behind_held:cladefs/160-bazel-build", reason)
	}

	// Known repo steps also block stale explicit captures (e.g. CaptureBase=true).
	eng.repoSteps.learn("cladefs", projectKnown{
		At:    eng.now(),
		Spec:  eng.cfg.BaseSpec,
		Steps: []*pb.Step{{Name: "cladefs/160-bazel-build", Hash: "new-hash"}},
	})
	if reason := eng.autoCaptureStaleReasonLocked(staleWS, vmb, true); reason != "step_hashes_stale:cladefs/160-bazel-build" {
		t.Fatalf("staleWS explicit capture reason = %q, want step_hashes_stale:cladefs/160-bazel-build", reason)
	}
	if reason := eng.autoCaptureStaleReasonLocked(freshWS, vmb, true); reason != "" {
		t.Fatalf("freshWS explicit capture rejected: %q", reason)
	}
}

func TestAutoPromoteSameCommitRequiresLargerDeltaWithinHour(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	dir := t.TempDir()

	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir: dir, NodeID: "node-1", Host: "node-1",
		Store: &fake.Store{Root: filepath.Join(dir, "volumes")}, Units: &fake.Units{}, System: fake.NewSystem(),
		VM: vmb, Runtime: vmb.Runtime(),
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	key := vmb.baseKeyFor(eng.cfg.BaseSpec)

	const (
		commit1 = "1111111111111111111111111111111111111111"
		commit2 = "2222222222222222222222222222222222222222"
	)

	// Held warm base was auto-captured 20 minutes ago (> 15m autoPromoteCooldown,
	// < 1h autoPromoteSameCommitCooldown) at commit1.
	vmb.heldBases().hold("cladefs", &projectBase{
		Ref:            cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 500, Version: 2},
		BaseID:         "cladefs-vm-cap-prev",
		BaseKey:        key,
		Repos:          map[string]string{"cladefs": commit1},
		BaseCommitTime: now.Add(-30 * time.Minute).Unix(),
		CapturedAt:     now.Add(-20 * time.Minute).UnixMilli(),
		AutoCaptured:   true,
	}, true, true)

	origin := &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 500, Version: 2}
	newWS := func(id string, cell uint64, commit string, commitTime int64) *workspace {
		// Its VM is up, so a capture that is scheduled waits for it to stop.
		eng.vmWorkspaces.Store(id, struct{}{})
		w := &workspace{
			vmUsed: true,
			rec: &pb.WorkspaceRecord{
				Workspace: &pb.Workspace{
					Id:          id,
					Project:     "cladefs",
					Runtime:     runtime.KindVM,
					State:       pb.WorkspaceState_WORKSPACE_STATE_IDLE,
					CladefsCell: &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: cell, Version: 1, ForkedFrom: origin},
					Repos: []*pb.WorkspaceRepo{{
						Repo:           "cladefs",
						AnchorCommit:   commit,
						BaseCommitTime: commitTime,
					}},
				},
				BaseKey: key,
			},
		}
		eng.mu.Lock()
		eng.workspaces[id] = w
		eng.mu.Unlock()
		vmb.RestoreWorkspaceCell(id, w.ws().CladefsCell, false, false)
		return w
	}

	capi.mu.Lock()
	capi.cells[601] = true
	capi.cells[602] = true
	capi.cells[603] = true
	capi.cellOwn = map[uint64]uint64{
		601: 128 << 20, // >= 64 MiB, < 512 MiB
		602: 600 << 20, // >= 512 MiB
		603: 128 << 20, // >= 64 MiB on newer commit
	}
	capi.mu.Unlock()

	// 1. Same commit with 128 MiB delta within 1h: must NOT trigger auto-promote.
	wsSmallSame := newWS("ws-same-small", 601, commit1, now.Add(-30*time.Minute).Unix())
	eng.mu.Lock()
	eng.maybePromoteCaptureLocked(wsSmallSame)
	eng.mu.Unlock()
	eventuallyTrue(t, "wsSmallSame promote check finished", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !wsSmallSame.promoteChecking
	})
	eng.mu.Lock()
	if wsSmallSame.capturePending || wsSmallSame.captureEphemeral {
		eng.mu.Unlock()
		t.Fatal("same-commit 128 MiB delta within 1h unexpectedly scheduled auto-promote")
	}
	eng.mu.Unlock()

	// 2. Same commit with 600 MiB delta (>= 512 MiB): DOES trigger auto-promote.
	wsBigSame := newWS("ws-same-big", 602, commit1, now.Add(-30*time.Minute).Unix())
	eng.mu.Lock()
	eng.maybePromoteCaptureLocked(wsBigSame)
	eng.mu.Unlock()
	eventuallyTrue(t, "wsBigSame scheduled auto-promote", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !wsBigSame.promoteChecking && wsBigSame.capturePending && wsBigSame.captureEphemeral
	})

	// 3. Newer commit with 128 MiB delta after 20m (> 15m): DOES trigger auto-promote.
	wsNewCommit := newWS("ws-new-commit", 603, commit2, now.Add(-10*time.Minute).Unix())
	eng.mu.Lock()
	eng.maybePromoteCaptureLocked(wsNewCommit)
	eng.mu.Unlock()
	eventuallyTrue(t, "wsNewCommit scheduled auto-promote", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !wsNewCommit.promoteChecking && wsNewCommit.capturePending && wsNewCommit.captureEphemeral
	})
}

// Regression test: an explicit CaptureBase workspace whose BaseKey/ScratchEpoch/steps
// became stale relative to the project's held base must NOT latch capturePending or
// kill its warm VM on every command exit 0 (only to skip capture 1ms later).
func TestStaleCaptureBaseKeepsWarmVMAlive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Unix(1_797_890_000, 0)
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)
	dir := t.TempDir()
	sys := fake.NewSystem()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		Host:    "ubu1",
		NodeID:  "node-1",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		System:  sys,
		Units:   &fake.Units{},
		VM:      vmb,
		Runtime: vmb.Runtime(),
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	curKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	vmb.heldBases().hold("d7", &projectBase{
		BaseID:       "d7-vm-cap-held",
		Ref:          cladefs.CellRef{Tenant: vmb.tenantID(), Cell: 800, Version: 1},
		BaseKey:      curKey,
		ScratchEpoch: 3,
		StepHashes:   map[string]string{"deps": "h1"},
		CapturedAt:   now.Add(-5 * time.Minute).UnixMilli(),
	}, false, false)

	makeWarmCaptureWS := func(id, baseKey string, epoch int64, stepHashes map[string]string, baseRequiresSteps bool) *workspace {
		w := &workspace{
			vmUsed:            true,
			baseRequiresSteps: baseRequiresSteps,
			rec: &pb.WorkspaceRecord{
				BaseKey:      baseKey,
				ScratchEpoch: epoch,
				StepHashes:   stepHashes,
				CaptureBase:  true,
				Workspace: &pb.Workspace{
					Id:           id,
					Project:      "d7",
					Runtime:      runtime.KindVM,
					State:        idle,
					CaptureBase:  true,
					LastActiveAt: now.UnixMilli(),
					CladefsCell:  &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 801, Version: 1},
				},
			},
		}
		eng.workspaces[id] = w
		return w
	}

	eng.mu.Lock()
	defer eng.mu.Unlock()
	eng.lastMem.Total = 64 << 30
	eng.lastMem.Available = 56 << 30

	// 1. Stale BaseKey (matches live ubu1 pyewfa7e bug): scheduleExplicitCaptureLocked
	// must NOT latch capturePending and warmDenyReasonLocked must keep the VM warm.
	staleKeyWS := makeWarmCaptureWS("ws-stale-key", "baseimg-old", 3, map[string]string{"deps": "h1"}, false)
	eng.scheduleExplicitCaptureLocked(staleKeyWS)
	if staleKeyWS.capturePending {
		t.Fatal("stale BaseKey workspace latched capturePending")
	}
	if deny := eng.warmDenyReasonLocked(staleKeyWS); deny != "" {
		t.Fatalf("warmDenyReasonLocked(staleKeyWS) = %q, want empty (keep warm VM)", deny)
	}
	// Even if capturePending was already armed before the newer held base arrived,
	// warmDenyReasonLocked must ignore it and maybeStartCaptureLocked must clear it
	// while the VM is still warm.
	staleKeyWS.capturePending = true
	if deny := eng.warmDenyReasonLocked(staleKeyWS); deny != "" {
		t.Fatalf("warmDenyReasonLocked(staleKeyWS with latched capturePending) = %q, want empty", deny)
	}
	eng.maybeStartCaptureLocked(staleKeyWS)
	if staleKeyWS.capturePending {
		t.Fatal("maybeStartCaptureLocked did not clear stale capturePending while VM warm")
	}

	// 2. Unstepped CaptureBase workspace when project requires steps: must clear
	// CaptureBase without latching capturePending or killing its warm VM.
	unsteppedWS := makeWarmCaptureWS("ws-unstepped", curKey, 3, nil, true)
	eng.scheduleExplicitCaptureLocked(unsteppedWS)
	if unsteppedWS.capturePending || unsteppedWS.rec.CaptureBase {
		t.Fatalf("unstepped workspace capturePending=%v CaptureBase=%v, want both false", unsteppedWS.capturePending, unsteppedWS.rec.CaptureBase)
	}
	if deny := eng.warmDenyReasonLocked(unsteppedWS); deny != "" {
		t.Fatalf("warmDenyReasonLocked(unsteppedWS) = %q, want empty", deny)
	}

	// 3. Eligible CaptureBase workspace: MUST still latch capturePending and ask
	// the warm VM to retire promptly so the requested base captures.
	freshWS := makeWarmCaptureWS("ws-fresh", curKey, 3, map[string]string{"deps": "h1"}, false)
	eng.scheduleExplicitCaptureLocked(freshWS)
	if !freshWS.capturePending {
		t.Fatal("eligible CaptureBase workspace did not latch capturePending")
	}
	if deny := eng.warmDenyReasonLocked(freshWS); deny != "capture pending" {
		t.Fatalf("warmDenyReasonLocked(freshWS) = %q, want %q", deny, "capture pending")
	}
}

type recordingRetireRuntime struct {
	runtime.WorkspaceRuntime
	mu               sync.Mutex
	running          map[string]bool
	plainTeardowns   []string
	captureTeardowns []string
	blockCapture     map[string]chan struct{}
	captureStartedCh chan string
	plainStartedCh   chan string
}

func (r *recordingRetireRuntime) IsVMRunning(wsID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[wsID]
}

func (r *recordingRetireRuntime) Teardown(_ context.Context, wsID string) error {
	r.mu.Lock()
	r.plainTeardowns = append(r.plainTeardowns, wsID)
	r.running[wsID] = false
	ch := r.plainStartedCh
	r.mu.Unlock()
	if ch != nil {
		ch <- wsID
	}
	return nil
}

func (r *recordingRetireRuntime) TeardownForCapture(_ context.Context, wsID string) error {
	r.mu.Lock()
	r.captureTeardowns = append(r.captureTeardowns, wsID)
	started := r.captureStartedCh
	gate := r.blockCapture[wsID]
	r.mu.Unlock()
	if started != nil {
		started <- wsID
	}
	if gate != nil {
		<-gate
	}
	r.mu.Lock()
	r.running[wsID] = false
	r.mu.Unlock()
	return nil
}

// Regression test for live ubu1/ubu2 180s Shutdown deadlocks:
//  1. Under acute host memory pressure (or pending worker upgrade), retiring a
//     VM with speculative ephemeral auto-capture armed must drop capture and
//     run plain Teardown to free RAM immediately instead of TeardownForCapture
//     (git repack + full /work tree crawl), and maybePromoteCaptureLocked /
//     maybeStartCaptureLocked must not arm or start speculative capture.
//  2. A CaptureBase workspace whose capturePending is false (e.g. "no command
//     ran in it") must run plain Teardown rather than TeardownForCapture.
//  3. Multiple capture-pending retirements on a healthy host serialize
//     TeardownForCapture (<= 1 at a time) while plain Teardowns still run in
//     parallel.
func TestRetireVMsSkipsSpeculativeCaptureUnderPressureAndSerializesCaptureTeardowns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	capi := newStrictVMCladefsClient()
	fl := newFakeVMLauncher()
	vmb, _ := newTestVMBackend(t, capi, fl)

	now := time.Date(2026, 12, 25, 11, 20, 0, 0, time.UTC)
	rt := &recordingRetireRuntime{
		WorkspaceRuntime: vmb.Runtime(),
		running: map[string]bool{
			"ws-ephem-pressure": true,
			"ws-cap-idle":       true,
			"ws-cap-1":          true,
			"ws-cap-2":          true,
			"ws-plain":          true,
		},
		blockCapture: map[string]chan struct{}{
			"ws-cap-1": make(chan struct{}),
		},
		captureStartedCh: make(chan string, 8),
		plainStartedCh:   make(chan string, 8),
	}

	dir := t.TempDir()
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:     dir,
		NodeID:  "node-1",
		Host:    "node-1",
		Store:   &fake.Store{Root: filepath.Join(dir, "volumes")},
		Units:   &fake.Units{},
		System:  fake.NewSystem(),
		VM:      vmb,
		Runtime: rt,
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	curKey := vmb.baseKeyFor(eng.cfg.BaseSpec)
	seedWS := func(id string, cell uint64, vmUsed, captureBase, capturePending, captureEphemeral bool, lastActive time.Time) *workspace {
		eng.vmWorkspaces.Store(id, struct{}{})
		w := &workspace{
			vmUsed:           vmUsed,
			capturePending:   capturePending,
			captureEphemeral: captureEphemeral,
			rec: &pb.WorkspaceRecord{
				BaseKey:     curKey,
				CaptureBase: captureBase,
				Workspace: &pb.Workspace{
					Id:           id,
					Project:      "cladefs",
					Runtime:      runtime.KindVM,
					State:        idle,
					CaptureBase:  captureBase,
					LastActiveAt: lastActive.UnixMilli(),
					CladefsCell:  &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: cell, Version: 1, ForkedFrom: &pb.CladefsCell{Tenant: vmb.tenantID(), Cell: 900, Version: 1}},
				},
			},
		}
		eng.workspaces[id] = w
		return w
	}

	// 1. Acute memory hold: speculative ephemeral auto-capture must drop to
	// plain Teardown, and maybePromoteCaptureLocked / maybeStartCaptureLocked
	// must refuse to arm or start speculative capture.
	wsEphem := seedWS("ws-ephem-pressure", 901, true, false, true, true, now)
	wsCapIdle := seedWS("ws-cap-idle", 902, false, true, false, false, now.Add(-time.Minute))
	eng.mu.Lock()
	eng.lastMem.Total = 32 << 30
	eng.lastMem.Available = 2 << 30
	eng.held = hold{kind: "memory", reason: "swap 100% full"}
	eng.mu.Unlock()

	eng.retireVMs(ctx)
	for range 2 {
		select {
		case <-rt.plainStartedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for plain teardowns under memory hold")
		}
	}
	eventuallyTrue(t, "pressure retirements finished", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !wsEphem.vmRetiring && !wsCapIdle.vmRetiring
	})
	rt.mu.Lock()
	if len(rt.captureTeardowns) != 0 {
		t.Fatalf("unexpected TeardownForCapture under memory hold / non-pending CaptureBase: %v", rt.captureTeardowns)
	}
	plainGot := slices.Clone(rt.plainTeardowns)
	rt.mu.Unlock()
	slices.Sort(plainGot)
	wantPlain := []string{"ws-cap-idle", "ws-ephem-pressure"}
	if !slices.Equal(plainGot, wantPlain) {
		t.Fatalf("plainTeardowns = %v, want %v", plainGot, wantPlain)
	}
	eng.mu.Lock()
	if wsEphem.capturePending || wsEphem.captureEphemeral || wsEphem.capturing {
		t.Fatalf("wsEphem capture state not cleared under memory hold: pending=%v ephem=%v capturing=%v",
			wsEphem.capturePending, wsEphem.captureEphemeral, wsEphem.capturing)
	}
	// maybePromoteCaptureLocked must not arm promoteChecking under memory hold.
	eng.maybePromoteCaptureLocked(wsEphem)
	if wsEphem.promoteChecking || wsEphem.capturePending {
		t.Fatalf("maybePromoteCaptureLocked armed under memory hold: checking=%v pending=%v",
			wsEphem.promoteChecking, wsEphem.capturePending)
	}
	// maybeStartCaptureLocked must clear speculative capturePending under memory hold.
	wsEphem.capturePending = true
	wsEphem.captureEphemeral = true
	eng.maybeStartCaptureLocked(wsEphem)
	if wsEphem.capturePending || wsEphem.captureEphemeral || wsEphem.capturing {
		t.Fatalf("maybeStartCaptureLocked did not drop speculative capture under memory hold")
	}

	// 2. Healthy host: two capture-pending VMs serialize TeardownForCapture
	// while a non-capture VM retires immediately in parallel via plain Teardown.
	eng.held = hold{}
	eng.lastMem.Available = 28 << 30
	wsCap1 := seedWS("ws-cap-1", 903, true, true, true, false, now.Add(-20*time.Minute))
	wsCap2 := seedWS("ws-cap-2", 904, true, true, true, false, now.Add(-15*time.Minute))
	wsPlain := seedWS("ws-plain", 905, true, false, false, false, now.Add(-12*time.Minute))
	eng.mu.Unlock()

	eng.retireVMs(ctx)

	select {
	case got := <-rt.captureStartedCh:
		if got != "ws-cap-1" {
			t.Fatalf("first capture teardown = %q, want ws-cap-1", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ws-cap-1 TeardownForCapture")
	}
	select {
	case got := <-rt.plainStartedCh:
		if got != "ws-plain" {
			t.Fatalf("parallel plain teardown = %q, want ws-plain", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ws-plain plain Teardown while ws-cap-1 captures")
	}
	eng.mu.Lock()
	cap2Retiring := wsCap2.vmRetiring
	cap1CaptureFlag := wsCap1.vmRetiringForCapture
	eng.mu.Unlock()
	if !cap1CaptureFlag {
		t.Fatal("expected wsCap1.vmRetiringForCapture = true while TeardownForCapture is in flight")
	}
	if cap2Retiring {
		t.Fatal("ws-cap-2 started TeardownForCapture concurrently with ws-cap-1")
	}
	eventuallyTrue(t, "ws-plain finished", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !wsPlain.vmRetiring
	})

	// Unblock ws-cap-1; next retireVMs starts ws-cap-2.
	close(rt.blockCapture["ws-cap-1"])
	eventuallyTrue(t, "ws-cap-1 finished", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !wsCap1.vmRetiring && !wsCap1.vmRetiringForCapture
	})

	eng.retireVMs(ctx)
	select {
	case got := <-rt.captureStartedCh:
		if got != "ws-cap-2" {
			t.Fatalf("second capture teardown = %q, want ws-cap-2", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ws-cap-2 TeardownForCapture after ws-cap-1 finished")
	}
	eventuallyTrue(t, "ws-cap-2 finished", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !wsCap2.vmRetiring && !wsCap2.vmRetiringForCapture
	})
}

// TestDirtyWorkspaceExcludedFromAutoCaptureAndPromotion verifies board #20218:
//   - a workspace created with Dirty=true sets NoCapture=true unless explicit
//     --capture-base is requested, so neither auto-capture nor auto-promote runs;
//   - a dirty Sync taints an initially clean workspace permanently (even if a
//     later Sync is clean);
//   - guest-probed dirty repos abort automatic CaptureWorkspaceBase before
//     promoting or publishing a base, while explicit PreserveCaptureCell still
//     allows capture.
func TestDirtyWorkspaceExcludedFromAutoCaptureAndPromotion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. VMBackend.CaptureWorkspaceBase rejects dirty probed heads when RejectDirty is set.
	b := &VMBackend{
		disks: map[string]workspaceDisk{"ws-dirty-guest": {
			ref:        cladefs.CellRef{Tenant: 1, Cell: 77, Version: 1},
			origin:     cladefs.CellRef{Tenant: 1, Cell: 7, Version: 1},
			normalized: true,
			repoHeads:  []*guestdv1.RepoHead{{Repo: "falsim", Head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Dirty: true}},
		}},
	}
	_, _, err := b.CaptureWorkspaceBase(ctx, "ws-dirty-guest", "falsim", 1, &projectBase{RejectDirty: true})
	if !errors.Is(err, errDirtyWorkspaceCapture) {
		t.Fatalf("CaptureWorkspaceBase(RejectDirty=true) err = %v, want errDirtyWorkspaceCapture", err)
	}

	// 2. Sync with Dirty=true permanently taints an initially clean workspace
	// (including one with pending auto-capture), while leaving explicit
	// PreserveCaptureCell workspaces eligible.
	repoDir := t.TempDir()
	rg := gitops.Git{Dir: repoDir}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		if _, err := rg.Run(ctx, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rg.Run(ctx, "add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := rg.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	repoHead, err := rg.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	repoHead = strings.TrimSpace(repoHead)

	store := &fake.Store{Root: t.TempDir()}
	units := &fake.Units{}
	t.Cleanup(units.Close)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir: t.TempDir(), NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: fake.NewSystem(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	seed := func(id string, preserve bool) *workspace {
		vol := wsVolume(id)
		volPath := store.Path(vol)
		dst := filepath.Join(volPath, "work", "app")
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := (gitops.Git{}).Run(ctx, "clone", "--no-hardlinks", repoDir, dst); err != nil {
			t.Fatal(err)
		}
		w := &workspace{
			rec: &pb.WorkspaceRecord{
				Workspace: &pb.Workspace{
					Id:      id,
					Project: "app",
					State:   idle,
					Repos:   []*pb.WorkspaceRepo{{Repo: "app", BaseCommit: repoHead, Head: repoHead}},
				},
				Volume:              vol,
				CaptureBase:         preserve,
				PreserveCaptureCell: preserve,
			},
			capturePending:   true,
			captureEphemeral: !preserve,
		}
		eng.mu.Lock()
		eng.workspaces[id] = w
		eng.saveWorkspace(w, change{what: "ready"})
		eng.mu.Unlock()
		return w
	}

	wAuto := seed("ws-dirty-sync", false)
	wExplicit := seed("ws-explicit-dirty", true)

	snap, err := gitops.Snapshot(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	syncDirty := func(wsID string, dirty bool) {
		t.Helper()
		var buf bytes.Buffer
		br, err := gitops.BundleForSync(ctx, snap, repoHead, &buf)
		if err != nil {
			t.Fatal(err)
		}
		hdr := &pb.SyncHeader{
			WorkspaceId: wsID,
			Repo:        "app",
			Dir:         repoDir,
			Commit:      br.Commit,
			Tree:        snap.Tree,
			Dirty:       dirty,
		}
		if _, err := eng.Sync(ctx, hdr, bytes.NewReader(buf.Bytes())); err != nil {
			t.Fatalf("Sync(%s, dirty=%v): %v", wsID, dirty, err)
		}
	}

	syncDirty(wAuto.ws().Id, true)
	eng.mu.Lock()
	if !wAuto.rec.NoCapture || wAuto.capturePending || wAuto.captureEphemeral {
		t.Fatalf("dirty sync did not taint auto-capture workspace: NoCapture=%v pending=%v ephem=%v",
			wAuto.rec.NoCapture, wAuto.capturePending, wAuto.captureEphemeral)
	}
	eng.mu.Unlock()

	// A subsequent clean sync must NOT clear the taint on wAuto.
	syncDirty(wAuto.ws().Id, false)
	eng.mu.Lock()
	if !wAuto.rec.NoCapture {
		t.Fatal("clean follow-up sync cleared NoCapture taint on dirty workspace")
	}
	eng.mu.Unlock()

	// An explicit PreserveCaptureCell (--capture-base) workspace stays eligible.
	syncDirty(wExplicit.ws().Id, true)
	eng.mu.Lock()
	if wExplicit.rec.NoCapture {
		t.Fatal("dirty sync unexpectedly set NoCapture on explicit PreserveCaptureCell workspace")
	}
	eng.mu.Unlock()
}
