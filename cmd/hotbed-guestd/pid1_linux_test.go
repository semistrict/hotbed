//go:build linux

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPivotToWorkspaceRootUnsetIsNoop(t *testing.T) {
	called := false
	ops := pivotRootOps{
		mount: func(string, string, string, uintptr, string) error {
			called = true
			return nil
		},
	}
	pivoted, devMoved, err := pivotToWorkspaceRootWithOps(nil, "", ops)
	if err != nil || pivoted || devMoved || called {
		t.Fatalf("got (%v, %v, %v, called=%v), want (false, false, nil, called=false)", pivoted, devMoved, err, called)
	}
}

func TestPivotToWorkspaceRootSequence(t *testing.T) {
	var trace []string
	ops := pivotRootOps{
		mount: func(source, target, fstype string, flags uintptr, data string) error {
			trace = append(trace, fmt.Sprintf("mount:%s:%s:%s:%x:%s", source, target, fstype, flags, data))
			return nil
		},
		mkdirAll: func(path string, perm os.FileMode) error {
			trace = append(trace, fmt.Sprintf("mkdir:%s:%o", path, perm))
			return nil
		},
		pivotRoot: func(newroot, putold string) error {
			trace = append(trace, fmt.Sprintf("pivot:%s:%s", newroot, putold))
			return nil
		},
		chdir: func(dir string) error {
			trace = append(trace, "chdir:"+dir)
			return nil
		},
		unsetenv: func(key string) error {
			trace = append(trace, "unsetenv:"+key)
			return nil
		},
		rootIsInitramfs: func() (bool, error) { return false, nil },
	}
	pivoted, devMoved, err := pivotToWorkspaceRootWithOps(nil, "cladefs:rootfs", ops)
	if err != nil || !pivoted || !devMoved {
		t.Fatalf("got (%v, %v, %v), want (true, true, nil)", pivoted, devMoved, err)
	}
	want := []string{
		fmt.Sprintf("mount::/::%x:", syscall.MS_PRIVATE|syscall.MS_REC),
		"mount:rootfs:/newroot:cladefs:0:",
		"mkdir:/newroot/dev:755",
		fmt.Sprintf("mount:/dev:/newroot/dev::%x:", syscall.MS_MOVE),
		"mkdir:/newroot/run:755",
		fmt.Sprintf("mount:tmpfs:/newroot/run:tmpfs:%x:mode=755", syscall.MS_NOSUID|syscall.MS_NODEV),
		"mkdir:/newroot/run/hotbed-tools:555",
		"pivot:/newroot:/newroot/run/hotbed-tools",
		"chdir:/",
		"unsetenv:HOTBED_ROOT",
	}
	if !slices.Equal(trace, want) {
		t.Fatalf("trace =\n%v\nwant =\n%v", trace, want)
	}
}

