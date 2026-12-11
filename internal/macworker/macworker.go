// Package macworker runs a Mac's hotbed worker: the worker itself (hotbed
// serve), natively, as the Mac's user, and machined, whose machines are its
// VMs, one per workspace, backed by CladeFS.app's single shared cladefsd
// service (~/.cladefs/cladefsd.sock). hotbed's daemon supervises both
// (Supervisor); hotbed worker init makes the worker's state (setup).
package macworker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/semistrict/hotbed/internal/cladefsconf"
	"github.com/semistrict/hotbed/internal/statedir"
)

// Paths are where a Mac's worker keeps what it keeps, under hotbed's base
// directory (~/.hotbed), plus the CladeFS.app directory (~/.cladefs) whose
// single cladefsd daemon and cache the worker shares.
type Paths struct {
	Base string
	// Worker is the worker's state directory (hotbed serve's).
	Worker string
	// Machined holds machined: its binaries (bin/<release>/), its API
	// socket, its state (its machines' vsock sockets) and its log.
	Machined string
	// Socket is machined's API socket (Machined service).
	Socket string
	// Cladefs is the legacy directory where older daemons kept an embedded
	// cladefsd's configuration, secrets, and duplicate part cache; removed
	// once machined runs against CladeFS.app.
	Cladefs string
	// CladefsApp is CladeFS.app's canonical configuration and cache directory
	// (default ~/.cladefs), containing cladefsd.sock, cladefsd.toml, and
	// secrets/{cladefsd.env,master-key}.
	CladefsApp string
	// WorkerSocket is where the worker serves its API for clients on this
	// Mac (statedir.WorkerConfig.Socket).
	WorkerSocket string
	// State is machined's --state: short, as its vsock sockets go below it.
	State string
	// Images is machined's --images: the worker's artifacts directory, where
	// the controller's kernels download to, and where the worker makes the
	// initramfses hotbed-guestd boots from.
	Images string
	// Stopped, when there, says the worker is to stay stopped (hotbed
	// worker stop), across the daemon's restarts.
	Stopped string
	// Status is the Supervisor's account of the worker, for hotbed worker
	// status.
	Status string
	// Logs holds machined's and the worker's logs.
	Logs string
}

func defaultCladefsAppDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".cladefs")
}

// NewPaths are the paths of the worker under base.
func NewPaths(base string) Paths {
	m := filepath.Join(base, "machined")
	w := filepath.Join(base, "worker")
	return Paths{
		Base:         base,
		Worker:       w,
		Machined:     m,
		Socket:       filepath.Join(m, "machined.sock"),
		Cladefs:      filepath.Join(m, "cladefs"),
		CladefsApp:   defaultCladefsAppDir(),
		WorkerSocket: filepath.Join(w, "worker.sock"),
		State:        filepath.Join(m, "state"),
		Images:       filepath.Join(w, "artifacts"),
		Stopped:      filepath.Join(base, "worker-stopped"),
		Status:       filepath.Join(base, "worker-status.json"),
		Logs:         filepath.Join(base, "logs"),
	}
}

func (p Paths) cladefsAppSocket() string {
	if p.CladefsApp == "" {
		return ""
	}
	return filepath.Join(p.CladefsApp, "cladefsd.sock")
}

func (p Paths) cladefsAppConfig() string {
	if p.CladefsApp == "" {
		return ""
	}
	return filepath.Join(p.CladefsApp, "cladefsd.toml")
}

func (p Paths) cladefsAppEnv() string {
	if p.CladefsApp == "" {
		return ""
	}
	return filepath.Join(p.CladefsApp, "secrets", "cladefsd.env")
}

func (p Paths) cladefsAppMasterKey() string {
	if p.CladefsApp == "" {
		return ""
	}
	return filepath.Join(p.CladefsApp, "secrets", "master-key")
}

// cladefsAppSecrets returns the Files pointing at CladeFS.app's secrets and
// cladefsd.toml so the worker reports HeartbeatRequest.cladefs_store.
func (p Paths) cladefsAppSecrets(masterKeyFile string) cladefsconf.Files {
	if masterKeyFile == "" {
		masterKeyFile = p.cladefsAppMasterKey()
	}
	return cladefsconf.Files{
		Env:       p.cladefsAppEnv(),
		MasterKey: masterKeyFile,
		Config:    p.cladefsAppConfig(),
	}
}

// ownBucket is where a machined started without --cladefs-config or
// --cladefs-socket, as an older daemon started it, keeps its cladefs daemon's
// disk and bucket of its own (machined's Config::default_cladefs:
// <state>/cladefs).
func (p Paths) ownBucket() string { return filepath.Join(p.State, "cladefs") }

// Configured reports whether p holds a worker's state: hotbed worker init
// made it.
func (p Paths) Configured() bool {
	cfg, err := statedir.Load(p.Worker)
	return err == nil && cfg.Worker != nil
}

