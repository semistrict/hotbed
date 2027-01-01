package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
)

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestSetCladefsTOMLPeerSite(t *testing.T) {
	t.Parallel()
	// 1. Standalone config with no [peers] section: appends [peers] + site only (zero ingress).
	noPeers := "[bucket]\nurl = \"s3://hotbed-cladefs\"\n"
	got, changed := setCladefsTOMLPeerSite(noPeers, "vultr-cdg")
	if !changed || !strings.Contains(got, "[peers]\nsite = \"vultr-cdg\"\n") || strings.Contains(got, "address =") {
		t.Fatalf("append [peers].site = (%v):\n%s", changed, got)
	}
	if _, changed2 := setCladefsTOMLPeerSite(got, "vultr-cdg"); changed2 {
		t.Fatalf("second apply should be idempotent")
	}

	// 2. Existing [peers] without site: inserts site right under [peers].
	withPeers := "[peers]\naddress = \"100.73.156.10:9185\"\ntls_dir = \"/etc/cladefs/peer-tls\"\n"
	got, changed = setCladefsTOMLPeerSite(withPeers, "home-lan")
	if !changed || !strings.Contains(got, "[peers]\nsite = \"home-lan\"\naddress = \"100.73.156.10:9185\"\n") {
		t.Fatalf("insert site into [peers] = (%v):\n%s", changed, got)
	}

	// 3. Existing [peers] with old site: replaces in place.
	got, changed = setCladefsTOMLPeerSite(got, "home-lan-2")
	if !changed || !strings.Contains(got, "site = \"home-lan-2\"") || strings.Contains(got, "\"home-lan\"") {
		t.Fatalf("update existing site = (%v):\n%s", changed, got)
	}
}

// Whatever a node's label of the nodes near it, its cladefs gets the one site
// all daemons have, without which none hands it a cell.
func TestSyncCladefsTOMLGivesEveryNodeOneSite(t *testing.T) {
	t.Parallel()
	for _, peers := range []string{"", "[peers]\nsite = \"home-lan\"\n", "[peers]\nsite = \"vultr-ord\"\naddress = \"10.0.0.1:9185\"\n"} {
		path := filepath.Join(t.TempDir(), "cladefs.toml")
		if err := os.WriteFile(path, []byte("[bucket]\nurl = \"s3://cells\"\n\n"+peers), 0o640); err != nil {
			t.Fatal(err)
		}
		for i, want := range []bool{true, false} {
			if changed, err := syncCladefsTOML(path, true); err != nil || changed != want {
				t.Fatalf("sync %d of %q = %v, %v; want changed %v", i+1, peers, changed, err, want)
			}
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(got), "site = "); n != 1 || !strings.Contains(string(got), "[peers]\nsite = \"hotbed\"\n") {
			t.Errorf("synced %q to:\n%s", peers, got)
		}
	}
}

func newTestUpgradeServer(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUpgradeSystemStagingFailureLeavesWorkUntouched(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	srv := newTestUpgradeServer(t, map[string][]byte{
		"/cladefsd": []byte("wrong-bytes"),
	})

	var installs, restarts atomic.Int32
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeOps: &SystemUpgradeOps{
			InstallFile: func(src, dst, wantSHA string, mode os.FileMode) error {
				installs.Add(1)
				return nil
			},
			RestartService: func(ctx context.Context, service string) error {
				restarts.Add(1)
				return nil
			},
			Reconnect: func(ctx context.Context) (uint64, error) { return 1, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	// Seed a live command and workspace to prove Phase 1 failure touches neither.
	eng.mu.Lock()
	eng.commands["cmd-live"] = &command{rec: &pb.CommandRecord{Command: &pb.Command{Id: "cmd-live", State: running, Limits: &pb.CommandLimits{}}}}
	eng.workspaces["ws-live"] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "ws-live", State: idle, Runtime: "vm"}, Volume: "ws/ws-live"}}
	eng.mu.Unlock()

	_, err = eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd: &pb.ManagedArtifact{
			Url:     srv.URL + "/cladefsd",
			Sha256:  strings.Repeat("a", 64),
			Version: "v-bad",
		},
		CladefsdBin: filepath.Join(dir, "bin", "cladefsd"),
	})
	if err == nil {
		t.Fatal("UpgradeSystem succeeded with bad sha256, want error")
	}
	if installs.Load() != 0 || restarts.Load() != 0 {
		t.Fatalf("Phase 1 failure ran side effects: installs=%d restarts=%d", installs.Load(), restarts.Load())
	}
	if eng.isSystemUpgrading() {
		t.Fatal("engine left in systemUpgrading state after Phase 1 failure")
	}
	eng.mu.Lock()
	cmdState := eng.commands["cmd-live"].rec.Command.State
	wsState := eng.workspaces["ws-live"].rec.Workspace.State
	eng.mu.Unlock()
	if cmdState != running || wsState != idle {
		t.Fatalf("live work disrupted on Phase 1 failure: cmd=%v ws=%v", cmdState, wsState)
	}
}

