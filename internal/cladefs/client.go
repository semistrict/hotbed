// Package cladefs wraps cladefsd's gRPC control API (cladefs.cladefsd.v1) for
// hotbed workers managing shared-bucket Fxfs cells (base images, project bases,
// and per-workspace forks).
package cladefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	casv1 "github.com/semistrict/cladefs/go/cas/v1"
	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/storage"
)

const (
	DefaultControlSock   = "/run/cladefsd/control.sock"
	DefaultVMSock        = "/run/cladefsd/vm.sock"
	DefaultCapacityBytes = 32 << 30 // 32 GiB sparse Fxfs disk per workspace
)

// Config configures a Store connected to a host's cladefsd instance.
type Config struct {
	ControlSock string   // cladefsd gRPC control Unix socket (default /run/cladefsd/control.sock)
	VMSock      string   // fallback VM socket when TenantID == 0 (default /run/cladefsd/vm.sock)
	CellRoot    string   // optional host directory (or colon-separated directories) for staging input tars readable by cladefsd
	CellRoots   []string // optional additional staging directories merged with CellRoot
	TenantID    uint64   // optional tenant ID; when >0, Store calls Grant to get an isolated tenant VM socket
	VMUID       uint32   // optional UID to own granted tenant socket
	VMGID       uint32   // optional GID to own granted tenant socket
	DefaultCap  uint64   // default cell capacity in bytes (default 32 GiB)
}

// parseCellRoots splits colon-separated CellRoot entries and merges CellRoots,
// resolving each to an absolute path and deduplicating while preserving order.
func parseCellRoots(cellRoot string, extra []string) ([]string, error) {
	var raw []string
	if cellRoot != "" {
		raw = append(raw, filepath.SplitList(cellRoot)...)
	}
	raw = append(raw, extra...)
	seen := make(map[string]struct{}, len(raw))
	roots := make([]string, 0, len(raw))
	for _, r := range raw {
		if r == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			return nil, fmt.Errorf("cladefs: resolve CellRoot %q: %w", r, err)
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}
		roots = append(roots, abs)
	}
	return roots, nil
}

// Normalized returns a copy of c with defaults applied.
func (c Config) Normalized() Config {
	if c.ControlSock == "" {
		c.ControlSock = DefaultControlSock
	}
	if c.VMSock == "" {
		c.VMSock = DefaultVMSock
	}
	if c.DefaultCap == 0 {
		c.DefaultCap = DefaultCapacityBytes
	}
	return c
}

// CellRef identifies a cladefs cell (and optionally a specific uploaded version
// that can be forked on any host sharing the bucket).
type CellRef struct {
	RelPath  string `json:"relPath,omitempty"`
	HostPath string `json:"hostPath,omitempty"` // canonical TENANT/CELL identifier passed to Firecracker VM socket OPEN
	Tenant   uint64 `json:"tenant"`
	Cell     uint64 `json:"cell"`
	Version  uint64 `json:"version,omitempty"`
}

// CellID returns the canonical TENANT/CELL base32 identifier for ref.
func (r CellRef) CellID() string {
	if r.HostPath != "" {
		return r.HostPath
	}
	if r.Cell == 0 {
		return ""
	}
	return FormatCellID(r.Tenant, r.Cell)
}

// Store manages hotbed cells through cladefsd's (tenant, cell) control API
// and optionally exposes cladefsd's Packed CAS service (cladefs.cas.v1) on the
// same control socket.
type Store struct {
	cfg       Config
	roots     []string
	api       cladefsdv1.CladefsdClient
	cas       casv1.CasClient
	health    healthpb.HealthClient
	closer    io.Closer
	casCloser io.Closer
	vmSock    string
	nextRoot  atomic.Uint64
}

// Open connects to cladefsd at cfg.ControlSock, checks health, ensures any
// configured staging CellRoots exist, and grants a tenant VM socket if cfg.TenantID > 0.
func Open(ctx context.Context, cfg Config, dialOpts ...grpc.DialOption) (*Store, error) {
	cfg = cfg.Normalized()
	roots, err := parseCellRoots(cfg.CellRoot, cfg.CellRoots)
	if err != nil {
		return nil, err
	}
	cfg.CellRoot = ""
	cfg.CellRoots = roots
	for _, root := range roots {
		if err := ensureCellRoot(root); err != nil {
			return nil, fmt.Errorf("cladefs: create CellRoot %s: %w", root, err)
		}
	}
	client, err := cladefsdv1.NewClient(cfg.ControlSock, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("cladefs: connect %s: %w", cfg.ControlSock, err)
	}
	s, err := NewStore(ctx, cfg, client.CladefsdClient, client.Health, client)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	casDial := func(dctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dctx, "unix", cfg.ControlSock)
	}
	casOpts := append([]grpc.DialOption{
		grpc.WithContextDialer(casDial),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(cladefsdv1.MaxMessageBytes),
			grpc.MaxCallSendMsgSize(cladefsdv1.MaxMessageBytes),
		),
	}, dialOpts...)
	if casConn, cerr := grpc.NewClient("passthrough:///cladefsd-cas", casOpts...); cerr == nil {
		s.cas = casv1.NewCasClient(casConn)
		s.casCloser = casConn
	}
	return s, nil
}

