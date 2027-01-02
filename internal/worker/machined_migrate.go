package worker

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/semistrict/hotbed/internal/cladefsconf"
	"github.com/semistrict/hotbed/internal/hostunit"
	"github.com/semistrict/hotbed/internal/vm"
)

const (
	linuxMachinedServicePath     = "/etc/systemd/system/machined.service"
	linuxCladefsdServicePath     = "/etc/systemd/system/cladefsd.service"
	linuxCladefsSlicePath        = "/etc/systemd/system/cladefs.slice"
	linuxWorkerServicePath       = "/etc/systemd/system/hotbed-worker.service"
	linuxWorkerSlicePath         = "/etc/systemd/system/hotbedworker.slice"
	linuxCladefsTOMLPath         = "/etc/cladefs/cladefs.toml"
	linuxSetupHostBinPath        = "/usr/local/sbin/hotbed-setup-host"
	linuxWorkerDropInDir         = "/etc/systemd/system/hotbed-worker.service.d"
	linuxWorkerPriorityDropIn    = "/etc/systemd/system/hotbed-worker.service.d/priority.conf"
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
	return hostunit.RenderCladefsTOML(hostunit.CladefsTOMLOptions{
		BucketURL:        bucketURL,
		DataRoots:        cfg.DataRoots,
		EphemeralJournal: cfg.EphemeralJournal,
		PeerAddress:      cfg.PeerAddress,
		PeerTLS:          cfg.PeerTLS,
		Metrics:          cfg.Metrics,
		DrainSecs:        cfg.DrainSecs,
	})
}

// bucketFromEnvFile extracts CLADEFSD_BUCKET from /etc/cladefs/cladefsd.env text.
func bucketFromEnvFile(envText string) string {
	env, err := cladefsconf.ParseEnv(envText)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(env.Get("CLADEFSD_BUCKET"))
}

var (
	linuxSetupHostScript       = hostunit.SetupHostScript()
	linuxCladefsSliceUnit      = hostunit.SystemdCladefsSlice()
	linuxWorkerSliceUnit       = hostunit.SystemdWorkerSlice()
	linuxWorkerPriorityDropInS = hostunit.SystemdWorkerPriorityDropIn()
)

