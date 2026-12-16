package filearchive

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// randomBytes is n bytes no compression or text handling leaves alone.
func randomBytes(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range b {
		b[i] = byte(r.UintN(256))
	}
	return b
}

func mustWrite(t *testing.T, p string, data []byte, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// stream packs srcs of root into one archive, and the special files it
// skipped.
func stream(t *testing.T, rootDir string, paths ...string) ([]byte, []string, error) {
	t.Helper()
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	srcs, err := Sources(paths)
	if err != nil {
		return nil, nil, err
	}
	for i := range srcs {
		srcs[i].Path = RootRelative(srcs[i].Path)
	}
	var buf bytes.Buffer
	var skipped []string
	err = Stream(t.Context(), root, srcs, func(c *pb.FileArchiveChunk) error {
		if len(c.Data) > ChunkSize {
			t.Errorf("a chunk of %d bytes, past ChunkSize", len(c.Data))
		}
		buf.Write(c.Data)
		skipped = append(skipped, c.Skipped...)
		return nil
	})
	return buf.Bytes(), skipped, err
}

func TestStreamAndUnpackKeepBytesModesAndLinks(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	big := randomBytes(3<<20 + 17)
	mtime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	mustWrite(t, filepath.Join(ws, "work/app/out/tool"), []byte("#!/bin/sh\necho hi\n"), 0o755)
	mustWrite(t, filepath.Join(ws, "work/app/out/data.bin"), big, 0o640)
	mustWrite(t, filepath.Join(ws, "work/app/out/sub/deep.txt"), []byte("deep\n"), 0o600)
	if err := os.Symlink("sub/deep.txt", filepath.Join(ws, "work/app/out/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(ws, "work/app/out/abs")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(ws, "work/app/out/fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(ws, "work/app/out/tool"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(ws, "work/app/out/sub"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(ws, "work/app/out/sub"), 0o755) })
	mustWrite(t, filepath.Join(ws, "var/log/one.log"), []byte("log\n"), 0o644)

	// A directory below /work by a relative path, a file by an absolute one.
	archive, skipped, err := stream(t, ws, "app/out", "/var/log/one.log")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(skipped, []string{"out/fifo"}) {
		t.Errorf("skipped = %q, want [out/fifo]", skipped)
	}
	dst := t.TempDir()
	got, err := Unpack(bytes.NewReader(archive), dst)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dst, "out/sub"), 0o755) })
	if want := (Unpacked{Files: 4, Dirs: 2, Symlinks: 2, Bytes: int64(len(big)) + 18 + 5 + 4}); got != want {
		t.Errorf("Unpack = %+v, want %+v", got, want)
	}

	for _, f := range []struct {
		rel  string
		data []byte
		mode fs.FileMode
	}{
		{"out/tool", []byte("#!/bin/sh\necho hi\n"), 0o755},
		{"out/data.bin", big, 0o640},
		{"out/sub/deep.txt", []byte("deep\n"), 0o600},
		{"one.log", []byte("log\n"), 0o644},
	} {
		p := filepath.Join(dst, f.rel)
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, f.data) {
			t.Errorf("%s: %d bytes differ from the %d written", f.rel, len(data), len(f.data))
		}
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != f.mode {
			t.Errorf("%s: mode %v, want %v", f.rel, fi.Mode(), f.mode)
		}
	}
	if fi, err := os.Stat(filepath.Join(dst, "out/tool")); err != nil || !fi.ModTime().Equal(mtime) {
		t.Errorf("out/tool's time: %v, %v; want %v", fi.ModTime(), err, mtime)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "out/sub")); err != nil || fi.Mode() != fs.ModeDir|0o555 {
		t.Errorf("out/sub: %v, %v; want a dr-xr-xr-x directory", fi.Mode(), err)
	}
	for link, want := range map[string]string{"out/link": "sub/deep.txt", "out/abs": "/etc/passwd"} {
		if target, err := os.Readlink(filepath.Join(dst, link)); err != nil || target != want {
			t.Errorf("%s -> %q, %v; want -> %q", link, target, err, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(dst, "out/fifo")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("out/fifo unpacked: %v", err)
	}

	// Unpacking again over a file there replaces it.
	mustWrite(t, filepath.Join(ws, "var/log/one.log"), []byte("log 2\n"), 0o644)
	again, _, err := stream(t, ws, "/var/log/one.log")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Unpack(bytes.NewReader(again), dst); err != nil {
		t.Errorf("unpack over the first: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "one.log")); string(b) != "log 2\n" {
		t.Errorf("one.log unpacked again = %q", b)
	}
}

func TestStreamChunksAreChunkSize(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mustWrite(t, filepath.Join(ws, "work/big"), randomBytes(2*ChunkSize+5), 0o644)
	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var sizes []int
	err = Stream(t.Context(), root, []Source{{Name: "big", Path: "work/big"}}, func(c *pb.FileArchiveChunk) error {
		sizes = append(sizes, len(c.Data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Header block, 2 chunks and 5 bytes of data padded to a block, two
	// zero blocks ending the archive: 2*ChunkSize+512+512+1024.
	if want := []int{ChunkSize, ChunkSize, 2048}; !slices.Equal(sizes, want) {
		t.Errorf("chunk sizes = %v, want %v", sizes, want)
	}
}

func TestSources(t *testing.T) {
	t.Parallel()
	srcs, err := Sources([]string{"hotbed/go.mod", "/var/log/../log/x.log", "hotbed/../hotbed/bin/"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Source{{"go.mod", "/work/hotbed/go.mod"}, {"x.log", "/var/log/x.log"}, {"bin", "/work/hotbed/bin"}}
	if !slices.Equal(srcs, want) {
		t.Errorf("Sources = %v, want %v", srcs, want)
	}
	// A relative path never climbs above /: it stays in the workspace.
	if srcs, err := Sources([]string{"../../etc/passwd"}); err != nil || srcs[0].Path != "/etc/passwd" {
		t.Errorf("Sources(../../etc/passwd) = %v, %v", srcs, err)
	}
	for _, bad := range [][]string{nil, {""}, {"/"}, {"/.."}, {"a/x", "b/x"}} {
		var ae *api.Error
		if _, err := Sources(bad); !errors.As(err, &ae) || ae.Code != api.CodeInvalidArgs {
			t.Errorf("Sources(%q) = %v, want InvalidArgs", bad, err)
		}
	}
}

func TestStreamMissingSourceSendsNothing(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	mustWrite(t, filepath.Join(ws, "work/here"), []byte("x"), 0o644)
	archive, _, err := stream(t, ws, "here", "missing")
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Code != api.CodeNotFound || ae.Message != "/work/missing: no such file or directory in the workspace" {
		t.Errorf("err = %v, want NotFound for /work/missing", err)
	}
	if len(archive) != 0 {
		t.Errorf("%d bytes sent before the missing source failed it", len(archive))
	}
}

// A symlink in the workspace is archived as a link, never followed: one
// pointing out of the root reads nothing outside it.
func TestStreamDoesNotFollowSymlinks(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret"), []byte("secret"), 0o644)
	if err := os.MkdirAll(filepath.Join(ws, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "work/out")); err != nil {
		t.Fatal(err)
	}
	archive, _, err := stream(t, ws, "out")
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(archive))
	var entries []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		entries = append(entries, string(h.Typeflag)+" "+h.Name+" -> "+h.Linkname)
	}
	if want := []string{string(tar.TypeSymlink) + " out -> " + outside}; !slices.Equal(entries, want) {
		t.Errorf("archive entries = %q, want %q", entries, want)
	}
	// Through it, as a path's middle, os.Root refuses to leave the root.
	if _, _, err := stream(t, ws, "out/secret"); err == nil {
		t.Errorf("streaming through a symlink out of the root succeeded")
	}
}

// tarOf is an archive of hdrs, each regular file's body its Linkname
// field's text (left out of the header).
func tarOf(t *testing.T, hdrs ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hdrs {
		body := ""
		if h.Typeflag == tar.TypeReg {
			body, h.Linkname = h.Linkname, ""
			h.Size = int64(len(body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Whatever an archive says, Unpack writes nothing outside its directory.
func TestUnpackStaysInItsDirectory(t *testing.T) {
	t.Parallel()
	for name, archive := range map[string][]tar.Header{
		"a name climbing out": {{Name: "../escaped", Typeflag: tar.TypeReg, Mode: 0o644, Linkname: "x"}},
		"an absolute name":    {{Name: "/tmp/escaped", Typeflag: tar.TypeReg, Mode: 0o644, Linkname: "x"}},
		"a file through a symlink": {
			{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "OUTSIDE"},
			{Name: "link/escaped", Typeflag: tar.TypeReg, Mode: 0o644, Linkname: "x"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			outside := filepath.Join(parent, "outside")
			if err := os.Mkdir(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(parent, "dst")
			if err := os.Mkdir(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			for i := range archive {
				if archive[i].Linkname == "OUTSIDE" {
					archive[i].Linkname = outside
				}
			}
			if _, err := Unpack(bytes.NewReader(tarOf(t, archive...)), dst); err == nil {
				t.Errorf("Unpack succeeded")
			}
			for _, p := range []string{filepath.Join(parent, "escaped"), filepath.Join(outside, "escaped"), "/tmp/escaped"} {
				if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s written: %v", p, err)
				}
			}
		})
	}
}

// A file replaces a symlink in its way rather than writing through it.
func TestUnpackReplacesSymlinkInTheWay(t *testing.T) {
	t.Parallel()
	dst := t.TempDir()
	mustWrite(t, filepath.Join(dst, "target"), []byte("keep"), 0o644)
	if err := os.Symlink("target", filepath.Join(dst, "f")); err != nil {
		t.Fatal(err)
	}
	if _, err := Unpack(bytes.NewReader(tarOf(t, tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: 0o644, Linkname: "new"})), dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "target")); string(b) != "keep" {
		t.Errorf("target = %q, written through the symlink", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "f")); string(b) != "new" {
		t.Errorf("f = %q, want new", b)
	}
}

// #18059: a worker reconnect can interrupt a download in the middle of a
// regular file. Earlier complete files stay, but no partial file is published.
func TestUnpackInterruptedFile(t *testing.T) {
	t.Parallel()
	archive := tarOf(t,
		tar.Header{Name: "done", Typeflag: tar.TypeReg, Mode: 0644, Linkname: "complete"},
		tar.Header{Name: "bin/runner", Typeflag: tar.TypeReg, Mode: 0755, Linkname: "replacement contents"})
	cut := bytes.Index(archive, []byte("replacement contents")) + len("replacement")
	lost := errors.New("worker reconnected")
	for _, test := range []string{"new", "replace"} {
		t.Run(test, func(t *testing.T) {
			dst := t.TempDir()
			bin := filepath.Join(dst, "bin")
			path := filepath.Join(bin, "runner")
			want := 0
			if test == "replace" {
				mustWrite(t, path, []byte("original"), 0755)
				want = 1
			}
			r := io.MultiReader(bytes.NewReader(archive[:cut]), iotest.ErrReader(lost))
			if _, err := Unpack(r, dst); !errors.Is(err, lost) {
				t.Fatalf("unpack error = %v, want reconnect", err)
			}
			if b, err := os.ReadFile(filepath.Join(dst, "done")); err != nil || string(b) != "complete" {
				t.Errorf("completed file = %q, %v", b, err)
			}
			if entries, err := os.ReadDir(bin); err != nil || len(entries) != want {
				t.Errorf("after interruption: entries %v, %v, want %d", entries, err, want)
			}
			if test == "replace" {
				if b, err := os.ReadFile(path); err != nil || string(b) != "original" {
					t.Errorf("original file = %q, %v", b, err)
				}
			}
		})
	}
}
