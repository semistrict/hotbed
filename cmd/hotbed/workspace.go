package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/filearchive"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// snapshotRPCTimeout and migrateRPCTimeout bound long-running workspace RPCs
// over d.stream (no short 35s ResponseHeaderTimeout / 60s Client.Timeout),
// exceeding the controller's SNAPSHOT_RPC_TIMEOUT_MS (10m) and the timeouts of
// a move's steps together (cf-controller's workspace-move.ts) so what copies a
// lot completes without hitting http2: timeout awaiting response headers (#19597).
var (
	snapshotRPCTimeout = 11 * time.Minute
	migrateRPCTimeout  = 30 * time.Minute
)

func (f workspaceOfSession) longControllerClient(ctx context.Context, d deps, timeout time.Duration) (context.Context, context.CancelFunc, clients, error) {
	cl, err := f.clients(d.stream)
	if err != nil {
		return nil, func() {}, clients{}, err
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	return lctx, cancel, cl, nil
}

type workspaceCmd struct {
	Ls           workspaceLsCmd           `cmd:"" aliases:"list" help:"List a session's workspaces, or every session's."`
	Show         workspaceShowCmd         `cmd:"" aliases:"get" help:"Show a session's workspace, as its worker has it now."`
	Files        workspaceFilesCmd        `cmd:"" help:"List the files of every repo in a session's workspace (each path starts with its repo), and how each differs from its base."`
	File         workspaceFileCmd         `cmd:"" help:"Print a file in a session's workspace, by its path below /work (hotbed/go.mod), with the lines it changed against its base."`
	Put          workspacePutCmd          `cmd:"" aliases:"upload" help:"Write a file or upload a local file or directory into a live workspace, by its path below /work or absolute."`
	Rm           workspaceRmCmd           `cmd:"" help:"Delete a file or directory in a live workspace, by its path below /work or absolute."`
	Download     workspaceDownloadCmd     `cmd:"" help:"Copy files and directories out of a session's workspace into a local directory, any size, byte for byte, with their modes and symlinks."`
	Snapshot     workspaceSnapshotCmd     `cmd:"" help:"Create a durable CladeFS snapshot of a workspace that survives workspace release and session end."`
	Snapshots    workspaceSnapshotsCmd    `cmd:"" aliases:"snapshot-ls" help:"List durable workspace snapshots."`
	SnapshotShow workspaceSnapshotShowCmd `cmd:"" name:"snapshot-show" aliases:"snapshot-get" help:"Show one durable workspace snapshot."`
	SnapshotRm   workspaceSnapshotRmCmd   `cmd:"" name:"snapshot-rm" help:"Delete a durable workspace snapshot and its backing CladeFS cell."`
	Capture      workspaceCaptureCmd      `cmd:"" help:"Capture a workspace's CladeFS disk (including /work/.hotbed compiler caches and build outputs) as the project's new shared warm base."`
	Captures     workspaceCapturesCmd     `cmd:"" help:"List in-progress or interrupted resumable workspace captures (--capture-base)."`
	CaptureRm    workspaceCaptureRmCmd    `cmd:"" name:"capture-rm" help:"Discard a resumable workspace capture and delete its backing CladeFS cell."`
	Migrate      workspaceMigrateCmd      `cmd:"" help:"Live-migrate a workspace (including its running VM, jobs, and sandboxes) to another compatible node."`
	Release      workspaceReleaseCmd      `cmd:"" help:"Release a session's workspace: stop its commands and delete it. The session goes on; its next run gets a new one."`
}

type workspaceLsCmd struct {
	controllerClient
	sessionFlag
	Project     string `short:"p" help:"Every live workspace in this project."`
	All         bool   `short:"a" help:"Every session's workspaces."`
	AllProjects bool   `name:"all-projects" hidden:"" help:"Alias for --all."`
}

func (c *workspaceLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	var session string
	if !c.All && !c.AllProjects && c.Project == "" {
		var err error
		if session, err = c.sessionFlag.resolve(ctx, d); err != nil {
			return nil, err
		}
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.workspaces.ListWorkspaces(ctx, &pb.ListWorkspacesRequest{SessionId: session, Project: c.Project})
}

// workspaceOfSession is the flags that name a session's workspace.
type workspaceOfSession struct {
	controllerClient
	sessionFlag
	Node      string `help:"The workspace on this node (host name), when the session has some on several."`
	Workspace string `short:"w" help:"This workspace, by its ID (hotbed workspace ls --all lists them), whatever session holds it."`
}

// locate finds the workspace the flags name, and its worker.
func (f workspaceOfSession) locate(ctx context.Context, d deps) (*pb.Workspace, workerClients, error) {
	if f.Workspace != "" {
		cl, err := f.clients(d.http)
		if err != nil {
			return nil, workerClients{}, err
		}
		ws, err := cl.workspaces.GetWorkspace(ctx, &pb.GetWorkspaceRequest{Id: f.Workspace})
		if err != nil {
			return nil, workerClients{}, err
		}
		return f.controllerClient.onWorker(ctx, d, ws)
	}
	session, err := f.sessionFlag.resolve(ctx, d)
	if err != nil {
		return nil, workerClients{}, err
	}
	return f.controllerClient.locate(ctx, d, session, f.Node)
}

// locateRecent resolves -w when set, otherwise picks the session's most
// recently active ready workspace when multiple workspaces exist.
func (f workspaceOfSession) locateRecent(ctx context.Context, d deps) (*pb.Workspace, workerClients, error) {
	if f.Workspace != "" {
		return f.locate(ctx, d)
	}
	session, err := f.sessionFlag.resolve(ctx, d)
	if err != nil {
		return nil, workerClients{}, err
	}
	return f.controllerClient.locateRecent(ctx, d, session, f.Node)
}

// resolveWorkspaceRelPath qualifies a repo-relative path (such as
// "apps/web/src/foo.ts") with "<repo>/" when it does not already begin with a
// repo name in ws.Repos and either the caller is inside a checkout of one of
// ws.Repos or ws holds a single repo. Absolute paths and already-qualified
// "<repo>/..." paths are returned unchanged.
func (f workspaceOfSession) resolveWorkspaceRelPath(ctx context.Context, d deps, ws *pb.Workspace, raw string) string {
	if raw == "" || path.IsAbs(raw) || len(ws.GetRepos()) == 0 {
		return raw
	}
	clean := path.Clean(strings.TrimPrefix(filepath.ToSlash(raw), "./"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return raw
	}
	firstSeg, _, _ := strings.Cut(clean, "/")
	for _, r := range ws.Repos {
		if r.Repo == firstSeg {
			return raw
		}
	}
	// Try matching the current checkout's repo name against ws.Repos.
	if session, err := f.sessionFlag.resolve(ctx, d); err == nil {
		if in, err := d.inCheckout(ctx); err == nil && in {
			if repo, err := f.resolveRepo(ctx, d, session, "", ""); err == nil && repo != "" {
				for _, r := range ws.Repos {
					if r.Repo == repo {
						return repo + "/" + clean
					}
				}
			}
		}
	}
	if len(ws.Repos) == 1 {
		return ws.Repos[0].Repo + "/" + clean
	}
	return raw
}

type workspaceShowCmd struct{ workspaceOfSession }

func (c *workspaceShowCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, _, err := c.locate(ctx, d)
	return ws, err
}

type workspaceFilesCmd struct{ workspaceOfSession }

func (c *workspaceFilesCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, w, err := c.locateRecent(ctx, d)
	if err != nil {
		return nil, err
	}
	fctx, cancel, client := w.fileClient(ctx)
	defer cancel()
	return client.ListFiles(fctx, &pb.ListFilesRequest{WorkspaceId: ws.Id})
}

type workspaceFileCmd struct {
	workspaceOfSession
	Path  string   `arg:"" help:"The file's path below /work (starting with its repo, such as ratel/src/main.rs, or repo-relative when inside a checkout)."`
	Extra []string `arg:"" optional:"" hidden:""`
}

func (c *workspaceFileCmd) Exec(ctx context.Context, d deps) (any, error) {
	if len(c.Extra) > 0 {
		if c.Workspace == "" && !strings.Contains(c.Path, "/") && len(c.Extra) == 1 {
			return nil, api.Errorf(api.CodeInvalidArgs, "unexpected argument %s", c.Extra[0]).
				WithSuggestion(fmt.Sprintf("if %q is a workspace ID, pass it with -w: hotbed workspace file -w %s %s", c.Path, c.Path, c.Extra[0]))
		}
		return nil, api.Errorf(api.CodeInvalidArgs, "workspace file prints one file at a time (got %d paths)", 1+len(c.Extra)).
			WithSuggestion("pass a single path, or use `hotbed workspace download` / `hotbed pull` for multiple files")
	}
	ws, w, err := c.locateRecent(ctx, d)
	if err != nil {
		return nil, err
	}
	reqPath := c.resolveWorkspaceRelPath(ctx, d, ws, c.Path)
	fctx, cancel, client := w.fileClient(ctx)
	defer cancel()
	return client.GetFile(fctx, &pb.GetFileRequest{WorkspaceId: ws.Id, Path: reqPath})
}

type workspaceDownloadCmd struct {
	workspaceOfSession
	Paths  []string `arg:"" name:"path" help:"Files or directories: repo-relative when inside a checkout, below /work starting with the repo (hotbed/bin), or absolute (/var/log/app.log). Each lands in the output directory under its last element (or directly at -o FILE when downloading a single file)."`
	Output string   `short:"o" default:"." help:"The local directory (or destination file path for a single file) to write to; missing parent directories are created and existing files of the same name are replaced."`
}

type downloadResult struct {
	Workspace string `json:"workspace"`
	Dir       string `json:"dir"`
	Files     int    `json:"files"`
	Dirs      int    `json:"dirs"`
	Symlinks  int    `json:"symlinks"`
	Bytes     int64  `json:"bytes"`
	// Skipped are the special files (sockets, devices, FIFOs) left out.
	Skipped []string `json:"skipped,omitempty"`
}

// Exec unpacks the workspace's archive of the paths (DownloadFiles) as it
// streams in, never holding it whole.
func (c *workspaceDownloadCmd) Exec(ctx context.Context, d deps) (any, error) {
	outPath := c.Output
	if !filepath.IsAbs(outPath) {
		wd, err := d.getwd()
		if err != nil {
			return nil, err
		}
		outPath = filepath.Join(wd, outPath)
	}
	ws, w, err := c.locateRecent(ctx, d)
	if err != nil {
		return nil, err
	}
	reqPaths := make([]string, len(c.Paths))
	for i, p := range c.Paths {
		reqPaths[i] = c.resolveWorkspaceRelPath(ctx, d, ws, p)
	}

	// Support `-o <file>` when downloading a single path:
	//  - if outPath already exists as a non-directory, replace that file;
	//  - if outPath does not exist, has no trailing slash, and looks like a
	//    file path (same basename as remote path or has a file extension),
	//    unpack into a staging dir and move the file into outPath if the
	//    remote path is a single regular file/symlink (otherwise create outPath
	//    as a directory as before).
	singleFileDest := false
	maybeSingleFileDest := false
	trailingSlash := strings.HasSuffix(c.Output, "/") || strings.HasSuffix(c.Output, string(filepath.Separator))
	if len(reqPaths) == 1 && !trailingSlash && c.Output != "." {
		if st, statErr := os.Lstat(outPath); statErr == nil {
			if !st.IsDir() {
				singleFileDest = true
			}
		} else if os.IsNotExist(statErr) {
			remoteBase := path.Base(path.Clean(filepath.ToSlash(reqPaths[0])))
			localBase := filepath.Base(outPath)
			if localBase == remoteBase || filepath.Ext(localBase) != "" {
				maybeSingleFileDest = true
			}
		}
	}

	unpackDir := outPath
	var stageDir string
	if singleFileDest || maybeSingleFileDest {
		parent := filepath.Dir(outPath)
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return nil, err
		}
		stageDir, err = os.MkdirTemp(parent, ".hotbed-dl-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(stageDir)
		unpackDir = stageDir
	} else {
		if err := os.MkdirAll(unpackDir, 0o755); err != nil {
			return nil, err
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := downloadResult{Workspace: ws.Id, Dir: outPath}
	pr, pw := io.Pipe()
	// The stream's own failure, which says more than the archive cut short
	// that Unpack sees of it.
	recvErr := make(chan error, 1)
	open := func(octx context.Context, req *pb.DownloadFilesRequest) (downloadChunkStream, error) {
		return w.stream.DownloadFiles(octx, req)
	}
	go func() {
		recvErr <- streamDownloadFiles(ctx, d, open, ws.Id, ws.Node, reqPaths, pw, &res.Skipped)
	}()
	got, unpackErr := filearchive.Unpack(pr, unpackDir)
	if unpackErr != nil {
		pr.CloseWithError(unpackErr)
		cancel()
	}
	if err := <-recvErr; err != nil {
		return nil, downloadErrorHint(err, c.Paths, c.Output, c.Workspace)
	}
	if unpackErr != nil {
		return nil, api.Errorf(api.CodeInternal, "unpack into %s: %v", unpackDir, unpackErr)
	}
	if stageDir != "" {
		entries, err := os.ReadDir(stageDir)
		if err != nil {
			return nil, err
		}
		if len(entries) == 1 && !entries[0].IsDir() {
			src := filepath.Join(stageDir, entries[0].Name())
			if err := os.Rename(src, outPath); err != nil {
				return nil, api.Errorf(api.CodeInternal, "move downloaded file to %s: %v", outPath, err)
			}
			res.Dir = filepath.Dir(outPath)
		} else if singleFileDest {
			return nil, api.Errorf(api.CodeInvalidArgs, "cannot unpack remote directory %s into existing file %s", c.Paths[0], c.Output).
				WithSuggestion("pass a directory path with -o DIR")
		} else {
			// Remote path turned out to be a directory while outPath didn't exist yet:
			// keep directory semantics (outPath/<remoteBase>).
			if err := os.MkdirAll(outPath, 0o755); err != nil {
				return nil, err
			}
			for _, ent := range entries {
				if err := os.Rename(filepath.Join(stageDir, ent.Name()), filepath.Join(outPath, ent.Name())); err != nil {
					return nil, err
				}
			}
		}
	}
	res.Files, res.Dirs, res.Symlinks, res.Bytes = got.Files, got.Dirs, got.Symlinks, got.Bytes
	return res, nil
}

// downloadErrorHint enriches common workspace-download argument mistakes with an
// actionable suggestion without altering the error code or message.
func downloadErrorHint(err error, paths []string, output, wsFlag string) error {
	if err == nil || len(paths) < 2 {
		return err
	}
	ae := api.FromConnect(err)
	if ae == nil {
		return err
	}
	if output == "." {
		last := paths[len(paths)-1]
		if looksLikeLocalDest(last) {
			switch ae.Code {
			case api.CodeNotFound:
				if strings.HasPrefix(ae.Message, last+": ") || strings.HasPrefix(ae.Message, "/work/"+last+": ") {
					cp := *ae
					cp.Suggestion = "every positional argument is a path inside the workspace; pass the local destination directory with -o DIR"
					return &cp
				}
			case api.CodeInvalidArgs:
				if strings.Contains(ae.Message, "would both be unpacked as ") {
					cp := *ae
					cp.Suggestion = "every positional argument is a path inside the workspace; pass the local destination directory with -o DIR (or download same-named files one at a time into different directories)"
					return &cp
				}
			}
		}
	}
	if wsFlag == "" && ae.Code == api.CodeNotFound && ae.Suggestion == "" && !strings.Contains(paths[0], "/") &&
		strings.HasPrefix(ae.Message, "/work/") && strings.Contains(ae.Message, "/"+paths[0]+": ") {
		cp := *ae
		cp.Suggestion = fmt.Sprintf("if %q is a workspace ID, pass it with -w %s", paths[0], paths[0])
		return &cp
	}
	return err
}

func looksLikeLocalDest(p string) bool {
	if _, err := os.Stat(p); err == nil {
		return true
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") {
		dir := filepath.Dir(p)
		if dir != "" && dir != "/" && dir != "." {
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				return true
			}
		}
	}
	return false
}

type workspaceReleaseCmd struct{ workspaceOfSession }

type releaseResult struct {
	ID         string `json:"id"`
	Project    string `json:"project"`
	Node       string `json:"node"`
	CockpitURL string `json:"cockpitUrl"`
}

// Exec releases the workspace through the controller, which keeps the
// session's account of its workspaces.
func (c *workspaceReleaseCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, _, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	if _, err := cl.workspaces.ReleaseWorkspace(ctx, &pb.ReleaseWorkspaceRequest{Id: ws.Id}); err != nil {
		return nil, err
	}
	return releaseResult{ID: ws.Id, Project: ws.Project, Node: ws.Node, CockpitURL: d.cockpit.workspace(ws.Id)}, nil
}

type workspacePutCmd struct {
	workspaceOfSession
	Path         string `arg:"" help:"Destination path in the workspace: below /work (hotbed/foo.txt) or absolute (/var/lib/app.conf)."`
	Text         string `xor:"source" help:"UTF-8 text content to write."`
	File         string `short:"f" xor:"source" help:"Local file or directory path to upload ('-' reads stdin)."`
	Stdin        bool   `xor:"source" help:"Read raw file bytes from stdin."`
	Mode         string `help:"Octal POSIX permission bits (e.g. 0644 or 0755; default 0644, or local file mode for directory uploads)."`
	MkdirParents bool   `name:"mkdir" help:"Create missing parent directories."`
	Append       bool   `help:"Append instead of replacing. Interrupted multi-part uploads can leave a partial file."`
}

func (c *workspacePutCmd) Exec(ctx context.Context, d deps) (any, error) {
	var mode uint32
	if c.Mode != "" {
		v, err := strconv.ParseUint(c.Mode, 8, 32)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "invalid --mode %q (want octal like 0644): %v", c.Mode, err)
		}
		mode = uint32(v)
	}

	var input io.Reader = strings.NewReader(c.Text)
	var localDir string
	switch {
	case c.File == "-" || c.Stdin:
		input = d.stdin
	case c.File != "":
		p := c.File
		if !filepath.IsAbs(p) {
			if wd, err := d.getwd(); err == nil {
				p = filepath.Join(wd, p)
			}
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "read input: %v", err)
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "stat input: %v", err)
		}
		if st.IsDir() {
			if c.Append {
				return nil, api.Errorf(api.CodeInvalidArgs, "--append cannot be used when uploading a directory (%s)", p)
			}
			localDir = p
		}
		input = f
	}

	ws, w, err := c.locateRecent(ctx, d)
	if err != nil {
		return nil, err
	}
	if localDir != "" {
		return putLocalDir(ctx, w, ws, localDir, c.Path, mode, d.stderr)
	}
	return putWorkspaceReader(ctx, w, ws, input, &pb.PutFileRequest{
		Path:         c.Path,
		Mode:         mode,
		MkdirParents: c.MkdirParents,
		Append:       c.Append,
	})
}

