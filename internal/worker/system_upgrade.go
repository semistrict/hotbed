package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/hostunit"
)

const (
	defaultCladefsdBin     = "/usr/local/bin/machined"
	defaultCladefsdService = "machined.service"
	defaultFirecrackerBin  = "/usr/local/bin/firecracker"
	defaultFalsimBin       = "/usr/local/bin/falsim"
)

// SystemUpgradeOps overrides host OS actions during Engine.UpgradeSystem (used
// in unit and CLI tests; nil fields use production defaults).
type SystemUpgradeOps struct {
	InstallFile    func(src, dst, wantSHA string, mode os.FileMode) error
	StopService    func(ctx context.Context, service string) error
	RestartService func(ctx context.Context, service string) error
	WipeLocalData  func(ctx context.Context) error
	Reconnect      func(ctx context.Context) (uint64, error)
	// ServiceStartedAt is when systemd last started a service (cladefsd's,
	// which reads its secrets files as it starts).
	ServiceStartedAt func(ctx context.Context, service string) (time.Time, error)
	// CladefsdBin overrides defaultCladefsdBin for Sample's stale-binary check
	// in tests.
	CladefsdBin string
	// ManagedUnitFiles overrides managedMachinedUnitFiles in tests.
	ManagedUnitFiles []string
	// CladefsTOML overrides /etc/cladefs/cladefs.toml in tests.
	CladefsTOML string
}

// cladefsdBinaryNewerThanService reports whether binPath on disk was written
// after systemd last started service — e.g. an interrupted upgrade installed
// the new binary and never restarted cladefsd.service.
func (e *Engine) cladefsdBinaryNewerThanService(ctx context.Context, binPath, service string) bool {
	return e.anyFileNewerThanService(ctx, service, []string{binPath})
}

// anyFileNewerThanService reports whether any existing file in paths has a
// modification time (truncated to whole seconds, matching systemd's
// ActiveEnterTimestamp granularity) strictly after service's start time.
//
// Because a running service's start time can only move forward on restart,
// once we have observed started >= maxMod, every path stays <= realStarted
// until some file's mtime advances past the cached timestamp — avoiding
// spawning `systemctl show` on every 5s sample and heartbeat tick.
func (e *Engine) anyFileNewerThanService(ctx context.Context, service string, paths []string) bool {
	var maxMod time.Time
	for _, p := range paths {
		if p == "" {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		// systemd's start time is in whole seconds.
		if mod := fi.ModTime().Truncate(time.Second); mod.After(maxMod) {
			maxMod = mod
		}
	}
	if maxMod.IsZero() {
		return false
	}

	e.mu.Lock()
	cached := e.serviceStartedAt[service]
	e.mu.Unlock()
	if !cached.IsZero() && !maxMod.After(cached) {
		return false
	}

	startedAt := cladefsdStartedAt
	if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.ServiceStartedAt != nil {
		startedAt = e.cfg.SystemUpgradeOps.ServiceStartedAt
	}
	started, err := startedAt(ctx, service)
	if err != nil {
		return false
	}
	e.mu.Lock()
	if e.serviceStartedAt == nil {
		e.serviceStartedAt = make(map[string]time.Time)
	}
	e.serviceStartedAt[service] = started
	e.mu.Unlock()
	return maxMod.After(started)
}

const cladefsStoppedMarker = "cladefs-stopped-for-upgrade"

func (e *Engine) cladefsStoppedMarkerPath() string {
	if e.cfg.Dir == "" {
		return ""
	}
	return filepath.Join(e.cfg.Dir, cladefsStoppedMarker)
}

func (e *Engine) persistSystemUpgradeHold(stopped bool) {
	p := e.cladefsStoppedMarkerPath()
	if p == "" {
		return
	}
	if stopped {
		if err := writeFileAtomic(p, []byte("stopped\n"), 0o600); err != nil {
			slog.Warn("write cladefs upgrade hold marker", "path", p, "err", err)
		}
		return
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("remove cladefs upgrade hold marker", "path", p, "err", err)
	}
}

func (e *Engine) setSystemUpgrading(v bool) {
	e.mu.Lock()
	e.systemUpgrading = v
	e.mu.Unlock()
	if !v {
		e.stepSoon()
	}
}

func (e *Engine) isSystemUpgrading() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.systemUpgrading
}

