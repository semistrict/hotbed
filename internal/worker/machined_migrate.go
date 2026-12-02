package worker

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/semistrict/hotbed/internal/cladefsconf"
	"github.com/semistrict/hotbed/internal/vm"
)

const (
	linuxMachinedServicePath = "/etc/systemd/system/machined.service"
	linuxCladefsdServicePath = "/etc/systemd/system/cladefsd.service"
	linuxCladefsSlicePath    = "/etc/systemd/system/cladefs.slice"
	linuxCladefsTOMLPath     = "/etc/cladefs/cladefs.toml"
	linuxSetupHostBinPath    = "/usr/local/sbin/hotbed-setup-host"
	linuxWorkerDropInDir     = "/etc/systemd/system/hotbed-worker.service.d"
)

// legacyCladefsdConfig captures the host-specific disk, mount, peer, and
// telemetry settings parsed from an existing Linux cladefsd.service unit.
type legacyCladefsdConfig struct {
	DataRoots         []string
	EphemeralJournal  string
	PeerAddress       string
	PeerTLS           string
	Metrics           string
	DrainSecs         int
	After             []string
	RequiresMountsFor []string
}

// parseLegacyCladefsdService parses an existing Linux cladefsd.service unit
// file so a host migrating to machined.service preserves its NVMe disk roots,
// mount ordering, peer-mesh address/TLS directory, and drain/metrics settings.
func parseLegacyCladefsdService(unitText string) legacyCladefsdConfig {
	cfg := legacyCladefsdConfig{
		Metrics:   "127.0.0.1:9184",
		DrainSecs: 60,
	}
	env := map[string]string{}
	section := ""
	for _, raw := range strings.Split(unitText, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch section {
		case "[Unit]":
			switch k {
			case "After":
				cfg.After = append(cfg.After, strings.Fields(v)...)
			case "RequiresMountsFor":
				cfg.RequiresMountsFor = append(cfg.RequiresMountsFor, strings.Fields(v)...)
			}
		case "[Service]":
			if k == "Environment" {
				v = strings.Trim(v, `"`)
				if ek, ev, found := strings.Cut(v, "="); found {
					env[strings.TrimSpace(ek)] = strings.TrimSpace(ev)
				}
			}
		}
	}

	seen := map[string]bool{}
	addRoot := func(r string) {
		r = filepath.Clean(strings.TrimSpace(r))
		if r == "" || r == "." || r == "/" || seen[r] {
			return
		}
		seen[r] = true
		cfg.DataRoots = append(cfg.DataRoots, r)
	}
	for _, p := range strings.Split(env["CLADEFSD_ROOTS"], ":") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if filepath.Base(clean) == "cells" {
			clean = filepath.Dir(clean)
		}
		addRoot(clean)
	}
	if len(cfg.DataRoots) == 0 {
		addRoot("/var/lib/cladefsd")
	}
	if eph := strings.TrimSpace(env["CLADEFSD_EPHEMERAL"]); eph != "" {
		cfg.EphemeralJournal = filepath.Clean(eph)
	} else {
		cfg.EphemeralJournal = filepath.Join(cfg.DataRoots[0], "ephemeral")
	}
	cfg.PeerAddress = strings.TrimSpace(env["CLADEFSD_PEER_ADDRESS"])
	cfg.PeerTLS = strings.TrimSpace(env["CLADEFSD_PEER_TLS"])
	if m := strings.TrimSpace(env["CLADEFSD_METRICS"]); m != "" {
		cfg.Metrics = m
	}
	if d, err := strconv.Atoi(strings.TrimSpace(env["CLADEFSD_DRAIN"])); err == nil && d > 0 {
		cfg.DrainSecs = d
	}
	return cfg
}

// renderCladefsTOML renders /etc/cladefs/cladefs.toml for machined's embedded
// cladefs daemon from bucketURL and legacy host settings.
func renderCladefsTOML(bucketURL string, cfg legacyCladefsdConfig) (string, error) {
	bucketURL = strings.TrimSpace(bucketURL)
	if bucketURL == "" {
		return "", fmt.Errorf("CLADEFSD_BUCKET is empty")
	}
	roots := cfg.DataRoots
	if len(roots) == 0 {
		roots = []string{"/var/lib/cladefsd"}
	}
	eph := cmp.Or(cfg.EphemeralJournal, filepath.Join(roots[0], "ephemeral"))
	metrics := cmp.Or(cfg.Metrics, "127.0.0.1:9184")
	drainSecs := cfg.DrainSecs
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
	if cfg.PeerAddress != "" || cfg.PeerTLS != "" {
		b.WriteString("[peers]\n")
		if cfg.PeerAddress != "" {
			fmt.Fprintf(&b, "address = %s\n", strconv.Quote(cfg.PeerAddress))
		}
		if cfg.PeerTLS != "" {
			fmt.Fprintf(&b, "tls_dir = %s\n", strconv.Quote(cfg.PeerTLS))
		}
		b.WriteString("\n")
	}
	b.WriteString("[telemetry]\n")
	fmt.Fprintf(&b, "metrics = %s\n", strconv.Quote(metrics))
	b.WriteString("log_format = \"json\"\n")
	return b.String(), nil
}

