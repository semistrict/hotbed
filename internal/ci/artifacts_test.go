package ci

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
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
