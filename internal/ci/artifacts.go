package ci

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// ciArtifactSinglePutMax is the threshold above which uploadRemoteArtifact
	// switches to R2 multipart upload to stay well under Cloudflare's 100 MiB
	// single-request proxy limit.
	ciArtifactSinglePutMax  = 50 << 20 // 50 MiB
	ciArtifactMultipartPart = 32 << 20 // 32 MiB per part
)

// stepHomeDir returns the active HOME directory for a CI step, honoring step
// and job environment overrides before falling back to process/OS defaults.
func stepHomeDir(stepEnv map[string]string) string {
	if h := strings.TrimSpace(stepEnv["HOME"]); h != "" {
		return h
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return ""
}

// expandHomePath expands a leading "~" or "~/..." to home, matching GitHub
// Actions' @actions/glob tilde expansion (while leaving "~otheruser" literal).
func expandHomePath(p, home string) string {
	p = strings.TrimSpace(p)
	if home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

// resolveActionPath expands a leading ~ to home and resolves relative paths
// against workDir (GITHUB_WORKSPACE).
func resolveActionPath(workDir, home, p string) string {
	return resolveDir(workDir, expandHomePath(p, home))
}

// splitActionPaths parses a GitHub Actions multi-line `path:` input, expanding
// leading ~ on every line and separating `!`-prefixed exclusion lines.
func splitActionPaths(raw, workDir, home string) (includes, excludes []string) {
	for _, line := range splitLines(raw) {
		if strings.HasPrefix(line, "!") {
			pat := strings.TrimSpace(line[1:])
			if pat != "" {
				excludes = append(excludes, resolveActionPath(workDir, home, pat))
			}
			continue
		}
		includes = append(includes, resolveActionPath(workDir, home, line))
	}
	return includes, excludes
}

func hasGlobMeta(p string) bool {
	return strings.ContainsAny(p, "*?[")
}

// globStaticPrefix returns the longest directory prefix of pattern that
// contains no glob metacharacters (*, ?, [).
func globStaticPrefix(pattern string) string {
	slash := filepath.ToSlash(filepath.Clean(pattern))
	abs := strings.HasPrefix(slash, "/")
	parts := strings.Split(strings.TrimPrefix(slash, "/"), "/")
	var static []string
	for _, seg := range parts {
		if hasGlobMeta(seg) {
			break
		}
		static = append(static, seg)
	}
	if len(static) == 0 {
		if abs {
			return "/"
		}
		return "."
	}
	joined := strings.Join(static, "/")
	if abs {
		return filepath.FromSlash("/" + joined)
	}
	return filepath.FromSlash(joined)
}

// matchGlobPattern matches target against pattern using GitHub Actions
// (@actions/glob) semantics where a "**" segment matches zero or more path
// segments and other segments use standard glob matching (*, ?, [...]).
func matchGlobPattern(pattern, target string) bool {
	pClean := filepath.ToSlash(filepath.Clean(pattern))
	tClean := filepath.ToSlash(filepath.Clean(target))
	if strings.HasPrefix(pClean, "/") != strings.HasPrefix(tClean, "/") {
		return false
	}
	pSegs := splitCleanSlash(strings.TrimPrefix(pClean, "/"))
	tSegs := splitCleanSlash(strings.TrimPrefix(tClean, "/"))

	// Memoized O(len(pSegs) * len(tSegs)) DP over segment indices.
	dp := make([]int8, (len(pSegs)+1)*(len(tSegs)+1))
	cols := len(tSegs) + 1
	var match func(pi, ti int) bool
	match = func(pi, ti int) bool {
		idx := pi*cols + ti
		if dp[idx] != 0 {
			return dp[idx] == 1
		}
		var ok bool
		switch {
		case pi == len(pSegs) && ti == len(tSegs):
			ok = true
		case pi == len(pSegs):
			ok = false
		case pSegs[pi] == "**":
			// "**" matches 0 segments or consumes 1 segment and stays on "**".
			ok = match(pi+1, ti) || (ti < len(tSegs) && match(pi, ti+1))
		case ti == len(tSegs):
			ok = false
		default:
			m, err := path.Match(pSegs[pi], tSegs[ti])
			ok = err == nil && m && match(pi+1, ti+1)
		}
		if ok {
			dp[idx] = 1
		} else {
			dp[idx] = -1
		}
		return ok
	}
	return match(0, 0)
}

func splitCleanSlash(s string) []string {
	if s == "" || s == "." {
		return nil
	}
	return strings.Split(s, "/")
}

func matchesAnyExclude(p string, excludes []string) bool {
	if len(excludes) == 0 {
		return false
	}
	clean := filepath.Clean(p)
	for _, ex := range excludes {
		cleanEx := filepath.Clean(ex)
		if clean == cleanEx || strings.HasPrefix(clean, cleanEx+string(filepath.Separator)) {
			return true
		}
		if matchGlobPattern(cleanEx, clean) {
			return true
		}
	}
	return false
}

type artifactFile struct {
	src string
	rel string
}

// expandArtifactFiles expands GitHub Actions upload-artifact include patterns
// (supporting literals, directories, *, ?, [...], and ** globstars), filters
// out `!` exclude patterns, and computes each file's destination relative path
// preserving subdirectories for both in-workspace and external paths.
func expandArtifactFiles(includes, excludes []string, workDir string) ([]artifactFile, error) {
	seen := map[string]struct{}{}
	var out []artifactFile

	relPath := func(filePath, baseDir string) string {
		if workDir != "" {
			if r, err := filepath.Rel(workDir, filePath); err == nil && r != "." && !strings.HasPrefix(r, "..") {
				return r
			}
		}
		if baseDir != "" {
			if r, err := filepath.Rel(baseDir, filePath); err == nil && r != "." && !strings.HasPrefix(r, "..") {
				return r
			}
		}
		return filepath.Base(filePath)
	}

	addFile := func(filePath, baseDir string) {
		clean := filepath.Clean(filePath)
		if matchesAnyExclude(clean, excludes) {
			return
		}
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, artifactFile{src: clean, rel: relPath(clean, baseDir)})
	}

	for _, rawPat := range includes {
		pat := filepath.Clean(rawPat)
		if !hasGlobMeta(pat) {
			info, err := os.Stat(pat)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, err
			}
			if !info.IsDir() {
				addFile(pat, filepath.Dir(pat))
				continue
			}
			err = filepath.WalkDir(pat, func(p string, d fs.DirEntry, werr error) error {
				if werr != nil {
					if os.IsNotExist(werr) {
						return nil
					}
					return werr
				}
				if d.IsDir() {
					if matchesAnyExclude(p, excludes) {
						return filepath.SkipDir
					}
					return nil
				}
				addFile(p, pat)
				return nil
			})
			if err != nil {
				return nil, err
			}
			continue
		}

		baseDir := globStaticPrefix(pat)
		if _, err := os.Stat(baseDir); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		hasGlobstar := strings.Contains(filepath.ToSlash(pat), "**")
		patDepth := len(splitCleanSlash(strings.TrimPrefix(filepath.ToSlash(pat), "/")))
		var matchedDirPrefixes []string
		underMatchedDir := func(p string) bool {
			for _, prefix := range matchedDirPrefixes {
				if p == prefix || strings.HasPrefix(p, prefix+string(filepath.Separator)) {
					return true
				}
			}
			return false
		}
		err := filepath.WalkDir(baseDir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				if os.IsNotExist(werr) {
					return nil
				}
				return werr
			}
			cleanP := filepath.Clean(p)
			if d.IsDir() {
				if cleanP != filepath.Clean(baseDir) && matchesAnyExclude(cleanP, excludes) {
					return filepath.SkipDir
				}
				if matchGlobPattern(pat, cleanP) {
					matchedDirPrefixes = append(matchedDirPrefixes, cleanP)
					return nil
				}
				if !hasGlobstar && !underMatchedDir(cleanP) {
					curDepth := len(splitCleanSlash(strings.TrimPrefix(filepath.ToSlash(cleanP), "/")))
					if curDepth >= patDepth {
						return filepath.SkipDir
					}
				}
				return nil
			}
			if underMatchedDir(cleanP) || matchGlobPattern(pat, cleanP) {
				addFile(cleanP, baseDir)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out, nil
}

// uploadRemoteArtifact packages dirPath into a temporary tar archive and
// streams it to the controller's run-scoped R2 artifact endpoint (using
// multipart upload when the archive exceeds ciArtifactSinglePutMax).
func uploadRemoteArtifact(ctx context.Context, baseURL, token, artName, dirPath string) (int64, error) {
	return uploadRemoteArtifactWithLimit(ctx, baseURL, token, artName, dirPath, ciArtifactSinglePutMax, ciArtifactMultipartPart)
}

func uploadRemoteArtifactWithLimit(ctx context.Context, baseURL, token, artName, dirPath string, singlePutMax, partSize int64) (int64, error) {
	tmpFile, err := os.CreateTemp("", "hotbed-ci-artifact-*.tar")
	if err != nil {
		return 0, fmt.Errorf("create temp artifact archive: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	if err := writeDirTar(tmpFile, dirPath); err != nil {
		return 0, fmt.Errorf("archive artifact %q: %w", artName, err)
	}
	fi, err := tmpFile.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat artifact archive: %w", err)
	}
	size := fi.Size()

	endpoint := strings.TrimRight(baseURL, "/") + "/" + url.PathEscape(sanitizeKey(artName))
	client := &http.Client{Timeout: 15 * time.Minute}

	if size <= singlePutMax {
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, tmpFile)
		if err != nil {
			return 0, err
		}
		req.ContentLength = size
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/x-tar")
		resp, err := client.Do(req)
		if err != nil {
			return 0, fmt.Errorf("upload artifact %q: %w", artName, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return 0, fmt.Errorf("upload artifact %q: HTTP %d: %s", artName, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return size, nil
	}

	// Multipart upload for large artifacts (e.g. guest.tar > 100 MiB).
	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"?uploads", nil)
	if err != nil {
		return 0, err
	}
	startReq.Header.Set("Authorization", "Bearer "+token)
	startResp, err := client.Do(startReq)
	if err != nil {
		return 0, fmt.Errorf("start multipart upload for %q: %w", artName, err)
	}
	var started struct {
		UploadID string `json:"uploadId"`
	}
	startBody, _ := io.ReadAll(io.LimitReader(startResp.Body, 4096))
	_ = startResp.Body.Close()
	if startResp.StatusCode < 200 || startResp.StatusCode >= 300 {
		return 0, fmt.Errorf("start multipart upload for %q: HTTP %d: %s", artName, startResp.StatusCode, strings.TrimSpace(string(startBody)))
	}
	if err := json.Unmarshal(startBody, &started); err != nil || started.UploadID == "" {
		return 0, fmt.Errorf("start multipart upload for %q: missing uploadId", artName)
	}

	abortUpload := func() {
		abortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(abortCtx, http.MethodDelete, endpoint+"?uploadId="+url.QueryEscape(started.UploadID), nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+token)
			if r, derr := client.Do(req); derr == nil {
				_ = r.Body.Close()
			}
		}
	}

	type completedPart struct {
		PartNumber int    `json:"partNumber"`
		ETag       string `json:"etag"`
	}
	var parts []completedPart
	partNum := 1
	for offset := int64(0); offset < size; offset += partSize {
		chunkLen := partSize
		if offset+chunkLen > size {
			chunkLen = size - offset
		}
		partURL := fmt.Sprintf("%s?uploadId=%s&partNumber=%d", endpoint, url.QueryEscape(started.UploadID), partNum)
		sr := io.NewSectionReader(tmpFile, offset, chunkLen)
		partReq, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, sr)
		if err != nil {
			abortUpload()
			return 0, err
		}
		partReq.ContentLength = chunkLen
		partReq.Header.Set("Authorization", "Bearer "+token)
		partReq.Header.Set("Content-Type", "application/octet-stream")
		partResp, err := client.Do(partReq)
		if err != nil {
			abortUpload()
			return 0, fmt.Errorf("upload artifact %q part %d: %w", artName, partNum, err)
		}
		partBody, _ := io.ReadAll(io.LimitReader(partResp.Body, 4096))
		_ = partResp.Body.Close()
		if partResp.StatusCode < 200 || partResp.StatusCode >= 300 {
			abortUpload()
			return 0, fmt.Errorf("upload artifact %q part %d: HTTP %d: %s", artName, partNum, partResp.StatusCode, strings.TrimSpace(string(partBody)))
		}
		var uploaded completedPart
		if err := json.Unmarshal(partBody, &uploaded); err != nil || uploaded.ETag == "" {
			abortUpload()
			return 0, fmt.Errorf("upload artifact %q part %d: missing etag", artName, partNum)
		}
		parts = append(parts, completedPart{PartNumber: partNum, ETag: uploaded.ETag})
		partNum++
	}

	completePayload, err := json.Marshal(map[string]any{"parts": parts})
	if err != nil {
		abortUpload()
		return 0, err
	}
	compReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"?uploadId="+url.QueryEscape(started.UploadID), bytes.NewReader(completePayload))
	if err != nil {
		abortUpload()
		return 0, err
	}
	compReq.Header.Set("Authorization", "Bearer "+token)
	compReq.Header.Set("Content-Type", "application/json")
	compResp, err := client.Do(compReq)
	if err != nil {
		abortUpload()
		return 0, fmt.Errorf("complete multipart upload for %q: %w", artName, err)
	}
	compBody, _ := io.ReadAll(io.LimitReader(compResp.Body, 4096))
	_ = compResp.Body.Close()
	if compResp.StatusCode < 200 || compResp.StatusCode >= 300 {
		abortUpload()
		return 0, fmt.Errorf("complete multipart upload for %q: HTTP %d: %s", artName, compResp.StatusCode, strings.TrimSpace(string(compBody)))
	}
	return size, nil
}

