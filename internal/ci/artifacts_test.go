package ci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExpandAndResolveActionPaths(t *testing.T) {
	work := "/work/cladefs"
	home := "/work/.hotbed/home"

	cases := []struct {
		in   string
		want string
	}{
		{"~", "/work/.hotbed/home"},
		{"~/", "/work/.hotbed/home"},
		{"~/guest.tar", "/work/.hotbed/home/guest.tar"},
		{"~/nested/dir/file.bin", "/work/.hotbed/home/nested/dir/file.bin"},
		{"~otheruser/foo", "/work/cladefs/~otheruser/foo"},
		{"/abs/path/file", "/abs/path/file"},
		{"rel/path", "/work/cladefs/rel/path"},
		{".", "/work/cladefs"},
	}
	for _, tc := range cases {
		if got := resolveActionPath(work, home, tc.in); got != tc.want {
			t.Errorf("resolveActionPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	inc, exc := splitActionPaths("  ~/guest.tar \n\n  ~/.cargo/bin\n  target/out\n  !~/skip.tmp\n  !target/debug\n", work, home)
	wantInc := []string{"/work/.hotbed/home/guest.tar", "/work/.hotbed/home/.cargo/bin", "/work/cladefs/target/out"}
	wantExc := []string{"/work/.hotbed/home/skip.tmp", "/work/cladefs/target/debug"}
	if strings.Join(inc, "|") != strings.Join(wantInc, "|") {
		t.Fatalf("includes = %v, want %v", inc, wantInc)
	}
	if strings.Join(exc, "|") != strings.Join(wantExc, "|") {
		t.Fatalf("excludes = %v, want %v", exc, wantExc)
	}
}

// Regression test for board #16135: actions/upload-artifact, actions/download-artifact,
// and actions/cache must expand leading ~ and ~/... (including multi-line path: inputs)
// against HOME while keeping relative paths anchored to GITHUB_WORKSPACE.
func TestBuiltinArtifactsAndCacheExpandTilde(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	work := filepath.Join(root, "work")
	cacheDir := filepath.Join(root, "cache")
	artDir := filepath.Join(root, "artifacts")
	if err := os.MkdirAll(filepath.Join(home, "multi"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "guest.tar"), []byte("guest-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "multi", "keep.txt"), []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "multi", "skip.txt"), []byte("skip-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "rel.txt"), []byte("rel-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	wfYAML := `
name: TildePaths
on: workflow_dispatch
jobs:
  verify:
    runs-on: ubuntu-24.04
    steps:
      - name: Upload home and relative paths
        uses: actions/upload-artifact@v4
        with:
          name: guest-artifacts
          path: |
            ~/guest.tar
            ~/multi/*.txt
            !~/multi/skip.txt
            rel.txt
      - name: Download into home subdir
        uses: actions/download-artifact@v4
        with:
          name: guest-artifacts
          path: ~/restored
      - name: Populate cache sources
        run: |
          mkdir -p ~/.mycache local-cache
          echo "home-cached" > ~/.mycache/val.txt
          echo "ws-cached" > local-cache/val.txt
      - name: Save cache with tilde and relative paths
        uses: actions/cache/save@v4
        with:
          key: tilde-cache-v1
          path: |
            ~/.mycache
            local-cache
      - name: Wipe cache targets
        run: rm -rf ~/.mycache local-cache
      - id: restore
        name: Restore cache with tilde and relative paths
        uses: actions/cache/restore@v4
        with:
          key: tilde-cache-v1
          path: |
            ~/.mycache
            local-cache
      - name: Verify restored files
        run: |
          test "$(cat ~/restored/guest.tar)" = "guest-payload"
          test "$(cat ~/restored/keep.txt)" = "keep-me"
          test ! -e ~/restored/skip.txt
          test "$(cat ~/restored/rel.txt)" = "rel-payload"
          test "$(cat ~/.mycache/val.txt)" = "home-cached"
          test "$(cat local-cache/val.txt)" = "ws-cached"
          test "${{ steps.restore.outputs.cache-hit }}" = "true"
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-tilde-1",
		JobID:        "ci-tilde-1/verify",
		JobKey:       "verify",
		Attempt:      1,
		Repo:         "cladefs",
		Ref:          "refs/heads/main",
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      work,
		CacheDir:     cacheDir,
		ArtifactsDir: artDir,
		ExtraEnv:     map[string]string{"HOME": home},
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("conclusion = %q (err=%q)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
}

func newFakeCIArtifactServer(t *testing.T, wantToken string) (*httptest.Server, *int) {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	uploads := map[string]map[int][]byte{}
	nextUpload := 1
	multipartStarts := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		key := r.URL.Path
		uploadID := r.URL.Query().Get("uploadId")

		switch {
		case r.Method == http.MethodGet:
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/x-tar")
			_, _ = w.Write(data)

		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			mu.Lock()
			id := "mp-" + strconv.Itoa(nextUpload)
			nextUpload++
			multipartStarts++
			uploads[id] = map[int][]byte{}
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "uploadId": id})

		case r.Method == http.MethodPut && uploadID != "":
			pn, _ := strconv.Atoi(r.URL.Query().Get("partNumber"))
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploads[uploadID][pn] = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "partNumber": pn, "etag": "e-" + strconv.Itoa(pn)})

		case r.Method == http.MethodPost && uploadID != "":
			var req struct {
				Parts []struct {
					PartNumber int    `json:"partNumber"`
					ETag       string `json:"etag"`
				} `json:"parts"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			var combined bytes.Buffer
			for _, p := range req.Parts {
				combined.Write(uploads[uploadID][p.PartNumber])
			}
			objects[key] = combined.Bytes()
			delete(uploads, uploadID)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "size": combined.Len()})

		case r.Method == http.MethodDelete && uploadID != "":
			mu.Lock()
			delete(uploads, uploadID)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			objects[key] = body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "size": len(body)})

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &multipartStarts
}

// Regression test for board #16136: upstream job uploading ~/guest.tar transfers
// the artifact via the controller's R2 artifact route so a downstream job in a
// completely separate fresh workspace downloads it into ~ cleanly.
func TestCrossJobRemoteArtifactTransferAndMultipart(t *testing.T) {
	const token = "secret-ci-art-token-xyz"
	srv, mpStarts := newFakeCIArtifactServer(t, token)
	baseURL := srv.URL + "/ci-artifacts/cluster1/ci-nightly"

	wfYAML := `
name: Nightly
on: workflow_dispatch
jobs:
  guest-build:
    runs-on: ubuntu-24.04
    steps:
      - name: Build guest tarball
        run: echo "compiled-guest-image" > ~/guest.tar
      - uses: actions/upload-artifact@v4
        with:
          name: guest-artifacts
          path: ~/guest.tar
  guest-suites:
    runs-on: ubuntu-24.04
    needs: guest-build
    steps:
      - uses: actions/download-artifact@v4
        with:
          name: guest-artifacts
          path: "~"
      - name: Verify guest tarball arrived in fresh VM
        run: test "$(cat ~/guest.tar)" = "compiled-guest-image"
`
	// Job 1: upstream workspace
	upRoot := t.TempDir()
	upHome := filepath.Join(upRoot, "home")
	upWork := filepath.Join(upRoot, "work")
	_ = os.MkdirAll(upHome, 0o755)
	_ = os.MkdirAll(upWork, 0o755)
	var upOut, upErr bytes.Buffer
	upRes := ExecuteJob(context.Background(), JobSpec{
		RunID:           "ci-nightly",
		JobID:           "ci-nightly/guest-build",
		JobKey:          "guest-build",
		Attempt:         1,
		Repo:            "cladefs",
		Ref:             "refs/heads/main",
		Event:           "workflow_dispatch",
		WorkflowYAML:    wfYAML,
		WorkDir:         upWork,
		ArtifactsDir:    filepath.Join(upRoot, "local-art"),
		ArtifactBaseURL: baseURL,
		ArtifactToken:   token,
		ExtraEnv:        map[string]string{"HOME": upHome},
	}, &upOut, &upErr)
	if upRes.Conclusion != "success" {
		t.Fatalf("guest-build failed: %q (%s)\nstdout:\n%s\nstderr:\n%s", upRes.Conclusion, upRes.ErrorMsg, upOut.String(), upErr.String())
	}
	if strings.Contains(upOut.String(), token) || strings.Contains(upErr.String(), token) {
		t.Fatalf("artifact token leaked into logs")
	}

	// Job 2: completely separate fresh workspace (no shared local ArtifactsDir!)
	dnRoot := t.TempDir()
	dnHome := filepath.Join(dnRoot, "home")
	dnWork := filepath.Join(dnRoot, "work")
	_ = os.MkdirAll(dnHome, 0o755)
	_ = os.MkdirAll(dnWork, 0o755)
	var dnOut, dnErr bytes.Buffer
	dnRes := ExecuteJob(context.Background(), JobSpec{
		RunID:           "ci-nightly",
		JobID:           "ci-nightly/guest-suites",
		JobKey:          "guest-suites",
		Attempt:         1,
		Repo:            "cladefs",
		Ref:             "refs/heads/main",
		Event:           "workflow_dispatch",
		WorkflowYAML:    wfYAML,
		WorkDir:         dnWork,
		ArtifactsDir:    filepath.Join(dnRoot, "empty-local-art"),
		ArtifactBaseURL: baseURL,
		ArtifactToken:   token,
		ExtraEnv:        map[string]string{"HOME": dnHome},
	}, &dnOut, &dnErr)
	if dnRes.Conclusion != "success" {
		t.Fatalf("guest-suites failed: %q (%s)\nstdout:\n%s\nstderr:\n%s", dnRes.Conclusion, dnRes.ErrorMsg, dnOut.String(), dnErr.String())
	}

	// Exercise multipart upload path directly with a small threshold.
	srcDir := t.TempDir()
	bigBytes := bytes.Repeat([]byte("cladefs-guest-binary-"), 200) // ~4.2 KiB
	if err := os.WriteFile(filepath.Join(srcDir, "guest.tar"), bigBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := uploadRemoteArtifactWithLimit(context.Background(), baseURL, token, "big-guest", srcDir, 1024, 512); err != nil {
		t.Fatalf("multipart upload failed: %v", err)
	}
	if *mpStarts != 1 {
		t.Fatalf("multipartStarts = %d, want 1", *mpStarts)
	}
	dstDir := t.TempDir()
	if err := downloadRemoteArtifact(context.Background(), baseURL, token, "big-guest", dstDir); err != nil {
		t.Fatalf("multipart download failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "guest.tar"))
	if err != nil || !bytes.Equal(got, bigBytes) {
		t.Fatalf("downloaded multipart bytes mismatch: err=%v len=%d want=%d", err, len(got), len(bigBytes))
	}
}

func TestUploadArtifactGlobstarAndIfNoFilesFound(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	results := filepath.Join(root, "mnt", "nightly", "results")
	for _, d := range []string{
		work,
		results,
		filepath.Join(results, "case-a"),
		filepath.Join(results, "case-b", "nested"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, body string) {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(results, "summary.txt"), "top-summary")
	write(filepath.Join(results, "case-a", "output.log"), "case-a-log")
	write(filepath.Join(results, "case-b", "nested", "output.log"), "case-b-log")
	write(filepath.Join(results, "case-b", "nested", "report.txt"), "case-b-report")
	write(filepath.Join(results, "case-b", "nested", "debug.skip.log"), "skip-me")

	// 1. Multi-line ** globs outside workDir (including a pattern with 0 matches
	// and a ** exclude) must expand recursively, preserve relative subdirs without
	// filename collisions, and succeed.
	wfYAML := `
name: NightlyGlobs
on: workflow_dispatch
jobs:
  guest-suites:
    runs-on: ubuntu-24.04
    steps:
      - name: Upload results with globstars
        uses: actions/upload-artifact@cf430e03
        with:
          name: nightly-logs
          path: |
            ` + results + `/**/*.txt
            ` + results + `/**/*.log
            ` + results + `/**/*.json
            !` + results + `/**/*.skip.log
      - name: Download results
        uses: actions/download-artifact@v4
        with:
          name: nightly-logs
          path: restored
      - name: Verify nested paths preserved without collision
        run: |
          test "$(cat restored/summary.txt)" = "top-summary"
          test "$(cat restored/case-a/output.log)" = "case-a-log"
          test "$(cat restored/case-b/nested/output.log)" = "case-b-log"
          test "$(cat restored/case-b/nested/report.txt)" = "case-b-report"
          test ! -e restored/case-b/nested/debug.skip.log
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-glob-1",
		JobID:        "ci-glob-1/guest-suites",
		JobKey:       "guest-suites",
		Attempt:      1,
		Repo:         "cladefs",
		Ref:          "refs/heads/main",
		Event:        "workflow_dispatch",
		WorkflowYAML: wfYAML,
		WorkDir:      work,
		ArtifactsDir: filepath.Join(root, "artifacts"),
	}, &stdout, &stderr)
	if res.Conclusion != "success" {
		t.Fatalf("globstar upload conclusion = %q (err=%q)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}

	// 2. Empty glob match defaults to if-no-files-found: warn (succeeds with warning).
	missingBase := filepath.Join(root, "nonexistent", "results")
	runNoMatch := func(modeLine string) JobResult {
		wf := `
name: NoMatch
on: workflow_dispatch
jobs:
  check:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/upload-artifact@v7
        with:
          name: empty-art
          path: |
            ` + missingBase + `/**/*.txt
            ` + results + `/**/*.missing
` + modeLine
		var out, errBuf bytes.Buffer
		return ExecuteJob(context.Background(), JobSpec{
			RunID:        "ci-nomatch",
			JobID:        "ci-nomatch/check",
			JobKey:       "check",
			Attempt:      1,
			Repo:         "cladefs",
			Ref:          "refs/heads/main",
			Event:        "workflow_dispatch",
			WorkflowYAML: wf,
			WorkDir:      work,
			ArtifactsDir: filepath.Join(root, "artifacts-nomatch"),
		}, &out, &errBuf)
	}

	warnRes := runNoMatch("")
	if warnRes.Conclusion != "success" {
		t.Fatalf("default if-no-files-found conclusion = %q (err=%q), want success", warnRes.Conclusion, warnRes.ErrorMsg)
	}
	if len(warnRes.Annotations) != 1 || warnRes.Annotations[0].Level != "warning" {
		t.Fatalf("default if-no-files-found annotations = %+v, want 1 warning", warnRes.Annotations)
	}

	ignoreRes := runNoMatch("          if-no-files-found: ignore\n")
	if ignoreRes.Conclusion != "success" {
		t.Fatalf("if-no-files-found=ignore conclusion = %q (err=%q), want success", ignoreRes.Conclusion, ignoreRes.ErrorMsg)
	}
	if len(ignoreRes.Annotations) != 0 {
		t.Fatalf("if-no-files-found=ignore annotations = %+v, want 0", ignoreRes.Annotations)
	}

	errRes := runNoMatch("          if-no-files-found: error\n")
	if errRes.Conclusion != "failure" {
		t.Fatalf("if-no-files-found=error conclusion = %q, want failure", errRes.Conclusion)
	}
}

// Board #17261: actions/cache must hit across completely separate fresh
// workspaces via the controller's remote R2 cache route (both exact key and
// restore-keys prefix), and surface save/restore failures as observable
// warnings instead of silently discarding them.
func TestRemoteCacheAcrossFreshWorkspacesAndObservableErrors(t *testing.T) {
	type entry struct {
		rawKey string
		body   []byte
	}
	var mu sync.Mutex
	store := map[string]entry{}
	order := []string{}
	failMode := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-rw" && r.Header.Get("Authorization") != "Bearer tok-ro" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		mode := failMode
		mu.Unlock()
		if mode == "restore-500" && r.Method == http.MethodGet {
			http.Error(w, "r2 boom", http.StatusInternalServerError)
			return
		}
		if mode == "save-500" && r.Method == http.MethodPut {
			http.Error(w, "r2 write boom", http.StatusInternalServerError)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/ci-cache/c1/cladefs-trusted/")
		if r.Method == http.MethodGet && key == "/ci-cache/c1/cladefs-trusted" || r.URL.Path == "/ci-cache/c1/cladefs-trusted" {
			prefix := r.URL.Query().Get("prefix")
			mu.Lock()
			defer mu.Unlock()
			for i := len(order) - 1; i >= 0; i-- {
				k := order[i]
				if strings.HasPrefix(k, prefix) {
					e := store[k]
					w.Header().Set("X-Hotbed-Cache-Key", e.rawKey)
					_, _ = w.Write(e.body)
					return
				}
			}
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			mu.Lock()
			e, ok := store[key]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("X-Hotbed-Cache-Key", e.rawKey)
			_, _ = w.Write(e.body)
			return
		}
		if r.Method == http.MethodPut {
			if r.Header.Get("Authorization") == "Bearer tok-ro" {
				http.Error(w, "read-only", http.StatusForbidden)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			rawKey := r.Header.Get("X-Hotbed-Cache-Key")
			if rawKey == "" {
				rawKey = key
			}
			mu.Lock()
			store[key] = entry{rawKey: rawKey, body: body}
			order = append(order, key)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}))
	defer srv.Close()

	baseURL := srv.URL + "/ci-cache/c1/cladefs-trusted"
	const bazelKey = "bazel-disk-v2-Linux-X64-unit-core-7cd4d7cb956ce821fa3f3b106f6184efa6d60475729a5c102a450615f0f5720e"
	wfTemplate := func(key string) string {
		return fmt.Sprintf(`name: CI
jobs:
  test:
    runs-on: ubuntu-24.04
    outputs:
      hit: ${{ steps.cache.outputs.cache-hit }}
      matched: ${{ steps.cache.outputs.cache-matched-key }}
    steps:
      - id: cache
        uses: actions/cache@v4
        with:
          path: ~/.cache/bazel-disk
          key: %s
          restore-keys: |
            bazel-disk-v2-Linux-X64-unit-core-
      - name: Build or verify
        run: |
          mkdir -p "$HOME/.cache/bazel-disk"
          if [ "${{ steps.cache.outputs.cache-hit }}" = "true" ] || [ -n "${{ steps.cache.outputs.cache-matched-key }}" ]; then
            test "$(cat "$HOME/.cache/bazel-disk/cas.bin")" = "bazel-output-v1"
          else
            printf 'bazel-output-v1' > "$HOME/.cache/bazel-disk/cas.bin"
          fi
`, key)
	}

	runFresh := func(jobID, key, token string) (JobResult, string) {
		t.Helper()
		root := t.TempDir()
		work := filepath.Join(root, "work")
		home := filepath.Join(root, "home")
		_ = os.MkdirAll(work, 0o755)
		_ = os.MkdirAll(home, 0o755)
		var out, errBuf bytes.Buffer
		res := ExecuteJob(t.Context(), JobSpec{
			RunID:        "ci-cache-test",
			JobID:        jobID,
			JobKey:       "test",
			Attempt:      1,
			Repo:         "cladefs",
			Ref:          "refs/heads/main",
			Event:        "push",
			WorkflowYAML: wfTemplate(key),
			WorkDir:      work,
			CacheBaseURL: baseURL,
			CacheToken:   token,
			ExtraEnv:     map[string]string{"HOME": home},
		}, &out, &errBuf)
		return res, out.String() + errBuf.String()
	}

	// 1. Fresh workspace 1: MISS then saves to remote R2 cache in post-hook.
	res1, log1 := runFresh("ci-1/test", bazelKey, "tok-rw")
	if res1.Conclusion != "success" || res1.Outputs["hit"] != "false" {
		t.Fatalf("job1 = %+v (outputs=%v)\n%s", res1.Conclusion, res1.Outputs, log1)
	}
	if !strings.Contains(log1, "saved \""+bazelKey+"\"") {
		t.Fatalf("expected save log in job1:\n%s", log1)
	}

	// 2. Fresh workspace 2 (completely separate TempDir): EXACT HIT!
	res2, log2 := runFresh("ci-2/test", bazelKey, "tok-rw")
	if res2.Conclusion != "success" || res2.Outputs["hit"] != "true" || res2.Outputs["matched"] != bazelKey {
		t.Fatalf("job2 = %+v (outputs=%v)\n%s", res2.Conclusion, res2.Outputs, log2)
	}

	// 3. Fresh workspace 3 with a new key sharing restore-keys prefix + read-only fork token:
	// RESTORE HIT, and read-only save skips cleanly without failing or warning.
	res3, log3 := runFresh("ci-3/test", "bazel-disk-v2-Linux-X64-unit-core-newsha", "tok-ro")
	if res3.Conclusion != "success" || res3.Outputs["hit"] != "false" || res3.Outputs["matched"] != bazelKey {
		t.Fatalf("job3 = %+v (outputs=%v)\n%s", res3.Conclusion, res3.Outputs, log3)
	}
	if !strings.Contains(log3, "read-only cache scope") {
		t.Fatalf("expected read-only skip log in job3:\n%s", log3)
	}

	// 4. Observable save failure: HTTP 500 on save emits a warning annotation instead of silent discard.
	mu.Lock()
	failMode = "save-500"
	mu.Unlock()
	res4, log4 := runFresh("ci-4/test", "bazel-disk-v2-brand-new", "tok-rw")
	if res4.Conclusion != "success" {
		t.Fatalf("job4 conclusion = %q, want success\n%s", res4.Conclusion, log4)
	}
	if len(res4.Annotations) == 0 || !strings.Contains(res4.Annotations[0].Message, "cache save failed") {
		t.Fatalf("expected observable save failure warning annotation, got %+v\n%s", res4.Annotations, log4)
	}

	// 5. Observable restore failure: HTTP 500 on restore emits a warning annotation and cache-hit=false.
	mu.Lock()
	failMode = "restore-500"
	mu.Unlock()
	res5, log5 := runFresh("ci-5/test", bazelKey, "tok-rw")
	if res5.Outputs["hit"] != "false" {
		t.Fatalf("job5 hit = %q, want false on restore failure\n%s", res5.Outputs["hit"], log5)
	}
	if len(res5.Annotations) == 0 || !strings.Contains(res5.Annotations[0].Message, "cache restore failed") {
		t.Fatalf("expected observable restore failure warning annotation, got %+v\n%s", res5.Annotations, log5)
	}
}

func TestDownloadRemoteArtifactRetry(t *testing.T) {
	tree := t.TempDir()
	src := filepath.Join(tree, "module")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(src, 0755) })
	if err := os.WriteFile(filepath.Join(src, "result"), []byte("complete"), 0644); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := os.Chmod(src, 0555); err != nil {
		t.Fatal(err)
	}
	if err := writeDirTar(&archive, tree); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		status int
		want   int
	}{{"reset", 0, 2}, {"truncated", 200, 2}, {"busy", 503, 2}, {"missing", 404, 1}, {"forbidden", 403, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					switch tc.status {
					case 0:
						panic(http.ErrAbortHandler)
					case 200:
						w.Header().Set("Content-Length", strconv.Itoa(archive.Len()))
						w.Write(archive.Bytes()[:1026])
					default:
						w.WriteHeader(tc.status)
					}
					return
				}
				w.Write(archive.Bytes())
			}))
			defer srv.Close()
			dst := t.TempDir()
			err := downloadRemoteArtifact(context.Background(), srv.URL, "token", "job", dst)
			if int(calls.Load()) != tc.want || (err == nil) != (tc.want == 2) {
				t.Fatalf("calls=%d err=%v", calls.Load(), err)
			}
			if err == nil {
				module := filepath.Join(dst, "module")
				t.Cleanup(func() { _ = os.Chmod(module, 0755) })
				if fi, err := os.Stat(module); err != nil || fi.Mode().Perm() != 0555 {
					t.Fatalf("module mode: %v %v", fi, err)
				}
				if b, err := os.ReadFile(filepath.Join(module, "result")); err != nil || string(b) != "complete" {
					t.Fatalf("result=%q err=%v", b, err)
				}
			}
		})
	}
}

