package worker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/nbd"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

// CapFalsimL0 is the worker capability advertised when this bare-metal Linux
// node has /dev/kvm access and managed falsim + vmlinux + initrd staged for
// direct L0 (L1-KVM) simulation runs.
const CapFalsimL0 = "falsim-l0"

// CapFalsimL0V3 is advertised alongside CapFalsimL0 when the host CPU supports
// Falsim's full x86-64-v3 model including ERMS (leaf 7 EBX bit 9) and PREFETCHW
// (required for replaying "cpu": "v3" repro artifacts).
const CapFalsimL0V3 = "falsim-l0-v3"

// CapFalsimL0V3Compat is advertised alongside CapFalsimL0 when the host CPU
// passes v3-compat (x86-64-v3 minus ERMS/PREFETCHW) but lacks full x86-64-v3.
// Advertising it lets the controller distinguish confirmed non-ERMS hosts from
// older workers that have not yet rolled onto CapFalsimL0V3.
const CapFalsimL0V3Compat = "falsim-l0-v3-compat"

// CapFalsimSnapRead is advertised when this L0 worker can serve immutable
// CladeFS snapshots over NBD via Cladefsd.ReadVersion.
const CapFalsimSnapRead = "falsim-snap-read"

// CapFalsimRootfs is the worker capability advertised when this worker
// implements CommitWorkerFalsimRootfs (cold/raw ext4/EROFS commits).
const CapFalsimRootfs = "falsim-rootfs"

// CapFalsimRootfsIncr is advertised when this worker can also perform
// incremental ext4 rootfs updates (has a VM backend with a cached OS base image).
const CapFalsimRootfsIncr = "falsim-rootfs-incr"

// CapFalsimEbpfRust is advertised alongside CapFalsimL0 when a managed
// relocatable BPF toolchain (cargo, rustc, bpf-linker) is staged and verified
// on this worker so Falsim can compile EbpfSpec::RustSource offline.
const CapFalsimEbpfRust = "falsim-ebpf-rust"

// defaultFalsimShardMemBytes is the default memory reservation per L0 Falsim
// shard when the caller does not specify mem_bytes.
const defaultFalsimShardMemBytes int64 = 4 << 30

// falsimMergeMemReserveBytes is reserved during MergeWorkerFalsimReports so
// concurrent merges are accounted for by worker admission.
const falsimMergeMemReserveBytes int64 = 2 << 30

const maxRetainedFalsimDone = 64

// defaultFalsimWarmCacheMaxBytes caps the worker-level persistent warm-root
// snapshot cache shared across L0 Falsim runs under <workerDir>/falsim-warm-cache.
const defaultFalsimWarmCacheMaxBytes int64 = 8 << 30

// defaultFalsimEbpfCacheMaxBytes caps the worker-level persistent compiled eBPF
// object cache shared across L0 Falsim runs under <workerDir>/falsim-ebpf-cache.
const defaultFalsimEbpfCacheMaxBytes int64 = 2 << 30

// FalsimRunSpec is the locked-down execution specification handed to a
// FalsimRunner on L0.
type FalsimRunSpec struct {
	UnitName     string
	Slice        string
	Binary       string
	Argv         []string
	Env          []string
	RunDir       string
	ArtifactsDir string
	ExtraROPaths []string
	ExtraRWPaths []string
	MountTrees   map[string]string // service path -> verified worker tree
	NoPrivateTmp bool
	StdoutPath   string
	User         string
	MemHighBytes int64
	MemMaxBytes  int64
	CPUWeight    int
	OnProgress   func(*pb.FalsimProgress)
}

// FalsimRunner executes a single verified falsim binary invocation in isolation.
// Production Linux workers use systemdFalsimRunner; tests may inject a fake.
type FalsimRunner interface {
	Run(ctx context.Context, spec FalsimRunSpec) error
}

type falsimArtifacts struct {
	bin     string
	kernel  string
	initrd  string
	version string
}

type falsimShardState struct {
	mu              sync.Mutex
	runID           string
	shardIdx        int32
	memBytes        int64
	status          *pb.WorkerFalsimShardStatus
	cancel          context.CancelFunc
	cancelRequested bool
	cancelReason    string
	done            chan struct{}
}

func (s *falsimShardState) snapshot() *pb.WorkerFalsimShardStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.status)
}

func shardKey(runID string, idx int32) string {
	return fmt.Sprintf("%s#%d", runID, idx)
}

func (e *Engine) setManagedFalsimArtifacts(bin, kernel, initrd, version string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.falsimArt = falsimArtifacts{
		bin:     bin,
		kernel:  kernel,
		initrd:  initrd,
		version: version,
	}
}

func (e *Engine) clearManagedFalsimArtifacts() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.falsimArt = falsimArtifacts{}
}

func (e *Engine) setManagedFalsimBPFToolchain(dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.falsimBPFToolchain = dir
}

func (e *Engine) clearManagedFalsimBPFToolchain() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.falsimBPFToolchain = ""
}

func (e *Engine) loadCachedFalsimBPFToolchainLocked() string {
	if e.falsimBPFToolchain != "" && isValidFalsimBPFToolchainDir(e.falsimBPFToolchain) {
		return e.falsimBPFToolchain
	}
	store := e.cfg.Artifacts
	if store == nil && e.cfg.Dir != "" {
		store = &ArtifactStore{WorkerDir: e.cfg.Dir}
	}
	if store != nil {
		arch := cmp.Or(e.cfg.SystemUpgradeArch, goruntime.GOARCH)
		if p := store.ActivePath(artifactFalsimBPFToolchain, arch); p != "" && isValidFalsimBPFToolchainDir(p) {
			return p
		}
	}
	return ""
}

// falsimEbpfRustReadyLocked reports whether a managed relocatable BPF toolchain
// is staged and verified on this worker. Call with e.mu held.
func (e *Engine) falsimEbpfRustReadyLocked() bool {
	return e.loadCachedFalsimBPFToolchainLocked() != ""
}

// falsimRequestRequiresEbpfRust reports whether specJSON declares any
// EbpfSpec::RustSource ("kind": "rust_source") entries at cluster or node level.
func falsimRequestRequiresEbpfRust(specJSON string) bool {
	if strings.TrimSpace(specJSON) == "" {
		return false
	}
	type ebpfEntry struct {
		Kind string `json:"kind"`
	}
	type nodeEntry struct {
		Ebpf []ebpfEntry `json:"ebpf"`
	}
	type clusterEntry struct {
		Ebpf  []ebpfEntry `json:"ebpf"`
		Nodes []nodeEntry `json:"nodes"`
	}
	var doc struct {
		Ebpf  []ebpfEntry   `json:"ebpf"`
		Nodes []nodeEntry   `json:"nodes"`
		Spec  *clusterEntry `json:"spec"`
	}
	if json.Unmarshal([]byte(specJSON), &doc) != nil {
		return false
	}
	hasRust := func(entries []ebpfEntry) bool {
		for _, ent := range entries {
			if strings.EqualFold(strings.TrimSpace(ent.Kind), "rust_source") {
				return true
			}
		}
		return false
	}
	if hasRust(doc.Ebpf) {
		return true
	}
	for _, n := range doc.Nodes {
		if hasRust(n.Ebpf) {
			return true
		}
	}
	if doc.Spec != nil {
		if hasRust(doc.Spec.Ebpf) {
			return true
		}
		for _, n := range doc.Spec.Nodes {
			if hasRust(n.Ebpf) {
				return true
			}
		}
	}
	return false
}

func (e *Engine) loadCachedFalsimArtifactsLocked() falsimArtifacts {
	if e.falsimArt.bin != "" && e.falsimArt.kernel != "" && e.falsimArt.initrd != "" {
		return e.falsimArt
	}
	store := e.cfg.Artifacts
	if store == nil && e.cfg.Dir != "" {
		store = &ArtifactStore{WorkerDir: e.cfg.Dir}
	}
	if store != nil {
		arch := cmp.Or(e.cfg.SystemUpgradeArch, goruntime.GOARCH)
		if b := store.LoadActiveFalsimBundle(arch); b.Bin != "" {
			return falsimArtifacts{
				bin:     b.Bin,
				kernel:  b.Kernel,
				initrd:  b.Initrd,
				version: b.Version,
			}
		}
	}
	return falsimArtifacts{}
}

