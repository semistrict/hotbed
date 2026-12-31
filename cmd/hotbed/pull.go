package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/filearchive"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/worker"
)

type pullCmd struct {
	workspaceOfSession
	repoFlag
	Paths  []string `arg:"" optional:"" name:"path" help:"Optional repo-relative files or directories to pull (default: all tracked modifications, deletions, and untracked non-ignored files changed in the workspace since the last sync)."`
	Dir    string   `type:"path" help:"The local checkout to pull into (default: the checkout this is run in)."`
	Force  bool     `short:"f" help:"Overwrite local files even if they were modified locally since the last sync."`
	DryRun bool     `name:"dry-run" help:"Show which files would be updated or deleted without modifying the local checkout."`
}

type pullResult struct {
	Workspace string   `json:"workspace"`
	Repo      string   `json:"repo"`
	Dir       string   `json:"dir"`
	Head      string   `json:"head,omitempty"`
	DryRun    bool     `json:"dryRun,omitempty"`
	Files     int      `json:"files"`
	Symlinks  int      `json:"symlinks"`
	Deleted   int      `json:"deleted"`
	Bytes     int64    `json:"bytes"`
	Changed   []string `json:"changed,omitempty"`
	Removed   []string `json:"removed,omitempty"`
	Skipped   []string `json:"skipped,omitempty"`
}

func (c *pullCmd) Exec(ctx context.Context, d deps) (any, error) {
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
		return nil, api.Errorf(api.CodeInvalidArgs, "this is no checkout of %s", repo).
			WithSuggestion("run it in a checkout of the repo, or pass --dir CHECKOUT")
	}
	ws, w, err := c.locateRecent(ctx, d)
	if err != nil {
		return nil, err
	}
	return pullRepoChangesToCheckout(ctx, d, w, ws, repo, dir, c.Paths, "", c.Force, c.DryRun)
}

