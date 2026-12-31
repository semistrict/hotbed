package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/httpx"
)

const cloudTestKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEB"

func TestCloudSSHRequiresControllerAndExactTarget(t *testing.T) {
	s := &Service{E: &Engine{cfg: EngineConfig{ControllerNodeID: "controller", NodeID: "worker", Host: "host"}}}
	for _, tc := range []struct{ peer, node, host string }{
		{"other", "worker", "host"}, {"controller", "other", "host"}, {"controller", "worker", "other"},
	} {
		ctx := httpx.WithPeer(t.Context(), httpx.Peer{NodeID: tc.peer})
		_, err := s.InstallCloudSSHKey(ctx, &pb.InstallCloudSSHKeyRequest{NodeId: tc.node, Hostname: tc.host})
		if e, ok := err.(*api.Error); !ok || e.Code != api.CodeNotAuthorized {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestCloudSSHAppend(t *testing.T) {
	key, err := cloudPublicKey(cloudTestKey)
	if err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Geteuid())
	const before = "# keep\nssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgIC another"
	for _, tc := range []struct {
		name, initial, want string
		reject              bool
	}{
		{"no newline", before, before + "\n" + cloudTestKey + "\n", false},
		{"newline", before + "\n", before + "\n" + cloudTestKey + "\n", false},
		{"existing", cloudTestKey + " old", cloudTestKey + " old", false},
		{"restricted", "restrict " + cloudTestKey, "restrict " + cloudTestKey, true},
		{"empty", "", "", true},
		{"symlink", before, before, true},
		{"hardlink", before, before, true},
		{"writable", before, before, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "authorized_keys")
			if err := os.WriteFile(path, []byte(tc.initial), 0600); err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "symlink":
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".original", path); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(path, path+".link"); err != nil {
					t.Fatal(err)
				}
			case "writable":
				if err := os.Chmod(path, 0666); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				added, err := appendCloudKey(dir, uid, key)
				if (err != nil) != tc.reject || added != (i == 0 && tc.want != tc.initial) {
					t.Fatalf("added=%v err=%v", added, err)
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != tc.want {
					t.Fatalf("authorized_keys=%q err=%v", got, err)
				}
			}
		})
	}
}
