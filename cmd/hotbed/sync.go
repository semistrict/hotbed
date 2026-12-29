package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/reposteps"
	"google.golang.org/protobuf/proto"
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
	targets := ownWorkspaces(list.Workspaces)
	if len(targets) == 0 {
		return nil, api.Errorf(api.CodeNotFound, "session %s has no workspace", session).
			WithSuggestion("hotbed run syncs the checkout it is run in to the workspace it runs in")
	}
	// Prepare the local checkout snapshot once and overlap it with waiting for
	// the first workspace to become ready.
	prepCtx, cancelPrep := context.WithCancel(ctx)
	var prepared *preparedSync
	var prepWG sync.WaitGroup
	prepWG.Go(func() {
		prepared = prepareSync(prepCtx, repo, dir, "", 0, false)
	})
	defer func() {
		cancelPrep()
		prepWG.Wait()
	}()
	for _, ws := range targets {
		w, err := c.reach(d, ws.NodeId)
		if err != nil {
			return nil, err
		}
		if ws, err = waitReady(ctx, w, ws, d.stderr); err != nil {
			return nil, err
		}
		prepWG.Wait()
		res, err := syncToPrepared(ctx, w, ws, repo, dir, nil, prepared)
		if err != nil {
			return nil, err
		}
		saySetup(res, ws, d.stderr)
		out.Synced = append(out.Synced, res)
	}
	return out, nil
}

const syncChunk = 256 << 10

// syncR2Threshold is the payload size above which sendSync stages the bundle
// via R2 multipart upload (/sync-bundles/{id}) instead of streaming it in a
// single HTTP POST, avoiding Cloudflare Workers' 100 MiB request body limit
// (board #17332). Vars so tests can override them.
var (
	syncR2Threshold int64 = 50 << 20
	syncR2PartSize  int64 = 32 << 20
)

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

// preparedSync holds the local checkout snapshot, setup steps, and optional
// anchor commit so callers can prepare them concurrently with remote placement
// and reuse them across multiple workspaces or placement retries.
type preparedSync struct {
	snap        gitops.Snap
	steps       []*pb.Step
	anchor      string
	anchorTime  int64
	anchorKnown bool
	err         error
}

func prepareSync(ctx context.Context, repo, dir, anchor string, anchorTime int64, anchorKnown bool) *preparedSync {
	snap, err := gitops.Snapshot(ctx, dir)
	if err != nil {
		return &preparedSync{err: err}
	}
	files, err := reposteps.FromTree(ctx, gitops.Git{Dir: snap.Root}, snap.Tree)
	if err != nil {
		return &preparedSync{err: err}
	}
	steps, err := reposteps.Steps(repo, files)
	if err != nil {
		return &preparedSync{err: err}
	}
	return &preparedSync{
		snap:        snap,
		steps:       steps,
		anchor:      anchor,
		anchorTime:  anchorTime,
		anchorKnown: anchorKnown,
	}
}

// syncSaying syncs dir, a checkout of repo, to ws, saying what it sent and
// what steps it started, and, if wait, waits for those steps: it returns ws
// as it is then.
func syncSaying(ctx context.Context, w workerClients, ws *pb.Workspace, repo, dir string, setup *pb.Placement, wait bool, stderr io.Writer) (*pb.Workspace, error) {
	return syncSayingPrepared(ctx, w, ws, repo, dir, setup, wait, stderr, nil)
}

func syncSayingPrepared(ctx context.Context, w workerClients, ws *pb.Workspace, repo, dir string, setup *pb.Placement, wait bool, stderr io.Writer, prepared *preparedSync) (*pb.Workspace, error) {
	outWS, _, err := syncSayingPreparedWithHead(ctx, w, ws, repo, dir, setup, wait, stderr, prepared)
	return outWS, err
}

