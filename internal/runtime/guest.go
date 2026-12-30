package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	"github.com/semistrict/hotbed/internal/api"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/inspect"
	"github.com/semistrict/hotbed/internal/unit"
)

// GuestResolver maps a workspace ID to a live hotbed-guestd client and handles
// VM boot/teardown lifecycle (implemented by the Firecracker + cladefsd VM
// manager in Step 3, or a test harness).
type GuestResolver interface {
	// EnsureVM boots wsID's VM unless it is up and returns its client. A VM up
	// booted otherwise than a non-zero field of boot asks (another size, or
	// not on its measurement CPUs) is stopped and booted again as asked:
	// callers ask so only of a VM nothing runs in yet.
	EnsureVM(ctx context.Context, wsID string, boot unit.VMBoot) (*guestd.Client, error)
	ClientFor(wsID string) (*guestd.Client, error)
	StopVM(ctx context.Context, wsID string) error
}

// GuestRuntime implements WorkspaceRuntime by delegating every workspace
// operation to hotbed-guestd inside the workspace's Firecracker microVM.
type GuestRuntime struct {
	vms GuestResolver
}

// NewGuestRuntime creates a VM-backed WorkspaceRuntime using vms.
func NewGuestRuntime(vms GuestResolver) *GuestRuntime {
	return &GuestRuntime{vms: vms}
}

func (g *GuestRuntime) Kind() string { return KindVM }

func (g *GuestRuntime) EnsureReady(ctx context.Context, wsID string) error {
	c, err := g.vms.EnsureVM(ctx, wsID, unit.VMBoot{})
	if err != nil {
		return err
	}
	_, err = c.WaitReady(ctx)
	return err
}

// Teardown stops wsID's VM, its guest's filesystem synced and its commands
// stopped first: StopVM does both, in one Shutdown (a second would find the
// guest powering off and fail).
func (g *GuestRuntime) Teardown(ctx context.Context, wsID string) error {
	return g.vms.StopVM(ctx, wsID)
}

// TeardownForCapture stops wsID's VM with /work ownership normalization before
// syncing filesystems so base captures never publish root-owned files under
// /work (board 16212).
func (g *GuestRuntime) TeardownForCapture(ctx context.Context, wsID string) error {
	if capStopper, ok := g.vms.(interface {
		StopVMForCapture(context.Context, string) error
	}); ok {
		return capStopper.StopVMForCapture(ctx, wsID)
	}
	return g.vms.StopVM(ctx, wsID)
}

// TeardownForDiscard stops wsID's VM immediately before its backing storage is
// deleted, skipping guest filesystem sync and graceful power-off when supported
// by the resolver.
func (g *GuestRuntime) TeardownForDiscard(ctx context.Context, wsID string) error {
	if discardStopper, ok := g.vms.(interface {
		StopVMForDiscard(context.Context, string) error
	}); ok {
		return discardStopper.StopVMForDiscard(ctx, wsID)
	}
	return g.vms.StopVM(ctx, wsID)
}

// TeardownWedged forcefully terminates a wedged VM whose hotbed-guestd stopped
// answering without waiting for guest SyncFS, while preserving the workspace's
// backing cladefs disk cell so the next run can reboot cleanly onto it.
func (g *GuestRuntime) TeardownWedged(ctx context.Context, wsID string) error {
	if noSyncStopper, ok := g.vms.(interface {
		StopVMNoSync(context.Context, string) error
	}); ok {
		return noSyncStopper.StopVMNoSync(ctx, wsID)
	}
	return g.vms.StopVM(ctx, wsID)
}

// IsVMRunning reports whether wsID currently has a live Firecracker VM process
// attached.
func (g *GuestRuntime) IsVMRunning(wsID string) bool {
	_, err := g.vms.ClientFor(wsID)
	return err == nil
}

