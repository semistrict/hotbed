package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/cfauth"
	"github.com/semistrict/hotbed/internal/cicache"
	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	"github.com/semistrict/hotbed/internal/daemonlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/gitauth"
	"github.com/semistrict/hotbed/internal/inspect"
	"github.com/semistrict/hotbed/internal/kept"
	"github.com/semistrict/hotbed/internal/nbd"
	"github.com/semistrict/hotbed/internal/profiler"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/sysinfo"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/version"
)

// WorkPath is where every command sees its workspace volume; each of the
// project's checkouts is at WorkPath/<repo>, the same path the base was
// built at.
const WorkPath = "/work"

// The thresholds the node runs work by.
const (
	admitPressure       = 22.0 // hold new work once memory pressure (PSI some avg10, %) reaches this
	memPressureResumeAt = 12.0 // resume admitting once memory pressure drops under this
	// fullAt is the share of effective RAM in use (after crediting reclaimable
	// cladefsd DAX cache on the host domain) at or past which no new work
	// starts. What already runs goes on, swapping if it must; nothing is frozen
	// or killed for memory.
	fullAt = 0.95
	// swapFullRAM is the share of RAM in use past which a full swap budget
	// (95%) holds new work: what runs could no longer spill to swap.
	swapFullRAM = 0.70
	// defaultReservation is the initial memory admission assumes a command that
	// asked for no guarantee (--mem-low) will hold, until PeakHeldBytes grows
	// past it.
	defaultReservation int64 = 2 << 30
	// quickReservation is what admission assumes of an attached command
	// (hotbed run, a client waiting on it) that asked for no guarantee and
	// gave no estimate: a quick one, which is what hotbed run is for. One
	// that turns out to hold more is charged what it held; one that outlasts
	// its run's wait is detached, and charged as a long one from then on.
	quickReservation int64 = 512 << 20
	// maxQueueWait caps how long anything may stay queued before it is cancelled.
	maxQueueWait = 15 * time.Minute
	// stalePreparedMigrationAfter is how long a prepared (unfrozen) workspace
	// migration may sit idle waiting for Freeze/Abort before the worker aborts
	// it (e.g. if the controller DO resets mid-migration).
	stalePreparedMigrationAfter = 30 * time.Second
	// staleFrozenMigrationAfter is how long a frozen workspace migration may
	// sit idle waiting for Finalize/Abort before the worker clears its stale
	// migration lock without re-fencing.
	staleFrozenMigrationAfter = 3 * time.Minute
	// stalePreCopyAfter is the same while the target may be copying its cells
	// ahead, which this worker does not see: a little more than the controller
	// has it copy for (MIGRATION_PRECOPY_TIMEOUT_MS in migration.ts).
	stalePreCopyAfter = 16 * time.Minute
	keepEnded         = 2 * time.Minute
	keepReleased      = 10 * time.Minute
	// keepProfiles is how long a command's profile file stays when the
	// controller may lack it: as long as the controller keeps history.
	keepProfiles = 30 * 24 * time.Hour
)

// Units starts and controls commands on the host as systemd units (and the
// units the worker's VMs run in); Systemd is the real one. unitExecutor runs
// commands through it.
type Units interface {
	Start(ctx context.Context, s unit.Spec) error
	Status(ctx context.Context, name string) (unit.State, error)
	StatusMany(ctx context.Context, names []string) (map[string]unit.State, error)
	Freeze(ctx context.Context, name string) error
	Thaw(ctx context.Context, name string) error
	Reclaim(cgroup string, n int64) error
	// Memory is the own memory (anonymous and swapped) of the unit at
	// cgroup, without the file cache its cgroup holds too.
	Memory(cgroup string) (unit.MemoryUse, error)
	Stop(ctx context.Context, name string) error
	// List returns the loaded hotbed-* unit names in slice (empty defaults to
	// unit.DefaultSlice).
	List(ctx context.Context, slice string) ([]string, error)
	// Wait returns once the processes of the unit name, in slice, have all
	// exited (or ctx is done), so the engine notices an exit without
	// waiting for its tick.
	Wait(ctx context.Context, slice, name string) error
	// StartShell runs an interactive or piped shell process in a workspace's
	// mount namespace / cgroup.
	StartShell(ctx context.Context, s unit.Spec, sio unit.ShellIO) (unit.ShellHandle, error)
	// Exec makes the command that runs c chrooted in a scope of its own,
	// name, under slice: the worker's own work in a workspace's rootfs, its
	// git in the workspace's checkouts and sync apply.
	Exec(ctx context.Context, name, slice string, c unit.ExecSpec) (*exec.Cmd, error)
}

func (Systemd) StatusMany(ctx context.Context, names []string) (map[string]unit.State, error) {
	return unit.StatusMany(ctx, names)
}

func (Systemd) List(ctx context.Context, slice string) ([]string, error) {
	return unit.List(ctx, cmp.Or(slice, unit.DefaultSlice))
}

// System measures the node; Linux is the real one.
type System interface {
	Resources() (*pb.Resources, error)
	Meminfo() (sysinfo.Mem, error)
	Pressure(resource string) (float64, error)
	CPU() (sysinfo.CPUShare, error)
	OOMKills() (int64, error)
}

const CapGuestKVM = "vm-kvm"

// EngineConfig is what an Engine runs on.
type EngineConfig struct {
	hostBootID string
	Dir        string // state directory: logs, bundles, worker.db
	NodeID     string
	Host       string // the node's host name, for dev server URLs
	User       string // commands run as this user
	// Slice is the systemd slice commands run in; empty for hotbed.slice.
	// One under a capped slice (user-hotbed.slice, in user.slice) shares that
	// slice's memory, and the engine admits and parks against it.
	Slice string
	// UnitProperties are systemd properties every command gets, to grant
	// what builds need beyond a plain user: AmbientCapabilities=,
	// DeviceAllow=, LimitMEMLOCK= and so on.
	UnitProperties []string
	// Bench isolates the node for measurements; nil on a node that takes
	// none.
	Bench Isolator
	// ScratchDisk is where measurements keep their stores (the bench
	// config's disk): chrooted commands see it at the same path.
	ScratchDisk string
	// RelayHosts are the hosts RelayCloudRequest reaches for the
	// controller (host or host:port); empty for DefaultRelayHosts.
	RelayHosts []string
	// BaseSpec is the shared rootfs every workspace starts from, whichever
	// runtime makes it: the image, user and IDs cladefsd builds base cells
	// from. NewEngine sets it to BaseImage's Spec when BaseImage is set.
	BaseSpec baseimage.Spec
	// BaseImage keeps BaseSpec as a local volume snapshot that cold chroot
	// and cladefs host-FUSE bases clone from. Nil only on a worker with a VM
	// backend, whose workspaces are all cells cladefsd makes: it keeps no
	// local rootfs.
	BaseImage *baseimage.Manager
	// GitAuth delegates centralized GitHub authentication from the controller to
	// host git and all workspace commands (HTTPS credential helper, Git SSH
	// protocol proxy, and worker `gh` REST/GraphQL shim).
	GitAuth GitAuthClient
	// CFAuth delegates centralized Cloudflare API authentication from the
	// controller into workspace VMs over virtio-vsock port 5005 (127.0.0.1:8981).
	CFAuth    *cfauth.Config
	Inspector inspect.Inspector
	Profiler  profiler.Profiler
	Store     storage.Store
	// Units runs commands on the host; nil on a worker that runs every
	// command in a VM (macOS), whose host runs none.
	Units Units
	// Runtime, when non-nil, executes workspace commands, syncs, interactive
	// shells, file queries, and --port forwarding through a WorkspaceRuntime
	// (e.g. Firecracker microVM via hotbed-guestd) instead of host chroot.
	Runtime runtime.WorkspaceRuntime
	// RuntimeFor optionally selects which workspace IDs use Runtime (enabling
	// mixed vm + chroot on one node). Nil when Runtime != nil means all
	// workspaces use Runtime.
	RuntimeFor func(wsID string) bool
	// VM, when non-nil, enables the machined microVM backend alongside chroot
	// for workspaces requesting runtime="vm" (or by default when
	// VMConfig.Default is true).
	VM     *VMBackend
	System System
	Now    func() time.Time
	// LogLimit is what a command's log keeps once past it; zero for
	// DefaultLogLimit.
	LogLimit cmdlog.Limit
	// DaemonLogs holds this worker's rotating WARN/ERROR slog store; nil disables persistence.
	DaemonLogs *daemonlog.Store
	// ControllerNodeID, when set, restricts Service.CreateWorkspace to calls
	// whose transport names this node ID as their caller: the controller,
	// over the worker's tunnel.
	ControllerNodeID string
	// RequireController fails Service.CreateWorkspace closed even when
	// ControllerNodeID is empty (production always sets this).
	RequireController bool
	// AllowLocalRepos permits file:// and absolute local filesystem paths as
	// repo URLs (for tests); production leaves this false.
	AllowLocalRepos bool
	// MaxSyncBundleBytes caps the total bundle bytes accepted by a single
	// Engine.Sync call (repo + submodules); zero or negative uses
	// DefaultMaxSyncBundleBytes.
	MaxSyncBundleBytes int64
	// Artifacts caches controller-managed binaries and kernels for explicit
	// system upgrades (optional; defaults to WorkerDir-backed ArtifactStore).
	Artifacts *ArtifactStore
	// SystemUpgradeOps overrides host OS actions in Engine.UpgradeSystem (for tests).
	SystemUpgradeOps *SystemUpgradeOps
	// CladefsSecrets, if set, are the files the node's cladefs daemon's
	// secrets are kept in, in place of its backend's (for tests).
	CladefsSecrets *cladefsconf.Files
	// Freshen configures base freshen duty-cycle caps, cooldowns, and time limits.
	Freshen *statedir.FreshenConfig
	// StreamKeepalive is how often a quiet FollowLog or WatchWorkspace
	// stream sends a keepalive; zero for api.StreamKeepalive.
	StreamKeepalive time.Duration
	// AutoUpgradeSystem enables zero-intervention background upgrades of
	// machined, firecracker, guest kernel, and managed systemd units on Linux.
	AutoUpgradeSystem bool
	// ManagedHost records managed Linux host unit settings (from hotbed worker setup).
	ManagedHost *statedir.ManagedHostConfig
	// SystemUpgradeMaxDefer and SystemUpgradeIdlePoll override timing in tests.
	SystemUpgradeMaxDefer time.Duration
	SystemUpgradeIdlePoll time.Duration
	// SystemUpgradeArch overrides runtime.GOARCH in system auto-upgrade tests.
	SystemUpgradeArch string
	// EnableNativeHost enables the native host runtime ("host") for tests on
	// non-darwin hosts. On darwin it is enabled automatically so macOS workers
	// can run native macOS CI jobs alongside machined Linux VMs.
	EnableNativeHost bool
	// DisableNativeHost suppresses the automatic native host runtime on darwin
	// (used in multi-node placement tests that need a node without "host").
	DisableNativeHost bool
	// ControllerURL is the controller's base HTTP URL (used for falsim artifact
	// upload/download and bridge proxying).
	ControllerURL string
	// FalsimClient calls controller FalsimService RPCs (status reporting + in-VM bridge).
	FalsimClient hotbedv1connect.FalsimServiceClient
	// FalsimHTTPClient is used by L0 Falsim shards for R2 artifact PUT/GET.
	FalsimHTTPClient *http.Client
	// FalsimRunner overrides locked-down systemd-run L0 falsim execution (tests).
	FalsimRunner FalsimRunner
	// FalsimVersionReader overrides cladefsd.ReadVersion for NBD snapshot rootfs (tests).
	FalsimVersionReader nbd.VersionReader
	// FalsimRootfsBuilder overrides CommitWorkerFalsimRootfs (tests).
	FalsimRootfsBuilder func(ctx context.Context, req *pb.WorkerCommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error)
	// FalsimL0CPUCheck overrides vm.CheckFalsimL0CPU for L0 capability gating (tests).
	FalsimL0CPUCheck func() error
	// FalsimL0CPUModelCheck overrides vm.CheckFalsimL0CPUModel (full x86-64-v3 vs v3-compat) for tests.
	FalsimL0CPUModelCheck func() (fullV3 bool, err error)
}

