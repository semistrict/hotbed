package reapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/semistrict/hotbed/internal/baseimage"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	maxInlineStdBytes          = 64 * 1024
	maxInlineOutputFileBytes   = 256 * 1024
	maxInlineOutputsTotalBytes = 512 * 1024
)

// PlatformSpec captures normalized REAPI execution platform properties.
type PlatformSpec struct {
	OSFamily              string
	ISA                   string
	ContainerImage        string
	InputRootAbsolutePath string
}

// HostOSFamily returns the normalized REAPI OSFamily for this host.
func HostOSFamily() string {
	return runtime.GOOS
}

// HostISA returns the normalized REAPI ISA ("x86_64" or "aarch64") for this host.
func HostISA() string {
	return NormalizeISA(runtime.GOARCH)
}

// NormalizeISA maps common architecture names to canonical ISA strings.
func NormalizeISA(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "amd64", "x86_64", "x86-64", "x64":
		return "x86_64"
	case "arm64", "aarch64":
		return "aarch64"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func extractPlatform(action *re.Action, cmd *re.Command) PlatformSpec {
	var props []*re.Platform_Property
	if cmd != nil && cmd.GetPlatform() != nil {
		props = append(props, cmd.GetPlatform().GetProperties()...)
	}
	if action != nil && action.GetPlatform() != nil {
		props = append(props, action.GetPlatform().GetProperties()...)
	}
	var spec PlatformSpec
	for _, p := range props {
		name := strings.TrimSpace(p.GetName())
		val := strings.TrimSpace(p.GetValue())
		switch strings.ToLower(name) {
		case "osfamily", "os":
			spec.OSFamily = strings.ToLower(val)
		case "isa", "arch", "cpu-arch", "cpu_arch":
			spec.ISA = NormalizeISA(val)
		case "container-image":
			spec.ContainerImage = strings.TrimPrefix(val, "docker://")
		case "inputrootabsolutepath":
			spec.InputRootAbsolutePath = val
		}
	}
	return spec
}

// AdmitFunc reports whether the worker node may currently accept a new REAPI
// action (integrating Hotbed CPU/memory PSI holds, cladefs DAX floor, disk
// headroom, drain state, and --bench isolation).
type AdmitFunc func() (ok bool, holdReason string)

// ExecutorConfig configures a worker-side REAPI v2 action executor.
type ExecutorConfig struct {
	WorkDir               string // scratch dir for ephemeral action roots & cached OCI images
	CAS                   *CAS
	NodeID                string
	Hostname              string
	PeerAddr              func() string // optional live cladefsd peer address (HOST:PORT)
	Slice                 string        // systemd slice name (e.g. "hotbed.slice")
	UID                   int    // non-root UID actions run as on Linux root workers
	GID                   int    // non-root GID actions run as on Linux root workers
	MaxConcurrency        int
	MaxActionTimeout      time.Duration
	DefaultContainerImage string
	ExecuteEnabled        bool
	Admit                 AdmitFunc
	// DisableSandbox forces direct non-namespace execution (used in tests).
	DisableSandbox bool

	// SubtreeMounter optionally mounts large immutable subtrees (>=256 files)
	// via CladeFS EROFS + ublk. When nil (or when it returns
	// ErrSubtreeMountUnavailable), cached subtrees use the local read-only
	// directory cache under <WorkDir>/subtrees/.
	SubtreeMounter SubtreeMounter
	// Optional tuning knobs for immutable subtree caching (defaults apply when 0).
	MaxSubtreeCacheBytes int64
	MaxSubtreeEntries    int
	MinLocalSubtreeFiles int
	MinEROFSSubtreeFiles int
	MinSubtreeSightings  int

	// removeAll deletes discarded action directories (tests block it to
	// observe that teardown never holds a slot). Defaults to os.RemoveAll.
	removeAll func(string) error
}

// Executor executes REAPI v2 Actions on a Hotbed worker node while respecting
// Hotbed admission control, hotbed.slice cgroup bounds, and concurrency limits.
type Executor struct {
	cfg      ExecutorConfig
	workRoot string
	imgRoot  string
	trash    *trashCollector
	subtrees *subtreeCache
	sem      chan struct{}
	active   atomic.Int32
	imgGroup singleflight.Group

	subtreeBindMounts atomic.Uint64
	materializedFiles atomic.Uint64
}

// NewExecutor creates an Executor rooted at cfg.WorkDir.
func NewExecutor(cfg ExecutorConfig) (*Executor, error) {
	if cfg.CAS == nil {
		return nil, errors.New("reapi executor: CAS is required")
	}
	if cfg.WorkDir == "" {
		return nil, errors.New("reapi executor: WorkDir is required")
	}
	workRoot := filepath.Join(cfg.WorkDir, "work")
	imgRoot := filepath.Join(cfg.WorkDir, "images")
	for _, d := range []string{workRoot, imgRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("reapi executor: mkdir %s: %w", d, err)
		}
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = max(1, runtime.NumCPU())
	}
	if cfg.MaxActionTimeout <= 0 {
		cfg.MaxActionTimeout = DefaultMaxActionTimeout
	}
	if cfg.removeAll == nil {
		cfg.removeAll = os.RemoveAll
	}
	trash, err := newTrashCollector(filepath.Join(cfg.WorkDir, "trash"), cfg.removeAll)
	if err != nil {
		return nil, fmt.Errorf("reapi executor: %w", err)
	}
	// Action directories left in workRoot by a killed worker are trash too.
	if err := trash.sweep(workRoot); err != nil {
		trash.Close()
		return nil, fmt.Errorf("reapi executor: %w", err)
	}
	maxSubtreeBytes := cfg.MaxSubtreeCacheBytes
	if maxSubtreeBytes <= 0 {
		maxSubtreeBytes = max(DefaultMinSubtreeCacheBytes, int64(cfg.CAS.maxBytes/4))
	}
	subtrees, err := newSubtreeCache(subtreeCacheConfig{
		Root:          filepath.Join(cfg.WorkDir, "subtrees"),
		MaxBytes:      maxSubtreeBytes,
		MaxEntries:    cfg.MaxSubtreeEntries,
		MinLocalFiles: cfg.MinLocalSubtreeFiles,
		MinEROFSFiles: cfg.MinEROFSSubtreeFiles,
		MinSightings:  cfg.MinSubtreeSightings,
		Mounter:       cfg.SubtreeMounter,
	})
	if err != nil {
		trash.Close()
		return nil, fmt.Errorf("reapi executor: %w", err)
	}
	return &Executor{
		cfg:      cfg,
		workRoot: workRoot,
		imgRoot:  imgRoot,
		trash:    trash,
		subtrees: subtrees,
		sem:      make(chan struct{}, cfg.MaxConcurrency),
	}, nil
}