func (g *GuestRuntime) client(ctx context.Context, wsID string) (*guestd.Client, error) {
	// Always go through EnsureVM so a tracked Firecracker VMM that exited
	// unexpectedly (e.g. systemd-oomd kill or cladefsd exit 158) is detected,
	// cleaned up, and rebooted cleanly instead of returning a dead vsock client.
	return g.vms.EnsureVM(ctx, wsID, unit.VMBoot{})
}

func (g *GuestRuntime) StartCommand(ctx context.Context, wsID string, spec CommandSpec) error {
	c, err := g.vms.EnsureVM(ctx, wsID, spec.VM)
	if err != nil {
		return err
	}
	_, err = c.StartCommand(ctx, &guestdv1.StartCommandRequest{
		Id:         spec.ID,
		Argv:       spec.Argv,
		Dir:        spec.Dir,
		Env:        spec.Env,
		User:       spec.User,
		Uid:        int32(spec.UID),
		Gid:        int32(spec.GID),
		CpuWeight:  int32(spec.CPUWeight),
		MemoryLow:  spec.MemoryLow,
		MemoryHigh: spec.MemoryHigh,
		Tty:          spec.TTY,
		TtyInput:     spec.TTYInput,
		ExpectedHead: spec.ExpectedHead,
		Repo:         spec.Repo,
	})
	return err
}

func (g *GuestRuntime) SendInput(ctx context.Context, wsID, cmdID string, data []byte) error {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return err
	}
	return mapGuestError(ctx, wsID, "sending input", c.SendInput(ctx, cmdID, data))
}

// VMExitReporter is optionally implemented by a GuestResolver that can tell
// how a workspace's Firecracker process ended (e.g. exit 158 on losing
// cladefsd, signal 9 from systemd-oomd or cladefsd letting it go).
type VMExitReporter interface {
	// VMExit reports how wsID's VM ended, or false while it runs.
	VMExit(ctx context.Context, wsID string) (unit.VMExit, bool)
}

func (g *GuestRuntime) vmExit(ctx context.Context, wsID string) (unit.VMExit, bool) {
	if r, ok := g.vms.(VMExitReporter); ok {
		// The failed guestd RPC that led here (e.g. a 3s vsock StatusMany call
		// against an OOM-killed or wedged VM) has often already consumed ctx's
		// deadline. Detach from that expired deadline with a fresh bounded
		// timeout so host-side VM status inspection still succeeds immediately
		// instead of failing with DeadlineExceeded on every poll tick (#17032).
		exitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return r.VMExit(exitCtx, wsID)
	}
	return unit.VMExit{}, false
}

func (g *GuestRuntime) StatusMany(ctx context.Context, wsID string, ids []string) (map[string]CommandStatus, error) {
	c, err := g.vms.ClientFor(wsID)
	if err == nil {
		raw, rerr := c.StatusMany(ctx, ids)
		if rerr == nil {
			out := make(map[string]CommandStatus, len(raw))
			for id, st := range raw {
				out[id] = CommandStatus{
					ID:                 st.Id,
					Running:            st.State == guestdv1.CommandState_COMMAND_STATE_RUNNING,
					Frozen:             st.State == guestdv1.CommandState_COMMAND_STATE_FROZEN,
					Exited:             st.State == guestdv1.CommandState_COMMAND_STATE_EXITED,
					ExitCode:           int(st.ExitCode),
					Signal:             int(st.Signal),
					Result:             st.Result,
					OOMKilled:          st.OomKilled,
					MainPID:            int(st.MainPid),
					Cgroup:             st.Cgroup,
					MemoryAnon:         st.MemoryAnon,
					MemoryAnonPeak:     st.MemoryAnonPeak,
					MemorySwap:         st.MemorySwap,
					MemoryPeak:         st.MemoryPeak,
					MemorySwapPeak:     st.MemorySwapPeak,
					WorkDiskTotalBytes: st.WorkDiskTotalBytes,
					WorkDiskAvailBytes: st.WorkDiskAvailBytes,
					CPUUsec:            st.CpuUsec,
				}
			}
			return out, nil
		}
		err = rerr
	}
	if len(ids) > 0 {
		// The guest cannot be asked, and its VM has ended: every command in
		// it ended with it, each with no exit of its own to report.
		if ex, ended := g.vmExit(ctx, wsID); ended {
			out := make(map[string]CommandStatus, len(ids))
			for _, id := range ids {
				out[id] = CommandStatus{ID: id, Exited: true, VMExit: &ex}
			}
			return out, nil
		}
	}
	return nil, err
}

