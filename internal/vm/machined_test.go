package vm

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	machinedv1 "github.com/semistrict/cladefs/go/machined/v1"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/storage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type fakeConsoleStream struct {
	grpc.ClientStream
}

func (fakeConsoleStream) Recv() (*machinedv1.StreamConsoleResponse, error) {
	return nil, io.EOF
}

type fakeMachinedClient struct {
	machinedv1.MachinedClient
	mu           sync.Mutex
	machines     map[string]*machinedv1.Machine
	createReqs   []*machinedv1.CreateMachineRequest
	startReqs    []*machinedv1.StartMachineRequest
	deleteReqs   []*machinedv1.DeleteMachineRequest
	restoreReqs  []*machinedv1.RestoreMachineRequest
	calls        []string
	nextPID      uint32
	startErr     error
	snapErr      error
	restoreErr   error
	startErrFn   func(attempt int) error
	vsockForName func(name string) string
	// predatesPauseExits is a machined built before
	// MachineSpec.disable_pause_exits, which drops it.
	predatesPauseExits bool
}

func newFakeMachinedClient() *fakeMachinedClient {
	return &fakeMachinedClient{
		machines: map[string]*machinedv1.Machine{},
		nextPID:  4200,
	}
}

func (f *fakeMachinedClient) CreateMachine(_ context.Context, req *machinedv1.CreateMachineRequest, _ ...grpc.CallOption) (*machinedv1.CreateMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "CreateMachine:"+req.GetName())
	f.createReqs = append(f.createReqs, req)
	spec := req.GetSpec()
	if f.predatesPauseExits {
		spec = proto.CloneOf(spec)
		spec.DisablePauseExits = false
	}
	m := &machinedv1.Machine{
		Name:   req.GetName(),
		Spec:   spec,
		Status: &machinedv1.MachineStatus{State: machinedv1.MachineState_MACHINE_STATE_CREATED},
	}
	f.machines[req.GetName()] = m
	return &machinedv1.CreateMachineResponse{Machine: m}, nil
}

func (f *fakeMachinedClient) StartMachine(_ context.Context, req *machinedv1.StartMachineRequest, _ ...grpc.CallOption) (*machinedv1.StartMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "StartMachine:"+req.GetName())
	f.startReqs = append(f.startReqs, req)
	if f.startErrFn != nil {
		if err := f.startErrFn(len(f.startReqs)); err != nil {
			return nil, err
		}
	}
	if f.startErr != nil {
		return nil, f.startErr
	}
	m, ok := f.machines[req.GetName()]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	f.nextPID++
	m.Pid = f.nextPID
	if f.vsockForName != nil {
		m.VsockSocket = f.vsockForName(req.GetName())
	} else {
		m.VsockSocket = "/tmp/fake-" + req.GetName() + ".vsock"
	}
	m.Status = &machinedv1.MachineStatus{State: machinedv1.MachineState_MACHINE_STATE_RUNNING}
	return &machinedv1.StartMachineResponse{Machine: m}, nil
}

func (f *fakeMachinedClient) DeleteMachine(_ context.Context, req *machinedv1.DeleteMachineRequest, _ ...grpc.CallOption) (*machinedv1.DeleteMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "DeleteMachine:"+req.GetName())
	f.deleteReqs = append(f.deleteReqs, req)
	if _, ok := f.machines[req.GetName()]; !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	delete(f.machines, req.GetName())
	return &machinedv1.DeleteMachineResponse{}, nil
}

func (f *fakeMachinedClient) GetMachine(_ context.Context, req *machinedv1.GetMachineRequest, _ ...grpc.CallOption) (*machinedv1.GetMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.machines[req.GetName()]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &machinedv1.GetMachineResponse{Machine: m}, nil
}

func (f *fakeMachinedClient) ListMachines(_ context.Context, _ *machinedv1.ListMachinesRequest, _ ...grpc.CallOption) (*machinedv1.ListMachinesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var list []*machinedv1.Machine
	for _, m := range f.machines {
		list = append(list, m)
	}
	return &machinedv1.ListMachinesResponse{Machines: list}, nil
}

func (f *fakeMachinedClient) StreamConsole(_ context.Context, _ *machinedv1.StreamConsoleRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[machinedv1.StreamConsoleResponse], error) {
	return fakeConsoleStream{}, nil
}

func (f *fakeMachinedClient) PauseMachine(_ context.Context, req *machinedv1.PauseMachineRequest, _ ...grpc.CallOption) (*machinedv1.PauseMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "PauseMachine:"+req.GetName())
	m, ok := f.machines[req.GetName()]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	m.Status = &machinedv1.MachineStatus{State: machinedv1.MachineState_MACHINE_STATE_SUSPENDED}
	return &machinedv1.PauseMachineResponse{Machine: m}, nil
}

func (f *fakeMachinedClient) ResumeMachine(_ context.Context, req *machinedv1.ResumeMachineRequest, _ ...grpc.CallOption) (*machinedv1.ResumeMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "ResumeMachine:"+req.GetName())
	m, ok := f.machines[req.GetName()]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	m.Status = &machinedv1.MachineStatus{State: machinedv1.MachineState_MACHINE_STATE_RUNNING}
	return &machinedv1.ResumeMachineResponse{Machine: m}, nil
}