func (e *Engine) streamKeepalive() time.Duration {
	if e.cfg.StreamKeepalive > 0 {
		return e.cfg.StreamKeepalive
	}
	return api.StreamKeepalive
}

// DefaultMaxSyncBundleBytes caps the total bundle bytes accepted by a single
// Engine.Sync call so an oversized upload cannot exhaust worker disk space.
const DefaultMaxSyncBundleBytes int64 = 2 << 30

// DefaultLogLimit keeps a command's log to about 256 MiB however much it
// writes: its first 16 MiB, where a build's first error is, and its last
// 240 MiB, where it is now.
var DefaultLogLimit = cmdlog.Limit{Head: 16 << 20, Tail: 240 << 20}

// Engine is a worker's bases, workspaces and commands. The messages it
// holds are its own; it hands out clones.
type Engine struct {
	sandboxes      map[string]*sandbox // membership and reservations under e.mu
	sandboxHost    *sandboxHost
	boot           hostBoot
	cfg            EngineConfig
	db             *db
	cred           *syscall.Credential
	home           string
	gitAuth        gitAuthHelpers
	cfAuth         *cfauth.Server
	progress       *cmdprogress.Server
	ciCache        *cicache.Store
	vmProfiles     profiler.VMProfiles
	keepingVMs     sync.Mutex // held while keepVMProfiles reads them
	transfers      int        // requests commands make of the worker (CI cache, kept output) under way, under mu
	containersConf string
	// repoSteps is the steps each repo carries, by commit, and what this
	// node last read of each project's setup (repo_steps.go).
	repoSteps         repoStepsCache
	remoteHeadTimeout time.Duration
	remoteHeadBackoff time.Duration
	lsRemoteFn        func(ctx context.Context, url, ref string) (string, error)
	// host runs commands on the host; guest, when the node has a
	// WorkspaceRuntime, runs them in VMs; native, when enabled (macOS workers),
	// runs host-runtime commands natively on the host OS (executorFor).
	host          unitExecutor
	guest         *guestExecutor
	native        *nativeHostExecutor
	freshenBudget *freshenBudget
	setupPeaks    map[string]setupPeak // last measured catch-up per project, under mu

	mu              sync.Mutex
	upgradeMu       sync.Mutex
	systemUpgrading bool
	// systemUpgradeRuns counts UpgradeSystem calls under way, from staging to
	// cladefsd back: a worker restart in one leaves the node half upgraded
	// (restartHold).
	systemUpgradeRuns int
	// restarting is set atomically under e.mu once tryBeginRestart observes an
	// empty restartHold and commits to exec'ing a new build or config, preventing
	// admit() from starting a new command in the TOCTOU gap before ctx cancels (#16091).
	// drainingTransfers is latched while an upgrade or config restart is waiting
	// solely on in-flight /kept or /cache transfers, refusing new ones with 503
	// so overlapping guest requests cannot starve a worker restart (#20140).
	restarting        bool
	drainingTransfers bool
	// cladefsStore is what the node's cladefs daemon runs with
	// (readCladefsStore), as heartbeats report it; nil with no daemon.
	cladefsStore *pb.CladefsStore
	// cladefsSyncing is set while the worker moves its host's cladefsd onto
	// the cluster's secrets, and cladefsSyncRetryAt is when it may try again
	// after failing to (syncCladefsSecrets).
	cladefsSyncing     bool
	cladefsSyncRetryAt time.Time
	// systemSyncing is set while the worker performs an automatic background
	// machined/firecracker/kernel/unit upgrade (syncSystemUpgrade).
	systemSyncing     bool
	systemSyncCancel  context.CancelFunc
	systemSyncRetryAt time.Time
	// serviceStartedAt caches the last observed ActiveEnterTimestamp per systemd
	// service. Because a running service's start time only moves forward on
	// restart, file mtimes <= cached are guaranteed not newer than the service
	// without spawning `systemctl show` on every 5s sample/heartbeat tick.
	serviceStartedAt map[string]time.Time
	// pendingFreshens holds deferred low-priority optional base freshens waiting
	// for the node to be quiet (no active user work) before running in the
	// background. Keyed by "<runtime>:<project>".
	pendingFreshens   map[string]*pendingOptionalFreshen
	bgFreshenCancels  map[string]*bgFreshenHandle
	lastUserWorkAt    time.Time
	lastHungTaskCheck time.Time
	// wedgedVMTimeout overrides defaultWedgedVMTimeout in tests.
	wedgedVMTimeout time.Duration
	// projects is what the controller's last heartbeat said this node keeps
	// bases of; nil until one has.
	projects map[string]*pb.HostedProject
	// vouched is when a workspace request last carried a project: the
	// controller's word that the node keeps it, newer than a heartbeat sent
	// before.
	vouched map[string]time.Time
	bases   map[string]*pb.Base
	// finalizingBases tracks base IDs whose snapshot and git metadata are
	// being finalized outside e.mu so collectBases does not delete them
	// mid-snapshot.
	finalizingBases map[string]bool
	// preparingBases is what each base being prepared (preparingBase) is
	// doing now, by base ID, until its freshen command is queued.
	preparingBases map[string]string
	// baseBuilds is what a restart needs to carry on each base build whose
	// freshen runs in a VM of its own, by base ID, from when its freshen is
	// queued until it is built or given up; kept in worker.db too.
	baseBuilds map[string]*pb.BaseBuildRecord
	// baseDemands counts preparing workspaces per full recipe, guarded by mu.
	baseDemands map[baseDemandKey]*baseDemand
	// Managed L0 falsim artifacts, active shards/merges/rootfs ops, and bounded
	// terminal status cache, guarded by mu.
	falsimArt            falsimArtifacts
	falsimBPFToolchain   string
	falsimShards         map[string]*falsimShardState
	falsimDone           map[string]*pb.WorkerFalsimShardStatus
	falsimDoneOrder      []string
	falsimMerges         int
	falsimRootfsOps      int
	falsimAuxMemBytes    int64
	falsimReadVerStore   *cladefs.Store
	falsimReadVerOK      bool
	falsimReadVerProbing bool
	falsimCPUChecked     bool
	falsimCPUFullV3      bool
	falsimCPUErr         error
	falsimNBDCache       *nbd.SharedCache
	falsimMountMu        sync.Mutex
	falsimWarmMu         sync.RWMutex
	// resumed is the base builds the last restart left running, which
	// NewEngine carries on once the engine is up.
	resumed []resumedBaseBuild
	// resumedPrepares is the workspaces the last restart left preparing,
	// which NewEngine prepares again once the engine is up.
	resumedPrepares []*workspace
	// baseImages is the shared base image each base this worker built was
	// cloned from, by base ID: the worker's own word, so GC and freshness
	// checks need not trust project-controlled volume markers. It has a lock
	// of its own (baseImagesMu), as callers both hold e.mu and do not.
	baseImagesMu sync.Mutex
	baseImages   map[string]string
	workspaces   map[string]*workspace
	importing    map[string]bool // workspaces whose ImportWorkspaceMigration is under way
	commands     map[string]*command
	projectSteps map[string]*pb.ProjectSteps
	usage        *pb.NodeUsage
	// lastMem is the most recent sysinfo.Mem reading from Sample, kept so
	// fallback memory checks pair total and used from the same domain (host
	// or enclosing cgroup slice) instead of mixing slice limit with host use.
	lastMem sysinfo.Mem
	// cpu holds new work while the CPUs are saturated; held is what holds
	// new work on the node now, if anything, and since when.
	cpu                cpuGate
	memPressureHolding bool
	cladefsMemHolding  bool
	// cladefsd holds new work while the node's cladefsd cannot do its job.
	cladefsd cladefsdGate
	held     hold
	// lastFocusSession remembers the session whose work was most recently
	// making progress on this node so admission drains its already-queued
	// work in its warm workspace before switching.
	lastFocusSession string
	// sessionPriorities is the priority of each session that has one other
	// than 0, as the last heartbeat's reply said
	// (HeartbeatResponse.session_priorities).
	sessionPriorities map[string]int32
	// keptRooms are the runs to keep room for that have no command here yet
	// (HeartbeatResponse.kept_rooms), to go by until keptRoomsUntil.
	keptRooms      []*pb.KeptRoom
	keptRoomsUntil time.Time
	// unheardUntil is when queued work starts though the controller has not
	// yet said, since this worker started, which sessions go first; zero once
	// it has (HoldUntilHeard).
	unheardUntil time.Time
	disk         *pb.DiskUsage
	diskBytes    int64
	// governed is what cladefsd's disk governor allows the workspaces'
	// cells, as last measured; nil where no cladefsd keeps them, or until
	// measured.
	governed     *governedDisk
	governedWarn daemonlog.RepeatLimiter
	oomKills     int64
	objectStore  *pb.ObjectStoreStats
	// sampleObjectStore samples the node's cladefsd (cladefsBackend's
	// SampleObjectStore); nil, nil when the node has none. Tests replace it.
	sampleObjectStore func(context.Context) (*pb.ObjectStoreStats, error)
	resources         *pb.Resources
	offErr            string    // the last failure to give back a measurement's isolation, logged once
	offRetry          time.Time // when to try to give it back again, after a failure
	// active is the sessions clients used here since the last heartbeat.
	active map[string]bool
	// SSH shell state: ephemeral host key, one-time tickets, and active shells.
	shellHostKey ssh.Signer
	shellHostPub string
	// shellServer serves the SSH connections the controller relays.
	shellServer  *ShellServer
	shellTickets map[string]*shellTicket
	shells       map[string]*activeShell
	// dirtyGen increments whenever a DB save fails; savedGen tracks the last
	// dirtyGen delivered to the controller as an in-memory checkpoint.
	dirtyGen uint64
	savedGen uint64
	// applied is the last event the controller said it applied.
	applied atomic.Int64

	kick       chan struct{} // an event was written: push soon
	outputKick chan struct{} // a command started/changed/ended: push output soon
	collect    chan struct{} // a base may have become garbage: collect soon
	stepc      chan struct{} // a command may start or have ended: step soon
	// updated is closed, and replaced, whenever a base, workspace or
	// command changes, to wake whoever watches them.
	updated chan struct{}

	// One workspace request at a time decides how to bring a project's base
	// up to date, so two requests share one freshen.
	projectLocks sync.Map // project name -> *sync.Mutex

	// vmWorkspaces records workspace IDs created with runtime="vm". A workspace's
	// runtime is immutable for its lifetime, so reading vmWorkspaces never needs
	// e.mu (preventing re-entrant deadlocks when callers such as endBy already
	// hold e.mu and query usesRuntime).
	vmWorkspaces sync.Map // workspace ID -> struct{}
	// hostWorkspaces records workspace IDs created with runtime="host".
	hostWorkspaces sync.Map // workspace ID -> struct{}
	// vmCacheReclaim tracks per-VM proactive guest page-cache reclaim state
	// (guarded by e.mu) so host memory pressure triggers bounded, non-overlapping
	// guestd Reclaim calls.
	vmCacheReclaim map[string]vmCacheReclaimState

	// bgCtx is cancelled (its cause errWorkerStopping) and closing set
	// under e.mu when Close begins; bg tracks every Engine-owned background
	// goroutine so Close waits for them before closing e.db.
	bgCtx    context.Context
	bgCancel context.CancelCauseFunc
	bg       sync.WaitGroup
	closing  bool
	// idleStops tracks the stops stopIdleHogs has under way (in bg too),
	// apart from bg's long-lived goroutines, so they can be waited on alone.
	idleStops sync.WaitGroup

	// streamsDone is closed by DrainStreams (and Close) to end long-lived
	// streaming RPCs (FollowLog, WatchWorkspace) during HTTP server shutdown
	// while in-flight unary RPCs still drain gracefully.
	streamsOnce sync.Once
	streamsDone chan struct{}
}