// setCladefsTOMLPeerSite ensures [peers].site = "<site>" is present in a
// cladefs.toml document, returning the updated text and whether it changed.
func setCladefsTOMLPeerSite(raw, site string) (string, bool) {
	wantLine := "site = " + strconv.Quote(site)
	lines := strings.Split(raw, "\n")
	inPeers := false
	peersHeaderIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") && !strings.HasPrefix(trimmed, "[[") {
			inPeers = trimmed == "[peers]"
			if inPeers && peersHeaderIdx < 0 {
				peersHeaderIdx = i
			}
			continue
		}
		if !inPeers || trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if k, _, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(k) == "site" {
			if trimmed == wantLine {
				return raw, false
			}
			lines[i] = wantLine
			return strings.Join(lines, "\n"), true
		}
	}
	if peersHeaderIdx >= 0 {
		out := make([]string, 0, len(lines)+1)
		out = append(out, lines[:peersHeaderIdx+1]...)
		out = append(out, wantLine)
		out = append(out, lines[peersHeaderIdx+1:]...)
		return strings.Join(out, "\n"), true
	}
	var b strings.Builder
	b.WriteString(raw)
	if raw != "" && !strings.HasSuffix(raw, "\n") {
		b.WriteByte('\n')
	}
	if raw != "" && !strings.HasSuffix(raw, "\n\n") {
		b.WriteByte('\n')
	}
	b.WriteString("[peers]\n")
	b.WriteString(wantLine)
	b.WriteByte('\n')
	return b.String(), true
}

// removedCladefsTOMLKeys lists keys dropped from cladefs_config (which uses
// #[serde(deny_unknown_fields)] and refuses to boot on unknown fields).
var removedCladefsTOMLKeys = map[string]map[string]bool{
	"[disk]": {
		"shared_volume_dir": true,
		"detach_idle_secs":  true,
	},
	"[[disks]]": {
		"durable": true,
		"wal_dir": true,
	},
	"[serve_9p]": {
		"initrd":        true,
		"node_bin":      true,
		"unkernel_dir":  true,
		"worker_script": true,
		"addon_path":    true,
		"guest_9pd_bin": true,
	},
	"[serve_nfs]": {
		"guest_nfsd_bin": true,
	},
}

func isRemovedCladefsTOMLSection(header string) bool {
	return header == "[cas]" || header == "[wal]" || strings.HasPrefix(header, "[buckets.")
}

// stripRemovedCladefsTOML drops tables and keys that newer cladefs builds
// removed from cladefs_config, returning the cleaned document and whether
// anything changed.
func stripRemovedCladefsTOML(raw string) (string, bool) {
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	section := ""
	skipSection := false
	changed := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section = trimmed
			skipSection = isRemovedCladefsTOMLSection(section)
			if skipSection {
				changed = true
				continue
			}
			// Avoid stacking blank lines where a removed section sat.
			for len(out) >= 2 && strings.TrimSpace(out[len(out)-1]) == "" && strings.TrimSpace(out[len(out)-2]) == "" {
				out = out[:len(out)-1]
			}
			out = append(out, line)
			continue
		}
		if skipSection {
			changed = true
			continue
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			if k, _, ok := strings.Cut(trimmed, "="); ok {
				if removed := removedCladefsTOMLKeys[section]; removed[strings.TrimSpace(k)] {
					changed = true
					continue
				}
			}
		}
		out = append(out, line)
	}
	if !changed {
		return raw, false
	}
	for len(out) >= 2 && strings.TrimSpace(out[len(out)-1]) == "" && strings.TrimSpace(out[len(out)-2]) == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n"), true
}

// unquoteTOMLString parses a single-line TOML string value (double- or single-quoted),
// stripping any trailing `#` comment outside quotes.
func unquoteTOMLString(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if len(s) < 2 {
		return "", false
	}
	switch s[0] {
	case '"':
		escaped := false
		for i := 1; i < len(s); i++ {
			if escaped {
				escaped = false
				continue
			}
			if s[i] == '\\' {
				escaped = true
				continue
			}
			if s[i] == '"' {
				u, err := strconv.Unquote(s[:i+1])
				return u, err == nil
			}
		}
	case '\'':
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return s[1 : 1+end], true
		}
	}
	return "", false
}

// parseCladefsTOMLDataDirs returns the local disk paths configured in a
// cladefs.toml document ([[disks]].path, [disk].ephemeral_journal, and any
// legacy [wal].dir / [[disks]].wal_dir).
func parseCladefsTOMLDataDirs(raw string) []string {
	var dirs []string
	section := ""
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section = trimmed
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		want := (section == "[[disks]]" && (key == "path" || key == "wal_dir")) ||
			(section == "[disk]" && (key == "ephemeral_journal" || key == "shared_volume_dir")) ||
			(section == "[wal]" && key == "dir")
		if !want {
			continue
		}
		if p, ok := unquoteTOMLString(v); ok && strings.TrimSpace(p) != "" {
			dirs = append(dirs, filepath.Clean(strings.TrimSpace(p)))
		}
	}
	return dirs
}

func isSafeWipeDir(dir string) bool {
	c := filepath.Clean(dir)
	if !filepath.IsAbs(c) || c == "/" {
		return false
	}
	switch c {
	case "/etc", "/usr", "/var", "/var/lib", "/mnt", "/run", "/home", "/root", "/tmp", "/opt", "/srv", "/boot", "/dev", "/proc", "/sys":
		return false
	}
	parts := strings.Split(strings.TrimPrefix(c, "/"), "/")
	return len(parts) >= 2
}

