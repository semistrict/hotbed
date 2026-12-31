package gitops

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
)

// RepoChanges describes the files added, modified, or deleted in a workspace
// repo checkout relative to HEAD (the last synced commit).
type RepoChanges struct {
	// Head is the checkout's current HEAD commit SHA (empty if unborn).
	Head string
	// ChangedPaths are sorted repo-relative paths of files added or modified
	// (regular files and symlinks) to stream back to the caller.
	ChangedPaths []string
	// DeletedPaths are sorted repo-relative paths of tracked files deleted
	// relative to HEAD.
	DeletedPaths []string
}

// CollectRepoChanges inspects the repo checkout g.Dir (opened as repoRoot)
// relative to HEAD and returns the repo-relative paths to pull back.
//
// When filterPaths is empty, it returns all tracked modifications/additions,
// tracked deletions, and untracked non-ignored files (automatically excluding
// .gitignore'd build artifacts such as node_modules/ and target/).
//
// When filterPaths is non-empty, it filters those changes to paths matching
// any requested file or directory prefix, and ALSO includes any explicitly
// requested existing files/directories even if they are gitignored. If an
// explicit path matches no change and does not exist on disk, it returns
// CodeNotFound.
func CollectRepoChanges(ctx context.Context, g Git, repoRoot *os.Root, filterPaths []string) (RepoChanges, error) {
	var out RepoChanges
	if head, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		out.Head = strings.TrimSpace(head)
	}

	changedSet := map[string]bool{}
	deletedSet := map[string]bool{}

	if out.Head != "" {
		// git diff --name-status -z --no-renames HEAD compares HEAD against the
		// working tree (capturing both staged and unstaged edits, additions,
		// typechanges, and deletions).
		diffOut, err := g.Run(ctx, "diff", "--name-status", "-z", "--no-renames", "HEAD", "--")
		if err != nil {
			return RepoChanges{}, err
		}
		parts := strings.Split(diffOut, "\x00")
		for i := 0; i+1 < len(parts); i += 2 {
			status := parts[i]
			p := parts[i+1]
			if p == "" || ValidatePullPath(p) != nil {
				continue
			}
			switch status {
			case "D":
				deletedSet[p] = true
			case "A", "M", "T", "U":
				// Skip submodule gitlinks (directories) or vanished files.
				if fi, err := repoRoot.Lstat(filepath.FromSlash(p)); err == nil && !fi.IsDir() {
					changedSet[p] = true
				}
			}
		}
	}

	// Untracked non-ignored files (respects .gitignore / .git/info/exclude).
	untrackedOut, err := g.Run(ctx, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return RepoChanges{}, err
	}
	for _, p := range strings.Split(untrackedOut, "\x00") {
		if p == "" || ValidatePullPath(p) != nil {
			continue
		}
		if fi, err := repoRoot.Lstat(filepath.FromSlash(p)); err == nil && !fi.IsDir() {
			changedSet[p] = true
			delete(deletedSet, p)
		}
	}

	if len(filterPaths) == 0 {
		out.ChangedPaths = sortedKeys(changedSet)
		out.DeletedPaths = sortedKeys(deletedSet)
		return out, nil
	}

	// Normalize and validate explicit filter paths.
	normFilters := make([]string, 0, len(filterPaths))
	for _, raw := range filterPaths {
		p, err := normalizePullPath(raw)
		if err != nil {
			return RepoChanges{}, err
		}
		normFilters = append(normFilters, p)
	}

	matchedChanged := map[string]bool{}
	matchedDeleted := map[string]bool{}
	for _, f := range normFilters {
		matchedAny := false
		for p := range changedSet {
			if pathMatchesFilter(p, f) {
				matchedChanged[p] = true
				matchedAny = true
			}
		}
		for p := range deletedSet {
			if pathMatchesFilter(p, f) {
				matchedDeleted[p] = true
				matchedAny = true
			}
		}
		// If the explicit path exists on disk (e.g., an explicitly requested
		// gitignored generated file or unchanged file), include it too.
		fi, statErr := repoRoot.Lstat(filepath.FromSlash(f))
		switch {
		case statErr == nil && !fi.IsDir():
			matchedChanged[f] = true
			matchedAny = true
		case statErr == nil && fi.IsDir():
			if !matchedAny {
				// Walk the explicitly named directory for regular files/symlinks
				// (skipping .git) when no tracked/untracked diff matched under it.
				if err := collectDirFiles(repoRoot, f, matchedChanged); err != nil {
					return RepoChanges{}, err
				}
				matchedAny = true
			}
		case !matchedAny:
			if errors.Is(statErr, fs.ErrNotExist) {
				return RepoChanges{}, api.Errorf(api.CodeNotFound, "%s: no such file or directory in the workspace repo", f)
			}
			return RepoChanges{}, api.Errorf(api.CodeInvalidArgs, "%s: %v", f, statErr)
		}
	}

	out.ChangedPaths = sortedKeys(matchedChanged)
	out.DeletedPaths = sortedKeys(matchedDeleted)
	return out, nil
}

func normalizePullPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", api.Errorf(api.CodeInvalidArgs, "pull path must not be empty")
	}
	clean := path.Clean(strings.TrimPrefix(filepath.ToSlash(raw), "./"))
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", api.Errorf(api.CodeInvalidArgs, "pull path %q is outside the repo checkout", raw)
	}
	return clean, ValidatePullPath(clean)
}

// ValidatePullPath checks the wire path at both ends of a pull. The checkout
// may be case insensitive even when the workspace is not.
func ValidatePullPath(p string) error {
	if p == "." || !fs.ValidPath(p) || !filepath.IsLocal(filepath.FromSlash(p)) || strings.ContainsAny(p, "\x00\\") {
		return api.Errorf(api.CodeInvalidArgs, "invalid pull path %q", p)
	}
	for part := range strings.SplitSeq(p, "/") {
		// Ignore the format characters Git ignores on HFS+.
		name := strings.Map(func(r rune) rune {
			if (r >= 0x200c && r <= 0x200f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x206a && r <= 0x206f) || r == 0xfeff {
				return -1
			}
			return r
		}, part)
		if strings.EqualFold(name, ".git") || strings.EqualFold(name, ".gitmodules") {
			return api.Errorf(api.CodeInvalidArgs, "refusing to pull internal git metadata path %q", p)
		}
	}
	return nil
}

func pathMatchesFilter(p, filter string) bool {
	return p == filter || strings.HasPrefix(p, filter+"/")
}

func collectDirFiles(root *os.Root, dir string, dst map[string]bool) error {
	f, err := root.Open(filepath.FromSlash(dir))
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return err
	}
	slices.Sort(names)
	for _, name := range names {
		if ValidatePullPath(name) != nil {
			continue
		}
		rel := path.Join(dir, name)
		fi, err := root.Lstat(filepath.FromSlash(rel))
		if err != nil {
			return err
		}
		if fi.IsDir() {
			if err := collectDirFiles(root, rel, dst); err != nil {
				return err
			}
			continue
		}
		dst[rel] = true
	}
	return nil
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// VerifyHead verifies that the git repository at dir has its on-disk HEAD
// commit equal to expectedHead (40-char SHA). It reads .git/HEAD directly
// without spawning git when possible (~50us), falling back to git rev-parse
// only if .git/HEAD is a symbolic ref whose ref file cannot be read directly.
func VerifyHead(dir, expectedHead string) (actual string, ok bool) {
	if expectedHead == "" {
		return "", true
	}
	gitDir := resolveGitDir(dir)
	if gitDir == "" {
		return "", false
	}
	actual = readHEADFromGitDir(gitDir)
	return actual, strings.EqualFold(actual, expectedHead)
}
