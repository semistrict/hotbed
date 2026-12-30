package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

type fakePutClient struct {
	hotbedv1connect.WorkspaceServiceClient
	reqs            []*pb.PutFileRequest
	deleted         []string
	files           map[string][]byte
	modes           map[string]uint32
	size            int64
	failAt          int
	failFn          func(call int, req *pb.PutFileRequest, afterWrite bool) error
	noStagedSupport bool
}

func (f *fakePutClient) ensureInit() {
	if f.files == nil {
		f.files = map[string][]byte{}
	}
	if f.modes == nil {
		f.modes = map[string]uint32{}
	}
}

func (f *fakePutClient) PutFile(_ context.Context, req *pb.PutFileRequest) (*pb.PutFileResponse, error) {
	f.ensureInit()
	f.reqs = append(f.reqs, proto.CloneOf(req))
	call := len(f.reqs)
	if f.failAt == call {
		return nil, io.ErrClosedPipe
	}
	if f.failFn != nil {
		if err := f.failFn(call, req, false); err != nil {
			return nil, err
		}
	}

	var outPath string
	var outSize int64
	if req.Offset != nil {
		if f.noStagedSupport {
			// Simulate an older worker that ignores offset/rename_to.
			f.files[req.Path] = append([]byte(nil), req.Data...)
			f.modes[req.Path] = req.Mode
			outPath = req.Path
			outSize = int64(len(req.Data))
		} else {
			off := int(req.GetOffset())
			if off == 0 {
				f.files[req.Path] = append([]byte(nil), req.Data...)
				f.modes[req.Path] = req.Mode
			} else {
				cur, ok := f.files[req.Path]
				if !ok {
					return nil, connect.NewError(connect.CodeNotFound, "missing staged file")
				}
				if len(req.Data) == 0 && req.GetRenameTo() != "" {
					if len(cur) != off {
						return nil, connect.NewError(connect.CodeFailedPrecondition, "staged size mismatch")
					}
				} else {
					if len(cur) < off {
						return nil, connect.NewError(connect.CodeFailedPrecondition, "offset past EOF")
					}
					next := make([]byte, off+len(req.Data))
					copy(next, cur[:off])
					copy(next[off:], req.Data)
					f.files[req.Path] = next
				}
			}
			outPath = req.Path
			outSize = int64(len(f.files[req.Path]))
			if req.GetRenameTo() != "" {
				f.files[req.GetRenameTo()] = f.files[req.Path]
				f.modes[req.GetRenameTo()] = req.Mode
				delete(f.files, req.Path)
				delete(f.modes, req.Path)
				outPath = req.GetRenameTo()
			}
		}
	} else {
		if !req.Append {
			f.files[req.Path] = append([]byte(nil), req.Data...)
			f.modes[req.Path] = req.Mode
			f.size = int64(len(req.Data))
		} else {
			cur := f.files[req.Path]
			if cur == nil && f.size > 0 {
				cur = make([]byte, f.size)
			}
			cur = append(cur, req.Data...)
			f.files[req.Path] = cur
			f.size = int64(len(cur))
		}
		outPath = req.Path
		outSize = int64(len(f.files[req.Path]))
	}
	if f.failFn != nil {
		if err := f.failFn(call, req, true); err != nil {
			return nil, err
		}
	}
	return &pb.PutFileResponse{
		Path:              outPath,
		SizeBytes:         outSize,
		SupportsStagedPut: !f.noStagedSupport,
	}, nil
}

func (f *fakePutClient) DeleteFile(_ context.Context, req *pb.DeleteFileRequest) (*pb.DeleteFileResponse, error) {
	f.ensureInit()
	f.deleted = append(f.deleted, req.Path)
	_, existed := f.files[req.Path]
	delete(f.files, req.Path)
	delete(f.modes, req.Path)
	return &pb.DeleteFileResponse{Path: req.Path, Deleted: existed}, nil
}

