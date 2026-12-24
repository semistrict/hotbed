package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/vm"
)

func TestEngineCheckVMHungTasksSurfacesWarningAndHostSwap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	capi := newStrictVMCladefsClient()
	vmb, _ := newTestVMBackend(t, capi, newFakeVMLauncher())
	vmb.imagesMu.Lock()
	vmb.baseImages[vmb.baseKeyFor(baseimage.Spec{})] = cladefs.CellRef{Tenant: 1, Cell: 999, Version: 1}
	vmb.imagesMu.Unlock()

	now := time.Unix(1_700_000_000, 0)
	units := &fake.Units{}
	t.Cleanup(units.Close)

	eng, err := NewEngine(ctx, EngineConfig{
		Dir:              t.TempDir(),
		NodeID:           "n-hung",
		Host:             "vm-hung",
		ControllerNodeID: "ctrl-1",
		Store:            &fake.Store{Root: t.TempDir()},
		VM:               vmb,
		Units:            units,
		System:           fake.NewSystem(),
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { eng.Close() })
	runInVMs(t, eng)

	if _, err := eng.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id:        "ws-hung",
		SessionId: "s-hung",
		Agent:     "agent-1",
		Project:   &pb.HostedProject{Name: "cladefs"},
	}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	consolePath := filepath.Join(t.TempDir(), "console.log")
	if err := os.WriteFile(consolePath, []byte("boot ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed a running VM instance with console.log and a host VM unit holding
	// 5.6 GiB of host swap so checkVMHungTasks records it.
	vmb.Manager().SeedInstanceForTest(&vm.Instance{
		ID:         "ws-hung",
		UnitName:   "hotbed-vm-ws-hung",
		ConsoleLog: consolePath,
	})
	eng.guest.mu.Lock()
	eng.guest.vmCgroups["ws-hung"] = "/hotbed.slice/hotbed-vm-ws-hung.service"
	eng.guest.mu.Unlock()
	units.SetAnon("hotbed-vm-ws-hung", 2<<30)
	units.SetSwap("hotbed-vm-ws-hung", 6_012_954_214) // ~5.6 GiB

	logPath, err := eng.logPath("cmd-hung-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("running tests...\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.commands["cmd-hung-1"] = &command{
		rec: &pb.CommandRecord{Command: &pb.Command{
			Id:          "cmd-hung-1",
			WorkspaceId: "ws-hung",
			SessionId:   "s-hung",
			State:       running,
		}},
		out: newOutput(logPath),
	}
	eng.mu.Unlock()

	// Append an async_pf hung-task report to console.log and trigger scan.
	f, err := os.OpenFile(consolePath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("" +
		"[ 2401.100000] INFO: task cladefsd:37653 blocked for more than 120 seconds.\n" +
		"[ 2401.200000] Call Trace:\n" +
		"[ 2401.200100]  <TASK>\n" +
		"[ 2401.200200]  __schedule+0x3e4/0x11a0\n" +
		"[ 2401.200300]  kvm_async_pf_task_wait_schedule+0x172/0x1e0\n" +
		"[ 2401.200400]  </TASK>\n")
	_ = f.Close()

	eng.checkVMHungTasks(ctx)

	cmd, ok := eng.Command("cmd-hung-1")
	if !ok {
		t.Fatal("command missing")
	}
	for _, want := range []string{
		"warning: guest kernel hung task cladefsd:37653 blocked >120s",
		"kvm_async_pf_task_wait_schedule",
		"host VM swap 5.6 GiB",
	} {
		if !strings.Contains(cmd.Reason, want) {
			t.Errorf("cmd.Reason = %q, want substring %q", cmd.Reason, want)
		}
	}

	// QueryOutput exposes the warning for `hotbed output` callers too.
	out, err := eng.QueryOutput(ctx, &pb.QueryOutputRequest{Id: "cmd-hung-1"})
	if err != nil {
		t.Fatalf("QueryOutput: %v", err)
	}
	if out.Warning != cmd.Reason {
		t.Errorf("OutputQuery.Warning = %q, want %q", out.Warning, cmd.Reason)
	}

	// A later non-async-PF hung task must not downgrade the async-PF warning.
	now = now.Add(hungTaskCheckInterval)
	f, err = os.OpenFile(consolePath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("" +
		"[ 2525.100000] INFO: task sync:42 blocked for more than 120 seconds.\n" +
		"[ 2525.200000] Call Trace:\n" +
		"[ 2525.200100]  <TASK>\n" +
		"[ 2525.200200]  xfs_ilock+0x55/0x110\n" +
		"[ 2525.200300]  </TASK>\n")
	_ = f.Close()
	eng.checkVMHungTasks(ctx)

	cmd2, _ := eng.Command("cmd-hung-1")
	if !strings.Contains(cmd2.Reason, "kvm_async_pf_task_wait_schedule") {
		t.Errorf("non-async-PF hung task downgraded cmd.Reason to %q", cmd2.Reason)
	}
}
