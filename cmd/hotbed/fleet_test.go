package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cfbundle"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/httpx"
	"github.com/semistrict/hotbed/internal/worker"
)

// cluster is a real cf-controller Durable Object (running locally in workerd
// via Miniflare) and its Go workers in this process, with fakes only where
// Linux and root would be needed (volumes are copied, commands are local
// processes). Tests take the controller down or restart it, restart workers,
// wipe their databases, and cut them off from the controller.
type cluster struct {
	t        *testing.T
	id       string
	doName   string
	harness  *cfbundle.Harness
	server   *testServer
	store    *testStore
	asWorker hotbedv1connect.ClusterServiceClient
	cli      deps
	clock    *clock
	ctrlSrv  *httptest.Server
	ctrl     *switchboard // in front of the controller; tests take it down
	// ctrlBack serves the controller once bounce brought it back.
	ctrlBack  *http.Server
	nodes     []*node
	reported  chan error
	serverCfg testServerConfig
	handler   atomic.Pointer[http.Handler]
	// where is where the cluster's CLI runs (c.cli.here): set it with
	// setenv and chdir, never the process's (t.Setenv, t.Chdir), so tests
	// run side by side.
	where *testHere
}

// testHere is a test CLI's environment and working directory, which the test
// changes as it goes, while the CLI may be running.
type testHere struct {
	mu  sync.Mutex
	env map[string]string
	wd  string
}

func (h *testHere) getenv(k string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.env[k]
}

func (h *testHere) getwd() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.wd, nil
}

func (h *testHere) setenv(k, v string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.env[k] = v
}

func (h *testHere) chdir(dir string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wd = dir
}

// here is the CLI's view of h.
func (h *testHere) here() here { return here{getenv: h.getenv, getwd: h.getwd} }

// newTestHere is where a test's CLI starts: in a directory of its own, outside
// any checkout, with nothing in its environment but what is given.
func newTestHere(t *testing.T, env map[string]string) *testHere {
	t.Helper()
	h := &testHere{env: map[string]string{}, wd: t.TempDir()}
	maps.Copy(h.env, env)
	return h
}

// setenv sets the variable k of the environment the cluster's CLI runs in.
func (c *cluster) setenv(k, v string) { c.where.setenv(k, v) }

// chdir moves the cluster's CLI into dir.
func (c *cluster) chdir(dir string) { c.where.chdir(dir) }

// node is a worker: its engine, its server, its controller WebSocket tunnel,
// and what outlives a restart of it (its state directory, its volumes, its
// commands' units).
type node struct {
	c      *cluster
	peer   httpx.Peer
	dir    string
	cfg    worker.EngineConfig
	store  *fake.Store
	units  *fake.Units
	system *fake.System
	// cut, set, drops every call between the worker and the controller,
	// both ways, as a network partition would.
	cut atomic.Bool
	// tunnelHook, set, wraps the worker's handler of the calls the
	// controller relays to it over its tunnel: clients' calls, as the
	// controller passes them on.
	tunnelHook atomic.Pointer[func(http.Handler) http.Handler]
	// dropTunnel ends the worker's tunnel to the controller, which it
	// dials again at once, as a dropped connection does.
	dropTunnel atomic.Pointer[context.CancelFunc]
	// halted is set while the worker is stopped: the calls the
	// controller relays to it fail, as a stopped worker's would.
	halted atomic.Bool
	// follows counts the streams of output clients opened to it.
	follows atomic.Int64
	// createGate, set, holds every CreateWorkspace call until it is closed,
	// as a node slow to make a workspace does.
	createGate atomic.Pointer[chan struct{}]
	cluster    hotbedv1connect.ClusterServiceClient // the controller, as this worker
	follow     *worker.Follow                       // how it follows the controller's build; nil for not
	// reported is how its connection to the controller ended, each time.
	reported chan error

	mu     sync.Mutex
	engine *worker.Engine
	stop   func() // stops the engine and its connections, and waits
}