// volPath returns the host rootfs path for volume vol in the host store.
func (e *Engine) volPath(vol string) string {
	return e.cfg.Store.Path(vol)
}

// commandVolPath returns the host rootfs path for command c, honoring a
// managed cladefs-FUSE base build's mounted root directory when set.
func (e *Engine) commandVolPath(c *command) string {
	if c != nil && c.managedFreshen != nil && c.managedFreshen.rootDir != "" {
		return c.managedFreshen.rootDir
	}
	return e.volPath(c.rec.Volume)
}

// workRoot returns the host path corresponding to /work inside volume vol.
func (e *Engine) workRoot(vol string) string {
	return filepath.Join(e.volPath(vol), "work")
}

// baseImageKey returns the configured shared base image key.
func (e *Engine) baseImageKey() string {
	return e.cfg.BaseSpec.Key()
}

// baseProvisioner runs BaseSpec's provisioning script in a cladefs host-FUSE
// base cell; nil on a worker without a local base image, whose VM backend
// provisions inside the guest.
func (e *Engine) baseProvisioner() baseimage.Provisioner {
	if e.cfg.BaseImage == nil {
		return nil
	}
	return e.cfg.BaseImage.Provision
}

type forkOutcome struct {
	snap   string
	note   string
	forkMs int64
	err    error
}

// ctxMutex is a zero-value-usable mutex whose LockContext respects ctx.Done().
type ctxMutex struct {
	mu     sync.Mutex
	locked bool
	wait   chan struct{}
}

func (m *ctxMutex) Lock() {
	_ = m.LockContext(context.Background())
}

