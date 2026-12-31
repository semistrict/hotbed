package worker

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitauth"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/kept"
	"github.com/semistrict/hotbed/internal/profiler"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/settle"
	"github.com/semistrict/hotbed/internal/shell"
	"github.com/semistrict/hotbed/internal/sysinfo"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
	"github.com/semistrict/hotbed/internal/workenv"
)

const (
	queued    = pb.CommandState_COMMAND_STATE_QUEUED
	running   = pb.CommandState_COMMAND_STATE_RUNNING
	parked    = pb.CommandState_COMMAND_STATE_PARKED
	succeeded = pb.CommandState_COMMAND_STATE_SUCCEEDED
	failed    = pb.CommandState_COMMAND_STATE_FAILED
	cancelled = pb.CommandState_COMMAND_STATE_CANCELLED
	paused    = pb.CommandState_COMMAND_STATE_PAUSED
)

// cacheEnv puts everything a build would keep in the home directory inside
// the workspace, so a base carries it and every fork starts with it.
func cacheEnv() []string {
	h := WorkPath + "/.hotbed"
	return []string{
		"RUSTUP_HOME=" + h + "/rustup",
		"CARGO_HOME=" + h + "/cargo",
		"RUSTUP_AUTO_INSTALL=1",
		"GOPATH=" + h + "/go",
		"GOMODCACHE=" + h + "/go/mod",
		"GOCACHE=" + h + "/cache/go-build",
		"CCACHE_DIR=" + h + "/ccache",
		"CCACHE_MAXSIZE=20G",
		"CCACHE_NODISABLE=1",
		"SCCACHE_DIR=" + h + "/sccache",
		"SCCACHE_CACHE_SIZE=20G",
		// Keep the sccache server alive for the entire length of long jobs
		// instead of idling out after sccache's 600s default (board #16151).
		"SCCACHE_IDLE_TIMEOUT=0",
		"XDG_CACHE_HOME=" + h + "/cache",
		"XDG_DATA_HOME=" + h + "/data",
		"XDG_STATE_HOME=" + h + "/state",
		"COREPACK_HOME=" + h + "/corepack",
		"npm_config_cache=" + h + "/cache/npm",
		"CARGO_TERM_COLOR=never",
		// Where steps put the programs they install, so forks have them.
		"HOTBED_BIN=" + h + "/bin",
		// Where steps write *.env files (KEY=VALUE) loaded into every run & shell.
		"HOTBED_ENV_DIR=" + h + "/env.d",
	}
}

// cachePath is what every command and shell of a workspace has first on its
// PATH: the programs its steps installed, and hotbed-keep.
var cachePath = []string{WorkPath + "/.hotbed/bin", WorkPath + "/.hotbed/cargo/bin", WorkPath + "/.hotbed/go/bin", "/usr/lib/ccache", kept.BinDir}

// Exec queues a command in a workspace; it starts once the node admits it.
func (e *Engine) Exec(ctx context.Context, req *pb.RunCommandRequest) (*pb.Command, error) {
	if len(req.Args) == 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "no command to run")
	}
	if err := validateID(req.WorkspaceId); err != nil {
		return nil, err
	}
	if req.Id != "" {
		if err := validateID(req.Id); err != nil {
			return nil, err
		}
	}
	if e.cfAuth != nil {
		e.cfAuth.RefreshIfStale(ctx, 5*time.Second)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.workspaces[req.WorkspaceId]
	if !ok || w.ws().State == pb.WorkspaceState_WORKSPACE_STATE_RELEASED || w.releasing {
		return nil, api.Errorf(api.CodeNotFound, "no workspace %s on this node", req.WorkspaceId)
	}
	if w.ws().State == failedWS {
		return nil, api.Errorf(api.CodeConflict, "workspace %s failed: %s", req.WorkspaceId, w.ws().Reason).
			WithSuggestion("run again: the controller releases a failed workspace and gives the session a new one")
	}
	if err := w.moving(); err != nil {
		return nil, err
	}
	if ran := w.rec.ThrowawayCommand; ran != "" {
		return nil, api.Errorf(api.CodeConflict, "workspace %s is throwaway: command %s ran in it, and it goes when that ends", req.WorkspaceId, ran).
			WithSuggestion("hotbed run --fork gets each command a throwaway workspace of its own")
	}
	dir := WorkPath
	var expectedHead string
	if req.Repo != "" {
		r := repoOf(w.ws(), req.Repo)
		if r == nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "workspace %s of project %s has no repo %s", req.WorkspaceId, w.ws().Project, req.Repo).
				WithSuggestion("hotbed project ls shows each project's repos; hotbed repo add puts a repo in one")
		}
		dir += "/" + req.Repo
		if exp := strings.TrimSpace(req.GetExpectedHead()); exp != "" {
			if err := gitops.ValidateSHA(exp); err != nil {
				return nil, api.Errorf(api.CodeInvalidArgs, "invalid expected_head %q: %v", exp, err)
			}
			// Verify the workspace's recorded HEAD matches what the caller just synced (#12637).
			if r.Head != "" && !strings.EqualFold(r.Head, exp) {
				r.Tree = ""
				e.saveWorkspace(w, change{what: "sync-mismatch", detail: fmt.Sprintf("%s head %s != %s", req.Repo, short(r.Head), short(exp))})
				return nil, api.Errorf(api.CodeSyncRefused, "workspace %s repo %s is at %s, not synced commit %s; refusing to run on stale files", req.WorkspaceId, req.Repo, short(r.Head), short(exp)).
					WithSuggestion("rerun the command so hotbed re-syncs your checkout")
			}
			// For host/chroot workspaces whose disk is directly readable, also
			// verify on-disk .git/HEAD synchronously before queueing.
			if !e.usesRuntime(req.WorkspaceId) {
				var checkDir string
				if e.isNativeHostWorkspace(req.WorkspaceId) {
					checkDir = filepath.Join(e.nativeHostWorkspaceDir(req.WorkspaceId), req.Repo)
				} else if w.rec.Volume != "" {
					checkDir = filepath.Join(e.workRoot(w.rec.Volume), req.Repo)
				}
				if checkDir != "" {
					if actual, ok := gitops.VerifyHead(checkDir, exp); !ok {
						r.Tree = ""
						r.Head = ""
						e.saveWorkspace(w, change{what: "sync-mismatch", detail: fmt.Sprintf("%s on-disk head %s != %s", req.Repo, short(actual), short(exp))})
						return nil, api.Errorf(api.CodeSyncRefused, "sync mismatch: workspace %s checkout %s HEAD is %s, want %s (refusing to run on stale files)", req.WorkspaceId, req.Repo, cmp.Or(short(actual), "missing"), short(exp)).
							WithSuggestion("rerun the command so hotbed re-syncs your checkout")
					}
				}
			}
			expectedHead = exp
		}
	}
	desc, err := ValidateDescription(req.Description)
	if err != nil {
		return nil, err
	}
	// The controller names the commands it forwards; a client calling this
	// worker directly leaves that to the worker.
	id := req.Id
	if id == "" {
		id = NewCommandID(desc)
	}
	if _, dup := e.commandLocked(id); dup {
		return nil, api.Errorf(api.CodeConflict, "command ID %q is taken", id)
	}
	if req.Bench && e.cfg.Bench == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%s takes no measurements: its worker's config names no bench CPUs", e.cfg.Host).
			WithSuggestion("hotbed nodes shows the nodes that do (benchCpus); hotbed run --bench goes only to them")
	}
	kind := req.Kind
	if kind == "" {
		if req.Port > 0 {
			kind = "server"
		} else {
			kind = "shell"
		}
	}
	limits := &pb.CommandLimits{}
	if req.Limits != nil {
		limits = proto.Clone(req.Limits).(*pb.CommandLimits)
	}
	if limits.Priority < minPriority || limits.Priority > maxPriority {
		return nil, api.Errorf(api.CodeInvalidArgs, "priority %d out of range [%d, %d]", limits.Priority, minPriority, maxPriority).
			WithSuggestion("pass low (-10), normal (0), high (10), urgent (20), or an integer from -100 to 100")
	}
	// Per-command CPU and memory cgroup limits are not enforced on user
	// commands: builds use the full machine and the node-level backstop and
	// admission gate protect the host.
	limits.CpuWeight = 100
	limits.MemoryLowBytes = 0
	limits.MemoryHighBytes = 0
	if err := e.checkVMRequestLocked(req); err != nil {
		return nil, err
	}
	tty, ttyInput, err := e.ttyFor(req)
	if err != nil {
		return nil, err
	}
	estimate, err := checkEstimate(req.Estimate)
	if err != nil {
		return nil, err
	}
	filter, err := checkFilter(req.Filter)
	if err != nil {
		return nil, err
	}
	now := e.nowMs()
	c := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id: id, WorkspaceId: req.WorkspaceId, NodeId: e.cfg.NodeID,
			Argv: shell.Join(req.Args), Args: req.Args, Kind: kind,
			Description: desc,
			State:       queued, QueuedAt: now, Limits: limits, Attached: req.Attached,
			SessionId: w.ws().SessionId, Bench: req.Bench, Repo: req.Repo,
			VmCpus: req.VmCpus, VmMemoryBytes: req.VmMemoryBytes,
			Tty: tty, TtyInput: ttyInput, Estimate: estimate, Filter: filter,
			Placement: clone(req.Placement),
			Runtime:   e.workspaceRuntime(w),
			Timeline:  []*pb.CommandEvent{{At: now, What: "queued", Detail: "by " + w.ws().Agent}},
		},
		RepoId: req.Repo, Project: w.ws().Project, Agent: w.ws().Agent, Volume: w.rec.Volume,
		Dir: dir, Env: req.Env, NoCapture: req.NoCapture, ProgressToken: cmdprogress.NewToken(),
	})
	c.expectedHead = expectedHead
	if req.Port > 0 {
		c.cmd().Url = fmt.Sprintf("http://%s:%d", e.cfg.Host, req.Port)
	}
	if isBuild(kind) {
		if _, units, ok := e.coldBuild(w.ws().Project); ok {
			c.cmd().Rebuilt = &pb.Rebuilt{Of: int32(units)}
		}
	}
	if w.ws().Throwaway {
		w.rec.ThrowawayCommand = id
	}
	e.queueLocked(w, c, change{what: "active", detail: "running " + id})
	return clone(c.cmd()), nil
}

// queueLocked queues c in its workspace w, which is active from now unless
// it prepares, and saves w with ch. Call with e.mu held.
func (e *Engine) queueLocked(w *workspace, c *command, ch change) {
	if c.cmd().Kind != "server" {
		e.recordUserActivityLocked(e.now())
	}
	w.ws().LastActiveAt = c.cmd().QueuedAt
	if w.ws().State != preparing {
		w.ws().State = activeWS
	}
	e.saveWorkspace(w, ch)
	if c.rec.ProgressToken == "" {
		c.rec.ProgressToken = cmdprogress.NewToken()
	}
	if e.progress != nil {
		e.registerProgress(c)
	}
	e.commands[c.cmd().Id] = c
	e.saveCommand(c, change{what: "queued", detail: "by " + w.ws().Agent})
	e.stepSoon()
}

// minVMMemory is the least memory a command may ask its VM's guest to see:
// less does not boot the guest and its tools.
const minVMMemory = 512 << 20

// checkVMRequestLocked refuses a VM size its workspace or this node cannot
// give: one outside the vm runtime, or larger than the node. Call with e.mu
// held.
func (e *Engine) checkVMRequestLocked(req *pb.RunCommandRequest) error {
	if req.VmCpus == 0 && req.VmMemoryBytes == 0 {
		return nil
	}
	if !e.usesRuntime(req.WorkspaceId) {
		return api.Errorf(api.CodeInvalidArgs, "workspace %s runs commands on the host: --vm-cpus and --vm-mem need the vm runtime", req.WorkspaceId).
			WithSuggestion("run with --runtime vm")
	}
	if req.Bench && e.cfg.Bench != nil {
		// Each vCPU has a measurement CPU of its own: more would share them.
		if cpus := e.cfg.Bench.CPUs(); int(req.VmCpus) > len(cpus) {
			return api.Errorf(api.CodeInvalidArgs, "--vm-cpus %d: a measurement's VM on %s runs on its %d measurement CPUs (%s), a vCPU on each", req.VmCpus, e.cfg.Host, len(cpus), cpus).
				WithSuggestion(fmt.Sprintf("ask for 1 to %d vCPUs, or leave --vm-cpus out for %d", len(cpus), len(cpus)))
		}
	}
	if cpus := e.resources.GetCpus(); req.VmCpus < 0 || req.VmCpus > cpus {
		return api.Errorf(api.CodeInvalidArgs, "--vm-cpus %d: %s has %d CPUs", req.VmCpus, e.cfg.Host, cpus).
			WithSuggestion(fmt.Sprintf("ask for 1 to %d, or omit --vm-cpus (hotbed nodes lists each node's CPUs)", cpus))
	}
	if req.VmCpus > vm.MaxFirecrackerVCPUs && !e.daemonManagedMachined() {
		return api.Errorf(api.CodeInvalidArgs, "--vm-cpus %d: a Firecracker VM takes at most %d vCPUs", req.VmCpus, vm.MaxFirecrackerVCPUs).
			WithSuggestion(fmt.Sprintf("ask for 1 to %d, or omit --vm-cpus", vm.MaxFirecrackerVCPUs))
	}
	if mem := e.resources.GetMemoryBytes(); req.VmMemoryBytes != 0 && (req.VmMemoryBytes < minVMMemory || req.VmMemoryBytes > mem) {
		return api.Errorf(api.CodeInvalidArgs, "--vm-mem %s: a VM on %s takes %s to %s", gib(req.VmMemoryBytes), e.cfg.Host, gib(minVMMemory), gib(mem)).
			WithSuggestion("ask for memory in that range, or omit --vm-mem (hotbed nodes lists each node's memory)")
	}
	return nil
}

// ttyFor is whether req's output goes to a terminal, and its input comes
// from it: as it asks (--tty, both), or, by default, the output of a
// detached command in a VM, whose output no one prints as it goes, so tools
// may draw for a person as they would in a shell (queries of its output
// settle what they redraw), its input still /dev/null, so a prompt fails at
// once rather than wait for an answer no one gives. Call with e.mu held.
func (e *Engine) ttyFor(req *pb.RunCommandRequest) (tty, input bool, err error) {
	vm := e.usesRuntime(req.WorkspaceId)
	switch req.Tty {
	case pb.TtyMode_TTY_MODE_ON:
		if !vm {
			return false, false, api.Errorf(api.CodeInvalidArgs, "workspace %s runs commands on the host: a terminal needs the vm runtime", req.WorkspaceId).
				WithSuggestion("drop --tty, or run with --runtime vm")
		}
		return true, true, nil
	case pb.TtyMode_TTY_MODE_OFF:
		return false, false, nil
	default:
		return vm && !req.Attached, false, nil
	}
}

// checkEstimate is a run's estimate as kept with it, or why it is not one.
func checkEstimate(est *pb.CommandEstimate) (*pb.CommandEstimate, error) {
	if est == nil || (est.MemoryBytes == 0 && est.Seconds == 0) {
		return nil, nil
	}
	if est.MemoryBytes < 0 || est.Seconds < 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "an estimate of %d bytes and %d seconds: neither may be negative", est.MemoryBytes, est.Seconds)
	}
	out := proto.Clone(est).(*pb.CommandEstimate)
	if out.Source == "" {
		out.Source = "given"
	}
	return out, nil
}

// estimateNote sets what a command was expected to need beside what it
// took: its peak memory and how long it ran.
func estimateNote(est *pb.CommandEstimate, peak int64, seconds float64) string {
	var parts []string
	if est.MemoryBytes > 0 {
		parts = append(parts, fmt.Sprintf("peak %s of %s estimated", gib(peak), gib(est.MemoryBytes)))
	}
	if est.Seconds > 0 {
		parts = append(parts, fmt.Sprintf("took %s of %s expected", dur(seconds), dur(float64(est.Seconds))))
	}
	return strings.Join(parts, " · ") + " (" + est.Source + ")"
}

// hostVMMemoryMaxMiBLocked returns the maximum guest RAM (MiB) a single VM on
// this host may boot with: usable host memory, clamped to Firecracker's 64-bit
// MMIO window on Linux. Call with e.mu held.
func (e *Engine) hostVMMemoryMaxMiBLocked() int {
	isDarwin := e.daemonManagedMachined() || e.resources.GetOs() == "darwin"
	return hostVMMemoryBudgetMiB(e.resources, isDarwin)
}

