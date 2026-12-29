// Package gitops is the git that hotbed runs: snapshotting an agent's
// worktree into a bundle on the client, and applying it in a workspace on the
// worker.
package gitops

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/semistrict/hotbed/internal/api"
)

// Git runs git in Dir, optionally as another user.
type Git struct {
	Dir  string
	Env  []string // added to the environment
	Cred *syscall.Credential
	// Command, when set, makes the git command for args in Dir (it runs
	// git somewhere else: in a workspace's rootfs, say); Cred is then not
	// used.
	Command func(ctx context.Context, dir string, args []string) (*exec.Cmd, error)
}

// maxOutput is the most of git's stdout Run and Lines keep, and
// maxStderr of its stderr an error says: a git a sandbox may have replaced
// (Git.Command) could write without end into the worker's memory.
const (
	maxOutput = 128 << 20
	maxStderr = 64 << 10
)

// cappedBuffer keeps what is written to it up to max bytes. Past them it
// keeps no more, notes it, and calls onOver (run's: kill git, which might
// never stop writing); the writer is never blocked. The buffer is not
// embedded: its ReadFrom, which io.Copy prefers, would write past max.
type cappedBuffer struct {
	buf    bytes.Buffer
	max    int
	over   bool
	onOver func()
}

func newCappedBuffer(max int) *cappedBuffer { return &cappedBuffer{max: max} }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n, room := len(p), b.max-b.buf.Len()
	if n > room {
		if !b.over && b.onOver != nil {
			b.onOver()
		}
		b.over = true
		p = p[:max(room, 0)]
	}
	b.buf.Write(p)
	return n, nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }

// Run runs git and returns its trimmed stdout.
func (g Git) Run(ctx context.Context, args ...string) (string, error) {
	out := newCappedBuffer(maxOutput)
	err := g.run(ctx, nil, out, args...)
	if out.over {
		// Killed for it: what it wrote is the error, not how it ended.
		return "", fmt.Errorf("git %s wrote over %d bytes", strings.Join(args, " "), maxOutput)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// ReadBlobs reads the exact contents of each blob OID in a single
// `git cat-file --batch` invocation, returning them in the same order as oids.
func (g Git) ReadBlobs(ctx context.Context, oids []string) ([]string, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	var in strings.Builder
	for _, oid := range oids {
		if err := ValidateSHA(oid); err != nil {
			return nil, fmt.Errorf("invalid blob oid %q: %w", oid, err)
		}
		in.WriteString(oid)
		in.WriteByte('\n')
	}
	out := newCappedBuffer(maxOutput)
	err := g.run(ctx, strings.NewReader(in.String()), out, "cat-file", "--batch")
	if out.over {
		return nil, fmt.Errorf("git cat-file --batch wrote over %d bytes", maxOutput)
	}
	if err != nil {
		return nil, err
	}
	rem := out.buf.Bytes()
	blobs := make([]string, 0, len(oids))
	for _, oid := range oids {
		nl := bytes.IndexByte(rem, '\n')
		if nl < 0 {
			return nil, fmt.Errorf("git cat-file --batch: truncated header for %s", oid)
		}
		header := string(rem[:nl])
		rem = rem[nl+1:]
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[1] != "blob" {
			return nil, fmt.Errorf("git cat-file --batch: unexpected header %q for %s", header, oid)
		}
		size, perr := strconv.Atoi(fields[2])
		if perr != nil || size < 0 || len(rem) < size+1 {
			return nil, fmt.Errorf("git cat-file --batch: truncated blob %s (want %d bytes, have %d)", oid, size, len(rem))
		}
		blobs = append(blobs, string(rem[:size]))
		rem = rem[size+1:] // consume trailing '\n' after blob contents
	}
	return blobs, nil
}

// Raw runs git and returns its stdout exactly as written, such as a blob's
// bytes.
func (g Git) Raw(ctx context.Context, args ...string) (string, error) {
	out := newCappedBuffer(maxOutput)
	err := g.run(ctx, nil, out, args...)
	if out.over {
		return "", fmt.Errorf("git %s wrote over %d bytes", strings.Join(args, " "), maxOutput)
	}
	if err != nil {
		return "", err
	}
	return out.String(), nil
}

// Lines runs git and returns its stdout's lines, as written: leading
// spaces, which say something in git status --porcelain, are kept.
func (g Git) Lines(ctx context.Context, args ...string) ([]string, error) {
	out := newCappedBuffer(maxOutput)
	err := g.run(ctx, nil, out, args...)
	if out.over {
		// Killed for it: what it wrote is the error, not how it ended.
		return nil, fmt.Errorf("git %s wrote over %d bytes", strings.Join(args, " "), maxOutput)
	}
	if err != nil {
		return nil, err
	}
	text := strings.TrimRight(out.String(), "\n")
	if text == "" {
		return nil, nil
	}
	return strings.Split(text, "\n"), nil
}

func (g Git) command(ctx context.Context, args ...string) (*exec.Cmd, *cappedBuffer, error) {
	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-c", "protocol.ext.allow=never")
	fullArgs = append(fullArgs, args...)
	var cmd *exec.Cmd
	if g.Command != nil {
		c, err := g.Command(ctx, g.Dir, fullArgs)
		if err != nil {
			return nil, nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		cmd = c
	} else {
		cmd = exec.CommandContext(ctx, "git", fullArgs...)
		cmd.Dir = g.Dir
		// Run git in its own process group so context cancellation kills child
		// processes too (e.g. git submodule update / fetch-pack / index-pack),
		// preventing orphaned children from racing with rollbackApply or a retry.
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: g.Cred,
			Setpgid:    true,
		}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		// Give pipe-draining goroutines ample headroom after a normal exit on
		// CPU/memory-starved hosts (e.g. 40 concurrent git processes under
		// -race where 5s triggered spurious exec.ErrWaitDelay on clean exits,
		// #20077) while still bounding truly leaked grandchildren. When ctx is
		// cancelled, cmd.Cancel already SIGKILLs the whole process group.
		cmd.WaitDelay = 30 * time.Second
	}
	cmd.Env = append(os.Environ(), g.Env...)
	stderr := newCappedBuffer(maxStderr)
	cmd.Stderr = stderr
	return cmd, stderr, nil
}

type gitRunError struct {
	args   []string
	err    error
	stderr string
}

func (e *gitRunError) Error() string {
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.args, " "), e.err, e.stderr)
}

func (e *gitRunError) Unwrap() error { return e.err }

func (g Git) run(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if out, ok := stdout.(*cappedBuffer); ok {
		out.onOver = cancel
	}
	cmd, stderr, err := g.command(ctx, args...)
	if err != nil {
		return err
	}
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
		return &gitRunError{args: args, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return nil
}

// stream runs git and passes its stdout pipe to fn without buffering all
// output in memory. If fn returns early with an error, git is canceled and
// waited on before stream returns.
func (g Git) stream(ctx context.Context, fn func(r io.Reader) error, args ...string) error {
	return g.streamWithStdin(ctx, nil, fn, args...)
}

func (g Git) streamWithStdin(ctx context.Context, stdin io.Reader, fn func(r io.Reader) error, args ...string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, stderr, err := g.command(ctx, args...)
	if err != nil {
		return err
	}
	cmd.Stdin = stdin
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	fnErr := fn(stdout)
	if fnErr != nil {
		cancel()
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := cmd.Wait()
	if fnErr != nil {
		return fnErr
	}
	if waitErr != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Snap is an agent's worktree, frozen as a commit that no branch points to,
// with each of its populated submodules frozen the same way, recursively:
// the commit's gitlinks name the submodules' snapshots, so its tree says
// the whole state.
type Snap struct {
	Root     string // the worktree's top directory
	Commit   string
	Tree     string
	Head     string // the worktree's HEAD, "" if unborn; Commit when it matches HEAD
	HeadTree string // HEAD's tree OID, "" if unborn
	Subs     []Sub  // its populated submodules
}

// Dirty reports whether the snapshotted worktree had uncommitted edits
// (including staged changes, untracked non-ignored files, unborn HEAD, or
// dirty submodules).
func (s Snap) Dirty() bool {
	return s.Head == "" || s.Tree != s.HeadTree
}

// WorktreeDirty reports whether the git worktree at dir has uncommitted edits
// (tracked modifications, staged changes, untracked non-ignored files, or
// dirty submodules). Fails safe (returns true) when git status fails.
func WorktreeDirty(ctx context.Context, dir string) bool {
	g := Git{Dir: dir, Env: []string{"GIT_TERMINAL_PROMPT=0"}}
	out, err := g.Run(ctx, "status", "--porcelain", "--ignore-submodules=none")
	if err != nil {
		return true
	}
	return strings.TrimSpace(out) != ""
}

// Sub is a submodule's snapshot, at Path in the worktree holding it.
type Sub struct {
	Path string // slash-separated, relative to the parent's Root
	Name string // its name in the parent's .gitmodules
	Snap
}

// Snapshot commits everything in the worktree containing dir (tracked and
// untracked files, minus ignored ones) without touching the agent's index,
// HEAD or branches: it stages into a copy of the index and writes a commit
// whose parent is HEAD. Each populated submodule is snapshotted first, the
// same way, and the commit records the submodule's snapshot.
func Snapshot(ctx context.Context, dir string) (Snap, error) {
	if os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_WORK_TREE") == "" {
		if absDir, err := filepath.Abs(dir); err == nil {
			if realDir, err := filepath.EvalSymlinks(absDir); err == nil {
				if gitDir := resolveGitDir(realDir); gitDir != "" && isGitDir(gitDir) {
					if realGitDir, err := filepath.EvalSymlinks(gitDir); err == nil {
						gitDir = realGitDir
					}
					return snapshot(ctx, realDir, gitDir, true)
				}
			}
		}
	}
	out, err := Git{Dir: dir}.Run(ctx, "rev-parse", "--show-toplevel", "--absolute-git-dir")
	if err != nil {
		return Snap{}, refused("%s is not in a git worktree", dir)
	}
	root, gitDir, ok := strings.Cut(out, "\n")
	if !ok || root == "" || gitDir == "" {
		return Snap{}, refused("%s is not in a git worktree", dir)
	}
	return snapshot(ctx, root, gitDir, true)
}

// copyIndex copies the index at src to dst with its mtime, which its stat
// cache is only good against: git hashes again a file whose mtime is not
// older than the index file's (racily clean), and a copy dated when it was
// made would pass as clean an edit that kept a file's size in the second
// the index was written.
func copyIndex(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// snapshot freezes the worktree at root. A worktree that matches HEAD is
// HEAD itself, unless always asks for a commit of it anyway. A snapshot
// commit takes HEAD's date, so the same state always makes the same commit,
// and a parent's tree changes only when a submodule's state does.
func snapshot(ctx context.Context, root, gitDir string, always bool) (Snap, error) {
	g := Git{Dir: root}
	// Read HEAD's commit/tree/timestamp concurrently with index scanning and
	// staging so it stays off Snapshot's critical path.
	headCtx, cancelHead := context.WithCancel(ctx)
	var (
		headWG   sync.WaitGroup
		headInfo string
		headErr  error
	)
	defer func() {
		cancelHead()
		headWG.Wait()
	}()
	headWG.Go(func() {
		headInfo, headErr = g.Run(headCtx, "log", "-1", "--format=%H %T %ct", "HEAD", "--")
	})

	paths, err := scanIndex(ctx, g, true)
	if err != nil {
		return Snap{}, err
	}
	snap := Snap{Root: root}
	var names map[string]string
	if len(paths) > 0 {
		if names, err = submoduleNames(ctx, g, ""); err != nil {
			return Snap{}, err
		}
	}
	var gitlinks strings.Builder
	for _, p := range paths {
		name, ok := names[p]
		if !ok {
			return Snap{}, refused("%s is a repo in the worktree that no .gitmodules entry names, so a workspace could not check it out", filepath.Join(root, p)).
				WithSuggestion("make it a submodule with git submodule add, or move it out of the worktree")
		}
		s, err := snapshot(ctx, filepath.Join(root, filepath.FromSlash(p)), "", false)
		if err != nil {
			return Snap{}, err
		}
		snap.Subs = append(snap.Subs, Sub{Path: p, Name: name, Snap: s})
		fmt.Fprintf(&gitlinks, "160000 %s\t%s\x00", s.Commit, p)
	}

	if gitDir == "" {
		if os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_WORK_TREE") == "" {
			if gd := resolveGitDir(root); gd != "" && isGitDir(gd) {
				gitDir = gd
			}
		}
		if gitDir == "" {
			gitDir, err = g.Run(ctx, "rev-parse", "--absolute-git-dir")
			if err != nil {
				return Snap{}, err
			}
		}
	}
	tmp, err := os.CreateTemp("", "hotbed-index-*")
	if err != nil {
		return Snap{}, err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	// Starting from the real index keeps its stat cache, so git add hashes
	// only files that changed.
	if err := copyIndex(filepath.Join(gitDir, "index"), tmp.Name()); errors.Is(err, os.ErrNotExist) {
		os.Remove(tmp.Name())
	} else if err != nil {
		return Snap{}, err
	}
	staged := Git{Dir: root, Env: []string{"GIT_INDEX_FILE=" + tmp.Name()}}
	if _, err := staged.Run(ctx, "add", "--all", "--", "."); err != nil {
		return Snap{}, err
	}
	// git add records a submodule's HEAD; the snapshot records its state.
	if gitlinks.Len() > 0 {
		if err := staged.run(ctx, strings.NewReader(gitlinks.String()), io.Discard, "update-index", "-z", "--index-info"); err != nil {
			return Snap{}, err
		}
	}
	if snap.Tree, err = staged.Run(ctx, "write-tree"); err != nil {
		return Snap{}, err
	}

	// Unsigned: a signature would differ each time, and so would the commit.
	args := []string{"commit-tree", "--no-gpg-sign", snap.Tree, "-m", "hotbed sync"}
	date := "@0 +0000"
	headWG.Wait()
	if headErr == nil && headInfo != "" {
		fields := strings.Fields(headInfo)
		if len(fields) == 3 {
			head, headTree, when := fields[0], fields[1], fields[2]
			snap.Head = head
			snap.HeadTree = headTree
			if headTree == snap.Tree && !always {
				snap.Commit = head
				return snap, nil
			}
			args = append(args, "-p", head)
			date = "@" + when + " +0000"
		}
	}
	env := append([]string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}, identity...)
	if snap.Commit, err = (Git{Dir: root, Env: env}).Run(ctx, args...); err != nil {
		return Snap{}, err
	}
	return snap, nil
}

// PinSubs keeps each submodule snapshot that is not its submodule's HEAD
// from gc, under ref prefix+commit in the submodule's repo, recursively:
// nothing else holds it, though the snapshot's commit names it.
func (s Snap) PinSubs(ctx context.Context, prefix string) error {
	if strings.HasPrefix(prefix, "-") {
		return fmt.Errorf("invalid ref prefix %q: must not start with '-'", prefix)
	}
	for _, sub := range s.Subs {
		if sub.Commit == sub.Head {
			continue // so are its submodules: its tree pins them
		}
		if err := ValidateSHA(sub.Commit); err != nil {
			return fmt.Errorf("submodule %s: %w", sub.Path, err)
		}
		if _, err := (Git{Dir: sub.Root}).Run(ctx, "update-ref", "--", prefix+sub.Commit, sub.Commit); err != nil {
			return err
		}
		if err := sub.PinSubs(ctx, prefix); err != nil {
			return err
		}
	}
	return nil
}

// gitmodulesPaths extracts declared submodule `path = ...` values from
// <dir>/.gitmodules directly in Go so submodule inspection and populated-
// submodule checks can scope `git ls-files --stage -z -- <paths...>` to those
// entries instead of streaming the entire tracked index on large repositories
// (e.g. 80k-file kernel trees). Returns ok=false on missing/unreadable files,
// config includes, line continuations, or escapes so callers fall back to an
// unscoped index scan.
type gitmoduleEntry struct {
	name       string
	path       string
	updateNone bool
}

// gitmodulesEntries parses .gitmodules into submodule entries (name, path, and
// whether update = none is set). Returns ok=false on missing/unreadable files,
// config includes, line continuations, or escapes so callers fall back to git.
func gitmodulesEntries(dir string) ([]gitmoduleEntry, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, ".gitmodules"))
	if err != nil {
		return nil, false
	}
	var entries []gitmoduleEntry
	seen := map[string]bool{}
	inSubmodule := false
	var cur gitmoduleEntry
	flush := func() {
		if !inSubmodule || cur.path == "" {
			return
		}
		if !seen[cur.path] {
			seen[cur.path] = true
			entries = append(entries, cur)
		}
		cur = gitmoduleEntry{}
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed[0] == '#' || trimmed[0] == ';' {
			continue
		}
		if strings.HasSuffix(trimmed, `\`) {
			return nil, false
		}
		if trimmed[0] == '[' {
			flush()
			end := strings.IndexByte(trimmed, ']')
			if end < 0 {
				return nil, false
			}
			rest := strings.TrimSpace(trimmed[end+1:])
			if rest != "" && rest[0] != '#' && rest[0] != ';' {
				return nil, false
			}
			header := strings.TrimSpace(trimmed[1:end])
			sec, sub, ok := parseGitConfigSectionHeader(header)
			if !ok {
				return nil, false
			}
			secLower := strings.ToLower(sec)
			if secLower == "include" || secLower == "includeif" {
				return nil, false
			}
			inSubmodule = secLower == "submodule"
			cur = gitmoduleEntry{name: sub}
			continue
		}
		if !inSubmodule {
			continue
		}
		k, v, hasEq := strings.Cut(trimmed, "=")
		if !hasEq {
			continue
		}
		key := strings.TrimSpace(k)
		if strings.EqualFold(key, "update") {
			val := stripGitConfigValueComment(v)
			if strings.Contains(val, `\`) {
				return nil, false
			}
			cur.updateNone = strings.EqualFold(val, "none")
			continue
		}
		if !strings.EqualFold(key, "path") {
			continue
		}
		v = strings.TrimSpace(v)
		if strings.ContainsAny(v, `\#;`) {
			return nil, false
		}
		if strings.HasPrefix(v, `"`) {
			if len(v) < 2 || !strings.HasSuffix(v, `"`) || strings.Contains(v[1:len(v)-1], `"`) {
				return nil, false
			}
			v = v[1 : len(v)-1]
		} else if strings.Contains(v, `"`) {
			return nil, false
		}
		v = strings.TrimRight(v, "/")
		if v == "" || strings.HasPrefix(v, "/") || strings.Contains(v, "..") {
			return nil, false
		}
		cur.path = v
	}
	flush()
	return entries, true
}