func (f *fakeMachinedClient) SnapshotMachine(_ context.Context, req *machinedv1.SnapshotMachineRequest, _ ...grpc.CallOption) (*machinedv1.SnapshotMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "SnapshotMachine:"+req.GetName())
	if f.snapErr != nil {
		return nil, f.snapErr
	}
	if err := os.WriteFile(req.GetSnapshotPath(), []byte("fake-machined-vmstate"), 0o600); err != nil {
		return nil, status.Errorf(codes.Internal, "write snapshot: %v", err)
	}
	// Real machined writes <snapshot_path>.machined-meta.json beside every snapshot.
	if err := os.WriteFile(req.GetSnapshotPath()+machinedMetaSuffix, []byte(`{"version":1,"cpu_fingerprint":"test-fp"}`), 0o600); err != nil {
		return nil, status.Errorf(codes.Internal, "write snapshot meta: %v", err)
	}
	return &machinedv1.SnapshotMachineResponse{
		MemoryTenant:  1,
		MemoryCell:    77,
		MemoryVersion: 5,
	}, nil
}

func (f *fakeMachinedClient) RestoreMachine(_ context.Context, req *machinedv1.RestoreMachineRequest, _ ...grpc.CallOption) (*machinedv1.RestoreMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "RestoreMachine:"+req.GetName())
	f.restoreReqs = append(f.restoreReqs, req)
	if f.restoreErr != nil {
		return nil, f.restoreErr
	}
	// Real machined requires both the vmstate file and its .machined-meta.json sidecar.
	stateBytes, err := os.ReadFile(req.GetSnapshotPath())
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "reading snapshot state %s: %v", req.GetSnapshotPath(), err)
	}
	if string(stateBytes) != "fake-machined-vmstate" {
		return nil, status.Errorf(codes.FailedPrecondition, "unexpected snapshot state %q", string(stateBytes))
	}
	metaPath := req.GetSnapshotPath() + machinedMetaSuffix
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "reading snapshot metadata %s: %v", metaPath, err)
	}
	if string(metaBytes) != `{"version":1,"cpu_fingerprint":"test-fp"}` {
		return nil, status.Errorf(codes.FailedPrecondition, "unexpected snapshot metadata %q", string(metaBytes))
	}
	f.nextPID++
	vsock := "/tmp/fake-restored-" + req.GetName() + ".vsock"
	if f.vsockForName != nil {
		vsock = f.vsockForName(req.GetName())
	}
	m := &machinedv1.Machine{
		Name:        req.GetName(),
		Pid:         f.nextPID,
		VsockSocket: vsock,
		Spec: &machinedv1.MachineSpec{
			Vcpus:       2,
			MemoryBytes: 1024 << 20,
			Root:        req.GetRoot(),
			Network:     req.GetNetwork(),
			Labels:      req.GetLabels(),
		},
		Status: &machinedv1.MachineStatus{State: machinedv1.MachineState_MACHINE_STATE_RUNNING},
	}
	f.machines[req.GetName()] = m
	return &machinedv1.RestoreMachineResponse{Machine: m}, nil
}

// A machined machine's guest is told the vCPUs it boots with, what it asks
// or the default, to check it has them all (issue 38).
func TestMachinedBootArgsSayItsVCPUs(t *testing.T) {
	cfg := Config{DefaultVCPUs: 8}
	if args := machinedBootArgs(cfg, LaunchSpec{}); !slices.Contains(args, "HOTBED_VCPUS=8") {
		t.Fatalf("default machine's boot args = %q, want HOTBED_VCPUS=8", args)
	}
	if args := machinedBootArgs(cfg, LaunchSpec{VCPUs: 3}); !slices.Contains(args, "HOTBED_VCPUS=3") {
		t.Fatalf("3-vCPU machine's boot args = %q, want HOTBED_VCPUS=3", args)
	}
}