// Match cf-controller's PUT_FILE_CHUNK_BYTES (512 KiB) on remote uploads so
// each client HTTP/2 POST forwards as a single worker tunnel RPC instead of
// stalling multi-MiB bodies over Cloudflare's 64 KiB HTTP/2 window and
// sub-chunking inside ControllerDO. Local Unix-socket workers have no
// Cloudflare proxy or DO WebSocket frame cap and keep 2 MiB chunks (#17952).
const (
	putChunkBytes       = 512 << 10
	putDirectChunkBytes = 2 << 20
	maxPutChunkRetries  = 6
)

var (
	putRetryBaseDelay = 500 * time.Millisecond
	putRetryMaxDelay  = 5 * time.Second
)

func putChunkSize(w workerClients) int {
	if w.direct {
		return putDirectChunkBytes
	}
	return putChunkBytes
}

func siblingStagePath(dest string) string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	name := ".hotbed-put-" + hex.EncodeToString(raw[:]) + ".tmp"
	dir := path.Dir(dest)
	if dir == "." || dir == "" {
		return name
	}
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

func isRetryablePutErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	ae := api.FromConnect(err)
	if ae != nil {
		switch ae.Code {
		case api.CodeNotFound, api.CodeInvalidArgs, api.CodeConflict, api.CodeNotAuthorized, api.CodePlatformNotSupported:
			return false
		case api.CodeWorkerUnreachable, api.CodeControllerUnreachable:
			return true
		}
		if ae.Retryable {
			return true
		}
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		return true
	case connect.CodeCanceled:
		return ctx.Err() == nil
	}
	return false
}