func gitmodulesPaths(dir string) ([]string, bool) {
	entries, ok := gitmodulesEntries(dir)
	if !ok {
		return nil, false
	}
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.path
	}
	return paths, true
}

// populatedSubmodules lists the submodules checked out in g.Dir's worktree:
// the gitlinks in its index whose directory holds a repo.
func populatedSubmodules(ctx context.Context, g Git) ([]string, error) {
	if declared, ok := gitmodulesPaths(g.Dir); ok && len(declared) > 0 {
		var present []string
		for _, p := range declared {
			if _, statErr := os.Lstat(filepath.Join(g.Dir, filepath.FromSlash(p), ".git")); statErr == nil {
				present = append(present, p)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return nil, statErr
			}
		}
		if len(present) == 0 {
			return nil, nil
		}
		return scanIndexPaths(ctx, g, false, present)
	}
	return scanIndex(ctx, g, false)
}

// scanIndex scans the worktree index in a single streaming `git ls-files`
// invocation: when refuseHidden is true it passes `-v` and refuses entries
// marked skip-worktree or assume-unchanged (which hide real edits from
// `git add`), and returns the paths of populated submodules (160000 gitlinks
// whose directory holds `.git`).
func scanIndex(ctx context.Context, g Git, refuseHidden bool) ([]string, error) {
	return scanIndexPaths(ctx, g, refuseHidden, nil)
}

func scanIndexPaths(ctx context.Context, g Git, refuseHidden bool, scopePaths []string) ([]string, error) {
	var args []string
	if len(scopePaths) > 0 {
		args = append(args, "--literal-pathspecs")
	}
	if refuseHidden {
		args = append(args, "ls-files", "-v", "--stage", "-z")
	} else {
		args = append(args, "ls-files", "--stage", "-z")
	}
	if len(scopePaths) > 0 {
		args = append(args, "--")
		args = append(args, scopePaths...)
	}
	var paths []string
	var scanErr error
	err := g.stream(ctx, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64*1024)
		for {
			entry, err := br.ReadBytes(0)
			if len(entry) > 0 {
				if entry[len(entry)-1] == 0 {
					entry = entry[:len(entry)-1]
				}
				tab := bytes.IndexByte(entry, '\t')
				if tab > 0 {
					meta := entry[:tab]
					if refuseHidden {
						if tab < 2 {
							goto next
						}
						tag := entry[0]
						if tag == 'S' || (tag >= 'a' && tag <= 'z') {
							p := string(entry[tab+1:])
							scanErr = refused("%s is marked skip-worktree or assume-unchanged, so its edits would not sync", filepath.Join(g.Dir, filepath.FromSlash(p))).
								WithSuggestion("clear the marks with git update-index --no-skip-worktree --no-assume-unchanged")
							return scanErr
						}
						meta = entry[2:tab]
					}
					// meta is "<mode> <oid> <stage>"; a conflicted gitlink is listed once per stage.
					if bytes.HasPrefix(meta, []byte("160000 ")) {
						p := string(entry[tab+1:])
						if !slices.Contains(paths, p) {
							if _, statErr := os.Lstat(filepath.Join(g.Dir, filepath.FromSlash(p), ".git")); statErr == nil {
								paths = append(paths, p)
							} else if !errors.Is(statErr, os.ErrNotExist) {
								scanErr = statErr
								return scanErr
							}
						}
					}
				}
			}
		next:
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}, args...)
	if scanErr != nil {
		return nil, scanErr
	}
	if err != nil {
		return nil, err
	}
	return paths, nil
}

// submoduleNames maps each submodule's path to its name, as .gitmodules
// says: the worktree's, or with rev, the one in that commit.
func submoduleNames(ctx context.Context, g Git, rev string) (map[string]string, error) {
	src := []string{"--file", filepath.Join(g.Dir, ".gitmodules")}
	if rev != "" {
		if err := ValidateSHA(rev); err != nil {
			return nil, fmt.Errorf("invalid revision: %w", err)
		}
		ok, err := hasObject(ctx, g, rev+":.gitmodules", "blob", false)
		if err != nil {
			return nil, err
		}
		if !ok {
			return map[string]string{}, nil
		}
		src = []string{"--blob", rev + ":.gitmodules"}
	} else if _, err := os.Stat(src[1]); errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	var out bytes.Buffer
	args := append(append([]string{"config", "-z"}, src...), "--get-regexp", `^submodule\..*\.path$`)
	if err := g.run(ctx, nil, &out, args...); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return map[string]string{}, nil // no submodule in it
		}
		return nil, err
	}
	names := map[string]string{}
	for _, rec := range strings.Split(out.String(), "\x00") {
		key, path, ok := strings.Cut(rec, "\n")
		if !ok {
			continue
		}
		names[path] = strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
	}
	return names, nil
}

// identity lets commit-tree run where no user.name is configured.
var identity = []string{
	"GIT_AUTHOR_NAME=hotbed", "GIT_AUTHOR_EMAIL=hotbed@localhost",
	"GIT_COMMITTER_NAME=hotbed", "GIT_COMMITTER_EMAIL=hotbed@localhost",
}

// SyncRef is the ref a bundle carries a snapshot under.
const SyncRef = "refs/hotbed/sync"

// BaseRef pins the workspace's base commit during automatic packfile
// compaction so git gc never prunes bundle prerequisites.
const BaseRef = "refs/hotbed/base"

// CompactPackThreshold is the number of non-promisor packfiles in
// .git/objects/pack at which Apply runs git gc to consolidate accumulated
// sync packs (each `git bundle unbundle` creates one new packfile).
// Overridden in tests.
var CompactPackThreshold = 16

// ApplyTimings records sub-phase durations and packfile counts for ApplyWithTimings.
type ApplyTimings struct {
	Unbundle    time.Duration
	Checkout    time.Duration
	Submodules  time.Duration
	Diff        time.Duration
	Compact     time.Duration
	PacksBefore int
	PacksAfter  int
}

// SubBundle carries a submodule's snapshot that the workspace could not get
// otherwise.
type SubBundle struct {
	Path   string // slash-separated, relative to the top worktree
	Commit string
	Data   []byte // a git bundle of Commit
}

// AnchorCommit returns the upstream anchor commit of the worktree at dir —
// merge-base(HEAD, origin/<default>) when an origin default ref exists, else
// HEAD — along with its committer timestamp (unix seconds). Best-effort:
// returns ("", 0) when dir is not a repo or has no commits.
func AnchorCommit(ctx context.Context, dir string) (string, int64) {
	g := Git{Dir: dir}
	var gitDir, headOID string
	var isReftable bool
	if os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_WORK_TREE") == "" {
		if absDir, err := filepath.Abs(dir); err == nil {
			if gd := resolveGitDir(absDir); gd != "" && isGitDir(gd) {
				gitDir = gd
				headOID = readHEADFromGitDir(gd)
				_, rtErr := os.Stat(filepath.Join(gitCommonDir(gd), "reftable"))
				isReftable = rtErr == nil
			}
		}
	}
	var commit string
	seen := make([]string, 0, 3)
	tryRef := func(ref string) bool {
		if ref == "" || slices.Contains(seen, ref) {
			return false
		}
		seen = append(seen, ref)
		if gitDir != "" && !isReftable {
			refOID := readRefFromGitDir(gitDir, ref)
			if refOID == "" {
				return false
			}
			if headOID != "" && strings.EqualFold(headOID, refOID) {
				commit = headOID
				return true
			}
		}
		if mb, err := g.Run(ctx, "merge-base", "HEAD", ref); err == nil && ValidateSHA(mb) == nil {
			commit = mb
			return true
		}
		return false
	}
	var sym string
	if gitDir != "" && !isReftable {
		sym = readSymRefFromGitDir(gitDir, "refs/remotes/origin/HEAD")
	} else if out, err := g.Run(ctx, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil && out != "" {
		sym = out
	}
	if sym != "" {
		tryRef(sym)
	}
	if commit == "" {
		for _, cand := range []string{"refs/remotes/origin/main", "refs/remotes/origin/master"} {
			if tryRef(cand) {
				break
			}
		}
	}
	if commit == "" {
		if headOID != "" {
			commit = headOID
		} else if head, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil && ValidateSHA(head) == nil {
			commit = head
		}
	}
	if commit == "" {
		return "", 0
	}
	tsStr, err := g.Run(ctx, "show", "--no-patch", "--format=%ct", commit, "--")
	if err != nil {
		return commit, 0
	}
	ts, _ := strconv.ParseInt(strings.TrimSpace(tsStr), 10, 64)
	return commit, ts
}

// BundleResult is what BundleForSync wrote to w.
type BundleResult struct {
	// Commit is the commit carried under SyncRef in the bundle: snap.Commit
	// for an incremental bundle, or a parentless tree-only commit when base
	// was empty or absent locally.
	Commit string
	// HasAnchor is true when the bundle preserves the caller's commit history
	// (including its upstream anchor commit), false for a tree-only bundle.
	HasAnchor bool
	Subs      []SubBundle
}

// BundleForSync writes a git bundle of snap to w against base. See
// BundleForSyncWithHave for bundling incrementally against both base and a
// previously synced workspace HEAD.
func BundleForSync(ctx context.Context, snap Snap, base string, w io.Writer) (BundleResult, error) {
	return BundleForSyncWithHave(ctx, snap, base, "", w)
}

// BundleForSyncWithHave writes a git bundle of snap to w. When base is
// non-empty, present in snap's repo, and shares history with snap.Commit, it
// writes a compact incremental bundle preserving the caller's commit history
// (HasAnchor=true). When have (the workspace's currently checked-out commit,
// pinned by SyncRef) is also present locally and differs from base, the bundle
// excludes everything already reachable from have and diffs against have^{tree}
// so repeated syncs after a large uncommitted or branch diff only carry the
// files that changed since the previous sync.
//
// When base is absent locally or has no common ancestor with snap.Commit (e.g.
// a warm base captured from an earlier tree-only "hotbed sync" commit, board
// 15815), it writes a synthetic tree-only commit parented on have (when
// present) or base (when present) and bundles only the tree diff
// (HasAnchor=false) instead of shipping full repository history.
func BundleForSyncWithHave(ctx context.Context, snap Snap, base, have string, w io.Writer) (BundleResult, error) {
	return BundleForSyncWithExtraObjects(ctx, snap, base, have, nil, w)
}

// BundleForSyncWithExtraObjects is BundleForSyncWithHave, additionally packing
// every object in extraOIDs (and any descendant subtrees/blobs reachable from
// tree OIDs in extraOIDs) so a partial-clone workspace missing promisor
// objects from its base/HEAD can hydrate them offline in one round trip (#19280).
func BundleForSyncWithExtraObjects(ctx context.Context, snap Snap, base, have string, extraOIDs []string, w io.Writer) (BundleResult, error) {
	if err := ValidateSHA(snap.Commit); err != nil {
		return BundleResult{}, fmt.Errorf("invalid snapshot commit: %w", err)
	}
	for _, oidHex := range extraOIDs {
		if err := ValidateSHA(oidHex); err != nil {
			return BundleResult{}, fmt.Errorf("invalid extra object ID: %w", err)
		}
	}
	g := Git{Dir: snap.Root}
	baseValid := base != "" && ValidateSHA(base) == nil
	haveValid := have != "" && !strings.EqualFold(have, base) && ValidateSHA(have) == nil
	baseMatchesSnap := baseValid && ((snap.Head != "" && strings.EqualFold(base, snap.Head)) || strings.EqualFold(base, snap.Commit))
	haveMatchesSnap := haveValid && ((snap.Head != "" && strings.EqualFold(have, snap.Head)) || strings.EqualFold(have, snap.Commit))
	var basePresent, havePresent bool
	var err error
	switch {
	case baseMatchesSnap && haveMatchesSnap:
		basePresent, havePresent = true, true
	case baseMatchesSnap && haveValid:
		basePresent = true
		havePresent, err = hasCommit(ctx, g, have)
	case baseMatchesSnap:
		basePresent = true
	case baseValid && haveMatchesSnap:
		basePresent, err = hasCommit(ctx, g, base)
		havePresent = true
	case baseValid && haveValid:
		var present []bool
		present, err = hasCommits(ctx, g, base, have)
		if err == nil {
			basePresent, havePresent = present[0], present[1]
		}
	case baseValid:
		basePresent, err = hasCommit(ctx, g, base)
	case haveMatchesSnap:
		havePresent = true
	case haveValid:
		havePresent, err = hasCommit(ctx, g, have)
	}
	if err != nil {
		return BundleResult{}, err
	}
	commonAnchor := false
	if basePresent {
		if baseMatchesSnap {
			commonAnchor = true
		} else {
			commonAnchor, err = hasCommonAncestor(ctx, g, snap.Commit, base)
			if err != nil {
				return BundleResult{}, err
			}
		}
	}
	if commonAnchor {
		haveCommit := ""
		subBase := base
		if havePresent {
			haveCommit = have
			subBase = have
		}
		if err := bundleWithHave(ctx, g, snap.Commit, base, haveCommit, extraOIDs, w); err != nil {
			return BundleResult{}, err
		}
		var subs []SubBundle
		if err := bundleSubs(ctx, snap, subBase, "", &subs); err != nil {
			return BundleResult{}, err
		}
		return BundleResult{Commit: snap.Commit, HasAnchor: true, Subs: subs}, nil
	}
	if err := ValidateSHA(snap.Tree); err != nil {
		return BundleResult{}, fmt.Errorf("invalid snapshot tree: %w", err)
	}
	date := "@0 +0000"
	if when, err := g.Run(ctx, "show", "--no-patch", "--format=%ct", snap.Commit, "--"); err == nil && when != "" {
		date = "@" + strings.TrimSpace(when) + " +0000"
	}
	env := append([]string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}, identity...)
	commitTreeArgs := []string{"commit-tree", "--no-gpg-sign"}
	bundleBase := ""
	switch {
	case havePresent:
		commitTreeArgs = append(commitTreeArgs, "-p", have)
		bundleBase = have
	case basePresent:
		commitTreeArgs = append(commitTreeArgs, "-p", base)
		bundleBase = base
	}
	commitTreeArgs = append(commitTreeArgs, snap.Tree, "-m", "hotbed sync")
	treeCommit, err := (Git{Dir: snap.Root, Env: env}).Run(ctx, commitTreeArgs...)
	if err != nil {
		return BundleResult{}, fmt.Errorf("create tree-only sync commit: %w", err)
	}
	if err := bundleWithHave(ctx, g, treeCommit, bundleBase, "", extraOIDs, w); err != nil {
		return BundleResult{}, err
	}
	var subs []SubBundle
	if err := bundleSubs(ctx, snap, bundleBase, "", &subs); err != nil {
		return BundleResult{}, err
	}
	return BundleResult{Commit: treeCommit, HasAnchor: false, Subs: subs}, nil
}