// VMConfig is the worker's VM config: every workspace a VM of machined's,
// whose cells are served by CladeFS.app's single cladefsd service in bucket
// ("" before machined first started: the daemon gives it as it starts the
// worker).
func (p Paths) VMConfig(bucket string) *statedir.VMConfig {
	return p.vmConfig(bucket, nil)
}

func (p Paths) vmConfig(bucket string, secrets *cladefsconf.Files) *statedir.VMConfig {
	vm := &statedir.VMConfig{
		Enabled:            true,
		Default:            true,
		CladefsControlSock: p.cladefsAppSocket(),
		MachinedSock:       p.Socket,
		MachinedImages:     p.Images,
		MachinedBucket:     bucket,
	}
	if bucket != "" {
		if secrets != nil {
			f := *secrets
			vm.MachinedSecrets = &f
		} else if p.CladefsApp != "" {
			f := p.cladefsAppSecrets("")
			vm.MachinedSecrets = &f
		}
	}
	return vm
}

// ensureConfig gives the worker's config what a Mac's worker runs with
// (VMConfig's machined and CladeFS.app sockets, bucket, secrets, and machined's
// paired guest kernel when known), as hotbed worker init writes it: a worker
// joined by an older build gets them as the daemon starts it.
func (p Paths) ensureConfig(bucket, kernelPath string, secrets *cladefsconf.Files) error {
	cfg, err := statedir.Load(p.Worker)
	if err != nil {
		return err
	}
	w := cfg.Worker
	if w == nil {
		return fmt.Errorf("%s holds no worker", p.Worker)
	}
	want := p.vmConfig(bucket, secrets)
	if kernelPath != "" {
		want.KernelPath = kernelPath
	}
	changed := w.Socket != p.WorkerSocket
	w.Socket = p.WorkerSocket
	if w.VM == nil {
		w.VM, changed = want, true
	} else {
		if w.VM.CladefsControlSock != want.CladefsControlSock || w.VM.MachinedSock != want.MachinedSock ||
			w.VM.MachinedImages != want.MachinedImages || w.VM.MachinedBucket != want.MachinedBucket ||
			!reflect.DeepEqual(w.VM.MachinedSecrets, want.MachinedSecrets) || !w.VM.Enabled {
			w.VM.Enabled, w.VM.CladefsControlSock, w.VM.MachinedSock, w.VM.MachinedImages, w.VM.MachinedBucket, w.VM.MachinedSecrets, changed =
				true, want.CladefsControlSock, want.MachinedSock, want.MachinedImages, want.MachinedBucket, want.MachinedSecrets, true
		}
		if kernelPath != "" && w.VM.KernelPath != kernelPath {
			w.VM.KernelPath, changed = kernelPath, true
		}
	}
	if !changed {
		return nil
	}
	return statedir.Rewrite(p.Worker, cfg)
}

// State is how the worker stands, as the daemon's menubar and hotbed worker
// status show it.
type State struct {
	Configured bool `json:"configured"`
	// Autostart: the daemon starts it whenever it runs, unless it was
	// stopped (hotbed worker stop).
	Autostart bool `json:"autostart"`
	// State is "unconfigured", "stopped", "waiting", "starting", "running",
	// "stopping" or "error". "waiting" means the worker is configured and
	// enabled, waiting for CladeFS.app's cladefsd service to be installed,
	// configured, and running.
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	// MachinedPID and WorkerPID are their processes', while they run.
	MachinedPID int `json:"machinedPid,omitempty"`
	WorkerPID   int `json:"workerPid,omitempty"`
	// Release is the machined release it runs.
	Release   string    `json:"release,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Stop has the daemon stop the worker and machined, and keep them stopped
// until Start.
func (p Paths) Stop() error {
	if err := os.MkdirAll(filepath.Dir(p.Stopped), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p.Stopped, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// Start has the daemon start the worker again, after Stop.
func (p Paths) Start() error {
	if err := os.Remove(p.Stopped); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// stopped reports whether Stop holds the worker stopped.
func (p Paths) stopped() bool {
	_, err := os.Stat(p.Stopped)
	return err == nil
}

// ReadState is the Supervisor's last account of the worker, or an
// unconfigured or stopped one if there is none: no daemon has run it.
func (p Paths) ReadState() State {
	var st State
	b, err := os.ReadFile(p.Status)
	if err == nil && json.Unmarshal(b, &st) == nil {
		return st
	}
	if !p.Configured() {
		return State{State: "unconfigured"}
	}
	return State{Configured: true, Autostart: !p.stopped(), State: "stopped", Detail: "hotbed's daemon is not running it (hotbed daemon install)"}
}

func (p Paths) writeState(st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.Status + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p.Status); err != nil {
		return fmt.Errorf("write %s: %w", p.Status, err)
	}
	return nil
}
