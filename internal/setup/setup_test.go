package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCopyFileAtomic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("hello-hotbed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyFileAtomic(src, dst, 0o600); err != nil {
		t.Fatalf("copyFileAtomic: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello-hotbed" {
		t.Fatalf("dst content = %q, want hello-hotbed", string(got))
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("dst perm = %04o, want 0600", fi.Mode().Perm())
	}
	if err := copyFileAtomic(dir, filepath.Join(dir, "from-dir"), 0o600); err == nil {
		t.Fatal("copyFileAtomic on directory succeeded, want error")
	}
}

// The worker unit orders after network-online.target and machined.service
// (no tailscaled, ZFS mounts, or hard Requires=).
func TestSystemdWorkerUnitDependencies(t *testing.T) {
	unit := SystemdWorkerUnit("/usr/local/bin/hotbed", "/var/lib/hotbed/worker")
	for _, want := range []string{
		"After=network-online.target machined.service\n",
		"Wants=network-online.target machined.service\n",
		"Slice=hotbedworker.slice\n",
		"OOMScoreAdjust=800\n",
		"Nice=10\n",
		"IOSchedulingClass=best-effort\n",
		"IOSchedulingPriority=7\n",
		"CPUWeight=1\n",
		"IOWeight=1\n",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "tailscaled") || strings.Contains(unit, "zfs") || strings.Contains(unit, "Requires=") {
		t.Fatalf("unit has unexpected dependency:\n%s", unit)
	}
}

func TestSystemdMachinedUnit(t *testing.T) {
	slice := SystemdCladefsSlice()
	for _, want := range []string{"CPUWeight=1\n", "IOWeight=1\n"} {
		if !strings.Contains(slice, want) {
			t.Fatalf("cladefs.slice lacks %q:\n%s", want, slice)
		}
	}
	for _, forbid := range []string{"MemoryMin", "MemoryLow", "MemoryHigh", "MemoryMax", "MemorySwapMax"} {
		if strings.Contains(slice, forbid) {
			t.Fatalf("cladefs.slice must omit %q:\n%s", forbid, slice)
		}
	}

	unit := SystemdMachinedUnit(MachinedUnitOptions{
		DataRoots: []string{"/var/lib/cladefsd", "/mnt/cladefs0/cladefsd"},
	})
	for _, want := range []string{
		"Slice=cladefs.slice",
		"User=root",
		"Group=root",
		"OOMScoreAdjust=600",
		"IOSchedulingClass=best-effort",
		"IOSchedulingPriority=7",
		"AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE",
		"CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE",
		"RuntimeDirectory=machined",
		"ExecStartPre=-/bin/rm -f /run/machined/machined.sock",
		"ExecStart=/usr/local/bin/machined --socket /run/machined/machined.sock --images /var/lib/machined/images --state /run/machined/state --helper /usr/local/bin/firecracker --cladefs-config /etc/cladefs/cladefs.toml --cgroup-base /sys/fs/cgroup/machined-vms",
		"ProtectControlGroups=no",
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK AF_PACKET",
		"ReadWritePaths=/var/lib/cladefsd /mnt/cladefs0/cladefsd /run/machined /var/lib/machined/images /sys/fs/cgroup",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("machined.service lacks %q:\n%s", want, unit)
		}
	}
	for _, forbid := range []string{"MemoryMin", "MemoryLow", "MemoryHigh", "MemoryMax", "MemorySwapMax", "User=cladefsd", "Nice="} {
		if strings.Contains(unit, forbid) {
			t.Fatalf("machined.service must not contain %q:\n%s", forbid, unit)
		}
	}

	script := SetupHostScript()
	for _, want := range []string{
		"nsenter --mount=/proc/1/ns/mnt --",
		"/zram*)",
		"in_host_mnt swapon -p 100 \"/dev/zram$dev_num\"",
		"in_host_mnt swapoff \"$dev\"",
		"/proc/sys/vm/max_map_count",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("SetupHostScript lacks %q:\n%s", want, script)
		}
	}
}
