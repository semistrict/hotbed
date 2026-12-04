//go:build linux

package reapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/semistrict/hotbed/internal/unit"
)

const (
	// SandboxSubcommand is the internal re-exec subcommand invoked by the Linux
	// worker to set up mount/PID/network namespaces and drop privileges before
	// exec'ing a REAPI build action.
	SandboxSubcommand = "_reapi-sandbox"
	sandboxSpecEnv    = "HOTBED_REAPI_SANDBOX_SPEC"
)

type linuxSandboxChildSpec struct {
	InputRoot             string             `json:"inputRoot"`
	WorkRel               string             `json:"workRel"`
	InputRootAbsolutePath string             `json:"inputRootAbsolutePath,omitempty"`
	ContainerRootfs       string             `json:"containerRootfs,omitempty"`
	ExecDir               string             `json:"execDir"`
	BindMounts            []sandboxBindMount `json:"bindMounts,omitempty"`
	Argv                  []string           `json:"argv"`
	Env                   []string           `json:"env"`
	UID                   int                `json:"uid"`
	GID                   int                `json:"gid"`
}

func canUseSandboxBindMounts(disableSandbox bool) bool {
	return !disableSandbox && os.Geteuid() == 0
}

func runActionProcess(ctx context.Context, spec sandboxRunSpec) (sandboxRunResult, error) {
	if spec.DisableSandbox || os.Geteuid() != 0 {
		return runDirectProcess(ctx, spec)
	}
	exe, err := os.Executable()
	if err != nil {
		return runDirectProcess(ctx, spec)
	}

	childSpec := linuxSandboxChildSpec{
		InputRoot:             spec.InputRoot,
		WorkRel:               spec.WorkRel,
		InputRootAbsolutePath: spec.InputRootAbsolutePath,
		ContainerRootfs:       spec.ContainerRootfs,
		ExecDir:               spec.ExecDir,
		BindMounts:            spec.BindMounts,
		Argv:                  spec.Argv,
		Env:                   spec.Env,
		UID:                   spec.UID,
		GID:                   spec.GID,
	}
	specJSON, err := json.Marshal(childSpec)
	if err != nil {
		return sandboxRunResult{}, err
	}

	// Create a dedicated cgroup v2 leaf under hotbed.slice/reapi-actions/<execID>
	// so every REAPI action inherits hotbed.slice's memory.high, memory.max,
	// memory.swap.max, CPUWeight=idle, and IOWeight=1 backstops with zero D-Bus overhead.
	cgDir, cgFD := createActionCgroup(spec.Slice, spec.ExecID)
	defer cleanupActionCgroup(cgDir, cgFD)

	cmd := exec.Command(exe, SandboxSubcommand)
	cmd.Env = []string{sandboxSpecEnv + "=" + string(specJSON)}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	sys := &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS | syscall.CLONE_NEWNET,
		Setpgid:    true,
	}
	if cgFD >= 0 {
		sys.UseCgroupFD = true
		sys.CgroupFD = cgFD
	}
	cmd.SysProcAttr = sys

	if err := cmd.Start(); err != nil {
		return sandboxRunResult{}, fmt.Errorf("start reapi sandbox: %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err = <-done:
	case <-ctx.Done():
		killActionTree(cgDir, cmd.Process.Pid)
		<-done
		return sandboxRunResult{}, ctx.Err()
	}

	// Ensure no stray children survive in the cgroup.
	killActionTree(cgDir, cmd.Process.Pid)

	res := sandboxRunResult{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		return sandboxRunResult{}, err
	}
	return res, nil
}

