//go:build linux

package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/vm"
)

// ensureLinuxMachined guarantees machined.service is installed and listening
// on a Linux worker host before OpenVMBackend dials it. On hosts already
// running machined it returns immediately; on legacy hosts running standalone
// cladefsd.service it performs a one-time, idempotent cutover to
// machined.service using the controller's pinned machined/firecracker/kernel
// artifacts and the existing cladefsd.service disk/peer configuration.
func ensureLinuxMachined(
	ctx context.Context,
	cluster hotbedv1connect.ClusterServiceClient,
	workerDir, hostname string,
	artifacts *ArtifactStore,
	remote *pb.WorkerConfig,
	vmCfg statedir.VMConfig,
) (*pb.WorkerConfig, error) {
	if os.Geteuid() != 0 || vmCfg.MachinedBucket != "" {
		return remote, nil
	}
	sock := cmp.Or(vmCfg.MachinedSock, vm.DefaultLinuxMachinedSock)
	if unitBytes, err := os.ReadFile(linuxMachinedServicePath); err == nil {
		if patched, changed := patchMachinedUnitCapabilities(string(unitBytes)); changed {
			slog.Info("patching machined.service for root per-VM Firecracker isolation")
			if err := writeFileAtomic(linuxMachinedServicePath, []byte(patched), 0o644); err != nil {
				return remote, fmt.Errorf("update %s: %w", linuxMachinedServicePath, err)
			}
			if out, err := exec.CommandContext(ctx, "systemctl", "daemon-reload").CombinedOutput(); err != nil {
				return remote, fmt.Errorf("systemctl daemon-reload: %w (%s)", err, strings.TrimSpace(string(out)))
			}
			// Never interrupt live Firecracker VMs during a worker restart: if
			// machined is already running with live Firecracker children, defer
			// restarting machined until the next idle restart / system upgrade.
			if isUnixSocket(sock) && hasLiveFirecrackerProcesses(ctx) {
				slog.Info("machined.service updated; deferring restart while Firecracker VMs are live")
				return remote, nil
			}
			if out, err := exec.CommandContext(ctx, "systemctl", "restart", defaultCladefsdService).CombinedOutput(); err != nil {
				return remote, fmt.Errorf("restart %s: %w (%s)", defaultCladefsdService, err, strings.TrimSpace(string(out)))
			}
			return remote, waitForUnixSocket(ctx, sock, 90*time.Second)
		}
	}
	if isUnixSocket(sock) {
		return remote, nil
	}

	// If machined.service is already installed, just start it and wait for its socket.
	if _, err := os.Stat(linuxMachinedServicePath); err == nil {
		slog.Info("starting machined.service", "socket", sock)
		if out, err := exec.CommandContext(ctx, "systemctl", "start", defaultCladefsdService).CombinedOutput(); err != nil {
			return remote, fmt.Errorf("start %s: %w (%s)", defaultCladefsdService, err, strings.TrimSpace(string(out)))
		}
		return remote, waitForUnixSocket(ctx, sock, 90*time.Second)
	}

	// Only auto-migrate when a legacy cladefsd.service unit is present.
	legacyBytes, err := os.ReadFile(linuxCladefsdServicePath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return remote, nil
		}
		return remote, fmt.Errorf("read %s: %w", linuxCladefsdServicePath, err)
	}

	slog.Info("migrating legacy cladefsd.service host to machined.service", "host", hostname)

	// Fetch the freshest controller config so system.cladefsd (machined),
	// system.firecracker, and vm.kernels reflect the cluster's current pins.
	if cluster != nil {
		if fresh, ferr := refreshControllerConfig(ctx, cluster, workerDir, hostname); ferr != nil {
			slog.Warn("refresh controller config before machined cutover failed; using cached config", "err", ferr)
		} else if fresh != nil {
			remote = fresh
		}
	}

	arch := goruntime.GOARCH
	sys := remote.GetSystem()
	if artifacts != nil && sys != nil {
		if art := sys.GetCladefsd()[arch]; art != nil && strings.TrimSpace(art.GetSha256()) != "" {
			if ok, _ := fileMatchesSHA256(defaultCladefsdBin, art.GetSha256()); !ok {
				staged, err := artifacts.Ensure(ctx, artifactCladefsd, arch, art)
				if err != nil {
					return remote, fmt.Errorf("stage machined (%s): %w", arch, err)
				}
				if err := syncFileAtomically(staged, defaultCladefsdBin, art.GetSha256(), 0o755); err != nil {
					return remote, fmt.Errorf("install machined to %s: %w", defaultCladefsdBin, err)
				}
				slog.Info("installed machined binary", "path", defaultCladefsdBin, "version", art.GetVersion())
			}
		}
		if art := sys.GetFirecracker()[arch]; art != nil && strings.TrimSpace(art.GetSha256()) != "" {
			fcBin := cmp.Or(strings.TrimSpace(sys.GetFirecrackerBin()), defaultFirecrackerBin)
			if ok, _ := fileMatchesSHA256(fcBin, art.GetSha256()); !ok {
				staged, err := artifacts.Ensure(ctx, artifactFirecracker, arch, art)
				if err != nil {
					return remote, fmt.Errorf("stage firecracker (%s): %w", arch, err)
				}
				if err := syncFileAtomically(staged, fcBin, art.GetSha256(), 0o755); err != nil {
					return remote, fmt.Errorf("install firecracker to %s: %w", fcBin, err)
				}
				slog.Info("installed firecracker binary", "path", fcBin, "version", art.GetVersion())
			}
		}
		if kArt := remote.GetVm().GetKernels()[arch]; kArt != nil && strings.TrimSpace(kArt.GetSha256()) != "" {
			if p, err := artifacts.Ensure(ctx, artifactKernel, arch, kArt); err != nil {
				slog.Warn("stage guest kernel during machined cutover failed", "err", err)
			} else {
				_ = artifacts.SaveActiveKernel(arch, p)
			}
		}
	}

	if _, err := os.Stat(defaultCladefsdBin); err != nil {
		return remote, fmt.Errorf("machined binary %s not installed (set system.cladefsd.%s to machined-linux-%s): %w", defaultCladefsdBin, arch, arch, err)
	}

	legacy := parseLegacyCladefsdService(string(legacyBytes))
	if _, err := os.Stat(linuxCladefsTOMLPath); errors.Is(err, fs.ErrNotExist) {
		envBytes, err := os.ReadFile("/etc/cladefs/cladefsd.env")
		if err != nil {
			return remote, fmt.Errorf("read /etc/cladefs/cladefsd.env: %w", err)
		}
		tomlText, err := renderCladefsTOML(bucketFromEnvFile(string(envBytes)), legacy)
		if err != nil {
			return remote, fmt.Errorf("render %s: %w", linuxCladefsTOMLPath, err)
		}
		if err := writeFileAtomic(linuxCladefsTOMLPath, []byte(tomlText), 0o640); err != nil {
			return remote, fmt.Errorf("write %s: %w", linuxCladefsTOMLPath, err)
		}
		if u, err := user.Lookup(vm.DefaultVMUser); err == nil {
			if gid, gerr := strconv.Atoi(u.Gid); gerr == nil {
				_ = os.Chown(linuxCladefsTOMLPath, 0, gid)
			}
		}
	}

	images := cmp.Or(vmCfg.MachinedImages, vm.DefaultLinuxMachinedImages)
	for _, d := range []string{images, filepath.Join(images, "hotbed")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return remote, fmt.Errorf("create %s: %w", d, err)
		}
		if err := os.Chmod(d, 0o755); err != nil {
			return remote, fmt.Errorf("chmod %s: %w", d, err)
		}
	}

	if err := writeFileAtomic(linuxSetupHostBinPath, []byte(linuxSetupHostScript), 0o755); err != nil {
		return remote, fmt.Errorf("write %s: %w", linuxSetupHostBinPath, err)
	}
	if _, err := os.Stat(linuxCladefsSlicePath); errors.Is(err, fs.ErrNotExist) {
		if err := writeFileAtomic(linuxCladefsSlicePath, []byte(linuxCladefsSliceUnit), 0o644); err != nil {
			return remote, fmt.Errorf("write %s: %w", linuxCladefsSlicePath, err)
		}
	}

	fcBin := defaultFirecrackerBin
	if sys != nil && strings.TrimSpace(sys.GetFirecrackerBin()) != "" {
		fcBin = strings.TrimSpace(sys.GetFirecrackerBin())
	}
	unitText := renderMachinedUnitFromLegacy(legacy, sock, images, fcBin)
	if err := writeFileAtomic(linuxMachinedServicePath, []byte(unitText), 0o644); err != nil {
		return remote, fmt.Errorf("write %s: %w", linuxMachinedServicePath, err)
	}

	if err := os.MkdirAll(linuxWorkerDropInDir, 0o755); err == nil {
		_ = os.Remove(filepath.Join(linuxWorkerDropInDir, "cladefsd.conf"))
		_ = writeFileAtomic(filepath.Join(linuxWorkerDropInDir, "machined.conf"), []byte("[Unit]\nAfter=machined.service\nWants=machined.service\n"), 0o644)
	}

	// Stop any leftover legacy direct-Firecracker VM units so cladefsd drains cleanly.
	if out, err := exec.CommandContext(ctx, "systemctl", "stop", "hotbed-vm-*.service").CombinedOutput(); err != nil {
		slog.Debug("stop legacy hotbed-vm units before cladefsd cutover", "err", err, "out", strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "disable", "--now", "cladefsd.service").CombinedOutput(); err != nil {
		slog.Warn("disable --now cladefsd.service", "err", err, "out", strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return remote, fmt.Errorf("systemctl daemon-reload: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "enable", "--now", defaultCladefsdService).CombinedOutput(); err != nil {
		return remote, fmt.Errorf("systemctl enable --now %s: %w (%s)", defaultCladefsdService, err, strings.TrimSpace(string(out)))
	}
	if err := waitForUnixSocket(ctx, sock, 90*time.Second); err != nil {
		return remote, err
	}
	slog.Info("machined.service active; legacy cladefsd.service cutover complete", "socket", sock)
	return remote, nil
}

func isUnixSocket(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// hasLiveFirecrackerProcesses reports whether any Firecracker VMM process is
// currently running on the host (checking /proc/*/comm so it matches both
// host-path and pivot_root /firecracker binaries without spawning subprocesses).
func hasLiveFirecrackerProcesses(_ context.Context) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true // fail safe: assume live VMs rather than restarting machined blindly
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(ent.Name()); err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", ent.Name(), "comm"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(comm)) == "firecracker" {
			return true
		}
	}
	return false
}

func waitForUnixSocket(ctx context.Context, path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if isUnixSocket(path) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for %s", timeout, path)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
