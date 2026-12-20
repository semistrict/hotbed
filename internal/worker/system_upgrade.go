package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	defaultCladefsdBin     = "/usr/local/bin/machined"
	defaultCladefsdService = "machined.service"
	defaultFirecrackerBin  = "/usr/local/bin/firecracker"
)

// SystemUpgradeOps overrides host OS actions during Engine.UpgradeSystem (used
// in unit and CLI tests; nil fields use production defaults).
type SystemUpgradeOps struct {
	InstallFile    func(src, dst, wantSHA string, mode os.FileMode) error
	RestartService func(ctx context.Context, service string) error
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
	site = strings.TrimSpace(site)
	if site == "" {
		return raw, false
	}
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

// syncCladefsTOMLPeerSite checks (and when apply is true, atomically updates)
// [peers].site in path while preserving file mode and ownership.
func syncCladefsTOMLPeerSite(path, site string, apply bool) (bool, error) {
	if strings.TrimSpace(path) == "" || strings.TrimSpace(site) == "" {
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
	updated, changed := setCladefsTOMLPeerSite(string(raw), site)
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
	if req == nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "upgrade request is required")
	}

	if e.daemonManagedMachined() {
		return nil, api.Errorf(api.CodePlatformNotSupported, "this worker's VMs and cells are machined's, which hotbed's daemon upgrades with machined itself: there is no cladefsd or Firecracker to upgrade")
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

	artifacts := e.cfg.Artifacts
	if artifacts == nil && e.cfg.Dir != "" {
		artifacts = &ArtifactStore{WorkerDir: e.cfg.Dir}
	}

	// Phase 1: Stage and SHA-256-verify all artifacts before disrupting work.
	var (
		stagedCladefsd    string
		cladefsdChanged   bool
		stagedFirecracker string
		fcChanged         bool
		stagedKernel      string
		kernelChanged     bool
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

	cladefsdStale := !cladefsdChanged && stagedCladefsd != "" && e.cladefsdBinaryNewerThanService(ctx, cladefsdBin, cladefsdService)
	backend := e.cladefs()
	cladefsTOML := linuxCladefsTOMLPath
	if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.CladefsTOML != "" {
		cladefsTOML = e.cfg.SystemUpgradeOps.CladefsTOML
	}
	wantPeerSite := ""
	if backend != nil {
		wantPeerSite = strings.TrimSpace(backend.PeerSite())
	}
	peerSiteChanged, err := syncCladefsTOMLPeerSite(cladefsTOML, wantPeerSite, false)
	if err != nil {
		slog.Warn("inspect cladefs.toml peer site", "path", cladefsTOML, "err", err)
	}
	needRestart := (cladefsdChanged || cladefsdStale || peerSiteChanged || req.GetForce()) && (backend != nil || (e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.RestartService != nil))
	needDrain := needRestart || cladefsdChanged || cladefsdStale || peerSiteChanged || req.GetForce()
	needAnyChange := cladefsdChanged || fcChanged || kernelChanged || peerSiteChanged || needRestart

	if !needAnyChange {
		res.Status = "up-to-date"
		return res, nil
	}

	if req.GetDryRun() {
		if needDrain {
			cmds, shells, wsIDs := e.snapshotActiveUpgradeTargets()
			res.StoppedCommands = int32(len(cmds))
			res.ClosedShells = int32(len(shells))
			res.ReleasedWorkspaces = int32(len(wsIDs))
		}
		res.Status = "dry-run"
		res.CladefsdUpdated = cladefsdChanged
		res.FirecrackerUpdated = fcChanged
		res.KernelUpdated = kernelChanged
		res.RestartedCladefsd = needRestart
		return res, nil
	}

	slog.Info("starting explicit cladefs system upgrade",
		"node", e.cfg.Host, "arch", arch,
		"cladefsdChanged", cladefsdChanged, "firecrackerChanged", fcChanged,
		"kernelChanged", kernelChanged, "needDrain", needDrain, "force", req.GetForce(),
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
		if peerSiteChanged {
			if _, err := syncCladefsTOMLPeerSite(cladefsTOML, wantPeerSite, true); err != nil {
				return fmt.Errorf("reconcile %s [peers].site: %w", cladefsTOML, err)
			}
		}
		return nil
	}
	if needDrain {
		err = e.drainCladefsd(ctx, res, cladefsdService, needRestart, applyFiles)
	} else {
		// Firecracker binary rename and VM kernel path update only affect newly
		// booted VMs and do not disturb running VMs or cladefsd, so apply live.
		err = applyFiles()
	}
	if err != nil {
		return nil, err
	}

	if res.RestartedCladefsd || res.FirecrackerUpdated {
		e.mu.Lock()
		now := e.now()
		e.cladefsd.clearWireMismatch(now)
		if res.RestartedCladefsd {
			delete(e.serviceStartedAt, cladefsdService)
			e.cladefsd.weighBinaryStale(now, false, "")
		}
		e.weighHold(now)
		e.mu.Unlock()
	}

	res.Status = "upgraded"
	slog.Info("completed explicit cladefs system upgrade",
		"node", e.cfg.Host,
		"cladefsdUpdated", res.CladefsdUpdated,
		"firecrackerUpdated", res.FirecrackerUpdated,
		"kernelUpdated", res.KernelUpdated,
		"restartedCladefsd", res.RestartedCladefsd,
		"incarnation", res.CladefsIncarnation,
		"stoppedCommands", res.StoppedCommands,
		"releasedWorkspaces", res.ReleasedWorkspaces,
	)
	return res, nil
}

// drainCladefsd holds new work, stops every command and shell, releases every
// cladefs workspace and stops what else uses cladefsd, then runs install and,
// if restart, restarts service (cladefsd) and reconnects to it; res counts
// what it stopped. Call with e.upgradeMu held.
func (e *Engine) drainCladefsd(ctx context.Context, res *pb.NodeSystemUpgrade, service string, restart bool, install func() error) error {
	e.setSystemUpgrading(true)
	defer e.setSystemUpgrading(false)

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
	for _, sh := range shells {
		sh.cancel()
	}
	for _, sh := range shells {
		select {
		case <-sh.done:
			res.ClosedShells++
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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

	// Stop any remaining VMs (e.g., base provisioning VMs) and detach remaining
	// FUSE mounts + close cladefsd gRPC clients before restarting cladefsd.
	backend := e.cladefs()
	if backend != nil {
		if err := backend.StopAllForUpgrade(ctx); err != nil {
			slog.Warn("stop the cladefs backend before cladefs upgrade", "runtime", backend.Kind(), "err", err)
		}
	}

	if err := install(); err != nil {
		return err
	}
	if !restart {
		return nil
	}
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
	for _, sh := range e.shells {
		shells = append(shells, sh)
	}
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
	deadline := time.Now().Add(timeout)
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
		if time.Now().After(deadline) {
			return nil, 0, fmt.Errorf("timed out waiting for cladefsd after %s (last err: %w)", timeout, lastErr)
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
