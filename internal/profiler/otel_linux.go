//go:build linux && (amd64 || arm64)

package profiler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/collector/receiver/xreceiver"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	ebpfcollector "go.opentelemetry.io/ebpf-profiler/collector"
	ebpfconfig "go.opentelemetry.io/ebpf-profiler/collector/config"
	"go.opentelemetry.io/ebpf-profiler/interpreter/interpreterconfig"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/process"
	pm "go.opentelemetry.io/ebpf-profiler/processmanager"
	"go.opentelemetry.io/ebpf-profiler/reporter"
	"go.opentelemetry.io/ebpf-profiler/reporter/samples"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

var (
	hotbedCmdMetaKey = libpf.Intern("hotbed.command")
	hotbedVMMetaKey  = libpf.Intern("hotbed.vm")
)

// processOwner is what a process runs for: a command, or as a VM.
type processOwner struct{ cmdID, vmID string }

func ownerFromCgroup(cgroupContent string) processOwner {
	if vmID := ExtractVMFromCgroup(cgroupContent); vmID != "" {
		return processOwner{vmID: vmID}
	}
	return processOwner{cmdID: ExtractCommandIDFromCgroup(cgroupContent)}
}

// OTelProfiler embeds the official OpenTelemetry eBPF Profiler directly inside
// a hotbed Linux worker, always on at 20 Hz with <1% CPU overhead.
type OTelProfiler struct {
	*Stores
	symbolizer *Symbolizer
	sampleHz   int
	// noWaits says why waits are not sampled, empty when they are to be.
	noWaits string
	notes   *noteTaker

	// lifeMu serializes Start and Stop. Loading the eBPF programs can take
	// many seconds (under nested virtualization especially), so it is held
	// across the load while mu, which Status takes, is not: profile queries
	// answer "not active yet" during the load instead of waiting on it.
	lifeMu sync.Mutex

	mu       sync.Mutex
	recv     xreceiver.Profiles
	active   bool
	startErr string
	waitErr  string // why waits are not sampled though CPUs are

	// Bounded cache for the fallback PID -> owner lookup, for a process that
	// was in no cgroup of ours yet when it was enriched.
	pidMu    sync.RWMutex
	pidCache map[libpf.PID]pidCacheEntry

	// Test hooks for Start() retry behavior; nil uses real OpenTelemetry eBPF receiver.
	startReceiverFn func(context.Context) (xreceiver.Profiles, error)
	retryBackoffs   []time.Duration
}

var defaultOTelStartBackoffs = []time.Duration{250 * time.Millisecond, 750 * time.Millisecond}

// isTransientOTelStartErr identifies known transient startup races in
// opentelemetry-ebpf-profiler (for example its one-shot system_analysis helper
// returning ERANGE / -34 during worker restart when concurrent processes exit)
// so Start retries briefly instead of leaving profiling disabled for the
// lifetime of the worker.
func isTransientOTelStartErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "system analysis helper failed") ||
		strings.Contains(msg, "helper err=-34")
}

type pidCacheEntry struct {
	owner processOwner
	at    time.Time
}

// NewOTel creates an always-on OpenTelemetry eBPF profiler backed by
// in-memory Stores and local ELF/Go symbolizer. It samples waits too, unless
// noWaits says why not.
func NewOTel(sampleHz int, noWaits string) *OTelProfiler {
	if sampleHz <= 0 {
		sampleHz = DefaultSampleHz
	}
	p := &OTelProfiler{
		symbolizer: NewSymbolizer(512),
		sampleHz:   sampleHz,
		noWaits:    noWaits,
		waitErr:    noWaits,
		pidCache:   map[libpf.PID]pidCacheEntry{},
	}
	p.Stores = NewStores(int32(sampleHz), p.status)
	p.notes = newNoteTaker(newWaitNotes(p.recordWait), p.resolveFrame)
	return p
}

