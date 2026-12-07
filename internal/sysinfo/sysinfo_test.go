package sysinfo

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFixtures(t *testing.T) {
	Root = "testdata"
	t.Cleanup(func() { Root = "/" })

	m, err := Meminfo()
	if err != nil {
		t.Fatal(err)
	}
	if want := (Mem{Total: 16384000 * 1024, Available: 4096000 * 1024, SwapTotal: 8192000 * 1024, SwapFree: 8000000 * 1024}); m != want {
		t.Errorf("Meminfo = %+v, want %+v", m, want)
	}
	if m.Used() != (16384000-4096000)*1024 {
		t.Errorf("Used = %d", m.Used())
	}

	sw, err := Swaps()
	if err != nil {
		t.Fatal(err)
	}
	if want := (Swap{ZramBytes: 4194304 * 1024, DiskBytes: 3997696 * 1024}); sw != want || sw.Total() != 8192000*1024 {
		t.Errorf("Swaps = %+v (total %d), want %+v", sw, sw.Total(), want)
	}

	p, err := Pressure("memory")
	if err != nil {
		t.Fatal(err)
	}
	if p != 12.5 {
		t.Errorf("Pressure = %v, want 12.5", p)
	}

	if n, err := OOMKills(); err != nil || n != 3 {
		t.Errorf("OOMKills = %d, %v; want 3", n, err)
	}

	var c CPU
	share, err := c.Sample()
	if err != nil {
		t.Fatal(err)
	}
	// 800 busy (user+system) of 1600, iowait counting as idle; 600 of the
	// user time ran a nested VM's vCPUs.
	if want := (CPUShare{Busy: 0.5, Nested: 0.375}); share != want {
		t.Errorf("Sample = %+v, want %+v", share, want)
	}
	if own := share.Own(); own != 0.125 {
		t.Errorf("Own = %v, want 0.125", own)
	}
	if again, _ := c.Sample(); again != (CPUShare{}) {
		t.Errorf("Sample with no time passed = %+v, want zero", again)
	}
}

