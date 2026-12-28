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
	"sync/atomic"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cladefs"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

// The tests here boot real VMs. scripts/test-real-vms.sh runs them, with
// machineds of its own, and says what they need.

// commandsRun counts the commands of all nodes: a VM that moves has those it
// ran before still.
var commandsRun atomic.Int64

// realNode is a worker's VM backend on a machined of its own.
type realNode struct {
	*VMBackend
	t    *testing.T
	ctx  context.Context
	peer string // where its cladefsd listens for others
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

// start starts script in wsID's VM, booting it if need be, and returns its ID.
func (n *realNode) start(wsID, script string) string {
	n.t.Helper()
	if _, err := n.EnsureVM(n.ctx, wsID, unit.VMBoot{}); err != nil {
		n.t.Fatal(err)
	}
	guest := n.mgr.Get(wsID).Client
	id := fmt.Sprintf("c%d", commandsRun.Add(1))
	if _, err := guest.StartCommand(n.ctx, &guestdv1.StartCommandRequest{Id: id, Argv: []string{"/bin/bash", "-euc", script}, Dir: "/", User: "root"}); err != nil {
		n.t.Fatal(err)
	}
	return id
}

// run runs script in wsID's VM, booting it if need be, to its end.
func (n *realNode) run(wsID, script string) string {
	n.t.Helper()
	id := n.start(wsID, script)
	guest := n.mgr.Get(wsID).Client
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

// planHandOver plans the move of cell from one node to another.
func planHandOver(from, to *realNode, cell cladefs.CellRef) cladefs.Handover {
	from.t.Helper()
	h, err := cladefs.NewHandover(cell, from.link.incarnation, to.link.incarnation)
	if err != nil {
		from.t.Fatal(err)
	}
	return h
}

// offer closes h's cell on n, its source, and offers it.
func (n *realNode) offer(h cladefs.Handover) (o cladefs.Offer) {
	n.t.Helper()
	err := whileBusy(n.ctx, 10*time.Second, func() (err error) { o, err = n.currentStore().StartHandover(n.ctx, h); return err })
	if err != nil {
		n.t.Fatal(err)
	}
	return o
}

// callOffHandOver offers cell to a node and takes it back before that has it.
func callOffHandOver(from, to *realNode, cell cladefs.CellRef) {
	from.t.Helper()
	h := planHandOver(from, to, cell)
	offer := from.offer(h)
	if err := from.currentStore().AbortHandover(from.ctx, h); err != nil {
		from.t.Fatalf("abort what the target has not received: %v", err)
	}
	if _, err := to.currentStore().ReceiveHandover(from.ctx, h, from.peer, offer); err == nil {
		from.t.Fatal("the target received a hand-over that was aborted")
	}
}

// copyAhead copies what h's cell has so far, as it is used, and returns how
// many bytes that were.
func copyAhead(from, to *realNode, h cladefs.Handover) uint64 {
	t, ctx := from.t, from.ctx
	t.Helper()
	if err := from.currentStore().AllowPreCopy(ctx, h); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	n, err := to.currentStore().PreCopyHandover(ctx, h, from.peer, preCopyRounds, preCopyEnough)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%v: copying %d bytes ahead took %v", h, n, time.Since(began))
	return n
}

// handOver moves h's cell, and returns how many bytes were copied for it. It
// asks for some steps too early, or again.
func handOver(from, to *realNode, h cladefs.Handover) uint64 {
	t, ctx := from.t, from.ctx
	t.Helper()
	src, dst := from.currentStore(), to.currentStore()
	began := time.Now()
	offer := from.offer(h)
	if err := src.FinishHandover(ctx, h); !errors.Is(err, storage.ErrBusy) {
		t.Errorf("finish it before the target has the cell: %v, want %v", err, storage.ErrBusy)
	}
	n, err := dst.ReceiveHandover(ctx, h, from.peer, offer)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%v took %v, for %d bytes", h, time.Since(began), n)
	if _, err := dst.ReceiveHandover(ctx, h, from.peer, offer); err != nil {
		t.Errorf("receive it again, as after a lost reply: %v", err)
	}
	if err := src.AbortHandover(ctx, h); !errors.Is(err, storage.ErrExists) {
		t.Errorf("abort what the target has: %v, want %v", err, storage.ErrExists)
	}
	for range 2 {
		if err := src.FinishHandover(ctx, h); err != nil {
			t.Errorf("finish it: %v", err)
		}
	}
	return n
}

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
	disk, _ := from.takeDisk("one")
	callOffHandOver(from, to, disk.ref)
	handOver(from, to, planHandOver(from, to, disk.ref))
	to.setDisk("one", disk)
	to.cleanUp("one")
	to.wantFiles("one", want)

	// It is still a fork of the origin, so what is kept of it is a copy.
	if _, err := to.SnapshotWorkspace(ctx, "one", 2, false); err != nil {
		t.Fatalf("snapshot it where it is now: %v", err)
	}
	to.wantFiles("one", want)
}

// TestHandOverRunningInVMs moves a VM as it runs, there and back, by way of a
// resume on the node it was suspended on. A program in it counts on, and what
// it keeps in memory only stays what it was. One way its cells are copied ahead
// as it runs, so that little is left to copy while it does not.
func TestHandOverRunningInVMs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	from, to := openRealNode(ctx, t, 0), openRealNode(ctx, t, 1)
	from.fork("one", from.origin())
	from.run("one", `mkdir -p /run/m; mount -t tmpfs -o size=1200m tmpfs /run/m; head -c 700M /dev/urandom > /run/m/r; sha256sum /run/m/r > /srv/sum; echo 0 > /run/m/n`)
	from.start("one", `i=0; while :; do i=$((i+1)); echo $i > /srv/n.new; mv /srv/n.new /srv/n; echo $i > /run/m/n; sleep 0.05; done`)
	boot := from.run("one", "cat /proc/sys/kernel/random/boot_id")
	count := func(n *realNode) (c int) {
		t.Helper()
		out := n.run("one", `a=$(cat /run/m/n); sleep 0.5; b=$(cat /run/m/n); [ "$b" -gt "$a" ]; cat /proc/sys/kernel/random/boot_id; sha256sum -c --quiet /srv/sum; [ "$(cat /srv/n)" -ge "$b" ]; echo "$b"`)
		if !strings.HasPrefix(out, boot) {
			t.Fatalf("the VM booted anew: %q, was %q", out, boot)
		}
		if _, err := fmt.Sscan(strings.TrimPrefix(out, boot), &c); err != nil {
			t.Fatalf("%q: %v", out, err)
		}
		return c
	}
	disk, _ := from.disk("one")
	resume := func(n *realNode, s vm.SuspendedVM) error {
		_, err := n.mgr.Resume(ctx, vm.ResumeSpec{SuspendedVM: s, ID: "one", CellHostPath: disk.ref.CellID(), CladefsVMSock: n.currentStore().VMSock()})
		return err
	}
	suspend := func(n *realNode) vm.SuspendedVM {
		t.Helper()
		if err := n.mgr.SaveMemory(ctx, "one"); err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		s, err := n.mgr.Suspend(ctx, "one")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("suspend took %v, and its state is %d bytes", time.Since(began), len(s.State))
		return s
	}

	was := count(from)
	s := suspend(from)
	if err := resume(from, s); err != nil {
		t.Fatalf("resume it where it was: %v", err)
	}
	if now := count(from); now <= was {
		t.Fatalf("it counted from %d to %d", was, now)
	}
	stale := s

	for i, hop := range [][2]*realNode{{from, to}, {to, from}} {
		src, dst := hop[0], hop[1]
		was = count(src)
		if err := src.mgr.SaveMemory(ctx, "one"); err != nil {
			t.Fatal(err)
		}
		tenant, cell, _ := cladefs.ParseCellID(src.mgr.Get("one").MemoryCell)
		memory := cladefs.CellRef{Tenant: tenant, Cell: cell}
		plans := []cladefs.Handover{planHandOver(src, dst, disk.ref), planHandOver(src, dst, memory)}
		ahead := i == 0
		var before, after uint64
		if ahead {
			for _, h := range plans {
				before += copyAhead(src, dst, h)
			}
		}
		s = suspend(src)
		began := time.Now()
		src.takeDisk("one")
		if !ahead {
			callOffHandOver(src, dst, memory)
		}
		for _, h := range plans {
			after += handOver(src, dst, h)
		}
		if ahead && after > before/2 {
			t.Errorf("%d bytes were copied ahead, and %d more once it was suspended", before, after)
		}
		dst.setDisk("one", disk)
		if i == 0 {
			dst.cleanUp("one")
		}
		if err := resume(dst, s); err != nil {
			t.Fatalf("resume it on the other node: %v", err)
		}
		t.Logf("it ran again %v after its suspension", time.Since(began))
		if now := count(dst); now <= was || now > was+2000 {
			t.Fatalf("it counted from %d to %d", was, now)
		}
	}
	// Its first suspension is of a disk that was written to since.
	s = suspend(from)
	stale.MemoryCell = s.MemoryCell
	if err := resume(from, stale); err == nil {
		t.Error("a VM went back to before what its disk has")
	}
	if err := resume(from, s); err != nil {
		t.Errorf("resume it after a resume that failed: %v", err)
	}
	count(from)
}