// unitHasDirective reports whether a systemd unit's [Service] section already
// sets key= (ignoring comments and blank lines).
func unitHasServiceDirective(unitText, key string) bool {
	prefix := key + "="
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
		if section == "[Service]" && strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func renderMachinedUnitFromLegacy(cfg legacyCladefsdConfig, sock, images, helper string) string {
	var roPaths []string
	if cfg.PeerTLS != "" {
		roPaths = []string{cfg.PeerTLS}
	}
	return hostunit.SystemdMachinedUnit(hostunit.MachinedUnitOptions{
		Binary:            defaultCladefsdBin,
		Helper:            helper,
		Socket:            sock,
		ImagesDir:         images,
		StateDir:          vm.DefaultLinuxMachinedState,
		CladefsConfig:     linuxCladefsTOMLPath,
		CgroupBase:        vm.DefaultLinuxMachinedCgroupBase,
		DataRoots:         cfg.DataRoots,
		ReadOnlyPaths:     roPaths,
		After:             cfg.After,
		RequiresMountsFor: cfg.RequiresMountsFor,
		SetupHostBin:      linuxSetupHostBinPath,
	})
}

// patchMachinedUnitCapabilities upgrades an existing Linux machined.service
// unit to run as User=root / Group=root with both AmbientCapabilities and
// CapabilityBoundingSet containing all hostunit.MachinedCapabilities required
// by machined's per-VM Firecracker pivot_root + UID/GID jail (cladefs board
// 15772), isolated TAP/netns, and read-only ublk devices. AmbientCapabilities
// is required even for User=root on systemd 255+ when NoNewPrivileges=yes is
// combined with seccomp directives so sd-executor does not strip CAP_SETUID
// from CapEff. Returns the updated unit text and whether any change was made.
func patchMachinedUnitCapabilities(unit string) (string, bool) {
	wantOOMAdj := fmt.Sprintf("OOMScoreAdjust=%d", hostunit.MachinedOOMScoreAdjust)
	lines := strings.Split(unit, "\n")
	out := make([]string, 0, len(lines)+4)
	changed := false
	section := ""
	hasAmbient := false
	hasOOMAdj := false
	hasIOClass := false
	hasIOPrio := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section = trimmed
			continue
		}
		if section == "[Service]" {
			switch {
			case strings.HasPrefix(trimmed, "AmbientCapabilities="):
				hasAmbient = true
			case strings.HasPrefix(trimmed, "OOMScoreAdjust="):
				hasOOMAdj = true
			case strings.HasPrefix(trimmed, "IOSchedulingClass="):
				hasIOClass = true
			case strings.HasPrefix(trimmed, "IOSchedulingPriority="):
				hasIOPrio = true
			}
		}
	}
	appendMissingServiceDirectives := func() {
		if hasOOMAdj && hasIOClass && hasIOPrio {
			return
		}
		// Keep any trailing blank lines at the end of [Service] (before the next
		// section or EOF trailing newline) after the inserted directives.
		tail := len(out)
		for tail > 0 && strings.TrimSpace(out[tail-1]) == "" {
			tail--
		}
		var insert []string
		if !hasOOMAdj {
			insert = append(insert, wantOOMAdj)
			hasOOMAdj = true
			changed = true
		}
		if !hasIOClass {
			insert = append(insert, "IOSchedulingClass=best-effort")
			hasIOClass = true
			changed = true
		}
		if !hasIOPrio {
			insert = append(insert, "IOSchedulingPriority=7")
			hasIOPrio = true
			changed = true
		}
		trailing := append([]string(nil), out[tail:]...)
		out = append(out[:tail], insert...)
		out = append(out, trailing...)
	}
	section = ""
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if section == "[Service]" {
				appendMissingServiceDirectives()
			}
			section = trimmed
			out = append(out, line)
			continue
		}
		if section == "[Service]" {
			switch {
			case strings.HasPrefix(trimmed, "OOMScoreAdjust="):
				if trimmed != wantOOMAdj {
					out = append(out, wantOOMAdj)
					changed = true
				} else {
					out = append(out, line)
				}
				appendMissingServiceDirectives()
				continue
			case strings.HasPrefix(trimmed, "User="):
				if strings.TrimSpace(strings.SplitN(trimmed, "=", 2)[1]) != "root" {
					out = append(out, "User=root")
					changed = true
					continue
				}
			case strings.HasPrefix(trimmed, "Group="):
				if strings.TrimSpace(strings.SplitN(trimmed, "=", 2)[1]) != "root" {
					out = append(out, "Group=root")
					changed = true
					continue
				}
			case trimmed == "SupplementaryGroups=kvm":
				changed = true
				continue
			case strings.HasPrefix(trimmed, "MemoryMin="),
				strings.HasPrefix(trimmed, "MemoryLow="),
				strings.HasPrefix(trimmed, "MemoryHigh="),
				strings.HasPrefix(trimmed, "MemoryMax="),
				strings.HasPrefix(trimmed, "MemorySwapMax="):
				// cladefs docs/operating.md forbids cgroup memory limits on
				// machined.service so the kernel never protects cold DAX cache
				// at VMs' expense or swaps hot cache out under a hard limit.
				changed = true
				continue
			case strings.HasPrefix(trimmed, "AmbientCapabilities="):
				have := strings.Fields(strings.SplitN(trimmed, "=", 2)[1])
				updated := append([]string(nil), have...)
				for _, cap := range hostunit.MachinedCapabilities {
					if !slices.Contains(updated, cap) {
						updated = append(updated, cap)
						changed = true
					}
				}
				if len(updated) != len(have) {
					out = append(out, "AmbientCapabilities="+strings.Join(updated, " "))
					continue
				}
			case strings.HasPrefix(trimmed, "CapabilityBoundingSet="):
				have := strings.Fields(strings.SplitN(trimmed, "=", 2)[1])
				updated := append([]string(nil), have...)
				for _, cap := range hostunit.MachinedCapabilities {
					if !slices.Contains(updated, cap) {
						updated = append(updated, cap)
						changed = true
					}
				}
				if !hasAmbient {
					out = append(out, "AmbientCapabilities="+strings.Join(updated, " "))
					hasAmbient = true
					changed = true
				}
				if len(updated) != len(have) {
					out = append(out, "CapabilityBoundingSet="+strings.Join(updated, " "))
					continue
				}
			}
		}
		out = append(out, line)
	}
	if section == "[Service]" {
		appendMissingServiceDirectives()
	}
	if !changed {
		return unit, false
	}
	return strings.Join(out, "\n"), true
}
