package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

type fakePutClient struct {
	hotbedv1connect.WorkspaceServiceClient
	reqs []*pb.PutFileRequest
}

func (f *fakePutClient) PutFile(_ context.Context, req *pb.PutFileRequest) (*pb.PutFileResponse, error) {
	f.reqs = append(f.reqs, req)
	return &pb.PutFileResponse{Path: req.Path, SizeBytes: int64(len(req.Data))}, nil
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
	res, err := putLocalDir(t.Context(), workerClients{calls: fc}, "ws-1", src, "app/uploaded", 0, &stderr)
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
