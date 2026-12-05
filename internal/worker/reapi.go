package worker

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/reapi"
	"github.com/semistrict/hotbed/internal/vm"
)

// workerREAPI owns the worker's REAPI v2 gRPC Unix-socket frontend, two-tier
// L1+R2 CAS/Action Cache, and Linux hermetic action executor.
type workerREAPI struct {
	cas      *reapi.CAS
	executor *reapi.Executor
	server   *reapi.Server
	sockPath string
	ln       net.Listener
	cancel   context.CancelFunc
	done     chan struct{}
}

func (r *workerREAPI) Close() error {
	if r == nil {
		return nil
	}
	r.cancel()
	if r.ln != nil {
		_ = r.ln.Close()
	}
	<-r.done
	r.executor.Close()
	if r.sockPath != "" {
		_ = os.Remove(r.sockPath)
	}
	return nil
}

// startREAPI initializes the worker's REAPI v2 frontend + executor when enabled
// and backed by R2 (either via cladefsd.env secrets or an injected test store).
func (e *Engine) startREAPI() (*workerREAPI, error) {
	rcfg := e.cfg.REAPI
	if rcfg != nil && rcfg.Enabled != nil && !*rcfg.Enabled {
		return nil, nil
	}

	var (
		objStore     reapi.ObjectStore = e.cfg.REAPIObjectStore
		remotePrefix                   = reapi.DefaultR2Prefix
	)
	if rcfg != nil && rcfg.R2Prefix != nil && *rcfg.R2Prefix != "" {
		remotePrefix = *rcfg.R2Prefix
	}

	if objStore == nil {
		var envText string
		if e.cfg.CladefsSecrets != nil {
			if s, err := e.cfg.CladefsSecrets.Read(); err == nil {
				envText = s.Env
			}
		} else if b := e.cladefs(); b != nil {
			if files, ok := b.secretsFiles(); ok {
				if s, err := files.Read(); err == nil {
					envText = s.Env
				}
			}
		}
		if envText == "" {
			// No R2 credentials on this worker (e.g. unit test without cladefsd);
			// leave REAPI inactive unless explicitly requested.
			if rcfg != nil && rcfg.Enabled != nil && *rcfg.Enabled {
				return nil, fmt.Errorf("REAPI enabled in config but no R2 credentials found in cladefsd.env")
			}
			return nil, nil
		}
		var bucketOverride, endpointOverride, prefixOverride string
		if rcfg != nil {
			if rcfg.R2Bucket != nil {
				bucketOverride = *rcfg.R2Bucket
			}
			if rcfg.R2Endpoint != nil {
				endpointOverride = *rcfg.R2Endpoint
			}
			if rcfg.R2Prefix != nil {
				prefixOverride = *rcfg.R2Prefix
			}
		}
		r2Cfg, err := reapi.R2ConfigFromCladefsEnv(envText, bucketOverride, endpointOverride, prefixOverride)
		if err != nil {
			if rcfg != nil && rcfg.Enabled != nil && *rcfg.Enabled {
				return nil, err
			}
			slog.Warn("REAPI disabled: incomplete R2 config in cladefsd.env", "err", err)
			return nil, nil
		}
		r2Client, err := reapi.NewR2Client(r2Cfg)
		if err != nil {
			return nil, err
		}
		objStore = r2Client
		remotePrefix = r2Cfg.Prefix
	}

	reapiDir := filepath.Join(e.cfg.Dir, "reapi")
	if rcfg != nil && rcfg.Dir != nil && *rcfg.Dir != "" {
		// A cloud node points this at its fast NVMe (cf-controller's
		// bootstrap.ts): the cache and the action roots linking from it
		// must share one filesystem, so both live under it.
		reapiDir = *rcfg.Dir
		if !filepath.IsAbs(reapiDir) {
			return nil, fmt.Errorf("REAPI dir %q is not an absolute path", reapiDir)
		}
	}
	var maxLocalBytes uint64
	if rcfg != nil && rcfg.MaxLocalCacheBytes != nil {
		maxLocalBytes = *rcfg.MaxLocalCacheBytes
	}
	var packedCASProvider func() reapi.PackedCAS
	if b := e.cladefs(); b != nil {
		packedCASProvider = func() reapi.PackedCAS {
			st := b.currentStore()
			if st == nil {
				return nil
			}
			_, inc, _, _ := b.HeartbeatMeta()
			return reapi.NewCladeFSPackedCASWithEpoch(st.CasClient(), inc)
		}
	}
	cas, err := reapi.NewCAS(reapi.CASConfig{
		Dir:                reapiDir,
		Remote:             objStore,
		RemotePrefix:       remotePrefix,
		MaxLocalCacheBytes: maxLocalBytes,
		PackedCASProvider:  packedCASProvider,
	})
	if err != nil {
		return nil, err
	}

	execEnabled := goruntime.GOOS == "linux"
	if rcfg != nil && rcfg.ExecuteEnabled != nil {
		execEnabled = *rcfg.ExecuteEnabled
	}
	var maxConc int
	var maxTimeout time.Duration
	var defaultImage string
	if rcfg != nil {
		if rcfg.MaxConcurrency != nil {
			maxConc = *rcfg.MaxConcurrency
		}
		if rcfg.MaxActionTimeoutSeconds != nil && *rcfg.MaxActionTimeoutSeconds > 0 {
			maxTimeout = time.Duration(*rcfg.MaxActionTimeoutSeconds) * time.Second
		}
		if rcfg.DefaultContainerImage != nil {
			defaultImage = *rcfg.DefaultContainerImage
		}
	}
	uid, gid := 0, 0
	if e.cred != nil {
		uid, gid = int(e.cred.Uid), int(e.cred.Gid)
	}
	var subtreeMounter reapi.SubtreeMounter
	if b := e.cladefs(); b != nil {
		mounter, merr := reapi.NewCladeFSEROFSMounter(reapi.CladeFSEROFSMounterConfig{
			WorkDir: reapiDir,
			StoreProvider: func() reapi.EROFSBlockStore {
				st := b.currentStore()
				if st == nil {
					return nil
				}
				_, inc, _, _ := b.HeartbeatMeta()
				return cladefsEROFSAdapter{store: st, incarnation: inc}
			},
			Remote:       objStore,
			RemotePrefix: remotePrefix,
		})
		if merr != nil {
			slog.Warn("REAPI: EROFS subtree mounter disabled", "err", merr)
		} else {
			subtreeMounter = mounter
		}
	}
	executor, err := reapi.NewExecutor(reapi.ExecutorConfig{
		WorkDir:               reapiDir,
		CAS:                   cas,
		NodeID:                e.cfg.NodeID,
		Hostname:              e.cfg.Host,
		PeerAddr:              e.cladefsPeerAddr,
		Slice:                 e.cfg.Slice,
		UID:                   uid,
		GID:                   gid,
		MaxConcurrency:        maxConc,
		MaxActionTimeout:      maxTimeout,
		DefaultContainerImage: defaultImage,
		ExecuteEnabled:        execEnabled,
		Admit:                 e.canAdmitREAPI,
		DisableSandbox:        e.cfg.REAPIDisableSandbox,
		SubtreeMounter:        subtreeMounter,
	})
	if err != nil {
		return nil, err
	}

	var dispatcher reapi.Dispatcher = executor
	if e.cfg.REAPIClient != nil {
		dispatcher = &reapi.LocalFirstDispatcher{
			Local:  executor,
			Remote: &reapi.ControllerDispatcher{Client: e.cfg.REAPIClient},
		}
	}
	srv, err := reapi.NewServer(reapi.ServerConfig{
		CAS:               cas,
		Dispatcher:        dispatcher,
		RequesterNodeID:   e.cfg.NodeID,
		RequesterPeerAddr: e.cladefsPeerAddr,
		ExecEnabled:       true,
	})
	if err != nil {
		executor.Close()
		return nil, err
	}

	sockPath := filepath.Join(reapiDir, "reapi.sock")
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		executor.Close()
		return nil, fmt.Errorf("listen REAPI socket %s: %w", sockPath, err)
	}
	vmUser := vm.DefaultVMUser
	if e.cfg.VM != nil {
		vmUser = cmp.Or(e.cfg.VM.configSnapshot().VMUser, vm.DefaultVMUser)
	}
	if err := chownREAPISock(sockPath, vmUser); err != nil {
		_ = os.Chmod(sockPath, 0o666)
	}

	ctx, cancel := context.WithCancel(e.bgCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ctx, ln); err != nil {
			slog.Warn("REAPI gRPC server exited", "err", err)
		}
	}()

	slog.Info("REAPI v2 distributed build service ready",
		"sock", sockPath,
		"executeEnabled", execEnabled,
		"prefix", remotePrefix,
	)
	return &workerREAPI{
		cas:      cas,
		executor: executor,
		server:   srv,
		sockPath: sockPath,
		ln:       ln,
		cancel:   cancel,
		done:     done,
	}, nil
}