// Close waits for discarded action directories to finish deleting and tears
// down any host mounts held by the subtree cache.
func (e *Executor) Close() {
	e.subtrees.Close()
	e.trash.Close()
}

// ActiveCount returns the number of REAPI actions currently executing.
func (e *Executor) ActiveCount() int32 {
	return e.active.Load()
}

// Status returns the worker's live REAPI status for heartbeats.
func (e *Executor) Status() *pb.REAPIWorkerStatus {
	admitOK := true
	admitReason := ""
	if e.cfg.Admit != nil {
		admitOK, admitReason = e.cfg.Admit()
	}
	return e.StatusWithAdmit(admitOK, admitReason)
}

// StatusWithAdmit returns the worker's live REAPI status using a precomputed
// admission decision (avoiding callback lock re-entry when called under a
// caller's own mutex, such as Engine.Heartbeat).
func (e *Executor) StatusWithAdmit(admitOK bool, admitReason string) *pb.REAPIWorkerStatus {
	accepting := e.cfg.ExecuteEnabled
	holdReason := ""
	if !e.cfg.ExecuteEnabled {
		holdReason = "execution disabled"
	} else if !admitOK {
		accepting = false
		holdReason = admitReason
	}
	active := e.active.Load()
	if accepting && int(active) >= cap(e.sem) {
		accepting = false
		holdReason = fmt.Sprintf("all %d REAPI slots busy", cap(e.sem))
	}
	return &pb.REAPIWorkerStatus{
		Enabled:        true,
		ExecuteEnabled: e.cfg.ExecuteEnabled,
		MaxSlots:       int32(cap(e.sem)),
		ActiveSlots:    active,
		OsFamily:       HostOSFamily(),
		Isa:            HostISA(),
		Accepting:      accepting,
		HoldReason:     holdReason,
		Metrics:        e.cfg.CAS.MetricsSnapshot(),
		PackedCas:      e.cfg.CAS.HasPackedCAS(),
	}
}

// Dispatch implements Dispatcher for standalone/local-only execution mode.
func (e *Executor) Dispatch(ctx context.Context, req *pb.RunREAPIActionRequest) (*pb.RunREAPIActionResponse, error) {
	return e.RunAction(ctx, req)
}

// RunAction executes a single REAPI v2 Action described by req, waiting for a
// free slot.
func (e *Executor) RunAction(ctx context.Context, req *pb.RunREAPIActionRequest) (*pb.RunREAPIActionResponse, error) {
	actionDigest, refusal := e.admit(req)
	if refusal != nil {
		return refusal, nil
	}
	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		return &pb.RunREAPIActionResponse{
			WorkerNodeId:   e.cfg.NodeID,
			WorkerHostname: e.cfg.Hostname,
			GrpcCode:       int32(codes.Canceled),
			GrpcMessage:    ctx.Err().Error(),
		}, nil
	}
	return e.runInSlot(ctx, req, actionDigest), nil
}

// TryRunAction runs req on this worker only if it can start right now: this
// worker executes, matches req's platform, passes admission, and has a free
// slot. Otherwise it returns ok=false having done nothing, so the caller can
// hand req to the fleet scheduler instead.
func (e *Executor) TryRunAction(ctx context.Context, req *pb.RunREAPIActionRequest) (resp *pb.RunREAPIActionResponse, ok bool) {
	if req.GetOsFamily() != "" && req.GetOsFamily() != HostOSFamily() {
		return nil, false
	}
	if req.GetIsa() != "" && NormalizeISA(req.GetIsa()) != HostISA() {
		return nil, false
	}
	actionDigest, refusal := e.admit(req)
	if refusal != nil {
		return nil, false
	}
	select {
	case e.sem <- struct{}{}:
	default:
		return nil, false
	}
	return e.runInSlot(ctx, req, actionDigest), true
}

// admit checks that this worker may take req now, returning its action digest
// or the response refusing it.
func (e *Executor) admit(req *pb.RunREAPIActionRequest) (*re.Digest, *pb.RunREAPIActionResponse) {
	if !e.cfg.ExecuteEnabled {
		return nil, &pb.RunREAPIActionResponse{
			WorkerNodeId:   e.cfg.NodeID,
			WorkerHostname: e.cfg.Hostname,
			GrpcCode:       int32(codes.FailedPrecondition),
			GrpcMessage:    "REAPI remote execution is disabled on this worker",
		}
	}
	if e.cfg.Admit != nil {
		if ok, reason := e.cfg.Admit(); !ok {
			return nil, &pb.RunREAPIActionResponse{
				WorkerNodeId:   e.cfg.NodeID,
				WorkerHostname: e.cfg.Hostname,
				GrpcCode:       int32(codes.ResourceExhausted),
				GrpcMessage:    "node admission hold: " + reason,
			}
		}
	}
	actionDigest := &re.Digest{
		Hash:      req.GetActionDigestHash(),
		SizeBytes: req.GetActionDigestSize(),
	}
	if err := ValidateDigest(actionDigest); err != nil {
		return nil, &pb.RunREAPIActionResponse{
			WorkerNodeId:   e.cfg.NodeID,
			WorkerHostname: e.cfg.Hostname,
			GrpcCode:       int32(codes.InvalidArgument),
			GrpcMessage:    fmt.Sprintf("invalid action digest: %v", err),
		}
	}
	return actionDigest, nil
}