func putChunkWithRetry(ctx context.Context, w workerClients, req *pb.PutFileRequest, labelPath string, confirmed int64) (*pb.PutFileResponse, error) {
	delay := putRetryBaseDelay
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fctx, cancel, client := w.fileClient(ctx)
		res, err := client.PutFile(fctx, req)
		cancel()
		if err == nil {
			return res, nil
		}
		if !isRetryablePutErr(ctx, err) || attempt >= maxPutChunkRetries {
			return nil, err
		}
		if w.resetStream != nil {
			w.resetStream()
		}
		if w.stderr != nil {
			if confirmed > 0 {
				fmt.Fprintf(w.stderr, "hotbed: upload of %s interrupted at %s (%s); retrying chunk...\n",
					labelPath, formatBytes(confirmed), api.FromConnect(err).Message)
			} else {
				fmt.Fprintf(w.stderr, "hotbed: upload of %s interrupted (%s); retrying...\n",
					labelPath, api.FromConnect(err).Message)
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, putRetryMaxDelay)
	}
}

func deleteStageFile(ctx context.Context, w workerClients, wsID, stagePath string) {
	cctx, cancel, client := w.fileClient(context.WithoutCancel(ctx))
	defer cancel()
	_, _ = client.DeleteFile(cctx, &pb.DeleteFileRequest{
		WorkspaceId: wsID,
		Path:        stagePath,
		Force:       true,
	})
}

