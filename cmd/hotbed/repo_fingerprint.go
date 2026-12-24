package main

import (
	"context"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/setup"
)

const (
	maxFingerprintCacheEntries = 64
	maxFingerprintExtensions   = 256
	maxFingerprintFiles        = 512
	maxFingerprintDirs         = 256
	fingerprintGitTimeout      = 3 * time.Second
)

type repoFingerprintCache struct {
	Repos map[string]repoFingerprintCacheEntry `json:"repos"`
}

type repoFingerprintCacheEntry struct {
	IndexMtime int64    `json:"indexMtime"`
	IndexSize  int64    `json:"indexSize"`
	Tree       string   `json:"tree,omitempty"`
	Extensions []string `json:"extensions,omitempty"`
	Files      []string `json:"files,omitempty"`
	Dirs       []string `json:"dirs,omitempty"`
	UpdatedAt  int64    `json:"updatedAt"`
}

func (e repoFingerprintCacheEntry) toProto() *pb.RepoFileFingerprint {
	if e.Tree == "" && len(e.Extensions) == 0 && len(e.Files) == 0 && len(e.Dirs) == 0 {
		return nil
	}
	return &pb.RepoFileFingerprint{
		Tree:       e.Tree,
		Extensions: slices.Clone(e.Extensions),
		Files:      slices.Clone(e.Files),
		Dirs:       slices.Clone(e.Dirs),
	}
}

func repoFingerprintCachePath(cacheDir string) string {
	if cacheDir != "" {
		return filepath.Join(cacheDir, "repo-fingerprints.json")
	}
	dir, err := setup.DefaultDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "repo-fingerprints.json")
}

// gitIndexPath resolves the Git index file path for a checkout root, handling
// both normal repositories (.git/index) and worktrees/submodules where .git is
// a text file containing "gitdir: <path>".
func gitIndexPath(root string) string {
	dotGit := filepath.Join(root, ".git")
	fi, err := os.Stat(dotGit)
	if err != nil {
		return ""
	}
	if fi.IsDir() {
		return filepath.Join(dotGit, "index")
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "gitdir:"); ok {
			gitDir := strings.TrimSpace(after)
			if gitDir == "" {
				return ""
			}
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(root, gitDir)
			}
			return filepath.Join(filepath.Clean(gitDir), "index")
		}
	}
	return ""
}

// cachedRepoFingerprint returns a compact file fingerprint for the Git checkout
// at root, backed by a small JSON cache keyed by (.git/index mtime, size) so
// repeat session starts and syncs do zero git spawns when the index is unchanged.
// Best-effort: returns nil on any error.
func cachedRepoFingerprint(ctx context.Context, cacheDir, root, knownTree string) *pb.RepoFileFingerprint {
	return cachedRepoFingerprintWith(ctx, cacheDir, root, knownTree, computeRepoFingerprint)
}

func cachedRepoFingerprintWith(
	ctx context.Context,
	cacheDir, root, knownTree string,
	compute func(ctx context.Context, root, knownTree string) (*pb.RepoFileFingerprint, error),
) *pb.RepoFileFingerprint {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	cleanRoot := filepath.Clean(root)
	cachePath := repoFingerprintCachePath(cacheDir)

	var (
		hasIndex   bool
		indexMtime int64
		indexSize  int64
	)
	if idxPath := gitIndexPath(cleanRoot); idxPath != "" {
		if st, err := os.Stat(idxPath); err == nil {
			hasIndex = true
			indexMtime = st.ModTime().UnixNano()
			indexSize = st.Size()
		}
	}

	cache := loadRepoFingerprintCache(cachePath)
	if hasIndex {
		if entry, ok := cache.Repos[cleanRoot]; ok && entry.IndexMtime == indexMtime && entry.IndexSize == indexSize {
			if fp := entry.toProto(); fp != nil {
				return fp
			}
		}
	}

	gctx, cancel := context.WithTimeout(ctx, fingerprintGitTimeout)
	defer cancel()
	fp, err := compute(gctx, cleanRoot, knownTree)
	if err != nil || fp == nil {
		return nil
	}

	if hasIndex && cachePath != "" {
		if cache.Repos == nil {
			cache.Repos = map[string]repoFingerprintCacheEntry{}
		}
		cache.Repos[cleanRoot] = repoFingerprintCacheEntry{
			IndexMtime: indexMtime,
			IndexSize:  indexSize,
			Tree:       fp.Tree,
			Extensions: fp.Extensions,
			Files:      fp.Files,
			Dirs:       fp.Dirs,
			UpdatedAt:  time.Now().Unix(),
		}
		pruneRepoFingerprintCache(&cache)
		saveRepoFingerprintCache(cachePath, cache)
	}
	return fp
}

