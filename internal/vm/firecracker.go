package vm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/storage"
)

type fcMemoryMode uint8

const (
	fcMemNone fcMemoryMode = iota
	fcMemCell              // legacy "memory-cell" UFFD window (capped at 64 GiB)
	fcMemBackend           // cladefsd ServeMemory + Firecracker "memory-backend" (Mappings)
)

type fcCapabilities struct {
	memMode      fcMemoryMode
	extentStream bool
}

const (
	memoryBackendConnectDeadline = 15 * time.Second
	// CladefsExtentStreamPort is the host vsock port for the rootfs
	// virtio-extent vsock stream ("FX\0\0" = 0x46580000, matching cladefs's
	// STREAM_PORT), clear of hotbed-guestd's vsock ports (5000..5003).
	CladefsExtentStreamPort uint32 = 0x46580000
)

// memoryBackendSocketPath returns a unique Unix socket path inside cladefsd's
// socket directory (filepath.Dir(cladefsVMSock), e.g. /run/cladefsd).
// cladefsd runs under systemd ProtectSystem=strict with ReadWritePaths limited
// to its cell roots and /run/cladefsd, so binding inside the worker's VM dir
// (/var/lib/hotbed/worker/vms/<id>) fails with EROFS.
// The filename is bounded so cladefsd's bind_given (which temporarily binds
// .<name>/s, +3 bytes) stays well under Linux's 108-byte sun_path limit, and
// carries a random suffix so rapid restarts never collide on hard_link.
func memoryBackendSocketPath(cladefsVMSock, vmID string) string {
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
	return filepath.Join(filepath.Dir(cladefsVMSock), fmt.Sprintf("mem-%s-%x.sock", b.String(), rnd))
}

// firecrackerVMM runs each VM as a Firecracker process its Launcher starts
// (a transient systemd unit in production), on a TAP of its NetManager's
// bridge, booting hotbed-guestd from a read-only tools disk.
type firecrackerVMM struct {
	launcher    Launcher
	net         *NetManager // nil without networking
	toolsDiskFn func(cacheDir, guestdBin string) (string, error)
	memCells    MemoryCellStore // nil disables automatic ephemeral memory cells
	// fsRoot is where PinVCPUs finds /sys and /proc ("" for /), and
	// setAffinity how it pins a thread to a CPU (nil for the kernel's):
	// tests' own.
	fsRoot      string
	setAffinity func(tid, cpu int) error

	toolsMu        sync.Mutex
	toolsCacheBin  string
	toolsCacheSize int64
	toolsCacheMod  int64
	toolsCachePath string

	fcCapsMu   sync.Mutex
	fcCapsBin  string
	fcCapsSize int64
	fcCapsMod  int64
	fcCaps     fcCapabilities
}