// runInSlot executes req in the slot its caller already acquired on e.sem and
// releases that slot when done.
func (e *Executor) runInSlot(ctx context.Context, req *pb.RunREAPIActionRequest, actionDigest *re.Digest) *pb.RunREAPIActionResponse {
	e.active.Add(1)
	defer func() {
		e.active.Add(-1)
		<-e.sem
	}()

	started := time.Now()
	if peer := req.GetRequesterPeerAddr(); peer != "" {
		ctx = WithPeerHint(ctx, peer)
	}
	meta := &re.ExecutedActionMetadata{
		Worker:               e.workerLabel(),
		QueuedTimestamp:      timestamppb.New(started),
		WorkerStartTimestamp: timestamppb.New(started),
	}

	// Load Action and Command from inlined request payload when present and
	// digest-verified, falling back to CAS (L1 -> peer/R2).
	var actionBytes []byte
	if raw := req.GetActionProto(); len(raw) > 0 && matchesDigest(raw, actionDigest) {
		actionBytes = raw
	} else {
		var err error
		actionBytes, err = e.cfg.CAS.GetBytes(ctx, actionDigest)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return e.missingBlobsError([]string{missingBlobSubject(actionDigest)}, started)
			}
			e.cfg.CAS.RecordActionOutcome(true)
			code := casErrorCode(err)
			if code == codes.Internal {
				code = codes.FailedPrecondition
			}
			return e.infraError(code, fmt.Sprintf("fetch Action %s/%d: %v", actionDigest.Hash, actionDigest.SizeBytes, err), started)
		}
	}
	var action re.Action
	if err := proto.Unmarshal(actionBytes, &action); err != nil {
		e.cfg.CAS.RecordActionOutcome(true)
		return e.infraError(codes.InvalidArgument, fmt.Sprintf("unmarshal Action: %v", err), started)
	}

	var cmdBytes []byte
	if raw := req.GetCommandProto(); len(raw) > 0 && matchesDigest(raw, action.GetCommandDigest()) {
		cmdBytes = raw
	} else {
		var err error
		cmdBytes, err = e.cfg.CAS.GetBytes(ctx, action.GetCommandDigest())
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return e.missingBlobsError([]string{missingBlobSubject(action.GetCommandDigest())}, started)
			}
			e.cfg.CAS.RecordActionOutcome(true)
			code := casErrorCode(err)
			if code == codes.Internal {
				code = codes.FailedPrecondition
			}
			return e.infraError(code, fmt.Sprintf("fetch Command: %v", err), started)
		}
	}
	var cmd re.Command
	if err := proto.Unmarshal(cmdBytes, &cmd); err != nil {
		e.cfg.CAS.RecordActionOutcome(true)
		return e.infraError(codes.InvalidArgument, fmt.Sprintf("unmarshal Command: %v", err), started)
	}
	if len(cmd.GetArguments()) == 0 {
		e.cfg.CAS.RecordActionOutcome(true)
		return e.infraError(codes.InvalidArgument, "Command has empty arguments", started)
	}

	plat := extractPlatform(&action, &cmd)
	if plat.OSFamily != "" && plat.OSFamily != HostOSFamily() {
		e.cfg.CAS.RecordActionOutcome(true)
		return e.infraError(codes.FailedPrecondition, fmt.Sprintf("action requires OSFamily=%q, worker is %q", plat.OSFamily, HostOSFamily()), started)
	}
	if plat.ISA != "" && plat.ISA != HostISA() {
		e.cfg.CAS.RecordActionOutcome(true)
		return e.infraError(codes.FailedPrecondition, fmt.Sprintf("action requires ISA=%q, worker is %q", plat.ISA, HostISA()), started)
	}

	// Optional OCI container rootfs pull (cached per image ref).
	imageRef := plat.ContainerImage
	if imageRef == "" {
		imageRef = e.cfg.DefaultContainerImage
	}
	var containerRootfs string
	if imageRef != "" {
		var err error
		containerRootfs, err = e.ensureContainerRootfs(ctx, imageRef)
		if err != nil {
			e.cfg.CAS.RecordActionOutcome(true)
			return e.infraError(codes.FailedPrecondition, fmt.Sprintf("prepare container image %q: %v", imageRef, err), started)
		}
	}

	// Prepare ephemeral execution directory.
	execID := newExecID()
	execDir := filepath.Join(e.workRoot, execID)
	inputRoot := filepath.Join(execDir, "root")
	if err := os.MkdirAll(inputRoot, 0o755); err != nil {
		e.cfg.CAS.RecordActionOutcome(true)
		return e.infraError(codes.Internal, fmt.Sprintf("create exec dir: %v", err), started)
	}
	// Discard the tree asynchronously: the deferred discard is an instant
	// rename into trash, so the slot frees and the result returns without
	// waiting on RemoveAll of thousands of hardlinked inputs.
	defer e.trash.discard(execDir)

	// Validate working_directory and declared output paths before materializing
	// so we know which directories must remain writable (and never read-only
	// bind-mounted). Output paths are relative to WorkingDirectory and may
	// traverse upward via ".." (e.g. Chromium's "../clang-crashreports" from
	// "out/Release") as long as the resolved path stays within inputRoot.
	workRel, err := cleanRelPath(cmd.GetWorkingDirectory())
	if err != nil {
		e.cfg.CAS.RecordActionOutcome(true)
		return e.infraError(codes.InvalidArgument, fmt.Sprintf("invalid working_directory %q: %v", cmd.GetWorkingDirectory(), err), started)
	}
	hostWorkDir := inputRoot
	if workRel != "" {
		hostWorkDir = filepath.Join(inputRoot, filepath.FromSlash(workRel))
	}
	declaredOutputs := collectDeclaredOutputPaths(&cmd)
	outputFull := make([]string, 0, len(declaredOutputs))
	for _, outRel := range declaredOutputs {
		full, err := resolveOutputPath(inputRoot, hostWorkDir, outRel)
		if err != nil {
			e.cfg.CAS.RecordActionOutcome(true)
			return e.infraError(codes.InvalidArgument, fmt.Sprintf("invalid output path %q: %v", outRel, err), started)
		}
		outputFull = append(outputFull, full)
	}
	plan := buildWritablePlan(inputRoot, workRel, outputFull)

	// Materialize input Merkle tree, using read-only bind mounts for cached
	// immutable subtrees outside writable paths when running in the Linux
	// mount namespace sandbox.
	meta.InputFetchStartTimestamp = timestamppb.Now()
	var bindMounts []sandboxBindMount
	if action.GetInputRootDigest() != nil && !IsEmptyDigest(action.GetInputRootDigest()) {
		matRes, err := e.materializeInputRoot(ctx, action.GetInputRootDigest(), inputRoot, plan, canUseSandboxBindMounts(e.cfg.DisableSandbox))
		if matRes.release != nil {
			defer matRes.release()
		}
		if err != nil {
			var missingErr *MissingBlobsError
			if errors.As(err, &missingErr) {
				return e.missingBlobsError(missingErr.Subjects, started)
			}
			e.cfg.CAS.RecordActionOutcome(true)
			code := casErrorCode(err)
			if errors.Is(err, ErrNotFound) {
				code = codes.FailedPrecondition
			}
			return e.infraError(code, fmt.Sprintf("materialize input root: %v", err), started)
		}
		bindMounts = matRes.bindMounts
		e.subtreeBindMounts.Add(uint64(len(bindMounts)))
		e.materializedFiles.Add(uint64(matRes.materializedFiles))
	}

	if workRel != "" {
		if err := os.MkdirAll(hostWorkDir, 0o755); err != nil {
			e.cfg.CAS.RecordActionOutcome(true)
			return e.infraError(codes.Internal, fmt.Sprintf("mkdir working_directory: %v", err), started)
		}
	}
	// Pre-create parent directories of every declared output per REAPI v2 spec.
	for i, full := range outputFull {
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			e.cfg.CAS.RecordActionOutcome(true)
			return e.infraError(codes.Internal, fmt.Sprintf("mkdir output parent for %q: %v", declaredOutputs[i], err), started)
		}
	}
	if os.Geteuid() == 0 && e.cfg.UID > 0 {
		// Ensure the non-root build user can write outputs into working dirs.
		for _, dir := range writableDirs(inputRoot, hostWorkDir, outputFull) {
			if err := os.Lchown(dir, e.cfg.UID, e.cfg.GID); err != nil {
				slog.Warn("REAPI: chown writable action dir", "dir", dir, "err", err)
			}
		}
	}
	meta.InputFetchCompletedTimestamp = timestamppb.Now()

	// Determine effective timeout.
	timeout := e.cfg.MaxActionTimeout
	if action.GetTimeout() != nil {
		if d := action.GetTimeout().AsDuration(); d > 0 && d < timeout {
			timeout = d
		}
	}
	if req.GetTimeoutSeconds() > 0 {
		if d := time.Duration(req.GetTimeoutSeconds()) * time.Second; d < timeout {
			timeout = d
		}
	}

	env := make([]string, 0, len(cmd.GetEnvironmentVariables()))
	for _, kv := range cmd.GetEnvironmentVariables() {
		env = append(env, kv.GetName()+"="+kv.GetValue())
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	meta.ExecutionStartTimestamp = timestamppb.Now()
	runRes, runErr := runActionProcess(execCtx, sandboxRunSpec{
		ExecID:                execID,
		ExecDir:               execDir,
		InputRoot:             inputRoot,
		WorkRel:               workRel,
		InputRootAbsolutePath: plat.InputRootAbsolutePath,
		ContainerRootfs:       containerRootfs,
		BindMounts:            bindMounts,
		Argv:                  cmd.GetArguments(),
		Env:                   env,
		UID:                   e.cfg.UID,
		GID:                   e.cfg.GID,
		Slice:                 e.cfg.Slice,
		DisableSandbox:        e.cfg.DisableSandbox,
	})
	meta.ExecutionCompletedTimestamp = timestamppb.Now()

	if runErr != nil {
		e.cfg.CAS.RecordActionOutcome(true)
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return e.infraError(codes.DeadlineExceeded, fmt.Sprintf("action timed out after %s", timeout), started)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return e.infraError(codes.Canceled, "action canceled", started)
		}
		return e.infraError(codes.Internal, fmt.Sprintf("execute command: %v", runErr), started)
	}

	// Upload stdout, stderr, and declared outputs to CAS.
	meta.OutputUploadStartTimestamp = timestamppb.Now()
	ar := &re.ActionResult{
		ExitCode:          int32(runRes.ExitCode),
		ExecutionMetadata: meta,
	}

	if len(runRes.Stdout) > 0 {
		d, err := e.cfg.CAS.PutBytes(ctx, nil, runRes.Stdout)
		if err != nil {
			e.cfg.CAS.RecordActionOutcome(true)
			return e.infraError(codes.Internal, fmt.Sprintf("upload stdout: %v", err), started)
		}
		ar.StdoutDigest = d
		if len(runRes.Stdout) <= maxInlineStdBytes {
			ar.StdoutRaw = runRes.Stdout
		}
	}
	if len(runRes.Stderr) > 0 {
		d, err := e.cfg.CAS.PutBytes(ctx, nil, runRes.Stderr)
		if err != nil {
			e.cfg.CAS.RecordActionOutcome(true)
			return e.infraError(codes.Internal, fmt.Sprintf("upload stderr: %v", err), started)
		}
		ar.StderrDigest = d
		if len(runRes.Stderr) <= maxInlineStdBytes {
			ar.StderrRaw = runRes.Stderr
		}
	}

	inlineOutputs, err := e.uploadOutputs(ctx, inputRoot, hostWorkDir, declaredOutputs, ar)
	if err != nil {
		e.cfg.CAS.RecordActionOutcome(true)
		return e.infraError(codes.Internal, fmt.Sprintf("upload outputs: %v", err), started)
	}
	meta.OutputUploadCompletedTimestamp = timestamppb.Now()
	meta.WorkerCompletedTimestamp = timestamppb.Now()

	if ar.ExitCode == 0 && !action.GetDoNotCache() && !req.GetDoNotCache() {
		_ = e.cfg.CAS.PutActionResult(ctx, req.GetInstanceName(), actionDigest, ar)
	}
	e.cfg.CAS.RecordActionOutcome(ar.ExitCode != 0)

	rawAR, err := proto.Marshal(ar)
	if err != nil {
		return e.infraError(codes.Internal, fmt.Sprintf("marshal ActionResult: %v", err), started)
	}
	return &pb.RunREAPIActionResponse{
		ActionResultProto: rawAR,
		ExitCode:          ar.ExitCode,
		WorkerNodeId:      e.cfg.NodeID,
		WorkerHostname:    e.cfg.Hostname,
		WorkerPeerAddr:    e.workerPeerAddr(),
		DurationMs:        time.Since(started).Milliseconds(),
		InlineOutputs:     inlineOutputs,
	}
}

