package worker

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	goruntime "runtime"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	// systemSyncRetry is how long a Linux worker waits to retry an automatic
	// system upgrade (machined/firecracker/kernel/unit) after a failure.
	systemSyncRetry = time.Minute
	// defaultSystemSyncMaxDefer caps how long an automatic system upgrade waits
	// for active work/workspaces to idle before draining and restarting machined,
	// matching macworker.DefaultMachinedMaxDefer and cladefsSyncMaxDefer.
	defaultSystemSyncMaxDefer = 10 * time.Minute
	defaultSystemSyncIdlePoll = 2 * time.Second
)

// syncSystemUpgrade automatically stages, waits for idle, and applies
// controller-pinned machined/firecracker/kernel updates (and restarts
// machined.service when managed systemd unit files changed) on Linux workers
// with AutoUpgradeSystem enabled (set by `hotbed worker setup`).
func (e *Engine) syncSystemUpgrade(remote *pb.WorkerConfig) {
	if !e.cfg.AutoUpgradeSystem || e.daemonManagedMachined() {
		return
	}
	if e.cladefs() == nil && (e.cfg.SystemUpgradeOps == nil || e.cfg.SystemUpgradeOps.RestartService == nil) {
		return
	}

	req, reason, needed := e.planAutoSystemUpgrade(remote)
	if !needed {
		return
	}

	e.mu.Lock()
	if e.systemSyncing || e.now().Before(e.systemSyncRetryAt) {
		e.mu.Unlock()
		return
	}
	e.systemSyncing = true
	e.startBgLocked(func(ctx context.Context) {
		err := e.runAutoSystemUpgrade(ctx, req, reason)
		e.mu.Lock()
		e.systemSyncing = false
		if err != nil {
			e.systemSyncRetryAt = e.now().Add(systemSyncRetry)
		}
		e.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			slog.Error("automatic Linux system upgrade failed; will retry", "reason", reason, "err", err)
		}
	})
	e.mu.Unlock()
}

func (e *Engine) planAutoSystemUpgrade(remote *pb.WorkerConfig) (*pb.WorkerUpgradeSystemRequest, string, bool) {
	arch := cmp.Or(e.cfg.SystemUpgradeArch, goruntime.GOARCH)
	sys := remote.GetSystem()

	cladefsdBin := defaultCladefsdBin
	cladefsdSvc := defaultCladefsdService
	fcBin := defaultFirecrackerBin
	if e.cfg.ManagedHost != nil {
		cladefsdBin = cmp.Or(strings.TrimSpace(e.cfg.ManagedHost.CladefsdBin), cladefsdBin)
		cladefsdSvc = cmp.Or(strings.TrimSpace(e.cfg.ManagedHost.CladefsdSvc), cladefsdSvc)
		fcBin = cmp.Or(strings.TrimSpace(e.cfg.ManagedHost.FirecrackerBin), fcBin)
	}
	if sys != nil {
		cladefsdBin = cmp.Or(strings.TrimSpace(sys.GetCladefsdBin()), cladefsdBin)
		cladefsdSvc = cmp.Or(strings.TrimSpace(sys.GetCladefsdService()), cladefsdSvc)
		fcBin = cmp.Or(strings.TrimSpace(sys.GetFirecrackerBin()), fcBin)
	}
	if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.CladefsdBin != "" {
		cladefsdBin = e.cfg.SystemUpgradeOps.CladefsdBin
	}

	var cladefsdArt, fcArt, kernelArt *pb.ManagedArtifact
	var reasons []string

	if sys != nil {
		if art := sys.GetCladefsd()[arch]; art != nil && len(strings.TrimSpace(art.GetSha256())) == 64 {
			cladefsdArt = proto.Clone(art).(*pb.ManagedArtifact)
			if ok, _ := fileMatchesSHA256(cladefsdBin, art.GetSha256()); !ok {
				reasons = append(reasons, "machined="+cmp.Or(art.GetVersion(), art.GetSha256()[:12]))
			}
		}
		if art := sys.GetFirecracker()[arch]; art != nil && len(strings.TrimSpace(art.GetSha256())) == 64 {
			fcArt = proto.Clone(art).(*pb.ManagedArtifact)
			if ok, _ := fileMatchesSHA256(fcBin, art.GetSha256()); !ok {
				reasons = append(reasons, "firecracker="+cmp.Or(art.GetVersion(), art.GetSha256()[:12]))
			}
		}
	}
	if art := remote.GetVm().GetKernels()[arch]; art != nil && len(strings.TrimSpace(art.GetSha256())) == 64 {
		kernelArt = proto.Clone(art).(*pb.ManagedArtifact)
	}

	if len(reasons) == 0 && e.cladefsdBinaryNewerThanService(context.Background(), cladefsdBin, cladefsdSvc) {
		reasons = append(reasons, "machined binary newer than running service")
	}

	unitStale := e.managedUnitNewerThanService(context.Background(), cladefsdSvc)
	if unitStale {
		reasons = append(reasons, "managed systemd unit updated")
	}

	if len(reasons) == 0 {
		return nil, "", false
	}

	req := &pb.WorkerUpgradeSystemRequest{
		Cladefsd:        cladefsdArt,
		Firecracker:     fcArt,
		Kernel:          kernelArt,
		CladefsdBin:     cladefsdBin,
		CladefsdService: cladefsdSvc,
		FirecrackerBin:  fcBin,
		Force:           unitStale,
	}
	return req, strings.Join(reasons, ", "), true
}

