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

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"google.golang.org/protobuf/proto"
)

type fakePutClient struct {
	hotbedv1connect.WorkspaceServiceClient
	reqs   []*pb.PutFileRequest
	size   int64
	failAt int
}

func (f *fakePutClient) PutFile(_ context.Context, req *pb.PutFileRequest) (*pb.PutFileResponse, error) {
	f.reqs = append(f.reqs, proto.CloneOf(req))
	if f.failAt == len(f.reqs) {
		return nil, io.ErrClosedPipe
	}
	if !req.Append {
		f.size = 0
	}
	f.size += int64(len(req.Data))
	return &pb.PutFileResponse{Path: req.Path, SizeBytes: f.size}, nil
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
	var got bytes.Buffer
	for i, req := range fc.reqs {
		if len(req.Data) == 0 || len(req.Data) > 2<<20 || req.Append != (i > 0) || req.MkdirParents != (i == 0) || req.Mode != 0o755 || req.Path != "dst/large" || req.WorkspaceId != "ws" {
			t.Fatalf("chunk %d: size=%d append=%t mkdir=%t mode=%o path=%q workspace=%q", i, len(req.Data), req.Append, req.MkdirParents, req.Mode, req.Path, req.WorkspaceId)
		}
		got.Write(req.Data)
	}
	if !bytes.Equal(got.Bytes(), data) || res.SizeBytes != int64(len(data)) {
		t.Fatalf("uploaded %d bytes, reported %d, want %d intact", got.Len(), res.SizeBytes, len(data))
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
	fc := &fakePutClient{failAt: 2}
	input := bytes.NewReader(make([]byte, 3*putChunkBytes))
	_, err := putWorkspaceReader(t.Context(), workerClients{calls: fc}, &pb.Workspace{Id: "ws"}, input, &pb.PutFileRequest{Path: "dest"})
	if !errors.Is(err, io.ErrClosedPipe) || len(fc.reqs) != 2 || input.Len() != putChunkBytes {
		t.Fatalf("failed append: err=%v calls=%d unread=%d", err, len(fc.reqs), input.Len())
	}
}

func TestReadOnlyNativePutChecksBeforeReplacing(t *testing.T) {
	t.Parallel()
	for _, direct := range []bool{false, true} {
		limit := 512 << 10
		if direct {
			limit = putChunkBytes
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
