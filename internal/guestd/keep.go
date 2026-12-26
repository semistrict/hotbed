package guestd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/kept"
)

// ProfilePath is where a guest has ProfileScript.
const ProfilePath = "/etc/profile.d/hotbed-path.sh"

// ProfileScript keeps the workspace's tools and hotbed-keep on the PATH of
// login shells, whose /etc/profile resets it.
const ProfileScript = `# Managed by hotbed-guestd: preserve workspace tool directories in login shells (bash -lc, sh -lc).
case ":$PATH:" in
  *:/work/.hotbed/bin:*) ;;
  *) export PATH="/work/.hotbed/bin:/work/.hotbed/cargo/bin:/work/.hotbed/go/bin:/usr/lib/ccache:$PATH" ;;
esac
case ":$PATH:" in
  *:` + kept.BinDir + `:*) ;;
  *) export PATH="$PATH:` + kept.BinDir + `" ;;
esac
`

// ErrNoKeep is InstallKeep's for a hotbed-guestd from before hotbed-keep.
var ErrNoKeep = errors.New("this hotbed-guestd has no hotbed-keep in it")

// hasKeep says whether hotbed-keep is on the PATH of the guest's commands.
func (s *Server) hasKeep() bool {
	// The guest's /run, when it is one.
	bin, err := filepath.Rel("/run", kept.BinDir)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(s.runDir, bin, kept.Name))
	return err == nil
}

// InstallKeep puts hotbed-keep into a guest that booted from a hotbed-guestd
// without one (HealthResponse.hotbed_keep): guestd is a newer one, which is
// hotbed-keep when run by that name. The guest's commands have either all of
// it or none.
func (c *Client) InstallKeep(ctx context.Context, guestd []byte) (err error) {
	if !kept.In(guestd) {
		return ErrNoKeep
	}
	// A directory of its own: one an earlier worker put there may be running.
	dir := "/run/hotbed/keep-" + rand.Text()
	bin := dir + "/" + kept.Name
	defer func() {
		if err != nil {
			_, derr := c.DeleteFile(context.WithoutCancel(ctx), &guestdv1.DeleteFileRequest{Path: dir, Recursive: true, Force: true})
			err = errors.Join(err, derr)
		}
	}()
	put := func(path string, data []byte, mode uint32, more bool) error {
		_, err := c.PutFile(ctx, &guestdv1.PutFileRequest{Path: path, Data: data, Mode: mode, MkdirParents: true, Append: more})
		if err != nil {
			return fmt.Errorf("install %s in the guest: %w", kept.Name, err)
		}
		return nil
	}
	for off := 0; off < len(guestd); off += maxPutFileBytes {
		if err := put(bin, guestd[off:min(off+maxPutFileBytes, len(guestd))], 0o755, off > 0); err != nil {
			return err
		}
	}
	if err := put(ProfilePath, []byte(ProfileScript), 0o644, false); err != nil {
		return err
	}
	// Last, and at once: from here on it is on their PATH.
	return put(kept.BinDir+"/"+kept.Name, fmt.Appendf(nil, "#!/bin/sh\nexec %s \"$@\"\n", bin), 0o755, false)
}