func (g *GuestRuntime) StopCommand(ctx context.Context, wsID, cmdID string, grace time.Duration) error {
	c, err := g.vms.ClientFor(wsID)
	if err == nil {
		_, err = c.StopCommand(ctx, cmdID, grace)
		if err == nil {
			return nil
		}
	}
	if _, ended := g.vmExit(ctx, wsID); ended {
		return nil
	}
	return err
}

func (g *GuestRuntime) FreezeCommand(ctx context.Context, wsID, cmdID string) error {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return err
	}
	_, err = c.FreezeCommand(ctx, cmdID)
	return err
}

func (g *GuestRuntime) ThawCommand(ctx context.Context, wsID, cmdID string) error {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return err
	}
	_, err = c.ThawCommand(ctx, cmdID)
	return err
}

func (g *GuestRuntime) Reclaim(ctx context.Context, wsID, cmdID string, bytes int64) error {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return nil
	}
	if err := c.Reclaim(ctx, cmdID, bytes); err != nil {
		// Older guestd builds without Reclaim return Unimplemented; treat as a
		// best-effort no-op so rolling upgrades never log spurious errors.
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			return nil
		}
		return err
	}
	return nil
}

func (g *GuestRuntime) StreamLogs(ctx context.Context, wsID, cmdID string, offset int64, follow bool, dst io.Writer) (int64, error) {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return 0, err
	}
	return c.StreamLogs(ctx, cmdID, offset, follow, dst)
}

func (g *GuestRuntime) InspectCommand(ctx context.Context, wsID string, req *pb.InspectCommandRequest) (*pb.InspectCommandResponse, error) {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return nil, api.Errorf(api.CodeConflict, "workspace %s VM is not running: %v", wsID, err)
	}
	resp, err := c.InspectCommand(ctx, req)
	return resp, mapGuestError(ctx, wsID, "in-guest inspection", err)
}

func (g *GuestRuntime) TraceCommand(ctx context.Context, wsID string, req *pb.TraceCommandRequest, emit inspect.Emit) error {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return api.Errorf(api.CodeConflict, "workspace %s VM is not running: %v", wsID, err)
	}
	return mapGuestError(ctx, wsID, "in-guest tracing", c.TraceCommand(ctx, req, emit))
}

func (g *GuestRuntime) SampleCommand(ctx context.Context, wsID string, req *pb.SampleCommandRequest, emit inspect.SampleEmit) error {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return api.Errorf(api.CodeConflict, "workspace %s VM is not running: %v", wsID, err)
	}
	return mapGuestError(ctx, wsID, "in-guest sampling", c.SampleCommand(ctx, req, emit))
}

func (g *GuestRuntime) CommandProfile(ctx context.Context, wsID string, req *pb.GetProfileRequest) (*pb.CommandProfile, error) {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return nil, api.Errorf(api.CodeConflict, "workspace %s VM is not running: %v", wsID, err)
	}
	prof, err := c.CommandProfile(ctx, req)
	return prof, mapGuestError(ctx, wsID, "in-guest continuous profiling", err)
}

func (g *GuestRuntime) ForgetCommandProfile(ctx context.Context, wsID, cmdID string) error {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return nil
	}
	return c.ForgetCommandProfile(ctx, cmdID)
}

// PrewarmVM starts booting wsID's VM if it is not already running, without
// blocking on host memory pressure (NoWait). Callers invoke this best-effort
// to overlap VM startup with incoming git bundle transfer during Sync.
func (g *GuestRuntime) PrewarmVM(ctx context.Context, wsID string) error {
	if _, err := g.vms.ClientFor(wsID); err == nil {
		return nil
	}
	_, err := g.vms.EnsureVM(ctx, wsID, unit.VMBoot{NoWait: true})
	return err
}