func (e *Engine) managedUnitNewerThanService(ctx context.Context, service string) bool {
	var paths []string
	if e.cfg.SystemUpgradeOps != nil && len(e.cfg.SystemUpgradeOps.ManagedUnitFiles) > 0 {
		paths = e.cfg.SystemUpgradeOps.ManagedUnitFiles
	} else {
		paths = managedMachinedUnitFiles(e.cfg.ManagedHost, service)
	}
	if len(paths) == 0 {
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
	return anyFileNewerThan(paths, started)
}

func anyFileNewerThan(paths []string, since time.Time) bool {
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if fi.ModTime().Truncate(time.Second).After(since) {
			return true
		}
	}
	return false
}

func (e *Engine) runAutoSystemUpgrade(ctx context.Context, req *pb.WorkerUpgradeSystemRequest, reason string) error {
	arch := cmp.Or(e.cfg.SystemUpgradeArch, goruntime.GOARCH)
	artifacts := e.cfg.Artifacts
	if artifacts == nil && e.cfg.Dir != "" {
		artifacts = &ArtifactStore{WorkerDir: e.cfg.Dir}
	}

	// Pre-stage and SHA-256-verify all artifacts before waiting or disrupting work.
	if req.GetCladefsd() != nil && strings.TrimSpace(req.GetCladefsd().GetSha256()) != "" {
		if artifacts == nil {
			return fmt.Errorf("worker has no artifact store configured")
		}
		if _, err := artifacts.Ensure(ctx, artifactCladefsd, arch, req.GetCladefsd()); err != nil {
			return fmt.Errorf("pre-stage cladefsd (%s): %w", arch, err)
		}
	}
	if req.GetFirecracker() != nil && strings.TrimSpace(req.GetFirecracker().GetSha256()) != "" {
		if artifacts == nil {
			return fmt.Errorf("worker has no artifact store configured")
		}
		if _, err := artifacts.Ensure(ctx, artifactFirecracker, arch, req.GetFirecracker()); err != nil {
			return fmt.Errorf("pre-stage firecracker (%s): %w", arch, err)
		}
	}
	if req.GetKernel() != nil && strings.TrimSpace(req.GetKernel().GetSha256()) != "" && e.cfg.VM != nil {
		if artifacts == nil {
			return fmt.Errorf("worker has no artifact store configured")
		}
		if _, err := artifacts.Ensure(ctx, artifactKernel, arch, req.GetKernel()); err != nil {
			return fmt.Errorf("pre-stage guest kernel (%s): %w", arch, err)
		}
	}

	slog.Info("automatic Linux system upgrade staged; waiting for node to idle", "reason", reason)
	e.waitSystemUpgradeIdle(ctx, reason)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	res, err := e.UpgradeSystem(ctx, req)
	if err != nil {
		return err
	}
	slog.Info("automatic Linux system upgrade finished",
		"reason", reason,
		"status", res.GetStatus(),
		"cladefsdUpdated", res.GetCladefsdUpdated(),
		"firecrackerUpdated", res.GetFirecrackerUpdated(),
		"kernelUpdated", res.GetKernelUpdated(),
		"restartedCladefsd", res.GetRestartedCladefsd(),
	)
	return nil
}

func (e *Engine) isIdleForAutoSystemUpgrade() bool {
	cmds, shells, wsIDs := e.snapshotActiveUpgradeTargets()
	if len(cmds) > 0 || len(shells) > 0 || len(wsIDs) > 0 {
		return false
	}
	e.mu.Lock()
	act := e.activityLocked()
	e.mu.Unlock()
	return act.commands == 0 && act.lasting == 0 && act.shells == 0 &&
		act.bases == 0 && act.freshens == 0 && act.forks == 0 && act.captures == 0
}

func (e *Engine) waitSystemUpgradeIdle(ctx context.Context, reason string) {
	maxDefer := e.cfg.SystemUpgradeMaxDefer
	if maxDefer <= 0 {
		maxDefer = defaultSystemSyncMaxDefer
	}
	poll := e.cfg.SystemUpgradeIdlePoll
	if poll <= 0 {
		poll = defaultSystemSyncIdlePoll
	}
	deadline := e.now().Add(maxDefer)
	if e.isIdleForAutoSystemUpgrade() {
		return
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		if e.isIdleForAutoSystemUpgrade() {
			return
		}
		if !e.now().Before(deadline) {
			slog.Warn("automatic Linux system upgrade deferral cap reached; draining active work", "reason", reason, "maxDefer", maxDefer)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