// Bundle writes to w a git bundle of snap's commit that leaves out
// everything the workspace's base already has, and returns a bundle for
// each submodule snapshot the workspace needs, parents before their
// submodules. The worktree must have the base commit.
func Bundle(ctx context.Context, snap Snap, base string, w io.Writer) ([]SubBundle, error) {
	if err := ValidateSHA(snap.Commit); err != nil {
		return nil, fmt.Errorf("invalid snapshot commit: %w", err)
	}
	if err := ValidateSHA(base); err != nil {
		return nil, fmt.Errorf("invalid base commit: %w", err)
	}
	g := Git{Dir: snap.Root}
	ok, err := hasCommit(ctx, g, base)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, refused("this checkout does not have the workspace's base commit %s", base).
			WithSuggestion("git fetch the branch the base follows, then sync again")
	}
	if err := bundle(ctx, g, snap.Commit, base, w); err != nil {
		return nil, err
	}
	var subs []SubBundle
	if err := bundleSubs(ctx, snap, base, "", &subs); err != nil {
		return nil, err
	}
	return subs, nil
}

// bundleSubs adds a bundle of each of snap's submodule snapshots,
// recursively, that the workspace has no other way to get. base is the
// commit of snap's repo that the workspace has, or "" if that is unknown
// here.
//
// The workspace's base checked out every submodule at the commit base
// records for it (found by name, which a move keeps), so a bundle leaves
// that out when this checkout has it. Without
// it, a commit already on the submodule's origin is left for the
// workspace's git submodule update to fetch, and anything else, such as a
// new submodule's snapshot, goes whole.
func bundleSubs(ctx context.Context, snap Snap, base, prefix string, out *[]SubBundle) error {
	g := Git{Dir: snap.Root}
	basePaths := map[string]string{} // name to path, in base
	if base != "" && len(snap.Subs) > 0 {
		names, err := submoduleNames(ctx, g, base)
		if err != nil {
			return err
		}
		for path, name := range names {
			basePaths[name] = path
		}
	}
	for _, s := range snap.Subs {
		sg := Git{Dir: s.Root}
		had := ""
		if path, ok := basePaths[s.Name]; ok {
			var err error
			if had, err = gitlink(ctx, g, base, path); err != nil {
				return err
			}
		}
		if had != "" {
			ok, err := hasCommit(ctx, sg, had)
			if err != nil {
				return err
			}
			if !ok {
				had = ""
			}
		}
		if had != "" {
			if s.Commit == had {
				continue // unchanged from the workspace's base
			}
			missing, err := sg.Run(ctx, "rev-list", "--max-count=1", s.Commit, "--not", had, "--")
			if err != nil {
				return err
			}
			if missing == "" {
				// s.Commit is an ancestor of had (e.g. a clean rewind). On a
				// --filter=blob:none workspace at had, commit s.Commit is
				// present locally but blobs/trees from s.Commit^{tree} that
				// changed before had are missing, so bundle them unless the
				// two commits have identical trees.
				trees, err := sg.Lines(ctx, "rev-parse", s.Commit+"^{tree}", had+"^{tree}")
				if err != nil || len(trees) < 2 {
					return err
				}
				if trees[0] == trees[1] {
					continue
				}
			}
		} else {
			missing, err := sg.Run(ctx, "rev-list", "--max-count=1", s.Commit, "--not", "--remotes=origin", "--")
			if err != nil {
				return err
			}
			if missing == "" {
				continue // its origin has it
			}
		}
		var b bytes.Buffer
		if err := bundle(ctx, sg, s.Commit, had, &b); err != nil {
			return fmt.Errorf("bundle submodule %s: %w", prefix+s.Path, err)
		}
		*out = append(*out, SubBundle{Path: prefix + s.Path, Commit: s.Commit, Data: b.Bytes()})
		if err := bundleSubs(ctx, s.Snap, had, prefix+s.Path+"/", out); err != nil {
			return err
		}
	}
	return nil
}

// bundle writes a git bundle of commit, carried under SyncRef, without what
// base (if given) has.
//
// git bundle create takes refs, not commits, so SyncRef must name commit
// in some repo, but never in g's: its refs are shared by every sync from it
// (each of its linked worktrees, each concurrent run), and one sync's
// SyncRef would land in another's bundle (board 9224). Each bundle is made
// in a throwaway repo of its own that borrows g's objects.
//
// Worker base checkouts are blobless partial clones (--filter=blob:none)
// checked out at base (or a later synced commit `have`): they have all commits
// and trees reachable from base/have and the blobs in the checked-out tree,
// but NOT blobs from older ancestors that were modified or deleted earlier.
// Apply runs without network or credentials, so whenever prerequisites exist we
// build a non-thin bundle carrying commit's new history excluding base/have plus
// every tree and blob in commit^{tree} absent from the workspace's checked-out
// tree, ensuring index-pack and checkout never trigger promisor fetches. When
// commit has no common history with any excluded commit (orphan branch), we
// emit a full bundle with no prerequisites.
func bundle(ctx context.Context, g Git, commit, base string, w io.Writer) error {
	return bundleWithHave(ctx, g, commit, base, "", nil, w)
}

func bundleCreateWithScratch(ctx context.Context, g Git, commit string, extraArgs []string, w io.Writer) error {
	scratch, err := borrowObjects(ctx, g, len(commit) == 64)
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch.Dir)
	if _, err := scratch.Run(ctx, "update-ref", "--", SyncRef, commit); err != nil {
		return err
	}
	args := make([]string, 0, 6+len(extraArgs))
	args = append(args, "-c", "pack.useBitmaps=false", "bundle", "create", "--quiet", "-", SyncRef)
	args = append(args, extraArgs...)
	return scratch.run(ctx, nil, w, args...)
}

func bundleWithHave(ctx context.Context, g Git, commit, base, have string, extraOIDs []string, w io.Writer) error {
	if err := ValidateSHA(commit); err != nil {
		return fmt.Errorf("invalid commit: %w", err)
	}
	if base != "" {
		if err := ValidateSHA(base); err != nil {
			return fmt.Errorf("invalid base: %w", err)
		}
	}
	if have != "" {
		if err := ValidateSHA(have); err != nil {
			return fmt.Errorf("invalid have commit: %w", err)
		}
		if strings.EqualFold(have, base) {
			have = ""
		}
	}
	if base == "" && have == "" {
		return bundleCreateWithScratch(ctx, g, commit, nil, w)
	}

	excludes := make([]string, 0, 2)
	if base != "" {
		excludes = append(excludes, base)
	}
	if have != "" {
		excludes = append(excludes, have)
	}
	// treeAnchor is the commit whose working tree is currently checked out in
	// the workspace: prefer have (the last synced commit, guaranteed locally
	// materialized on disk) over base (which on an auto-captured partial clone
	// may only be an upstream anchor whose tree blobs are not all local).
	treeAnchor := base
	if have != "" {
		treeAnchor = have
	}

	revArgs := make([]string, 0, 5+len(excludes))
	revArgs = append(revArgs, "-c", "pack.useBitmaps=false", "rev-list", "--boundary", commit)
	for _, ex := range excludes {
		revArgs = append(revArgs, "^"+ex)
	}
	revArgs = append(revArgs, "--")

	var boundaries []string
	interesting := 0
	if err := g.stream(ctx, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64*1024)
		for {
			line, err := br.ReadSlice('\n')
			if len(line) > 0 {
				line = bytes.TrimRight(line, "\r\n")
				if sha, ok := bytes.CutPrefix(line, []byte("-")); ok {
					if len(sha) > 0 {
						boundaries = append(boundaries, string(sha))
					}
				} else if len(line) > 0 {
					interesting++
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("read rev-list --boundary: %w", err)
			}
		}
	}, revArgs...); err != nil {
		return err
	}
	// If commit is a strict ancestor of an excluded commit (interesting == 0,
	// commit != treeAnchor), or the workspace explicitly asked us to hydrate
	// missing promisor objects (len(extraOIDs) > 0), git bundle create would
	// refuse with an empty bundle, yet a --filter=blob:none clone at treeAnchor
	// may lack blobs/trees from commit^{tree}.
	if interesting == 0 && (!strings.EqualFold(commit, treeAnchor) || len(extraOIDs) > 0) {
		return writeSelfContainedBundle(ctx, g, commit, treeAnchor, []string{treeAnchor}, excludes, interesting, extraOIDs, w)
	}
	// If commit == treeAnchor with no extra objects to hydrate, let git bundle
	// create report its standard empty-bundle error.
	if interesting == 0 {
		return bundleCreateWithScratch(ctx, g, commit, []string{"^" + treeAnchor}, w)
	}
	// Orphan history with no common ancestor with any excluded commit: pack the
	// full history with no prerequisites.
	if len(boundaries) == 0 {
		return bundleCreateWithScratch(ctx, g, commit, nil, w)
	}
	// Always use writeSelfContainedBundle (non-thin pack-objects) whenever we
	// have prerequisites, including the common linear case where boundaries == [base].
	// An auto-captured workspace base records its upstream anchor commit as `base`
	// while its working tree was checked out at a synced commit, so a
	// `--filter=blob:none` partial clone may lack blobs from `base^{tree}` (or
	// earlier ancestors). A thin bundle from `git bundle create` thin-deltas
	// against those missing blobs, forcing `git bundle unbundle`
	// (`index-pack --fix-thin`) into serialized HTTPS promisor fetches from
	// GitHub (30-107s per sync) and creating extra promisor packfiles.
	return writeSelfContainedBundle(ctx, g, commit, treeAnchor, boundaries, excludes, interesting, extraOIDs, w)
}

// oid is a compact binary git object ID: 20 bytes for SHA-1 (trailing 12 bytes
// zero) or 32 bytes for SHA-256. Fixed-size byte arrays avoid per-OID heap
// allocations and GC pointer scanning on large trees and histories.
type oid [32]byte

func parseOID(hexBytes []byte, expectedHexLen int) (oid, error) {
	if len(hexBytes) != expectedHexLen || (expectedHexLen != 40 && expectedHexLen != 64) {
		return oid{}, fmt.Errorf("unexpected git object ID %q (len %d, want %d)", string(hexBytes), len(hexBytes), expectedHexLen)
	}
	var id oid
	if _, err := hex.Decode(id[:expectedHexLen/2], hexBytes); err != nil {
		return oid{}, fmt.Errorf("invalid git object ID %q: %w", string(hexBytes), err)
	}
	return id, nil
}

// writeSelfContainedBundle writes a non-thin git bundle of commit with
// prerequisites boundaries. Every object reachable from commit excluding
// excludes and treeAnchor^{tree}, plus every tree and blob in commit^{tree}
// changed or added relative to treeAnchor^{tree}, is streamed directly into
// pack-objects without --thin, so index-pack and checkout on a
// --filter=blob:none clone at treeAnchor never need to fetch any ancestor blob
// from a promisor remote.
func writeSelfContainedBundle(ctx context.Context, g Git, commit, treeAnchor string, boundaries, excludes []string, interesting int, extraOIDs []string, w io.Writer) error {
	hexLen := len(commit)
	rootTrees, err := g.Lines(ctx, "rev-parse", treeAnchor+"^{tree}", commit+"^{tree}")
	if err != nil {
		return err
	}
	if len(rootTrees) < 2 {
		return fmt.Errorf("resolve root trees for %s and %s: got %d lines", treeAnchor, commit, len(rootTrees))
	}
	anchorTree, commitTree := rootTrees[0], rootTrees[1]

	var hdr bytes.Buffer
	if hexLen == 64 {
		hdr.WriteString("# v3 git bundle\n@object-format=sha256\n")
	} else {
		hdr.WriteString("# v2 git bundle\n")
	}
	for _, b := range boundaries {
		fmt.Fprintf(&hdr, "-%s\n", b)
	}
	fmt.Fprintf(&hdr, "%s %s\n\n", commit, SyncRef)
	if _, err := w.Write(hdr.Bytes()); err != nil {
		return err
	}

	packCtx, cancelPack := context.WithCancel(ctx)
	defer cancelPack()

	packCmd, packStderr, err := g.command(packCtx, "-c", "pack.useBitmaps=false", "pack-objects", "--stdout", "--quiet")
	if err != nil {
		return err
	}
	packCmd.Stdout = w
	packIn, err := packCmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("git pack-objects: %w", err)
	}
	if err := packCmd.Start(); err != nil {
		return fmt.Errorf("git pack-objects: %w", err)
	}

	bw := bufio.NewWriterSize(packIn, 64*1024)
	var writeErr error
	emittedCount := 0
	writeHex := func(hexBytes []byte) error {
		if _, err := bw.Write(hexBytes); err != nil {
			writeErr = err
			return err
		}
		if err := bw.WriteByte('\n'); err != nil {
			writeErr = err
			return err
		}
		emittedCount++
		return nil
	}

	// Phase 1: stream every tree and blob added or changed from anchorTree to
	// commitTree via `git diff-tree -r -t --no-renames --no-abbrev --raw -z`,
	// which skips identical subtrees in O(changed paths) instead of walking
	// both full repository trees. Record only those emitted OIDs in
	// treeEmitted so Phase 2 skips duplicates in O(changed paths) memory.
	treeEmitted := make(map[oid]struct{})
	var feedErr error
	if commitTree != anchorTree {
		feedErr = streamTreeDiffObjects(ctx, g, anchorTree, commitTree, func(id oid, hexBytes []byte) error {
			if _, dup := treeEmitted[id]; dup {
				return nil
			}
			treeEmitted[id] = struct{}{}
			return writeHex(hexBytes)
		})
	}

	// Phase 2: emit the remaining commit(s) and any intermediate-commit objects
	// not already covered by Phase 1.
	// - When interesting == 0 (strict-ancestor rewind), commit is already in
	//   excludes, so rev-list --objects would emit nothing.
	// - When interesting == 1 (the common single-snapshot case directly on top
	//   of base/have), commit itself is the only new commit and Phase 1 already
	//   emitted every tree/blob in commitTree that differs from anchorTree;
	//   emitting commit directly skips a full-tree `git rev-list --objects` fork.
	// - When interesting >= 2, stream `git rev-list --objects` excluding
	//   excludes and ^anchorTree to capture intermediate commits and their objects.
	if feedErr == nil {
		switch {
		case interesting == 0:
			// Nothing to add beyond Phase 1 (line below emits commit if empty).
		case interesting == 1:
			feedErr = writeHex([]byte(commit))
		default:
			revObjArgs := make([]string, 0, 7+len(excludes))
			revObjArgs = append(revObjArgs, "-c", "pack.useBitmaps=false", "rev-list", "--objects", "--no-object-names", commit)
			for _, ex := range excludes {
				revObjArgs = append(revObjArgs, "^"+ex)
			}
			revObjArgs = append(revObjArgs, "^"+anchorTree, "--")
			feedErr = g.stream(ctx, func(r io.Reader) error {
				br := bufio.NewReaderSize(r, 64*1024)
				for {
					line, err := br.ReadSlice('\n')
					if len(line) > 0 {
						line = bytes.TrimRight(line, "\r\n")
						if len(line) > 0 {
							id, parseErr := parseOID(line, hexLen)
							if parseErr != nil {
								return parseErr
							}
							if _, dup := treeEmitted[id]; !dup {
								if werr := writeHex(line); werr != nil {
									return werr
								}
							}
						}
					}
					if errors.Is(err, io.EOF) {
						return nil
					}
					if err != nil {
						return fmt.Errorf("read rev-list output: %w", err)
					}
				}
			}, revObjArgs...)
		}
	}

	// Phase 3: hydrate any extra missing objects requested by a partial-clone
	// workspace (#19280). Expanding through `rev-list --objects --stdin` packs
	// both missing blobs and any missing subtrees along with all descendants
	// beneath them in a single round trip.
	if feedErr == nil && len(extraOIDs) > 0 {
		var stdin bytes.Buffer
		for _, oidHex := range extraOIDs {
			stdin.WriteString(oidHex)
			stdin.WriteByte('\n')
		}
		feedErr = g.streamWithStdin(ctx, &stdin, func(r io.Reader) error {
			br := bufio.NewReaderSize(r, 64*1024)
			for {
				line, err := br.ReadSlice('\n')
				if len(line) > 0 {
					line = bytes.TrimRight(line, "\r\n")
					if len(line) > 0 {
						id, parseErr := parseOID(line, hexLen)
						if parseErr != nil {
							return parseErr
						}
						if _, dup := treeEmitted[id]; !dup {
							treeEmitted[id] = struct{}{}
							if werr := writeHex(line); werr != nil {
								return werr
							}
						}
					}
				}
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return fmt.Errorf("read rev-list extra objects: %w", err)
				}
			}
		}, "-c", "pack.useBitmaps=false", "rev-list", "--objects", "--no-object-names", "--stdin")
	}

	// If neither phase emitted anything (e.g. a rewind whose tree objects all
	// exist under a subtree of base), emit commit itself so the bundle carries
	// a non-empty packfile.
	if feedErr == nil && emittedCount == 0 {
		feedErr = writeHex([]byte(commit))
	}

	if feedErr == nil {
		if err := bw.Flush(); err != nil {
			writeErr = err
			feedErr = err
		}
	}
	if feedErr != nil {
		cancelPack()
		_ = packIn.Close()
		waitErr := packCmd.Wait()
		if writeErr != nil && waitErr != nil {
			return fmt.Errorf("git pack-objects: %w: %s", waitErr, strings.TrimSpace(packStderr.String()))
		}
		return feedErr
	}
	if err := packIn.Close(); err != nil {
		cancelPack()
		_ = packCmd.Wait()
		return fmt.Errorf("git pack-objects: %w", err)
	}
	if err := packCmd.Wait(); err != nil {
		return fmt.Errorf("git pack-objects: %w: %s", err, strings.TrimSpace(packStderr.String()))
	}
	return nil
}