// defaultVMMemMiBLocked returns the default guest RAM (MiB) a VM boots with
// when a command does not request a larger VM. Call with e.mu held.
func (e *Engine) defaultVMMemMiBLocked() int {
	if e.cfg.VM != nil {
		if mib := e.cfg.VM.EffectiveMemMiB(); mib > 0 {
			return mib
		}
	}
	maxMiB := e.hostVMMemoryMaxMiBLocked()
	if maxMiB <= 0 {
		return 0
	}
	return min(maxMiB, defaultVMMaxMemMiB)
}

// scaledVMMemMiB computes the MemMiB field for unit.VMBoot:
//   - explicitBytes > 0 (--vm-mem or freshen cap): honored verbatim (rounded up to MiB).
//   - otherwise, if needBytes (--mem / historical peak / setup guarantee) plus
//     guest kernel/DAX headroom fits within defaultMiB (e.g. 32 GiB), returns 0
//     so the command shares the default warm VM.
//   - otherwise, scales up in 8 GiB buckets up to maxMiB so large workloads
//     never OOM under the 32 GiB default cap.
func scaledVMMemMiB(explicitBytes, needBytes int64, defaultMiB, maxMiB int) int {
	if explicitBytes > 0 {
		return int((explicitBytes + 1<<20 - 1) >> 20)
	}
	if needBytes <= 0 || defaultMiB <= 0 || maxMiB <= defaultMiB {
		return 0
	}
	headroom := max(needBytes/5, min(needBytes/2, scaledVMMinHeadroomBytes))
	wantMiB := int((needBytes + headroom + 1<<20 - 1) >> 20)
	if wantMiB <= defaultMiB {
		return 0
	}
	stepped := ((wantMiB + scaledVMMemStepMiB - 1) / scaledVMMemStepMiB) * scaledVMMemStepMiB
	return min(stepped, maxMiB)
}

// vmBoot is how the VM c runs in boots, as its command asks: a
// measurement's on the node's measurement CPUs, one vCPU on each unless it
// asks fewer (RunCommand refuses more). When --vm-mem is omitted, commands
// whose --mem / historical estimate exceeds the node's default VM RAM scale up
// automatically up to usable host RAM. Call with e.mu held.
func (e *Engine) vmBoot(c *command) unit.VMBoot {
	cmd := c.cmd()
	need := max(cmd.GetEstimate().GetMemoryBytes(), cmd.GetLimits().GetMemoryLowBytes())
	memMiB := scaledVMMemMiB(cmd.VmMemoryBytes, need, e.defaultVMMemMiBLocked(), e.hostVMMemoryMaxMiBLocked())
	b := unit.VMBoot{VCPUs: int(cmd.VmCpus), MemMiB: memMiB, DisablePauseExits: disablePauseExits(cmd.GetPlacement().GetRequest())}
	if cmd.Bench && e.cfg.Bench != nil {
		cpus := e.cfg.Bench.CPUs()
		b.BenchCPUs = cpus.String()
		if b.VCPUs == 0 {
			b.VCPUs = len(cpus)
		}
	}
	return b
}

// newID is ten random base32 characters, lowercase: 50 bits, so commands
// workers name on their own do not meet across a cluster's history.
func newID() string {
	b := make([]byte, 10)
	rand.Read(b)
	return strings.ToLower(base32.StdEncoding.EncodeToString(b))[:10]
}

func isBuild(kind string) bool { return kind == "build" || kind == "test" || kind == "check" }

func (e *Engine) workspaceRuntime(w *workspace) string {
	if w != nil {
		if rt := w.ws().Runtime; rt != "" {
			return rt
		}
		if e.usesRuntime(w.ws().Id) {
			return e.cfg.Runtime.Kind()
		}
	}
	return ""
}

func (e *Engine) commandRuntime(c *command) string {
	if c == nil {
		return ""
	}
	if rt := c.cmd().Runtime; rt != "" {
		return rt
	}
	if c.isVMFreshen() {
		return runtime.KindVM
	}
	if c.isManagedFreshen() {
		return runtime.KindCladefs
	}
	if c.cmd().Kind == "freshen" {
		return runtime.KindCladefs
	}
	return e.workspaceRuntime(e.workspaces[c.cmd().WorkspaceId])
}

// Stop ends a command: a queued one never starts, a started one is stopped. It returns the command as it ended.
func (e *Engine) Stop(ctx context.Context, id, why string) (*pb.Command, error) {
	return e.stop(ctx, id, why, nil)
}

// stop is Stop, of a command someone stops by hand (by) when it is one.
func (e *Engine) stop(ctx context.Context, id, why string, by *byHand) (*pb.Command, error) {
	e.mu.Lock()
	if sh, ok := e.shells[id]; ok {
		e.mu.Unlock()
		if err := e.stopShells(ctx, []*activeShell{sh}, why, by); err != nil {
			return nil, err
		}
		return e.current(id)
	}
	c, ok := e.commands[id]
	if !ok {
		e.mu.Unlock()
		if err := validateID(id); err != nil {
			return nil, err
		}
		return nil, api.Errorf(api.CodeNotFound, "no command %s on this node", id)
	}
	state := c.cmd().State
	if state == queued {
		admitDone := c.admitDone
		if admitDone == nil {
			// It ends here, under the lock: admit has not started it.
			e.endBy(c, cancelled, nil, why, by)
			out := clone(c.cmd())
			e.mu.Unlock()
			return out, nil
		}
		// admit is currently creating tmpDir / starting the unit outside e.mu.
		// Signal it via c.stopping and wait for it to finish or roll back; if
		// admit started the unit and Units.Stop fails, the command stays running
		// and Stop returns that error so a retry can stop the unit.
		c.stopping = true
		c.stopWhy = why
		c.stopBy = by
		e.mu.Unlock()
		select {
		case <-admitDone:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if err := c.admitStopErr; err != nil {
			return nil, err
		}
		return clone(c.cmd()), nil
	}
	if !api.Live(state) {
		out := clone(c.cmd())
		e.mu.Unlock()
		return out, nil
	}
	var cancelDiag context.CancelFunc
	if by == nil && c.cancelDiag != nil {
		cancelDiag = c.cancelDiag
	}
	c.stopping = true
	e.mu.Unlock()
	if cancelDiag != nil {
		cancelDiag()
	}
	// A frozen unit cannot be stopped until it is thawed: one held or
	// paused, or that pause froze as this stop began. Its unit says.
	x, r := e.executorFor(c), e.ref(c)
	if st, err := x.Status(ctx, r); err != nil {
		slog.Warn("read the unit before stop", "command", id, "err", err)
	} else if st.Frozen {
		if err := x.Thaw(ctx, r); err != nil {
			slog.Warn("thaw before stop", "command", id, "err", err)
		}
	}
	wedgedKilled := false
	if err := x.Stop(ctx, r); err != nil {
		if e.runsInGuest(c) && isGuestdUnreachable(ctx, err) {
			wedgedKilled = true
			wsID := c.runtimeTarget()
			slog.Warn("stop command found wedged VM guestd; killing VM to complete stop (disk preserved)",
				"command", id, "workspace", wsID, "err", err)
			if killErr := e.teardownWedgedVM(ctx, wsID); killErr != nil {
				slog.Warn("teardown wedged VM on stop returned error", "command", id, "workspace", wsID, "err", killErr)
			}
			// Fail any sibling live commands that shared the killed wedged VM.
			e.mu.Lock()
			var siblings []*command
			for _, other := range e.commands {
				if other != c && started(other.cmd().State) && !other.stopping && e.runsInGuest(other) && other.runtimeTarget() == wsID {
					siblings = append(siblings, other)
				}
			}
			e.mu.Unlock()
			if len(siblings) > 0 {
				e.failCommandsInKilledWedgedVM(siblings, fmt.Sprintf("VM wedged: hotbed-guestd stopped answering (%v); killed VM while stopping %s (workspace disk preserved)", err, id))
			}
		} else {
			e.mu.Lock()
			c.stopping = false
			e.mu.Unlock()
			return nil, err
		}
	}
	if wedgedKilled {
		// Skip snapshotVMProfile: the wedged VM was just killed.
		e.compactLog(c)
		c.out.finish()
	} else {
		e.finishOutput(c)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c.stopping = false
	e.endBy(c, cancelled, nil, why, by)
	return clone(c.cmd()), nil
}

// statusSampler is implemented by Units (both production Systemd and fake.Units)
// that return the wall-clock timestamp captured when CPU counters were sampled.
type statusSampler interface {
	StatusManyAt(ctx context.Context, names []string) (map[string]unit.State, time.Time, error)
}

var _ statusSampler = Systemd{}

func (Systemd) StatusManyAt(ctx context.Context, names []string) (map[string]unit.State, time.Time, error) {
	return unit.StatusManyAt(ctx, names)
}

// readStates reads the units of active, the commands started, each from
// the executor that runs it: nil for one whose state could not be read.
// sampledAt is when their CPU counters were read.
func (e *Engine) readStates(ctx context.Context, active []*command) (states []*unit.State, sampledAt time.Time) {
	states = make([]*unit.State, len(active))
	if len(active) == 0 {
		return states, time.Time{}
	}
	var hostRefs, guestRefs, nativeRefs []cmdRef
	for _, c := range active {
		switch {
		case e.runsOnNativeHost(c):
			nativeRefs = append(nativeRefs, e.ref(c))
		case e.runsInGuest(c):
			guestRefs = append(guestRefs, e.ref(c))
		default:
			hostRefs = append(hostRefs, e.ref(c))
		}
	}
	byName := map[string]unit.State{}
	read := func(x commandExecutor, refs []cmdRef) time.Time {
		if len(refs) == 0 {
			return time.Time{}
		}
		got, at, err := x.StatusMany(ctx, refs)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("read commands", "count", len(refs), "err", err)
			}
			return time.Time{}
		}
		maps.Copy(byName, got)
		return at
	}
	sampledAt = read(e.host, hostRefs)
	if len(guestRefs) > 0 {
		read(e.guest, guestRefs)
		sampledAt = time.Time{} // a guest's counters are read now, not when the host's were
	}
	if len(nativeRefs) > 0 {
		read(e.native, nativeRefs)
		sampledAt = time.Time{}
	}
	if sampledAt.IsZero() {
		sampledAt = e.now()
	}
	for i, c := range active {
		if st, ok := byName[c.unitName()]; ok {
			states[i] = &st
		}
	}
	return states, sampledAt
}

// minCPUSampleWindow avoids computing CPU cores over tiny stepSoon() bursts
// where quantized counters or scheduling jitter would distort the rate.
const minCPUSampleWindow = 100 * time.Millisecond

// cmdCPUWindow is the sliding window over which a running command's CpuCores
// is averaged, so brief lulls between build/test steps don't drop it to 0.
const cmdCPUWindow = 20 * time.Second

// step moves every command along: reads running units, admits queued
// commands, holds them to their time limits, stops those that keep much of
// the node's memory while idle, stops orphaned attached commands.
func (e *Engine) step(ctx context.Context) {
	e.mu.Lock()
	var active []*command
	for _, c := range e.commands {
		if started(c.cmd().State) {
			if w := e.workspaces[c.cmd().WorkspaceId]; w != nil && w.migrationFrozen {
				continue
			}
			active = append(active, c)
		}
	}
	pending := e.cfg.Bench != nil && e.benchPending()
	e.mu.Unlock()
	if e.cfg.Bench != nil {
		e.cfg.Bench.Sample(pending)
	}
	// Writers are held before the measurement's isolation is checked, so
	// what this sample saw is held now.
	e.quiet(ctx)
	states, sampledAt := e.readStates(ctx, active)
	// Each command's output at once, so one that wrote a lot holds up the
	// others no longer than itself.
	var wg sync.WaitGroup
	for i, c := range active {
		if st := states[i]; st != nil {
			wg.Go(func() {
				if st.Loaded && !st.Exited {
					if !e.runsInGuest(c) {
						c.out.startTimestampWatch()
					}
					c.out.catchUp()
					e.compactLog(c)
				} else {
					e.removeUnit(ctx, c, *st)
				}
			})
		}
	}
	wg.Wait()
	for i, c := range active {
		if st := states[i]; st != nil {
			if c.isFreshen() {
				step, steps, stepName, startMs, done, gitSec, gitDone := c.out.freshenLive()
				gitStatus, gitPct, hasGitPct := c.out.gitLive()
				var (
					pushGitProg  bool
					clearGitProg bool
					gitUpd       cmdprogress.Update
				)
				e.mu.Lock()
				if step != c.lastFreshenStep || done != c.lastFreshenDone || gitDone != c.lastFreshenGitDone {
					c.lastFreshenStep, c.lastFreshenDone, c.lastFreshenGitDone = step, done, gitDone
					if c.lastFreshenGitStatus != "" && (gitDone || step > 0 || done) {
						c.lastFreshenGitStatus = ""
						c.lastFreshenGitPct = 0
						c.lastFreshenHasGitPct = false
						clearGitProg = true
					}
					if b, ok := e.bases[c.rec.BaseId]; ok && b.State == building && b.Command == c.cmd().Id {
						b.Steps = c.out.snapshotLive(b.Steps)
						if steps > 0 {
							b.TotalSteps = int32(steps)
							if done {
								b.Progress = 1
								b.CurrentStep = ""
								b.CurrentStepIndex = 0
								b.CurrentStepStartedAt = 0
							} else {
								b.Progress = float64(step-1) / float64(steps)
								b.CurrentStep = stepName
								b.CurrentStepIndex = int32(step)
								b.CurrentStepStartedAt = startMs
							}
						}
						if gitDone {
							b.GitSeconds = gitSec
						}
						detail := "git done"
						if done {
							detail = "steps done"
						} else if step > 0 {
							detail = fmt.Sprintf("step %d/%d %s", step, steps, stepName)
						}
						e.saveBase(b, change{what: "progress", detail: detail})
					} else {
						e.notify()
					}
				} else if step == 0 && !done && !gitDone && gitStatus != "" &&
					(gitStatus != c.lastFreshenGitStatus || hasGitPct != c.lastFreshenHasGitPct || gitPct != c.lastFreshenGitPct) {
					c.lastFreshenGitStatus = gitStatus
					c.lastFreshenGitPct = gitPct
					c.lastFreshenHasGitPct = hasGitPct
					pushGitProg = true
					gitUpd = cmdprogress.Update{
						HasStatus: true,
						Status:    gitStatus,
					}
					if hasGitPct {
						pct := gitPct
						gitUpd.HasPercent = true
						gitUpd.Percent = &pct
					} else {
						// Clear any percentage left over from a previous git sub-phase.
						gitUpd.HasPercent = true
					}
					e.notify()
				}
				e.mu.Unlock()
				if clearGitProg {
					_, _ = e.UpdateCommandProgress(c.cmd().Id, cmdprogress.Update{Clear: true})
				} else if pushGitProg {
					_, _ = e.UpdateCommandProgress(c.cmd().Id, gitUpd)
				}
			}
			e.observe(ctx, c, *st, sampledAt)
		}
	}
	e.mu.Lock()
	measuring := e.measuring() != nil
	e.mu.Unlock()
	if !measuring {
		e.releaseHeld(ctx)
	}
	e.settleBench(ctx)
	e.admit(ctx)
	e.limit(ctx)
	e.stopIdleHogs()
	e.checkVMHungTasks(ctx)
	e.checkWedgedVMs(ctx)
	e.retireVMs(ctx)
	e.reapStaleMigrations()
	e.releaseSpentThrowaways()
	e.maybeStartPendingFreshens(ctx)
	e.forget()
}

