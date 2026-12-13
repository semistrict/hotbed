package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/reposteps"
)

type syncCmd struct {
	controllerClient
	sessionFlag
	repoFlag
	Dir string `type:"path" help:"The checkout to send (default: the one this is run in)."`
}

type syncResult struct {
	Synced []*pb.SyncResponse `json:"synced"`
}

// Exec sends the checkout to every workspace the session has but throwaway
// ones, into its checkout of the repo: what is synced is what each of them
// holds.
func (c *syncCmd) Exec(ctx context.Context, d deps) (any, error) {
	session, err := c.sessionFlag.resolve(ctx, d)
	if err != nil {
		return nil, err
	}
	repo, err := c.resolveRepo(ctx, d, session, c.Repo, c.Dir)
	if err != nil {
		return nil, err
	}
	dir := c.Dir
	if dir == "" {
		if dir, err = c.checkoutOf(ctx, d, session, c.Repo, repo); err != nil {
			return nil, err
		}
	}
	if dir == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "this is no checkout of %s", repo).WithSuggestion("run it in a checkout of the repo, or pass --dir CHECKOUT")
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	list, err := cl.workspaces.ListWorkspaces(ctx, &pb.ListWorkspacesRequest{SessionId: session})
	if err != nil {
		return nil, err
	}
	out := syncResult{Synced: []*pb.SyncResponse{}}
	for _, ws := range ownWorkspaces(list.Workspaces) {
		w, err := c.reach(d, ws.NodeId)
		if err != nil {
			return nil, err
		}
		if ws, err = waitReady(ctx, w, ws, d.stderr); err != nil {
			return nil, err
		}
		res, err := syncTo(ctx, w, ws, repo, dir)
		if err != nil {
			return nil, err
		}
		saySetup(res, ws, d.stderr)
		out.Synced = append(out.Synced, res)
	}
	if len(out.Synced) == 0 {
		return nil, api.Errorf(api.CodeNotFound, "session %s has no workspace", session).
			WithSuggestion("hotbed run syncs the checkout it is run in to the workspace it runs in")
	}
	return out, nil
}

const syncChunk = 256 << 10

// setupCancelledError is returned by syncSaying when the workspace's setup
// command was cancelled (for example after waiting on node pressure) so callers
// refuse to proceed without setup and may reschedule an unstarted workspace.
type setupCancelledError struct {
	workspaceID string
	node        string
	commandID   string
	reason      string
	apiErr      error
}

func (e *setupCancelledError) Error() string { return e.apiErr.Error() }
func (e *setupCancelledError) Unwrap() error { return e.apiErr }

// syncSaying syncs dir, a checkout of repo, to ws, saying what it sent and
// what steps it started, and, if wait, waits for those steps: it returns ws
// as it is then.
func syncSaying(ctx context.Context, w workerClients, ws *pb.Workspace, repo, dir string, wait bool, stderr io.Writer) (*pb.Workspace, error) {
	res, err := syncTo(ctx, w, ws, repo, dir)
	if err != nil {
		return nil, err
	}
	if !res.Skipped {
		fmt.Fprintf(stderr, "hotbed: synced %d changed files (%s) from %s\n", res.FilesChanged, formatBytes(res.BundleBytes), dir)
	}
	saySetup(res, ws, stderr)
	if !wait || res.SetupCommand == "" {
		return ws, nil
	}
	now, err := w.calls.GetWorkspace(ctx, &pb.GetWorkspaceRequest{Id: ws.Id})
	if err != nil {
		return nil, err
	}
	now.Node = cmp.Or(now.Node, ws.Node)
	readyWS, err := waitReady(ctx, w, now, stderr)
	if err != nil {
		return readyWS, err
	}
	if err := checkSetupCompleted(ctx, w, readyWS, res.SetupCommand); err != nil {
		return readyWS, err
	}
	return readyWS, nil
}

