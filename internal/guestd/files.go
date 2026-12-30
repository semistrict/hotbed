package guestd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/filearchive"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/gen/guestd/v1/guestdv1connect"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
)

// Git sync into the workspace and file browsing of its checkouts.

type syncChunkReader struct {
	stream guestdv1connect.GuestServiceSyncServerStream
	buf    []byte
	total  int64
	limit  int64
}

func (r *syncChunkReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		msg, err := r.stream.Receive()
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}
		if msg.GetHeader() != nil {
			return 0, connect.NewError(connect.CodeInvalidArgument, "unexpected second sync header")
		}
		chunk := msg.GetChunk()
		if len(chunk) == 0 {
			continue
		}
		r.total += int64(len(chunk))
		if r.total > r.limit {
			return 0, errSyncTooLarge
		}
		r.buf = chunk
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (s *Server) Sync(ctx context.Context, stream guestdv1connect.GuestServiceSyncServerStream) (*guestdv1.SyncResponse, error) {
	streamStart := time.Now()
	first, err := stream.Receive()
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "read sync header: "+err.Error())
	}
	meta := first.GetHeader()
	if meta == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "sync must start with a header")
	}
	if meta.Repo == "" || strings.ContainsAny(meta.Repo, "/\\") || meta.Repo == "." || meta.Repo == ".." {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid repo name %q", meta.Repo))
	}

	var declaredSubBytes int64
	for _, sm := range meta.Subs {
		if sm.BundleBytes < 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid submodule bundle size %d", sm.BundleBytes))
		}
		if sm.BundleBytes > maxSyncBundleBytes-declaredSubBytes {
			return nil, connect.NewError(connect.CodeResourceExhausted, errSyncTooLarge.Error())
		}
		declaredSubBytes += sm.BundleBytes
	}

	if err := os.MkdirAll(s.syncDir, 0o755); err != nil {
		return nil, connect.NewError(connect.CodeInternal, "create sync dir: "+err.Error())
	}
	tmpDir, err := os.MkdirTemp(s.syncDir, "apply-*")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "create sync tmp dir: "+err.Error())
	}
	defer os.RemoveAll(tmpDir)

	reader := &syncChunkReader{stream: stream, limit: maxSyncBundleBytes}
	subs := make([]gitops.SubCheckout, 0, len(meta.Subs))
	var subFiles []string

	for i, sm := range meta.Subs {
		sub := gitops.SubCheckout{Path: sm.Path, Commit: sm.Commit}
		if sm.BundleBytes > 0 {
			dstPath := filepath.Join(tmpDir, fmt.Sprintf("sub-%d.bundle", i))
			f, err := os.Create(dstPath)
			if err != nil {
				return nil, connect.NewError(connect.CodeInternal, "create submodule bundle file: "+err.Error())
			}
			_, copyErr := io.CopyN(f, reader, sm.BundleBytes)
			closeErr := f.Close()
			if copyErr != nil || closeErr != nil {
				if errors.Is(copyErr, errSyncTooLarge) {
					return nil, connect.NewError(connect.CodeResourceExhausted, errSyncTooLarge.Error())
				}
				if errors.Is(copyErr, io.EOF) || errors.Is(copyErr, io.ErrUnexpectedEOF) {
					return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("truncated submodule bundle %q", sm.Path))
				}
				return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("write submodule bundle %s: %v", sm.Path, errors.Join(copyErr, closeErr)))
			}
			sub.Bundle = dstPath
			subFiles = append(subFiles, dstPath)
		}
		subs = append(subs, sub)
	}

	mainBundle := filepath.Join(tmpDir, "bundle.bundle")
	bf, err := os.Create(mainBundle)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "create main bundle file: "+err.Error())
	}
	mainBytes, copyErr := io.Copy(bf, reader)
	closeErr := bf.Close()
	if copyErr != nil || closeErr != nil {
		if errors.Is(copyErr, errSyncTooLarge) {
			return nil, connect.NewError(connect.CodeResourceExhausted, errSyncTooLarge.Error())
		}
		var ce *connect.Error
		if errors.As(copyErr, &ce) {
			return nil, ce
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("write main bundle: %v", errors.Join(copyErr, closeErr)))
	}

	streamMs := time.Since(streamStart).Milliseconds()
	releaseSync, err := s.acquireSync(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, connect.NewError(connect.CodeDeadlineExceeded, "wait for previous sync: "+err.Error())
		}
		return nil, connect.NewError(connect.CodeCanceled, "wait for previous sync: "+err.Error())
	}
	defer releaseSync()

	repoDir := filepath.Join(s.workDir, meta.Repo)
	// When a workspace forks a warm base built before a repo rename, move the
	// pre-rename checkout (/work/<alias>) to /work/<repo> in place so git
	// objects and build caches carry over without a re-clone.
	if _, statErr := os.Stat(repoDir); errors.Is(statErr, os.ErrNotExist) {
		for _, alias := range meta.GetAliasRepos() {
			if alias == "" || alias == meta.Repo || strings.ContainsAny(alias, "/\\") || alias == "." || alias == ".." {
				continue
			}
			aliasDir := filepath.Join(s.workDir, alias)
			if st, err := os.Stat(filepath.Join(aliasDir, ".git")); err == nil && st.IsDir() {
				if err := os.Rename(aliasDir, repoDir); err == nil {
					break
				}
			}
		}
	}
	if mainBytes == 0 && len(subs) == 0 {
		return &guestdv1.SyncResponse{StreamMs: streamMs}, nil
	}

	g := gitops.Git{Dir: repoDir, Env: meta.Env}
	syncUID, syncGID := s.resolveIdentity("", int(meta.Uid), int(meta.Gid))
	if (syncUID > 0 || syncGID > 0) && os.Geteuid() == 0 {
		// guestd runs as root (PID 1 in a Firecracker VM) and created s.syncDir /
		// tmpDir / bundle files as root; ensure the unprivileged git user can
		// traverse to and read the bundle files, and owns repoDir if we create it
		// on a fresh workspace starting from the bare OS base image.
		if _, statErr := os.Stat(repoDir); errors.Is(statErr, os.ErrNotExist) {
			if mkErr := os.MkdirAll(repoDir, 0o755); mkErr == nil {
				_ = os.Chown(repoDir, syncUID, syncGID)
			}
		}
		_ = os.Chmod(s.stateDir, 0o755)
		_ = os.Chmod(s.syncDir, 0o755)
		_ = os.Chown(tmpDir, syncUID, syncGID)
		_ = os.Chmod(tmpDir, 0o755)
		_ = os.Chown(mainBundle, syncUID, syncGID)
		for _, p := range subFiles {
			_ = os.Chown(p, syncUID, syncGID)
		}
		g.Command = func(ctx context.Context, dir string, args []string) (*exec.Cmd, error) {
			c := exec.CommandContext(ctx, "git", args...)
			c.Dir = dir
			c.SysProcAttr = &syscall.SysProcAttr{
				Credential: &syscall.Credential{
					Uid: uint32(syncUID),
					Gid: uint32(syncGID),
				},
				Setpgid: true,
			}
			c.Cancel = func() error {
				if c.Process == nil {
					return nil
				}
				return syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
			}
			c.WaitDelay = 5 * time.Second
			return c, nil
		}
	}

	changed, timings, applyErr := gitops.ApplyWithTimings(ctx, g, mainBundle, meta.Commit, meta.Base, subs)
	resp := &guestdv1.SyncResponse{
		FilesChanged: int32(changed),
		StreamMs:     streamMs,
		UnbundleMs:   timings.Unbundle.Milliseconds(),
		CheckoutMs:   timings.Checkout.Milliseconds(),
		SubmodulesMs: timings.Submodules.Milliseconds(),
		DiffMs:       timings.Diff.Milliseconds(),
		CompactMs:    timings.Compact.Milliseconds(),
		PacksBefore:  int32(timings.PacksBefore),
		PacksAfter:   int32(timings.PacksAfter),
	}
	if applyErr != nil {
		var ae *gitops.ApplyError
		var me *gitops.MissingObjectsError
		switch {
		case errors.As(applyErr, &me):
			resp.Error = me.Error()
			resp.MissingObjects = me.OIDs
		case errors.As(applyErr, &ae):
			resp.Error = ae.Err.Error()
			resp.Mutated = ae.Mutated
			resp.RolledBack = ae.RolledBack
			if ae.RollbackErr != nil {
				resp.RollbackError = ae.RollbackErr.Error()
			}
		default:
			resp.Error = applyErr.Error()
		}
	}
	return resp, nil
}