// compactLog keeps c's log to the engine's limit and says on c how much it
// dropped. The command's next
// saved change (its end, at the latest) records it.
func (e *Engine) compactLog(c *command) {
	d, err := c.out.compact(e.cfg.LogLimit)
	if err != nil {
		slog.Error("compact command log", "command", c.cmd().Id, "err", err)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c.cmd().DroppedOutputBytes = d.Bytes()
}

// removeUnit stops a unit whose command exited, which takes any process it
// left behind with it, so its output is complete: then it reads the rest.
// It leaves a unit Stop is stopping to Stop.
func (e *Engine) removeUnit(ctx context.Context, c *command, st unit.State) {
	e.mu.Lock()
	ours := api.Live(c.cmd().State) && !c.stopping
	e.mu.Unlock()
	if !ours {
		return
	}
	// Its status is already read.
	if st.Exited {
		if err := e.executorFor(c).Stop(ctx, e.ref(c)); err != nil {
			slog.Warn("remove unit", "command", c.cmd().Id, "err", err)
		}
	}
	e.finishOutput(c)
}

// finishOutput reads the rest of the output of c, whose processes are gone:
// compacted first, so what is left to read is at most the log's limit
// however much it wrote at the end. For VM commands it also synchronously
// snapshots the guest's eBPF profile before endBy marks the command ended.
func (e *Engine) finishOutput(c *command) {
	e.compactLog(c)
	c.out.finish()
	e.snapshotVMProfile(c)
}

// started says whether a command in state s has a unit: it runs, or is
// frozen (held beside a measurement, or paused).
func started(s pb.CommandState) bool { return s == running || s == parked || s == paused }

const (
	minPriority = -100
	maxPriority = 100
)

func (c *command) priority() int32 {
	return c.cmd().GetLimits().GetPriority()
}

// sessionPriority is the priority of c's session, 0 for work of none. Call
// with e.mu held.
func (e *Engine) sessionPriority(c *command) int32 {
	return e.sessionPriorities[c.cmd().SessionId]
}

// comparePriority orders a and b by priority, their sessions' first: the user
// approves a session's, while any agent may give its own command one. Call
// with e.mu held.
func (e *Engine) comparePriority(a, b *command) int {
	return cmp.Or(
		cmp.Compare(e.sessionPriority(a), e.sessionPriority(b)),
		cmp.Compare(a.priority(), b.priority()),
	)
}

// setSessionPriorities takes the controller's word on which sessions have a
// priority other than 0. The next admission goes by it, for commands queued
// already too.
func (e *Engine) setSessionPriorities(byID map[string]int32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessionPriorities = byID
}

// keptRoomsFor is how long the node goes by the last keptRooms it was told of:
// a few heartbeats, as the runs may be gone if the controller does not answer.
const keptRoomsFor = 30 * time.Second

// setKeptRooms takes the controller's word on which runs to keep room for that
// have no command here yet.
func (e *Engine) setKeptRooms(rooms []*pb.KeptRoom) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.keptRooms, e.keptRoomsUntil = rooms, e.now().Add(keptRoomsFor)
	e.unheardUntil = time.Time{}
}

// HoldUntilHeard makes a worker that starts under a controller admit queued
// work only once a heartbeat's reply has said which sessions go first: what the
// worker before it was told went with it, and the first command admitted would
// take the room kept for a raised session's run (#20327). It waits no
// longer than it would go by the last word, so that a node works on without its
// controller.
func (e *Engine) HoldUntilHeard() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.unheardUntil = e.now().Add(keptRoomsFor)
}

// keptRoomFrom is the kept room that c, of a session with a lower priority,
// would take some of by starting now, or nil. Call with e.mu held.
func (e *Engine) keptRoomFrom(c *command) *pb.KeptRoom {
	// A base build may be what the workspace of the run waits for.
	if c.isFreshen() || !e.now().Before(e.keptRoomsUntil) {
		return nil
	}
	// Where guests are held to a budget, each takes its whole size of it, which
	// is not known of the run's before its command comes.
	guest := e.cfg.VM != nil && e.cfg.VM.mgr != nil && e.cfg.VM.mgr.HasMemoryBudget() && e.runsInGuest(c)
	// What is in use or reserved with c, then with each run ahead of it too.
	taken := max(e.reservedWith(c), e.usage.GetMemoryUsedBytes()+e.reservation(c))
	for _, r := range e.keptRooms {
		if r.Priority <= e.sessionPriority(c) {
			continue
		}
		taken += r.MemoryBytes
		if r.MemoryBytes == 0 || guest || taken > e.admitLimit() {
			return r
		}
	}
	return nil
}

// line is who waits ahead as an admission goes down the queue.
type line struct {
	// ahead is the oldest measurement still waiting, which later ones wait
	// for.
	ahead *command
	// holder is a measurement that waits for room, which later work waits
	// behind.
	holder *command
	// first is the first command that waits for room, measurement or not: the
	// work of sessions with a lower priority waits behind it, or small
	// commands would keep taking the room it waits for.
	first *command
	// unheard is set when, as the admission began, the controller had not yet
	// said whose work goes first: the order is not to be gone by, even if it
	// says so meanwhile.
	unheard bool
}

// wait notes that c waits; holds says that it is for room later work would
// take.
func (l *line) wait(c *command, holds bool) {
	if holds {
		l.first = cmp.Or(l.first, c)
	}
	if c.cmd().Bench {
		l.ahead = cmp.Or(l.ahead, c)
		if holds {
			l.holder = cmp.Or(l.holder, c)
		}
	}
}

// reserves says whether a command in state s holds its guaranteed memory
// (memory.low) on the node: one running or held beside a measurement does, to
// come back to; one paused does not, its memory gone to swap until an agent,
// who may never come, waits on it.
func reserves(s pb.CommandState) bool { return s == running || s == parked }

// reservation is the memory the node keeps for c while it reserves: its
// guarantee, or as much as it has held of its own, if more. One that asked
// for no guarantee is charged its estimate, if it gave one; else, attached,
// quickReservation, and detached, defaultReservation (each at most
// admitLimit, so it can always run alone): a build grows to gigabytes well after it
// starts, by when admission would have let others in beside it. From there
// it only grows: a build's need recurs (each link wants its memory again), so
// what it has held is what it may hold again, whatever it asked for. Never
// the RAM its VM was given: that is a configured ceiling a guest rarely
// fills, so counting it would leave the node idle. Call with e.mu held.
func (e *Engine) reservation(c *command) int64 {
	base := c.cmd().Limits.GetMemoryLowBytes()
	switch {
	case base > 0:
	case c.cmd().GetEstimate().GetMemoryBytes() > 0:
		base = min(c.cmd().GetEstimate().GetMemoryBytes(), e.admitLimit())
	case c.cmd().Attached && e.commandRuntime(c) != runtime.KindVM:
		base = min(quickReservation, e.admitLimit())
	default:
		base = min(defaultReservation, e.admitLimit())
	}
	return max(base, c.rec.PeakHeldBytes)
}

// vmSteadyStateBaselinePct is the fraction of a VM command's memory estimate
// charged linearly as owed steady-state memory even before its guest RSS has
// been sampled (board 16689). Unlike host chroot processes, each VM starts
// with a real non-pooled working set (~60% of estimate in production), so
// pooling 100% of freshly-admitted VM estimates under sqrt() let 6 VMs
// stampede onto 18.5 GiB ubu1 in 19s after a --bench hold lifted.
const vmSteadyStateBaselinePct = 65

// charge splits c's reservation into what is owed in full, its guarantee or
// what it has held (plus a linear steady-state baseline for VM commands), and
// the growth its estimate (or a default) still expects past that. Call with
// e.mu held.
func (e *Engine) charge(c *command) (owed, growth int64) {
	r := e.reservation(c)
	owed = max(c.cmd().Limits.GetMemoryLowBytes(), c.rec.PeakHeldBytes)
	if e.commandRuntime(c) == runtime.KindVM {
		owed = max(owed, r*vmSteadyStateBaselinePct/100)
	}
	owed = min(r, owed)
	return owed, r - owed
}

// reserved is the memory the node keeps for the commands that reserve it,
// base builds and work alike. Call with e.mu held.
func (e *Engine) reserved() int64 { return e.reservedWith(nil) }

// reservedWith is reserved with extra, a queued command, admitted too (nil
// for none). What commands hold or are guaranteed is summed; the growth they
// are still expected to make is pooled, as the root of the sum of its
// squares: the node keeps room for the largest to reach its estimate, and
// for others beside it, but not for every one to peak at once. Estimates
// overshoot (ubu1's runs peaked at a median 62% of theirs) and runs peak at
// different times, so summing them in full kept a node half idle behind
// memory no run was using. A guarantee (--mem-low, a base build's) is never
// pooled: it is memory.low, owed whatever the others do. Call with e.mu held.
func (e *Engine) reservedWith(extra *command) int64 {
	var owed int64
	var squares float64
	add := func(c *command) {
		o, g := e.charge(c)
		owed += o
		squares += float64(g) * float64(g)
	}
	for _, c := range e.commands {
		if reserves(c.cmd().State) {
			add(c)
		}
	}
	if extra != nil && !reserves(extra.cmd().State) {
		add(extra)
	}
	for _, s := range e.sandboxes {
		owed += int64(s.spec.MemoryMiB) << 20
	}
	return owed + e.falsimReservedLocked() + int64(math.Sqrt(squares))
}

// admitLimit is the memory reservations may take: the work slice's memory
// budget (e.resources.MemoryBytes, which on Linux is already backstop.High
// after deducting host headroom, cladefsd reserve, zram footprint, and any
// static slice drop-in clamp). Call with e.mu held.
func (e *Engine) admitLimit() int64 {
	return e.resources.GetMemoryBytes()
}

// reclaimableCladefsCacheBytes returns the bytes of cladefsd's DAX extent cache
// held above its protected floor. That cache lives in shmem/memfd, which Linux
// /proc/meminfo excludes from MemAvailable even though cladefsd's memory
// governor evicts everything above ExtentCacheFloorBytes on demand.
func reclaimableCladefsCacheBytes(os *pb.ObjectStoreStats) int64 {
	if os == nil {
		return 0
	}
	used := int64(os.GetExtentCacheBytes())
	floor := int64(os.GetExtentCacheFloorBytes())
	if floor <= 0 || used <= floor {
		return 0
	}
	return used - floor
}

// effectiveMemUsedLocked returns non-reclaimable memory used in mem's domain.
// On the host domain (mem.Domain == ""), cladefsd's evictable DAX extent cache
// above its floor is credited back so warm DAX caching does not look like
// unavailable RAM; on a cgroup slice domain (mem.Domain != ""), cladefsd runs
// outside the slice so mem.Used() is returned unchanged. Call with e.mu held.
func (e *Engine) effectiveMemUsedLocked(mem sysinfo.Mem) int64 {
	used := mem.Used()
	if mem.Domain == "" {
		used = max(0, used-reclaimableCladefsCacheBytes(e.objectStore))
	}
	return used
}

// reportedMemUsedLocked returns MemoryUsedBytes for heartbeats and controller
// placement, paired against e.resources.MemoryBytes. When mem comes from a
// wider host domain (mem.Total > e.resources.MemoryBytes), it projects the
// host's effective available RAM onto the slice budget so controller placement
// (free = resources.MemoryBytes - max(used, reserved)) and cockpit gauges do
// not double-subtract OS headroom, cladefsd's reserve, or evictable DAX cache.
// Call with e.mu held.
func (e *Engine) reportedMemUsedLocked(mem sysinfo.Mem) int64 {
	if mem.Total <= 0 {
		return 0
	}
	used := e.effectiveMemUsedLocked(mem)
	avail := max(0, mem.Total-used)
	if r := e.resources.GetMemoryBytes(); r > 0 && mem.Total > r {
		return max(0, r-min(r, avail))
	}
	return used
}

// memoryBudgetBytes returns the effective memory ceiling in bytes for a
// command or shell running in this worker: Firecracker guest RAM for VM
// runtimes (vmMemory when the command sized its VM, else the node's default;
// bounded by the host slice), or the work slice's memory limit
// (e.resources.MemoryBytes) for host runtimes, further capped by any explicit
// per-command MemoryHigh limit. Call with e.mu held.
func (e *Engine) memoryBudgetBytes(isVM bool, vmMemory, memHigh int64) int64 {
	budget := e.resources.GetMemoryBytes()
	if isVM && vmMemory <= 0 && e.cfg.VM != nil {
		if mib := e.cfg.VM.EffectiveMemMiB(); mib > 0 {
			vmMemory = int64(mib) << 20
		}
	}
	if isVM && vmMemory > 0 && (budget <= 0 || vmMemory < budget) {
		budget = vmMemory
	}
	if memHigh > 0 && (budget <= 0 || memHigh < budget) {
		budget = memHigh
	}
	return budget
}

