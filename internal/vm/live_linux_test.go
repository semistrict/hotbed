//go:build linux

package vm_test

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	machinedv1 "github.com/semistrict/cladefs/go/machined/v1"

	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/vm"
)

// TestLiveLinuxMachinedEndToEnd exercises the full Linux machined + Firecracker
// stack when HOTBED_LIVE_VM_TEST=1 is set (skipped in normal CI/unit runs).
func TestLiveLinuxMachinedEndToEnd(t *testing.T) {
	if os.Getenv("HOTBED_LIVE_VM_TEST") != "1" {
		t.Skip("set HOTBED_LIVE_VM_TEST=1 on a machined + KVM host to run live Linux machined test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	machinedSock := os.Getenv("HOTBED_LIVE_MACHINED_SOCK")
	if machinedSock == "" {
		machinedSock = vm.DefaultLinuxMachinedSock
	}
	machinedImages := os.Getenv("HOTBED_LIVE_MACHINED_IMAGES")
	if machinedImages == "" {
		machinedImages = vm.DefaultLinuxMachinedImages
	}
	runDir := filepath.Join("/run/hotbed-live-vm-test")
	_ = os.RemoveAll(runDir)
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })

	conn, err := vm.DialMachined(machinedSock)
	if err != nil {
		t.Fatalf("DialMachined: %v", err)
	}
	defer conn.Close()

	store, err := cladefs.Open(ctx, cladefs.Config{
		ControlSock: machinedSock,
		VMSock:      machinedSock,
		CellRoot:    filepath.Join(machinedImages, "hotbed"),
		DefaultCap:  4 << 30,
	})
	if err != nil {
		t.Fatalf("cladefs.Open: %v", err)
	}
	defer store.Close()

	tarPath := filepath.Join(store.PickRoot(), "debian-guestd-live.tar")
	t.Cleanup(func() { _ = os.Remove(tarPath) })
	if err := vm.BuildGuestTar(ctx, vm.GuestImageOptions{
		ImageRef:   "public.ecr.aws/debian/debian:trixie-slim",
		Arch:       goruntime.GOARCH,
		DNSServers: []string{vm.MachinedGateway},
		OutTar:     tarPath,
	}); err != nil {
		t.Fatalf("BuildGuestTar: %v", err)
	}

	baseRef, err := store.ImportImage(ctx, tarPath, 4<<30)
	if err != nil {
		t.Fatalf("ImportImage: %v", err)
	}
	t.Cleanup(func() {
		cctx, cc := context.WithTimeout(context.Background(), 15*time.Second)
		defer cc()
		_ = store.DeleteCell(cctx, baseRef.Tenant, baseRef.Cell)
	})

	gaSockDir, err := os.MkdirTemp("/tmp", "hb-live-ga-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(gaSockDir) })
	gaSock := filepath.Join(gaSockDir, "git-cred.sock")
	gaLn, err := net.Listen("unix", gaSock)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(gaSock, 0o666)
	t.Cleanup(func() { _ = gaLn.Close() })
	go func() {
		for {
			c, err := gaLn.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("LIVE_GITAUTH_VSOCK_OK\n"))
			_ = c.Close()
		}
	}()

	vmm := vm.NewMachined(machinedv1.NewMachinedClient(conn), machinedImages)
	mgr, err := vm.NewManager(vm.Config{
		KernelPath:       os.Getenv("HOTBED_LIVE_KERNEL_PATH"),
		GuestdBin:        os.Getenv("HOTBED_LIVE_GUESTD_BIN"),
		RunDir:           runDir,
		DefaultVCPUs:     2,
		DefaultMemMiB:    512,
		DefaultDiskBytes: 4 << 30,
		// What a workspace's VM needs to go without exits at PAUSE, as on nodes
		// that take --kvm runs.
		NestedKVM:       true,
		GitAuthHostSock: gaSock,
		BootTimeout:     60 * time.Second,
		ShutdownTimeout: 8 * time.Second,
	}, vm.WithVMM(vmm))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Only x86 has exits at PAUSE to turn off.
	for id, noPauseExits := range map[string]bool{"ws-live-1": false, "ws-live-no-pause-exits": true} {
		if noPauseExits && goruntime.GOARCH != "amd64" {
			continue
		}
		t.Run(id, func(t *testing.T) {
			wsRef, err := store.ForkVersion(ctx, baseRef, false)
			if err != nil {
				t.Fatalf("ForkVersion: %v", err)
			}
			t.Cleanup(func() {
				cctx, cc := context.WithTimeout(context.Background(), 15*time.Second)
				defer cc()
				_ = store.DeleteCell(cctx, wsRef.Tenant, wsRef.Cell)
			})

			inst, err := mgr.Start(ctx, vm.LaunchSpec{ID: id, CellHostPath: wsRef.CellID(), DisablePauseExits: noPauseExits})
			if err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			if inst.DisablePauseExits != noPauseExits {
				t.Errorf("DisablePauseExits = %v, want %v", inst.DisablePauseExits, noPauseExits)
			}
			t.Logf("VM booted in %s: unit=%s vsock=%s", inst.Boot, inst.UnitName, inst.VsockUDS)

			rt := runtime.NewGuestRuntime(&liveResolver{mgr: mgr})
			if err := rt.StartCommand(ctx, id, runtime.CommandSpec{
				ID:   "live-check",
				Argv: []string{"/bin/sh", "-c", "cat /proc/self/cgroup; test -x /run/hotbed-tools/hotbed-guestd && grep -q trixie /etc/os-release && echo LIVE_LINUX_MACHINED_OK"},
				Dir:  "/work",
			}); err != nil {
				t.Fatalf("StartCommand: %v", err)
			}
			var out bytes.Buffer
			if _, err := rt.StreamLogs(ctx, id, "live-check", 0, true, &out); err != nil {
				t.Fatalf("StreamLogs: %v", err)
			}
			if !strings.Contains(out.String(), "0::/hotbed/live-check") || !strings.Contains(out.String(), "LIVE_LINUX_MACHINED_OK") {
				t.Fatalf("command output:\n%s", out.String())
			}

			if err := mgr.Stop(ctx, id, true); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		})
	}
}
