package guestd

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/api"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

// The worker is told what went wrong in the guest, whatever kind of error it
// was there.
func TestErrorsReachTheWorkerWithTheirMessage(t *testing.T) {
	// Short: a socket's path is at most 104 bytes on macOS.
	dir, err := os.MkdirTemp("/tmp", "hb-err-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "ctrl.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var fails error
	srv, err := NewServer(ServerConfig{
		WorkDir: t.TempDir(), StateDir: t.TempDir(), RunDir: t.TempDir(),
		CopyDisk: func(context.Context, *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
			return nil, fails
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeControl(t.Context(), ln) }()
	client := NewClient(UnixMapDialer(map[uint32]string{ControlPort: sock}))

	fails = fmt.Errorf("mount /dev/vext1: %w", os.ErrPermission)
	if _, err := client.CopyDisk(t.Context(), "from", "to"); api.FromConnect(err) == nil || api.FromConnect(err).Message != fails.Error() {
		t.Errorf("an error of the system's came as %v, want %q", err, fails)
	}
	fails = fmt.Errorf("copy: %w", api.Errorf(api.CodeInvalidArgs, "no disk %q", "to").WithSuggestion("attach it"))
	if _, err := client.CopyDisk(t.Context(), "from", "to"); api.CodeOf(err) != api.CodeInvalidArgs || api.FromConnect(err).Suggestion != "attach it" {
		t.Errorf("an error of hotbed's came as %v, want its code and suggestion", err)
	}
	fails = fmt.Errorf("copy: %w", context.DeadlineExceeded)
	if _, err := client.CopyDisk(t.Context(), "from", "to"); connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		t.Errorf("a guest out of time came as %v, want Connect's code for that", err)
	}
}