func (e *Engine) observe(ctx context.Context, c *command, st unit.State, sampledAt time.Time) {
	// Read memory OUTSIDE e.mu so slow cgroup reads or VM vsock RPCs never
	// stall heartbeats, RPCs, or Stop calls across the worker. When StatusMany
	// already populated st.MemoryUse (e.g. VM commands), reuse it directly
	// without making a second RPC.
	var (
		mem    unit.MemoryUse
		hasMem bool
		memErr error
	)
	if st.MemoryUse != nil {
		mem = *st.MemoryUse
		hasMem = true
	} else {
		r := e.ref(c)
		r.cgroup = st.Cgroup
		if r.cgroup == "" {
			e.mu.Lock()
			if api.Live(c.cmd().State) && !c.stopping {
				r.cgroup = c.rec.Cgroup
			}
			e.mu.Unlock()
		}
		if r.cgroup != "" {
			mem, memErr = e.executorFor(c).Memory(ctx, r)
			hasMem = memErr == nil
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	cmd := c.cmd()
	if !api.Live(cmd.State) || c.stopping {
		return
	}
	if sampledAt.IsZero() {
		sampledAt = e.now()
	}
	if !st.Loaded {
		e.end(c, failed, nil, "its systemd unit disappeared")
		return
	}
	if st.Cgroup != "" {
		c.rec.Cgroup = st.Cgroup
	}
	if n := len(c.cpuSamples); n == 0 || st.CPUNanos < c.cpuSamples[n-1].nanos {
		c.cpuSamples = append(c.cpuSamples[:0], cpuSample{at: sampledAt, nanos: st.CPUNanos})
	} else if sampledAt.Sub(c.cpuSamples[n-1].at) >= minCPUSampleWindow {
		c.cpuSamples = append(c.cpuSamples, cpuSample{at: sampledAt, nanos: st.CPUNanos})
		for len(c.cpuSamples) > 2 && sampledAt.Sub(c.cpuSamples[1].at) >= cmdCPUWindow {
			c.cpuSamples = c.cpuSamples[1:]
		}
		oldest := c.cpuSamples[0]
		if dt := sampledAt.Sub(oldest.at); dt >= minCPUSampleWindow {
			cmd.CpuCores = float64(st.CPUNanos-oldest.nanos) / 1e9 / dt.Seconds()
		}
	}
	wsID := cmd.WorkspaceId
	st.Memory = e.clampGuestMemoryLocked(wsID, st.Memory)
	st.MemoryAnon = e.clampGuestMemoryLocked(wsID, st.MemoryAnon)
	st.MemoryAnonPeak = e.clampGuestMemoryLocked(wsID, st.MemoryAnonPeak)
	st.MemoryPeak = e.clampGuestMemoryLocked(wsID, st.MemoryPeak)
	if hasMem {
		mem.Anon = e.clampGuestMemoryLocked(wsID, mem.Anon)
		mem.Swap = e.clampGuestMemoryLocked(wsID, mem.Swap)
	}
	if st.Memory > 0 {
		cmd.MemoryBytes = st.Memory
	}
	if hasMem {
		cmd.SwapBytes = mem.Swap
		if mem.Anon > cmd.MemoryBytes {
			cmd.MemoryBytes = mem.Anon
		}
		c.rec.PeakHeldBytes = max(c.rec.PeakHeldBytes, mem.Held())
	} else if memErr != nil && !st.Exited {
		slog.Warn("read a command's memory", "command", cmd.Id, "err", memErr)
	}
	// PeakMemoryBytes records the command's non-reclaimable working set
	// (cgroup memory.stat anon, plus guestd's sampled MemoryAnonPeak) rather
	// than reclaimable file page cache: otherwise a small job running on a
	// large node fills 10+ GiB of guest or host page cache and poisons future
	// CI memory estimates, locking it out of smaller nodes and blocking
	// co-tenancy. Host admission and reclaim still use PeakHeldBytes (which
	// includes VM host RSS). On an OOM kill the kernel has already reclaimed
	// file cache, so st.MemoryPeak reflects genuine memory exhaustion and
	// catches sub-poll OOM spikes.
	switch {
	case st.MemoryUse != nil:
		c.rec.PeakMemoryBytes = max(c.rec.PeakMemoryBytes, st.MemoryAnon, st.MemoryAnonPeak)
	case hasMem && mem.Anon > 0:
		c.rec.PeakMemoryBytes = max(c.rec.PeakMemoryBytes, mem.Anon)
	case st.Memory > 0:
		c.rec.PeakMemoryBytes = max(c.rec.PeakMemoryBytes, st.Memory)
	}
	if st.OOMKilled || st.Result == "oom-kill" {
		c.rec.PeakMemoryBytes = max(c.rec.PeakMemoryBytes, st.MemoryPeak)
	}
	// While it runs and as it ends: the node is given back only after.
	e.checkIsolation(c, st.Exited)
	c.deactivating = st.Loaded && !st.Exited && !st.Running
	if !st.Exited {
		e.maybePersistCommandPeaksLocked(c, sampledAt)
		var held int64
		if hasMem {
			held = mem.Held()
		}
		e.watchIdle(c, st, held, sampledAt)
		return
	}
	// removeUnit has removed the unit and read the rest of its output.
	if st.VMExit != nil {
		ex := *st.VMExit
		if !ex.OOMKilled && ex.Result != "oom-kill" && e.vmExitWasHostOOMLocked(c, ex) {
			ex.OOMKilled = true
		}
		c.failure = "vm"
		e.invalidateWorkspaceSyncLocked(cmd.WorkspaceId, "VM ended mid-run; sync state unknown")
		e.end(c, failed, nil, vmExitReasonWithPeak(ex, max(c.rec.PeakMemoryBytes, c.rec.PeakHeldBytes)))
		return
	}
	if st.OOMKilled || st.Result == "oom-kill" {
		var code *int32
		if st.Signal == 0 && st.ExitCode != 0 {
			ec := int32(st.ExitCode)
			code = &ec
		}
		c.failure = "oom"
		e.end(c, failed, code, oomReason(st, c.rec.PeakMemoryBytes))
		return
	}
	if st.WorkDiskTotalBytes > 0 {
		if w, ok := e.workspaces[cmd.WorkspaceId]; ok {
			w.workDiskTotalBytes = st.WorkDiskTotalBytes
			w.workDiskAvailBytes = st.WorkDiskAvailBytes
		}
	}
	diskNote := workDiskFullNote(st.WorkDiskTotalBytes, st.WorkDiskAvailBytes)
	if st.Signal != 0 {
		why := fmt.Sprintf("killed by signal %d", st.Signal)
		if st.Result != "" && st.Result != "signal" && st.Result != "core-dump" && st.Result != "success" {
			why = fmt.Sprintf("killed by signal %d (systemd result: %s)", st.Signal, st.Result)
		}
		if diskNote != "" {
			why = fmt.Sprintf("%s (%s)", why, diskNote)
		}
		e.end(c, failed, nil, why)
		return
	}
	code := int32(st.ExitCode)
	if lost := c.rec.IsolationLost; lost != "" {
		e.end(c, failed, nil, fmt.Sprintf("exit %d, but the measurement lost its isolation: %s", code, lost))
		return
	}
	state := succeeded
	reason := ""
	if code != 0 {
		state = failed
		reason = diskNote
	}
	e.end(c, state, &code, reason)
}

// clampGuestMemoryLocked bounds guest-reported memory counters (from untrusted
// guestd) to what the host or VM could physically hold, preventing a guest from
// poisoning command history and future placement estimates (#20170).
func (e *Engine) clampGuestMemoryLocked(wsID string, v int64) int64 {
	if v <= 0 {
		return 0
	}
	var ceiling int64
	if total := e.resources.GetMemoryBytes() + e.resources.GetSwapBytes(); total > 0 {
		ceiling = total
	}
	if w := e.workspaces[wsID]; w != nil && w.vmBoot.MemMiB > 0 {
		vmCap := int64(w.vmBoot.MemMiB) << 21 // 2x configured VM RAM (RAM + zram/swap)
		if ceiling == 0 || vmCap < ceiling {
			ceiling = vmCap
		}
	}
	if ceiling > 0 && v > ceiling {
		return ceiling
	}
	return v
}

const (
	peakPersistMinDeltaBytes = 32 << 20
	peakPersistMinInterval   = 15 * time.Second
)

// maybePersistCommandPeaksLocked saves updated PeakMemoryBytes / PeakHeldBytes
// to worker.db while a command is running so worker restarts, auto-upgrades,
// and hard crashes never wipe earlier working-set peaks (#20074). Call with
// e.mu held.
func (e *Engine) maybePersistCommandPeaksLocked(c *command, sampledAt time.Time) {
	if e.db == nil || c == nil {
		return
	}
	memDelta := c.rec.PeakMemoryBytes - c.persistedPeakMemoryBytes
	heldDelta := c.rec.PeakHeldBytes - c.persistedPeakHeldBytes
	if memDelta <= 0 && heldDelta <= 0 {
		return
	}
	firstPeak := c.persistedPeakMemoryBytes == 0 && c.persistedPeakHeldBytes == 0
	significant := memDelta >= peakPersistMinDeltaBytes || heldDelta >= peakPersistMinDeltaBytes
	due := c.lastPeakSave.IsZero() || sampledAt.Sub(c.lastPeakSave) >= peakPersistMinInterval
	if !firstPeak && !significant && !due {
		return
	}
	if err := e.db.keepCommand(c.cmd().Id, c.rec); err != nil {
		slog.Warn("persist command peak memory", "command", c.cmd().Id, "err", err)
		return
	}
	c.persistedPeakMemoryBytes = c.rec.PeakMemoryBytes
	c.persistedPeakHeldBytes = c.rec.PeakHeldBytes
	c.lastPeakSave = sampledAt
}

// invalidateWorkspaceSyncLocked clears the recorded synced tree/head on wsID's
// repos so the next run or sync never skips syncing after an unclean VM exit
// that may have lost unflushed guest writes (issue #17). BaseCommit is kept
// because it describes the workspace's underlying base snapshot. Call with e.mu
// held.
func (e *Engine) invalidateWorkspaceSyncLocked(wsID, detail string) {
	w, ok := e.workspaces[wsID]
	if !ok {
		return
	}
	ws := w.ws()
	changed := false
	for _, r := range ws.Repos {
		if r.Tree != "" || r.Head != "" || r.FilesChanged != 0 {
			r.Tree = ""
			r.Head = ""
			r.FilesChanged = 0
			changed = true
		}
	}
	if changed {
		e.saveWorkspace(w, change{what: "sync-invalidated", detail: detail})
	}
}

// vmExitReason says how the VM a command ran in ended under it: the command
// never reported an end of its own, so the reason is the VM's, never a
// signal or exit the command did not have.
func vmExitReason(ex unit.VMExit) string {
	switch {
	case ex.Gone:
		return "its VM stopped while it ran"
	case ex.OOMKilled || ex.Result == "oom-kill":
		return "its VM was killed by the host's OOM killer"
	case ex.Signal != 0:
		return fmt.Sprintf("its VM was killed by signal %d", ex.Signal)
	default:
		return "its VM ended: " + vm.ProcessStatus{ExitCode: ex.ExitCode, Detail: ex.Detail}.Why()
	}
}

func vmExitReasonWithPeak(ex unit.VMExit, peak int64) string {
	why := vmExitReason(ex)
	if (ex.OOMKilled || ex.Result == "oom-kill") && peak > 0 {
		return fmt.Sprintf("%s (peak %s)", why, gib(peak))
	}
	return why
}

func vmExitWasSigkill(ex unit.VMExit) bool {
	if ex.Signal == 9 {
		return true
	}
	return strings.Contains(ex.Detail, "signal: 9") || strings.Contains(ex.Detail, "SIGKILL")
}

// vmExitWasHostOOMLocked infers a host OOM kill when a VM exited with SIGKILL
// without systemd's Result=oom-kill (e.g. machined running Firecracker under
// Linux's kernel OOM killer or systemd-oomd). Call with e.mu held.
func (e *Engine) vmExitWasHostOOMLocked(c *command, ex unit.VMExit) bool {
	if !vmExitWasSigkill(ex) {
		return false
	}
	if c.hasStartOOMKills {
		cur := e.oomKills
		if e.cfg.System != nil {
			if n, err := e.cfg.System.OOMKills(); err == nil {
				cur = max(cur, n)
				e.oomKills = cur
			}
		}
		if cur > c.startOOMKills {
			return true
		}
	}
	if e.memPressureHolding || e.usage.GetMemoryPressure() >= admitPressure {
		return true
	}
	if swapHeld, _ := e.swapFullLocked(e.lastMem, e.lastMem.Total > 0); swapHeld {
		return true
	}
	return false
}

// workDiskFullNote reports a full or nearly full guest /work filesystem when a
// command fails so linker SIGBUS and compiler ENOSPC failures clearly point to
// workspace disk exhaustion (board 16509).
func workDiskFullNote(total, avail uint64) string {
	if total == 0 {
		return ""
	}
	if avail > 0 && avail*100 >= total*2 && (total < 10<<30 || avail >= 1<<30) {
		return ""
	}
	var used uint64
	if total > avail {
		used = total - avail
	}
	label := "workspace disk nearly full"
	if avail == 0 {
		label = "workspace disk full"
	}
	return fmt.Sprintf("%s (%s / %s used, %s free on /work)", label, gib(int64(used)), gib(int64(total)), shortBytes(avail))
}

func shortBytes(b uint64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// oomReason explains an OOM kill clearly, including when systemd's default
// OOMPolicy=stop turned a child's OOM kill into SIGTERM on the main process.
func oomReason(st unit.State, peakBytes int64) string {
	var parts []string
	switch {
	case st.Signal == 15:
		parts = append(parts, "systemd stopped the unit with signal 15")
	case st.Signal != 0:
		parts = append(parts, fmt.Sprintf("signal %d", st.Signal))
	case st.ExitCode != 0:
		parts = append(parts, fmt.Sprintf("exit %d", st.ExitCode))
	}
	if peakBytes > 0 {
		parts = append(parts, "peak "+gib(peakBytes))
	}
	if len(parts) == 0 {
		return "killed by the OOM killer"
	}
	return fmt.Sprintf("killed by the OOM killer (%s)", strings.Join(parts, "; "))
}

// admit starts queued commands, highest priority first (their sessions', then
// their own), then base builds (which workspaces wait on), then measurements
// (so waiting measurements hold the line ahead of other work), then attached
// ones (quick runs a client waits on, the fast lane), then the focus
// session's work, then oldest queued first, while they fit. What it starts
// runs until it ends: nothing is frozen to make room.
func (e *Engine) admit(ctx context.Context) {
	e.mu.Lock()
	e.weighHold(e.now())
	before := line{unheard: e.now().Before(e.unheardUntil)}
	focus := e.focusSessionLocked()
	var waiting []*command
	for _, c := range e.commands {
		if c.cmd().State == queued {
			waiting = append(waiting, c)
		}
	}
	slices.SortFunc(waiting, func(a, b *command) int {
		return cmp.Or(
			e.comparePriority(b, a),
			cmpBool(b.isFreshen(), a.isFreshen()),
			cmpBool(b.cmd().Bench, a.cmd().Bench),
			cmpBool(b.cmd().Attached, a.cmd().Attached),
			cmpBool(isFocusCommand(b, focus), isFocusCommand(a, focus)),
			cmp.Compare(a.cmd().QueuedAt, b.cmd().QueuedAt),
			cmp.Compare(a.cmd().Id, b.cmd().Id),
		)
	})
	e.mu.Unlock()
	var mem sysinfo.Mem
	var hasMem bool
	if len(waiting) > 0 {
		if m, err := e.cfg.System.Meminfo(); err == nil && m.Total > 0 {
			mem, hasMem = m, true
		}
	}
	recordWaitLocked := func(c *command, kind, reason string, holds bool) {
		// The numbers change every step and go in heartbeats; the kind of
		// wait is an event.
		c.cmd().Reason = reason
		if kind != c.waiting {
			c.waiting = kind
			ch := change{what: "waiting", detail: reason}
			if kind != "preparing" {
				ch.feed = feed(feedWait, fmt.Sprintf("wait %s · %s", feedCommandLabel(c.cmd()), reason), ref("command", c.cmd().Id))
			}
			e.saveCommand(c, ch)
		}
		before.wait(c, holds)
	}
	for _, c := range waiting {
		e.mu.Lock()
		if e.restarting || ctx.Err() != nil {
			e.mu.Unlock()
			return
		}
		if c.cmd().State != queued || c.stopping || c.intervening {
			e.mu.Unlock()
			continue // stopped meanwhile
		}
		if state, why, terminal := e.terminalWorkspaceForCommand(c); terminal {
			e.end(c, state, nil, why)
			e.mu.Unlock()
			continue
		}
		if e.queueExpiredLocked(c, e.nowMs()) {
			e.end(c, cancelled, nil, queueExpiredReason(c.cmd(), c.cmd().Reason))
			e.mu.Unlock()
			continue
		}
		kind, reason, holds := e.admissionBlocker(c, before, mem, hasMem)
		e.noteUncountedWait(c, kind)
		e.noteMeasurementWaitedOut(c, kind)
		// A command sizing its VM may boot it again at its size: nothing else
		// may use the VM meanwhile, until its unit has started. When joining a
		// live server VM, the VM is already booted at a compatible size.
		var heldVM *sync.RWMutex
		joiningLiveServer := false
		if kind == "" {
			if w, ok := e.workspaces[c.runtimeTarget()]; ok && e.runsInGuest(c) {
				joiningLiveServer = e.hasRunningServerInVMLocked(w.ws().Id, c)
				if !joiningLiveServer && e.vmBoot(c) != (unit.VMBoot{}) {
					if w.vm.TryLock() {
						heldVM = &w.vm
					} else {
						kind, reason = "workspace-busy", "waiting for its workspace: a sync, file read or shell is using its VM"
					}
				}
			}
		}
		var releaseRAM func()
		if b := e.cfg.VM; kind == "" && !joiningLiveServer && b != nil && b.mgr != nil && e.runsInGuest(c) {
			var wait string
			var full bool
			releaseRAM, wait, full = b.mgr.TryReserveBoot(c.runtimeTarget(), e.vmBoot(c).MemMiB)
			if wait != "" {
				kind, reason, holds = "memory", wait, full
			}
		}
		releaseVM := func() {
			if releaseRAM != nil {
				releaseRAM()
				releaseRAM = nil
			}
			if heldVM != nil {
				heldVM.Unlock()
				heldVM = nil
			}
		}
		if kind != "" {
			releaseVM()
			recordWaitLocked(c, kind, reason, holds)
			e.mu.Unlock()
			continue
		}
		c.cmd().Reason = ""
		x := e.executorFor(c)
		inGuest := e.runsInGuest(c)
		onNativeHost := e.runsOnNativeHost(c)
		l, err := e.launch(c)
		volPath := e.commandVolPath(c)
		cmdID := c.cmd().Id
		isBench := c.cmd().Bench
		isTTY := c.cmd().Tty
		outFilter := c.cmd().Filter
		logPath, _ := e.logPath(cmdID)
		if w, ok := e.workspaces[c.runtimeTarget()]; ok && inGuest {
			w.vmUsed = true
			w.vmMeasured = w.vmMeasured || isBench
			if !joiningLiveServer {
				w.vmBoot = l.guest.VM
			}
		}
		var beforeStart func(context.Context) error
		var onStartFail func()
		if c.managedFreshen != nil {
			beforeStart = c.managedFreshen.beforeStart
			onStartFail = c.managedFreshen.onStartFail
		}
		var admitDone chan struct{}
		if err == nil {
			c.admitting = true
			c.admitStopErr = nil
			admitDone = make(chan struct{})
			c.admitDone = admitDone
		}
		e.mu.Unlock()
		finishAdmit := func() {
			if admitDone != nil {
				c.admitting = false
				c.admitDone = nil
				close(admitDone)
			}
		}
		madeTmp := false
		if err == nil && !inGuest && !onNativeHost {
			if err = e.makeTmp(c); err != nil {
				err = fmt.Errorf("make its tmp: %w", err)
			} else {
				madeTmp = true
			}
		}
		if err == nil {
			// If Stop cancelled c or its workspace became terminal before or
			// during makeTmp, remove the newly created tmpDir and skip starting
			// the unit.
			e.mu.Lock()
			termState, termWhy, termWS := e.terminalWorkspaceForCommand(c)
			cancelledEarly := c.cmd().State != queued || c.stopping || termWS
			e.mu.Unlock()
			if cancelledEarly {
				releaseVM()
				if madeTmp {
					removeTmp(volPath, cmdID)
				}
				e.mu.Lock()
				stopping, stopBy := c.stopping, c.stopBy
				c.stopping, c.stopBy = false, nil
				if api.Live(c.cmd().State) {
					if termWS && !stopping {
						e.end(c, termState, nil, termWhy)
					} else {
						e.endBy(c, cancelled, nil, c.stopWhy, stopBy)
					}
				}
				finishAdmit()
				e.mu.Unlock()
				continue
			}
		}
		ranBeforeStart := false
		if err == nil && beforeStart != nil {
			if err = beforeStart(ctx); err == nil {
				ranBeforeStart = true
				e.mu.Lock()
				cancelledAfterBefore := c.cmd().State != queued || c.stopping
				e.mu.Unlock()
				if cancelledAfterBefore {
					releaseVM()
					if onStartFail != nil {
						onStartFail()
					}
					if madeTmp {
						removeTmp(volPath, cmdID)
					}
					e.mu.Lock()
					stopBy := c.stopBy
					c.stopping, c.stopBy = false, nil
					if api.Live(c.cmd().State) {
						e.endBy(c, cancelled, nil, c.stopWhy, stopBy)
					}
					finishAdmit()
					e.mu.Unlock()
					continue
				}
			}
		}
		if err == nil {
			err = e.stopLeftover(ctx, c)
		}
		if err == nil && isBench {
			e.holdLoud(ctx, c)
			if err = e.cfg.Bench.On(ctx); err != nil {
				err = fmt.Errorf("isolate the node: %w", err)
			}
		}
		if err == nil && outFilter != nil && logPath != "" {
			// Queries read it filtered once the engine forgets the command:
			// one whose filter is not recorded would then read unfiltered, so
			// it does not start.
			if werr := cmdlog.WriteFilter(logPath, outFilter); werr != nil {
				err = fmt.Errorf("record its output filter: %w", werr)
			}
		}
		var booted string
		var startOOM int64
		startOOMErr := errors.ErrUnsupported
		if err == nil {
			if e.cfg.System != nil {
				startOOM, startOOMErr = e.cfg.System.OOMKills()
			}
			if isTTY && logPath != "" {
				_ = cmdlog.WriteTTYCols(logPath, settle.ScreenCols)
			}
			startCall := time.Now()
			if err = e.recordLaunch(cmdID); err == nil {
				err = x.Start(ctx, l)
			}
			if err == nil && e.cfg.VM != nil {
				if b, ok := e.cfg.VM.BootSince(c.cmd().WorkspaceId, startCall); ok {
					booted = " · VM booted in " + b.String()
				}
			}
		}
		releaseVM()
		if err != nil && ranBeforeStart && onStartFail != nil {
			onStartFail()
		}
		e.mu.Lock()
		if err != nil {
			e.forgetLaunchLocked(cmdID)
			stopping := c.stopping
			alreadyEnded := !api.Live(c.cmd().State)
			if !alreadyEnded && !stopping && ctx.Err() != nil {
				// The worker is shutting down (e.g. restarting for an upgrade):
				// leave the command queued so the next worker process starts it
				// cleanly instead of failing it with context.Canceled (#16091).
				slog.Info("deferring command start across worker shutdown", "command", cmdID, "err", err)
				finishAdmit()
				e.mu.Unlock()
				if madeTmp {
					removeTmp(volPath, cmdID)
				}
				return
			}
			if !alreadyEnded && !stopping && errors.Is(err, errBootMemoryFull) {
				// Retry on a later admission pass, never sleep in the node-wide
				// admission loop. The original queue deadline still applies.
				c.bootRetryAt = e.now().Add(5 * time.Second)
				recordWaitLocked(c, "memory", bootMemoryWait, true)
				finishAdmit()
				e.mu.Unlock()
				continue
			}
			if isUserStartError(err) {
				slog.Info("start command failed", "command", cmdID, "err", err)
			} else {
				slog.Error("start command", "command", cmdID, "err", err)
			}
			if !alreadyEnded && !stopping {
				wsID := c.cmd().WorkspaceId
				if w, ok := e.workspaces[wsID]; ok && w.ws().State != released {
					if errors.Is(err, errNoWorkspaceCell) {
						// Nothing boots it again: it fails, and c with the rest
						// queued in it, so the session's next run gets a new
						// workspace in its place.
						e.failWorkspaceLocked(w, fmt.Sprintf("this node lost the cladefs cell of workspace %s, so nothing can run in it again", wsID))
						finishAdmit()
						e.mu.Unlock()
						continue
					}
					if errors.Is(err, vm.ErrCellBusy) {
						// Cell stayed EBUSY past machined's retry window (cladefs #16683):
						// retire the workspace so the next run gets a fresh one instead of
						// wedging the session on the same dead cell.
						e.failWorkspaceLocked(w, fmt.Sprintf("workspace %s's cladefs cell is wedged EBUSY; rerun to get a fresh workspace (%v)", wsID, err))
						finishAdmit()
						e.mu.Unlock()
						continue
					}
					if strings.Contains(err.Error(), "sync mismatch:") {
						// Clear cached tree/head so the next run forces a full resync (#12637).
						if cur := repoOf(w.ws(), c.rec.RepoId); cur != nil {
							cur.Tree = ""
							cur.Head = ""
							e.saveWorkspace(w, change{what: "sync-mismatch", detail: err.Error()})
						}
					}
					if errors.Is(err, vm.ErrGuestdBootTimeout) {
						w.bootTimeouts++
						if w.bootTimeouts >= workspaceBootTimeoutRetireThreshold {
							e.failWorkspaceLocked(w, fmt.Sprintf("workspace %s failed to boot %d times in a row (hotbed-guestd timed out); rerun to get a fresh workspace (%v)", wsID, w.bootTimeouts, err))
							finishAdmit()
							e.mu.Unlock()
							continue
						}
					}
				}
				e.end(c, failed, nil, api.FormatStartErrorReason(err))
				finishAdmit()
				e.mu.Unlock()
				continue
			}
			e.mu.Unlock()
			if madeTmp {
				removeTmp(volPath, cmdID)
			}
			e.mu.Lock()
			stopBy := c.stopBy
			c.stopping, c.stopBy = false, nil
			if stopping && api.Live(c.cmd().State) {
				e.endBy(c, cancelled, nil, c.stopWhy, stopBy)
			}
			finishAdmit()
			e.mu.Unlock()
			continue
		}
		cmd := c.cmd()
		if w, ok := e.workspaces[cmd.WorkspaceId]; ok {
			w.bootTimeouts = 0
		}
		if cmd.State != queued || c.stopping {
			// Stopped while it started.
			e.mu.Unlock()
			if stopErr := x.Stop(ctx, l.ref); stopErr != nil {
				slog.Warn("stop a command stopped while it started", "command", cmdID, "err", stopErr)
				// Keep the command running (non-terminal) and preserve its tmpDir
				// so a subsequent Stop retry calls Units.Stop again and cleans up
				// once the unit actually stops.
				e.mu.Lock()
				c.stopping, c.stopBy = false, nil
				c.admitStopErr = stopErr
				now := e.nowMs()
				cmd.State = running
				cmd.StartedAt = &now
				detail := "stop failed while starting: " + stopErr.Error()
				cmd.Timeline = append(cmd.Timeline, &pb.CommandEvent{At: now, What: "admitted", Detail: detail})
				e.saveCommand(c, change{what: "admitted", detail: detail})
				finishAdmit()
				e.watchExitBgLocked(ctx, c)
				e.mu.Unlock()
				continue
			}
			if ranBeforeStart && onStartFail != nil {
				onStartFail()
			}
			if madeTmp {
				removeTmp(volPath, cmdID)
			}
			e.mu.Lock()
			stopBy := c.stopBy
			c.stopping, c.stopBy = false, nil
			c.admitStopErr = nil
			if api.Live(cmd.State) {
				e.endBy(c, cancelled, nil, c.stopWhy, stopBy)
			}
			finishAdmit()
			e.mu.Unlock()
			continue
		}
		now := e.nowMs()
		cmd.State = running
		cmd.StartedAt = &now
		if startOOMErr == nil {
			c.startOOMKills = startOOM
			c.hasStartOOMKills = true
		}
		if isFocusEligible(c) {
			e.lastFocusSession = e.focusSessionLocked()
		}
		finishAdmit()
		var parts []string
		if cmd.Bench {
			parts = append(parts, "measurement on CPUs "+e.cfg.Bench.CPUs().String())
		}
		if cmd.Limits.GetCpuWeight() > 0 && cmd.Limits.GetCpuWeight() != 100 {
			parts = append(parts, fmt.Sprintf("weight %d", cmd.Limits.GetCpuWeight()))
		}
		if cmd.Limits.GetMemoryLowBytes() > 0 {
			parts = append(parts, "low "+limit(cmd.Limits.GetMemoryLowBytes()))
		}
		if cmd.Limits.GetMemoryHighBytes() > 0 {
			parts = append(parts, "high "+limit(cmd.Limits.GetMemoryHighBytes()))
		}
		if booted != "" {
			parts = append(parts, strings.TrimPrefix(booted, " · "))
		}
		cmd.Timeline = append(cmd.Timeline, &pb.CommandEvent{At: now, What: "admitted", Detail: strings.Join(parts, " · ")})
		ch := change{what: "admitted"}
		switch {
		case cmd.Bench:
			ch.feed = feed(feedAdmit, fmt.Sprintf("measure %s · %s on CPUs %s", feedCommandLabel(cmd), cmd.WorkspaceId, e.cfg.Bench.CPUs()), ref("command", cmd.Id))
		case cmd.Kind != "freshen":
			ch.feed = feed(feedAdmit, fmt.Sprintf("admit %s · %s", feedCommandLabel(cmd), cmd.WorkspaceId), ref("command", cmd.Id))
		}
		e.saveCommand(c, ch)
		e.watchExitBgLocked(ctx, c)
		e.mu.Unlock()
		// Refresh physical memory after starting a command (which may have
		// booted a Firecracker VM or faulted RAM) before checking the next
		// queued command in the same tick.
		if m, err := e.cfg.System.Meminfo(); err == nil && m.Total > 0 {
			mem, hasMem = m, true
		}
	}
}

// stopLeftover stops a unit of c's name already there: one a worker that
// stopped between starting it and recording that left, running on
// unwatched, in a measurement's slice too.
func (e *Engine) stopLeftover(ctx context.Context, c *command) error {
	x, r := e.executorFor(c), e.ref(c)
	st, err := x.Status(ctx, r)
	if err != nil || !st.Loaded {
		return err
	}
	slog.Warn("stop a unit left by a worker that stopped as it started it", "command", c.cmd().Id)
	if err := x.Stop(ctx, r); err != nil {
		return fmt.Errorf("stop the unit a worker before left: %w", err)
	}
	return nil
}

// terminalWorkspaceForCommand reports whether c belongs to a workspace that
// can never run it (failed, released, or missing) and the terminal command
// state and reason to end c with. Call with e.mu held.
func (e *Engine) terminalWorkspaceForCommand(c *command) (pb.CommandState, string, bool) {
	wsID := c.cmd().WorkspaceId
	if wsID == "" {
		return 0, "", false // freshen commands run on a base, not a workspace
	}
	w, ok := e.workspaces[wsID]
	if !ok {
		return failed, fmt.Sprintf("its workspace %s no longer exists", wsID), true
	}
	switch w.ws().State {
	case failedWS:
		return failed, api.WorkspaceFailedReason(w.ws().Reason), true
	case released:
		return cancelled, "workspace released", true
	default:
		return 0, "", false
	}
}

// isFocusEligible reports whether c participates in session-focus scheduling:
// regular session-owned work (not benchmarks, dev servers, or base builds).
func isFocusEligible(c *command) bool {
	cmd := c.cmd()
	return cmd.SessionId != "" && !cmd.Bench && cmd.Kind != "server" && !c.isFreshen()
}

func isFocusCommand(c *command, focus string) bool {
	return focus != "" && isFocusEligible(c) && c.cmd().SessionId == focus
}

// focusSessionLocked returns the session currently focused for completion on
// this node, or "" if no session-scoped work is active:
//  1. The session of the highest-priority, oldest-started running command.
//  2. Otherwise, e.lastFocusSession if it still has a queued command at the
//     highest queued priority (so a session finishes its already-queued work
//     in its warm workspace/VM before switching).
//  3. Otherwise, the session of the highest-priority, oldest-queued command.
//
// Call with e.mu held.
func (e *Engine) focusSessionLocked() string {
	var bestRun, bestQueue *command
	for _, c := range e.commands {
		if c.stopping || c.deactivating || !isFocusEligible(c) {
			continue
		}
		switch c.cmd().State {
		case running:
			if bestRun == nil || cmp.Or(
				e.comparePriority(bestRun, c),
				cmp.Compare(c.cmd().GetStartedAt(), bestRun.cmd().GetStartedAt()),
				cmp.Compare(c.cmd().Id, bestRun.cmd().Id),
			) < 0 {
				bestRun = c
			}
		case queued:
			if bestQueue == nil || cmp.Or(
				e.comparePriority(bestQueue, c),
				cmp.Compare(c.cmd().QueuedAt, bestQueue.cmd().QueuedAt),
				cmp.Compare(c.cmd().Id, bestQueue.cmd().Id),
			) < 0 {
				bestQueue = c
			}
		}
	}
	if bestRun != nil {
		return bestRun.cmd().SessionId
	}
	if bestQueue == nil {
		return ""
	}
	for _, c := range e.commands {
		if c.stopping || c.deactivating || !isFocusEligible(c) {
			continue
		}
		if c.cmd().State == queued && c.cmd().SessionId == e.lastFocusSession && e.comparePriority(c, bestQueue) == 0 {
			return e.lastFocusSession
		}
	}
	return bestQueue.cmd().SessionId
}

// admissionBlocker says why c cannot start now, as a kind (preparing,
// measurement, behind-measurement, behind-priority, quiet, cladefsd,
// cladefs-memory, disk, memory, pressure, cpu) and a reason with the numbers
// as they are, or "" if it can; and whether it waits for room that the work
// queued after it would take (line.wait). before is who waits ahead of it;
// physical memory is measured by mem when hasMem. Call with e.mu held.
func (e *Engine) admissionBlocker(c *command, before line, mem sysinfo.Mem, hasMem bool) (kind, reason string, holds bool) {
	if e.now().Before(c.bootRetryAt) {
		return "memory", bootMemoryWait, true
	}
	if e.systemUpgrading {
		return "upgrade", "waiting: node is upgrading cladefs", true
	}
	if wsID := c.cmd().WorkspaceId; wsID != "" {
		w, ok := e.workspaces[wsID]
		if !ok {
			return "workspace-missing", fmt.Sprintf("its workspace %s no longer exists", wsID), false
		}
		switch w.ws().State {
		case failedWS:
			return "workspace-failed", api.WorkspaceFailedReason(w.ws().Reason), false
		case released:
			return "workspace-released", "workspace released", false
		case preparing:
			// Its setup command is what it prepares for.
			if w.rec.SetupCommand != c.cmd().Id {
				return "preparing", w.ws().Reason, false
			}
		}
		if w.releasing {
			return "releasing", "workspace is being released", false
		}
		if w.snapshotting {
			return "workspace-busy", "workspace is being snapshotted", false
		}
		if w.isSyncingLocked() {
			return "syncing", "workspace is syncing", false
		}
		if e.runsInGuest(c) {
			if r := e.vmBlockerLocked(c, w); r != "" {
				return "workspace-busy", r, false
			}
		}
	}
	// Started by hand: past the node's holds, the room it has and work
	// waiting ahead, not past a measurement's quiet volume.
	byHand := api.StartedByHand(c.cmd())
	// A base build may be what a run ahead waits for, as in keptRoomFrom.
	if before.unheard && !byHand && !c.isFreshen() {
		return "controller", "waiting to hear from the controller which sessions go first: the worker just started", false
	}
	if first := before.first; first != nil && !byHand && e.sessionPriority(c) < e.sessionPriority(first) {
		return "behind-priority", fmt.Sprintf("waiting behind %s, which waits for room: its session %s has a higher priority", first.cmd().Id, first.cmd().SessionId), false
	}
	if r := e.keptRoomFrom(c); r != nil && !byHand {
		return "behind-priority", fmt.Sprintf("waiting: the node's next room is for a run of session %s, which has a higher priority (%d)", r.SessionId, r.Priority), false
	}
	switch {
	case c.cmd().Bench:
		if k, r := e.benchBlocker(before.ahead); r != "" {
			return k, r, false
		}
	case before.holder != nil && !byHand:
		return "behind-measurement", fmt.Sprintf("waiting behind measurement %s, which waits for room", before.holder.cmd().Id), false
	default:
		if r := e.quietBlocker(c); r != "" {
			return waitQuiet, r, false
		}
	}
	if byHand {
		return "", "", false
	}
	if k, r := e.roomFor(c, mem, hasMem); r != "" {
		// A full disk, a node-wide hold, already blocks every command on its
		// own; do not mislabel subsequent work as waiting behind a measurement.
		holds := k != "disk" && k != "cladefs-disk"
		return k, r, holds
	}
	if c.cmd().Bench {
		if r := e.benchRoom(); r != "" {
			return "measurement", r, true
		}
	}
	return "", "", false
}

// room says why the node has no room for c now, as a kind and a reason, or
// "". Call with e.mu held.
func (e *Engine) room(c *command) (kind, reason string) {
	return e.roomFor(c, sysinfo.Mem{}, false)
}

// On macOS a guest can grow to the entire usable host budget before the
// pressure signal changes (#16823). Limit concurrent VM commands by guest
// RAM separately from working-set estimates, which still govern native jobs.
// Call with e.mu held after checking workspace compatibility.
func (e *Engine) darwinVMWait(c *command) string {
	if e.resources.GetOs() != "darwin" || e.commandRuntime(c) != runtime.KindVM {
		return ""
	}
	guests := make(map[string]int64)
	for _, other := range e.commands {
		if other == c || (!other.admitting && !reserves(other.cmd().State)) || e.commandRuntime(other) != runtime.KindVM {
			continue
		}
		id := other.runtimeTarget()
		if id == c.runtimeTarget() {
			return "" // joining a server in an existing guest
		}
		// Server clients can omit their VM size. Charge the running guest
		// once, at its boot size, even after the server itself exits.
		boot := e.vmBoot(other)
		if w := e.workspaces[id]; w != nil && w.vmUsed {
			boot = w.vmBoot
		}
		guests[id] = max(guests[id], e.memoryBudgetBytes(true, int64(boot.MemMiB)<<20, 0))
	}
	var allocated int64
	for _, size := range guests {
		allocated += size
	}
	want := e.memoryBudgetBytes(true, int64(e.vmBoot(c).MemMiB)<<20, 0)
	if limit := e.admitLimit(); allocated+want > limit {
		return fmt.Sprintf("waiting for VM RAM: needs %s, active guests configured for %s, budget %s", gib(want), gib(allocated), gib(limit))
	}
	return ""
}

// roomFor checks node capacity for c, measuring physical memory by mem when
// hasMem: a cladefsd that cannot do its job, cladefsd memory starvation, disk, memory
// reservations, physical memory headroom, and memory and CPU pressure. Call with e.mu held.
func (e *Engine) roomFor(c *command, mem sysinfo.Mem, hasMem bool) (kind, reason string) {
	if e.cladefsd.holding {
		return "cladefsd", "waiting: " + e.cladefsd.reason(e.now())
	}
	if cladefsHeld, cladefsReason := e.cladefsMemoryStarved(); cladefsHeld {
		return "cladefs-memory", "waiting: " + cladefsReason
	}
	if e.diskLow() {
		return "disk", fmt.Sprintf("waiting for disk: %s free", gib(e.disk.FreeBytes))
	}
	if e.governedFull() {
		return "cladefs-disk", fmt.Sprintf("waiting for disk: cladefsd's disk governor refuses the VMs' writes, the cells committing all %s it allows them", gib(e.governed.allowance))
	}
	if why := e.darwinVMWait(c); why != "" {
		return "memory", why
	}
	// Reservations that already fill the limit hold even a command that
	// reserves nothing: every real command uses memory, and one reserving
	// the whole limit (a base build capped at it) claims the node until it
	// ends.
	limit := e.admitLimit()
	reserved := e.reserved()
	if with := e.reservedWith(c); with > limit || (reserved > 0 && reserved >= limit) {
		if want := e.reservation(c); want > 0 {
			return "memory", fmt.Sprintf("waiting for memory: needs %s, and running commands hold, are guaranteed or expect %s (%s with it, limit %s)", gib(want), gib(reserved), gib(with), gib(limit))
		}
		return "memory", fmt.Sprintf("waiting for memory: running commands hold, are guaranteed or expect %s (limit %s)", gib(reserved), gib(limit))
	}
	var memTotal, memUsed int64
	if hasMem {
		memTotal, memUsed = mem.Total, e.effectiveMemUsedLocked(mem)
	} else if e.lastMem.Total > 0 {
		memTotal, memUsed = e.lastMem.Total, e.effectiveMemUsedLocked(e.lastMem)
	} else if t := e.resources.GetMemoryBytes(); t > 0 && e.usage.GetMemoryUsedBytes() > 0 {
		memTotal, memUsed = t, e.usage.GetMemoryUsedBytes()
	}
	// A solo VM workspace on an otherwise idle node can hold host memory above
	// fullAt purely from its own already-faulted guest RAM while memory PSI is
	// low; bypass fullAt/physRoom ONLY when no other started command exists on
	// the node so a single VM never self-deadlocks, without letting new VMs
	// pile onto an already-full multi-command node.
	vmSoloBypass := e.runsInGuest(c) && !e.hasOtherStartedCommandLocked(c.runtimeTarget())
	if memTotal > 0 && !vmSoloBypass {
		physRoom := memTotal - memUsed
		if memUsed >= int64(float64(memTotal)*fullAt) {
			return "memory", fmt.Sprintf("waiting for memory: %.0f%% in use (%s physically available on the node)", 100*float64(memUsed)/float64(memTotal), gib(max(0, physRoom)))
		}
		// When a fixed swap budget (MemorySwapMax / Linux swap partition) is
		// saturated (>= 95% used) and RAM is already above swapFullRAM with
		// work running, nothing more can spill to swap: queue new work instead
		// of piling into a permanent memory.high PSI livelock. Dynamic OS swap
		// (macOS SwapDynamic) grows on demand and is bounded by diskLow.
		if !c.cmd().Bench {
			if swapHeld, swapReason := e.swapFullLocked(mem, hasMem); swapHeld {
				return "memory", "waiting for memory: " + swapReason
			}
		}
		// A freshen's MemoryLowBytes is an intra-hotbed concurrency reservation
		// sized from an earlier build's PeakHeldBytes (anon + swap, capped at
		// admitLimit), not a requirement that all of it sit free in physical
		// RAM before starting: OS/kernel/ZFS ARC overhead or a shared host
		// routinely keeps idle MemAvailable below admitLimit, so requiring
		// want <= physRoom would deadlock base builds on idle nodes
		// (board 11078). Explicit caller --mem-low guarantees, and what a
		// command has already held, still verify physical headroom; the
		// default reservation does not: it is an estimate for admission.
		if held := max(c.cmd().Limits.GetMemoryLowBytes(), c.rec.PeakHeldBytes); !c.isFreshen() && held > physRoom {
			return "memory", fmt.Sprintf("waiting for memory: needs %s, %s physically available on the node", gib(held), gib(max(0, physRoom)))
		}
	}
	switch {
	case e.memPressureHolding || e.usage.GetMemoryPressure() >= admitPressure:
		return "pressure", fmt.Sprintf("waiting: memory pressure %.0f%% (resumes under %.0f%%)", e.usage.GetMemoryPressure(), memPressureResumeAt)
	case e.cpu.holding && !c.cmd().Bench:
		return "cpu", e.cpu.waitReason(e.usage.GetCpuPressure(), e.usage.GetCpuBusy())
	}
	return "", ""
}

// launch is how to start c, on the executor that runs it. Call with e.mu
// held.
func (e *Engine) launch(c *command) (launch, error) {
	l := launch{ref: e.ref(c)}
	var err error
	switch {
	case e.runsOnNativeHost(c):
		l.native, err = e.nativeSpec(c)
	case e.runsInGuest(c):
		l.guest, err = e.guestSpec(c)
	default:
		l.host, err = e.unitSpec(c)
	}
	return l, err
}

// A guest cannot see the host measurement slice. Derive the marker from
// the scheduled command, even if the caller inherited a different value.
func (c *command) launchEnv() []string {
	env := make([]string, 0, len(c.rec.Env)+1)
	for _, kv := range c.rec.Env {
		if !strings.HasPrefix(kv, "HOTBED_BENCH=") {
			env = append(env, kv)
		}
	}
	if c.cmd().Bench {
		env = append(env, "HOTBED_BENCH=1")
	}
	return env
}

// commandEnv is what every command's environment starts with, wherever it
// runs. Call with e.mu held.
func (e *Engine) commandEnv(c *command) []string {
	cmd := c.cmd()
	runDir := e.runtimeChrootDir()
	if e.runsInGuest(c) {
		runDir = e.guestRuntimeDir()
	}
	env := append(cacheEnv(), "XDG_RUNTIME_DIR="+runDir, "SCCACHE_SERVER_UDS="+runDir+"/sccache.sock")
	if e.runsInGuest(c) {
		if e.cfAuth != nil {
			env = append(env, e.cfAuth.WorkspaceEnv(c.rec.Env)...)
		}
	}
	env = append(env, c.launchEnv()...)
	env = append(env, "HOTBED_WORKSPACE="+cmd.WorkspaceId, "HOTBED_COMMAND="+cmd.Id)
	if u := e.progressURL(c); u != "" {
		env = append(env, cmdprogress.EnvVar+"="+u)
		if e.ciCache != nil && ciCacheRepo(c) != "" {
			env = append(env, "HOTBED_CI_CACHE_URL="+u+"/cache")
		}
		if fu := e.falsimURL(c); fu != "" {
			env = append(env, "HOTBED_FALSIM_URL="+fu)
		}
	}
	vmMem := cmd.VmMemoryBytes
	if e.runsInGuest(c) {
		vmMem = int64(e.vmBoot(c).MemMiB) << 20
	}
	if mem := e.memoryBudgetBytes(e.runsInGuest(c), vmMem, cmd.Limits.GetMemoryHighBytes()); mem > 0 {
		env = append(env, "HOTBED_MEMORY_BYTES="+strconv.FormatInt(mem, 10))
	}
	return env
}

// guestSpec is c as a command in its VM: in a workspace's, with the
// workspace's home and the worker's git credentials, as in a rootfs; a base
// build's freshen brings its own. Call with e.mu held.
func (e *Engine) guestSpec(c *command) (runtime.CommandSpec, error) {
	cmd := c.cmd()
	logPath, err := e.logPath(cmd.Id)
	if err != nil {
		return runtime.CommandSpec{}, err
	}
	env, pathPrefix := e.commandEnv(c), cachePath
	if !c.isVMFreshen() {
		env, pathPrefix = e.workspaceEnv(env, pathPrefix)
	}
	user, _, _ := e.guestIdentity()
	var cpuWeight int
	var memLow, memHigh int64
	if c.isFreshen() {
		cpuWeight = int(cmd.Limits.GetCpuWeight())
		memLow = cmd.Limits.GetMemoryLowBytes()
	}
	return runtime.CommandSpec{
		ID:           cmd.Id,
		Argv:         cmd.Args,
		Dir:          c.rec.Dir,
		Env:          append(env, guestPath(pathPrefix)),
		User:         user,
		CPUWeight:    cpuWeight,
		MemoryLow:    memLow,
		MemoryHigh:   memHigh,
		LogPath:      logPath,
		VM:           e.vmBoot(c),
		TTY:          cmd.Tty,
		TTYInput:     cmd.TtyInput,
		Repo:         cmd.Repo,
		ExpectedHead: c.expectedHead,
	}, nil
}

// unitSpec is c as a systemd unit on the host, chrooted in its volume.
// Call with e.mu held.
func (e *Engine) unitSpec(c *command) (unit.Spec, error) {
	cmd := c.cmd()
	if cmd.Tty {
		return unit.Spec{}, api.Errorf(api.CodePlatformNotSupported, "a command in a terminal needs the vm runtime: a systemd unit writes its output to a file")
	}
	logPath, err := e.logPath(cmd.Id)
	if err != nil {
		return unit.Spec{}, err
	}
	tmpDir, err := e.tmpDir(c)
	if err != nil {
		return unit.Spec{}, err
	}
	runDir, err := e.runtimeDir(c)
	if err != nil {
		return unit.Spec{}, err
	}
	props := slices.Clone(e.cfg.UnitProperties)
	if cmd.Bench {
		// Measurements run at normal CPU and IO priority: on CPUs of their
		// own they compete only with the kernel's per-CPU threads, which a
		// niced or idle-scheduled measurement yields to.
		props = slices.DeleteFunc(props, isPriorityProperty)
	} else {
		// Normal work yields to desktop and system processes, unless the
		// worker's config overrides a property explicitly.
		if !hasProperty(props, "Nice=") {
			props = append(props, "Nice=19")
		}
		if !hasProperty(props, "IOSchedulingClass=") {
			props = append(props, "IOSchedulingClass=idle")
		}
	}
	var cpuWeight int
	var memLow int64
	if c.isFreshen() {
		cpuWeight = int(cmd.Limits.GetCpuWeight())
		memLow = cmd.Limits.GetMemoryLowBytes()
	}
	spec := unit.Spec{
		Name:         c.unitName(),
		Slice:        e.sliceOf(c),
		Argv:         cmd.Args,
		Dir:          c.rec.Dir,
		Tmp:          tmpDir,
		User:         e.cfg.User,
		Env:          e.commandEnv(c),
		PathPrefix:   cachePath,
		CPUWeight:    cpuWeight,
		MemoryLow:    memLow,
		Log:          logPath,
		NoSwap:       cmd.Bench,
		Capabilities: []string{"CAP_PERFMON"},
		TraceFS:      true,
		Properties:   props,
		Binds:        []unit.Bind{{Source: runDir, Target: e.runtimeChrootDir()}},
	}
	e.inRootfs(&spec, e.commandVolPath(c))
	if entries := workenv.Load(e.workRoot(c.rec.Volume)); len(entries) > 0 {
		spec.Env = workenv.MergeDefaults(spec.Env, entries)
	}
	return spec, nil
}

// inRootfs makes spec run chrooted in volPath: its home there, the scratch
// disk at its own path, the worker's containers.conf defaults, the worker's
// git credentials and hotbed-keep bound read-only.
func (e *Engine) inRootfs(spec *unit.Spec, volPath string) {
	spec.Env, spec.PathPrefix = e.workspaceEnv(spec.Env, spec.PathPrefix)
	spec.RootDir = volPath
	if d := e.cfg.ScratchDisk; d != "" {
		spec.Binds = append(spec.Binds, unit.Bind{Source: d, Target: d})
	}
	if e.containersConf != "" {
		spec.ReadOnlyBinds = append(spec.ReadOnlyBinds, unit.Bind{Source: e.containersConf, Target: containersConfChrootPath})
	}
	if e.gitAuth != nil {
		spec.ReadOnlyBinds = append(spec.ReadOnlyBinds, unit.Bind{Source: e.gitAuth.Dir(), Target: gitauth.ChrootDir})
	}
	if exe, err := os.Executable(); err != nil {
		slog.Error("bind "+kept.Name+": find this worker's binary", "err", err)
	} else {
		spec.ReadOnlyBinds = append(spec.ReadOnlyBinds, unit.Bind{Source: exe, Target: kept.BinDir + "/" + kept.Name})
	}
}

// workspaceEnv is env and pathPrefix as a workspace's commands and shells
// have them, in a rootfs or a VM: their home, and git and gh pointed at
// the worker's git credentials at gitauth.ChrootDir.
func (e *Engine) workspaceEnv(env, pathPrefix []string) ([]string, []string) {
	user, _, _ := e.guestIdentity()
	env = append(env, "HOME="+e.chrootHome())
	if user != "" {
		env = append(env, "USER="+user, "LOGNAME="+user)
	}
	if e.gitAuth != nil {
		env = append(e.gitAuth.ChrootEnv(), env...)
		pathPrefix = append([]string{gitauth.ChrootDir + "/bin"}, pathPrefix...)
	}
	return env, pathPrefix
}

// guestIdentity is the user, UID and GID inside a VM's guest rootfs.
// It comes from BaseSpec — never from the worker's host user (e.cred /
// e.cfg.User) — because VM workers share one base image (hotbed, 1000)
// regardless of what host user the worker runs as (e.g. hotbed 1001 on
// cloud nodes, ramon 501 on Macs).
func (e *Engine) guestIdentity() (user string, uid, gid int) {
	sp := e.cfg.BaseSpec.Normalized()
	return sp.User, sp.UID, sp.GID
}

func (e *Engine) guestRuntimeDir() string {
	_, uid, _ := e.guestIdentity()
	return fmt.Sprintf("/run/user/%d", uid)
}

func (e *Engine) runtimeChrootDir() string {
	if e.cred != nil {
		return fmt.Sprintf("/run/user/%d", e.cred.Uid)
	}
	return fmt.Sprintf("/run/user/%d", e.cfg.BaseSpec.Normalized().UID)
}

func (e *Engine) chrootHome() string {
	return e.cfg.BaseSpec.Normalized().Home
}

func isPriorityProperty(p string) bool {
	return strings.HasPrefix(p, "Nice=") ||
		strings.HasPrefix(p, "IOSchedulingClass=") ||
		strings.HasPrefix(p, "IOSchedulingPriority=") ||
		strings.HasPrefix(p, "CPUSchedulingPolicy=")
}

func hasProperty(props []string, prefix string) bool {
	return slices.ContainsFunc(props, func(p string) bool { return strings.HasPrefix(p, prefix) })
}

func (c *command) isFreshen() bool { return c.cmd().Kind == "freshen" }

// hasOtherStartedCommandLocked reports whether any running or held command
// outside wsID currently exists on the node. Call with e.mu held.
func (e *Engine) hasOtherStartedCommandLocked(wsID string) bool {
	for _, other := range e.commands {
		if other.stopping || other.deactivating {
			continue
		}
		st := other.cmd().State
		if st != running && st != parked {
			continue
		}
		if wsID == "" || other.runtimeTarget() != wsID {
			return true
		}
	}
	return false
}

// hasRunningWorkLocked reports whether any non-stopping command is currently
// running on the node. Call with e.mu held.
func (e *Engine) hasRunningWorkLocked() bool {
	for _, c := range e.commands {
		if !c.stopping && !c.deactivating && c.cmd().State == running {
			return true
		}
	}
	return false
}

// cmpBool orders false before true.
func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	}
	return 1
}

// reconcileInactiveUnit checks whether c's unit is no longer active (gone,
// exited, or deactivating) after Freeze or Thaw failed. When it is, it settles
// an exited/gone unit or marks c deactivating and returns true so callers do
// not log a spurious error or retry in a loop (board 7695).
func (e *Engine) reconcileInactiveUnit(ctx context.Context, c *command) bool {
	st, err := e.executorFor(c).Status(ctx, e.ref(c))
	sampledAt := e.now()
	if err != nil || st.Running {
		return false
	}
	if !st.Loaded || st.Exited {
		e.removeUnit(ctx, c, st)
		e.observe(ctx, c, st, sampledAt)
		return true
	}
	e.mu.Lock()
	if api.Live(c.cmd().State) && !c.stopping {
		c.deactivating = true
	}
	e.mu.Unlock()
	return true
}

// uncountedWait reports whether queued c, blocked as kind, waits on
// something whose own time limit bounds the wait, so that it does not count
// against maxQueueWait: a measurement, its workspace's setup command, or an
// active base freshen for its workspace's base — all of which run under their
// own hard limits and can take longer than maxQueueWait (e.g. a cladefs
// freshen or guest kernel build, board #16856). Call with e.mu held.
func (e *Engine) uncountedWait(c *command, kind string) bool {
	if waitsOnMeasurement(kind) {
		return true
	}
	if kind != "preparing" {
		return false
	}
	w, ok := e.workspaces[c.cmd().WorkspaceId]
	if !ok {
		return false
	}
	if w.rec.SetupCommand != "" {
		if setup, ok := e.commands[w.rec.SetupCommand]; ok && (setup.cmd().State == queued || started(setup.cmd().State)) {
			return true
		}
	}
	if baseID := w.ws().BaseId; baseID != "" {
		if b, ok := e.bases[baseID]; ok && b.State == building {
			return true
		}
	}
	return false
}

// noteUncountedWait starts or stops the part of queued c's wait that does not
// count against maxQueueWait, as it now waits for kind (uncountedWait). Call
// with e.mu held.
func (e *Engine) noteUncountedWait(c *command, kind string) {
	rec, now := c.rec, e.nowMs()
	switch on := e.uncountedWait(c, kind); {
	case on && rec.UncountedWaitSince == 0:
		rec.UncountedWaitSince = now
	case !on && rec.UncountedWaitSince != 0:
		rec.UncountedWaitMs += now - rec.UncountedWaitSince
		rec.UncountedWaitSince = 0
	}
}

// queueCountedMs is how long queued c has waited that counts against
// maxQueueWait: since it was queued, less its uncounted waits.
func queueCountedMs(c *command, nowMs int64) int64 {
	rec := c.rec
	waited := nowMs - c.cmd().QueuedAt - rec.UncountedWaitMs
	if rec.UncountedWaitSince != 0 {
		waited -= nowMs - rec.UncountedWaitSince
	}
	return waited
}

// commandQueueLimit returns how long cmd may stay queued before cancellation:
// maxQueueWait (15m) by default, or its explicit QueueLimitSeconds when longer.
func commandQueueLimit(cmd *pb.Command) time.Duration {
	if secs := cmd.GetLimits().GetQueueLimitSeconds(); secs > 0 {
		if d := time.Duration(secs) * time.Second; d > maxQueueWait {
			return d
		}
	}
	return maxQueueWait
}

// queueExpiredLocked reports whether a queued command has waited at least its
// queue limit without starting, its uncounted waits aside (queueCountedMs).
// Call with e.mu held.
func (e *Engine) queueExpiredLocked(c *command, nowMs int64) bool {
	cmd := c.cmd()
	return cmd.State == queued && cmd.QueuedAt > 0 && queueCountedMs(c, nowMs) >= commandQueueLimit(cmd).Milliseconds()
}

func queueExpiredReason(cmd *pb.Command, lastWait string) string {
	return api.QueueExpiredReasonFor(commandQueueLimit(cmd), lastWait)
}

// limit holds commands to their time limits. A queued command that waits past
// its queue limit is cancelled. One past its hard limit is
// stopped (even if a hand intervention or diagnostic capture is in flight:
// hard-limit expiry takes precedence and cancels in-flight diagnostics). One
// that ran its soft limit without ending, counted from its start or from when
// an agent last began waiting on it, is paused: frozen, its memory pushed to
// swap, until an agent waits on it again (WaitOn). A measurement is never
// paused.
func (e *Engine) limit(ctx context.Context) {
	e.mu.Lock()
	now := e.nowMs()
	var stop, pause []*command
	for _, c := range e.commands {
		cmd := c.cmd()
		if cmd.State == queued {
			if !c.stopping && !c.admitting && !c.intervening && e.queueExpiredLocked(c, now) {
				e.end(c, cancelled, nil, queueExpiredReason(cmd, cmd.Reason))
			}
			continue
		}
		if !started(cmd.State) || cmd.StartedAt == nil || c.stopping {
			continue
		}
		if hard := cmd.Limits.GetHardLimitSeconds(); hard > 0 && now-cmd.GetStartedAt() >= hard*1000 {
			c.timedOut = true
			stop = append(stop, c)
			continue
		}
		if c.intervening {
			continue
		}
		if soft := cmd.Limits.GetSoftLimitSeconds(); soft > 0 && cmd.State == running && !cmd.Bench && !c.deactivating &&
			now-max(cmd.GetStartedAt(), c.rec.WaitedAt) >= soft*1000 {
			pause = append(pause, c)
		}
	}
	e.mu.Unlock()
	for _, c := range stop {
		hard := time.Duration(c.cmd().Limits.GetHardLimitSeconds()) * time.Second
		// e.Stop sets c.stopping=true under e.mu before cancelling c.cancelDiag,
		// so an in-flight Pause waking from cancelled diagnostics cannot race
		// past pauseUnit's !c.stopping check and report a successful pause.
		if _, err := e.Stop(ctx, c.cmd().Id, fmt.Sprintf("its hard time limit of %s passed", hard)); err != nil {
			slog.Error("stop a command past its hard time limit", "command", c.cmd().Id, "err", err)
		}
	}
	for _, c := range pause {
		e.pause(ctx, c)
	}
}

// thawStrays thaws the units of commands recorded as running that are
// frozen: a worker that stopped between freezing one (to park or pause it)
// and recording that left it so, and nothing else would ever thaw it.
func (e *Engine) thawStrays(ctx context.Context) {
	e.mu.Lock()
	var runs []*command
	for _, c := range e.commands {
		if c.cmd().State == running {
			runs = append(runs, c)
		}
	}
	e.mu.Unlock()
	for _, c := range runs {
		x, r := e.executorFor(c), e.ref(c)
		st, err := x.Status(ctx, r)
		if err != nil {
			slog.Warn("read a running command's unit", "command", c.cmd().Id, "err", err)
			continue
		}
		if !st.Frozen {
			continue
		}
		slog.Warn("thaw a running command's unit, frozen by a worker that stopped as it froze it", "command", c.cmd().Id)
		if err := x.Thaw(ctx, r); err != nil {
			slog.Error("thaw a running command's unit", "command", c.cmd().Id, "err", err)
		}
	}
}

// sessionScopedCmd formats a session-scoped hotbed CLI command (such as
// "logs -f" or "stop"), including "-s <session>" whenever the command belongs
// to a session so the hint works verbatim from any thread or checkout.
func sessionScopedCmd(subcmd, sessionID, cmdID string) string {
	if sessionID != "" {
		return fmt.Sprintf("hotbed %s -s %s %s", subcmd, sessionID, cmdID)
	}
	return fmt.Sprintf("hotbed %s %s", subcmd, cmdID)
}

// pause freezes c, which ran its soft time limit without ending, and then
// pushes its memory to swap: no one may come back for it.
func (e *Engine) pause(ctx context.Context, c *command) {
	_, err := e.pauseUnit(ctx, c, func(was pb.CommandState) bool {
		cmd := c.cmd()
		soft := cmd.Limits.GetSoftLimitSeconds()
		// A stop that began as it froze, an intervention, a measurement hold,
		// or an agent that began waiting on it meanwhile (WaitOn saw it running):
		// it is not paused after all.
		return !c.stopping && !c.intervening && cmd.State == was && was == running &&
			e.nowMs()-max(cmd.GetStartedAt(), c.rec.WaitedAt) >= soft*1000
	}, func() {
		cmd := c.cmd()
		limit := time.Duration(cmd.Limits.GetSoftLimitSeconds()) * time.Second
		cmd.State = paused
		cmd.CpuCores = 0
		c.cpuSamples = nil
		cmd.Reason = fmt.Sprintf("paused: it ran %s, its soft time limit, without ending; waiting on it again (%s) resumes it",
			limit, sessionScopedCmd("logs -f", cmd.SessionId, cmd.Id))
		cmd.Timeline = append(cmd.Timeline, &pb.CommandEvent{At: e.nowMs(), What: "paused", Detail: "after its soft time limit of " + limit.String()})
		c.rec.HeldFor = ""
		e.saveCommand(c, change{
			what: "paused", detail: cmd.Reason,
			feed: feed(feedPause, fmt.Sprintf("pause %s after %s, its soft time limit", feedCommandLabel(cmd), limit), ref("command", cmd.Id)),
		})
	})
	if err != nil {
		slog.Error("pause", "command", c.cmd().Id, "err", err)
	}
}

// pauseUnit pauses c: it freezes its unit, unless that is frozen already
// (held or paused), then, under e.mu, asks still whether it is to be
// paused after all, given the state it was in. If so, record records it
// paused, under e.mu, and its memory is pushed to swap; if not, the unit is
// thawed again ONLY if this call transitioned it from running and the command
// is still in running state (never thawing a command that another transition
// already paused or held). It says whether c was paused.
func (e *Engine) pauseUnit(ctx context.Context, c *command, still func(was pb.CommandState) bool, record func()) (bool, error) {
	c.freezeMu.Lock()
	defer c.freezeMu.Unlock()
	e.mu.Lock()
	was := c.cmd().State
	id := c.cmd().Id
	if c.stopping || (was != running && was != parked && was != paused) {
		e.mu.Unlock()
		return false, nil
	}
	e.mu.Unlock()
	x, r := e.executorFor(c), e.ref(c)
	frozeUnit := false
	if was == running {
		if err := x.Freeze(ctx, r); err != nil {
			if e.reconcileInactiveUnit(ctx, c) {
				return false, nil
			}
			return false, err
		}
		frozeUnit = true
	}
	e.mu.Lock()
	if !still(was) {
		shouldThaw := frozeUnit && c.cmd().State == running
		e.mu.Unlock()
		if shouldThaw {
			if err := x.Thaw(ctx, r); err != nil {
				slog.Warn("thaw a command no longer to pause", "command", id, "err", err)
			}
		}
		return false, nil
	}
	record()
	r.cgroup = c.rec.Cgroup
	memory := c.cmd().MemoryBytes
	e.mu.Unlock()
	// Its memory goes to swap: all of it its executor says it holds.
	if memory <= 0 {
		if m, err := x.Memory(ctx, r); err == nil {
			memory = max(memory, m.Anon)
		}
	}
	if err := x.Reclaim(ctx, r, memory); err != nil {
		slog.Warn("reclaim paused command", "command", id, "err", err)
	} else if m, err := x.Memory(ctx, r); err == nil {
		e.mu.Lock()
		if c.cmd().State == paused {
			c.cmd().SwapBytes = m.Swap
			c.rec.PeakHeldBytes = max(c.rec.PeakHeldBytes, m.Held())
		}
		e.mu.Unlock()
	}
	return true, nil
}

// WaitOn notes that an agent waits on command id (FollowLog with wait): its
// soft time limit counts from now, and if that limit paused it, it resumes.
// One paused by hand stays paused until resumed by hand (Resume).
func (e *Engine) WaitOn(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	e.mu.Lock()
	c, ok := e.commands[id]
	if !ok || !api.Live(c.cmd().State) {
		e.mu.Unlock()
		return nil
	}
	c.rec.WaitedAt = e.nowMs()
	cmd := c.cmd()
	if cmd.State != paused || c.stopping || c.intervening || api.PausedByHand(cmd) {
		e.saveCommand(c, change{what: "waited"})
		e.mu.Unlock()
		return nil
	}
	e.mu.Unlock()

	c.freezeMu.Lock()
	defer c.freezeMu.Unlock()
	e.mu.Lock()
	cmd = c.cmd()
	if !api.Live(cmd.State) || cmd.State != paused || c.stopping || c.intervening || api.PausedByHand(cmd) {
		if api.Live(cmd.State) {
			e.saveCommand(c, change{what: "waited"})
		}
		e.mu.Unlock()
		return nil
	}
	if err := e.thawLockedBy(ctx, c, change{
		what: "resumed", detail: "an agent waits on it",
		feed: feed(feedResume, "resume "+feedCommandLabel(cmd), ref("command", cmd.Id)),
	}, nil, true); err != nil {
		return fmt.Errorf("resume %s: %w", id, err)
	}
	return nil
}

type pendingThaw struct {
	ch            change
	by            *byHand
	clearAttached bool
}

// commitPendingThawLocked applies c.pendingThaw to c and publishes its event.
// Call with e.mu held.
func (e *Engine) commitPendingThawLocked(c *command) {
	pt := c.pendingThaw
	if pt == nil {
		return
	}
	c.pendingThaw = nil
	cmd := c.cmd()
	if !api.Live(cmd.State) {
		return
	}
	wasState := cmd.State
	now := e.nowMs()
	if pt.by != nil {
		pt.by.record(cmd)
		cmd.Attached = false
		c.rec.WaitedAt = now
	} else if pt.clearAttached {
		cmd.Attached = false
	} else if wasState == parked && c.rec.ParkedAt > 0 {
		// Exclude time spent held beside a measurement from the soft time
		// limit budget so it gets its full soft-limit running time once thawed.
		base := max(cmd.GetStartedAt(), c.rec.WaitedAt)
		if parkedMs := now - max(c.rec.ParkedAt, base); parkedMs > 0 {
			c.rec.WaitedAt = base + parkedMs
		}
	}
	cmd.State = running
	cmd.Reason = ""
	c.rec.HeldFor = ""
	if isFocusEligible(c) {
		e.lastFocusSession = e.focusSessionLocked()
	}
	cmd.Timeline = append(cmd.Timeline, &pb.CommandEvent{At: now, What: pt.ch.what, Detail: pt.ch.detail})
	e.saveCommand(c, pt.ch)
}

// thawLocked runs c, frozen (paused or held), again, saying why in ch. It
// calls Units.Thaw before publishing the resumed/thawed event so a failed thaw
// never leaves a bogus resumed event or intervention in the timeline/stream.
// Call it with c.freezeMu and e.mu held; it returns with e.mu released.
func (e *Engine) thawLocked(ctx context.Context, c *command, ch change) error {
	return e.thawLockedBy(ctx, c, ch, nil, false)
}

// thawLockedBy is thawLocked, recording a hand resume (by) only once
// Units.Thaw succeeds (or observe sees the unit exit right after thawing).
// Call with c.freezeMu and e.mu held; it returns with e.mu released.
func (e *Engine) thawLockedBy(ctx context.Context, c *command, ch change, by *byHand, clearAttached bool) error {
	cmd := c.cmd()
	from, reason := cmd.State, cmd.Reason
	c.pendingThaw = &pendingThaw{ch: ch, by: by, clearAttached: clearAttached}
	e.mu.Unlock()

	err := e.executorFor(c).Thaw(ctx, e.ref(c))
	if err == nil {
		e.mu.Lock()
		// If observe() already saw the unit exit immediately after Thaw and
		// committed pendingThaw before ending c, pendingThaw is nil now.
		if c.pendingThaw != nil && !c.stopping && api.Live(cmd.State) {
			e.commitPendingThawLocked(c)
		} else {
			c.pendingThaw = nil
		}
		e.mu.Unlock()
		return nil
	}

	// Thaw failed: clear pendingThaw before reconcileInactiveUnit so an
	// already-dead unit never emits a bogus "resumed"/"thawed" event.
	e.mu.Lock()
	c.pendingThaw = nil
	e.mu.Unlock()

	if e.reconcileInactiveUnit(ctx, c) {
		return nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if cmd.State == from && !c.stopping {
		what := map[pb.CommandState]string{paused: "paused", parked: "parked"}[from]
		if what == "" {
			what = stateName(from)
		}
		cmd.Timeline = append(cmd.Timeline, &pb.CommandEvent{At: e.nowMs(), What: what, Detail: "it could not be thawed: " + err.Error()})
		e.saveCommand(c, change{what: what, detail: reason})
	}
	return err
}

// forget drops commands that ended a while ago, which history keeps, and
// workspaces released a while ago.
func (e *Engine) forget() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.forgetReleased()
	for id, c := range e.commands {
		if api.Live(c.cmd().State) || c.cmd().EndedAt == nil {
			continue
		}
		if time.Duration(e.nowMs()-c.cmd().GetEndedAt())*time.Millisecond > keepEnded {
			delete(e.commands, id)
			e.deleteCommand(c)
			if e.cfg.Profiler != nil {
				e.cfg.Profiler.Forget(id)
			}
			// Once the controller has its profile, it serves it; the file
			// was for until then.
			if c.profileSeq > 0 && c.profileSeq <= e.applied.Load() {
				if path, err := e.profilePath(id); err == nil {
					if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
						slog.Error("remove a delivered command profile", "command", id, "err", err)
					}
				}
			}
		}
	}
}