func (m *ctxMutex) LockContext(ctx context.Context) error {
	for {
		m.mu.Lock()
		if !m.locked {
			m.locked = true
			m.mu.Unlock()
			return nil
		}
		ch := m.wait
		if ch == nil {
			ch = make(chan struct{})
			m.wait = ch
		}
		m.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (m *ctxMutex) Unlock() {
	m.mu.Lock()
	if !m.locked {
		m.mu.Unlock()
		panic("ctxMutex: unlock of unlocked mutex")
	}
	m.locked = false
	if m.wait != nil {
		close(m.wait)
		m.wait = nil
	}
	m.mu.Unlock()
}

// workspace is a workspace and what only the worker needs about it.
type workspace struct {
	rec  *pb.WorkspaceRecord
	sync ctxMutex // serializes Sync and ReleaseWorkspace volume access
	// syncRecvRepo, syncRecvCancel, and syncRecvGen (guarded by e.mu) track an
	// in-flight Sync that is still receiving its bundle over the network (before
	// any disk mutation or apply begins), so a newer Sync for the same repo can
	// supersede an interrupted/stalled upload without waiting for it to finish.
	syncRecvRepo   string
	syncRecvCancel context.CancelCauseFunc
	syncRecvGen    uint64
	// vm is held shared while something other than a command uses the
	// workspace's VM (a sync, a file read, a shell): retireVMs stops the VM
	// only while it holds it exclusively.
	vm         sync.RWMutex
	forking    bool               // guarded by e.mu: Store.Clone or cladefs prepare is in flight
	forkDone   chan struct{}      // guarded by e.mu: closed when in-flight fork finishes
	forkCancel context.CancelFunc // guarded by e.mu: cancels in-flight cladefs prepare on release
	// awaitingBase, guarded by e.mu, is set while its cladefs prepare waits
	// for its project's base: what runs meanwhile is the base's build.
	awaitingBase    bool
	pendingFork     *forkOutcome     // guarded by e.mu: fork outcome deferred while releasing
	checkoutPending *checkoutPending // guarded by e.mu: branch-head checkout deferred until fork completes
	releasing       bool             // guarded by e.mu: ReleaseWorkspace is in progress
	releaseQueued   bool             // guarded by e.mu: background release goroutine is queued
	syncing         bool             // guarded by e.mu: Sync RPC is in flight (receiving, waiting on capture, or applying)
	releaseDone     chan struct{}    // guarded by e.mu: closed when in-flight ReleaseWorkspace finishes
	releaseErr      error            // guarded by e.mu: error from the last ReleaseWorkspace attempt
	// vmUsed says a command has started in the workspace's current VM.
	// Guarded by e.mu.
	vmUsed bool
	// vmRetiring says a background retireOneVM goroutine is currently stopping
	// this workspace's VM while holding w.vm exclusively. vmRetiringForCapture
	// says that retirement is running TeardownForCapture (git pack compaction +
	// /work ownership walk), which is serialized per worker so multiple idle VMs
	// do not stampede cladefsd's DAX cache simultaneously. vmRetireDone closes
	// when that retirement finishes. Guarded by e.mu.
	vmRetiring           bool
	vmRetiringForCapture bool
	vmRetireDone         chan struct{}
	// migrationWaiters counts PrepareWorkspaceMigration calls waiting for
	// vmRetireDone so retireOneVM does not immediately start background
	// auto-capture ahead of a pending migration. Guarded by e.mu.
	migrationWaiters int
	// vmMeasured says a measurement started in the workspace's current VM,
	// which runs in the measurement's slice, its vCPUs pinned to the
	// measurement CPUs: it stops once nothing runs in it, a shell open in
	// it or not, and no measurement starts until it has. Guarded by e.mu.
	vmMeasured bool
	// vmBoot records the unit.VMBoot (custom vCPUs/memory) the workspace's
	// current VM booted with, so consecutive commands requesting the same VM
	// size reuse the warm VM while a different size triggers a clean reboot.
	// Guarded by e.mu.
	vmBoot unit.VMBoot
	// bootTimeouts counts consecutive ErrGuestdBootTimeout failures on this
	// workspace (guarded by e.mu). Reset on any successful start or sync;
	// reaching workspaceBootTimeoutRetireThreshold retires the workspace so a
	// stuck guest (e.g. hung XFS log recovery) does not wedge the session.
	bootTimeouts int
	// vmRetryAt is when to try again to stop its VM after stopping failed.
	// Guarded by e.mu.
	vmRetryAt time.Time
	// releaseRetryAt is when to start releasing a spent throwaway workspace
	// again, should the release last started fail. Guarded by e.mu.
	releaseRetryAt time.Time
	// capturePending says a command in this capture-eligible workspace exited 0
	// and its disk should be versioned as the project's new warm base once its
	// VM stops cleanly (or immediately on host-FUSE). captureEphemeral says
	// the pending capture is a retroactive promotion of a routine ephemeral
	// workspace whose build wrote substantial compiler cache / artifact bytes
	// (distinct from rec.CaptureBase, which tracks whether the underlying
	// cladefs cell is already bucket-backed). promoteChecking prevents
	// concurrent StatCell probes for the same workspace. Guarded by e.mu.
	capturePending   bool
	captureEphemeral bool
	promoteChecking  bool
	// capturing says runWorkspaceCapture is currently snapshotting & swapping
	// this workspace's cladefs cell; captureDone closes when it finishes.
	capturing   bool
	captureDone chan struct{}
	// snapshotting says SnapshotWorkspace is currently quiescing, promoting,
	// versioning, and swapping/releasing this workspace's cladefs cell;
	// snapshotDone closes when it finishes. Guarded by e.mu.
	snapshotting bool
	snapshotDone chan struct{}
	// migrating says w is moving to another node, or has yet to go on after
	// it moved here: nothing new starts in it. migrationCopying says the
	// target may copy its cells ahead. migrationFrozen says its cutover has
	// begun: nothing changes it any more, and its commands are not looked at.
	// migrationCut says that has got as far as its VM and cells
	// (rec.Suspended, rec.Move). migrationOps counts the steps under way, and
	// migratingSince is when one last began or ended (reapStaleMigrations).
	// Guarded by e.mu.
	migrating         bool
	migrationColdOnly bool
	migrationCopying  bool
	migrationFrozen   bool
	migrationCut      bool
	migrationOps      int
	migratingSince    time.Time
	// baseRequiresSteps says its project had setup steps when it forked, so
	// auto-capture refuses it while it has none of them (rec.StepHashes): an
	// unstepped bare OS image is never a project base.
	baseRequiresSteps bool
	// workDiskTotalBytes / workDiskAvailBytes record the latest guest /work
	// statfs reading reported by a command exit in this workspace, so
	// automatic base promotion refuses workspaces whose /work is nearly full
	// (board 16509). Guarded by e.mu.
	workDiskTotalBytes uint64
	workDiskAvailBytes uint64
}

func (w *workspace) ws() *pb.Workspace { return w.rec.Workspace }

// cpuSample is one cumulative CPU-nanosecond reading for a running command.
type cpuSample struct {
	at    time.Time
	nanos uint64
}

// command is a command and what only the worker needs about it.
type command struct {
	setupKey *setupKey // transient, only for repeatable VM setup
	rec      *pb.CommandRecord
	// expectedHead is the synced git commit SHA verified against /work/<repo>'s
	// on-disk HEAD before spawning the command (#12637).
	expectedHead string

	cpuSamples []cpuSample
	// idle is what is seen of it while it holds much of the node's memory,
	// to stop it should it sit idle on it (stopIdleHogs). Guarded by e.mu.
	idle      idleWatch
	followers int
	// profileSeq is the event that carries the command's profile to the
	// controller, once it ended with one (0 if not known).
	profileSeq int64
	// vmProfile holds the guest VM's final eBPF profile captured synchronously
	// in finishOutput (outside e.mu) before endBy marks the command ended, so
	// fast session teardown cannot race the vsock snapshot.
	vmProfile     *pb.CommandProfile
	vmProfileDone bool
	// freezeMu serializes freeze/thaw transitions on this command so a losing
	// soft-limit freeze or measurement hold cannot thaw a unit that another
	// transition paused or held. Always acquire freezeMu before e.mu.
	freezeMu sync.Mutex
	// stopping is set while Stop ends the command, which then owns its
	// ending: its unit exiting meanwhile is the stop, not a failure.
	stopping bool
	stopWhy  string
	stopBy   *byHand
	// timedOut is set as its hard time limit stops it: a stop that is its
	// own doing, as a failure is, unlike others (interrupted).
	timedOut bool
	// failure is the kind of failure its unit's end showed ("oom", "vm"),
	// which its output cannot: set as it ends, it wins over what the output
	// suggests.
	failure string
	// intervening is set while a hand stop, pause or resume is in flight
	// (including while diagnostics are taken outside e.mu), so another
	// intervention or background scheduler transition does not race it.
	// cancelDiag cancels any in-flight diagnostic capture when hard-limit
	// expiry or an engine stop takes precedence.
	intervening bool
	cancelDiag  context.CancelFunc
	// pendingThaw holds a thaw transition while Units.Thaw is in flight so
	// "resumed"/"thawed" is published only after Units.Thaw succeeds (or if
	// observe sees the unit exit immediately after thawing).
	pendingThaw              *pendingThaw
	lastProgressSave         time.Time
	progressDirty            bool
	progressFlushTimer       *time.Timer
	persistedPeakMemoryBytes int64
	persistedPeakHeldBytes   int64
	lastPeakSave             time.Time
	cacheSession             *cicache.Session
	// kept takes what hotbed-keep keeps of the commands inside it, and
	// keeping is how many of its requests are being handled (admitKept).
	kept    *kept.Log
	keeping int
	// admitting is set while admit() is creating tmpDir and starting the unit
	// outside e.mu; admitDone closes once admit finishes (including cleanup if
	// Stop cancelled it mid-admit). admitStopErr records a Units.Stop failure
	// during the stop-vs-admit race so the waiting Stop returns it.
	admitting bool
	admitDone chan struct{}
	// startOOMKills snapshots the host /proc/vmstat oom_kill counter when the
	// command starts so a machined Firecracker SIGKILL after a host OOM kill is
	// reported as a host OOM kill instead of a bare signal 9.
	startOOMKills    int64
	hasStartOOMKills bool
	admitStopErr     error
	// deactivating is set when systemd reports the unit loaded and not yet
	// exited, but no longer active (ActiveState=deactivating, e.g. OOMPolicy=stop):
	// freeze and thaw fail on it while systemd finishes tearing it down.
	deactivating bool
	// waiting is the kind of wait a queued command last said it had.
	waiting     string
	bootRetryAt time.Time // throttle rejected VM memory allocations between admission kicks
	// tmpGone closes once its temporary directory is removed; nil until it
	// ends in this worker's life.
	tmpGone chan struct{}
	// lastFreshenStep, lastFreshenDone, lastFreshenGitDone, and
	// lastFreshenGitStatus track the last step/phase progress broadcast for a
	// freshen command.
	lastFreshenStep      int
	lastFreshenDone      bool
	lastFreshenGitDone   bool
	lastFreshenGitStatus string
	lastFreshenGitPct    float64
	lastFreshenHasGitPct bool
	// managedFreshen is non-nil for VM / cladefs-FUSE base builds scheduled
	// through Engine admission control and finalized by EnsureProjectBase.
	managedFreshen *managedFreshen
	// freshenSetupHash is projectSetupHash(p) when this freshen command started.
	freshenSetupHash string
	out              *output
}

// newCommand makes the engine's command for rec.
func (e *Engine) newCommand(rec *pb.CommandRecord) *command {
	logPath, err := e.logPath(rec.Command.Id)
	if err != nil {
		slog.Error("invalid command ID for log path", "command", rec.Command.Id, "err", err)
	}
	return &command{
		rec:                      rec,
		out:                      newOutput(logPath),
		persistedPeakMemoryBytes: rec.PeakMemoryBytes,
		persistedPeakHeldBytes:   rec.PeakHeldBytes,
	}
}

func (c *command) cmd() *pb.Command { return c.rec.Command }

// interrupted says whether c, ended, was stopped before it finished through
// no fault of its own: by hand, by the node (idle on much memory, queued too
// long, its base superseded), or by the worker restarting. One stopped by its
// hard time limit ran too long, which it would again; one that ended failed
// (its exit, a signal, OOM, its VM
// ending) failed. A base's freshen interrupted is no failure of the base's
// steps: the next run builds it again (issue 49). Call with e.mu held.
func (c *command) interrupted() bool {
	return c.cmd().State == cancelled && !c.timedOut
}
func (c *command) unitName() string { return "hotbed-" + c.cmd().Id }

// runtimeTarget returns the WorkspaceRuntime target ID for c: its temporary
// base VM ID for VM base freshens, or its workspace ID for workspace commands.
func (c *command) runtimeTarget() string {
	if c != nil && c.managedFreshen != nil && c.managedFreshen.vmID != "" {
		return c.managedFreshen.vmID
	}
	return c.cmd().WorkspaceId
}

// NewEngine loads the worker's state from dir.
func NewEngine(ctx context.Context, cfg EngineConfig) (*Engine, error) {
	switch {
	case cfg.BaseImage == nil && cfg.VM == nil:
		return nil, errors.New("worker engine requires BaseImage unless its workspaces are all VMs (a VM backend)")
	case cfg.BaseImage == nil:
	case cfg.BaseSpec == (baseimage.Spec{}):
		cfg.BaseSpec = cfg.BaseImage.Spec
	case cfg.BaseSpec != cfg.BaseImage.Spec:
		return nil, errors.New("worker engine's BaseSpec differs from its BaseImage's Spec; set one")
	}
	if cfg.LogLimit == (cmdlog.Limit{}) {
		cfg.LogLimit = DefaultLogLimit
	}
	if err := cfg.LogLimit.Check(); err != nil {
		return nil, err
	}
	cred, home, err := lookupUser(cfg.User)
	if err != nil {
		return nil, err
	}
	// The command user runs git in volumes below the state directory and
	// reads sync bundles from it, so it may pass through (not list) them.
	for _, d := range []string{"", "logs", "bundles", "profiles"} {
		dir := filepath.Join(cfg.Dir, d)
		if err := os.MkdirAll(dir, 0o711); err != nil {
			return nil, err
		}
		if err := os.Chmod(dir, 0o711); err != nil {
			return nil, err
		}
	}
	if err := cmdlog.CheckPunch(filepath.Join(cfg.Dir, "logs")); err != nil {
		return nil, err
	}
	containersConf, err := writeContainersConf(cfg.Dir)
	if err != nil {
		return nil, err
	}
	d, err := openDB(ctx, filepath.Join(cfg.Dir, "worker.db"))
	if err != nil {
		return nil, err
	}
	hostKey, hostPub, err := newShellHostKey()
	if err != nil {
		d.close()
		return nil, err
	}
	bgCtx, bgCancel := context.WithCancelCause(context.Background())
	e := &Engine{
		cfg: cfg, db: d, cred: cred, home: home,
		containersConf:   containersConf,
		freshenBudget:    newFreshenBudget(cfg.Freshen, d.saveFreshenBudget),
		pendingFreshens:  map[string]*pendingOptionalFreshen{},
		bgFreshenCancels: map[string]*bgFreshenHandle{},
		bases:            map[string]*pb.Base{},
		finalizingBases:  map[string]bool{},
		preparingBases:   map[string]string{},
		baseBuilds:       map[string]*pb.BaseBuildRecord{},
		baseImages:       map[string]string{},
		workspaces:       map[string]*workspace{},
		importing:        map[string]bool{},
		commands:         map[string]*command{},
		projectSteps:     map[string]*pb.ProjectSteps{},
		usage:            &pb.NodeUsage{},
		disk:             &pb.DiskUsage{},
		active:           map[string]bool{},
		vouched:          map[string]time.Time{},
		shellHostKey:     hostKey,
		shellHostPub:     hostPub,
		shellTickets:     map[string]*shellTicket{},
		shells:           map[string]*activeShell{},
		kick:             make(chan struct{}, 1),
		outputKick:       make(chan struct{}, 1),
		collect:          make(chan struct{}, 1),
		stepc:            make(chan struct{}, 1),
		updated:          make(chan struct{}),
		bgCtx:            bgCtx,
		bgCancel:         bgCancel,
		streamsDone:      make(chan struct{}),
	}
	e.sampleObjectStore = func(ctx context.Context) (*pb.ObjectStoreStats, error) {
		if b := e.cladefs(); b != nil {
			return b.SampleObjectStore(ctx)
		}
		return nil, nil
	}
	if e.resources, err = cfg.System.Resources(); err != nil {
		bgCancel(nil)
		d.close()
		return nil, err
	}
	e.resources.Version = version.String()
	if p := e.cladefsStoppedMarkerPath(); p != "" {
		if _, err := os.Stat(p); err == nil {
			e.systemUpgrading = true
			slog.Info("restored cladefs system upgrade hold from marker after worker restart", "marker", p)
		}
	}
	if err := e.loadKnown(); err != nil {
		// It is only what was read before: read it again.
		slog.Warn("forgetting what the node knew of its projects' setups", "err", err)
	}
	if cfg.VM != nil {
		isDarwin := cfg.VM.DaemonManagedMachined()
		vcpus, memMiB := defaultVMSize(e.resources, isDarwin)
		cfg.VM.SetHostDefaults(vcpus, memMiB)
		if goruntime.GOOS == "darwin" {
			cfg.VM.SetMemoryBudget(hostVMMemoryBudgetMiB(e.resources, isDarwin))
		}
		if cfg.Runtime == nil {
			e.cfg.Runtime = cfg.VM.Runtime()
		}
		if cfg.RuntimeFor == nil {
			e.cfg.RuntimeFor = e.isVMWorkspace
		}
	}
	if b := e.cladefs(); b != nil {
		e.resources.Runtimes = b.Runtimes()
		e.resources.Capabilities = []string{"http-proxy", "snapshots", "capture-base", "capture-resume", "base-image", CapOutputFilter, CapOutputKeep}
		if cfg.VM != nil {
			e.resources.Capabilities = append(e.resources.Capabilities, "move")
			if cfg.VM.CanSuspend() {
				e.resources.Capabilities = append(e.resources.Capabilities, "move-running")
				e.resources.CpuTemplate = cfg.VM.CPUTemplate()
			}
		}
	} else if cfg.Runtime != nil {
		e.resources.Runtimes = []string{cfg.Runtime.Kind()}
		e.resources.Capabilities = []string{"http-proxy", CapOutputFilter, CapOutputKeep}
	} else {
		e.resources.Runtimes = []string{runtime.KindCladefs}
		e.resources.Capabilities = []string{"http-proxy", CapOutputFilter, CapOutputKeep}
	}
	if !cfg.DisableNativeHost && (cfg.EnableNativeHost || goruntime.GOOS == "darwin") {
		e.native = newNativeHostExecutor()
		if err := e.installNativeKeep(); err != nil {
			bgCancel(nil)
			d.close()
			return nil, err
		}
		if !slices.Contains(e.resources.Runtimes, runtime.KindHost) {
			e.resources.Runtimes = append(e.resources.Runtimes, runtime.KindHost)
		}
	}
	if cfg.Bench != nil {
		e.resources.BenchCpus = cfg.Bench.CPUs().String()
	}
	e.host = unitExecutor{units: cfg.Units, wallClock: cfg.Now == nil}
	if e.cfg.Runtime != nil {
		_, uid, gid := e.guestIdentity()
		e.guest = newGuestExecutor(e.bgCtx, e.cfg.Runtime, cfg.Units, uid, gid)
		e.guest.isVMQuiescent = e.isVMQuiescent
		e.guest.now = e.now
	}
	if err := e.load(); err != nil {
		bgCancel(nil)
		d.close()
		return nil, fmt.Errorf("load worker state: %w", err)
	}
	if e.boot.Quarantine != "" {
		return e, nil
	}
	for name, k := range e.repoSteps.allKnown() {
		e.saveProjectSteps(name, k.At, k.Steps)
	}
	for _, c := range e.commands {
		// A guest command that ran on as the worker restarted is the guest
		// executor's again, its log pumped on from where it was.
		// One of a workspace that is frozen is once it goes on.
		if w := e.workspaces[c.cmd().WorkspaceId]; w != nil && w.migrationFrozen {
			continue
		}
		if started(c.cmd().State) && e.runsInGuest(c) {
			if lp, lerr := e.logPath(c.cmd().Id); lerr == nil {
				e.guest.register(e.ref(c), lp)
			}
		}
	}
	// Start centralized git auth (and wire its socket into the VM backend)
	// before spawning resumed base builds or workspace prepares, which run
	// `git ls-remote` / boot VMs immediately (board 15083).
	if cfg.GitAuth != nil {
		ga, err := gitauth.Start(cfg.Dir, cred, cfg.GitAuth)
		if err != nil {
			bgCancel(nil)
			d.close()
			return nil, fmt.Errorf("start git-auth helper: %w", err)
		}
		e.gitAuth = ga
		if e.cfg.VM != nil {
			e.cfg.VM.SetGitAuthHostSock(ga.SockPath())
		}
	}
	if cfg.CFAuth != nil {
		cfCfg := *cfg.CFAuth
		if cfCfg.StateDir == "" {
			cfCfg.StateDir = cfg.Dir
		}
		if cfCfg.Cred == nil {
			cfCfg.Cred = cred
		}
		ca, err := cfauth.Start(cfCfg)
		if err != nil {
			if e.gitAuth != nil {
				_ = e.gitAuth.Close()
			}
			bgCancel(nil)
			d.close()
			return nil, fmt.Errorf("start cf-auth helper: %w", err)
		}
		e.cfAuth = ca
		if e.cfg.VM != nil {
			e.cfg.VM.SetCFAuthHostSock(ca.SockPath())
		}
	}
	ps, err := cmdprogress.Start(cmdprogress.Config{
		StateDir: cfg.Dir,
		Cred:     cred,
		Handler:  engineProgressHandler{e: e},
	})
	if err != nil {
		if e.cfAuth != nil {
			_ = e.cfAuth.Close()
		}
		if e.gitAuth != nil {
			_ = e.gitAuth.Close()
		}
		bgCancel(nil)
		d.close()
		return nil, fmt.Errorf("start command progress server: %w", err)
	}
	e.progress = ps
	e.ciCache = cicache.New(filepath.Join(cfg.Dir, "ci-cache"))
	for _, c := range e.commands {
		if tok := c.rec.GetProgressToken(); tok != "" {
			e.registerProgress(c)
		}
	}
	if e.cfg.VM != nil {
		e.cfg.VM.SetProgressHostSock(ps.SockPath())
		e.cfg.VM.SetBeforeVMStop(e.keepStoppingVMProfile)
	}
	e.initSandboxes()
	e.sweepOrphans(ctx)
	e.startResumedBaseBuilds()
	e.startResumedPrepares(ctx)
	return e, nil
}

func (e *Engine) load() error {
	st := e.readCladefsStore()
	e.mu.Lock()
	e.cladefsStore = st
	e.mu.Unlock()
	moved, err := e.cladefsStoreMoved()
	if err != nil {
		return fmt.Errorf("read the cladefs bucket recorded: %w", err)
	}
	if err := e.db.all("base", func() proto.Message { return &pb.Base{} }, func(m proto.Message) {
		b := m.(*pb.Base)
		e.bases[b.Id] = b
	}); err != nil {
		return err
	}
	if err := e.db.all("workspace", func() proto.Message { return &pb.WorkspaceRecord{} }, func(m proto.Message) {
		r := m.(*pb.WorkspaceRecord)
		// A VM that outlived the worker may have run a command already, so
		// none is taken for fresh: the next command boots its own.
		e.workspaces[r.Workspace.Id] = &workspace{rec: r, vmUsed: r.Workspace.Runtime == runtime.KindVM,
			vmMeasured: e.cfg.VM != nil && e.cfg.VM.MeasuredVM(r.Workspace.Id)}
		if len(r.Move) > 0 || r.Suspended != nil {
			// The next step settles whether it goes on here.
			e.workspaces[r.Workspace.Id].freezeLocked(time.Time{})
		}
		if r.Workspace.Runtime == runtime.KindHost {
			e.hostWorkspaces.Store(r.Workspace.Id, struct{}{})
		}
		if r.Workspace.Runtime == runtime.KindVM {
			e.vmWorkspaces.Store(r.Workspace.Id, struct{}{})
			// Every workspace not released keeps the cell its record names,
			// whatever its state: one preparing while it catches up on its
			// setup boots on it again (issue 53), and one failed deletes it
			// on release.
			if b := e.cladefs(); b != nil && r.Workspace.State != released && !moved {
				b.RestoreWorkspaceCell(r.Workspace.Id, r.Workspace.GetCladefsCell(), r.GetCaptureBase(), r.GetPreserveCaptureCell())
			}
		}
	}); err != nil {
		return err
	}
	if err := e.db.all("command", func() proto.Message { return &pb.CommandRecord{} }, func(m proto.Message) {
		r := m.(*pb.CommandRecord)
		// A command that was running when the worker stopped is still a
		// systemd unit; the next tick reads how it is doing.
		e.commands[r.Command.Id] = e.newCommand(r)
	}); err != nil {
		return err
	}
	if err := e.db.all("project_steps", func() proto.Message { return &pb.ProjectSteps{} }, func(m proto.Message) {
		ps := m.(*pb.ProjectSteps)
		e.projectSteps[ps.Project] = ps
	}); err != nil {
		return err
	}
	// Before the host's boot is checked: a shell is no work a reboot could have
	// interrupted, nor one that quarantines the node.
	e.endLostShells()
	if err := e.checkHostBoot(); err != nil || e.boot.Quarantine != "" {
		return err
	}
	if moved {
		if err := e.leaveCladefsStore(); err != nil {
			return fmt.Errorf("forget the cells of the cladefs bucket left: %w", err)
		}
	}
	if err := e.loadBaseBuilds(); err != nil {
		return err
	}
	if raw, err := e.db.loadFreshenBudget(); err != nil {
		slog.Warn("load persisted freshen budget", "err", err)
	} else if len(raw) > 0 {
		if err := e.freshenBudget.load(raw); err != nil {
			slog.Warn("decode persisted freshen budget", "err", err)
		}
	}
	// On upgrade, seed missing measurements before a shared capture can
	// supersede and collect the last locally built base.
	for _, b := range e.bases {
		if b.PeakMemoryBytes > 0 && e.freshenBudget.heldBytes(b.Project) == 0 {
			e.freshenBudget.recordHeld(b.Project, e.freshenPeak(b.Project), false)
		}
	}
	e.reconcileLoaded()
	return nil
}

// startBgLocked spawns fn as a tracked engine background goroutine unless Close
// has started. Holding e.mu across the closing check and bg.Add(1) ensures
// bg.Add never races with Close's bg.Wait. Call with e.mu held.
func (e *Engine) startBgLocked(fn func(ctx context.Context)) bool {
	if e.closing || e.boot.Quarantine != "" {
		return false
	}
	e.bg.Add(1)
	ctx := e.bgCtx
	go func() {
		defer e.bg.Done()
		fn(ctx)
	}()
	return true
}

// watchExitBgLocked spawns watchExit as a tracked background goroutine whose
// context cancels when either ctx or the engine's lifecycle context ends.
// Call with e.mu held.
func (e *Engine) watchExitBgLocked(ctx context.Context, c *command) {
	x, r := e.executorFor(c), e.ref(c)
	r.slice = e.sliceOf(c)
	e.startBgLocked(func(bgCtx context.Context) {
		watchCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(bgCtx, cancel)
		defer stop()
		e.watchExit(watchCtx, x, r)
	})
}

// DrainStreams ends long-lived streaming RPCs (FollowLog, WatchWorkspace) so
// HTTP server shutdown does not block waiting on its own streams while
// in-flight unary RPCs drain gracefully. It is safe to call more than once.
func (e *Engine) DrainStreams() {
	e.streamsOnce.Do(func() {
		if e.streamsDone != nil {
			close(e.streamsDone)
		}
	})
}

// Close releases the database and stops active shells, tracked background work,
// and the local git-auth helper socket. Detached commands keep running.
func (e *Engine) Close() error {
	e.DrainStreams()
	e.mu.Lock()
	e.closing = true
	e.bgCancel(errWorkerStopping)
	_ = e.waitKept(context.Background(), "")
	var outs []*output
	var keptLogs []*kept.Log
	for _, c := range e.commands {
		c.stopProgressTimerLocked()
		if c.progressDirty && api.Live(c.cmd().State) {
			// Said just before: the next worker is to know it too.
			e.saveCommand(c, change{what: "progress"})
		}
		c.progressDirty = false
		if c.out != nil {
			outs = append(outs, c.out)
		}
		peakDirty := api.Live(c.cmd().State) &&
			(c.rec.PeakMemoryBytes > c.persistedPeakMemoryBytes || c.rec.PeakHeldBytes > c.persistedPeakHeldBytes)
		if c.noteKept() || peakDirty {
			if err := e.db.keepCommand(c.cmd().Id, c.rec); err != nil {
				slog.Error("save command state on shutdown", "command", c.cmd().Id, "err", err)
			} else {
				c.persistedPeakMemoryBytes = c.rec.PeakMemoryBytes
				c.persistedPeakHeldBytes = c.rec.PeakHeldBytes
			}
		}
		if c.kept != nil {
			keptLogs = append(keptLogs, c.kept)
		}
	}
	e.mu.Unlock()
	if e.progress != nil {
		_ = e.progress.Close()
		// A finished HTTP write may still be buffered on the worker side
		// of a guest's vsock bridge. Bound the wait across all VMs.
		if e.cfg.VM != nil && e.cfg.VM.Manager() != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := e.cfg.VM.Manager().DrainProgress(ctx); err != nil {
				slog.Warn("drain VM progress responses", "err", err)
			}
			cancel()
		}
	}
	for _, o := range outs {
		o.stopTimestampWatch()
	}
	for _, l := range keptLogs {
		_ = l.Close() // the next worker goes on with it
	}
	e.stopAllShells(shellWorkerGone)
	e.bg.Wait()
	if e.guest != nil {
		e.guest.Close()
	}
	if e.native != nil {
		e.native.Close()
	}
	if e.cfAuth != nil {
		_ = e.cfAuth.Close()
	}
	if e.gitAuth != nil {
		_ = e.gitAuth.Close()
	}
	return e.db.close()
}

// Run drives the node until ctx ends: commands every second, samples every
// report interval, disk usage, old bases and volumes released workspaces
// still hold every two minutes. Bases are
// built only when a workspace asks for one, never here.
func (e *Engine) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	sample := time.NewTicker(api.ReportInterval)
	defer sample.Stop()
	usage := time.NewTicker(2 * time.Minute)
	defer usage.Stop()
	e.sample(ctx)
	e.MeasureDisk(ctx)
	e.sweepTmp()
	e.pruneLogs()
	e.mu.Lock()
	for _, c := range e.commands {
		if started(c.cmd().State) {
			e.watchExitBgLocked(ctx, c)
		}
	}
	e.mu.Unlock()
	e.thawStrays(ctx)
	e.settleBench(ctx)
	// Poll surviving commands right away so heartbeats report live memory/CPU
	// without waiting for the first 1s tick after a worker self-upgrade.
	e.step(ctx)
	// Volumes left busy before a restart go now, not two minutes on.
	e.collectSoon()
	for {
		// Prioritize cancellation over ready tickers/signals so shutdown
		// never runs extra step/reconcile passes on an already-canceled ctx.
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.step(ctx)
		case <-e.stepc:
			e.step(ctx)
		case <-sample.C:
			e.sample(ctx)
		case <-e.collect:
			e.collectWorkspaces(ctx)
			e.collectBases(ctx)
			e.collectBaseImages(ctx)
		case <-usage.C:
			e.collectWorkspaces(ctx)
			e.collectBases(ctx)
			e.collectBaseImages(ctx)
			e.reconcileVMOrphans(ctx, false)
			e.MeasureDisk(ctx)
			e.pruneEvents()
			e.pruneLogs()
			e.pruneProfiles()
			go e.keepVMProfiles(ctx)
		}
	}
}