// NewStore builds a Store over an already-constructed CladefsdClient (used by
// Open and unit tests).
func NewStore(ctx context.Context, cfg Config, api cladefsdv1.CladefsdClient, health healthpb.HealthClient, closer io.Closer) (*Store, error) {
	cfg = cfg.Normalized()
	roots, err := parseCellRoots(cfg.CellRoot, cfg.CellRoots)
	if err != nil {
		return nil, err
	}
	if len(roots) > 0 {
		cfg.CellRoot = roots[0]
	} else {
		cfg.CellRoot = ""
	}
	cfg.CellRoots = roots
	if api == nil {
		return nil, errors.New("cladefs: CladefsdClient is required")
	}
	if health != nil {
		resp, err := health.Check(ctx, &healthpb.HealthCheckRequest{})
		if err != nil {
			return nil, fmt.Errorf("cladefs: health check failed: %w", err)
		}
		if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			return nil, fmt.Errorf("cladefs: daemon not serving (status=%s)", resp.GetStatus())
		}
	}
	vmSock := cfg.VMSock
	if cfg.TenantID > 0 {
		req := &cladefsdv1.GrantRequest{
			Tenant: cfg.TenantID,
		}
		if cfg.VMUID > 0 {
			u := cfg.VMUID
			req.Uid = &u
		}
		if cfg.VMGID > 0 {
			g := cfg.VMGID
			req.Gid = &g
		}
		resp, err := api.Grant(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("cladefs: grant tenant %d: %w", cfg.TenantID, err)
		}
		if resp.GetSocket() == "" {
			return nil, fmt.Errorf("cladefs: grant tenant %d returned empty socket", cfg.TenantID)
		}
		vmSock = resp.GetSocket()
	}
	return &Store{
		cfg:    cfg,
		roots:  roots,
		api:    api,
		health: health,
		closer: closer,
		vmSock: vmSock,
	}, nil
}

// Close closes the underlying gRPC connections.
func (s *Store) Close() error {
	var firstErr error
	if s.casCloser != nil {
		if err := s.casCloser.Close(); err != nil {
			firstErr = err
		}
	}
	if s.closer != nil {
		if err := s.closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// CasClient returns the cladefs.cas.v1 gRPC client connected to this daemon's
// control socket, or nil when constructed without a CAS connection.
func (s *Store) CasClient() casv1.CasClient {
	if s == nil {
		return nil
	}
	return s.cas
}

// VMSock returns the VM socket path Firecracker should connect to.
func (s *Store) VMSock() string { return s.vmSock }

// CellRoot returns the primary host staging directory (or empty if unset).
func (s *Store) CellRoot() string {
	if len(s.roots) == 0 {
		return ""
	}
	return s.roots[0]
}

// CellRoots returns all configured host staging directories.
func (s *Store) CellRoots() []string {
	out := make([]string, len(s.roots))
	copy(out, s.roots)
	return out
}

// TenantID returns the configured tenant ID (0 for default tenant).
func (s *Store) TenantID() uint64 { return s.cfg.TenantID }

// PickRoot selects the staging root with the most available space (breaking
// near-ties via round-robin) for temporary staging files such as guest base tars.
func (s *Store) PickRoot() string {
	if len(s.roots) == 0 {
		return os.TempDir()
	}
	if len(s.roots) == 1 {
		return s.roots[0]
	}
	type candidate struct {
		root  string
		avail uint64
	}
	cands := make([]candidate, len(s.roots))
	var maxAvail uint64
	for i, root := range s.roots {
		var st syscall.Statfs_t
		var avail uint64
		if err := syscall.Statfs(root, &st); err == nil {
			avail = uint64(st.Bavail) * uint64(st.Bsize)
		}
		cands[i] = candidate{root: root, avail: avail}
		if avail > maxAvail {
			maxAvail = avail
		}
	}
	threshold := maxAvail - maxAvail/50
	var top []string
	for _, c := range cands {
		if c.avail >= threshold {
			top = append(top, c.root)
		}
	}
	if len(top) == 0 {
		return s.roots[0]
	}
	idx := (s.nextRoot.Add(1) - 1) % uint64(len(top))
	return top[idx]
}

func (s *Store) capacityOrDefault(capBytes uint64) uint64 {
	if capBytes > 0 {
		return capBytes
	}
	return s.cfg.DefaultCap
}

// ensureCellRoot creates root and, when running as root beneath a non-root
// ancestor directory, aligns ownership of newly created directories to that
// ancestor so cladefsd can read staging files placed beneath it.
func ensureCellRoot(root string) error {
	ancestor := root
	for {
		if _, err := os.Stat(ancestor); err == nil {
			break
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			break
		}
		ancestor = parent
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if os.Geteuid() != 0 || ancestor == root {
		return nil
	}
	ancFi, err := os.Stat(ancestor)
	if err != nil {
		return nil
	}
	st, ok := ancFi.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid == 0 && st.Gid == 0) {
		return nil
	}
	for cur := root; cur != ancestor && strings.HasPrefix(cur, ancestor+string(filepath.Separator)); cur = filepath.Dir(cur) {
		_ = os.Chown(cur, int(st.Uid), int(st.Gid))
	}
	return nil
}

// Base32ID formats a cladefs u64 tenant/cell ID as 13-character zero-padded
// lowercase Crockford base32, matching cladefs's base32_id::Padded layout.
func Base32ID(id uint64) string {
	const digits = "0123456789abcdefghjkmnpqrstvwxyz"
	var out [13]byte
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = digits[id%32]
		id /= 32
	}
	return string(out[:])
}

// FormatCellID formats (tenant, cell) as the TENANT/CELL Crockford base32
// identifier accepted by cladefsd's VM socket OPEN when managed disks are active.
func FormatCellID(tenant, cell uint64) string {
	return Base32ID(tenant) + "/" + Base32ID(cell)
}

func parseBase32ID(s string) (uint64, bool) {
	if s == "" || len(s) > 13 {
		return 0, false
	}
	var val uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case c >= 'a' && c <= 'h':
			d = uint64(c-'a') + 10
		case c >= 'j' && c <= 'k':
			d = uint64(c-'j') + 18
		case c >= 'm' && c <= 'n':
			d = uint64(c-'m') + 20
		case c >= 'p' && c <= 't':
			d = uint64(c-'p') + 22
		case c >= 'v' && c <= 'z':
			d = uint64(c-'v') + 27
		default:
			return 0, false
		}
		if val > (^(uint64(0))-d)/32 {
			return 0, false
		}
		val = val*32 + d
	}
	return val, true
}