func (s *Server) ListFiles(ctx context.Context, req *guestdv1.ListFilesRequest) (*guestdv1.ListFilesResponse, error) {
	workRoot, err := os.OpenRoot(s.workDir)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "open workDir: "+err.Error())
	}
	defer workRoot.Close()

	var out []*pb.FileEntry
	for _, repo := range req.GetRepos() {
		if repo.Repo == "" || strings.ContainsAny(repo.Repo, "/\\") || repo.Repo == "." || repo.Repo == ".." {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid repo %q", repo.Repo))
		}
		repoRoot, err := workRoot.OpenRoot(repo.Repo)
		if err != nil {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("open repo %s: %v", repo.Repo, err))
		}
		dir := filepath.Join(s.workDir, repo.Repo)
		entries, err := gitops.ListRepoFiles(ctx, repoGit(dir), repoRoot, repo.BaseCommit)
		_ = repoRoot.Close()
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("list %s: %v", repo.Repo, err))
		}
		out = append(out, &pb.FileEntry{Path: repo.Repo, Kind: "dir"})
		for _, f := range entries {
			f.Path = repo.Repo + "/" + f.Path
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return &guestdv1.ListFilesResponse{Files: out}, nil
}

// repoGit runs git in the checkout dir: guestd runs as root while the
// checkouts are the build user's, so safe.directory admits them.
func repoGit(dir string) gitops.Git {
	return gitops.Git{Dir: dir, Env: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*"}}
}

func (s *Server) GetFile(ctx context.Context, req *guestdv1.GetFileRequest) (*pb.FileContent, error) {
	if req.Repo == "" || strings.ContainsAny(req.Repo, "/\\") || req.Repo == "." || req.Repo == ".." || req.RelPath == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid repo or relPath")
	}
	workRoot, err := os.OpenRoot(s.workDir)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "open workDir: "+err.Error())
	}
	defer workRoot.Close()

	repoRoot, err := workRoot.OpenRoot(req.Repo)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, connect.NewError(connect.CodeNotFound, err.Error())
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	defer repoRoot.Close()

	data, err := gitops.ReadRepoFile(repoRoot, req.RelPath, maxFileBytes)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	case errors.Is(err, gitops.ErrNotRegularFile):
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is not a regular file", req.RelPath))
	case err != nil:
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}

	var changed []int32
	if req.BaseCommit != "" {
		changed, err = gitops.FileChangedLines(ctx, repoGit(filepath.Join(s.workDir, req.Repo)), req.RelPath, req.BaseCommit, data)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "git diff: "+err.Error())
		}
	}
	return &pb.FileContent{
		Path:         req.Repo + "/" + req.RelPath,
		Text:         string(data),
		ChangedLines: changed,
	}, nil
}