// wipeDirContents deletes all entries inside dir while preserving dir itself
// (mountpoint, ownership, and permissions). Non-existent dirs are ignored.
func wipeDirContents(dir string) error {
	c := filepath.Clean(dir)
	if !isSafeWipeDir(c) {
		return fmt.Errorf("refusing to wipe unsafe directory %q", dir)
	}
	entries, err := os.ReadDir(c)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(c, entry.Name())); err != nil {
			return fmt.Errorf("remove %s: %w", filepath.Join(c, entry.Name()), err)
		}
	}
	return nil
}

// wipeLocalCladefsDirs removes all files inside the local cladefs disk roots,
// ephemeral journal, and machined state directory configured for this host.
func wipeLocalCladefsDirs(tomlPath string) error {
	var dirs []string
	if strings.TrimSpace(tomlPath) != "" {
		raw, err := os.ReadFile(tomlPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read %s for local wipe: %w", tomlPath, err)
		}
		dirs = append(dirs, parseCladefsTOMLDataDirs(string(raw))...)
	}
	if tomlPath == linuxCladefsTOMLPath {
		dirs = append(dirs, "/run/machined/state")
	}
	// Deduplicate and drop paths nested inside another path we are already wiping.
	sort.Strings(dirs)
	var unique []string
	for _, d := range dirs {
		if len(unique) > 0 {
			prev := unique[len(unique)-1]
			if d == prev || strings.HasPrefix(d, prev+string(os.PathSeparator)) {
				continue
			}
		}
		unique = append(unique, d)
	}
	for _, d := range unique {
		slog.Info("wiping local cladefs data directory", "dir", d)
		if err := wipeDirContents(d); err != nil {
			return fmt.Errorf("wipe local cladefs dir %s: %w", d, err)
		}
	}
	return nil
}

// syncCladefsTOML checks (and when apply is true, atomically updates) path to
// strip removed config sections/keys and set [peers].site (hostunit.CladefsSite),
// preserving file mode and ownership.
func syncCladefsTOML(path string, apply bool) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	updated, stripped := stripRemovedCladefsTOML(string(raw))
	updated, siteChanged := setCladefsTOMLPeerSite(updated, hostunit.CladefsSite)
	changed := stripped || siteChanged
	if !changed || !apply {
		return changed, nil
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o640
	}
	if err := writeFileAtomic(path, []byte(updated), mode); err != nil {
		return false, err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		_ = os.Chown(path, int(st.Uid), int(st.Gid))
	}
	return true, nil
}

// UpgradeSystem executes an explicit, disruptive host cladefs/system runtime
// upgrade on this worker:
//  1. Stage and SHA-256-verify all configured artifacts BEFORE disrupting any
//     running work.
//  2. If nothing changed and !req.Force, return "up-to-date" without disruption.
//     If req.DryRun, return "dry-run" with counts of active work that would be
//     terminated.
//  3. Drain admission, terminate all live commands and shells, release all
//     active cladefs/VM workspaces (syncing/stopping VMs and unmounting host
//     FUSE cells), atomically install updated binaries, restart cladefsd,
//     reconnect cladefsd (+ re-clear FUSE nosuid), and resume admission.
func (e *Engine) UpgradeSystem(ctx context.Context, req *pb.WorkerUpgradeSystemRequest) (*pb.NodeSystemUpgrade, error) {
	return e.upgradeSystem(ctx, req, false)
}