func putWorkspaceReader(ctx context.Context, w workerClients, ws *pb.Workspace, input io.Reader, req *pb.PutFileRequest) (*pb.PutFileResponse, error) {
	req.WorkspaceId = ws.Id
	chunkSize := putChunkSize(w)
	// A native worker reopens the destination as its owner on every append.
	// Refuse a read-only multipart upload before truncating an existing file.
	if ws.Runtime == "host" && req.Mode != 0 && req.Mode&0o200 == 0 {
		data, err := io.ReadAll(io.LimitReader(input, int64(chunkSize)+1))
		if err != nil {
			return nil, fmt.Errorf("read input for %s: %w", req.Path, err)
		}
		if len(data) > chunkSize {
			return nil, api.Errorf(api.CodeInvalidArgs, "upload %s: large native-host uploads need an owner-writable mode; use --mode %04o and chmod after upload", req.Path, req.Mode|0o200)
		}
		req.Data = data
		if !req.Append {
			return putChunkWithRetry(ctx, w, req, req.Path, 0)
		}
		fctx, cancel, client := w.fileClient(ctx)
		defer cancel()
		return client.PutFile(fctx, req)
	}

	// Peek one byte past chunkSize so we know up front whether the upload fits
	// in a single atomic PutFile RPC or requires multipart staging.
	firstBuf, err := io.ReadAll(io.LimitReader(input, int64(chunkSize)+1))
	if err != nil {
		return nil, fmt.Errorf("read input for %s: %w", req.Path, err)
	}
	if len(firstBuf) <= chunkSize {
		req.Data = firstBuf
		if !req.Append {
			res, err := putChunkWithRetry(ctx, w, req, req.Path, 0)
			if err != nil {
				return nil, err
			}
			if res.SizeBytes != int64(len(firstBuf)) {
				return nil, fmt.Errorf("upload %s: unexpected size %d, expected %d", req.Path, res.SizeBytes, len(firstBuf))
			}
			return res, nil
		}
		fctx, cancel, client := w.fileClient(ctx)
		res, err := client.PutFile(fctx, req)
		cancel()
		return res, err
	}

	chunk0 := firstBuf[:chunkSize]
	rest := io.MultiReader(bytes.NewReader(firstBuf[chunkSize:]), input)

	if !req.Append {
		return putWorkspaceMultipartReplace(ctx, w, ws, chunkSize, chunk0, rest, req)
	}
	return putWorkspaceMultipartAppend(ctx, w, ws, chunkSize, chunk0, rest, req)
}