var fleetPeers = []httpx.Peer{
	asahi,
	{NodeID: "nMini", Hostname: "mini", Login: "ramon@"},
	{NodeID: "nOldpc", Hostname: "oldpc", Login: "ramon@"},
}

// The test worker also advertises the native host executor on macOS.
func noVMNodeReason() string {
	runtimes := "cladefs"
	if goruntime.GOOS == "darwin" {
		runtimes += " and host"
	}
	return "no node can take the run: asahimbp offers the " + runtimes + " runtime, not vm (--runtime)"
}

// newCluster is a controller with one worker, asahimbp.
func newCluster(t *testing.T, with ...func(*worker.EngineConfig)) *cluster {
	t.Helper()
	return newFleetWith(t, 1, clusterOpts{engine: with})
}

// newClusterWith is newCluster with opts.
func newClusterWith(t *testing.T, opts clusterOpts) *cluster {
	t.Helper()
	return newFleetWith(t, 1, opts)
}

// newControllerOnly is a controller with no workers, for tests of what the
// controller alone keeps (questions, reviews, memories, the board...).
func newControllerOnly(t *testing.T) *cluster {
	t.Helper()
	return newFleetWith(t, 0, clusterOpts{})
}

// newFleet is a controller with n workers: asahimbp, mini and oldpc.
func newFleet(t *testing.T, n int) *cluster {
	t.Helper()
	return newFleetWith(t, n, clusterOpts{})
}

// clusterOpts change a cluster before it starts.
type clusterOpts struct {
	engine []func(*worker.EngineConfig)
	server func(*testServerConfig)
	// follow is how a worker follows the controller's build at ctrl.
	follow func(ctrl string, hc *http.Client) *worker.Follow
}