// streamTreeDiffObjects streams commitTree and every destination tree and blob
// OID that differs between anchorTree and commitTree using `git diff-tree -r
// -t --no-renames --no-abbrev --raw -z`, skipping deletions, submodule gitlinks
// (160000), and mode-only changes whose blob OID did not change. File paths are
// discarded on the fly without allocating or buffering full output.
func streamTreeDiffObjects(ctx context.Context, g Git, anchorTree, commitTree string, fn func(id oid, hexBytes []byte) error) error {
	hexLen := len(commitTree)
	rootID, err := parseOID([]byte(commitTree), hexLen)
	if err != nil {
		return err
	}
	if err := fn(rootID, []byte(commitTree)); err != nil {
		return err
	}
	return g.stream(ctx, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64*1024)
		var hexBuf [64]byte
		for {
			// With --no-renames -z --raw, each record is two NUL-terminated
			// parts: ":<srcMode> <dstMode> <srcOID> <dstOID> <status>\x00<path>\x00".
			meta, err := br.ReadSlice(0)
			if errors.Is(err, io.EOF) && len(meta) == 0 {
				return nil
			}
			if err != nil {
				return fmt.Errorf("parse diff-tree metadata: %w", err)
			}
			meta = meta[:len(meta)-1] // strip trailing NUL
			if len(meta) == 0 || meta[0] != ':' {
				return fmt.Errorf("parse diff-tree metadata: unexpected header %q", string(meta))
			}
			fields := bytes.Fields(meta[1:])
			if len(fields) < 5 {
				return fmt.Errorf("parse diff-tree metadata: unexpected header %q", string(meta))
			}
			srcMode, dstMode, srcOID, dstOID, status := fields[0], fields[1], fields[2], fields[3], fields[4]
			var (
				want   bool
				id     oid
				oidLen int
			)
			if len(status) > 0 && status[0] != 'D' &&
				!bytes.Equal(dstMode, []byte("000000")) &&
				!bytes.Equal(dstMode, []byte("160000")) &&
				(bytes.Equal(srcMode, []byte("160000")) || !bytes.Equal(srcOID, dstOID)) {
				id, err = parseOID(dstOID, hexLen)
				if err != nil {
					return err
				}
				oidLen = copy(hexBuf[:], dstOID)
				want = true
			}
			// Discard the path up to NUL in O(1) memory regardless of length.
			for {
				_, pathErr := br.ReadSlice(0)
				if pathErr == nil {
					break
				}
				if errors.Is(pathErr, bufio.ErrBufferFull) {
					continue
				}
				return fmt.Errorf("parse diff-tree path: %w", pathErr)
			}
			if want {
				if err := fn(id, hexBuf[:oidLen]); err != nil {
					return err
				}
			}
		}
	}, "diff-tree", "-r", "-t", "--no-renames", "--no-abbrev", "--raw", "-z", anchorTree, commitTree, "--")
}