// end records how c ended and tells the controller. Call with e.mu held.
func (e *Engine) end(c *command, state pb.CommandState, code *int32, why string) {
	e.endBy(c, state, code, why, nil)
}

// endBy is end, of a command someone stopped by hand (by) when it is one.
// Call with e.mu held.
func (e *Engine) endBy(c *command, state pb.CommandState, code *int32, why string, by *byHand) {
	cmd := c.cmd()
	c.stopProgressTimerLocked()
	c.progressDirty = false
	if !api.Live(cmd.State) {
		c.pendingThaw = nil
		return
	}
	if c.pendingThaw != nil {
		if state != cancelled {
			e.commitPendingThawLocked(c)
		} else {
			c.pendingThaw = nil
		}
	}
	c.closeKept()
	defer e.forgetLaunchLocked(cmd.Id)
	if cmd.StartedAt != nil && isFocusEligible(c) {
		e.lastFocusSession = cmd.SessionId
	}
	ch := e.markEnded(c, state, code, why, by)
	now := cmd.GetEndedAt()
	// Its processes are gone: the unit has exited or been stopped.
	if !e.runsInGuest(c) {
		e.dropTmp(c)
	}

	seconds := float64(now-cmp.Or(cmd.GetStartedAt(), cmd.QueuedAt)) / 1000
	units, failure := c.out.result(state, code, cmd.Kind)
	if state == failed && c.failure != "" {
		failure = c.failure
	}
	if cmd.Rebuilt != nil {
		cmd.Rebuilt.Units = int32(units)
	}
	if cold, _, ok := e.coldBuild(c.rec.Project); ok && isBuild(cmd.Kind) {
		// From nothing, this command would have had to build everything
		// first: the base's cold freshen, then itself.
		total := cold + seconds
		cmd.ColdSeconds = &total
	}
	if cmd.Kind == "freshen" {
		e.saveCommand(c, ch)
		if mf := c.managedFreshen; mf != nil {
			// Managed VM / cladefs-FUSE base builds finalize their R2 cell and
			// Base record inside EnsureProjectBase once tmp cleanup finishes.
			gone, done := c.tmpGone, mf.done
			if gone == nil {
				close(done)
			} else {
				go func() {
					<-gone
					close(done)
				}()
			}
			return
		}
		// Its tmp would be baked into the base: snapshot once it is gone.
		gone, ok := c.tmpGone, state == succeeded
		e.startBgLocked(func(ctx context.Context) {
			select {
			case <-gone:
			case <-ctx.Done():
				return
			}
			e.freshened(ctx, c, ok, seconds, units)
		})
		return
	}
	if est := cmd.Estimate; est != nil {
		cmd.Timeline = append(cmd.Timeline, &pb.CommandEvent{At: now, What: "estimate", Detail: estimateNote(est, c.rec.PeakMemoryBytes, seconds)})
	}
	ch.finished = e.finishedCommand(c, seconds, failure)
	ch.feed = finishedLine(c, seconds)
	var prof *pb.CommandProfile
	isVM := cmd.WorkspaceId != "" && e.runsInGuest(c)
	var snap *pb.CommandProfile
	if isVM {
		snap = c.vmProfile
		c.vmProfile = nil
	} else if e.cfg.Profiler != nil {
		snap = e.cfg.Profiler.Snapshot(cmd.Id)
	}
	if profiler.Sampled(snap) {
		if path, err := e.profilePath(cmd.Id); err != nil {
			slog.Warn("save command profile", "command", cmd.Id, "err", err)
		} else if err := profiler.SaveProfile(path, snap); err != nil {
			slog.Warn("save command profile", "command", cmd.Id, "err", err)
		}
		prof = snap
	}
	if c.cacheSession != nil {
		stats := c.cacheSession.Snapshot()
		slog.Info("CI worker cache", "command", cmd.Id, "namespace", stats.Namespace,
			"acHits", stats.ACHits, "acMisses", stats.ACMisses, "acPuts", stats.ACPuts,
			"casHits", stats.CASHits, "casMisses", stats.CASMisses, "casPuts", stats.CASPuts,
			"workerCapacityEvictions", stats.WorkerCapacityEvictions, "workerSpaceEvictions", stats.WorkerSpaceEvictions)
		c.cacheSession = nil
	}
	ch.profile = prof
	e.saveCommand(c, ch)
	if prof != nil && !e.isDirty() {
		// The event just written carries the profile to the controller.
		if _, newest, err := e.db.eventRange(); err != nil {
			slog.Error("read the event that carries a profile", "command", cmd.Id, "err", err)
		} else {
			c.profileSeq = newest
		}
	}
	if w, ok := e.workspaces[cmd.WorkspaceId]; ok {
		if w.rec.SetupCommand == cmd.Id {
			e.setupEndedLocked(w, c, state)
		}
		w.ws().LastActiveAt = now
		if cmd.Kind != "server" {
			e.recordUserActivityLocked(e.now())
		}
		if w.ws().State == activeWS && !e.workspaceBusy(w.ws().Id) {
			w.ws().State = idle
		}
		wsWhat := "active"
		switch w.ws().State {
		case idle:
			wsWhat = "idle"
		case failedWS:
			wsWhat = "failed"
		case released:
			wsWhat = "released"
		case preparing:
			wsWhat = "preparing"
		}
		e.saveWorkspace(w, change{what: wsWhat, detail: cmd.Id + " ended"})
		if cmd.Kind != "server" {
			if state == succeeded && !c.rec.NoCapture && !cmd.Bench && !w.rec.NoCapture {
				if w.rec.CaptureBase {
					e.scheduleExplicitCaptureLocked(w)
				} else if !w.ws().Throwaway {
					e.maybePromoteCaptureLocked(w)
				}
			} else if w.captureEphemeral && !w.capturing {
				// Latest non-server command failed, was a benchmark, or passed
				// --no-capture: cancel any deferred ephemeral auto-promote so
				// idling out later never captures an unverified state.
				w.capturePending = false
				w.captureEphemeral = false
			}
		}
	}
	e.stepSoon()
}

