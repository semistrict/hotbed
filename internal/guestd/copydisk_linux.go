package guestd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/disksync"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

// copyAttachedDisk makes one disk attached to this VM hold what another does.
// Both are forks of what the VM's root is one of too, so are of its filesystem
// and mounted as it is.
func copyAttachedDisk(ctx context.Context, req *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
	from, err := diskDevice("/sys/block", req.GetFrom())
	if err != nil {
		return nil, err
	}
	to, err := diskDevice("/sys/block", req.GetTo())
	if err != nil {
		return nil, err
	}
	mounts, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return nil, err
	}
	fstype, dax, err := rootFilesystem(string(mounts))
	if err != nil {
		return nil, err
	}
	st, err := copyDisk(ctx, from, to, fstype, dax)
	if err != nil {
		return nil, fmt.Errorf("copy disk %s to %s: %w", req.GetFrom(), req.GetTo(), err)
	}
	return &guestdv1.CopyDiskResponse{
		Inodes: st.Inodes, Changed: st.Changed, Removed: st.Removed, BytesRead: st.Read, BytesWritten: st.Written,
	}, nil
}

// diskDevice is the device of the disk attached with tag, by its entry in
// sysBlock.
func diskDevice(sysBlock, tag string) (string, error) {
	if tag == "" || tag == "root" {
		return "", api.Errorf(api.CodeInvalidArgs, "%q names no disk beside the VM's root", tag)
	}
	tags, err := filepath.Glob(filepath.Join(sysBlock, "vext*", "tag"))
	if err != nil {
		return "", err
	}
	for _, f := range tags {
		got, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(string(got)) == tag {
			return filepath.Join("/dev", filepath.Base(filepath.Dir(f))), nil
		}
	}
	return "", api.Errorf(api.CodeInvalidArgs, "no disk is attached with the tag %q", tag)
}

// rootFilesystem is the type of the root filesystem in mounts (/proc/mounts),
// and the option it is mounted with for DAX, if any.
func rootFilesystem(mounts string) (fstype, dax string, err error) {
	for line := range strings.Lines(mounts) {
		// Of several mounts at / the last is the one seen.
		if f := strings.Fields(line); len(f) >= 4 && f[1] == "/" {
			fstype, dax = f[2], ""
			for o := range strings.SplitSeq(f[3], ",") {
				if o == "dax" || strings.HasPrefix(o, "dax=") {
					dax = o
				}
			}
		}
	}
	if fstype != "xfs" && fstype != "ext4" {
		return "", "", fmt.Errorf("the root filesystem is %q, not xfs or ext4", fstype)
	}
	return fstype, dax, nil
}

// copyDisk makes the filesystem on the device to hold what the one on from
// does, neither being mounted before or after.
func copyDisk(ctx context.Context, from, to, fstype, options string) (st disksync.Stats, err error) {
	if fstype == "xfs" {
		// Forks have their origin's UUID, of which XFS mounts one only.
		options = strings.TrimPrefix(options+",nouuid", ",")
	}
	dir, err := os.MkdirTemp("", "copy-disk-")
	if err != nil {
		return st, err
	}
	// Not RemoveAll: a disk still mounted there would lose what it holds.
	defer func() { err = errors.Join(err, os.Remove(dir)) }()
	mount := func(dev, name string, flags uintptr) (string, func(), error) {
		at := filepath.Join(dir, name)
		if err := os.Mkdir(at, 0o700); err != nil {
			return "", nil, err
		}
		if merr := unix.Mount(dev, at, fstype, flags, options); merr != nil {
			return "", nil, errors.Join(fmt.Errorf("mount %s: %w", dev, merr), os.Remove(at))
		}
		return at, func() {
			if uerr := unix.Unmount(at, 0); uerr != nil {
				err = errors.Join(err, fmt.Errorf("unmount %s: %w", dev, uerr))
				return
			}
			err = errors.Join(err, os.Remove(at))
		}, nil
	}
	src, unmountSrc, err := mount(from, "from", unix.MS_RDONLY|unix.MS_NOATIME)
	if err != nil {
		return st, err
	}
	defer unmountSrc()
	dst, unmountDst, err := mount(to, "to", unix.MS_NOATIME)
	if err != nil {
		return st, err
	}
	defer unmountDst()
	if st, err = disksync.Sync(ctx, src, dst); err != nil {
		return st, err
	}
	// Unmounting reports no error of writing back what is left.
	f, err := os.Open(dst)
	if err != nil {
		return st, err
	}
	defer f.Close()
	if err := unix.Syncfs(int(f.Fd())); err != nil {
		return st, fmt.Errorf("sync %s: %w", to, err)
	}
	return st, nil
}
