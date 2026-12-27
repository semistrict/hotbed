package vm

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	machinedv1 "github.com/semistrict/cladefs/go/machined/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
)

// MachinedGateway is the guest's DNS server and gateway on a machined
// machine's network (machine_net / libmachine: its guest is 10.0.2.2/30,
// configured by the kernel command line machined writes). Its guests'
// /etc/resolv.conf names it: machined answers their DNS, and checks what
// they connect to against the names they resolved through it.
const MachinedGateway = "10.0.2.1"

// machinedRootBlockDev is the guest block device path for F_DISK XFS cells
// served by machined on both Linux and macOS (cladefs 89fd7dbe4+).
const machinedRootBlockDev = "/dev/vext0"

// MaxLinuxMachinedDiskBytes is the largest root cell capacity Linux Firecracker
// machined can boot with a root DAX window (cladefs checks::MAX_ROOT_DAX_WINDOW
// = 512 GiB on Linux, matching Firecracker's PAST_64BITS_MMIO_SIZE; board 15798).
const MaxLinuxMachinedDiskBytes uint64 = 512 << 30

// MaxDarwinMachinedDiskBytes is the largest root cell capacity macOS libmachine/HVF
// machined can boot with a root DAX window (cladefs checks::MAX_ROOT_DAX_WINDOW
// = 64 GiB on macOS).
const MaxDarwinMachinedDiskBytes uint64 = 64 << 30

// MaxMachinedDiskBytesForOS returns the largest root cell capacity machined can
// boot with a root DAX window on the given GOOS.
func MaxMachinedDiskBytesForOS(goos string) uint64 {
	if goos == "darwin" {
		return MaxDarwinMachinedDiskBytes
	}
	return MaxLinuxMachinedDiskBytes
}

// memoryBackendConnectDeadline is cladefsd's crash-leak safety net if the
// worker dies (SIGKILL) between ServeMemoryCell and Firecracker connecting to
// memSock. On any normal error or stop, Hotbed immediately wakes and removes
// the socket via wakeAndRemoveMemorySock. Keep it generous (5m) so slow
// StartMachine setup under host memory pressure (staging kernel/initrd,
// cell_capacity, serve_vm_cells) cannot expire the socket before Firecracker
// connects (#19079).
const memoryBackendConnectDeadline = 5 * time.Minute

// Transient cell-busy retry budgets after a prior VM stops while cladefsd
// finishes releasing the cell session.
const (
	startCellBusyTimeout        = 15 * time.Second
	startCellBusyInitialBackoff = 100 * time.Millisecond
	deleteMemCellTimeout        = 15 * time.Second
	deleteMemCellInitialBackoff = 50 * time.Millisecond
)

// ErrCellBusy is wrapped into StartMachine errors when the workspace's root
// cladefs cell stays EBUSY past startCellBusyTimeout (e.g. a wedged cell
// handle in cladefsd, cladefs #16683). Callers retire the workspace so the
// session's next run gets a fresh one instead of looping on the dead cell.
var ErrCellBusy = errors.New("cladefs root cell busy (EBUSY)")

// ErrPauseExitsNotSupported is a machined that does not know
// LaunchSpec.DisablePauseExits.
var ErrPauseExitsNotSupported = errors.New("this node's machined cannot turn a VM's exits at PAUSE off (--kvm): upgrade it (hotbed system upgrade)")

// isStartMachineCellBusy reports whether StartMachine failed because the
// workspace's cladefs cell is still transiently busy right after a prior VM
// stopped (e.g. Firecracker HTTP 400 "Cannot open the cell ...: EBUSY (errno 16)").
func isStartMachineCellBusy(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, storage.ErrBusy) || errors.Is(err, syscall.EBUSY) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "EBUSY") || strings.Contains(msg, "errno 16")
}

// isStartMachineMemorySocketGone reports whether StartMachine failed because
// the one-shot ServeMemory socket vanished before machined staged it into the
// jail (e.g. expired under heavy host pressure or consumed by a prior attempt).
func isStartMachineMemorySocketGone(err error) bool {
	return status.Code(err) == codes.NotFound && strings.Contains(err.Error(), "memory_backend_socket")
}

// MachinedOption configures optional Machined VMM behavior.
type MachinedOption func(*Machined)

// WithMachinedMemoryCells configures Machined to allocate and serve per-VM
// ephemeral memory cells via store (with sockets and migration state files
// placed in sockDir, e.g. filepath.Dir(machinedSock)) so VMs can be
// live-migrated through machined's snapshot/restore RPCs. When unset, machined
// auto-creates and cleans up its own ephemeral memory cells on Linux.
func WithMachinedMemoryCells(store MemoryCellStore, sockDir string) MachinedOption {
	return func(d *Machined) {
		d.memCells = store
		d.memSockDir = sockDir
	}
}

// WithMachinedGOOS overrides runtime.GOOS for platform-specific VM spec and
// boot-arg decisions (used by unit tests).
func WithMachinedGOOS(goos string) MachinedOption {
	return func(d *Machined) { d.targetGOOS = goos }
}

// Machined runs hotbed's VMs as machined's machines on both Linux
// (Firecracker) and macOS (libmachine/HVF): one per VM, booted from its
// workspace's cell of machined's embedded cladefs daemon (whose Cladefsd
// service, on the same socket, hotbed makes its cells with). Its machines
// outlive the worker (they are machined's), so a restarted worker takes them
// back via Reconnect.
type consoleTail struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (ct *consoleTail) stop() {
	if ct == nil {
		return
	}
	ct.cancel()
	<-ct.done
}