// pullRepoChangesToCheckout fetches changes made in workspace ws's checkout of
// repo relative to its synced HEAD and applies them safely into local checkout
// dir. It refuses to overwrite local files that were edited locally since
// baseHead (unless force is true) and never pulls gitignored directories such
// as node_modules/ or target/ unless explicitly named in paths.
func pullRepoChangesToCheckout(
	ctx context.Context,
	d deps,
	w workerClients,
	ws *pb.Workspace,
	repo, dir string,
	paths []string,
	baseHead string,
	force, dryRun bool,
) (pullResult, error) {
	reqPaths := make([]string, 0, len(paths))
	repoPrefix := repo + "/"
	for _, p := range paths {
		p = strings.TrimPrefix(filepath.ToSlash(p), "./")
		p = strings.TrimPrefix(p, repoPrefix)
		reqPaths = append(reqPaths, p)
	}

	stream, err := w.stream.PullRepoChanges(ctx, &pb.PullRepoChangesRequest{
		WorkspaceId: ws.Id,
		Repo:        repo,
		Paths:       reqPaths,
		Encoding:    worker.DownloadEncodingZstd,
	})
	if err != nil {
		return pullResult{}, err
	}
	defer stream.Close()

	first, err := stream.Receive()
	if errors.Is(err, io.EOF) {
		return pullResult{Workspace: ws.Id, Repo: repo, Dir: dir, DryRun: dryRun}, nil
	}
	if err != nil {
		return pullResult{}, err
	}

	head := first.GetHead()
	changed := slices.Clone(first.GetChangedPaths())
	deleted := slices.Clone(first.GetDeletedPaths())
	enc := strings.ToLower(strings.TrimSpace(first.GetEncoding()))

	res := pullResult{
		Workspace: ws.Id,
		Repo:      repo,
		Dir:       dir,
		Head:      head,
		DryRun:    dryRun,
		Changed:   changed,
		Removed:   deleted,
	}

	if len(changed) == 0 && len(deleted) == 0 {
		return res, nil
	}

	// Stage the incoming tar archive into a temporary directory inside dir's
	// parent (or os.TempDir) so we can verify local conflicts BEFORE touching
	// any file in the local checkout, and skip identical files idempotently.
	stageDir, err := os.MkdirTemp("", "hotbed-pull-*")
	if err != nil {
		return pullResult{}, fmt.Errorf("create pull staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	var skipped []string
	var unpacked filearchive.Unpacked
	if len(changed) > 0 {
		pr, pw := io.Pipe()
		recvErr := make(chan error, 1)
		go func() {
			recvErr <- drainPullStream(stream, first, enc, pw, &skipped)
		}()
		got, unpackErr := filearchive.Unpack(pr, stageDir)
		if unpackErr != nil {
			_ = pr.CloseWithError(unpackErr)
		}
		if rerr := <-recvErr; rerr != nil {
			return pullResult{}, rerr
		}
		if unpackErr != nil {
			return pullResult{}, api.Errorf(api.CodeInternal, "unpack pulled files: %v", unpackErr)
		}
		unpacked = got
	}
	res.Skipped = skipped

	root, err := os.OpenRoot(dir)
	if err != nil {
		return pullResult{}, fmt.Errorf("open checkout %s: %w", dir, err)
	}
	defer root.Close()

	stage, err := os.OpenRoot(stageDir)
	if err != nil {
		return pullResult{}, err
	}
	defer stage.Close()
	if err := validatePullEntries(root, stage, changed, deleted); err != nil {
		return pullResult{}, err
	}

	compareHead := baseHead
	if compareHead == "" {
		compareHead = head
	}
	if !force {
		conflicts, err := findLocalPullConflicts(ctx, dir, root, stage, compareHead, changed, deleted)
		if err != nil {
			return pullResult{}, err
		}
		if len(conflicts) > 0 {
			shown := conflicts
			suffix := ""
			if len(shown) > 10 {
				suffix = fmt.Sprintf(" (+%d more)", len(shown)-10)
				shown = shown[:10]
			}
			return pullResult{}, api.Errorf(api.CodeConflict, "refusing to overwrite local edits in %s: %s%s", dir, strings.Join(shown, ", "), suffix).
				WithSuggestion("commit or stash your local edits, or pass --force to overwrite them")
		}
	}

	if dryRun {
		res.Files = unpacked.Files
		res.Symlinks = unpacked.Symlinks
		res.Deleted = len(deleted)
		res.Bytes = unpacked.Bytes
		return res, nil
	}

	// Apply staged files and symlinks into dir.
	var appliedChanged []string
	var appliedFiles, appliedSymlinks int
	var appliedBytes int64
	for _, rel := range changed {
		dstRel := filepath.FromSlash(rel)
		if err := checkPullParents(root, dstRel); err != nil {
			return pullResult{}, err
		}
		fi, err := stage.Lstat(dstRel)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return pullResult{}, err
		}
		if parent := filepath.Dir(filepath.FromSlash(rel)); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				return pullResult{}, err
			}
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			target, err := stage.Readlink(dstRel)
			if err != nil {
				return pullResult{}, err
			}
			if curTarget, err := root.Readlink(dstRel); err == nil && curTarget == target {
				continue
			}
			_ = root.Remove(dstRel)
			if err := root.Symlink(target, dstRel); err != nil {
				return pullResult{}, err
			}
			appliedSymlinks++
			appliedChanged = append(appliedChanged, rel)
			continue
		}
		data, err := stage.ReadFile(dstRel)
		if err != nil {
			return pullResult{}, err
		}
		if sameLocalRegularFile(root, dstRel, data, fi.Mode().Perm()) {
			continue
		}
		if err := writeLocalFileAtomically(root, dstRel, data, fi.Mode().Perm(), fi.ModTime()); err != nil {
			return pullResult{}, err
		}
		appliedFiles++
		appliedBytes += int64(len(data))
		appliedChanged = append(appliedChanged, rel)
	}

	var appliedDeleted []string
	for _, rel := range deleted {
		dstRel := filepath.FromSlash(rel)
		if err := checkPullParents(root, dstRel); err != nil {
			return pullResult{}, err
		}
		if err := root.Remove(dstRel); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return pullResult{}, err
		}
		appliedDeleted = append(appliedDeleted, rel)
	}

	res.Files = appliedFiles
	res.Symlinks = appliedSymlinks
	res.Deleted = len(appliedDeleted)
	res.Bytes = appliedBytes
	res.Changed = appliedChanged
	res.Removed = appliedDeleted
	return res, nil
}