// markEnded marks c ended in state, with code, for why (or by someone's hand,
// by, when it is one), and returns the change that says so. Call with e.mu
// held.
func (e *Engine) markEnded(c *command, state pb.CommandState, code *int32, why string, by *byHand) change {
	cmd := c.cmd()
	by.record(cmd)
	now := e.nowMs()
	cmd.State = state
	cmd.EndedAt = &now
	cmd.ExitCode = code
	cmd.CpuCores = 0
	c.cpuSamples = nil
	// An ended command's memory is its peak, as history keeps it.
	if c.rec.PeakMemoryBytes > 0 {
		cmd.MemoryBytes = c.rec.PeakMemoryBytes
	}
	cmd.Reason = why
	what, detail := "exited", "exit "+codeText(code)
	if state == cancelled {
		what, detail = "cancelled", why
		if by != nil {
			detail = conciseInterventionNote(cmd, by.iv)
		}
	} else if why != "" {
		detail = why
	}
	cmd.Timeline = append(cmd.Timeline, &pb.CommandEvent{At: now, What: what, Detail: detail})
	return change{what: what, detail: detail, out: outbox{diagnostics: by.diagnostics()}}
}

// finishedCommand is c, ended (markEnded) after seconds with failure, as
// history keeps it. Call with e.mu held.
func (e *Engine) finishedCommand(c *command, seconds float64, failure string) *pb.FinishedCommand {
	cmd := c.cmd()
	f := &pb.FinishedCommand{
		Id: cmd.Id, RepoId: c.rec.RepoId, NodeId: cmd.NodeId, WorkspaceId: cmd.WorkspaceId, Agent: c.rec.Agent,
		Argv: cmd.Argv, Kind: cmd.Kind, State: cmd.State, ExitCode: cmd.ExitCode, Failure: failure,
		EndedAt: cmd.GetEndedAt(), Seconds: seconds,
		QueuedSeconds: float64(cmp.Or(cmd.GetStartedAt(), cmd.QueuedAt)-cmd.QueuedAt) / 1000,
		ColdSeconds:   cmd.ColdSeconds, PeakMemoryBytes: c.rec.PeakMemoryBytes, Parks: c.rec.Parks,
		SessionId: cmd.SessionId, Reason: cmd.Reason, Bench: cmd.Bench, Runtime: e.commandRuntime(c),
		Samples: cmd.Samples, Estimate: clone(cmd.Estimate), Placement: clone(cmd.Placement),
		Description: cmd.Description, Progress: clone(cmd.Progress), Filter: clone(cmd.Filter),
		Ssh: cmd.Ssh, Input: cmd.Input, Kept: clone(cmd.Kept),
	}
	if len(cmd.Interventions) > 0 {
		f.Interventions = make([]*pb.CommandIntervention, len(cmd.Interventions))
		for i, iv := range cmd.Interventions {
			f.Interventions[i] = clone(iv)
		}
	}
	if cmd.Rebuilt != nil {
		units, of := cmd.Rebuilt.Units, cmd.Rebuilt.Of
		f.Rebuilt, f.Of = &units, &of
	}
	return f
}