func (e *Executor) workerPeerAddr() string {
	if e.cfg.PeerAddr != nil {
		return e.cfg.PeerAddr()
	}
	return ""
}

func matchesDigest(data []byte, d *re.Digest) bool {
	if d == nil || int64(len(data)) != d.SizeBytes {
		return false
	}
	actual := DigestBytes(data)
	return actual.Hash == d.Hash && actual.SizeBytes == d.SizeBytes
}

func (e *Executor) workerLabel() string {
	if e.cfg.Hostname != "" {
		return e.cfg.Hostname
	}
	return e.cfg.NodeID
}

func (e *Executor) infraError(code codes.Code, msg string, started time.Time) *pb.RunREAPIActionResponse {
	return &pb.RunREAPIActionResponse{
		WorkerNodeId:   e.cfg.NodeID,
		WorkerHostname: e.cfg.Hostname,
		DurationMs:     time.Since(started).Milliseconds(),
		GrpcCode:       int32(code),
		GrpcMessage:    msg,
	}
}

func (e *Executor) missingBlobsError(subjects []string, started time.Time) *pb.RunREAPIActionResponse {
	msg := "missing CAS input blobs"
	if len(subjects) == 1 {
		msg = "missing CAS blob " + subjects[0]
	} else if len(subjects) > 1 {
		msg = fmt.Sprintf("missing %d CAS blobs (e.g. %s)", len(subjects), subjects[0])
	}
	return &pb.RunREAPIActionResponse{
		WorkerNodeId:   e.cfg.NodeID,
		WorkerHostname: e.cfg.Hostname,
		DurationMs:     time.Since(started).Milliseconds(),
		GrpcCode:       int32(codes.FailedPrecondition),
		GrpcMessage:    msg,
		MissingBlobs:   subjects,
	}
}

