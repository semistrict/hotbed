//go:build !linux

package reapi

import (
	"context"
	"fmt"
)

func erofsOSCanMount() bool { return false }

func erofsOSHasMkfs() bool { return false }

func erofsOSBuildImage(context.Context, string, string) error {
	return fmt.Errorf("%w: EROFS host mounts require Linux", ErrSubtreeMountUnavailable)
}

func erofsOSMount(string, string) error {
	return fmt.Errorf("%w: EROFS host mounts require Linux", ErrSubtreeMountUnavailable)
}

func erofsOSUnmount(string, bool) error { return nil }
