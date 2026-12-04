//go:build linux

package reapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == SandboxSubcommand {
		if err := RunSandboxChild(); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", SandboxSubcommand, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// buildMinimalContainerRootfs copies /bin/sh and its shared library
// dependencies into dst so enterContainerRootfs can chroot without network I/O.
func buildMinimalContainerRootfs(t *testing.T, dst string) {
	t.Helper()
	shReal, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Fatalf("resolve /bin/sh: %v", err)
	}
	copyInto := func(src, targetRel string) {
		t.Helper()
		fullDst := filepath.Join(dst, targetRel)
		if err := os.MkdirAll(filepath.Dir(fullDst), 0o755); err != nil {
			t.Fatal(err)
		}
		in, err := os.Open(src)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		st, err := in.Stat()
		if err != nil {
			t.Fatal(err)
		}
		out, err := os.OpenFile(fullDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode().Perm()|0o555)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
	}
	copyInto(shReal, "/bin/sh")

	out, err := exec.Command("ldd", shReal).CombinedOutput()
	if err != nil {
		// Statically linked /bin/sh needs no shared libraries.
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		for _, f := range fields {
			if strings.HasPrefix(f, "/") {
				realLib, err := filepath.EvalSymlinks(f)
				if err != nil {
					continue
				}
				copyInto(realLib, f)
			}
		}
	}
}