// MissingBlobsError records one or more CAS digests absent during action setup
// so the REAPI v2 Execution server can return a spec-compliant
// PreconditionFailure (Type="MISSING", Subject="blobs/<hash>/<size>") detail,
// allowing clients like Chromium siso to upload missing subtrees and retry.
type MissingBlobsError struct {
	Subjects []string
}

func (e *MissingBlobsError) Error() string {
	if len(e.Subjects) == 0 {
		return "missing CAS blobs"
	}
	return fmt.Sprintf("missing %d CAS blob(s), e.g. %s", len(e.Subjects), e.Subjects[0])
}

func (e *MissingBlobsError) Unwrap() error { return ErrNotFound }

// missingBlobSubject formats d per REAPI v2 Execute PreconditionFailure spec:
// "blobs/<hash>/<size>" (with no instance prefix and SHA-256 digest function omitted).
func missingBlobSubject(d *re.Digest) string {
	if d == nil {
		return ""
	}
	return fmt.Sprintf("blobs/%s/%d", d.GetHash(), d.GetSizeBytes())
}

func (e *Executor) ensureContainerRootfs(ctx context.Context, imageRef string) (string, error) {
	arch := runtime.GOARCH
	sum := sha256.Sum256([]byte(imageRef + "\x00" + arch))
	key := hex.EncodeToString(sum[:16])
	imgDir := filepath.Join(e.imgRoot, key)
	rootfsDir := filepath.Join(imgDir, "rootfs")
	readyFile := filepath.Join(imgDir, ".ready")
	if _, err := os.Stat(readyFile); err == nil {
		return rootfsDir, nil
	}
	resCh := e.imgGroup.DoChan(key, func() (any, error) {
		if _, err := os.Stat(readyFile); err == nil {
			return rootfsDir, nil
		}
		// Detach cancellation so one canceled action never aborts a shared OCI
		// image pull for concurrent actions waiting on the same container image.
		pullCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()

		tmpDir := imgDir + ".tmp-" + newExecID()
		tmpRoot := filepath.Join(tmpDir, "rootfs")
		if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
			return "", err
		}
		if err := baseimage.PullOCI(pullCtx, imageRef, arch, tmpRoot); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", err
		}
		if err := os.WriteFile(filepath.Join(tmpDir, ".ready"), []byte(imageRef+"\n"), 0o644); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", err
		}
		if err := os.Rename(tmpDir, imgDir); err != nil {
			_ = os.RemoveAll(tmpDir)
			if _, serr := os.Stat(readyFile); serr == nil {
				return rootfsDir, nil
			}
			return "", err
		}
		return rootfsDir, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-resCh:
		if r.Err != nil {
			return "", r.Err
		}
		return r.Val.(string), nil
	}
}

const (
	materializeConcurrency   = 64
	outputUploadConcurrency  = 32
	maxMissingBlobViolations = 512
)

type fileMaterializeTask struct {
	digest       *re.Digest
	dstPath      string
	isExecutable bool
}

type materializeResult struct {
	bindMounts        []sandboxBindMount
	materializedFiles int
	release           func()
}

func (e *Executor) materializeDirectory(ctx context.Context, rootDigest *re.Digest, rootDst string) error {
	_, err := e.materializeInputRoot(ctx, rootDigest, rootDst, nil, false)
	return err
}