func hasKVMAccessFor(userName string) bool {
	if goruntime.GOOS != "linux" {
		return false
	}
	fi, err := os.Stat("/dev/kvm")
	if err != nil {
		return false
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	// When the worker runs as root and launches the L0 unit as a non-root user,
	// verify the target user will have /dev/kvm rw access (world rw, owned by
	// that user, or group rw with a resolvable "kvm" group for SupplementaryGroups=kvm).
	if os.Geteuid() == 0 && userName != "" && userName != "root" {
		perm := fi.Mode().Perm()
		if perm&0o006 == 0o006 {
			return true
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			if u, uerr := user.Lookup(userName); uerr == nil {
				if uid, perr := strconv.ParseUint(u.Uid, 10, 32); perr == nil && uint32(uid) == st.Uid && perm&0o600 == 0o600 {
					return true
				}
			}
			if perm&0o060 == 0o060 {
				if g, gerr := user.LookupGroup("kvm"); gerr == nil {
					if gid, perr := strconv.ParseUint(g.Gid, 10, 32); perr == nil && uint32(gid) == st.Gid {
						return true
					}
				}
			}
		}
		return false
	}
	return true
}

// falsimL0CPUModelLocked verifies that the host CPU supports Falsim's fixed
// x86-64-v3 / v3-compat model, reports whether full x86-64-v3 (ERMS + PREFETCHW)
// is available, and caches the result on e. Call with e.mu held.
func (e *Engine) falsimL0CPUModelLocked() (fullV3 bool, err error) {
	if e.cfg.FalsimL0CPUModelCheck == nil && e.cfg.FalsimL0CPUCheck == nil && e.cfg.FalsimRunner != nil {
		return true, nil
	}
	if !e.falsimCPUChecked {
		var check func() (bool, error)
		switch {
		case e.cfg.FalsimL0CPUModelCheck != nil:
			check = e.cfg.FalsimL0CPUModelCheck
		case e.cfg.FalsimL0CPUCheck != nil:
			legacy := e.cfg.FalsimL0CPUCheck
			check = func() (bool, error) {
				if err := legacy(); err != nil {
					return false, err
				}
				return true, nil
			}
		default:
			check = vm.CheckFalsimL0CPUModel
		}
		v3, cerr := check()
		if cerr == nil || (!errors.Is(cerr, os.ErrNotExist) && !errors.Is(cerr, os.ErrPermission)) {
			e.falsimCPUChecked = true
			e.falsimCPUFullV3 = v3
			e.falsimCPUErr = cerr
		}
		if cerr != nil {
			slog.Warn("disabling falsim-l0 capability: host CPU incompatible with fixed x86-64-v3 model", "err", cerr)
		}
		return v3, cerr
	}
	return e.falsimCPUFullV3, e.falsimCPUErr
}

// falsimL0CPUReadyLocked verifies that the host CPU supports Falsim's default
// fixed x86-64-v3 / v3-compat model and caches the result on e. Call with e.mu held.
func (e *Engine) falsimL0CPUReadyLocked() error {
	_, err := e.falsimL0CPUModelLocked()
	return err
}

// falsimL0FullV3Locked reports whether this L0 host supports full x86-64-v3
// (including ERMS + PREFETCHW). Call with e.mu held.
func (e *Engine) falsimL0FullV3Locked() bool {
	fullV3, err := e.falsimL0CPUModelLocked()
	return err == nil && fullV3
}

// falsimRequestRequiresFullV3 reports whether a Falsim shard request needs full
// x86-64-v3 (ERMS + PREFETCHW), e.g. a "cpu": "v3" or legacy replay-repro on amd64.
func falsimRequestRequiresFullV3(kind, specJSON, optionsJSON string) bool {
	if goruntime.GOARCH != "amd64" {
		return false
	}
	var models []string
	collect := func(v string) {
		if s := strings.ToLower(strings.TrimSpace(v)); s != "" {
			models = append(models, s)
		}
	}
	if strings.TrimSpace(optionsJSON) != "" {
		var opt struct {
			CPU string `json:"cpu"`
		}
		if json.Unmarshal([]byte(optionsJSON), &opt) == nil {
			collect(opt.CPU)
		}
	}
	if strings.TrimSpace(specJSON) != "" {
		var spec struct {
			CPU   string `json:"cpu"`
			Nodes []struct {
				CPU string `json:"cpu"`
			} `json:"nodes"`
			Spec *struct {
				CPU   string `json:"cpu"`
				Nodes []struct {
					CPU string `json:"cpu"`
				} `json:"nodes"`
			} `json:"spec"`
		}
		if json.Unmarshal([]byte(specJSON), &spec) == nil {
			collect(spec.CPU)
			for _, n := range spec.Nodes {
				collect(n.CPU)
			}
			if spec.Spec != nil {
				collect(spec.Spec.CPU)
				for _, n := range spec.Spec.Nodes {
					collect(n.CPU)
				}
			}
		}
	}
	for _, m := range models {
		if m == "v3" || m == "x86-64-v3" {
			return true
		}
	}
	if len(models) > 0 {
		return false
	}
	// Legacy replay-repro artifacts written before "cpu" was recorded default to v3 in falsim.
	return kind == "replay-repro"
}

// falsimL0ReadyLocked reports whether this node can accept L0 Falsim runs.
// Call with e.mu held.
func (e *Engine) falsimL0ReadyLocked() bool {
	if e.cfg.FalsimRunner != nil {
		return e.falsimL0CPUReadyLocked() == nil
	}
	if goruntime.GOOS != "linux" {
		return false
	}
	art := e.loadCachedFalsimArtifactsLocked()
	if art.bin == "" || art.kernel == "" || art.initrd == "" {
		return false
	}
	if !hasKVMAccessFor(e.cfg.User) {
		return false
	}
	return e.falsimL0CPUReadyLocked() == nil
}

// falsimRootfsReadyLocked reports whether this worker implements
// CommitWorkerFalsimRootfs (cold/raw imports). Call with e.mu held.
func (e *Engine) falsimRootfsReadyLocked() bool {
	if e.cfg.FalsimRootfsBuilder != nil {
		return true
	}
	if goruntime.GOOS != "linux" {
		return false
	}
	b := e.cladefs()
	return b != nil && b.currentStore() != nil
}

// falsimRootfsIncrReadyLocked reports whether this worker can perform
// incremental ext4 rootfs updates (needs a cached VM base image). Call with e.mu held.
func (e *Engine) falsimRootfsIncrReadyLocked() bool {
	if e.cfg.FalsimRootfsBuilder != nil {
		return true
	}
	if !e.falsimRootfsReadyLocked() || e.cfg.VM == nil {
		return false
	}
	_, err := e.cfg.VM.anyCachedBaseImageRef()
	return err == nil
}

// falsimSnapReadReadyLocked reports whether this worker can serve immutable
// CladeFS snapshots via Cladefsd.ReadVersion without blocking Heartbeat.
// Call with e.mu held.
func (e *Engine) falsimSnapReadReadyLocked() bool {
	if e.cfg.FalsimVersionReader != nil {
		return true
	}
	b := e.cladefs()
	if b == nil {
		return false
	}
	st := b.currentStore()
	if st == nil {
		return false
	}
	if e.falsimReadVerStore == st {
		return e.falsimReadVerOK
	}
	if !e.falsimReadVerProbing {
		e.falsimReadVerProbing = true
		go func(store *cladefs.Store) {
			probeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _, err := store.ReadVersion(probeCtx, 0, 0, 0, 0, 0)
			cancel()
			supported := err == nil || (!strings.Contains(err.Error(), "does not implement ReadVersion") && !strings.Contains(err.Error(), "Unimplemented"))
			e.mu.Lock()
			e.falsimReadVerStore = store
			e.falsimReadVerOK = supported
			e.falsimReadVerProbing = false
			e.mu.Unlock()
		}(st)
	}
	return false
}

// drainFalsimWork cancels all active L0 Falsim shards and waits for shards,
// merges, and rootfs helper operations to exit before tearing down cladefsd.
// Returns a non-nil error if active operations do not drain before ctx/timeout
// so callers abort teardown instead of interrupting live snapshot/rootfs I/O (#8090).
func (e *Engine) drainFalsimWork(ctx context.Context) error {
	e.mu.Lock()
	var dones []chan struct{}
	for _, st := range e.falsimShards {
		st.mu.Lock()
		st.cancelRequested = true
		st.cancelReason = "cladefs system upgrade"
		cancel := st.cancel
		st.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		dones = append(dones, st.done)
	}
	e.mu.Unlock()

	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for _, ch := range dones {
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("drain active falsim shards cancelled: %w", ctx.Err())
		case <-deadline.C:
			return api.Errorf(api.CodeConflict, "timed out waiting for active falsim shards to stop before cladefs upgrade")
		}
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		e.mu.Lock()
		busy := len(e.falsimShards) + e.falsimMerges + e.falsimRootfsOps
		e.mu.Unlock()
		if busy == 0 {
			e.closeFalsimNBDCache()
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("drain active falsim operations cancelled (%d remaining): %w", busy, ctx.Err())
		case <-deadline.C:
			return api.Errorf(api.CodeConflict, "timed out waiting for %d active falsim operation(s) to finish before cladefs upgrade", busy)
		case <-tick.C:
		}
	}
}

// falsimVersionLocked returns the staged L0 Falsim version. Call with e.mu held.
func (e *Engine) falsimVersionLocked() string {
	if e.falsimArt.version != "" {
		return e.falsimArt.version
	}
	if e.cfg.FalsimRunner != nil {
		return "custom"
	}
	return ""
}

// falsimReservedLocked returns total memory reserved by active L0 Falsim shards
// and in-flight merge/rootfs helper operations. Call with e.mu held.
func (e *Engine) falsimReservedLocked() int64 {
	sum := e.falsimAuxMemBytes
	for _, s := range e.falsimShards {
		sum += s.memBytes
	}
	return sum
}

func (e *Engine) checkFalsimAdmissionLocked(memBytes int64) error {
	if e.closing || e.restarting || e.systemUpgrading {
		return api.Errorf(api.CodeWorkerUnreachable, "worker is draining or upgrading")
	}
	if kind, reason := e.nodeHold(); kind != "" {
		err := api.Errorf(api.CodeNodesBusy, "node %s is holding new work (%s: %s)", e.cfg.Host, kind, reason)
		err.Retryable = true
		return err
	}
	if limit := e.admitLimit(); limit > 0 {
		if e.reserved()+memBytes > limit {
			err := api.Errorf(api.CodeNodesBusy, "insufficient memory budget on node %s for L0 falsim (%d MiB requested)", e.cfg.Host, memBytes>>20)
			err.Retryable = true
			return err
		}
	}
	if e.cfg.System != nil {
		if mem, err := e.cfg.System.Meminfo(); err == nil && mem.Total > 0 {
			memUsed := e.effectiveMemUsedLocked(mem)
			physRoom := mem.Total - memUsed
			if memUsed >= int64(float64(mem.Total)*fullAt) || memBytes > physRoom {
				busy := api.Errorf(api.CodeNodesBusy, "insufficient physical memory headroom on node %s for L0 falsim (%d MiB requested, %d MiB available)", e.cfg.Host, memBytes>>20, max(int64(0), physRoom)>>20)
				busy.Retryable = true
				return busy
			}
		}
	}
	return nil
}

func (e *Engine) reserveFalsimAuxMem(memBytes int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkFalsimAdmissionLocked(memBytes); err != nil {
		return err
	}
	e.falsimAuxMemBytes += memBytes
	return nil
}

func (e *Engine) releaseFalsimAuxMem(memBytes int64) {
	e.mu.Lock()
	e.falsimAuxMemBytes = max(int64(0), e.falsimAuxMemBytes-memBytes)
	e.mu.Unlock()
}

func (e *Engine) chownForFalsim(path string) error {
	if e.cred == nil || path == "" {
		return nil
	}
	return os.Chown(path, int(e.cred.Uid), int(e.cred.Gid))
}

func (e *Engine) retireFalsimShard(key string, finalSnap *pb.WorkerFalsimShardStatus) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.falsimShards, key)
	if finalSnap == nil {
		return
	}
	if e.falsimDone == nil {
		e.falsimDone = make(map[string]*pb.WorkerFalsimShardStatus)
	}
	if _, exists := e.falsimDone[key]; !exists {
		e.falsimDoneOrder = append(e.falsimDoneOrder, key)
	}
	e.falsimDone[key] = clone(finalSnap)
	for len(e.falsimDoneOrder) > maxRetainedFalsimDone {
		oldest := e.falsimDoneOrder[0]
		e.falsimDoneOrder = e.falsimDoneOrder[1:]
		delete(e.falsimDone, oldest)
	}
}

func (e *Engine) resolveFalsimBinaries(ctx context.Context, override *pb.FalsimArtifactOverride) (falsimArtifacts, error) {
	e.mu.Lock()
	art := e.loadCachedFalsimArtifactsLocked()
	e.mu.Unlock()

	store := e.cfg.Artifacts
	if store == nil && e.cfg.Dir != "" {
		store = &ArtifactStore{WorkerDir: e.cfg.Dir}
	}
	arch := cmp.Or(e.cfg.SystemUpgradeArch, goruntime.GOARCH)

	if override != nil {
		if a := override.GetFalsim(); a != nil && strings.TrimSpace(a.GetSha256()) != "" {
			if store == nil {
				return falsimArtifacts{}, api.Errorf(api.CodeInternal, "worker has no artifact store for falsim override")
			}
			p, err := store.EnsureFalsimOverride(ctx, arch, a)
			if err != nil {
				return falsimArtifacts{}, fmt.Errorf("stage falsim override: %w", err)
			}
			art.bin = p
			art.version = cmp.Or(a.GetVersion(), "override")
		}
		if a := override.GetKernel(); a != nil && strings.TrimSpace(a.GetSha256()) != "" {
			if store == nil {
				return falsimArtifacts{}, api.Errorf(api.CodeInternal, "worker has no artifact store for falsim kernel override")
			}
			p, err := store.EnsureFalsimKernelOverride(ctx, arch, a)
			if err != nil {
				return falsimArtifacts{}, fmt.Errorf("stage falsim kernel override: %w", err)
			}
			art.kernel = p
		}
		if a := override.GetInitrd(); a != nil && strings.TrimSpace(a.GetSha256()) != "" {
			if store == nil {
				return falsimArtifacts{}, api.Errorf(api.CodeInternal, "worker has no artifact store for falsim initrd override")
			}
			p, err := store.EnsureFalsimInitrdOverride(ctx, arch, a)
			if err != nil {
				return falsimArtifacts{}, fmt.Errorf("stage falsim initrd override: %w", err)
			}
			art.initrd = p
		}
	}

	if e.cfg.FalsimRunner == nil {
		if art.bin == "" || art.kernel == "" || art.initrd == "" {
			return falsimArtifacts{}, api.Errorf(api.CodePlatformNotSupported, "managed L0 falsim artifacts (falsim, vmlinux, initrd) are not installed on this node").
				WithSuggestion("configure system.falsim / system.falsim_kernel / system.falsim_initrd via `hotbed config set` and run `hotbed system upgrade`")
		}
	}
	if e.cfg.FalsimRunner == nil && !art.supportsMounts() {
		return falsimArtifacts{}, api.Errorf(api.CodePlatformNotSupported, "Falsim v0.9.0 or later with matching kernel and initrd required; got %q", art.version).WithSuggestion("upgrade the managed bundle or use versioned v0.9.0+ overrides")
	}
	return art, nil
}

