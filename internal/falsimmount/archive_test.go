package falsimmount

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPortableMountPaths(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "/abs"}, {Name: "../escape"}, {Name: "inside/../file"}, {Name: "device", Typeflag: tar.TypeChar},
		{Name: "link", Typeflag: tar.TypeLink, Linkname: "tool"},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/host"},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
	} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := Unpack(&b, nil); err == nil {
			t.Fatalf("accepted %+v", h)
		}
	}
	dir := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "external")); err != nil {
		t.Fatal(err)
	}
	if err := Pack(dir, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted external link")
	}
}
