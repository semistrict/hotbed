package vm

import (
	"context"
	"errors"
	"time"
)

// A VMM runs hotbed's VMs, one each: machined's machines on both Linux
// (Firecracker) and macOS (libmachine/HVF). The Manager does the rest the
// same over any VMM: which VMs run, their guestd's health, how they stop,
// their git-auth bridges, and taking them back after a worker restart. A VM
// is named by its unit (hotbed-vm-<id>) to its VMM.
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
	// List names the unit of every VM the VMM runs (slice is ignored by machined).
	List(ctx context.Context, slice string) ([]string, error)
	// Adopt takes back what m's VM, which outlived the last worker, holds.
	Adopt(m Machine, b Booted)
	// Free releases what Boot took beyond the VM itself (memory cell, bench
	// cgroup leaf) once m's VM is gone: b is zero if its boot never recorded it.
	Free(ctx context.Context, m Machine, b Booted)
	// Sweep releases what VMs no longer running hold, all but live's.
	Sweep(ctx context.Context, live map[string]bool)
}

// A VCPUPinner pins a VM's vCPUs to host CPUs, as a measurement's VM needs
// (LaunchSpec.BenchCPUs): Linux machined (Firecracker) supports it via
// Machine.Pid; macOS machined (HVF) does not.
type VCPUPinner interface {
	// CanPinVCPUs reports whether this VMM can pin vCPUs on the current host.
	CanPinVCPUs() bool
	// PinVCPUs places unit's VM into benchSlice (with swap disabled) and pins
	// vCPU i to host CPU cpus[i], one for each of its vCPUs, which run already.
	PinVCPUs(ctx context.Context, unit, benchSlice string, cpus []int) error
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
	// MemoryCell is the standalone ephemeral cladefs memory cell ID
	// ("<tenant>/<cell>") backing guest RAM when the worker manages the
	// memory cell for live migration; empty when machined manages it internally.
	MemoryCell string
	// MemoryBackendSock is the per-VM cladefsd ServeMemory Unix socket path
	// when the worker passes memory_backend_socket to machined; Free wakes and
	// removes it before deleting MemoryCell.
	MemoryBackendSock string
	// VCPUs and MemMiB are the size it booted at.
	VCPUs  int
	MemMiB int
	// CPUTemplate is the CPU template metadata recorded at boot.
	CPUTemplate string
}

// PersistedMemory describes a guest memory cell version captured by
// SnapshotMachine when persisting through cladefsd's ServeMemory backend.
type PersistedMemory struct {
	Tenant    uint64 `json:"tenant"`
	Cell      uint64 `json:"cell"`
	Version   uint64 `json:"version"`
	Committed uint64 `json:"committed,omitempty"`
	Ephemeral bool   `json:"ephemeral"`
	Error     string `json:"error,omitempty"`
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
	DisableNet    bool
}

// LiveMigrator is an optional VMM capability supporting live VM migration via
// machined's snapshot/restore RPCs and cladefs shared-bucket cells.
type LiveMigrator interface {
	SupportsLiveMigration(cfg Config) bool
	PromoteMemoryCell(ctx context.Context, cellID string, token uint64) error
	SyncMemoryCell(ctx context.Context, cellID string) error
	PreCopySnapshot(ctx context.Context, m Machine, b Booted) (PersistedMemory, error)
	FreezeForMigration(ctx context.Context, m Machine, b Booted) (FrozenVMState, error)
	AbortFrozenMigration(ctx context.Context, m Machine, b Booted) error
	RestoreMigrated(ctx context.Context, m Machine, spec RestoreSpec, cfg Config) (Booted, error)
}

// MemoryCellStore creates, serves, and deletes standalone ephemeral cladefs
// memory cells (CELL_KIND_MEMORY) for VMs using machined's memory_backend_socket.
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
