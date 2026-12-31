package worker

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	disk "github.com/semistrict/cladefs/go/cladefsd/v1"
	machine "github.com/semistrict/cladefs/go/machined/v1"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/vm"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func sandboxFixture(t *testing.T) (*Engine, *pb.SandboxControl) {
	t.Helper()
	e := &Engine{resources: &pb.Resources{Cpus: 4, MemoryBytes: 8 << 30}, sandboxes: map[string]*sandbox{}, sandboxHost: &sandboxHost{dir: t.TempDir(), images: map[string]string{"demo": "sandboxes/demo.tar"}, kernel: func() (string, error) { return "kernel", nil }}}
	r := &pb.SandboxControl{Name: "sbx-" + strings.Repeat("a", 32), Operation: "create", ExpiresAt: e.nowMs() + 300000, Spec: &pb.SandboxCreate{Vcpus: 2, MemoryMiB: 2048, Image: "demo", Network: "none", Ports: []uint32{4747}, Maintenance: true}}
	return e, r
}

// Requires an isolated test daemon and an approved maintenance-mode image
// serving the sandbox protocol, sh and httpd. Never use a fleet socket.
func TestSandboxDisposableMachine(t *testing.T) {
	socket := os.Getenv("HOTBED_TEST_SANDBOX_SOCKET")
	if socket == "" {
		t.Skip("no disposable machined")
	}
	e, r := sandboxFixture(t)
	connect := func(node *Engine, path string) {
		conn, err := vm.DialMachined(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		h := node.sandboxHost
		h.MachinedClient = machine.NewMachinedClient(conn)
		h.CladefsdClient = disk.NewCladefsdClient(conn)
		h.images["demo"] = os.Getenv("HOTBED_TEST_SANDBOX_IMAGE")
		st, err := cladefs.Open(t.Context(), cladefs.Config{ControlSock: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		h.store = func() *cladefs.Store { return st }
	}
	connect(e, socket)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if res := e.controlSandbox(ctx, r); res.Status != 200 {
		t.Fatal(res)
	}
	defer func() {
		r.Operation = "stop"
		if res := e.controlSandbox(ctx, r); res.Status != 204 {
			t.Errorf("stop: %v", res)
		}
	}()
	r.Operation = "renew"
	r.ExpiresAt += 30000
	if res := e.controlSandbox(ctx, r); res.Status != 200 {
		t.Fatal(res)
	}
	send := func(port int, method, path, body string) string {
		req, _ := http.NewRequestWithContext(ctx, method, "http://guest"+path, strings.NewReader(body))
		tr := http.Transport{DisableKeepAlives: true, DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
			return openProxyPort(c, e, tunnelDownMessage{Type: "http_req", Workspace: r.Name, Method: method, Path: path, Port: port})
		}}
		res, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 {
			t.Fatal(err, res.Status)
		}
		return string(data)
	}
	data := send(80, "POST", "/exec", `{"args":["sh","-ec","test \"$(cat)\" = hello; mkdir /www; echo ok > /www/status; sync; httpd -p 4747 -h /www; echo out; echo err >&2; exit 7"],"stdin":"hello"}`)
	var out pb.SandboxExecResult
	if err := protojson.Unmarshal([]byte(data), &out); err != nil || out.ExitCode != 7 || out.Stdout != "out\n" || out.Stderr != "err\n" {
		t.Fatalf("exec %s: %v", data, err)
	}
	if got := send(4747, "GET", "/status?q=1", ""); got != "ok\n" {
		t.Fatal(got)
	}
	if target := os.Getenv("HOTBED_TEST_SANDBOX_DEST"); target != "" {
		dst, _ := sandboxFixture(t)
		connect(dst, target)
		inc, err := dst.sandboxHost.store().Incarnation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r.Operation = "reserve"
		if res := dst.controlSandbox(ctx, r); res.Status != 200 {
			t.Fatal("reserve", res.Status)
		}
		r.Operation = "offer"
		r.Destination = inc
		offer := e.controlSandbox(ctx, r)
		if offer.Status != 200 {
			t.Fatal("offer", offer.Status)
		}
		r.Operation = "receive"
		r.Move = offer.Move
		r.Peer = os.Getenv("HOTBED_TEST_SANDBOX_PEER")
		if res := dst.controlSandbox(ctx, r); res.Status != 200 {
			t.Fatal("receive", res.Status)
		}
		r.Operation = "stop"
		if res := e.controlSandbox(ctx, r); res.Status != 204 {
			t.Fatal("finish", res.Status)
		}
		e = dst
		data = send(80, "POST", "/exec", `{"args":["cat","/www/status"]}`)
		if err := protojson.Unmarshal([]byte(data), &out); err != nil || out.ExitCode != 0 || out.Stdout != "ok\n" {
			t.Fatalf("after migration: %s", data)
		}
	}

}

type sandboxMachines struct {
	machine.MachinedClient
	socket  string
	spec    *machine.MachineSpec
	removed int
}

func (m *sandboxMachines) CreateMachine(_ context.Context, r *machine.CreateMachineRequest, _ ...grpc.CallOption) (*machine.CreateMachineResponse, error) {
	m.spec = r.Spec
	return &machine.CreateMachineResponse{}, nil
}
func (m *sandboxMachines) StartMachine(context.Context, *machine.StartMachineRequest, ...grpc.CallOption) (*machine.StartMachineResponse, error) {
	return &machine.StartMachineResponse{Machine: &machine.Machine{VsockSocket: m.socket}}, nil
}
func (m *sandboxMachines) DeleteMachine(context.Context, *machine.DeleteMachineRequest, ...grpc.CallOption) (*machine.DeleteMachineResponse, error) {
	m.removed++
	return &machine.DeleteMachineResponse{}, nil
}

type sandboxCells struct {
	fakeHandovers
	imported  *disk.ImportImageRequest
	importErr error
	deleted   []uint64
}

func (f *sandboxCells) GetStats(context.Context, *disk.GetStatsRequest, ...grpc.CallOption) (*disk.GetStatsResponse, error) {
	return &disk.GetStatsResponse{Incarnation: 11}, nil
}
func (f *sandboxCells) ImportImage(_ context.Context, r *disk.ImportImageRequest, _ ...grpc.CallOption) (*disk.ImportImageResponse, error) {
	f.imported = r
	if f.importErr != nil {
		return nil, f.importErr
	}
	return &disk.ImportImageResponse{Cell: 44}, nil
}
func (f *sandboxCells) DeleteCell(_ context.Context, r *disk.DeleteCellRequest, _ ...grpc.CallOption) (*disk.DeleteCellResponse, error) {
	f.deleted = append(f.deleted, r.Cell)
	return &disk.DeleteCellResponse{}, nil
}

type vsockListener struct{ net.Listener }

func (l vsockListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if _, err := bufio.NewReader(c).ReadString('\n'); err != nil {
		c.Close()
		return nil, err
	}
	fmt.Fprintln(c, "OK 123")
	return c, nil
}

func fakeSandboxNode(t *testing.T, cells *sandboxCells, handler http.HandlerFunc) (*Engine, *pb.SandboxControl, *sandboxMachines) {
	t.Helper()
	e, r := sandboxFixture(t)
	socket := filepath.Join(t.TempDir(), "v")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(vsockListener{ln})
	t.Cleanup(func() { srv.Close(); ln.Close() })
	m := &sandboxMachines{socket: socket}
	st, err := cladefs.NewStore(t.Context(), cladefs.Config{}, cells, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.sandboxHost.MachinedClient = m
	e.sandboxHost.CladefsdClient = cells
	e.sandboxHost.store = func() *cladefs.Store { return st }
	return e, r, m
}

func TestSandboxControlIsolationAndHandover(t *testing.T) {
	cells := new(sandboxCells)
	var boots, stops atomic.Int32
	agent := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			boots.Add(1)
		case "/stop":
			stops.Add(1)
		case "/ready":
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		w.WriteHeader(204)
	}
	src, r, first := fakeSandboxNode(t, cells, agent)
	dst, _, second := fakeSandboxNode(t, cells, agent)
	r.Spec.Env = map[string]string{"SECRET": "never-record"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	call := func(e *Engine, op string, want uint32) *pb.SandboxReply {
		t.Helper()
		r.Operation = op
		got := e.controlSandbox(ctx, r)
		if got.Status != want {
			t.Fatalf("%s: %d, want %d", op, got.Status, want)
		}
		return got
	}
	call(src, "create", 200)
	call(src, "create", 409)
	if !cells.imported.Ephemeral || cells.imported.Capacity != sandboxDisk || first.spec.Network != nil || len(first.spec.VsockListenPorts) > 0 || len(first.spec.ExtraDisks) > 0 || len(first.spec.Labels) > 0 {
		t.Fatal("unsafe guest configuration")
	}
	if src.reserved() != 2048<<20 || src.restartHold().none() {
		t.Fatal("missing worker reservation")
	}
	data, err := os.ReadFile(filepath.Join(src.sandboxHost.dir, r.Name))
	if err != nil || bytes.Contains(data, []byte("never-record")) || src.sandboxes[r.Name].spec.Env != nil {
		t.Fatal("unexpected journal or boot state")
	}
	for _, port := range []int{80, 4748, 22} {
		if c, err := openProxyPort(ctx, src, tunnelDownMessage{Workspace: r.Name, Port: port, Method: "POST", Type: "http_req", Path: "/stop"}); err == nil {
			c.Close()
			t.Fatal("access to undeclared or management port")
		}
	}
	if _, err := src.OpenPipe(ctx, "port", r.Name, 4747); err == nil {
		t.Fatal("workspace API accessed sandbox")
	}
	call(dst, "reserve", 200)
	r.Destination = 22
	r.Move = call(src, "offer", 200).Move
	if stops.Load() != 1 || first.removed == 0 || boots.Load() != 1 {
		t.Fatal("source must stop before cutover")
	}
	r.Peer = "peer"
	call(dst, "receive", 200)
	if second.spec.Root.Cell != 44 || boots.Load() != 2 {
		t.Fatal("disk did not follow handle")
	}
	call(src, "stop", 204)
	if len(cells.deleted) != 0 || len(cells.finished) != 1 {
		t.Fatal("source deleted transferred disk")
	}
	dst.sandboxes[r.Name].expires = 1
	call(dst, "renew", 410)
	if stops.Load() != 2 || len(cells.deleted) != 1 || dst.reserved() != 0 || len(dst.sandboxes) != 0 {
		t.Fatal("expired lease was not reclaimed")
	}
}

func TestSandboxImportFailureReportsOnlySafeOperatorContext(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	cells := &sandboxCells{importErr: status.Error(codes.FailedPrecondition, "mke2fs 1.47.0: private-rpc-detail")}
	e, r := sandboxFixture(t)
	e.sandboxHost.CladefsdClient = cells
	r.Spec.Env = map[string]string{"TOKEN": "private-boot-input"}
	reply := e.controlSandbox(t.Context(), r)
	if !proto.Equal(reply, &pb.SandboxReply{Status: 502}) || e.reserved() != 0 {
		t.Fatalf("import failure exposed details or leaked the reservation: %v", reply)
	}
	for _, want := range []string{"sandbox ext4 image import failed", "demo", "FailedPrecondition", "mke2fs -d -", "1.47.1", "libarchive"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %q in %q", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "private-") {
		t.Fatal("logged raw RPC details or guest environment")
	}
}

func TestSandboxRefusesInvalidAndCleansFailedBoot(t *testing.T) {
	cells := new(sandboxCells)
	var starts atomic.Int32
	e, r, m := fakeSandboxNode(t, cells, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			starts.Add(1)
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(204)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, bad := range []func(*pb.SandboxCreate){
		func(s *pb.SandboxCreate) { s.Ports = []uint32{80} },
		func(s *pb.SandboxCreate) { s.Image = "../demo" },
		func(s *pb.SandboxCreate) { s.Network = "private" },
		func(s *pb.SandboxCreate) { s.Image = "missing" },
		func(s *pb.SandboxCreate) { s.Vcpus = 0 },
	} {
		req := proto.Clone(r).(*pb.SandboxControl)
		bad(req.Spec)
		if e.controlSandbox(ctx, req).Status != 422 {
			t.Fatal("accepted invalid spec")
		}
	}
	r.Spec.MemoryMiB = 8192
	if e.controlSandbox(ctx, r).Status != 503 || cells.imported != nil {
		t.Fatal("capacity admission failed")
	}
	r.Spec.MemoryMiB = 512
	r.Spec.Network = "public"
	if e.controlSandbox(ctx, r).Status != 502 || starts.Load() != 1 || len(cells.deleted) != 1 || e.reserved() != 0 {
		t.Fatal("failed start replayed or leaked resources")
	}
	if rules := m.spec.GetNetwork().GetEgress(); len(rules) != 1 || rules[0].Host != "*" || rules[0].Action != machine.EgressAction_EGRESS_ACTION_ALLOW {
		t.Fatal("unexpected egress")
	}
}

func TestSandboxTunnelWebSocket(t *testing.T) {
	e, r, _ := fakeSandboxNode(t, new(sandboxCells), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/echo?q=1", http.StatusFound)
		case "/echo":
			if r.URL.RawQuery != "q=1" {
				t.Error("lost query")
			}
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.CloseNow()
			typ, data, err := c.Read(r.Context())
			if err != nil {
				t.Error(err)
				return
			}
			if err := c.Write(r.Context(), typ, data); err != nil {
				t.Error(err)
			}
		default:
			w.WriteHeader(204)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if res := e.controlSandbox(ctx, r); res.Status != 200 {
		t.Fatal(res)
	}
	defer func() { r.Operation = "stop"; e.controlSandbox(ctx, r) }()
	tunnel := startMockControllerTunnel(t, e)
	open := func(id, path string, port int) tunnelUpMessage {
		tunnel.send(tunnelDownMessage{Type: "ws_open", ID: id, Path: path, Port: port, Workspace: r.Name})
		return tunnel.recv(4 * time.Second)
	}
	if got := open("management", "/exec", 80); got.Type != "ws_err" {
		t.Fatal("management socket exposed")
	}
	if got := open("redirect", "/redirect", 4747); got.Type != "ws_err" || got.Status != 302 {
		t.Fatal("followed guest redirect", got)
	}
	if got := open("echo", "/echo?q=1", 4747); got.Type != "ws_opened" {
		t.Fatal(got)
	}
	tunnel.send(tunnelDownMessage{Type: "ws_msg", ID: "echo", Binary: true, Body: "AP8B"})
	if got := tunnel.recv(4 * time.Second); got.Type != "ws_msg" || !got.Binary || got.Body != "AP8B" {
		t.Fatal("lost binary frame", got)
	}
}