// StartWorkerFalsimShard validates, admits, and asynchronously launches a
// locked-down L0 Falsim shard on this worker.
func (e *Engine) StartWorkerFalsimShard(ctx context.Context, req *pb.WorkerStartFalsimShardRequest) (*pb.WorkerFalsimShardStatus, error) {
	runID := strings.TrimSpace(req.GetRunId())
	if runID == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "run_id is required")
	}
	if err := validateID(runID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.GetSpecJson()) == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "spec_json is required")
	}
	kind := cmp.Or(strings.TrimSpace(req.GetKind()), "explore")
	if kind != "explore" && kind != "run" && kind != "replay-repro" {
		return nil, api.Errorf(api.CodeInvalidArgs, "unknown falsim kind %q (want explore, run, or replay-repro)", kind)
	}
	shardCount := max(req.GetShardCount(), int32(1))
	shardIdx := req.GetShardIndex()
	if shardIdx < 0 || shardIdx >= shardCount {
		return nil, api.Errorf(api.CodeInvalidArgs, "shard_index %d out of range [0, %d)", shardIdx, shardCount)
	}

	// Verify host CPU compatibility before registering a shard so incompatible
	// hosts (e.g. non-x86-64-v3 CPUs) fail fast instead of spawning a doomed unit (#20827).
	if e.cfg.FalsimRunner == nil || e.cfg.FalsimL0CPUCheck != nil || e.cfg.FalsimL0CPUModelCheck != nil {
		e.mu.Lock()
		fullV3, cpuErr := e.falsimL0CPUModelLocked()
		e.mu.Unlock()
		if cpuErr != nil {
			return nil, api.Errorf(api.CodePlatformNotSupported, "host CPU cannot run L0 Falsim: %v", cpuErr)
		}
		if !fullV3 && falsimRequestRequiresFullV3(kind, req.GetSpecJson(), req.GetOptionsJson()) {
			return nil, api.Errorf(api.CodePlatformNotSupported, "node %s only supports v3-compat (lacks ERMS/PREFETCHW required by x86-64-v3 run)", e.cfg.Host).
				WithSuggestion("run on a node advertising falsim-l0-v3 (with ERMS/PREFETCHW), or pass --cpu v3-compat")
		}
	}

	// Verify managed artifacts are present (unless an override provides them)
	// without doing slow network staging before registering the cancellable shard.
	if req.GetOverride() == nil && e.cfg.FalsimRunner == nil {
		e.mu.Lock()
		art := e.loadCachedFalsimArtifactsLocked()
		e.mu.Unlock()
		if art.bin == "" || art.kernel == "" || art.initrd == "" {
			return nil, api.Errorf(api.CodePlatformNotSupported, "managed L0 falsim artifacts (falsim, vmlinux, initrd) are not installed on this node").
				WithSuggestion("configure system.falsim / system.falsim_kernel / system.falsim_initrd via `hotbed config set` and run `hotbed system upgrade`")
		}
	}
	if e.cfg.FalsimRunner == nil && falsimRequestRequiresEbpfRust(req.GetSpecJson()) {
		e.mu.Lock()
		hasBPF := e.falsimEbpfRustReadyLocked()
		e.mu.Unlock()
		if !hasBPF {
			return nil, api.Errorf(api.CodePlatformNotSupported, "node %s has no managed BPF toolchain staged for EbpfSpec::RustSource", e.cfg.Host).
				WithSuggestion("configure system.falsim_bpf_toolchain via `hotbed config set` and run `hotbed system upgrade`")
		}
	}

	memBytes := req.GetMemBytes()
	if memBytes <= 0 {
		memBytes = defaultFalsimShardMemBytes
	}

	key := shardKey(runID, shardIdx)
	nowMs := e.nowMs()

	e.mu.Lock()
	if existing, ok := e.falsimShards[key]; ok {
		e.mu.Unlock()
		return existing.snapshot(), nil
	}
	if doneSnap, ok := e.falsimDone[key]; ok {
		e.mu.Unlock()
		return clone(doneSnap), nil
	}
	if err := e.checkFalsimAdmissionLocked(memBytes); err != nil {
		e.mu.Unlock()
		return nil, err
	}

	st := &falsimShardState{
		runID:    runID,
		shardIdx: shardIdx,
		memBytes: memBytes,
		status: &pb.WorkerFalsimShardStatus{
			RunId:      runID,
			ShardIndex: shardIdx,
			State:      "running",
			StartedAt:  nowMs,
			Progress: &pb.FalsimProgress{
				Status:    "staging",
				UpdatedAt: nowMs,
			},
		},
		done: make(chan struct{}),
	}
	if e.falsimShards == nil {
		e.falsimShards = make(map[string]*falsimShardState)
	}
	e.falsimShards[key] = st
	// Snapshot initial status before spawning the background goroutine so
	// StartWorkerFalsimShard never races with fast completion.
	initial := st.snapshot()
	if !e.startBgLocked(func(bgCtx context.Context) {
		if bgCtx == nil {
			bgCtx = context.Background()
		}
		runCtx, cancel := context.WithCancel(bgCtx)
		if req.GetTimeoutSeconds() > 0 {
			runCtx, cancel = context.WithTimeout(runCtx, time.Duration(req.GetTimeoutSeconds())*time.Second)
		}
		st.mu.Lock()
		st.cancel = cancel
		alreadyCancelled := st.cancelRequested
		st.mu.Unlock()
		if alreadyCancelled {
			cancel()
		}
		e.runFalsimShard(runCtx, key, st, req, kind, shardIdx, shardCount)
	}) {
		delete(e.falsimShards, key)
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeWorkerUnreachable, "worker is shutting down")
	}
	e.mu.Unlock()

	return initial, nil
}

// GetWorkerFalsimShard returns the current or recently-completed status of a
// shard on this worker.
func (e *Engine) GetWorkerFalsimShard(_ context.Context, req *pb.WorkerGetFalsimShardRequest) (*pb.WorkerFalsimShardStatus, error) {
	key := shardKey(req.GetRunId(), req.GetShardIndex())
	e.mu.Lock()
	st, ok := e.falsimShards[key]
	doneSnap, doneOK := e.falsimDone[key]
	e.mu.Unlock()
	if ok {
		return st.snapshot(), nil
	}
	if doneOK {
		return clone(doneSnap), nil
	}
	return nil, api.Errorf(api.CodeNotFound, "falsim shard %s not found on worker %s", key, e.cfg.Host)
}

// CancelWorkerFalsimShard cancels a running L0 Falsim shard on this worker.
// Memory reservation and active accounting are held until the transient unit
// actually terminates in runFalsimShard.
func (e *Engine) CancelWorkerFalsimShard(_ context.Context, req *pb.WorkerCancelFalsimShardRequest) (*pb.WorkerFalsimShardStatus, error) {
	key := shardKey(req.GetRunId(), req.GetShardIndex())
	e.mu.Lock()
	st, ok := e.falsimShards[key]
	doneSnap, doneOK := e.falsimDone[key]
	e.mu.Unlock()
	if !ok {
		if doneOK {
			return clone(doneSnap), nil
		}
		return nil, api.Errorf(api.CodeNotFound, "falsim shard %s not found on worker %s", key, e.cfg.Host)
	}
	st.mu.Lock()
	st.cancelRequested = true
	st.cancelReason = cmp.Or(strings.TrimSpace(req.GetReason()), "cancelled")
	cancel := st.cancel
	snap := clone(st.status)
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return snap, nil
}