func (f *firecrackerVMM) Boot(ctx context.Context, m Machine, spec LaunchSpec, cfg Config) (Booted, error) {
	if spec.CladefsVMSock == "" {
		return Booted{}, fmt.Errorf("vm %s: LaunchSpec.CladefsVMSock is required", m.ID)
	}
	// Firecracker runs as VMUser and creates/removes vsock sockets in m.Dir.
	_ = chownSockForUser(m.Dir, cfg.VMUser)
	_ = os.Chmod(m.Dir, 0o755)
	b := Booted{
		VsockUDS:       filepath.Join(m.Dir, "vsock.sock"),
		APISock:        filepath.Join(m.Dir, "api.sock"),
		ToolsDiskPath:  spec.ToolsDiskPath,
		FirecrackerLog: filepath.Join(m.Dir, "firecracker.log"),
		CPUTemplate:    cfg.CPUTemplate,
	}
	_ = os.Remove(b.VsockUDS)
	_ = os.Remove(b.APISock)
	caps := f.capabilities(cfg.FirecrackerBin)
	if caps.extentStream {
		_ = os.Remove(fmt.Sprintf("%s_%d", b.VsockUDS, CladefsExtentStreamPort))
	}

	if !cfg.DisableNetwork && !spec.DisableNet && f.net != nil {
		var err error
		b.Net, err = f.net.AllocTAP(ctx, m.ID)
		if err != nil {
			return Booted{}, fmt.Errorf("vm %s: alloc network: %w", m.ID, err)
		}
	}
	freeResources := func() {
		if f.net != nil && b.Net.TAPName != "" {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			f.net.ReleaseTAP(cctx, b.Net)
			cancel()
		}
		wakeAndRemoveMemorySock(b.MemoryBackendSock)
		if b.MemoryCell != "" {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			f.deleteMemoryCell(cctx, m.ID, b.MemoryCell)
			cancel()
		}
	}
	if b.ToolsDiskPath == "" {
		toolsPath, err := f.ensureToolsDisk(cfg.RunDir, cfg.GuestdBin)
		if err != nil {
			freeResources()
			return Booted{}, fmt.Errorf("vm %s: prepare tools disk: %w", m.ID, err)
		}
		b.ToolsDiskPath = toolsPath
	}
	spec.ToolsDiskPath = b.ToolsDiskPath

	if spec.MemoryBackendSock == "" && spec.MemoryCellPath == "" && f.memCells != nil {
		switch caps.memMode {
		case fcMemBackend:
			_, memMiB := cfg.size(spec)
			memMiB = min(memMiB, MaxFirecrackerMemMiB)
			memCell, err := f.memCells.CreateMemoryCell(ctx, uint64(memMiB)<<20)
			if err != nil {
				freeResources()
				return Booted{}, fmt.Errorf("vm %s: create ephemeral memory cell: %w", m.ID, err)
			}
			b.MemoryCell = memCell
			sockPath := memoryBackendSocketPath(spec.CladefsVMSock, m.ID)
			_ = os.Remove(sockPath)
			if err := f.memCells.ServeMemoryCell(ctx, memCell, sockPath, memoryBackendConnectDeadline); err != nil {
				freeResources()
				return Booted{}, fmt.Errorf("vm %s: serve memory cell %s: %w", m.ID, memCell, err)
			}
			b.MemoryBackendSock = sockPath
			spec.MemoryBackendSock = sockPath
		case fcMemCell:
			_, memMiB := cfg.size(spec)
			memMiB = min(memMiB, MaxFirecrackerMemoryCellMiB)
			memCell, err := f.memCells.CreateMemoryCell(ctx, uint64(memMiB)<<20)
			if err != nil {
				freeResources()
				return Booted{}, fmt.Errorf("vm %s: create ephemeral memory cell: %w", m.ID, err)
			}
			b.MemoryCell = memCell
			spec.MemoryCellPath = memCell
		}
	}

	fcCfg := firecrackerConfig(cfg, spec, m.CID, b.VsockUDS, b.Net, caps.extentStream)
	b.VCPUs, b.MemMiB = fcCfg.MachineConfig.VCPUCount, fcCfg.MachineConfig.MemSizeMiB
	cfgBytes, err := json.MarshalIndent(fcCfg, "", "  ")
	if err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: encode firecracker config: %w", m.ID, err)
	}
	configPath := filepath.Join(m.Dir, "vm.json")
	if err := os.WriteFile(configPath, cfgBytes, 0o644); err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: write %s: %w", m.ID, configPath, err)
	}
	// Ensure Firecracker can write console.log and firecracker.log when running as VMUser.
	for _, logPath := range []string{m.ConsoleLog, b.FirecrackerLog} {
		if log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			_ = log.Close()
			_ = chownSockForUser(logPath, cfg.VMUser)
		}
	}
	slice, props := cfg.Slice, []string(nil)
	if spec.BenchCPUs != "" {
		// A measurement's: in its slice, never swapping (Manager.benchPin).
		slice, props = cfg.BenchSlice, []string{"MemorySwapMax=0"}
	}
	if err := f.launcher.Start(ctx, ProcessSpec{
		Name:       m.Unit,
		Slice:      slice,
		Properties: props,
		User:       cfg.VMUser,
		Binary:     cfg.FirecrackerBin,
		Args: []string{
			"--id", m.ID,
			"--enable-pci",
			"--api-sock", b.APISock,
			"--config-file", configPath,
			"--log-path", b.FirecrackerLog,
			"--level", "Info",
			"--show-level",
			"--show-log-origin",
		},
		ConsoleLog: m.ConsoleLog,
	}); err != nil {
		freeResources()
		return Booted{}, fmt.Errorf("vm %s: launch firecracker: %w", m.ID, err)
	}
	return b, nil
}

func (f *firecrackerVMM) Stop(ctx context.Context, unit string) error {
	return f.launcher.Stop(ctx, unit)
}