// Start loads and attaches the OpenTelemetry eBPF Profiler. If the kernel or
// privileges prevent eBPF loading, it records the reason in Status() and
// returns the error so the worker can log it without failing startup.
func (p *OTelProfiler) Start(ctx context.Context) error {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	if active {
		return nil
	}

	startFn := p.startReceiverFn
	if startFn == nil {
		startFn = p.startOTelReceiver
	}
	backoffs := p.retryBackoffs
	if backoffs == nil {
		backoffs = defaultOTelStartBackoffs
	}

	var (
		recv xreceiver.Profiles
		err  error
	)
	for attempt := 0; ; attempt++ {
		recv, err = startFn(ctx)
		if err == nil {
			break
		}
		if !isTransientOTelStartErr(err) || attempt >= len(backoffs) {
			p.setStartErr(err)
			return err
		}
		wait := backoffs[attempt]
		slog.Warn("transient OpenTelemetry eBPF profiler start failure; retrying", "attempt", attempt+1, "retryIn", wait, "err", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			p.setStartErr(ctx.Err())
			return ctx.Err()
		case <-timer.C:
		}
	}
	p.mu.Lock()
	p.recv = recv
	p.active = true
	p.startErr = ""
	p.mu.Unlock()
	slog.Info("started always-on OpenTelemetry eBPF profiler", "hz", p.sampleHz)
	return nil
}

func (p *OTelProfiler) startOTelReceiver(ctx context.Context) (xreceiver.Profiles, error) {
	cfg := &ebpfconfig.Config{
		ReporterInterval:       5 * time.Second,
		ReporterJitter:         0.2,
		MonitorInterval:        5 * time.Second,
		SamplesPerSecond:       p.sampleHz,
		FrameCacheSize:         uint(pm.DefaultFrameCacheSize),
		ProbabilisticInterval:  1 * time.Minute,
		ProbabilisticThreshold: 100, // always on (100% of intervals)
		Interpreters:           interpreterconfig.AllInterpreters(),
		ClockSyncInterval:      3 * time.Minute,
		MaxGRPCRetries:         1,
		MaxRPCMsgSize:          32 << 20,
		BPFFSRoot:              "/sys/fs/bpf/",
		ErrorMode:              ebpfconfig.PropagateError,
	}

	host := receiverHost{}
	if p.noWaits == "" {
		cfg.Probes = []component.ID{waitProbeID}
		host[waitProbeID] = waitExtension{&waitProbe{failed: p.setWaitErr, notes: p.notes}}
	}

	enricher := process.MetaEnricherFunc(func(procBase string, meta *process.Meta) {
		var owner processOwner
		if b, err := os.ReadFile(procBase + "cgroup"); err == nil {
			owner = ownerFromCgroup(string(b))
		}
		if owner == (processOwner{}) {
			if b, err := os.ReadFile(procBase + "environ"); err == nil {
				owner.cmdID = ExtractCommandIDFromEnviron(b)
			}
		}
		for key, id := range map[libpf.String]string{hotbedCmdMetaKey: owner.cmdID, hotbedVMMetaKey: owner.vmID} {
			if id == "" {
				continue
			}
			if meta.ExtraMeta == nil {
				meta.ExtraMeta = map[libpf.String]string{}
			}
			meta.ExtraMeta[key] = id
		}
	})

	exeRep := &localExecReporter{sym: p.symbolizer}
	repFactory := func(_ *reporter.Config, _ xconsumer.Profiles) (reporter.Reporter, error) {
		return &hotbedReporter{owner: p}, nil
	}

	createFn := ebpfcollector.BuildProfilesReceiver(
		ebpfcollector.WithProcessMetaEnricher(enricher),
		ebpfcollector.WithExecutableReporter(exeRep),
		ebpfcollector.WithReporterFactory(repFactory),
	)

	typ := component.MustNewType("hotbed_ebpf_profiler")
	rs := receiver.Settings{
		ID: component.NewID(typ),
		TelemetrySettings: component.TelemetrySettings{
			Logger:         zap.NewNop(),
			TracerProvider: tracenoop.NewTracerProvider(),
			MeterProvider:  metricnoop.NewMeterProvider(),
		},
	}

	nopConsumer, err := xconsumer.NewProfiles(func(context.Context, pprofile.Profiles) error { return nil })
	if err != nil {
		return nil, err
	}

	recv, err := createFn(ctx, rs, cfg, nopConsumer)
	if err != nil {
		return nil, fmt.Errorf("create opentelemetry ebpf profiler: %w", err)
	}
	if err := recv.Start(ctx, host); err != nil {
		return nil, fmt.Errorf("start opentelemetry ebpf profiler: %w", err)
	}
	return recv, nil
}