func (e *Engine) runFalsimShard(
	ctx context.Context,
	key string,
	st *falsimShardState,
	req *pb.WorkerStartFalsimShardRequest,
	kind string,
	shardIdx, shardCount int32,
) {
	defer func() {
		st.mu.Lock()
		cancel := st.cancel
		finalSnap := clone(st.status)
		st.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		e.retireFalsimShard(key, finalSnap)
		close(st.done)
	}()

	// Stage any per-run overrides under runCtx so cancellation immediately aborts staging (#8060).
	art, err := e.resolveFalsimBinaries(ctx, req.GetOverride())
	if err != nil {
		state := "failed"
		if ctx.Err() != nil {
			state = "cancelled"
		}
		e.finishFalsimShard(st, state, nil, "", err)
		return
	}

	baseDir := filepath.Join(cmp.Or(e.cfg.Dir, os.TempDir()), "falsim-runs")
	runDir := filepath.Join(baseDir, fmt.Sprintf("%s-s%d", req.GetRunId(), shardIdx))
	_ = os.RemoveAll(runDir)
	homeDir := filepath.Join(runDir, "home")
	outDir := filepath.Join(runDir, "out")
	tmpDir := filepath.Join(runDir, "tmp")
	nbdDir := filepath.Join(runDir, "nbd")
	var extraNBDCleanup string
	var extraRWPaths []string
	var noPrivateTmp bool
	if len(filepath.Join(nbdDir, "r99.nbd")) > 95 {
		shortRoot := "/run"
		if fi, err := os.Stat(shortRoot); err != nil || !fi.IsDir() {
			shortRoot = os.TempDir()
		}
		shortDir, serr := os.MkdirTemp(shortRoot, "hbf-")
		if serr != nil {
			shortDir, serr = os.MkdirTemp(os.TempDir(), "hbf-")
			if serr != nil {
				e.finishFalsimShard(st, "failed", nil, "", fmt.Errorf("create short nbd dir: %w", serr))
				return
			}
			noPrivateTmp = true
		} else if shortRoot != "/run" {
			noPrivateTmp = true
		}
		nbdDir = shortDir
		extraNBDCleanup = shortDir
		extraRWPaths = append(extraRWPaths, shortDir)
		defer func() { _ = os.RemoveAll(extraNBDCleanup) }()
	}

	for _, d := range []string{runDir, homeDir, outDir, tmpDir, nbdDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			e.finishFalsimShard(st, "failed", nil, "", fmt.Errorf("mkdir %s: %w", d, err))
			return
		}
		if err := e.chownForFalsim(d); err != nil {
			e.finishFalsimShard(st, "failed", nil, "", fmt.Errorf("chown %s: %w", d, err))
			return
		}
	}
	defer func() { _ = os.RemoveAll(runDir) }()

	// Share a bounded persistent warm-root cache, a stable FALSIM_DISK_DIR, and
	// a persistent eBPF compiled-object cache across runs so Falsim's BLAKE3
	// warm-root key and RustSource eBPF cache hit across distinct run IDs while
	// keeping clusters/ recordings and locks isolated per run (#8232, #8233, #8236).
	var warmCacheDir, diskScratchDir, ebpfCacheDir string
	if e.cfg.Dir != "" {
		warmCacheDir = filepath.Join(e.cfg.Dir, "falsim-warm-cache")
		diskScratchDir = filepath.Join(e.cfg.Dir, "falsim-disks")
		ebpfCacheDir = filepath.Join(e.cfg.Dir, "falsim-ebpf-cache")
		homeCacheDir := filepath.Join(homeDir, "cache")
		for _, d := range []string{warmCacheDir, diskScratchDir, ebpfCacheDir, homeCacheDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				e.finishFalsimShard(st, "failed", nil, "", fmt.Errorf("mkdir persistent falsim dir %s: %w", d, err))
				return
			}
			if err := e.chownForFalsim(d); err != nil {
				e.finishFalsimShard(st, "failed", nil, "", fmt.Errorf("chown persistent falsim dir %s: %w", d, err))
				return
			}
		}
		warmLink := filepath.Join(homeCacheDir, "warm-roots")
		if err := os.Symlink(warmCacheDir, warmLink); err != nil {
			e.finishFalsimShard(st, "failed", nil, "", fmt.Errorf("symlink warm-root cache %s -> %s: %w", warmLink, warmCacheDir, err))
			return
		}
		extraRWPaths = append(extraRWPaths, warmCacheDir, diskScratchDir, ebpfCacheDir)
	}

	if warmCacheDir != "" {
		e.falsimWarmMu.RLock()
		defer func() {
			e.falsimWarmMu.RUnlock()
			if e.falsimWarmMu.TryLock() {
				pruneFalsimWarmCache(warmCacheDir, defaultFalsimWarmCacheMaxBytes)
				pruneFalsimWarmCache(filepath.Join(e.cfg.Dir, "falsim-mounts"), defaultFalsimWarmCacheMaxBytes)
				pruneFalsimEbpfCache(ebpfCacheDir, defaultFalsimEbpfCacheMaxBytes)
				e.falsimWarmMu.Unlock()
			}
		}()
	}
	// Resolve cladefs-snap:// rootfs references in spec_json into per-run
	// read-only NBD Unix sockets backed by host cladefsd.ReadVersion.
	rewrittenSpec, nbdServers, inputs, err := e.prepareFalsimSpecAndNBD(ctx, req.GetSpecJson(), req.GetResolvedRootfs(), nbdDir)
	defer func() {
		for _, srv := range nbdServers {
			_ = srv.Close()
		}
	}()
	if err != nil {
		e.finishFalsimShard(st, "failed", nil, "", err)
		return
	}

	specPath := filepath.Join(runDir, "spec.json")
	if err := os.WriteFile(specPath, rewrittenSpec, 0o644); err != nil {
		e.finishFalsimShard(st, "failed", nil, "", fmt.Errorf("write spec.json: %w", err))
		return
	}
	_ = e.chownForFalsim(specPath)

	var knownProbesPath string
	if len(req.GetKnownProbes()) > 0 {
		kb, _ := json.Marshal(req.GetKnownProbes())
		knownProbesPath = filepath.Join(runDir, "known-probes.json")
		if err := os.WriteFile(knownProbesPath, kb, 0o644); err != nil {
			e.finishFalsimShard(st, "failed", nil, "", fmt.Errorf("write known-probes.json: %w", err))
			return
		}
		_ = e.chownForFalsim(knownProbesPath)
	}

	reportPath := filepath.Join(outDir, "report.json")
	htmlPath := filepath.Join(outDir, "report.html")
	reproPath := filepath.Join(outDir, "repro.json")
	covPath := filepath.Join(outDir, "coverage.json")

	argv, err := buildFalsimArgv(kind, specPath, req.GetOptionsJson(), falsimArgPaths{
		reportOut:       reportPath,
		reportHTML:      htmlPath,
		reproOut:        reproPath,
		coverageOut:     covPath,
		knownProbesFile: knownProbesPath,
		wantReportHTML:  req.GetWantReportHtml(),
		wantRepro:       req.GetWantRepro(),
		shardIdx:        shardIdx,
		shardCount:      shardCount,
		cpus:            req.GetCpus(),
	})
	if err != nil {
		e.finishFalsimShard(st, "failed", nil, "", err)
		return
	}

	e.mu.Lock()
	bpfToolchainDir := e.loadCachedFalsimBPFToolchainLocked()
	e.mu.Unlock()

	var extraROPaths []string
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"FALSIM_HOME=" + homeDir,
		"FALSIM_KERNEL=" + art.kernel,
		"FALSIM_INITRD=" + art.initrd,
		"FALSIM_BIN=" + art.bin,
		"TMPDIR=" + tmpDir,
	}
	if len(inputs.digests) > 0 {
		digests, _ := json.Marshal(inputs.digests)
		env = append(env, "FALSIM_SOURCE_DIGESTS="+string(digests))
	}
	if diskScratchDir != "" {
		env = append(env, "FALSIM_DISK_DIR="+diskScratchDir)
	}
	if bpfToolchainDir != "" {
		extraROPaths = append(extraROPaths, bpfToolchainDir)
		env = append(env, "FALSIM_BPF_TOOLCHAIN_DIR="+bpfToolchainDir)
		vendorDir := filepath.Join(bpfToolchainDir, "vendor")
		if fi, serr := os.Stat(vendorDir); serr == nil && fi.IsDir() {
			env = append(env, "FALSIM_BPF_VENDOR_DIR="+vendorDir)
		}
	}
	if ebpfCacheDir != "" {
		env = append(env, "FALSIM_EBPF_CACHE_DIR="+ebpfCacheDir)
	}

	var lastPush time.Time
	onProgress := func(p *pb.FalsimProgress) {
		if p == nil {
			return
		}
		p.UpdatedAt = e.nowMs()
		st.mu.Lock()
		st.status.Progress = clone(p)
		snap := clone(st.status)
		st.mu.Unlock()
		if time.Since(lastPush) >= time.Second {
			lastPush = time.Now()
			e.pushFalsimShardStatus(snap, false)
		}
	}

	runner := e.cfg.FalsimRunner
	if runner == nil {
		runner = systemdFalsimRunner{}
	}
	artifactsDir := ""
	if e.cfg.Dir != "" {
		artifactsDir = filepath.Join(e.cfg.Dir, "artifacts")
	}
	stdoutPath := ""
	if kind == "run" || kind == "replay-repro" {
		stdoutPath = reportPath
	}
	unitName := fmt.Sprintf("hotbed-falsim-%s-s%d", req.GetRunId(), shardIdx)
	runErr := runner.Run(ctx, FalsimRunSpec{
		UnitName:     unitName,
		Slice:        cmp.Or(e.cfg.Slice, unit.DefaultSlice),
		Binary:       art.bin,
		Argv:         argv,
		Env:          env,
		RunDir:       runDir,
		ArtifactsDir: artifactsDir,
		ExtraROPaths: extraROPaths,
		ExtraRWPaths: extraRWPaths,
		MountTrees:   inputs.trees,
		NoPrivateTmp: noPrivateTmp,
		StdoutPath:   stdoutPath,
		User:         e.cfg.User,
		MemHighBytes: st.memBytes,
		MemMaxBytes:  st.memBytes + (st.memBytes / 4),
		CPUWeight:    100,
		OnProgress:   onProgress,
	})
	// Archive produced artifacts (report.json, report.html, repro.json,
	// coverage.json, and any failure recordings in FALSIM_HOME/clusters/) even
	// when falsim exited non-zero (e.g. exit 1 when a bug was found!).
	prefix := ""
	if shardCount > 1 {
		prefix = fmt.Sprintf("shard-%d-", shardIdx)
	}
	var artifacts []*pb.FalsimArtifact
	var summaryJSON string
	var uploadErr error
	uploadOne := func(name, contentType string, data []byte) {
		a, uerr := e.uploadFalsimArtifact(req.GetArtifactUploadBaseUrl(), req.GetArtifactToken(), prefix+name, contentType, data)
		if uerr != nil {
			slog.Warn("upload falsim artifact failed", "run", req.GetRunId(), "shard", shardIdx, "name", prefix+name, "err", uerr)
			if uploadErr == nil {
				uploadErr = uerr
			}
			return
		}
		if a != nil {
			artifacts = append(artifacts, a)
		}
	}
	var hasHTML, hasCov bool
	var rawReport []byte
	if b, rerr := os.ReadFile(reportPath); rerr == nil && len(b) > 0 {
		rawReport = b
		summaryJSON = extractFalsimReportSummary(rawReport)
		uploadOne("report.json", "application/json", rawReport)
	}
	if rawHTML, rerr := os.ReadFile(htmlPath); rerr == nil && len(rawHTML) > 0 {
		hasHTML = true
		uploadOne("report.html", "text/html; charset=utf-8", rawHTML)
	}
	if rawRepro, rerr := os.ReadFile(reproPath); rerr == nil && len(rawRepro) > 0 {
		// Restore immutable cladefs-snap://<id> references in repro.json so the
		// archived reproducer remains portable after ephemeral NBD sockets close (#8089).
		rawRepro = rewriteReproSnapshotRefs(rawRepro, inputs.restore)
		uploadOne("repro.json", "application/json", rawRepro)
	}
	if rawCov, rerr := os.ReadFile(covPath); rerr == nil && len(rawCov) > 0 {
		hasCov = true
		uploadOne("coverage.json", "application/json", rawCov)
	}
	if recBytes, rerr := archiveFailureRecordings(filepath.Join(homeDir, "clusters")); rerr == nil && len(recBytes) > 0 {
		uploadOne("recordings.tar.zst", "application/zstd", recBytes)
	}

	st.mu.Lock()
	cancelReq := st.cancelRequested
	cancelReason := st.cancelReason
	st.mu.Unlock()
	if cancelReq {
		e.finishFalsimShard(st, "cancelled", artifacts, summaryJSON, errors.New(cmp.Or(cancelReason, "cancelled")))
		return
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			e.finishFalsimShard(st, "failed", artifacts, summaryJSON, fmt.Errorf("wall timeout exceeded: %w", ctx.Err()))
			return
		}
		e.finishFalsimShard(st, "cancelled", artifacts, summaryJSON, ctx.Err())
		return
	}
	if uploadErr != nil {
		e.finishFalsimShard(st, "failed", artifacts, summaryJSON, fmt.Errorf("artifact upload failed: %w", uploadErr))
		return
	}
	if runErr != nil {
		var ee *exec.ExitError
		if summaryJSON != "" && errors.As(runErr, &ee) && ee.ExitCode() == 1 {
			if errMsg := reportExecutionError(rawReport); errMsg != "" {
				e.finishFalsimShard(st, "failed", artifacts, summaryJSON, errors.New(errMsg))
				return
			}
		} else {
			e.finishFalsimShard(st, "failed", artifacts, summaryJSON, runErr)
			return
		}
	}
	if summaryJSON == "" {
		e.finishFalsimShard(st, "failed", artifacts, "", errors.New("falsim exited without producing a valid report.json"))
		return
	}
	if req.GetWantReportHtml() && !hasHTML {
		e.finishFalsimShard(st, "failed", artifacts, summaryJSON, errors.New("falsim did not produce requested report.html"))
		return
	}
	if shardCount > 1 && !hasCov {
		e.finishFalsimShard(st, "failed", artifacts, summaryJSON, errors.New("multi-shard falsim run did not produce required coverage.json"))
		return
	}
	e.finishFalsimShard(st, "completed", artifacts, summaryJSON, nil)
}

func (e *Engine) finishFalsimShard(st *falsimShardState, state string, artifacts []*pb.FalsimArtifact, summaryJSON string, err error) {
	st.mu.Lock()
	st.status.State = state
	st.status.Artifacts = artifacts
	st.status.SummaryJson = summaryJSON
	if err != nil {
		st.status.Error = err.Error()
	} else {
		st.status.Error = ""
	}
	st.status.FinishedAt = e.nowMs()
	snap := clone(st.status)
	st.mu.Unlock()
	e.pushFalsimShardStatus(snap, true)
}

