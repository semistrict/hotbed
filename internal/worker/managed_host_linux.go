//go:build linux

package worker

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/semistrict/hotbed/internal/hostunit"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/vm"
)

type managedHostEnv struct {
	unitDir      string
	setupHostBin string
	cladefsTOML  string
	run          func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func defaultManagedHostEnv() managedHostEnv {
	return managedHostEnv{
		unitDir:      hostunit.DefaultSystemdUnitDir,
		setupHostBin: hostunit.DefaultSetupHostBin,
		cladefsTOML:  hostunit.DefaultCladefsTOML,
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
	}
}

// reconcileManagedHost updates the systemd units and root host setup script on
// a Linux worker provisioned by `hotbed worker setup` whenever a hotbed
// self-upgrade ships newer unit definitions. It never restarts a running
// machined.service directly during startup so surviving VMs are not interrupted;
// instead, syncSystemUpgrade detects the newer unit file mtime and restarts
// machined.service cleanly once the node is idle.
func reconcileManagedHost(
	ctx context.Context,
	workerDir, exe string,
	managed *statedir.ManagedHostConfig,
	vmCfg statedir.VMConfig,
) error {
	if managed == nil || os.Geteuid() != 0 || vmCfg.MachinedBucket != "" {
		return nil
	}
	return reconcileManagedHostWith(ctx, workerDir, exe, managed, vmCfg, defaultManagedHostEnv())
}

func reconcileManagedHostWith(
	ctx context.Context,
	workerDir, exe string,
	managed *statedir.ManagedHostConfig,
	vmCfg statedir.VMConfig,
	env managedHostEnv,
) error {
	if managed == nil {
		return nil
	}
	roots := managed.DataRoots
	if len(roots) == 0 {
		roots = []string{"/var/lib/cladefsd"}
	}
	cladefsdBin := cmp.Or(managed.CladefsdBin, hostunit.DefaultMachinedBin)
	cladefsdSvc := cmp.Or(managed.CladefsdSvc, hostunit.DefaultMachinedService)
	fcBin := cmp.Or(managed.FirecrackerBin, vmCfg.FirecrackerBin, hostunit.DefaultFirecrackerBin)
	workerSvc := cmp.Or(managed.ServiceName, hostunit.DefaultWorkerService)
	sock := cmp.Or(vmCfg.MachinedSock, vm.DefaultLinuxMachinedSock)
	images := cmp.Or(vmCfg.MachinedImages, vm.DefaultLinuxMachinedImages)

	var daemonReload bool

	if changed, err := writeFileIfChanged(env.setupHostBin, []byte(hostunit.SetupHostScript()), 0o755); err != nil {
		return fmt.Errorf("reconcile %s: %w", env.setupHostBin, err)
	} else if changed {
		slog.Info("reconciled managed host setup script", "path", env.setupHostBin)
	}

	slicePath := filepath.Join(env.unitDir, hostunit.DefaultCladefsSlice)
	if changed, err := writeFileIfChanged(slicePath, []byte(hostunit.SystemdCladefsSlice()), 0o644); err != nil {
		return fmt.Errorf("reconcile %s: %w", slicePath, err)
	} else if changed {
		daemonReload = true
		slog.Info("reconciled managed systemd slice", "path", slicePath)
	}

	workerSlicePath := filepath.Join(env.unitDir, hostunit.DefaultWorkerSlice)
	if changed, err := writeFileIfChanged(workerSlicePath, []byte(hostunit.SystemdWorkerSlice()), 0o644); err != nil {
		return fmt.Errorf("reconcile %s: %w", workerSlicePath, err)
	} else if changed {
		daemonReload = true
		slog.Info("reconciled managed worker slice", "path", workerSlicePath)
	}

	machinedUnit := hostunit.SystemdMachinedUnit(hostunit.MachinedUnitOptions{
		Binary:        cladefsdBin,
		Helper:        fcBin,
		Socket:        sock,
		ImagesDir:     images,
		StateDir:      vm.DefaultLinuxMachinedState,
		CladefsConfig: env.cladefsTOML,
		CgroupBase:    vm.DefaultLinuxMachinedCgroupBase,
		DataRoots:     roots,
		SetupHostBin:  env.setupHostBin,
	})
	machinedPath := filepath.Join(env.unitDir, cladefsdSvc)
	if changed, err := writeFileIfChanged(machinedPath, []byte(machinedUnit), 0o644); err != nil {
		return fmt.Errorf("reconcile %s: %w", machinedPath, err)
	} else if changed {
		daemonReload = true
		slog.Info("reconciled managed machined unit", "path", machinedPath)
	}

	if exe != "" && workerDir != "" {
		workerUnit := hostunit.SystemdWorkerUnit(exe, workerDir)
		workerPath := filepath.Join(env.unitDir, workerSvc)
		if changed, err := writeFileIfChanged(workerPath, []byte(workerUnit), 0o644); err != nil {
			return fmt.Errorf("reconcile %s: %w", workerPath, err)
		} else if changed {
			daemonReload = true
			slog.Info("reconciled managed worker unit", "path", workerPath)
		}
	}

	if daemonReload {
		if out, err := env.run(ctx, "systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %w (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func writeFileIfChanged(path string, want []byte, perm os.FileMode) (bool, error) {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, want) {
		if fi, serr := os.Stat(path); serr == nil && fi.Mode().Perm() == perm {
			return false, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := writeFileAtomic(path, want, perm); err != nil {
		return false, err
	}
	return true, nil
}

// managedMachinedUnitFiles returns the host files whose modification after
// machined.service started indicates machined should restart when idle.
func managedMachinedUnitFiles(managed *statedir.ManagedHostConfig, service string) []string {
	if managed == nil {
		return nil
	}
	svc := cmp.Or(service, managed.CladefsdSvc, hostunit.DefaultMachinedService)
	return []string{
		filepath.Join(hostunit.DefaultSystemdUnitDir, svc),
		filepath.Join(hostunit.DefaultSystemdUnitDir, hostunit.DefaultCladefsSlice),
		hostunit.DefaultSetupHostBin,
	}
}