func drainPullStream(
	stream interface {
		Receive() (*pb.PullRepoChangesChunk, error)
	},
	first *pb.PullRepoChangesChunk,
	enc string,
	pw *io.PipeWriter,
	skippedOut *[]string,
) error {
	skippedSeen := map[string]bool{}
	addSkipped := func(items []string) {
		for _, s := range items {
			if !skippedSeen[s] {
				skippedSeen[s] = true
				*skippedOut = append(*skippedOut, s)
			}
		}
	}
	if enc == "" {
		handle := func(ch *pb.PullRepoChangesChunk) error {
			addSkipped(ch.GetSkipped())
			if len(ch.GetData()) == 0 {
				return nil
			}
			_, err := pw.Write(ch.GetData())
			return err
		}
		if err := handle(first); err != nil {
			_ = pw.CloseWithError(err)
			return err
		}
		for {
			ch, err := stream.Receive()
			if errors.Is(err, io.EOF) {
				_ = pw.Close()
				return nil
			}
			if err != nil {
				_ = pw.CloseWithError(err)
				return err
			}
			if err := handle(ch); err != nil {
				_ = pw.CloseWithError(err)
				return err
			}
		}
	}
	if enc != worker.DownloadEncodingZstd {
		err := api.Errorf(api.CodeInternal, "unsupported pull stream encoding %q", enc)
		_ = pw.CloseWithError(err)
		return err
	}
	zpr, zpw := io.Pipe()
	dec, err := zstd.NewReader(zpr, zstd.WithDecoderConcurrency(1))
	if err != nil {
		_ = zpr.Close()
		_ = zpw.Close()
		_ = pw.CloseWithError(err)
		return err
	}
	defer dec.Close()
	feedErr := make(chan error, 1)
	go func() {
		feed := func(ch *pb.PullRepoChangesChunk) error {
			addSkipped(ch.GetSkipped())
			if len(ch.GetData()) == 0 {
				return nil
			}
			_, err := zpw.Write(ch.GetData())
			return err
		}
		if err := feed(first); err != nil {
			_ = zpw.CloseWithError(err)
			feedErr <- err
			return
		}
		for {
			ch, err := stream.Receive()
			if errors.Is(err, io.EOF) {
				_ = zpw.Close()
				feedErr <- nil
				return
			}
			if err != nil {
				_ = zpw.CloseWithError(err)
				feedErr <- err
				return
			}
			if err := feed(ch); err != nil {
				_ = zpw.CloseWithError(err)
				feedErr <- err
				return
			}
		}
	}()
	_, copyErr := io.Copy(pw, dec)
	if copyErr != nil {
		_ = zpr.CloseWithError(copyErr)
	}
	rerr := <-feedErr
	if rerr != nil {
		_ = pw.CloseWithError(rerr)
		return rerr
	}
	if copyErr != nil {
		_ = pw.CloseWithError(copyErr)
		return copyErr
	}
	_ = pw.Close()
	return nil
}

// Validate the whole manifest before conflict checks or mutations, even
// with --force. Recheck destination parents during apply because an earlier
// entry can itself have installed a link.
func validatePullEntries(root, stage *os.Root, changed, deleted []string) error {
	for _, paths := range [][]string{changed, deleted} {
		for _, p := range paths {
			if err := gitops.ValidatePullPath(p); err != nil {
				return err
			}
			if err := checkPullParents(root, filepath.FromSlash(p)); err != nil {
				return err
			}
		}
	}
	for _, p := range changed {
		rel := filepath.FromSlash(p)
		if err := checkPullParents(stage, rel); err != nil {
			return err
		}
		fi, err := stage.Lstat(rel)
		if errors.Is(err, fs.ErrNotExist) {
			continue // Files skipped by the workspace are absent from the tar.
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			target, err := stage.Readlink(rel)
			if err != nil {
				return err
			}
			resolved := filepath.Join(filepath.Dir(rel), target)
			if filepath.IsAbs(target) || gitops.ValidatePullPath(filepath.ToSlash(resolved)) != nil {
				return api.Errorf(api.CodeInvalidArgs, "unsafe pull symlink %q", p)
			}
		} else if !fi.Mode().IsRegular() {
			return api.Errorf(api.CodeInvalidArgs, "unexpected pull entry %q", p)
		}
	}
	return nil
}

// os.Root confines traversal but permits links within the root, including
// aliases for Git metadata. Pull only through real directories.
func checkPullParents(root *os.Root, rel string) error {
	parent := ""
	for part := range strings.SplitSeq(filepath.Dir(rel), string(filepath.Separator)) {
		parent = filepath.Join(parent, part)
		fi, err := root.Lstat(parent)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return api.Errorf(api.CodeInvalidArgs, "pull path %q has a non-directory parent %q", rel, parent)
		}
	}
	return nil
}

