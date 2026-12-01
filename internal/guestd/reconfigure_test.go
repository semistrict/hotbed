package guestd

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

func TestReconfigureNetworkRPC(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "hb-gd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "guestd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var gotCIDR, gotGW string
	var failErr error
	srv, err := NewServer(ServerConfig{
		WorkDir:  t.TempDir(),
		StateDir: t.TempDir(),
		RunDir:   t.TempDir(),
		ReconfigureNet: func(_ context.Context, cidr, gateway string) error {
			gotCIDR, gotGW = cidr, gateway
			return failErr
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	hs := &http.Server{Handler: srv.Handler()}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() { _ = hs.Close() })

	cl := NewClient(UnixMapDialer(map[uint32]string{ControlPort: sock}))
	if err := cl.ReconfigureNetwork(t.Context(), "10.200.0.22", "255.255.255.252", "10.200.0.21"); err != nil {
		t.Fatalf("ReconfigureNetwork: %v", err)
	}
	if gotCIDR != "10.200.0.22/30" || gotGW != "10.200.0.21" {
		t.Fatalf("got (%q, %q), want (10.200.0.22/30, 10.200.0.21)", gotCIDR, gotGW)
	}

	// Invalid IP or netmask must be rejected before calling hook.
	if _, err := srv.ReconfigureNetwork(context.Background(), &guestdv1.ReconfigureNetworkRequest{
		Ip:      "not-an-ip",
		Netmask: "255.255.255.252",
		Gateway: "10.200.0.21",
	}); err == nil {
		t.Fatal("expected error for invalid guest IP")
	}
	if _, err := srv.ReconfigureNetwork(context.Background(), &guestdv1.ReconfigureNetworkRequest{
		Ip:      "10.200.0.22",
		Netmask: "255.255.255.252",
		Gateway: "",
	}); err == nil {
		t.Fatal("expected error for missing gateway")
	}

	// Hook errors must propagate cleanly.
	failErr = errors.New("netlink failed")
	if err := cl.ReconfigureNetwork(t.Context(), "10.200.0.22", "255.255.255.252", "10.200.0.21"); err == nil {
		t.Fatal("expected error from failing reconfigure hook")
	}
}