func TestUpgradeSystemUpToDateAndForce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	payload := []byte("cladefsd-v1")
	sum := sha256HexBytes(payload)
	binPath := filepath.Join(dir, "cladefsd")
	if err := os.WriteFile(binPath, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newTestUpgradeServer(t, map[string][]byte{"/cladefsd": payload})

	var restarts atomic.Int32
	var reconnects atomic.Int32
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeOps: &SystemUpgradeOps{
			RestartService: func(ctx context.Context, service string) error {
				restarts.Add(1)
				return nil
			},
			Reconnect: func(ctx context.Context) (uint64, error) {
				reconnects.Add(1)
				return 7, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	// Without --force: already matches SHA-256 -> up-to-date, zero restarts.
	res, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    &pb.ManagedArtifact{Url: srv.URL + "/cladefsd", Sha256: sum, Version: "v1"},
		CladefsdBin: binPath,
	})
	if err != nil {
		t.Fatalf("UpgradeSystem up-to-date: %v", err)
	}
	if res.Status != "up-to-date" || res.CladefsdUpdated || res.RestartedCladefsd {
		t.Fatalf("up-to-date result = %+v", res)
	}
	if restarts.Load() != 0 || reconnects.Load() != 0 {
		t.Fatalf("up-to-date triggered restart/reconnect: %d/%d", restarts.Load(), reconnects.Load())
	}

	// With --force: restarts and reconnects even though binary SHA matches.
	res, err = eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    &pb.ManagedArtifact{Url: srv.URL + "/cladefsd", Sha256: sum, Version: "v1"},
		CladefsdBin: binPath,
		Force:       true,
	})
	if err != nil {
		t.Fatalf("UpgradeSystem force: %v", err)
	}
	if res.Status != "upgraded" || res.CladefsdUpdated || !res.RestartedCladefsd || res.CladefsIncarnation != 7 {
		t.Fatalf("force result = %+v", res)
	}
	if restarts.Load() != 1 || reconnects.Load() != 1 {
		t.Fatalf("force restarts/reconnects = %d/%d, want 1/1", restarts.Load(), reconnects.Load())
	}
}

func TestUpgradeSystemDryRunAndFullLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	units := &fake.Units{}
	t.Cleanup(units.Close)

	binDir := filepath.Join(dir, "usr-local-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cladefsdBin := filepath.Join(binDir, "cladefsd")
	fcBin := filepath.Join(binDir, "firecracker")
	if err := os.WriteFile(cladefsdBin, []byte("old-cladefsd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fcBin, []byte("old-firecracker"), 0o755); err != nil {
		t.Fatal(err)
	}

	newCladefsd := []byte("new-cladefsd-v2")
	newFC := []byte("new-firecracker-v2")
	srv := newTestUpgradeServer(t, map[string][]byte{
		"/cladefsd":    newCladefsd,
		"/firecracker": newFC,
	})

	restartStarted := make(chan string, 1)
	releaseRestart := make(chan struct{})
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: fake.NewSystem(),
		Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeOps: &SystemUpgradeOps{
			RestartService: func(ctx context.Context, service string) error {
				restartStarted <- service
				select {
				case <-releaseRestart:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			Reconnect: func(ctx context.Context) (uint64, error) { return 42, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	// Register an active shell and a running command + cladefs workspace.
	shellDone := make(chan struct{})
	var shellOnce sync.Once
	var shellCancelled atomic.Bool
	eng.mu.Lock()
	eng.shells["sh-1"] = fakeShell("sh-1", "", func() {
		shellCancelled.Store(true)
		shellOnce.Do(func() { close(shellDone) })
	}, shellDone)
	eng.workspaces["ws-1"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{Id: "ws-1", Project: "app", State: idle, Runtime: "cladefs"},
		Volume:    "ws/ws-1",
	}}
	eng.commands["cmd-1"] = &command{
		rec: &pb.CommandRecord{
			Command: &pb.Command{Id: "cmd-1", WorkspaceId: "ws-1", State: running, Limits: &pb.CommandLimits{}},
		},
		out: newOutput(filepath.Join(dir, "cmd-1.log")),
	}
	eng.mu.Unlock()

	req := &pb.WorkerUpgradeSystemRequest{
		Cladefsd:        &pb.ManagedArtifact{Url: srv.URL + "/cladefsd", Sha256: sha256HexBytes(newCladefsd), Version: "v2"},
		Firecracker:     &pb.ManagedArtifact{Url: srv.URL + "/firecracker", Sha256: sha256HexBytes(newFC), Version: "fc-v2"},
		CladefsdBin:     cladefsdBin,
		CladefsdService: "cladefsd-custom.service",
		FirecrackerBin:  fcBin,
	}

	// 1. Dry-run reports all pending work without changing binaries or cancelling anything.
	dryReq := &pb.WorkerUpgradeSystemRequest{
		Cladefsd:        req.Cladefsd,
		Firecracker:     req.Firecracker,
		CladefsdBin:     req.CladefsdBin,
		CladefsdService: req.CladefsdService,
		FirecrackerBin:  req.FirecrackerBin,
		DryRun:          true,
	}
	dryRes, err := eng.UpgradeSystem(t.Context(), dryReq)
	if err != nil {
		t.Fatalf("UpgradeSystem dry-run: %v", err)
	}
	if dryRes.Status != "dry-run" ||
		!dryRes.CladefsdUpdated || !dryRes.FirecrackerUpdated || !dryRes.RestartedCladefsd ||
		dryRes.StoppedCommands != 1 || dryRes.ClosedShells != 1 || dryRes.ReleasedWorkspaces != 1 {
		t.Fatalf("dry-run result = %+v", dryRes)
	}
	if shellCancelled.Load() {
		t.Fatal("dry-run cancelled active shell")
	}
	if got, _ := os.ReadFile(cladefsdBin); string(got) != "old-cladefsd" {
		t.Fatalf("dry-run overwrote cladefsd: %q", got)
	}

	// 2. Real upgrade drains admission, tears down active work, installs binaries, restarts & reconnects.
	type upgradeOut struct {
		res *pb.NodeSystemUpgrade
		err error
	}
	done := make(chan upgradeOut, 1)
	go func() {
		res, err := eng.UpgradeSystem(t.Context(), req)
		done <- upgradeOut{res: res, err: err}
	}()

	var svc string
	select {
	case svc = <-restartStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RestartService during UpgradeSystem")
	}
	if svc != "cladefsd-custom.service" {
		t.Fatalf("restarted service = %q, want cladefsd-custom.service", svc)
	}

	// While upgrade is in progress, admission must hold new work with retryable NodesBusy.
	if adm := eng.admission(); !adm.GetHolding() || !strings.Contains(adm.GetReason(), "upgrading cladefs") {
		t.Fatalf("admission while upgrading = %+v, want upgrading cladefs hold", adm)
	}
	if _, err := eng.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{Id: "ws-during-upgrade", Project: &pb.HostedProject{Name: "app"}}); err == nil {
		t.Fatal("CreateWorkspace succeeded during system upgrade, want NodesBusy")
	} else {
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Code != api.CodeNodesBusy || !ae.Retryable {
			t.Fatalf("CreateWorkspace err = %v, want retryable NodesBusy", err)
		}
	}

	close(releaseRestart)
	out := <-done
	if out.err != nil {
		t.Fatalf("UpgradeSystem failed: %v", out.err)
	}
	res := out.res
	if res.Status != "upgraded" ||
		!res.CladefsdUpdated || !res.FirecrackerUpdated || !res.RestartedCladefsd ||
		res.CladefsIncarnation != 42 ||
		res.ClosedShells != 1 || res.ReleasedWorkspaces != 1 {
		t.Fatalf("upgrade result = %+v", res)
	}
	if !shellCancelled.Load() {
		t.Fatal("active shell was not cancelled during upgrade")
	}
	if got, err := os.ReadFile(cladefsdBin); err != nil || string(got) != string(newCladefsd) {
		t.Fatalf("installed cladefsd = (%q, %v), want %q", got, err, newCladefsd)
	}
	if got, err := os.ReadFile(fcBin); err != nil || string(got) != string(newFC) {
		t.Fatalf("installed firecracker = (%q, %v), want %q", got, err, newFC)
	}
	if eng.isSystemUpgrading() {
		t.Fatal("systemUpgrading flag was not cleared after UpgradeSystem")
	}
	if adm := eng.admission(); adm.GetHolding() && strings.Contains(adm.GetReason(), "upgrading cladefs") {
		t.Fatalf("admission still holding for system upgrade after completion: %+v", adm)
	}
}

// Regression test: StopAllForUpgrade and Close must never nil out the
// cladefs.Store pointer on VMBackend, so racing background operations (like
// EnsureProjectBase cleanup calling DeleteCell) receive a clean error rather
// than panicking on a nil *cladefs.Store.
func TestBackendStoreRemainsNonNilAcrossStopAllForUpgrade(t *testing.T) {
	t.Parallel()
	st := &cladefs.Store{}
	vmb := newVMBackend("", statedir.VMConfig{})
	vmb.store.Store(st)
	if err := vmb.StopAllForUpgrade(t.Context()); err != nil {
		t.Fatalf("VMBackend.StopAllForUpgrade: %v", err)
	}
	if got := vmb.currentStore(); got != st {
		t.Fatalf("VMBackend.currentStore() after StopAllForUpgrade = %v, want non-nil %p", got, st)
	}
}

// A system upgrade holds the worker's own restart from start to end: one
// that restarted between installing cladefsd and Firecracker and restarting
// cladefsd left ubu1 running a cladefsd of wire version 19 that refused
// every new VM's Firecracker of 21.
func TestASystemUpgradeHoldsTheWorkersRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	payload := []byte("cladefsd-v2")
	binPath := filepath.Join(dir, "cladefsd")
	if err := os.WriteFile(binPath, []byte("cladefsd-v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newTestUpgradeServer(t, map[string][]byte{"/cladefsd": payload})
	inRestart := make(chan struct{})
	release := make(chan struct{})
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeOps: &SystemUpgradeOps{
			RestartService: func(ctx context.Context, service string) error {
				close(inRestart)
				<-release
				return nil
			},
			Reconnect: func(ctx context.Context) (uint64, error) { return 7, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	if h := eng.restartHold(); !h.none() {
		t.Fatalf("restart hold before the upgrade = %+v, want none", h)
	}
	done := make(chan error, 1)
	go func() {
		_, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
			Cladefsd:    &pb.ManagedArtifact{Url: srv.URL + "/cladefsd", Sha256: sha256HexBytes(payload), Version: "v2"},
			CladefsdBin: binPath,
		})
		done <- err
	}()
	<-inRestart // binaries installed, cladefsd restarting
	if h := eng.restartHold(); h.system != 1 {
		t.Fatalf("restart hold during a system upgrade = %+v, want it held", h)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if h := eng.restartHold(); !h.none() {
		t.Fatalf("restart hold after the upgrade = %+v, want none", h)
	}
}

// board 15041: if a prior upgrade wrote /usr/local/bin/cladefsd on disk and
// exited before restarting cladefsd.service, a subsequent UpgradeSystem without
// --force must detect the stale running daemon and restart it rather than
// reporting "up-to-date".
func TestUpgradeSystemRestartsStaleRunningCladefsdWithoutForce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	payload := []byte("cladefsd-v2")
	sum := sha256HexBytes(payload)
	binPath := filepath.Join(dir, "cladefsd")
	if err := os.WriteFile(binPath, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	binTime := time.Unix(1795300000, 0)
	if err := os.Chtimes(binPath, binTime, binTime); err != nil {
		t.Fatal(err)
	}
	srv := newTestUpgradeServer(t, map[string][]byte{"/cladefsd": payload})

	serviceStarted := binTime.Add(-time.Hour)
	var restarts atomic.Int32
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeOps: &SystemUpgradeOps{
			ServiceStartedAt: func(context.Context, string) (time.Time, error) {
				return serviceStarted, nil
			},
			RestartService: func(context.Context, string) error {
				restarts.Add(1)
				serviceStarted = binTime.Add(5 * time.Second)
				return nil
			},
			Reconnect: func(context.Context) (uint64, error) { return 9, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	// Without --force: binary SHA matches on disk, but running cladefsd is older -> must restart.
	res, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    &pb.ManagedArtifact{Url: srv.URL + "/cladefsd", Sha256: sum, Version: "v2"},
		CladefsdBin: binPath,
	})
	if err != nil {
		t.Fatalf("UpgradeSystem stale running cladefsd: %v", err)
	}
	if res.Status != "upgraded" || !res.RestartedCladefsd || res.CladefsIncarnation != 9 || restarts.Load() != 1 {
		t.Fatalf("stale result = %+v (restarts=%d), want upgraded+restarted", res, restarts.Load())
	}

	// Second call after restart: running cladefsd is now newer than binary -> up-to-date.
	res, err = eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    &pb.ManagedArtifact{Url: srv.URL + "/cladefsd", Sha256: sum, Version: "v2"},
		CladefsdBin: binPath,
	})
	if err != nil {
		t.Fatalf("UpgradeSystem second call: %v", err)
	}
	if res.Status != "up-to-date" || res.RestartedCladefsd || restarts.Load() != 1 {
		t.Fatalf("second result = %+v (restarts=%d), want up-to-date with no extra restart", res, restarts.Load())
	}
}

// Upgrading only Firecracker and/or the guest kernel (with cladefsd unchanged
// and healthy) must apply atomically for future VMs without stopping running
// commands, closing shells, releasing workspaces, or restarting cladefsd.
func TestUpgradeSystemFirecrackerAndKernelOnlySkipsDrain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	binDir := filepath.Join(dir, "usr-local-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cladefsdPayload := []byte("cladefsd-v1")
	cladefsdBin := filepath.Join(binDir, "cladefsd")
	fcBin := filepath.Join(binDir, "firecracker")
	oldKernel := filepath.Join(dir, "old-vmlinux")
	if err := os.WriteFile(cladefsdBin, cladefsdPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fcBin, []byte("old-fc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldKernel, []byte("old-kernel"), 0o644); err != nil {
		t.Fatal(err)
	}

	newFC := []byte("new-fc-v2")
	newKernel := []byte("new-kernel-v2")
	srv := newTestUpgradeServer(t, map[string][]byte{
		"/cladefsd":    cladefsdPayload,
		"/firecracker": newFC,
		"/vmlinux":     newKernel,
	})

	vmb := newVMBackend(dir, statedir.VMConfig{
		Enabled:        true,
		Default:        true,
		FirecrackerBin: fcBin,
		KernelPath:     oldKernel,
	})
	var restarts atomic.Int32
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		VM:        vmb,
		Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeOps: &SystemUpgradeOps{
			ServiceStartedAt: func(context.Context, string) (time.Time, error) {
				return time.Now().Add(time.Hour), nil
			},
			RestartService: func(context.Context, string) error {
				restarts.Add(1)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	// Seed an active shell, running command, and VM workspace; none may be disrupted.
	shellDone := make(chan struct{})
	var shellCancelled atomic.Bool
	eng.mu.Lock()
	eng.shells["sh-live"] = fakeShell("sh-live", "", func() { shellCancelled.Store(true); close(shellDone) }, shellDone)
	eng.workspaces["ws-live"] = &workspace{rec: &pb.WorkspaceRecord{
		Workspace: &pb.Workspace{Id: "ws-live", Project: "app", State: idle, Runtime: "vm"},
		Volume:    "ws/ws-live",
	}}
	eng.commands["cmd-live"] = &command{
		rec: &pb.CommandRecord{
			Command: &pb.Command{Id: "cmd-live", WorkspaceId: "ws-live", State: running, Limits: &pb.CommandLimits{}},
		},
		out: newOutput(filepath.Join(dir, "cmd-live.log")),
	}
	eng.mu.Unlock()

	req := &pb.WorkerUpgradeSystemRequest{
		Cladefsd:       &pb.ManagedArtifact{Url: srv.URL + "/cladefsd", Sha256: sha256HexBytes(cladefsdPayload), Version: "v1"},
		Firecracker:    &pb.ManagedArtifact{Url: srv.URL + "/firecracker", Sha256: sha256HexBytes(newFC), Version: "fc-v2"},
		Kernel:         &pb.ManagedArtifact{Url: srv.URL + "/vmlinux", Sha256: sha256HexBytes(newKernel), Version: "k-v2"},
		CladefsdBin:    cladefsdBin,
		FirecrackerBin: fcBin,
	}

	dryReq := &pb.WorkerUpgradeSystemRequest{
		Cladefsd:       req.Cladefsd,
		Firecracker:    req.Firecracker,
		Kernel:         req.Kernel,
		CladefsdBin:    req.CladefsdBin,
		FirecrackerBin: req.FirecrackerBin,
		DryRun:         true,
	}
	dryRes, err := eng.UpgradeSystem(t.Context(), dryReq)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dryRes.Status != "dry-run" || dryRes.CladefsdUpdated || !dryRes.FirecrackerUpdated || !dryRes.KernelUpdated ||
		dryRes.RestartedCladefsd || dryRes.StoppedCommands != 0 || dryRes.ClosedShells != 0 || dryRes.ReleasedWorkspaces != 0 {
		t.Fatalf("dry-run result = %+v, want zero disruption with fc+kernel updated", dryRes)
	}

	res, err := eng.UpgradeSystem(t.Context(), req)
	if err != nil {
		t.Fatalf("UpgradeSystem fc+kernel only: %v", err)
	}
	if res.Status != "upgraded" || res.CladefsdUpdated || !res.FirecrackerUpdated || !res.KernelUpdated ||
		res.RestartedCladefsd || res.StoppedCommands != 0 || res.ClosedShells != 0 || res.ReleasedWorkspaces != 0 {
		t.Fatalf("upgrade result = %+v, want upgraded fc+kernel with zero disruption", res)
	}
	if restarts.Load() != 0 || shellCancelled.Load() {
		t.Fatalf("unexpected restart=%d or shellCancelled=%v", restarts.Load(), shellCancelled.Load())
	}
	eng.mu.Lock()
	cmdState := eng.commands["cmd-live"].rec.Command.State
	wsState := eng.workspaces["ws-live"].rec.Workspace.State
	eng.mu.Unlock()
	if cmdState != running || wsState != idle {
		t.Fatalf("live work disrupted: cmd=%v ws=%v", cmdState, wsState)
	}
	if got, err := os.ReadFile(fcBin); err != nil || string(got) != string(newFC) {
		t.Fatalf("installed firecracker = (%q, %v), want %q", got, err, newFC)
	}
	if got, err := os.ReadFile(vmb.CurrentKernelPath()); err != nil || string(got) != string(newKernel) {
		t.Fatalf("active kernel = (%q, %v), want %q", got, err, newKernel)
	}
}

func TestStripRemovedCladefsTOMLAndParseDataDirs(t *testing.T) {
	t.Parallel()
	in := `[daemon]
vm_socket = "/run/machined/cladefs-vm.sock"
drain_secs = 60

[bucket]
url = "s3://hotbed-cladefs"

[disk]
part_cache = true
shared_volume_dir = "/mnt/legacy-shared"
ephemeral_journal = "/mnt/fxdax-scratch/cladefsd/ephemeral"

[[disks]]
id = "disk-0"
path = "/mnt/fxdax-scratch/cladefsd"
durable = true

[[disks]]
id = "disk-1"
path = "/mnt/fxdax-scratch-nvme1/cladefsd"
wal_dir = "/mnt/nvme1/wal"

[cas]
enabled = true
disk = "disk-0"
disk_bytes = "24GiB"
memory_bytes = "512MiB"

[wal]
dir = "/mnt/old-wal"

[buckets.2]
url = "s3://other"

[serve_9p]
initrd = "/boot/initrd"

[peers]
address = "192.168.1.169:9185"
`
	dirs := parseCladefsTOMLDataDirs(in)
	wantDirs := []string{
		"/mnt/legacy-shared",
		"/mnt/fxdax-scratch/cladefsd/ephemeral",
		"/mnt/fxdax-scratch/cladefsd",
		"/mnt/fxdax-scratch-nvme1/cladefsd",
		"/mnt/nvme1/wal",
		"/mnt/old-wal",
	}
	if len(dirs) != len(wantDirs) {
		t.Fatalf("parseCladefsTOMLDataDirs = %v, want %v", dirs, wantDirs)
	}
	for i := range wantDirs {
		if dirs[i] != wantDirs[i] {
			t.Fatalf("parseCladefsTOMLDataDirs[%d] = %q, want %q", i, dirs[i], wantDirs[i])
		}
	}

	cleaned, changed := stripRemovedCladefsTOML(in)
	if !changed {
		t.Fatal("stripRemovedCladefsTOML reported changed=false")
	}
	for _, forbidden := range []string{"[cas]", "disk_bytes", "[wal]", "old-wal", "[buckets.2]", "shared_volume_dir", "durable", "wal_dir", "initrd"} {
		if strings.Contains(cleaned, forbidden) {
			t.Fatalf("cleaned TOML still contains %q:\n%s", forbidden, cleaned)
		}
	}
	for _, kept := range []string{"[daemon]", "[bucket]", "[disk]", "ephemeral_journal", "[[disks]]", "/mnt/fxdax-scratch/cladefsd", "[peers]", "192.168.1.169:9185"} {
		if !strings.Contains(cleaned, kept) {
			t.Fatalf("cleaned TOML dropped %q:\n%s", kept, cleaned)
		}
	}
	if _, changed2 := stripRemovedCladefsTOML(cleaned); changed2 {
		t.Fatalf("stripRemovedCladefsTOML not idempotent:\n%s", cleaned)
	}

	for _, bad := range []string{"", "/", "/etc", "/var/lib", "/mnt", "/run", "relative/path"} {
		if isSafeWipeDir(bad) {
			t.Fatalf("isSafeWipeDir(%q) = true, want false", bad)
		}
	}
	if !isSafeWipeDir("/mnt/fxdax-scratch/cladefsd") || !isSafeWipeDir("/var/lib/cladefsd") {
		t.Fatal("isSafeWipeDir rejected valid cladefs data dirs")
	}
}

func TestUpgradeSystemWipeLocalDataAndStopOnlyLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}

	disk0 := filepath.Join(dir, "disk0", "cladefsd")
	ephDir := filepath.Join(disk0, "ephemeral")
	disk1 := filepath.Join(dir, "disk1", "cladefsd")
	if err := os.MkdirAll(ephDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(disk1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disk0, "old-cell.dat"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ephDir, "wal.log"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disk1, "old-cell2.dat"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	tomlPath := filepath.Join(dir, "cladefs.toml")
	origTOML := "[disk]\nephemeral_journal = " + `"` + ephDir + `"` + "\n\n[[disks]]\nid = \"disk-0\"\npath = " + `"` + disk0 + `"` + "\n\n[[disks]]\nid = \"disk-1\"\npath = " + `"` + disk1 + `"` + "\n\n[cas]\nenabled = true\n"
	if err := os.WriteFile(tomlPath, []byte(origTOML), 0o640); err != nil {
		t.Fatal(err)
	}

	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cladefsdBin := filepath.Join(binDir, "machined")
	if err := os.WriteFile(cladefsdBin, []byte("old-machined"), 0o755); err != nil {
		t.Fatal(err)
	}
	newBin := []byte("new-machined-v13")
	srv := newTestUpgradeServer(t, map[string][]byte{"/machined": newBin})

	var events []string
	var evMu sync.Mutex
	record := func(ev string) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
	}

	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeOps: &SystemUpgradeOps{
			CladefsTOML: tomlPath,
			StopService: func(ctx context.Context, service string) error {
				record("stop:" + service)
				return nil
			},
			InstallFile: func(src, dst, wantSHA string, mode os.FileMode) error {
				record("install:" + filepath.Base(dst))
				return syncFileAtomically(src, dst, wantSHA, mode)
			},
			RestartService: func(ctx context.Context, service string) error {
				record("restart:" + service)
				return nil
			},
			Reconnect: func(ctx context.Context) (uint64, error) {
				record("reconnect")
				return 99, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	art := &pb.ManagedArtifact{Url: srv.URL + "/machined", Sha256: sha256HexBytes(newBin), Version: "cladefs-v13"}

	// Phase 1: stop service, wipe local cladefs dirs, strip [cas], install binary, stay held.
	res1, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:      art,
		CladefsdBin:   cladefsdBin,
		Force:         true,
		WipeLocalData: true,
		StopOnly:      true,
	})
	if err != nil {
		t.Fatalf("Phase 1 UpgradeSystem: %v", err)
	}
	if res1.Status != "stopped" || !res1.CladefsdUpdated || res1.RestartedCladefsd {
		t.Fatalf("Phase 1 result = %+v, want status=stopped cladefsdUpdated=true restarted=false", res1)
	}
	if !eng.isSystemUpgrading() {
		t.Fatal("engine should hold admission (systemUpgrading=true) while stopped between wipe phases")
	}
	if h := eng.restartHold(); h.system != 1 {
		t.Fatalf("restart hold between stopOnly and restart = %+v, want system=1", h)
	}
	if _, err := os.Stat(eng.cladefsStoppedMarkerPath()); err != nil {
		t.Fatalf("expected persisted upgrade hold marker after stopOnly: %v", err)
	}
	// Disk mountpoint dirs preserved, contents deleted.
	for _, d := range []string{disk0, disk1} {
		entries, err := os.ReadDir(d)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", d, err)
		}
		if len(entries) != 0 {
			t.Fatalf("dir %s not empty after wipe: %v", d, entries)
		}
	}
	// [cas] removed from cladefs.toml.
	gotTOML, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gotTOML), "[cas]") {
		t.Fatalf("cladefs.toml still contains [cas]:\n%s", gotTOML)
	}

	// Phase 3: restart service, reconnect, and release admission hold.
	res3, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    art,
		CladefsdBin: cladefsdBin,
		Force:       true,
	})
	if err != nil {
		t.Fatalf("Phase 3 UpgradeSystem: %v", err)
	}
	if res3.Status != "upgraded" || res3.CladefsdUpdated || !res3.RestartedCladefsd || res3.CladefsIncarnation != 99 {
		t.Fatalf("Phase 3 result = %+v, want status=upgraded restarted=true inc=99", res3)
	}
	if eng.isSystemUpgrading() {
		t.Fatal("engine left systemUpgrading=true after Phase 3 restart")
	}
	if h := eng.restartHold(); !h.none() {
		t.Fatalf("restart hold after Phase 3 = %+v, want none", h)
	}
	if _, err := os.Stat(eng.cladefsStoppedMarkerPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upgrade hold marker still present after Phase 3: err=%v", err)
	}
	wantEvents := []string{"stop:machined.service", "install:machined", "restart:machined.service", "reconnect"}
	if strings.Join(events, ",") != strings.Join(wantEvents, ",") {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
}

// Regression test for ci-1dc401a0: if the worker restarts (or crashes) while
// machined/cladefsd is stopped for a multi-phase --wipe-data upgrade, the
// restarted worker must restore the admission + restart hold from disk rather
// than accepting workspaces against a missing machined.sock. A follow-up
// UpgradeSystem (even without Force) or a healthy SampleObjectStore clears it.
func TestUpgradeSystemStopOnlyHoldSurvivesRestartAndSelfHeals(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	cladefsdBin := filepath.Join(dir, "bin", "machined")
	payload := []byte("machined-v14")
	if err := os.MkdirAll(filepath.Dir(cladefsdBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cladefsdBin, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newTestUpgradeServer(t, map[string][]byte{"/machined": payload})
	art := &pb.ManagedArtifact{Url: srv.URL + "/machined", Sha256: sha256HexBytes(payload), Version: "cladefs-v14"}

	newEng := func(restarts *atomic.Int32) *Engine {
		t.Helper()
		eng, err := NewEngine(t.Context(), EngineConfig{
			Dir: dir, NodeID: "n1", Host: "ubu1",
			Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
			Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
			SystemUpgradeOps: &SystemUpgradeOps{
				StopService: func(context.Context, string) error { return nil },
				RestartService: func(context.Context, string) error {
					if restarts != nil {
						restarts.Add(1)
					}
					return nil
				},
				Reconnect: func(context.Context) (uint64, error) { return 77, nil },
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}

	eng1 := newEng(nil)
	if _, err := eng1.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    art,
		CladefsdBin: cladefsdBin,
		Force:       true,
		StopOnly:    true,
	}); err != nil {
		eng1.Close()
		t.Fatalf("Phase 1 StopOnly: %v", err)
	}
	eng1.Close()

	// Simulate worker restart while machined is still stopped.
	var restarts atomic.Int32
	eng2 := newEng(&restarts)
	defer eng2.Close()

	if !eng2.isSystemUpgrading() {
		t.Fatal("restarted worker did not restore systemUpgrading hold from marker")
	}
	if h := eng2.restartHold(); h.system != 1 {
		t.Fatalf("restarted worker restartHold = %+v, want system=1", h)
	}
	if _, err := eng2.CreateWorkspace(t.Context(), &pb.CreateWorkspaceRequest{
		Id:      "ws-during-wipe",
		Project: &pb.HostedProject{Name: "cladefs"},
	}); err == nil {
		t.Fatal("CreateWorkspace succeeded on worker holding for stopped cladefsd, want retryable NODES_BUSY")
	} else {
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Code != api.CodeNodesBusy || !ae.Retryable {
			t.Fatalf("CreateWorkspace err = %v, want retryable NODES_BUSY", err)
		}
	}

	// Follow-up UpgradeSystem without Force still restarts the stopped daemon and clears the hold.
	res, err := eng2.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    art,
		CladefsdBin: cladefsdBin,
	})
	if err != nil {
		t.Fatalf("recovery UpgradeSystem without Force: %v", err)
	}
	if res.Status != "upgraded" || !res.RestartedCladefsd || restarts.Load() != 1 {
		t.Fatalf("recovery result = %+v (restarts=%d), want upgraded+restarted once", res, restarts.Load())
	}
	if eng2.isSystemUpgrading() || !eng2.restartHold().none() {
		t.Fatalf("hold not cleared after recovery UpgradeSystem: upgrading=%v hold=%+v", eng2.isSystemUpgrading(), eng2.restartHold())
	}

	// Self-healing path: if machined is manually restarted outside UpgradeSystem,
	// Sample() clears the leftover hold once GetCounters succeeds (and never while it fails).
	if _, err := eng2.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    art,
		CladefsdBin: cladefsdBin,
		Force:       true,
		StopOnly:    true,
	}); err != nil {
		t.Fatalf("second StopOnly: %v", err)
	}
	eng2.sampleObjectStore = func(context.Context) (*pb.ObjectStoreStats, error) {
		return nil, errors.New("dial unix /run/machined/machined.sock: no such file or directory")
	}
	eng2.Sample()
	if !eng2.isSystemUpgrading() {
		t.Fatal("Sample() cleared upgrade hold while cladefsd was still failing")
	}
	eng2.sampleObjectStore = func(context.Context) (*pb.ObjectStoreStats, error) {
		return &pb.ObjectStoreStats{}, nil
	}
	eng2.Sample()
	if eng2.isSystemUpgrading() {
		t.Fatal("Sample() did not clear leftover upgrade hold after cladefsd answered counters")
	}
	if _, err := os.Stat(eng2.cladefsStoppedMarkerPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker still present after Sample() self-heal: %v", err)
	}
}