// checkSetupCompleted verifies that setupCmd did not end cancelled (e.g.
// dropped after maxQueueWait on a saturated node) so callers never silently
// run commands without workspace setup.
func checkSetupCompleted(ctx context.Context, w workerClients, ws *pb.Workspace, setupCmd string) error {
	if setupCmd == "" {
		return nil
	}
	cmd, err := w.calls.GetCommand(ctx, &pb.GetCommandRequest{Id: setupCmd})
	if err != nil || cmd.GetState() != pb.CommandState_COMMAND_STATE_CANCELLED {
		return nil
	}
	reason := cmp.Or(cmd.GetReason(), "setup command was cancelled")
	apiErr := api.Errorf(api.CodeNodesBusy, "workspace %s setup %s was cancelled before finishing (%s); refusing to run without setup", ws.GetId(), setupCmd, reason).
		WithSuggestion(fmt.Sprintf("release workspace %s (hotbed workspace rm %s) and retry so hotbed can place a fresh workspace on an available node", ws.GetId(), ws.GetId()))
	return &setupCancelledError{
		workspaceID: ws.GetId(),
		node:        ws.GetNode(),
		commandID:   setupCmd,
		reason:      reason,
		apiErr:      apiErr,
	}
}

// saySetup says what a sync did about the steps it carried.
func saySetup(res *pb.SyncResponse, ws *pb.Workspace, stderr io.Writer) {
	if res.SetupCommand != "" {
		fmt.Fprintf(stderr, "hotbed: %s runs the setup steps the sync brought as command %s (hotbed logs %s)\n", ws.Id, res.SetupCommand, res.SetupCommand)
	}
	if len(res.StepsWaiting) > 0 {
		fmt.Fprintf(stderr, "hotbed: warning: %s lacks setup steps %s, which wait while a command or shell runs in it; the next sync once it is idle runs them\n", ws.Id, strings.Join(res.StepsWaiting, ", "))
	}
}

// syncTo sends the state of dir, a checkout of repo, to the workspace's
// checkout of it, with the setup steps it carries, unless that already has
// exactly this tree.
func syncTo(ctx context.Context, w workerClients, ws *pb.Workspace, repo, dir string) (*pb.SyncResponse, error) {
	i := slices.IndexFunc(ws.Repos, func(r *pb.WorkspaceRepo) bool { return r.Repo == repo })
	if i < 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "workspace %s of project %s has no checkout of %s", ws.Id, ws.Project, repo).
			WithSuggestion("hotbed project ls shows each project's repos")
	}
	r := ws.Repos[i]
	snap, err := gitops.Snapshot(ctx, dir)
	if err != nil {
		return nil, err
	}
	// The steps the tree carries go with it: the workspace runs those it lacks.
	files, err := reposteps.FromTree(ctx, gitops.Git{Dir: snap.Root}, snap.Tree)
	if err != nil {
		return nil, err
	}
	steps, err := reposteps.Steps(repo, files)
	if err != nil {
		return nil, err
	}
	if snap.Tree == r.Tree {
		if len(steps) == 0 {
			return &pb.SyncResponse{WorkspaceId: ws.Id, Head: r.Head, Tree: r.Tree, FilesChanged: r.FilesChanged, Skipped: true}, nil
		}
		// The workspace has the tree, but maybe not all its steps (ones that
		// were interrupted there): the steps go alone, without a bundle,
		// unless its tree changed since it said.
		res, err := sendSync(ctx, w, &pb.SyncHeader{WorkspaceId: ws.Id, Tree: snap.Tree, Repo: repo, Dir: dir, Steps: steps, StepsOnly: true}, nil)
		if api.CodeOf(err) != api.CodeConflict {
			return res, err
		}
	}
	var bundle bytes.Buffer
	anchorCommit, anchorTime := gitops.AnchorCommit(ctx, dir)
	br, err := gitops.BundleForSync(ctx, snap, r.BaseCommit, &bundle)
	if err != nil {
		return nil, err
	}
	header := &pb.SyncHeader{
		WorkspaceId:      ws.Id,
		Commit:           br.Commit,
		Tree:             snap.Tree,
		Repo:             repo,
		Dir:              dir,
		AnchorCommit:     anchorCommit,
		AnchorCommitTime: anchorTime,
		HasAnchor:        br.HasAnchor,
		Steps:            steps,
	}
	// The submodules' bundles go first, each its size long, then the repo's.
	var payload [][]byte
	for _, s := range br.Subs {
		header.Submodules = append(header.Submodules, &pb.SyncSubmodule{Path: s.Path, Commit: s.Commit, BundleBytes: int64(len(s.Data))})
		payload = append(payload, s.Data)
	}
	payload = append(payload, bundle.Bytes())
	return sendSync(ctx, w, header, payload)
}

