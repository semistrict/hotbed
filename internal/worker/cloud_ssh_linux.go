package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// InstallCloudSSHKey is confined to the files that cloud/bootstrap.ts sets
// up for SSH. It never enables sshd, creates files or changes permissions.
func (s *Service) InstallCloudSSHKey(ctx context.Context, req *pb.InstallCloudSSHKeyRequest) (*pb.CloudSSHKeyResult, error) {
	cfg := &s.E.cfg
	if cfg.ControllerNodeID == "" || !s.isController(ctx) || cfg.NodeID == "" ||
		req.GetNodeId() != cfg.NodeID || cfg.Host == "" || req.GetHostname() != cfg.Host {
		return nil, api.Errorf(api.CodeNotAuthorized, "only the controller may install a key on its named cloud node")
	}
	key, err := cloudPublicKey(req.PublicKey)
	if err != nil || req.PublicKey != strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) {
		return nil, api.Errorf(api.CodeInvalidArgs, "expected one canonical Ed25519 public key")
	}
	conf, err := os.ReadFile("/etc/ssh/sshd_config.d/10-hotbed.conf")
	if err != nil || string(conf) != "PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin prohibit-password\n" {
		return nil, api.Errorf(api.CodeNotInitialized, "this host lacks the Hotbed cloud key-only SSH configuration")
	}
	pub, err := os.ReadFile("/etc/ssh/ssh_host_ed25519_key.pub")
	if err != nil {
		return nil, fmt.Errorf("read SSH public host key: %w", err)
	}
	host, err := cloudPublicKey(string(pub))
	if err != nil {
		return nil, fmt.Errorf("invalid SSH public host key: %w", err)
	}
	added, err := appendCloudKey("/root/.ssh", 0, key)
	if err != nil {
		return nil, err
	}
	slog.Info("authorized cloud SSH key", "actor", req.Actor, "fingerprint", ssh.FingerprintSHA256(key), "added", added)
	return &pb.CloudSSHKeyResult{Added: added, HostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(host)))}, nil
}

func cloudPublicKey(line string) (ssh.PublicKey, error) {
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(rest) != 0 || len(options) != 0 || key.Type() != ssh.KeyAlgoED25519 {
		return nil, fmt.Errorf("expected one Ed25519 public key")
	}
	return key, nil
}

// Open the existing file relative to its checked directory. Reject links and
// unsafe ownership instead of repairing a host that differs from bootstrap.
func appendCloudKey(dir string, uid uint32, key ssh.PublicKey) (bool, error) {
	d, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer unix.Close(d)
	var st unix.Stat_t
	if err := unix.Fstat(d, &st); err != nil || st.Uid != uid || st.Mode&0022 != 0 {
		return false, api.Errorf(api.CodeConflict, "unsafe SSH directory")
	}
	fd, err := unix.Openat(d, "authorized_keys", unix.O_RDWR|unix.O_APPEND|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("open authorized_keys: %w", err)
	}
	f := os.NewFile(uintptr(fd), "authorized_keys")
	defer f.Close()
	if err := unix.Fstat(fd, &st); err != nil || st.Uid != uid || st.Mode&0022 != 0 || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return false, api.Errorf(api.CodeConflict, "unsafe authorized_keys")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false, api.Errorf(api.CodeConflict, "lock authorized_keys: %v", err)
	}
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return false, err
	}
	if len(data) == 0 || len(data) > maxSize {
		return false, api.Errorf(api.CodeConflict, "empty or oversized authorized_keys")
	}
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		existing, _, options, _, err := ssh.ParseAuthorizedKey(line)
		if err == nil && bytes.Equal(existing.Marshal(), key.Marshal()) {
			if len(options) != 0 {
				return false, api.Errorf(api.CodeConflict, "key already has SSH restrictions; refusing to grant unrestricted access")
			}
			return false, nil
		}
	}
	line := ssh.MarshalAuthorizedKey(key)
	if data[len(data)-1] != '\n' {
		line = append([]byte{'\n'}, line...)
	}
	if _, err := f.Write(line); err != nil {
		return false, err
	}
	return true, f.Sync()
}
