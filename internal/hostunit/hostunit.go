// Package hostunit renders the systemd units, host setup script, and
// cladefs.toml configuration managed on Linux worker hosts by both
// `hotbed worker setup` and `hotbed serve` startup reconciliation.
package hostunit

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/semistrict/hotbed/internal/vm"
)

// MachinedCapabilities lists the Linux capabilities machined.service retains
// in its CapabilityBoundingSet so it can create per-VM pivot_root + UID/GID
// Firecracker jails (cladefs board 15772), inspect/reclaim cross-UID VM peers
// (SO_PEERPIDFD / pidfd_getfd / process_madvise via CAP_SYS_PTRACE), configure
// isolated TAP/netns interfaces, cgroup v2 leaves, and read-only ublk devices,
// while each Firecracker child drops permanently to a distinct unprivileged
// per-VM UID/GID with zero capabilities.
var MachinedCapabilities = []string{
	"CAP_CHOWN",
	"CAP_FOWNER",
	"CAP_KILL",
	"CAP_DAC_OVERRIDE",
	"CAP_DAC_READ_SEARCH",
	"CAP_NET_ADMIN",
	"CAP_NET_RAW",
	"CAP_SYS_ADMIN",
	"CAP_SETUID",
	"CAP_SETGID",
	"CAP_MKNOD",
	"CAP_SYS_PTRACE",
}

const (
	DefaultWorkerService   = "hotbed-worker.service"
	DefaultWorkerSlice     = "hotbedworker.slice"
	DefaultMachinedService = "machined.service"
	DefaultCladefsSlice    = "cladefs.slice"
	DefaultSystemdUnitDir  = "/etc/systemd/system"
	DefaultSetupHostBin    = "/usr/local/sbin/hotbed-setup-host"
	DefaultCladefsTOML     = "/etc/cladefs/cladefs.toml"
	DefaultCladefsEnv      = "/etc/cladefs/cladefsd.env"
	DefaultMasterKeyFile   = "/etc/cladefs/master-key"
	DefaultMachinedBin     = "/usr/local/bin/machined"
	DefaultFirecrackerBin  = "/usr/local/bin/firecracker"
	DefaultHotbedBin       = "/usr/local/bin/hotbed"

	// OOM kill order on Linux hosts (higher oom_score_adj is killed first):
	//   1000: Firecracker VMs, host commands, and L0 falsim runs (unit.OOMScoreAdjust)
	//    800: hotbed-worker.service (and direct git/tar/zstd children)
	//    600: machined.service (embedded cladefsd)
	//   0..300: desktop apps (browsers, IDEs, Electron/T3 Code, user session)
	//  -1000..0: core system services
	WorkerOOMScoreAdjust   = 800
	MachinedOOMScoreAdjust = 600
)

// SystemdWorkerSlice renders hotbedworker.slice (no dash in the name so
// systemd keeps it a top-level sibling of user.slice rather than nesting it
// under hotbed.slice's command memory backstop) with low CPU and IO weight so
// the worker daemon yields to desktop and system processes while keeping a
// small floor for controller heartbeats and memory reclaim, and a stricter
// systemd-oomd threshold than desktop user@.service (50%).
func SystemdWorkerSlice() string {
	return "[Unit]\n" +
		"Description=hotbed worker daemon\n\n" +
		"[Slice]\n" +
		"CPUWeight=1\n" +
		"IOWeight=1\n" +
		"ManagedOOMMemoryPressure=kill\n" +
		"ManagedOOMMemoryPressureLimit=40%\n"
}

// SystemdWorkerPriorityDropIn renders a systemd drop-in that applies the same
// low-priority slice, CPU/IO weights, nice level, I/O scheduling class, and
// OOM score adjustment to existing unmanaged hotbed-worker.service units.
func SystemdWorkerPriorityDropIn() string {
	return fmt.Sprintf("[Service]\n"+
		"Slice=%s\n"+
		"OOMScoreAdjust=%d\n"+
		"Nice=10\n"+
		"IOSchedulingClass=best-effort\n"+
		"IOSchedulingPriority=7\n"+
		"CPUWeight=1\n"+
		"IOWeight=1\n",
		DefaultWorkerSlice,
		WorkerOOMScoreAdjust,
	)
}