// ParseCellID parses a cladefs TENANT/CELL Crockford base32 cell identifier.
func ParseCellID(s string) (tenant, cell uint64, ok bool) {
	tStr, cStr, found := strings.Cut(s, "/")
	if !found || strings.Contains(cStr, "/") {
		return 0, 0, false
	}
	t, ok1 := parseBase32ID(tStr)
	c, ok2 := parseBase32ID(cStr)
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return t, c, true
}

func uploadIntervalMsPtr(d time.Duration) *uint64 {
	if d <= 0 {
		return nil
	}
	ms := uint64(d / time.Millisecond)
	if ms == 0 {
		ms = 1
	}
	return &ms
}

// CapacityOrDefault returns capBytes if non-zero, else this store's configured
// default cell capacity.
func (s *Store) CapacityOrDefault(capBytes uint64) uint64 {
	return s.capacityOrDefault(capBytes)
}

// ImportImage imports an OCI layout or tar archive at imagePath into a new
// cladefsd-managed XFS disk cell, creates a version, and syncs it to the shared
// bucket.
func (s *Store) ImportImage(ctx context.Context, imagePath string, capBytes uint64) (CellRef, error) {
	return s.importImageWithFS(ctx, imagePath, capBytes, cladefsdv1.ImportFilesystem_IMPORT_FILESYSTEM_XFS)
}

// ImportRawImage imports a pre-formatted sparse raw disk image (for example an
// XFS image populated by the caller as root) into a new cladefsd-managed disk
// cell, creates a version, and syncs it to the shared bucket.
func (s *Store) ImportRawImage(ctx context.Context, imagePath string, capBytes uint64) (CellRef, error) {
	return s.importImageWithFS(ctx, imagePath, capBytes, cladefsdv1.ImportFilesystem_IMPORT_FILESYSTEM_RAW)
}

func (s *Store) importImageWithFS(ctx context.Context, imagePath string, capBytes uint64, fs cladefsdv1.ImportFilesystem) (CellRef, error) {
	imp, err := s.api.ImportImage(ctx, &cladefsdv1.ImportImageRequest{
		Capacity:   s.capacityOrDefault(capBytes),
		Image:      imagePath,
		Tenant:     s.cfg.TenantID,
		Filesystem: fs,
	})
	if err != nil {
		return CellRef{}, mapErr("import image "+imagePath, err)
	}
	ver, err := s.MakeVersionAndSync(ctx, imp.GetTenant(), imp.GetCell(), 0)
	if err != nil {
		return CellRef{}, err
	}
	return CellRef{
		HostPath: FormatCellID(imp.GetTenant(), imp.GetCell()),
		Tenant:   imp.GetTenant(),
		Cell:     imp.GetCell(),
		Version:  ver,
	}, nil
}

// CreateCell creates a new empty disk cell. When uploadInterval > 0, cladefsd
// uses it as the per-cell background upload interval (question 534).
func (s *Store) CreateCell(ctx context.Context, capBytes uint64, token *uint64, uploadInterval time.Duration) (CellRef, error) {
	resp, err := s.api.CreateCell(ctx, &cladefsdv1.CreateCellRequest{
		Capacity:         s.capacityOrDefault(capBytes),
		Token:            token,
		Tenant:           s.cfg.TenantID,
		Kind:             cladefsdv1.CellKind_CELL_KIND_DISK,
		UploadIntervalMs: uploadIntervalMsPtr(uploadInterval),
	})
	if err != nil {
		return CellRef{}, mapErr("create cell", err)
	}
	return CellRef{
		HostPath: FormatCellID(resp.GetTenant(), resp.GetCell()),
		Tenant:   resp.GetTenant(),
		Cell:     resp.GetCell(),
	}, nil
}