func (e *Executor) materializeInputRoot(
	ctx context.Context,
	rootDigest *re.Digest,
	rootDst string,
	plan *writablePlan,
	allowBindMounts bool,
) (materializeResult, error) {
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu              sync.Mutex
		firstErr        error
		missingSeen     = make(map[string]struct{})
		missingList     []string
		tasks           []fileMaterializeTask
		bindMounts      []sandboxBindMount
		releases        []func()
		smallBindMounts int
		totalBindMounts int
	)
	releaseAll := func() {
		mu.Lock()
		rels := releases
		releases = nil
		mu.Unlock()
		for _, fn := range rels {
			if fn != nil {
				fn()
			}
		}
	}
	recordMissingSubject := func(subj string) {
		if subj == "" {
			return
		}
		mu.Lock()
		if _, ok := missingSeen[subj]; !ok && len(missingList) < maxMissingBlobViolations {
			missingSeen[subj] = struct{}{}
			missingList = append(missingList, subj)
		}
		mu.Unlock()
	}
	recordMissing := func(d *re.Digest) {
		recordMissingSubject(missingBlobSubject(d))
	}
	recordErr := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}
	canReserveBindSlot := func(isLarge bool) bool {
		mu.Lock()
		defer mu.Unlock()
		if totalBindMounts >= DefaultMaxActionBindMounts {
			return false
		}
		if !isLarge && smallBindMounts >= DefaultMaxLocalSubtreeSlots {
			return false
		}
		return true
	}
	tryReserveBindSlot := func(isLarge bool) bool {
		mu.Lock()
		defer mu.Unlock()
		if totalBindMounts >= DefaultMaxActionBindMounts {
			return false
		}
		if !isLarge && smallBindMounts >= DefaultMaxLocalSubtreeSlots {
			return false
		}
		totalBindMounts++
		if !isLarge {
			smallBindMounts++
		}
		return true
	}
	recordBindMount := func(bm sandboxBindMount, relFn func()) {
		mu.Lock()
		bindMounts = append(bindMounts, bm)
		releases = append(releases, relFn)
		mu.Unlock()
	}

	// Phase 1: walk the Merkle Directory tree concurrently (fetching missing
	// Directory protos from R2 in parallel), replacing cached immutable
	// subtrees outside writable paths with empty mountpoint directories and
	// read-only bind-mount specs, creating remaining directories & symlinks,
	// and collecting file hardlink/download tasks.
	dirSem := make(chan struct{}, materializeConcurrency)
	var dirWG sync.WaitGroup
	var walkDir func(d *re.Digest, dst, rel string)
	walkDir = func(d *re.Digest, dst, rel string) {
		defer dirWG.Done()
		if mctx.Err() != nil {
			return
		}
		select {
		case <-mctx.Done():
			return
		case dirSem <- struct{}{}:
		}
		dir, err := e.cfg.CAS.GetDirectory(mctx, d)
		<-dirSem
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				recordMissing(d)
				return
			}
			recordErr(fmt.Errorf("directory %s/%d: %w", d.Hash, d.SizeBytes, err))
			return
		}
		if err := os.MkdirAll(dst, 0o755); err != nil {
			recordErr(err)
			return
		}
		if len(dir.Files) > 0 {
			local := make([]fileMaterializeTask, 0, len(dir.Files))
			for _, f := range dir.Files {
				name := f.GetName()
				if err := validateEntryName(name); err != nil {
					recordErr(err)
					return
				}
				local = append(local, fileMaterializeTask{
					digest:       f.GetDigest(),
					dstPath:      filepath.Join(dst, name),
					isExecutable: f.GetIsExecutable(),
				})
			}
			mu.Lock()
			tasks = append(tasks, local...)
			mu.Unlock()
		}
		for _, s := range dir.Symlinks {
			name := s.GetName()
			if err := validateEntryName(name); err != nil {
				recordErr(err)
				return
			}
			if err := os.Symlink(s.GetTarget(), filepath.Join(dst, name)); err != nil {
				recordErr(fmt.Errorf("materialize symlink %s: %w", name, err))
				return
			}
		}
		for _, sub := range dir.Directories {
			name := sub.GetName()
			if err := validateEntryName(name); err != nil {
				recordErr(err)
				return
			}
			childDst := filepath.Join(dst, name)
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			if allowBindMounts && e.subtrees != nil && !plan.isWritable(childRel) {
				if src, relFn, isLarge, hit := e.subtrees.LookupAndPin(sub.GetDigest()); hit {
					if tryReserveBindSlot(isLarge) {
						if err := os.MkdirAll(childDst, 0o755); err != nil {
							relFn()
							recordErr(err)
							return
						}
						recordBindMount(sandboxBindMount{Src: src, RelTarget: childRel}, relFn)
						continue
					}
					relFn()
				} else {
					stats, serr := e.cfg.CAS.GetSubtreeStats(mctx, sub.GetDigest())
					if serr == nil {
						if stats.Files >= e.subtrees.minLocalFiles {
							isLarge := stats.Files >= e.subtrees.minEROFSFiles
							if canReserveBindSlot(isLarge) {
								src, relFn, ok, aerr := e.subtrees.TryAcquire(mctx, sub.GetDigest(), stats, func(bctx context.Context, treeDst string) error {
									return e.materializeDirectory(bctx, sub.GetDigest(), treeDst)
								})
								if aerr != nil {
									var missingErr *MissingBlobsError
									if errors.As(aerr, &missingErr) {
										for _, subj := range missingErr.Subjects {
											recordMissingSubject(subj)
										}
										continue
									}
									if errors.Is(aerr, ErrNotFound) {
										recordMissing(sub.GetDigest())
										continue
									}
									recordErr(fmt.Errorf("cache subtree %s: %w", childRel, aerr))
									return
								}
								if ok {
									if tryReserveBindSlot(isLarge) {
										if err := os.MkdirAll(childDst, 0o755); err != nil {
											relFn()
											recordErr(err)
											return
										}
										recordBindMount(sandboxBindMount{Src: src, RelTarget: childRel}, relFn)
										continue
									}
									relFn()
								}
							}
						}
					} else if !errors.Is(serr, ErrNotFound) {
						// On ErrNotFound, fall through to walkDir so all
						// missing Directory & File digests are collected in one pass.
						recordErr(fmt.Errorf("inspect subtree %s: %w", childRel, serr))
						return
					}
				}
			}
			dirWG.Add(1)
			go walkDir(sub.GetDigest(), childDst, childRel)
		}
	}

	dirWG.Add(1)
	go walkDir(rootDigest, rootDst, "")
	dirWG.Wait()
	if firstErr != nil {
		releaseAll()
		return materializeResult{}, firstErr
	}
	if len(missingList) > 0 {
		releaseAll()
		sort.Strings(missingList)
		return materializeResult{}, &MissingBlobsError{Subjects: missingList}
	}
	if len(tasks) > 0 {
		// Phase 2: materialize remaining files in parallel (hardlinking L1 hits
		// and fetching cold R2 blobs concurrently through CAS singleflight).
		workers := min(len(tasks), materializeConcurrency)
		taskCh := make(chan fileMaterializeTask, workers*2)
		var fileWG sync.WaitGroup
		for range workers {
			fileWG.Add(1)
			go func() {
				defer fileWG.Done()
				for t := range taskCh {
					if mctx.Err() != nil {
						return
					}
					if err := e.cfg.CAS.LinkInput(mctx, t.digest, t.dstPath, t.isExecutable); err != nil {
						if errors.Is(err, ErrNotFound) {
							recordMissing(t.digest)
							continue
						}
						recordErr(fmt.Errorf("materialize file %s (%s/%d): %w", filepath.Base(t.dstPath), t.digest.GetHash(), t.digest.GetSizeBytes(), err))
						return
					}
				}
			}()
		}
		for _, t := range tasks {
			if mctx.Err() != nil {
				break
			}
			taskCh <- t
		}
		close(taskCh)
		fileWG.Wait()
		if firstErr != nil {
			releaseAll()
			return materializeResult{}, firstErr
		}
		if len(missingList) > 0 {
			releaseAll()
			sort.Strings(missingList)
			return materializeResult{}, &MissingBlobsError{Subjects: missingList}
		}
	}
	sort.Slice(bindMounts, func(i, j int) bool { return bindMounts[i].RelTarget < bindMounts[j].RelTarget })
	return materializeResult{
		bindMounts:        bindMounts,
		materializedFiles: len(tasks),
		release:           releaseAll,
	}, nil
}

