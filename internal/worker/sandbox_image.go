package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"google.golang.org/protobuf/proto"
)

var sandboxDigest = regexp.MustCompile("^[0-9a-f]{64}$")

// The configured machined image root is operator-controlled. Neither it nor
// the sandbox directory may redirect writes or admit another local writer.
func trustedImageEntry(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && (st.Uid == 0 || int(st.Uid) == os.Geteuid()) && info.Mode().Perm()&0022 == 0
}

func (h *sandboxHost) checkImageDir(create bool) error {
	for _, dir := range []string{filepath.Dir(h.imageDir), h.imageDir} {
		if create && dir == h.imageDir {
			if err := os.Mkdir(dir, 0755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		fi, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !fi.IsDir() || !trustedImageEntry(fi) {
			return fmt.Errorf("unsafe sandbox image directory %s", dir)
		}
	}
	return nil
}

func safeImageFile(fi os.FileInfo) bool {
	return fi.Mode().IsRegular() && trustedImageEntry(fi) && fi.Mode().Perm()&0444 == 0444 &&
		fi.Size() > 0 && fi.Size() <= sandboxDisk && fi.Sys().(*syscall.Stat_t).Nlink == 1
}

func (h *sandboxHost) loadImages() {
	if h.checkImageDir(false) != nil {
		return
	}
	files, _ := os.ReadDir(h.imageDir)
	for _, file := range files {
		alias, ok := strings.CutSuffix(file.Name(), ".tar")
		if !ok || !sandboxImage.MatchString(alias) {
			continue
		}
		if fi, err := file.Info(); err == nil && safeImageFile(fi) {
			h.images[alias] = filepath.Join(h.imageDir, file.Name())
		}
	}
}

func (e *Engine) installSandboxImageRPC(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	req := new(pb.InstallSandboxImageRequest)
	if err != nil || proto.Unmarshal(data, req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	res := &pb.InstallSandboxImageResponse{Node: e.cfg.NodeID}
	if err := e.installSandboxImage(ctx, req); err != nil {
		res.Error = err.Error()
	} else {
		res.Alias, res.Sha256 = req.Alias, req.Sha256
	}
	out, _ := proto.Marshal(res)
	w.Header().Set("Content-Type", "application/proto")
	_, _ = w.Write(out)
}

func (e *Engine) installSandboxImage(ctx context.Context, req *pb.InstallSandboxImageRequest) error {
	h := e.sandboxHost
	if h == nil || req.Node == "" || req.Node != e.cfg.NodeID || !sandboxImage.MatchString(req.Alias) || !sandboxDigest.MatchString(req.Sha256) {
		return errors.New("invalid sandbox image or target worker")
	}
	// Serialize disk consumption without blocking leases, boots or heartbeats.
	if !h.install.TryLock() {
		return errors.New("another sandbox image install is in progress")
	}
	defer h.install.Unlock()
	if err := h.checkImageDir(true); err != nil {
		return err
	}
	dst := filepath.Join(h.imageDir, req.Alias+".tar")
	fi, err := os.Lstat(dst)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := e.cfg.Artifacts.fetchSandboxImage(ctx, req, dst); err != nil {
			return err
		}
	case err != nil:
		return err
	case !safeImageFile(fi):
		return errors.New("unsafe existing sandbox image")
	default:
		// Explicit verification must read the bytes even if metadata matches
		// the periodic artifact reconciler's cache.
		f, err := os.OpenFile(dst, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := verifySandboxImage(io.Discard, f, fi.Size(), req.Sha256); err != nil {
			return fmt.Errorf("existing sandbox image: %w; use a new alias", err)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	h.images[req.Alias] = dst
	capability := "sandbox-v1:" + req.Alias
	if !slices.Contains(e.resources.Capabilities, capability) {
		e.resources.Capabilities = append(e.resources.Capabilities, capability)
	}
	return nil
}

// Use the authenticated managed-artifact transport, but publish directly
// into machined's directory. The rotating binary cache can replace or prune
// files, neither of which is valid for an approved sandbox alias.
func (s *ArtifactStore) fetchSandboxImage(ctx context.Context, image *pb.InstallSandboxImageRequest, dst string) error {
	if s == nil || s.AuthClient == nil || s.ControllerURL == "" {
		return errors.New("missing authenticated artifact store")
	}
	path := "/artifacts/sandboxes/" + image.Sha256 + "/" + image.Alias + ".tar"
	url, client, err := s.resolveSource(&pb.ManagedArtifact{Path: path})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	c := &http.Client{Transport: client.Transport, Timeout: client.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", path, res.Status)
	}
	if res.ContentLength == 0 || res.ContentLength > sandboxDisk {
		return errors.New("invalid sandbox archive size")
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".sandbox-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := verifySandboxImage(tmp, res.Body, res.ContentLength, image.Sha256); err != nil {
		return err
	}
	if err := tmp.Chmod(0444); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Atomic publication without replacement, even against another installer.
	if err := os.Link(tmp.Name(), dst); err != nil {
		return err
	}
	return os.Remove(tmp.Name())
}

// The edge may stream R2 without a Content-Length. Always enforce the limit
// on bytes read, including when a length was supplied.
func verifySandboxImage(dst io.Writer, src io.Reader, size int64, want string) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, sandboxDisk+1))
	if err != nil {
		return err
	}
	if n == 0 || n > sandboxDisk || (size >= 0 && n != size) || hex.EncodeToString(hash.Sum(nil)) != want {
		return errors.New("sandbox artifact size or SHA-256 mismatch")
	}
	return nil
}