// putWorkspaceMultipartReplace uploads a multi-chunk file into a sibling
// staging file using idempotent offset writes, then atomically renames it to
// req.Path once all bytes are confirmed. Transient HTTP/2 stream resets or
// controller/worker drops retry the failed chunk cleanly at its exact offset,
// and unrecoverable errors remove the staging file without touching req.Path.
// When talking to an older worker/guestd that does not advertise
// supports_staged_put, it cleans up the staging file and falls back to legacy
// sequential append writes.
func putWorkspaceMultipartReplace(
	ctx context.Context,
	w workerClients,
	ws *pb.Workspace,
	chunkSize int,
	chunk0 []byte,
	rest io.Reader,
	req *pb.PutFileRequest,
) (*pb.PutFileResponse, error) {
	stagePath := siblingStagePath(req.Path)
	stageMode := req.Mode
	if stageMode != 0 {
		stageMode |= 0o200
	}
	zero := int64(0)
	firstRes, err := putChunkWithRetry(ctx, w, &pb.PutFileRequest{
		WorkspaceId:  ws.Id,
		Path:         stagePath,
		Data:         chunk0,
		Mode:         stageMode,
		MkdirParents: req.MkdirParents,
		Offset:       &zero,
	}, req.Path, 0)
	if err != nil {
		return nil, err
	}
	if !firstRes.GetSupportsStagedPut() {
		// Older worker/controller/guestd ignored offset; clean up the staging
		// file and fall back to the legacy append sequence on req.Path.
		deleteStageFile(ctx, w, ws.Id, stagePath)
		return putWorkspaceLegacyReplace(ctx, w, ws, chunkSize, chunk0, rest, req)
	}
	committed := false
	defer func() {
		if !committed {
			deleteStageFile(ctx, w, ws.Id, stagePath)
		}
	}()
	if firstRes.SizeBytes != int64(len(chunk0)) {
		return nil, fmt.Errorf("upload %s: unexpected staged size %d, expected %d", req.Path, firstRes.SizeBytes, len(chunk0))
	}
	sent := int64(len(chunk0))
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(rest, int64(chunkSize)))
		if err != nil {
			return nil, fmt.Errorf("read input for %s after %d bytes: %w", req.Path, sent, err)
		}
		if len(data) == 0 {
			break
		}
		off := sent
		res, err := putChunkWithRetry(ctx, w, &pb.PutFileRequest{
			WorkspaceId: ws.Id,
			Path:        stagePath,
			Data:        data,
			Mode:        stageMode,
			Offset:      &off,
		}, req.Path, sent)
		if err != nil {
			return nil, fmt.Errorf("upload %s failed after %d staged bytes (destination unchanged): %w", req.Path, sent, err)
		}
		want := sent + int64(len(data))
		if res.SizeBytes != want {
			return nil, fmt.Errorf("upload %s: unexpected staged size %d, expected %d", req.Path, res.SizeBytes, want)
		}
		sent = want
		if w.stderr != nil && sent%(16<<20) == 0 {
			fmt.Fprintf(w.stderr, "hotbed: uploaded %s to %s\n", formatBytes(sent), req.Path)
		}
		if len(data) < chunkSize {
			break
		}
	}
	commitOff := sent
	commitRes, err := putChunkWithRetry(ctx, w, &pb.PutFileRequest{
		WorkspaceId: ws.Id,
		Path:        stagePath,
		Mode:        req.Mode,
		Offset:      &commitOff,
		RenameTo:    req.Path,
	}, req.Path, sent)
	if err != nil {
		return nil, fmt.Errorf("commit upload %s after %d staged bytes (destination unchanged): %w", req.Path, sent, err)
	}
	if commitRes.SizeBytes != sent {
		return nil, fmt.Errorf("upload %s: unexpected committed size %d, expected %d", req.Path, commitRes.SizeBytes, sent)
	}
	committed = true
	return commitRes, nil
}