// borrowObjects makes a bare repo in a new temporary directory, which the
// caller removes, that reads g's objects (and those g borrows) through
// alternates and has no refs of its own.
func borrowObjects(ctx context.Context, g Git, sha256 bool) (scratch Git, retErr error) {
	lines, err := g.Lines(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir", "--git-path", "objects")
	if err != nil {
		return Git{}, err
	}
	if len(lines) < 2 {
		return Git{}, fmt.Errorf("git rev-parse --git-common-dir --git-path objects: got %d lines", len(lines))
	}
	common, objects := lines[0], lines[1]
	dir, err := os.MkdirTemp("", "hotbed-bundle-")
	if err != nil {
		return Git{}, err
	}
	defer func() {
		if retErr != nil {
			os.RemoveAll(dir)
		}
	}()
	// Write the minimal bare repository structure directly instead of forking
	// `git init --bare`.
	if err := os.MkdirAll(filepath.Join(dir, "objects", "info"), 0o755); err != nil {
		return Git{}, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "refs", "heads"), 0o755); err != nil {
		return Git{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		return Git{}, err
	}
	cfg := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n"
	if sha256 {
		cfg = "[core]\n\trepositoryformatversion = 1\n\tfilemode = true\n\tbare = true\n[extensions]\n\tobjectformat = sha256\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(cfg), 0o600); err != nil {
		return Git{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return Git{}, err
	}
	// A shallow repo's walk must stop where its history does.
	if b, err := os.ReadFile(filepath.Join(common, "shallow")); err == nil {
		if err := os.WriteFile(filepath.Join(dir, "shallow"), b, 0o600); err != nil {
			return Git{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Git{}, err
	}
	return Git{Dir: dir, Env: g.Env, Cred: g.Cred}, nil
}

// hasObjects checks whether each git object revspec (e.g. "<sha>^{commit}" or
// "<rev>:.gitmodules") exists with object type wantType. Only an explicit
// "missing" or non-matching git object type from a clean `cat-file --batch-check`
// yields false; any git start failure, signal kill, context cancellation, or
// protocol error is returned so callers never confuse a broken git invocation
// with a missing object (#20048).
func hasObjects(ctx context.Context, g Git, specs []string, wantType string, noLazyFetch bool) ([]bool, error) {
	out := make([]bool, len(specs))
	if len(specs) == 0 {
		return out, nil
	}
	var in strings.Builder
	for _, s := range specs {
		in.WriteString(s)
		in.WriteByte('\n')
	}
	args := make([]string, 0, 3)
	if noLazyFetch {
		args = append(args, "--no-lazy-fetch")
	}
	args = append(args, "cat-file", "--batch-check=%(objecttype)")
	var buf bytes.Buffer
	if err := g.run(ctx, strings.NewReader(in.String()), &buf, args...); err != nil {
		return nil, err
	}
	raw := strings.TrimSuffix(buf.String(), "\n")
	if raw == "" {
		return nil, fmt.Errorf("git cat-file --batch-check: got 0 lines for %d specs", len(specs))
	}
	lines := strings.Split(raw, "\n")
	if len(lines) != len(specs) {
		return nil, fmt.Errorf("git cat-file --batch-check: got %d lines for %d specs", len(lines), len(specs))
	}
	for i, line := range lines {
		got := strings.TrimSpace(line)
		switch {
		case got == wantType:
			out[i] = true
		case strings.HasSuffix(got, " missing"),
			got == "commit", got == "tree", got == "blob", got == "tag",
			strings.HasSuffix(got, " ambiguous"):
			out[i] = false
		default:
			return nil, fmt.Errorf("git cat-file --batch-check: unexpected response %q for %s", got, specs[i])
		}
	}
	return out, nil
}

func hasObject(ctx context.Context, g Git, spec, wantType string, noLazyFetch bool) (bool, error) {
	res, err := hasObjects(ctx, g, []string{spec}, wantType, noLazyFetch)
	if err != nil {
		return false, err
	}
	return res[0], nil
}

func hasCommits(ctx context.Context, g Git, commits ...string) ([]bool, error) {
	out := make([]bool, len(commits))
	if len(commits) == 0 {
		return out, nil
	}
	specs := make([]string, 0, len(commits))
	idx := make([]int, 0, len(commits))
	for i, c := range commits {
		if ValidateSHA(c) != nil {
			continue
		}
		specs = append(specs, c+"^{commit}")
		idx = append(idx, i)
	}
	if len(specs) == 0 {
		return out, nil
	}
	// --no-lazy-fetch ensures existence checks in partial (--filter=blob:none)
	// clones stay strictly local instead of triggering a promisor fetch from
	// origin during workspace sync or compaction.
	found, err := hasObjects(ctx, g, specs, "commit", true)
	if err != nil {
		return nil, err
	}
	for j, ok := range found {
		out[idx[j]] = ok
	}
	return out, nil
}

func hasCommit(ctx context.Context, g Git, commit string) (bool, error) {
	found, err := hasCommits(ctx, g, commit)
	if err != nil {
		return false, err
	}
	return found[0], nil
}

// hasCommonAncestor reports whether a and b share at least one commit in their
// history (false for disjoint/orphan commits such as tree-only "hotbed sync"
// commits). Any git failure other than a clean exit 1 (no merge base) is
// returned as an error.
func hasCommonAncestor(ctx context.Context, g Git, a, b string) (bool, error) {
	if ValidateSHA(a) != nil || ValidateSHA(b) != nil {
		return false, nil
	}
	mb, err := g.Run(ctx, "--no-lazy-fetch", "merge-base", a, b)
	if err == nil {
		return ValidateSHA(mb) == nil, nil
	}
	var exit *exec.ExitError
	var ge *gitRunError
	if ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1 && (!errors.As(err, &ge) || ge.stderr == "") {
		return false, nil
	}
	return false, err
}

// gitlink is the commit that commit records for the submodule at path, or
// "" if it records none.
func gitlink(ctx context.Context, g Git, commit, path string) (string, error) {
	entry, err := g.Run(ctx, "--literal-pathspecs", "ls-tree", "-z", commit, "--", path)
	if err != nil {
		return "", err
	}
	meta, got, _ := strings.Cut(strings.TrimSuffix(entry, "\x00"), "\t")
	if f := strings.Fields(meta); len(f) == 3 && f[0] == "160000" && got == path {
		return f[2], nil
	}
	return "", nil
}

func refused(format string, args ...any) *api.Error {
	return api.Errorf(api.CodeSyncRefused, format, args...)
}

// SubCheckout is a submodule snapshot to check out, from a bundle file.
type SubCheckout struct {
	Path   string // slash-separated, relative to the top checkout
	Commit string
	Bundle string
}

// ApplyError reports a failed Apply along with whether the checkout was mutated
// and whether rollback cleanly restored its previous state.
type ApplyError struct {
	Err         error // the underlying apply failure
	Mutated     bool  // true if the checkout was mutated before failing
	RolledBack  bool  // true if Mutated and rollback cleanly restored the previous checkout
	RollbackErr error // non-nil when rollback was attempted and failed
}

// Inconsistent reports whether the checkout was mutated and could not be
// cleanly restored to its previous state.
func (e *ApplyError) Inconsistent() bool {
	return e.Mutated && !e.RolledBack
}

func (e *ApplyError) Error() string {
	switch {
	case !e.Mutated:
		return e.Err.Error()
	case e.RolledBack:
		return fmt.Sprintf("%v (rolled back to previous checkout)", e.Err)
	case e.RollbackErr != nil:
		return fmt.Sprintf("%v (checkout left inconsistent; rollback failed: %v)", e.Err, e.RollbackErr)
	default:
		return fmt.Sprintf("%v (checkout left inconsistent)", e.Err)
	}
}

func (e *ApplyError) Unwrap() error { return e.Err }

// MissingObjectsError reports that the target commit's tree references git
// objects (blobs or subtrees) missing from a partial-clone workspace's local
// object store. ApplyWithTimings returns it before mutating the working tree
// so the workspace stays clean and the caller can hydrate those objects in a
// follow-up bundle (#19280).
type MissingObjectsError struct {
	Commit string
	OIDs   []string
}

func (e *MissingObjectsError) Error() string {
	if len(e.OIDs) == 0 {
		return "missing promisor git objects in target tree"
	}
	shown := e.OIDs
	suffix := ""
	if len(shown) > 3 {
		shown = shown[:3]
		suffix = ", ..."
	}
	return fmt.Sprintf("missing %d promisor git object(s) in target tree (%s%s)", len(e.OIDs), strings.Join(shown, ", "), suffix)
}

const maxMissingTreeObjects = 10_000

// missingTreeObjects lists git object IDs (blobs, subtrees, or the root tree)
// referenced by commit that are missing from g's local object database, staying
// strictly offline via --no-lazy-fetch. Using `--no-walk commit` rather than
// `commit^{tree}` ensures a missing root tree is reported as `?OID` instead of
// failing rev-parse with "unknown revision", while still skipping parent history.
func missingTreeObjects(ctx context.Context, g Git, commit string) ([]string, error) {
	seen := make(map[string]struct{})
	var missing []string
	err := g.stream(ctx, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64*1024)
		for {
			line, err := br.ReadSlice('\n')
			if len(line) > 0 {
				line = bytes.TrimRight(line, "\r\n")
				if oidBytes, ok := bytes.CutPrefix(line, []byte("?")); ok && len(oidBytes) > 0 {
					oidHex := string(oidBytes)
					if ValidateSHA(oidHex) == nil {
						if _, dup := seen[oidHex]; !dup {
							seen[oidHex] = struct{}{}
							missing = append(missing, oidHex)
							if len(missing) >= maxMissingTreeObjects {
								return nil
							}
						}
					}
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}, "--no-lazy-fetch", "rev-list", "--objects", "--no-object-names", "--missing=print", "--no-walk", commit)
	if err != nil {
		return nil, err
	}
	slices.Sort(missing)
	return missing, nil
}

// isZeroHexOID reports whether hex is an all-zero Git OID (e.g. deleted entry in diff-index).
func isZeroHexOID(hex string) bool {
	if hex == "" {
		return true
	}
	for i := 0; i < len(hex); i++ {
		if hex[i] != '0' {
			return false
		}
	}
	return true
}

// missingCheckoutObjects checks in O(changed + dirty paths) whether every
// object needed by `git checkout --detach --force <commit>` is present locally
// on a partial clone, avoiding a full-repo `rev-list --objects` walk (which
// costs 2-5s on large repos or cold DAX packfiles). Callers must have already
// refreshed the index via refreshIndex.
//
// `git diff-index --raw -z --no-abbrev --no-renames <commit>` skips unchanged
// clean subtrees via the index cache-tree and reports every blob that differs
// between <commit> and the index OR is dirty/deleted in the working tree. If
// diff-index fails (for instance because <commit>'s root tree or a changed
// subtree is missing) or prevHead is empty, it falls back to missingTreeObjects.
func missingCheckoutObjects(ctx context.Context, g Git, prevHead, commit string) ([]string, error) {
	if prevHead == "" {
		return missingTreeObjects(ctx, g, commit)
	}
	seen := make(map[string]struct{})
	var candidates []string
	var truncated bool
	err := g.stream(ctx, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64*1024)
		for {
			meta, err := br.ReadBytes(0)
			if errors.Is(err, io.EOF) {
				if len(meta) == 0 {
					return nil
				}
				return io.ErrUnexpectedEOF
			}
			if err != nil {
				return err
			}
			// Discard the NUL-terminated path record.
			for {
				_, perr := br.ReadSlice(0)
				if perr == nil {
					break
				}
				if errors.Is(perr, bufio.ErrBufferFull) {
					continue
				}
				return perr
			}
			meta = bytes.TrimPrefix(bytes.TrimSuffix(meta, []byte{0}), []byte{':'})
			fields := bytes.Fields(meta)
			if len(fields) < 5 {
				continue
			}
			srcMode := string(fields[0])
			if srcMode == "000000" || srcMode == "160000" {
				continue
			}
			srcOID := string(fields[2])
			if isZeroHexOID(srcOID) || ValidateSHA(srcOID) != nil {
				continue
			}
			if _, dup := seen[srcOID]; !dup {
				seen[srcOID] = struct{}{}
				candidates = append(candidates, srcOID)
				if len(candidates) >= maxMissingTreeObjects {
					truncated = true
					return nil
				}
			}
		}
	}, "--no-lazy-fetch", "diff-index", "--raw", "-z", "--no-abbrev", "--no-renames", commit, "--")
	if err != nil || truncated {
		return missingTreeObjects(ctx, g, commit)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	var in strings.Builder
	for _, oid := range candidates {
		in.WriteString(oid)
		in.WriteByte('\n')
	}
	var out bytes.Buffer
	if err := g.run(ctx, strings.NewReader(in.String()), &out, "--no-lazy-fetch", "cat-file", "--batch-check=%(objecttype)"); err != nil {
		return missingTreeObjects(ctx, g, commit)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != len(candidates) {
		return missingTreeObjects(ctx, g, commit)
	}
	var missing []string
	for i, line := range lines {
		if strings.TrimSpace(line) != "blob" {
			missing = append(missing, candidates[i])
		}
	}
	slices.Sort(missing)
	return missing, nil
}

// Apply checks out a snapshot from a bundle in the workspace checkout g.Dir,
// then each submodule snapshot in subs (parents before their submodules),
// then every other submodule at the commit the snapshot records, and
// returns how many files differ from the base. git rewrites only files
// whose content changed, so everything else keeps the mtime the base's
// build saw.
//
// If Apply fails after mutating the checkout, it attempts to roll back the
// checkout and its submodules to the previous HEAD and returns an *ApplyError
// reporting whether rollback succeeded or the checkout remains inconsistent.
func Apply(ctx context.Context, g Git, bundle, commit, base string, subs []SubCheckout) (int, error) {
	changed, _, err := ApplyWithTimings(ctx, g, bundle, commit, base, subs)
	return changed, err
}

// ApplyWithTimings is Apply, also returning per-phase timings and packfile counts.
func ApplyWithTimings(ctx context.Context, g Git, bundle, commit, base string, subs []SubCheckout) (int, ApplyTimings, error) {
	var timings ApplyTimings
	if err := ValidateSHA(commit); err != nil {
		return 0, timings, fmt.Errorf("invalid commit: %w", err)
	}
	if base != "" {
		if err := ValidateSHA(base); err != nil {
			return 0, timings, fmt.Errorf("invalid base: %w", err)
		}
	}
	if err := validateBundlePath(bundle); err != nil {
		return 0, timings, fmt.Errorf("invalid bundle: %w", err)
	}
	for _, s := range subs {
		if !filepath.IsLocal(filepath.FromSlash(s.Path)) {
			return 0, timings, fmt.Errorf("submodule path %q is outside the checkout", s.Path)
		}
		if err := ValidateSHA(s.Commit); err != nil {
			return 0, timings, fmt.Errorf("submodule %s: invalid commit: %w", s.Path, err)
		}
		if err := validateBundlePath(s.Bundle); err != nil {
			return 0, timings, fmt.Errorf("submodule %s: invalid bundle: %w", s.Path, err)
		}
	}
	// A fresh workspace starting from the bare OS base image has no repo
	// directory yet; initialize it so the first sync populates /work/<repo>.
	if _, err := os.Stat(filepath.Join(g.Dir, ".git")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(g.Dir, 0o755); err != nil {
			return 0, timings, fmt.Errorf("create checkout dir %s: %w", g.Dir, err)
		}
		if _, err := g.Run(ctx, "init", "--quiet"); err != nil {
			return 0, timings, fmt.Errorf("init checkout %s: %w", g.Dir, err)
		}
	}
	// Sync is serialized per workspace with no active commands, so any leftover
	// git lock files (e.g. .git/index.lock from a previously timed-out or
	// cancelled Sync whose git child was SIGKILLed) are stale and would wedge
	// every subsequent run in this workspace.
	gitDir := clearStaleGitLocks(ctx, g)
	totalPacksBefore, nonPromisorBefore := countPackFiles(gitDir)
	timings.PacksBefore = totalPacksBefore
	hasPromisorPacks := totalPacksBefore > nonPromisorBefore

	prevHead := readHEADFromGitDir(gitDir)
	if prevHead == "" {
		prevHead, _ = g.Run(ctx, "--no-lazy-fetch", "rev-parse", "--verify", "--quiet", "HEAD")
	}

	// Fetch the top-level bundle and confirm its SyncRef resolves to commit
	// before mutating the checkout or any submodules. When HEAD was read from a
	// checked-out repo (index present), skip spawning `git cat-file` for any
	// bundle prerequisite that already equals prevHead; index-pack --fix-thin
	// still verifies every delta base locally.
	knownHead := ""
	if prevHead != "" && gitDir != "" {
		if _, statErr := os.Stat(filepath.Join(gitDir, "index")); statErr == nil {
			knownHead = prevHead
		}
	}
	unbundleStart := time.Now()
	if err := fetchBundleCommitWithKnown(ctx, g, bundle, commit, knownHead); err != nil {
		timings.Unbundle = time.Since(unbundleStart)
		return 0, timings, err
	}
	timings.Unbundle = time.Since(unbundleStart)

	failAfterMutation := func(err error) (int, ApplyTimings, error) {
		rbErr := rollbackApply(ctx, g, prevHead)
		if errors.Is(err, errSubmoduleCleanup) {
			rbErr = errors.Join(rbErr, errors.New("failed submodule cleanup did not complete"))
		}
		return 0, timings, &ApplyError{
			Err:         err,
			Mutated:     true,
			RolledBack:  rbErr == nil,
			RollbackErr: rbErr,
		}
	}

	checkoutStart := time.Now()
	indexRefreshed := false
	// On partial clones, verify every tree and blob checkout will read is
	// present locally BEFORE mutating the working tree. Using diff-index after
	// a single update-index refresh keeps the check O(changed + dirty paths)
	// (~5ms even on kernel-sized repos) and falls back to missingTreeObjects if
	// a tree object itself is missing (#19280).
	if hasPromisorPacks || isPromisorOriginFromGitDir(ctx, g, gitDir) {
		if err := refreshIndex(ctx, g); err != nil {
			timings.Checkout = time.Since(checkoutStart)
			return 0, timings, err
		}
		indexRefreshed = true
		if missing, merr := missingCheckoutObjects(ctx, g, prevHead, commit); merr == nil && len(missing) > 0 {
			timings.Checkout = time.Since(checkoutStart)
			return 0, timings, &MissingObjectsError{Commit: commit, OIDs: missing}
		}
	}
	if err := checkoutFetchedWithOptions(ctx, g, gitDir, commit, indexRefreshed); err != nil {
		timings.Checkout = time.Since(checkoutStart)
		return failAfterMutation(err)
	}
	// Verify on-disk HEAD actually advanced to the synced commit (#12637) so
	// Apply can never report success while leaving the base commit checked out.
	if actualHead := readHEADFromGitDir(gitDir); actualHead != "" && !strings.EqualFold(actualHead, commit) {
		timings.Checkout = time.Since(checkoutStart)
		return failAfterMutation(fmt.Errorf("sync checkout left HEAD at %s, want %s", actualHead, commit))
	}
	timings.Checkout = time.Since(checkoutStart)

	subStart := time.Now()
	var done []string
	for _, s := range subs {
		parent := ""
		for _, d := range done {
			if strings.HasPrefix(s.Path, d+"/") && len(d) > len(parent) {
				parent = d
			}
		}
		rel := s.Path
		if parent != "" {
			rel = strings.TrimPrefix(s.Path, parent+"/")
		}
		pg := g
		pg.Dir = filepath.Join(g.Dir, filepath.FromSlash(parent))
		if err := checkoutSub(ctx, pg, rel, s); err != nil {
			timings.Submodules = time.Since(subStart)
			return failAfterMutation(fmt.Errorf("submodule %s: %w", s.Path, err))
		}
		done = append(done, s.Path)
	}
	if err := updateSubmodules(ctx, g); err != nil {
		timings.Submodules = time.Since(subStart)
		return failAfterMutation(err)
	}
	timings.Submodules = time.Since(subStart)

	diffStart := time.Now()
	// diff-tree with --no-renames walks only tree objects (never reading blobs
	// for rename similarity scoring), so counting changed paths stays fast and
	// strictly offline even when base/prevHead has unmaterialized promisor blobs
	// in a --filter=blob:none partial clone. Pass <rev>^{commit} directly rather
	// than running separate `cat-file -e` forks first.
	var names []string
	var err error
	tried := false
	if base != "" && strings.EqualFold(base, commit) {
		tried = true
	} else if base != "" {
		names, err = g.Lines(ctx, "--no-lazy-fetch", "diff-tree", "-r", "--no-commit-id", "--no-renames", "--name-only", base+"^{commit}", commit+"^{commit}", "--")
		tried = true
	}
	if (!tried || err != nil) && ctx.Err() == nil && prevHead != "" && prevHead != base {
		names, err = g.Lines(ctx, "--no-lazy-fetch", "diff-tree", "-r", "--no-commit-id", "--no-renames", "--name-only", prevHead+"^{commit}", commit+"^{commit}", "--")
		tried = true
	}
	if (!tried || err != nil) && ctx.Err() == nil {
		names, err = g.Lines(ctx, "--no-lazy-fetch", "ls-tree", "-r", "--name-only", commit, "--")
	}
	timings.Diff = time.Since(diffStart)
	if err != nil {
		return failAfterMutation(err)
	}

	compactStart := time.Now()
	totalPacks, nonPromisorPacks := countPackFiles(gitDir)
	if threshold := CompactPackThreshold; threshold > 0 && nonPromisorPacks >= threshold {
		compactRepoPacks(ctx, g, gitDir, base)
		totalPacks, _ = countPackFiles(gitDir)
		timings.Compact = time.Since(compactStart)
	}
	timings.PacksAfter = totalPacks
	return len(names), timings, nil
}

type submoduleGitlink struct {
	path        string
	oid         string
	initialized bool
}

// updateSubmodules brings any uninitialized or out-of-step submodules to the
// commit recorded in g's index without running `git checkout --force` inside
// submodules that are already initialized at the exact target commit (which
// would otherwise re-walk tens of thousands of files such as vendor/unkernel
// on every sync; board #17044), and without running `git submodule status`
// (which invokes `git describe` across large submodule tag graphs like a
// kernel tree just to compute tag labels we discard).
//
// Already-initialized mismatched submodules are updated directly via targeted
// single-commit `--no-tags` fetch + `update-index -q --refresh` + `checkout
// --detach --force` rather than `git submodule update --recursive --force`,
// which would otherwise fetch all tags/refs and recursively force-checkout
// unchanged nested submodules (e.g. an 80k-file Linux tree inside a parent
// submodule whose commit bumped). Uninitialized submodules are initialized via
// scoped non-recursive `git submodule update --init` and then inspected
// recursively so nested submodules get the same targeted treatment.
func updateSubmodules(ctx context.Context, g Git) error {
	if _, err := os.Stat(filepath.Join(g.Dir, ".gitmodules")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	mismatched, nestedDirs, ok := inspectSubmodules(ctx, g)
	if !ok {
		return runSubmoduleUpdate(ctx, g, nil, true)
	}
	var uninitialized []string
	for _, m := range mismatched {
		if !m.initialized {
			uninitialized = append(uninitialized, m.path)
			continue
		}
		subDir := filepath.Join(g.Dir, filepath.FromSlash(m.path))
		if err := updateInitializedSubmodule(ctx, g, subDir, m.path, m.oid); err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(subDir, ".gitmodules")); err == nil {
			nestedDirs = append(nestedDirs, subDir)
		}
	}
	if len(uninitialized) > 0 {
		if err := runSubmoduleUpdate(ctx, g, uninitialized, false); err != nil {
			return err
		}
		for _, rel := range uninitialized {
			subDir := filepath.Join(g.Dir, filepath.FromSlash(rel))
			if _, err := os.Stat(filepath.Join(subDir, ".gitmodules")); err == nil {
				nestedDirs = append(nestedDirs, subDir)
			}
		}
	}
	for _, subDir := range nestedDirs {
		sg := g
		sg.Dir = subDir
		if err := updateSubmodules(ctx, sg); err != nil {
			return err
		}
	}
	return nil
}

func isPromisorOrigin(ctx context.Context, g Git) bool {
	v, err := g.Run(ctx, "config", "--get", "remote.origin.promisor")
	return err == nil && strings.EqualFold(strings.TrimSpace(v), "true")
}

// isPromisorOriginFromGitDir checks remote.origin.promisor by reading gitDir's
// config file directly so non-promisor syncs avoid spawning `git config`. It
// falls back to isPromisorOrigin when config includes, worktree overrides, or
// GIT_CONFIG_* environment overrides could affect the result.
func isPromisorOriginFromGitDir(ctx context.Context, g Git, gitDir string) bool {
	if gitDir == "" || envMayOverridePromisorConfig(g.Env) {
		return isPromisorOrigin(ctx, g)
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "config.worktree")); err == nil {
		return isPromisorOrigin(ctx, g)
	}
	raw, err := os.ReadFile(filepath.Join(gitCommonDir(gitDir), "config"))
	if err != nil {
		return isPromisorOrigin(ctx, g)
	}
	promisor, ok := parsePromisorOriginConfig(raw)
	if !ok {
		return isPromisorOrigin(ctx, g)
	}
	return promisor
}

func envMayOverridePromisorConfig(env []string) bool {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case k == "GIT_CONFIG" || k == "GIT_CONFIG_PARAMETERS" || k == "GIT_CONFIG_GLOBAL" || k == "GIT_CONFIG_SYSTEM":
			return true
		case strings.HasPrefix(k, "GIT_CONFIG_KEY_"):
			if strings.Contains(strings.ToLower(v), "promisor") {
				return true
			}
		}
	}
	return false
}

// parsePromisorOriginConfig parses a local git config file for
// remote.origin.promisor. Returns ok=false if the file contains include /
// includeIf directives (requiring git config to resolve them).
func parsePromisorOriginConfig(raw []byte) (promisor, ok bool) {
	inOrigin := false
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			end := strings.IndexByte(line, ']')
			if end < 0 {
				return false, false
			}
			sec, sub, parsed := parseGitConfigSectionHeader(line[1:end])
			if !parsed {
				return false, false
			}
			secLower := strings.ToLower(sec)
			if secLower == "include" || secLower == "includeif" {
				return false, false
			}
			inOrigin = secLower == "remote" && sub == "origin"
			continue
		}
		if !inOrigin {
			continue
		}
		key, val, hasEq := strings.Cut(line, "=")
		if !strings.EqualFold(strings.TrimSpace(key), "promisor") {
			continue
		}
		if !hasEq {
			// Bare key without '=' is boolean true in git-config.
			promisor = true
			continue
		}
		v := stripGitConfigValueComment(val)
		switch strings.ToLower(v) {
		case "true", "yes", "on", "1":
			promisor = true
		case "false", "no", "off", "0", "":
			promisor = false
		default:
			return false, false
		}
	}
	if sc.Err() != nil {
		return false, false
	}
	return promisor, true
}

func parseGitConfigSectionHeader(header string) (section, subsection string, ok bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return "", "", false
	}
	q := strings.IndexByte(header, '"')
	if q < 0 {
		// Handle legacy [section.subsection] or plain [section].
		if dot := strings.IndexByte(header, '.'); dot >= 0 {
			return strings.TrimSpace(header[:dot]), strings.TrimSpace(header[dot+1:]), true
		}
		return header, "", true
	}
	section = strings.TrimSpace(header[:q])
	var sub strings.Builder
	escaped := false
	closed := false
	for i := q + 1; i < len(header); i++ {
		ch := header[i]
		if escaped {
			sub.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			closed = true
			break
		}
		sub.WriteByte(ch)
	}
	if !closed || section == "" {
		return "", "", false
	}
	return section, sub.String(), true
}

func stripGitConfigValueComment(raw string) string {
	var out strings.Builder
	inQuotes := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			out.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && (ch == '#' || ch == ';') {
			break
		}
		out.WriteByte(ch)
	}
	return strings.TrimSpace(out.String())
}