// Regression test for board #17317 (1): warn when hotbed run is given a
// non-empty redirected file or buffered pipe on stdin, and stay silent for
// empty files, /dev/null, and empty pipes.
func TestWarnRedirectedStdin(t *testing.T) {
	t.Parallel()

	// Non-empty regular file warns.
	nonEmpty := filepath.Join(t.TempDir(), "payload.tgz")
	if err := os.WriteFile(nonEmpty, []byte("tar-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(nonEmpty)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var buf bytes.Buffer
	warnRedirectedStdin(f, &buf)
	if !strings.Contains(buf.String(), "is not forwarded by hotbed run") {
		t.Fatalf("non-empty file stderr = %q, want warning", buf.String())
	}

	// Empty regular file does not warn.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ef, err := os.Open(empty)
	if err != nil {
		t.Fatal(err)
	}
	defer ef.Close()
	buf.Reset()
	warnRedirectedStdin(ef, &buf)
	if buf.Len() != 0 {
		t.Fatalf("empty file stderr = %q, want empty", buf.String())
	}

	// /dev/null does not warn.
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	buf.Reset()
	warnRedirectedStdin(devNull, &buf)
	if buf.Len() != 0 {
		t.Fatalf("/dev/null stderr = %q, want empty", buf.String())
	}

	// Empty pipe does not warn; pipe with buffered bytes warns.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	buf.Reset()
	warnRedirectedStdin(pr, &buf)
	if buf.Len() != 0 {
		t.Fatalf("empty pipe stderr = %q, want empty", buf.String())
	}
	if _, err := pw.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	warnRedirectedStdin(pr, &buf)
	if !strings.Contains(buf.String(), "is not forwarded by hotbed run") {
		t.Fatalf("buffered pipe stderr = %q, want warning", buf.String())
	}
}

// Regression test for board #17317 (2): putLocalDir recursively uploads a
// directory tree, preserving file permissions and using MkdirParents=true.
func TestPutLocalDirUploadsTree(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "nested", "data.txt"), []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	fc := &fakePutClient{}
	var stderr bytes.Buffer
	res, err := putLocalDir(t.Context(), workerClients{calls: fc}, &pb.Workspace{Id: "ws-1"}, src, "app/uploaded", 0, &stderr)
	if err != nil {
		t.Fatalf("putLocalDir: %v", err)
	}
	if res.Path != "app/uploaded" {
		t.Errorf("res.Path = %q, want app/uploaded", res.Path)
	}
	if res.SizeBytes != int64(len("#!/bin/sh\necho hi\n")+len("payload")) {
		t.Errorf("res.SizeBytes = %d", res.SizeBytes)
	}
	if len(fc.reqs) != 2 {
		t.Fatalf("PutFile calls = %d, want 2", len(fc.reqs))
	}
	byPath := map[string]*pb.PutFileRequest{}
	for _, r := range fc.reqs {
		byPath[r.Path] = r
		if !r.MkdirParents {
			t.Errorf("req %s MkdirParents = false, want true", r.Path)
		}
	}
	if r := byPath["app/uploaded/run.sh"]; r == nil || r.Mode&0o111 == 0 || string(r.Data) != "#!/bin/sh\necho hi\n" {
		t.Errorf("run.sh req = %+v, want executable mode and script body", r)
	}
	if r := byPath["app/uploaded/nested/data.txt"]; r == nil || string(r.Data) != "payload" {
		t.Errorf("nested/data.txt req = %+v, want payload", r)
	}
	if !strings.Contains(stderr.String(), "uploaded 2 files") {
		t.Errorf("stderr = %q, want summary", stderr.String())
	}
}

// Controller-side chunking happens too late for request body limits (#17952).
func TestPutLocalDirBoundsUploadRequests(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	data := bytes.Repeat([]byte{0, 0xff, 7}, 2<<20)
	if err := os.WriteFile(filepath.Join(src, "large"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	fc := &fakePutClient{}
	res, err := putLocalDir(t.Context(), workerClients{calls: fc}, &pb.Workspace{Id: "ws"}, src, "dst", 0o755, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(fc.reqs) < 2 {
		t.Fatalf("expected multipart staged upload, got %d requests", len(fc.reqs))
	}
	stagePath := fc.reqs[0].Path
	if !strings.HasPrefix(stagePath, "dst/.hotbed-put-") || !strings.HasSuffix(stagePath, ".tmp") {
		t.Fatalf("stagePath = %q, want sibling dst/.hotbed-put-*.tmp", stagePath)
	}
	for i, req := range fc.reqs {
		isCommit := i == len(fc.reqs)-1
		if req.WorkspaceId != "ws" || req.Path != stagePath || req.Offset == nil || req.Append {
			t.Fatalf("req %d: path=%q offset=%v append=%t ws=%q", i, req.Path, req.Offset, req.Append, req.WorkspaceId)
		}
		if req.MkdirParents != (i == 0) {
			t.Fatalf("req %d: mkdir=%t, want %t", i, req.MkdirParents, i == 0)
		}
		if isCommit {
			if len(req.Data) != 0 || req.RenameTo != "dst/large" || req.Mode != 0o755 {
				t.Fatalf("commit req: data=%d renameTo=%q mode=%o", len(req.Data), req.RenameTo, req.Mode)
			}
		} else {
			if len(req.Data) == 0 || len(req.Data) > putChunkBytes || req.RenameTo != "" {
				t.Fatalf("chunk %d: size=%d renameTo=%q", i, len(req.Data), req.RenameTo)
			}
		}
	}
	if !bytes.Equal(fc.files["dst/large"], data) || res.SizeBytes != int64(len(data)) || fc.modes["dst/large"] != 0o755 {
		t.Fatalf("uploaded %d bytes (mode %o), reported %d, want %d intact", len(fc.files["dst/large"]), fc.modes["dst/large"], res.SizeBytes, len(data))
	}
	if _, leftover := fc.files[stagePath]; leftover {
		t.Fatalf("staging file %q still exists after commit", stagePath)
	}
}

func TestWorkspacePutStream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		append   bool
		n, calls int
		want     int64
	}{
		{"empty replace", false, 0, 1, 0},
		{"empty append", true, 0, 1, 9},
		{"exact boundary", false, putChunkBytes, 1, putChunkBytes},
		{"append tail", true, putChunkBytes + 1, 2, 9 + putChunkBytes + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakePutClient{size: 9}
			input := bytes.NewReader(make([]byte, tc.n))
			res, err := putWorkspaceReader(t.Context(), workerClients{calls: fc}, &pb.Workspace{Id: "ws"}, input, &pb.PutFileRequest{Path: "dest", Append: tc.append})
			if err != nil || res.SizeBytes != tc.want || len(fc.reqs) != tc.calls {
				t.Fatalf("response=%v err=%v calls=%d", res, err, len(fc.reqs))
			}
		})
	}
	// Permanent failure on chunk 2 aborts early, cleans up staging file, and
	// leaves any pre-existing destination file untouched.
	fc := &fakePutClient{
		failAt: 2,
		files:  map[string][]byte{"dest": []byte("existing-good-file")},
	}
	input := bytes.NewReader(make([]byte, 3*putChunkBytes))
	_, err := putWorkspaceReader(t.Context(), workerClients{calls: fc}, &pb.Workspace{Id: "ws"}, input, &pb.PutFileRequest{Path: "dest"})
	if !errors.Is(err, io.ErrClosedPipe) || len(fc.reqs) != 2 || input.Len() != putChunkBytes {
		t.Fatalf("failed staged put: err=%v calls=%d unread=%d", err, len(fc.reqs), input.Len())
	}
	if !strings.Contains(err.Error(), "destination unchanged") {
		t.Fatalf("error = %q, want destination unchanged", err)
	}
	if string(fc.files["dest"]) != "existing-good-file" {
		t.Fatalf("dest = %q, want existing-good-file untouched", fc.files["dest"])
	}
	if len(fc.deleted) != 1 || fc.deleted[0] != fc.reqs[0].Path {
		t.Fatalf("deleted = %v, want staging file %q cleaned up", fc.deleted, fc.reqs[0].Path)
	}
}

func TestWorkspacePutMultipartRetriesHTTP2ProtocolErrorAtomically(t *testing.T) {
	origBase, origMax := putRetryBaseDelay, putRetryMaxDelay
	putRetryBaseDelay, putRetryMaxDelay = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() {
		putRetryBaseDelay, putRetryMaxDelay = origBase, origMax
	})

	// 3.5 MiB payload (same size class as the reported pr.tar.gz failure).
	payload := bytes.Repeat([]byte{0x1f, 0x8b, 0x08, 0x00, 0xaa, 0x55, 0x33}, 524_288)
	var preDropDone, postDropDone, commitDropDone bool
	var resets int
	fc := &fakePutClient{
		files: map[string][]byte{"/work/umami/pr.tar.gz": []byte("old-archive")},
		failFn: func(_ int, req *pb.PutFileRequest, afterWrite bool) error {
			// 1. Drop HTTP/2 stream BEFORE chunk at 1 MiB lands on server.
			if !afterWrite && !preDropDone && req.Offset != nil && req.GetOffset() == 2*putChunkBytes && req.GetRenameTo() == "" {
				preDropDone = true
				return connect.NewError(connect.CodeInternal, "stream error: stream ID 3; PROTOCOL_ERROR; received from peer")
			}
			// 2. Drop HTTP/2 stream AFTER chunk at 2 MiB has already been written (lost response -> idempotent retry!).
			if afterWrite && !postDropDone && req.Offset != nil && req.GetOffset() == 4*putChunkBytes && req.GetRenameTo() == "" {
				postDropDone = true
				return connect.NewError(connect.CodeInternal, "stream error: stream ID 9; PROTOCOL_ERROR; received from peer")
			}
			// 3. Drop HTTP/2 stream BEFORE final rename_to commit executes.
			if !afterWrite && !commitDropDone && req.GetRenameTo() != "" {
				commitDropDone = true
				return connect.NewError(connect.CodeInternal, "http2: client connection lost")
			}
			return nil
		},
	}
	var stderr bytes.Buffer
	w := workerClients{
		calls:       fc,
		resetStream: func() { resets++ },
		stderr:      &stderr,
	}
	res, err := putWorkspaceReader(t.Context(), w, &pb.Workspace{Id: "pk7p6m5p"}, bytes.NewReader(payload), &pb.PutFileRequest{
		Path:         "/work/umami/pr.tar.gz",
		Mode:         0o644,
		MkdirParents: true,
	})
	if err != nil {
		t.Fatalf("putWorkspaceReader failed across HTTP/2 drops: %v", err)
	}
	if res.Path != "/work/umami/pr.tar.gz" || res.SizeBytes != int64(len(payload)) {
		t.Fatalf("res = %+v, want path=/work/umami/pr.tar.gz size=%d", res, len(payload))
	}
	if !bytes.Equal(fc.files["/work/umami/pr.tar.gz"], payload) {
		t.Fatalf("final file content mismatch (len=%d, want=%d)", len(fc.files["/work/umami/pr.tar.gz"]), len(payload))
	}
	if len(fc.files) != 1 {
		t.Fatalf("unexpected leftover files: %d", len(fc.files))
	}
	if resets != 3 {
		t.Fatalf("resetStream calls = %d, want 3", resets)
	}
	if !strings.Contains(stderr.String(), "retrying chunk") {
		t.Fatalf("stderr = %q, want retry notice", stderr.String())
	}
}