func putWorkspaceLegacyReplace(
	ctx context.Context,
	w workerClients,
	ws *pb.Workspace,
	chunkSize int,
	chunk0 []byte,
	rest io.Reader,
	req *pb.PutFileRequest,
) (*pb.PutFileResponse, error) {
	firstRes, err := putChunkWithRetry(ctx, w, &pb.PutFileRequest{
		WorkspaceId:  ws.Id,
		Path:         req.Path,
		Data:         chunk0,
		Mode:         req.Mode,
		MkdirParents: req.MkdirParents,
		Append:       false,
	}, req.Path, 0)
	if err != nil {
		return nil, err
	}
	if firstRes.SizeBytes != int64(len(chunk0)) {
		return nil, fmt.Errorf("upload %s: unexpected size %d, expected %d", req.Path, firstRes.SizeBytes, len(chunk0))
	}
	last := firstRes
	sent := int64(len(chunk0))
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(rest, int64(chunkSize)))
		if err != nil {
			return nil, fmt.Errorf("read input for %s after %d bytes: %w", req.Path, sent, err)
		}
		if len(data) == 0 {
			return last, nil
		}
		fctx, cancel, client := w.fileClient(ctx)
		res, err := client.PutFile(fctx, &pb.PutFileRequest{
			WorkspaceId: ws.Id,
			Path:        req.Path,
			Data:        data,
			Mode:        req.Mode,
			Append:      true,
		})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("upload %s after %d confirmed bytes (file may be partial): %w", req.Path, sent, err)
		}
		want := last.GetSizeBytes() + int64(len(data))
		if res.SizeBytes != want {
			return nil, fmt.Errorf("upload %s: unexpected size %d, expected %d", req.Path, res.SizeBytes, want)
		}
		sent += int64(len(data))
		if w.stderr != nil && sent%(16<<20) == 0 {
			fmt.Fprintf(w.stderr, "hotbed: uploaded %s to %s\n", formatBytes(sent), req.Path)
		}
		last = res
		if len(data) < chunkSize {
			return res, nil
		}
	}
}