func (f *firecrackerVMM) Kill(ctx context.Context, unit string) error {
	if k, ok := f.launcher.(Killer); ok {
		return k.Kill(ctx, unit)
	}
	return ErrNoKill
}

func (f *firecrackerVMM) Status(ctx context.Context, unit string) (ProcessStatus, error) {
	return f.launcher.Status(ctx, unit)
}

func (f *firecrackerVMM) List(ctx context.Context, slice string) ([]string, error) {
	return f.launcher.List(ctx, slice)
}

func (f *firecrackerVMM) Adopt(m Machine, b Booted) {
	if f.net != nil && b.Net.GuestIP != "" {
		f.net.ReserveIP(m.ID, b.Net.GuestIP)
	}
}

func (f *firecrackerVMM) Free(ctx context.Context, m Machine, b Booted) {
	if b.VsockUDS != "" {
		_ = os.Remove(fmt.Sprintf("%s_%d", b.VsockUDS, CladefsExtentStreamPort))
	}
	if b.APISock != "" {
		_ = os.Remove(b.APISock)
	}
	if f.net != nil {
		if b.Net.TAPName != "" {
			f.net.ReleaseTAP(ctx, b.Net)
		} else {
			f.net.ReleaseTAPByVMID(ctx, m.ID)
		}
	}
	wakeAndRemoveMemorySock(b.MemoryBackendSock)
	if b.MemoryCell != "" {
		f.deleteMemoryCell(ctx, m.ID, b.MemoryCell)
	}
}

// wakeAndRemoveMemorySock wakes cladefsd's ServeMemory accept loop immediately
// so it drops the cell handle before DeleteMemoryCell instead of waiting for
// memoryBackendConnectDeadline (15s), which outlasts deleteMemoryCell's retry
// backoff if Firecracker crashes before connecting (e.g. bad config). When
// Firecracker already connected and exited, DialTimeout fails immediately with
// ENOENT/ECONNREFUSED and os.Remove cleans up any leftover socket file.
func wakeAndRemoveMemorySock(sockPath string) {
	if sockPath == "" {
		return
	}
	if c, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond); err == nil {
		_ = c.Close()
	}
	_ = os.Remove(sockPath)
}

// deleteMemoryCell deletes a VM's ephemeral memory cell, retrying briefly on
// storage.ErrBusy so a short cladefsd socket-close lag after Firecracker exits
// does not leak the cell.
func (f *firecrackerVMM) deleteMemoryCell(ctx context.Context, vmID, cellID string) {
	if f.memCells == nil || cellID == "" {
		return
	}
	backoff := 25 * time.Millisecond
	var lastErr error
	for attempt := range 8 {
		err := f.memCells.DeleteMemoryCell(ctx, cellID)
		if err == nil {
			return
		}
		lastErr = err
		if !errors.Is(err, storage.ErrBusy) || attempt == 7 {
			break
		}
		select {
		case <-ctx.Done():
			lastErr = ctx.Err()
			goto logErr
		case <-time.After(backoff):
			backoff *= 2
		}
	}
logErr:
	slog.Warn("delete ephemeral VM memory cell failed", "vm", vmID, "cell", cellID, "err", lastErr)
}

