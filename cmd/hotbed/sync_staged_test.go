package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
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
