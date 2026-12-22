//go:build darwin

package worker

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/baseimage"
	"github.com/semistrict/hotbed/internal/machinedtest"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
)

// TestLiveMachinedVMBackend runs a macOS worker's VM backend on a real
// machined: it provisions a base image in a VM of its own, versions it in
// machined's embedded cladefs daemon, forks a workspace from it, runs a
// command in the workspace's VM, and stops and deletes it; then captures a
// workspace's cell as a base and forks a workspace from that.
func TestLiveMachinedVMBackend(t *testing.T) {
	t.Parallel()
	m := machinedtest.Start(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	b, err := OpenVMBackend(ctx, filepath.Join(m.Dir, "worker"), statedir.VMConfig{
		Enabled:        true,
		MachinedSock:   m.Socket,
		MachinedImages: m.Images,
		MachinedBucket: m.Bucket,
		KernelPath:     m.Kernel,
		GuestdBin:      m.GuestdBin,
		VCPUs:          2,
		MemMiB:         1024,
		DiskBytes:      8 << 30,
	}, "", "")
	if err != nil {
		t.Fatalf("OpenVMBackend: %v", err)
	}
	defer b.Close()

	base, err := b.EnsureProvisionedBaseImage(ctx, baseimage.Spec{
		Image:  "public.ecr.aws/debian/debian:trixie-slim",
		Arch:   "arm64",
		Script: "echo provisioned-on-machined > /etc/hotbed-provisioned",
	}, nil)
	if err != nil {
		t.Fatalf("EnsureProvisionedBaseImage: %v", err)
	}
	if _, err := b.PrepareWorkspace(ctx, "ws-live", base, 0, false); err != nil {
		t.Fatalf("PrepareWorkspace: %v", err)
	}
	rt := b.Runtime()
	if err := rt.StartCommand(ctx, "ws-live", runtime.CommandSpec{
		ID: "live", Argv: []string{"/bin/sh", "-c", "cat /etc/hotbed-provisioned; cat /etc/resolv.conf"}, Dir: "/work",
	}); err != nil {
		t.Fatalf("StartCommand: %v", err)
	}
	var out bytes.Buffer
	if _, err := rt.StreamLogs(ctx, "ws-live", "live", 0, true, &out); err != nil {
		t.Fatalf("StreamLogs: %v", err)
	}
	if !strings.Contains(out.String(), "provisioned-on-machined") || !strings.Contains(out.String(), "nameserver 10.0.2.1") {
		t.Fatalf("command output:\n%s\nwant the base's provisioning and machined's DNS", out.String())
	}
	if err := b.StopVM(ctx, "ws-live"); err != nil {
		t.Fatalf("StopVM: %v", err)
	}
	if err := b.DeleteWorkspace(ctx, "ws-live"); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}

	// A workspace that may be captured runs on a bucket-backed fork; its
	// capture is a base in the bucket, which a new workspace forks.
	if _, err := b.PrepareWorkspace(ctx, "ws-cap", base, 0, true); err != nil {
		t.Fatalf("PrepareWorkspace to capture: %v", err)
	}
	runLive(ctx, t, b, "ws-cap", "echo captured-on-machined > /work/mark && sync")
	if err := b.StopVM(ctx, "ws-cap"); err != nil {
		t.Fatalf("StopVM: %v", err)
	}
	captured, _, err := b.CaptureWorkspaceBase(ctx, "ws-cap", "live", 0, &projectBase{BaseKey: "live"})
	if err != nil {
		t.Fatalf("CaptureWorkspaceBase: %v", err)
	}
	if err := b.DeleteWorkspace(ctx, "ws-cap"); err != nil {
		t.Fatalf("DeleteWorkspace of the captured workspace: %v", err)
	}
	if _, err := b.PrepareWorkspace(ctx, "ws-from-cap", captured.Ref, 0, false); err != nil {
		t.Fatalf("PrepareWorkspace from the captured base: %v", err)
	}
	if got := runLive(ctx, t, b, "ws-from-cap", "cat /work/mark"); !strings.Contains(got, "captured-on-machined") {
		t.Fatalf("a workspace forked from the captured base reads %q, want its mark", got)
	}
	if err := b.StopVM(ctx, "ws-from-cap"); err != nil {
		t.Fatalf("StopVM: %v", err)
	}
	if err := b.DeleteWorkspace(ctx, "ws-from-cap"); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
}

// runLive runs script in workspace ws's VM and returns its output.
func runLive(ctx context.Context, t *testing.T, b *VMBackend, ws, script string) string {
	t.Helper()
	rt := b.Runtime()
	id := "cmd-" + ws
	if err := rt.StartCommand(ctx, ws, runtime.CommandSpec{ID: id, Argv: []string{"/bin/sh", "-c", script}, Dir: "/work"}); err != nil {
		t.Fatalf("StartCommand in %s: %v", ws, err)
	}
	var out bytes.Buffer
	if _, err := rt.StreamLogs(ctx, ws, id, 0, true, &out); err != nil {
		t.Fatalf("StreamLogs in %s: %v", ws, err)
	}
	return out.String()
}