// Board 16690: OnlineCPUs reads /sys/devices/system/cpu/online instead of
// runtime.NumCPU() (sched_getaffinity), so a worker restarted during a --bench
// AllowedCPUs hold still reports all online host CPUs.
func TestOnlineCPUsReadsSysfsOnline(t *testing.T) {
	tmp := t.TempDir()
	prev := Root
	Root = tmp
	t.Cleanup(func() { Root = prev })

	onlinePath := filepath.Join(tmp, "sys", "devices", "system", "cpu", "online")
	if err := os.MkdirAll(filepath.Dir(onlinePath), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"0-15\n", 16},
		{"0-3,8-11\n", 8},
		{"0\n", 1},
		{"0,2,4-7\n", 6},
	} {
		if err := os.WriteFile(onlinePath, []byte(tc.raw), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := OnlineCPUs(); got != tc.want {
			t.Errorf("OnlineCPUs(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

// Commands in a slice under a capped user.slice get its memory, when it is
// fuller than the host's.
func TestMemoryOfTheTightestDomain(t *testing.T) {
	Root = "testdata"
	t.Cleanup(func() { Root = "/" })
	m, err := Memory("/user.slice/user-hotbed.slice")
	if err != nil {
		t.Fatal(err)
	}
	want := Mem{Total: 8 << 30, Available: 1 << 30, SwapTotal: 8192000 * 1024, SwapFree: 8000000 * 1024, Domain: "/user.slice"}
	if m != want {
		t.Errorf("Memory = %+v, want %+v", m, want)
	}
	host, err := Memory("/hotbed.slice")
	if err != nil {
		t.Fatal(err)
	}
	if host.Domain != "" || host.Total != 16384000*1024 {
		t.Errorf("Memory outside any limit = %+v, want the host's", host)
	}
}

// A cgroup's memory.high is where the kernel begins throttling and generating
// memory PSI; admission and parking must treat min(memory.high, memory.max) as
// the cgroup's effective budget so parking triggers BEFORE memory.high stalls.
func TestMemoryUsesTighterMemoryHigh(t *testing.T) {
	tmp := t.TempDir()
	// Host has 32 GiB RAM (24 GiB available = 25% used).
	if err := os.MkdirAll(tmp+"/proc", 0o755); err != nil {
		t.Fatal(err)
	}
	meminfo := "MemTotal:       33554432 kB\nMemAvailable:   25165824 kB\nSwapTotal:       8388608 kB\nSwapFree:        8388608 kB\n"
	if err := os.WriteFile(tmp+"/proc/meminfo", []byte(meminfo), 0o644); err != nil {
		t.Fatal(err)
	}
	// Slice has memory.high=16 GiB, memory.max=18 GiB, memory.current=15.5 GiB.
	sliceDir := tmp + "/sys/fs/cgroup/user.slice/user-1000-hotbed.slice"
	if err := os.MkdirAll(sliceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const giB = 1 << 30
	write := func(name, val string) {
		t.Helper()
		if err := os.WriteFile(sliceDir+"/"+name, []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("memory.high", strconv.FormatInt(16*giB, 10))
	write("memory.max", strconv.FormatInt(18*giB, 10))
	write("memory.current", strconv.FormatInt(15*giB+giB/2, 10))
	write("memory.stat", "inactive_file 0\n")

	prev := Root
	Root = tmp
	t.Cleanup(func() { Root = prev })

	m, err := Memory("/user.slice/user-1000-hotbed.slice")
	if err != nil {
		t.Fatal(err)
	}
	if m.Total != 16*giB || m.Available != giB/2 {
		t.Fatalf("Memory with memory.high=16G, memory.max=18G, current=15.5G = %+v, want Total=16G Available=0.5G", m)
	}

	// memory.max=max with a finite memory.high still enforces memory.high.
	write("memory.max", "max")
	m2, err := Memory("/user.slice/user-1000-hotbed.slice")
	if err != nil {
		t.Fatal(err)
	}
	if m2.Total != 16*giB || m2.Available != giB/2 {
		t.Fatalf("Memory with memory.high=16G, memory.max=max = %+v, want Total=16G Available=0.5G", m2)
	}
}

// A cgroup's finite memory.swap.max caps how much swap commands in the slice
// can use (e.g. BackstopFor's zram cap on ubu1 and asahimbp). Memory must
// report the tightest enclosing swap ceiling rather than raw host /proc/meminfo
// swap so admission sees when slice swap is exhausted.
func TestMemoryUsesTighterCgroupSwapMax(t *testing.T) {
	tmp := t.TempDir()
	if err := os.MkdirAll(tmp+"/proc", 0o755); err != nil {
		t.Fatal(err)
	}
	// Host has 32 GiB RAM (24 GiB available) and 16 GiB swap (12 GiB free).
	meminfo := "MemTotal:       33554432 kB\nMemAvailable:   25165824 kB\nSwapTotal:      16777216 kB\nSwapFree:       12582912 kB\n"
	if err := os.WriteFile(tmp+"/proc/meminfo", []byte(meminfo), 0o644); err != nil {
		t.Fatal(err)
	}
	sliceDir := tmp + "/sys/fs/cgroup/user.slice/user-1000-hotbed.slice"
	if err := os.MkdirAll(sliceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const giB = 1 << 30
	write := func(name, val string) {
		t.Helper()
		if err := os.WriteFile(sliceDir+"/"+name, []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("memory.high", strconv.FormatInt(16*giB, 10))
	write("memory.max", strconv.FormatInt(18*giB, 10))
	write("memory.current", strconv.FormatInt(14*giB, 10))
	write("memory.stat", "inactive_file 0\n")
	write("memory.swap.max", strconv.FormatInt(3*giB, 10))
	write("memory.swap.current", strconv.FormatInt(3*giB, 10))

	prev := Root
	Root = tmp
	t.Cleanup(func() { Root = prev })

	m, err := Memory("/user.slice/user-1000-hotbed.slice")
	if err != nil {
		t.Fatal(err)
	}
	if m.SwapTotal != 3*giB || m.SwapFree != 0 {
		t.Fatalf("Memory with full 3G swap cap = %+v, want SwapTotal=3G SwapFree=0", m)
	}

	// Partially used swap cap reports exact remaining slice headroom.
	write("memory.swap.current", strconv.FormatInt(1*giB, 10))
	m2, err := Memory("/user.slice/user-1000-hotbed.slice")
	if err != nil {
		t.Fatal(err)
	}
	if m2.SwapTotal != 3*giB || m2.SwapFree != 2*giB {
		t.Fatalf("Memory with 1G/3G swap cap = %+v, want SwapTotal=3G SwapFree=2G", m2)
	}

	// memory.swap.max=0 disables swap inside the slice.
	write("memory.swap.max", "0")
	m3, err := Memory("/user.slice/user-1000-hotbed.slice")
	if err != nil {
		t.Fatal(err)
	}
	if m3.SwapTotal != 0 || m3.SwapFree != 0 {
		t.Fatalf("Memory with swap.max=0 = %+v, want SwapTotal=0 SwapFree=0", m3)
	}

	// memory.swap.max=max falls back to host swap.
	write("memory.swap.max", "max")
	m4, err := Memory("/user.slice/user-1000-hotbed.slice")
	if err != nil {
		t.Fatal(err)
	}
	if m4.SwapTotal != 16*giB || m4.SwapFree != 12*giB {
		t.Fatalf("Memory with swap.max=max = %+v, want SwapTotal=16G SwapFree=12G", m4)
	}
}

func TestParseSwaps(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		want    Swap
		wantErr bool
	}{
		{
			name:  "empty",
			input: "",
			want:  Swap{},
		},
		{
			name:  "header only",
			input: "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n",
			want:  Swap{},
		},
		{
			name: "zram only (asahimbp)",
			input: strings.Join([]string{
				"Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority",
				"/dev/zram0                              partition\t8388592\t\t3602992\t\t100",
				"",
			}, "\n"),
			want: Swap{ZramBytes: 8388592 * 1024},
		},
		{
			name: "disk only (vm1 and swapfile)",
			input: strings.Join([]string{
				"Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority",
				"/dev/sdc                                partition\t25165820\t2733244\t\t-1",
				"/swapfile                               file\t\t4194300\t\t0\t\t-2",
			}, "\n"),
			want: Swap{DiskBytes: (25165820 + 4194300) * 1024},
		},
		{
			name: "mixed zram and disk (ubu1 plus second zram)",
			input: strings.Join([]string{
				"Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority",
				"/dev/zram0                              partition\t14527996\t3230604\t\t100",
				"/dev/zram12                             partition\t1048576\t\t0\t\t100",
				"/dev/nvme0n1p3                          partition\t8388604\t\t0\t\t-1",
			}, "\n"),
			want: Swap{ZramBytes: (14527996 + 1048576) * 1024, DiskBytes: 8388604 * 1024},
		},
		{
			name: "devtmpfs-rooted zram partition (/zram1 on vultr-atl-bdaf)",
			input: strings.Join([]string{
				"Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority",
				"/swapfile                               file\t\t8388604\t\t5676\t\t-1",
				"/zram1                                  partition\t31924132\t421824\t\t100",
			}, "\n"),
			want: Swap{ZramBytes: 31924132 * 1024, DiskBytes: 8388604 * 1024},
		},
		{
			name: "non-zram names containing zram count as disk",
			input: strings.Join([]string{
				"Filename\tType\tSize\tUsed\tPriority",
				"/dev/zram-backup\tpartition\t1024\t0\t-1",
				"/swap/zram0\tfile\t2048\t0\t-2",
				"/zram0\tfile\t4096\t0\t-3",
			}, "\n"),
			want: Swap{DiskBytes: (1024 + 2048 + 4096) * 1024},
		},
		{
			name:    "malformed too few fields",
			input:   "Filename Type Size Used Priority\n/dev/zram0 partition 1024\n",
			wantErr: true,
		},
		{
			name:    "malformed non-numeric size",
			input:   "Filename Type Size Used Priority\n/dev/zram0 partition abc 0 100\n",
			wantErr: true,
		},
		{
			name:    "malformed negative size",
			input:   "Filename Type Size Used Priority\n/dev/zram0 partition -1024 0 100\n",
			wantErr: true,
		},
		{
			name:    "malformed overflow size",
			input:   "Filename Type Size Used Priority\n/dev/zram0 partition 9223372036854775807 0 100\n",
			wantErr: true,
		},
		{
			name: "overflow summing zram rows",
			input: strings.Join([]string{
				"Filename Type Size Used Priority",
				"/dev/zram0 partition " + strconv.FormatInt((math.MaxInt64/1024)/2+1, 10) + " 0 100",
				"/dev/zram1 partition " + strconv.FormatInt((math.MaxInt64/1024)/2+1, 10) + " 0 100",
			}, "\n"),
			wantErr: true,
		},
		{
			name: "overflow summing disk rows",
			input: strings.Join([]string{
				"Filename Type Size Used Priority",
				"/dev/sda1 partition " + strconv.FormatInt((math.MaxInt64/1024)/2+1, 10) + " 0 -1",
				"/dev/sdb1 partition " + strconv.FormatInt((math.MaxInt64/1024)/2+1, 10) + " 0 -2",
			}, "\n"),
			wantErr: true,
		},
		{
			name: "overflow summing across zram and disk",
			input: strings.Join([]string{
				"Filename Type Size Used Priority",
				"/dev/zram0 partition " + strconv.FormatInt((math.MaxInt64/1024)/2+1, 10) + " 0 100",
				"/dev/nvme0n1p3 partition " + strconv.FormatInt((math.MaxInt64/1024)/2+1, 10) + " 0 -1",
			}, "\n"),
			wantErr: true,
		},
		{
			name: "max non-overflowing sum across zram and disk",
			input: strings.Join([]string{
				"Filename Type Size Used Priority",
				"/dev/zram0 partition " + strconv.FormatInt((math.MaxInt64/1024)/2+1, 10) + " 0 100",
				"/dev/nvme0n1p3 partition " + strconv.FormatInt((math.MaxInt64/1024)/2, 10) + " 0 -1",
			}, "\n"),
			want: Swap{
				ZramBytes: ((math.MaxInt64/1024)/2 + 1) * 1024,
				DiskBytes: ((math.MaxInt64 / 1024) / 2) * 1024,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSwaps(strings.NewReader(tc.input))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseSwaps succeeded (%+v), want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSwaps: %v", err)
			}
			if got != tc.want {
				t.Errorf("ParseSwaps = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSwapsMissingFile(t *testing.T) {
	Root = t.TempDir()
	t.Cleanup(func() { Root = "/" })

	got, err := Swaps()
	if err != nil {
		t.Fatalf("Swaps on missing file: %v", err)
	}
	if got != (Swap{}) {
		t.Errorf("Swaps on missing file = %+v, want zero", got)
	}
}

func TestMemoryAccountsForMachinedVMCgroup(t *testing.T) {
	tmp := t.TempDir()
	Root = tmp
	t.Cleanup(func() { Root = "/" })

	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(tmp, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Host has 32 GiB RAM (24 GiB available), 16 GiB swap (14 GiB free).
	write("proc/meminfo", strings.Join([]string{
		"MemTotal:       33554432 kB",
		"MemAvailable:   25165824 kB",
		"SwapTotal:      16777216 kB",
		"SwapFree:       14680064 kB",
		"",
	}, "\n"))

	// hotbed.slice is empty (VMs run in machined-vms).
	write("sys/fs/cgroup/hotbed.slice/memory.high", strconv.FormatInt(20<<30, 10)+"\n")
	write("sys/fs/cgroup/hotbed.slice/memory.current", "4096\n")
	write("sys/fs/cgroup/hotbed.slice/memory.stat", "inactive_file 0\n")
	write("sys/fs/cgroup/hotbed.slice/memory.swap.max", strconv.FormatInt(8<<30, 10)+"\n")
	write("sys/fs/cgroup/hotbed.slice/memory.swap.current", "0\n")

	// machined-vms holds 15 GiB RAM of its 20 GiB cap and 6 GiB of its 8 GiB swap cap.
	write("sys/fs/cgroup/machined-vms/memory.high", strconv.FormatInt(20<<30, 10)+"\n")
	write("sys/fs/cgroup/machined-vms/memory.current", strconv.FormatInt(15<<30, 10)+"\n")
	write("sys/fs/cgroup/machined-vms/memory.stat", "inactive_file 0\n")
	write("sys/fs/cgroup/machined-vms/memory.swap.max", strconv.FormatInt(8<<30, 10)+"\n")
	write("sys/fs/cgroup/machined-vms/memory.swap.current", strconv.FormatInt(6<<30, 10)+"\n")

	m, err := Memory("hotbed.slice", "machined-vms")
	if err != nil {
		t.Fatalf("Memory: %v", err)
	}
	if m.Total != 20<<30 || m.Available != 5<<30 {
		t.Errorf("Memory RAM = (total=%d, avail=%d), want (%d, %d)", m.Total, m.Available, int64(20<<30), int64(5<<30))
	}
	if m.SwapTotal != 8<<30 || m.SwapFree != 2<<30 {
		t.Errorf("Memory Swap = (total=%d, free=%d), want (%d, %d)", m.SwapTotal, m.SwapFree, int64(8<<30), int64(2<<30))
	}

	// Missing machined-vms directory is ignored cleanly.
	m2, err := Memory("hotbed.slice", "missing-machined-vms")
	if err != nil {
		t.Fatalf("Memory with missing sibling: %v", err)
	}
	if m2.Total != 32<<30 {
		t.Errorf("Memory with missing sibling total = %d, want host %d", m2.Total, int64(32<<30))
	}
}

func TestParseCPUFingerprint(t *testing.T) {
	amdZenPlus := strings.Join([]string{
		"processor\t: 0",
		"vendor_id\t: AuthenticAMD",
		"cpu family\t: 23",
		"model\t\t: 24",
		"stepping\t: 1",
		"processor\t: 1",
		"vendor_id\t: AuthenticAMD",
		"cpu family\t: 23",
		"model\t\t: 24",
		"stepping\t: 1",
	}, "\n")
	if got, want := parseCPUFingerprint("amd64", amdZenPlus), "linux-x86_64:vendor_id=AuthenticAMD:cpu_family=23:model=24:stepping=1"; got != want {
		t.Errorf("amd64 fingerprint = %q, want %q", got, want)
	}

	arm64Info := strings.Join([]string{
		"processor\t: 0",
		"CPU implementer\t: 0x41",
		"CPU architecture: 8",
		"CPU variant\t: 0x3",
		"CPU part\t: 0xd0c",
		"CPU revision\t: 1",
	}, "\n")
	if got, want := parseCPUFingerprint("arm64", arm64Info), "linux-aarch64:CPU_implementer=0x41:CPU_architecture=8:CPU_variant=0x3:CPU_part=0xd0c:CPU_revision=1"; got != want {
		t.Errorf("arm64 fingerprint = %q, want %q", got, want)
	}

	// Missing required fields must return "" rather than collapsing onto an arch-only fingerprint.
	if got := parseCPUFingerprint("amd64", "vendor_id\t: AuthenticAMD\n"); got != "" {
		t.Errorf("incomplete amd64 cpuinfo = %q, want empty", got)
	}
	if got := parseCPUFingerprint("riscv64", amdZenPlus); got != "" {
		t.Errorf("unsupported arch = %q, want empty", got)
	}
}
