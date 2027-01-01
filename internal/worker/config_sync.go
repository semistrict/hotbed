package worker

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/vm"
)

const controllerConfigFilename = "controller-config.json"

// LoadControllerConfig reads the last-persisted controller WorkerConfig from
// <workerDir>/controller-config.json. Returns (nil, nil) if none exists yet.
func LoadControllerConfig(workerDir string) (*pb.WorkerConfig, error) {
	if workerDir == "" {
		return nil, nil
	}
	b, err := os.ReadFile(filepath.Join(workerDir, controllerConfigFilename))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cfg := &pb.WorkerConfig{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// SaveControllerConfig atomically persists cfg to <workerDir>/controller-config.json
// (or removes the file when cfg is nil).
func SaveControllerConfig(workerDir string, cfg *pb.WorkerConfig) error {
	if workerDir == "" {
		return nil
	}
	dst := filepath.Join(workerDir, controllerConfigFilename)
	if cfg == nil {
		err := os.Remove(dst)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	b, err := (protojson.MarshalOptions{Multiline: true, Indent: "  "}).Marshal(cfg)
	if err != nil {
		return err
	}
	return writeFileAtomic(dst, append(b, '\n'), 0o644)
}

// MergeWorkerConfig layers controller-managed remote settings onto local
// statedir.WorkerConfig. Only explicitly set fields in remote override local.
func MergeWorkerConfig(local statedir.WorkerConfig, remote *pb.WorkerConfig) statedir.WorkerConfig {
	out := local
	if local.UnitProperties != nil {
		out.UnitProperties = slices.Clone(local.UnitProperties)
	}
	if local.VM != nil {
		v := *local.VM
		if v.DNSServers != nil {
			v.DNSServers = slices.Clone(v.DNSServers)
		}
		out.VM = &v
	}
	if local.Freshen != nil {
		out.Freshen = cloneFreshenConfig(local.Freshen)
	}
	if remote == nil {
		return out
	}

	if remote.Slice != nil {
		out.Slice = remote.GetSlice()
	}
	if len(remote.UnitProperties) > 0 {
		out.UnitProperties = slices.Clone(remote.UnitProperties)
	}
	if rvm := remote.GetVm(); rvm != nil {
		if out.VM == nil {
			out.VM = &statedir.VMConfig{}
		}
		if rvm.Enabled != nil {
			out.VM.Enabled = rvm.GetEnabled()
		}
		if rvm.DefaultRuntime != nil {
			out.VM.Default = rvm.GetDefaultRuntime()
		}
		if rvm.CladefsControlSock != nil {
			out.VM.CladefsControlSock = rvm.GetCladefsControlSock()
		}
		if rvm.CladefsVmSock != nil {
			out.VM.CladefsVMSock = rvm.GetCladefsVmSock()
		}
		if rvm.CladefsPeerAddr != nil {
			out.VM.CladefsPeerAddr = rvm.GetCladefsPeerAddr()
		}
		if rvm.CladefsPeerSite != nil {
			out.VM.CladefsPeerSite = rvm.GetCladefsPeerSite()
		}
		if rvm.CellRoot != nil {
			out.VM.CellRoot = rvm.GetCellRoot()
		}
		if rvm.TenantId != nil {
			out.VM.TenantID = rvm.GetTenantId()
		}
		if rvm.FirecrackerBin != nil {
			out.VM.FirecrackerBin = rvm.GetFirecrackerBin()
		}
		if rvm.KernelPath != nil {
			out.VM.KernelPath = rvm.GetKernelPath()
		}
		if rvm.GuestdBin != nil {
			out.VM.GuestdBin = rvm.GetGuestdBin()
		}
		if rvm.VmUser != nil {
			out.VM.VMUser = rvm.GetVmUser()
		}
		if rvm.Vcpus != nil {
			out.VM.VCPUs = int(rvm.GetVcpus())
		}
		if rvm.MemMib != nil {
			out.VM.MemMiB = int(rvm.GetMemMib())
		}
		if rvm.DiskBytes != nil {
			out.VM.DiskBytes = rvm.GetDiskBytes()
		}
		if rvm.NestedKvm != nil {
			out.VM.NestedKVM = rvm.GetNestedKvm()
		}
		if rvm.DaxWindowBytes != nil {
			out.VM.DAXWindowBytes = rvm.GetDaxWindowBytes()
		}
		if rvm.DaxPrivateMaxBytes != nil {
			out.VM.DAXPrivateMaxBytes = rvm.GetDaxPrivateMaxBytes()
		}
		if rvm.DisableDax != nil {
			out.VM.DisableDAX = rvm.GetDisableDax()
		}
		if rvm.CacheType != nil {
			out.VM.CacheType = rvm.GetCacheType()
		}
		if rvm.BridgeName != nil {
			out.VM.BridgeName = rvm.GetBridgeName()
		}
		if rvm.BridgeCidr != nil {
			out.VM.BridgeCIDR = rvm.GetBridgeCidr()
		}
		if len(rvm.DnsServers) > 0 {
			out.VM.DNSServers = slices.Clone(rvm.DnsServers)
		}
		if rvm.Nofile != nil {
			out.VM.Nofile = rvm.GetNofile()
		}
	}
	if rf := remote.GetFreshen(); rf != nil {
		if out.Freshen == nil {
			out.Freshen = &statedir.FreshenConfig{}
		}
		if rf.MaxDutyCycle != nil {
			v := rf.GetMaxDutyCycle()
			out.Freshen.MaxDutyCycle = &v
		}
		if rf.MinIntervalSeconds != nil {
			v := int(rf.GetMinIntervalSeconds())
			out.Freshen.MinIntervalSeconds = &v
		}
		if rf.MaxCooldownSeconds != nil {
			v := int(rf.GetMaxCooldownSeconds())
			out.Freshen.MaxCooldownSeconds = &v
		}
		if rf.FailureCooldownSeconds != nil {
			v := int(rf.GetFailureCooldownSeconds())
			out.Freshen.FailureCooldownSeconds = &v
		}
		if rf.MaxOptionalDurationSeconds != nil {
			v := int(rf.GetMaxOptionalDurationSeconds())
			out.Freshen.MaxOptionalDurationSeconds = &v
		}
		if rf.MaxRequiredDurationSeconds != nil {
			v := int(rf.GetMaxRequiredDurationSeconds())
			out.Freshen.MaxRequiredDurationSeconds = &v
		}
		if rf.IdleDelaySeconds != nil {
			v := int(rf.GetIdleDelaySeconds())
			out.Freshen.IdleDelaySeconds = &v
		}
		if rf.DisableOptional != nil {
			v := rf.GetDisableOptional()
			out.Freshen.DisableOptional = &v
		}
	}
	// Top-level default_runtime overrides backend-specific default flags.
	if remote.DefaultRuntime != nil && remote.GetDefaultRuntime() == runtime.KindVM {
		if out.VM != nil {
			out.VM.Default = true
		}
	}
	return out
}

// RequiresConfigRestart reports whether moving from cur to next changes
// structural worker configuration that cannot be hot-reloaded in place.
func RequiresConfigRestart(cur, next statedir.WorkerConfig) bool {
	if cur.Slice != next.Slice || !slices.Equal(cur.UnitProperties, next.UnitProperties) {
		return true
	}
	curVMEnabled := cur.VM != nil && cur.VM.Enabled
	nextVMEnabled := next.VM != nil && next.VM.Enabled
	if curVMEnabled != nextVMEnabled {
		return true
	}
	if curVMEnabled && nextVMEnabled {
		if cur.VM.CladefsControlSock != next.VM.CladefsControlSock ||
			cur.VM.CladefsVMSock != next.VM.CladefsVMSock ||
			cur.VM.CellRoot != next.VM.CellRoot ||
			cur.VM.TenantID != next.VM.TenantID ||
			cur.VM.BridgeName != next.VM.BridgeName ||
			cur.VM.BridgeCIDR != next.VM.BridgeCIDR ||
			cur.VM.MachinedSock != next.VM.MachinedSock ||
			cur.VM.MachinedImages != next.VM.MachinedImages ||
			cur.VM.MachinedBucket != next.VM.MachinedBucket {
			return true
		}
	}
	return false
}

// installedSystemMatches reports whether the host's installed machined and
// Firecracker binaries already match what remote.System pins for arch.
// A guest kernel pin that moves with system.cladefsd/firecracker must not
// take effect until `hotbed system upgrade` installs its matching pair
// (board 15023). Returns true when remote.System pins neither binary for arch,
// or on macOS daemon-managed machined nodes (MachinedBucket != ""), where
// macworker manages machined and its paired guest kernel.
func installedSystemMatches(arch string, cfg statedir.WorkerConfig, remote *pb.WorkerConfig) bool {
	if cfg.VM != nil && cfg.VM.MachinedBucket != "" {
		return true
	}
	sys := remote.GetSystem()
	if sys == nil {
		return true
	}
	if art := sys.GetCladefsd()[arch]; art != nil && strings.TrimSpace(art.GetSha256()) != "" {
		bin := cmp.Or(strings.TrimSpace(sys.GetCladefsdBin()), defaultCladefsdBin)
		if ok, _ := fileMatchesSHA256(bin, art.GetSha256()); !ok {
			return false
		}
	}
	if art := sys.GetFirecracker()[arch]; art != nil && strings.TrimSpace(art.GetSha256()) != "" {
		vmFC := ""
		if cfg.VM != nil {
			vmFC = cfg.VM.FirecrackerBin
		}
		bin := cmp.Or(strings.TrimSpace(sys.GetFirecrackerBin()), vmFC, defaultFirecrackerBin)
		if ok, _ := fileMatchesSHA256(bin, art.GetSha256()); !ok {
			return false
		}
	}
	return true
}

// ApplyCachedArtifacts overlays any already-cached managed kernel/guestd paths
// from remote onto cfg at worker startup (without blocking on network I/O).
func ApplyCachedArtifacts(store *ArtifactStore, arch string, cfg statedir.WorkerConfig, remote *pb.WorkerConfig) statedir.WorkerConfig {
	if store == nil || cfg.VM == nil || !cfg.VM.Enabled || remote == nil || remote.GetVm() == nil {
		return cfg
	}
	if art := remote.GetVm().GetKernels()[arch]; art != nil {
		if cfg.VM.MachinedBucket != "" && cfg.VM.KernelPath != "" {
			// macworker pins machined's paired guest kernel in local config.
		} else if installedSystemMatches(arch, cfg, remote) {
			if p, ok := store.CachedPath(artifactKernel, arch, art); ok {
				cfg.VM.KernelPath = p
			}
		} else if prev := store.ActiveKernel(arch); prev != "" {
			cfg.VM.KernelPath = prev
		}
	}
	if art := remote.GetVm().GetGuestd()[arch]; art != nil {
		if p, ok := store.CachedPath(artifactGuestd, arch, art); ok {
			cfg.VM.GuestdBin = p
		}
	}
	return cfg
}

// ConfigSyncer reconciles controller-managed WorkerConfig and managed VM
// artifacts (hotbed-guestd, vmlinux) delivered in HeartbeatResponse.
type ConfigSyncer struct {
	WorkerDir string
	Local     statedir.WorkerConfig
	Artifacts *ArtifactStore
	Arch      string // defaults to runtime.GOARCH

	mu         sync.Mutex
	lastRemote *pb.WorkerConfig
	applied    statedir.WorkerConfig
}

// NewConfigSyncer constructs a ConfigSyncer initialized with the worker's
// startup local, remote, and effective configurations.
func NewConfigSyncer(workerDir string, local statedir.WorkerConfig, initialRemote *pb.WorkerConfig, initialEffective statedir.WorkerConfig, artifacts *ArtifactStore) *ConfigSyncer {
	var remCopy *pb.WorkerConfig
	if initialRemote != nil {
		remCopy = proto.Clone(initialRemote).(*pb.WorkerConfig)
	}
	return &ConfigSyncer{
		WorkerDir:  workerDir,
		Local:      local,
		Artifacts:  artifacts,
		Arch:       goruntime.GOARCH,
		lastRemote: remCopy,
		applied:    initialEffective,
	}
}

// Reconcile processes HeartbeatResponse's worker_config and build.guestd.
// Hot-reloadable changes (VM tuning, managed kernel, managed hotbed-guestd,
// default runtime) are applied live to eng. Structural changes are persisted
// to controller-config.json and return needsRestart=true so the caller can
// trigger an idle-deferred re-exec.
func (c *ConfigSyncer) Reconcile(ctx context.Context, eng *Engine, reply *pb.HeartbeatResponse) (needsRestart bool) {
	if c == nil || reply == nil {
		return false
	}
	arch := c.Arch
	if arch == "" {
		arch = goruntime.GOARCH
	}
	remote := reply.GetWorkerConfig()

	c.mu.Lock()
	remoteChanged := !proto.Equal(c.lastRemote, remote)
	curApplied := c.applied
	c.mu.Unlock()

	if remoteChanged {
		if err := SaveControllerConfig(c.WorkerDir, remote); err != nil {
			slog.Warn("save controller worker config failed", "err", err)
		} else {
			c.mu.Lock()
			if remote != nil {
				c.lastRemote = proto.Clone(remote).(*pb.WorkerConfig)
			} else {
				c.lastRemote = nil
			}
			c.mu.Unlock()
			slog.Info("saved controller-managed worker config", "revision", remote.GetRevision())
		}
	}

	desired := MergeWorkerConfig(c.Local, remote)

	// Sync managed VM artifacts (kernel + hotbed-guestd) when VM mode is active
	// (or about to become active).
	if desired.VM != nil && desired.VM.Enabled && c.Artifacts != nil {
		// 1. Managed guest kernel for this arch (from WorkerConfig.vm.kernels[arch]).
		// Only activate a new kernel when the host's installed cladefsd/Firecracker
		// already match remote.System (or remote.System pins neither); otherwise
		// keep the active kernel until `hotbed system upgrade` rolls them together
		// (board 15023).
		if kArt := remote.GetVm().GetKernels()[arch]; kArt != nil && kArt.GetSha256() != "" {
			if desired.VM.MachinedBucket != "" && c.Local.VM != nil && c.Local.VM.KernelPath != "" {
				// macworker pins machined's paired guest kernel; don't overwrite with
				// Linux's vm.kernels pin (board 15023).
				desired.VM.KernelPath = c.Local.VM.KernelPath
			} else if installedSystemMatches(arch, desired, remote) {
				if p, err := c.Artifacts.Ensure(ctx, artifactKernel, arch, kArt); err != nil {
					slog.Warn("sync managed VM kernel failed", "arch", arch, "version", kArt.GetVersion(), "err", err)
				} else {
					desired.VM.KernelPath = p
					_ = c.Artifacts.SaveActiveKernel(arch, p)
				}
			} else {
				if curApplied.VM != nil && curApplied.VM.KernelPath != "" {
					desired.VM.KernelPath = curApplied.VM.KernelPath
				} else if prev := c.Artifacts.ActiveKernel(arch); prev != "" {
					desired.VM.KernelPath = prev
				}
				if remoteChanged {
					slog.Info("deferring managed VM kernel until hotbed system upgrade installs matching cladefsd/firecracker",
						"arch", arch, "version", kArt.GetVersion())
				}
			}
		}

		// 2. Managed hotbed-guestd for this arch: explicit config override wins,
		// otherwise follow the controller's current Build.guestd release artifact.
		gArt := remote.GetVm().GetGuestd()[arch]
		if gArt == nil || gArt.GetSha256() == "" {
			gArt = reply.GetBuild().GetGuestd()
		}
		if gArt != nil && gArt.GetSha256() != "" {
			if p, err := c.Artifacts.Ensure(ctx, artifactGuestd, arch, gArt); err != nil {
				slog.Warn("sync managed hotbed-guestd failed", "arch", arch, "version", gArt.GetVersion(), "err", err)
			} else {
				// Also update default /usr/local/bin/hotbed-guestd best-effort when
				// no custom guestd_bin path is configured, so host tools see it too.
				if desired.VM.GuestdBin == "" || desired.VM.GuestdBin == vm.DefaultGuestdBin {
					_ = syncFileAtomically(p, vm.DefaultGuestdBin, gArt.GetSha256(), 0o755)
				}
				desired.VM.GuestdBin = p
			}
		}
	}

	// Sync managed L0 falsim artifacts atomically as one consistent set on Linux
	// only (non-disruptive: staged & activated together without restarting cladefsd
	// or draining running VMs). Never install Linux binaries on macOS workers (#8094).
	if goruntime.GOOS == "linux" && c.Artifacts != nil {
		sys := remote.GetSystem()
		binArt := sys.GetFalsim()[arch]
		kernArt := sys.GetFalsimKernel()[arch]
		initrdArt := sys.GetFalsimInitrd()[arch]
		hasAllPins := binArt != nil && len(strings.TrimSpace(binArt.GetSha256())) == 64 &&
			kernArt != nil && len(strings.TrimSpace(kernArt.GetSha256())) == 64 &&
			initrdArt != nil && len(strings.TrimSpace(initrdArt.GetSha256())) == 64
		if hasAllPins {
			var fBin, fKernel, fInitrd string
			var stageErr error
			if p, err := c.Artifacts.EnsureFalsim(ctx, arch, binArt); err != nil {
				slog.Warn("sync managed falsim binary failed", "arch", arch, "version", binArt.GetVersion(), "err", err)
				stageErr = err
			} else {
				fBin = p
			}
			if stageErr == nil {
				if p, err := c.Artifacts.EnsureFalsimKernel(ctx, arch, kernArt); err != nil {
					slog.Warn("sync managed falsim kernel failed", "arch", arch, "version", kernArt.GetVersion(), "err", err)
					stageErr = err
				} else {
					fKernel = p
				}
			}
			if stageErr == nil {
				if p, err := c.Artifacts.EnsureFalsimInitrd(ctx, arch, initrdArt); err != nil {
					slog.Warn("sync managed falsim initrd failed", "arch", arch, "version", initrdArt.GetVersion(), "err", err)
					stageErr = err
				} else {
					fInitrd = p
				}
			}
			// Activate all three together atomically only when the complete set staged cleanly.
			if stageErr == nil {
				bundle := FalsimActiveBundle{
					Bin:     fBin,
					Kernel:  fKernel,
					Initrd:  fInitrd,
					Version: binArt.GetVersion(),
				}
				if serr := c.Artifacts.SaveActiveFalsimBundle(arch, bundle); serr != nil {
					slog.Warn("persist active falsim bundle failed", "arch", arch, "err", serr)
				} else {
					dstBin := cmp.Or(strings.TrimSpace(sys.GetFalsimBin()), defaultFalsimBin)
					_ = syncFileAtomically(fBin, dstBin, binArt.GetSha256(), 0o755)
					if eng != nil {
						eng.setManagedFalsimArtifacts(fBin, fKernel, fInitrd, binArt.GetVersion())
					}
				}
			}
		} else {
			_ = c.Artifacts.ClearActiveFalsimBundle(arch)
			if eng != nil {
				eng.clearManagedFalsimArtifacts()
			}
		}

		// Sync optional managed relocatable BPF toolchain independently so
		// RustSource eBPF compilation can roll out or update without disrupting
		// falsim-l0 readiness or cladefsd.
		bpfArt := sys.GetFalsimBpfToolchain()[arch]
		if bpfArt != nil && len(strings.TrimSpace(bpfArt.GetSha256())) == 64 {
			if p, err := c.Artifacts.EnsureFalsimBPFToolchain(ctx, arch, bpfArt); err != nil {
				slog.Warn("sync managed falsim BPF toolchain failed", "arch", arch, "version", bpfArt.GetVersion(), "err", err)
			} else if serr := c.Artifacts.SaveActivePath(artifactFalsimBPFToolchain, arch, p); serr != nil {
				slog.Warn("persist active falsim BPF toolchain failed", "arch", arch, "err", serr)
			} else if eng != nil {
				eng.setManagedFalsimBPFToolchain(p)
			}
		} else {
			_ = c.Artifacts.ClearActivePath(artifactFalsimBPFToolchain, arch)
			if eng != nil {
				eng.clearManagedFalsimBPFToolchain()
			}
		}
	}

	if RequiresConfigRestart(curApplied, desired) {
		slog.Info("controller worker config requires restart to apply structural changes")
		return true
	}

	if !workerConfigEqual(curApplied, desired) {
		if eng != nil {
			eng.ApplyWorkerConfig(desired)
		}
		c.mu.Lock()
		c.applied = desired
		c.mu.Unlock()
		slog.Info("hot-reloaded controller-managed worker config", "revision", remote.GetRevision())
	}
	return false
}

func workerConfigEqual(a, b statedir.WorkerConfig) bool {
	if a.Slice != b.Slice || !slices.Equal(a.UnitProperties, b.UnitProperties) {
		return false
	}
	if (a.VM == nil) != (b.VM == nil) {
		return false
	}
	if a.VM != nil {
		av, bv := *a.VM, *b.VM
		if av.Enabled != bv.Enabled ||
			av.Default != bv.Default ||
			av.CladefsControlSock != bv.CladefsControlSock ||
			av.CladefsVMSock != bv.CladefsVMSock ||
			av.CladefsPeerAddr != bv.CladefsPeerAddr ||
			av.CladefsPeerSite != bv.CladefsPeerSite ||
			av.CellRoot != bv.CellRoot ||
			av.TenantID != bv.TenantID ||
			av.FirecrackerBin != bv.FirecrackerBin ||
			av.KernelPath != bv.KernelPath ||
			av.GuestdBin != bv.GuestdBin ||
			av.VMUser != bv.VMUser ||
			av.VCPUs != bv.VCPUs ||
			av.MemMiB != bv.MemMiB ||
			av.DiskBytes != bv.DiskBytes ||
			av.NestedKVM != bv.NestedKVM ||
			av.DAXWindowBytes != bv.DAXWindowBytes ||
			av.DAXPrivateMaxBytes != bv.DAXPrivateMaxBytes ||
			av.DisableDAX != bv.DisableDAX ||
			av.CacheType != bv.CacheType ||
			av.BridgeName != bv.BridgeName ||
			av.BridgeCIDR != bv.BridgeCIDR ||
			av.Nofile != bv.Nofile ||
			av.MachinedSock != bv.MachinedSock ||
			av.MachinedImages != bv.MachinedImages ||
			av.MachinedBucket != bv.MachinedBucket ||
			!slices.Equal(av.DNSServers, bv.DNSServers) {
			return false
		}
	}
	if !freshenConfigEqual(a.Freshen, b.Freshen) {
		return false
	}
	return true
}

func cloneFreshenConfig(in *statedir.FreshenConfig) *statedir.FreshenConfig {
	if in == nil {
		return nil
	}
	out := &statedir.FreshenConfig{}
	if in.MaxDutyCycle != nil {
		v := *in.MaxDutyCycle
		out.MaxDutyCycle = &v
	}
	if in.MinIntervalSeconds != nil {
		v := *in.MinIntervalSeconds
		out.MinIntervalSeconds = &v
	}
	if in.MaxCooldownSeconds != nil {
		v := *in.MaxCooldownSeconds
		out.MaxCooldownSeconds = &v
	}
	if in.FailureCooldownSeconds != nil {
		v := *in.FailureCooldownSeconds
		out.FailureCooldownSeconds = &v
	}
	if in.MaxOptionalDurationSeconds != nil {
		v := *in.MaxOptionalDurationSeconds
		out.MaxOptionalDurationSeconds = &v
	}
	if in.MaxRequiredDurationSeconds != nil {
		v := *in.MaxRequiredDurationSeconds
		out.MaxRequiredDurationSeconds = &v
	}
	if in.IdleDelaySeconds != nil {
		v := *in.IdleDelaySeconds
		out.IdleDelaySeconds = &v
	}
	if in.DisableOptional != nil {
		v := *in.DisableOptional
		out.DisableOptional = &v
	}
	return out
}

func ptrEqual[T comparable](a, b *T) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || *a == *b
}

func freshenConfigEqual(a, b *statedir.FreshenConfig) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return ptrEqual(a.MaxDutyCycle, b.MaxDutyCycle) &&
		ptrEqual(a.MinIntervalSeconds, b.MinIntervalSeconds) &&
		ptrEqual(a.MaxCooldownSeconds, b.MaxCooldownSeconds) &&
		ptrEqual(a.FailureCooldownSeconds, b.FailureCooldownSeconds) &&
		ptrEqual(a.MaxOptionalDurationSeconds, b.MaxOptionalDurationSeconds) &&
		ptrEqual(a.MaxRequiredDurationSeconds, b.MaxRequiredDurationSeconds) &&
		ptrEqual(a.IdleDelaySeconds, b.IdleDelaySeconds) &&
		ptrEqual(a.DisableOptional, b.DisableOptional)
}