// DownloadFiles streams a tar archive of guest paths, each absolute ("/work"
// the checkouts' directory however it is mapped here).
func (s *Server) DownloadFiles(ctx context.Context, req *guestdv1.DownloadFilesRequest, stream guestdv1connect.GuestServiceDownloadFilesServerStream) error {
	for _, p := range req.GetPaths() {
		if !filepath.IsAbs(p) {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("guest path %q is not absolute", p))
		}
	}
	srcs, err := filearchive.Sources(req.GetPaths())
	if err != nil {
		return err
	}
	for i := range srcs {
		srcs[i].Path = filearchive.RootRelative(s.resolveWorkDir(srcs[i].Path))
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return connect.NewError(connect.CodeInternal, "open /: "+err.Error())
	}
	defer root.Close()
	return filearchive.Stream(ctx, root, srcs, stream.Send)
}

// PullRepoChanges diffs /work/<repo> against HEAD and streams repo-relative
// tar archive bytes of added/modified files alongside deleted paths.
func (s *Server) PullRepoChanges(ctx context.Context, req *guestdv1.PullRepoChangesRequest, stream guestdv1connect.GuestServicePullRepoChangesServerStream) error {
	repo := req.GetRepo()
	if repo == "" || strings.ContainsAny(repo, "/\\") || repo == "." || repo == ".." {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("invalid repo %q", repo))
	}
	workRoot, err := os.OpenRoot(s.workDir)
	if err != nil {
		return connect.NewError(connect.CodeInternal, "open workDir: "+err.Error())
	}
	defer workRoot.Close()
	repoRoot, err := workRoot.OpenRoot(repo)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return connect.NewError(connect.CodeNotFound, fmt.Sprintf("repo %s: %v", repo, err))
		}
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("open repo %s: %v", repo, err))
	}
	defer repoRoot.Close()

	dir := filepath.Join(s.workDir, repo)
	changes, err := gitops.CollectRepoChanges(ctx, repoGit(dir), repoRoot, req.GetPaths())
	if err != nil {
		return api.ToConnect(err)
	}
	if len(changes.ChangedPaths) == 0 {
		return stream.Send(&pb.PullRepoChangesChunk{
			Head:         changes.Head,
			DeletedPaths: changes.DeletedPaths,
		})
	}
	srcs := make([]filearchive.Source, len(changes.ChangedPaths))
	for i, p := range changes.ChangedPaths {
		srcs[i] = filearchive.Source{Name: p, Path: filepath.FromSlash(p)}
	}
	first := true
	return filearchive.Stream(ctx, repoRoot, srcs, func(ch *pb.FileArchiveChunk) error {
		out := &pb.PullRepoChangesChunk{
			Data:    ch.Data,
			Skipped: ch.Skipped,
		}
		if first {
			out.Head = changes.Head
			out.ChangedPaths = changes.ChangedPaths
			out.DeletedPaths = changes.DeletedPaths
			first = false
		}
		return stream.Send(out)
	})
}