func (g *GuestRuntime) ApplySync(ctx context.Context, wsID string, spec SyncSpec) (int, error) {
	bootStart := time.Now()
	c, err := g.client(ctx, wsID)
	if spec.Timings != nil {
		spec.Timings.VMBoot += time.Since(bootStart)
	}
	if err != nil {
		return 0, err
	}
	applyStart := time.Now()
	changed, gt, err := c.ApplySyncWithTimings(ctx, spec.Repo, spec.BundlePath, spec.Commit, spec.BaseCommit, spec.Subs, spec.Env, spec.UID, spec.GID, spec.AliasRepos...)
	if spec.Timings != nil {
		spec.Timings.GuestApply += time.Since(applyStart)
		spec.Timings.GuestStream += gt.Stream
		spec.Timings.GuestUnbundle += gt.Unbundle
		spec.Timings.GuestCheckout += gt.Checkout
		spec.Timings.GuestSubmodules += gt.Submodules
		spec.Timings.GuestDiff += gt.Diff
		spec.Timings.GuestCompact += gt.Compact
		spec.Timings.PacksBefore = gt.PacksBefore
		spec.Timings.PacksAfter = gt.PacksAfter
	}
	return changed, err
}

func (g *GuestRuntime) StartShell(ctx context.Context, wsID string, spec ShellSpec, sio unit.ShellIO) (unit.ShellHandle, error) {
	c, err := g.client(ctx, wsID)
	if err != nil {
		return nil, err
	}
	return c.StartShell(ctx, guestd.ShellOpenRequest{
		Argv: spec.Argv,
		Dir:  spec.Dir,
		Env:  spec.Env,
		User: spec.User,
		UID:  spec.UID,
		GID:  spec.GID,
	}, sio)
}

func (g *GuestRuntime) fileClient(ctx context.Context, wsID string) (*guestd.Client, error) {
	return g.vms.EnsureVM(ctx, wsID, unit.VMBoot{NoWait: true})
}

func (g *GuestRuntime) ListFiles(ctx context.Context, wsID string, repos []RepoRef) ([]*pb.FileEntry, error) {
	c, err := g.fileClient(ctx, wsID)
	if err != nil {
		return nil, err
	}
	req := make([]*guestdv1.RepoBase, len(repos))
	for i, r := range repos {
		req[i] = &guestdv1.RepoBase{Repo: r.Repo, BaseCommit: r.BaseCommit}
	}
	files, err := c.ListFiles(ctx, req)
	return files, mapGuestError(ctx, wsID, "listing files", err)
}

func (g *GuestRuntime) GetFile(ctx context.Context, wsID, repo, baseCommit, relPath string) (*pb.FileContent, error) {
	c, err := g.fileClient(ctx, wsID)
	if err != nil {
		return nil, err
	}
	fc, err := c.GetFile(ctx, repo, baseCommit, relPath)
	return fc, mapGuestError(ctx, wsID, "reading file", err)
}

func (g *GuestRuntime) DownloadFiles(ctx context.Context, wsID string, paths []string, send func(*pb.FileArchiveChunk) error) error {
	c, err := g.fileClient(ctx, wsID)
	if err != nil {
		return err
	}
	return mapGuestError(ctx, wsID, "downloading files", c.DownloadFiles(ctx, paths, send))
}

func (g *GuestRuntime) PullRepoChanges(ctx context.Context, wsID, repo string, paths []string, send func(*pb.PullRepoChangesChunk) error) error {
	c, err := g.fileClient(ctx, wsID)
	if err != nil {
		return err
	}
	return mapGuestError(ctx, wsID, "pulling repo changes", c.PullRepoChanges(ctx, repo, paths, send))
}