type Machined struct {
	client machinedv1.MachinedClient
	// images is machined's images directory (its --images): kernels and
	// initramfses are named to it relative to it. The initramfses
	// hotbed-guestd boots from are made in it.
	images string

	memCells   MemoryCellStore
	memSockDir string
	targetGOOS string

	// fsRoot is where PinVCPUs finds /sys and /proc ("" for /), and
	// setAffinity how it pins a thread to a CPU (nil for the kernel's):
	// tests' own.
	fsRoot      string
	setAffinity func(tid, cpu int) error
	killPID     func(pid int) error
	helperState func(int) (string, bool)

	mu                sync.Mutex
	consoles          map[string]*consoleTail // unit -> its console's copy
	benchLeaves       map[string]string       // unit -> bench cgroup leaf dir to remove in Free
	pendingMemDeletes map[string]string       // cellID -> vmID for ephemeral memory cells awaiting Sweep retry
}

// NewMachined runs VMs on the machined client talks to, whose images
// directory is images.
func NewMachined(client machinedv1.MachinedClient, images string, opts ...MachinedOption) *Machined {
	d := &Machined{
		client:            client,
		helperState:       unit.HelperProcessState,
		images:            images,
		consoles:          map[string]*consoleTail{},
		benchLeaves:       map[string]string{},
		pendingMemDeletes: map[string]string{},
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

func (d *Machined) goos() string {
	if d.targetGOOS != "" {
		return d.targetGOOS
	}
	return runtime.GOOS
}

// DialMachined connects to machined's API on its Unix socket: Machined, and
// the Cladefsd service of the cladefs daemon it embeds.
func DialMachined(socket string) (*grpc.ClientConn, error) {
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	conn, err := grpc.NewClient("passthrough:///machined",
		grpc.WithContextDialer(dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("a client of machined at %s: %w", socket, err)
	}
	return conn, nil
}

func (d *Machined) Boot(ctx context.Context, m Machine, spec LaunchSpec, cfg Config) (Booted, error) {
	tenant, cell, ok := cladefs.ParseCellID(spec.CellHostPath)
	if !ok {
		return Booted{}, fmt.Errorf("vm %s: %q is no cell ID (TENANT/CELL)", m.ID, spec.CellHostPath)
	}
	disks := make([]*machinedv1.ExtraDisk, 0, len(spec.Disks))
	for _, disk := range spec.Disks {
		t, c, ok := cladefs.ParseCellID(disk.CellHostPath)
		if !ok {
			return Booted{}, fmt.Errorf("vm %s: disk %s: %q is no cell ID (TENANT/CELL)", m.ID, disk.Tag, disk.CellHostPath)
		}
		disks = append(disks, &machinedv1.ExtraDisk{Cell: &machinedv1.Cell{Tenant: t, Cell: c}, Tag: disk.Tag, ReadOnly: disk.ReadOnly})
	}
	kernel, err := d.ensureImage(cfg.KernelPath)
	if err != nil {
		return Booted{}, fmt.Errorf("vm %s: kernel: %w", m.ID, err)
	}
	initramfsPath, err := EnsureInitramfs(filepath.Join(d.images, "hotbed"), cfg.GuestdBin)
	if err != nil {
		return Booted{}, fmt.Errorf("vm %s: %w", m.ID, err)
	}
	initramfs, err := d.image(initramfsPath)
	if err != nil {
		return Booted{}, fmt.Errorf("vm %s: initramfs: %w", m.ID, err)
	}

	goos := d.goos()
	vcpus, memMiB := cfg.size(spec)
	if goos == "linux" {
		vcpus = min(vcpus, MaxFirecrackerVCPUs)
		memMiB = min(memMiB, MaxFirecrackerMemMiB)
	}

	// A machine of this name machined still has stopped (a worker that died
	// before deleting it): its VM is gone, so delete it BEFORE creating or
	// serving the ephemeral memory cell so slow teardown never burns
	// memoryBackendConnectDeadline (#19079).
	if err := d.Stop(ctx, m.Unit); err != nil {
		return Booted{}, fmt.Errorf("vm %s: remove its old machine: %w", m.ID, err)
	}

	var memCell, memSock string
	freeMem := func() {
		wakeAndRemoveMemorySock(memSock)
		memSock = ""
		if memCell != "" {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteMemCellTimeout)
			d.deleteMemoryCell(cctx, m.ID, memCell)
			cancel()
		}
	}
	if d.memCells != nil && d.memSockDir != "" {
		memCell, err = d.memCells.CreateMemoryCell(ctx, uint64(memMiB)<<20)
		if err != nil {
			return Booted{}, fmt.Errorf("vm %s: create ephemeral memory cell: %w", m.ID, err)
		}
	}

	// On Linux, leave RootDaxWindowBytes = 0 so machined auto-sizes pmem to
	// the root cell's capacity aligned to 2 MiB (avoiding guest struct page
	// OOM on small VMs and avoiding rejecting legacy sparse DAX configs).
	var daxWindow uint64
	if goos != "linux" {
		daxWindow = cfg.DAXWindowBytes
	}

	machine := &machinedv1.MachineSpec{
		Vcpus:       uint32(vcpus),
		MemoryBytes: uint64(memMiB) << 20,
		Boot: &machinedv1.Boot{
			Kernel:      kernel,
			Initramfs:   initramfs,
			CommandLine: strings.Join(machinedBootArgsForOS(cfg, spec, goos, vcpus), " "),
		},
		Root:               &machinedv1.Cell{Tenant: tenant, Cell: cell},
		ExtraDisks:         disks,
		VsockListenPorts:   guestd.HostBridgePorts(),
		Labels:             map[string]string{"hotbed-vm": m.ID},
		RootDaxWindowBytes: daxWindow,
		Balloon:            true,
		// Linux needs a machined build supporting bounded nesting.
		NestedVirtualization: cfg.requiresNestedVirtualization(goos, runtime.GOARCH),
		DisablePauseExits:    spec.DisablePauseExits,
	}
	if goos == "linux" && cfg.CPUTemplate != "" {
		machine.CpuTemplate = cfg.CPUTemplate
	}
	if !cfg.DisableNetwork && !spec.DisableNet {
		// Anywhere on the internet; hotbed's guests reach the host's
		// services over vsock, not the network.
		machine.Network = machinedDefaultNetwork()
	}

	var started *machinedv1.StartMachineResponse
	deadline := time.Now().Add(startCellBusyTimeout)
	backoff := startCellBusyInitialBackoff
	sockGoneRetries := 0
	for attempt := 1; ; attempt++ {
		// Serve a fresh one-shot memory backend socket per attempt so an EBUSY
		// retry or slow StartMachine never reuses a consumed or expired socket
		// (#19079).
		if memCell != "" {
			memSock = memoryBackendSocketPath(d.memSockDir, m.ID)
			_ = os.Remove(memSock)
			if err := d.memCells.ServeMemoryCell(ctx, memCell, memSock, memoryBackendConnectDeadline); err != nil {
				wakeAndRemoveMemorySock(memSock)
				memSock = ""
				if isStartMachineCellBusy(err) && !time.Now().After(deadline) {
					slog.Warn("machined: memory cell busy on ServeMemoryCell; retrying", "vm", m.ID, "attempt", attempt, "backoff", backoff, "err", err)
					select {
					case <-ctx.Done():
						freeMem()
						return Booted{}, fmt.Errorf("vm %s: serve memory cell %s: %w", m.ID, memCell, ctx.Err())
					case <-time.After(backoff):
						backoff = min(backoff*2, time.Second)
						continue
					}
				}
				freeMem()
				return Booted{}, fmt.Errorf("vm %s: serve memory cell %s: %w", m.ID, memCell, err)
			}
		}
		attemptSpec := proto.CloneOf(machine)
		attemptSpec.MemoryBackendSocket = memSock
		created, err := d.client.CreateMachine(ctx, &machinedv1.CreateMachineRequest{Name: m.Unit, Spec: attemptSpec})
		if err != nil {
			freeMem()
			return Booted{}, fmt.Errorf("vm %s: create machine: %w", m.ID, err)
		}
		// A machined built before the field drops it, and its nested guests
		// would then lose steps now and then with nothing to show for it.
		if spec.DisablePauseExits && !created.GetMachine().GetSpec().GetDisablePauseExits() {
			if derr := d.Stop(context.WithoutCancel(ctx), m.Unit); derr != nil {
				slog.Error("delete a machine that is not to start", "vm", m.ID, "err", derr)
			}
			freeMem()
			return Booted{}, fmt.Errorf("vm %s: %w", m.ID, ErrPauseExitsNotSupported)
		}
		started, err = d.client.StartMachine(ctx, &machinedv1.StartMachineRequest{Name: m.Unit})
		if err == nil {
			break
		}
		if derr := d.Stop(context.WithoutCancel(ctx), m.Unit); derr != nil {
			slog.Error("delete a machine that failed to start", "vm", m.ID, "err", derr)
		}
		wakeAndRemoveMemorySock(memSock)
		memSock = ""
		busy := isStartMachineCellBusy(err)
		sockGone := memCell != "" && isStartMachineMemorySocketGone(err)
		if !busy && !sockGone {
			freeMem()
			return Booted{}, fmt.Errorf("vm %s: start machine: %w", m.ID, err)
		}
		if busy && time.Now().After(deadline) {
			freeMem()
			return Booted{}, fmt.Errorf("vm %s: start machine: %w: %w", m.ID, ErrCellBusy, err)
		}
		if sockGone {
			sockGoneRetries++
			if sockGoneRetries > 2 {
				freeMem()
				return Booted{}, fmt.Errorf("vm %s: start machine: %w", m.ID, err)
			}
			slog.Warn("machined: memory backend socket missing on StartMachine; re-serving and retrying", "vm", m.ID, "attempt", attempt, "backoff", backoff, "err", err)
		} else {
			slog.Warn("machined: root cell busy on StartMachine; retrying", "vm", m.ID, "attempt", attempt, "backoff", backoff, "err", err)
		}
		select {
		case <-ctx.Done():
			freeMem()
			return Booted{}, fmt.Errorf("vm %s: start machine: %w", m.ID, ctx.Err())
		case <-time.After(backoff):
			backoff = min(backoff*2, time.Second)
		}
	}
	d.copyConsole(m)
	return Booted{
		VsockUDS:          started.GetMachine().GetVsockSocket(),
		MemoryCell:        memCell,
		MemoryBackendSock: memSock,
		VCPUs:             vcpus,
		MemMiB:            memMiB,
		CPUTemplate:       cmp.Or(started.GetMachine().GetSpec().GetCpuTemplate(), machine.CpuTemplate),
	}, nil
}

func machinedDefaultNetwork() *machinedv1.Network {
	return &machinedv1.Network{Egress: []*machinedv1.EgressRule{{
		Action: machinedv1.EgressAction_EGRESS_ACTION_ALLOW, Host: "*",
	}}}
}

// machinedBootArgs is the kernel command line of a machine for spec on the
// current OS.
func machinedBootArgs(cfg Config, spec LaunchSpec) []string {
	vcpus, _ := cfg.size(spec)
	if runtime.GOOS == "linux" {
		vcpus = min(vcpus, MaxFirecrackerVCPUs)
	}
	return machinedBootArgsForOS(cfg, spec, runtime.GOOS, vcpus)
}

// machinedBootArgsForOS is the kernel command line of a machine for spec on
// goos, appended after machined's own prefix (on Linux: console=ttyS0 reboot=k
// panic=-1 8250.nr_uarts=1 i8042.noaux i8042.nokbd root=/dev/vext0
// rootfstype=xfs rootflags=dax=always rw rootwait [ip=10.0.2.2::10.0.2.1:...]).
// Because initramfs runs rdinit=/hotbed-guestd, HOTBED_ROOT tells PID 1 how
// to mount and switch_root onto the workspace cell.
func machinedBootArgsForOS(cfg Config, spec LaunchSpec, goos string, vcpus int) []string {
	rootSpec := "xfs:" + machinedRootBlockDev + ":dax=always"
	if cfg.DisableDAX {
		rootSpec = "xfs:" + machinedRootBlockDev
	}
	var args []string
	if goos == "linux" {
		args = []string{
			"panic=1",
			"psi=1",
			"tsc=reliable",
			"no_timer_check",
			"rdinit=/hotbed-guestd",
			"HOTBED_ROOT=" + rootSpec,
		}
	} else {
		args = []string{
			"reboot=k",
			"panic=1",
			"psi=1",
			"rdinit=/hotbed-guestd",
			"HOTBED_ROOT=" + rootSpec,
		}
	}
	args = append(args, guestdBootParams(cfg, spec, vcpus)...)
	if extra := strings.TrimSpace(spec.ExtraBootArgs); extra != "" {
		args = append(args, extra)
	}
	return args
}

// image is path's name in machined's images directory, which it must be in.
func (d *Machined) image(path string) (string, error) {
	rel, err := filepath.Rel(d.images, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%s is not in machined's images directory %s", path, d.images)
	}
	return rel, nil
}

// ensureImage returns path's relative name under d.images, staging an external
// kernel (such as a worker-cached artifact or /var/lib/cladefs/vmlinux on
// Linux) into <images>/hotbed/kernel-<sha16> when path lies outside d.images.
// Never uses symlinks because machined rejects symlinks escaping --images.
func (d *Machined) ensureImage(path string) (string, error) {
	if rel, err := d.image(path); err == nil {
		return rel, nil
	}
	shaHex, _, err := hashFileSHA256(path)
	if err != nil {
		return "", fmt.Errorf("stage %s into machined's images directory %s: %w", path, d.images, err)
	}
	stageDir := filepath.Join(d.images, "hotbed")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", stageDir, err)
	}
	dst := filepath.Join(stageDir, "kernel-"+shaHex[:16])
	if info, err := os.Stat(dst); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		return d.image(dst)
	}
	if err := copyFileAtomicMode(path, dst, 0o644); err != nil {
		return "", fmt.Errorf("stage %s into %s: %w", path, dst, err)
	}
	return d.image(dst)
}

func copyFileAtomicMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}

// copyConsole appends m's console's output to its console log while its
// machine lasts: from where the log ends, so a worker that takes the machine
// back goes on where the last one left off.
func (d *Machined) copyConsole(m Machine) {
	ctx, cancel := context.WithCancel(context.Background())
	tail := &consoleTail{cancel: cancel, done: make(chan struct{})}
	d.mu.Lock()
	old := d.consoles[m.Unit]
	d.consoles[m.Unit] = tail
	d.mu.Unlock()
	if old != nil {
		old.stop()
	}
	go func() {
		defer close(tail.done)
		defer cancel()
		log, err := os.OpenFile(m.ConsoleLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			slog.Error("open a machine's console log", "vm", m.ID, "err", err)
			return
		}
		defer log.Close()
		var offset uint64
		if info, err := log.Stat(); err == nil {
			offset = uint64(info.Size())
		}
		stream, err := d.client.StreamConsole(ctx, &machinedv1.StreamConsoleRequest{Name: m.Unit, Offset: offset, Follow: true})
		if err != nil {
			slog.Error("stream a machine's console", "vm", m.ID, "err", err)
			return
		}
		for {
			chunk, err := stream.Recv()
			if err != nil {
				if !errors.Is(err, io.EOF) && ctx.Err() == nil && status.Code(err) != codes.NotFound {
					slog.Warn("a machine's console stream ended", "vm", m.ID, "err", err)
				}
				return
			}
			if _, err := log.Write(chunk.GetData()); err != nil {
				slog.Error("write a machine's console log", "vm", m.ID, "err", err)
				return
			}
		}
	}()
}