// capabilities probes which cladefs memory and virtio-extent stream features
// binPath supports, cached by file size and mtime across rolling system upgrades:
//   - fcMemBackend ("memory-backend"): cladefs-78575dda+ Mappings backend via
//     cladefsd ServeMemory (no UFFD storm on boot, no 64 GiB MAX_WINDOW cap).
//   - fcMemCell ("memory-cell"): legacy UFFD memory-cell window (64 GiB cap).
//   - fcMemNone: pre-memory-cell Firecracker (guest-kernel-2d730c0a).
//   - extentStream: cladefs-63b726e6+ (board 15014 removed virtio-extent request
//     queues and requires stream:{port,listener}; ba17d74cf also removed
//     "memory-cell", so checking StreamRequired || (memory-backend && !memory-cell)
//     keeps working even if a future cladefs makes stream non-optional and drops
//     the StreamRequired error variant, while leaving cladefs-78575dda unchanged).
func (f *firecrackerVMM) capabilities(binPath string) fcCapabilities {
	if binPath == "" {
		return fcCapabilities{}
	}
	st, err := os.Stat(binPath)
	if err != nil || st.IsDir() {
		return fcCapabilities{}
	}
	size, mod := st.Size(), st.ModTime().UnixNano()
	f.fcCapsMu.Lock()
	if f.fcCapsBin == binPath && f.fcCapsSize == size && f.fcCapsMod == mod {
		caps := f.fcCaps
		f.fcCapsMu.Unlock()
		return caps
	}
	f.fcCapsMu.Unlock()

	hasMemBackend := fileContainsBytes(binPath, []byte("memory-backend"))
	hasMemCell := fileContainsBytes(binPath, []byte("memory-cell"))
	hasStreamRequired := fileContainsBytes(binPath, []byte("StreamRequired"))
	var caps fcCapabilities
	switch {
	case hasMemBackend:
		caps.memMode = fcMemBackend
	case hasMemCell:
		caps.memMode = fcMemCell
	}
	caps.extentStream = hasStreamRequired || (hasMemBackend && !hasMemCell)

	f.fcCapsMu.Lock()
	f.fcCapsBin, f.fcCapsSize, f.fcCapsMod, f.fcCaps = binPath, size, mod, caps
	f.fcCapsMu.Unlock()
	return caps
}

func fileContainsBytes(path string, needle []byte) bool {
	if len(needle) == 0 {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	overlap := len(needle) - 1
	buf := make([]byte, (256<<10)+overlap)
	carry := 0
	for {
		n, err := f.Read(buf[carry:])
		if n > 0 {
			window := buf[:carry+n]
			if bytes.Contains(window, needle) {
				return true
			}
			if len(window) >= overlap {
				copy(buf, window[len(window)-overlap:])
				carry = overlap
			} else {
				copy(buf, window)
				carry = len(window)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false
			}
			return false
		}
	}
}

func (f *firecrackerVMM) Sweep(ctx context.Context, live map[string]bool) {
	if f.net != nil {
		f.net.SweepOrphanTAPs(ctx, live)
	}
}

// MaxFirecrackerVCPUs is the most vCPUs a Firecracker VM takes
// (MAX_SUPPORTED_KVM_VCPUS): one asking for more never boots, failing
// "TooManyVcpus { requested: 40, max: 32 }" on a 48-CPU node.
const MaxFirecrackerVCPUs = 32

// MaxFirecrackerMemMiB keeps guest RAM below Firecracker's 64-bit MMIO window
// on amd64 (0x4000000000 = 256 GiB, accounting for the 1 GiB 32-bit MMIO hole
// at 3–4 GiB and leaving headroom below the device window).
const MaxFirecrackerMemMiB = 252 * 1024

// MaxFirecrackerMemoryCellMiB is the maximum guest RAM for a Firecracker VM
// backed by a cladefs memory-cell: cladefs_core::protocol::MAX_WINDOW is
// 64 GiB (64 << 30), so Request::Window fails with EINVAL for any larger guest.
const MaxFirecrackerMemoryCellMiB = 64 * 1024

// FirecrackerConfig matches Firecracker's --config-file JSON schema (including
// cladefs's virtio-extent "cladefs" device array).
type FirecrackerConfig struct {
	BootSource fcBootSource `json:"boot-source"`
	// Drives is required by Firecracker's JSON schema even when booting from
	// initrd_path with no virtio-blk drives (must serialize as "drives": [],
	// never omitted and never null; board 15440).
	Drives        []fcDrive        `json:"drives"`
	MachineConfig fcMachineConfig  `json:"machine-config"`
	Vsock         fcVsock          `json:"vsock"`
	NetInterfaces []fcNetInterface `json:"network-interfaces,omitempty"`
	Balloon       *fcBalloon       `json:"balloon,omitempty"`
	MemoryBackend *fcMemoryBackend `json:"memory-backend,omitempty"`
	MemoryCell    *fcMemoryCell    `json:"memory-cell,omitempty"`
	Cladefs       []fcCladefs      `json:"cladefs"`
}

// MarshalJSON ensures required slice fields always encode as JSON arrays ("[]")
// rather than null even if left nil on a FirecrackerConfig value.
func (c FirecrackerConfig) MarshalJSON() ([]byte, error) {
	type alias FirecrackerConfig
	a := alias(c)
	if a.Drives == nil {
		a.Drives = []fcDrive{}
	}
	if a.Cladefs == nil {
		a.Cladefs = []fcCladefs{}
	}
	return json.Marshal(a)
}

type fcDrive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

type fcBootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	InitrdPath      string `json:"initrd_path,omitempty"`
	BootArgs        string `json:"boot_args"`
}

