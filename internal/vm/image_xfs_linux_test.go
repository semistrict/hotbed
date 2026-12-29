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

func TestBuildGuestXFSImageRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for loopback ext4 mount")
	}
	if _, err := findHostTool("mke2fs"); err != nil {
		t.Skipf("mke2fs not installed: %v", err)
	}

	dir := t.TempDir()
	tarPath := filepath.Join(dir, "root.tar")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	body := []byte("hello-ext4-hardlink\n")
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

	imgPath := filepath.Join(dir, "root.ext4")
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
mount -t ext4 -o ro,loop "$1" "$2"
trap 'umount "$2" 2>/dev/null || true' EXIT
test "$(cat "$2/etc/hardlink")" = "hello-ext4-hardlink"
test "$(stat -c %i "$2/etc/original")" = "$(stat -c %i "$2/etc/hardlink")"
`, "verify-ext4", imgPath, mnt).CombinedOutput()
	if err != nil {
		t.Fatalf("verify populated ext4 image: %v\n%s", err, out)
	}
}

func TestFormatEmptyExt4Image(t *testing.T) {
	if _, err := findHostTool("mke2fs"); err != nil {
		t.Skipf("mke2fs not installed: %v", err)
	}

	dir := t.TempDir()
	imgPath := filepath.Join(dir, "empty.ext4")

	// Reject undersized and unaligned sizes before touching disk.
	if err := FormatEmptyExt4Image(t.Context(), imgPath, 4<<20); err == nil {
		t.Fatal("expected error for size below 16 MiB")
	}
	if err := FormatEmptyExt4Image(t.Context(), imgPath, (64<<20)+1); err == nil {
		t.Fatal("expected error for unaligned size")
	}
	if _, err := os.Stat(imgPath); !os.IsNotExist(err) {
		t.Fatalf("failed calls should not leave image behind: err=%v", err)
	}

	const diskBytes = 64 << 20
	if err := FormatEmptyExt4Image(t.Context(), imgPath, diskBytes); err != nil {
		t.Fatalf("FormatEmptyExt4Image: %v", err)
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

	// Verify ext4 superblock magic (0xEF53 little-endian at offset 1024+0x38).
	f, err := os.Open(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var magic [2]byte
	if _, err := f.ReadAt(magic[:], 1024+0x38); err != nil {
		t.Fatalf("read ext4 superblock magic: %v", err)
	}
	if magic[0] != 0x53 || magic[1] != 0xef {
		t.Fatalf("ext4 superblock magic = %x, want 53ef", magic)
	}
}
