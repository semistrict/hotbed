package worker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
)

// Regression test for board 16079: workers with native host runtime enabled
// (darwin macOS workers) advertise "host" in Heartbeat, run commands directly
// on the host without touching cladefs/VMs, stream logs, and remove the host
// workspace directory on release.
func TestNativeHostWorkspaceRunAndRelease(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              dir,
		Host:             "test-mac",
		NodeID:           "node-mac",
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

	hb := eng.Heartbeat("cluster-1")
	if !slices.Contains(hb.GetResources().GetRuntimes(), runtime.KindHost) {
		t.Fatalf("Heartbeat runtimes = %v, want %q included", hb.GetResources().GetRuntimes(), runtime.KindHost)
	}

	ws, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-host-1",
		SessionId: "sess-1",
		Agent:     "ci",
		Repo:      "cladefs",
		Runtime:   runtime.KindHost,
		Project: &pb.HostedProject{
			Name:  "cladefs",
			Repos: []*pb.Repo{{Id: "cladefs", Url: "https://github.com/semistrict/cladefs.git"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateWorkspace(host): %v", err)
	}
	if ws.GetRuntime() != runtime.KindHost || ws.GetState() != pb.WorkspaceState_WORKSPACE_STATE_IDLE {
		t.Fatalf("ws = (runtime=%q state=%v), want host/IDLE", ws.GetRuntime(), ws.GetState())
	}
	wsDir := eng.nativeHostWorkspaceDir("ws-host-1")
	if st, err := os.Stat(filepath.Join(wsDir, "cladefs")); err != nil || !st.IsDir() {
		t.Fatalf("expected repo dir in %s, err=%v", wsDir, err)
	}

	cmd, err := eng.Exec(ctx, &pb.RunCommandRequest{
		WorkspaceId: "ws-host-1",
		Repo:        "cladefs",
		Args:        []string{"sh", "-c", `echo "pwd=$(pwd) bin=${HOTBED_BIN:+set}"`},
		Tty:         pb.TtyMode_TTY_MODE_OFF,
	})
	if err != nil {
		t.Fatalf("Exec(host): %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		eng.step(ctx)
		cur, ok := eng.Command(cmd.GetId())
		if !ok {
			t.Fatalf("Command(%s) not found", cmd.GetId())
		}
		if cur.GetState() == pb.CommandState_COMMAND_STATE_SUCCEEDED {
			break
		}
		if cur.GetState() == pb.CommandState_COMMAND_STATE_FAILED {
			t.Fatalf("command failed: %+v", cur)
		}
		time.Sleep(20 * time.Millisecond)
	}
	finalCmd, ok := eng.Command(cmd.GetId())
	if !ok {
		t.Fatalf("Command(%s) final not found", cmd.GetId())
	}
	if finalCmd.GetState() != pb.CommandState_COMMAND_STATE_SUCCEEDED {
		t.Fatalf("final state = %v, want SUCCEEDED", finalCmd.GetState())
	}
	lp, err := eng.logPath(cmd.GetId())
	if err != nil {
		t.Fatalf("logPath: %v", err)
	}
	logBytes, err := os.ReadFile(lp)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(logBytes), "cladefs") || !strings.Contains(string(logBytes), "bin=set") {
		t.Fatalf("unexpected native host command log: %q", string(logBytes))
	}

	if err := eng.ReleaseWorkspace(ctx, "ws-host-1"); err != nil {
		t.Fatalf("ReleaseWorkspace: %v", err)
	}
	if _, err := os.Stat(wsDir); !os.IsNotExist(err) {
		t.Fatalf("host workspace dir still exists after release: %v", err)
	}
}