func putWorkspaceMultipartAppend(
	ctx context.Context,
	w workerClients,
	ws *pb.Workspace,
	chunkSize int,
	chunk0 []byte,
	rest io.Reader,
	req *pb.PutFileRequest,
) (*pb.PutFileResponse, error) {
	fctx, cancel, client := w.fileClient(ctx)
	last, err := client.PutFile(fctx, &pb.PutFileRequest{
		WorkspaceId:  ws.Id,
		Path:         req.Path,
		Data:         chunk0,
		Mode:         req.Mode,
		MkdirParents: req.MkdirParents,
		Append:       true,
	})
	cancel()
	if err != nil {
		return nil, err
	}
	useOffset := last.GetSupportsStagedPut()
	sent := int64(len(chunk0))
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(rest, int64(chunkSize)))
		if err != nil {
			return nil, fmt.Errorf("read input for %s after %d bytes: %w", req.Path, sent, err)
		}
		if len(data) == 0 {
			return last, nil
		}
		var (
			res *pb.PutFileResponse
			per error
		)
		if useOffset {
			off := last.GetSizeBytes()
			res, per = putChunkWithRetry(ctx, w, &pb.PutFileRequest{
				WorkspaceId: ws.Id,
				Path:        req.Path,
				Data:        data,
				Mode:        req.Mode,
				Offset:      &off,
			}, req.Path, sent)
		} else {
			fctx, cancel, client := w.fileClient(ctx)
			res, per = client.PutFile(fctx, &pb.PutFileRequest{
				WorkspaceId: ws.Id,
				Path:        req.Path,
				Data:        data,
				Mode:        req.Mode,
				Append:      true,
			})
			cancel()
		}
		if per != nil {
			return nil, fmt.Errorf("upload %s after %d confirmed bytes (file may be partial): %w", req.Path, sent, per)
		}
		want := last.GetSizeBytes() + int64(len(data))
		if res.SizeBytes != want {
			return nil, fmt.Errorf("upload %s: unexpected size %d, expected %d", req.Path, res.SizeBytes, want)
		}
		sent += int64(len(data))
		if w.stderr != nil && sent%(16<<20) == 0 {
			fmt.Fprintf(w.stderr, "hotbed: uploaded %s to %s\n", formatBytes(sent), req.Path)
		}
		last = res
		if len(data) < chunkSize {
			return res, nil
		}
	}
}