func syncSayingPreparedWithHead(ctx context.Context, w workerClients, ws *pb.Workspace, repo, dir string, setup *pb.Placement, wait bool, stderr io.Writer, prepared *preparedSync) (*pb.Workspace, string, error) {
	res, err := syncToPrepared(ctx, w, ws, repo, dir, setup, prepared)
	if err != nil {
		return nil, "", err
	}
	syncedHead := res.GetHead()
	if !res.Skipped {
		fmt.Fprintf(stderr, "hotbed: synced %d changed files (%s) from %s\n", res.FilesChanged, formatBytes(res.BundleBytes), dir)
	}
	saySetup(res, ws, stderr)
	if !wait || res.SetupCommand == "" {
		return ws, syncedHead, nil
	}
	startupPhase(stderr, "waiting for setup %s in workspace %s", res.SetupCommand, ws.Id)
	now, err := w.calls.GetWorkspace(ctx, &pb.GetWorkspaceRequest{Id: ws.Id})
	if err != nil {
		return nil, syncedHead, err
	}
	now.Node = cmp.Or(now.Node, ws.Node)
	readyWS, err := waitReady(ctx, w, now, stderr)
	if err != nil {
		return readyWS, syncedHead, err
	}
	if err := checkSetupCompleted(ctx, w, readyWS, res.SetupCommand); err != nil {
		return readyWS, syncedHead, err
	}
	return readyWS, syncedHead, nil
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
		WithSuggestion(fmt.Sprintf("release workspace %s (hotbed workspace release -w %s) and retry so hotbed can place a fresh workspace on an available node", ws.GetId(), ws.GetId()))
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
func syncTo(ctx context.Context, w workerClients, ws *pb.Workspace, repo, dir string, setup *pb.Placement) (*pb.SyncResponse, error) {
	return syncToPrepared(ctx, w, ws, repo, dir, setup, nil)
}

func syncToPrepared(ctx context.Context, w workerClients, ws *pb.Workspace, repo, dir string, setup *pb.Placement, prepared *preparedSync) (*pb.SyncResponse, error) {
	i := slices.IndexFunc(ws.Repos, func(r *pb.WorkspaceRepo) bool { return r.Repo == repo })
	if i < 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "workspace %s of project %s has no checkout of %s", ws.Id, ws.Project, repo).
			WithSuggestion("hotbed project ls shows each project's repos")
	}
	r := ws.Repos[i]
	var (
		snap        gitops.Snap
		steps       []*pb.Step
		anchor      string
		anchorTime  int64
		anchorKnown bool
		err         error
	)
	if prepared != nil {
		if prepared.err != nil {
			return nil, prepared.err
		}
		snap = prepared.snap
		steps = prepared.steps
		anchor = prepared.anchor
		anchorTime = prepared.anchorTime
		anchorKnown = prepared.anchorKnown
	} else {
		startupPhase(w.stderr, "snapshotting the local Git checkout for %s", repo)
		snap, err = gitops.Snapshot(ctx, dir)
		if err != nil {
			return nil, err
		}
		// The steps the tree carries go with it: the workspace runs those it lacks.
		startupPhase(w.stderr, "reading setup steps for %s", repo)
		files, err := reposteps.FromTree(ctx, gitops.Git{Dir: snap.Root}, snap.Tree)
		if err != nil {
			return nil, err
		}
		steps, err = reposteps.Steps(repo, files)
		if err != nil {
			return nil, err
		}
	}
	header := &pb.SyncHeader{
		WorkspaceId:    ws.Id,
		Tree:           snap.Tree,
		Repo:           repo,
		Dir:            dir,
		Steps:          steps,
		SetupPlacement: setup,
		RepoFiles:      cachedRepoFingerprint(ctx, w.cache, snap.Root, snap.Tree),
		Dirty:          snap.Dirty(),
	}
	if snap.Tree == r.Tree {
		if len(steps) == 0 {
			return &pb.SyncResponse{WorkspaceId: ws.Id, Head: r.Head, Tree: r.Tree, FilesChanged: r.FilesChanged, Skipped: true}, nil
		}
		// The workspace has the tree, but maybe not all its steps (ones that
		// were interrupted there): the steps go alone, without a bundle,
		// unless its tree changed since it said.
		header.StepsOnly = true
		res, err := sendSync(ctx, w, header, nil)
		if api.CodeOf(err) != api.CodeConflict {
			return res, err
		}
	}
	// Reuse the anchor commit if already computed before placement; otherwise
	// query it concurrently with BundleForSyncWithExtraObjects to keep it off
	// the sync critical path.
	var anchorWG sync.WaitGroup
	if !anchorKnown {
		anchorWG.Go(func() {
			anchor, anchorTime = gitops.AnchorCommit(ctx, dir)
		})
	}
	header.HydrateMissingObjects = true
	const maxHydrateAttempts = 3
	var missingOIDs []string
	seenMissing := map[string]struct{}{}
	for attempt := 0; attempt < maxHydrateAttempts; attempt++ {
		var bundle bytes.Buffer
		if attempt == 0 {
			startupPhase(w.stderr, "building the local Git bundle for %s", repo)
		} else if w.stderr != nil {
			fmt.Fprintf(w.stderr, "hotbed: hydrating %d missing git object(s) in %s (%s)...\n", len(missingOIDs), ws.Id, repo)
		}
		br, err := gitops.BundleForSyncWithExtraObjects(ctx, snap, r.BaseCommit, r.Head, missingOIDs, &bundle)
		if attempt == 0 {
			anchorWG.Wait()
		}
		if err != nil {
			return nil, err
		}
		header.StepsOnly = false
		header.Commit = br.Commit
		header.AnchorCommit = anchor
		header.AnchorCommitTime = anchorTime
		header.HasAnchor = br.HasAnchor
		header.Submodules = nil
		// The submodules' bundles go first, each its size long, then the repo's.
		var payload [][]byte
		for _, s := range br.Subs {
			header.Submodules = append(header.Submodules, &pb.SyncSubmodule{Path: s.Path, Commit: s.Commit, BundleBytes: int64(len(s.Data))})
			payload = append(payload, s.Data)
		}
		payload = append(payload, bundle.Bytes())
		res, err := sendSync(ctx, w, header, payload)
		if err != nil || len(res.GetMissingObjects()) == 0 {
			return res, err
		}
		for _, oid := range res.GetMissingObjects() {
			if _, ok := seenMissing[oid]; !ok {
				seenMissing[oid] = struct{}{}
				missingOIDs = append(missingOIDs, oid)
			}
		}
		if attempt+1 == maxHydrateAttempts {
			return nil, api.Errorf(api.CodeSyncRefused, "workspace %s still missing %d git object(s) after hydration", ws.Id, len(res.GetMissingObjects()))
		}
	}
	return nil, api.Errorf(api.CodeInternal, "sync hydration loop terminated unexpectedly")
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
	startupPhase(w.stderr, "") // Transfer progress below includes the payload size.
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
	sendHeader := header
	sendPayload := payload
	if totalBytes > syncR2Threshold && !w.direct && w.stageSync != nil {
		bundleID, supported, err := w.stageSync(ctx, payload)
		if err != nil {
			return nil, err
		}
		if supported && bundleID != "" {
			cloned := proto.Clone(header).(*pb.SyncHeader)
			cloned.R2BundleId = bundleID
			sendHeader = cloned
			sendPayload = nil
		}
	}
	var since time.Time
	var noticed bool
	for {
		res, err := sendSyncOnce(ctx, w.stream, sendHeader, sendPayload)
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

type stagedPart struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
}