// Retry the same immutable artifact only on transport or transient HTTP
// errors. Replaying the tar overwrites partial regular files. A bad archive
// or local write error cannot be fixed by another GET.
func downloadRemoteArtifact(ctx context.Context, baseURL, token, artName, destDir string) (err error) {
	endpoint := strings.TrimRight(baseURL, "/") + "/" + url.PathEscape(sanitizeKey(artName))
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// Retries replay into the same tree. Keep it writable until the final attempt.
	var dirs directoryModes
	defer func() { err = errors.Join(err, dirs.finish(destDir)) }()
	for attempt := 0; ; attempt++ {
		retry, err := downloadArtifactAttempt(req, artName, destDir, &dirs)
		if !retry || attempt == 2 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second << attempt):
		}
	}
}

func downloadArtifactAttempt(req *http.Request, artName, destDir string, dirs *directoryModes) (bool, error) {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return true, fmt.Errorf("download artifact %q: %w", artName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, fmt.Errorf("artifact %q not found on controller", artName)
	}
	if code := resp.StatusCode; code < 200 || code >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return code == 408 || code == 429 || code >= 500, fmt.Errorf("download artifact %q: HTTP %d: %s", artName, code, strings.TrimSpace(string(body)))
	}
	body := artifactReader{Reader: resp.Body}
	if err := extractTarSafe(&body, destDir, dirs); err != nil {
		return body.failed, fmt.Errorf("extract artifact %q: %w", artName, err)
	}
	return false, nil
}

