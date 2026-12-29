//go:build linux

package guestd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

func findMke2fs() string {
	for _, p := range []string{"/sbin/mke2fs", "/usr/sbin/mke2fs", "/sbin/mkfs.ext4", "/usr/sbin/mkfs.ext4"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("mke2fs"); err == nil {
		return p
	}
	return "mkfs.ext4"
}

func applyAttachedRootfsDelta(ctx context.Context, hdr *guestdv1.ApplyRootfsDeltaHeader, tarReader io.Reader) (resp *guestdv1.ApplyRootfsDeltaResponse, err error) {
	dev, err := diskDevice("/sys/block", hdr.GetDiskTag())
	if err != nil {
		return nil, err
	}
	if hdr.GetFormatExt4() {
		mkfs := findMke2fs()
		cmd := exec.CommandContext(ctx, mkfs, "-t", "ext4", "-b", "4096", "-q", "-F", "-O", "^has_journal,^inline_data", "-E", "lazy_itable_init=0,nodiscard", dev)
		if out, mErr := cmd.CombinedOutput(); mErr != nil {
			return nil, fmt.Errorf("format ext4 %s: %w (%s)", dev, mErr, strings.TrimSpace(string(out)))
		}
	}

	dir, err := os.MkdirTemp("", "rootfs-delta-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.Remove(dir)) }()

	at := filepath.Join(dir, "mnt")
	if err := os.Mkdir(at, 0o700); err != nil {
		return nil, err
	}
	if err := unix.Mount(dev, at, "ext4", unix.MS_NOATIME, ""); err != nil {
		_ = os.Remove(at)
		return nil, fmt.Errorf("mount ext4 %s: %w", dev, err)
	}
	defer func() {
		if uerr := unix.Unmount(at, 0); uerr != nil {
			err = errors.Join(err, fmt.Errorf("unmount %s: %w", dev, uerr))
			return
		}
		err = errors.Join(err, os.Remove(at))
	}()

	resp, err = applyRootfsDeltaToDir(at, hdr.GetDeletePaths(), tarReader)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(at)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := unix.Syncfs(int(f.Fd())); err != nil {
		return nil, fmt.Errorf("syncfs %s: %w", dev, err)
	}
	return resp, nil
}