func newFleetWith(t *testing.T, n int, opts clusterOpts) *cluster {
	t.Helper()
	h, releaseHarness, err := acquireCFHarness()
	if err != nil {
		t.Fatal(err)
	}
	// Registered first so LIFO cleanup releases the harness slot only after all
	// worker engines, tunnels, and proxy servers for this cluster have stopped.
	t.Cleanup(releaseHarness)
	doName := fmt.Sprintf("test-%d-%d", os.Getpid(), harnessSeq.Add(1))

	c := &cluster{
		t:       t,
		doName:  doName,
		harness: h,
		server:  &testServer{h: h, doName: doName},
		store:   &testStore{h: h, doName: doName},
	}
	c.clock = &clock{
		onChange: func(offset time.Duration) {
			if err := h.DoJSON(context.Background(), doName, http.MethodPost, "/__test/clock", map[string]any{
				"offsetMs": offset.Milliseconds(),
			}, nil); err != nil {
				t.Errorf("sync controller test clock: %v", err)
			}
		},
	}

	if opts.server != nil {
		opts.server(&c.serverCfg)
	}
	c.applyServerConfig()

	for i := range n {
		nd := &node{c: c, peer: fleetPeers[i], store: &fake.Store{Root: t.TempDir()}, units: &fake.Units{}, system: fake.NewSystem(), reported: make(chan error, 1)}
		nd.dir = filepath.Join(t.TempDir(), "worker")
		// Registered after the store and dir TempDirs (and before nd.halt) so
		// LIFO cleanup stops the engine first, then kills every surviving fake
		// unit and waits for its processes to exit before TempDir's RemoveAll
		// runs (board 7995).
		t.Cleanup(nd.units.Close)
		nd.cfg = worker.EngineConfig{
			Dir: nd.dir, NodeID: nd.peer.NodeID, Host: nd.peer.Hostname,
			Store: nd.store, BaseImage: fake.BaseImage(nd.store), Units: nd.units, System: nd.system,
			ControllerNodeID: controllerNode, AllowLocalRepos: true,
		}
		for _, w := range opts.engine {
			w(&nd.cfg)
		}
		c.nodes = append(c.nodes, nd)
	}

	target, err := url.Parse(h.URL())
	if err != nil {
		t.Fatal(err)
	}
	proxyTr := http.DefaultTransport.(*http.Transport).Clone()
	proxyTr.MaxIdleConnsPerHost = 16
	tracker := &proxyConnTracker{closes: map[string][]uintptr{}}
	baseDial := proxyTr.DialContext
	proxyTr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := baseDial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &trackedProxyConn{Conn: conn, tracker: tracker}, nil
	}
	// Registered before c.ctrlSrv.Close so LIFO cleanup drains in-flight
	// proxy requests first, then closes this cluster's idle upstream sockets.
	t.Cleanup(proxyTr.CloseIdleConnections)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = &loggingProxyTransport{base: proxyTr, t: t, tracker: tracker}
	proxy.FlushInterval = -1
	origDirector := proxy.Director
	proxy.Director = func(r *http.Request) {
		origDirector(r)
		r.Host = target.Host
	}
	var baseHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every test client says which node it is (peerClient): one that
		// does not is no test peer.
		if r.Header.Get("X-Hotbed-Node-Id") == "" {
			http.Error(w, "unknown test peer", http.StatusForbidden)
			return
		}
		r2 := r.Clone(r.Context())
		r2.Header.Set("X-Hotbed-Test-DO", doName)
		if r2.Header.Get("Authorization") == "" {
			r2.Header.Set("Authorization", "Bearer "+h.Token())
		}
		// Buffer non-streaming unary request bodies into *bytes.Reader so
		// net/http's transferWriter treats r2.Body as an in-memory reader
		// (isKnownInMemoryReader) and does NOT set FlushHeaders=true.
		// Otherwise ReverseProxy flushes headers before writing the body; if
		// workerd replies early (e.g. 400/404) and closes the socket while
		// persistConn.writeLoop is still flushing the body, writeLoop calls
		// pc.close(err) and tears down the socket mid-read of the error body
		// (boards 14501, 15007).
		if err := bufferUnaryRequestBody(r2); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		proxy.ServeHTTP(w, r2)
	})
	c.handler.Store(&baseHandler)
	c.ctrl = &switchboard{
		next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			(*c.handler.Load()).ServeHTTP(w, r)
		}),
	}
	c.ctrlSrv = httptest.NewServer(c.ctrl)
	t.Cleanup(c.ctrlSrv.Close)
	ctrl := strings.TrimPrefix(c.ctrlSrv.URL, "http://")

	for _, nd := range c.nodes {
		hc := &http.Client{Transport: partition{next: peerClient(nd.peer).Transport, cut: func(string) bool { return nd.cut.Load() }}}
		if nd.cluster, _, err = api.Controller(ctrl, hc); err != nil {
			t.Fatal(err)
		}
		if nd.cfg.GitAuth == nil || nd.cfg.FalsimClient == nil {
			conn, err := api.Dial(ctrl, api.DefaultPort, hc)
			if err != nil {
				t.Fatal(err)
			}
			if nd.cfg.GitAuth == nil {
				nd.cfg.GitAuth = hotbedv1connect.NewGitAuthServiceClient(conn)
			}
			if nd.cfg.FalsimClient == nil {
				nd.cfg.FalsimClient = hotbedv1connect.NewFalsimServiceClient(conn)
			}
		}
		if nd.cfg.FalsimHTTPClient == nil {
			nd.cfg.FalsimHTTPClient = hc
		}
		if nd.cfg.ControllerURL == "" {
			nd.cfg.ControllerURL = c.ctrlSrv.URL
		}
		// Joining is not cut off: it is how a worker comes to be.
		joiner, _, err := api.Controller(ctrl, peerClient(nd.peer))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := joiner.Join(t.Context(), &pb.JoinRequest{}); err != nil {
			t.Fatal(err)
		}
		if opts.follow != nil {
			nd.follow = opts.follow(ctrl, peerClient(nd.peer))
		}
		nd.start()
		t.Cleanup(nd.halt)
	}
	if n > 0 {
		c.asWorker, c.reported = c.nodes[0].cluster, c.nodes[0].reported
	}
	// Send an initial heartbeat synchronously so every node is online with its
	// resources populated before the test starts, avoiding CPU-load races
	// against worker.Connect's first background heartbeat (board 7949).
	// Skip when follow is configured so Connect drives the follow check itself.
	if opts.follow == nil {
		c.heartbeat()
	}

	// Sessions start in the tests' project unless a test names another.
	if _, err := c.store.AddProject(t.Context(), "test", nil, &pb.Stamp{At: time.Now().UnixMilli(), Reason: "the tests' project"}); err != nil {
		t.Fatal(err)
	}
	// Where the tests run says nothing of where sessions bind: they start
	// outside any T3 thread or checkout, so a session binds to nothing and
	// a command names its session, unless a test goes somewhere itself.
	c.where = newTestHere(t, map[string]string{"HOTBED_PROJECT": "test"})
	c.cli = deps{
		here:       c.where.here(),
		controller: at(ctrl),
		// The CLI runs on the laptop: its calls come from the laptop.
		http: recording(peerClient(laptop)), stream: recording(peerClient(laptop)), cache: t.TempDir(),
		silence:      api.StreamSilence,
		sessionsFile: filepath.Join(t.TempDir(), "sessions.json"),
		exe:          func() (string, error) { return "", errors.New("the tests' client has no binary to upgrade") },
		reexec:       func(...string) error { return errors.New("the tests' client runs nothing") },
	}
	return c
}

