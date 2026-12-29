package guestd

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestApplyRootfsDeltaToDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Seed existing files including one to delete and one to overwrite.
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "old"), []byte("stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "keep"), []byte("unchanged"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "cladefsd"), []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	data := []byte("v2-binary")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "bin/cladefsd",
		Mode:     0o755,
		Size:     int64(len(data)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:     "bin/sh",
		Typeflag: tar.TypeSymlink,
		Linkname: "busybox",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	resp, err := applyRootfsDeltaToDir(root, []string{"bin/old"}, &buf)
	if err != nil {
		t.Fatalf("applyRootfsDeltaToDir: %v", err)
	}
	if resp.GetFilesDeleted() != 1 || resp.GetFilesWritten() != 2 || resp.GetBytesWritten() != int64(len(data)) {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(root, "bin", "old")); !os.IsNotExist(err) {
		t.Fatalf("expected bin/old deleted")
	}
	got, err := os.ReadFile(filepath.Join(root, "bin", "cladefsd"))
	if err != nil || string(got) != "v2-binary" {
		t.Fatalf("cladefsd = %q, %v", got, err)
	}
	kept, err := os.ReadFile(filepath.Join(root, "bin", "keep"))
	if err != nil || string(kept) != "unchanged" {
		t.Fatalf("keep = %q, %v", kept, err)
	}
	target, err := os.Readlink(filepath.Join(root, "bin", "sh"))
	if err != nil || target != "busybox" {
		t.Fatalf("symlink = %q, %v", target, err)
	}
}

func TestApplyRootfsDeltaRejectsTraversal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if _, err := applyRootfsDeltaToDir(root, []string{"../escape"}, nil); err == nil {
		t.Fatal("expected traversal error on deletePaths")
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "../../etc/evil", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()
	if _, err := applyRootfsDeltaToDir(root, nil, &buf); err == nil {
		t.Fatal("expected traversal error on tar entry")
	}
}