func TestMachinedBootAttachesDisks(t *testing.T) {
	images, extDir, dir := t.TempDir(), t.TempDir(), t.TempDir()
	cfg := Config{KernelPath: filepath.Join(extDir, "vmlinux"), GuestdBin: filepath.Join(extDir, "hotbed-guestd")}
	for _, p := range []string{cfg.KernelPath, cfg.GuestdBin} {
		if err := os.WriteFile(p, []byte("fake"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fc := newFakeMachinedClient()
	vmm := NewMachined(fc, images, WithMachinedGOOS("linux"), WithMachinedMemoryCells(&fakeMemoryCells{}, t.TempDir()))
	t.Cleanup(func() { vmm.stopConsole("hotbed-vm-copy") })
	mach := Machine{ID: "copy", Unit: "hotbed-vm-copy", Dir: dir, ConsoleLog: filepath.Join(dir, "console.log")}
	spec := LaunchSpec{ID: "copy", CellHostPath: "1/42", VCPUs: 2, MemMiB: 2048, Disks: []Disk{
		{Tag: "from", CellHostPath: "1/43", ReadOnly: true},
		{Tag: "to", CellHostPath: "1/44"},
	}}
	if _, err := vmm.Boot(t.Context(), mach, spec, cfg); err != nil {
		t.Fatal(err)
	}
	cell := func(id string) *machinedv1.Cell {
		tenant, cell, ok := cladefs.ParseCellID(id)
		if !ok {
			t.Fatalf("%q is no cell ID", id)
		}
		return &machinedv1.Cell{Tenant: tenant, Cell: cell}
	}
	want := &machinedv1.MachineSpec{ExtraDisks: []*machinedv1.ExtraDisk{
		{Cell: cell("1/43"), Tag: "from", ReadOnly: true},
		{Cell: cell("1/44"), Tag: "to"},
	}}
	if got := (&machinedv1.MachineSpec{ExtraDisks: fc.createReqs[0].GetSpec().GetExtraDisks()}); !proto.Equal(got, want) {
		t.Errorf("the machine's disks = %v, want %v", got, want)
	}

	spec.Disks[1].CellHostPath = "nonsense"
	if _, err := vmm.Boot(t.Context(), mach, spec, cfg); err == nil || !strings.Contains(err.Error(), "disk to") {
		t.Errorf("boot with a disk of no cell: %v", err)
	}
}

func TestMachinedBootLinuxVsDarwinSpec(t *testing.T) {
	ctx := t.Context()
	images := t.TempDir()
	extDir := t.TempDir()
	kernelPath := filepath.Join(extDir, "vmlinux")
	guestdPath := filepath.Join(extDir, "hotbed-guestd")
	if err := os.WriteFile(kernelPath, []byte("fake-kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guestdPath, []byte("fake-guestd"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("opted-in native Linux amd64 boots request bounded KVM", func(t *testing.T) {
		if runtime.GOARCH != "amd64" {
			t.Skip("amd64 only")
		}
		fc := newFakeMachinedClient()
		vmm := NewMachined(fc, images, WithMachinedGOOS("linux"), WithMachinedMemoryCells(&fakeMemoryCells{}, t.TempDir()))
		dir := t.TempDir()
		t.Cleanup(func() { vmm.stopConsole("hotbed-vm-ws-kvm") })
		_, err := vmm.Boot(ctx, Machine{ID: "ws-kvm", Unit: "hotbed-vm-ws-kvm", Dir: dir, ConsoleLog: filepath.Join(dir, "console.log")}, LaunchSpec{ID: "ws-kvm", CellHostPath: "1/42", VCPUs: 2, MemMiB: 2048}, Config{KernelPath: kernelPath, GuestdBin: guestdPath, NestedKVM: true})
		if err != nil {
			t.Fatal(err)
		}
		if !fc.createReqs[0].GetSpec().GetNestedVirtualization() {
			t.Fatal("native Linux VM lost requested KVM")
		}
	})
	t.Run("DisableNestedKVM omits nested virtualization on NestedKVM hosts (#20683)", func(t *testing.T) {
		fc := newFakeMachinedClient()
		vmm := NewMachined(fc, images, WithMachinedGOOS("linux"), WithMachinedMemoryCells(&fakeMemoryCells{}, t.TempDir()))
		dir := t.TempDir()
		t.Cleanup(func() { vmm.stopConsole("hotbed-vm-copy-ws") })
		_, err := vmm.Boot(ctx, Machine{ID: "copy-ws", Unit: "hotbed-vm-copy-ws", Dir: dir, ConsoleLog: filepath.Join(dir, "console.log")},
			LaunchSpec{
				ID:               "copy-ws",
				CellHostPath:     "0/1",
				VCPUs:            2,
				MemMiB:           2048,
				DisableNet:       true,
				DisableNestedKVM: true,
				Disks: []Disk{
					{Tag: "from", CellHostPath: "0/2"},
					{Tag: "to", CellHostPath: "0/3"},
				},
			},
			Config{KernelPath: kernelPath, GuestdBin: guestdPath, NestedKVM: true})
		if err != nil {
			t.Fatal(err)
		}
		if fc.createReqs[0].GetSpec().GetNestedVirtualization() {
			t.Fatal("helper VM with DisableNestedKVM requested NestedVirtualization")
		}
	})
	t.Run("a VM for nested guests boots without exits at PAUSE, or not at all", func(t *testing.T) {
		boot := func(fc *fakeMachinedClient, id string, disable bool) error {
			vmm := NewMachined(fc, images, WithMachinedGOOS("linux"), WithMachinedMemoryCells(&fakeMemoryCells{}, t.TempDir()))
			dir := t.TempDir()
			t.Cleanup(func() { vmm.stopConsole("hotbed-vm-" + id) })
			_, err := vmm.Boot(ctx, Machine{ID: id, Unit: "hotbed-vm-" + id, Dir: dir, ConsoleLog: filepath.Join(dir, "console.log")},
				LaunchSpec{ID: id, CellHostPath: "1/42", VCPUs: 2, MemMiB: 2048, DisablePauseExits: disable},
				Config{KernelPath: kernelPath, GuestdBin: guestdPath, NestedKVM: true})
			return err
		}
		for _, disable := range []bool{false, true} {
			fc := newFakeMachinedClient()
			if err := boot(fc, "ws-pause", disable); err != nil {
				t.Fatal(err)
			}
			if got := fc.createReqs[0].GetSpec().GetDisablePauseExits(); got != disable {
				t.Errorf("DisablePauseExits = %v, want %v", got, disable)
			}
		}
		old := newFakeMachinedClient()
		old.predatesPauseExits = true
		if err := boot(old, "ws-old", false); err != nil {
			t.Errorf("a VM that asks nothing new of an older machined: %v", err)
		}
		if err := boot(old, "ws-old-kvm", true); !errors.Is(err, ErrPauseExitsNotSupported) {
			t.Errorf("an older machined: %v, want ErrPauseExitsNotSupported", err)
		}
		if len(old.startReqs) != 1 {
			t.Errorf("%d machines started, want only the one that asked nothing", len(old.startReqs))
		}
		if _, left := old.machines["hotbed-vm-ws-old-kvm"]; left {
			t.Error("the refused machine was left behind")
		}
	})
	t.Run("linux disables nested virt, leaves DAX window 0, clamps vCPUs, stages external kernel", func(t *testing.T) {
		fc := newFakeMachinedClient()
		sockDir := t.TempDir()
		mem := &fakeMemoryCells{}
		vmm := NewMachined(fc, images, WithMachinedGOOS("linux"), WithMachinedMemoryCells(mem, sockDir))
		vmDir := t.TempDir()
		t.Cleanup(func() { vmm.stopConsole("hotbed-vm-ws-lin") })
		booted, err := vmm.Boot(ctx, Machine{
			ID:         "ws-lin",
			Unit:       "hotbed-vm-ws-lin",
			Dir:        vmDir,
			ConsoleLog: filepath.Join(vmDir, "console.log"),
		}, LaunchSpec{
			ID:           "ws-lin",
			CellHostPath: "1/42",
			VCPUs:        80,
			MemMiB:       512 * 1024,
		}, Config{
			KernelPath:     kernelPath,
			GuestdBin:      guestdPath,
			DAXWindowBytes: 16 << 30, // legacy cluster setting must NOT override 0 on Linux
			CPUTemplate:    "x86-64-v3", NestedKVM: true,
		})
		if err != nil {
			t.Fatalf("Boot: %v", err)
		}
		if len(fc.createReqs) != 1 {
			t.Fatalf("createReqs = %d, want 1", len(fc.createReqs))
		}
		spec := fc.createReqs[0].GetSpec()
		if spec.GetNestedVirtualization() {
			t.Error("Linux MachineSpec.NestedVirtualization = true, want false")
		}
		if spec.GetCpuTemplate() != "x86-64-v3" || booted.CPUTemplate != "x86-64-v3" {
			t.Errorf("Linux CpuTemplate = (spec=%q, booted=%q), want x86-64-v3", spec.GetCpuTemplate(), booted.CPUTemplate)
		}
		if spec.GetRootDaxWindowBytes() != 0 {
			t.Errorf("Linux MachineSpec.RootDaxWindowBytes = %d, want 0 (auto-size)", spec.GetRootDaxWindowBytes())
		}
		if !spec.GetBalloon() {
			t.Error("Linux MachineSpec.Balloon = false, want true")
		}
		if spec.GetVcpus() != MaxFirecrackerVCPUs {
			t.Errorf("Linux vcpus = %d, want clamped %d", spec.GetVcpus(), MaxFirecrackerVCPUs)
		}
		if spec.GetMemoryBytes() != uint64(MaxFirecrackerMemMiB)<<20 {
			t.Errorf("Linux memory = %d, want clamped %d", spec.GetMemoryBytes(), uint64(MaxFirecrackerMemMiB)<<20)
		}
		if !strings.HasPrefix(spec.GetBoot().GetKernel(), "hotbed/kernel-") {
			t.Errorf("staged kernel rel path = %q, want hotbed/kernel-*", spec.GetBoot().GetKernel())
		}
		cmd := spec.GetBoot().GetCommandLine()
		if !strings.Contains(cmd, "HOTBED_ROOT=ext4:/dev/vext0:dax=always") {
			t.Errorf("Linux cmdline = %q, want HOTBED_ROOT=ext4:/dev/vext0:dax=always", cmd)
		}
		if !strings.Contains(cmd, "HOTBED_VCPUS=64") {
			t.Errorf("Linux cmdline = %q, want HOTBED_VCPUS=64", cmd)
		}
		if spec.GetMemoryBackendSocket() == "" || booted.MemoryCell != "1/77" {
			t.Errorf("memory backend = (%q, %q), want non-empty socket and cell 1/77", spec.GetMemoryBackendSocket(), booted.MemoryCell)
		}
		if spec.GetNetwork() == nil || len(spec.GetNetwork().GetEgress()) != 1 || spec.GetNetwork().GetEgress()[0].GetHost() != "*" {
			t.Errorf("network = %+v, want allow *", spec.GetNetwork())
		}
		if !slices.Equal(spec.GetVsockListenPorts(), guestd.HostBridgePorts()) {
			t.Errorf("VsockListenPorts = %v, want %v", spec.GetVsockListenPorts(), guestd.HostBridgePorts())
		}

		// Free cleans up the caller-managed memory cell.
		vmm.Free(ctx, Machine{ID: "ws-lin", Unit: "hotbed-vm-ws-lin"}, booted)
		if !slices.Equal(mem.deleted, []string{"1/77"}) {
			t.Errorf("deleted memory cells = %v, want [1/77]", mem.deleted)
		}
	})

	t.Run("darwin enables nested virt and mounts xfs without dax when DisableDAX is set", func(t *testing.T) {
		fc := newFakeMachinedClient()
		inImagesKernel := filepath.Join(images, "Image")
		if err := os.WriteFile(inImagesKernel, []byte("arm64-image"), 0o644); err != nil {
			t.Fatal(err)
		}
		vmm := NewMachined(fc, images, WithMachinedGOOS("darwin"))
		vmDir := t.TempDir()
		t.Cleanup(func() { vmm.stopConsole("hotbed-vm-ws-mac") })
		_, err := vmm.Boot(ctx, Machine{
			ID:         "ws-mac",
			Unit:       "hotbed-vm-ws-mac",
			Dir:        vmDir,
			ConsoleLog: filepath.Join(vmDir, "console.log"),
		}, LaunchSpec{
			ID:           "ws-mac",
			CellHostPath: "0/9",
			VCPUs:        80,
			MemMiB:       2048,
		}, Config{
			KernelPath:  inImagesKernel,
			GuestdBin:   guestdPath,
			DisableDAX:  true,
			CPUTemplate: "armv8.0", // macOS HVF rejects cpu_template; Boot must omit it
		})
		if err != nil {
			t.Fatalf("Boot: %v", err)
		}
		spec := fc.createReqs[0].GetSpec()
		if !spec.GetNestedVirtualization() {
			t.Error("darwin MachineSpec.NestedVirtualization = false, want true")
		}
		if spec.GetCpuTemplate() != "" {
			t.Errorf("darwin MachineSpec.CpuTemplate = %q, want empty", spec.GetCpuTemplate())
		}
		if spec.GetVcpus() != 80 {
			t.Errorf("darwin vcpus = %d, want 80 (unclamped)", spec.GetVcpus())
		}
		if spec.GetBoot().GetKernel() != "Image" {
			t.Errorf("darwin kernel = %q, want Image", spec.GetBoot().GetKernel())
		}
		cmd := spec.GetBoot().GetCommandLine()
		if !strings.Contains(cmd, "HOTBED_ROOT=ext4:/dev/vext0") || strings.Contains(cmd, "HOTBED_ROOT=ext4:/dev/vext0:dax=always") {
			t.Errorf("darwin cmdline = %q, want HOTBED_ROOT=ext4:/dev/vext0 (without dax=always)", cmd)
		}
	})
}

func TestMachinedKillForceKillsWedgedHelperPID(t *testing.T) {
	ctx := context.Background()
	fc := newFakeMachinedClient()
	var killed []int
	vmm := NewMachined(fc, t.TempDir())
	vmm.helperState = func(int) (string, bool) { return "running", false }
	vmm.killPID = func(pid int) error {
		killed = append(killed, pid)
		return nil
	}

	// 1. Live STOPPING machine with helper PID: Kill sends SIGKILL to its PID.
	fc.machines["hotbed-vm-stuck"] = &machinedv1.Machine{
		Name:   "hotbed-vm-stuck",
		Pid:    78645,
		Status: &machinedv1.MachineStatus{State: machinedv1.MachineState_MACHINE_STATE_STOPPING},
	}
	if err := vmm.Kill(ctx, "hotbed-vm-stuck"); err != nil {
		t.Fatalf("Kill(stuck): %v", err)
	}
	if !slices.Equal(killed, []int{78645}) {
		t.Fatalf("killed PIDs = %v, want [78645]", killed)
	}

	// machined can still report STOPPING after the kernel starts exit.
	for _, state := range []string{"exiting", "zombie", "absent"} {
		vmm.helperState = func(pid int) (string, bool) {
			if pid != 78645 {
				t.Fatalf("inspected PID %d", pid)
			}
			return state, true
		}
		if err := vmm.Kill(ctx, "hotbed-vm-stuck"); err != nil {
			t.Fatalf("Kill(%s): %v", state, err)
		}
		if len(killed) != 1 {
			t.Fatalf("signalled %s helper: %v", state, killed)
		}
		st, err := vmm.Status(ctx, "hotbed-vm-stuck")
		if err != nil || !st.Alive() {
			t.Fatalf("must still wait for machined: %v, %v", st, err)
		}
	}
	vmm.helperState = func(int) (string, bool) { return "running", false }

	// 2. Stopped or missing machine is a clean no-op without signalling any PID.
	fc.machines["hotbed-vm-dead"] = &machinedv1.Machine{
		Name:   "hotbed-vm-dead",
		Pid:    99999,
		Status: &machinedv1.MachineStatus{State: machinedv1.MachineState_MACHINE_STATE_STOPPED},
	}
	if err := vmm.Kill(ctx, "hotbed-vm-dead"); err != nil {
		t.Fatalf("Kill(dead): %v", err)
	}
	if err := vmm.Kill(ctx, "hotbed-vm-missing"); err != nil {
		t.Fatalf("Kill(missing): %v", err)
	}
	if len(killed) != 1 {
		t.Fatalf("unexpected kills for dead/missing machines: %v", killed)
	}

	// 3. Running machine without a reported PID returns ErrNoKill.
	fc.machines["hotbed-vm-nopid"] = &machinedv1.Machine{
		Name:   "hotbed-vm-nopid",
		Pid:    0,
		Status: &machinedv1.MachineStatus{State: machinedv1.MachineState_MACHINE_STATE_RUNNING},
	}
	if err := vmm.Kill(ctx, "hotbed-vm-nopid"); err != ErrNoKill {
		t.Fatalf("Kill(nopid) = %v, want ErrNoKill", err)
	}
}

func TestNativeAMD64TemplateDoesNotPromiseKVM(t *testing.T) {
	if got := DefaultPortableCPUTemplate("amd64"); got != "" {
		t.Fatalf("default amd64 template = %q, want native", got)
	}
	if (Config{}).requiresNestedVirtualization("linux", "amd64") {
		t.Fatal("Linux machined masks nested virtualization even for native CPUs")
	}
}

// Regression test: when a prior VM just stopped and cladefsd is still releasing
// the root cell session, Firecracker's InstanceStart returns HTTP 400 with
// EBUSY (errno 16). Machined.Start must recreate and retry instead of failing
// the run immediately.
func TestMachinedStartRetriesTransientCellBusy(t *testing.T) {
	t.Parallel()
	extDir := t.TempDir()
	kernelPath := filepath.Join(extDir, "vmlinux")
	guestdPath := filepath.Join(extDir, "hotbed-guestd")
	if err := os.WriteFile(kernelPath, []byte("fake-kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guestdPath, []byte("fake-guestd"), 0o755); err != nil {
		t.Fatal(err)
	}
	imagesDir := t.TempDir()
	sockDir := t.TempDir()
	vmDir := t.TempDir()

	synctest.Test(t, func(t *testing.T) {
		fc := newFakeMachinedClient()
		fc.startErrFn = func(attempt int) error {
			if attempt <= 2 {
				return status.Error(codes.InvalidArgument,
					"Firecracker PUT /actions returned HTTP 400: Start microvm error: Cannot create extent-store device: Cannot open the cell 0/c4cp8001nm: opening cell 0/c4cp8001nm: EBUSY (errno 16)")
			}
			return nil
		}
		mem := &fakeMemoryCells{}
		vmm := NewMachined(fc, imagesDir, WithMachinedGOOS("linux"), WithMachinedMemoryCells(mem, sockDir))
		m := Machine{
			ID:         "sbg67lsw",
			Unit:       "hotbed-vm-sbg67lsw",
			Dir:        vmDir,
			ConsoleLog: filepath.Join(vmDir, "console.log"),
		}
		defer vmm.stopConsole(m.Unit)
		spec := LaunchSpec{ID: m.ID, CellHostPath: "1/42", VCPUs: 4, MemMiB: 2048}
		cfg := Config{KernelPath: kernelPath, GuestdBin: guestdPath}

		start := time.Now()
		booted, err := vmm.Boot(t.Context(), m, spec, cfg)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Boot with transient EBUSY: %v", err)
		}
		if booted.VsockUDS == "" {
			t.Fatalf("Boot returned empty VsockUDS: %+v", booted)
		}
		if len(fc.startReqs) != 3 || len(fc.createReqs) != 3 {
			t.Fatalf("createReqs=%d startReqs=%d, want 3 each (2 EBUSY retries + 1 success)", len(fc.createReqs), len(fc.startReqs))
		}
		if want := 300 * time.Millisecond; elapsed != want {
			t.Fatalf("elapsed virtual backoff = %v, want %v (100ms + 200ms)", elapsed, want)
		}
		if len(mem.deleted) != 0 {
			t.Fatalf("mem.deleted = %v, want empty (memory cell kept across transient EBUSY retries)", mem.deleted)
		}
	})
}

func TestMachinedStartDoesNotRetryNonBusyError(t *testing.T) {
	t.Parallel()
	extDir := t.TempDir()
	kernelPath := filepath.Join(extDir, "vmlinux")
	guestdPath := filepath.Join(extDir, "hotbed-guestd")
	if err := os.WriteFile(kernelPath, []byte("fake-kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guestdPath, []byte("fake-guestd"), 0o755); err != nil {
		t.Fatal(err)
	}
	imagesDir := t.TempDir()
	sockDir := t.TempDir()
	vmDir := t.TempDir()

	synctest.Test(t, func(t *testing.T) {
		fc := newFakeMachinedClient()
		fc.startErr = status.Error(codes.InvalidArgument, "Firecracker PUT /actions returned HTTP 400: invalid machine config")
		mem := &fakeMemoryCells{}
		vmm := NewMachined(fc, imagesDir, WithMachinedGOOS("linux"), WithMachinedMemoryCells(mem, sockDir))
		m := Machine{
			ID:         "badcfg",
			Unit:       "hotbed-vm-badcfg",
			Dir:        vmDir,
			ConsoleLog: filepath.Join(vmDir, "console.log"),
		}
		defer vmm.stopConsole(m.Unit)
		spec := LaunchSpec{ID: m.ID, CellHostPath: "1/42", VCPUs: 4, MemMiB: 2048}
		cfg := Config{KernelPath: kernelPath, GuestdBin: guestdPath}

		start := time.Now()
		if _, err := vmm.Boot(t.Context(), m, spec, cfg); err == nil {
			t.Fatal("Boot succeeded on invalid config, want error")
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("elapsed virtual time = %v, want 0 (no retry backoff on non-EBUSY error)", elapsed)
		}
		if len(fc.startReqs) != 1 {
			t.Fatalf("startReqs = %d, want 1 (no retry on non-EBUSY error)", len(fc.startReqs))
		}
		if len(mem.deleted) != 1 {
			t.Fatalf("mem.deleted = %v, want 1 (memory cell cleaned up on fatal start error)", mem.deleted)
		}
	})
}

func TestMachinedStartExhaustedBusyReturnsErrCellBusy(t *testing.T) {
	t.Parallel()
	extDir := t.TempDir()
	kernelPath := filepath.Join(extDir, "vmlinux")
	guestdPath := filepath.Join(extDir, "hotbed-guestd")
	if err := os.WriteFile(kernelPath, []byte("fake-kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guestdPath, []byte("fake-guestd"), 0o755); err != nil {
		t.Fatal(err)
	}
	imagesDir := t.TempDir()
	sockDir := t.TempDir()
	vmDir := t.TempDir()

	synctest.Test(t, func(t *testing.T) {
		fc := newFakeMachinedClient()
		fc.startErr = status.Error(codes.FailedPrecondition, "inspecting root cell 0/dg5ya001z3: Errno(EBUSY)")
		mem := &fakeMemoryCells{}
		vmm := NewMachined(fc, imagesDir, WithMachinedGOOS("linux"), WithMachinedMemoryCells(mem, sockDir))
		m := Machine{
			ID:         "wedged",
			Unit:       "hotbed-vm-wedged",
			Dir:        vmDir,
			ConsoleLog: filepath.Join(vmDir, "console.log"),
		}
		defer vmm.stopConsole(m.Unit)
		spec := LaunchSpec{ID: m.ID, CellHostPath: "0/dg5ya001z3", VCPUs: 4, MemMiB: 2048}
		cfg := Config{KernelPath: kernelPath, GuestdBin: guestdPath}

		start := time.Now()
		_, err := vmm.Boot(t.Context(), m, spec, cfg)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrCellBusy) {
			t.Fatalf("Boot error = %v, want errors.Is(_, ErrCellBusy)", err)
		}
		// Under fake time, 100ms + 200ms + 400ms + 800ms + 14*1s = 15.5s crosses
		// the 15s startCellBusyTimeout after 18 sleeps (19 start attempts total).
		if len(fc.startReqs) != 19 {
			t.Fatalf("startReqs = %d, want 19 (retried with exponential backoff until 15s deadline)", len(fc.startReqs))
		}
		if want := 15500 * time.Millisecond; elapsed != want {
			t.Fatalf("elapsed virtual time = %v, want %v", elapsed, want)
		}
		if len(mem.deleted) != 1 {
			t.Fatalf("mem.deleted = %v, want 1 (memory cell cleaned up after exhausted EBUSY)", mem.deleted)
		}
	})
}

func TestGuestKVMReloadWaitsForLegacyBoots(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("Linux amd64 only")
	}
	m := &Manager{instances: map[string]*Instance{}, nonNestedStarts: 1}
	m.UpdateConfig(Config{NestedKVM: true})
	if m.GuestKVM() {
		t.Fatal("advertised during legacy boot")
	}
	m.nonNestedStarts = 0
	m.instances["old"] = &Instance{}
	if m.GuestKVM() {
		t.Fatal("advertised with reusable legacy guest")
	}
	delete(m.instances, "old")
	m.instances["new"] = &Instance{NestedKVM: true}
	m.instances["copy-ws"] = &Instance{NestedKVM: false, DisableNestedKVM: true}
	if !m.GuestKVM() {
		t.Fatal("missing after legacy guest shutdown (helper VM with DisableNestedKVM must not suppress GuestKVM)")
	}
	m.UpdateConfig(Config{})
	if m.GuestKVM() {
		t.Fatal("advertised after disabling nesting")
	}
}

func TestMachinedBootServesFreshMemorySocketAfterStopAndOnRetries(t *testing.T) {
	t.Parallel()
	extDir := t.TempDir()
	kernelPath := filepath.Join(extDir, "vmlinux")
	guestdPath := filepath.Join(extDir, "hotbed-guestd")
	if err := os.WriteFile(kernelPath, []byte("fake-kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guestdPath, []byte("fake-guestd"), 0o755); err != nil {
		t.Fatal(err)
	}
	imagesDir := t.TempDir()
	sockDir := t.TempDir()
	vmDir := t.TempDir()

	synctest.Test(t, func(t *testing.T) {
		fc := newFakeMachinedClient()
		var servedDeadlines []time.Duration
		var sawDeleteBeforeFirstServe bool
		mem := &fakeMemoryCells{}
		mem.onServe = func(_, _ string, deadline time.Duration) error {
			servedDeadlines = append(servedDeadlines, deadline)
			if len(servedDeadlines) == 1 {
				fc.mu.Lock()
				sawDeleteBeforeFirstServe = len(fc.deleteReqs) > 0
				fc.mu.Unlock()
			}
			return nil
		}
		fc.startErrFn = func(attempt int) error {
			switch attempt {
			case 1:
				return status.Error(codes.FailedPrecondition, "inspecting root cell 0/1: Errno(EBUSY)")
			case 2:
				return status.Error(codes.NotFound, "memory_backend_socket /run/machined/mem-ws-1234.sock not found")
			default:
				return nil
			}
		}

		vmm := NewMachined(fc, imagesDir, WithMachinedGOOS("linux"), WithMachinedMemoryCells(mem, sockDir))
		m := Machine{
			ID:         "prmwromc",
			Unit:       "hotbed-vm-prmwromc",
			Dir:        vmDir,
			ConsoleLog: filepath.Join(vmDir, "console.log"),
		}
		defer vmm.stopConsole(m.Unit)
		start := time.Now()
		booted, err := vmm.Boot(t.Context(), m, LaunchSpec{
			ID:           m.ID,
			CellHostPath: "0/9",
			VCPUs:        4,
			MemMiB:       2048,
		}, Config{KernelPath: kernelPath, GuestdBin: guestdPath})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Boot: %v", err)
		}
		if want := 300 * time.Millisecond; elapsed != want {
			t.Fatalf("elapsed virtual backoff = %v, want %v (100ms + 200ms)", elapsed, want)
		}
		if !sawDeleteBeforeFirstServe {
			t.Fatal("Boot called ServeMemoryCell before deleting old machine")
		}
		if len(servedDeadlines) != 3 {
			t.Fatalf("ServeMemoryCell calls = %d, want 3 (fresh one-shot socket per attempt)", len(servedDeadlines))
		}
		for i, d := range servedDeadlines {
			if d < 5*time.Minute {
				t.Errorf("attempt %d connect deadline = %v, want >= 5m", i+1, d)
			}
		}
		s1 := fc.createReqs[0].GetSpec().GetMemoryBackendSocket()
		s2 := fc.createReqs[1].GetSpec().GetMemoryBackendSocket()
		s3 := fc.createReqs[2].GetSpec().GetMemoryBackendSocket()
		if s1 == "" || s2 == "" || s3 == "" || s1 == s2 || s2 == s3 || s1 == s3 {
			t.Fatalf("expected distinct fresh memory sockets across retries, got %q, %q, %q", s1, s2, s3)
		}
		if booted.MemoryBackendSock != s3 {
			t.Fatalf("booted.MemoryBackendSock = %q, want final attempt socket %q", booted.MemoryBackendSock, s3)
		}
	})
}

type deleteHookMemStore struct {
	fakeMemoryCells
	deleteFn func(context.Context, string) error
}

func (s *deleteHookMemStore) DeleteMemoryCell(ctx context.Context, cellID string) error {
	return s.deleteFn(ctx, cellID)
}

func TestMachinedSweepRetriesFailedMemoryCellDelete(t *testing.T) {
	var attempts int
	var deleted []string
	mem := &deleteHookMemStore{
		deleteFn: func(_ context.Context, cellID string) error {
			attempts++
			deleted = append(deleted, cellID)
			switch attempts {
			case 1:
				return context.DeadlineExceeded
			case 2:
				return storage.ErrBusy
			default:
				return nil
			}
		},
	}

	vmm := NewMachined(&fakeMachinedClient{}, t.TempDir(), WithMachinedGOOS("linux"), WithMachinedMemoryCells(mem, t.TempDir()))
	vmm.Free(t.Context(), Machine{ID: "7fdkhnxj", Unit: "hotbed-vm-7fdkhnxj"}, Booted{MemoryCell: "0/528752685615967"})
	if attempts != 1 {
		t.Fatalf("initial Free delete attempts = %d, want 1", attempts)
	}

	// Cancelled Sweep context must not drop the queued cell.
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	vmm.Sweep(cancelledCtx, nil)
	if attempts != 1 {
		t.Fatalf("cancelled Sweep attempts = %d, want 1", attempts)
	}

	// First live Sweep fails with ErrBusy and retains the cell in the queue.
	vmm.Sweep(t.Context(), nil)
	if attempts != 2 {
		t.Fatalf("after failed Sweep attempts = %d, want 2", attempts)
	}

	// Second live Sweep succeeds and clears the queue.
	vmm.Sweep(t.Context(), nil)
	if attempts != 3 {
		t.Fatalf("after succeeding Sweep attempts = %d, want 3", attempts)
	}

	// Subsequent Sweep is a no-op once deleted.
	vmm.Sweep(t.Context(), nil)
	if attempts != 3 {
		t.Fatalf("after drained Sweep attempts = %d, want 3", attempts)
	}
	for i, got := range deleted {
		if got != "0/528752685615967" {
			t.Fatalf("deleted[%d] = %q, want 0/528752685615967", i, got)
		}
	}
}

type blockingConsoleStream struct {
	grpc.ClientStream
	ctx      context.Context
	started  chan struct{}
	canceled chan struct{}
}

func (s *blockingConsoleStream) Recv() (*machinedv1.StreamConsoleResponse, error) {
	select {
	case <-s.started:
	default:
		close(s.started)
	}
	<-s.ctx.Done()
	select {
	case <-s.canceled:
	default:
		close(s.canceled)
	}
	return nil, status.Error(codes.Canceled, "context canceled")
}

type consoleHookMachinedClient struct {
	*fakeMachinedClient
	streamFn func(context.Context, *machinedv1.StreamConsoleRequest) (grpc.ServerStreamingClient[machinedv1.StreamConsoleResponse], error)
}

func (c *consoleHookMachinedClient) StreamConsole(ctx context.Context, req *machinedv1.StreamConsoleRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[machinedv1.StreamConsoleResponse], error) {
	return c.streamFn(ctx, req)
}

func TestMachinedCloseStopsConsolesCleanly(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	fc := &consoleHookMachinedClient{
		fakeMachinedClient: newFakeMachinedClient(),
		streamFn: func(ctx context.Context, _ *machinedv1.StreamConsoleRequest) (grpc.ServerStreamingClient[machinedv1.StreamConsoleResponse], error) {
			return &blockingConsoleStream{ctx: ctx, started: started, canceled: canceled}, nil
		},
	}
	vmm := NewMachined(fc, t.TempDir(), WithMachinedGOOS("linux"))
	vmDir := t.TempDir()
	vmm.Adopt(Machine{
		ID:         "surviving-vm",
		Unit:       "hotbed-vm-surviving-vm",
		Dir:        vmDir,
		ConsoleLog: filepath.Join(vmDir, "console.log"),
	}, Booted{})

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("console stream did not start")
	}

	if err := vmm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-canceled:
	default:
		t.Fatal("Close returned before console stream context was canceled")
	}
	vmm.mu.Lock()
	remaining := len(vmm.consoles)
	vmm.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining consoles after Close = %d, want 0", remaining)
	}
}