func (e *Engine) pushFalsimShardStatus(st *pb.WorkerFalsimShardStatus, terminal bool) {
	if e.cfg.FalsimClient == nil || st == nil {
		return
	}
	backoffs := []time.Duration{0}
	if terminal {
		backoffs = []time.Duration{0, 250 * time.Millisecond, 1 * time.Second, 3 * time.Second, 8 * time.Second}
	}
	for i, delay := range backoffs {
		if delay > 0 {
			time.Sleep(delay)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, err := e.cfg.FalsimClient.ReportFalsimShardStatus(ctx, &pb.ReportFalsimShardStatusRequest{Status: st})
		cancel()
		if err == nil {
			return
		}
		if i == len(backoffs)-1 {
			slog.Warn("report falsim shard status failed", "run", st.GetRunId(), "shard", st.GetShardIndex(), "terminal", terminal, "err", err)
		}
	}
}

// MergeWorkerFalsimReports downloads shard reports/coverages/repros from R2,
// runs managed `falsim merge-reports` in a private scratch dir, and
// uploads the merged report.json / report.html / repro.json back to R2.
func (e *Engine) MergeWorkerFalsimReports(ctx context.Context, req *pb.WorkerMergeFalsimReportsRequest) (*pb.WorkerMergeFalsimReportsResponse, error) {
	if req.GetRunId() == "" || len(req.GetShardReportNames()) == 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "run_id and shard_report_names are required")
	}
	art, err := e.resolveFalsimBinaries(ctx, req.GetOverride())
	if err != nil {
		return nil, err
	}
	if err := e.reserveFalsimAuxMem(falsimMergeMemReserveBytes); err != nil {
		return nil, err
	}
	defer e.releaseFalsimAuxMem(falsimMergeMemReserveBytes)

	e.mu.Lock()
	e.falsimMerges++
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.falsimMerges--
		e.mu.Unlock()
	}()

	workDir, err := os.MkdirTemp(cmp.Or(e.cfg.Dir, os.TempDir()), "falsim-merge-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	if err := os.Chmod(workDir, 0o750); err != nil {
		return nil, err
	}
	if err := e.chownForFalsim(workDir); err != nil {
		return nil, fmt.Errorf("chown merge dir: %w", err)
	}
	mergeHome := filepath.Join(workDir, "home")
	if err := os.MkdirAll(mergeHome, 0o750); err != nil {
		return nil, err
	}
	if err := e.chownForFalsim(mergeHome); err != nil {
		return nil, fmt.Errorf("chown merge home: %w", err)
	}

	download := func(name string) (string, error) {
		raw, err := e.downloadFalsimArtifact(ctx, req.GetArtifactBaseUrl(), req.GetArtifactToken(), name)
		if err != nil {
			return "", err
		}
		p := filepath.Join(workDir, filepath.Base(name))
		if err := os.WriteFile(p, raw, 0o640); err != nil {
			return "", err
		}
		if err := e.chownForFalsim(p); err != nil {
			return "", err
		}
		return p, nil
	}

	argv := []string{"merge-reports"}
	for _, name := range req.GetShardReportNames() {
		p, err := download(name)
		if err != nil {
			return nil, fmt.Errorf("download shard report %s: %w", name, err)
		}
		argv = append(argv, p)
	}
	for _, name := range req.GetShardCoverageNames() {
		p, err := download(name)
		if err != nil {
			return nil, fmt.Errorf("download shard coverage %s: %w", name, err)
		}
		argv = append(argv, "--coverage", p)
	}
	for _, name := range req.GetShardReproNames() {
		p, err := download(name)
		if err != nil {
			return nil, fmt.Errorf("download shard repro %s: %w", name, err)
		}
		argv = append(argv, "--repro", p)
	}

	mergedReport := filepath.Join(workDir, "report.json")
	mergedHTML := filepath.Join(workDir, "report.html")
	mergedRepro := filepath.Join(workDir, "repro.json")
	argv = append(argv, "-o", mergedReport)
	if req.GetWantReportHtml() {
		argv = append(argv, "--report-html", mergedHTML)
	}
	if req.GetWantRepro() {
		argv = append(argv, "--repro-out", mergedRepro)
	}

	runner := e.cfg.FalsimRunner
	if runner == nil {
		runner = systemdFalsimRunner{}
	}
	artifactsDir := ""
	if e.cfg.Dir != "" {
		artifactsDir = filepath.Join(e.cfg.Dir, "artifacts")
	}
	mergeErr := runner.Run(ctx, FalsimRunSpec{
		UnitName:     fmt.Sprintf("hotbed-falsim-merge-%s", req.GetRunId()),
		Slice:        cmp.Or(e.cfg.Slice, unit.DefaultSlice),
		Binary:       art.bin,
		Argv:         argv,
		Env:          []string{"PATH=/usr/local/bin:/usr/bin:/bin", "FALSIM_HOME=" + mergeHome},
		RunDir:       workDir,
		ArtifactsDir: artifactsDir,
		User:         e.cfg.User,
		MemHighBytes: 1 << 30,
		MemMaxBytes:  falsimMergeMemReserveBytes,
		CPUWeight:    100,
	})
	// `falsim merge-reports` exits 1 when the merged report contains a
	// discovered bug (mirroring `explore` exit 1). Inspect the merged report
	// before failing so callers always receive the merged report, HTML & repro (#8059).
	var artifacts []*pb.FalsimArtifact
	rawReport, readErr := os.ReadFile(mergedReport)
	summary := ""
	if readErr == nil && len(rawReport) > 0 {
		summary = extractFalsimReportSummary(rawReport)
	}
	if mergeErr != nil {
		var ee *exec.ExitError
		if !(summary != "" && errors.As(mergeErr, &ee) && ee.ExitCode() == 1) {
			return nil, fmt.Errorf("merge falsim reports: %w", mergeErr)
		}
	}
	if readErr != nil || len(rawReport) == 0 {
		return nil, fmt.Errorf("merge-reports did not produce report.json: %w", readErr)
	}
	if summary == "" {
		return nil, errors.New("merge-reports produced invalid report.json")
	}
	mergeExecErr := ""
	if mergeErr != nil {
		mergeExecErr = reportExecutionError(rawReport)
	}
	a, err := e.uploadFalsimArtifact(req.GetArtifactBaseUrl(), req.GetArtifactToken(), "report.json", "application/json", rawReport)
	if err != nil {
		return nil, fmt.Errorf("upload merged report.json: %w", err)
	}
	if a != nil {
		artifacts = append(artifacts, a)
	}
	if req.GetWantReportHtml() {
		rawHTML, err := os.ReadFile(mergedHTML)
		if err != nil || len(rawHTML) == 0 {
			return nil, fmt.Errorf("merge-reports did not produce requested report.html: %w", err)
		}
		a, err := e.uploadFalsimArtifact(req.GetArtifactBaseUrl(), req.GetArtifactToken(), "report.html", "text/html; charset=utf-8", rawHTML)
		if err != nil {
			return nil, fmt.Errorf("upload merged report.html: %w", err)
		}
		if a != nil {
			artifacts = append(artifacts, a)
		}
	}
	if rawRepro, rerr := os.ReadFile(mergedRepro); rerr == nil && len(rawRepro) > 0 {
		a, err := e.uploadFalsimArtifact(req.GetArtifactBaseUrl(), req.GetArtifactToken(), "repro.json", "application/json", rawRepro)
		if err != nil {
			return nil, fmt.Errorf("upload merged repro.json: %w", err)
		}
		if a != nil {
			artifacts = append(artifacts, a)
		}
	}
	return &pb.WorkerMergeFalsimReportsResponse{
		Artifacts:   artifacts,
		SummaryJson: summary,
		Error:       mergeExecErr,
	}, nil
}

// prepareFalsimSpecAndNBD resolves mounts and scans nodes[*].root for "cladefs-snap://"
// references, starts a per-snapshot read-only NBD Unix socket server backed by
// host cladefsd.ReadVersion, rewrites node.root to "nbd+unix://<sock>", and
// sets node.root_hash. Plain file/URL rootfs inputs are passed through unchanged.
func (e *Engine) prepareFalsimSpecAndNBD(
	ctx context.Context,
	specJSON string,
	resolved []*pb.ResolvedFalsimRootfs,
	nbdDir string,
) ([]byte, []*nbd.Server, *falsimInputs, error) {
	dec := json.NewDecoder(strings.NewReader(specJSON))
	dec.UseNumber()
	var spec map[string]any
	if err := dec.Decode(&spec); err != nil {
		return nil, nil, nil, api.Errorf(api.CodeInvalidArgs, "invalid spec_json: %v", err)
	}
	byRef := make(map[string]*pb.ResolvedFalsimRootfs, len(resolved))
	for _, r := range resolved {
		byRef[r.GetRootRef()] = r
	}

	// Support both top-level ClusterSpecFile ("nodes") and MinimizedReproducer ("spec.nodes") (#8128).
	var nodeLists [][]any
	if topNodes, ok := spec["nodes"].([]any); ok {
		nodeLists = append(nodeLists, topNodes)
	}
	if nestedSpec, ok := spec["spec"].(map[string]any); ok {
		if nestedNodes, ok := nestedSpec["nodes"].([]any); ok {
			nodeLists = append(nodeLists, nestedNodes)
		}
	}
	serversByRef := make(map[string]string)
	inputs := &falsimInputs{trees: make(map[string]string), restore: make(map[string]string), digests: make(map[string]string)}
	var servers []*nbd.Server
	cleanup := func() {
		for _, s := range servers {
			_ = s.Close()
		}
	}

	uid, gid := -1, -1
	if e.cred != nil {
		uid, gid = int(e.cred.Uid), int(e.cred.Gid)
	}

	for _, nodesAny := range nodeLists {
		for _, nAny := range nodesAny {
			node, ok := nAny.(map[string]any)
			if !ok {
				continue
			}
			if err := e.resolveFalsimMounts(ctx, node, byRef, inputs); err != nil {
				cleanup()
				return nil, nil, nil, fmt.Errorf("resolve Falsim mount: %w", err)
			}
			rootVal, _ := node["root"].(string)
			if !strings.HasPrefix(rootVal, "cladefs-snap://") {
				continue
			}
			res, ok := byRef[rootVal]
			if !ok || res.GetCell() == nil {
				cleanup()
				return nil, nil, nil, api.Errorf(api.CodeInvalidArgs, "unresolved rootfs snapshot reference %q", rootVal)
			}
			sockURI, already := serversByRef[rootVal]
			if !already {
				c := res.GetCell()
				rawReader, err := e.falsimSnapshotReader(ctx, res)
				if err != nil {
					cleanup()
					return nil, nil, nil, fmt.Errorf("open cladefs snapshot %s: %w", rootVal, err)
				}
				scope := fmt.Sprintf("%d/%d@%d", c.GetTenant(), c.GetCell(), c.GetVersion())
				cached := e.falsimNBDCacheFor(scope, rawReader)
				srv, err := nbd.NewServer(nbd.Export{Name: "", Reader: cached})
				if err != nil {
					cleanup()
					return nil, nil, nil, err
				}
				sockPath := filepath.Join(nbdDir, fmt.Sprintf("r%d.nbd", len(servers)))
				if err := srv.ListenUnix(sockPath, uid, gid, 0o600); err != nil {
					cleanup()
					return nil, nil, nil, err
				}
				servers = append(servers, srv)
				sockURI = "nbd+unix://" + sockPath
				serversByRef[rootVal] = sockURI
				inputs.restore[sockURI] = rootVal
			}
			node["root"] = sockURI
			if res.GetRootHash() != "" {
				if existing, _ := node["root_hash"].(string); existing != "" && existing != res.GetRootHash() {
					cleanup()
					return nil, nil, nil, api.Errorf(api.CodeInvalidArgs, "node root_hash %q does not match resolved snapshot %s (%q)", existing, rootVal, res.GetRootHash())
				}
				node["root_hash"] = res.GetRootHash()
			}
		}
	}

	out, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	return out, servers, inputs, nil
}

// rewriteReproSnapshotRefs replaces worker cache paths and ephemeral NBD URIs
// inside repro.json with their original immutable cladefs-snap://<id> references
// so archived reproducers stay replayable after the run directory is wiped (#8089).
func rewriteReproSnapshotRefs(raw []byte, restoreRefs map[string]string) []byte {
	if len(raw) == 0 || len(restoreRefs) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return raw
	}
	changed := false
	var rewrite func(v any) any
	rewrite = func(v any) any {
		switch x := v.(type) {
		case string:
			if snap, ok := restoreRefs[x]; ok {
				changed = true
				return snap
			}
			return x
		case []any:
			for i, item := range x {
				x[i] = rewrite(item)
			}
			return x
		case map[string]any:
			for k, val := range x {
				x[k] = rewrite(val)
			}
			return x
		default:
			return v
		}
	}
	doc = rewrite(doc)
	// Falsim archives the original spec again as a JSON string. Apply the
	// same substitutions there without rounding 64-bit seeds or rewriting argv.
	if repro, ok := doc.(map[string]any); ok {
		if source, ok := repro["spec_source"].(string); ok {
			dec := json.NewDecoder(strings.NewReader(source))
			dec.UseNumber()
			var embedded map[string]any
			if dec.Decode(&embedded) == nil {
				if b, err := json.Marshal(rewrite(embedded)); err == nil {
					repro["spec_source"] = string(b)
				}
			}
		}
	}
	if !changed {
		return raw
	}
	rewritten, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return raw
	}
	return rewritten
}