// MemoryCellCapacity matches cladefs_core::memory::memory_capacity(size):
// the cell capacity needed for a guest memory image of memBytes plus B-tree
// metadata and compaction headroom.
func MemoryCellCapacity(memBytes uint64) uint64 {
	return memBytes + memBytes/128 + memBytes/512 + (64 << 20)
}

// CreateEphemeralMemoryCell creates a standalone (parentless) host-local
// ephemeral memory cell (CELL_KIND_MEMORY) for a freshly booted Firecracker VM.
// The cell never uploads to the bucket; callers must DeleteCell once the VM exits.
func (s *Store) CreateEphemeralMemoryCell(ctx context.Context, memBytes uint64) (CellRef, error) {
	resp, err := s.api.CreateCell(ctx, &cladefsdv1.CreateCellRequest{
		Capacity:  MemoryCellCapacity(memBytes),
		Tenant:    s.cfg.TenantID,
		Kind:      cladefsdv1.CellKind_CELL_KIND_MEMORY,
		Ephemeral: true,
	})
	if err != nil {
		return CellRef{}, mapErr("create ephemeral memory cell", err)
	}
	return CellRef{
		HostPath: FormatCellID(resp.GetTenant(), resp.GetCell()),
		Tenant:   resp.GetTenant(),
		Cell:     resp.GetCell(),
	}, nil
}

// ServeMemory asks cladefsd to serve memory cell (tenant, cell) as
// Firecracker's Mappings memory backend on socketPath (cladefs board 14698),
// returning once cladefsd is listening on socketPath. For a freshly created
// empty ephemeral memory cell, all guest RAM pages are mapped as ordinary
// kernel anonymous memory (zero UFFD fault storm and no 64 GiB MAX_WINDOW cap).
func (s *Store) ServeMemory(ctx context.Context, tenant, cell uint64, socketPath string, connectDeadline time.Duration) error {
	if cell == 0 {
		return errors.New("cladefs: ServeMemory requires non-zero cell")
	}
	if socketPath == "" {
		return errors.New("cladefs: ServeMemory requires non-empty socketPath")
	}
	req := &cladefsdv1.ServeMemoryRequest{
		Tenant: tenant,
		Cell:   cell,
		Socket: socketPath,
	}
	if connectDeadline > 0 {
		req.ConnectDeadlineMs = uint64(max(connectDeadline.Milliseconds(), 1))
	}
	if s.cfg.VMUID > 0 {
		u := s.cfg.VMUID
		req.Uid = &u
	}
	if s.cfg.VMGID > 0 {
		g := s.cfg.VMGID
		req.Gid = &g
	}
	if _, err := s.api.ServeMemory(ctx, req); err != nil {
		return mapErr(fmt.Sprintf("serve memory cell %d/%d at %s", tenant, cell, socketPath), err)
	}
	return nil
}

// TakeCell opens an existing bucket-backed cell (tenant, cellID) on this host
// with fencing token, for cross-node workspace moves or base-build upload tuning.
func (s *Store) TakeCell(ctx context.Context, tenant, cellID, capBytes uint64, token *uint64, uploadInterval time.Duration) (CellRef, error) {
	return s.takeCellWithKind(ctx, tenant, cellID, capBytes, token, uploadInterval, cladefsdv1.CellKind_CELL_KIND_DISK)
}

func (s *Store) takeCellWithKind(ctx context.Context, tenant, cellID, capBytes uint64, token *uint64, uploadInterval time.Duration, kind cladefsdv1.CellKind) (CellRef, error) {
	if cellID == 0 {
		return CellRef{}, errors.New("cladefs: TakeCell requires non-zero cellID")
	}
	resp, err := s.api.CreateCell(ctx, &cladefsdv1.CreateCellRequest{
		Capacity:         s.capacityOrDefault(capBytes),
		Token:            token,
		Tenant:           tenant,
		Cell:             cellID,
		Kind:             kind,
		UploadIntervalMs: uploadIntervalMsPtr(uploadInterval),
	})
	if err != nil {
		return CellRef{}, mapErr(fmt.Sprintf("take cell %d/%d", tenant, cellID), err)
	}
	return CellRef{
		HostPath: FormatCellID(resp.GetTenant(), resp.GetCell()),
		Tenant:   resp.GetTenant(),
		Cell:     resp.GetCell(),
	}, nil
}