func (g *GuestRuntime) PutFile(ctx context.Context, wsID string, spec PutFileSpec) (*pb.PutFileResponse, error) {
	c, err := g.fileClient(ctx, wsID)
	if err != nil {
		return nil, err
	}
	resp, err := c.PutFile(ctx, &guestdv1.PutFileRequest{
		Path:         spec.Path,
		Data:         spec.Data,
		Mode:         spec.Mode,
		MkdirParents: spec.MkdirParents,
		Append:       spec.Append,
		Uid:          int32(spec.UID),
		Gid:          int32(spec.GID),
		Offset:       spec.Offset,
		RenameTo:     spec.RenameTo,
	})
	if err != nil {
		return nil, mapGuestError(ctx, wsID, "writing file", err)
	}
	return &pb.PutFileResponse{
		Path:              resp.GetPath(),
		SizeBytes:         resp.GetSizeBytes(),
		SupportsStagedPut: resp.GetSupportsStagedPut(),
	}, nil
}

func (g *GuestRuntime) DeleteFile(ctx context.Context, wsID, path string, recursive, force bool) (*pb.DeleteFileResponse, error) {
	c, err := g.fileClient(ctx, wsID)
	if err != nil {
		return nil, err
	}
	resp, err := c.DeleteFile(ctx, &guestdv1.DeleteFileRequest{
		Path:      path,
		Recursive: recursive,
		Force:     force,
	})
	if err != nil {
		return nil, mapGuestError(ctx, wsID, "deleting file", err)
	}
	return &pb.DeleteFileResponse{Path: resp.GetPath(), Deleted: resp.GetDeleted()}, nil
}

// mapGuestError translates bare Connect errors from hotbed-guestd into
// structured *api.Error values at the GuestRuntime boundary. Without this,
// raw guestd Connect errors propagate into worker RPC handlers and
// httpx/api.FromConnect, which misclassifies NotFound/InvalidArgument/
// FailedPrecondition as CodeInternal (logging false server ERRORs and
// returning HTTP 500), PermissionDenied as CodeNotAuthorized, and vsock
// Unavailable/DeadlineExceeded as CodeControllerUnreachable.
func mapGuestError(ctx context.Context, wsID, op string, err error) error {
	if err == nil {
		return nil
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		return err
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return err
	}
	for _, d := range ce.Details() {
		msg, derr := connectproto.UnmarshalErrorDetail(d)
		if derr != nil {
			continue
		}
		if info, ok := msg.(*pb.ErrorInfo); ok {
			return &api.Error{
				Code:       api.Code(info.Code),
				Message:    ce.Message(),
				Suggestion: info.Suggestion,
				Retryable:  info.Retryable,
			}
		}
	}
	switch ce.Code() {
	case connect.CodeInvalidArgument, connect.CodePermissionDenied, connect.CodeResourceExhausted:
		return api.Errorf(api.CodeInvalidArgs, "%s", ce.Message())
	case connect.CodeNotFound:
		return api.Errorf(api.CodeNotFound, "%s", ce.Message())
	case connect.CodeAlreadyExists, connect.CodeFailedPrecondition:
		return api.Errorf(api.CodeConflict, "%s", ce.Message())
	case connect.CodeUnimplemented:
		return api.Errorf(api.CodePlatformNotSupported, "VM guest agent (hotbed-guestd) does not support %s", op).
			WithSuggestion("recreate the workspace after upgrading hotbed-guestd")
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &api.Error{
			Code:      api.CodeWorkspaceFailed,
			Message:   fmt.Sprintf("workspace %s VM unavailable during %s: %s", wsID, op, ce.Message()),
			Retryable: true,
		}
	default:
		return err
	}
}

func (g *GuestRuntime) DialPort(ctx context.Context, wsID string, port uint16) (net.Conn, error) {
	c, err := g.vms.ClientFor(wsID)
	if err != nil {
		return nil, fmt.Errorf("workspace %s not running: %w", wsID, err)
	}
	return c.DialTCP(ctx, port)
}