// reportExecutionError returns a non-empty diagnostic message when a Falsim
// report represents an execution/infrastructure error (e.g. verdict=="error"
// or aborted_reason with zero failed branches) rather than a discovered bug (#8088).
func reportExecutionError(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var full map[string]any
	if err := dec.Decode(&full); err != nil {
		return ""
	}
	if v, _ := full["verdict"].(string); strings.EqualFold(v, "error") {
		if msg, _ := full["error"].(string); msg != "" {
			return "falsim execution error: " + msg
		}
		return "falsim execution error (verdict=error)"
	}
	if vm, ok := full["verdict"].(map[string]any); ok {
		if state, _ := vm["state"].(string); strings.EqualFold(state, "error") {
			return "falsim execution error (verdict=error)"
		}
	}
	if ar, _ := full["aborted_reason"].(string); ar != "" {
		failedCount := int64(0)
		if n, ok := full["failed"].(json.Number); ok {
			failedCount, _ = n.Int64()
		}
		if failedCount == 0 {
			return "falsim aborted: " + ar
		}
	}
	return ""
}

type falsimArgPaths struct {
	reportOut       string
	reportHTML      string
	reproOut        string
	coverageOut     string
	knownProbesFile string
	wantReportHTML  bool
	wantRepro       bool
	shardIdx        int32
	shardCount      int32
	cpus            int32
}

type falsimDiskFaults struct {
	ReadLatencyUs          uint64 `json:"read_latency_us"`
	WriteLatencyUs         uint64 `json:"write_latency_us"`
	FlushLatencyUs         uint64 `json:"flush_latency_us"`
	JitterUs               uint64 `json:"jitter_us"`
	PartialFlushOnCrashPPM uint32 `json:"partial_flush_on_crash_ppm"`
	TornWriteOnCrashPPM    uint32 `json:"torn_write_on_crash_ppm"`
	IOErrorPPM             uint32 `json:"io_error_ppm"`
	ArmAfterMount          bool   `json:"arm_after_mount"`
	FailWritesOnly         bool   `json:"fail_writes_only"`
}

type falsimExploreOptions struct {
	Mode                     string            `json:"mode"`
	Branches                 *int              `json:"branches"`
	TimeBudgetMs             *int64            `json:"time_budget_ms"`
	SampleMs                 *int64            `json:"sample_ms"`
	EdgeBuckets              string            `json:"edge_buckets"`
	Sancov                   string            `json:"sancov"`
	SancovNodes              []string          `json:"sancov_nodes"`
	WarmMs                   *int64            `json:"warm_ms"`
	WarmUntilSignal          string            `json:"warm_until_signal"`
	QuiesceMs                *int64            `json:"quiesce_ms"`
	WarmCache                *bool             `json:"warm_cache"`
	Seed                     *uint64           `json:"seed"`
	Jobs                     *int              `json:"jobs"`
	Epoch                    *uint64           `json:"epoch"`
	MemMiB                   *int              `json:"mem_mib"`
	Cores                    *int              `json:"cores"`
	MaxVirtualMs             *int64            `json:"max_virtual_ms"`
	NemesisEnabled           bool              `json:"nemesis_enabled"`
	Nemesis                  bool              `json:"nemesis"`
	Buggify                  bool              `json:"buggify"`
	JitterMs                 *int64            `json:"jitter_ms"`
	JitterUs                 *int64            `json:"jitter_us"`
	DiskFaults               *falsimDiskFaults `json:"disk_faults"`
	TriggerProbes            []string          `json:"trigger_probes"`
	All                      bool              `json:"all"`
	MaxFailureGroups         *int              `json:"max_failure_groups"`
	AbortOnSystematicFailure *bool             `json:"abort_on_systematic_failure"`
	StrictProperties         bool              `json:"strict_properties"`
	EdgePausePPM             *int              `json:"edge_pause_ppm"`
	EdgePauseMode            string            `json:"edge_pause_mode"`
	SchedFuzzPPM             *uint32           `json:"sched_fuzz_ppm"`
	RecordFailure            bool              `json:"record_failure"`
	RecordMaxGroups          *int              `json:"record_max_groups"`
	Minimize                 bool              `json:"minimize"`
	MinimizeMaxTrials        *int              `json:"minimize_max_trials"`
	MinimizeBudgetMs         *int64            `json:"minimize_budget_ms"`
	WallTimeoutMs            *int64            `json:"wall_timeout_ms"`
	Schedule                 *uint64           `json:"schedule"`
	Record                   bool              `json:"record"`
}

func buildFalsimArgv(kind, specPath, optionsJSON string, p falsimArgPaths) ([]string, error) {
	var opt falsimExploreOptions
	if strings.TrimSpace(optionsJSON) != "" {
		if err := json.Unmarshal([]byte(optionsJSON), &opt); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "invalid options_json: %v", err)
		}
	}
	if kind == "replay-repro" {
		argv := []string{"replay-repro", specPath, "--json"}
		if opt.Record {
			argv = append(argv, "--record")
		}
		if opt.WallTimeoutMs != nil && *opt.WallTimeoutMs > 0 {
			secs := max((*opt.WallTimeoutMs+999)/1000, 1)
			argv = append(argv, "--timeout", strconv.FormatInt(secs, 10))
		}
		return argv, nil
	}
	nemesis := opt.NemesisEnabled || opt.Nemesis
	if kind == "run" {
		argv := []string{"run", specPath, "--json"}
		if opt.Seed != nil {
			argv = append(argv, "--seed", strconv.FormatUint(*opt.Seed, 10))
		}
		if opt.Schedule != nil {
			argv = append(argv, "--schedule", strconv.FormatUint(*opt.Schedule, 10))
		}
		if opt.Epoch != nil {
			argv = append(argv, "--epoch", strconv.FormatUint(*opt.Epoch, 10))
		}
		if opt.MemMiB != nil && *opt.MemMiB > 0 {
			argv = append(argv, "--mem", strconv.Itoa(*opt.MemMiB))
		}
		if opt.Cores != nil && *opt.Cores > 0 {
			argv = append(argv, "--cores", strconv.Itoa(*opt.Cores))
		}
		if opt.MaxVirtualMs != nil {
			argv = append(argv, "--max-virtual-ms", strconv.FormatInt(*opt.MaxVirtualMs, 10))
		}
		if opt.WallTimeoutMs != nil && *opt.WallTimeoutMs > 0 {
			secs := max((*opt.WallTimeoutMs+999)/1000, 1)
			argv = append(argv, "--timeout", strconv.FormatInt(secs, 10))
		}
		if nemesis {
			argv = append(argv, "--nemesis")
		}
		if opt.Buggify {
			argv = append(argv, "--buggify")
		}
		return argv, nil
	}

	argv := []string{"--progress", "json", "explore", specPath, "--report-out", p.reportOut}
	if opt.Mode != "" {
		argv = append(argv, "--mode", opt.Mode)
	}
	if opt.Branches != nil {
		argv = append(argv, "--branches", strconv.Itoa(*opt.Branches))
	}
	if opt.TimeBudgetMs != nil && *opt.TimeBudgetMs > 0 {
		secs := max((*opt.TimeBudgetMs+999)/1000, 1)
		argv = append(argv, "--time-budget", strconv.FormatInt(secs, 10))
	}
	if opt.SampleMs != nil {
		argv = append(argv, "--sample-ms", strconv.FormatInt(*opt.SampleMs, 10))
	}
	if opt.EdgeBuckets != "" {
		argv = append(argv, "--edge-buckets", opt.EdgeBuckets)
	}
	if len(opt.SancovNodes) > 0 {
		for _, n := range opt.SancovNodes {
			argv = append(argv, "--sancov-node", n)
		}
	} else if opt.Sancov != "" {
		argv = append(argv, "--sancov", opt.Sancov)
	}
	if opt.WarmUntilSignal != "" {
		argv = append(argv, "--warm-until-signal", opt.WarmUntilSignal)
	} else if opt.WarmMs != nil {
		argv = append(argv, "--warm-ms", strconv.FormatInt(*opt.WarmMs, 10))
	}
	if opt.QuiesceMs != nil && *opt.QuiesceMs > 0 {
		argv = append(argv, "--quiesce-ms", strconv.FormatInt(*opt.QuiesceMs, 10))
	}
	if opt.WarmCache != nil && !*opt.WarmCache {
		argv = append(argv, "--no-warm-cache")
	}
	if opt.Seed != nil {
		argv = append(argv, "--seed", strconv.FormatUint(*opt.Seed, 10))
	}
	if opt.Epoch != nil {
		argv = append(argv, "--epoch", strconv.FormatUint(*opt.Epoch, 10))
	}
	if opt.MemMiB != nil && *opt.MemMiB > 0 {
		argv = append(argv, "--mem", strconv.Itoa(*opt.MemMiB))
	}
	if opt.Cores != nil && *opt.Cores > 0 {
		argv = append(argv, "--cores", strconv.Itoa(*opt.Cores))
	}
	if opt.MaxVirtualMs != nil && *opt.MaxVirtualMs > 0 {
		argv = append(argv, "--max-virtual-ms", strconv.FormatInt(*opt.MaxVirtualMs, 10))
	}
	if opt.JitterMs != nil {
		argv = append(argv, "--jitter-ms", strconv.FormatInt(*opt.JitterMs, 10))
	}
	if opt.JitterUs != nil {
		argv = append(argv, "--jitter-us", strconv.FormatInt(*opt.JitterUs, 10))
	}
	if df := opt.DiskFaults; df != nil {
		if df.ReadLatencyUs > 0 {
			argv = append(argv, "--disk-read-latency-us", strconv.FormatUint(df.ReadLatencyUs, 10))
		}
		if df.WriteLatencyUs > 0 {
			argv = append(argv, "--disk-write-latency-us", strconv.FormatUint(df.WriteLatencyUs, 10))
		}
		if df.FlushLatencyUs > 0 {
			argv = append(argv, "--disk-flush-latency-us", strconv.FormatUint(df.FlushLatencyUs, 10))
		}
		if df.JitterUs > 0 {
			argv = append(argv, "--disk-jitter-us", strconv.FormatUint(df.JitterUs, 10))
		}
		if df.PartialFlushOnCrashPPM > 0 {
			argv = append(argv, "--disk-partial-flush-ppm", strconv.FormatUint(uint64(df.PartialFlushOnCrashPPM), 10))
		}
		if df.TornWriteOnCrashPPM > 0 {
			argv = append(argv, "--disk-torn-write-ppm", strconv.FormatUint(uint64(df.TornWriteOnCrashPPM), 10))
		}
		if df.IOErrorPPM > 0 {
			argv = append(argv, "--disk-io-error-ppm", strconv.FormatUint(uint64(df.IOErrorPPM), 10))
		}
		if df.ArmAfterMount {
			argv = append(argv, "--disk-arm-after-mount")
		}
		if df.FailWritesOnly {
			argv = append(argv, "--disk-fail-writes-only")
		}
	}
	for _, tp := range opt.TriggerProbes {
		if tp = strings.TrimSpace(tp); tp != "" {
			argv = append(argv, "--trigger-probe", tp)
		}
	}
	jobs := 0
	if opt.Jobs != nil && *opt.Jobs > 0 {
		jobs = *opt.Jobs
	} else if p.cpus > 0 {
		jobs = int(p.cpus)
	}
	if jobs > 0 {
		argv = append(argv, "--jobs", strconv.Itoa(jobs))
	}
	if nemesis {
		argv = append(argv, "--nemesis")
	}
	if opt.Buggify {
		argv = append(argv, "--buggify")
	}
	if opt.All {
		argv = append(argv, "--all")
	}
	if opt.MaxFailureGroups != nil && *opt.MaxFailureGroups > 0 {
		argv = append(argv, "--max-failure-groups", strconv.Itoa(*opt.MaxFailureGroups))
	}
	if opt.AbortOnSystematicFailure != nil && !*opt.AbortOnSystematicFailure {
		argv = append(argv, "--no-abort-systematic")
	}
	if opt.StrictProperties {
		argv = append(argv, "--strict-properties")
	}
	if opt.EdgePausePPM != nil && *opt.EdgePausePPM > 0 {
		argv = append(argv, "--edge-pause-ppm", strconv.Itoa(*opt.EdgePausePPM))
		if opt.EdgePauseMode != "" {
			argv = append(argv, "--edge-pause-mode", opt.EdgePauseMode)
		}
	}
	if opt.SchedFuzzPPM != nil && *opt.SchedFuzzPPM > 0 {
		argv = append(argv, "--sched-fuzz-ppm", strconv.FormatUint(uint64(*opt.SchedFuzzPPM), 10))
	}
	if opt.RecordFailure {
		argv = append(argv, "--record-failure")
		if opt.RecordMaxGroups != nil && *opt.RecordMaxGroups > 0 {
			argv = append(argv, "--record-max-groups", strconv.Itoa(*opt.RecordMaxGroups))
		}
	}
	if opt.Minimize {
		argv = append(argv, "--minimize")
		if opt.MinimizeMaxTrials != nil && *opt.MinimizeMaxTrials > 0 {
			argv = append(argv, "--minimize-max-trials", strconv.Itoa(*opt.MinimizeMaxTrials))
		}
		if opt.MinimizeBudgetMs != nil && *opt.MinimizeBudgetMs > 0 {
			secs := max((*opt.MinimizeBudgetMs+999)/1000, 1)
			argv = append(argv, "--minimize-budget", strconv.FormatInt(secs, 10))
		}
	}
	if opt.WallTimeoutMs != nil && *opt.WallTimeoutMs > 0 {
		secs := max((*opt.WallTimeoutMs+999)/1000, 1)
		argv = append(argv, "--timeout", strconv.FormatInt(secs, 10))
	}
	if p.knownProbesFile != "" {
		argv = append(argv, "--known-probes-file", p.knownProbesFile)
	}
	if p.wantReportHTML {
		argv = append(argv, "--report-html", p.reportHTML)
	}
	if p.wantRepro {
		argv = append(argv, "--repro-out", p.reproOut)
	}
	if p.shardCount > 1 {
		argv = append(argv, "--shard", fmt.Sprintf("%d/%d", p.shardIdx, p.shardCount), "--coverage-out", p.coverageOut)
	}
	return argv, nil
}