func chownREAPISock(sockPath, username string) error {
	if username == "" || os.Geteuid() != 0 {
		return os.ErrPermission
	}
	u, err := user.Lookup(username)
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return err
	}
	if err := os.Chown(sockPath, uid, gid); err != nil {
		return err
	}
	return os.Chmod(sockPath, 0o660)
}

// canAdmitREAPI checks Hotbed's node admission state (CPU/memory PSI holds,
// cladefs DAX floor, disk headroom, active --bench measurements, system upgrade)
// before allowing a REAPI action to start on this worker.
func (e *Engine) canAdmitREAPI() (bool, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.canAdmitREAPILocked()
}

// canAdmitREAPILocked is canAdmitREAPI with e.mu already held.
func (e *Engine) canAdmitREAPILocked() (bool, string) {
	if e.closing {
		return false, "worker stopping"
	}
	if e.systemUpgrading {
		return false, "system upgrade in progress"
	}
	for _, c := range e.commands {
		if c.cmd().Bench && api.Live(c.cmd().State) {
			return false, "measurement running on node"
		}
	}
	if kind, reason := e.nodeHold(); kind != "" {
		return false, reason
	}
	return true, ""
}

func (e *Engine) cladefsPeerAddr() string {
	if b := e.cladefs(); b != nil {
		addr, _, _, _ := b.HeartbeatMeta()
		return addr
	}
	return ""
}