// ForkVersion creates a new O(1) copy-on-write cell from an uploaded version
// (which may have been created on any host sharing the bucket).
func (s *Store) ForkVersion(ctx context.Context, from CellRef, ephemeral bool) (CellRef, error) {
	if from.Cell == 0 || from.Version == 0 {
		return CellRef{}, fmt.Errorf("cladefs: ForkVersion requires cell (%d) and version (%d)", from.Cell, from.Version)
	}
	req := &cladefsdv1.ForkCellRequest{
		Tenant:    from.Tenant,
		Cell:      from.Cell,
		Version:   from.Version,
		Ephemeral: ephemeral,
	}
	if s.cfg.TenantID != from.Tenant && s.cfg.TenantID != 0 {
		t := s.cfg.TenantID
		req.TargetTenant = &t
	}
	resp, err := s.api.ForkCell(ctx, req)
	if err != nil {
		return CellRef{}, mapErr(fmt.Sprintf("fork version %d/%d@%d", from.Tenant, from.Cell, from.Version), err)
	}
	return CellRef{
		HostPath: FormatCellID(resp.GetTenant(), resp.GetCell()),
		Tenant:   resp.GetTenant(),
		Cell:     resp.GetCell(),
	}, nil
}

// ForkCell forks a local cell (fromTenant, fromCell) into a new cell.
func (s *Store) ForkCell(ctx context.Context, fromTenant, fromCell uint64) (CellRef, error) {
	if fromCell == 0 {
		return CellRef{}, errors.New("cladefs: ForkCell requires non-zero cell ID")
	}
	resp, err := s.api.ForkCell(ctx, &cladefsdv1.ForkCellRequest{
		Tenant: fromTenant,
		Cell:   fromCell,
	})
	if err != nil {
		return CellRef{}, mapErr(fmt.Sprintf("fork cell %d/%d", fromTenant, fromCell), err)
	}
	return CellRef{
		HostPath: FormatCellID(resp.GetTenant(), resp.GetCell()),
		Tenant:   resp.GetTenant(),
		Cell:     resp.GetCell(),
	}, nil
}

// PlaceCell updates a cell's fencing token so older placements cannot reclaim it.
func (s *Store) PlaceCell(ctx context.Context, tenant, cell, token uint64) error {
	_, err := s.api.PlaceCell(ctx, &cladefsdv1.PlaceCellRequest{
		Tenant: tenant,
		Cell:   cell,
		Token:  token,
	})
	return mapErr(fmt.Sprintf("place cell %d/%d", tenant, cell), err)
}

// MakeVersion creates a named version of (tenant, cell) on this host.
func (s *Store) MakeVersion(ctx context.Context, tenant, cell uint64, keepLast uint32) (uint64, error) {
	resp, err := s.api.MakeVersion(ctx, &cladefsdv1.MakeVersionRequest{
		Tenant:   tenant,
		Cell:     cell,
		KeepLast: keepLast,
	})
	if err != nil {
		return 0, mapErr(fmt.Sprintf("make version %d/%d", tenant, cell), err)
	}
	return resp.GetVersion(), nil
}

// SyncCell waits until all commits of (tenant, cell) are uploaded to the shared bucket.
func (s *Store) SyncCell(ctx context.Context, tenant, cell uint64) error {
	_, err := s.api.SyncCell(ctx, &cladefsdv1.SyncCellRequest{
		Tenant: tenant,
		Cell:   cell,
	})
	return mapErr(fmt.Sprintf("sync cell %d/%d", tenant, cell), err)
}

// MakeVersionAndSync creates a version of (tenant, cell) and waits until it is
// uploaded to the shared bucket (ready for cross-host ForkVersion).
func (s *Store) MakeVersionAndSync(ctx context.Context, tenant, cell uint64, keepLast uint32) (uint64, error) {
	ver, err := s.MakeVersion(ctx, tenant, cell, keepLast)
	if err != nil {
		return 0, err
	}
	if err := s.SyncCell(ctx, tenant, cell); err != nil {
		return 0, err
	}
	return ver, nil
}

// PrepareEphemeralPromotion starts background pre-copy of sealed own extents
// of an ephemeral disk cell into its home bucket while the cell remains live.
// token is the optional fencing token for the promoted cell's placement (0 uses
// this host's default token).
func (s *Store) PrepareEphemeralPromotion(ctx context.Context, tenant, cell, token uint64) error {
	_, err := s.api.PrepareEphemeralPromotion(ctx, &cladefsdv1.PrepareEphemeralPromotionRequest{
		Tenant: tenant,
		Cell:   cell,
		Token:  token,
	})
	return mapErr(fmt.Sprintf("prepare ephemeral promotion %d/%d", tenant, cell), err)
}

// PromoteEphemeralCell promotes a quiesced ephemeral disk cell into its home
// bucket. The cell must be closed (VM stopped or cell released); returns
// storage.ErrBusy if the cell is still open. Idempotent if already promoted.
func (s *Store) PromoteEphemeralCell(ctx context.Context, tenant, cell, token uint64) (*cladefsdv1.PromoteEphemeralCellResponse, error) {
	resp, err := s.api.PromoteEphemeralCell(ctx, &cladefsdv1.PromoteEphemeralCellRequest{
		Tenant: tenant,
		Cell:   cell,
		Token:  token,
	})
	if err != nil {
		return nil, mapErr(fmt.Sprintf("promote ephemeral cell %d/%d", tenant, cell), err)
	}
	return resp, nil
}