// finishedLine is what the node's feed says of c, ended (markEnded) after
// seconds. Call with e.mu held.
func finishedLine(c *command, seconds float64) *pb.WorkerEvent {
	cmd := c.cmd()
	r, label := ref("command", cmd.Id), feedCommandLabel(cmd)
	switch cmd.State {
	case succeeded:
		text := fmt.Sprintf("ok %s · %s · %s", label, ranIn(c.rec), dur(seconds))
		if cmd.ColdSeconds != nil {
			text += fmt.Sprintf(" (cold %s, %.0f×)", dur(*cmd.ColdSeconds), *cmd.ColdSeconds/max(seconds, 0.1))
		}
		return feed(feedFinish, text, r)
	case failed:
		return feed(feedFail, fmt.Sprintf("fail %s · %s · %s", label, ranIn(c.rec), orDefault(cmd.Reason, "exit "+codeText(cmd.ExitCode))), r)
	default:
		return feed(feedFinish, fmt.Sprintf("cancelled %s · %s", label, cmd.Reason), r)
	}
}

func (e *Engine) workspaceBusy(id string) bool {
	for _, c := range e.commands {
		if c.cmd().WorkspaceId == id && api.Live(c.cmd().State) {
			return true
		}
	}
	return e.shellOpenLocked(id)
}