func (c *cluster) applyServerConfig() {
	c.t.Helper()
	// The controller's maintenance alarm runs on the wall clock, not the
	// tests' clock: paused, it never races a test that jumps the clock or
	// drives maintenance itself (testServer's ticks).
	payload := map[string]any{"maintenanceAlarm": false}
	if c.serverCfg.WakeWait > 0 {
		payload["wakeWaitMs"] = c.serverCfg.WakeWait.Milliseconds()
	}
	if c.serverCfg.ReconnectWait > 0 {
		payload["reconnectWaitMs"] = c.serverCfg.ReconnectWait.Milliseconds()
	}
	if c.serverCfg.AllowLocalRepos != nil {
		payload["allowLocalRepos"] = *c.serverCfg.AllowLocalRepos
	}
	if c.serverCfg.UpdatesRepo != "" {
		payload["updatesRepo"] = c.serverCfg.UpdatesRepo
	}
	if c.serverCfg.UpdatesAPIBase != "" {
		payload["updatesApiBase"] = c.serverCfg.UpdatesAPIBase
	}
	if c.serverCfg.UpdatesDownloadBase != "" {
		payload["updatesDownloadBase"] = c.serverCfg.UpdatesDownloadBase
	}
	if c.serverCfg.UpdatesToken != "" {
		payload["updatesToken"] = c.serverCfg.UpdatesToken
	}
	if c.serverCfg.ControllerBuild > 0 {
		payload["controllerBuild"] = c.serverCfg.ControllerBuild
	}
	if c.serverCfg.ControllerCommit != "" {
		payload["controllerCommit"] = c.serverCfg.ControllerCommit
	}
	if c.serverCfg.ControllerSha256Sums != "" {
		payload["controllerSha256Sums"] = c.serverCfg.ControllerSha256Sums
	}
	if c.serverCfg.Build > 0 && c.serverCfg.Builds != nil {
		mb, err := buildMockPayload(c.serverCfg.Builds, c.serverCfg.Build)
		if err != nil {
			c.t.Fatal(err)
		}
		payload["mockBuild"] = mb
	}
	var res struct {
		OK        bool   `json:"ok"`
		ClusterID string `json:"clusterId"`
	}
	if err := c.harness.DoJSON(c.t.Context(), c.doName, http.MethodPost, "/__test/config", payload, &res); err != nil {
		c.t.Fatal(err)
	}
	if res.ClusterID != "" {
		c.id = res.ClusterID
	}
}