var (
	syncProgressInitial = 5 * time.Second
	syncProgressEvery   = 15 * time.Second
)

// sendSync streams a sync: its header, then each of payload's bundles.
// Because api.RideOut skips client-streaming RPCs and Sync is idempotent
// (re-sending an already-applied tree hits Skipped: true on the worker),
// sendSync retries retryable transport/controller/worker-unreachable failures
// for up to w.rideOut after recycling the streaming transport.
func sendSync(ctx context.Context, w workerClients, header *pb.SyncHeader, payload [][]byte) (*pb.SyncResponse, error) {
	var totalBytes int64
	for _, b := range payload {
		totalBytes += int64(len(b))
	}
	var stderrMu sync.Mutex
	if w.stderr != nil {
		done := make(chan struct{})
		started := time.Now()
		var progress sync.WaitGroup
		progress.Go(func() {
			timer := time.NewTimer(syncProgressInitial)
			defer timer.Stop()
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case <-timer.C:
					elapsed := time.Since(started).Round(time.Second)
					stderrMu.Lock()
					if totalBytes > 0 {
						fmt.Fprintf(w.stderr, "hotbed: syncing %s to %s (%s, %s)...\n", header.GetRepo(), header.GetWorkspaceId(), formatBytes(totalBytes), elapsed)
					} else {
						fmt.Fprintf(w.stderr, "hotbed: syncing %s to %s (%s)...\n", header.GetRepo(), header.GetWorkspaceId(), elapsed)
					}
					stderrMu.Unlock()
					timer.Reset(syncProgressEvery)
				}
			}
		})
		// Return ownership of stderr only after any in-flight write has
		// finished. The caller may immediately write to the same buffer.
		defer func() {
			close(done)
			progress.Wait()
		}()
	}
	var since time.Time
	var noticed bool
	for {
		res, err := sendSyncOnce(ctx, w.stream, header, payload)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil || w.rideOut <= 0 {
			return nil, err
		}
		ae := api.FromConnect(err)
		if !ae.Retryable || (ae.Code != api.CodeControllerUnreachable && ae.Code != api.CodeWorkerUnreachable) {
			return nil, err
		}
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since) > w.rideOut {
			return nil, err
		}
		if !noticed {
			if w.stderr != nil {
				stderrMu.Lock()
				fmt.Fprintf(w.stderr, "hotbed: syncing %s to %s hit %s; retrying\n", header.GetRepo(), header.GetWorkspaceId(), ae.Message)
				stderrMu.Unlock()
			}
			noticed = true
		}
		if w.resetStream != nil {
			w.resetStream()
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Second):
		}
	}
}

func sendSyncOnce(ctx context.Context, streamClient hotbedv1connect.WorkspaceServiceClient, header *pb.SyncHeader, payload [][]byte) (*pb.SyncResponse, error) {
	stream, err := streamClient.Sync(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&pb.SyncRequest{Msg: &pb.SyncRequest_Header{Header: header}}); err != nil {
		_, cerr := stream.CloseAndReceive()
		return nil, errors.Join(err, cerr)
	}
send:
	for _, b := range payload {
		for len(b) > 0 {
			n := min(len(b), syncChunk)
			if err := stream.Send(&pb.SyncRequest{Msg: &pb.SyncRequest_Chunk{Chunk: b[:n]}}); err != nil {
				break send // the server failed; CloseAndReceive says why
			}
			b = b[n:]
		}
	}
	return stream.CloseAndReceive()
}