// AbortEphemeralPromotion cancels an in-progress PrepareEphemeralPromotion
// while the cell continues running ephemerally.
func (s *Store) AbortEphemeralPromotion(ctx context.Context, tenant, cell uint64) error {
	_, err := s.api.AbortEphemeralPromotion(ctx, &cladefsdv1.AbortEphemeralPromotionRequest{
		Tenant: tenant,
		Cell:   cell,
	})
	return mapErr(fmt.Sprintf("abort ephemeral promotion %d/%d", tenant, cell), err)
}

// StatCell returns cladefsd's metadata and usage stats for (tenant, cell).
func (s *Store) StatCell(ctx context.Context, tenant, cell uint64) (*cladefsdv1.StatCellResponse, error) {
	resp, err := s.api.StatCell(ctx, &cladefsdv1.StatCellRequest{
		Tenant: tenant,
		Cell:   cell,
	})
	if err != nil {
		return nil, mapErr(fmt.Sprintf("stat cell %d/%d", tenant, cell), err)
	}
	return resp, nil
}

// GetCounters returns cladefsd's cumulative daemon and object-store counters.
func (s *Store) GetCounters(ctx context.Context) (*cladefsdv1.GetCountersResponse, error) {
	resp, err := s.api.GetCounters(ctx, &cladefsdv1.GetCountersRequest{})
	if err != nil {
		return nil, mapErr("get counters", err)
	}
	return resp, nil
}

// ListDisks returns each disk cladefsd keeps cells on, as its disk governor
// weighs it: what it allows the cells, and what they take and reserve.
func (s *Store) ListDisks(ctx context.Context) (*cladefsdv1.ListDisksResponse, error) {
	resp, err := s.api.ListDisks(ctx, &cladefsdv1.ListDisksRequest{})
	if err != nil {
		return nil, mapErr("list disks", err)
	}
	return resp, nil
}

// GetStats returns cladefsd's daemon gauges, counters, and connected VM/guest DAX stats.
func (s *Store) GetStats(ctx context.Context, req *cladefsdv1.GetStatsRequest) (*cladefsdv1.GetStatsResponse, error) {
	if req == nil {
		req = &cladefsdv1.GetStatsRequest{}
	}
	resp, err := s.api.GetStats(ctx, req)
	if err != nil {
		return nil, mapErr("get stats", err)
	}
	return resp, nil
}

// DeleteCell deletes (tenant, cell) both locally and in the bucket. Deleting an
// already absent or zero cell returns nil (idempotent).
func (s *Store) DeleteCell(ctx context.Context, tenant, cell uint64) error {
	if cell == 0 {
		return nil
	}
	_, err := s.api.DeleteCell(ctx, &cladefsdv1.DeleteCellRequest{
		Tenant: tenant,
		Cell:   cell,
	})
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return mapErr(fmt.Sprintf("delete cell %d/%d", tenant, cell), err)
	}
	return nil
}

// ErrRemovedCellKind is returned when a cell in the shared bucket uses a
// removed cladefs cell kind (such as legacy pre-XFS fxfs) that current cladefsd
// builds can no longer take or delete via CreateCell.
var ErrRemovedCellKind = errors.New("cell uses a removed cladefs kind")

// DeleteBucketCell deletes a cell in the shared bucket by (tenant, cellID) when
// its local directory has already been dropped: it takes the cell and calls
// DeleteCell. When token > 0 it takes at that fencing token so cells written or
// promoted under a controller fencing token above CLADEFSD_TOKEN do not fail
// with ESTALE; if taking at token fails with ESTALE (e.g., a cell written under
// a daemon's own CLADEFSD_TOKEN higher than the controller counter), it retries
// once with the daemon's default token. Deleting an already-absent or
// already-deleted cell returns nil.
func (s *Store) DeleteBucketCell(ctx context.Context, tenant, cellID, token uint64) error {
	if cellID == 0 {
		return nil
	}
	_ = s.DropCell(ctx, tenant, cellID)
	var tok *uint64
	if token > 0 {
		t := token
		tok = &t
	}
	take := func(kind cladefsdv1.CellKind) error {
		_, err := s.takeCellWithKind(ctx, tenant, cellID, 0, tok, 0, kind)
		if err != nil && tok != nil && isStale(err) {
			_ = s.DropCell(ctx, tenant, cellID)
			_, err = s.takeCellWithKind(ctx, tenant, cellID, 0, nil, 0, kind)
		}
		return err
	}
	if err := take(cladefsdv1.CellKind_CELL_KIND_DISK); err != nil {
		if errors.Is(err, storage.ErrExists) {
			// Legacy pre-XFS base cells were created as CELL_KIND_FXFS; cladefsd
			// maps bucket Error::OtherKind to EEXIST (storage.ErrExists). Drop
			// any local remnant and retry as FXFS so older daemons can delete
			// them. Current cladefsd builds removed Fxfs (mapping proto3 default
			// CELL_KIND_FXFS to Disk on take), returning "the cell is of kind fxfs"
			// permanently; surface ErrRemovedCellKind so callers stop retrying.
			_ = s.DropCell(ctx, tenant, cellID)
			err = take(cladefsdv1.CellKind_CELL_KIND_FXFS)
			if err != nil && errors.Is(err, storage.ErrExists) && strings.Contains(err.Error(), "the cell is of kind fxfs") {
				_ = s.DropCell(ctx, tenant, cellID)
				return fmt.Errorf("take cell %d/%d for deletion: %w: %w", tenant, cellID, ErrRemovedCellKind, err)
			}
		}
		if err != nil {
			_ = s.DropCell(ctx, tenant, cellID)
			if errors.Is(err, storage.ErrNotFound) || isNotFound(err) || isDeleted(err) {
				return nil
			}
			return fmt.Errorf("take cell %d/%d for deletion: %w", tenant, cellID, err)
		}
	}
	return s.DeleteCell(ctx, tenant, cellID)
}