// putLocalDir recursively uploads all regular files under localDir into
// destPath in workspace wsID, preserving local POSIX file modes unless
// explicitMode is non-zero (#17317).
func putLocalDir(ctx context.Context, w workerClients, ws *pb.Workspace, localDir, destPath string, explicitMode uint32, stderr io.Writer) (*pb.PutFileResponse, error) {
	var files int
	var totalBytes int64
	err := filepath.WalkDir(localDir, func(src string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(localDir, src)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			if stderr != nil {
				fmt.Fprintf(stderr, "hotbed: skipping non-regular file %s (%s)\n", rel, entry.Type())
			}
			return nil
		}
		f, err := os.Open(src)
		if err != nil {
			return api.Errorf(api.CodeInvalidArgs, "read %s: %v", src, err)
		}
		defer f.Close()
		fileMode := explicitMode
		if fileMode == 0 {
			if info, ierr := entry.Info(); ierr == nil {
				fileMode = uint32(info.Mode().Perm())
			}
		}
		dst := path.Join(destPath, filepath.ToSlash(rel))
		res, err := putWorkspaceReader(ctx, w, ws, f, &pb.PutFileRequest{
			Path:         dst,
			Mode:         fileMode,
			MkdirParents: true,
		})
		if err != nil {
			return err
		}
		files++
		totalBytes += res.GetSizeBytes()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if stderr != nil {
		fmt.Fprintf(stderr, "hotbed: uploaded %d files (%s) to %s\n", files, formatBytes(totalBytes), destPath)
	}
	return &pb.PutFileResponse{Path: destPath, SizeBytes: totalBytes}, nil
}

type workspaceRmCmd struct {
	workspaceOfSession
	Path      string `arg:"" help:"Path to remove in the workspace: below /work or absolute."`
	Recursive bool   `short:"r" help:"Remove directories and their contents recursively."`
	Force     bool   `short:"f" help:"Succeed when the path does not exist."`
}

func (c *workspaceRmCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, w, err := c.locateRecent(ctx, d)
	if err != nil {
		return nil, err
	}
	fctx, cancel, client := w.fileClient(ctx)
	defer cancel()
	return client.DeleteFile(fctx, &pb.DeleteFileRequest{
		WorkspaceId: ws.Id,
		Path:        c.Path,
		Recursive:   c.Recursive,
		Force:       c.Force,
	})
}

type workspaceSnapshotCmd struct {
	workspaceOfSession
	Name         string `help:"Optional human-readable label for the snapshot."`
	StopCommands bool   `name:"stop-commands" help:"Stop any live commands and open shells in the workspace before quiescing it."`
	Release      bool   `help:"Release the workspace once the snapshot is durable."`
}

func (c *workspaceSnapshotCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, _, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	lctx, cancel, cl, err := c.longControllerClient(ctx, d, snapshotRPCTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return cl.workspaces.SnapshotWorkspace(lctx, &pb.SnapshotWorkspaceRequest{
		WorkspaceId:  ws.Id,
		Name:         c.Name,
		StopCommands: c.StopCommands,
		Release:      c.Release,
	})
}

type workspaceSnapshotsCmd struct {
	controllerClient
	sessionFlag
	Project   string `short:"p" help:"Filter snapshots to this project."`
	Workspace string `short:"w" help:"Filter snapshots to this workspace ID."`
	All       bool   `short:"a" help:"List snapshots across every session and project."`
}

func (c *workspaceSnapshotsCmd) Exec(ctx context.Context, d deps) (any, error) {
	var session string
	if !c.All && c.Project == "" && c.Workspace == "" {
		if s, err := c.sessionFlag.resolve(ctx, d); err == nil {
			session = s
		}
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.workspaces.ListWorkspaceSnapshots(ctx, &pb.ListWorkspaceSnapshotsRequest{
		Project:     c.Project,
		WorkspaceId: c.Workspace,
		SessionId:   session,
	})
}

type workspaceSnapshotShowCmd struct {
	controllerClient
	ID string `arg:"" help:"Snapshot ID (hotbed workspace snapshots lists them)."`
}

func (c *workspaceSnapshotShowCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.workspaces.GetWorkspaceSnapshot(ctx, &pb.GetWorkspaceSnapshotRequest{Id: c.ID})
}

type workspaceSnapshotRmCmd struct {
	controllerClient
	ID string `arg:"" help:"Snapshot ID to delete."`
}

func (c *workspaceSnapshotRmCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.workspaces.DeleteWorkspaceSnapshot(ctx, &pb.DeleteWorkspaceSnapshotRequest{Id: c.ID})
}

type workspaceCaptureCmd struct {
	workspaceOfSession
	StopCommands bool `name:"stop-commands" help:"Stop any live commands and open shells in the workspace before quiescing it."`
}

func (c *workspaceCaptureCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, _, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	lctx, cancel, cl, err := c.longControllerClient(ctx, d, snapshotRPCTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return cl.workspaces.CaptureWorkspaceBase(lctx, &pb.CaptureWorkspaceBaseRequest{
		WorkspaceId:  ws.Id,
		StopCommands: c.StopCommands,
	})
}

type workspaceCapturesCmd struct {
	controllerClient
	sessionFlag
	Project string `short:"p" help:"Filter captures to this project."`
	All     bool   `short:"a" help:"List captures across every session and project."`
}

func (c *workspaceCapturesCmd) Exec(ctx context.Context, d deps) (any, error) {
	var session string
	if !c.All && c.Project == "" {
		if s, err := c.sessionFlag.resolve(ctx, d); err == nil {
			session = s
		}
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.workspaces.ListWorkspaceCaptures(ctx, &pb.ListWorkspaceCapturesRequest{
		Project:   c.Project,
		SessionId: session,
	})
}

type workspaceCaptureRmCmd struct {
	controllerClient
	ID string `arg:"" help:"Capture ID to discard (hotbed workspace captures lists them)."`
}

func (c *workspaceCaptureRmCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.workspaces.DeleteWorkspaceCapture(ctx, &pb.DeleteWorkspaceCaptureRequest{Id: c.ID})
}

type workspaceMigrateCmd struct {
	workspaceOfSession
	ID string `arg:"" optional:"" help:"Workspace ID to migrate (defaults to the current session's workspace)."`
	To string `help:"Destination node hostname or ID; when omitted, the controller picks the best compatible node."`
}

func (c *workspaceMigrateCmd) Exec(ctx context.Context, d deps) (any, error) {
	wsID := c.ID
	if wsID == "" && c.Workspace != "" {
		wsID = c.Workspace
	}
	if wsID == "" {
		ws, _, err := c.locate(ctx, d)
		if err != nil {
			return nil, err
		}
		wsID = ws.Id
	}
	lctx, cancel, cl, err := c.longControllerClient(ctx, d, migrateRPCTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return cl.workspaces.MigrateWorkspace(lctx, &pb.MigrateWorkspaceRequest{
		WorkspaceId: wsID,
		TargetNode:  c.To,
	})
}
