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

func TestApplyRootfsDeltaTypeChangesAndExactModes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Start with a file that will become a directory+child, and a directory that will become a file.
	if err := os.WriteFile(filepath.Join(root, "swap-to-dir"), []byte("was-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "swap-to-file", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "swap-to-file", "nested", "x"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "swap-to-dir", Mode: 0o1777, Typeflag: tar.TypeDir})
	child := []byte("inside-new-dir")
	_ = tw.WriteHeader(&tar.Header{Name: "swap-to-dir/child", Mode: 0o000, Size: int64(len(child)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(child)
	fbody := []byte("now-a-file")
	_ = tw.WriteHeader(&tar.Header{Name: "swap-to-file", Mode: 0o640, Size: int64(len(fbody)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(fbody)
	_ = tw.Close()

	if _, err := applyRootfsDeltaToDir(root, nil, &buf); err != nil {
		t.Fatalf("applyRootfsDeltaToDir: %v", err)
	}

	fiDir, err := os.Stat(filepath.Join(root, "swap-to-dir"))
	if err != nil || !fiDir.IsDir() {
		t.Fatalf("swap-to-dir not a dir: %v %v", fiDir, err)
	}
	if fiDir.Mode()&os.ModeSticky == 0 || fiDir.Mode().Perm() != 0o777 {
		t.Fatalf("swap-to-dir mode = %v, want sticky 01777", fiDir.Mode())
	}
	fiZero, err := os.Stat(filepath.Join(root, "swap-to-dir", "child"))
	if err != nil {
		t.Fatal(err)
	}
	if fiZero.Mode().Perm() != 0o000 {
		t.Fatalf("swap-to-dir/child perm = %04o, want 0000", fiZero.Mode().Perm())
	}
	// Restore readable perms so t.TempDir cleanup succeeds cleanly.
	_ = os.Chmod(filepath.Join(root, "swap-to-dir", "child"), 0o600)

	got, err := os.ReadFile(filepath.Join(root, "swap-to-file"))
	if err != nil || string(got) != "now-a-file" {
		t.Fatalf("swap-to-file = %q, %v", got, err)
	}
}

func TestApplyRootfsDeltaReadOnlyDirBeforeChildren(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "ro-dir", Mode: 0o555, Typeflag: tar.TypeDir})
	child := []byte("hello")
	_ = tw.WriteHeader(&tar.Header{Name: "ro-dir/file.txt", Mode: 0o444, Size: int64(len(child)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(child)
	_ = tw.Close()

	if _, err := applyRootfsDeltaToDir(root, nil, &buf); err != nil {
		t.Fatalf("applyRootfsDeltaToDir with 0555 dir before child: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(root, "ro-dir"), 0o755)
		_ = os.Chmod(filepath.Join(root, "ro-dir", "file.txt"), 0o644)
	})
	fi, err := os.Stat(filepath.Join(root, "ro-dir"))
	if err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("ro-dir perm = %04o (%v), want 0555", fi.Mode().Perm(), err)
	}
	got, err := os.ReadFile(filepath.Join(root, "ro-dir", "file.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("ro-dir/file.txt = %q, %v", got, err)
	}
}