// Under machined hotbed-guestd boots from an initramfs, which pivot_root(2)
// refuses to leave: it moves the workspace root over / and chroots instead,
// keeping the initramfs at /run/hotbed-tools.
func TestPivotToWorkspaceRootFromInitramfs(t *testing.T) {
	var trace []string
	ops := pivotRootOps{
		mount: func(source, target, fstype string, flags uintptr, data string) error {
			trace = append(trace, fmt.Sprintf("mount:%s:%s:%s:%x:%s", source, target, fstype, flags, data))
			return nil
		},
		mkdirAll: func(path string, perm os.FileMode) error {
			trace = append(trace, fmt.Sprintf("mkdir:%s:%o", path, perm))
			return nil
		},
		pivotRoot: func(newroot, putold string) error {
			trace = append(trace, fmt.Sprintf("pivot:%s:%s", newroot, putold))
			return syscall.EINVAL
		},
		chdir: func(dir string) error {
			trace = append(trace, "chdir:"+dir)
			return nil
		},
		chroot: func(dir string) error {
			trace = append(trace, "chroot:"+dir)
			return nil
		},
		unsetenv: func(key string) error {
			trace = append(trace, "unsetenv:"+key)
			return nil
		},
		rootIsInitramfs: func() (bool, error) { return true, nil },
	}
	pivoted, devMoved, err := pivotToWorkspaceRootWithOps(nil, "cladefs:root", ops)
	if err != nil || !pivoted || !devMoved {
		t.Fatalf("got (%v, %v, %v), want (true, true, nil)", pivoted, devMoved, err)
	}
	want := []string{
		fmt.Sprintf("mount::/::%x:", syscall.MS_PRIVATE|syscall.MS_REC),
		"mount:root:/newroot:cladefs:0:",
		"mkdir:/newroot/dev:755",
		fmt.Sprintf("mount:/dev:/newroot/dev::%x:", syscall.MS_MOVE),
		"mkdir:/newroot/run:755",
		fmt.Sprintf("mount:tmpfs:/newroot/run:tmpfs:%x:mode=755", syscall.MS_NOSUID|syscall.MS_NODEV),
		"mkdir:/newroot/run/hotbed-tools:555",
		fmt.Sprintf("mount:/:/newroot/run/hotbed-tools::%x:", syscall.MS_BIND),
		"chdir:/newroot",
		fmt.Sprintf("mount:/newroot:/::%x:", syscall.MS_MOVE),
		"chroot:.",
		"chdir:/",
		"unsetenv:HOTBED_ROOT",
	}
	if !slices.Equal(trace, want) {
		t.Fatalf("trace =\n%v\nwant =\n%v", trace, want)
	}
}

func TestPivotToWorkspaceRootXFSBlockDeviceFromInitramfs(t *testing.T) {
	var trace []string
	devMounted := false
	ops := pivotRootOps{
		mount: func(source, target, fstype string, flags uintptr, data string) error {
			trace = append(trace, fmt.Sprintf("mount:%s:%s:%s:%x:%s", source, target, fstype, flags, data))
			if fstype == "devtmpfs" && target == "/dev" {
				devMounted = true
			}
			return nil
		},
		mkdirAll: func(path string, perm os.FileMode) error {
			trace = append(trace, fmt.Sprintf("mkdir:%s:%o", path, perm))
			return nil
		},
		stat: func(path string) (os.FileInfo, error) {
			if path == "/dev/vext0" && devMounted {
				return nil, nil
			}
			return nil, os.ErrNotExist
		},
		sleep:           func(time.Duration) {},
		chdir:           func(dir string) error { trace = append(trace, "chdir:"+dir); return nil },
		chroot:          func(dir string) error { trace = append(trace, "chroot:"+dir); return nil },
		unsetenv:        func(key string) error { trace = append(trace, "unsetenv:"+key); return nil },
		rootIsInitramfs: func() (bool, error) { return true, nil },
	}
	pivoted, devMoved, err := pivotToWorkspaceRootWithOps(nil, "xfs:/dev/vext0:dax=always", ops)
	if err != nil || !pivoted || !devMoved {
		t.Fatalf("got (%v, %v, %v), want (true, true, nil)", pivoted, devMoved, err)
	}
	want := []string{
		fmt.Sprintf("mount::/::%x:", syscall.MS_PRIVATE|syscall.MS_REC),
		"mkdir:/dev:755",
		"mount:devtmpfs:/dev:devtmpfs:0:",
		"mount:/dev/vext0:/newroot:xfs:0:dax=always",
		"mkdir:/newroot/dev:755",
		fmt.Sprintf("mount:/dev:/newroot/dev::%x:", syscall.MS_MOVE),
		"mkdir:/newroot/run:755",
		fmt.Sprintf("mount:tmpfs:/newroot/run:tmpfs:%x:mode=755", syscall.MS_NOSUID|syscall.MS_NODEV),
		"mkdir:/newroot/run/hotbed-tools:555",
		fmt.Sprintf("mount:/:/newroot/run/hotbed-tools::%x:", syscall.MS_BIND),
		"chdir:/newroot",
		fmt.Sprintf("mount:/newroot:/::%x:", syscall.MS_MOVE),
		"chroot:.",
		"chdir:/",
		"unsetenv:HOTBED_ROOT",
	}
	if !slices.Equal(trace, want) {
		t.Fatalf("trace =\n%v\nwant =\n%v", trace, want)
	}
}