func TestUpgradeSystemKeepsHoldWhenRestartOrReconnectFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	payload := []byte("machined-v15")
	srv := newTestUpgradeServer(t, map[string][]byte{"/machined": payload})
	art := &pb.ManagedArtifact{Url: srv.URL + "/machined", Sha256: sha256HexBytes(payload), Version: "cladefs-v15"}
	cladefsdBin := filepath.Join(dir, "bin", "machined")

	var failReconnect atomic.Bool
	failReconnect.Store(true)
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		Artifacts: &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeOps: &SystemUpgradeOps{
			RestartService: func(context.Context, string) error { return nil },
			Reconnect: func(context.Context) (uint64, error) {
				if failReconnect.Load() {
					return 0, errors.New("machined.sock not ready")
				}
				return 88, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	if _, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    art,
		CladefsdBin: cladefsdBin,
		Force:       true,
	}); err == nil {
		t.Fatal("UpgradeSystem succeeded when Reconnect failed, want error")
	}
	if !eng.isSystemUpgrading() {
		t.Fatal("engine cleared systemUpgrading after failed Reconnect; node would accept work while machined is down")
	}
	if h := eng.restartHold(); h.system != 1 {
		t.Fatalf("restartHold after failed Reconnect = %+v, want system=1", h)
	}
	if _, err := os.Stat(eng.cladefsStoppedMarkerPath()); err != nil {
		t.Fatalf("expected persisted upgrade hold marker after failed Reconnect: %v", err)
	}

	failReconnect.Store(false)
	if _, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		Cladefsd:    art,
		CladefsdBin: cladefsdBin,
	}); err != nil {
		t.Fatalf("retry UpgradeSystem after reconnect recovers: %v", err)
	}
	if eng.isSystemUpgrading() || !eng.restartHold().none() {
		t.Fatalf("hold not cleared after retry succeeded: upgrading=%v hold=%+v", eng.isSystemUpgrading(), eng.restartHold())
	}
}

