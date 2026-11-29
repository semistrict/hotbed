package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/filearchive"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

type workspaceCmd struct {
	Ls       workspaceLsCmd       `cmd:"" help:"List a session's workspaces, or every session's."`
	Show     workspaceShowCmd     `cmd:"" help:"Show a session's workspace, as its worker has it now."`
	Files    workspaceFilesCmd    `cmd:"" help:"List the files of every repo in a session's workspace (each path starts with its repo), and how each differs from its base."`
	File     workspaceFileCmd     `cmd:"" help:"Print a file in a session's workspace, by its path below /work (hotbed/go.mod), with the lines it changed against its base."`
	Download workspaceDownloadCmd `cmd:"" help:"Copy files and directories out of a session's workspace into a local directory, any size, byte for byte, with their modes and symlinks."`
	Release  workspaceReleaseCmd  `cmd:"" help:"Release a session's workspace: stop its commands and delete it. The session goes on; its next run gets a new one."`
}

type workspaceLsCmd struct {
	controllerClient
	sessionFlag
	Project string `short:"p" help:"Every live workspace in this project."`
	All     bool   `help:"Every session's workspaces."`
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
	return w.calls.ListFiles(ctx, &pb.ListFilesRequest{WorkspaceId: ws.Id})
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
	return w.calls.GetFile(ctx, &pb.GetFileRequest{WorkspaceId: ws.Id, Path: c.Path})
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
		return nil, err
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
		return nil, err
	}
	if unpackErr != nil {
		return nil, api.Errorf(api.CodeInternal, "unpack into %s: %v", dir, unpackErr)
	}
	res.Files, res.Dirs, res.Symlinks, res.Bytes = got.Files, got.Dirs, got.Symlinks, got.Bytes
	return res, nil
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