// bucketFromEnvFile extracts CLADEFSD_BUCKET from /etc/cladefs/cladefsd.env text.
func bucketFromEnvFile(envText string) string {
	env, err := cladefsconf.ParseEnv(envText)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(env.Get("CLADEFSD_BUCKET"))
}

const linuxSetupHostScript = `#!/bin/bash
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

const linuxCladefsSliceUnit = `[Unit]
Description=cladefs (machined and embedded cladefsd memory protection)

[Slice]
MemoryLow=4G
`

func renderMachinedUnitFromLegacy(cfg legacyCladefsdConfig, sock, images, helper string) string {
	sock = cmp.Or(sock, vm.DefaultLinuxMachinedSock)
	images = cmp.Or(images, vm.DefaultLinuxMachinedImages)
	helper = cmp.Or(helper, defaultFirecrackerBin)
	roots := cfg.DataRoots
	if len(roots) == 0 {
		roots = []string{"/var/lib/cladefsd"}
	}
	afterUnits := []string{"network-online.target", "local-fs.target"}
	seenAfter := map[string]bool{"network-online.target": true, "local-fs.target": true}
	for _, u := range cfg.After {
		if u == "" || seenAfter[u] {
			continue
		}
		seenAfter[u] = true
		afterUnits = append(afterUnits, u)
	}
	rwPaths := make([]string, 0, len(roots)+3)
	rwPaths = append(rwPaths, roots...)
	rwPaths = append(rwPaths, filepath.Dir(sock), images, "/sys/fs/cgroup")

	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=cladefs microVM and extent daemon (machined)\n")
	fmt.Fprintf(&b, "After=%s\n", strings.Join(afterUnits, " "))
	b.WriteString("Wants=network-online.target\n")
	if len(cfg.RequiresMountsFor) > 0 {
		fmt.Fprintf(&b, "RequiresMountsFor=%s\n", strings.Join(cfg.RequiresMountsFor, " "))
	}
	b.WriteString("\n[Service]\n")
	b.WriteString("Type=exec\n")
	b.WriteString("Slice=cladefs.slice\n")
	b.WriteString("User=cladefsd\n")
	b.WriteString("Group=cladefsd\n")
	b.WriteString("SupplementaryGroups=kvm\n")
	b.WriteString("AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN\n")
	b.WriteString("CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN\n")
	b.WriteString("RuntimeDirectory=machined\n")
	b.WriteString("RuntimeDirectoryMode=0750\n")
	b.WriteString("EnvironmentFile=/etc/cladefs/cladefsd.env\n")
	b.WriteString("LoadCredential=master-key:/etc/cladefs/master-key\n")
	b.WriteString("Environment=CLADEFS_MASTER_KEY_FILE=%d/master-key\n")
	fmt.Fprintf(&b, "ExecStartPre=+%s\n", linuxSetupHostBinPath)
	fmt.Fprintf(&b, "ExecStartPre=-/bin/rm -f %s\n", sock)
	fmt.Fprintf(&b, "ExecStart=%s --socket %s --images %s --state %s --helper %s --cladefs-config %s --cgroup-base %s\n",
		defaultCladefsdBin,
		sock,
		images,
		vm.DefaultLinuxMachinedState,
		helper,
		linuxCladefsTOMLPath,
		vm.DefaultLinuxMachinedCgroupBase,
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
	if cfg.PeerTLS != "" {
		fmt.Fprintf(&b, "ReadOnlyPaths=%s\n", cfg.PeerTLS)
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

// patchMachinedUnitCapabilities ensures an existing machined.service unit
// grants CAP_SYS_ADMIN (required by machined's isolated per-VM CLONE_NEWNET
// network namespaces and Firecracker pre_exec setns/unshare). Returns the
// updated unit text and whether any change was made.
func patchMachinedUnitCapabilities(unit string) (string, bool) {
	lines := strings.Split(unit, "\n")
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "AmbientCapabilities=") || strings.HasPrefix(trimmed, "CapabilityBoundingSet=") {
			if !slices.Contains(strings.Fields(strings.SplitN(trimmed, "=", 2)[1]), "CAP_SYS_ADMIN") {
				lines[i] = trimmed + " CAP_SYS_ADMIN"
				changed = true
			}
		}
	}
	if !changed {
		return unit, false
	}
	return strings.Join(lines, "\n"), true
}