// Kicked is signalled whenever an event was written.
func (e *Engine) Kicked() <-chan struct{} { return e.kick }

// OutputKicked is signalled whenever a command's lifecycle changes so the live
// output pusher wakes immediately.
func (e *Engine) OutputKicked() <-chan struct{} { return e.outputKick }

// outputTarget is a log to push to the controller: a command's output, or
// its kept log.
type outputTarget struct {
	id      string
	kept    bool
	logPath string
	ended   bool
}

// stream names the target among all a worker pushes.
func (t outputTarget) stream() string {
	if t.kept {
		return cmdlog.KeptPath(t.id)
	}
	return t.id
}

// outputTargets returns the log of every command currently tracked in memory
// (live and recently ended), and the kept log of each that has one.
func (e *Engine) outputTargets() []outputTarget {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.commands) == 0 {
		return nil
	}
	out := make([]outputTarget, 0, len(e.commands))
	for id, c := range e.commands {
		if c.cmd().Ssh { // its output is not kept
			continue
		}
		t := outputTarget{
			id:      id,
			logPath: filepath.Join(e.logsDir(), id+".log"),
			ended:   !api.Live(c.cmd().State),
		}
		out = append(out, t)
		if c.cmd().Kept != nil {
			t.kept, t.logPath = true, cmdlog.KeptPath(t.logPath)
			out = append(out, t)
		}
	}
	return out
}