func (d *Machined) stopConsole(unit string) {
	d.mu.Lock()
	tail := d.consoles[unit]
	delete(d.consoles, unit)
	d.mu.Unlock()
	tail.stop()
}

// Close cancels and waits for all active console-stream goroutines so closing
// the underlying machined gRPC connection during worker shutdown/upgrade never
// triggers spurious "console stream ended" warnings for surviving VMs.
func (d *Machined) Close() error {
	d.mu.Lock()
	tails := make([]*consoleTail, 0, len(d.consoles))
	for unit, tail := range d.consoles {
		tails = append(tails, tail)
		delete(d.consoles, unit)
	}
	d.mu.Unlock()
	for _, tail := range tails {
		tail.stop()
	}
	return nil
}

// Stop deletes unit's machine, stopping it first if it runs: its cell is
// closed once it returns.
func (d *Machined) Stop(ctx context.Context, unit string) error {
	d.stopConsole(unit)
	_, err := d.client.DeleteMachine(ctx, &machinedv1.DeleteMachineRequest{Name: unit, Force: true})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

// Kill force-kills unit's machined helper process (SIGKILL) when Stop's
// DeleteMachine(Force: true) did not terminate it (for example on macOS where
// machined's HVF stop path only sends a cooperative wire stop and hangs
// forever on a wedged machined-vm helper; cladefs board #15879). Once the
// helper exits, machined reaps it and unblocks DeleteMachine.
func (d *Machined) Kill(ctx context.Context, unit string) error {
	d.stopConsole(unit)
	got, err := d.client.GetMachine(ctx, &machinedv1.GetMachineRequest{Name: unit})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if !machineStatus(got.GetMachine().GetStatus()).Alive() {
		return nil
	}
	pid := got.GetMachine().GetPid()
	if pid == 0 {
		return ErrNoKill
	}
	// GetMachine can still say STOPPING while Darwin is already in
	// P_WEXIT (#16823). Skip the signal but let forceStopUnit keep
	// verifying with machined before freeing the guest's resources.
	state, done := d.helperState(int(pid))
	if done {
		slog.Warn("machined: waiting for helper reap", "unit", unit, "pid", pid, "process", state)
		return nil
	}
	kill := d.killPID
	if kill == nil {
		kill = func(p int) error {
			if err := syscall.Kill(p, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
			return nil
		}
	}
	slog.Warn("machined: force-killing wedged VM helper process", "unit", unit, "pid", pid, "process", state)
	return kill(int(pid))
}

func (d *Machined) Status(ctx context.Context, unit string) (ProcessStatus, error) {
	got, err := d.client.GetMachine(ctx, &machinedv1.GetMachineRequest{Name: unit})
	if status.Code(err) == codes.NotFound {
		return ProcessStatus{}, nil
	}
	if err != nil {
		return ProcessStatus{}, err
	}
	st := machineStatus(got.GetMachine().GetStatus())
	st.helperPID = int(got.GetMachine().GetPid())
	st.CPUFingerprint = got.GetMachine().GetCpuFingerprint()
	return st, nil
}

// machineStatus is a machine's status as a VM's.
func machineStatus(s *machinedv1.MachineStatus) ProcessStatus {
	st := ProcessStatus{Loaded: true}
	switch s.GetState() {
	case machinedv1.MachineState_MACHINE_STATE_STARTING,
		machinedv1.MachineState_MACHINE_STATE_RUNNING,
		machinedv1.MachineState_MACHINE_STATE_SUSPENDED:
		st.Running = true
	case machinedv1.MachineState_MACHINE_STATE_STOPPING:
		st.Deactivating = true
	case machinedv1.MachineState_MACHINE_STATE_STOPPED:
		st.Exited = true
		exit := s.GetLastExit()
		st.Result = strings.ToLower(strings.TrimPrefix(exit.GetReason().String(), "EXIT_REASON_"))
		switch exit.GetReason() {
		// hotbed-guestd's PID 1 reboots to end its VM, as Firecracker, which
		// exits on a reboot, has it do: a reset is a clean end too.
		case machinedv1.ExitReason_EXIT_REASON_POWEROFF, machinedv1.ExitReason_EXIT_REASON_STOPPED,
			machinedv1.ExitReason_EXIT_REASON_RESET:
			st.Detail = "clean shutdown"
		default:
			st.ExitCode = 1
			st.Detail = "machine ended: " + st.Result
			if exit.GetDetail() != "" {
				st.Detail += ": " + exit.GetDetail()
			}
		}
	}
	return st
}

func (d *Machined) List(ctx context.Context, _ string) ([]string, error) {
	got, err := d.client.ListMachines(ctx, &machinedv1.ListMachinesRequest{})
	if err != nil {
		return nil, err
	}
	var units []string
	for _, m := range got.GetMachines() {
		if m.GetSpec().GetLabels()["hotbed-vm"] != "" {
			units = append(units, m.GetName())
		}
	}
	return units, nil
}

func (d *Machined) Adopt(m Machine, _ Booted) { d.copyConsole(m) }

// Free releases any caller-managed memory cell/socket and measurement cgroup
// leaf once m's VM has stopped.
func (d *Machined) Free(ctx context.Context, m Machine, b Booted) {
	d.cleanupBenchLeaf(m.Unit)
	wakeAndRemoveMemorySock(b.MemoryBackendSock)
	if b.MemoryCell != "" {
		d.deleteMemoryCell(ctx, m.ID, b.MemoryCell)
	}
}

// Sweep retries deleting any ephemeral VM memory cells whose earlier cleanup
// failed (for example after DeadlineExceeded, Unavailable, or sustained EBUSY
// under host memory pressure or during a cladefsd restart).
func (d *Machined) Sweep(ctx context.Context, _ map[string]bool) {
	if d.memCells == nil {
		return
	}
	d.mu.Lock()
	if len(d.pendingMemDeletes) == 0 {
		d.mu.Unlock()
		return
	}
	pending := make(map[string]string, len(d.pendingMemDeletes))
	for cellID, vmID := range d.pendingMemDeletes {
		pending[cellID] = vmID
	}
	d.mu.Unlock()

	for cellID, vmID := range pending {
		if ctx.Err() != nil {
			return
		}
		cctx, cancel := context.WithTimeout(ctx, deleteMemCellTimeout)
		err := d.memCells.DeleteMemoryCell(cctx, cellID)
		cancel()
		if err == nil || errors.Is(err, storage.ErrNotFound) {
			d.mu.Lock()
			delete(d.pendingMemDeletes, cellID)
			d.mu.Unlock()
			slog.Info("deleted deferred ephemeral VM memory cell", "vm", vmID, "cell", cellID)
			continue
		}
		slog.Warn("retry delete ephemeral VM memory cell failed", "vm", vmID, "cell", cellID, "err", err)
	}
}

// SupportsLiveMigration reports whether this Machined instance is wired with a
// MemoryCellMigrator and socket directory for live cross-node migration.
func (d *Machined) SupportsLiveMigration(Config) bool {
	if d.memCells == nil || d.memSockDir == "" {
		return false
	}
	_, ok := d.memCells.(MemoryCellMigrator)
	return ok
}

func (d *Machined) PromoteMemoryCell(ctx context.Context, cellID string, token uint64) error {
	mig, ok := d.memCells.(MemoryCellMigrator)
	if !ok {
		return ErrLiveMigrationUnsupported
	}
	return mig.PromoteMemoryCell(ctx, cellID, token)
}

func (d *Machined) SyncMemoryCell(ctx context.Context, cellID string) error {
	mig, ok := d.memCells.(MemoryCellMigrator)
	if !ok {
		return ErrLiveMigrationUnsupported
	}
	return mig.SyncMemoryCell(ctx, cellID)
}

func (d *Machined) PreCopySnapshot(ctx context.Context, m Machine, _ Booted) (PersistedMemory, error) {
	if _, err := d.client.PauseMachine(ctx, &machinedv1.PauseMachineRequest{Name: m.Unit}); err != nil {
		return PersistedMemory{}, fmt.Errorf("vm %s: pause for pre-copy: %w", m.ID, err)
	}
	snapPath := migrationStatePath(d.memSockDir, m.Dir, m.ID, "precopy")
	removeMachinedSnapshot(snapPath)
	resp, snapErr := d.client.SnapshotMachine(ctx, &machinedv1.SnapshotMachineRequest{
		Name:         m.Unit,
		SnapshotPath: snapPath,
		ForMigration: true,
	})
	removeMachinedSnapshot(snapPath)
	_, resumeErr := d.client.ResumeMachine(context.WithoutCancel(ctx), &machinedv1.ResumeMachineRequest{Name: m.Unit})
	if snapErr != nil {
		if resumeErr != nil {
			slog.Error("resume VM after failed pre-copy snapshot", "vm", m.ID, "err", resumeErr)
		}
		return PersistedMemory{}, fmt.Errorf("vm %s: pre-copy snapshot: %w", m.ID, snapErr)
	}
	if resumeErr != nil {
		return PersistedMemory{}, fmt.Errorf("vm %s: resume after pre-copy snapshot: %w", m.ID, resumeErr)
	}
	return persistedMemoryFromSnapshot(resp), nil
}

func (d *Machined) FreezeForMigration(ctx context.Context, m Machine, _ Booted) (FrozenVMState, error) {
	if _, err := d.client.PauseMachine(ctx, &machinedv1.PauseMachineRequest{Name: m.Unit}); err != nil {
		return FrozenVMState{}, fmt.Errorf("vm %s: pause for migration: %w", m.ID, err)
	}
	snapPath := migrationStatePath(d.memSockDir, m.Dir, m.ID, "migrate")
	removeMachinedSnapshot(snapPath)
	resp, err := d.client.SnapshotMachine(ctx, &machinedv1.SnapshotMachineRequest{
		Name:         m.Unit,
		SnapshotPath: snapPath,
		ForMigration: true,
	})
	if err != nil {
		removeMachinedSnapshot(snapPath)
		if _, rerr := d.client.ResumeMachine(context.WithoutCancel(ctx), &machinedv1.ResumeMachineRequest{Name: m.Unit}); rerr != nil {
			slog.Error("resume VM after failed migration snapshot", "vm", m.ID, "err", rerr)
		}
		return FrozenVMState{}, fmt.Errorf("vm %s: migration snapshot: %w", m.ID, err)
	}
	stateBytes, err := os.ReadFile(snapPath)
	var metaBytes []byte
	if err == nil {
		metaBytes, err = os.ReadFile(snapPath + machinedMetaSuffix)
		if errors.Is(err, os.ErrNotExist) {
			metaBytes, err = nil, nil
		}
	}
	removeMachinedSnapshot(snapPath)
	if err != nil {
		if _, rerr := d.client.ResumeMachine(context.WithoutCancel(ctx), &machinedv1.ResumeMachineRequest{Name: m.Unit}); rerr != nil {
			slog.Error("resume VM after reading migration state failed", "vm", m.ID, "err", rerr)
		}
		return FrozenVMState{}, fmt.Errorf("vm %s: read migration snapshot state: %w", m.ID, err)
	}
	if _, err := d.client.ReleaseMachineCells(ctx, &machinedv1.ReleaseMachineCellsRequest{Name: m.Unit}); err != nil {
		if _, rerr := d.client.ResumeMachine(context.WithoutCancel(ctx), &machinedv1.ResumeMachineRequest{Name: m.Unit}); rerr != nil {
			slog.Error("resume VM after ReleaseMachineCells failed", "vm", m.ID, "err", rerr)
		}
		return FrozenVMState{}, fmt.Errorf("vm %s: release root cell on paused VM: %w", m.ID, err)
	}
	return FrozenVMState{
		VMStateBytes: packMachinedSnapshot(stateBytes, metaBytes),
		Memory:       persistedMemoryFromSnapshot(resp),
	}, nil
}

func (d *Machined) AbortFrozenMigration(ctx context.Context, m Machine, _ Booted) error {
	if _, err := d.client.ReopenMachineCells(ctx, &machinedv1.ReopenMachineCellsRequest{Name: m.Unit}); err != nil {
		return fmt.Errorf("vm %s: reopen root cell on abort: %w", m.ID, err)
	}
	if _, err := d.client.ResumeMachine(ctx, &machinedv1.ResumeMachineRequest{Name: m.Unit}); err != nil {
		return fmt.Errorf("vm %s: resume VM on abort: %w", m.ID, err)
	}
	return nil
}

func (d *Machined) RestoreMigrated(ctx context.Context, m Machine, spec RestoreSpec, cfg Config) (Booted, error) {
	if len(spec.VMStateBytes) == 0 {
		return Booted{}, fmt.Errorf("vm %s: RestoreSpec.VMStateBytes is empty", m.ID)
	}
	tenant, cell, ok := cladefs.ParseCellID(spec.CellHostPath)
	if !ok {
		return Booted{}, fmt.Errorf("vm %s: %q is no cell ID (TENANT/CELL)", m.ID, spec.CellHostPath)
	}
	memMig, ok := d.memCells.(MemoryCellMigrator)
	if !ok || d.memSockDir == "" {
		return Booted{}, fmt.Errorf("vm %s: %w (no MemoryCellMigrator)", m.ID, ErrLiveMigrationUnsupported)
	}

	var memCell, memSock, statePath string
	freeResources := func() {
		if statePath != "" {
			removeMachinedSnapshot(statePath)
		}
		wakeAndRemoveMemorySock(memSock)
		if memCell != "" {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteMemCellTimeout)
			d.deleteMemoryCell(cctx, m.ID, memCell)
			cancel()
		}
	}

	// Stage snapshot files and stop any prior machine BEFORE serving the
	// one-shot memory backend socket so disk writes or teardown never burn
	// memoryBackendConnectDeadline (#19079).
	statePath = migrationStatePath(d.memSockDir, m.Dir, m.ID, "restore")
	stateBytes, metaBytes := unpackMachinedSnapshot(spec.VMStateBytes)
	if err := os.WriteFile(statePath, stateBytes, 0o644); err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: write restore state: %w", m.ID, err)
	}
	if len(metaBytes) > 0 {
		if err := os.WriteFile(statePath+machinedMetaSuffix, metaBytes, 0o644); err != nil {
			freeResources()
			return Booted{}, fmt.Errorf("vm %s: write restore snapshot metadata: %w", m.ID, err)
		}
	}

	if err := d.Stop(ctx, m.Unit); err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: remove old machine before restore: %w", m.ID, err)
	}

	var err error
	memCell, err = memMig.ForkMemoryVersion(ctx, spec.MemTenant, spec.MemCell, spec.MemVersion)
	if err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: fork memory version %d/%d@%d: %w", m.ID, spec.MemTenant, spec.MemCell, spec.MemVersion, err)
	}
	memSock = memoryBackendSocketPath(d.memSockDir, m.ID)
	_ = os.Remove(memSock)
	if err := memMig.ServeMemoryCell(ctx, memCell, memSock, memoryBackendConnectDeadline); err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: serve forked memory cell %s: %w", m.ID, memCell, err)
	}

	req := &machinedv1.RestoreMachineRequest{
		Name:                m.Unit,
		SnapshotPath:        statePath,
		MemoryBackendSocket: memSock,
		Root:                &machinedv1.Cell{Tenant: tenant, Cell: cell},
		VsockListenPorts:    guestd.HostBridgePorts(),
		Labels:              map[string]string{"hotbed-vm": m.ID},
		Resume:              true,
	}
	if !cfg.DisableNetwork && !spec.DisableNet {
		req.Network = machinedDefaultNetwork()
	}
	restored, err := d.client.RestoreMachine(ctx, req)
	removeMachinedSnapshot(statePath)
	statePath = ""
	if err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: restore machine: %w", m.ID, err)
	}
	d.copyConsole(m)
	rm := restored.GetMachine()
	vcpus := spec.VCPUs
	if vcpus <= 0 {
		vcpus = int(rm.GetSpec().GetVcpus())
	}
	memMiB := spec.MemMiB
	if memMiB <= 0 {
		memMiB = int(rm.GetSpec().GetMemoryBytes() >> 20)
	}
	return Booted{
		VsockUDS:          rm.GetVsockSocket(),
		MemoryCell:        memCell,
		MemoryBackendSock: memSock,
		VCPUs:             vcpus,
		MemMiB:            memMiB,
		CPUTemplate:       cmp.Or(rm.GetSpec().GetCpuTemplate(), spec.CPUTemplate),
	}, nil
}