// partition fails the calls of a client while cut says the destination is
// cut off, as an unreachable machine would.
type partition struct {
	next http.RoundTripper
	cut  func(addr string) bool
}

func (p partition) RoundTrip(r *http.Request) (*http.Response, error) {
	if p.cut(r.URL.Host) {
		return nil, errors.New("network is unreachable")
	}
	return p.next.RoundTrip(r)
}

// bufferUnaryRequestBody reads non-streaming request bodies up to maxBytes into
// an in-memory *bytes.Reader so http.Transport sends headers and body together
// without FlushHeaders=true.
func bufferUnaryRequestBody(r *http.Request) error {
	const maxBytes = 16 << 20
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return nil
	}
	if r.Header.Get("Upgrade") != "" {
		return nil
	}
	// Connect frames both request and response when either direction streams.
	// For server streams the sole request can still be buffered. Otherwise
	// writeLoop can close the upstream connection mid-response while flushing
	// the chunk terminator. Leave unknown and client-streaming calls alone.
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/connect+") {
		name := strings.ReplaceAll(strings.TrimPrefix(r.URL.Path, "/"), "/", ".")
		desc, _ := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
		method, ok := desc.(protoreflect.MethodDescriptor)
		if !ok || method.IsStreamingClient() {
			return nil
		}
	}
	if r.ContentLength > maxBytes {
		return nil
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if len(buf) > maxBytes {
		r.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(buf), r.Body),
			Closer: r.Body,
		}
		return nil
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(buf))
	r.ContentLength = int64(len(buf))
	r.TransferEncoding = nil
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf)), nil
	}
	return nil
}

// loggingProxyTransport isolates each cluster's upstream Miniflare transport
// from http.DefaultTransport and logs the RPC path, HTTP status, encoding, and
// request context state if an upstream body read fails mid-response (boards
// 14501, 15007).
type proxyConnTracker struct {
	mu     sync.Mutex
	closes map[string][]uintptr
}

func (p *proxyConnTracker) recordClose(localAddr string) {
	var pcs [12]uintptr
	n := goruntime.Callers(3, pcs[:])
	stack := append([]uintptr(nil), pcs[:n]...)
	p.mu.Lock()
	p.closes[localAddr] = stack
	p.mu.Unlock()
}

func (p *proxyConnTracker) closeStackFor(errStr string) string {
	p.mu.Lock()
	var matched []uintptr
	for addr, pcs := range p.closes {
		if strings.Contains(errStr, addr) {
			matched = pcs
			break
		}
	}
	p.mu.Unlock()
	if len(matched) == 0 {
		return ""
	}
	frames := goruntime.CallersFrames(matched)
	var b strings.Builder
	for {
		fr, more := frames.Next()
		if b.Len() > 0 {
			b.WriteString(" <- ")
		}
		fmt.Fprintf(&b, "%s:%d", fr.Function, fr.Line)
		if !more {
			break
		}
	}
	return b.String()
}

type trackedProxyConn struct {
	net.Conn
	tracker *proxyConnTracker
	once    sync.Once
}

func (c *trackedProxyConn) Close() error {
	c.once.Do(func() {
		if c.tracker != nil && c.LocalAddr() != nil {
			c.tracker.recordClose(c.LocalAddr().String())
		}
	})
	return c.Conn.Close()
}

type loggingProxyTransport struct {
	base    http.RoundTripper
	t       *testing.T
	tracker *proxyConnTracker
}

func (l *loggingProxyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.base.RoundTrip(r)
	if err != nil || resp == nil || resp.Body == nil || resp.StatusCode == http.StatusSwitchingProtocols {
		return resp, err
	}
	resp.Body = &loggingProxyBody{
		ReadCloser: resp.Body,
		t:          l.t,
		tracker:    l.tracker,
		method:     r.Method,
		path:       r.URL.Path,
		status:     resp.StatusCode,
		encoding:   resp.Header.Get("Content-Encoding"),
		ctx:        r.Context(),
	}
	return resp, nil
}