// updateInitializedSubmodule moves an already-initialized submodule at subDir
// to oid directly without running `git submodule update --recursive --force`.
// It fetches only oid with `--no-tags` when missing locally, refreshes the
// index so stat-drifted unchanged files are not rewritten, and checks out oid.
func updateInitializedSubmodule(ctx context.Context, parent Git, subDir, rel, oid string) error {
	if err := ValidateSHA(oid); err != nil {
		return fmt.Errorf("submodule %s: invalid commit: %w", rel, err)
	}
	sg := parent
	sg.Dir = subDir
	haveOID, err := hasCommit(ctx, sg, oid)
	if err != nil {
		return err
	}
	if !haveOID {
		promisor := isPromisorOriginFromGitDir(ctx, sg, resolveGitDir(sg.Dir))
		fetchArgs := func(extra ...string) []string {
			args := []string{
				"-c", "core.fsync=none",
				"-c", "core.logAllRefUpdates=false",
				"fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
			}
			if promisor {
				args = append(args, "--filter=blob:none")
			}
			args = append(args, "origin")
			args = append(args, extra...)
			return args
		}
		// 1. Try single-commit fetch (supported by GitHub and modern servers;
		//    avoids pulling unrelated branches and thousands of tags).
		_, fetchErr := sg.Run(ctx, fetchArgs(oid)...)
		if fetchErr == nil {
			haveOID, err = hasCommit(ctx, sg, oid)
			if err != nil {
				return err
			}
		}
		if fetchErr != nil || !haveOID {
			// 2. Sync .gitmodules URL in case it moved, then fetch default refspecs
			//    still with --no-tags and --filter=blob:none when promisor.
			_, _ = parent.Run(ctx, "--literal-pathspecs", "submodule", "sync", "--quiet", "--", rel)
			_, _ = sg.Run(ctx, fetchArgs()...)
			haveOID, err = hasCommit(ctx, sg, oid)
			if err != nil {
				return err
			}
		}
		if !haveOID {
			// 3. Final fallback to non-recursive git submodule update for exotic
			//    remote/submodule layouts.
			return runSubmoduleUpdate(ctx, parent, []string{rel}, false)
		}
	}
	if err := deinitDropped(ctx, sg, oid); err != nil {
		return err
	}
	if _, err := sg.Run(ctx, "-c", "core.fsync=none", "--no-lazy-fetch", "update-index", "-q", "--refresh"); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return err
		}
	}
	// Omit --no-lazy-fetch here: unbundled partial-clone submodules may need
	// to lazy-fetch blobs for files that changed between HEAD and oid.
	_, err = sg.Run(ctx, "-c", "core.fsync=none", "-c", "core.logAllRefUpdates=false", "-c", "checkout.workers=0", "checkout", "--quiet", "--detach", "--force", oid, "--")
	return err
}

func runSubmoduleUpdate(ctx context.Context, g Git, paths []string, recursive bool) error {
	run := func(force bool) error {
		args := []string{
			"-c", "core.fsync=none",
			"-c", "core.logAllRefUpdates=false",
			"-c", "checkout.workers=0",
		}
		if len(paths) > 0 {
			args = append(args, "--literal-pathspecs")
		}
		args = append(args, "submodule", "update", "--quiet", "--init")
		if recursive {
			args = append(args, "--recursive")
		}
		if force {
			args = append(args, "--force")
		}
		args = append(args, "--filter=blob:none", "--jobs=8")
		if len(paths) > 0 {
			args = append(args, "--")
			args = append(args, paths...)
		}
		_, err := g.Run(ctx, args...)
		return err
	}
	// Run without --force first so submodules already at their target commit
	// are skipped instead of forced through a full working-tree checkout.
	// Fall back to --force only if a dirty tracked file in a changing submodule
	// blocks checkout.
	if err := run(false); err == nil {
		return nil
	}
	return run(true)
}

// inspectSubmodules checks every gitlink in g's index and partitions them into:
//   - mismatched: top-level submodule entries that are uninitialized or whose
//     HEAD differs from the commit recorded in g's index
//   - nestedDirs: full paths of matching submodules that themselves have
//     .gitmodules (for recursive inspection without touching clean parents)
//
// Returns ok=false on any git/parse error or conflicted gitlink so callers
// fall back to an unscoped `git submodule update`.
func inspectSubmodules(ctx context.Context, g Git) (mismatched []submoduleGitlink, nestedDirs []string, ok bool) {
	args := []string{"ls-files", "--stage", "-z"}
	var updateNoneByPath map[string]string
	if entries, parsed := gitmodulesEntries(g.Dir); parsed {
		if len(entries) == 0 {
			return nil, nil, true
		}
		args = make([]string, 0, len(entries)+5)
		args = append(args, "--literal-pathspecs", "ls-files", "--stage", "-z", "--")
		for _, e := range entries {
			args = append(args, e.path)
			if e.updateNone {
				if updateNoneByPath == nil {
					updateNoneByPath = map[string]string{}
				}
				updateNoneByPath[e.path] = e.name
			}
		}
	}
	var links []submoduleGitlink
	var parseFailed bool
	err := g.stream(ctx, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64*1024)
		for {
			rec, err := br.ReadBytes(0)
			if len(rec) > 0 {
				if rec[len(rec)-1] == 0 {
					rec = rec[:len(rec)-1]
				}
				if bytes.HasPrefix(rec, []byte("160000 ")) {
					meta, path, ok := strings.Cut(string(rec), "\t")
					if !ok {
						parseFailed = true
						return nil
					}
					fields := strings.Fields(meta)
					if len(fields) < 3 || fields[2] != "0" {
						parseFailed = true
						return nil
					}
					links = append(links, submoduleGitlink{path: path, oid: fields[1]})
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}, args...)
	if err != nil || parseFailed {
		return nil, nil, false
	}
	for _, gl := range links {
		subDir := filepath.Join(g.Dir, filepath.FromSlash(gl.path))
		if _, err := os.Lstat(filepath.Join(subDir, ".git")); err != nil {
			if subName, hasNone := updateNoneByPath[gl.path]; hasNone && isSubmoduleConfigUpdateNone(ctx, g, subName, true) {
				// Submodules with update = none are intentionally left
				// uninitialized by git submodule update --init; skip them
				// rather than spawning a no-op submodule update on every sync.
				continue
			}
			gl.initialized = false
			mismatched = append(mismatched, gl)
			continue
		}
		gl.initialized = true
		// Fast path: resolve detached and symbolic submodule HEADs directly from
		// <subGitDir>/HEAD (and loose/packed refs), avoiding a git fork/exec per
		// submodule. Fall back to `git rev-parse` for reftables or unusual layouts.
		gotOID := readHEAD(subDir)
		if gotOID == "" {
			sg := g
			sg.Dir = subDir
			var err error
			gotOID, err = sg.Run(ctx, "--no-lazy-fetch", "rev-parse", "--verify", "--quiet", "HEAD")
			if err != nil {
				mismatched = append(mismatched, gl)
				continue
			}
		}
		if !strings.EqualFold(gotOID, gl.oid) {
			mismatched = append(mismatched, gl)
			continue
		}
		if _, err := os.Stat(filepath.Join(subDir, ".gitmodules")); err == nil {
			nestedDirs = append(nestedDirs, subDir)
		}
	}
	return mismatched, nestedDirs, true
}

// rollbackApply restores g.Dir and its submodules to prevHead after a failed
// Apply that mutated the checkout, verifying HEAD and every submodule match.
func rollbackApply(ctx context.Context, g Git, prevHead string) error {
	if prevHead == "" {
		return errors.New("no previous HEAD to roll back to")
	}
	if err := ValidateSHA(prevHead); err != nil {
		return fmt.Errorf("invalid previous HEAD: %w", err)
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	// Clear any lock files left by a killed/cancelled git process in Apply
	// before rolling back; otherwise update-index and checkout fail immediately.
	clearStaleGitLocks(rbCtx, g)

	if err := deinitDropped(rbCtx, g, prevHead); err != nil {
		return fmt.Errorf("deinit dropped submodules: %w", err)
	}
	if _, err := g.Run(rbCtx, "-c", "core.fsync=none", "--no-lazy-fetch", "update-index", "-q", "--refresh"); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return fmt.Errorf("refresh index: %w", err)
		}
	}
	if _, err := g.Run(rbCtx, "-c", "core.fsync=none", "-c", "core.logAllRefUpdates=false", "-c", "checkout.workers=0", "--no-lazy-fetch", "checkout", "--quiet", "--detach", "--force", prevHead, "--"); err != nil {
		return fmt.Errorf("checkout previous HEAD: %w", err)
	}
	if _, err := g.Run(rbCtx, "submodule", "sync", "--quiet", "--recursive"); err != nil {
		return fmt.Errorf("sync submodules: %w", err)
	}
	if err := deinitDroppedInSubs(rbCtx, g, prevHead); err != nil {
		return fmt.Errorf("deinit dropped nested submodules: %w", err)
	}
	if _, err := g.Run(rbCtx, "submodule", "update", "--quiet", "--init", "--recursive", "--force", "--no-fetch"); err != nil {
		return fmt.Errorf("restore submodules: %w", err)
	}
	gotHead, err := g.Run(rbCtx, "--no-lazy-fetch", "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		return fmt.Errorf("verify HEAD: %w", err)
	}
	if gotHead != prevHead {
		return fmt.Errorf("HEAD is %s after rollback, want %s", gotHead, prevHead)
	}
	status, err := g.Lines(rbCtx, "submodule", "status", "--recursive")
	if err != nil {
		return fmt.Errorf("verify submodule status: %w", err)
	}
	for _, line := range status {
		if strings.HasPrefix(line, " ") {
			continue
		}
		// git submodule update --init intentionally skips submodules configured
		// with update = none, leaving them uninitialized ("-<sha> <path>").
		if strings.HasPrefix(line, "-") {
			if _, subPath, ok := strings.Cut(line[1:], " "); ok && isSubmodulePathUpdateNone(rbCtx, g, subPath) {
				continue
			}
		}
		return fmt.Errorf("submodule out of step after rollback: %q", line)
	}
	return nil
}

// isSubmoduleConfigUpdateNone reports whether submodule name's effective update
// mode in g is "none", combining local git config with gitmodulesNone (whether
// .gitmodules sets update = none). Fast-paths reading .git/config directly when
// the submodule name does not appear in local config and no includes/env
// overrides are active.
func isSubmoduleConfigUpdateNone(ctx context.Context, g Git, name string, gitmodulesNone bool) bool {
	if name == "" {
		return gitmodulesNone
	}
	if !envMayOverrideSubmoduleConfig(g.Env) && !strings.ContainsAny(name, "\"\\") {
		if gitDir := resolveGitDir(g.Dir); gitDir != "" {
			if _, err := os.Lstat(filepath.Join(gitDir, "config.worktree")); errors.Is(err, os.ErrNotExist) {
				if raw, err := os.ReadFile(filepath.Join(gitCommonDir(gitDir), "config")); err == nil {
					lower := bytes.ToLower(raw)
					if !bytes.Contains(lower, []byte("include")) && !bytes.Contains(raw, []byte(name)) {
						return gitmodulesNone
					}
				}
			}
		}
	}
	val, err := g.Run(ctx, "config", "--get", "submodule."+name+".update")
	if err == nil {
		return strings.EqualFold(strings.TrimSpace(val), "none")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return gitmodulesNone
	}
	return false
}

func envMayOverrideSubmoduleConfig(env []string) bool {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case k == "GIT_CONFIG" || k == "GIT_CONFIG_PARAMETERS" || k == "GIT_CONFIG_GLOBAL" || k == "GIT_CONFIG_SYSTEM":
			return true
		case strings.HasPrefix(k, "GIT_CONFIG_KEY_"):
			if strings.Contains(strings.ToLower(v), "submodule.") {
				return true
			}
		}
	}
	return false
}

// isSubmodulePathUpdateNone reports whether the submodule at relPath (which may
// be nested inside an initialized parent submodule) has effective update = none.
func isSubmodulePathUpdateNone(ctx context.Context, g Git, relPath string) bool {
	if relPath == "" {
		return false
	}
	og := g
	subRel := relPath
	for i := len(relPath) - 1; i > 0; i-- {
		if relPath[i] != '/' {
			continue
		}
		parent := relPath[:i]
		parentDir := filepath.Join(g.Dir, filepath.FromSlash(parent))
		if _, err := os.Lstat(filepath.Join(parentDir, ".git")); err == nil {
			og.Dir = parentDir
			subRel = relPath[i+1:]
			break
		}
	}
	names, err := submoduleNames(ctx, og, "")
	if err != nil {
		return false
	}
	name, ok := names[subRel]
	if !ok {
		return false
	}
	gmVal, gmErr := og.Run(ctx, "config", "--file", filepath.Join(og.Dir, ".gitmodules"), "--get", "submodule."+name+".update")
	gitmodulesNone := gmErr == nil && strings.EqualFold(strings.TrimSpace(gmVal), "none")
	return isSubmoduleConfigUpdateNone(ctx, og, name, gitmodulesNone)
}

// staleGitLockNames are git lock files that a SIGKILLed Sync (checkout,
// update-index, update-ref, submodule update) can leave behind in a gitdir.
var staleGitLockNames = map[string]bool{
	"index.lock":       true,
	"HEAD.lock":        true,
	"shallow.lock":     true,
	"packed-refs.lock": true,
	"config.lock":      true,
}

// clearStaleGitLocks removes leftover git lock files in g's gitdir (and any
// submodule gitdirs under its modules/ tree) and returns g's resolved gitdir.
// Best-effort: Sync is serialized per workspace with no active commands, so any
// lock file present when Apply begins or rolls back belongs to an aborted prior
// git process.
func clearStaleGitLocks(ctx context.Context, g Git) string {
	gitDir := resolveGitDir(g.Dir)
	if gitDir == "" {
		var rerr error
		gitDir, rerr = g.Run(ctx, "rev-parse", "--absolute-git-dir")
		if rerr != nil || gitDir == "" {
			return ""
		}
	}
	removeGitDirLocks(gitDir)
	clearModuleLocks(filepath.Join(gitDir, "modules"))
	return gitDir
}

func isGitDir(dir string) bool {
	for _, name := range []string{"HEAD", "config"} {
		if fi, err := os.Lstat(filepath.Join(dir, name)); err == nil && fi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// clearModuleLocks clears stale lock files and broken Hotbed refs inside each
// submodule gitdir under modulesDir without descending into large git-internal
// trees (objects/, refs/tags/, refs/remotes/, logs/, worktrees/, etc.).
func clearModuleLocks(modulesDir string) {
	fi, err := os.Lstat(modulesDir)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return
	}
	_ = filepath.WalkDir(modulesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			// Once we reach a submodule gitdir, check its known lock and Hotbed
			// ref paths directly and recurse only into nested modules/ rather
			// than reading the gitdir or walking thousands of loose refs.
			if path != modulesDir && isGitDir(path) {
				removeGitDirLocks(path)
				clearModuleLocks(filepath.Join(path, "modules"))
				return filepath.SkipDir
			}
			switch d.Name() {
			case "objects", "logs", "hooks", "info", "branches", "worktrees", "rr-cache":
				return filepath.SkipDir
			case "refs":
				removeRefLocks(filepath.Dir(path))
				return filepath.SkipDir
			}
			return nil
		}
		if staleGitLockNames[d.Name()] {
			_ = os.Remove(path)
		}
		return nil
	})
}

func removeGitDirLocks(gitDir string) {
	for name := range staleGitLockNames {
		p := filepath.Join(gitDir, name)
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			_ = os.Remove(p)
		}
	}
	removeRefLocks(gitDir)
}

func removeRefLocks(gitDir string) {
	for _, ref := range []string{SyncRef, BaseRef} {
		refLock := filepath.Join(gitDir, filepath.FromSlash(ref)+".lock")
		if fi, err := os.Lstat(refLock); err == nil && fi.Mode().IsRegular() {
			_ = os.Remove(refLock)
		}
		removeBrokenLooseRef(filepath.Join(gitDir, filepath.FromSlash(ref)))
	}
}

