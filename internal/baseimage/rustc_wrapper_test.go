package baseimage

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func extractWrapperC(t *testing.T) string {
	t.Helper()
	const startMarker = "cat > \"$tmp/wrapper.c\" <<'WRAPPER_C_EOF'\n"
	const endMarker = "\nWRAPPER_C_EOF"
	start := strings.Index(hotbedRustcWrapperProvision, startMarker)
	if start < 0 {
		t.Fatal("start marker not found in hotbedRustcWrapperProvision")
	}
	rest := hotbedRustcWrapperProvision[start+len(startMarker):]
	end := strings.Index(rest, endMarker)
	if end < 0 {
		t.Fatal("end marker not found in hotbedRustcWrapperProvision")
	}
	return rest[:end]
}

func TestHotbedRustcWrapperProvisionNoPercent(t *testing.T) {
	if strings.Contains(hotbedRustcWrapperProvision, "%") {
		t.Fatalf("hotbedRustcWrapperProvision contains '%%' which would break fmt.Sprintf interpolation")
	}
}

func TestHotbedRustcWrapperBehavior(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only test (compiles and runs wrapper against guest layout)")
	}
	gcc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("gcc not available")
	}

	tmp := t.TempDir()
	srcPath := filepath.Join(tmp, "wrapper.c")
	binPath := filepath.Join(tmp, "hotbed-rustc-wrapper")
	// Observe whether the wrapper delegates without starting a real cache server.
	fakeCache := filepath.Join(tmp, "sccache")
	if err := os.WriteFile(fakeCache, []byte("#!/bin/sh\necho CACHE \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	src := strings.ReplaceAll(extractWrapperC(t), "/usr/local/bin/sccache", fakeCache)
	if err := os.WriteFile(srcPath, []byte(src), 0644); err != nil {
		t.Fatalf("write wrapper.c: %v", err)
	}
	if out, err := exec.Command(gcc, "-O2", "-Wall", "-Werror", srcPath, "-o", binPath).CombinedOutput(); err != nil {
		t.Fatalf("gcc compile failed: %v\n%s", err, out)
	}

	// Fake rustc that prints a distinct sentinel,
	// so reaching this script proves sccache was bypassed.
	fakeRustc := filepath.Join(tmp, "fake-rustc")
	if err := os.WriteFile(fakeRustc, []byte("#!/bin/sh\necho DIRECT_EXEC \"$@\"\n"), 0755); err != nil {
		t.Fatalf("write fake-rustc: %v", err)
	}

	run := func(env []string) (string, error) {
		cmd := exec.Command(binPath, fakeRustc, "input.rs")
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	if os.Geteuid() != 0 {
		t.Run("version probes bypass cache", func(t *testing.T) {
			for _, flag := range []string{"-vV", "-V", "--version"} {
				cmd := exec.Command(binPath, fakeRustc, flag)
				cmd.Env = append(os.Environ(), "SCCACHE_DIR="+tmp, "SCCACHE_SERVER_UDS=")
				out, err := cmd.CombinedOutput()
				if err != nil || strings.TrimSpace(string(out)) != "DIRECT_EXEC "+flag {
					t.Errorf("%s: got %q, %v", flag, out, err)
				}
			}
			got, err := run([]string{"SCCACHE_DIR=" + tmp, "SCCACHE_SERVER_UDS="})
			if err != nil || got != "CACHE "+fakeRustc+" input.rs" {
				t.Fatalf("compilation: got %q, %v", got, err)
			}
		})

		// 1. Unwritable SCCACHE_DIR bypasses sccache (when non-root).
		roDir := filepath.Join(tmp, "ro-cache")
		if err := os.Mkdir(roDir, 0500); err != nil {
			t.Fatalf("mkdir ro-cache: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0700) })

		got, err := run([]string{"SCCACHE_DIR=" + roDir, "SCCACHE_SERVER_UDS="})
		if err != nil {
			t.Fatalf("unwritable SCCACHE_DIR failed: %v (out=%q)", err, got)
		}
		if got != "DIRECT_EXEC input.rs" {
			t.Fatalf("unwritable SCCACHE_DIR output = %q, want %q", got, "DIRECT_EXEC input.rs")
		}

		// 2. SCCACHE_SERVER_UDS owned by another UID (/etc/passwd is root-owned) bypasses sccache.
		rwDir := filepath.Join(tmp, "rw-cache")
		if err := os.Mkdir(rwDir, 0700); err != nil {
			t.Fatalf("mkdir rw-cache: %v", err)
		}
		got, err = run([]string{"SCCACHE_DIR=" + rwDir, "SCCACHE_SERVER_UDS=/etc/passwd"})
		if err != nil {
			t.Fatalf("foreign-UID SCCACHE_SERVER_UDS failed: %v (out=%q)", err, got)
		}
		if got != "DIRECT_EXEC input.rs" {
			t.Fatalf("foreign-UID SCCACHE_SERVER_UDS output = %q, want %q", got, "DIRECT_EXEC input.rs")
		}

		// 3. SCCACHE_SERVER_UDS inside an inaccessible directory (EACCES) bypasses sccache.
		lockedDir := filepath.Join(tmp, "locked-run")
		if err := os.Mkdir(lockedDir, 0000); err != nil {
			t.Fatalf("mkdir locked-run: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0700) })
		got, err = run([]string{"SCCACHE_DIR=" + rwDir, "SCCACHE_SERVER_UDS=" + filepath.Join(lockedDir, "sccache.sock")})
		if err != nil {
			t.Fatalf("EACCES SCCACHE_SERVER_UDS failed: %v (out=%q)", err, got)
		}
		if got != "DIRECT_EXEC input.rs" {
			t.Fatalf("EACCES SCCACHE_SERVER_UDS output = %q, want %q", got, "DIRECT_EXEC input.rs")
		}
	}

	// 4. Root invocation via passwordless sudo (when available in VM) bypasses sccache.
	if sudoPath, err := exec.LookPath("sudo"); err == nil {
		if err := exec.Command(sudoPath, "-n", "true").Run(); err == nil {
			rwDir := filepath.Join(tmp, "root-cache")
			if err := os.Mkdir(rwDir, 0777); err != nil {
				t.Fatalf("mkdir root-cache: %v", err)
			}
			cmd := exec.Command(sudoPath, "-n", "env", "SCCACHE_DIR="+rwDir, "SCCACHE_SERVER_UDS=", binPath, fakeRustc, "input.rs")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("sudo root bypass failed: %v\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != "DIRECT_EXEC input.rs" {
				t.Fatalf("sudo root bypass output = %q, want %q", got, "DIRECT_EXEC input.rs")
			}
		}
	}
}
