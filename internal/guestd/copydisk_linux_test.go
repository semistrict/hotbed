package guestd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDiskDevice(t *testing.T) {
	sys := t.TempDir()
	for dev, tag := range map[string]string{"vext0": "root\n", "vext1": "to\n", "vext2": "from\n"} {
		if err := os.MkdirAll(filepath.Join(sys, dev), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sys, dev, "tag"), []byte(tag), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for tag, want := range map[string]string{"from": "/dev/vext2", "to": "/dev/vext1"} {
		if got, err := diskDevice(sys, tag); err != nil || got != want {
			t.Errorf("diskDevice(%q) = %q, %v, want %q", tag, got, err, want)
		}
	}
	for _, tag := range []string{"", "root", "other"} {
		if got, err := diskDevice(sys, tag); err == nil {
			t.Errorf("diskDevice(%q) = %q, want an error", tag, got)
		}
	}
}

func TestRootFilesystem(t *testing.T) {
	for _, c := range []struct{ mounts, fstype, dax string }{
		{"rootfs / rootfs rw 0 0\n/dev/vext0 / xfs rw,relatime,dax=always,inode64 0 0\nproc /proc proc rw 0 0\n", "xfs", "dax=always"},
		{"/dev/vext0 / ext4 rw,relatime 0 0\n/dev/sda1 /mnt xfs rw,dax=always 0 0\n", "ext4", ""},
	} {
		if fstype, dax, err := rootFilesystem(c.mounts); err != nil || fstype != c.fstype || dax != c.dax {
			t.Errorf("rootFilesystem(%q) = %q, %q, %v", c.mounts, fstype, dax, err)
		}
	}
	if _, _, err := rootFilesystem("overlay / overlay rw 0 0\n"); err == nil {
		t.Error("took an overlay for a disk's filesystem")
	}
}

// copyDisk mounts what is unmounted and leaves it so, with what it wrote on
// the device, whether it copies or fails.
func TestCopyDisk(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mounts filesystems: needs root")
	}
	sh := func(script string, args ...string) {
		t.Helper()
		if out, err := exec.Command("bash", append([]string{"-euc", script, "bash"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
	}
	for _, fstype := range []string{"xfs", "ext4"} {
		t.Run(fstype, func(t *testing.T) {
			d := t.TempDir()
			t.Setenv("TMPDIR", d)
			from, to := filepath.Join(d, "loop-from"), filepath.Join(d, "loop-to")
			t.Cleanup(func() { exec.Command("losetup", "-d", from, to).Run() })
			sh(`cd "$1"; truncate -s 512M a; mkfs.$2 -q a; mkdir m; mount -o loop a m; echo old > m/f; umount m; cp --sparse=always a b
mount -o loop a m; echo new > m/f; mkdir m/d; umount m
ln -s "$(losetup --show -f a)" loop-from; ln -s "$(losetup --show -f b)" loop-to`, d, fstype)
			st, err := copyDisk(t.Context(), from, to, fstype, "")
			if err != nil {
				t.Fatal(err)
			}
			if st.Changed == 0 || st.Written != 4 {
				t.Errorf("copied %+v", st)
			}
			sh(`cd "$1"; ! grep "$1" /proc/mounts; mount -o ro loop-to m; test "$(cat m/f)" = new; test -d m/d; umount m`, d)

			if _, err := copyDisk(t.Context(), from, from, fstype, ""); err == nil {
				t.Error("copied a disk to itself")
			}
			sh(`! grep "$1" /proc/mounts; test -z "$(ls -d "$1"/copy-disk-* 2>/dev/null)"`, d)
		})
	}
}