func persistedMemoryFromSnapshot(resp *machinedv1.SnapshotMachineResponse) PersistedMemory {
	return PersistedMemory{
		Tenant:    resp.GetMemoryTenant(),
		Cell:      resp.GetMemoryCell(),
		Version:   resp.GetMemoryVersion(),
		Ephemeral: resp.GetMemoryEphemeral(),
	}
}

// machinedMetaSuffix is the snapshot metadata sidecar written beside every
// machined SnapshotMachine output and verified by RestoreMachine.
const machinedMetaSuffix = ".machined-meta.json"

var machinedSnapshotMagic = []byte("HBMIGV1\x00")

func removeMachinedSnapshot(snapPath string) {
	if snapPath == "" {
		return
	}
	_ = os.Remove(snapPath)
	_ = os.Remove(snapPath + machinedMetaSuffix)
}

// packMachinedSnapshot bundles Firecracker's vmstate binary and machined's
// .machined-meta.json sidecar into a single MigratedVM.vm_state_bytes blob so
// cross-node restore receives both without changing the wire protocol.
func packMachinedSnapshot(stateBytes, metaBytes []byte) []byte {
	if len(metaBytes) == 0 {
		return stateBytes
	}
	out := make([]byte, len(machinedSnapshotMagic)+4+len(metaBytes)+len(stateBytes))
	n := copy(out, machinedSnapshotMagic)
	binary.BigEndian.PutUint32(out[n:n+4], uint32(len(metaBytes)))
	n += 4
	n += copy(out[n:], metaBytes)
	copy(out[n:], stateBytes)
	return out
}