func (p *OTelProfiler) setStartErr(err error) {
	p.mu.Lock()
	p.startErr = err.Error()
	p.mu.Unlock()
}

func (p *OTelProfiler) setWaitErr(err error) {
	slog.Warn("waits cannot be sampled; continuing with CPU profiles only", "err", err)
	p.mu.Lock()
	p.waitErr = err.Error()
	p.mu.Unlock()
}

// Stop shuts down the eBPF profiler and detaches all probes cleanly. A Stop
// during Start waits for the load to finish, then undoes it.
func (p *OTelProfiler) Stop() {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	p.mu.Lock()
	recv := p.recv
	p.recv = nil
	p.active = false
	p.mu.Unlock()
	if recv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = recv.Shutdown(ctx)
	}
}

func (p *OTelProfiler) Status() *pb.ProfilerStatus {
	return p.status(pb.ProfileKind_PROFILE_KIND_CPU)
}

func (p *OTelProfiler) status(kind pb.ProfileKind) *pb.ProfilerStatus {
	p.mu.Lock()
	active, errStr, waitErr := p.active, p.startErr, p.waitErr
	p.mu.Unlock()
	if kind == pb.ProfileKind_PROFILE_KIND_WAIT {
		if errStr == "" {
			errStr = waitErr
		}
		return &pb.ProfilerStatus{Active: active && errStr == "", Engine: EngineName, TotalSamples: p.Waits.TotalSamples(), Error: errStr}
	}
	return &pb.ProfilerStatus{
		Active:       active,
		Engine:       EngineName,
		SampleHz:     int32(p.sampleHz),
		TotalSamples: p.CPU.TotalSamples(),
		Error:        errStr,
	}
}

// Follow is Profiler's.
func (p *OTelProfiler) Follow(cmdID, cgroupDir string) (unfollow func()) {
	return p.notes.follow(cmdID, cgroupDir)
}

// Query is Stores', with every wait of an ended command: the last may just have
// ended with it.
func (p *OTelProfiler) Query(cmdID string, req *pb.GetProfileRequest, live bool) *pb.CommandProfile {
	if !live && req.GetKind() == pb.ProfileKind_PROFILE_KIND_WAIT {
		p.notes.settle(cmdID)
	}
	return p.Stores.Query(cmdID, req, live)
}

func (p *OTelProfiler) lookupPIDOwner(pid libpf.PID) processOwner {
	now := time.Now()
	p.pidMu.RLock()
	ent, ok := p.pidCache[pid]
	p.pidMu.RUnlock()
	if ok && now.Sub(ent.at) < 10*time.Second {
		return ent.owner
	}
	var owner processOwner
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid)); err == nil {
		owner = ownerFromCgroup(string(b))
	}
	p.pidMu.Lock()
	if len(p.pidCache) > 8192 {
		clear(p.pidCache)
	}
	p.pidCache[pid] = pidCacheEntry{owner: owner, at: now}
	p.pidMu.Unlock()
	return owner
}

// programName is the name of the program at exe, a process's /proc/<pid>/exe.
func programName(exe string) string {
	if exe == "" {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(exe), " (deleted)")
}

// hotbedReporter receives every trace event directly from ebpf-profiler.
type hotbedReporter struct {
	owner *OTelProfiler
}

func (r *hotbedReporter) Start(context.Context) error { return nil }
func (r *hotbedReporter) Stop()                       {}