// systemdFalsimRunner launches a verified falsim binary inside a locked-down
// systemd transient service unit on Linux (direct L0 /dev/kvm access, private
// cgroup memory & CPU accounting, no host FUSE, no host shell).
type systemdFalsimRunner struct{}

// systemdFalsimArgs constructs the systemd-run invocation for a locked-down L0
// Falsim transient service unit.
func systemdFalsimArgs(spec FalsimRunSpec) []string {
	args := []string{
		"--wait",
		"--pipe",
		"--collect",
		"--quiet",
		"--unit=" + spec.UnitName,
		"--slice=" + cmp.Or(spec.Slice, unit.DefaultSlice),
		"--property=NoNewPrivileges=yes",
		"--property=ProtectSystem=strict",
		"--property=ProtectHome=yes",
		"--property=DevicePolicy=closed",
		"--property=DeviceAllow=/dev/kvm rw",
		"--property=DeviceAllow=/dev/null rw",
		"--property=DeviceAllow=/dev/zero rw",
		"--property=DeviceAllow=/dev/urandom r",
		"--property=RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6",
		"--property=OOMScoreAdjust=1000",
		"--property=Nice=19",
		"--property=IOSchedulingClass=idle",
		"--property=ReadWritePaths=" + spec.RunDir,
		// Falsim stages recordings under $PWD/.falsim independently of
		// FALSIM_HOME. systemd does not inherit its launcher's working directory.
		"--working-directory=" + spec.RunDir,
	}
	if len(spec.MountTrees) > 0 {
		// Use a private parent so systemd creates no per-snapshot mount
		// points in the host's /run. Bind only the selected immutable trees.
		args = append(args, "--property=TemporaryFileSystem="+serviceInputs+":ro")
		for dest, src := range spec.MountTrees {
			args = append(args, "--property=BindReadOnlyPaths="+src+":"+dest)
		}
	}
	if !spec.NoPrivateTmp {
		args = append(args, "--property=PrivateTmp=yes")
	}
	for _, p := range spec.ExtraRWPaths {
		if p != "" {
			args = append(args, "--property=ReadWritePaths="+p)
		}
	}
	if spec.ArtifactsDir != "" {
		args = append(args, "--property=ReadOnlyPaths="+spec.ArtifactsDir)
	}
	for _, p := range spec.ExtraROPaths {
		if p != "" && p != spec.ArtifactsDir {
			args = append(args, "--property=ReadOnlyPaths="+p)
		}
	}
	if spec.User != "" {
		args = append(args, "--uid="+spec.User)
		if _, gerr := user.LookupGroup("kvm"); gerr == nil {
			args = append(args, "--property=SupplementaryGroups=kvm")
		}
	}
	if spec.MemHighBytes > 0 {
		args = append(args, fmt.Sprintf("--property=MemoryHigh=%d", spec.MemHighBytes))
	}
	if spec.MemMaxBytes > 0 {
		args = append(args, fmt.Sprintf("--property=MemoryMax=%d", spec.MemMaxBytes))
	}
	if spec.CPUWeight > 0 {
		args = append(args, fmt.Sprintf("--property=CPUWeight=%d", spec.CPUWeight))
	}
	for _, kv := range spec.Env {
		args = append(args, "--setenv="+kv)
	}
	args = append(args, "--", spec.Binary)
	args = append(args, spec.Argv...)
	return args
}

func (systemdFalsimRunner) Run(ctx context.Context, spec FalsimRunSpec) error {
	args := systemdFalsimArgs(spec)

	cmd := exec.CommandContext(ctx, "systemd-run", args...)
	cmd.Dir = spec.RunDir
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start L0 falsim unit %s: %w", spec.UnitName, err)
	}

	// Stop the transient systemd unit concurrently on context cancellation using
	// separate bounded stop and SIGKILL phases so --pipe stdout/stderr close
	// promptly and the service is confirmed stopped before releasing memory (#8063).
	waitDone := make(chan struct{})
	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		select {
		case <-ctx.Done():
			stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
			_ = exec.CommandContext(stopCtx, "systemctl", "stop", spec.UnitName+".service").Run()
			cancelStop()

			killCtx, cancelKill := context.WithTimeout(context.Background(), 5*time.Second)
			_ = exec.CommandContext(killCtx, "systemctl", "kill", "--kill-who=all", "--signal=SIGKILL", spec.UnitName+".service").Run()
			cancelKill()

			// Confirm unit is no longer active before releasing caller reservation.
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				chkCtx, cancelChk := context.WithTimeout(context.Background(), time.Second)
				err := exec.CommandContext(chkCtx, "systemctl", "is-active", "--quiet", spec.UnitName+".service").Run()
				cancelChk()
				if err != nil {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
		case <-waitDone:
		}
	}()

	// Drain stderr completely to EOF even when a diagnostic line exceeds 1 MiB
	// so the child process can never block on a full stderr pipe (#8064).
	const maxLineKeep = 1 << 20
	var tailLines []string
	br := bufio.NewReaderSize(stderr, 64<<10)
	for {
		var lineBuf []byte
		truncated := false
		var rerr error
		for {
			part, isPrefix, err := br.ReadLine()
			if len(part) > 0 {
				if len(lineBuf) < maxLineKeep {
					rem := maxLineKeep - len(lineBuf)
					if len(part) > rem {
						lineBuf = append(lineBuf, part[:rem]...)
						truncated = true
					} else {
						lineBuf = append(lineBuf, part...)
					}
				} else {
					truncated = true
				}
			}
			if err != nil {
				rerr = err
				break
			}
			if !isPrefix {
				break
			}
		}
		if len(lineBuf) > 0 {
			line := string(lineBuf)
			if !truncated {
				if p := parseFalsimProgressLine(line); p != nil {
					if spec.OnProgress != nil {
						spec.OnProgress(p)
					}
					if rerr != nil {
						break
					}
					continue
				}
			}
			if truncated {
				line += " ...[truncated]"
			}
			const maxDiagLine = 4 << 10
			if len(line) > maxDiagLine {
				line = line[:maxDiagLine] + " ...[truncated]"
			}
			tailLines = append(tailLines, line)
			if len(tailLines) > 40 {
				tailLines = tailLines[1:]
			}
		}
		if rerr != nil {
			break
		}
	}

	waitErr := cmd.Wait()
	close(waitDone)
	<-stopDone
	if spec.StdoutPath != "" && outBuf.Len() > 0 {
		_ = os.WriteFile(spec.StdoutPath, outBuf.Bytes(), 0o600)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil {
		if len(tailLines) > 0 {
			const maxErrBytes = 8 << 10
			joined := strings.Join(tailLines, "\n")
			if len(joined) > maxErrBytes {
				joined = "...[truncated]\n" + joined[len(joined)-maxErrBytes:]
			}
			return fmt.Errorf("%w: %s", waitErr, joined)
		}
		return waitErr
	}
	return nil
}

func parseFalsimProgressLine(line string) *pb.FalsimProgress {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var msg struct {
		Type           string  `json:"type"`
		Branches       int64   `json:"branches"`
		Passed         int64   `json:"passed"`
		Failed         int64   `json:"failed"`
		BranchesPerSec float64 `json:"branches_per_sec"`
		Features       int64   `json:"features"`
		ElapsedMs      int64   `json:"elapsed_ms"`
		Status         string  `json:"status"`
	}
	if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
		return nil
	}
	if msg.Type != "progress" {
		return nil
	}
	status := msg.Status
	if status == "" {
		status = fmt.Sprintf("%d branches (%.1f/s), %d features, %d failed", msg.Branches, msg.BranchesPerSec, msg.Features, msg.Failed)
	}
	return &pb.FalsimProgress{
		Branches:       msg.Branches,
		Passed:         msg.Passed,
		Failed:         msg.Failed,
		BranchesPerSec: msg.BranchesPerSec,
		Features:       msg.Features,
		ElapsedMs:      msg.ElapsedMs,
		Status:         status,
	}
}

func extractFalsimReportSummary(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var full map[string]any
	if err := dec.Decode(&full); err != nil || len(full) == 0 {
		return ""
	}
	// Reject trailing garbage after the JSON object (#8072).
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return ""
	}
	// Require at least one recognized report field so `{}` / unrelated objects fail validation.
	hasRecognized := false
	for _, reqKey := range []string{"total_branches", "verdict", "mode", "passed", "failed", "reproduced"} {
		if _, ok := full[reqKey]; ok {
			hasRecognized = true
			break
		}
	}
	if !hasRecognized {
		return ""
	}
	keys := []string{
		"name", "mode", "workers", "total_branches", "passed", "failed",
		"elapsed_ms", "branches_per_sec", "avg_rewind_ms", "features",
		"points", "syscall_features", "buggify_sites",
		"state_features", "cross_node_state_pairs", "sched_fuzz_events",
		"max_probes", "max_probes_sum",
		"aborted_reason", "failure_groups", "recorded_run_id",
		"verdict", "seed", "schedule", "virtual_ms", "wall_ms",
		"properties", "unmet_properties", "properties_failed",
		"reproduced", "cluster_ns", "failure_reasons", "error",
	}
	summary := make(map[string]any, len(keys))
	for _, k := range keys {
		if v, ok := full[k]; ok {
			summary[k] = v
		}
	}
	b, err := json.Marshal(summary)
	if err != nil {
		return ""
	}
	return string(b)
}

