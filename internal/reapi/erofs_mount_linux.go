//go:build linux

package reapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func erofsOSCanMount() bool {
	return os.Geteuid() == 0
}

func erofsOSHasMkfs() bool {
	_, err := exec.LookPath("mkfs.erofs")
	return err == nil
}

func erofsOSBuildImage(ctx context.Context, srcDir, imgPath string) error {
	mkfs, err := exec.LookPath("mkfs.erofs")
	if err != nil {
		return fmt.Errorf("%w: mkfs.erofs not found in PATH", ErrSubtreeMountUnavailable)
	}
	// Deterministic EROFS image: fixed epoch timestamp, root ownership, fixed
	// UUID, uncompressed (cladefsd compresses 1 MiB parts with zstd on R2 and
	// over peers, while uncompressed EROFS gives direct page-aligned kernel
	// reads into the shared host page cache).
	cmd := exec.CommandContext(ctx, mkfs,
		"-T", "0",
		"--all-root",
		"-U", "00000000-0000-0000-0000-000000000000",
		imgPath,
		srcDir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mkfs.erofs %s: %w: %s", imgPath, err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(imgPath, 0o644); err != nil {
		return fmt.Errorf("chmod erofs image %s: %w", imgPath, err)
	}
	return nil
}

func erofsOSMount(device, mountPoint string) error {
	const flags = unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV
	err := unix.Mount(device, mountPoint, "erofs", flags, "")
	if errors.Is(err, syscall.ENODEV) {
		// Best-effort load the erofs kernel module if not built-in.
		if mp, lerr := exec.LookPath("modprobe"); lerr == nil {
			_ = exec.Command(mp, "erofs").Run()
			err = unix.Mount(device, mountPoint, "erofs", flags, "")
		}
		if errors.Is(err, syscall.ENODEV) {
			return fmt.Errorf("%w: kernel lacks erofs filesystem support", ErrSubtreeMountUnavailable)
		}
	}
	if err != nil {
		return fmt.Errorf("mount erofs %s at %s: %w", device, mountPoint, err)
	}
	return nil
}

func erofsOSUnmount(mountPoint string, force bool) error {
	err := unix.Unmount(mountPoint, 0)
	if err == nil || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if force {
		if derr := unix.Unmount(mountPoint, unix.MNT_DETACH); derr == nil || errors.Is(derr, syscall.EINVAL) || errors.Is(derr, syscall.ENOENT) {
			return nil
		}
	}
	return fmt.Errorf("unmount erofs %s: %w", mountPoint, err)
}