type loggingProxyBody struct {
	io.ReadCloser
	t        *testing.T
	tracker  *proxyConnTracker
	method   string
	path     string
	status   int
	encoding string
	ctx      context.Context
	logged   bool
}

func (b *loggingProxyBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && !(errors.Is(err, context.Canceled) && b.ctx.Err() != nil) && !b.logged {
		b.logged = true
		var closeStack string
		if b.tracker != nil {
			closeStack = b.tracker.closeStackFor(err.Error())
		}
		b.t.Logf("fleet proxy upstream body read error: %s %s status=%d encoding=%q ctxErr=%v err=%v closeStack=%q",
			b.method, b.path, b.status, b.encoding, b.ctx.Err(), err, closeStack)
	}
	return n, err
}

// restart rebuilds the controller DO's in-memory runtime from its SQLite
// database, as a deploy/eviction does: whatever it knows must come from there.
func (c *cluster) restart() {
	c.t.Helper()
	if err := c.harness.DoJSON(c.t.Context(), c.doName, http.MethodPost, "/__test/restart", map[string]any{}, nil); err != nil {
		c.t.Fatal(err)
	}
	c.applyServerConfig()
}

// engine is the first worker's engine as it is now.
func (c *cluster) engine() *worker.Engine {
	c.t.Helper()
	if len(c.nodes) == 0 {
		c.t.Fatal("the cluster has no workers (newControllerOnly): its test needs one")
	}
	return c.nodes[0].eng()
}

func (nd *node) eng() *worker.Engine {
	nd.mu.Lock()
	defer nd.mu.Unlock()
	return nd.engine
}

// start opens the worker's engine on its state directory and runs it, its
// heartbeat/event connection, and its reverse-RPC WebSocket tunnel to the
// controller.
func (nd *node) start() {
	t := nd.c.t
	eng, err := worker.NewEngine(t.Context(), nd.cfg)
	if err != nil {
		t.Fatal(err)
	}
	shellSrv := worker.NewShellServer(eng)
	eng.SetShellServer(shellSrv)
	nd.halted.Store(false)

	ctrlURL := nd.c.ctrlSrv.URL
	tunnelWrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if nd.halted.Load() || nd.cut.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":"unavailable","message":"network is unreachable"}`))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/FollowLog") {
				nd.follows.Add(1)
			}
			if gate := nd.createGate.Load(); gate != nil && strings.HasSuffix(r.URL.Path, "/CreateWorkspace") {
				<-*gate
			}
			if hook := nd.tunnelHook.Load(); hook != nil {
				(*hook)(next).ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Add(3)
	// Read here, not in the goroutine: the controller's restart rewrites it
	// from the test's goroutine.
	clusterID := nd.c.id
	eng.HoldUntilHeard()
	go func() { defer wg.Done(); eng.Run(ctx) }()
	go func() {
		defer wg.Done()
		err := worker.Connect(ctx, eng, nd.cluster, clusterID, nd.follow)
		select {
		case nd.reported <- err:
		default: // an earlier end not read yet
		}
	}()
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			tctx, drop := context.WithCancel(ctx)
			nd.dropTunnel.Store(&drop)
			_ = worker.TunnelWithMiddleware(
				tctx,
				eng,
				ctrlURL,
				nd.c.harness.Token(),
				nd.peer,
				controllerNode,
				"ramon@",
				peerClient(nd.peer),
				tunnelWrap,
			)
			drop()
		}
	}()
	nd.mu.Lock()
	nd.engine = eng
	nd.stop = func() {
		cancel()
		_ = shellSrv.Close()
		wg.Wait()
		eng.Close()
	}
	nd.mu.Unlock()

	// Wait for the worker's reverse-RPC WebSocket tunnel to register with the
	// controller DO before returning so controller->worker RPCs never race boot.
	nd.c.ctrl.mu.Lock()
	ctrlDown := nd.c.ctrl.down
	nd.c.ctrl.mu.Unlock()
	if !ctrlDown && !nd.cut.Load() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			ids, err := nd.c.store.ConnectedWorkers(t.Context())
			if err == nil && slices.Contains(ids, nd.peer.NodeID) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("worker %s (%s) never registered its controller WebSocket tunnel", nd.peer.Hostname, nd.peer.NodeID)
	}
}