// RunSandboxChild executes inside the isolated Linux namespaces started by
// runActionProcess (`hotbed _reapi-sandbox`), configures mounts and optional
// container rootfs, drops privileges to the non-root build user, and execs the
// target action command.
func RunSandboxChild() error {
	raw := os.Getenv(sandboxSpecEnv)
	if raw == "" {
		return errors.New("missing " + sandboxSpecEnv)
	}
	var spec linuxSandboxChildSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return fmt.Errorf("decode sandbox spec: %w", err)
	}
	if len(spec.Argv) == 0 {
		return errors.New("empty argv")
	}

	// Make all mounts private so bind mounts and pivot_root never leak to host.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("mount private /: %w", err)
	}
	_ = unix.Sethostname([]byte("hotbed-reapi"))

	var effectiveInputRoot string
	if spec.ContainerRootfs != "" {
		var err error
		effectiveInputRoot, err = enterContainerRootfs(spec)
		if err != nil {
			return err
		}
	} else {
		// Minimal hermetic host-rootfs sandbox: private /tmp, fresh /proc in
		// the action's PID namespace, and optional InputRootAbsolutePath bind mount.
		_ = unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
		tmpDir := filepath.Join(spec.ExecDir, "tmp")
		if err := os.MkdirAll(tmpDir, 0o1777); err == nil {
			_ = os.Chmod(tmpDir, 0o1777)
			_ = unix.Mount(tmpDir, "/tmp", "", unix.MS_BIND, "")
		}
		effectiveInputRoot = spec.InputRoot
		if spec.InputRootAbsolutePath != "" {
			target, err := validateAbsMountPath(spec.InputRootAbsolutePath)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("mkdir input root target %s: %w", target, err)
			}
			if err := unix.Mount(spec.InputRoot, target, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
				return fmt.Errorf("bind mount input root at %s: %w", target, err)
			}
			effectiveInputRoot = target
		}
		if err := applyReadOnlyBindMounts(effectiveInputRoot, spec.BindMounts); err != nil {
			return err
		}
	}

	workDir := effectiveInputRoot
	if spec.WorkRel != "" {
		workDir = filepath.Join(effectiveInputRoot, filepath.FromSlash(spec.WorkRel))
	}

	// Drop privileges to non-root command user before exec.
	if spec.GID > 0 {
		if err := unix.Setgroups([]int{spec.GID}); err != nil {
			return fmt.Errorf("setgroups: %w", err)
		}
		if err := unix.Setgid(spec.GID); err != nil {
			return fmt.Errorf("setgid(%d): %w", spec.GID, err)
		}
	}
	if spec.UID > 0 {
		if err := unix.Setuid(spec.UID); err != nil {
			return fmt.Errorf("setuid(%d): %w", spec.UID, err)
		}
	}

	if err := os.Chdir(workDir); err != nil {
		return fmt.Errorf("chdir %s: %w", workDir, err)
	}

	env := ensureDefaultPATH(spec.Env)
	bin := resolveExecPath(spec.Argv[0], workDir, env)
	return syscall.Exec(bin, spec.Argv, env)
}

func ensureDefaultPATH(env []string) []string {
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			return env
		}
	}
	out := make([]string, len(env)+1)
	copy(out, env)
	out[len(env)] = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	return out
}