func (e *Engine) upgradeSystem(ctx context.Context, req *pb.WorkerUpgradeSystemRequest, fromAuto bool) (*pb.NodeSystemUpgrade, error) {
	if req == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "upgrade request is required")
	}

	if e.daemonManagedMachined() {
		return nil, api.Errorf(api.CodePlatformNotSupported, "this worker's VMs and cells are machined's, which hotbed's daemon upgrades with machined itself: there is no cladefsd or Firecracker to upgrade")
	}

	// An explicit operator upgrade preempts any in-flight background auto-upgrade
	// so waiting for idle or retrying a failed reconnect cannot stall it.
	if !fromAuto {
		e.mu.Lock()
		cancelAuto := e.systemSyncCancel
		e.mu.Unlock()
		if cancelAuto != nil {
			cancelAuto()
		}
	}

	e.mu.Lock()
	e.systemUpgradeRuns++
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.systemUpgradeRuns--
		e.mu.Unlock()
	}()
	e.upgradeMu.Lock()
	defer e.upgradeMu.Unlock()

	arch := cmp.Or(e.cfg.SystemUpgradeArch, goruntime.GOARCH)
	res := &pb.NodeSystemUpgrade{
		Node: e.cfg.Host,
		Arch: arch,
	}

	cladefsdBin := cmp.Or(strings.TrimSpace(req.GetCladefsdBin()), defaultCladefsdBin)
	cladefsdService := cmp.Or(strings.TrimSpace(req.GetCladefsdService()), defaultCladefsdService)
	firecrackerBin := cmp.Or(strings.TrimSpace(req.GetFirecrackerBin()), defaultFirecrackerBin)
	falsimBin := cmp.Or(strings.TrimSpace(req.GetFalsimBin()), defaultFalsimBin)

	artifacts := e.cfg.Artifacts
	if artifacts == nil && e.cfg.Dir != "" {
		artifacts = &ArtifactStore{WorkerDir: e.cfg.Dir}
	}

	// Phase 1: Stage and SHA-256-verify all artifacts before disrupting work.
	var (
		stagedCladefsd            string
		cladefsdChanged           bool
		stagedFirecracker         string
		fcChanged                 bool
		stagedKernel              string
		kernelChanged             bool
		stagedFalsim              string
		falsimChanged             bool
		stagedFalsimKernel        string
		falsimKernelChanged       bool
		stagedFalsimInitrd        string
		falsimInitrdChanged       bool
		stagedFalsimBPFToolchain  string
		falsimBPFToolchainChanged bool
	)

	if art := req.GetCladefsd(); art != nil && strings.TrimSpace(art.GetSha256()) != "" {
		if artifacts == nil {
			return nil, api.Errorf(api.CodeInternal, "worker has no artifact store configured")
		}
		p, err := artifacts.Ensure(ctx, artifactCladefsd, arch, art)
		if err != nil {
			return nil, fmt.Errorf("stage cladefsd (%s): %w", arch, err)
		}
		stagedCladefsd = p
		res.CladefsdVersion = art.GetVersion()
		res.CladefsdSha256 = strings.ToLower(strings.TrimSpace(art.GetSha256()))
		ok, _ := fileMatchesSHA256(cladefsdBin, res.CladefsdSha256)
		cladefsdChanged = !ok
	}

	hasFirecrackerTarget := e.cfg.VM != nil
	if !hasFirecrackerTarget {
		if _, err := os.Stat(firecrackerBin); err == nil {
			hasFirecrackerTarget = true
		}
	}
	if art := req.GetFirecracker(); art != nil && strings.TrimSpace(art.GetSha256()) != "" && hasFirecrackerTarget {
		if artifacts == nil {
			return nil, api.Errorf(api.CodeInternal, "worker has no artifact store configured")
		}
		p, err := artifacts.Ensure(ctx, artifactFirecracker, arch, art)
		if err != nil {
			return nil, fmt.Errorf("stage firecracker (%s): %w", arch, err)
		}
		stagedFirecracker = p
		res.FirecrackerVersion = art.GetVersion()
		res.FirecrackerSha256 = strings.ToLower(strings.TrimSpace(art.GetSha256()))
		ok, _ := fileMatchesSHA256(firecrackerBin, res.FirecrackerSha256)
		fcChanged = !ok
	}

	if art := req.GetKernel(); art != nil && strings.TrimSpace(art.GetSha256()) != "" && e.cfg.VM != nil {
		if artifacts == nil {
			return nil, api.Errorf(api.CodeInternal, "worker has no artifact store configured")
		}
		p, err := artifacts.Ensure(ctx, artifactKernel, arch, art)
		if err != nil {
			return nil, fmt.Errorf("stage guest kernel (%s): %w", arch, err)
		}
		stagedKernel = p
		res.KernelVersion = art.GetVersion()
		res.KernelSha256 = strings.ToLower(strings.TrimSpace(art.GetSha256()))
		curKernel := e.cfg.VM.CurrentKernelPath()
		ok, _ := fileMatchesSHA256(curKernel, res.KernelSha256)
		kernelChanged = !ok || curKernel != stagedKernel
	}

	if art := req.GetFalsim(); art != nil && strings.TrimSpace(art.GetSha256()) != "" {
		if artifacts == nil {
			return nil, api.Errorf(api.CodeInternal, "worker has no artifact store configured")
		}
		p, err := artifacts.EnsureFalsim(ctx, arch, art)
		if err != nil {
			return nil, fmt.Errorf("stage falsim (%s): %w", arch, err)
		}
		stagedFalsim = p
		res.FalsimVersion = art.GetVersion()
		res.FalsimSha256 = strings.ToLower(strings.TrimSpace(art.GetSha256()))
		ok, _ := fileMatchesSHA256(falsimBin, res.FalsimSha256)
		curFalsim := artifacts.ActivePath(artifactFalsim, arch)
		falsimChanged = !ok || curFalsim != stagedFalsim
	}

	if art := req.GetFalsimKernel(); art != nil && strings.TrimSpace(art.GetSha256()) != "" {
		if artifacts == nil {
			return nil, api.Errorf(api.CodeInternal, "worker has no artifact store configured")
		}
		p, err := artifacts.EnsureFalsimKernel(ctx, arch, art)
		if err != nil {
			return nil, fmt.Errorf("stage falsim kernel (%s): %w", arch, err)
		}
		stagedFalsimKernel = p
		res.FalsimKernelVersion = art.GetVersion()
		res.FalsimKernelSha256 = strings.ToLower(strings.TrimSpace(art.GetSha256()))
		curFK := artifacts.ActivePath(artifactFalsimKernel, arch)
		ok, _ := fileMatchesSHA256(curFK, res.FalsimKernelSha256)
		falsimKernelChanged = !ok || curFK != stagedFalsimKernel
	}

	if art := req.GetFalsimInitrd(); art != nil && strings.TrimSpace(art.GetSha256()) != "" {
		if artifacts == nil {
			return nil, api.Errorf(api.CodeInternal, "worker has no artifact store configured")
		}
		p, err := artifacts.EnsureFalsimInitrd(ctx, arch, art)
		if err != nil {
			return nil, fmt.Errorf("stage falsim initrd (%s): %w", arch, err)
		}
		stagedFalsimInitrd = p
		res.FalsimInitrdVersion = art.GetVersion()
		res.FalsimInitrdSha256 = strings.ToLower(strings.TrimSpace(art.GetSha256()))
		curFI := artifacts.ActivePath(artifactFalsimInitrd, arch)
		ok, _ := fileMatchesSHA256(curFI, res.FalsimInitrdSha256)
		falsimInitrdChanged = !ok || curFI != stagedFalsimInitrd
	}

	if art := req.GetFalsimBpfToolchain(); art != nil && strings.TrimSpace(art.GetSha256()) != "" {
		if artifacts == nil {
			return nil, api.Errorf(api.CodeInternal, "worker has no artifact store configured")
		}
		p, err := artifacts.EnsureFalsimBPFToolchain(ctx, arch, art)
		if err != nil {
			return nil, fmt.Errorf("stage falsim BPF toolchain (%s): %w", arch, err)
		}
		stagedFalsimBPFToolchain = p
		res.FalsimBpfToolchainVersion = art.GetVersion()
		res.FalsimBpfToolchainSha256 = strings.ToLower(strings.TrimSpace(art.GetSha256()))
		curBT := artifacts.ActivePath(artifactFalsimBPFToolchain, arch)
		falsimBPFToolchainChanged = curBT != stagedFalsimBPFToolchain || !isValidFalsimBPFToolchainDir(curBT)
	}

	cladefsdStale := !cladefsdChanged && stagedCladefsd != "" && e.cladefsdBinaryNewerThanService(ctx, cladefsdBin, cladefsdService)
	backend := e.cladefs()
	cladefsTOML := linuxCladefsTOMLPath
	if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.CladefsTOML != "" {
		cladefsTOML = e.cfg.SystemUpgradeOps.CladefsTOML
	}
	tomlChanged, err := syncCladefsTOML(cladefsTOML, false)
	if err != nil {
		slog.Warn("inspect cladefs.toml", "path", cladefsTOML, "err", err)
	}
	wipeLocal := req.GetWipeLocalData()
	stopOnly := req.GetStopOnly()
	wasHeld := e.isSystemUpgrading()
	hasService := backend != nil || (e.cfg.SystemUpgradeOps != nil && (e.cfg.SystemUpgradeOps.RestartService != nil || e.cfg.SystemUpgradeOps.StopService != nil))
	needRestart := !stopOnly && (cladefsdChanged || cladefsdStale || tomlChanged || wipeLocal || req.GetForce() || wasHeld) && hasService
	needDrain := needRestart || cladefsdChanged || cladefsdStale || tomlChanged || wipeLocal || stopOnly || req.GetForce()
	needAnyChange := cladefsdChanged || fcChanged || kernelChanged || falsimChanged || falsimKernelChanged || falsimInitrdChanged || falsimBPFToolchainChanged || tomlChanged || wipeLocal || stopOnly || needRestart

	if !needAnyChange {
		res.Status = "up-to-date"
		return res, nil
	}

	if req.GetDryRun() {
		if needDrain {
			e.mu.Lock()
			activeSandboxes := len(e.sandboxes)
			e.mu.Unlock()
			if activeSandboxes != 0 {
				return nil, api.Errorf(api.CodeConflict, "stop or migrate %d active sandbox leases before upgrading machined", activeSandboxes)
			}
			cmds, shells, wsIDs := e.snapshotActiveUpgradeTargets()
			res.StoppedCommands = int32(len(cmds))
			res.ClosedShells = int32(len(shells))
			res.ReleasedWorkspaces = int32(len(wsIDs))
		}
		res.Status = "dry-run"
		res.CladefsdUpdated = cladefsdChanged
		res.FirecrackerUpdated = fcChanged
		res.KernelUpdated = kernelChanged
		res.FalsimUpdated = falsimChanged
		res.FalsimKernelUpdated = falsimKernelChanged
		res.FalsimInitrdUpdated = falsimInitrdChanged
		res.FalsimBpfToolchainUpdated = falsimBPFToolchainChanged
		res.RestartedCladefsd = needRestart
		return res, nil
	}

	slog.Info("starting explicit cladefs system upgrade",
		"node", e.cfg.Host, "arch", arch,
		"cladefsdChanged", cladefsdChanged, "firecrackerChanged", fcChanged,
		"kernelChanged", kernelChanged, "tomlChanged", tomlChanged,
		"wipeLocal", wipeLocal, "stopOnly", stopOnly, "needDrain", needDrain, "force", req.GetForce(),
	)
	installFn := syncFileAtomically
	if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.InstallFile != nil {
		installFn = e.cfg.SystemUpgradeOps.InstallFile
	}
	applyFiles := func() error {
		if cladefsdChanged {
			if err := installFn(stagedCladefsd, cladefsdBin, res.CladefsdSha256, 0o755); err != nil {
				return fmt.Errorf("install cladefsd to %s: %w", cladefsdBin, err)
			}
			res.CladefsdUpdated = true
		}
		if fcChanged {
			if err := installFn(stagedFirecracker, firecrackerBin, res.FirecrackerSha256, 0o755); err != nil {
				return fmt.Errorf("install firecracker to %s: %w", firecrackerBin, err)
			}
			res.FirecrackerUpdated = true
		}
		if kernelChanged && e.cfg.VM != nil {
			e.cfg.VM.SetKernelPath(stagedKernel)
			_ = artifacts.SaveActiveKernel(arch, stagedKernel)
			res.KernelUpdated = true
		}
		if falsimChanged || falsimKernelChanged || falsimInitrdChanged {
			if falsimChanged {
				if err := installFn(stagedFalsim, falsimBin, res.FalsimSha256, 0o755); err != nil {
					return fmt.Errorf("install falsim to %s: %w", falsimBin, err)
				}
				res.FalsimUpdated = true
			}
			if falsimKernelChanged {
				res.FalsimKernelUpdated = true
			}
			if falsimInitrdChanged {
				res.FalsimInitrdUpdated = true
			}
			if stagedFalsim != "" && stagedFalsimKernel != "" && stagedFalsimInitrd != "" {
				if err := artifacts.SaveActiveFalsimBundle(arch, FalsimActiveBundle{
					Bin:     stagedFalsim,
					Kernel:  stagedFalsimKernel,
					Initrd:  stagedFalsimInitrd,
					Version: res.FalsimVersion,
				}); err != nil {
					return fmt.Errorf("persist active falsim bundle: %w", err)
				}
				e.setManagedFalsimArtifacts(stagedFalsim, stagedFalsimKernel, stagedFalsimInitrd, res.FalsimVersion)
			} else {
				_ = artifacts.ClearActiveFalsimBundle(arch)
				e.clearManagedFalsimArtifacts()
			}
		} else if req.GetFalsim() == nil && req.GetFalsimKernel() == nil && req.GetFalsimInitrd() == nil && !stopOnly {
			// If explicit upgrade was sent with all falsim pins cleared, withdraw readiness.
			if artifacts != nil && artifacts.LoadActiveFalsimBundle(arch).Bin != "" {
				_ = artifacts.ClearActiveFalsimBundle(arch)
				e.clearManagedFalsimArtifacts()
			}
		}
		if falsimBPFToolchainChanged {
			if err := artifacts.SaveActivePath(artifactFalsimBPFToolchain, arch, stagedFalsimBPFToolchain); err != nil {
				return fmt.Errorf("persist active falsim BPF toolchain: %w", err)
			}
			e.setManagedFalsimBPFToolchain(stagedFalsimBPFToolchain)
			res.FalsimBpfToolchainUpdated = true
		} else if req.GetFalsimBpfToolchain() == nil && !stopOnly {
			if artifacts != nil && artifacts.ActivePath(artifactFalsimBPFToolchain, arch) != "" {
				_ = artifacts.ClearActivePath(artifactFalsimBPFToolchain, arch)
				e.clearManagedFalsimBPFToolchain()
			}
		}
		if tomlChanged {
			if _, err := syncCladefsTOML(cladefsTOML, true); err != nil {
				return fmt.Errorf("reconcile %s: %w", cladefsTOML, err)
			}
		}
		if e.cfg.SystemUpgradeOps == nil || e.cfg.SystemUpgradeOps.RestartService == nil {
			if _, err := reconcileLinuxMachinedHostUnits(ctx); err != nil {
				return fmt.Errorf("reconcile machined host units: %w", err)
			}
		}
		return nil
	}
	var wipeFn func(context.Context) error
	if wipeLocal {
		if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.WipeLocalData != nil {
			wipeFn = e.cfg.SystemUpgradeOps.WipeLocalData
		} else {
			wipeFn = func(context.Context) error {
				return wipeLocalCladefsDirs(cladefsTOML)
			}
		}
	}
	if needDrain {
		err = e.drainCladefsd(ctx, res, cladefsdService, drainCladefsdOpts{
			stopFirst: (wipeLocal || stopOnly) && hasService,
			wipeFn:    wipeFn,
			stopOnly:  stopOnly,
			restart:   needRestart,
		}, applyFiles)
	} else {
		// Firecracker binary rename and VM kernel path update only affect newly
		// booted VMs and do not disturb running VMs or cladefsd, so apply live.
		err = applyFiles()
	}
	if err != nil {
		return nil, err
	}

	if res.RestartedCladefsd || res.FirecrackerUpdated || stopOnly {
		e.mu.Lock()
		now := e.now()
		e.cladefsd.clearWireMismatch(now)
		if res.RestartedCladefsd || stopOnly {
			delete(e.serviceStartedAt, cladefsdService)
			if res.RestartedCladefsd {
				e.cladefsd.weighBinaryStale(now, false, "")
			}
		}
		e.weighHold(now)
		e.mu.Unlock()
	}

	if stopOnly {
		res.Status = "stopped"
	} else {
		res.Status = "upgraded"
	}
	slog.Info("completed explicit cladefs system upgrade",
		"node", e.cfg.Host,
		"status", res.Status,
		"cladefsdUpdated", res.CladefsdUpdated,
		"firecrackerUpdated", res.FirecrackerUpdated,
		"kernelUpdated", res.KernelUpdated,
		"restartedCladefsd", res.RestartedCladefsd,
		"wipeLocal", wipeLocal,
		"incarnation", res.CladefsIncarnation,
		"stoppedCommands", res.StoppedCommands,
		"releasedWorkspaces", res.ReleasedWorkspaces,
	)
	return res, nil
}