const maxPutFileBytes = maxControlMsgBytes - (1 << 20)

// PutFile writes or appends bytes to an absolute guest path ("/work" resolves
// to s.workDir). Non-append writes replace the target atomically via a temp
// file in the same directory so concurrent readers never observe partial files.
func (s *Server) PutFile(_ context.Context, req *guestdv1.PutFileRequest) (*guestdv1.PutFileResponse, error) {
	p := req.GetPath()
	if !filepath.IsAbs(p) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("guest path %q is not absolute", p))
	}
	clean := filepath.Clean(p)
	if clean == "/" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "cannot write to /")
	}
	if len(req.GetData()) > maxPutFileBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("file exceeds maximum size of %d bytes", maxPutFileBytes))
	}
	if req.GetAppend() && req.Offset != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "cannot set both append and offset")
	}
	if req.Offset != nil && req.GetOffset() < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "offset must be non-negative")
	}
	if req.GetRenameTo() != "" && req.Offset == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "rename_to requires offset")
	}
	target := s.resolveWorkDir(clean)
	dir := filepath.Dir(target)
	var cleanRename, renameTarget string
	if rawRename := req.GetRenameTo(); rawRename != "" {
		if !filepath.IsAbs(rawRename) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("guest rename_to %q is not absolute", rawRename))
		}
		cleanRename = filepath.Clean(rawRename)
		if cleanRename == "/" {
			return nil, connect.NewError(connect.CodeInvalidArgument, "cannot rename to /")
		}
		renameTarget = s.resolveWorkDir(cleanRename)
		if filepath.Dir(renameTarget) != dir {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("rename_to %q must share directory with %q", cleanRename, clean))
		}
	}
	uid, gid := s.resolveIdentity("", int(req.GetUid()), int(req.GetGid()))
	chown := os.Geteuid() == 0 && (uid > 0 || gid > 0)

	if req.GetMkdirParents() {
		if err := mkdirAllChown(dir, 0o755, chown, uid, gid); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("mkdir %s: %v", filepath.Dir(clean), err))
		}
	} else {
		fi, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("parent directory %s does not exist", filepath.Dir(clean)))
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("stat %s: %v", filepath.Dir(clean), err))
		}
		if !fi.IsDir() {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("parent %s is not a directory", filepath.Dir(clean)))
		}
	}

	mode := os.FileMode(req.GetMode()) & os.ModePerm
	if mode == 0 {
		mode = 0o644
	}

	if req.Offset != nil {
		off := req.GetOffset()
		var finalSize int64
		if off == 0 {
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return nil, mapFileErr("open", clean, err)
			}
			_, werr := f.Write(req.GetData())
			if werr == nil {
				_ = f.Chmod(mode)
				if chown {
					_ = f.Chown(uid, gid)
				}
			}
			cerr := f.Close()
			if err := errors.Join(werr, cerr); err != nil {
				return nil, mapFileErr("write", clean, err)
			}
			finalSize = int64(len(req.GetData()))
		} else {
			f, err := os.OpenFile(target, os.O_WRONLY, 0)
			if err != nil {
				return nil, mapFileErr("open", clean, err)
			}
			fi, serr := f.Stat()
			if serr != nil {
				_ = f.Close()
				return nil, mapFileErr("stat", clean, serr)
			}
			if len(req.GetData()) == 0 && cleanRename != "" {
				cerr := f.Close()
				if cerr != nil {
					return nil, mapFileErr("close", clean, cerr)
				}
				if fi.Size() != off {
					return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("staged file %s has %d bytes, expected %d before commit", clean, fi.Size(), off))
				}
				finalSize = fi.Size()
			} else {
				if fi.Size() < off {
					_ = f.Close()
					return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("file %s has %d bytes, cannot write at offset %d", clean, fi.Size(), off))
				}
				_, werr := f.WriteAt(req.GetData(), off)
				wantSize := off + int64(len(req.GetData()))
				var terr error
				if werr == nil {
					terr = f.Truncate(wantSize)
				}
				cerr := f.Close()
				if err := errors.Join(werr, terr, cerr); err != nil {
					return nil, mapFileErr("write", clean, err)
				}
				finalSize = wantSize
			}
		}
		if cleanRename != "" {
			if err := os.Chmod(target, mode); err != nil {
				return nil, mapFileErr("chmod", clean, err)
			}
			if chown {
				_ = os.Chown(target, uid, gid)
			}
			if err := os.Rename(target, renameTarget); err != nil {
				return nil, mapFileErr("rename", cleanRename, err)
			}
			return &guestdv1.PutFileResponse{Path: cleanRename, SizeBytes: finalSize, SupportsStagedPut: true}, nil
		}
		return &guestdv1.PutFileResponse{Path: clean, SizeBytes: finalSize, SupportsStagedPut: true}, nil
	}

	if req.GetAppend() {
		_, statErr := os.Lstat(target)
		existed := statErr == nil
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_APPEND, mode)
		if err != nil {
			return nil, mapFileErr("open", clean, err)
		}
		_, werr := f.Write(req.GetData())
		if !existed && werr == nil {
			_ = f.Chmod(mode)
			if chown {
				_ = f.Chown(uid, gid)
			}
		}
		fi, serr := f.Stat()
		cerr := f.Close()
		if err := errors.Join(werr, cerr); err != nil {
			return nil, mapFileErr("write", clean, err)
		}
		var size int64
		if serr == nil {
			size = fi.Size()
		}
		return &guestdv1.PutFileResponse{Path: clean, SizeBytes: size, SupportsStagedPut: true}, nil
	}

	tmp, err := os.CreateTemp(dir, ".hotbed-put-*")
	if err != nil {
		return nil, mapFileErr("create temp for", clean, err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(req.GetData()); err != nil {
		_ = tmp.Close()
		return nil, mapFileErr("write", clean, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return nil, mapFileErr("chmod", clean, err)
	}
	if chown {
		_ = tmp.Chown(uid, gid)
	}
	if err := tmp.Close(); err != nil {
		return nil, mapFileErr("close", clean, err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return nil, mapFileErr("rename", clean, err)
	}
	cleanupTmp = false
	return &guestdv1.PutFileResponse{Path: clean, SizeBytes: int64(len(req.GetData())), SupportsStagedPut: true}, nil
}

// DeleteFile removes a file or directory at an absolute guest path.
func (s *Server) DeleteFile(_ context.Context, req *guestdv1.DeleteFileRequest) (*guestdv1.DeleteFileResponse, error) {
	p := req.GetPath()
	if !filepath.IsAbs(p) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("guest path %q is not absolute", p))
	}
	clean := filepath.Clean(p)
	if clean == "/" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "cannot delete /")
	}
	target := s.resolveWorkDir(clean)
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		if req.GetForce() {
			return &guestdv1.DeleteFileResponse{Path: clean, Deleted: false}, nil
		}
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("%s: no such file or directory", clean))
	} else if err != nil {
		return nil, mapFileErr("stat", clean, err)
	}

	var err error
	if req.GetRecursive() {
		err = os.RemoveAll(target)
	} else {
		err = os.Remove(target)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && req.GetForce() {
			return &guestdv1.DeleteFileResponse{Path: clean, Deleted: false}, nil
		}
		return nil, mapFileErr("delete", clean, err)
	}
	return &guestdv1.DeleteFileResponse{Path: clean, Deleted: true}, nil
}

func mkdirAllChown(dir string, mode os.FileMode, chown bool, uid, gid int) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	var missing []string
	cur := dir
	for {
		if _, err := os.Stat(cur); err == nil {
			break
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], mode); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if chown {
			_ = os.Chown(missing[i], uid, gid)
		}
	}
	return nil
}

func mapFileErr(op, path string, err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return connect.NewError(connect.CodeNotFound, fmt.Sprintf("%s %s: %v", op, path, err))
	case errors.Is(err, os.ErrPermission):
		return connect.NewError(connect.CodePermissionDenied, fmt.Sprintf("%s %s: %v", op, path, err))
	case errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ENOTEMPTY):
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s %s: %v", op, path, err))
	default:
		return connect.NewError(connect.CodeInternal, fmt.Sprintf("%s %s: %v", op, path, err))
	}
}
