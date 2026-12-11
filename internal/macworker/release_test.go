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
	"strings"
	"sync/atomic"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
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
	if err := p.ensureConfig("s3://cells/v1", kpath, nil); err != nil {
		t.Fatalf("ensureConfig with kernel: %v", err)
	}
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker.VM == nil || cfg.Worker.VM.KernelPath != kpath {
		t.Fatalf("VM.KernelPath = %+v, want %q", cfg.Worker.VM, kpath)
	}
	if err := p.ensureConfig("s3://cells/v1", "", nil); err != nil {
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

func TestReleaseEnsureFromPrefersControllerR2AndFallsBackOnlyOn404(t *testing.T) {
	machBytes := []byte("#!/bin/sh\necho machined-r2\n")
	helperBytes := []byte("#!/bin/sh\necho machined-vm-r2\n")
	kernelBytes := []byte("arm64-kernel-r2")

	var ghHits, ctrlHits atomic.Int32
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ghHits.Add(1)
		switch r.URL.Path {
		case "/semistrict/cladefs/releases/download/cladefs-r2test/machined-darwin-arm64":
			_, _ = w.Write(machBytes)
		case "/semistrict/cladefs/releases/download/cladefs-r2test/machined-vm-darwin-arm64":
			_, _ = w.Write(helperBytes)
		case "/semistrict/cladefs/releases/download/cladefs-r2test/Image-linux-arm64":
			_, _ = w.Write(kernelBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	var ctrlMode atomic.Int32 // 0=serve all, 1=404 all, 2=bad sha
	ctrlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctrlHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-worker-token" {
			http.Error(w, "unauthorized", http.StatusForbidden)
			return
		}
		if ctrlMode.Load() == 1 {
			http.NotFound(w, r)
			return
		}
		if ctrlMode.Load() == 2 {
			_, _ = w.Write([]byte("corrupted-bytes"))
			return
		}
		switch r.URL.Path {
		case "/artifacts/cladefs/cladefs-r2test/machined-darwin-arm64":
			_, _ = w.Write(machBytes)
		case "/artifacts/cladefs/cladefs-r2test/machined-vm-darwin-arm64":
			_, _ = w.Write(helperBytes)
		case "/artifacts/cladefs/cladefs-r2test/Image-linux-arm64":
			_, _ = w.Write(kernelBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ctrlSrv.Close()

	ghURL, _ := url.Parse(ghSrv.URL)
	ghHC := &http.Client{Transport: rewriteTransport{target: ghURL, base: ghSrv.Client().Transport}}
	authHC := &http.Client{Transport: api.AuthRoundTripper(ctrlSrv.Client().Transport, "test-worker-token", "n1", "mac")}

	rel := Release{
		Tag:      "cladefs-r2test",
		Machined: Asset{Name: "machined-darwin-arm64", SHA256: sha256Hex(machBytes)},
		Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: sha256Hex(helperBytes)},
		Kernel:   Asset{Name: "Image-linux-arm64", SHA256: sha256Hex(kernelBytes)},
	}

	// 1. Controller serves all 3 artifacts from R2 -> GitHub never hit.
	p1 := NewPaths(t.TempDir())
	bin, err := rel.EnsureFrom(context.Background(), p1, ghHC, ctrlSrv.URL, authHC)
	if err != nil {
		t.Fatalf("EnsureFrom controller hit: %v", err)
	}
	if got := readFile(t, bin); got != string(machBytes) {
		t.Fatalf("machined = %q, want %q", got, machBytes)
	}
	if ctrlHits.Load() != 3 || ghHits.Load() != 0 {
		t.Fatalf("hits = (ctrl=%d, gh=%d), want (3, 0)", ctrlHits.Load(), ghHits.Load())
	}

	// 2. Controller returns 404 -> falls back cleanly to GitHub.
	ctrlMode.Store(1)
	p2 := NewPaths(t.TempDir())
	if _, err := rel.EnsureFrom(context.Background(), p2, ghHC, ctrlSrv.URL, authHC); err != nil {
		t.Fatalf("EnsureFrom 404 fallback: %v", err)
	}
	if ghHits.Load() != 3 {
		t.Fatalf("ghHits after 404 fallback = %d, want 3", ghHits.Load())
	}

	// 3. Controller returns wrong SHA-256 -> fails hard without falling back to GitHub.
	ctrlMode.Store(2)
	p3 := NewPaths(t.TempDir())
	_, err = rel.EnsureFrom(context.Background(), p3, ghHC, ctrlSrv.URL, authHC)
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("EnsureFrom corrupted controller payload = %v, want SHA-256 error", err)
	}
	if ghHits.Load() != 3 {
		t.Fatalf("ghHits after checksum mismatch = %d, want 3 (must not fall back)", ghHits.Load())
	}
}
