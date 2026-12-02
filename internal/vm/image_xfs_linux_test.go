//go:build linux

package vm

import (
	"archive/tar"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestParseXFSMkfsMFlagProbe(t *testing.T) {
	if got := parseXFSMkfsMFlagProbe("No device name specified\n"); got != "reflink=0,metadir=0" {
		t.Fatalf("got %q, want reflink=0,metadir=0", got)
	}
	if got := parseXFSMkfsMFlagProbe("unknown option -m metadir=0\n"); got != "reflink=0" {
		t.Fatalf("got %q, want reflink=0", got)
	}
}

func TestBuildGuestXFSImageRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for loopback XFS mount")
	}
	if _, err := findHostTool("mkfs.xfs"); err != nil {
		t.Skipf("mkfs.xfs not installed: %v", err)
	}

	dir := t.TempDir()
	tarPath := filepath.Join(dir, "root.tar")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	body := []byte("hello-xfs-hardlink\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: "etc", Typeflag: tar.TypeDir, Mode: 0o755,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: "etc/original", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)),
		PAXRecords: map[string]string{"SCHILY.xattr.user.hotbed": "ok"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: "etc/hardlink", Typeflag: tar.TypeLink, Linkname: "etc/original",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	imgPath := filepath.Join(dir, "root.xfs")
	const diskBytes = 512 << 20
	if err := BuildGuestXFSImage(t.Context(), tarPath, imgPath, diskBytes); err != nil {
		t.Fatalf("BuildGuestXFSImage: %v", err)
	}
	info, err := os.Stat(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != diskBytes {
		t.Fatalf("image size = %d, want %d", info.Size(), diskBytes)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("image perm = %o, want 0644 (readable by cladefsd)", info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		allocated := st.Blocks * 512
		if allocated >= diskBytes/2 {
			t.Fatalf("image is not sparse: allocated=%d bytes of %d", allocated, diskBytes)
		}
	}

	// Verify the hardlink and contents round-trip via a read-only loopback mount.
	mnt := t.TempDir()
	out, err := exec.CommandContext(t.Context(), "unshare", "--mount", "--", "sh", "-ec", `
mount --make-rprivate /
mount -t xfs -o ro,loop,nouuid "$1" "$2"
trap 'umount "$2" 2>/dev/null || true' EXIT
test "$(cat "$2/etc/hardlink")" = "hello-xfs-hardlink"
test "$(stat -c %i "$2/etc/original")" = "$(stat -c %i "$2/etc/hardlink")"
`, "verify-xfs", imgPath, mnt).CombinedOutput()
	if err != nil {
		t.Fatalf("verify populated XFS image: %v\n%s", err, out)
	}
}