func (e *Executor) uploadOutputs(ctx context.Context, inputRoot, hostWorkDir string, outputPaths []string, ar *re.ActionResult) ([]*pb.InlineREAPIBlob, error) {
	if len(outputPaths) == 0 {
		return nil, nil
	}
	uctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu            sync.Mutex
		firstErr      error
		inlineOutputs []*pb.InlineREAPIBlob
		inlineBytes   int64
		inlineSeen    = make(map[string]struct{})
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}

	workers := min(len(outputPaths), outputUploadConcurrency)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, relPath := range outputPaths {
		if uctx.Err() != nil {
			break
		}
		select {
		case <-uctx.Done():
			break
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(rp string) {
			defer wg.Done()
			defer func() { <-sem }()
			full, err := resolveOutputPath(inputRoot, hostWorkDir, rp)
			if err != nil {
				recordErr(err)
				return
			}
			info, err := os.Lstat(full)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return
				}
				recordErr(err)
				return
			}
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				target, err := os.Readlink(full)
				if err != nil {
					recordErr(err)
					return
				}
				mu.Lock()
				ar.OutputSymlinks = append(ar.OutputSymlinks, &re.OutputSymlink{
					Path:   rp,
					Target: target,
				})
				mu.Unlock()
			case info.Mode().IsRegular():
				var (
					d          *re.Digest
					inlineData []byte
				)
				if info.Size() <= maxInlineOutputFileBytes {
					raw, err := os.ReadFile(full)
					if err != nil {
						recordErr(fmt.Errorf("read output file %q: %w", rp, err))
						return
					}
					d, err = e.cfg.CAS.PutBytes(uctx, nil, raw)
					if err != nil {
						recordErr(fmt.Errorf("upload output file %q: %w", rp, err))
						return
					}
					if len(raw) > 0 && len(raw) <= maxInlineOutputFileBytes {
						inlineData = raw
					}
				} else {
					d, err = e.cfg.CAS.PutFile(uctx, full)
					if err != nil {
						recordErr(fmt.Errorf("upload output file %q: %w", rp, err))
						return
					}
				}
				mu.Lock()
				ar.OutputFiles = append(ar.OutputFiles, &re.OutputFile{
					Path:         rp,
					Digest:       d,
					IsExecutable: info.Mode()&0o111 != 0,
				})
				if len(inlineData) > 0 && inlineBytes+int64(len(inlineData)) <= maxInlineOutputsTotalBytes {
					if _, dup := inlineSeen[d.Hash]; !dup {
						inlineSeen[d.Hash] = struct{}{}
						inlineBytes += int64(len(inlineData))
						inlineOutputs = append(inlineOutputs, &pb.InlineREAPIBlob{
							Hash:      d.Hash,
							SizeBytes: d.SizeBytes,
							Data:      inlineData,
						})
					}
				}
				mu.Unlock()
			case info.IsDir():
				treeDigest, rootDigest, err := e.uploadDirectoryTree(uctx, full)
				if err != nil {
					recordErr(fmt.Errorf("upload output directory %q: %w", rp, err))
					return
				}
				mu.Lock()
				ar.OutputDirectories = append(ar.OutputDirectories, &re.OutputDirectory{
					Path:                rp,
					TreeDigest:          treeDigest,
					RootDirectoryDigest: rootDigest,
				})
				mu.Unlock()
			}
		}(relPath)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	sort.Slice(ar.OutputFiles, func(i, j int) bool { return ar.OutputFiles[i].Path < ar.OutputFiles[j].Path })
	sort.Slice(ar.OutputSymlinks, func(i, j int) bool { return ar.OutputSymlinks[i].Path < ar.OutputSymlinks[j].Path })
	sort.Slice(ar.OutputDirectories, func(i, j int) bool { return ar.OutputDirectories[i].Path < ar.OutputDirectories[j].Path })
	sort.Slice(inlineOutputs, func(i, j int) bool { return inlineOutputs[i].Hash < inlineOutputs[j].Hash })
	return inlineOutputs, nil
}