func TestUpgradeSystemFalsimBPFToolchainNonDisruptive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	tcTar := buildTestTarGz(t, []testTarEntry{
		{name: "bin/cargo", body: "#!/bin/sh\n", mode: 0o755},
		{name: "bin/rustc", body: "#!/bin/sh\n", mode: 0o755},
		{name: "bin/bpf-linker", body: "#!/bin/sh\n", mode: 0o755},
		{name: "vendor/aya-ebpf/Cargo.toml", body: "[package]\n", mode: 0o644},
	})
	srv := newTestUpgradeServer(t, map[string][]byte{
		"/falsim-bpf-toolchain-linux-amd64.tar.gz": tcTar,
	})

	var restarts atomic.Int32
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "ubu1",
		Store: store, BaseImage: fake.BaseImage(store), Units: &fake.Units{}, System: fake.NewSystem(),
		Artifacts:         &ArtifactStore{WorkerDir: dir, DownloadClient: srv.Client()},
		SystemUpgradeArch: "amd64",
		SystemUpgradeOps: &SystemUpgradeOps{
			RestartService: func(context.Context, string) error {
				restarts.Add(1)
				return nil
			},
			Reconnect: func(context.Context) (uint64, error) { return 1, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })

	// Seed a live command to verify BPF toolchain upgrade is completely non-disruptive.
	eng.mu.Lock()
	eng.commands["cmd-live"] = &command{rec: &pb.CommandRecord{Command: &pb.Command{Id: "cmd-live", State: running, Limits: &pb.CommandLimits{}}}}
	eng.mu.Unlock()

	tcArt := &pb.ManagedArtifact{
		Url:     srv.URL + "/falsim-bpf-toolchain-linux-amd64.tar.gz",
		Sha256:  sha256HexBytes(tcTar),
		Version: "v0.11.0",
	}
	res, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		FalsimBpfToolchain: tcArt,
	})
	if err != nil {
		t.Fatalf("UpgradeSystem BPF toolchain: %v", err)
	}
	if res.Status != "upgraded" || !res.FalsimBpfToolchainUpdated || res.FalsimBpfToolchainVersion != "v0.11.0" || res.RestartedCladefsd || res.StoppedCommands != 0 {
		t.Fatalf("unexpected upgrade result: %+v", res)
	}
	if restarts.Load() != 0 {
		t.Fatalf("BPF toolchain upgrade restarted cladefsd %d times, want 0", restarts.Load())
	}
	eng.mu.Lock()
	ready := eng.falsimEbpfRustReadyLocked()
	cmdState := eng.commands["cmd-live"].rec.Command.State
	eng.mu.Unlock()
	if !ready {
		t.Fatal("expected falsimEbpfRustReadyLocked()=true after BPF toolchain upgrade")
	}
	if cmdState != running {
		t.Fatalf("live command disrupted: state=%v, want running", cmdState)
	}

	// Second upgrade with identical artifact reports up-to-date.
	res2, err := eng.UpgradeSystem(t.Context(), &pb.WorkerUpgradeSystemRequest{
		FalsimBpfToolchain: tcArt,
	})
	if err != nil {
		t.Fatalf("second UpgradeSystem BPF toolchain: %v", err)
	}
	if res2.Status != "up-to-date" || res2.FalsimBpfToolchainUpdated {
		t.Fatalf("expected up-to-date on second run, got %+v", res2)
	}
}