func TestMachinedSetVMOOMScoreAdj(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	oomPath := filepath.Join(root, "proc", "4321", "oom_score_adj")
	if err := os.MkdirAll(filepath.Dir(oomPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oomPath, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	linuxVMM := NewMachined(newFakeMachinedClient(), t.TempDir(), WithMachinedGOOS("linux"))
	linuxVMM.fsRoot = root
	linuxVMM.setVMOOMScoreAdj(4321)
	if got, err := os.ReadFile(oomPath); err != nil || string(got) != "1000" {
		t.Fatalf("oom_score_adj = (%q, %v), want 1000", string(got), err)
	}

	// Missing PID does not create a file.
	linuxVMM.setVMOOMScoreAdj(9999)
	if _, err := os.Stat(filepath.Join(root, "proc", "9999", "oom_score_adj")); !os.IsNotExist(err) {
		t.Fatalf("unexpected file created for missing pid: %v", err)
	}

	// Non-linux is a no-op.
	if err := os.WriteFile(oomPath, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	darwinVMM := NewMachined(newFakeMachinedClient(), t.TempDir(), WithMachinedGOOS("darwin"))
	darwinVMM.fsRoot = root
	darwinVMM.setVMOOMScoreAdj(4321)
	if got, err := os.ReadFile(oomPath); err != nil || string(got) != "0\n" {
		t.Fatalf("darwin setVMOOMScoreAdj modified oom_score_adj to %q", string(got))
	}
}