// stepSoon asks Run to step now rather than at its next tick: a command was
// queued, or one may have ended.
func (e *Engine) stepSoon() {
	select {
	case e.stepc <- struct{}{}:
	default:
	}
}

// watchExit steps as soon as a command's unit has exited. The tick would
// notice too, a second later.
func (e *Engine) watchExit(ctx context.Context, x commandExecutor, r cmdRef) {
	if err := x.Wait(ctx, r); err != nil {
		if ctx.Err() == nil {
			slog.Warn("watch command for its exit", "unit", r.unit, "err", err)
		}
		return
	}
	e.stepSoon()
}

// notify wakes everyone waiting on updated. Call with e.mu held.
func (e *Engine) notify() {
	close(e.updated)
	e.updated = make(chan struct{})
}

// collectSoon asks Run to delete the bases no one needs any more and the
// volumes released workspaces still name.
func (e *Engine) collectSoon() {
	select {
	case e.collect <- struct{}{}:
	default:
	}
}

func (e *Engine) changed() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
	select {
	case e.outputKick <- struct{}{}:
	default:
	}
}

func (e *Engine) now() time.Time {
	if e.cfg.Now != nil {
		return e.cfg.Now()
	}
	return time.Now()
}

func (e *Engine) nowMs() int64 { return e.now().UnixMilli() }