// cladefsEROFSAdapter is a value-type adapter whose interface equality tracks
// both the underlying *cladefs.Store pointer and cladefsd's incarnation epoch,
// so a machined restart over a persistent gRPC connection invalidates stale
// /dev/ublkbN mounts.
type cladefsEROFSAdapter struct {
	store       *cladefs.Store
	incarnation uint64
}

func (a cladefsEROFSAdapter) PickRoot() string {
	return a.store.PickRoot()
}

func (a cladefsEROFSAdapter) ImportRawImage(ctx context.Context, imagePath string, capBytes uint64) (reapi.EROFSCellRef, error) {
	ref, err := a.store.ImportRawImage(ctx, imagePath, capBytes)
	if err != nil {
		return reapi.EROFSCellRef{}, err
	}
	return reapi.EROFSCellRef{Tenant: ref.Tenant, Cell: ref.Cell, Version: ref.Version}, nil
}

func (a cladefsEROFSAdapter) MountDisk(ctx context.Context, tenant, cell, version uint64) (string, uint64, error) {
	return a.store.MountDisk(ctx, tenant, cell, version)
}

func (a cladefsEROFSAdapter) UnmountDisk(ctx context.Context, tenant, cell, version uint64, force bool) error {
	return a.store.UnmountDisk(ctx, tenant, cell, version, force)
}

// RunREAPIAction executes one REAPI v2 Action dispatched from the controller.
func (e *Engine) RunREAPIAction(ctx context.Context, req *pb.RunREAPIActionRequest) (*pb.RunREAPIActionResponse, error) {
	if e.reapi == nil || e.reapi.executor == nil {
		return nil, api.Errorf(api.CodePlatformNotSupported, "REAPI execution is not active on this worker")
	}
	return e.reapi.executor.RunAction(ctx, req)
}

// reapiStatusLocked builds the worker's REAPI heartbeat status with e.mu held.
func (e *Engine) reapiStatusLocked() *pb.REAPIWorkerStatus {
	if e.reapi == nil || e.reapi.executor == nil {
		return nil
	}
	ok, reason := e.canAdmitREAPILocked()
	return e.reapi.executor.StatusWithAdmit(ok, reason)
}

func (e *Engine) reapiActiveCount() int {
	if e.reapi == nil {
		return 0
	}
	n := 0
	if e.reapi.executor != nil {
		n += int(e.reapi.executor.ActiveCount())
	}
	if e.reapi.server != nil {
		n += e.reapi.server.ActiveOrRecent(30 * time.Second)
	}
	return n
}

// reapiWorkspaceEnv returns environment variables pointing Chromium siso,
// Bazel, and Buck2 at the guest's loopback REAPI v2 endpoint (bridged over
// virtio-vsock to this host worker).
func (e *Engine) reapiWorkspaceEnv(project string) []string {
	if e.reapi == nil {
		return nil
	}
	inst := cmp.Or(project, "default")
	addr := reapi.DefaultGuestAddr
	return []string{
		"HOTBED_REAPI_ADDRESS=" + addr,
		"HOTBED_REAPI_INSTANCE=" + inst,
		"HOTBED_BAZELRC=" + guestd.DefaultREAPIBazelrcPath,
		"SISO_REAPI_ADDRESS=" + addr,
		"SISO_REAPI_INSTANCE=" + inst,
		"SISO_REAPI_INSECURE=true",
		"RBE_service=" + addr,
		"RBE_instance=" + inst,
		"RBE_service_no_security=true",
		"RBE_use_application_default_credentials=false",
	}
}
