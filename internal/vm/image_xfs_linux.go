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
	"sync"
)

const minXFSImageBytes = 300 << 20

var (
	xfsMFlagMu    sync.Mutex
	xfsMFlagCache = map[string]string{}
)

// BuildGuestXFSImage creates a sparse DAX-compatible XFS disk image of size
// diskBytes at imgPath and populates it by extracting tarPath through a
// loopback XFS mount inside a private mount namespace. Requires root
// privileges (hotbed-worker runs as root while machined.service runs
// unprivileged as User=cladefsd, so populating the XFS image here preserves
// full POSIX fidelity — hard links, xattrs/security.capability, suid bits,
// and device nodes — before handing the sparse raw image to
// Cladefsd.ImportImage with IMPORT_FILESYSTEM_RAW).
func BuildGuestXFSImage(ctx context.Context, tarPath, imgPath string, diskBytes uint64) (retErr error) {
	align := uint64(max(os.Getpagesize(), 4096))
	if diskBytes < minXFSImageBytes {
		return fmt.Errorf("XFS disk image size %d is below minimum %d bytes", diskBytes, minXFSImageBytes)
	}
	if diskBytes%align != 0 {
		return fmt.Errorf("XFS disk image size %d is not a multiple of %d bytes", diskBytes, align)
	}
	mkfsXFS, err := findHostTool("mkfs.xfs")
	if err != nil {
		return fmt.Errorf("find mkfs.xfs (install xfsprogs): %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(imgPath), 0o755); err != nil {
		return fmt.Errorf("create parent dir for %s: %w", imgPath, err)
	}
	f, err := os.OpenFile(imgPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create sparse XFS image %s: %w", imgPath, err)
	}
	defer func() {
		if retErr != nil {
			_ = os.Remove(imgPath)
		}
	}()
	if err := f.Truncate(int64(diskBytes)); err != nil {
		_ = f.Close()
		return fmt.Errorf("size sparse XFS image %s to %d bytes: %w", imgPath, diskBytes, err)
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod sparse XFS image %s: %w", imgPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close sparse XFS image %s: %w", imgPath, err)
	}

	mFlag := xfsMkfsMFlag(ctx, mkfsXFS)
	var mkfsOut bytes.Buffer
	mkfsCmd := exec.CommandContext(ctx, mkfsXFS, "-q", "-b", "size=4096", "-m", mFlag, imgPath)
	mkfsCmd.Stdout = &mkfsOut
	mkfsCmd.Stderr = &mkfsOut
	if err := mkfsCmd.Run(); err != nil {
		return fmt.Errorf("mkfs.xfs -b size=4096 -m %s %s: %w: %s", mFlag, imgPath, err, strings.TrimSpace(mkfsOut.String()))
	}

	mntDir, err := os.MkdirTemp(filepath.Dir(imgPath), ".xfs-mnt-*")
	if err != nil {
		return fmt.Errorf("create temporary XFS mountpoint: %w", err)
	}
	defer os.RemoveAll(mntDir)

	// Run mount + tar extraction + checked umount inside a private mount
	// namespace so the temporary loopback mount is invisible to the host and
	// auto-detaches (LO_FLAGS_AUTOCLEAR) even if killed mid-extract.
	const script = `
set -eu
mount --make-rprivate /
mount -t xfs -o loop,nouuid,nodev,nosuid,noexec "$1" "$2"
cleanup() { umount "$2" 2>/dev/null || true; }
trap cleanup EXIT
tar --numeric-owner --xattrs --xattrs-include='*' --same-permissions -xf "$3" -C "$2"
trap - EXIT
umount "$2"
`
	var mountOut bytes.Buffer
	mountCmd := exec.CommandContext(ctx, "unshare", "--mount", "--", "sh", "-c", script, "hotbed-xfs-import", imgPath, mntDir, tarPath)
	mountCmd.Stdout = &mountOut
	mountCmd.Stderr = &mountOut
	if err := mountCmd.Run(); err != nil {
		return fmt.Errorf("populate XFS image %s from %s: %w: %s", imgPath, tarPath, err, strings.TrimSpace(mountOut.String()))
	}
	if err := os.Chmod(imgPath, 0o644); err != nil {
		return fmt.Errorf("chmod populated XFS image %s: %w", imgPath, err)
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

// xfsMkfsMFlag mirrors cladefs's disk importer: always disables reflink (required
// for DAX) and disables metadir when supported by xfsprogs >= 6.13 so older
// guest kernels can mount the resulting XFS filesystem cleanly.
func xfsMkfsMFlag(ctx context.Context, mkfsXFS string) string {
	xfsMFlagMu.Lock()
	if cached, ok := xfsMFlagCache[mkfsXFS]; ok {
		xfsMFlagMu.Unlock()
		return cached
	}
	xfsMFlagMu.Unlock()

	out, _ := exec.CommandContext(ctx, mkfsXFS, "-m", "reflink=0,metadir=0").CombinedOutput()
	flag := parseXFSMkfsMFlagProbe(string(out))

	xfsMFlagMu.Lock()
	xfsMFlagCache[mkfsXFS] = flag
	xfsMFlagMu.Unlock()
	return flag
}

func parseXFSMkfsMFlagProbe(stderr string) string {
	if !strings.Contains(stderr, "unknown option") &&
		(strings.Contains(stderr, "metadir=0|1") || strings.Contains(stderr, "No device name specified")) {
		return "reflink=0,metadir=0"
	}
	return "reflink=0"
}