// halt stops the worker; its commands run on, as systemd units do.
func (nd *node) halt() {
	nd.halted.Store(true)
	nd.mu.Lock()
	stop := nd.stop
	nd.stop = nil
	nd.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// restart stops the worker and starts it again on the same state, as a
// deploy does.
func (nd *node) restart() {
	nd.halt()
	nd.start()
}

// wipe restarts the worker without its database, as if it were lost: its
// volumes and its commands' units are still there.
func (nd *node) wipe() {
	nd.halt()
	for _, f := range []string{"worker.db", "worker.db-wal", "worker.db-shm"} {
		if err := os.Remove(filepath.Join(nd.dir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			nd.c.t.Fatal(err)
		}
	}
	nd.start()
}

func TestBufferUnaryRequestBody(t *testing.T) {
	t.Parallel()

	// Unary request with a non-in-memory reader gets buffered with exact
	// ContentLength and GetBody so http.Transport never splits headers/body
	// with FlushHeaders=true.
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(`{"sessionId":"no-such"}`))
		_ = pw.Close()
	}()
	req := httptest.NewRequest(http.MethodPost, "/hotbed.v1.BoardService/ClaimBoardTask", pr)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}

	if err := bufferUnaryRequestBody(req); err != nil {
		t.Fatalf("bufferUnaryRequestBody: %v", err)
	}
	if req.ContentLength != int64(len(`{"sessionId":"no-such"}`)) {
		t.Fatalf("ContentLength = %d, want %d", req.ContentLength, len(`{"sessionId":"no-such"}`))
	}
	if req.TransferEncoding != nil {
		t.Fatalf("TransferEncoding = %v, want nil", req.TransferEncoding)
	}
	if req.GetBody == nil {
		t.Fatal("GetBody is nil, want replayable reader")
	}
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != `{"sessionId":"no-such"}` {
		t.Fatalf("body = %q, want %q", got, `{"sessionId":"no-such"}`)
	}

	// Connect uses the same content type when only the response streams.
	// The caller closes its single request before reading the first reply.
	for _, path := range []string{hotbedv1connect.WorkspaceServiceTraceCommandProcedure, hotbedv1connect.WorkspaceServiceSampleCommandProcedure} {
		body := []byte{0, 0, 0, 0, 1, 42}
		r := httptest.NewRequest(http.MethodPost, path, io.NopCloser(bytes.NewReader(body)))
		r.Header.Set("Content-Type", "application/connect+proto")
		r.TransferEncoding = []string{"chunked"}
		if err := bufferUnaryRequestBody(r); err != nil {
			t.Fatal(err)
		}
		if r.ContentLength != int64(len(body)) || len(r.TransferEncoding) != 0 || r.GetBody == nil {
			t.Fatalf("%s: single request still chunked", path)
		}
		got, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("%s: body %x, err %v", path, got, err)
		}
	}
	// Client streams stay open while the receiver starts to consume them.
	streamPR := io.NopCloser(strings.NewReader("pending"))
	streamReq := httptest.NewRequest(http.MethodPost, hotbedv1connect.WorkspaceServiceSyncProcedure, streamPR)
	streamReq.Header.Set("Content-Type", "application/connect+proto")
	streamReq.ContentLength = -1
	if err := bufferUnaryRequestBody(streamReq); err != nil {
		t.Fatalf("bufferUnaryRequestBody(stream): %v", err)
	}
	if streamReq.Body != streamPR {
		t.Fatal("streaming request body was unexpectedly replaced")
	}
	if remaining, err := io.ReadAll(streamPR); err != nil || string(remaining) != "pending" {
		t.Fatalf("stream consumed by proxy: remaining %q, err %v", remaining, err)
	}
}