// setProjects records the projects this node keeps bases of, as the reply
// to a heartbeat sent at asOf has them. The bases of a project it no longer
// keeps go stale, so they are deleted once no workspace uses them.
func (e *Engine) setProjects(projects []*pb.HostedProject, asOf time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	next := map[string]*pb.HostedProject{}
	aliasToProject := map[string]*pb.HostedProject{}
	for _, p := range projects {
		next[p.Name] = p
		for _, alias := range p.GetAliases() {
			if alias != "" && alias != p.Name {
				aliasToProject[alias] = p
			}
		}
	}
	e.projects = next
	for name, at := range e.vouched {
		if next[name] != nil || at.Before(asOf) {
			delete(e.vouched, name) // the reply is the newer word
		}
	}
	// Carry warm bases across project renames before marking removed projects stale.
	if len(aliasToProject) > 0 {
		cb := e.cladefs()
		for oldName, p := range aliasToProject {
			if next[oldName] != nil {
				continue
			}
			repoRenames := map[string]string{}
			for _, r := range p.GetRepos() {
				for _, alias := range r.GetAliasIds() {
					if alias != "" && alias != r.GetId() {
						repoRenames[alias] = r.GetId()
					}
				}
			}
			if cb != nil {
				cb.heldBases().renameProject(oldName, p.Name, repoRenames)
			}
			for _, b := range e.bases {
				if b.Project != oldName || b.State == stale {
					continue
				}
				b.Project = p.Name
				if b.CladefsCell != nil && b.CladefsCell.Project == oldName {
					b.CladefsCell.Project = p.Name
				}
				for _, br := range b.Repos {
					if mapped, ok := repoRenames[br.Repo]; ok {
						br.Repo = mapped
					}
				}
				e.saveBase(b, change{what: "renamed", detail: oldName + " -> " + p.Name})
			}
		}
	}
	removed := false
	for _, b := range e.bases {
		if e.projectRemoved(b.Project) && (b.State == warm || b.State == broken) {
			b.State = stale
			e.saveBase(b, change{what: "stale", detail: "the node no longer keeps its project"})
			removed = true
		}
	}
	if removed {
		e.collectSoon()
	}
}

// repoAliasesLocked returns any pre-rename repo IDs aliased to repo in project.
// Call with e.mu held.
func (e *Engine) repoAliasesLocked(project, repo string) []string {
	p := e.projects[project]
	if p == nil {
		for _, cand := range e.projects {
			if slices.Contains(cand.GetAliases(), project) {
				p = cand
				break
			}
		}
	}
	if p == nil {
		return nil
	}
	for _, r := range p.GetRepos() {
		if r.GetId() == repo {
			if len(r.GetAliasIds()) == 0 {
				return nil
			}
			return slices.Clone(r.GetAliasIds())
		}
	}
	return nil
}

// repoAliasesForWorkspace returns any pre-rename repo IDs aliased to repo in
// workspace wsID's project.
func (e *Engine) repoAliasesForWorkspace(wsID, repo string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	w := e.workspaces[wsID]
	if w == nil {
		return nil
	}
	return e.repoAliasesLocked(w.ws().Project, repo)
}

// projectRemoved says whether the controller has said this node no longer
// keeps a project's bases: a heartbeat's reply that does not list it, newer
// than any workspace request that carried it. Call with e.mu held.
func (e *Engine) projectRemoved(name string) bool {
	if e.projects == nil || e.projects[name] != nil {
		return false
	}
	_, vouched := e.vouched[name]
	return !vouched
}

func (e *Engine) projectLock(name string) *sync.Mutex {
	m, _ := e.projectLocks.LoadOrStore(name, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// Sample measures the machine's load and memory now, for the next report;
// Sample reads the node's CPU, memory and pressure; Run calls sample(ctx)
// every api.ReportInterval so shutdown cancels in-flight probes promptly.
func (e *Engine) Sample() {
	e.sample(context.Background())
}

func (e *Engine) sample(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// What the machine's OS cannot measure (errors.ErrUnsupported: macOS
	// has no PSI) is reported as zero, unlogged.
	warn := func(what string, err error) {
		if err != nil && !errors.Is(err, errors.ErrUnsupported) && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			slog.Warn("sample "+what, "err", err)
		}
	}
	cpu, err := e.cfg.System.CPU()
	warn("cpu", err)
	mem, err := e.cfg.System.Meminfo()
	warn("memory", err)
	memP, err := e.cfg.System.Pressure("memory")
	warn("memory pressure", err)
	cpuP, err := e.cfg.System.Pressure("cpu")
	warn("cpu pressure", err)
	oom, err := e.cfg.System.OOMKills()
	warn("oom kills", err)
	objStore, objErr := e.sampleObjectStore(ctx)
	var checkBinaryStale, binaryStale bool
	var binaryStaleDetail string
	if (e.cladefs() != nil && !e.daemonManagedMachined()) || (e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.CladefsdBin != "") {
		checkBinaryStale = true
		binPath := defaultCladefsdBin
		if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.CladefsdBin != "" {
			binPath = e.cfg.SystemUpgradeOps.CladefsdBin
		}
		if e.cladefsdBinaryNewerThanService(ctx, binPath, defaultCladefsdService) {
			binaryStale = true
			binaryStaleDetail = fmt.Sprintf("%s on disk is newer than running %s; run `hotbed system upgrade` to restart %s", binPath, defaultCladefsdService, defaultCladefsdService)
		}
	}
	// The disk's free space is a statfs, read each sample: the disk hold
	// lets work go as soon as space is freed, and the free space reported is
	// df's of now (issue 43), not of the last volume walk (MeasureDisk).
	sp, spErr := e.cfg.Store.Space(ctx)
	warn("disk space", spErr)
	e.mu.Lock()
	if spErr == nil && e.disk != nil {
		e.setSpaceLocked(sp, e.disk.BasesBytes, e.disk.ForksExclusiveBytes)
	}
	e.oomKills = oom
	if objStore != nil {
		e.objectStore = objStore
	}
	if mem.Total > 0 {
		e.lastMem = mem
	}
	e.usage = &pb.NodeUsage{
		CpuBusy:         cpu.Busy,
		MemoryUsedBytes: e.reportedMemUsedLocked(mem),
		SwapUsedBytes:   mem.SwapTotal - mem.SwapFree,
		CpuPressure:     cpuP,
		MemoryPressure:  memP,
	}
	now := e.now()
	e.cpu.weigh(now, cpuP, cpu.Busy)
	e.weighMemPressure(memP)
	if objStore != nil || objErr != nil {
		e.cladefsd.weigh(now, objStore, objErr)
	}
	var clearUpgradeHold bool
	if objStore != nil && objErr == nil && e.systemUpgrading && e.systemUpgradeRuns == 0 {
		e.systemUpgrading = false
		clearUpgradeHold = true
		slog.Info("cladefsd answered counters; clearing leftover system upgrade hold")
	}
	if checkBinaryStale {
		e.cladefsd.weighBinaryStale(now, binaryStale, binaryStaleDetail)
	}
	wasHeld := e.held.kind != ""
	e.weighHold(now)
	cleared := (wasHeld && e.held.kind == "") || clearUpgradeHold
	e.scheduleGuestCacheReclaimLocked(now, mem, memP)
	e.mu.Unlock()
	if clearUpgradeHold {
		e.persistSystemUpgradeHold(false)
	}
	if cleared {
		e.stepSoon()
	}
}

// MeasureDisk reads the filesystem's space and what each base and
// workspace holds. Usage walks volumes on btrfs, so it runs rarely.
func (e *Engine) MeasureDisk(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	sp, err := e.cfg.Store.Space(ctx)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			slog.Warn("measure disk", "err", err)
		}
		return
	}
	e.mu.Lock()
	vols := map[string]string{}
	for _, b := range e.bases {
		if isCladefsBase(b) {
			continue
		}
		if b.State == pb.BaseState_BASE_STATE_FAILED {
			b.SizeBytes = 0
			continue
		}
		vols["b:"+b.Id] = baseVolume(b.Project, b.Generation)
	}
	cells := map[string]*pb.CladefsCell{}
	for _, w := range e.workspaces {
		if !wsHasVolume(w.rec) {
			continue
		}
		if cell, vol := e.diskSourceLocked(w); cell != nil {
			cells[w.ws().Id] = cell
		} else if vol != "" {
			vols["w:"+w.ws().Id] = vol
		}
	}
	e.mu.Unlock()
	cellOwn := e.measureCells(ctx, cells)
	governed := e.measureGoverned(ctx)
	use := map[string]storage.Usage{}
	for k, v := range vols {
		if ctx.Err() != nil {
			return
		}
		u, err := e.cfg.Store.Usage(ctx, v)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return
			}
			if errors.Is(err, storage.ErrNotFound) && !e.volumeExpected(k) {
				continue
			}
			slog.Warn("measure volume", "volume", v, "err", err)
			continue
		}
		use[k] = u
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var bases, forks int64
	for _, b := range e.bases {
		if u, ok := use["b:"+b.Id]; ok {
			b.SizeBytes = u.Referenced
		}
		if b.State != pb.BaseState_BASE_STATE_STALE && b.State != pb.BaseState_BASE_STATE_FAILED {
			bases += b.SizeBytes
		}
	}
	for _, w := range e.workspaces {
		ws := w.ws()
		if u, ok := use["w:"+ws.Id]; ok {
			noteWorkspaceDisk(ws, u.Exclusive)
			ws.SharedBytes = max(0, u.Referenced-u.Exclusive)
		}
		if own, ok := cellOwn[ws.Id]; ok {
			noteWorkspaceDisk(ws, own)
		}
		if wsHasVolume(w.rec) {
			forks += ws.ExclusiveBytes
		}
	}
	e.governed = governed
	e.setSpaceLocked(sp, bases, forks)
}

