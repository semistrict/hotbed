//go:build linux && vmtest

package worker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/unit"
)

// TestKeepDiskInVMs copies the disks of real VMs. scripts/test-keep-disk-vm.sh
// runs it, with a machined of its own, and says what it needs.
func TestKeepDiskInVMs(t *testing.T) {
	env := func(name string) string {
		v := os.Getenv("HOTBED_TEST_" + name)
		if v == "" {
			t.Fatalf("HOTBED_TEST_%s is not set", name)
		}
		return v
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	b, err := OpenVMBackend(ctx, t.TempDir(), statedir.VMConfig{
		Enabled: true, MachinedSock: env("MACHINED_SOCK"), MachinedImages: env("MACHINED_IMAGES"),
		KernelPath: env("KERNEL"), GuestdBin: env("GUESTD"), VCPUs: 4, MemMiB: 2048, DiskBytes: 8 << 30,
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(env("MACHINED_IMAGES"), "hotbed"), 0o755); err != nil {
		t.Fatal(err)
	}
	origin, err := b.importLocalXFSImage(ctx, "keep-disk", "public.ecr.aws/debian/debian:trixie-slim", "amd64", nil, 8<<30)
	if err != nil {
		t.Fatal(err)
	}

	commands := 0
	run := func(wsID, script string) string {
		t.Helper()
		if _, err := b.EnsureVM(ctx, wsID, unit.VMBoot{}); err != nil {
			t.Fatal(err)
		}
		guest := b.mgr.Get(wsID).Client
		commands++
		id := "c" + strings.Repeat("x", commands)
		if _, err := guest.StartCommand(ctx, &guestdv1.StartCommandRequest{Id: id, Argv: []string{"/bin/bash", "-euc", script}, Dir: "/", User: "root"}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := guest.StreamLogs(ctx, id, 0, true, &out); err != nil {
			t.Fatal(err)
		}
		st, err := guest.StatusMany(ctx, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		if st[id].GetExitCode() != 0 {
			t.Fatalf("%s: exit %d\n%s", script, st[id].GetExitCode(), out.String())
		}
		return out.String()
	}
	// Every file's name, kind, mode, owner, links, time and content, but those
	// the guest writes as it boots.
	const listing = `cd /; find . -xdev \( -path ./run -o -path ./tmp -o -path ./etc/resolv.conf -o -path ./etc/hosts -o -path ./etc/hostname -o -path ./var/log \) -prune -o \
		\( -type d -printf '%p %y %m %U:%G\n' -o -printf '%p %y %m %U:%G %n %s %T@ %l\n' \) | LC_ALL=C sort
	find ./usr/bin ./etc ./srv -xdev -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum`
	fork := func(wsID string, from cladefs.CellRef) *pb.CladefsCell {
		t.Helper()
		cell, err := b.PrepareWorkspace(ctx, wsID, from, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			end := context.WithoutCancel(ctx)
			_ = b.StopVM(end, wsID)
			_ = b.DeleteWorkspace(end, wsID)
		})
		return cell
	}
	ref := func(c *pb.CladefsCell) cladefs.CellRef {
		return cladefs.CellRef{Tenant: c.GetTenant(), Cell: c.GetCell(), Version: c.GetVersion()}
	}

	fork("one", origin)
	run("one", `mkdir -p /srv/d; head -c 300M /dev/urandom > /srv/big; for i in $(seq 5000); do echo $i > /srv/d/$i; done
		ln /srv/big /srv/d/hard; ln -s ../big /srv/d/soft; chown 1234:5678 /srv/d/1; chmod 4711 /srv/d/2; mv /usr/share/doc /srv/doc; rm /etc/issue; echo changed >> /etc/passwd-; truncate -s 1G /srv/sparse`)
	want := run("one", listing)
	began := time.Now()
	kept, err := b.SnapshotWorkspace(ctx, "one", 2, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first snapshot took %v", time.Since(began))
	same := func(wsID, want string) {
		t.Helper()
		if got := run(wsID, listing); got != want {
			g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
			for i := range min(len(g), len(w)) {
				if g[i] != w[i] {
					t.Fatalf("%s holds other files, first:\n%s\nwant\n%s", wsID, g[i], w[i])
				}
			}
			t.Fatalf("%s lists %d lines, want %d", wsID, len(g), len(w))
		}
	}
	same("one", want)
	fork("two", ref(kept.SnapCell))
	same("two", want)

	// The next is of a workspace on a fork of the first.
	run("one", `rm -r /srv/d; echo more > /srv/big; echo new > /srv/new`)
	want = run("one", listing)
	began = time.Now()
	last, err := b.SnapshotWorkspace(ctx, "one", 3, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("second snapshot took %v", time.Since(began))
	fork("three", ref(last.SnapCell))
	same("three", want)

	began = time.Now()
	base, _, err := b.CaptureWorkspaceBase(ctx, "two", "p", 4, &projectBase{BaseKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("capture took %v", time.Since(began))
	fork("four", base.Ref)
	run("four", "test -f /srv/d/5000")
}