// stageSyncBundleMultipart uploads payload via /sync-bundles/{id} R2 multipart
// upload in syncR2PartSize parts. Returns supported=false when the controller
// does not expose /sync-bundles/ (404) or has no R2 bucket configured (503).
func stageSyncBundleMultipart(
	ctx context.Context,
	hc *http.Client,
	baseURL string,
	authorize func(http.Header) error,
	payload [][]byte,
) (string, bool, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	var rawID [12]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return "", false, fmt.Errorf("generate sync bundle id: %w", err)
	}
	bundleID := "sync-" + hex.EncodeToString(rawID[:])
	endpoint := strings.TrimRight(baseURL, "/") + "/sync-bundles/" + url.PathEscape(bundleID)

	// 1. Start multipart upload.
	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"?uploads", nil)
	if err != nil {
		return "", false, err
	}
	if authorize != nil {
		if err := authorize(startReq.Header); err != nil {
			return "", false, err
		}
	}
	startResp, err := hc.Do(startReq)
	if err != nil {
		return "", false, fmt.Errorf("start staged sync upload: %w", err)
	}
	startBody, _ := io.ReadAll(startResp.Body)
	startResp.Body.Close()
	if startResp.StatusCode == http.StatusNotFound || startResp.StatusCode == http.StatusServiceUnavailable {
		return "", false, nil
	}
	if startResp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("start staged sync upload: HTTP %d: %s", startResp.StatusCode, strings.TrimSpace(string(startBody)))
	}
	var startOut struct {
		UploadID string `json:"uploadId"`
	}
	if err := json.Unmarshal(startBody, &startOut); err != nil || startOut.UploadID == "" {
		return "", false, fmt.Errorf("start staged sync upload: invalid response %q", strings.TrimSpace(string(startBody)))
	}

	abortUpload := func() {
		abortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(abortCtx, http.MethodDelete, endpoint+"?uploadId="+url.QueryEscape(startOut.UploadID), nil)
		if err != nil {
			return
		}
		if authorize != nil {
			_ = authorize(req.Header)
		}
		if resp, err := hc.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}

	// 2. Upload parts in syncR2PartSize slices.
	partSize := syncR2PartSize
	if partSize <= 0 {
		partSize = 32 << 20
	}
	readers := make([]io.Reader, 0, len(payload))
	for _, b := range payload {
		if len(b) > 0 {
			readers = append(readers, bytes.NewReader(b))
		}
	}
	joined := io.MultiReader(readers...)
	var parts []stagedPart
	buf := make([]byte, partSize)
	for partNum := 1; ; partNum++ {
		n, rerr := io.ReadFull(joined, buf)
		if n > 0 {
			partURL := fmt.Sprintf("%s?uploadId=%s&partNumber=%d", endpoint, url.QueryEscape(startOut.UploadID), partNum)
			putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, bytes.NewReader(buf[:n]))
			if err != nil {
				abortUpload()
				return "", false, err
			}
			putReq.ContentLength = int64(n)
			putReq.Header.Set("Content-Type", "application/octet-stream")
			if authorize != nil {
				if err := authorize(putReq.Header); err != nil {
					abortUpload()
					return "", false, err
				}
			}
			putResp, err := hc.Do(putReq)
			if err != nil {
				abortUpload()
				return "", false, fmt.Errorf("upload sync part %d: %w", partNum, err)
			}
			putBody, _ := io.ReadAll(putResp.Body)
			putResp.Body.Close()
			if putResp.StatusCode != http.StatusOK {
				abortUpload()
				return "", false, fmt.Errorf("upload sync part %d: HTTP %d: %s", partNum, putResp.StatusCode, strings.TrimSpace(string(putBody)))
			}
			var partOut stagedPart
			if err := json.Unmarshal(putBody, &partOut); err != nil || partOut.ETag == "" {
				abortUpload()
				return "", false, fmt.Errorf("upload sync part %d: invalid response %q", partNum, strings.TrimSpace(string(putBody)))
			}
			parts = append(parts, partOut)
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			abortUpload()
			return "", false, rerr
		}
	}

	// 3. Complete multipart upload.
	completeBody, err := json.Marshal(struct {
		Parts []stagedPart `json:"parts"`
	}{Parts: parts})
	if err != nil {
		abortUpload()
		return "", false, err
	}
	completeReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"?uploadId="+url.QueryEscape(startOut.UploadID), bytes.NewReader(completeBody))
	if err != nil {
		abortUpload()
		return "", false, err
	}
	completeReq.Header.Set("Content-Type", "application/json")
	if authorize != nil {
		if err := authorize(completeReq.Header); err != nil {
			abortUpload()
			return "", false, err
		}
	}
	completeResp, err := hc.Do(completeReq)
	if err != nil {
		abortUpload()
		return "", false, fmt.Errorf("complete staged sync upload: %w", err)
	}
	compRespBody, _ := io.ReadAll(completeResp.Body)
	completeResp.Body.Close()
	if completeResp.StatusCode != http.StatusOK {
		abortUpload()
		return "", false, fmt.Errorf("complete staged sync upload: HTTP %d: %s", completeResp.StatusCode, strings.TrimSpace(string(compRespBody)))
	}
	return bundleID, true, nil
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