// Go module caches contain read-only directories as well as read-only files.
// Exercise both a fresh restore and replacing an already populated cache.
func TestRemoteCacheReadOnlyTree(t *testing.T) {
	srv := newFakeRemoteCacheServer(t, "token")
	jr := &jobRunner{
		spec:    JobSpec{CacheBaseURL: srv.URL, CacheToken: "token"},
		workDir: t.TempDir(), tempDir: t.TempDir(),
		stdout: io.Discard, masker: NewSecretMasker(nil),
	}
	module := filepath.Join(jr.workDir, "mod", "example.com", "lib@v1")
	file := filepath.Join(module, "LICENSE")
	if err := os.MkdirAll(module, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("license"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(module, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, root := range []string{jr.workDir, jr.tempDir} {
			_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
				if err == nil && d.IsDir() {
					return os.Chmod(p, 0700)
				}
				return err
			})
		}
	})
	// Force the portable copy path for one round as well.
	paths := []string{"mod"}
	if err := jr.saveCache(t.Context(), "modules", paths); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(jr.workDir, "mod"), filepath.Join(jr.workDir, "original")); err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		if round == 1 {
			t.Setenv("PATH", t.TempDir())
		}
		if key, exact, err := jr.restoreCache(t.Context(), "modules", nil, paths); err != nil || !exact || key != "modules" {
			t.Fatalf("restore %q exact=%t: %v", key, exact, err)
		}
		if b, err := os.ReadFile(file); err != nil || string(b) != "license" {
			t.Fatalf("license %q: %v", b, err)
		}
		for p, want := range map[string]os.FileMode{module: 0555, file: 0444} {
			if st, err := os.Stat(p); err != nil || st.Mode().Perm() != want {
				t.Fatalf("%s want %o, got %v (%v)", p, want, st, err)
			}
		}
		if files, err := os.ReadDir(jr.tempDir); err != nil || len(files) != 0 {
			t.Fatalf("staging leftovers %v: %v", files, err)
		}
	}
}

