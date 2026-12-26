package worker

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/cladefs"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/kept"
	"github.com/semistrict/hotbed/internal/unit"
	"github.com/semistrict/hotbed/internal/vm"
)

// oldGuest is a guest whose hotbed-guestd knows of no hotbed-keep: it takes
// files, into a directory standing for its root.
type oldGuest struct {
	root, sock string

	mu     sync.Mutex
	refuse string // a path it takes no file at
	puts   []string
}

func newOldGuest(t *testing.T) *oldGuest {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "hb-keep-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	g := &oldGuest{root: t.TempDir(), sock: filepath.Join(sockDir, "guestd.sock")}
	ln, err := net.Listen("unix", g.sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	handle := func(name string, req proto.Message, do func() (proto.Message, error)) {
		mux.HandleFunc("/guestd.v1.GuestService/"+name, func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			defer g.mu.Unlock()
			body, _ := io.ReadAll(r.Body)
			proto.Reset(req)
			err := proto.Unmarshal(body, req)
			var res proto.Message
			if err == nil {
				res, err = do()
			}
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"code":"invalid_argument","message":"no"}`)
				return
			}
			b, _ := proto.Marshal(res)
			w.Header().Set("Content-Type", "application/proto")
			_, _ = w.Write(b)
		})
	}
	handle("Health", &guestdv1.HealthRequest{}, func() (proto.Message, error) { return &guestdv1.HealthResponse{}, nil })
	handle("Shutdown", &guestdv1.ShutdownRequest{}, func() (proto.Message, error) { return &guestdv1.ShutdownResponse{}, nil })
	put := &guestdv1.PutFileRequest{}
	handle("PutFile", put, func() (proto.Message, error) {
		g.puts = append(g.puts, put.Path)
		if g.refuse != "" && strings.HasPrefix(put.Path, g.refuse) {
			return nil, os.ErrPermission
		}
		path := filepath.Join(g.root, put.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		if put.Append {
			flags = os.O_WRONLY | os.O_APPEND
		}
		f, err := os.OpenFile(path, flags, os.FileMode(put.Mode))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		_, err = f.Write(put.Data)
		return &guestdv1.PutFileResponse{Path: put.Path}, err
	})
	del := &guestdv1.DeleteFileRequest{}
	handle("DeleteFile", del, func() (proto.Message, error) {
		return &guestdv1.DeleteFileResponse{Path: del.Path}, os.RemoveAll(filepath.Join(g.root, del.Path))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return g
}

// took is how many files the guest has been sent since took was last asked.
func (g *oldGuest) took() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := len(g.puts)
	g.puts = nil
	return n
}

// Upgrading a worker does not restart its VMs, so the commands of one that
// booted before hotbed-keep was there have it all the same: once, whole or
// not at all, and never a hotbed-guestd that is not one.
func TestVMFromBeforeHotbedKeepIsGivenIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := newOldGuest(t)
	runDir, err := os.MkdirTemp("/tmp", "hb-keeprun-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	dialer := func(string) guestd.DialFunc {
		return guestd.UnixMapDialer(map[uint32]string{guestd.ControlPort: g.sock})
	}
	// This test's binary has hotbed-keep in it, and is long, as hotbed-guestd.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	newer, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	guestdBin := filepath.Join(t.TempDir(), "hotbed-guestd")
	b := newTestVMBackendAt(t, newStrictVMCladefsClient(), newFakeVMLauncher(), t.TempDir(), runDir, dialer)
	b.mgr.UpdateConfig(func(c vm.Config) vm.Config { c.GuestdBin = guestdBin; return c }(b.mgr.Config()))
	if _, err := b.PrepareWorkspace(ctx, "ws-old", cladefs.CellRef{Tenant: 1, Cell: 100, Version: 5}, 1, false); err != nil {
		t.Fatal(err)
	}
	ensure := func(b *VMBackend, want unit.VMBoot) {
		t.Helper()
		if _, err := b.EnsureVM(ctx, "ws-old", want); err != nil {
			t.Fatal(err)
		}
	}
	onPath := filepath.Join(g.root, kept.BinDir, kept.Name)
	lacks := func(when string) {
		t.Helper()
		if _, err := os.Lstat(onPath); err == nil {
			t.Errorf("%s, a %s is on the PATH of the guest's commands", when, kept.Name)
		}
		if left, _ := filepath.Glob(filepath.Join(g.root, "run/hotbed/keep-*")); len(left) > 0 {
			t.Errorf("%s, the guest is left with %v", when, left)
		}
	}
	ensure(b, unit.VMBoot{})

	if err := os.WriteFile(guestdBin, []byte("a hotbed-guestd as old as the guest's"), 0o755); err != nil {
		t.Fatal(err)
	}
	ensure(b, unit.VMBoot{})
	ensure(b, unit.VMBoot{})
	lacks("with no newer hotbed-guestd to give")

	// The next worker, upgraded, takes the VM over; the first time the guest
	// has no room for all of it.
	if err := os.WriteFile(guestdBin, newer, 0o755); err != nil {
		t.Fatal(err)
	}
	upgraded := func() { b.mu.Lock(); clear(b.noKeep); b.mu.Unlock() }
	upgraded()
	g.took()
	ensure(b, unit.VMBoot{NoWait: true})
	if n := g.took(); n != 0 {
		t.Errorf("a file request that does not wait sent the guest %d files", n)
	}
	g.refuse = "/etc/"
	ensure(b, unit.VMBoot{})
	lacks("with only half of it given")
	g.took()
	ensure(b, unit.VMBoot{})
	if n := g.took(); n != 0 {
		t.Errorf("a VM that cannot have it was sent %d files again", n)
	}
	g.refuse = ""
	upgraded()
	ensure(b, unit.VMBoot{})

	script, err := os.ReadFile(onPath)
	if err != nil {
		t.Fatal(err)
	}
	bin := strings.TrimSuffix(strings.TrimPrefix(string(script), "#!/bin/sh\nexec "), " \"$@\"\n")
	if got, err := os.ReadFile(filepath.Join(g.root, bin)); err != nil || string(got) != string(newer) || filepath.Base(bin) != kept.Name {
		t.Errorf("%s runs %q, %d bytes (%v), want the newer hotbed-guestd's %d by that name", kept.Name, bin, len(got), err, len(newer))
	}
	for _, path := range []string{onPath, filepath.Join(g.root, bin)} {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm()&0o111 != 0o111 {
			t.Errorf("%s cannot be run by all: %v, %v", path, st, err)
		}
	}
	if profile, err := os.ReadFile(filepath.Join(g.root, guestd.ProfilePath)); err != nil || !strings.Contains(string(profile), kept.BinDir) {
		t.Errorf("a login shell there has PATH from %q (%v), without %s", profile, err, kept.BinDir)
	}

	g.took()
	ensure(b, unit.VMBoot{})
	upgraded()
	ensure(b, unit.VMBoot{})
	if n := g.took(); n != 0 {
		t.Errorf("a VM that has it was sent %d files again", n)
	}
}
