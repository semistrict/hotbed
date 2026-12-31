package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/ci"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/reposteps"
	"github.com/semistrict/hotbed/internal/workenv"
)

//go:embed arm64.sh
var arm64Bootstrap string

func arm64Main(args []string) error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" || len(args) < 2 {
		return fmt.Errorf("requires a Linux amd64 workspace VM")
	}
	if args[0] == "--inside-arm64" {
		return insideARM64(args[1:])
	}
	mode := args[1]
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	if dir != "/work" {
		if filepath.Dir(dir) != "/work" || dir == "/work/.hotbed" {
			return fmt.Errorf("expected a checkout in /work, got %q", dir)
		}
		dest := filepath.Join("/work/.hotbed/arm64", filepath.Base(dir))
		if mode != "reuse" {
			if err := syncARMCheckout(dir, dest); err != nil {
				return fmt.Errorf("sync %s: %w", dir, err)
			}
		} else if _, err := os.Stat(dest); err != nil {
			return fmt.Errorf("run once without --no-sync to prepare the ARM64 checkout: %w", err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// sudo filters the environment. Carry it through a user-only file on
	// the guest's runtime tmpfs, never through argv or the disk snapshot.
	f, err := os.CreateTemp(fmt.Sprintf("/run/user/%d", os.Getuid()), "arm-env-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(strings.Join(os.Environ(), "\x00"))
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("save command environment: %w", err)
	}
	argv := []string{"sudo", "-n", "/usr/bin/unshare", "--mount", "--propagation", "private",
		"/bin/bash", "-c", arm64Bootstrap, "hotbed-arm64", exe, f.Name(), mode, dir}
	return syscall.Exec("/usr/bin/sudo", append(argv, args[2:]...), []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"})
}

// Hotbed sync represents local edits (including untracked files) as a Git
// commit. Fetch that snapshot locally, leaving native ignored artifacts out
// and keeping ARM build outputs across commands in the same workspace.
func syncARMCheckout(src, dst string) error {
	ctx := context.Background()
	source := gitops.Git{Dir: src}
	modules, err := source.Raw(ctx, "submodule", "foreach", "--quiet", "--recursive", `printf '%s\\0' "$displaypath"`)
	if err != nil {
		return err
	}
	if err := syncARMRepo(ctx, src, dst); err != nil {
		return err
	}
	for path := range strings.SplitSeq(modules, "\x00") {
		if path == "" {
			continue
		}
		if !filepath.IsLocal(path) {
			return fmt.Errorf("invalid submodule path %q", path)
		}
		if err := syncARMRepo(ctx, filepath.Join(src, path), filepath.Join(dst, path)); err != nil {
			return err
		}
	}
	return nil
}

func syncARMRepo(ctx context.Context, src, dst string) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	g := gitops.Git{Dir: dst}
	if _, err := g.Run(ctx, "init", "-q"); err != nil {
		return err
	}
	// A partial workspace can lack historical blobs. Only HEAD is
	// guaranteed complete, even when the source repo itself is local.
	if _, err := g.Run(ctx, "fetch", "--quiet", "--depth=1", "--no-recurse-submodules", "--no-tags", src, "HEAD"); err != nil {
		return err
	}
	_, err := g.Run(ctx, "checkout", "--quiet", "--force", "--detach", "FETCH_HEAD")
	return err
}

func insideARM64(args []string) error {
	if len(args) < 3 {
		return fmt.Errorf("missing environment, mode or working directory")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	if err := os.Remove(args[0]); err != nil {
		return err
	}
	os.Clearenv()
	for _, kv := range strings.Split(string(data), "\x00") {
		k, v, _ := strings.Cut(kv, "=")
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	if err := os.Chdir(args[2]); err != nil {
		return err
	}
	if err := os.Setenv("HOTBED_EMULATED_ARCH", "arm64"); err != nil {
		return err
	}
	if args[1] == "ci" {
		os.Exit(ci.RunExecMain(nil))
	}
	if len(args) == 3 {
		return fmt.Errorf("missing command")
	}
	if args[1] == "run" && args[2] != "/work" {
		if err := setupARMRepo(args[2], "/work"); err != nil {
			return err
		}
	}
	env := workenv.MergeDefaults(os.Environ(), workenv.Load("/work"))
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			if err := os.Setenv("PATH", v); err != nil {
				return err
			}
		}
	}
	path, err := exec.LookPath(args[3])
	if err != nil {
		return err
	}
	return syscall.Exec(path, args[3:], env)
}

func setupARMRepo(dir, work string) error {
	files, err := reposteps.FromDir(dir)
	if err != nil {
		return err
	}
	steps, err := reposteps.Steps(filepath.Base(dir), files)
	if err != nil {
		return err
	}
	if len(steps) == 0 {
		return nil
	}
	head, err := (gitops.Git{Dir: dir}).Run(context.Background(), "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	cache := filepath.Join(work, ".hotbed/steps", filepath.Base(dir))
	if err := os.MkdirAll(cache, 0755); err != nil {
		return err
	}
	key := ""
	for _, step := range steps {
		key = api.StepHash(key + step.Hash)
		want := key
		if step.EveryPull {
			want += head
		}
		marker := filepath.Join(cache, filepath.Base(step.Name))
		if got, _ := os.ReadFile(marker); string(got) == want {
			continue
		}
		fmt.Fprintln(os.Stderr, "hotbed: ARM64 setup", step.Name)
		cmd := exec.Command("/bin/bash", "-eo", "pipefail", "-c", step.Script)
		cmd.Dir, cmd.Env = work, workenv.MergeDefaults(os.Environ(), workenv.Load(work))
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("step %s: %w", step.Name, err)
		}
		if err := os.WriteFile(marker, []byte(want), 0644); err != nil {
			return err
		}
	}
	return nil
}