// rootSandboxTempDir creates a world-traversable (0755) temp directory outside
// /tmp (which RunSandboxChild shadows with a per-action private /tmp mount) so
// actions running as non-root UID 65534 can traverse into it.
func rootSandboxTempDir(t *testing.T, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", pattern)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestLinuxSandboxReadOnlyBindMounts(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root privileges for CLONE_NEWNS read-only bind mounts")
	}

	ctx := context.Background()
	cas, err := NewCAS(CASConfig{Dir: rootSandboxTempDir(t, "reapi-cas-*")})
	if err != nil {
		t.Fatal(err)
	}

	// Build a 300-file simulated sysroot with:
	// - nested files (d_00/f_0000.h ...)
	// - an executable script (tool.sh)
	// - an internal relative symlink (first.h -> d_00/f_0000.h)
	// - a cross-mount relative symlink pointing OUTSIDE the subtree (escape_rel -> ../../outside.txt)
	baseSysrootDig := buildSyntheticSubtree(t, ctx, cas, "linux-sysroot", 300)
	baseDir, err := cas.GetDirectory(ctx, baseSysrootDig)
	if err != nil {
		t.Fatal(err)
	}
	sysrootDir := proto.Clone(baseDir).(*re.Directory)
	sysrootDir.Symlinks = append(sysrootDir.Symlinks, &re.SymlinkNode{
		Name:   "escape_rel",
		Target: "../../outside.txt",
	})
	sysrootDig := putDirProto(t, ctx, cas, sysrootDir)

	linuxDirDig := putDirProto(t, ctx, cas, &re.Directory{
		Directories: []*re.DirectoryNode{{Name: "sysroot", Digest: sysrootDig}},
	})
	outsideDig, err := cas.PutBytes(ctx, nil, []byte("from-outside-input-root\n"))
	if err != nil {
		t.Fatal(err)
	}
	rootDig := putDirProto(t, ctx, cas, &re.Directory{
		Files: []*re.FileNode{{Name: "outside.txt", Digest: outsideDig}},
		Symlinks: []*re.SymlinkNode{
			// Relative symlink OUTSIDE the RO mount pointing INTO it.
			{Name: "link_into_sysroot", Target: "build/sysroot/d_00/f_0000.h"},
		},
		Directories: []*re.DirectoryNode{
			{Name: "build", Digest: linuxDirDig},
		},
	})

	containerRootfs := rootSandboxTempDir(t, "reapi-rootfs-*")
	buildMinimalContainerRootfs(t, containerRootfs)

	script := `set -e
# 1. Read file inside RO bind mount via internal relative symlink.
IFS= read -r v1 < ../../build/sysroot/first.h || [ -n "$v1" ]
[ "$v1" = "linux-sysroot-file-0-content" ] || { echo "bad v1=$v1" >&2; exit 11; }

# 2. Traverse relative symlink inside RO bind mount pointing OUTSIDE to inputRoot/outside.txt.
IFS= read -r v2 < ../../build/sysroot/escape_rel || [ -n "$v2" ]
[ "$v2" = "from-outside-input-root" ] || { echo "bad v2=$v2" >&2; exit 12; }

# 3. Traverse relative symlink outside RO bind mount pointing INTO it.
IFS= read -r v3 < ../../link_into_sysroot || [ -n "$v3" ]
[ "$v3" = "linux-sysroot-file-0-content" ] || { echo "bad v3=$v3" >&2; exit 13; }

# 4. Execute executable inside RO bind mount.
tool_out=$(../../build/sysroot/tool.sh)
[ "$tool_out" = "tool-ok" ] || { echo "bad tool_out=$tool_out" >&2; exit 14; }

# 5. Writing inside RO bind mount MUST fail (EROFS).
if (printf 'mutate' > ../../build/sysroot/must_fail.txt) 2>/dev/null; then
  echo "write inside RO bind mount unexpectedly succeeded!" >&2
  exit 15
fi

# 6. Writing declared outputs in workdir and upward parent dir MUST succeed.
printf '%s|%s|%s\n' "$v1" "$v2" "$tool_out" > obj/out.txt
printf 'crash-ok\n' > ../crash/report.txt
`

	t.Run("host-rootfs-and-absolute-path", func(t *testing.T) {
		execInst, err := NewExecutor(ExecutorConfig{
			WorkDir:        rootSandboxTempDir(t, "reapi-host-work-*"),
			CAS:            cas,
			NodeID:         "linux-test",
			UID:            65534,
			GID:            65534,
			ExecuteEnabled: true,
			DisableSandbox: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer execInst.Close()

		for _, absPath := range []string{"", "/b/f/w"} {
			for attempt := 1; attempt <= 3; attempt++ {
				cmdProto := &re.Command{
					Arguments:        []string{"/bin/sh", "-c", script},
					WorkingDirectory: "out/Release",
					OutputPaths:      []string{"obj/out.txt", "../crash/report.txt"},
				}
				if absPath != "" {
					cmdProto.Platform = &re.Platform{
						Properties: []*re.Platform_Property{
							{Name: "InputRootAbsolutePath", Value: absPath},
						},
					}
				}
				cmdRaw, _ := proto.Marshal(cmdProto)
				cmdDig, err := cas.PutBytes(ctx, nil, cmdRaw)
				if err != nil {
					t.Fatal(err)
				}
				actRaw, _ := proto.Marshal(&re.Action{
					CommandDigest:   cmdDig,
					InputRootDigest: rootDig,
					DoNotCache:      true,
				})
				actDig, err := cas.PutBytes(ctx, nil, actRaw)
				if err != nil {
					t.Fatal(err)
				}

				beforeMounts := execInst.subtreeBindMounts.Load()
				beforeFiles := execInst.materializedFiles.Load()
				resp, err := execInst.RunAction(ctx, &pb.RunREAPIActionRequest{
					InstanceName:     "test",
					ActionDigestHash: actDig.Hash,
					ActionDigestSize: actDig.SizeBytes,
					DoNotCache:       true,
				})
				if err != nil {
					t.Fatalf("abs=%q attempt=%d RunAction err: %v", absPath, attempt, err)
				}
				if resp.GetGrpcCode() != 0 || resp.GetExitCode() != 0 {
					var ar re.ActionResult
					_ = proto.Unmarshal(resp.GetActionResultProto(), &ar)
					t.Fatalf("abs=%q attempt=%d failed: grpc=%d (%s) exit=%d stderr=%q",
						absPath, attempt, resp.GetGrpcCode(), resp.GetGrpcMessage(), resp.GetExitCode(), string(ar.GetStderrRaw()))
				}
				var ar re.ActionResult
				if err := proto.Unmarshal(resp.GetActionResultProto(), &ar); err != nil {
					t.Fatal(err)
				}
				if len(ar.OutputFiles) != 2 {
					t.Fatalf("abs=%q attempt=%d output files = %d, want 2", absPath, attempt, len(ar.OutputFiles))
				}
				for _, of := range ar.OutputFiles {
					data, err := cas.GetBytes(ctx, of.Digest)
					if err != nil {
						t.Fatal(err)
					}
					if of.Path == "obj/out.txt" && !bytes.Equal(data, []byte("linux-sysroot-file-0-content|from-outside-input-root|tool-ok\n")) {
						t.Fatalf("unexpected obj/out.txt: %q", string(data))
					}
				}

				// On attempt >= 2, build/sysroot (or build) must be RO bind-mounted
				// and per-action materialized files must drop from >300 to <=5!
				if absPath == "" && attempt >= 2 {
					if execInst.subtreeBindMounts.Load()-beforeMounts < 1 {
						t.Fatalf("attempt %d did not use RO bind mounts", attempt)
					}
					if delta := execInst.materializedFiles.Load() - beforeFiles; delta > 5 {
						t.Fatalf("attempt %d materialized %d files, want <= 5", attempt, delta)
					}
				}
			}
		}
	})

	t.Run("container-rootfs", func(t *testing.T) {
		// Exercise enterContainerRootfs + applyReadOnlyBindMounts directly with
		// a cached immutable subtree and non-root UID/GID.
		execInst, err := NewExecutor(ExecutorConfig{
			WorkDir:             rootSandboxTempDir(t, "reapi-ctr-work-*"),
			CAS:                 cas,
			NodeID:              "linux-container-test",
			UID:                 65534,
			GID:                 65534,
			ExecuteEnabled:      true,
			DisableSandbox:      false,
			MinSubtreeSightings: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer execInst.Close()

		execDir := rootSandboxTempDir(t, "reapi-ctr-exec-*")
		inputRoot := filepath.Join(execDir, "root")
		if err := os.MkdirAll(inputRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(inputRoot, "out/Release")
		outputs := []string{
			filepath.Join(workDir, "obj/out.txt"),
			filepath.Join(inputRoot, "out/crash/report.txt"),
		}
		plan := buildWritablePlan(inputRoot, "out/Release", outputs)
		matRes, err := execInst.materializeInputRoot(ctx, rootDig, inputRoot, plan, true)
		if err != nil {
			t.Fatalf("materializeInputRoot: %v", err)
		}
		defer matRes.release()
		if len(matRes.bindMounts) == 0 {
			t.Fatalf("expected >= 1 RO bind mount, got 0")
		}
		for _, d := range append([]string{workDir}, filepath.Dir(outputs[0]), filepath.Dir(outputs[1])) {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, d := range writableDirs(inputRoot, workDir, outputs) {
			if err := os.Lchown(d, 65534, 65534); err != nil {
				t.Fatal(err)
			}
		}

		res, err := runActionProcess(ctx, sandboxRunSpec{
			ExecID:                "container-ro-bm",
			ExecDir:               execDir,
			InputRoot:             inputRoot,
			WorkRel:               "out/Release",
			InputRootAbsolutePath: "/b/f/w",
			ContainerRootfs:       containerRootfs,
			BindMounts:            matRes.bindMounts,
			Argv:                  []string{"/bin/sh", "-c", script},
			UID:                   65534,
			GID:                   65534,
		})
		if err != nil {
			t.Fatalf("runActionProcess(container): %v", err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("container action exit=%d stdout=%q stderr=%q", res.ExitCode, string(res.Stdout), string(res.Stderr))
		}
		got, err := os.ReadFile(outputs[0])
		if err != nil {
			t.Fatalf("read container output: %v", err)
		}
		if string(got) != "linux-sysroot-file-0-content|from-outside-input-root|tool-ok\n" {
			t.Fatalf("container output = %q", string(got))
		}
		// Confirm the host mountpoint directory inside inputRoot remained empty
		// (zero host mount leakage).
		for _, bm := range matRes.bindMounts {
			ents, err := os.ReadDir(filepath.Join(inputRoot, filepath.FromSlash(bm.RelTarget)))
			if err != nil {
				t.Fatalf("readdir host mountpoint %s: %v", bm.RelTarget, err)
			}
			if len(ents) != 0 {
				t.Fatalf("host mountpoint %s has %d entries after sandbox exit (mount leak?)", bm.RelTarget, len(ents))
			}
		}
	})
}
