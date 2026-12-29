//go:build !linux

package vm

import (
	"context"
	"fmt"
	"runtime"
)

// BuildGuestXFSImage formats a sparse ext4 image on Linux; non-Linux hosts
// cannot loopback-mount ext4.
func BuildGuestXFSImage(context.Context, string, string, uint64) error {
	return fmt.Errorf("formatting ext4 disk images requires Linux (current OS: %s)", runtime.GOOS)
}

// FormatEmptyExt4Image formats an empty sparse ext4 image on Linux.
func FormatEmptyExt4Image(context.Context, string, uint64) error {
	return fmt.Errorf("formatting empty ext4 disk images requires Linux (current OS: %s)", runtime.GOOS)
}