// Distinguish a failed HTTP read from a tar decoder or disk error.
type artifactReader struct {
	io.Reader
	failed bool
}

func (r *artifactReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.failed = true
	}
	return n, err
}

var errCacheReadOnly = errors.New("CI cache scope is read-only")

// sanitizeCacheKey turns an arbitrary actions/cache key into a URL/R2-safe
// segment of at most 200 characters, preserving prefixes for restore-keys.
func sanitizeCacheKey(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), ".")
	if s == "" {
		return "cache"
	}
	if len(s) <= 200 {
		return s
	}
	sum := sha256.Sum256([]byte(raw))
	return s[:183] + "-" + hex.EncodeToString(sum[:8])
}

// uploadRemoteCache packages dirPath into a temporary tar archive and uploads
// it to the controller's project/trust-scoped R2 cache route (using multipart
// upload when the archive exceeds ciArtifactSinglePutMax).
func uploadRemoteCache(ctx context.Context, baseURL, token, rawKey, dirPath string) (int64, bool, error) {
	return uploadRemoteCacheWithLimit(ctx, baseURL, token, rawKey, dirPath, ciArtifactSinglePutMax, ciArtifactMultipartPart)
}

func uploadRemoteCacheWithLimit(ctx context.Context, baseURL, token, rawKey, dirPath string, singlePutMax, partSize int64) (int64, bool, error) {
	tmpFile, err := os.CreateTemp("", "hotbed-ci-cache-*.tar")
	if err != nil {
		return 0, false, fmt.Errorf("create temp cache archive: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	if err := writeDirTar(tmpFile, dirPath); err != nil {
		return 0, false, fmt.Errorf("archive cache %q: %w", rawKey, err)
	}
	fi, err := tmpFile.Stat()
	if err != nil {
		return 0, false, fmt.Errorf("stat cache archive: %w", err)
	}
	return uploadRemoteCacheFile(ctx, baseURL, token, rawKey, sanitizeCacheKey(rawKey), tmpFile, fi.Size(), singlePutMax, partSize)
}

func uploadRemoteCacheFile(ctx context.Context, baseURL, token, rawKey, safeKey string, tmpFile *os.File, size, singlePutMax, partSize int64) (int64, bool, error) {
	endpoint := strings.TrimRight(baseURL, "/") + "/" + url.PathEscape(safeKey)
	client := &http.Client{Timeout: 15 * time.Minute}

	if size <= singlePutMax {
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			return 0, false, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, tmpFile)
		if err != nil {
			return 0, false, err
		}
		req.ContentLength = size
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/x-tar")
		req.Header.Set("X-Hotbed-Cache-Key", rawKey)
		resp, err := client.Do(req)
		if err != nil {
			return 0, false, fmt.Errorf("upload cache %q: %w", rawKey, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusForbidden {
			return 0, false, errCacheReadOnly
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return 0, false, fmt.Errorf("upload cache %q: HTTP %d: %s", rawKey, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var meta struct {
			AlreadyExists bool `json:"alreadyExists"`
		}
		_ = json.Unmarshal(body, &meta)
		return size, meta.AlreadyExists, nil
	}

	// Multipart upload for large caches (e.g. Bazel disk caches > 50 MiB).
	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"?uploads", nil)
	if err != nil {
		return 0, false, err
	}
	startReq.Header.Set("Authorization", "Bearer "+token)
	startReq.Header.Set("X-Hotbed-Cache-Key", rawKey)
	startResp, err := client.Do(startReq)
	if err != nil {
		return 0, false, fmt.Errorf("start multipart cache %q: %w", rawKey, err)
	}
	startBody, _ := io.ReadAll(io.LimitReader(startResp.Body, 4096))
	startResp.Body.Close()
	if startResp.StatusCode == http.StatusForbidden {
		return 0, false, errCacheReadOnly
	}
	if startResp.StatusCode < 200 || startResp.StatusCode >= 300 {
		return 0, false, fmt.Errorf("start multipart cache %q: HTTP %d: %s", rawKey, startResp.StatusCode, strings.TrimSpace(string(startBody)))
	}
	var started struct {
		UploadID      string `json:"uploadId"`
		AlreadyExists bool   `json:"alreadyExists"`
	}
	if err := json.Unmarshal(startBody, &started); err != nil {
		return 0, false, fmt.Errorf("start multipart cache %q: invalid response %q", rawKey, string(startBody))
	}
	if started.AlreadyExists {
		return size, true, nil
	}
	if started.UploadID == "" {
		return 0, false, fmt.Errorf("start multipart cache %q: missing uploadId in %q", rawKey, string(startBody))
	}

	abort := func() {
		abortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		abortReq, rerr := http.NewRequestWithContext(abortCtx, http.MethodDelete, endpoint+"?uploadId="+url.QueryEscape(started.UploadID), nil)
		if rerr == nil {
			abortReq.Header.Set("Authorization", "Bearer "+token)
			if resp, derr := client.Do(abortReq); derr == nil {
				resp.Body.Close()
			}
		}
	}

	type completedPart struct {
		PartNumber int    `json:"partNumber"`
		ETag       string `json:"etag"`
	}
	var parts []completedPart
	partNum := 1
	for offset := int64(0); offset < size; offset += partSize {
		chunkLen := min(partSize, size-offset)
		partURL := fmt.Sprintf("%s?uploadId=%s&partNumber=%d", endpoint, url.QueryEscape(started.UploadID), partNum)
		sr := io.NewSectionReader(tmpFile, offset, chunkLen)
		partReq, err := http.NewRequestWithContext(ctx, http.MethodPut, partURL, sr)
		if err != nil {
			abort()
			return 0, false, err
		}
		partReq.ContentLength = chunkLen
		partReq.Header.Set("Authorization", "Bearer "+token)
		partReq.Header.Set("Content-Type", "application/octet-stream")
		partResp, err := client.Do(partReq)
		if err != nil {
			abort()
			return 0, false, fmt.Errorf("upload cache %q part %d: %w", rawKey, partNum, err)
		}
		partBody, _ := io.ReadAll(io.LimitReader(partResp.Body, 4096))
		partResp.Body.Close()
		if partResp.StatusCode < 200 || partResp.StatusCode >= 300 {
			abort()
			return 0, false, fmt.Errorf("upload cache %q part %d: HTTP %d: %s", rawKey, partNum, partResp.StatusCode, strings.TrimSpace(string(partBody)))
		}
		var up struct {
			ETag string `json:"etag"`
		}
		if err := json.Unmarshal(partBody, &up); err != nil || up.ETag == "" {
			abort()
			return 0, false, fmt.Errorf("upload cache %q part %d: missing etag in %q", rawKey, partNum, string(partBody))
		}
		parts = append(parts, completedPart{PartNumber: partNum, ETag: up.ETag})
		partNum++
	}

	compPayload, err := json.Marshal(map[string]any{"parts": parts})
	if err != nil {
		abort()
		return 0, false, err
	}
	compReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"?uploadId="+url.QueryEscape(started.UploadID), bytes.NewReader(compPayload))
	if err != nil {
		abort()
		return 0, false, err
	}
	compReq.Header.Set("Authorization", "Bearer "+token)
	compReq.Header.Set("Content-Type", "application/json")
	compResp, err := client.Do(compReq)
	if err != nil {
		abort()
		return 0, false, fmt.Errorf("complete multipart cache %q: %w", rawKey, err)
	}
	compBody, _ := io.ReadAll(io.LimitReader(compResp.Body, 4096))
	compResp.Body.Close()
	if compResp.StatusCode < 200 || compResp.StatusCode >= 300 {
		abort()
		return 0, false, fmt.Errorf("complete multipart cache %q: HTTP %d: %s", rawKey, compResp.StatusCode, strings.TrimSpace(string(compBody)))
	}
	return size, false, nil
}

// downloadRemoteCache tries an exact key lookup on the controller's R2 cache
// route, then each restore-keys prefix in order, extracting the matched tar
// archive safely into destDir. Returns ("", false, nil) on clean cache miss.
func downloadRemoteCache(ctx context.Context, baseURL, token, rawKey string, restoreKeys []string, destDir string) (string, bool, error) {
	client := &http.Client{Timeout: 15 * time.Minute}
	tryFetch := func(endpoint, fallbackKey string) (string, bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return "", false, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return "", false, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return "", false, nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return "", false, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var dirs directoryModes
		err = extractTarSafe(resp.Body, destDir, &dirs)
		if err := errors.Join(err, dirs.finish(destDir)); err != nil {
			return "", false, fmt.Errorf("extract cache archive: %w", err)
		}
		matched := strings.TrimSpace(resp.Header.Get("X-Hotbed-Cache-Key"))
		if matched == "" {
			matched = fallbackKey
		}
		return matched, true, nil
	}

	base := strings.TrimRight(baseURL, "/")
	exactURL := base + "/" + url.PathEscape(sanitizeCacheKey(rawKey))
	matched, found, err := tryFetch(exactURL, rawKey)
	if err != nil {
		return "", false, err
	}
	if found {
		return matched, true, nil
	}
	for _, rk := range restoreKeys {
		rk = strings.TrimSpace(rk)
		if rk == "" {
			continue
		}
		prefixURL := base + "?prefix=" + url.QueryEscape(sanitizeCacheKey(rk))
		matched, found, err := tryFetch(prefixURL, rk)
		if err != nil {
			return "", false, err
		}
		if found {
			return matched, false, nil
		}
	}
	return "", false, nil
}

func writeDirTar(w io.Writer, rootDir string) error {
	tw := tar.NewWriter(w)
	err := filepath.Walk(rootDir, func(path string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == rootDir {
			return nil
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil {
			return err
		}
		var linkTarget string
		if fi.Mode()&os.ModeSymlink != 0 {
			linkTarget, err = os.Readlink(path)
			if err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(fi, linkTarget)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
		return nil
	})
	if err != nil {
		_ = tw.Close()
		return err
	}
	return tw.Close()
}

// Go modules contain 0555 directories. Temporarily add owner access to
// newly created directories, then restore their modes children first (#17909).
type directoryModes []directoryMode
type directoryMode struct {
	name string
	mode os.FileMode
}

func (dirs *directoryModes) mkdir(root *os.Root, name string, mode os.FileMode) error {
	if mode&0o700 == 0o700 {
		return root.MkdirAll(name, mode)
	}
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	if err := root.Mkdir(name, mode|0o700); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		// Leave an existing destination's permissions alone.
		return root.MkdirAll(name, mode)
	}
	*dirs = append(*dirs, directoryMode{name, mode})
	return nil
}

func (dirs directoryModes) finish(dest string) error {
	if len(dirs) == 0 {
		return nil
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	var result error
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := root.Chmod(dirs[i].name, dirs[i].mode); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func extractTarSafe(r io.Reader, destDir string, dirs *directoryModes) error {
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDest, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(absDest)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		clean := filepath.Clean(filepath.FromSlash(hdr.Name))
		if clean == "." || clean == "" {
			continue
		}
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("archive entry %q escapes destination", hdr.Name)
		}
		target := filepath.Join(absDest, clean)
		if !strings.HasPrefix(target, absDest+string(filepath.Separator)) {
			return fmt.Errorf("archive entry %q escapes destination", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := dirs.mkdir(root, clean, os.FileMode(hdr.Mode).Perm()); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode).Perm()
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		}
	}
}
