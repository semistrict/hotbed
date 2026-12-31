package worker

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"google.golang.org/protobuf/proto"
)

func TestInstallSandboxImage(t *testing.T) {
	e, lease := sandboxFixture(t)
	h := e.sandboxHost
	h.imageDir = filepath.Join(t.TempDir(), "sandboxes")
	h.images = map[string]string{}
	e.cfg.NodeID = "selected"
	const body = "approved archive"
	req := &pb.InstallSandboxImageRequest{Node: e.cfg.NodeID, Alias: "browser-v1", Sha256: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
	dst := filepath.Join(h.imageDir, req.Alias+".tar")
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/artifacts/sandboxes/"+req.Sha256+"/"+req.Alias+".tar" || r.Method != "GET" {
			t.Errorf("unexpected artifact request %s", r.URL)
		}
		if gets.Add(1) == 1 {
			fmt.Fprint(w, "wrong")
			return
		}
		w.(http.Flusher).Flush() // chunked R2 stream
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	e.cfg.Artifacts = &ArtifactStore{ControllerURL: srv.URL, AuthClient: srv.Client()}
	call := func() *pb.InstallSandboxImageResponse {
		data, err := proto.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		e.installSandboxImageRPC(w, httptest.NewRequest("POST", "/internal/install-sandbox-image", bytes.NewReader(data)))
		out := new(pb.InstallSandboxImageResponse)
		if w.Code != 200 || proto.Unmarshal(w.Body.Bytes(), out) != nil {
			t.Fatalf("bad response %d", w.Code)
		}
		return out
	}
	if out := call(); !strings.Contains(out.Error, "mismatch") || out.Alias != "" {
		t.Fatalf("corrupt download: %v", out)
	}
	if files, err := os.ReadDir(h.imageDir); err != nil || len(files) > 0 || len(h.images) > 0 || len(e.resources.Capabilities) > 0 {
		t.Fatalf("partial activation %v %v", files, err)
	}
	for range 2 {
		if out := call(); out.Error != "" || out.Node != req.Node || out.Alias != req.Alias || out.Sha256 != req.Sha256 {
			t.Fatalf("install: %v", out)
		}
	}
	if gets.Load() != 2 || h.images[req.Alias] != dst || !slices.Equal(e.resources.Capabilities, []string{"sandbox-v1:" + req.Alias}) {
		t.Fatalf("activation: %d %v %v", gets.Load(), h.images, e.resources)
	}
	if fi, err := os.Lstat(dst); err != nil || fi.Mode() != 0444 {
		t.Fatalf("installed mode: %v %v", fi, err)
	}
	restarted := &sandboxHost{images: map[string]string{}, imageDir: h.imageDir}
	restarted.loadImages()
	if restarted.images[req.Alias] != dst {
		t.Fatal("image unavailable after restart")
	}
	lease.Spec.Image = req.Alias
	s, code := e.reserveSandbox(lease)
	if code != 200 || s.imagePath != dst {
		t.Fatalf("reservation: %v %d", s, code)
	}
	defer s.mu.Unlock()
	req.Sha256 = strings.Repeat("a", 64)
	if out := call(); !strings.Contains(out.Error, "SHA-256 mismatch") {
		t.Fatalf("replacement: %v", out)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != body || gets.Load() != 2 {
		t.Fatalf("replaced: %s %v", data, err)
	}
}

func TestSandboxImageScopeAndFileSafety(t *testing.T) {
	e, _ := sandboxFixture(t)
	e.cfg.NodeID = "target"
	h := e.sandboxHost
	h.imageDir = filepath.Join(t.TempDir(), "sandboxes")
	h.images = map[string]string{}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("payload")))
	for _, req := range []*pb.InstallSandboxImageRequest{
		{Node: "other", Alias: "browser", Sha256: digest},
		{Node: "target", Alias: "../browser", Sha256: digest},
		{Node: "target", Alias: "browser", Sha256: strings.Repeat("Z", 64)},
	} {
		if err := e.installSandboxImage(t.Context(), req); err == nil {
			t.Fatalf("accepted %v", req)
		}
	}
	if _, err := os.Lstat(h.imageDir); !os.IsNotExist(err) {
		t.Fatal("invalid request touched filesystem")
	}
	req := &pb.InstallSandboxImageRequest{Node: "target", Alias: "browser", Sha256: digest}
	outside := t.TempDir()
	target := filepath.Join(outside, "browser.tar")
	if err := os.WriteFile(target, []byte("payload"), 0444); err != nil {
		t.Fatal(err)
	}
	reject := func() {
		t.Helper()
		if err := e.installSandboxImage(t.Context(), req); err == nil {
			t.Fatal("accepted unsafe image")
		}
		h.loadImages()
		if len(h.images) != 0 || len(e.resources.Capabilities) != 0 {
			t.Fatal("unsafe image discovered")
		}
	}
	if err := os.Symlink(outside, h.imageDir); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Remove(h.imageDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(h.imageDir, 0755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(h.imageDir, "browser.tar")
	if err := os.Symlink(target, dst); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, dst); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("payload"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.imageDir, 0777); err != nil {
		t.Fatal(err)
	}
	reject()
}