// unusedThrowawayGrace is how long a ready throwaway workspace waits, from
// its last sync, for the command it was made for: past it, the client that
// made it is taken to have given up on it.
const unusedThrowawayGrace = 10 * time.Minute

// throwawayReleaseRetry is how long after starting to release a throwaway
// workspace its release is started again, should the first fail.
const throwawayReleaseRetry = time.Minute

// releaseSpentThrowaways releases, in the background, each throwaway
// workspace that is done with (throwawaySpentLocked), and again a minute
// after a release that failed; one a worker restart cut short is done
// with all the same.
func (e *Engine) releaseSpentThrowaways() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	for id, w := range e.workspaces {
		if !w.ws().Throwaway || w.ws().State == released || now.Before(w.releaseRetryAt) {
			continue
		}
		if why := e.throwawaySpentLocked(w); why != "" {
			slog.Info("release throwaway workspace", "workspace", id, "why", why)
			w.releaseRetryAt = now.Add(throwawayReleaseRetry)
			e.releaseWorkspaceAsyncLocked(id)
		}
	}
}

// throwawaySpentLocked says why throwaway workspace w is done with, or ""
// while it is not: its command has ended (or been forgotten, long ended),
// or, with none run in it, it has sat ready, or failed, unused past
// unusedThrowawayGrace. Call with e.mu held.
func (e *Engine) throwawaySpentLocked(w *workspace) string {
	if w.capturePending || w.capturing {
		return ""
	}
	if ran := w.rec.ThrowawayCommand; ran != "" {
		if c, ok := e.commands[ran]; ok && api.Live(c.cmd().State) {
			return ""
		}
		return "command " + ran + " ended"
	}
	ws := w.ws()
	if (ws.State != idle && ws.State != failedWS) || w.isSyncingLocked() || e.workspaceBusy(ws.Id) {
		return ""
	}
	if e.now().Sub(time.UnixMilli(ws.LastActiveAt)) < unusedThrowawayGrace {
		return ""
	}
	return fmt.Sprintf("no command ran in it for %s", unusedThrowawayGrace)
}

// ranIn names where a command ran: its repo, or its project when it ran in
// /work itself.
func ranIn(r *pb.CommandRecord) string { return cmp.Or(r.RepoId, r.Project) }

// coldBuild is the project's most recent from-nothing freshen on this node:
// how long it took and how many units it compiled. Call with e.mu held.
func (e *Engine) coldBuild(project string) (seconds float64, units int, ok bool) {
	var best *pb.Base
	for _, b := range e.bases {
		if b.Project == project && b.Cold && (b.State == pb.BaseState_BASE_STATE_WARM || b.State == pb.BaseState_BASE_STATE_STALE) {
			if best == nil || b.Generation > best.Generation {
				best = b
			}
		}
	}
	if best == nil {
		return 0, 0, false
	}
	return best.BuildSeconds, int(best.Units), true
}

func (e *Engine) logPath(id string) (string, error) {
	if err := validateID(id); err != nil {
		return "", err
	}
	return filepath.Join(e.logsDir(), id+".log"), nil
}

func codeText(code *int32) string {
	if code == nil {
		return "signal"
	}
	return strconv.Itoa(int(*code))
}

func gib(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }

// limit reads a cgroup memory limit, where 0 sets none.
func limit(b int64) string {
	if b == 0 {
		return "none"
	}
	return gib(b)
}

func dur(s float64) string {
	if s < 60 {
		return fmt.Sprintf("%.1f s", s)
	}
	return time.Duration(s * float64(time.Second)).Round(time.Second).String()
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func isUserStartError(err error) bool {
	if errors.Is(err, exec.ErrNotFound) ||
		errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.E2BIG) ||
		errors.Is(err, syscall.ENAMETOOLONG) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.ENOEXEC) ||
		errors.Is(err, syscall.EISDIR) ||
		errors.Is(err, syscall.ENOTDIR) {
		return true
	}
	if strings.Contains(err.Error(), "argument list too long") {
		return true
	}
	switch connect.CodeOf(err) {
	case connect.CodeFailedPrecondition, connect.CodeInvalidArgument, connect.CodeNotFound:
		return true
	}
	return false
}
