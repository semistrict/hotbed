package kept

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// BinDir is where hotbed-keep is in a VM and in a rootfs, on the PATH of
// every command there: apart from the workspace's own tools, which its disk
// holds, as it is the worker's.
const BinDir = "/run/hotbed/bin"

// Install puts hotbed-keep in dir: a link to exe, a binary that is it when
// run by that name (ExitIfInvoked).
func Install(dir, exe string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("install %s: %w", Name, err)
	}
	tmp, err := os.MkdirTemp(dir, "."+Name+"-")
	if err != nil {
		return fmt.Errorf("install %s: %w", Name, err)
	}
	link := filepath.Join(tmp, Name)
	err = os.Symlink(exe, link)
	if err == nil {
		err = os.Rename(link, filepath.Join(dir, Name))
	}
	if err = errors.Join(err, os.RemoveAll(tmp)); err != nil {
		return fmt.Errorf("install %s: %w", Name, err)
	}
	return nil
}

// In says whether the program exe holds is hotbed-keep when run by that name:
// one from before it would do what it does by any other.
func In(exe []byte) bool {
	return bytes.Contains(exe, []byte(usage))
}