func withFastTransferRetry(t *testing.T) {
	t.Helper()
	prev := ciTransferRetryBaseDelayNs.Swap(int64(time.Millisecond))
	t.Cleanup(func() { ciTransferRetryBaseDelayNs.Store(prev) })
}

func TestUploadRemoteCacheMultipartPartRetry(t *testing.T) {
	withFastTransferRetry(t)

	src := t.TempDir()
	payload := bytes.Repeat([]byte("bazel-action-cache-payload-"), 120) // ~3.2 KiB tar > 1 KiB threshold
	if err := os.WriteFile(filepath.Join(src, "blob.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu          sync.Mutex
		partCalls   = map[int]int{}
		storedParts = map[int][]byte{}
		completed   []byte
		aborted     bool
		startCalls  int
		compCalls   int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			startCalls++
			if startCalls == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("transient start error"))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "uploadId": "up-1"})
		case r.Method == http.MethodPut && q.Get("uploadId") == "up-1":
			partNum, _ := strconv.Atoi(q.Get("partNumber"))
			partCalls[partNum]++
			body, _ := io.ReadAll(r.Body)
			// Simulate Worker error 1101 on part 2 attempt 1 and 502 on attempt 2.
			if partNum == 2 && partCalls[partNum] == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("error code: 1101"))
				return
			}
			if partNum == 2 && partCalls[partNum] == 2 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"message":"R2 storage error: transient"}`))
				return
			}
			storedParts[partNum] = body
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "partNumber": partNum, "etag": fmt.Sprintf("e-%d", partNum)})
		case r.Method == http.MethodPost && q.Get("uploadId") == "up-1":
			compCalls++
			if compCalls == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			var req struct {
				Parts []struct {
					PartNumber int    `json:"partNumber"`
					ETag       string `json:"etag"`
				} `json:"parts"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			var combined bytes.Buffer
			for _, p := range req.Parts {
				combined.Write(storedParts[p.PartNumber])
			}
			completed = combined.Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "size": len(completed)})
		case r.Method == http.MethodDelete && q.Get("uploadId") == "up-1":
			aborted = true
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet:
			w.Header().Set("X-Hotbed-Cache-Key", "bazel-disk-v3")
			_, _ = w.Write(completed)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	n, already, err := uploadRemoteCacheWithLimit(t.Context(), srv.URL, "tok", "bazel-disk-v3", src, 1024, 1024)
	if err != nil {
		t.Fatalf("uploadRemoteCacheWithLimit: %v", err)
	}
	if already || n == 0 {
		t.Fatalf("got n=%d already=%v, want >0, false", n, already)
	}
	mu.Lock()
	if aborted {
		t.Fatalf("multipart upload was unexpectedly aborted")
	}
	if startCalls != 2 || compCalls != 2 || partCalls[1] != 1 || partCalls[2] != 3 {
		t.Fatalf("unexpected call counts: start=%d complete=%d parts=%v", startCalls, compCalls, partCalls)
	}
	mu.Unlock()

	dst := t.TempDir()
	matched, exact, err := downloadRemoteCache(t.Context(), srv.URL, "tok", "bazel-disk-v3", nil, dst)
	if err != nil || !exact || matched != "bazel-disk-v3" {
		t.Fatalf("downloadRemoteCache: matched=%q exact=%v err=%v", matched, exact, err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "blob.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("restored payload mismatch: err=%v len=%d want=%d", err, len(got), len(payload))
	}
}