func (e *Engine) falsimHTTPClient() *http.Client {
	if e.cfg.FalsimHTTPClient != nil {
		return e.cfg.FalsimHTTPClient
	}
	if e.cfg.Artifacts != nil && e.cfg.Artifacts.AuthClient != nil {
		return e.cfg.Artifacts.AuthClient
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

const (
	falsimMultipartThreshold = 64 << 20
	falsimMultipartChunkSize = 32 << 20
)

func (e *Engine) uploadFalsimArtifact(baseURL, token, name, contentType string, data []byte) (*pb.FalsimArtifact, error) {
	sum := sha256.Sum256(data)
	art := &pb.FalsimArtifact{
		Name:        name,
		ContentType: contentType,
		SizeBytes:   int64(len(data)),
		Sha256:      hex.EncodeToString(sum[:]),
	}
	if strings.TrimSpace(baseURL) == "" {
		return art, nil
	}
	u := strings.TrimRight(baseURL, "/") + "/" + name
	if len(data) > falsimMultipartThreshold {
		if err := e.uploadFalsimMultipart(context.Background(), u, token, contentType, bytes.NewReader(data), int64(len(data))); err != nil {
			return nil, err
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", contentType)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := e.falsimHTTPClient().Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return nil, fmt.Errorf("PUT %s: %s (%s)", u, resp.Status, strings.TrimSpace(string(body)))
		}
	}
	if parsed, perr := neturl.Parse(u); perr == nil && parsed.Path != "" {
		art.Path = parsed.Path
	} else {
		art.Path = "/falsim-artifacts/" + name
	}
	return art, nil
}

// uploadFalsimFileToURL streams a staged file on disk to a signed R2 staging
// URL (using multipart upload above falsimMultipartThreshold) without buffering
// the file in worker memory (#20845).
func (e *Engine) uploadFalsimFileToURL(ctx context.Context, uploadURL, token, contentType, filePath string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	size := fi.Size()
	if size > falsimMultipartThreshold {
		return e.uploadFalsimMultipart(ctx, uploadURL, token, contentType, f, size)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, uploadURL, f)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.falsimHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("PUT %s: %s (%s)", uploadURL, resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func (e *Engine) uploadFalsimMultipart(parentCtx context.Context, baseURL, token, contentType string, r io.Reader, totalSize int64) error {
	ctx, cancel := context.WithTimeout(parentCtx, 15*time.Minute)
	defer cancel()
	hc := e.falsimHTTPClient()
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"?action=create", nil)
	if err != nil {
		return err
	}
	createReq.Header.Set("Content-Type", contentType)
	if token != "" {
		createReq.Header.Set("Authorization", "Bearer "+token)
	}
	cResp, err := hc.Do(createReq)
	if err != nil {
		return err
	}
	var created struct {
		UploadID string `json:"uploadId"`
	}
	decErr := json.NewDecoder(cResp.Body).Decode(&created)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK || decErr != nil || created.UploadID == "" {
		return fmt.Errorf("create multipart upload %s: status=%s err=%v", baseURL, cResp.Status, decErr)
	}
	abortUpload := func() {
		aCtx, aCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer aCancel()
		if req, err := http.NewRequestWithContext(aCtx, http.MethodDelete, baseURL+"?uploadId="+neturl.QueryEscape(created.UploadID), nil); err == nil {
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			if resp, err := hc.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
	}

	type mpPart struct {
		PartNumber int    `json:"partNumber"`
		ETag       string `json:"etag"`
	}
	var parts []mpPart
	buf := make([]byte, falsimMultipartChunkSize)
	for partNum := 1; ; partNum++ {
		n, rerr := io.ReadFull(r, buf)
		if n == 0 && errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			abortUpload()
			return rerr
		}
		pURL := fmt.Sprintf("%s?uploadId=%s&partNumber=%d", baseURL, neturl.QueryEscape(created.UploadID), partNum)
		pReq, err := http.NewRequestWithContext(ctx, http.MethodPut, pURL, bytes.NewReader(buf[:n]))
		if err != nil {
			abortUpload()
			return err
		}
		pReq.ContentLength = int64(n)
		if token != "" {
			pReq.Header.Set("Authorization", "Bearer "+token)
		}
		pResp, err := hc.Do(pReq)
		if err != nil {
			abortUpload()
			return err
		}
		var pr struct {
			PartNumber int    `json:"partNumber"`
			ETag       string `json:"etag"`
		}
		perr := json.NewDecoder(pResp.Body).Decode(&pr)
		_ = pResp.Body.Close()
		if pResp.StatusCode != http.StatusOK || perr != nil || pr.ETag == "" {
			abortUpload()
			return fmt.Errorf("upload part %d of %s: status=%s err=%v", partNum, baseURL, pResp.Status, perr)
		}
		parts = append(parts, mpPart{PartNumber: pr.PartNumber, ETag: pr.ETag})
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
	}
	_ = totalSize
	body, _ := json.Marshal(map[string]any{"parts": parts})
	compURL := baseURL + "?action=complete&uploadId=" + neturl.QueryEscape(created.UploadID)
	compReq, err := http.NewRequestWithContext(ctx, http.MethodPost, compURL, bytes.NewReader(body))
	if err != nil {
		abortUpload()
		return err
	}
	compReq.Header.Set("Content-Type", "application/json")
	if token != "" {
		compReq.Header.Set("Authorization", "Bearer "+token)
	}
	compResp, err := hc.Do(compReq)
	if err != nil {
		abortUpload()
		return err
	}
	defer compResp.Body.Close()
	if compResp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(compResp.Body, 512))
		return fmt.Errorf("complete multipart %s: %s (%s)", baseURL, compResp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (e *Engine) downloadFalsimArtifact(ctx context.Context, baseURL, token, name string) ([]byte, error) {
	url := strings.TrimRight(baseURL, "/") + "/" + name
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.falsimHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func archiveFailureRecordings(clustersDir string) ([]byte, error) {
	ents, err := os.ReadDir(clustersDir)
	if err != nil || len(ents) == 0 {
		return nil, nil
	}
	var out bytes.Buffer
	zw, err := zstd.NewWriter(&out)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(zw)
	err = filepath.Walk(clustersDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(clustersDir, path)
		if err != nil || rel == "." {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(tw, f)
			_ = f.Close()
			return cerr
		}
		return nil
	})
	if err != nil {
		_ = tw.Close()
		_ = zw.Close()
		return nil, err
	}
	if err := tw.Close(); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// falsimNBDCacheFor returns a BlockReader sharing the worker's bounded global
// NBD LRU chunk cache across concurrent shards and consecutive runs.
func (e *Engine) falsimNBDCacheFor(scope string, base nbd.BlockReader) nbd.BlockReader {
	e.mu.Lock()
	if e.falsimNBDCache == nil {
		e.falsimNBDCache = nbd.NewSharedCache(nbd.DefaultChunkSize, nbd.DefaultSharedCacheBytes)
	}
	sc := e.falsimNBDCache
	e.mu.Unlock()
	return sc.Reader(scope, base)
}

// closeFalsimNBDCache cancels and joins all in-flight shared NBD reads so
// cladefsd upgrades never race detached ReadVersion RPCs (#8234).
func (e *Engine) closeFalsimNBDCache() {
	e.mu.Lock()
	sc := e.falsimNBDCache
	e.falsimNBDCache = nil
	e.mu.Unlock()
	if sc != nil {
		sc.Close()
	}
}

// pruneFalsimWarmCache keeps dir under maxBytes when NO Falsim shards are
// active (caller must hold e.falsimWarmMu write lock, #8233). It removes
// leftover .tmp-* staging dirs and orphaned .lock files, preserves .inputs
// while any warm-root entry remains, removes <key>.lock together with <key>,
// and orders eviction by latest access/modification time (#8238).
func pruneFalsimWarmCache(dir string, maxBytes int64) {
	if dir == "" || maxBytes <= 0 {
		return
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		name    string
		path    string
		lock    string
		size    int64
		lastUse time.Time
	}
	presentDirs := make(map[string]bool)
	for _, ent := range ents {
		name := ent.Name()
		if name == ".inputs" || strings.HasPrefix(name, ".tmp-") || strings.HasSuffix(name, ".lock") {
			continue
		}
		if ent.IsDir() {
			presentDirs[name] = true
		}
	}

	var entries []item
	var total int64
	var inputsPath string
	var inputsSize int64
	for _, ent := range ents {
		name := ent.Name()
		p := filepath.Join(dir, name)
		info, ierr := ent.Info()
		if ierr != nil {
			continue
		}
		switch {
		case strings.HasPrefix(name, ".tmp-"):
			// Safe because caller holds exclusive falsimWarmMu (zero active shards).
			_ = os.RemoveAll(p)
		case name == ".inputs":
			sz, _ := dirSizeAndLatestUse(p, fileLatestUseTime(info))
			inputsPath = p
			inputsSize = sz
			total += sz
		case strings.HasSuffix(name, ".lock"):
			key := strings.TrimSuffix(name, ".lock")
			if !presentDirs[key] {
				_ = os.Remove(p)
			}
		default:
			sz, latest := dirSizeAndLatestUse(p, fileLatestUseTime(info))
			lockPath := filepath.Join(dir, name+".lock")
			if linfo, lerr := os.Stat(lockPath); lerr == nil {
				if lt := fileLatestUseTime(linfo); lt.After(latest) {
					latest = lt
				}
			}
			total += sz
			entries = append(entries, item{
				name:    name,
				path:    p,
				lock:    lockPath,
				size:    sz,
				lastUse: latest,
			})
		}
	}
	if total <= maxBytes {
		return
	}
	slices.SortFunc(entries, func(a, b item) int {
		return a.lastUse.Compare(b.lastUse)
	})
	remaining := len(entries)
	for _, it := range entries {
		if total <= maxBytes {
			break
		}
		if err := os.RemoveAll(it.path); err == nil {
			_ = os.Remove(it.lock)
			total -= it.size
			remaining--
		}
	}
	// Only remove shared sealed .inputs when no warm-root entries remain.
	if remaining == 0 && inputsPath != "" && total > maxBytes && inputsSize > 0 {
		_ = os.RemoveAll(inputsPath)
	}
}

// pruneFalsimEbpfCache keeps the persistent RustSource eBPF cache dir under
// maxBytes when NO Falsim shards are active (caller must hold e.falsimWarmMu
// write lock). It removes crashed *.tmp.* staging files, preserves the shared
// Cargo target/ directory while under budget, and evicts oldest objects/ and
// sources/ entries by latest access/modification time.
func pruneFalsimEbpfCache(dir string, maxBytes int64) {
	if dir == "" || maxBytes <= 0 {
		return
	}
	type item struct {
		path    string
		size    int64
		lastUse time.Time
	}
	var entries []item
	var total int64
	for _, sub := range []string{"objects", "sources"} {
		subDir := filepath.Join(dir, sub)
		ents, err := os.ReadDir(subDir)
		if err != nil {
			continue
		}
		for _, ent := range ents {
			name := ent.Name()
			p := filepath.Join(subDir, name)
			if strings.Contains(name, ".tmp.") {
				_ = os.RemoveAll(p)
				continue
			}
			info, ierr := ent.Info()
			if ierr != nil || !info.Mode().IsRegular() {
				continue
			}
			total += info.Size()
			entries = append(entries, item{
				path:    p,
				size:    info.Size(),
				lastUse: fileLatestUseTime(info),
			})
		}
	}
	targetDir := filepath.Join(dir, "target")
	if info, err := os.Stat(targetDir); err == nil && info.IsDir() {
		sz, _ := dirSizeAndLatestUse(targetDir, fileLatestUseTime(info))
		total += sz
	}
	if total <= maxBytes {
		return
	}
	slices.SortFunc(entries, func(a, b item) int {
		return a.lastUse.Compare(b.lastUse)
	})
	for _, it := range entries {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(it.path); err == nil {
			total -= it.size
		}
	}
	if total > maxBytes {
		_ = os.RemoveAll(targetDir)
	}
}

func dirSizeAndLatestUse(path string, fallback time.Time) (int64, time.Time) {
	var total int64
	latest := fallback
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if ut := fileLatestUseTime(info); ut.After(latest) {
			latest = ut
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, latest
}

// Ensure compile-time check for syscall usage on Unix.
var _ = syscall.SIGTERM
var _ cladefs.CellRef