func TestWorkspacePutLegacyWorkerFallback(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("legacy-"), 200_000) // > 512 KiB
	fc := &fakePutClient{noStagedSupport: true}
	res, err := putWorkspaceReader(t.Context(), workerClients{calls: fc}, &pb.Workspace{Id: "ws"}, bytes.NewReader(payload), &pb.PutFileRequest{
		Path:         "/work/legacy.bin",
		Mode:         0o644,
		MkdirParents: true,
	})
	if err != nil {
		t.Fatalf("legacy fallback putWorkspaceReader: %v", err)
	}
	if res.SizeBytes != int64(len(payload)) || !bytes.Equal(fc.files["/work/legacy.bin"], payload) {
		t.Fatalf("legacy file mismatch: res=%+v gotLen=%d wantLen=%d", res, len(fc.files["/work/legacy.bin"]), len(payload))
	}
	if len(fc.deleted) != 1 || !strings.HasPrefix(fc.deleted[0], "/work/.hotbed-put-") {
		t.Fatalf("expected staging probe file to be deleted on legacy fallback, deleted=%v", fc.deleted)
	}
}

func TestWorkspacePutMultipartAppendRetriesWithOffset(t *testing.T) {
	origBase, origMax := putRetryBaseDelay, putRetryMaxDelay
	putRetryBaseDelay, putRetryMaxDelay = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() {
		putRetryBaseDelay, putRetryMaxDelay = origBase, origMax
	})

	existing := []byte("prefix-bytes-")
	tail := bytes.Repeat([]byte{0x77, 0x88}, putChunkBytes) // 2 chunks
	dropped := false
	fc := &fakePutClient{
		files: map[string][]byte{"/work/log.bin": append([]byte(nil), existing...)},
		failFn: func(_ int, req *pb.PutFileRequest, afterWrite bool) error {
			if afterWrite && !dropped && req.Offset != nil {
				dropped = true
				return connect.NewError(connect.CodeInternal, "stream error: stream ID 3; PROTOCOL_ERROR; received from peer")
			}
			return nil
		},
	}
	res, err := putWorkspaceReader(t.Context(), workerClients{calls: fc}, &pb.Workspace{Id: "ws"}, bytes.NewReader(tail), &pb.PutFileRequest{
		Path:   "/work/log.bin",
		Append: true,
	})
	if err != nil {
		t.Fatalf("multipart append retry: %v", err)
	}
	want := append(append([]byte(nil), existing...), tail...)
	if res.SizeBytes != int64(len(want)) || !bytes.Equal(fc.files["/work/log.bin"], want) {
		t.Fatalf("appended content mismatch: res=%+v gotLen=%d wantLen=%d", res, len(fc.files["/work/log.bin"]), len(want))
	}
}

func TestReadOnlyNativePutChecksBeforeReplacing(t *testing.T) {
	t.Parallel()
	for _, direct := range []bool{false, true} {
		limit := putChunkBytes
		if direct {
			limit = putDirectChunkBytes
		}
		fc := &fakePutClient{}
		w := workerClients{calls: fc, direct: direct}
		ws := &pb.Workspace{Id: "ws", Runtime: "host"}
		put := func(n int) error {
			_, err := putWorkspaceReader(t.Context(), w, ws, bytes.NewReader(make([]byte, n)), &pb.PutFileRequest{Path: "dest", Mode: 0o555})
			return err
		}
		if err := put(limit + 1); err == nil || len(fc.reqs) != 0 {
			t.Fatalf("oversize read-only put: err=%v writes=%d", err, len(fc.reqs))
		}
		if err := put(limit); err != nil || len(fc.reqs) != 1 || fc.reqs[0].Mode != 0o555 {
			t.Fatalf("single read-only put: err=%v writes=%d", err, len(fc.reqs))
		}
	}
}