// resolveGitDir returns dir's git directory without spawning git when .git is
// a directory or a standard "gitdir: ..." file, or "" if absent/unreadable.
func resolveGitDir(dir string) string {
	dotGit := filepath.Join(dir, ".git")
	fi, err := os.Lstat(dotGit)
	if err != nil {
		return ""
	}
	if fi.IsDir() {
		return dotGit
	}
	if !fi.Mode().IsRegular() {
		return ""
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	if !ok {
		return ""
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return filepath.Clean(target)
}

// readHEAD returns the hex OID HEAD resolves to in dir without spawning git
// (handling detached HEADs and symbolic refs in loose files or packed-refs),
// or "" when HEAD is unborn, uses an unfamiliar ref backend (e.g. reftable),
// or cannot be read.
func readHEAD(dir string) string {
	return readHEADFromGitDir(resolveGitDir(dir))
}

func gitCommonDir(gitDir string) string {
	if gitDir == "" {
		return ""
	}
	if rawCommon, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		if common := strings.TrimSpace(string(rawCommon)); common != "" {
			if !filepath.IsAbs(common) {
				common = filepath.Join(gitDir, common)
			}
			return filepath.Clean(common)
		}
	}
	return gitDir
}

// readSymRefFromGitDir reads a symbolic ref target (e.g. "refs/remotes/origin/main"
// from "refs/remotes/origin/HEAD") without spawning git, or "" if not a symbolic ref.
func readSymRefFromGitDir(gitDir, ref string) string {
	if gitDir == "" || !strings.HasPrefix(ref, "refs/") || !filepath.IsLocal(filepath.FromSlash(ref)) {
		return ""
	}
	common := gitCommonDir(gitDir)
	raw, err := os.ReadFile(filepath.Join(common, filepath.FromSlash(ref)))
	if err != nil {
		return ""
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "ref:")
	if !ok {
		return ""
	}
	target = strings.TrimSpace(target)
	if !strings.HasPrefix(target, "refs/") || !filepath.IsLocal(filepath.FromSlash(target)) {
		return ""
	}
	return target
}

// readRefFromGitDir resolves ref (a "refs/..." path) to its hex OID via loose
// ref files (following up to 4 symbolic indirections) or packed-refs without
// spawning git, or "" if unresolved.
func readRefFromGitDir(gitDir, ref string) string {
	if gitDir == "" {
		return ""
	}
	common := gitCommonDir(gitDir)
	cur := ref
	for range 4 {
		if !strings.HasPrefix(cur, "refs/") || !filepath.IsLocal(filepath.FromSlash(cur)) {
			return ""
		}
		if raw, err := os.ReadFile(filepath.Join(common, filepath.FromSlash(cur))); err == nil {
			line := strings.TrimSpace(string(raw))
			if ValidateSHA(line) == nil {
				return line
			}
			if target, ok := strings.CutPrefix(line, "ref:"); ok {
				cur = strings.TrimSpace(target)
				continue
			}
			return ""
		}
		return readPackedRef(common, cur)
	}
	return ""
}

func readHEADFromGitDir(gitDir string) string {
	if gitDir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	if ValidateSHA(line) == nil {
		return line
	}
	ref, ok := strings.CutPrefix(line, "ref:")
	if !ok {
		return ""
	}
	return readRefFromGitDir(gitDir, strings.TrimSpace(ref))
}

func readPackedRef(gitDir, ref string) string {
	f, err := os.Open(filepath.Join(gitDir, "packed-refs"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if ok && name == ref && ValidateSHA(oid) == nil {
			return oid
		}
	}
	return ""
}

// countPackFiles counts total .pack files and non-promisor .pack files in
// gitCommonDir(gitDir)/objects/pack. Returns (0, 0) when gitDir is empty or unreadable.
func countPackFiles(gitDir string) (total, nonPromisor int) {
	if gitDir == "" {
		return 0, 0
	}
	entries, err := os.ReadDir(filepath.Join(gitCommonDir(gitDir), "objects", "pack"))
	if err != nil {
		return 0, 0
	}
	promisor := make(map[string]struct{})
	var packs []string
	for _, e := range entries {
		name := e.Name()
		if stem, ok := strings.CutSuffix(name, ".promisor"); ok {
			promisor[stem] = struct{}{}
		} else if stem, ok := strings.CutSuffix(name, ".pack"); ok {
			packs = append(packs, stem)
		}
	}
	for _, stem := range packs {
		total++
		if _, ok := promisor[stem]; !ok {
			nonPromisor++
		}
	}
	return total, nonPromisor
}

// readLooseRef reads a loose git ref under gitDir and returns its trimmed hex
// OID if valid, or "" if absent, symbolic, or unreadable.
func readLooseRef(gitDir, ref string) string {
	if gitDir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(ref)))
	if err != nil {
		return ""
	}
	oid := strings.TrimSpace(string(raw))
	if ValidateSHA(oid) != nil {
		return ""
	}
	return oid
}

// hasNonEmptyReflogs reports whether gitDir/logs contains at least one
// non-empty reflog file. Returns true if gitDir is empty or cannot be inspected.
func hasNonEmptyReflogs(gitDir string) bool {
	if gitDir == "" {
		return true
	}
	logsDir := filepath.Join(gitDir, "logs")
	if _, err := os.Lstat(logsDir); errors.Is(err, os.ErrNotExist) {
		return false
	} else if err != nil {
		return true
	}
	found := false
	_ = filepath.WalkDir(logsDir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if fi, statErr := d.Info(); statErr == nil && fi.Size() > 0 {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// compactRepoPacks consolidates accumulated sync packfiles and drops dead sync
// snapshots so auto-captured bases do not accumulate dozens of overlapping
// packs over time. Best-effort: never fails Apply.
//
// When base is present in the repo, it is pinned under BaseRef first so
// `git repack -a -d` never drops a bundle prerequisite that future syncs depend
// on. Using `repack -a -d -l -q` instead of `git gc --prune=now` drops
// unreachable packed sync objects in a single pass without unpacking them to
// loose objects, running a second object-graph walk in `git prune`, or spawning
// extra `pack-refs`/`worktree`/`rerere` helpers; `git repack` automatically
// passes `--exclude-promisor-objects` to `pack-objects` on partial clones
// (`--filter=blob:none`), keeping compaction strictly offline.
func compactRepoPacks(ctx context.Context, g Git, gitDir, base string) {
	if base != "" && !strings.EqualFold(readLooseRef(gitDir, BaseRef), base) {
		_, _ = g.Run(ctx, "-c", "core.fsync=none", "-c", "core.logAllRefUpdates=false", "--no-lazy-fetch", "update-ref", "--", BaseRef, base+"^{commit}")
	}
	// Expire both reachable and unreachable reflog entries only when non-empty
	// reflogs exist (the default --expire-unreachable is 30 days, which would
	// keep dead sync snapshots pinned across repack).
	if hasNonEmptyReflogs(gitDir) {
		_, _ = g.Run(ctx, "-c", "core.fsync=none", "reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all")
	}
	// Remove an empty HEAD reflog file so future sync checkouts running with
	// core.logAllRefUpdates=false do not keep appending to an existing file.
	if gitDir != "" {
		headLog := filepath.Join(gitDir, "logs", "HEAD")
		if fi, err := os.Lstat(headLog); err == nil && fi.Mode().IsRegular() && fi.Size() == 0 {
			_ = os.Remove(headLog)
		}
	}
	// On blobless partial clones (`remote.origin.promisor = true`), `repack -a -d`
	// passes `--exclude-promisor-objects` to `pack-objects`, which stops tree
	// traversal at any tree in a `.promisor` pack and silently deletes non-promisor
	// blobs reachable beneath it (e.g. BaseRef blobs when HEAD modified those files;
	// #19280). Meanwhile `repack --geometric=2` fails on git <= 2.47 with
	// "cannot use internal rev list with --stdin-packs" on partial clones.
	// Consolidate non-promisor packs directly via `pack-objects --stdin-packs`
	// so `.promisor` packs are untouched and no non-promisor object is dropped.
	if totalPacks, nonPromisorPacks := countPackFiles(gitDir); totalPacks > nonPromisorPacks || isPromisorOriginFromGitDir(ctx, g, gitDir) {
		compactPartialClonePacks(ctx, g, gitDir)
		return
	}
	_, _ = g.Run(ctx, "-c", "core.fsync=none", "--no-lazy-fetch", "repack", "-a", "-d", "-l", "-q")
}

// CompactRepoPacksIfMultiple consolidates packfiles in g.Dir when it is a git
// repository with more than one non-promisor packfile. Used right before base
// capture so warm bases are never published with near-threshold pack counts
// that would force every forked child workspace to repack on its first sync.
// Best-effort and strictly offline; returns compacted=false without spawning
// git when g.Dir is not a git repo or already has <= 1 non-promisor pack.
func CompactRepoPacksIfMultiple(ctx context.Context, g Git) (before, after int, compacted bool) {
	gitDir := resolveGitDir(g.Dir)
	if gitDir == "" {
		return 0, 0, false
	}
	totalBefore, nonPromBefore := countPackFiles(gitDir)
	if nonPromBefore <= 1 {
		return totalBefore, totalBefore, false
	}
	compactRepoPacks(ctx, g, gitDir, "")
	totalAfter, _ := countPackFiles(gitDir)
	return totalBefore, totalAfter, totalAfter < totalBefore
}

// compactPartialClonePacks consolidates multiple non-promisor packfiles into a
// single pack via `git pack-objects --stdin-packs` without touching `.promisor`
// or `.keep` packs and without running `--exclude-promisor-objects`.
func compactPartialClonePacks(ctx context.Context, g Git, gitDir string) {
	if gitDir == "" {
		return
	}
	packDir := filepath.Join(gitCommonDir(gitDir), "objects", "pack")
	entries, err := os.ReadDir(packDir)
	if err != nil {
		return
	}
	promisor := make(map[string]struct{})
	keep := make(map[string]struct{})
	var packs []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasSuffix(name, ".promisor"):
			promisor[strings.TrimSuffix(name, ".promisor")] = struct{}{}
		case strings.HasSuffix(name, ".keep"):
			keep[strings.TrimSuffix(name, ".keep")] = struct{}{}
		case strings.HasPrefix(name, "pack-") && strings.HasSuffix(name, ".pack"):
			packs = append(packs, strings.TrimSuffix(name, ".pack"))
		}
	}
	var compactStems, excludeStems []string
	for _, stem := range packs {
		if _, isProm := promisor[stem]; isProm {
			excludeStems = append(excludeStems, stem)
			continue
		}
		if _, isKeep := keep[stem]; isKeep {
			excludeStems = append(excludeStems, stem)
			continue
		}
		compactStems = append(compactStems, stem)
	}
	if len(compactStems) <= 1 {
		return
	}
	slices.Sort(compactStems)
	slices.Sort(excludeStems)

	var stdin bytes.Buffer
	for _, stem := range compactStems {
		stdin.WriteString(stem)
		stdin.WriteString(".pack\n")
	}
	for _, stem := range excludeStems {
		stdin.WriteByte('^')
		stdin.WriteString(stem)
		stdin.WriteString(".pack\n")
	}
	var stdout bytes.Buffer
	if err := g.run(ctx, &stdin, &stdout, "-c", "core.fsync=none", "--no-lazy-fetch", "pack-objects", "--stdin-packs", "--non-empty", "--quiet", filepath.Join(packDir, "pack")); err != nil {
		return
	}
	newHash := strings.TrimSpace(stdout.String())
	newStem := ""
	if newHash != "" {
		if ValidateSHA(newHash) != nil {
			return
		}
		newStem = "pack-" + newHash
		if _, err := os.Stat(filepath.Join(packDir, newStem+".pack")); err != nil {
			return
		}
		if _, err := os.Stat(filepath.Join(packDir, newStem+".idx")); err != nil {
			return
		}
	}
	sidecars := []string{".idx", ".pack", ".rev", ".bitmap", ".mtimes"}
	for _, stem := range compactStems {
		if stem == newStem {
			continue
		}
		for _, ext := range sidecars {
			_ = os.Remove(filepath.Join(packDir, stem+ext))
		}
	}
	// Remove any stale multi-pack-index that may still reference removed packs.
	for _, e := range entries {
		name := e.Name()
		if name == "multi-pack-index" || strings.HasPrefix(name, "multi-pack-index-") {
			_ = os.Remove(filepath.Join(packDir, name))
		}
	}
}

// removeBrokenLooseRef removes a loose ref file (such as refs/hotbed/sync) if
// a prior I/O error or ENOSPC left it empty or truncated, which otherwise
// makes every subsequent `git update-ref` fail with "reference broken".
func removeBrokenLooseRef(path string) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if err := ValidateSHA(strings.TrimSpace(string(raw))); err != nil {
		_ = os.Remove(path)
	}
}

// deinitDroppedInSubs walks populated submodules of g bottom-up and deinits any
// nested submodules absent from the commit parentRev records for each submodule.
func deinitDroppedInSubs(ctx context.Context, g Git, parentRev string) error {
	populated, err := populatedSubmodules(ctx, g)
	if err != nil {
		return err
	}
	for _, p := range populated {
		target, err := gitlink(ctx, g, parentRev, p)
		if err != nil {
			return err
		}
		if target == "" {
			continue
		}
		sg := g
		sg.Dir = filepath.Join(g.Dir, filepath.FromSlash(p))
		ok, err := hasCommit(ctx, sg, target)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := deinitDroppedInSubs(ctx, sg, target); err != nil {
			return err
		}
		if err := deinitDropped(ctx, sg, target); err != nil {
			return err
		}
	}
	return nil
}

var errSubmoduleCleanup = errors.New("cleanup failed submodule")

// fetchBundleCommit unbundles bundle into g, verifies that SyncRef in the
// bundle resolves to commit, and updates SyncRef rather than merely checking
// whether commit already exists somewhere in g's local object database.
//
// Rather than running "git bundle unbundle" (which spawns
// "git rev-list --objects --stdin --not --all --alternate-refs" and walks
// every ref and packfile — taking 7-160s on large partial clones over cold
// CladeFS), we parse the v2/v3 bundle header directly, verify prerequisite
// commits in O(1) via "--no-lazy-fetch cat-file --batch-check=%(objecttype)",
// and stream the packfile straight into "--no-lazy-fetch index-pack --fix-thin
// --stdin". This unpacks the packfile even when commit already exists locally
// (e.g. a rewound submodule on a --filter=blob:none clone whose historical
// blobs are missing) and falls back to "git bundle unbundle" only if a bundle
// advertises an unfamiliar v3 capability.
type unbundleOptions struct {
	// knownCommit is a commit OID already verified in g's object store (e.g.
	// HEAD of a checked-out worktree with an index), allowing unbundlePack to
	// skip spawning `git cat-file` for any prerequisite matching it.
	knownCommit string
	// fetchMissingPrereqs fetches any bundle prerequisites missing locally from
	// origin before piping the packfile into index-pack (used for submodules
	// whose base recorded a different commit than the upstream anchor, issue 46).
	fetchMissingPrereqs bool
}

func fetchBundleCommit(ctx context.Context, g Git, bundle, commit string) error {
	return fetchBundleCommitWithOptions(ctx, g, bundle, commit, unbundleOptions{})
}

func fetchBundleCommitWithKnown(ctx context.Context, g Git, bundle, commit, knownCommit string) error {
	return fetchBundleCommitWithOptions(ctx, g, bundle, commit, unbundleOptions{knownCommit: knownCommit})
}

func fetchBundleCommitWithOptions(ctx context.Context, g Git, bundle, commit string, opts unbundleOptions) error {
	if err := ValidateSHA(commit); err != nil {
		return fmt.Errorf("invalid commit: %w", err)
	}
	if err := validateBundlePath(bundle); err != nil {
		return fmt.Errorf("invalid bundle: %w", err)
	}
	refOID, err := unbundlePack(ctx, g, bundle, commit, opts)
	if err != nil {
		return err
	}
	if refOID == "" {
		return fmt.Errorf("bundle %s did not contain %s", bundle, SyncRef)
	}
	if err := ValidateSHA(refOID); err != nil {
		return fmt.Errorf("bundle %s has invalid OID for %s: %w", bundle, SyncRef, err)
	}
	if !strings.EqualFold(refOID, commit) {
		return fmt.Errorf("bundle %s carries commit %s for %s, want %s", bundle, refOID, SyncRef, commit)
	}
	// Passing <refOID>^{commit} verifies in the same git invocation that the
	// unbundled object exists locally and is a commit before writing SyncRef,
	// avoiding a separate rev-parse fork and pack-index reload.
	if _, err := g.Run(ctx, "-c", "core.fsync=none", "-c", "core.logAllRefUpdates=false", "--no-lazy-fetch", "update-ref", "--", SyncRef, refOID+"^{commit}"); err != nil {
		return fmt.Errorf("bundle %s did not unbundle commit for %s: %w", bundle, SyncRef, err)
	}
	return nil
}