type drainCladefsdOpts struct {
	stopFirst bool
	wipeFn    func(context.Context) error
	stopOnly  bool
	restart   bool
}

// drainCladefsd holds new work, stops every command and shell, releases every
// cladefs workspace and stops what else uses cladefsd, optionally stops
// cladefsd and wipes local cladefs data, then runs install and, unless
// stopOnly, restarts service (cladefsd) and reconnects to it; res counts what
// it stopped. Call with e.upgradeMu held.
func (e *Engine) drainCladefsd(ctx context.Context, res *pb.NodeSystemUpgrade, service string, opts drainCladefsdOpts, install func() error) error {
	wasHeld := e.isSystemUpgrading()
	e.setSystemUpgrading(true)
	keepHold := wasHeld
	defer func() {
		if !keepHold {
			e.persistSystemUpgradeHold(false)
			e.setSystemUpgrading(false)
		}
	}()

	e.mu.Lock()
	activeSandboxes := len(e.sandboxes)
	e.mu.Unlock()
	if activeSandboxes != 0 {
		return api.Errorf(api.CodeConflict, "stop or migrate %d active sandbox leases before upgrading machined", activeSandboxes)
	}
	cmds, shells, wsIDs := e.snapshotActiveUpgradeTargets()
	for _, cid := range cmds {
		if _, err := e.Stop(ctx, cid, "cladefs system upgrade"); err != nil {
			var ae *api.Error
			if !errors.As(err, &ae) || ae.Code != api.CodeNotFound {
				slog.Warn("stop command during cladefs system upgrade", "command", cid, "err", err)
			}
		} else {
			res.StoppedCommands++
		}
	}
	if err := e.stopShells(ctx, shells, "cladefs system upgrade", nil); err != nil {
		return err
	}
	res.ClosedShells += int32(len(shells))
	for _, wsID := range wsIDs {
		if err := e.ReleaseWorkspace(ctx, wsID); err != nil {
			var ae *api.Error
			if !errors.As(err, &ae) || ae.Code != api.CodeNotFound {
				slog.Warn("release workspace during cladefs system upgrade", "workspace", wsID, "err", err)
			}
		} else {
			res.ReleasedWorkspaces++
		}
	}

	// Drain active L0 Falsim shards (NBD ReadVersion users), merges, and rootfs
	// helper VMs before tearing down cladefsd so snapshot I/O is never severed mid-flight.
	if err := e.drainFalsimWork(ctx); err != nil {
		return err
	}

	// Stop any remaining VMs (e.g., base provisioning VMs) and detach remaining
	// FUSE mounts + close cladefsd gRPC clients before stopping/restarting cladefsd.
	backend := e.cladefs()
	if backend != nil {
		if err := backend.StopAllForUpgrade(ctx); err != nil {
			slog.Warn("stop the cladefs backend before cladefs upgrade", "runtime", backend.Kind(), "err", err)
		}
	}

	if opts.stopFirst {
		stopFn := stopSystemdService
		if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.StopService != nil {
			stopFn = e.cfg.SystemUpgradeOps.StopService
		}
		if err := stopFn(ctx, service); err != nil {
			return fmt.Errorf("stop %s: %w", service, err)
		}
		// Service is now stopped: keep admission and worker restarts held and
		// persist the hold across crashes/restarts until restart+reconnect
		// finishes (or cladefsd answers counters again).
		keepHold = true
		e.persistSystemUpgradeHold(true)
	}

	if opts.wipeFn != nil {
		if err := opts.wipeFn(ctx); err != nil {
			return fmt.Errorf("wipe local cladefs data: %w", err)
		}
		e.forgetCladefsCells(
			"cladefs data was wiped during system upgrade; a new workspace forks a fresh base",
			"was wiped during cladefs system upgrade",
		)
	}

	if err := install(); err != nil {
		return err
	}
	if opts.stopOnly {
		keepHold = true
		e.persistSystemUpgradeHold(true)
		return nil
	}
	if !opts.restart {
		return nil
	}
	// Hold admission + persist the marker across restart/reconnect so a failed
	// restart or reconnect never reopens the node against a down daemon.
	keepHold = true
	e.persistSystemUpgradeHold(true)
	restartFn := restartSystemdService
	if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.RestartService != nil {
		restartFn = e.cfg.SystemUpgradeOps.RestartService
	}
	if err := restartFn(ctx, service); err != nil {
		return fmt.Errorf("restart %s: %w", service, err)
	}
	res.RestartedCladefsd = true
	if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.Reconnect != nil {
		inc, err := e.cfg.SystemUpgradeOps.Reconnect(ctx)
		if err != nil {
			return fmt.Errorf("reconnect cladefsd after restart: %w", err)
		}
		res.CladefsIncarnation = inc
	} else if backend != nil {
		inc, err := backend.ReconnectCladefs(ctx)
		if err != nil {
			if tail := serviceJournalTail(service); tail != "" {
				return fmt.Errorf("reconnect %s cladefsd after restart: %w\nrecent %s journal:\n%s", backend.Kind(), err, service, tail)
			}
			return fmt.Errorf("reconnect %s cladefsd after restart: %w", backend.Kind(), err)
		}
		res.CladefsIncarnation = inc
	}
	keepHold = false
	return nil
}