func (e *Executor) uploadDirectoryTree(ctx context.Context, dirPath string) (treeDigest, rootDigest *re.Digest, err error) {
	var children []*re.Directory
	var build func(p string) (*re.Directory, *re.Digest, error)
	build = func(p string) (*re.Directory, *re.Digest, error) {
		entries, err := os.ReadDir(p)
		if err != nil {
			return nil, nil, err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		dir := &re.Directory{}
		for _, ent := range entries {
			full := filepath.Join(p, ent.Name())
			info, err := os.Lstat(full)
			if err != nil {
				return nil, nil, err
			}
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				target, err := os.Readlink(full)
				if err != nil {
					return nil, nil, err
				}
				dir.Symlinks = append(dir.Symlinks, &re.SymlinkNode{Name: ent.Name(), Target: target})
			case info.Mode().IsRegular():
				d, err := e.cfg.CAS.PutFile(ctx, full)
				if err != nil {
					return nil, nil, err
				}
				dir.Files = append(dir.Files, &re.FileNode{
					Name:         ent.Name(),
					Digest:       d,
					IsExecutable: info.Mode()&0o111 != 0,
				})
			case info.IsDir():
				childDir, childDigest, err := build(full)
				if err != nil {
					return nil, nil, err
				}
				children = append(children, childDir)
				dir.Directories = append(dir.Directories, &re.DirectoryNode{
					Name:   ent.Name(),
					Digest: childDigest,
				})
			}
		}
		raw, err := proto.Marshal(dir)
		if err != nil {
			return nil, nil, err
		}
		d, err := e.cfg.CAS.PutBytes(ctx, nil, raw)
		if err != nil {
			return nil, nil, err
		}
		return dir, d, nil
	}

	rootDir, rDigest, err := build(dirPath)
	if err != nil {
		return nil, nil, err
	}
	tree := &re.Tree{
		Root:     rootDir,
		Children: children,
	}
	rawTree, err := proto.Marshal(tree)
	if err != nil {
		return nil, nil, err
	}
	tDigest, err := e.cfg.CAS.PutBytes(ctx, nil, rawTree)
	if err != nil {
		return nil, nil, err
	}
	return tDigest, rDigest, nil
}

func collectDeclaredOutputPaths(cmd *re.Command) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, p := range cmd.GetOutputPaths() {
		add(p)
	}
	for _, p := range cmd.GetOutputFiles() {
		add(p)
	}
	for _, p := range cmd.GetOutputDirectories() {
		add(p)
	}
	return out
}

func validateEntryName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid Merkle entry name %q", name)
	}
	return nil
}

// resolveOutputPath resolves a REAPI v2 output path (relative to hostWorkDir)
// and verifies it remains inside inputRoot. Upward traversal such as
// "../clang-crashreports" from working_directory "out/Release" is valid per
// REAPI v2 as long as it resolves inside inputRoot.
func resolveOutputPath(inputRoot, hostWorkDir, outRel string) (string, error) {
	if outRel == "" || strings.HasPrefix(outRel, "/") || strings.ContainsRune(outRel, '\x00') {
		return "", fmt.Errorf("output path %q must be a non-empty relative path", outRel)
	}
	full := filepath.Join(hostWorkDir, filepath.FromSlash(outRel))
	relToRoot, err := filepath.Rel(inputRoot, full)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("output path %q escapes input root", outRel)
	}
	return full, nil
}

func cleanRelPath(p string) (string, error) {
	if p == "" || p == "." {
		return "", nil
	}
	if strings.HasPrefix(p, "/") || strings.ContainsRune(p, '\x00') {
		return "", fmt.Errorf("path %q must be relative", p)
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("path %q escapes root", p)
	}
	return cleaned, nil
}

// writableDirs lists the directories an action's non-root user must own:
// inputRoot, hostWorkDir, and each directory from inputRoot down to every
// declared output (the output itself too when it is an existing directory).
// Read-only sysroot and toolchain directories stay root-owned: chowning every
// directory walked 8,000+ input entries per action. Each path is walked
// top-down and stops at the first component that is not a real directory, so
// a symlink in the input tree can never redirect a chown outside it.
func writableDirs(inputRoot, hostWorkDir string, outputs []string) []string {
	dirs := []string{inputRoot}
	seen := map[string]struct{}{inputRoot: {}}
	for _, target := range append([]string{hostWorkDir}, outputs...) {
		rel, err := filepath.Rel(inputRoot, target)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		cur := inputRoot
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			cur = filepath.Join(cur, part)
			if _, ok := seen[cur]; ok {
				continue
			}
			info, err := os.Lstat(cur)
			if err != nil || !info.IsDir() {
				break
			}
			seen[cur] = struct{}{}
			dirs = append(dirs, cur)
		}
	}
	return dirs
}

func newExecID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// sandboxRunSpec describes one action invocation passed to runActionProcess.
type sandboxRunSpec struct {
	ExecID                string
	ExecDir               string
	InputRoot             string
	WorkRel               string
	InputRootAbsolutePath string
	ContainerRootfs       string
	BindMounts            []sandboxBindMount
	Argv                  []string
	Env                   []string
	UID                   int
	GID                   int
	Slice                 string
	DisableSandbox        bool
}

type sandboxRunResult struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
}

// Helper for running an isolated direct subprocess (non-root Linux, macOS, tests).
func runDirectProcess(ctx context.Context, spec sandboxRunSpec) (sandboxRunResult, error) {
	workDir := spec.InputRoot
	if spec.WorkRel != "" {
		workDir = filepath.Join(spec.InputRoot, filepath.FromSlash(spec.WorkRel))
	}
	argv := spec.Argv
	bin := argv[0]
	// Resolve relative executable paths against workDir (standard REAPI behavior,
	// e.g. "../../third_party/llvm-build/Release+Asserts/bin/clang++").
	if strings.Contains(bin, "/") && !filepath.IsAbs(bin) {
		bin = filepath.Join(workDir, bin)
	}
	var stdout, stderr bytes.Buffer
	return runOSDirect(ctx, bin, argv, workDir, spec.Env, &stdout, &stderr)
}