// findLocalPullConflicts checks whether any path in changed or deleted was
// edited locally since baseHead and differs from what is being pulled.
func findLocalPullConflicts(ctx context.Context, dir string, root, stage *os.Root, baseHead string, changed, deleted []string) ([]string, error) {
	allPaths := make([]string, 0, len(changed)+len(deleted))
	allPaths = append(allPaths, changed...)
	allPaths = append(allPaths, deleted...)
	if len(allPaths) == 0 {
		return nil, nil
	}

	g := gitops.Git{Dir: dir, Env: []string{"GIT_TERMINAL_PROMPT=0"}}
	dirtySet := map[string]bool{}

	hasBase := false
	if baseHead != "" {
		if _, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", baseHead+"^{tree}"); err == nil {
			hasBase = true
		}
	}

	// Workspace paths are literal filenames, not Git pathspec patterns.
	g.Env = append(g.Env, "GIT_LITERAL_PATHSPECS=1")
	if hasBase {
		// The real index does not include untracked files that were sent in
		// the snapshot. Compare the worktree against a private index seeded
		// from that snapshot, leaving the user's staging area untouched.
		tmp, err := os.MkdirTemp("", "hotbed-pull-index-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmp)
		g.Env = append(g.Env, "GIT_INDEX_FILE="+filepath.Join(tmp, "index"))
		if _, err := g.Run(ctx, "read-tree", baseHead); err != nil {
			return nil, err
		}
		for _, args := range [][]string{
			{"diff", "--name-only", "--no-renames", "-z", "--"},
			{"ls-files", "--others", "--exclude-standard", "-z", "--"},
		} {
			out, err := g.Raw(ctx, append(args, allPaths...)...)
			if err != nil {
				return nil, err
			}
			for p := range strings.SplitSeq(out, "\x00") {
				if p != "" {
					dirtySet[p] = true
				}
			}
		}
	} else {
		args := append([]string{"status", "--porcelain=v1", "--no-renames", "-uall", "-z", "--"}, allPaths...)
		out, err := g.Raw(ctx, args...)
		if err != nil {
			return nil, err
		}
		for entry := range strings.SplitSeq(out, "\x00") {
			if len(entry) > 3 {
				dirtySet[entry[3:]] = true
			}
		}
	}

	if len(dirtySet) == 0 {
		return nil, nil
	}

	changedSet := map[string]bool{}
	for _, p := range changed {
		changedSet[p] = true
	}

	var conflicts []string
	for _, p := range allPaths {
		if !dirtySet[p] {
			continue
		}
		localPath := filepath.FromSlash(p)
		if changedSet[p] {
			// If the local file already matches the staged file byte-for-byte
			// (e.g. idempotent re-pull), it is not a conflict.
			if filesIdentical(root, stage, localPath) {
				continue
			}
			conflicts = append(conflicts, p)
		} else {
			// Deleted remotely: if already absent locally, not a conflict.
			if _, err := root.Lstat(localPath); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			conflicts = append(conflicts, p)
		}
	}
	slices.Sort(conflicts)
	return slices.Compact(conflicts), nil
}

func filesIdentical(a, b *os.Root, rel string) bool {
	fa, err := a.Lstat(rel)
	if err != nil {
		return false
	}
	fb, err := b.Lstat(rel)
	if err != nil {
		return false
	}
	if fa.Mode().Type() != fb.Mode().Type() {
		return false
	}
	if fa.Mode()&fs.ModeSymlink != 0 {
		ta, err1 := a.Readlink(rel)
		tb, err2 := b.Readlink(rel)
		return err1 == nil && err2 == nil && ta == tb
	}
	if !fa.Mode().IsRegular() || fa.Size() != fb.Size() || fa.Mode().Perm() != fb.Mode().Perm() {
		return false
	}
	ba, err := a.ReadFile(rel)
	if err != nil {
		return false
	}
	bb, err := b.ReadFile(rel)
	if err != nil {
		return false
	}
	return bytes.Equal(ba, bb)
}

func sameLocalRegularFile(root *os.Root, rel string, want []byte, wantPerm fs.FileMode) bool {
	fi, err := root.Lstat(rel)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != int64(len(want)) || fi.Mode().Perm() != wantPerm {
		return false
	}
	f, err := root.Open(rel)
	if err != nil {
		return false
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	return err == nil && bytes.Equal(got, want)
}

func writeLocalFileAtomically(root *os.Root, rel string, data []byte, perm fs.FileMode, mtime interface{ IsZero() bool }) error {
	parent := filepath.Dir(rel)
	tmp := filepath.Join(parent, ".hotbed-pull-"+worker.NewCommandID(""))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = root.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmp, rel); err != nil {
		return err
	}
	published = true
	return nil
}