func unbundlePack(ctx context.Context, g Git, bundle, wantCommit string, opts unbundleOptions) (string, error) {
	f, err := os.Open(bundle)
	if err != nil {
		return "", err
	}
	br := bufio.NewReaderSize(f, 64*1024)
	h, err := parseBundleHeader(bundle, br)
	if err != nil {
		_ = f.Close()
		return "", err
	}
	if h.unknownCap {
		_ = f.Close()
		if opts.fetchMissingPrereqs && len(h.prereqs) > 0 {
			if err := verifyOrFetchPrereqCommits(ctx, g, bundle, filterKnownPrereqs(h.prereqs, opts.knownCommit), true); err != nil {
				return "", err
			}
		}
		return unbundleWithGit(ctx, g, bundle)
	}
	defer f.Close()
	if h.syncRefOID == "" {
		return "", fmt.Errorf("bundle %s did not contain %s", bundle, SyncRef)
	}
	if err := ValidateSHA(h.syncRefOID); err != nil {
		return "", fmt.Errorf("bundle %s has invalid OID for %s: %w", bundle, SyncRef, err)
	}
	if !strings.EqualFold(h.syncRefOID, wantCommit) {
		return "", fmt.Errorf("bundle %s carries commit %s for %s, want %s", bundle, h.syncRefOID, SyncRef, wantCommit)
	}
	if unchecked := filterKnownPrereqs(h.prereqs, opts.knownCommit); len(unchecked) > 0 {
		if err := verifyOrFetchPrereqCommits(ctx, g, bundle, unchecked, opts.fetchMissingPrereqs); err != nil {
			return "", err
		}
	}
	magic, err := br.Peek(4)
	if err != nil || !bytes.Equal(magic, []byte("PACK")) {
		return "", fmt.Errorf("bundle %s does not contain a valid packfile", bundle)
	}
	// Ephemeral workspace syncs do not need per-file XFS journal flushes;
	// base captures run a full guest syscall.Sync() + filesystem quiesce on VM stop.
	if err := g.run(ctx, br, io.Discard, "-c", "core.fsync=none", "--no-lazy-fetch", "index-pack", "--fix-thin", "--stdin"); err != nil {
		return "", fmt.Errorf("unbundle %s: %w", bundle, err)
	}
	return h.syncRefOID, nil
}

func filterKnownPrereqs(prereqs []string, knownCommit string) []string {
	if knownCommit == "" || len(prereqs) == 0 {
		return prereqs
	}
	var out []string
	for _, p := range prereqs {
		if strings.EqualFold(p, knownCommit) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func unbundleWithGit(ctx context.Context, g Git, bundle string) (string, error) {
	lines, err := g.Lines(ctx, "--no-lazy-fetch", "bundle", "unbundle", "--", bundle)
	if err != nil {
		return "", err
	}
	for _, line := range lines {
		if id, ref, ok := strings.Cut(line, " "); ok && ref == SyncRef {
			return id, nil
		}
	}
	return "", nil
}

func verifyOrFetchPrereqCommits(ctx context.Context, g Git, bundle string, prereqs []string, fetchMissing bool) error {
	if len(prereqs) == 0 {
		return nil
	}
	var in strings.Builder
	for _, p := range prereqs {
		in.WriteString(p)
		in.WriteByte('\n')
	}
	var out bytes.Buffer
	if err := g.run(ctx, strings.NewReader(in.String()), &out, "--no-lazy-fetch", "cat-file", "--batch-check=%(objecttype)"); err != nil {
		return fmt.Errorf("verify prerequisites of bundle %s: %w", bundle, err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != len(prereqs) {
		return fmt.Errorf("verify prerequisites of bundle %s: got %d results for %d commits", bundle, len(lines), len(prereqs))
	}
	var missing []string
	for i, line := range lines {
		got := strings.TrimSpace(line)
		if got == "commit" {
			continue
		}
		if fetchMissing && strings.HasSuffix(got, " missing") {
			missing = append(missing, prereqs[i])
			continue
		}
		return fmt.Errorf("bundle %s requires missing prerequisite commit %s (%s)", bundle, prereqs[i], got)
	}
	if len(missing) == 0 {
		return nil
	}
	return fetchPrereqOIDsFromOrigin(ctx, g, missing)
}

func checkoutFetched(ctx context.Context, g Git, commit string) error {
	return checkoutFetchedWithGitDir(ctx, g, "", commit)
}

func refreshIndex(ctx context.Context, g Git) error {
	// Re-stat the index first: a file whose stat info drifted (a copy, a
	// touch) but whose content is unchanged would otherwise be rewritten by
	// the forced checkout, and get a new mtime for nothing. Stay strictly
	// offline (--no-lazy-fetch) so a partial clone never silently stalls on
	// promisor fetches during workspace sync.
	if _, err := g.Run(ctx, "-c", "core.fsync=none", "--no-lazy-fetch", "update-index", "-q", "--refresh"); err != nil {
		// update-index exits 1 when files differ from the index, which a
		// workspace with local edits does; checkout handles them.
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return err
		}
	}
	return nil
}

func checkoutFetchedWithGitDir(ctx context.Context, g Git, gitDir, commit string) error {
	return checkoutFetchedWithOptions(ctx, g, gitDir, commit, false)
}

func checkoutFetchedWithOptions(ctx context.Context, g Git, gitDir, commit string, indexRefreshed bool) error {
	if err := ValidateSHA(commit); err != nil {
		return fmt.Errorf("invalid commit: %w", err)
	}
	if err := deinitDroppedWithGitDir(ctx, g, gitDir, commit); err != nil {
		return err
	}
	if !indexRefreshed {
		if err := refreshIndex(ctx, g); err != nil {
			return err
		}
	}
	_, err := g.Run(ctx, "-c", "core.fsync=none", "-c", "core.logAllRefUpdates=false", "-c", "checkout.workers=0", "--no-lazy-fetch", "checkout", "--quiet", "--detach", "--force", commit, "--")
	return err
}

// fetchSubPrerequisites fetches from a submodule repo's origin each commit a
// bundle for it needs that the repo lacks, as git submodule update fetches a
// commit its checkout lacks. bundleSubs leaves out what the submodule commit
// the workspace's base records has, which a workspace can lack: a base
// captured from a workspace records its repo's upstream anchor commit but
// holds the submodules the workspace last synced, whose history need not
// hold the anchor's (issue 46).
func fetchSubPrerequisites(ctx context.Context, g Git, bundle string) error {
	prereqs, err := bundlePrerequisites(bundle)
	if err != nil {
		return err
	}
	if len(prereqs) == 0 {
		return nil
	}
	present, err := hasCommits(ctx, g, prereqs...)
	if err != nil {
		return err
	}
	var missing []string
	for i, c := range prereqs {
		if !present[i] {
			missing = append(missing, c)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fetchPrereqOIDsFromOrigin(ctx, g, missing)
}

func fetchPrereqOIDsFromOrigin(ctx context.Context, g Git, missing []string) error {
	slog.Warn("submodule lacks commits its sync bundle builds on: fetching them from its origin", "dir", g.Dir, "commits", missing)
	args := []string{"-c", "core.fsync=none", "-c", "core.logAllRefUpdates=false", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head"}
	if isPromisorOriginFromGitDir(ctx, g, resolveGitDir(g.Dir)) {
		args = append(args, "--filter=blob:none")
	}
	args = append(args, "origin")
	args = append(args, missing...)
	if _, err := g.Run(ctx, args...); err != nil {
		return fmt.Errorf("it lacks %s, which its sync bundle builds on, and its origin could not give them: %w", strings.Join(missing, ", "), err)
	}
	return nil
}

type bundleHeader struct {
	prereqs    []string
	syncRefOID string
	unknownCap bool
}

// parseBundleHeader reads a git bundle v2/v3 header up through its terminating
// blank line, leaving br positioned at the first byte of the embedded packfile.
func parseBundleHeader(bundle string, br *bufio.Reader) (bundleHeader, error) {
	var h bundleHeader
	for first := true; ; first = false {
		line, err := br.ReadString('\n')
		if err != nil {
			return bundleHeader{}, fmt.Errorf("read the header of bundle %s: %w", bundle, err)
		}
		line = strings.TrimSuffix(line, "\n")
		if first {
			switch line {
			case "# v2 git bundle", "# v3 git bundle":
			default:
				if !strings.HasPrefix(line, "# v") || !strings.HasSuffix(line, " git bundle") {
					return bundleHeader{}, fmt.Errorf("%s is not a git bundle", bundle)
				}
				h.unknownCap = true
			}
			continue
		}
		if line == "" {
			return h, nil
		}
		if capLine, ok := strings.CutPrefix(line, "@"); ok {
			if capLine != "object-format=sha1" && capLine != "object-format=sha256" {
				h.unknownCap = true
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "-"); ok {
			oid, _, _ := strings.Cut(rest, " ")
			if err := ValidateSHA(oid); err != nil {
				return bundleHeader{}, fmt.Errorf("bundle %s: prerequisite %q: %w", bundle, oid, err)
			}
			h.prereqs = append(h.prereqs, oid)
			continue
		}
		if id, ref, ok := strings.Cut(line, " "); ok && ref == SyncRef {
			h.syncRefOID = id
		}
	}
}

// bundlePrerequisites is the commits a git bundle file says it builds on:
// the "-<oid>" lines of its header.
func bundlePrerequisites(bundle string) ([]string, error) {
	f, err := os.Open(bundle)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h, err := parseBundleHeader(bundle, bufio.NewReader(f))
	if err != nil {
		return nil, err
	}
	return h.prereqs, nil
}

// deinitDropped removes the checkouts of submodules that commit no longer
// has at their paths, which git checkout leaves behind. Their repos stay
// in the parent's, for a submodule moved elsewhere to use.
func deinitDropped(ctx context.Context, g Git, commit string) error {
	return deinitDroppedWithGitDir(ctx, g, "", commit)
}

func deinitDroppedWithGitDir(ctx context.Context, g Git, gitDir, commit string) error {
	if err := ValidateSHA(commit); err != nil {
		return fmt.Errorf("invalid commit: %w", err)
	}
	// Fast path for repositories without submodules: if neither .gitmodules nor
	// <gitDir>/modules exists, there are no initialized submodules to deinit,
	// avoiding a full `git ls-files --stage -z` index scan on every sync.
	if gitDir == "" {
		gitDir = resolveGitDir(g.Dir)
	}
	if gitDir != "" {
		_, gmErr := os.Lstat(filepath.Join(g.Dir, ".gitmodules"))
		_, modErr := os.Lstat(filepath.Join(gitDir, "modules"))
		if errors.Is(gmErr, os.ErrNotExist) && errors.Is(modErr, os.ErrNotExist) {
			return nil
		}
	}
	populated, err := populatedSubmodules(ctx, g)
	if err != nil || len(populated) == 0 {
		return err
	}
	var out bytes.Buffer
	args := append([]string{"--no-lazy-fetch", "--literal-pathspecs", "ls-tree", "-z", "--full-tree", commit, "--"}, populated...)
	if err := g.run(ctx, nil, &out, args...); err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, entry := range strings.Split(out.String(), "\x00") {
		if meta, path, ok := strings.Cut(entry, "\t"); ok && strings.HasPrefix(meta, "160000 ") {
			kept[path] = true
		}
	}
	dropped := []string{"submodule", "deinit", "--quiet", "--force", "--"}
	for _, p := range populated {
		if !kept[p] {
			dropped = append(dropped, p)
		}
	}
	if len(dropped) == 5 {
		return nil
	}
	_, err = g.Run(ctx, append([]string{"--literal-pathspecs"}, dropped...)...)
	return err
}

// checkoutSub checks out s in the submodule at rel in parent's checkout
// pg.Dir, which must record s's commit there. A submodule with no checkout
// gets one as git submodule update would make it: in the repo the parent
// keeps for it (one moved since the base still has it), or a new one, its
// origin the one .gitmodules names, moved into the parent's.
func checkoutSub(ctx context.Context, pg Git, rel string, s SubCheckout) (retErr error) {
	if got, err := gitlink(ctx, pg, "HEAD", rel); err != nil {
		return err
	} else if got != s.Commit {
		return fmt.Errorf("the parent records %q there, not the snapshot %s", got, s.Commit)
	}
	sg := pg
	sg.Dir = filepath.Join(pg.Dir, filepath.FromSlash(rel))
	if _, err := os.Lstat(filepath.Join(sg.Dir, ".git")); err == nil {
		subGitDir := resolveGitDir(sg.Dir)
		knownHead := ""
		if subGitDir != "" {
			if subHead := readHEAD(sg.Dir); subHead != "" {
				if _, statErr := os.Stat(filepath.Join(subGitDir, "index")); statErr == nil {
					knownHead = subHead
				}
			}
		}
		if err := fetchBundleCommitWithOptions(ctx, sg, s.Bundle, s.Commit, unbundleOptions{
			knownCommit:         knownHead,
			fetchMissingPrereqs: true,
		}); err != nil {
			return err
		}
		return checkoutFetchedWithGitDir(ctx, sg, subGitDir, s.Commit)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Absence of .git does not establish ownership of sg.Dir: it may be a
	// pre-existing directory holding untracked workspace/build files. Refuse
	// any non-directory, symlink, or non-empty directory before mutating it.
	var preDirInfo os.FileInfo
	if fi, err := os.Lstat(sg.Dir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("destination %q is not a directory", rel)
		}
		entries, err := os.ReadDir(sg.Dir)
		if err != nil {
			return fmt.Errorf("read destination %q: %w", rel, err)
		}
		if len(entries) > 0 {
			return fmt.Errorf("destination %q is not empty", rel)
		}
		preDirInfo = fi
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	names, err := submoduleNames(ctx, pg, "")
	if err != nil {
		return err
	}
	name, ok := names[rel]
	if !ok {
		return errors.New("no .gitmodules entry names it")
	}
	if _, err := pg.Run(ctx, "submodule", "init", "--quiet", "--", rel); err != nil {
		return err
	}
	gitDir := resolveGitDir(pg.Dir)
	if gitDir == "" {
		gitDir, err = pg.Run(ctx, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return err
		}
	}
	kept := filepath.Join(gitDir, "modules", filepath.FromSlash(name))
	if _, err := os.Stat(kept); err == nil {
		mg := pg
		mg.Dir = kept
		if err := fetchBundleCommitWithOptions(ctx, mg, s.Bundle, s.Commit, unbundleOptions{fetchMissingPrereqs: true}); err != nil {
			return err
		}
		_, err := pg.Run(ctx, "-c", "core.fsync=none", "-c", "core.logAllRefUpdates=false", "-c", "checkout.workers=0", "submodule", "update", "--quiet", "--no-fetch", "--force", "--", rel)
		return err
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	url, err := pg.Run(ctx, "config", "--get", "--", "submodule."+name+".url")
	if err != nil {
		return fmt.Errorf("no URL for it: %w", err)
	}
	if strings.HasPrefix(url, "-") {
		return fmt.Errorf("submodule URL %q must not start with '-'", url)
	}
	if _, err := pg.Run(ctx, "init", "--quiet", "--", rel); err != nil {
		return err
	}
	cleanupNew := true
	defer func() {
		if !cleanupNew {
			return
		}
		if cleanErr := cleanupNewSubmoduleDir(sg.Dir, preDirInfo); cleanErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("%w %s: %w", errSubmoduleCleanup, rel, cleanErr))
		}
	}()
	if _, err := sg.Run(ctx, "remote", "add", "--", "origin", url); err != nil {
		return err
	}
	if err := fetchBundleCommitWithOptions(ctx, sg, s.Bundle, s.Commit, unbundleOptions{fetchMissingPrereqs: true}); err != nil {
		return err
	}
	if err := checkoutFetched(ctx, sg, s.Commit); err != nil {
		return err
	}
	if _, err := pg.Run(ctx, "submodule", "absorbgitdirs", "--", rel); err != nil {
		return err
	}
	cleanupNew = false
	return nil
}

// cleanupNewSubmoduleDir removes only artifacts created by a failed brand-new
// submodule initialization in dir. If dir did not exist before git init
// (preDirInfo == nil), it removes dir itself; if dir already existed and was
// verified empty (such as an empty gitlink directory created by git checkout),
// it verifies dir is still the same real directory and removes only its
// entries so git rollback can cleanly remove or keep the directory.
func cleanupNewSubmoduleDir(dir string, preDirInfo os.FileInfo) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%q is not a directory", dir)
	}
	if preDirInfo == nil {
		return os.RemoveAll(dir)
	}
	if !os.SameFile(preDirInfo, fi) {
		return fmt.Errorf("%q changed during submodule initialization", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
