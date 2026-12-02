package setup

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/semistrict/hotbed/internal/vm"
)

// SystemdWorkerUnit renders the systemd unit file for hotbed-worker.service.
func SystemdWorkerUnit(binaryPath, stateDir string) string {
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=hotbed worker\n")
	b.WriteString("After=network-online.target machined.service\n")
	b.WriteString("Wants=network-online.target machined.service\n\n")
	b.WriteString("[Service]\n")
	fmt.Fprintf(&b, "ExecStart=%s serve %s\n", systemdQuote(binaryPath), systemdQuote(stateDir))
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=5\n")
	b.WriteString("LimitNOFILE=1048576\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String()
}

// SystemdCladefsSlice renders cladefs.slice protecting machined (and its
// embedded cladefs daemon) from memory pressure without setting MemoryMax
// (cladefsd's memory governor manages its own page cache and zram reclaim).
func SystemdCladefsSlice() string {
	return "[Unit]\n" +
		"Description=cladefs (machined and embedded cladefsd memory protection)\n\n" +
		"[Slice]\n" +
		"MemoryLow=4G\n"
}

// SetupHostScript returns the idempotent root pre-start script that enables
// MGLRU and ensures at least MemTotal/2 of zram swap is active for machined's
// embedded cladefsd memory governor.
func SetupHostScript() string {
	return `#!/bin/bash
set -euo pipefail
# Idempotent host setup for cladefsd's TMO+zram memory governor inside machined:
# enable MGLRU and ensure at least MemTotal/2 of zram swap is active.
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
  swapon -p 100 "/dev/zram$dev_num"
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
	User              string   // default cladefsd
	SetupHostBin      string   // optional root ExecStartPre=+ host setup command
}

// SystemdMachinedUnit renders machined.service for a Linux worker host.
// machined embeds cladefsd and spawns Firecracker VMs directly with TAP +
// AF_PACKET userspace networking (machine_net) and per-VM cgroup v2 leaves.
func SystemdMachinedUnit(opts MachinedUnitOptions) string {
	bin := cmp.Or(opts.Binary, "/usr/local/bin/machined")
	helper := cmp.Or(opts.Helper, "/usr/local/bin/firecracker")
	sock := cmp.Or(opts.Socket, vm.DefaultLinuxMachinedSock)
	images := cmp.Or(opts.ImagesDir, vm.DefaultLinuxMachinedImages)
	state := cmp.Or(opts.StateDir, vm.DefaultLinuxMachinedState)
	cfg := cmp.Or(opts.CladefsConfig, "/etc/cladefs/cladefs.toml")
	envFile := cmp.Or(opts.EnvFile, "/etc/cladefs/cladefsd.env")
	masterKey := cmp.Or(opts.MasterKeyFile, "/etc/cladefs/master-key")
	cgBase := cmp.Or(opts.CgroupBase, vm.DefaultLinuxMachinedCgroupBase)
	user := cmp.Or(opts.User, vm.DefaultVMUser)
	roots := opts.DataRoots
	if len(roots) == 0 {
		roots = []string{"/var/lib/cladefsd"}
	}
	rwPaths := make([]string, 0, len(roots)+3)
	for _, r := range roots {
		rwPaths = append(rwPaths, systemdQuote(r))
	}
	rwPaths = append(rwPaths, systemdQuote("/run/machined"), systemdQuote(images), "/sys/fs/cgroup")

	afterUnits := []string{"network-online.target", "local-fs.target"}
	for _, u := range opts.After {
		if u == "" || u == "network-online.target" || u == "local-fs.target" {
			continue
		}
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
	b.WriteString("SupplementaryGroups=kvm\n")
	b.WriteString("AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN\n")
	b.WriteString("CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN\n")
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
	b.WriteString("MemoryLow=4G\n")
	b.WriteString("OOMScoreAdjust=-900\n")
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

// launchAgentExitTimeout is how many seconds launchd gives hotbed's daemon
// to exit before it kills it: more than it takes to stop the Mac's worker
// and machined (macworker.Supervisor: 30 s, then 90 s).
const launchAgentExitTimeout = 150

// LaunchAgentPlist renders the macOS LaunchAgent plist that runs program
// with args from login on, and again whenever it exits: hotbed's daemon.
func LaunchAgentPlist(label, program string, args []string, logPath string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", xmlEscape(label))
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(program))
	for _, a := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(a))
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	// What it runs is in process groups of its own, which it stops itself
	// as it exits; launchd leaves them to it.
	b.WriteString("  <key>AbandonProcessGroup</key>\n  <true/>\n")
	// Told to exit while it stops the worker and machined, it finishes first.
	fmt.Fprintf(&b, "  <key>ExitTimeOut</key>\n  <integer>%d</integer>\n", launchAgentExitTimeout)
	fmt.Fprintf(&b, "  <key>StandardOutPath</key>\n  <string>%s</string>\n", xmlEscape(logPath))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key>\n  <string>%s</string>\n", xmlEscape(logPath))
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

func systemdQuote(s string) string {
	if !strings.ContainsAny(s, " \t\n\"'\\") {
		return s
	}
	return strconv.Quote(s)
}

// LinuxSetupMeta is persisted in root-owned /etc/hotbed/worker-*.json on Linux
// so status, start, stop, and destroy know how the worker was configured.
type LinuxSetupMeta struct {
	StateDir    string `json:"stateDir"`
	User        string `json:"user"`
	Controller  string `json:"controller"`
	StorageMode string `json:"storageMode,omitempty"` // "cladefs"
	ServiceName string `json:"serviceName"`
}