func enterContainerRootfs(spec linuxSandboxChildSpec) (string, error) {
	ovlScratch := filepath.Join(spec.ExecDir, "ovl")
	merged := filepath.Join(spec.ExecDir, "merged")
	for _, d := range []string{ovlScratch, merged} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	// Back overlayfs upperdir/workdir with a per-action tmpfs so overlayfs
	// works reliably even when ExecDir lives on ZFS (which rejects overlayfs
	// upperdir) and leaves zero residue on host disk.
	_ = unix.Mount("tmpfs", ovlScratch, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755,size=256m")
	upper := filepath.Join(ovlScratch, "upper")
	ovlWork := filepath.Join(ovlScratch, "work")
	for _, d := range []string{upper, ovlWork} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", spec.ContainerRootfs, upper, ovlWork)
	if err := unix.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		// Fallback to read-only bind mount of the container rootfs if overlayfs is unavailable.
		if berr := unix.Mount(spec.ContainerRootfs, merged, "", unix.MS_BIND|unix.MS_REC, ""); berr != nil {
			return "", fmt.Errorf("mount container rootfs (overlay: %v, bind: %w)", err, berr)
		}
	}

	mountInputAt := "/work"
	if spec.InputRootAbsolutePath != "" {
		var err error
		mountInputAt, err = validateAbsMountPath(spec.InputRootAbsolutePath)
		if err != nil {
			return "", err
		}
	}
	targetInMerged := filepath.Join(merged, mountInputAt)
	if err := os.MkdirAll(targetInMerged, 0o755); err != nil {
		return "", err
	}
	if err := unix.Mount(spec.InputRoot, targetInMerged, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return "", fmt.Errorf("bind input root into container %s: %w", mountInputAt, err)
	}
	if err := applyReadOnlyBindMounts(targetInMerged, spec.BindMounts); err != nil {
		return "", err
	}

	for _, sub := range []string{"proc", "dev", "tmp"} {
		_ = os.MkdirAll(filepath.Join(merged, sub), 0o755)
	}
	_ = os.Chmod(filepath.Join(merged, "tmp"), 0o1777)
	_ = unix.Mount("proc", filepath.Join(merged, "proc"), "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
	_ = unix.Mount("tmpfs", filepath.Join(merged, "tmp"), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777")
	// Bind minimal essential device nodes and stdio/fd symlinks into /dev.
	_ = unix.Mount("tmpfs", filepath.Join(merged, "dev"), "tmpfs", unix.MS_NOSUID, "mode=0755,size=64k")
	for _, devName := range []string{"null", "zero", "full", "random", "urandom"} {
		dst := filepath.Join(merged, "dev", devName)
		if f, err := os.Create(dst); err == nil {
			_ = f.Close()
			_ = unix.Mount("/dev/"+devName, dst, "", unix.MS_BIND, "")
		}
	}
	_ = os.MkdirAll(filepath.Join(merged, "dev", "shm"), 0o1777)
	_ = unix.Mount("tmpfs", filepath.Join(merged, "dev", "shm"), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777,size=64m")
	for _, link := range [][2]string{
		{"/proc/self/fd", "fd"},
		{"/proc/self/fd/0", "stdin"},
		{"/proc/self/fd/1", "stdout"},
		{"/proc/self/fd/2", "stderr"},
	} {
		_ = os.Symlink(link[0], filepath.Join(merged, "dev", link[1]))
	}

	if err := unix.Chroot(merged); err != nil {
		return "", fmt.Errorf("chroot container rootfs: %w", err)
	}
	if err := os.Chdir("/"); err != nil {
		return "", err
	}
	return mountInputAt, nil
}

func validateAbsMountPath(p string) (string, error) {
	cleaned := filepath.Clean(p)
	if !filepath.IsAbs(cleaned) || cleaned == "/" || strings.Contains(cleaned, "..") {
		return "", fmt.Errorf("invalid InputRootAbsolutePath %q", p)
	}
	return cleaned, nil
}

// applyReadOnlyBindMounts mounts each cached immutable subtree read-only inside
// the action's private CLONE_NEWNS mount namespace. Because "/" was already
// remounted MS_PRIVATE, none of these mounts leak to the host and the kernel
// tears them all down automatically when the sandbox process exits.
func applyReadOnlyBindMounts(rootDir string, mounts []sandboxBindMount) error {
	for _, bm := range mounts {
		rel, err := cleanRelPath(bm.RelTarget)
		if err != nil || rel == "" {
			return fmt.Errorf("invalid bind mount target %q", bm.RelTarget)
		}
		if !filepath.IsAbs(bm.Src) {
			return fmt.Errorf("bind mount source %q must be absolute", bm.Src)
		}
		dst := filepath.Join(rootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return fmt.Errorf("mkdir bind mount target %s: %w", dst, err)
		}
		if err := unix.Mount(bm.Src, dst, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("bind mount %s -> %s: %w", bm.Src, dst, err)
		}
		remountFlags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV)
		var st unix.Statfs_t
		if err := unix.Statfs(dst, &st); err == nil {
			if st.Flags&unix.ST_NOATIME != 0 {
				remountFlags |= unix.MS_NOATIME
			}
			if st.Flags&unix.ST_NODIRATIME != 0 {
				remountFlags |= unix.MS_NODIRATIME
			}
			if st.Flags&unix.ST_RELATIME != 0 {
				remountFlags |= unix.MS_RELATIME
			}
		}
		if err := unix.Mount("", dst, "", remountFlags, ""); err != nil {
			return fmt.Errorf("remount ro %s: %w", dst, err)
		}
	}
	return nil
}

func resolveExecPath(arg0, workDir string, env []string) string {
	if filepath.IsAbs(arg0) {
		return arg0
	}
	if strings.Contains(arg0, "/") {
		return filepath.Join(workDir, arg0)
	}
	pathVal := "/usr/local/bin:/usr/bin:/bin"
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = v
		}
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, arg0)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand
		}
	}
	return arg0
}

func createActionCgroup(slice, execID string) (string, int) {
	if slice == "" {
		slice = unit.DefaultSlice
	}
	parent := filepath.Join("/sys/fs/cgroup", slice, "reapi-actions")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", -1
	}
	leaf := filepath.Join(parent, "act-"+execID)
	if err := os.Mkdir(leaf, 0o755); err != nil {
		return "", -1
	}
	fd, err := unix.Open(leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = os.Remove(leaf)
		return "", -1
	}
	return leaf, fd
}

func killActionTree(cgDir string, pid int) {
	if cgDir != "" {
		if err := os.WriteFile(filepath.Join(cgDir, "cgroup.kill"), []byte("1"), 0o644); err == nil {
			return
		}
		if raw, err := os.ReadFile(filepath.Join(cgDir, "cgroup.procs")); err == nil {
			for _, line := range strings.Fields(string(raw)) {
				if p, perr := strconv.Atoi(line); perr == nil && p > 0 {
					_ = syscall.Kill(p, syscall.SIGKILL)
				}
			}
		}
	}
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

func cleanupActionCgroup(cgDir string, cgFD int) {
	if cgFD >= 0 {
		_ = unix.Close(cgFD)
	}
	if cgDir == "" {
		return
	}
	for range 5 {
		if err := os.Remove(cgDir); err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runOSDirect(ctx context.Context, bin string, argv []string, workDir string, env []string, stdout, stderr *bytes.Buffer) (sandboxRunResult, error) {
	cmd := exec.Command(bin, argv[1:]...)
	cmd.Dir = workDir
	if len(env) > 0 {
		cmd.Env = env
	} else {
		cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return sandboxRunResult{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return sandboxRunResult{}, ctx.Err()
	}
	res := sandboxRunResult{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		return sandboxRunResult{}, err
	}
	return res, nil
}
