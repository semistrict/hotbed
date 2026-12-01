package vm

import (
	"context"
	"errors"
	"time"
)

// A VMM runs hotbed's VMs, one each: Firecracker processes under systemd on
// Linux (NewManager's default), machined's machines on macOS (Machined). The
// Manager does the rest the same over either: which VMs run, their guestd's
// health, how they stop, their git-auth bridges, and taking them back after a
// worker restart. A VM is named by its unit (hotbed-vm-<id>) to its VMM.
type VMM interface {
	// Boot starts m's VM as spec and cfg say, returning once it runs (its
	// guest booting) with what it took. On error nothing of it runs.
	Boot(ctx context.Context, m Machine, spec LaunchSpec, cfg Config) (Booted, error)
	// Stop stops unit's VM; it is no error if there is none.
	Stop(ctx context.Context, unit string) error
	// Kill stops unit's VM at once, if Stop left it running; ErrNoKill if the
	// VMM has no stronger way than Stop.
	Kill(ctx context.Context, unit string) error
	// Status is unit's VM's, zero (not Loaded) if there is none.
	Status(ctx context.Context, unit string) (ProcessStatus, error)
	// List names the unit of every VM the VMM runs in slice (Firecracker's
	// systemd slice; machined has none).
	List(ctx context.Context, slice string) ([]string, error)
	// Adopt takes back what m's VM, which outlived the last worker, holds.
	Adopt(m Machine, b Booted)
	// Free releases what Boot took beyond the VM itself (a TAP) once m's VM
	// is gone: b is zero if its boot never recorded it.
	Free(ctx context.Context, m Machine, b Booted)
	// Sweep releases what VMs no longer running hold, all but live's.
	Sweep(ctx context.Context, live map[string]bool)
}

// A VCPUPinner pins a VM's vCPUs to host CPUs, as a measurement's VM needs
// (LaunchSpec.BenchCPUs): Firecracker's VMM does; machined's, on a Mac,
// which takes no measurements, does not.
type VCPUPinner interface {
	// PinVCPUs pins unit's VM's vCPU i to host CPU cpus[i], one for each of
	// its vCPUs, which run already.
	PinVCPUs(ctx context.Context, unit string, cpus []int) error
}

// ErrNoKill is a VMM's Kill when it has no stronger way to stop a VM than
// Stop.
var ErrNoKill = errors.New("vmm: no kill beyond stop")

// Machine is one VM as the Manager names it to its VMM.
type Machine struct {
	ID   string
	Unit string // hotbed-vm-<ID>
	// Dir is its own directory, the Manager's (meta.json) and the VMM's.
	Dir string
	// ConsoleLog is the file its console's output goes to.
	ConsoleLog string
	// CID is its guest's vsock context ID.
	CID uint32
}

// Booted is what a VM's boot took, kept in its meta.json for the worker that
// takes it back.
type Booted struct {
	// VsockUDS is the Unix socket its guest's vsock is reached through, in
	// Firecracker's protocol (guestd.FirecrackerVsockDialer): guest ports
	// it connects to are "<VsockUDS>_<port>".
	VsockUDS string
	// APISock is Firecracker's HTTP-over-UDS control API socket (for live
	// migration pause/snapshot/release/resume); empty under machined.
	APISock string
	// Net is its TAP (Firecracker): zero when the VMM gives it none.
	Net NetAlloc
	// ToolsDiskPath is the read-only disk or initramfs it boots hotbed-guestd
	// from (Firecracker).
	ToolsDiskPath string
	// FirecrackerLog is Firecracker's own log, kept with its console's
	// when it crashes.
	FirecrackerLog string
	// MemoryCell is the standalone ephemeral cladefs memory cell ID
	// ("<tenant>/<cell>") backing guest RAM on Firecracker builds that
	// require memory-cell (cladefs-78575dda+); empty when unused.
	MemoryCell string
	// MemoryBackendSock is the per-VM cladefsd ServeMemory Unix socket path
	// when using Firecracker's Mappings memory-backend; Free wakes and removes
	// it before deleting MemoryCell so an early Firecracker exit before
	// connecting does not leave ServeMemory holding the cell busy.
	MemoryBackendSock string
	// VCPUs and MemMiB are the size it booted at.
	VCPUs  int
	MemMiB int
	// CPUTemplate is the static Firecracker CPU template applied at boot.
	CPUTemplate string
}

// FrozenVMState is the state captured by LiveMigrator.FreezeForMigration while
// the source VM remains paused for abort-safe live migration.
type FrozenVMState struct {
	VMStateBytes []byte
	Memory       PersistedMemory
}

// RestoreSpec describes a live-migrated VM to restore on a target node.
type RestoreSpec struct {
	ID            string
	CellHostPath  string // taken TENANT/CELL disk cell on the target node
	CladefsVMSock string
	VMStateBytes  []byte
	MemTenant     uint64
	MemCell       uint64
	MemVersion    uint64
	VCPUs         int
	MemMiB        int
	CPUTemplate   string
	PreferredNet  NetAlloc
	DisableNet    bool
}

// LiveMigrator is an optional VMM capability supporting live VM migration via
// cladefs shared-bucket memory and disk cells (Firecracker implements it;
// machined will implement it once machined exposes snapshot/restore RPCs).
type LiveMigrator interface {
	SupportsLiveMigration(cfg Config) bool
	PreCopySnapshot(ctx context.Context, m Machine, b Booted) (PersistedMemory, error)
	FreezeForMigration(ctx context.Context, m Machine, b Booted) (FrozenVMState, error)
	AbortFrozenMigration(ctx context.Context, m Machine, b Booted) error
	RestoreMigrated(ctx context.Context, m Machine, spec RestoreSpec, cfg Config) (Booted, error)
}

// MemoryCellStore creates, serves, and deletes standalone ephemeral cladefs
// memory cells (CELL_KIND_MEMORY) for Firecracker VMs. On Firecracker builds
// with the Mappings backend (cladefs-78575dda+), each VM serves its ephemeral
// memory cell via ServeMemoryCell over a per-VM Unix socket passed in vm.json's
// "memory-backend" block (avoiding the UFFD fault storm and 64 GiB MAX_WINDOW
// cap of legacy "memory-cell"), and deletes the cell once the VM stops or is
// reaped.
type MemoryCellStore interface {
	CreateMemoryCell(ctx context.Context, memBytes uint64) (cellID string, err error)
	ServeMemoryCell(ctx context.Context, cellID, socketPath string, connectDeadline time.Duration) error
	DeleteMemoryCell(ctx context.Context, cellID string) error
}

// MemoryCellMigrator extends MemoryCellStore with bucket promotion, sync, and
// version forking for cross-node live VM migration.
type MemoryCellMigrator interface {
	MemoryCellStore
	PromoteMemoryCell(ctx context.Context, cellID string, token uint64) error
	SyncMemoryCell(ctx context.Context, cellID string) error
	ForkMemoryVersion(ctx context.Context, tenant, cell, version uint64) (cellID string, err error)
}