type fcMachineConfig struct {
	VCPUCount   int    `json:"vcpu_count"`
	MemSizeMiB  int    `json:"mem_size_mib"`
	CPUTemplate string `json:"cpu_template,omitempty"`
}

type fcVsock struct {
	GuestCID uint32 `json:"guest_cid"`
	UDSPath  string `json:"uds_path"`
}

type fcNetInterface struct {
	IfaceID     string `json:"iface_id"`
	GuestMAC    string `json:"guest_mac,omitempty"`
	HostDevName string `json:"host_dev_name"`
}

type fcBalloon struct {
	AmountMiB            int  `json:"amount_mib"`
	DeflateOnOOM         bool `json:"deflate_on_oom"`
	StatsPollingInterval int  `json:"stats_polling_interval_s,omitempty"`
	FreePageReporting    bool `json:"free_page_reporting,omitempty"`
}

type fcMemoryBackend struct {
	BackendType string `json:"backend_type"`
	BackendPath string `json:"backend_path"`
}

type fcMemoryCell struct {
	PathOnHost     string `json:"path_on_host"`
	CladefsdSocket string `json:"cladefsd_socket"`
	Ephemeral      bool   `json:"ephemeral,omitempty"`
}

type fcCladefsStream struct {
	Port     uint32 `json:"port"`
	Listener string `json:"listener"`
}

type fcCladefs struct {
	ID                 string           `json:"id"`
	Tag                string           `json:"tag"`
	PathOnHost         string           `json:"path_on_host"`
	Capacity           uint64           `json:"capacity"`
	CladefsdSocket     string           `json:"cladefsd_socket"`
	DAXWindowSize      uint64           `json:"dax_window_size,omitempty"`
	DAXPrivateMaxBytes uint64           `json:"dax_private_max_bytes,omitempty"`
	CacheType          string           `json:"cache_type,omitempty"`
	Stream             *fcCladefsStream `json:"stream,omitempty"`
}

// BuildFirecrackerConfig constructs the Firecracker JSON config for spec as
// the manager's config stands.
func (m *Manager) BuildFirecrackerConfig(spec LaunchSpec, cid uint32, vsockUDS string, netAlloc NetAlloc) FirecrackerConfig {
	cfg := m.configSnapshot()
	extentStream := false
	if f, ok := m.vmm.(*firecrackerVMM); ok {
		extentStream = f.capabilities(cfg.FirecrackerBin).extentStream
	}
	return firecrackerConfig(cfg, spec, cid, vsockUDS, netAlloc, extentStream)
}

