package macworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Release is a cladefs release's machined for macOS on Apple silicon: what
// the daemon runs. A new one is pinned here, by SHA-256, as cladefs
// publishes it (locally to R2 or via its release workflow).
type Release struct {
	// Tag is the release's (cladefs-<sha8>).
	Tag string
	// Machined and Helper are machined and machined-vm, the helper process
	// each machine's VM runs in: machined runs the one beside it.
	Machined, Helper Asset
	// Kernel is the arm64 Linux guest kernel built from the same cladefs
	// release as Machined. Optional for tests; when set, Ensure places it
	// under p.Images so machined can resolve it as a relative image path
	// and the worker boots with a kernel that matches machined's wire/DAX
	// contract even before or after cluster vm.kernels[arm64] moves.
	Kernel Asset
}

// Asset is one file of a release.
type Asset struct {
	Name   string
	SHA256 string
}

// URL is where a's file of r downloads from on GitHub Releases (fallback when
// the controller does not serve the release from R2).
func (r Release) URL(a Asset) string {
	return "https://github.com/semistrict/cladefs/releases/download/" + r.Tag + "/" + a.Name
}

// ControllerURL is where a controller serving BUILDS_BUCKET hosts a's file of r.
func (r Release) ControllerURL(base string, a Asset) string {
	return strings.TrimRight(base, "/") + "/artifacts/cladefs/" + r.Tag + "/" + a.Name
}

// KernelPath is where Ensure places r.Kernel under p.Images, or "" when r
// does not pin a kernel.
func (r Release) KernelPath(p Paths) string {
	if r.Kernel.Name == "" {
		return ""
	}
	return filepath.Join(p.Images, "machined-kernels", r.Tag, "Image")
}

// Ensure downloads r's binaries (and paired guest kernel when set), if they
// are not there yet, checking each against its SHA-256, and returns
// machined's path (machined-vm beside it).
func (r Release) Ensure(ctx context.Context, p Paths, hc *http.Client) (string, error) {
	return r.EnsureFrom(ctx, p, hc, "", nil)
}

// EnsureFrom is like Ensure, trying the controller's /artifacts/cladefs/ R2
// endpoint (with authHC) first when controllerBase is non-empty, and falling
// back to GitHub Releases only if the controller returns 404.
func (r Release) EnsureFrom(ctx context.Context, p Paths, hc *http.Client, controllerBase string, authHC *http.Client) (string, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	dir := filepath.Join(p.Machined, "bin", r.Tag)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	for _, f := range []struct {
		asset Asset
		dst   string
		mode  os.FileMode
	}{
		{r.Machined, filepath.Join(dir, "machined"), 0o755},
		{r.Helper, filepath.Join(dir, "machined-vm"), 0o755},
	} {
		if err := r.fetch(ctx, hc, controllerBase, authHC, f.asset, f.dst, f.mode); err != nil {
			return "", err
		}
	}
	if kdst := r.KernelPath(p); kdst != "" {
		if err := os.MkdirAll(filepath.Dir(kdst), 0o755); err != nil {
			return "", err
		}
		if err := r.fetch(ctx, hc, controllerBase, authHC, r.Kernel, kdst, 0o644); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, "machined"), nil
}

// fetch puts a at dst unless a file of a's SHA-256 is there already.
func (r Release) fetch(ctx context.Context, hc *http.Client, controllerBase string, authHC *http.Client, a Asset, dst string, mode os.FileMode) error {
	if sum, err := fileSHA256(dst); err == nil && sum == a.SHA256 {
		return nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if controllerBase != "" {
		client := authHC
		if client == nil {
			client = hc
		}
		url := r.ControllerURL(controllerBase, a)
		found, err := r.downloadTo(ctx, client, url, a, dst, mode, true)
		if err != nil {
			return err
		}
		if found {
			return nil
		}
	}
	_, err := r.downloadTo(ctx, hc, r.URL(a), a, dst, mode, false)
	return err
}

func (r Release) downloadTo(ctx context.Context, hc *http.Client, url string, a Asset, dst string, mode os.FileMode, allowNotFound bool) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false, fmt.Errorf("download machined's %s: %w", a.Name, err)
	}
	defer resp.Body.Close()
	if allowNotFound && resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("download machined's %s: %s: %s", a.Name, url, resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		return false, fmt.Errorf("download machined's %s: %w", a.Name, err)
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != a.SHA256 {
		return false, fmt.Errorf("machined's %s from %s has SHA-256 %s, want %s", a.Name, url, got, a.SHA256)
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return false, err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return false, err
	}
	return true, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
