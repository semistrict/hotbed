package vm

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/guestd"
)

type fakeMemoryCells struct {
	mu      sync.Mutex
	served  []string
	deleted []string
	onServe func(cellID, socketPath string, deadline time.Duration) error
}

func (f *fakeMemoryCells) CreateMemoryCell(context.Context, uint64) (string, error) {
	return "1/77", nil
}

func (f *fakeMemoryCells) ServeMemoryCell(_ context.Context, cellID, socketPath string, deadline time.Duration) error {
	f.mu.Lock()
	f.served = append(f.served, cellID)
	hook := f.onServe
	f.mu.Unlock()
	if hook != nil {
		return hook(cellID, socketPath, deadline)
	}
	return nil
}

func (f *fakeMemoryCells) DeleteMemoryCell(_ context.Context, cellID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, cellID)
	return nil
}

// suspendRig is a manager of machined VMs whose guests all answer.
type suspendRig struct {
	*Manager
	client  *fakeMachinedClient
	cells   *fakeMemoryCells
	sockDir string
}

func newSuspendRig(t *testing.T) *suspendRig {
	t.Helper()
	images := t.TempDir()
	kernel, guestdBin := filepath.Join(images, "vmlinux"), filepath.Join(images, "hotbed-guestd")
	writeTestFile(t, kernel, "fake-kernel")
	writeTestFile(t, guestdBin, "fake-guestd")
	ctrl := filepath.Join(shortSockDir(t), "ctrl.sock")
	ln, err := net.Listen("unix", ctrl)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv, err := guestd.NewServer(guestd.ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeControl(t.Context(), ln) }()

	r := &suspendRig{client: newFakeMachinedClient(), cells: &fakeMemoryCells{}, sockDir: shortSockDir(t)}
	vmm := NewMachined(r.client, images, WithMachinedGOOS("linux"), WithMachinedMemoryCells(r.cells, r.sockDir))
	r.Manager, err = NewManager(Config{RunDir: shortSockDir(t), KernelPath: kernel, GuestdBin: guestdBin, CPUTemplate: "T2A"},
		WithVMM(vmm), WithDialerFactory(func(string) guestd.DialFunc {
			return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: ctrl})
		}))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// did returns the calls made of machined since the last did, without the VM's name.
func (r *suspendRig) did() string {
	r.client.mu.Lock()
	defer r.client.mu.Unlock()
	var calls []string
	for _, c := range r.client.calls {
		name, _, _ := strings.Cut(c, "Machine:")
		calls = append(calls, name)
	}
	r.client.calls = nil
	return strings.Join(calls, " ")
}

// wantTidy fails the test if a saved state was left behind, or a memory cell
// was deleted.
func (r *suspendRig) wantTidy(t *testing.T) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(r.sockDir, "suspend-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if len(r.cells.deleted) != 0 {
		t.Errorf("deleted the memory cells %v", r.cells.deleted)
	}
}

func TestSuspendAndResume(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	from, to := newSuspendRig(t), newSuspendRig(t)
	if !from.CanSuspend() {
		t.Fatal("machined with memory cells cannot suspend")
	}
	if _, err := from.Start(ctx, LaunchSpec{ID: "one", CellHostPath: "1/50", VCPUs: 2, MemMiB: 1024}); err != nil {
		t.Fatal(err)
	}
	from.did()

	if err := from.SaveMemory(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if got, want := from.did(), "Pause Snapshot Resume"; got != want {
		t.Errorf("SaveMemory called %q, want %q", got, want)
	}
	s, err := from.Suspend(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := from.did(), "Pause Snapshot Delete"; got != want {
		t.Errorf("Suspend called %q, want %q", got, want)
	}
	if s.MemoryCell != "1/77" || s.VCPUs != 2 || s.MemMiB != 1024 || s.CPUTemplate != "T2A" {
		t.Errorf("suspended as %+v", s)
	}
	if from.Get("one") != nil {
		t.Error("a suspended VM still counts as running")
	}
	from.wantTidy(t)

	// On another host, and back on this one, the same cell serves.
	for _, r := range []*suspendRig{to, from} {
		inst, err := r.Resume(ctx, ResumeSpec{SuspendedVM: s, ID: "one", CellHostPath: "1/50"})
		if err != nil {
			t.Fatal(err)
		}
		if inst.MemoryCell != "1/77" || inst.VCPUs != 2 || inst.MemMiB != 1024 || r.Get("one") != inst {
			t.Errorf("resumed as %+v", inst)
		}
		if got := r.cells.served[len(r.cells.served)-1]; got != "1/77" {
			t.Errorf("served the memory cell %s", got)
		}
		req := r.client.restoreReqs[0]
		if !req.GetResume() || req.GetRoot().GetTenant() != 1 || req.GetRoot().GetCell() != 5*32 || req.GetMemoryBackendSocket() == "" ||
			!slices.Equal(req.GetVsockListenPorts(), guestd.HostBridgePorts()) {
			t.Errorf("restored by %+v", req)
		}
		r.wantTidy(t)
	}
}

func TestSuspendThatFailsHasTheVMRunOn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newSuspendRig(t)
	if _, err := r.Start(ctx, LaunchSpec{ID: "one", CellHostPath: "1/50", MemMiB: 1024}); err != nil {
		t.Fatal(err)
	}
	r.did()
	broken := errors.New("no room")
	r.client.snapErr = broken
	if _, err := r.Suspend(ctx, "one"); !errors.Is(err, broken) {
		t.Errorf("suspend: %v, want %v", err, broken)
	}
	if got, want := r.did(), "Pause Snapshot Resume"; got != want {
		t.Errorf("called %q, want %q", got, want)
	}
	if r.Get("one") == nil {
		t.Error("the VM is gone")
	}
	r.wantTidy(t)
}

// A resume that fails can be tried again, here or on the host the VM came from.
func TestResumeThatFailsKeepsTheMemory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newSuspendRig(t)
	if _, err := r.Start(ctx, LaunchSpec{ID: "one", CellHostPath: "1/50", MemMiB: 1024}); err != nil {
		t.Fatal(err)
	}
	s, err := r.Suspend(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	spec := ResumeSpec{SuspendedVM: s, ID: "one", CellHostPath: "1/50"}
	broken := errors.New("no such CPU")
	r.client.restoreErr = broken
	if _, err := r.Resume(ctx, spec); !errors.Is(err, broken) {
		t.Errorf("resume: %v, want %v", err, broken)
	}
	r.wantTidy(t)
	r.client.restoreErr = nil
	if _, err := r.Resume(ctx, spec); err != nil {
		t.Errorf("resume it again: %v", err)
	}
	spec.State = []byte("not machined's")
	spec.ID = "two"
	if _, err := r.Resume(ctx, spec); err == nil {
		t.Error("resumed from a state that is not machined's")
	}
}

func TestCannotSuspend(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m, err := NewManager(Config{RunDir: t.TempDir()}, WithVMM(NewMachined(newFakeMachinedClient(), t.TempDir(), WithMachinedGOOS("linux"))))
	if err != nil {
		t.Fatal(err)
	}
	if m.CanSuspend() {
		t.Error("machined without memory cells can suspend")
	}
	r := newSuspendRig(t)
	r.SeedInstanceForTest(&Instance{ID: "nested", MemoryCell: "1/77", NestedKVM: true})
	if _, err := r.Suspend(ctx, "nested"); !errors.Is(err, ErrCannotSuspend) {
		t.Errorf("suspend a VM that may run VMs: %v, want %v", err, ErrCannotSuspend)
	}
	if got := r.did(); got != "" {
		t.Errorf("called %q", got)
	}
}