// firecrackerConfig is the Firecracker JSON config for spec under cfg.
func firecrackerConfig(cfg Config, spec LaunchSpec, cid uint32, vsockUDS string, netAlloc NetAlloc, extentStream bool) FirecrackerConfig {
	vcpus, memMiB := cfg.size(spec)
	vcpus = min(vcpus, MaxFirecrackerVCPUs)
	memLimit := MaxFirecrackerMemMiB
	if spec.MemoryBackendSock == "" && spec.MemoryCellPath != "" {
		memLimit = MaxFirecrackerMemoryCellMiB
	}
	memMiB = min(memMiB, memLimit)
	diskBytes := spec.DiskBytes
	if diskBytes == 0 {
		diskBytes = cfg.DefaultDiskBytes
	}
	// Boot hotbed-guestd from initrd_path (.cpio, EnsureInitramfs) so the VM
	// carries zero virtio-blk host drive paths in Firecracker snapshots (safe
	// to restore on any target node regardless of RunDir or guestd version).
	// Legacy/test callers passing an explicit .ext4 tools disk keep virtio-blk.
	useInitrd := strings.HasSuffix(spec.ToolsDiskPath, ".cpio")
	initArg := "init=/hotbed-guestd"
	drives := []fcDrive{}
	var initrdPath string
	if useInitrd {
		initArg = "rdinit=/hotbed-guestd"
		initrdPath = spec.ToolsDiskPath
	} else {
		drives = []fcDrive{{
			DriveID:      "hotbed-tools",
			PathOnHost:   spec.ToolsDiskPath,
			IsRootDevice: true,
			IsReadOnly:   true,
		}}
	}
	bootParts := []string{
		"console=ttyS0",
		"loglevel=5",
		"reboot=k",
		"panic=1",
		"psi=1",
		"i8042.noaux",
		"i8042.nokbd",
		"8250.nr_uarts=1",
		"tsc=reliable",
		"no_timer_check",
		initArg,
		"HOTBED_ROOT=cladefs:rootfs",
	}
	if ipArg := netAlloc.KernelIPArg(); ipArg != "" {
		bootParts = append(bootParts, ipArg)
	}
	bootParts = append(bootParts, guestdBootParams(cfg, vcpus)...)
	if extra := strings.TrimSpace(spec.ExtraBootArgs); extra != "" {
		bootParts = append(bootParts, extra)
	}

	fc := FirecrackerConfig{
		BootSource: fcBootSource{
			KernelImagePath: cfg.KernelPath,
			InitrdPath:      initrdPath,
			BootArgs:        strings.Join(bootParts, " "),
		},
		Drives: drives,
		MachineConfig: fcMachineConfig{
			VCPUCount:   vcpus,
			MemSizeMiB:  memMiB,
			CPUTemplate: cfg.CPUTemplate,
		},
		Vsock: fcVsock{
			GuestCID: cid,
			UDSPath:  vsockUDS,
		},
		Balloon: &fcBalloon{
			AmountMiB:            cfg.BalloonTargetMiB,
			DeflateOnOOM:         true,
			StatsPollingInterval: 5,
			FreePageReporting:    true,
		},
		Cladefs: []fcCladefs{{
			ID:                 "rootfs",
			Tag:                "rootfs",
			PathOnHost:         spec.CellHostPath,
			Capacity:           diskBytes,
			CladefsdSocket:     spec.CladefsVMSock,
			DAXWindowSize:      cfg.DAXWindowBytes,
			DAXPrivateMaxBytes: cfg.DAXPrivateMaxBytes,
			CacheType:          cfg.CacheType,
		}},
	}
	if extentStream && vsockUDS != "" {
		fc.Cladefs[0].Stream = &fcCladefsStream{
			Port:     CladefsExtentStreamPort,
			Listener: fmt.Sprintf("%s_%d", vsockUDS, CladefsExtentStreamPort),
		}
	}
	if spec.MemoryBackendSock != "" {
		fc.MemoryBackend = &fcMemoryBackend{
			BackendType: "Mappings",
			BackendPath: spec.MemoryBackendSock,
		}
	} else if spec.MemoryCellPath != "" {
		fc.MemoryCell = &fcMemoryCell{
			PathOnHost:     spec.MemoryCellPath,
			CladefsdSocket: spec.CladefsVMSock,
			Ephemeral:      true,
		}
	}
	if netAlloc.TAPName != "" {
		fc.NetInterfaces = []fcNetInterface{{
			IfaceID:     "eth0",
			GuestMAC:    netAlloc.GuestMAC,
			HostDevName: netAlloc.TAPName,
		}}
	}
	return fc
}

// ensureToolsDisk builds or returns the cached read-only ext4 disk image for
// guestdBin. Stat metadata is cached in memory so repeated VM boots avoid
// re-hashing the binary while still rebuilding whenever guestdBin changes.
func (m *firecrackerVMM) ensureToolsDisk(runDir, guestdBin string) (string, error) {
	m.toolsMu.Lock()
	defer m.toolsMu.Unlock()

	cacheDir := filepath.Join(runDir, toolsDirName)
	if info, err := os.Stat(guestdBin); err == nil {
		if m.toolsCachePath != "" &&
			m.toolsCacheBin == guestdBin &&
			m.toolsCacheSize == info.Size() &&
			m.toolsCacheMod == info.ModTime().UnixNano() {
			if st, serr := os.Stat(m.toolsCachePath); serr == nil && st.Size() > 0 {
				return m.toolsCachePath, nil
			}
		}
		p, err := m.toolsDiskFn(cacheDir, guestdBin)
		if err != nil {
			return "", err
		}
		m.toolsCacheBin = guestdBin
		m.toolsCacheSize = info.Size()
		m.toolsCacheMod = info.ModTime().UnixNano()
		m.toolsCachePath = p
		return p, nil
	}
	return m.toolsDiskFn(cacheDir, guestdBin)
}