func (e *Engine) snapshotActiveUpgradeTargets() (cmdIDs []string, shells []*activeShell, wsIDs []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, c := range e.commands {
		if api.Live(c.cmd().State) {
			cmdIDs = append(cmdIDs, id)
		}
	}
	sort.Strings(cmdIDs)
	shells = slices.Collect(maps.Values(e.shells))
	for id, w := range e.workspaces {
		st := w.ws().State
		if st == released || w.releasing {
			continue
		}
		rt := w.ws().Runtime
		if rt == "vm" || rt == "cladefs" || e.usesRuntime(id) {
			wsIDs = append(wsIDs, id)
		}
	}
	sort.Strings(wsIDs)
	return cmdIDs, shells, wsIDs
}

func stopSystemdService(ctx context.Context, service string) error {
	out, err := exec.CommandContext(ctx, "systemctl", "stop", service).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl stop %s: %w (%s)", service, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func restartSystemdService(ctx context.Context, service string) error {
	out, err := exec.CommandContext(ctx, "systemctl", "restart", service).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl restart %s: %w (%s)", service, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func serviceJournalTail(service string) string {
	if strings.TrimSpace(service) == "" {
		return ""
	}
	jctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(jctx, "journalctl", "-u", service, "-n", "15", "--no-pager", "--output=short-iso").CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// waitForCladefsReconnect polls cladefs.Open until control.sock answers and
// check(store) succeeds, or until timeout expires.
func waitForCladefsReconnect(ctx context.Context, cfg cladefs.Config, timeout time.Duration, check func(context.Context, *cladefs.Store) (uint64, error)) (*cladefs.Store, uint64, error) {
	started := time.Now()
	deadline := started.Add(timeout)
	nextLog := started.Add(30 * time.Second)
	var lastErr error
	for {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		st, err := cladefs.Open(cctx, cfg)
		if err == nil {
			inc, cerr := check(cctx, st)
			cancel()
			if cerr == nil {
				return st, inc, nil
			}
			_ = st.Close()
			lastErr = cerr
		} else {
			cancel()
			lastErr = err
		}
		now := time.Now()
		if now.After(deadline) {
			return nil, 0, fmt.Errorf("timed out waiting for cladefsd after %s (last err: %w)", timeout, lastErr)
		}
		if !now.Before(nextLog) {
			slog.Info("still waiting for cladefsd/machined to open its socket after restart (e.g. part-cache scan)",
				"elapsed", now.Sub(started).Round(time.Second),
				"remaining", deadline.Sub(now).Round(time.Second),
				"err", lastErr,
			)
			nextLog = now.Add(30 * time.Second)
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
