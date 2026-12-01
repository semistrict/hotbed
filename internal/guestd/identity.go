package guestd

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// resolveIdentity resolves the numeric UID/GID to use inside the guest rootfs
// for an operation requesting (user, reqUID, reqGID).
//
// When reqUID == 0 && reqGID == 0, the caller explicitly requested root (e.g.
// rootfs/base setup) and gets (0, 0).
//
// Otherwise the guest's own /etc/passwd is authoritative for the workspace
// user's numeric UID/GID. Older captured bases created before hotbed
// standardized VM base images on hotbed=1000 (e.g. bases built on cloud hosts
// whose host UID was 1001) have hotbed:x:1001:1001 in /etc/passwd and /work
// owned by 1001:1001; running numeric 1000 inside those bases causes git
// dubious-ownership errors and EACCES on /work/.hotbed/home.
//
// Resolution only reads /etc/passwd when running as root (inside a real VM) or
// when a test explicitly configures s.passwdPath, so unprivileged host unit
// tests are unaffected by the host's /etc/passwd.
func (s *Server) resolveIdentity(user string, reqUID, reqGID int) (int, int) {
	if reqUID == 0 && reqGID == 0 {
		return 0, 0
	}
	passwdPath := s.passwdPath
	if passwdPath == "" {
		if os.Geteuid() != 0 {
			return reqUID, reqGID
		}
		passwdPath = "/etc/passwd"
	}
	if user != "" {
		if uid, gid, ok := lookupPasswdUser(passwdPath, user); ok && uid > 0 {
			return uid, gid
		}
		return reqUID, reqGID
	}
	// RPCs without a username (ApplySync) still need to match older bases where
	// the workspace user and /work share a non-1000 UID (e.g. hotbed=1001).
	if uid, gid, ok := lookupPasswdUser(passwdPath, "hotbed"); ok && uid > 0 {
		if wuid, _, wok := s.statWorkDirOwner(); wok && wuid == uid {
			return uid, gid
		}
	}
	return reqUID, reqGID
}

func (s *Server) statWorkDirOwner() (int, int, bool) {
	if s.workDirOwner != nil {
		return s.workDirOwner()
	}
	if s.workDir == "" {
		return 0, 0, false
	}
	info, err := os.Stat(s.workDir)
	if err != nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

func lookupPasswdUser(passwdPath, user string) (uid, gid int, ok bool) {
	f, err := os.Open(passwdPath)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 4 || fields[0] != user {
			continue
		}
		u, uerr := strconv.Atoi(fields[2])
		g, gerr := strconv.Atoi(fields[3])
		if uerr != nil || gerr != nil || u < 0 || g < 0 {
			return 0, 0, false
		}
		return u, g, true
	}
	return 0, 0, false
}

// withResolvedRuntimeEnv updates env's XDG_RUNTIME_DIR (and default
// SCCACHE_SERVER_UDS beneath it) when resolveIdentity mapped reqUID to a
// different guest UID and env carried the default <runDir>/user/<reqUID> value,
// then applies withDefaultRuntimeEnv.
func (s *Server) withResolvedRuntimeEnv(env []string, reqUID, uid int, runtimeDir string) []string {
	if runtimeDir != "" && reqUID > 0 && uid != reqUID && s.runDir != "" {
		oldDir := filepath.Join(s.runDir, "user", strconv.Itoa(reqUID))
		oldRuntime := "XDG_RUNTIME_DIR=" + oldDir
		oldSccache := "SCCACHE_SERVER_UDS=" + filepath.Join(oldDir, "sccache.sock")
		var out []string
		for i, kv := range env {
			var repl string
			switch kv {
			case oldRuntime:
				repl = "XDG_RUNTIME_DIR=" + runtimeDir
			case oldSccache:
				repl = "SCCACHE_SERVER_UDS=" + filepath.Join(runtimeDir, "sccache.sock")
			default:
				continue
			}
			if out == nil {
				out = make([]string, len(env))
				copy(out, env)
			}
			out[i] = repl
		}
		if out != nil {
			return out
		}
	}
	return withDefaultRuntimeEnv(env, runtimeDir)
}
