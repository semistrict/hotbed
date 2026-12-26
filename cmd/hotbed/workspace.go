package main

import (
	"context"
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

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/filearchive"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// snapshotRPCTimeout and migrateRPCTimeout bound long-running workspace RPCs
// over d.stream (no short 35s ResponseHeaderTimeout / 60s Client.Timeout),
// slightly exceeding the controller's SNAPSHOT_RPC_TIMEOUT_MS (10m) and
// migration phase timeouts so large R2 uploads complete without hitting
// http2: timeout awaiting response headers (#19597).
var (
	snapshotRPCTimeout = 11 * time.Minute
	migrateRPCTimeout  = 12 * time.Minute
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
	Ls              workspaceLsCmd              `cmd:"" aliases:"list" help:"List a session's workspaces, or every session's."`
	Show            workspaceShowCmd            `cmd:"" aliases:"get" help:"Show a session's workspace, as its worker has it now."`
	Files           workspaceFilesCmd           `cmd:"" help:"List the files of every repo in a session's workspace (each path starts with its repo), and how each differs from its base."`
	File            workspaceFileCmd            `cmd:"" help:"Print a file in a session's workspace, by its path below /work (hotbed/go.mod), with the lines it changed against its base."`
	Put             workspacePutCmd             `cmd:"" aliases:"upload" help:"Write a file or upload a local file or directory into a live workspace, by its path below /work or absolute."`
	Rm              workspaceRmCmd              `cmd:"" help:"Delete a file or directory in a live workspace, by its path below /work or absolute."`
	Download        workspaceDownloadCmd        `cmd:"" help:"Copy files and directories out of a session's workspace into a local directory, any size, byte for byte, with their modes and symlinks."`
	PrepareSnapshot workspacePrepareSnapshotCmd `cmd:"" name:"prepare-snapshot" help:"Pre-copy sealed extents of a live workspace's ephemeral cell to object storage ahead of a snapshot."`
	Snapshot        workspaceSnapshotCmd        `cmd:"" help:"Create a durable CladeFS snapshot of a workspace that survives workspace release and session end."`
	Snapshots       workspaceSnapshotsCmd       `cmd:"" aliases:"snapshot-ls" help:"List durable workspace snapshots."`
	SnapshotShow    workspaceSnapshotShowCmd    `cmd:"" name:"snapshot-show" aliases:"snapshot-get" help:"Show one durable workspace snapshot."`
	SnapshotRm      workspaceSnapshotRmCmd      `cmd:"" name:"snapshot-rm" help:"Delete a durable workspace snapshot and its backing CladeFS cell."`
	Capture         workspaceCaptureCmd         `cmd:"" help:"Promote and capture a workspace's CladeFS disk (including /work/.hotbed compiler caches and build outputs) as the project's new shared warm base."`
	Captures        workspaceCapturesCmd        `cmd:"" help:"List in-progress or interrupted resumable workspace captures (--capture-base)."`
	CaptureRm       workspaceCaptureRmCmd       `cmd:"" name:"capture-rm" help:"Discard a resumable workspace capture and delete its backing CladeFS cell."`
	Migrate         workspaceMigrateCmd         `cmd:"" help:"Live-migrate a workspace (including its running VM, jobs, and sandboxes) to another compatible node."`
	Release         workspaceReleaseCmd         `cmd:"" help:"Release a session's workspace: stop its commands and delete it. The session goes on; its next run gets a new one."`
}

type workspaceLsCmd struct {
	controllerClient
	sessionFlag
	Project string `short:"p" help:"Every live workspace in this project."`
	All     bool   `short:"a" help:"Every session's workspaces."`
}

func (c *workspaceLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	var session string
	if !c.All && c.Project == "" {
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

type workspaceShowCmd struct{ workspaceOfSession }

func (c *workspaceShowCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, _, err := c.locate(ctx, d)
	return ws, err
}

type workspaceFilesCmd struct{ workspaceOfSession }

func (c *workspaceFilesCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, w, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	fctx, cancel, client := w.fileClient(ctx)
	defer cancel()
	return client.ListFiles(fctx, &pb.ListFilesRequest{WorkspaceId: ws.Id})
}

type workspaceFileCmd struct {
	workspaceOfSession
	Path string `arg:"" help:"The file's path below /work, starting with its repo, such as ratel/src/main.rs."`
}

func (c *workspaceFileCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, w, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	fctx, cancel, client := w.fileClient(ctx)
	defer cancel()
	return client.GetFile(fctx, &pb.GetFileRequest{WorkspaceId: ws.Id, Path: c.Path})
}

type workspaceDownloadCmd struct {
	workspaceOfSession
	Paths  []string `arg:"" name:"path" help:"Files or directories: below /work, starting with the repo (hotbed/bin), or absolute (/var/log/app.log). Each lands in the output directory under its last element, a directory with all it holds."`
	Output string   `short:"o" default:"." help:"The local directory to put them in, made if missing; what is there by the same names is replaced."`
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
	dir := c.Output
	if !filepath.IsAbs(dir) {
		wd, err := d.getwd()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(wd, dir)
	}
	ws, w, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	in, err := w.stream.DownloadFiles(ctx, &pb.DownloadFilesRequest{WorkspaceId: ws.Id, Paths: c.Paths})
	if err != nil {
		return nil, downloadErrorHint(err, c.Paths, c.Output, c.Workspace)
	}
	defer in.Close()
	res := downloadResult{Workspace: ws.Id, Dir: dir}
	pr, pw := io.Pipe()
	// The stream's own failure, which says more than the archive cut short
	// that Unpack sees of it.
	recvErr := make(chan error, 1)
	go func() {
		for {
			chunk, err := in.Receive()
			if errors.Is(err, io.EOF) {
				recvErr <- nil
				pw.Close()
				return
			}
			if err != nil {
				recvErr <- err
				pw.CloseWithError(err)
				return
			}
			res.Skipped = append(res.Skipped, chunk.Skipped...)
			if _, err := pw.Write(chunk.Data); err != nil {
				recvErr <- nil
				return
			}
		}
	}()
	got, unpackErr := filearchive.Unpack(pr, dir)
	if unpackErr != nil {
		pr.CloseWithError(unpackErr)
		cancel()
	}
	if err := <-recvErr; err != nil {
		return nil, downloadErrorHint(err, c.Paths, c.Output, c.Workspace)
	}
	if unpackErr != nil {
		return nil, api.Errorf(api.CodeInternal, "unpack into %s: %v", dir, unpackErr)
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
	if wsFlag == "" && ae.Code == api.CodeNotFound && ae.Suggestion == "" && !strings.Contains(paths[0], "/") && strings.HasPrefix(ae.Message, "/work/"+paths[0]+": ") {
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

	ws, w, err := c.locate(ctx, d)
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

// The controller splits files for the worker tunnel, but the entire client
// request must first fit through the HTTP endpoint (#17952). Keep requests
// below 4 MiB even after base64 encoding and bound memory for piped input.
const putChunkBytes = 2 << 20

func putWorkspaceReader(ctx context.Context, w workerClients, ws *pb.Workspace, input io.Reader, req *pb.PutFileRequest) (*pb.PutFileResponse, error) {
	req.WorkspaceId = ws.Id
	// A native worker reopens the destination as its owner on every append.
	// Refuse a read-only multipart upload before truncating an existing file.
	if ws.Runtime == "host" && req.Mode != 0 && req.Mode&0o200 == 0 {
		limit := putChunkBytes
		if !w.direct {
			limit = 512 << 10 // PUT_FILE_CHUNK_BYTES in the controller
		}
		data, err := io.ReadAll(io.LimitReader(input, int64(limit)+1))
		if err != nil {
			return nil, fmt.Errorf("read input for %s: %w", req.Path, err)
		}
		if len(data) > limit {
			return nil, api.Errorf(api.CodeInvalidArgs, "upload %s: large native-host uploads need an owner-writable mode; use --mode %04o and chmod after upload", req.Path, req.Mode|0o200)
		}
		req.Data = data
		fctx, cancel, client := w.fileClient(ctx)
		defer cancel()
		return client.PutFile(fctx, req)
	}
	var last *pb.PutFileResponse
	var sent int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(input, putChunkBytes))
		if err != nil {
			return nil, fmt.Errorf("read input for %s after %d bytes: %w", req.Path, sent, err)
		}
		// An empty input still creates or truncates the destination. An
		// exact multiple of the chunk size needs no trailing empty write.
		if len(data) == 0 && last != nil {
			return last, nil
		}
		req.Data = data
		fctx, cancel, client := w.fileClient(ctx)
		res, err := client.PutFile(fctx, req)
		cancel()
		if err != nil {
			if sent == 0 {
				return nil, err
			}
			return nil, fmt.Errorf("upload %s after %d confirmed bytes (file may be partial): %w", req.Path, sent, err)
		}
		// The first explicit append can start at an unknown file size.
		// Subsequent replies must account for exactly the bytes sent.
		want := last.GetSizeBytes() + int64(len(data))
		if (last != nil || !req.Append) && res.SizeBytes != want {
			return nil, fmt.Errorf("upload %s: unexpected size %d, expected %d", req.Path, res.SizeBytes, want)
		}
		if len(data) < putChunkBytes {
			return res, nil
		}
		sent += int64(len(data))
		if w.stderr != nil && sent%(16<<20) == 0 {
			fmt.Fprintf(w.stderr, "hotbed: uploaded %s to %s\n", formatBytes(sent), req.Path)
		}
		last = res
		req.Append = true
		req.MkdirParents = false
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
	ws, w, err := c.locate(ctx, d)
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

type workspacePrepareSnapshotCmd struct{ workspaceOfSession }

func (c *workspacePrepareSnapshotCmd) Exec(ctx context.Context, d deps) (any, error) {
	ws, _, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	lctx, cancel, cl, err := c.longControllerClient(ctx, d, snapshotRPCTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return cl.workspaces.PrepareSnapshot(lctx, &pb.PrepareSnapshotRequest{WorkspaceId: ws.Id})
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
