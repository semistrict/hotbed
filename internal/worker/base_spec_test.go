package worker

import (
	"context"
	"io"
	"os/user"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/unit"
)

type identitySpyRuntime struct {
	runtime.WorkspaceRuntime
	mu        sync.Mutex
	cmdSpec   runtime.CommandSpec
	shellSpec runtime.ShellSpec
	syncSpec  runtime.SyncSpec
}

func (s *identitySpyRuntime) Kind() string { return runtime.KindVM }

func (s *identitySpyRuntime) StartCommand(_ context.Context, _ string, spec runtime.CommandSpec) error {
	s.mu.Lock()
	s.cmdSpec = spec
	s.mu.Unlock()
	return nil
}

func (s *identitySpyRuntime) StreamLogs(_ context.Context, _, _ string, _ int64, _ bool, _ io.Writer) (int64, error) {
	return 0, nil
}

func (s *identitySpyRuntime) StatusMany(_ context.Context, _ string, _ []string) (map[string]runtime.CommandStatus, error) {
	return nil, nil
}

func (s *identitySpyRuntime) StartShell(_ context.Context, _ string, spec runtime.ShellSpec, _ unit.ShellIO) (unit.ShellHandle, error) {
	s.mu.Lock()
	s.shellSpec = spec
	s.mu.Unlock()
	return nil, nil
}

func (s *identitySpyRuntime) ApplySync(_ context.Context, _ string, spec runtime.SyncSpec) (int, error) {
	s.mu.Lock()
	s.syncSpec = spec
	s.mu.Unlock()
	return 0, nil
}

// Workers whose commands run as different host users build the same OS base
// image, and so share project bases, unless they run host-FUSE, whose
// commands run as the host user in a cell mounted on the host.
func TestWorkersShareTheirBaseImageWhateverTheirHostUser(t *testing.T) {
	vm := statedir.WorkerConfig{VM: &statedir.VMConfig{Enabled: true}}
	ubu1, cloud, mac := vm, vm, vm
	ubu1.User, cloud.User, mac.User = "ramon", "hotbed", "ramon"
	k1 := workerBaseSpec(ubu1, 1000, 1000).Key()
	if k2 := workerBaseSpec(cloud, 1001, 1001).Key(); k2 != k1 {
		t.Fatalf("base image keys differ across host users: %s (ramon 1000) vs %s (hotbed 1001)", k1, k2)
	}
	if k3 := workerBaseSpec(mac, 501, 20).Key(); k3 != k1 {
		t.Fatalf("base image keys differ across host users: %s vs %s (ramon 501)", k1, k3)
	}
	fuse := ubu1
	fuse.CladefsFUSE = &statedir.CladefsFUSEConfig{Enabled: true}
	if got := workerBaseSpec(fuse, 1234, 1234); got.User != "ramon" || got.UID != 1234 {
		t.Fatalf("a host-FUSE worker's base spec = %+v, want its host user", got)
	}
}

// VM commands, shells, and git sync run inside the shared guest rootfs as its
// BaseSpec user (e.g. hotbed 1000), never as the worker's host user (e.g.
// hotbed 1001 on cloud nodes or ramon 501 on Macs, which failed with
// "Permission denied" writing to /work owned by 1000).
func TestVMGuestWorkUsesBaseSpecUserNotHostUser(t *testing.T) {
	origLookup := lookupOSUser
	t.Cleanup(func() { lookupOSUser = origLookup })
	lookupOSUser = func(name string) (*user.User, error) {
		if name == "cloudhost" {
			// Pick a host UID guaranteed to differ from both os.Getuid() and BaseSpec (1000).
			return &user.User{Username: "cloudhost", Uid: "9001", Gid: "9002", HomeDir: "/home/cloudhost"}, nil
		}
		return origLookup(name)
	}

	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "volumes")}
	bi := fake.BaseImage(store)
	bi.Spec = baseimage.Spec{} // normalized: hotbed, 1000, 1000
	spy := &identitySpyRuntime{}
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir:       dir,
		NodeID:    "n1",
		Host:      "cloud-node",
		User:      "cloudhost",
		Store:     store,
		BaseImage: bi,
		Units:     &fake.Units{},
		System:    fake.NewSystem(),
		Runtime:   spy,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	if eng.cred == nil || eng.cred.Uid != 9001 {
		t.Fatalf("eng.cred = %+v, want non-nil host credential uid 9001", eng.cred)
	}

	// 1. Guest command (and guestExecutor UID/GID).
	cmd := eng.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id:          "cmd1",
			WorkspaceId: "ws1",
			Args:        []string{"true"},
			Limits:      &pb.CommandLimits{},
		},
		Dir: "/work",
	})
	eng.mu.Lock()
	gs, err := eng.guestSpec(cmd)
	eng.mu.Unlock()
	if err != nil {
		t.Fatalf("guestSpec: %v", err)
	}
	if err := eng.guest.Start(t.Context(), launch{ref: cmdRef{id: "cmd1", target: "ws1", unit: "u1"}, guest: gs}); err != nil {
		t.Fatalf("guest.Start: %v", err)
	}
	if spy.cmdSpec.User != "hotbed" || spy.cmdSpec.UID != 1000 || spy.cmdSpec.GID != 1000 {
		t.Fatalf("guest command identity = (%q, %d, %d), want (hotbed, 1000, 1000)", spy.cmdSpec.User, spy.cmdSpec.UID, spy.cmdSpec.GID)
	}
	if !slices.Contains(spy.cmdSpec.Env, "XDG_RUNTIME_DIR=/run/user/1000") {
		t.Fatalf("guest command env missing guest XDG_RUNTIME_DIR: %v", spy.cmdSpec.Env)
	}

	// 2. Guest shell.
	w := &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "ws1", SessionId: "s1"}}}
	eng.mu.Lock()
	shSpec := eng.guestShellSpec(w, "", []string{"/bin/bash"}, nil, nil, false)
	eng.mu.Unlock()
	if _, err := eng.guest.StartShell(t.Context(), "ws1", shSpec, unit.ShellIO{}); err != nil {
		t.Fatalf("guest.StartShell: %v", err)
	}
	if spy.shellSpec.User != "hotbed" || spy.shellSpec.UID != 1000 || spy.shellSpec.GID != 1000 {
		t.Fatalf("guest shell identity = (%q, %d, %d), want (hotbed, 1000, 1000)", spy.shellSpec.User, spy.shellSpec.UID, spy.shellSpec.GID)
	}
	if !slices.Contains(spy.shellSpec.Env, "XDG_RUNTIME_DIR=/run/user/1000") {
		t.Fatalf("guest shell env missing guest XDG_RUNTIME_DIR: %v", spy.shellSpec.Env)
	}

	// 3. Guest git sync.
	if _, err := eng.applyViaRuntime(t.Context(), "ws1", "repo", "/tmp/bundle", "abc", "def", nil); err != nil {
		t.Fatalf("applyViaRuntime: %v", err)
	}
	if spy.syncSpec.UID != 1000 || spy.syncSpec.GID != 1000 {
		t.Fatalf("guest sync identity = (%d, %d), want (1000, 1000)", spy.syncSpec.UID, spy.syncSpec.GID)
	}
}