// unpackMachinedSnapshot extracts the vmstate binary and optional
// .machined-meta.json sidecar from a blob produced by packMachinedSnapshot
// (passing raw legacy vmstate blobs through unchanged).
func unpackMachinedSnapshot(blob []byte) (stateBytes, metaBytes []byte) {
	hdr := len(machinedSnapshotMagic) + 4
	if len(blob) >= hdr && bytes.Equal(blob[:len(machinedSnapshotMagic)], machinedSnapshotMagic) {
		metaLen := int(binary.BigEndian.Uint32(blob[len(machinedSnapshotMagic):hdr]))
		if metaLen >= 0 && hdr+metaLen <= len(blob) {
			return blob[hdr+metaLen:], blob[hdr : hdr+metaLen]
		}
	}
	return blob, nil
}

// memoryBackendSocketPath returns a unique Unix socket path inside sockDir
// (e.g. /run/machined) bounded well below Linux's 108-byte sun_path limit.
func memoryBackendSocketPath(sockDir, vmID string) string {
	var b strings.Builder
	for i := 0; i < len(vmID) && b.Len() < 16; i++ {
		c := vmID[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		b.WriteString("vm")
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return filepath.Join(sockDir, fmt.Sprintf("mem-%s-%x.sock", b.String(), rnd))
}

func migrationStatePath(sockDir, vmDir, vmID, kind string) string {
	dir := sockDir
	if dir == "" {
		dir = vmDir
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return filepath.Join(dir, fmt.Sprintf("%s-%s-%x.state", kind, vmID, rnd))
}

// wakeAndRemoveMemorySock wakes cladefsd's ServeMemory accept loop immediately
// so it drops the cell handle before DeleteMemoryCell instead of waiting for
// memoryBackendConnectDeadline if the VM exited before connecting.
func wakeAndRemoveMemorySock(sockPath string) {
	if sockPath == "" {
		return
	}
	if c, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond); err == nil {
		_ = c.Close()
	}
	_ = os.Remove(sockPath)
}

func (d *Machined) deleteMemoryCell(ctx context.Context, vmID, cellID string) {
	if d.memCells == nil || cellID == "" {
		return
	}
	deadline := time.Now().Add(deleteMemCellTimeout)
	backoff := deleteMemCellInitialBackoff
	var lastErr error
	for {
		err := d.memCells.DeleteMemoryCell(ctx, cellID)
		if err == nil || errors.Is(err, storage.ErrNotFound) {
			d.mu.Lock()
			delete(d.pendingMemDeletes, cellID)
			d.mu.Unlock()
			return
		}
		lastErr = err
		if !errors.Is(err, storage.ErrBusy) || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			lastErr = ctx.Err()
			goto logErr
		case <-time.After(backoff):
			backoff = min(backoff*2, time.Second)
		}
	}
logErr:
	d.mu.Lock()
	if d.pendingMemDeletes == nil {
		d.pendingMemDeletes = map[string]string{}
	}
	d.pendingMemDeletes[cellID] = vmID
	d.mu.Unlock()
	slog.Warn("delete ephemeral VM memory cell failed; queued for sweep retry", "vm", vmID, "cell", cellID, "err", lastErr)
}

// Placement and boot must agree, including after a per-node config change.
// Linux machined enforces the aggregate DAX limit after inferring disk sizes.
func (cfg Config) requiresNestedVirtualization(goos, arch string) bool {
	return goos == "darwin" || (goos == "linux" && arch == "amd64" && cfg.NestedKVM && cfg.CPUTemplate == "")
}

func (m *Manager) GuestKVM() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if runtime.GOOS == "darwin" {
		return true
	}
	// A reload only affects new boots. A reused or adopted guest retains its
	// CPU features, so wait for legacy guests to leave before advertising.
	if !m.cfg.requiresNestedVirtualization(runtime.GOOS, runtime.GOARCH) || m.nonNestedStarts != 0 {
		return false
	}
	for _, inst := range m.instances {
		if !inst.NestedKVM {
			return false
		}
	}
	return true
}