// setSpaceLocked records the disk's space sp, of which bases and forks hold
// what they do. Call with e.mu held.
func (e *Engine) setSpaceLocked(sp storage.Space, bases, forks int64) {
	e.diskBytes = sp.Size
	e.disk = &pb.DiskUsage{BasesBytes: bases, ForksExclusiveBytes: forks, OtherBytes: max(0, sp.Size-sp.Free-bases-forks), FreeBytes: sp.Free}
}

// cellMeasureWait bounds asking cladefsd what the workspaces' cells hold,
// all of them concurrently: MeasureDisk runs in the engine's loop.
var cellMeasureWait = 5 * time.Second

const cellMeasureConcurrency = 8

// cellDisappearedLocked reports whether a NotFound error from CellDiskBytes
// for (id, cell) is expected because the workspace was removed, failed,
// swapped onto another cell, or is mid-capture/snapshot/migration (which drops
// the old cell before publishing the replacement cell ID). Call with e.mu held.
func (e *Engine) cellDisappearedLocked(id string, cell *pb.CladefsCell) bool {
	w, exists := e.workspaces[id]
	if !exists || w.ws().State == released || w.ws().State == failedWS || w.releasing || w.capturing || w.snapshotting || w.migrating {
		return true
	}
	cur := w.ws().GetCladefsCell()
	return cur == nil || cur.GetTenant() != cell.GetTenant() || cur.GetCell() != cell.GetCell()
}

// measureCells asks cladefsd what each workspace's cell takes of the disk
// (CellDiskBytes), by workspace ID; one it cannot measure is left out, and
// the first failure logged, with how many failed. Queries run concurrently
// (up to cellMeasureConcurrency) so a node with many workspaces does not
// exhaust cellMeasureWait serially under heavy cladefsd I/O.
func (e *Engine) measureCells(ctx context.Context, cells map[string]*pb.CladefsCell) map[string]int64 {
	b := e.cladefs()
	if b == nil || len(cells) == 0 {
		return nil
	}
	isGone := func(id string, cell *pb.CladefsCell) bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.cellDisappearedLocked(id, cell)
	}
	return measureCellsWith(ctx, cells, b.CellDiskBytes, isGone)
}

func measureCellsWith(
	ctx context.Context,
	cells map[string]*pb.CladefsCell,
	stat func(context.Context, *pb.CladefsCell) (int64, error),
	isGone func(id string, cell *pb.CladefsCell) bool,
) map[string]int64 {
	cctx, cancel := context.WithTimeout(ctx, cellMeasureWait)
	defer cancel()
	out := make(map[string]int64, len(cells))
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		failed int
		first  error
	)
	sem := make(chan struct{}, min(len(cells), cellMeasureConcurrency))
	for id, cell := range cells {
		wg.Add(1)
		sem <- struct{}{}
		go func(id string, cell *pb.CladefsCell) {
			defer wg.Done()
			defer func() { <-sem }()
			own, err := stat(cctx, cell)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) && isGone != nil && isGone(id, cell) {
					return
				}
				failed++
				first = cmp.Or(first, fmt.Errorf("workspace %s's cell %d/%d: %w", id, cell.GetTenant(), cell.GetCell(), err))
				return
			}
			out[id] = own
		}(id, cell)
	}
	wg.Wait()
	if first != nil && ctx.Err() == nil {
		slog.Warn("measure workspace cells", "failed", failed, "of", len(cells), "err", first)
	}
	return out
}

// measureGoverned asks cladefsd what its disk governor allows the cells;
// nil where no cladefsd keeps them, or it could not say.
func (e *Engine) measureGoverned(ctx context.Context) *governedDisk {
	b := e.cladefs()
	if b == nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, cellMeasureWait)
	defer cancel()
	g, err := b.GovernedDisk(cctx)
	if err != nil {
		if ctx.Err() == nil {
			e.governedWarn.WarnAt(e.now(), "ask cladefsd what its disk governor allows the cells", err)
		}
		return nil
	}
	e.governedWarn.RecoverAt(e.now(), "cladefsd disk governor recovered")
	return &g
}

// diskSourceLocked is where w's disk is measured: the cladefs cell it runs
// on, when the node's cladefs backend runs its runtime, or else its volume
// in the store; neither while it has none. Call with e.mu held.
func (e *Engine) diskSourceLocked(w *workspace) (cell *pb.CladefsCell, vol string) {
	if b := e.cladefs(); b != nil && w.ws().Runtime == b.Kind() {
		return w.ws().GetCladefsCell(), ""
	}
	return nil, w.rec.Volume
}

// measureWorkspace is what w holds of its own now, its cladefs cell's or its
// volume's, as MeasureDisk measures them.
func (e *Engine) measureWorkspace(ctx context.Context, w *workspace) (int64, bool) {
	e.mu.Lock()
	id := w.ws().Id
	cell, vol := e.diskSourceLocked(w)
	e.mu.Unlock()
	if cell != nil {
		own, ok := e.measureCells(ctx, map[string]*pb.CladefsCell{id: cell})[id]
		return own, ok
	}
	if vol == "" {
		return 0, false
	}
	u, err := e.cfg.Store.Usage(ctx, vol)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, storage.ErrNotFound) {
			slog.Warn("measure workspace volume", "workspace", id, "volume", vol, "err", err)
		}
		return 0, false
	}
	return u.Exclusive, true
}

// noteWorkspaceDisk records that ws holds own bytes of its own now: its
// exclusive bytes, and its peak, which a new workspace of its project is
// expected to need. Call with e.mu held.
func noteWorkspaceDisk(ws *pb.Workspace, own int64) {
	ws.ExclusiveBytes = own
	ws.DiskPeakBytes = max(ws.DiskPeakBytes, own)
}

// wsHasVolume says whether workspace record r's volume is there: it is
// active or idle, or preparing while it catches up on its setup, which runs
// in that volume.
func wsHasVolume(r *pb.WorkspaceRecord) bool {
	switch r.GetWorkspace().GetState() {
	case activeWS, idle:
		return true
	case preparing:
		return r.GetSetupCommand() != ""
	}
	return false
}

// volumeExpected says whether the base or workspace named by MeasureDisk key k
// is still in a state whose volume must exist on disk (warm base or live
// active/idle workspace). Volumes of building/stale/failed bases or
// preparing/failed/released workspaces may legitimately be absent.
func (e *Engine) volumeExpected(k string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if id, ok := k[2:], len(k) > 2 && k[:2] == "b:"; ok {
		b, exists := e.bases[id]
		return exists && b.State == pb.BaseState_BASE_STATE_WARM
	}
	if id, ok := k[2:], len(k) > 2 && k[:2] == "w:"; ok {
		w, exists := e.workspaces[id]
		return exists && wsHasVolume(w.rec)
	}
	return false
}

func clone[T proto.Message](m T) T { return proto.Clone(m).(T) }