// DropCell deletes only this host's local copy of (tenant, cell) while keeping
// its branch in the shared bucket (call SyncCell first).
func (s *Store) DropCell(ctx context.Context, tenant, cell uint64) error {
	if cell == 0 {
		return nil
	}
	_, err := s.api.DropCell(ctx, &cladefsdv1.DropCellRequest{
		Tenant: tenant,
		Cell:   cell,
	})
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return mapErr(fmt.Sprintf("drop cell %d/%d", tenant, cell), err)
	}
	return nil
}

// ShrinkMemory asks cladefsd to evict clean extent cache pages down to
// targetBytes (for this tenant if TenantID > 0, else daemon-wide).
func (s *Store) ShrinkMemory(ctx context.Context, targetBytes uint64) (uint64, error) {
	req := &cladefsdv1.ShrinkMemoryRequest{TargetBytes: targetBytes}
	if s.cfg.TenantID > 0 {
		t := s.cfg.TenantID
		req.Tenant = &t
	}
	resp, err := s.api.ShrinkMemory(ctx, req)
	if err != nil {
		return 0, mapErr("shrink memory", err)
	}
	return resp.GetBytes(), nil
}

// PeerEndpoint is a topology-aware cladefsd peer endpoint (HOST:PORT + DC/site).
type PeerEndpoint struct {
	Address string
	Site    string
}

// SetPeers updates cladefsd's peer list (HOST:PORT addresses) for LAN GetPart.
func (s *Store) SetPeers(ctx context.Context, addrs []string) error {
	_, err := s.api.SetPeers(ctx, &cladefsdv1.SetPeersRequest{Addresses: addrs})
	return mapErr("set peers", err)
}

// SetScopedPeers updates cladefsd's topology-aware peer list without writing
// to the bucket-global unscoped events object. Daemons keep only entries whose
// site matches their own [peers].site.
func (s *Store) SetScopedPeers(ctx context.Context, peers []PeerEndpoint) error {
	eps := make([]*cladefsdv1.PeerEndpoint, 0, len(peers))
	for _, p := range peers {
		eps = append(eps, &cladefsdv1.PeerEndpoint{
			Address: p.Address,
			Site:    p.Site,
		})
	}
	_, err := s.api.SetScopedPeers(ctx, &cladefsdv1.SetScopedPeersRequest{Peers: eps})
	return mapErr("set scoped peers", err)
}

// ListCells lists cells currently open/served by cladefsd.
func (s *Store) ListCells(ctx context.Context) ([]*cladefsdv1.ListedCell, error) {
	resp, err := s.api.ListCells(ctx, &cladefsdv1.ListCellsRequest{})
	if err != nil {
		return nil, mapErr("list cells", err)
	}
	return resp.GetStores(), nil
}

// MountDisk exposes a read-only Kind::Disk cell version on the Linux host via
// kernel ublk (/dev/ublkbN). Re-mounting an already-mounted version is
// idempotent and returns the same device path.
func (s *Store) MountDisk(ctx context.Context, tenant, cell, version uint64) (device string, sizeBytes uint64, err error) {
	if cell == 0 || version == 0 {
		return "", 0, fmt.Errorf("cladefs: MountDisk requires non-zero cell (%d) and version (%d)", cell, version)
	}
	resp, err := s.api.MountDisk(ctx, &cladefsdv1.MountDiskRequest{
		Tenant:  tenant,
		Cell:    cell,
		Version: version,
	})
	if err != nil {
		return "", 0, mapErr(fmt.Sprintf("mount disk %d/%d@%d", tenant, cell, version), err)
	}
	return resp.GetDevice(), resp.GetSize(), nil
}

// UnmountDisk detaches a previously mounted read-only ublk disk version.
// Unmounting an already-absent version returns nil (idempotent).
func (s *Store) UnmountDisk(ctx context.Context, tenant, cell, version uint64, force bool) error {
	if cell == 0 || version == 0 {
		return nil
	}
	_, err := s.api.UnmountDisk(ctx, &cladefsdv1.UnmountDiskRequest{
		Tenant:  tenant,
		Cell:    cell,
		Version: version,
		Force:   force,
	})
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return mapErr(fmt.Sprintf("unmount disk %d/%d@%d", tenant, cell, version), err)
	}
	return nil
}