// SystemdWorkerUnit renders the systemd unit file for hotbed-worker.service.
func SystemdWorkerUnit(binaryPath, stateDir string) string {
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=hotbed worker\n")
	b.WriteString("After=network-online.target machined.service\n")
	b.WriteString("Wants=network-online.target machined.service\n\n")
	b.WriteString("[Service]\n")
	fmt.Fprintf(&b, "Slice=%s\n", DefaultWorkerSlice)
	fmt.Fprintf(&b, "ExecStart=%s serve %s\n", systemdQuote(binaryPath), systemdQuote(stateDir))
	fmt.Fprintf(&b, "OOMScoreAdjust=%d\n", WorkerOOMScoreAdjust)
	b.WriteString("Nice=10\n")
	b.WriteString("IOSchedulingClass=best-effort\n")
	b.WriteString("IOSchedulingPriority=7\n")
	b.WriteString("CPUWeight=1\n")
	b.WriteString("IOWeight=1\n")
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=5\n")
	b.WriteString("LimitNOFILE=1048576\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String()
}

// SystemdCladefsSlice renders cladefs.slice for machined (and its embedded
// cladefs daemon). Per cladefs docs/operating.md, set none of MemoryMin=,
// MemoryLow=, MemoryHigh=, MemoryMax=, or MemorySwapMax= on the daemon's cgroup
// or slice so the kernel never protects cold DAX cache over VMs' hot memory.
// CPUWeight=1 and IOWeight=1 keep machined/cladefsd below desktop apps
// (user.slice weight 100) while staying SCHED_NORMAL above SCHED_IDLE VMs so
// memory reclaim and control RPCs never starve.
func SystemdCladefsSlice() string {
	return "[Unit]\n" +
		"Description=cladefs (machined and embedded cladefsd)\n\n" +
		"[Slice]\n" +
		"CPUWeight=1\n" +
		"IOWeight=1\n"
}

// SetupHostScript returns the idempotent root pre-start script that enforces
// cladefsd's host prerequisites: swap on zram alone (swapping off any disk or
// file swap so decrypted tenant memory never touches disk), vm.max_map_count
// >= 1048576, MGLRU enabled with min_ttl_ms=1000, and at least MemTotal/2 of
// zstd zram swap active.
//
// Because machined.service runs ExecStartPre=+ inside a private mount namespace
// (ProtectSystem=strict, PrivateTmp=yes), swapon/swapoff run in PID 1's mount
// namespace via nsenter; otherwise Linux d_path() records /zramN instead of
// /dev/zramN in /proc/swaps, which cladefsd's swap::on_zram_alone rejects.
func SetupHostScript() string {
	return `#!/bin/bash
set -euo pipefail
# Idempotent host setup for cladefsd's TMO+zram memory governor inside machined:
# ensure swap is on zram alone, raise vm.max_map_count, enable MGLRU, and ensure
# at least MemTotal/2 of zram swap is active.
in_host_mnt() {
  if [[ -r /proc/1/ns/mnt ]] && command -v nsenter >/dev/null 2>&1; then
    nsenter --mount=/proc/1/ns/mnt -- "$@"
  else
    "$@"
  fi
}
while read -r dev _; do
  case "$dev" in
    Filename|""|/dev/zram*) ;;
    /zram*)
      in_host_mnt swapoff "/dev$dev" || true
      in_host_mnt swapon -p 100 "/dev$dev" || true
      ;;
    *) in_host_mnt swapoff "$dev" || true ;;
  esac
done < /proc/swaps
if [[ -w /proc/sys/vm/max_map_count ]]; then
  cur_maps=$(cat /proc/sys/vm/max_map_count)
  if [[ -n $cur_maps && $cur_maps -lt 1048576 ]]; then
    echo 1048576 > /proc/sys/vm/max_map_count
  fi
fi
if [[ -w /sys/kernel/mm/lru_gen/enabled ]]; then
  echo y > /sys/kernel/mm/lru_gen/enabled
fi
if [[ -w /sys/kernel/mm/lru_gen/min_ttl_ms ]]; then
  echo 1000 > /sys/kernel/mm/lru_gen/min_ttl_ms
fi
mem_kb=$(awk '/^MemTotal:/ {print $2}' /proc/meminfo)
swap_kb=$(awk '/^SwapTotal:/ {print $2}' /proc/meminfo)
if [[ -n $mem_kb && -n $swap_kb && $((swap_kb * 2)) -lt $mem_kb ]]; then
  modprobe zram
  dev_num=$(cat /sys/class/zram-control/hot_add)
  echo zstd > "/sys/block/zram$dev_num/comp_algorithm" 2>/dev/null || echo lz4 > "/sys/block/zram$dev_num/comp_algorithm"
  echo $((mem_kb * 1024)) > "/sys/block/zram$dev_num/disksize"
  mkswap "/dev/zram$dev_num" >/dev/null
  in_host_mnt swapon -p 100 "/dev/zram$dev_num"
fi
`
}

// MachinedUnitOptions configures the Linux machined.service systemd unit.
// Zero fields use standard Linux host defaults.
type MachinedUnitOptions struct {
	Binary            string   // default /usr/local/bin/machined
	Helper            string   // default /usr/local/bin/firecracker
	Socket            string   // default /run/machined/machined.sock
	ImagesDir         string   // default /var/lib/machined/images
	StateDir          string   // default /run/machined/state
	CladefsConfig     string   // default /etc/cladefs/cladefs.toml
	EnvFile           string   // default /etc/cladefs/cladefsd.env
	MasterKeyFile     string   // default /etc/cladefs/master-key
	CgroupBase        string   // default /sys/fs/cgroup/machined-vms
	DataRoots         []string // default [/var/lib/cladefsd]
	ReadOnlyPaths     []string // optional ReadOnlyPaths (e.g. /etc/cladefs/peer-tls)
	After             []string // extra After= units (e.g. tailscaled.service, mount units)
	RequiresMountsFor []string // optional RequiresMountsFor= paths
	User              string   // default root (machined requires euid 0 for per-VM Firecracker pivot_root + UID/GID jail)
	SetupHostBin      string   // optional root ExecStartPre=+ host setup command
}

// SystemdMachinedUnit renders machined.service for a Linux worker host.
// machined embeds cladefsd and spawns Firecracker VMs directly with TAP +
// AF_PACKET userspace networking (machine_net) and per-VM cgroup v2 leaves.
func SystemdMachinedUnit(opts MachinedUnitOptions) string {
	bin := cmp.Or(opts.Binary, DefaultMachinedBin)
	helper := cmp.Or(opts.Helper, DefaultFirecrackerBin)
	sock := cmp.Or(opts.Socket, vm.DefaultLinuxMachinedSock)
	images := cmp.Or(opts.ImagesDir, vm.DefaultLinuxMachinedImages)
	state := cmp.Or(opts.StateDir, vm.DefaultLinuxMachinedState)
	cfg := cmp.Or(opts.CladefsConfig, DefaultCladefsTOML)
	envFile := cmp.Or(opts.EnvFile, DefaultCladefsEnv)
	masterKey := cmp.Or(opts.MasterKeyFile, DefaultMasterKeyFile)
	cgBase := cmp.Or(opts.CgroupBase, vm.DefaultLinuxMachinedCgroupBase)
	user := cmp.Or(opts.User, "root")
	roots := opts.DataRoots
	if len(roots) == 0 {
		roots = []string{"/var/lib/cladefsd"}
	}
	rwPaths := make([]string, 0, len(roots)+3)
	for _, r := range roots {
		rwPaths = append(rwPaths, systemdQuote(r))
	}
	rwPaths = append(rwPaths, systemdQuote(filepath.Dir(sock)), systemdQuote(images), "/sys/fs/cgroup")

	afterUnits := []string{"network-online.target", "local-fs.target"}
	seenAfter := map[string]bool{"network-online.target": true, "local-fs.target": true}
	for _, u := range opts.After {
		if u == "" || seenAfter[u] {
			continue
		}
		seenAfter[u] = true
		afterUnits = append(afterUnits, u)
	}

	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=cladefs microVM and extent daemon (machined)\n")
	fmt.Fprintf(&b, "After=%s\n", strings.Join(afterUnits, " "))
	b.WriteString("Wants=network-online.target\n")
	if len(opts.RequiresMountsFor) > 0 {
		quoted := make([]string, 0, len(opts.RequiresMountsFor))
		for _, p := range opts.RequiresMountsFor {
			quoted = append(quoted, systemdQuote(p))
		}
		fmt.Fprintf(&b, "RequiresMountsFor=%s\n", strings.Join(quoted, " "))
	}
	b.WriteString("\n[Service]\n")
	b.WriteString("Type=exec\n")
	b.WriteString("Slice=cladefs.slice\n")
	fmt.Fprintf(&b, "User=%s\n", user)
	fmt.Fprintf(&b, "Group=%s\n", user)
	caps := strings.Join(MachinedCapabilities, " ")
	if user != "root" {
		b.WriteString("SupplementaryGroups=kvm\n")
	}
	// AmbientCapabilities must mirror CapabilityBoundingSet even when User=root:
	// on systemd 255+ (Ubuntu 24.04), combining NoNewPrivileges=yes with seccomp
	// directives (ProtectKernelTunables, ProtectKernelModules, RestrictRealtime,
	// LockPersonality) without AmbientCapabilities causes sd-executor to strip
	// CAP_SETUID from CapEff/CapPrm, breaking machined's per-VM Firecracker
	// setresuid() jail drop with EPERM.
	fmt.Fprintf(&b, "AmbientCapabilities=%s\n", caps)
	fmt.Fprintf(&b, "CapabilityBoundingSet=%s\n", caps)
	b.WriteString("RuntimeDirectory=machined\n")
	b.WriteString("RuntimeDirectoryMode=0750\n")
	fmt.Fprintf(&b, "EnvironmentFile=%s\n", systemdQuote(envFile))
	fmt.Fprintf(&b, "LoadCredential=master-key:%s\n", systemdQuote(masterKey))
	b.WriteString("Environment=CLADEFS_MASTER_KEY_FILE=%d/master-key\n")
	if opts.SetupHostBin != "" {
		fmt.Fprintf(&b, "ExecStartPre=+%s\n", systemdQuote(opts.SetupHostBin))
	}
	fmt.Fprintf(&b, "ExecStartPre=-/bin/rm -f %s\n", systemdQuote(sock))
	fmt.Fprintf(&b, "ExecStart=%s --socket %s --images %s --state %s --helper %s --cladefs-config %s --cgroup-base %s\n",
		systemdQuote(bin),
		systemdQuote(sock),
		systemdQuote(images),
		systemdQuote(state),
		systemdQuote(helper),
		systemdQuote(cfg),
		systemdQuote(cgBase),
	)
	fmt.Fprintf(&b, "OOMScoreAdjust=%d\n", MachinedOOMScoreAdjust)
	// Lower disk I/O priority below desktop/system best-effort (4). Nice= is
	// intentionally omitted here so measurement VMs (--bench, moved out of
	// machined-vms into benchSlice) inherit nice 0, while normal VMs yield to
	// desktop apps via machined-vms cgroup cpu.idle=1 and io.prio.class=idle.
	b.WriteString("IOSchedulingClass=best-effort\n")
	b.WriteString("IOSchedulingPriority=7\n")
	b.WriteString("LimitNOFILE=1048576\n")
	b.WriteString("KillSignal=SIGTERM\n")
	b.WriteString("TimeoutStopSec=90\n")
	b.WriteString("Restart=always\n")
	b.WriteString("RestartSec=2\n")
	b.WriteString("NoNewPrivileges=yes\n")
	b.WriteString("ProtectSystem=strict\n")
	b.WriteString("ProtectHome=yes\n")
	b.WriteString("PrivateTmp=yes\n")
	fmt.Fprintf(&b, "ReadWritePaths=%s\n", strings.Join(rwPaths, " "))
	if len(opts.ReadOnlyPaths) > 0 {
		ro := make([]string, 0, len(opts.ReadOnlyPaths))
		for _, p := range opts.ReadOnlyPaths {
			ro = append(ro, systemdQuote(p))
		}
		fmt.Fprintf(&b, "ReadOnlyPaths=%s\n", strings.Join(ro, " "))
	}
	b.WriteString("ProtectKernelTunables=yes\n")
	b.WriteString("ProtectKernelModules=yes\n")
	b.WriteString("ProtectControlGroups=no\n")
	b.WriteString("RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK AF_PACKET\n")
	b.WriteString("RestrictRealtime=yes\n")
	b.WriteString("LockPersonality=yes\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String()
}

// CladefsTOMLOptions configures /etc/cladefs/cladefs.toml for machined's
// embedded cladefs daemon.
type CladefsTOMLOptions struct {
	BucketURL        string
	DataRoots        []string // default [/var/lib/cladefsd]
	EphemeralJournal string   // default <DataRoots[0]>/ephemeral
	PeerAddress      string
	PeerTLS          string
	Metrics          string // default 127.0.0.1:9184
	DrainSecs        int    // default 60
}

// CladefsSite is the [peers].site of every node's cladefs, the same on all:
// daemons of different sites refuse each other's calls, so could not hand a
// cell over. Which nodes are near each other, and so are to fetch parts from
// each other, is the worker config's cladefs_peer_site, by which the controller
// picks each daemon's peers. cf-controller/src/cloud/bootstrap.ts has it too.
const CladefsSite = "hotbed"

// RenderCladefsTOML renders /etc/cladefs/cladefs.toml for machined's embedded
// cladefs daemon.
func RenderCladefsTOML(opts CladefsTOMLOptions) (string, error) {
	bucketURL := strings.TrimSpace(opts.BucketURL)
	if bucketURL == "" {
		return "", fmt.Errorf("CLADEFSD_BUCKET is empty")
	}
	roots := opts.DataRoots
	if len(roots) == 0 {
		roots = []string{"/var/lib/cladefsd"}
	}
	eph := cmp.Or(strings.TrimSpace(opts.EphemeralJournal), filepath.Join(roots[0], "ephemeral"))
	metrics := cmp.Or(strings.TrimSpace(opts.Metrics), "127.0.0.1:9184")
	drainSecs := opts.DrainSecs
	if drainSecs <= 0 {
		drainSecs = 60
	}

	var b strings.Builder
	b.WriteString("[daemon]\n")
	b.WriteString("vm_socket = \"/run/machined/cladefs-vm.sock\"\n")
	fmt.Fprintf(&b, "drain_secs = %d\n\n", drainSecs)
	b.WriteString("[bucket]\n")
	fmt.Fprintf(&b, "url = %s\n\n", strconv.Quote(bucketURL))
	b.WriteString("[disk]\n")
	b.WriteString("part_cache = true\n")
	fmt.Fprintf(&b, "ephemeral_journal = %s\n\n", strconv.Quote(eph))
	for i, r := range roots {
		b.WriteString("[[disks]]\n")
		fmt.Fprintf(&b, "id = \"disk-%d\"\n", i)
		fmt.Fprintf(&b, "path = %s\n\n", strconv.Quote(r))
	}
	fmt.Fprintf(&b, "[peers]\nsite = %s\n", strconv.Quote(CladefsSite))
	if opts.PeerAddress != "" {
		fmt.Fprintf(&b, "address = %s\n", strconv.Quote(opts.PeerAddress))
	}
	if opts.PeerTLS != "" {
		fmt.Fprintf(&b, "tls_dir = %s\n", strconv.Quote(opts.PeerTLS))
	}
	b.WriteString("\n")
	b.WriteString("[telemetry]\n")
	fmt.Fprintf(&b, "metrics = %s\n", strconv.Quote(metrics))
	b.WriteString("log_format = \"json\"\n")
	return b.String(), nil
}

// CellRoots returns the colon-separated <root>/cells/hotbed paths for roots.
func CellRoots(roots []string) string {
	if len(roots) == 0 {
		roots = []string{"/var/lib/cladefsd"}
	}
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		out = append(out, filepath.Join(filepath.Clean(r), "cells", "hotbed"))
	}
	return strings.Join(out, ":")
}

func systemdQuote(s string) string {
	if !strings.ContainsAny(s, " \t\n\"'\\") {
		return s
	}
	return strconv.Quote(s)
}
