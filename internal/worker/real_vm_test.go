//go:build linux && vmtest

package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
)

// The tests here boot real VMs. scripts/test-real-vms.sh runs them, with
// machineds of its own, and says what they need.

// realNode is a worker's VM backend on a machined of its own.
type realNode struct {
	*VMBackend
	t        *testing.T
	ctx      context.Context
	peer     string // where its cladefsd listens for others
	commands int
}

func testEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv("HOTBED_TEST_" + name)
	if v == "" {
		t.Fatalf("HOTBED_TEST_%s is not set: run scripts/test-real-vms.sh", name)
	}
	return v
}

func openRealNode(ctx context.Context, t *testing.T, i int) *realNode {
	t.Helper()
	dir := strings.Split(testEnv(t, "NODES"), ",")[i]
	images := filepath.Join(dir, "images")
	b, err := OpenVMBackend(ctx, t.TempDir(), statedir.VMConfig{
		Enabled: true, MachinedSock: filepath.Join(dir, "machined.sock"), MachinedImages: images,
		KernelPath: testEnv(t, "KERNEL"), GuestdBin: testEnv(t, "GUESTD"), VCPUs: 4, MemMiB: 2048, DiskBytes: 8 << 30,
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(images, "hotbed"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &realNode{VMBackend: b, t: t, ctx: ctx, peer: strings.Split(testEnv(t, "PEERS"), ",")[i]}
}

// origin is a disk with a small Debian, to fork workspaces from.
func (n *realNode) origin() cladefs.CellRef {
	n.t.Helper()
	ref, err := n.importLocalXFSImage(n.ctx, "real-vms", "public.ecr.aws/debian/debian:trixie-slim", "amd64", nil, 8<<30)
	if err != nil {
		n.t.Fatal(err)
	}
	return ref
}

// fork makes workspace wsID on a fork of from.
func (n *realNode) fork(wsID string, from cladefs.CellRef) {
	n.t.Helper()
	if _, err := n.PrepareWorkspace(n.ctx, wsID, from, 1, false); err != nil {
		n.t.Fatal(err)
	}
	n.cleanUp(wsID)
}

func (n *realNode) cleanUp(wsID string) {
	n.t.Cleanup(func() {
		end := context.WithoutCancel(n.ctx)
		_ = n.StopVM(end, wsID)
		_ = n.DeleteWorkspace(end, wsID)
	})
}

// run runs script in wsID's VM, booting it if need be.
func (n *realNode) run(wsID, script string) string {
	n.t.Helper()
	if _, err := n.EnsureVM(n.ctx, wsID, unit.VMBoot{}); err != nil {
		n.t.Fatal(err)
	}
	guest := n.mgr.Get(wsID).Client
	n.commands++
	id := fmt.Sprintf("c%d", n.commands)
	if _, err := guest.StartCommand(n.ctx, &guestdv1.StartCommandRequest{Id: id, Argv: []string{"/bin/bash", "-euc", script}, Dir: "/", User: "root"}); err != nil {
		n.t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := guest.StreamLogs(n.ctx, id, 0, true, &out); err != nil {
		n.t.Fatal(err)
	}
	st, err := guest.StatusMany(n.ctx, []string{id})
	if err != nil {
		n.t.Fatal(err)
	}
	if st[id].GetExitCode() != 0 {
		n.t.Fatalf("%s: exit %d\n%s", script, st[id].GetExitCode(), out.String())
	}
	return out.String()
}

// changeFiles is a script that changes files of the origin's in many ways.
const changeFiles = `mkdir -p /srv/d; head -c 300M /dev/urandom > /srv/big; for i in $(seq 5000); do echo $i > /srv/d/$i; done
	ln /srv/big /srv/d/hard; ln -s ../big /srv/d/soft; chown 1234:5678 /srv/d/1; chmod 4711 /srv/d/2; mv /usr/share/doc /srv/doc; rm /etc/issue; echo changed >> /etc/passwd-; truncate -s 1G /srv/sparse`

// files lists every file of wsID: its name, kind, mode, owner, links, time and
// size, and the content's hash of those that changeFiles may have changed. Not
// the files that the guest writes as it boots.
func (n *realNode) files(wsID string) string {
	n.t.Helper()
	return n.run(wsID, `cd /; find . -xdev \( -path ./run -o -path ./tmp -o -path ./etc/resolv.conf -o -path ./etc/hosts -o -path ./etc/hostname -o -path ./var/log \) -prune -o \
		\( -type d -printf '%p %y %m %U:%G\n' -o -printf '%p %y %m %U:%G %n %s %T@ %l\n' \) | LC_ALL=C sort
	find ./usr/bin ./etc ./srv -xdev -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum`)
}

func (n *realNode) wantFiles(wsID, want string) {
	n.t.Helper()
	got := n.files(wsID)
	if got == want {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			n.t.Fatalf("%s holds other files, first:\n%s\nwant\n%s", wsID, g[i], w[i])
		}
	}
	n.t.Fatalf("%s lists %d lines, want %d", wsID, len(g), len(w))
}

func TestKeepDiskInVMs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	n := openRealNode(ctx, t, 0)
	ref := func(c *pb.CladefsCell) cladefs.CellRef {
		return cladefs.CellRef{Tenant: c.GetTenant(), Cell: c.GetCell(), Version: c.GetVersion()}
	}

	n.fork("one", n.origin())
	n.run("one", changeFiles)
	want := n.files("one")
	began := time.Now()
	kept, err := n.SnapshotWorkspace(ctx, "one", 2, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first snapshot took %v", time.Since(began))
	n.wantFiles("one", want)
	n.fork("two", ref(kept.SnapCell))
	n.wantFiles("two", want)

	// The next is of a workspace on a fork of the first.
	n.run("one", `rm -r /srv/d; echo more > /srv/big; echo new > /srv/new`)
	want = n.files("one")
	began = time.Now()
	last, err := n.SnapshotWorkspace(ctx, "one", 3, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("second snapshot took %v", time.Since(began))
	n.fork("three", ref(last.SnapCell))
	n.wantFiles("three", want)

	began = time.Now()
	base, _, err := n.CaptureWorkspaceBase(ctx, "two", "p", 4, &projectBase{BaseKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("capture took %v", time.Since(began))
	n.fork("four", base.Ref)
	n.run("four", "test -f /srv/d/5000")
}

// TestHandOverDiskInVMs moves a stopped workspace's disk from one cladefsd to
// another, first by a plan that is called off.
func TestHandOverDiskInVMs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	from, to := openRealNode(ctx, t, 0), openRealNode(ctx, t, 1)
	from.fork("one", from.origin())
	from.run("one", changeFiles)
	want := from.files("one")
	if err := from.StopVM(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	disk, _ := from.disk("one")
	plan := func() cladefs.Handover {
		t.Helper()
		h, err := cladefs.NewHandover(disk.ref, from.link.incarnation, to.link.incarnation)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	off := plan()
	digests, err := from.currentStore().StartHandover(ctx, off)
	if err != nil {
		t.Fatal(err)
	}
	if err := from.currentStore().AbortHandover(ctx, off); err != nil {
		t.Fatalf("abort what the target has not received: %v", err)
	}
	if _, err := to.currentStore().ReceiveHandover(ctx, off, from.peer, digests); err == nil {
		t.Fatal("the target received a hand-over that was aborted")
	}
	from.wantFiles("one", want)
	if err := from.StopVM(ctx, "one"); err != nil {
		t.Fatal(err)
	}

	h := plan()
	began := time.Now()
	if digests, err = from.currentStore().StartHandover(ctx, h); err != nil {
		t.Fatal(err)
	}
	n, err := to.currentStore().ReceiveHandover(ctx, h, from.peer, digests)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the hand-over took %v, for %d bytes", time.Since(began), n)
	if _, err := to.currentStore().ReceiveHandover(ctx, h, from.peer, digests); err != nil {
		t.Errorf("receive it again, as after a lost reply: %v", err)
	}
	to.setDisk("one", disk)
	to.cleanUp("one")
	to.wantFiles("one", want)
	// An abort that comes late takes nothing back.
	if err := from.currentStore().AbortHandover(ctx, h); !errors.Is(err, storage.ErrExists) {
		t.Errorf("abort what the target has: %v, want %v", err, storage.ErrExists)
	}
	from.takeDisk("one")
	to.wantFiles("one", want)

	// It is still a fork of the origin, so what is kept of it is a copy. The
	// workspace is on a fork of that then, and its cell is gone: an abort can't
	// tell any more that the target had it.
	if _, err := to.SnapshotWorkspace(ctx, "one", 2, false); err != nil {
		t.Fatalf("snapshot it where it is now: %v", err)
	}
	if err := from.currentStore().AbortHandover(ctx, h); err == nil || errors.Is(err, storage.ErrExists) {
		t.Errorf("abort once the target deleted the cell: %v, want another error", err)
	}
	to.wantFiles("one", want)
}