func TestUploadRemoteCacheSinglePutRetryAndNoRetryOn403(t *testing.T) {
	withFastTransferRetry(t)

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ro-key" {
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if len(b) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// Single-PUT retries 502 and resends full archive body on attempt 2.
	if _, _, err := uploadRemoteCacheWithLimit(t.Context(), srv.URL, "tok", "rw-key", src, 1<<20, 1<<20); err != nil {
		t.Fatalf("expected single-PUT retry to succeed, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("rw-key calls = %d, want 2", calls.Load())
	}

	// 403 returns errCacheReadOnly immediately with 0 retries.
	calls.Store(0)
	_, _, err := uploadRemoteCacheWithLimit(t.Context(), srv.URL, "tok", "ro-key", src, 1<<20, 1<<20)
	if !errors.Is(err, errCacheReadOnly) {
		t.Fatalf("expected errCacheReadOnly, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("ro-key calls = %d, want 1 (must not retry 403)", calls.Load())
	}
}

func TestDownloadRemoteCacheRetry(t *testing.T) {
	withFastTransferRetry(t)

	tree := t.TempDir()
	if err := os.WriteFile(filepath.Join(tree, "ok.txt"), []byte("cached-value"), 0o644); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := writeDirTar(&archive, tree); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		status    int
		wantCalls int
		wantFound bool
		wantErr   bool
	}{
		{"busy", http.StatusServiceUnavailable, 2, true, false},
		{"truncated", http.StatusOK, 2, true, false},
		{"miss-404", http.StatusNotFound, 1, false, false},
		{"forbidden-403", http.StatusForbidden, 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					if tc.status == http.StatusOK {
						w.Header().Set("Content-Length", strconv.Itoa(archive.Len()))
						_, _ = w.Write(archive.Bytes()[:512])
						return
					}
					w.WriteHeader(tc.status)
					return
				}
				w.Header().Set("X-Hotbed-Cache-Key", "k1")
				_, _ = w.Write(archive.Bytes())
			}))
			defer srv.Close()

			dst := t.TempDir()
			matched, exact, err := downloadRemoteCache(t.Context(), srv.URL, "tok", "k1", nil, dst)
			if int(calls.Load()) != tc.wantCalls {
				t.Fatalf("calls = %d, want %d (err=%v)", calls.Load(), tc.wantCalls, err)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if (matched != "") != tc.wantFound || exact != tc.wantFound {
				t.Fatalf("matched=%q exact=%v wantFound=%v", matched, exact, tc.wantFound)
			}
			if tc.wantFound {
				b, err := os.ReadFile(filepath.Join(dst, "ok.txt"))
				if err != nil || string(b) != "cached-value" {
					t.Fatalf("restored content = %q err=%v", string(b), err)
				}
			}
		})
	}
}

func TestActionsCacheShimLookupRetry(t *testing.T) {
	withFastTransferRetry(t)

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("X-Hotbed-Cache-Key", "go-cache-v1")
		_, _ = w.Write([]byte("shim-blob-bytes"))
	}))
	defer srv.Close()

	shim := &actionsCacheShim{
		baseURL:    srv.URL,
		remoteTok:  "tok",
		tmpRoot:    t.TempDir(),
		listenURL:  "http://127.0.0.1:12345",
		httpClient: srv.Client(),
		blobs:      map[string]string{},
	}
	blobURL, matched, found, err := shim.lookupRemote(t.Context(), "v1", "go-cache-v1", nil)
	if err != nil || !found || matched != "go-cache-v1" || !strings.HasPrefix(blobURL, "http://127.0.0.1:12345/blob/") {
		t.Fatalf("lookupRemote: url=%q matched=%q found=%v err=%v", blobURL, matched, found, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}
