package guestd

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/pty"
	"github.com/semistrict/hotbed/internal/unit"
)

// Interactive vsock shell, TCP port proxy and git-auth bridge served by
// hotbed-guestd inside the VM.

// ServeShell accepts interactive shell connections on ln (ShellPort) until ctx ends.
func (s *Server) ServeShell(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.handleShellConn(ctx, conn)
	}
}

func (s *Server) handleShellConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	var req ShellOpenRequest
	if err := readJSONFrame(conn, frameOpen, &req); err != nil {
		_ = writeFrame(conn, frameError, []byte(err.Error()))
		return
	}
	argv := req.Argv
	if len(argv) == 0 {
		argv = []string{"/bin/bash", "-l"}
	}
	dir := s.resolveWorkDir(req.Dir)

	var writeMu sync.Mutex
	send := func(typ byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeFrame(conn, typ, payload)
	}

	uid, gid := s.resolveIdentity(req.User, req.UID, req.GID)
	runtimeDir := s.ensureRuntimeDir(uid, gid)
	env := append([]string(nil), req.Env...)
	if req.Term != "" {
		env = append(env, "TERM="+req.Term)
	}
	env = s.withResolvedRuntimeEnv(env, req.UID, uid, runtimeDir)
	cmd, err := commandWithEnv(argv, env)
	if err != nil {
		_ = send(frameError, []byte("start shell: "+err.Error()))
		return
	}
	cmd.Dir = dir
	attr := &syscall.SysProcAttr{}
	if (uid > 0 || gid > 0) && os.Geteuid() == 0 {
		attr.Credential = &syscall.Credential{
			Uid: uint32(uid),
			Gid: uint32(gid),
		}
	}

	if req.PTY {
		master, slave, _, err := pty.Open()
		if err != nil {
			_ = send(frameError, []byte("open pty: "+err.Error()))
			return
		}
		cols, rows := req.Cols, req.Rows
		if cols == 0 {
			cols = 80
		}
		if rows == 0 {
			rows = 24
		}
		_ = pty.Resize(master, cols, rows)

		attr.Setsid = true
		attr.Setctty = true
		cmd.SysProcAttr = attr
		cmd.Stdin = slave
		cmd.Stdout = slave
		cmd.Stderr = slave
		if err := cmd.Start(); err != nil {
			_ = slave.Close()
			_ = master.Close()
			_ = send(frameError, []byte("start shell: "+err.Error()))
			return
		}
		group := unit.NewProcGroup(cmd)

		// Pump PTY master -> host.
		outDone := make(chan struct{})
		go func() {
			defer close(outDone)
			buf := make([]byte, 16<<10)
			for {
				n, err := master.Read(buf)
				if n > 0 {
					if send(frameData, buf[:n]) != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()

		// Pump host -> PTY master & handle resize frames.
		go func() {
			for {
				typ, payload, err := readFrame(conn)
				if err != nil {
					_ = group.Signal(syscall.SIGHUP)
					_ = master.Close()
					return
				}
				switch typ {
				case frameData:
					if len(payload) > 0 {
						_, _ = master.Write(payload)
					}
				case frameResize:
					if len(payload) == 4 {
						c := binary.BigEndian.Uint16(payload[0:2])
						rw := binary.BigEndian.Uint16(payload[2:4])
						_ = pty.Resize(master, c, rw)
					}
				case frameCloseStdin:
					// PTY has no half-close; send EOT if needed or ignore.
				}
			}
		}()

		waitErr := group.Wait(false)
		// What it wrote last is still in its terminal: the pump reads it
		// before guestd lets go, then reads on to EIO/EOF once nothing
		// holds the terminal. Bound the wait in case a grandchild kept the
		// slave open.
		if unread := releaseTerminal(slave, outDone); unread > 0 {
			s.log.Warn("a shell's terminal output went unread after it exited", "unreadBytes", unread)
		}
		select {
		case <-outDone:
		case <-time.After(250 * time.Millisecond):
			_ = master.Close()
			<-outDone
		}
		_ = master.Close()
		var code [4]byte
		binary.BigEndian.PutUint32(code[:], uint32(int32(exitCodeOf(waitErr))))
		_ = send(frameExit, code[:])
		return
	}

	// Piped (non-PTY) shell.
	attr.Setpgid = true
	cmd.SysProcAttr = attr
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		_ = send(frameError, []byte(err.Error()))
		return
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = send(frameError, []byte(err.Error()))
		return
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		_ = send(frameError, []byte(err.Error()))
		return
	}
	cmd.Stdout = outW
	cmd.Stderr = errW
	if err := cmd.Start(); err != nil {
		_ = outR.Close()
		_ = outW.Close()
		_ = errR.Close()
		_ = errW.Close()
		_ = send(frameError, []byte("start shell: "+err.Error()))
		return
	}
	_ = outW.Close()
	_ = errW.Close()
	group := unit.NewProcGroup(cmd)

	var outWG sync.WaitGroup
	pump := func(r io.Reader, typ byte) {
		defer outWG.Done()
		buf := make([]byte, 16<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if send(typ, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	outWG.Add(2)
	go pump(outR, frameData)
	go pump(errR, frameStderr)

	go func() {
		for {
			typ, payload, err := readFrame(conn)
			if err != nil {
				_ = stdinPipe.Close()
				_ = group.Signal(syscall.SIGTERM)
				return
			}
			switch typ {
			case frameData:
				if len(payload) > 0 {
					_, _ = stdinPipe.Write(payload)
				}
			case frameCloseStdin:
				_ = stdinPipe.Close()
			}
		}
	}()

	waitErr := group.Wait(false)
	drained := make(chan struct{})
	go func() {
		outWG.Wait()
		close(drained)
	}()
	timer := time.NewTimer(250 * time.Millisecond)
	select {
	case <-drained:
		timer.Stop()
	case <-timer.C:
		_ = outR.Close()
		_ = errR.Close()
		<-drained
	}
	_ = outR.Close()
	_ = errR.Close()
	var code [4]byte
	binary.BigEndian.PutUint32(code[:], uint32(int32(exitCodeOf(waitErr))))
	_ = send(frameExit, code[:])
}

// ServeTCPProxy accepts host-initiated dev-server proxy connections on ln
// (TCPProxyPort), dials 127.0.0.1:<port> inside the guest, and bridges bytes.
func (s *Server) ServeTCPProxy(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go handleTCPProxyConn(conn)
	}
}

func handleTCPProxyConn(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var req TCPDialRequest
	if err := json.Unmarshal(line, &req); err != nil || req.Port == 0 {
		_ = json.NewEncoder(conn).Encode(TCPDialResponse{OK: false, Err: "invalid port"})
		return
	}
	target, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", req.Port), 5*time.Second)
	if err != nil {
		_ = json.NewEncoder(conn).Encode(TCPDialResponse{OK: false, Err: err.Error()})
		return
	}
	defer target.Close()
	if err := json.NewEncoder(conn).Encode(TCPDialResponse{OK: true}); err != nil {
		return
	}
	BridgeConns(&bufferedConn{Conn: conn, r: br}, target)
}

// StartGitAuthBridge exposes a local Unix socket at sockPath inside the guest
// (e.g. /run/hotbed/git-auth/git-cred.sock) and forwards every connection to
// dialHost (vsock CID 2, GitAuthPort on Firecracker).
func StartGitAuthBridge(ctx context.Context, sockPath string, dialHost func() (net.Conn, error)) error {
	dir := filepath.Dir(sockPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "git-credential-helper"), []byte(gitops.GitCredentialHelperScript(sockPath)), 0o755); err != nil {
		return fmt.Errorf("write git credential helper: %w", err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return err
	}
	_ = os.Chmod(sockPath, 0o666)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func(local net.Conn) {
			defer local.Close()
			remote, err := dialHost()
			if err != nil {
				return
			}
			defer remote.Close()
			BridgeConns(local, remote)
		}(c)
	}
}

// DefaultREAPIBazelrcPath is the guest path where hotbed-guestd writes a
// ready-to-use Bazel config pointing at the bridged REAPI v2 loopback endpoint.
const DefaultREAPIBazelrcPath = "/run/hotbed/reapi/bazelrc"

// StartREAPIBridge writes a ready-to-use Bazel helper config at
// DefaultREAPIBazelrcPath and exposes a loopback TCP listener at listenAddr
// (e.g. 127.0.0.1:8980) forwarding every connection to dialHost (vsock CID 2,
// REAPIPort).
func StartREAPIBridge(ctx context.Context, listenAddr string, dialHost func() (net.Conn, error)) error {
	dir := filepath.Dir(DefaultREAPIBazelrcPath)
	if err := os.MkdirAll(dir, 0o755); err == nil {
		content := fmt.Sprintf(
			"# Auto-generated by hotbed-guestd for distributed builds (REAPI v2 + R2 CAS).\n"+
				"build:hotbed --remote_executor=grpc://%s\n"+
				"build:hotbed --remote_cache_compression\n"+
				"build:hotbed --remote_download_toplevel\n",
			listenAddr,
		)
		_ = os.WriteFile(DefaultREAPIBazelrcPath, []byte(content), 0o644)
	}
	return StartTCPBridge(ctx, listenAddr, dialHost)
}

// StartTCPBridge listens on a guest loopback TCP address (e.g. 127.0.0.1:8980)
// and forwards every connection to dialHost (vsock CID 2, REAPIPort on Firecracker).
func StartTCPBridge(ctx context.Context, listenAddr string, dialHost func() (net.Conn, error)) error {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func(local net.Conn) {
			defer local.Close()
			remote, err := dialHost()
			if err != nil {
				return
			}
			defer remote.Close()
			BridgeConns(local, remote)
		}(c)
	}
}

// BridgeConns copies bytes both ways between a and b until each direction has
// ended, then returns. When a direction ends, the connection it was writing to
// is half-closed (CloseWrite) if it can be, so the peer sees EOF while its own
// replies still flow back. It closes neither connection.
func BridgeConns(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
}