func computeRepoFingerprint(ctx context.Context, root, knownTree string) (*pb.RepoFileFingerprint, error) {
	g := gitops.Git{Dir: root}
	raw, err := g.Raw(ctx, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	tree := strings.TrimSpace(knownTree)
	if tree == "" {
		if out, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "HEAD^{tree}"); err == nil {
			tree = strings.TrimSpace(out)
		}
	}
	var paths []string
	if raw != "" {
		paths = strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	}
	return fingerprintFromPaths(tree, paths), nil
}

// fingerprintFromPaths builds a normalized RepoFileFingerprint from tracked
// repo-relative POSIX paths.
func fingerprintFromPaths(tree string, paths []string) *pb.RepoFileFingerprint {
	extSet := map[string]struct{}{}
	dirSet := map[string]struct{}{}
	rootFileSet := map[string]struct{}{}
	depth2FileSet := map[string]struct{}{}

	for _, raw := range paths {
		p := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"), "./")
		if p == "" {
			continue
		}
		base := path.Base(p)
		if ext := strings.ToLower(path.Ext(base)); ext != "" && !(strings.HasPrefix(base, ".") && strings.Count(base, ".") == 1) {
			extSet[ext] = struct{}{}
		}
		slash := strings.IndexByte(p, '/')
		if slash < 0 {
			rootFileSet[p] = struct{}{}
			continue
		}
		topDir := p[:slash]
		if topDir != "" {
			dirSet[topDir] = struct{}{}
		}
		if strings.IndexByte(p[slash+1:], '/') < 0 {
			depth2FileSet[p] = struct{}{}
		}
	}

	if tree == "" && len(extSet) == 0 && len(dirSet) == 0 && len(rootFileSet) == 0 && len(depth2FileSet) == 0 {
		return nil
	}

	extensions := sortedCap(extSet, maxFingerprintExtensions)
	dirs := sortedCap(dirSet, maxFingerprintDirs)

	// Prioritize root-level files before depth-2 files so important manifest
	// files (Cargo.toml, go.mod, wrangler.jsonc, etc.) are never crowded out.
	rootFiles := sortedCap(rootFileSet, maxFingerprintFiles)
	files := rootFiles
	if rem := maxFingerprintFiles - len(rootFiles); rem > 0 && len(depth2FileSet) > 0 {
		files = append(files, sortedCap(depth2FileSet, rem)...)
		slices.Sort(files)
	}

	return &pb.RepoFileFingerprint{
		Tree:       tree,
		Extensions: extensions,
		Files:      files,
		Dirs:       dirs,
	}
}

func sortedCap(set map[string]struct{}, limit int) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func loadRepoFingerprintCache(path string) repoFingerprintCache {
	c := repoFingerprintCache{Repos: map[string]repoFingerprintCacheEntry{}}
	if path == "" {
		return c
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	if err := json.Unmarshal(b, &c); err != nil || c.Repos == nil {
		return repoFingerprintCache{Repos: map[string]repoFingerprintCacheEntry{}}
	}
	return c
}

func pruneRepoFingerprintCache(c *repoFingerprintCache) {
	if len(c.Repos) <= maxFingerprintCacheEntries {
		return
	}
	type item struct {
		root string
		at   int64
	}
	items := make([]item, 0, len(c.Repos))
	for k, v := range c.Repos {
		items = append(items, item{root: k, at: v.UpdatedAt})
	}
	slices.SortFunc(items, func(a, b item) int {
		if a.at < b.at {
			return -1
		}
		if a.at > b.at {
			return 1
		}
		return strings.Compare(a.root, b.root)
	})
	drop := len(c.Repos) - maxFingerprintCacheEntries
	for i := 0; i < drop; i++ {
		delete(c.Repos, items[i].root)
	}
}

func saveRepoFingerprintCache(cachePath string, c repoFingerprintCache) {
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "repo-fingerprints-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, cachePath); err != nil {
		_ = os.Remove(tmpPath)
	}
}
