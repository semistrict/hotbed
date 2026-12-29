//go:build linux

package vm

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const minExt4ImageBytes = 300 << 20

// BuildGuestXFSImage creates a sparse DAX-compatible ext4 disk image of size
// diskBytes at imgPath and populates it by extracting tarPath through a
// loopback ext4 mount inside a private mount namespace. Requires root
// privileges (hotbed-worker runs as root while machined.service runs
// unprivileged as User=cladefsd, so populating the ext4 image here preserves
// full POSIX fidelity — hard links, xattrs/security.capability, suid bits,
// and device nodes — before handing the sparse raw image to
// Cladefsd.ImportImage with IMPORT_FILESYSTEM_RAW).
func BuildGuestXFSImage(ctx context.Context, tarPath, imgPath string, diskBytes uint64) (retErr error) {
	align := uint64(max(os.Getpagesize(), 4096))
	if diskBytes < minExt4ImageBytes {
		return fmt.Errorf("ext4 disk image size %d is below minimum %d bytes", diskBytes, minExt4ImageBytes)
	}
	if diskBytes%align != 0 {
		return fmt.Errorf("ext4 disk image size %d is not a multiple of %d bytes", diskBytes, align)
	}
	mkfsExt4, err := findHostTool("mke2fs")
	if err != nil {
		return fmt.Errorf("find mke2fs (install e2fsprogs): %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(imgPath), 0o755); err != nil {
		return fmt.Errorf("create parent dir for %s: %w", imgPath, err)
	}
	f, err := os.OpenFile(imgPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create sparse ext4 image %s: %w", imgPath, err)
	}
	defer func() {
		if retErr != nil {
			_ = os.Remove(imgPath)
		}
	}()
	if err := f.Truncate(int64(diskBytes)); err != nil {
		_ = f.Close()
		return fmt.Errorf("size sparse ext4 image %s to %d bytes: %w", imgPath, diskBytes, err)
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod sparse ext4 image %s: %w", imgPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close sparse ext4 image %s: %w", imgPath, err)
	}

	// Match cladefs's ext4_layout::mke2fs_args: 4 KiB blocks, no inline_data
	// (required for DAX), 16384-group flex_bg, packed metadata, no lazy init,
	// 16 KiB/inode, and a 64 MiB journal cap on disks >= 1 GiB.
	mkfsArgs := []string{
		"-t", "ext4",
		"-b", "4096",
		"-O", "^inline_data",
		"-G", "16384",
		"-E", "lazy_itable_init=0,lazy_journal_init=0,nodiscard,packed_meta_blocks=1",
		"-i", "16384",
	}
	if diskBytes >= 1<<30 {
		mkfsArgs = append(mkfsArgs, "-J", "size=64")
	}
	mkfsArgs = append(mkfsArgs, "-q", "-F", imgPath)
	var mkfsOut bytes.Buffer
	mkfsCmd := exec.CommandContext(ctx, mkfsExt4, mkfsArgs...)
	mkfsCmd.Stdout = &mkfsOut
	mkfsCmd.Stderr = &mkfsOut
	if err := mkfsCmd.Run(); err != nil {
		return fmt.Errorf("mke2fs %s: %w: %s", imgPath, err, strings.TrimSpace(mkfsOut.String()))
	}

	mntDir, err := os.MkdirTemp(filepath.Dir(imgPath), ".ext4-mnt-*")
	if err != nil {
		return fmt.Errorf("create temporary ext4 mountpoint: %w", err)
	}
	defer os.RemoveAll(mntDir)

	// Run mount + tar extraction + checked umount inside a private mount
	// namespace so the temporary loopback mount is invisible to the host and
	// auto-detaches (LO_FLAGS_AUTOCLEAR) even if killed mid-extract.
	const script = `
set -eu
mount --make-rprivate /
mount -t ext4 -o loop,nodev,nosuid,noexec "$1" "$2"
cleanup() { umount "$2" 2>/dev/null || true; }
trap cleanup EXIT
tar --numeric-owner --xattrs --xattrs-include='*' --same-permissions -xf "$3" -C "$2"
trap - EXIT
umount "$2"
`
	var mountOut bytes.Buffer
	mountCmd := exec.CommandContext(ctx, "unshare", "--mount", "--", "sh", "-c", script, "hotbed-ext4-import", imgPath, mntDir, tarPath)
	mountCmd.Stdout = &mountOut
	mountCmd.Stderr = &mountOut
	if err := mountCmd.Run(); err != nil {
		return fmt.Errorf("populate ext4 image %s from %s: %w: %s", imgPath, tarPath, err, strings.TrimSpace(mountOut.String()))
	}
	if err := os.Chmod(imgPath, 0o644); err != nil {
		return fmt.Errorf("chmod populated ext4 image %s: %w", imgPath, err)
	}
	return nil
}

// FormatEmptyExt4Image creates an empty, DAX-compatible sparse ext4 disk image
// of size diskBytes at imgPath using host mke2fs without -d (works on any
// e2fsprogs version, including Ubuntu 24.04's 1.47.0) and without loopback
// mounts (#20816).
func FormatEmptyExt4Image(ctx context.Context, imgPath string, diskBytes uint64) (retErr error) {
	align := uint64(max(os.Getpagesize(), 4096))
	if diskBytes < 16<<20 {
		return fmt.Errorf("empty ext4 image size %d is below minimum %d bytes", diskBytes, 16<<20)
	}
	if diskBytes%align != 0 {
		return fmt.Errorf("empty ext4 image size %d is not a multiple of %d bytes", diskBytes, align)
	}
	mkfsExt4, err := findHostTool("mke2fs")
	if err != nil {
		return fmt.Errorf("find mke2fs (install e2fsprogs): %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(imgPath), 0o755); err != nil {
		return fmt.Errorf("create parent dir for %s: %w", imgPath, err)
	}
	f, err := os.OpenFile(imgPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create sparse ext4 image %s: %w", imgPath, err)
	}
	defer func() {
		if retErr != nil {
			_ = os.Remove(imgPath)
		}
	}()
	if err := f.Truncate(int64(diskBytes)); err != nil {
		_ = f.Close()
		return fmt.Errorf("size sparse ext4 image %s to %d bytes: %w", imgPath, diskBytes, err)
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod sparse ext4 image %s: %w", imgPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close sparse ext4 image %s: %w", imgPath, err)
	}
	mkfsArgs := []string{
		"-t", "ext4",
		"-b", "4096",
		"-O", "^has_journal,^inline_data",
		"-E", "lazy_itable_init=0,nodiscard",
		"-q", "-F", imgPath,
	}
	var mkfsOut bytes.Buffer
	mkfsCmd := exec.CommandContext(ctx, mkfsExt4, mkfsArgs...)
	mkfsCmd.Stdout = &mkfsOut
	mkfsCmd.Stderr = &mkfsOut
	if err := mkfsCmd.Run(); err != nil {
		return fmt.Errorf("mke2fs %s: %w: %s", imgPath, err, strings.TrimSpace(mkfsOut.String()))
	}
	if err := os.Chmod(imgPath, 0o644); err != nil {
		return fmt.Errorf("chmod formatted ext4 image %s: %w", imgPath, err)
	}
	return nil
}

func findHostTool(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, dir := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
		cand := filepath.Join(dir, name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	return "", fmt.Errorf("%s not found in PATH or standard system dirs", name)
}
