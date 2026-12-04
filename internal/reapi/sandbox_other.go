//go:build !linux

package reapi

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"syscall"
)

// SandboxSubcommand is the Linux-only internal re-exec helper subcommand.
const SandboxSubcommand = "_reapi-sandbox"

func canUseSandboxBindMounts(bool) bool {
	return false
}

func runActionProcess(ctx context.Context, spec sandboxRunSpec) (sandboxRunResult, error) {
	return runDirectProcess(ctx, spec)
}

// RunSandboxChild is unsupported on non-Linux hosts.
func RunSandboxChild() error {
	return errors.New("reapi Linux sandbox is only supported on Linux")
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
