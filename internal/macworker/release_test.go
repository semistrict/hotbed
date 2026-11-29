package macworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/semistrict/hotbed/internal/statedir"
)

type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (t rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = t.target.Scheme
	clone.URL.Host = t.target.Host
	return t.base.RoundTrip(clone)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Release.Ensure fetches machined, machined-vm, and its paired guest kernel
// into p.Images, verifies each SHA-256, and caches them across calls;
// ensureConfig persists the paired kernel path and leaves it untouched when
// adopting an already-running machined (empty kernelPath).
func TestReleaseEnsureDownloadsPairedKernelAndEnsureConfigPersistsIt(t *testing.T) {
	machBytes := []byte("#!/bin/sh\necho machined\n")
	helperBytes := []byte("#!/bin/sh\necho machined-vm\n")
	kernelBytes := []byte("arm64-linux-kernel-image")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/semistrict/cladefs/releases/download/cladefs-test1234/machined-darwin-arm64":
			_, _ = w.Write(machBytes)
		case "/semistrict/cladefs/releases/download/cladefs-test1234/machined-vm-darwin-arm64":
			_, _ = w.Write(helperBytes)
		case "/semistrict/cladefs/releases/download/cladefs-test1234/Image-linux-arm64":
			_, _ = w.Write(kernelBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Transport: rewriteTransport{target: srvURL, base: srv.Client().Transport}}

	p := NewPaths(t.TempDir())
	rel := Release{
		Tag:      "cladefs-test1234",
		Machined: Asset{Name: "machined-darwin-arm64", SHA256: sha256Hex(machBytes)},
		Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: sha256Hex(helperBytes)},
		Kernel:   Asset{Name: "Image-linux-arm64", SHA256: sha256Hex(kernelBytes)},
	}

	bin, err := rel.Ensure(context.Background(), p, hc)
	if err != nil {
		t.Fatalf("Release.Ensure: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("downloads = %d, want 3", hits.Load())
	}
	if got := readFile(t, bin); got != string(machBytes) {
		t.Fatalf("machined = %q, want %q", got, machBytes)
	}
	kpath := rel.KernelPath(p)
	relToImages, err := filepath.Rel(p.Images, kpath)
	if err != nil || filepath.IsAbs(relToImages) || relToImages == ".." || len(relToImages) >= 3 && relToImages[:3] == "../" {
		t.Fatalf("KernelPath %q is not inside p.Images %q (rel=%q, err=%v)", kpath, p.Images, relToImages, err)
	}
	if got := readFile(t, kpath); got != string(kernelBytes) {
		t.Fatalf("kernel = %q, want %q", got, kernelBytes)
	}
	info, err := os.Stat(kpath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("kernel perm = %04o, want 0644", info.Mode().Perm())
	}

	// Second Ensure must hit cache with zero downloads.
	if _, err := rel.Ensure(context.Background(), p, hc); err != nil {
		t.Fatalf("second Release.Ensure: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("downloads after cache hit = %d, want 3", hits.Load())
	}

	// ensureConfig writes the paired kernel path into worker config and leaves
	// it alone when kernelPath == "" (e.g. adopted machined).
	if err := statedir.Prepare(p.Worker); err != nil {
		t.Fatal(err)
	}
	if err := statedir.Commit(p.Worker, statedir.Config{
		Worker: &statedir.WorkerConfig{ClusterID: "c", User: "ramon"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.ensureConfig("s3://cells/v1", kpath); err != nil {
		t.Fatalf("ensureConfig with kernel: %v", err)
	}
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.VM == nil || cfg.Worker.VM.KernelPath != kpath {
		t.Fatalf("VM.KernelPath = %+v, want %q", cfg.Worker.VM, kpath)
	}
	if err := p.ensureConfig("s3://cells/v1", ""); err != nil {
		t.Fatalf("ensureConfig with empty kernel: %v", err)
	}
	cfg, err = statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.VM.KernelPath != kpath {
		t.Fatalf("VM.KernelPath after empty kernelPath = %q, want %q", cfg.Worker.VM.KernelPath, kpath)
	}
}
