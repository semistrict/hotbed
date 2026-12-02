//go:build !linux

package vm

import (
	"context"
	"fmt"
	"runtime"
)

// BuildGuestXFSImage formats a sparse XFS image on Linux; non-Linux hosts
// cannot loopback-mount XFS.
func BuildGuestXFSImage(context.Context, string, string, uint64) error {
	return fmt.Errorf("formatting XFS disk images requires Linux (current OS: %s)", runtime.GOOS)
}
