package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/inspect"
	"github.com/semistrict/hotbed/internal/profiler"
)

func (e *Engine) profilePath(id string) (string, error) {
	if err := validateID(id); err != nil {
		return "", err
	}
	return filepath.Join(e.cfg.Dir, "profiles", id+".pb.gz"), nil
}

// pruneProfiles removes the profile files of commands the engine forgot
// that are older than keepProfiles: those the controller may never have
// got, which forget leaves (a worker restarting, the controller out of
// reach when it forgot them).
func (e *Engine) pruneProfiles() {
	e.mu.Lock()
	known := make(map[string]bool, len(e.commands))
	for id := range e.commands {
		known[id] = true
	}
	e.mu.Unlock()
	if err := removeStaleProfiles(filepath.Join(e.cfg.Dir, "profiles"), e.now().Add(-keepProfiles), known); err != nil {
		slog.Error("prune command profiles", "err", err)
	}
}

// removeStaleProfiles removes the profile files in dir last written before
// before, except those of known commands.
func removeStaleProfiles(dir string, before time.Time, known map[string]bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, ent := range entries {
		id, ok := strings.CutSuffix(ent.Name(), ".pb.gz")
		if !ok || known[id] {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if info.ModTime().Before(before) {
			if err := os.Remove(filepath.Join(dir, ent.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

type liveCommandRoute struct {
	wsID     string
	isVM     bool
	unitName string
	cgroup   string
}

// resolveLiveCommand validates that id refers to a live (started, non-ended)
// command and reports whether it runs inside a guest VM workspace.
func (e *Engine) resolveLiveCommand(id string) (liveCommandRoute, error) {
	if err := validateID(id); err != nil {
		return liveCommandRoute{}, err
	}
	e.mu.Lock()
	c, ok := e.commandLocked(id)
	if !ok {
		e.mu.Unlock()
		return liveCommandRoute{}, notFound("command", id)
	}
	cmd := c.cmd()
	if cmd.Ssh && api.Live(cmd.State) {
		e.mu.Unlock()
		return liveCommandRoute{}, shellOnly(id, "inspected, sampled or traced")
	}
	state := cmd.State
	wsID := c.runtimeTarget()
	unitName := c.unitName()
	cgroup := c.rec.Cgroup
	isVM := e.runsInGuest(c)
	e.mu.Unlock()

	if state == queued {
		return liveCommandRoute{}, api.Errorf(api.CodeConflict, "command %s is still queued and has not started yet", id)
	}
	if !api.Live(state) {
		return liveCommandRoute{}, api.Errorf(api.CodeConflict, "command %s has already ended (%s); live inspection only applies while running", id, state).
			WithSuggestion("use `hotbed profile " + id + "` to query its always-on OpenTelemetry eBPF profile")
	}
	return liveCommandRoute{
		wsID:     wsID,
		isVM:     isVM,
		unitName: unitName,
		cgroup:   cgroup,
	}, nil
}

// hostInspectTarget builds an inspect.Target for a live host/chroot command.
func (e *Engine) hostInspectTarget(ctx context.Context, id string, route liveCommandRoute) inspect.Target {
	cgroup := route.cgroup
	var mainPID int
	if st, err := e.host.Status(ctx, cmdRef{unit: route.unitName}); err == nil && st.Loaded {
		mainPID = st.PID
		if st.Cgroup != "" {
			cgroup = st.Cgroup
		}
	}
	t := inspect.Target{
		CommandID: id,
		UnitName:  route.unitName,
		Cgroup:    cgroup,
		MainPID:   mainPID,
		Hostname:  e.cfg.Host,
		Arch:      runtime.GOARCH,
	}
	if e.cfg.Profiler != nil {
		t.ProfileWindow = func(fromMs, toMs int64) *pb.CommandProfile {
			return e.cfg.Profiler.Query(id, &pb.GetProfileRequest{
				Target: &pb.GetProfileRequest_CommandId{CommandId: id},
				FromMs: fromMs,
				ToMs:   toMs,
				Limit:  100,
			}, true)
		}
	}
	return t
}

func (e *Engine) wrapVMSampleEmit(wsID string, emit inspect.SampleEmit) inspect.SampleEmit {
	if e.cfg.Host == "" {
		return emit
	}
	label := fmt.Sprintf("%s (vm:%s)", e.cfg.Host, wsID)
	return func(ch *pb.SampleCommandChunk) error {
		if ch != nil && ch.Sample != nil {
			ch.Sample.Hostname = label
		}
		return emit(ch)
	}
}

// Inspect takes an opt-in snapshot of a live command's processes, open files,
// cgroup metrics, kernel stacks, memory maps, and limits.
func (e *Engine) Inspect(ctx context.Context, req *pb.InspectCommandRequest) (*pb.InspectCommandResponse, error) {
	route, err := e.resolveLiveCommand(req.Id)
	if err != nil {
		if e.cfg.Inspector == nil && e.cfg.Runtime == nil {
			return nil, api.Errorf(api.CodePlatformNotSupported, "process inspection is not configured on this worker")
		}
		return nil, err
	}
	if route.isVM {
		return e.cfg.Runtime.InspectCommand(ctx, route.wsID, req)
	}
	if e.cfg.Inspector == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "process inspection is not configured on this worker")
	}
	return e.cfg.Inspector.Inspect(ctx, e.hostInspectTarget(ctx, req.Id, route), req)
}

// Trace runs an opt-in active Linux trace (strace, perf, stacks, bpftrace) on
// a live command and streams progress/results via emit.
func (e *Engine) Trace(ctx context.Context, req *pb.TraceCommandRequest, emit inspect.Emit) error {
	route, err := e.resolveLiveCommand(req.Id)
	if err != nil {
		if e.cfg.Inspector == nil && e.cfg.Runtime == nil {
			return api.Errorf(api.CodePlatformNotSupported, "process tracing is not configured on this worker")
		}
		return err
	}
	if route.isVM {
		return e.cfg.Runtime.TraceCommand(ctx, route.wsID, req, emit)
	}
	if e.cfg.Inspector == nil {
		return api.Errorf(api.CodePlatformNotSupported, "process tracing is not configured on this worker")
	}
	return e.cfg.Inspector.Trace(ctx, e.hostInspectTarget(ctx, req.Id, route), req, emit)
}

// SampleCommand takes a comprehensive Activity Monitor-style Linux activity sample of
// a live command and streams progress plus the final report via emit. The
// final sample is kept with the command (keepSample) before it is emitted;
// host is where the call came from.
func (e *Engine) SampleCommand(ctx context.Context, req *pb.SampleCommandRequest, host string, emit inspect.SampleEmit) error {
	route, err := e.resolveLiveCommand(req.Id)
	if err != nil {
		if e.cfg.Inspector == nil && e.cfg.Runtime == nil {
			return api.Errorf(api.CodePlatformNotSupported, "process sampling is not configured on this worker")
		}
		return err
	}
	by := &pb.Stamp{At: e.nowMs(), Session: req.SessionId, Host: host}
	keep := func(ch *pb.SampleCommandChunk) error {
		if ch != nil && ch.Done && ch.Sample != nil {
			e.keepSample(req, by, ch)
		}
		return emit(ch)
	}
	if route.isVM {
		return e.cfg.Runtime.SampleCommand(ctx, route.wsID, req, e.wrapVMSampleEmit(route.wsID, keep))
	}
	if e.cfg.Inspector == nil {
		return api.Errorf(api.CodePlatformNotSupported, "process sampling is not configured on this worker")
	}
	return e.cfg.Inspector.Sample(ctx, e.hostInspectTarget(ctx, req.Id, route), req, keep)
}

// maxSampleBytes bounds a kept activity sample, as maxDiagnosticsBytes does
// diagnostics: the controller stores each in one row.
const maxSampleBytes = 1 << 20

// keepSample numbers the final sample ch carries after its command's
// others, trims it to maxSampleBytes, and saves it with the command for
// the controller (SaveCommandSample), all before ch goes to whoever asked:
// ch then carries the sample as kept and how it was kept, or why it was not.
func (e *Engine) keepSample(req *pb.SampleCommandRequest, by *pb.Stamp, ch *pb.SampleCommandChunk) {
	cs := &pb.CommandSample{
		CommandId:       req.Id,
		By:              by,
		DurationSeconds: int32(inspect.ClampSampleDuration(req.DurationSeconds)),
		Pid:             req.Pid,
		Sample:          ch.Sample,
	}
	if proto.Size(cs) > maxSampleBytes {
		cs = proto.Clone(cs).(*pb.CommandSample)
		// Headroom for the seq this numbers it with below.
		const headroom = 16
		fits := func() bool { return proto.Size(cs) <= maxSampleBytes-headroom }
		if trimmed := trimToFit(fits, cs.Sample, nil); len(trimmed) > 0 {
			cs.Truncated = "dropped " + strings.Join(trimmed, ", ") + " to fit 1 MiB"
		}
		if !fits() {
			ch.NotKept = fmt.Sprintf("it is %d bytes even trimmed, past the %d it may be", proto.Size(cs), maxSampleBytes)
			return
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.commands[req.Id]
	if !ok || !api.Live(c.cmd().State) {
		ch.NotKept = "its command ended as it was sampled"
		return
	}
	cmd := c.cmd()
	cmd.Samples++
	cs.Seq = cmd.Samples
	dirtyBefore := e.dirtyGen
	e.saveCommand(c, change{what: "sampled", out: outbox{sample: cs}})
	if e.dirtyGen != dirtyBefore {
		// Not in worker.db, it never reaches the controller: say so, and
		// give its number to the next.
		cmd.Samples--
		ch.NotKept = "the worker could not save it"
		return
	}
	ch.Sample = cs.Sample
	ch.Kept = proto.CloneOf(cs)
	ch.Kept.Sample = nil
}

// CommandProfile queries the always-on OpenTelemetry eBPF continuous profile
// for a live or finished command on this worker.
func (e *Engine) CommandProfile(id string, req *pb.GetProfileRequest) (*pb.CommandProfile, error) {
	path, err := e.profilePath(id)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	c, ok := e.commands[id]
	isLive := ok && api.Live(c.cmd().State)
	wsID, isVM := "", false
	if ok {
		wsID, isVM = c.runtimeTarget(), e.runsInGuest(c)
	}
	e.mu.Unlock()

	unsampled := func(why string) *pb.CommandProfile {
		return &pb.CommandProfile{CommandId: id, Kind: req.GetKind(), Profiler: profiler.EngineName, Live: isLive, StatusNote: why}
	}
	if !isLive {
		// Command ended (or forgotten): check saved profile on disk first.
		if saved, err := profiler.LoadProfile(path); err == nil {
			saved.Live = false
			return profiler.QueryProfile(saved, req), nil
		} else if !profiler.IsNotExist(err) {
			return nil, err
		}
	}
	// Recently ended, it may still have samples in memory.
	switch {
	case !ok:
		return nil, notFound("command", id)
	case isVM:
		timeout := 3 * time.Second
		if isLive {
			timeout = 5 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		prof, err := e.guestProfile(ctx, wsID, req)
		if err != nil {
			return unsampled(err.Error()), nil
		}
		prof.Live = isLive
		return prof, nil
	case e.cfg.Profiler == nil:
		return unsampled("continuous profiler not configured on this worker"), nil
	default:
		return e.cfg.Profiler.Query(id, req, isLive), nil
	}
}

// errNoWaitsInVM is guestProfile's answer for a VM that booted before its
// profiler could sample waits.
var errNoWaitsInVM = errors.New("its VM started before hotbed could sample waits: only a VM started since can say what waits in it")

// guestProfile asks the profiler inside workspace wsID's VM what req asks.
// Commands there may have made the reply up, so it is checked first.
func (e *Engine) guestProfile(ctx context.Context, wsID string, req *pb.GetProfileRequest) (*pb.CommandProfile, error) {
	if e.cfg.Runtime == nil {
		return nil, api.Errorf(api.CodeConflict, "this worker runs no VMs")
	}
	p, err := e.cfg.Runtime.CommandProfile(ctx, wsID, req)
	if err != nil {
		return nil, err
	}
	if err := profiler.AdmitVM(p); err != nil {
		return nil, fmt.Errorf("guest profile rejected: %w", err)
	}
	if !profiler.IsKind(p, req) {
		return nil, errNoWaitsInVM
	}
	return p, nil
}

// guestProfiles is, of what req asks the profiler inside workspace wsID's VM,
// both kinds of profile, to be kept: the CPU's with its waits. Should only the
// waits fail to come, it goes without.
func (e *Engine) guestProfiles(ctx context.Context, wsID string, req *pb.GetProfileRequest) (*pb.CommandProfile, error) {
	waitReq := proto.CloneOf(req)
	waitReq.Kind = pb.ProfileKind_PROFILE_KIND_WAIT
	var waits *pb.CommandProfile
	var waitErr error
	var wg sync.WaitGroup
	wg.Go(func() { waits, waitErr = e.guestProfile(ctx, wsID, waitReq) })
	cpu, err := e.guestProfile(ctx, wsID, req)
	wg.Wait()
	if err != nil {
		return nil, err
	}
	if waitErr != nil && !errors.Is(waitErr, errNoWaitsInVM) {
		slog.Warn("a VM's profile is kept without its waits", "workspace", wsID, "err", waitErr)
	}
	return profiler.WithWaits(cpu, waits), nil
}

// snapshotVMProfile synchronously fetches and forgets a finished VM command's
// in-guest eBPF profile outside e.mu before endBy marks the command ended, so
// fast session teardown cannot race the vsock snapshot.
func (e *Engine) snapshotVMProfile(c *command) {
	e.mu.Lock()
	if c.vmProfileDone {
		e.mu.Unlock()
		return
	}
	c.vmProfileDone = true
	cmd := c.cmd()
	wsID, cmdID, isFreshen, inGuest := c.runtimeTarget(), cmd.Id, c.isFreshen(), e.runsInGuest(c)
	e.mu.Unlock()

	if isFreshen || !inGuest {
		return
	}
	pctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	snap, err := e.guestProfiles(pctx, wsID, &pb.GetProfileRequest{
		Target: &pb.GetProfileRequest_CommandId{CommandId: cmdID},
		Limit:  500,
	})
	cancel()
	if err != nil {
		slog.Warn("a finished command's profile is lost", "command", cmdID, "workspace", wsID, "err", err)
		return
	}
	if !profiler.Sampled(snap) {
		return
	}
	snap.Live = false
	e.mu.Lock()
	c.vmProfile = snap
	e.mu.Unlock()

	fctx, fcancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = e.cfg.Runtime.ForgetCommandProfile(fctx, wsID, cmdID)
	fcancel()
}

// NodeProfile is what ran on this node, its own processes and those inside its
// VMs alike, as its always-on profiler and theirs sampled it.
func (e *Engine) NodeProfile(ctx context.Context, node string, req *pb.GetProfileRequest) (*pb.CommandProfile, error) {
	host := cmp.Or(e.cfg.Host, node)
	hostProf := &pb.CommandProfile{
		Node:       host,
		Kind:       req.GetKind(),
		Profiler:   profiler.EngineName,
		Live:       true,
		StatusNote: "continuous profiler not configured on this worker",
	}
	if e.cfg.Profiler != nil {
		hostProf = e.cfg.Profiler.QueryNode(host, req)
	}
	// A VM that used no CPU here has nothing to add. Where the host cannot say,
	// every VM may have.
	var ids []string
	if profiler.VMTimeMeasured(hostProf) {
		for _, vm := range hostProf.Vms {
			ids = append(ids, vm.Id)
		}
	} else {
		ids = append(e.vmWorkspaceIDs(), e.vmProfiles.IDs(req)...)
		slices.Sort(ids)
		ids = slices.Compact(ids)
	}
	vmReq := proto.CloneOf(req)
	vmReq.Limit = profiler.VMStacks
	// A worker that just started has sampled its node for less time than its
	// VMs have themselves.
	vmReq.FromMs = max(req.GetFromMs(), hostProf.StartedAt)
	vms := make([]profiler.VMProfile, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() { vms[i] = e.vmProfile(ctx, id, vmReq) })
	}
	wg.Wait()
	merged := profiler.MergeNode(hostProf, vms, req)
	old := 0
	for _, vm := range vms {
		if vm.Note == errNoWaitsInVM.Error() {
			old++
		}
	}
	if old > 0 {
		merged.StatusNote = fmt.Sprintf("without %d of %d VMs, which started before hotbed could sample waits", old, len(vms))
	}
	return merged, nil
}

// vmWorkspaceIDs lists the workspaces that may have a VM up.
func (e *Engine) vmWorkspaceIDs() []string {
	if e.cfg.Runtime == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var ids []string
	for id, w := range e.workspaces {
		if st := w.ws().State; st != released && st != failedWS && st != preparing && e.usesRuntime(id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// vmProfileTimeout is how long NodeProfile waits for a VM's profiler, before it
// takes what keepVMProfiles last read of it.
const vmProfileTimeout = 2 * time.Second

// vmProfile is what VM id's own profiler saw of what req asks for: the VM that
// is up now, and those it had before.
func (e *Engine) vmProfile(ctx context.Context, id string, req *pb.GetProfileRequest) profiler.VMProfile {
	ctx, cancel := context.WithTimeout(ctx, vmProfileTimeout)
	defer cancel()
	out := profiler.VMProfile{ID: id}
	live, err := e.guestProfile(ctx, id, ofVM(id, req))
	if err != nil {
		out.Note = err.Error()
	} else {
		out.Note = live.StatusNote
	}
	if out.Profiles, err = e.vmProfiles.Profiles(id, live, req); err != nil {
		slog.Error("read a VM's kept profile", "vm", id, "err", err)
	}
	return out
}

// ofVM is req asked of all that runs in VM id.
func ofVM(id string, req *pb.GetProfileRequest) *pb.GetProfileRequest {
	req = proto.CloneOf(req)
	req.Target = &pb.GetProfileRequest_Node{Node: id}
	return req
}

// keepVMProfile keeps what ran in VM id until now for its node's profile.
func (e *Engine) keepVMProfile(ctx context.Context, id string) error {
	p, err := e.guestProfiles(ctx, id, ofVM(id, &pb.GetProfileRequest{Limit: profiler.VMStacks}))
	if err != nil {
		return err
	}
	return e.vmProfiles.Keep(id, p, e.now())
}

// keepStoppingVMProfile keeps what ran in VM id, about to stop.
func (e *Engine) keepStoppingVMProfile(ctx context.Context, id string) {
	if err := e.keepVMProfile(ctx, id); err != nil {
		slog.Warn("a VM stops without its last minutes' profile", "vm", id, "err", err)
	}
}

// keepVMProfiles keeps what ran in each VM that is up, so that one too busy to
// answer when asked, or killed, still says what it did. The node's own samples
// say how long it ran, so what is kept may lag behind. A VM booted for a
// measurement is left alone: reading its profile takes its CPU.
func (e *Engine) keepVMProfiles(ctx context.Context) {
	if !e.keepingVMs.TryLock() {
		return
	}
	defer e.keepingVMs.Unlock()
	for _, id := range e.vmWorkspaceIDs() {
		if e.cfg.VM != nil && e.cfg.VM.MeasuredVM(id) {
			continue
		}
		vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := e.keepVMProfile(vctx, id)
		cancel()
		if err != nil {
			// Most often it has no VM up now.
			slog.Debug("could not read a VM's profile", "vm", id, "err", err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}