// ListMountedDisks returns all read-only ublk disks currently served by cladefsd.
func (s *Store) ListMountedDisks(ctx context.Context) ([]*cladefsdv1.MountedDisk, error) {
	resp, err := s.api.ListMountedDisks(ctx, &cladefsdv1.ListMountedDisksRequest{})
	if err != nil {
		return nil, mapErr("list mounted disks", err)
	}
	return resp.GetDisks(), nil
}

// DecommissionHost retires ephemeral cell references left by a permanently lost
// host incarnation.
func (s *Store) DecommissionHost(ctx context.Context, incarnation uint64) (retired, left uint64, err error) {
	resp, err := s.api.DecommissionHost(ctx, &cladefsdv1.DecommissionHostRequest{Incarnation: incarnation})
	if err != nil {
		return 0, 0, mapErr("decommission host", err)
	}
	return resp.GetRetired(), resp.GetLeft(), nil
}

// Incarnation returns this cladefsd daemon's ephemeral host incarnation ID
// (0 if the daemon was started without CLADEFSD_EPHEMERAL).
func (s *Store) Incarnation(ctx context.Context) (uint64, error) {
	resp, err := s.api.GetStats(ctx, &cladefsdv1.GetStatsRequest{
		LeaveOutVms:        true,
		LeaveOutGuests:     true,
		LeaveOutHistograms: true,
	})
	if err != nil {
		return 0, mapErr("get stats", err)
	}
	return resp.GetIncarnation(), nil
}

// IsGone reports whether err says a cell, or the version asked of it, is not
// there: never made, deleted, or its head marked deleted.
func IsGone(err error) bool {
	return errors.Is(err, storage.ErrNotFound) || isNotFound(err) || isDeleted(err)
}

// IsNotSupported reports whether err says cladefsd does not support the
// operation on this host or daemon build (ENOTSUP or gRPC Unimplemented, e.g.
// missing /dev/ublk-control or an older cladefsd before MountDisk).
func IsNotSupported(err error) bool {
	if errors.Is(err, syscall.ENOTSUP) {
		return true
	}
	if errno, ok := cladefsdv1.ErrnoOf(err); ok && errno == cladefsdv1.ENOTSUP {
		return true
	}
	var st interface{ GRPCStatus() *status.Status }
	if errors.As(err, &st) && st.GRPCStatus().Code() == codes.Unimplemented {
		return true
	}
	return status.Code(err) == codes.Unimplemented
}

// IsResourceExhausted reports whether err says cladefsd refused the request
// because the host is out of memory or cell capacity right now (retryable once
// memory frees up). Unwraps wrapped errors via errors.As because gRPC's
// status.Code does not inspect wrapped error chains.
func IsResourceExhausted(err error) bool {
	var st interface{ GRPCStatus() *status.Status }
	if errors.As(err, &st) && st.GRPCStatus().Code() == codes.ResourceExhausted {
		return true
	}
	return status.Code(err) == codes.ResourceExhausted
}

// IsUnavailable reports whether err is cladefsd not answering: its control
// socket missing (between one daemon and the next), the connection lost, or
// a daemon draining as it is about to exit, which refuses new calls.
func IsUnavailable(err error) bool {
	var st interface{ GRPCStatus() *status.Status }
	if errors.As(err, &st) && st.GRPCStatus().Code() == codes.Unavailable {
		return true
	}
	return status.Code(err) == codes.Unavailable
}

func isNotFound(err error) bool {
	if errors.Is(err, syscall.ENOENT) {
		return true
	}
	if errno, ok := cladefsdv1.ErrnoOf(err); ok && errno == cladefsdv1.ENOENT {
		return true
	}
	return status.Code(err) == codes.NotFound
}

func isDeleted(err error) bool {
	if errors.Is(err, syscall.EROFS) {
		return true
	}
	if errno, ok := cladefsdv1.ErrnoOf(err); ok && errno == cladefsdv1.EROFS {
		return true
	}
	return false
}

func isStale(err error) bool {
	if errors.Is(err, syscall.ESTALE) {
		return true
	}
	if errno, ok := cladefsdv1.ErrnoOf(err); ok && errno == cladefsdv1.ESTALE {
		return true
	}
	return false
}

func mapErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		return fmt.Errorf("cladefs %s: %w: %v", op, storage.ErrNotFound, err)
	}
	if errors.Is(err, syscall.EEXIST) || status.Code(err) == codes.AlreadyExists {
		return fmt.Errorf("cladefs %s: %w: %v", op, storage.ErrExists, err)
	}
	if errors.Is(err, syscall.EBUSY) {
		return fmt.Errorf("cladefs %s: %w: %v", op, storage.ErrBusy, err)
	}
	if errno, ok := cladefsdv1.ErrnoOf(err); ok {
		switch errno {
		case cladefsdv1.EEXIST:
			return fmt.Errorf("cladefs %s: %w: %v", op, storage.ErrExists, err)
		case cladefsdv1.EBUSY:
			return fmt.Errorf("cladefs %s: %w: %v", op, storage.ErrBusy, err)
		}
	}
	return fmt.Errorf("cladefs %s: %w", op, err)
}
