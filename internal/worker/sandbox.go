package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sync"
	"time"

	disk "github.com/semistrict/cladefs/go/cladefsd/v1"
	machine "github.com/semistrict/cladefs/go/machined/v1"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/guestd"
	"github.com/semistrict/hotbed/internal/vm"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const sandboxDisk = 20 << 30

var sandboxName = regexp.MustCompile("^sbx-[a-f0-9]{32}$")
var sandboxImage = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,63}$")

// No workspace, guestd bootstrap, console tail, Git bridge or host executor.
// The only guest-facing channel is outbound host-to-guest vsock.
type sandboxHost struct {
	machine.MachinedClient
	disk.CladefsdClient
	tenant   uint64
	images   map[string]string // guarded by Engine.mu
	imageDir string
	install  sync.Mutex
	kernel   func() (string, error)
	store    func() *cladefs.Store
	dir      string
}

type sandbox struct {
	mu        sync.Mutex // one lifecycle transition, never held by a proxied stream
	name      string
	imagePath string            // immutable snapshot taken at admission
	spec      *pb.SandboxCreate // immutable, never includes boot environment
	expires   int64
	root      *machine.Cell
	socket    string
	move      *pb.CellMove
}

func (e *Engine) initSandboxes() {
	b := e.cfg.VM
	if runtime.GOOS != "linux" || !b.OnMachined() {
		return
	}
	images := b.configSnapshot().MachinedImages
	if !filepath.IsAbs(images) {
		return
	}
	mc := machine.NewMachinedClient(b.machined)
	vmm := vm.NewMachined(mc, images)
	h := &sandboxHost{
		MachinedClient: mc, CladefsdClient: disk.NewCladefsdClient(b.machined),
		tenant: b.currentStore().TenantID(), store: b.currentStore,
		images: map[string]string{}, dir: filepath.Join(e.cfg.Dir, "sandboxes"),
		kernel: func() (string, error) { return vmm.EnsureImage(b.CurrentKernelPath()) },
	}
	h.imageDir = filepath.Join(images, "sandboxes")
	h.loadImages()
	// A worker crash fences the old boot. Journal only the ephemeral cell ID
	// (before creating the machine), so cleanup needs no caller secrets.
	pending, _ := os.ReadDir(h.dir)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sandboxHost = h
	e.resources.Capabilities = append(e.resources.Capabilities, "sandbox-install-v1")
	e.sandboxes = make(map[string]*sandbox)
	for alias := range h.images {
		e.resources.Capabilities = append(e.resources.Capabilities, "sandbox-v1:"+alias)
	}
	for _, f := range pending {
		if !sandboxName.MatchString(f.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(h.dir, f.Name()))
		root := new(machine.Cell)
		if err == nil && proto.Unmarshal(data, root) == nil && root.Cell != 0 {
			e.sandboxes[f.Name()] = &sandbox{name: f.Name(), spec: &pb.SandboxCreate{}, root: root}
		}
	}
	e.startBgLocked(func(ctx context.Context) {
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		for {
			e.mu.Lock()
			for _, s := range e.sandboxes {
				if s.mu.TryLock() {
					if s.expires > e.nowMs() || !e.startBgLocked(func(context.Context) {
						defer s.mu.Unlock()
						e.dropSandbox(s)
					}) {
						s.mu.Unlock()
					}
				}
			}
			e.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
}

func (e *Engine) sandboxRPC(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 512<<10))
	req := new(pb.SandboxControl)
	if err != nil || proto.Unmarshal(data, req) != nil {
		w.WriteHeader(400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	res := e.controlSandbox(ctx, req)
	out, _ := proto.Marshal(res)
	w.Header().Set("Content-Type", "application/proto")
	_, _ = w.Write(out)
}

func validSandbox(s *pb.SandboxCreate) bool {
	if s == nil || !sandboxImage.MatchString(s.Image) || s.Vcpus < 1 || s.Vcpus > 32 || s.MemoryMiB < 256 || s.MemoryMiB > 65536 || (s.Network != "none" && s.Network != "public") || len(s.Ports) > 32 {
		return false
	}
	for _, p := range s.Ports {
		if p < 1 || p > 65535 || p == 80 {
			return false
		}
	}
	return true
}

// Reserve before importing a disk or stopping a migration source. The worker
// is the last admission gate even when two requests see the same heartbeat.
func (e *Engine) reserveSandbox(req *pb.SandboxControl) (*sandbox, uint32) {
	c := req.Spec
	if !validSandbox(c) {
		return nil, 422
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	imagePath := e.sandboxHost.images[c.Image]
	if imagePath == "" {
		return nil, 422
	}
	if e.sandboxes[req.Name] != nil {
		return nil, 409
	}
	cpus := int64(c.Vcpus)
	for _, s := range e.sandboxes {
		cpus += int64(s.spec.Vcpus)
	}
	if e.closing || e.restarting || e.systemUpgrading || e.held.kind != "" || cpus > int64(e.resources.GetCpus()) ||
		max(e.reserved(), e.usage.GetMemoryUsedBytes())+(int64(c.MemoryMiB)<<20) > e.resources.GetMemoryBytes()*95/100 || e.diskRoomForWorkspace(sandboxDisk) != nil {
		return nil, 503
	}
	s := &sandbox{name: req.Name, imagePath: imagePath, expires: req.ExpiresAt, spec: &pb.SandboxCreate{
		Image: c.Image, Vcpus: c.Vcpus, MemoryMiB: c.MemoryMiB,
		Network: c.Network, Ports: slices.Clone(c.Ports),
	}}
	s.mu.Lock()
	e.sandboxes[s.name] = s
	return s, 200
}

func (e *Engine) controlSandbox(ctx context.Context, r *pb.SandboxControl) *pb.SandboxReply {
	reply := func(code uint32) *pb.SandboxReply { return &pb.SandboxReply{Status: code} }
	h := e.sandboxHost
	if h == nil && (r.Operation == "stop" || r.Operation == "inspect" || r.Operation == "renew") {
		return reply(410)
	}
	if h == nil || !sandboxName.MatchString(r.Name) {
		return reply(422)
	}
	if r.Operation == "create" || r.Operation == "reserve" || r.Operation == "renew" {
		if r.ExpiresAt <= e.nowMs() || r.ExpiresAt > e.nowMs()+int64(time.Hour/time.Millisecond)+5000 {
			return reply(400)
		}
	}
	var s *sandbox
	if r.Operation == "create" || r.Operation == "reserve" {
		var code uint32
		s, code = e.reserveSandbox(r)
		if s == nil {
			return reply(code)
		}
	} else {
		e.mu.Lock()
		s = e.sandboxes[r.Name]
		e.mu.Unlock()
		if s == nil {
			return reply(410)
		}
		if !s.mu.TryLock() {
			return reply(409)
		}
	}
	defer s.mu.Unlock()
	if r.Operation == "stop" || s.expires <= e.nowMs() {
		if !e.dropSandbox(s) {
			return reply(503)
		}
		if r.Operation == "stop" {
			return reply(204)
		}
		return reply(410)
	}
	switch r.Operation {
	case "reserve":
		return reply(200)
	case "create", "receive":
		if s.root != nil {
			return reply(409)
		}
		if err := h.boot(ctx, s, r); err != nil || s.expires <= e.nowMs() {
			e.dropSandbox(s)
			return reply(502)
		}
		return reply(200)
	case "offer":
		if s.socket == "" || r.Destination == 0 {
			return reply(409)
		}
		src, err := h.store().Incarnation(ctx)
		if err != nil {
			return reply(503)
		}
		move, err := (movedCell{tenant: s.root.Tenant, cell: s.root.Cell}).plan(src, &pb.MigrationTarget{CladefsIncarnation: r.Destination})
		if err != nil {
			return reply(422)
		}
		// Cold handover needs the guest to acknowledge quiescence. Force
		// deletion on lease expiry is allowed, but cannot imply a clean move.
		if !sandboxGuest(ctx, s.socket, "POST", "stop", nil) {
			return reply(502)
		}
		s.socket = ""
		if !h.halt(ctx, s) {
			return reply(503)
		}
		s.move = move
		if offerCells(ctx, h.store(), []*pb.CellMove{move}) != nil {
			return reply(502)
		}
		return &pb.SandboxReply{Status: 200, Move: move}
	case "inspect", "renew":
		if s.socket == "" {
			return reply(409)
		}
		got, err := h.GetMachine(ctx, &machine.GetMachineRequest{Name: s.name})
		if err != nil && status.Code(err) != codes.NotFound {
			return reply(503)
		}
		if got.GetMachine().GetStatus().GetState() != machine.MachineState_MACHINE_STATE_RUNNING {
			e.dropSandbox(s)
			return reply(410)
		}
		if r.Operation == "renew" {
			s.expires = r.ExpiresAt
		}
		return reply(200)
	}
	return reply(400)
}

func (h *sandboxHost) boot(ctx context.Context, s *sandbox, r *pb.SandboxControl) error {
	kernel, err := h.kernel()
	if err != nil {
		return err
	}
	if r.Operation == "receive" {
		if r.Move == nil || r.Peer == "" || r.Move.Tenant != h.tenant || handoverOf(r.Move).Validate() != nil || r.Move.TargetIncarnation == 0 {
			return errors.New("missing move")
		}
		if err = receiveCells(ctx, h.store(), []*pb.CellMove{r.Move}, r.Peer); err != nil {
			return err
		}
		s.root = &machine.Cell{Tenant: r.Move.Tenant, Cell: r.Move.Cell}
	} else {
		root, err := h.ImportImage(ctx, &disk.ImportImageRequest{
			Tenant: h.tenant, Image: s.imagePath, Capacity: sandboxDisk,
			Ephemeral: true, Filesystem: disk.ImportFilesystem_IMPORT_FILESYSTEM_EXT4,
		})
		if err != nil {
			// Only report the stage and safe fields. The RPC description can
			// contain archive data, and the boot request holds the guest env.
			slog.Warn("sandbox ext4 image import failed", "image", s.spec.Image, "code", status.Code(err).String(),
				"action", "check machined's PATH for mke2fs -d - tar support (e2fsprogs >= 1.47.1 built with libarchive and its runtime library)")
			return err
		}
		s.root = &machine.Cell{Tenant: root.Tenant, Cell: root.Cell}
	}
	data, _ := proto.Marshal(s.root)
	if err = writeFileAtomic(filepath.Join(h.dir, s.name), data, 0600); err != nil {
		return err
	}
	spec := &machine.MachineSpec{
		Root: s.root, Vcpus: s.spec.Vcpus, MemoryBytes: uint64(s.spec.MemoryMiB) << 20,
		Balloon: true, Boot: &machine.Boot{Kernel: kernel, CommandLine: "init=/init quiet"},
	}
	// No network device by default. machined's wildcard excludes non-public addresses.
	if s.spec.Network == "public" {
		spec.Network = &machine.Network{Egress: []*machine.EgressRule{{Action: machine.EgressAction_EGRESS_ACTION_ALLOW, Host: "*"}}}
	}
	if _, err = h.CreateMachine(ctx, &machine.CreateMachineRequest{Name: s.name, Spec: spec}); err != nil {
		return err
	}
	started, err := h.StartMachine(ctx, &machine.StartMachineRequest{Name: s.name})
	if err != nil {
		return err
	}
	s.socket = started.GetMachine().GetVsockSocket()
	if s.socket == "" {
		return errors.New("machine has no vsock")
	}
	for !sandboxGuest(ctx, s.socket, "GET", "ready", nil) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	body, err := protojson.Marshal(&pb.SandboxBoot{Env: r.Spec.GetEnv(), Maintenance: r.Spec.GetMaintenance()})
	if err != nil || !sandboxGuest(ctx, s.socket, "POST", "start", body) {
		return errors.New("guest start failed")
	}
	return nil
}

func sandboxGuest(ctx context.Context, socket, method, path string, body []byte) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, "http://guest/"+path, bytes.NewReader(body))
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
		return guestd.FirecrackerVsockDialer(socket)(c, 80)
	}}
	res, err := tr.RoundTrip(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 204
}

func (h *sandboxHost) halt(ctx context.Context, s *sandbox) bool {
	if s.socket != "" {
		sandboxGuest(ctx, s.socket, "POST", "stop", nil)
		s.socket = ""
	}
	_, err := h.DeleteMachine(ctx, &machine.DeleteMachineRequest{Name: s.name, Force: true})
	return err == nil || status.Code(err) == codes.NotFound
}

// Keep the reservation and the cleanup record until both deletions succeed.
// A lost handover ACK must never let the old node reopen a transferred disk.
func (e *Engine) dropSandbox(s *sandbox) bool {
	h := e.sandboxHost
	s.expires = 0
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if s.root != nil {
		if !h.halt(ctx, s) {
			return false
		}
		if s.move != nil {
			moves := []*pb.CellMove{s.move}
			if takeBackCells(ctx, h.store(), moves) != nil {
				return false
			}
			if s.move.Moved {
				if finishCells(ctx, h.store(), moves) != nil {
					return false
				}
				s.root = nil
			}
		}
		if s.root != nil {
			_, err := h.DeleteCell(ctx, &disk.DeleteCellRequest{Tenant: s.root.Tenant, Cell: s.root.Cell})
			if err != nil && status.Code(err) != codes.NotFound {
				return false
			}
		}
	}
	if err := os.Remove(filepath.Join(h.dir, s.name)); err != nil && !os.IsNotExist(err) {
		return false
	}
	e.mu.Lock()
	delete(e.sandboxes, s.name)
	e.mu.Unlock()
	return true
}

// Sandbox traffic is deliberately unavailable to OpenPipe (SSH/port forwards).
func openProxyPort(ctx context.Context, pipes pipeOpener, r tunnelDownMessage) (net.Conn, error) {
	if !sandboxName.MatchString(r.Workspace) {
		return pipes.OpenPipe(ctx, "port", r.Workspace, r.Port)
	}
	denied := errors.New("sandbox port unavailable")
	e, ok := pipes.(*Engine)
	if !ok {
		return nil, denied
	}
	e.mu.Lock()
	s := e.sandboxes[r.Workspace]
	e.mu.Unlock()
	if s == nil || !s.mu.TryLock() {
		return nil, denied
	}
	socket := s.socket
	allowed := s.expires > e.nowMs() && socket != "" && (slices.Contains(s.spec.Ports, uint32(r.Port)) || (r.Port == 80 && r.Type == "http_req" && r.Method == "POST" && r.Path == "/exec"))
	s.mu.Unlock()
	if !allowed {
		return nil, denied
	}
	return guestd.FirecrackerVsockDialer(socket)(ctx, uint32(r.Port))
}
