//go:build linux

package vm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/vm"
)

// TestLiveToolsDiskBootsAsVirtioBlkRoot boots a real Firecracker VM, as
// hotbed configures one, from the tools disk alone (its cladefs device left
// out, needing no cladefsd) and checks the kernel mounts the tools disk as
// its virtio-blk root and runs hotbed-guestd as init. It is how the switch
// from virtio-pmem (issue 54) was checked on amd64 and on arm64, where
// virtio-blk once hung at boot. Set HOTBED_LIVE_FC_BIN (cladefs's
// firecracker), HOTBED_LIVE_FC_KERNEL (its guest kernel) and
// HOTBED_LIVE_GUESTD (a static hotbed-guestd) on a host with /dev/kvm, such
// as a hotbed vm workspace:
//
//	curl -sSLo /tmp/fc https://github.com/semistrict/cladefs/releases/download/guest-kernel-2d730c0a/firecracker-linux-$ARCH
//	curl -sSLo /tmp/kernel https://github.com/semistrict/cladefs/releases/download/guest-kernel-2d730c0a/Image-linux-arm64  # amd64: vmlinux-linux-amd64
//	CGO_ENABLED=0 go build -o /tmp/guestd ./cmd/hotbed-guestd
func TestLiveToolsDiskBootsAsVirtioBlkRoot(t *testing.T) {
	fcBin, kernel, guestd := os.Getenv("HOTBED_LIVE_FC_BIN"), os.Getenv("HOTBED_LIVE_FC_KERNEL"), os.Getenv("HOTBED_LIVE_GUESTD")
	if fcBin == "" || kernel == "" || guestd == "" {
		t.Skip("set HOTBED_LIVE_FC_BIN, HOTBED_LIVE_FC_KERNEL and HOTBED_LIVE_GUESTD on a KVM host to boot the tools disk")
	}
	dir := t.TempDir()
	tools, err := vm.EnsureToolsDisk(filepath.Join(dir, "tools"), guestd)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := vm.NewManager(vm.Config{RunDir: filepath.Join(dir, "run"), KernelPath: kernel, FirecrackerBin: fcBin, GuestdBin: guestd})
	if err != nil {
		t.Fatal(err)
	}
	fc := mgr.BuildFirecrackerConfig(vm.LaunchSpec{ID: "tools-boot", ToolsDiskPath: tools, ExtraBootArgs: "loglevel=7"}, 3, filepath.Join(dir, "vsock.sock"), vm.NetAlloc{})
	fc.Cladefs = fc.Cladefs[:0] // no cladefsd: guestd stops at mounting the workspace, past what is checked
	cfg, err := json.Marshal(fc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfg), "pmem") {
		t.Fatalf("config holds a pmem device: %s", cfg)
	}
	cfgPath := filepath.Join(dir, "vm.json")
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fcBin, "--enable-pci", "--no-api", "--config-file", cfgPath)
	var console syncBuffer
	cmd.Stdout, cmd.Stderr = &console, &console
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	want := []string{"VFS: Mounted root (ext4 filesystem) readonly", "Run /hotbed-guestd as init process"}
	for {
		out := console.String()
		if strings.Contains(out, want[0]) && strings.Contains(out, want[1]) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no %q in its console within 90s:\n%s", want, out)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// syncBuffer is a bytes.Buffer safe to write from the process's output
// copier while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