func TestPivotToWorkspaceRootDevMoveFallbackAndInvalidSpec(t *testing.T) {
	ops := pivotRootOps{
		mount: func(source, target, fstype string, flags uintptr, data string) error {
			if flags == syscall.MS_MOVE {
				return errors.New("not a mount point")
			}
			return nil
		},
		mkdirAll:        func(string, os.FileMode) error { return nil },
		pivotRoot:       func(string, string) error { return nil },
		chdir:           func(string) error { return nil },
		unsetenv:        func(string) error { return nil },
		rootIsInitramfs: func() (bool, error) { return false, nil },
	}
	pivoted, devMoved, err := pivotToWorkspaceRootWithOps(nil, "cladefs:rootfs", ops)
	if err != nil || !pivoted || devMoved {
		t.Fatalf("got (%v, %v, %v), want (true, false, nil)", pivoted, devMoved, err)
	}
	if _, _, err := pivotToWorkspaceRootWithOps(nil, "bogus-without-colon", ops); err == nil {
		t.Fatal("expected error for invalid HOTBED_ROOT")
	}
}

func TestConfigureGuestSysctls(t *testing.T) {
	procRoot := t.TempDir()
	for _, d := range []string{"/sys/vm", "/sys/kernel"} {
		if err := os.MkdirAll(procRoot+d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	configureGuestSysctls(nil, procRoot)

	want := map[string]string{
		"vm/dirty_bytes":               "536870912\n",
		"vm/dirty_background_bytes":    "67108864\n",
		"vm/dirty_expire_centisecs":    "500\n",
		"vm/dirty_writeback_centisecs": "200\n",
		"kernel/perf_event_paranoid":   "-1\n",
		"kernel/kptr_restrict":         "0\n",
	}
	for name, wantVal := range want {
		got, err := os.ReadFile(procRoot + "/sys/" + name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(got) != wantVal {
			t.Fatalf("%s = %q, want %q", name, string(got), wantVal)
		}
	}
}

func TestSyncGuestClock(t *testing.T) {
	hostSec := int64(1795738800)

	// Guest clock at epoch 1970 (no RTC) -> steps to hostSec and unsets env.
	var setTo int64
	var unset []string
	syncGuestClockWithOps(nil, fmt.Sprint(hostSec), func() time.Time { return time.Unix(12, 0) }, func(sec int64) error {
		setTo = sec
		return nil
	}, func(k string) error {
		unset = append(unset, k)
		return nil
	})
	if setTo != hostSec {
		t.Fatalf("setTo = %d, want %d", setTo, hostSec)
	}
	if !slices.Equal(unset, []string{"HOTBED_NOW"}) {
		t.Fatalf("unset = %v, want [HOTBED_NOW]", unset)
	}

	// Guest clock already within 5s -> no-op.
	called := false
	syncGuestClockWithOps(nil, fmt.Sprint(hostSec), func() time.Time { return time.Unix(hostSec-2, 0) }, func(int64) error {
		called = true
		return nil
	}, func(string) error { return nil })
	if called {
		t.Fatal("expected no clock step when skew is within 5s")
	}

	// Invalid/empty HOTBED_NOW -> no-op.
	syncGuestClockWithOps(nil, "not-a-timestamp", func() time.Time { return time.Unix(0, 0) }, func(int64) error {
		called = true
		return nil
	}, func(string) error { return nil })
	if called {
		t.Fatal("expected no clock step for invalid HOTBED_NOW")
	}
}

func TestCheckGuestCPUs(t *testing.T) {
	online := filepath.Join(t.TempDir(), "online")
	write := func(cpulist string) {
		t.Helper()
		if err := os.WriteFile(online, []byte(cpulist+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Every vCPU up.
	write("0-7")
	if err := checkGuestCPUs("8", online); err != nil {
		t.Fatalf("8 of 8 online: %v", err)
	}
	// No count from the host: nothing to check.
	write("0")
	if err := checkGuestCPUs("", online); err != nil {
		t.Fatalf("no HOTBED_VCPUS: %v", err)
	}
	// Issue 38: the boot vCPU alone came up of the 8 asked.
	err := checkGuestCPUs("8", online)
	want := "1 of its 8 vCPUs are online (0): the VMM failed to start the rest; the kernel's smp and psci lines say how"
	if err == nil || err.Error() != want {
		t.Fatalf("1 of 8 online: err = %v, want %q", err, want)
	}
	// A count that is none.
	if err := checkGuestCPUs("eight", online); err == nil || err.Error() != `HOTBED_VCPUS="eight" is not a count of vCPUs` {
		t.Fatalf("bad HOTBED_VCPUS: err = %v", err)
	}
}

func TestConfigureGuestMGLRU(t *testing.T) {
	sysRoot := t.TempDir()
	lruDir := filepath.Join(sysRoot, "kernel", "mm", "lru_gen")
	if err := os.MkdirAll(lruDir, 0o755); err != nil {
		t.Fatal(err)
	}
	enabledPath := filepath.Join(lruDir, "enabled")
	ttlPath := filepath.Join(lruDir, "min_ttl_ms")
	if err := os.WriteFile(enabledPath, []byte("0x0000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ttlPath, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	configureGuestMGLRU(nil, sysRoot)

	if got, _ := os.ReadFile(enabledPath); string(got) != "y\n" {
		t.Fatalf("lru_gen/enabled = %q, want %q", got, "y\n")
	}
	if got, _ := os.ReadFile(ttlPath); string(got) != "1000\n" {
		t.Fatalf("lru_gen/min_ttl_ms = %q, want %q", got, "1000\n")
	}

	// Already-enabled MGLRU and non-zero min_ttl_ms are left untouched.
	if err := os.WriteFile(enabledPath, []byte("0x0007\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ttlPath, []byte("500\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configureGuestMGLRU(nil, sysRoot)
	if got, _ := os.ReadFile(enabledPath); string(got) != "0x0007\n" {
		t.Fatalf("already-enabled lru_gen/enabled overwritten: %q", got)
	}
	if got, _ := os.ReadFile(ttlPath); string(got) != "500\n" {
		t.Fatalf("non-zero min_ttl_ms overwritten: %q", got)
	}
}

func TestBuildLinuxSwapHeader(t *testing.T) {
	for _, pageSize := range []int{4096, 16384} {
		diskSize := int64(256 << 20)
		hdr, err := buildLinuxSwapHeader(diskSize, pageSize)
		if err != nil {
			t.Fatalf("buildLinuxSwapHeader(%d): %v", pageSize, err)
		}
		if len(hdr) != pageSize {
			t.Fatalf("len(hdr) = %d, want %d", len(hdr), pageSize)
		}
		if got := binary.LittleEndian.Uint32(hdr[1024:1028]); got != 1 {
			t.Errorf("version = %d, want 1", got)
		}
		wantLast := uint32(diskSize/int64(pageSize) - 1)
		if got := binary.LittleEndian.Uint32(hdr[1028:1032]); got != wantLast {
			t.Errorf("last_page = %d, want %d", got, wantLast)
		}
		if got := string(hdr[pageSize-10 : pageSize]); got != "SWAPSPACE2" {
			t.Errorf("magic = %q, want SWAPSPACE2", got)
		}
	}
}

func TestConfigureGuestZramSwap(t *testing.T) {
	t.Run("provisions zram with lz4 fallback on EINVAL", func(t *testing.T) {
		var writes []string
		var formattedDev string
		var formattedSize int64
		var swaponDev string
		var swaponFlags int
		ops := zramSwapOps{
			readFile: func(path string) ([]byte, error) {
				switch path {
				case "/proc/meminfo":
					return []byte("MemTotal:       18874368 kB\nSwapTotal:             0 kB\n"), nil
				case "/sys/class/zram-control/hot_add":
					return []byte("0\n"), nil
				default:
					return nil, os.ErrNotExist
				}
			},
			writeFile: func(path string, data []byte, _ os.FileMode) error {
				val := strings.TrimSpace(string(data))
				writes = append(writes, path+"="+val)
				if path == "/sys/block/zram0/comp_algorithm" && val == "zstd" {
					return syscall.EINVAL
				}
				return nil
			},
			stat:     func(string) (os.FileInfo, error) { return nil, nil },
			modprobe: func(string) error { return errors.New("unexpected modprobe") },
			formatSwap: func(devPath string, diskSize int64, _ int) error {
				formattedDev, formattedSize = devPath, diskSize
				return nil
			},
			swapon: func(devPath string, flags int) error {
				swaponDev, swaponFlags = devPath, flags
				return nil
			},
			pageSize:   func() int { return 4096 },
			waitForDev: func(string) error { return nil },
		}
		if err := configureGuestZramSwapWithOps(nil, ops); err != nil {
			t.Fatalf("configureGuestZramSwapWithOps: %v", err)
		}
		wantSize := int64(9 << 30) // half of 18 GiB
		if formattedDev != "/dev/zram0" || formattedSize != wantSize {
			t.Fatalf("formatSwap = (%q, %d), want (/dev/zram0, %d)", formattedDev, formattedSize, wantSize)
		}
		if swaponDev != "/dev/zram0" || swaponFlags != swapFlagPrefer|(zramSwapPriority<<swapFlagPrioShift) {
			t.Fatalf("swapon = (%q, %#x)", swaponDev, swaponFlags)
		}
		wantWrites := []string{
			"/sys/block/zram0/comp_algorithm=zstd",
			"/sys/block/zram0/comp_algorithm=lz4",
			fmt.Sprintf("/sys/block/zram0/disksize=%d", wantSize),
		}
		if !slices.Equal(writes, wantWrites) {
			t.Fatalf("writes = %v, want %v", writes, wantWrites)
		}
	})

	t.Run("skips when swap already present", func(t *testing.T) {
		ops := zramSwapOps{
			readFile: func(path string) ([]byte, error) {
				if path == "/proc/meminfo" {
					return []byte("MemTotal:       4194304 kB\nSwapTotal:      1048576 kB\n"), nil
				}
				t.Fatalf("unexpected read %s", path)
				return nil, nil
			},
		}
		if err := configureGuestZramSwapWithOps(nil, ops); err != nil {
			t.Fatalf("configureGuestZramSwapWithOps: %v", err)
		}
	})

	t.Run("cleans up zram device via hot_remove on swapon failure", func(t *testing.T) {
		var removed string
		ops := zramSwapOps{
			readFile: func(path string) ([]byte, error) {
				switch path {
				case "/proc/meminfo":
					return []byte("MemTotal:       4194304 kB\nSwapTotal:             0 kB\n"), nil
				case "/sys/class/zram-control/hot_add":
					return []byte("3\n"), nil
				default:
					return nil, os.ErrNotExist
				}
			},
			writeFile: func(path string, data []byte, _ os.FileMode) error {
				if path == "/sys/class/zram-control/hot_remove" {
					removed = strings.TrimSpace(string(data))
				}
				return nil
			},
			stat:       func(string) (os.FileInfo, error) { return nil, nil },
			formatSwap: func(string, int64, int) error { return nil },
			swapon:     func(string, int) error { return syscall.EPERM },
			pageSize:   func() int { return 4096 },
			waitForDev: func(string) error { return nil },
		}
		if err := configureGuestZramSwapWithOps(nil, ops); err == nil {
			t.Fatal("expected swapon error")
		}
		if removed != "3" {
			t.Fatalf("hot_remove = %q, want %q", removed, "3")
		}
	})
}

func TestProtectSelfFromOOM(t *testing.T) {
	p := filepath.Join(t.TempDir(), "oom_score_adj")
	if err := os.WriteFile(p, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protectSelfFromOOM(nil, p)
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "-1000\n" {
		t.Fatalf("oom_score_adj = %q, want %q", string(got), "-1000\n")
	}
}

func TestEnsureHostsEntry(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(p, []byte("127.0.0.1\tlocalhost\n# guest comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ensureHostsEntry(nil, p, "guest")
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := "127.0.0.1\tlocalhost\n# guest comment\n127.0.0.1\tguest\n"
	if string(got) != want {
		t.Fatalf("hosts = %q, want %q", string(got), want)
	}
	// Idempotent: second call leaves file untouched.
	ensureHostsEntry(nil, p, "guest")
	got2, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got2) != want {
		t.Fatalf("second ensureHostsEntry mutated file: %q", string(got2))
	}
}

func TestPrepareGuestTmpDirsAtomicSwapAndAsyncCleanup(t *testing.T) {
	root := t.TempDir()
	tmpDir := filepath.Join(root, "tmp")
	nested := filepath.Join(tmpDir, "big-test-dir", "sub")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "blob"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate a leftover stale tmp dir from a prior crashed boot.
	priorStale := filepath.Join(root, staleTmpPrefix+"1")
	if err := os.MkdirAll(priorStale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(priorStale, "old"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Unrelated root file must remain untouched.
	keepFile := filepath.Join(root, "keep")
	if err := os.WriteFile(keepFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	prepareGuestTmpDirs(nil, root, true)

	// /tmp must immediately be empty with sticky 01777 permissions.
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("ReadDir /tmp: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("/tmp entries after atomic swap = %d, want 0", len(entries))
	}
	st, err := os.Stat(tmpDir)
	if err != nil {
		t.Fatalf("Stat /tmp: %v", err)
	}
	if st.Mode().Perm() != 0o777 || st.Mode()&os.ModeSticky == 0 {
		t.Fatalf("/tmp mode = %v, want 01777 (sticky + 0777)", st.Mode())
	}

	// Old /tmp contents must have been moved to a .hotbed-stale-tmp-* directory
	// rather than deleted synchronously.
	rootEntries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	staleCount := 0
	for _, e := range rootEntries {
		if strings.HasPrefix(e.Name(), staleTmpPrefix) {
			staleCount++
		}
	}
	if staleCount != 2 {
		t.Fatalf("stale tmp dirs before async cleanup = %d, want 2 (prior + swapped)", staleCount)
	}

	// Async cleanup removes both stale dirs and preserves unrelated files.
	cleanStaleTmpDirs(nil, root)
	rootEntries, err = os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rootEntries {
		if strings.HasPrefix(e.Name(), staleTmpPrefix) {
			t.Fatalf("stale tmp dir left behind after cleanStaleTmpDirs: %s", e.Name())
		}
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("unrelated root file missing after cleanup: %v", err)
	}

	// Empty /tmp must not create any new stale tmp dir.
	prepareGuestTmpDirs(nil, root, true)
	rootEntries, err = os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rootEntries {
		if strings.HasPrefix(e.Name(), staleTmpPrefix) {
			t.Fatalf("empty /tmp unexpectedly created stale dir: %s", e.Name())
		}
	}
}

func TestEnsureProfilePath(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "etc", "profile.d", "hotbed-path.sh")
	ensureProfilePath(nil, dst)
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read %s: %v", dst, err)
	}
	if !strings.Contains(string(got), "/work/.hotbed/bin") || !strings.Contains(string(got), "/work/.hotbed/cargo/bin") {
		t.Fatalf("profile.d script = %q, want /work/.hotbed/bin and /work/.hotbed/cargo/bin", string(got))
	}
	// A login shell finds hotbed-keep, after all that a workspace installed.
	path, err := exec.Command("sh", "-c", `PATH=/usr/bin; . "$1"; . "$1"; echo "$PATH"`, "sh", dst).Output()
	if want := "/work/.hotbed/bin:/work/.hotbed/cargo/bin:/work/.hotbed/go/bin:/usr/lib/ccache:/usr/bin:/run/hotbed/bin\n"; err != nil || string(path) != want {
		t.Fatalf("PATH after the script, read twice = %q (%v), want %q", path, err, want)
	}
	// Idempotent second call leaves the file unchanged.
	ensureProfilePath(nil, dst)
	got2, err := os.ReadFile(dst)
	if err != nil || string(got2) != string(got) {
		t.Fatalf("second ensureProfilePath changed file: err=%v", err)
	}
}

// A workspace's commands find hotbed-keep in the guest, and it is this
// binary: where the guest's root has it, or, when it was never moved there,
// where it runs from.
func TestInstallKeep(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	guestd := filepath.Join(t.TempDir(), "hotbed-guestd")
	if err := os.WriteFile(guestd, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "run", "hotbed", "bin")
	for _, tc := range []struct{ exe, want string }{
		{filepath.Join(t.TempDir(), "none"), self},
		{guestd, guestd}, // over the one before, as when a guest boots again
	} {
		installKeep(slog.New(slog.DiscardHandler), dir, tc.exe)
		if got, err := os.Readlink(filepath.Join(dir, "hotbed-keep")); err != nil || got != tc.want {
			t.Errorf("with this binary at %s, hotbed-keep is %q (%v), want %s", tc.exe, got, err, tc.want)
		}
		if ents, err := os.ReadDir(dir); err != nil || len(ents) != 1 {
			t.Errorf("%s holds %v (%v), want hotbed-keep alone", dir, ents, err)
		}
	}
}

func TestWorkspaceRootMountReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, spec                string
		failure                   error
		recoverAfter, wantRetries int
	}{
		{"published before ready", "xfs:/dev/vext0:dax=always", syscall.ENXIO, 8, 8},
		{"device disappears during probe", "xfs:/dev/vext0", syscall.ENOENT, 1, 1},
		{"never ready", "xfs:/dev/vext0", syscall.ENXIO, -1, 500},
		{"filesystem error", "xfs:/dev/vext0", syscall.EIO, -1, 0},
		{"non-device root", "cladefs:root", syscall.ENXIO, -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts, sleeps := 0, 0
			ops := pivotRootOps{
				rootIsInitramfs: func() (bool, error) { return false, nil },
				stat:            func(string) (os.FileInfo, error) { return nil, nil },
				sleep: func(d time.Duration) {
					if d != 10*time.Millisecond || sleeps >= 500 {
						t.Fatalf("unexpected delay %v after %d retries", d, sleeps)
					}
					sleeps++
				},
				mount: func(source, target, fs string, flags uintptr, data string) error {
					if target == "/newroot" {
						attempts++
						if tc.recoverAfter < 0 || attempts <= tc.recoverAfter {
							return tc.failure
						}
					}
					return nil
				},
				mkdirAll:  func(string, os.FileMode) error { return nil },
				pivotRoot: func(string, string) error { return nil },
				chdir:     func(string) error { return nil },
				unsetenv:  func(string) error { return nil },
			}
			pivoted, _, err := pivotToWorkspaceRootWithOps(nil, tc.spec, ops)
			if tc.recoverAfter < 0 {
				if !errors.Is(err, tc.failure) || pivoted {
					t.Fatalf("pivoted=%v, err=%v, want %v", pivoted, err, tc.failure)
				}
			} else if err != nil || !pivoted {
				t.Fatalf("pivoted=%v, err=%v, want successful boot", pivoted, err)
			}
			if sleeps != tc.wantRetries || attempts != tc.wantRetries+1 {
				t.Fatalf("attempts=%d sleeps=%d, want %d retries", attempts, sleeps, tc.wantRetries)
			}
		})
	}
}

func TestBringUpInterface(t *testing.T) {
	if err := bringUpInterface("lo"); err != nil {
		t.Fatalf("bringUpInterface(lo) = %v, want nil", err)
	}
	if err := bringUpInterface("no-such-if0"); err == nil {
		t.Fatalf("bringUpInterface(no-such-if0) = nil, want error")
	}
}
