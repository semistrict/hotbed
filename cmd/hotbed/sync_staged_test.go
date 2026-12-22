package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/gitops"
)

func TestStageSyncBundleMultipartRoundTripAndFallback(t *testing.T) {
	var (
		mu         sync.Mutex
		gotAuth    []string
		parts      = map[int][]byte{}
		completed  []byte
		aborted    bool
		failPart2  bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))

		if !strings.HasPrefix(r.URL.Path, "/sync-bundles/sync-") {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			_ = json.NewEncoder(w).Encode(map[string]string{"uploadId": "up-1"})
		case r.Method == http.MethodPut && q.Get("uploadId") == "up-1":
			pnum, _ := strconv.Atoi(q.Get("partNumber"))
			if failPart2 && pnum == 2 {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			b, _ := io.ReadAll(r.Body)
			parts[pnum] = b
			_ = json.NewEncoder(w).Encode(stagedPart{PartNumber: pnum, ETag: "etag-" + strconv.Itoa(pnum)})
		case r.Method == http.MethodPost && q.Get("uploadId") == "up-1":
			var body struct {
				Parts []stagedPart `json:"parts"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var out bytes.Buffer
			for _, p := range body.Parts {
				out.Write(parts[p.PartNumber])
			}
			completed = out.Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodDelete && q.Get("uploadId") == "up-1":
			aborted = true
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.Error(w, "bad request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	origPartSize := syncR2PartSize
	syncR2PartSize = 10
	defer func() { syncR2PartSize = origPartSize }()

	payload := [][]byte{[]byte("0123456"), []byte("789abcdef"), []byte("GHIJKLM")}
	bundleID, supported, err := stageSyncBundleMultipart(
		t.Context(),
		srv.Client(),
		srv.URL,
		func(h http.Header) error {
			h.Set("Authorization", "Bearer test-tok")
			return nil
		},
		payload,
	)
	if err != nil {
		t.Fatalf("stageSyncBundleMultipart: %v", err)
	}
	if !supported || !strings.HasPrefix(bundleID, "sync-") {
		t.Fatalf("got bundleID=%q supported=%v, want sync-* true", bundleID, supported)
	}
	if string(completed) != "0123456789abcdefGHIJKLM" {
		t.Fatalf("completed = %q, want %q", string(completed), "0123456789abcdefGHIJKLM")
	}
	if len(parts) != 3 {
		t.Fatalf("parts count = %d, want 3", len(parts))
	}
	for _, a := range gotAuth {
		if a != "Bearer test-tok" {
			t.Errorf("Authorization header = %q, want Bearer test-tok", a)
		}
	}

	// Verify abort on mid-upload failure.
	mu.Lock()
	failPart2 = true
	aborted = false
	mu.Unlock()
	if _, _, err := stageSyncBundleMultipart(t.Context(), srv.Client(), srv.URL, nil, payload); err == nil {
		t.Fatal("expected error when part 2 fails")
	}
	mu.Lock()
	wasAborted := aborted
	mu.Unlock()
	if !wasAborted {
		t.Error("expected multipart upload to be aborted on part failure")
	}

	// Verify 404 falls back cleanly (supported=false, err=nil).
	notFoundSrv := httptest.NewServer(http.NotFoundHandler())
	defer notFoundSrv.Close()
	id, ok, err := stageSyncBundleMultipart(t.Context(), notFoundSrv.Client(), notFoundSrv.URL, nil, payload)
	if err != nil || ok || id != "" {
		t.Fatalf("404 fallback = (%q, %v, %v), want (\"\", false, nil)", id, ok, err)
	}
}

type fakeSyncHandler struct {
	hotbedv1connect.UnimplementedWorkspaceServiceHandler
	mu         sync.Mutex
	lastHeader *pb.SyncHeader
	lastChunks int
}

func (f *fakeSyncHandler) Sync(_ context.Context, stream hotbedv1connect.WorkspaceServiceSyncServerStream) (*pb.SyncResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastHeader = nil
	f.lastChunks = 0
	for {
		msg, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if h := msg.GetHeader(); h != nil {
			f.lastHeader = h
		}
		if len(msg.GetChunk()) > 0 {
			f.lastChunks++
		}
	}
	return &pb.SyncResponse{WorkspaceId: f.lastHeader.GetWorkspaceId()}, nil
}

func TestSendSyncUsesR2StagingAboveThreshold(t *testing.T) {
	svc := &fakeSyncHandler{}
	cs := connect.NewServer()
	hotbedv1connect.RegisterWorkspaceServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	conn, err := api.Dial(strings.TrimPrefix(srv.URL, "http://"), api.WorkerPort, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	client := hotbedv1connect.NewWorkspaceServiceClient(conn)

	origThreshold := syncR2Threshold
	syncR2Threshold = 16
	defer func() { syncR2Threshold = origThreshold }()

	stagedCalls := 0
	w := workerClients{
		stream: client,
		stageSync: func(_ context.Context, payload [][]byte) (string, bool, error) {
			stagedCalls++
			return "sync-staged12345678", true, nil
		},
	}

	// Small payload (<= threshold): direct streaming with chunks, no R2 staging.
	if _, err := sendSync(t.Context(), w, &pb.SyncHeader{WorkspaceId: "ws1", Repo: "d7"}, [][]byte{[]byte("small")}); err != nil {
		t.Fatalf("small sendSync: %v", err)
	}
	if stagedCalls != 0 || svc.lastHeader.GetR2BundleId() != "" || svc.lastChunks != 1 {
		t.Fatalf("small sync: staged=%d r2=%q chunks=%d", stagedCalls, svc.lastHeader.GetR2BundleId(), svc.lastChunks)
	}

	// Large payload (> threshold): R2-staged, header carries R2BundleId, 0 chunk frames.
	if _, err := sendSync(t.Context(), w, &pb.SyncHeader{WorkspaceId: "ws1", Repo: "d7"}, [][]byte{bytes.Repeat([]byte("a"), 32)}); err != nil {
		t.Fatalf("large sendSync: %v", err)
	}
	if stagedCalls != 1 || svc.lastHeader.GetR2BundleId() != "sync-staged12345678" || svc.lastChunks != 0 {
		t.Fatalf("large sync: staged=%d r2=%q chunks=%d", stagedCalls, svc.lastHeader.GetR2BundleId(), svc.lastChunks)
	}
}

type hydrateSyncHandler struct {
	hotbedv1connect.UnimplementedWorkspaceServiceHandler
	t        *testing.T
	wsDir    string
	base     string
	attempts int
}

func (h *hydrateSyncHandler) Sync(ctx context.Context, stream hotbedv1connect.WorkspaceServiceSyncServerStream) (*pb.SyncResponse, error) {
	h.attempts++
	var hdr *pb.SyncHeader
	var buf bytes.Buffer
	for {
		msg, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if m := msg.GetHeader(); m != nil {
			hdr = m
		}
		if c := msg.GetChunk(); len(c) > 0 {
			buf.Write(c)
		}
	}
	if !hdr.GetHydrateMissingObjects() {
		return nil, errors.New("expected HydrateMissingObjects=true on SyncHeader")
	}
	bp := filepath.Join(h.t.TempDir(), "sync.bundle")
	if err := os.WriteFile(bp, buf.Bytes(), 0o644); err != nil {
		return nil, err
	}
	g := gitops.Git{Dir: h.wsDir, Env: []string{"GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}}
	n, _, err := gitops.ApplyWithTimings(ctx, g, bp, hdr.GetCommit(), h.base, nil)
	var me *gitops.MissingObjectsError
	if errors.As(err, &me) {
		return &pb.SyncResponse{
			WorkspaceId:    hdr.GetWorkspaceId(),
			MissingObjects: me.OIDs,
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return &pb.SyncResponse{
		WorkspaceId:  hdr.GetWorkspaceId(),
		Head:         hdr.GetCommit(),
		Tree:         hdr.GetTree(),
		FilesChanged: int32(n),
	}, nil
}

func TestSyncToHydratesMissingPromisorObjects(t *testing.T) {
	t.Parallel()
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	origin := t.TempDir()
	runGit(origin, "init", "--bare", "-q", "-b", "main")
	runGit(origin, "config", "uploadpack.allowfilter", "true")

	work := t.TempDir()
	runGit("", "clone", "-q", origin, work)
	if err := os.MkdirAll(filepath.Join(work, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".github", "workflows", "ci.yml"), []byte("ci-base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", ".")
	runGit(work, "commit", "-q", "-m", "c1")
	c1 := runGit(work, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(work, ".github", "workflows", "ci.yml"), []byte("ci-other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", ".")
	runGit(work, "commit", "-q", "-m", "c2")
	runGit(work, "push", "-q", "origin", "main")

	// Offline blobless workspace checked out at c2, lacking c1's ci.yml blob.
	wsDir := t.TempDir()
	runGit("", "clone", "-q", "--filter=blob:none", "file://"+origin, wsDir)
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}

	// Client checkout sits on c1 with an uncommitted edit to app.txt.
	runGit(work, "checkout", "-q", "--detach", c1)
	if err := os.WriteFile(filepath.Join(work, "app.txt"), []byte("v2-local\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := &hydrateSyncHandler{t: t, wsDir: wsDir, base: c1}
	cs := connect.NewServer()
	hotbedv1connect.RegisterWorkspaceServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	conn, err := api.Dial(strings.TrimPrefix(srv.URL, "http://"), api.WorkerPort, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	w := workerClients{
		stream: hotbedv1connect.NewWorkspaceServiceClient(conn),
		stderr: &stderr,
	}
	ws := &pb.Workspace{
		Id:      "ws-hydrate",
		Project: "cladefs",
		Repos:   []*pb.WorkspaceRepo{{Repo: "cladefs", BaseCommit: c1, Head: c1}},
	}

	res, err := syncTo(t.Context(), w, ws, "cladefs", work, nil)
	if err != nil {
		t.Fatalf("syncTo failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if svc.attempts != 2 {
		t.Fatalf("sync attempts = %d, want 2 (initial miss + hydrated retry)", svc.attempts)
	}
	if len(res.GetMissingObjects()) != 0 {
		t.Fatalf("final SyncResponse.MissingObjects = %v, want empty", res.GetMissingObjects())
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, ".github", "workflows", "ci.yml")); string(got) != "ci-base\n" {
		t.Fatalf("ws ci.yml = %q, want ci-base", got)
	}
	if got, _ := os.ReadFile(filepath.Join(wsDir, "app.txt")); string(got) != "v2-local\n" {
		t.Fatalf("ws app.txt = %q, want v2-local", got)
	}
}