func (r *hotbedReporter) ReportTraceEvent(trace *libpf.Trace, meta *samples.TraceEventMeta) error {
	if trace == nil || meta == nil || len(trace.Frames) == 0 {
		return nil
	}
	waited := meta.ProfileType == waitSamples
	if waited && meta.ExecutablePath == libpf.NullString {
		// A kernel thread, with nothing to do most of the time: of processes
		// it does not know yet, ebpf-profiler reports nothing.
		return nil
	}
	owner := processOwner{cmdID: meta.ExtraMeta[hotbedCmdMetaKey], vmID: meta.ExtraMeta[hotbedVMMetaKey]}
	if owner == (processOwner{}) {
		owner = r.owner.lookupPIDOwner(meta.PID)
	}

	// ebpf-profiler emits frames leaf-first (kernel leaf -> user leaf -> root).
	// Reverse to root -> leaf for standard flamegraph folded format.
	n := len(trace.Frames)
	frames := make([]ResolvedFrame, 0, n+1)
	for i := n - 1; i >= 0; i-- {
		fr := trace.Frames[i].Value()
		rf := r.owner.resolveFrame(fr)
		if rf.Name != "" {
			frames = append(frames, rf)
		}
	}
	ts := time.Unix(0, int64(meta.Timestamp))
	if meta.Timestamp == 0 {
		ts = time.Now()
	}
	sample := Sample{
		CommandID: owner.cmdID,
		VM:        owner.vmID,
		Timestamp: ts,
		Comm:      meta.Comm.String(),
		Process:   programName(meta.ExecutablePath.String()),
		Frames:    frames,
	}
	if waited {
		wait := sampledWait(meta.ContextValues[0])
		if r.owner.notes.sampled(waitID{uint32(meta.TID), wait}) {
			r.owner.recordWait(sample, wait)
		}
		return nil
	}
	r.owner.CPU.Record(sample) // one without frames only counts
	return nil
}

func (p *OTelProfiler) resolveFrame(fr libpf.Frame) ResolvedFrame {
	ft := fr.Type.String()
	mod := ""
	fileID := ""
	if fr.Mapping.Valid() {
		mf := fr.Mapping.Value().File.Value()
		mod = mf.FileName.String()
		fileID = mf.FileID.StringNoQuotes()
	}
	rf := ResolvedFrame{
		Name:       fr.FunctionName.String(),
		Module:     filepath.Base(mod),
		FrameType:  ft,
		SourceFile: fr.SourceFile.String(),
		SourceLine: int32(fr.SourceLine),
	}
	if rf.Module == "." || rf.Module == "/" {
		rf.Module = ""
	}
	if rf.Name == "" && fileID != "" {
		if name, srcFile, srcLine, isGo, ok := p.symbolizer.Lookup(fileID, uint64(fr.AddressOrLineno)); ok {
			rf.Name = name
			if rf.SourceFile == "" {
				rf.SourceFile = srcFile
			}
			if rf.SourceLine == 0 {
				rf.SourceLine = srcLine
			}
			if isGo && (rf.FrameType == "native" || rf.FrameType == "") {
				rf.FrameType = "go"
			}
		} else if rf.Module != "" {
			rf.Name = fmt.Sprintf("%s+0x%x", rf.Module, uint64(fr.AddressOrLineno))
		} else {
			rf.Name = fmt.Sprintf("0x%x", uint64(fr.AddressOrLineno))
		}
	}
	return rf
}

type localExecReporter struct {
	sym *Symbolizer
}

func (e *localExecReporter) ReportExecutable(args *reporter.ExecutableMetadata) {
	if args == nil || args.Process == nil || args.Mapping == nil {
		return
	}
	mf := args.MappingFile.Value()
	fileID := mf.FileID.StringNoQuotes()
	if fileID == "" || e.sym.Has(fileID) {
		return
	}
	f, err := args.Process.OpenMappingFile(args.Mapping)
	if err != nil {
		return
	}
	defer f.Close()
	if ra, ok := f.(io.ReaderAt); ok {
		e.sym.IndexELF(fileID, ra)
	}
}
