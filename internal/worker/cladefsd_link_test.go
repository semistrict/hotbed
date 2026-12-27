package worker

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/cladefs"
	"github.com/semistrict/hotbed/internal/daemonlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
)

// fakeLinkCladefsd is a cladefsd whose incarnation the test changes, as a
// restart does, and that records what the worker applies to it.
type fakeLinkCladefsd struct {
	cladefsdv1.CladefsdClient
	incarnation     uint64
	down            bool
	probe           func(*cladefsdv1.GetCellDiskUsageRequest) error
	decommissionErr error
	setScopedPeers  [][]string
	decommission    []uint64
}

func (f *fakeLinkCladefsd) GetStats(context.Context, *cladefsdv1.GetStatsRequest, ...grpc.CallOption) (*cladefsdv1.GetStatsResponse, error) {
	if f.down {
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	return &cladefsdv1.GetStatsResponse{Incarnation: f.incarnation}, nil
}

func (f *fakeLinkCladefsd) GetCounters(context.Context, *cladefsdv1.GetCountersRequest, ...grpc.CallOption) (*cladefsdv1.GetCountersResponse, error) {
	if f.down {
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	return &cladefsdv1.GetCountersResponse{}, nil
}

func (f *fakeLinkCladefsd) SetScopedPeers(_ context.Context, req *cladefsdv1.SetScopedPeersRequest, _ ...grpc.CallOption) (*cladefsdv1.SetPeersResponse, error) {
	if f.down {
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	var addresses []string
	for _, p := range req.GetPeers() {
		// The real daemon drops a peer of another site than its own, which
		// hotbed's label of the node is not.
		if p.Site != nil {
			return nil, status.Errorf(codes.InvalidArgument, "peer %s names site %q", p.GetAddress(), p.GetSite())
		}
		addresses = append(addresses, p.GetAddress())
	}
	f.setScopedPeers = append(f.setScopedPeers, addresses)
	return &cladefsdv1.SetPeersResponse{}, nil
}

func (f *fakeLinkCladefsd) DecommissionHost(_ context.Context, req *cladefsdv1.DecommissionHostRequest, _ ...grpc.CallOption) (*cladefsdv1.DecommissionHostResponse, error) {
	f.decommission = append(f.decommission, req.GetIncarnation())
	if f.decommissionErr != nil {
		return nil, f.decommissionErr
	}
	return &cladefsdv1.DecommissionHostResponse{}, nil
}

// A cladefsd that restarts behind the worker's back (systemd after it died,
// or an upgrade whose reconnect gave up before it answered) comes back with
// a new incarnation and no peers: the next heartbeat must report the new
// incarnation and apply the scoped peer mesh again via SetScopedPeers (never
// legacy SetPeers), and decommission again what only the old daemon had done.
func TestCladefsdLinkFollowsARestartedDaemon(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := &fakeLinkCladefsd{incarnation: 7}
	st, err := cladefs.NewStore(ctx, cladefs.Config{CellRoot: t.TempDir()}, api, nil, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	const me = "10.0.0.1:9185"
	const site = "home-lan"
	scoped := []*pb.CladefsPeerEndpoint{
		{Address: "10.0.0.2:9185", Site: site},
		{Address: me, Site: site},
	}
	b := newVMBackend("", statedir.VMConfig{CladefsPeerAddr: me, CladefsPeerSite: site})
	b.link = cladefsdLink{incarnation: 7}
	b.store.Store(st)

	b.ApplyHeartbeat(ctx, scoped, nil, []uint64{3}, nil)
	b.ApplyHeartbeat(ctx, scoped, nil, []uint64{3}, nil)
	want := [][]string{{me, "10.0.0.2:9185"}}
	if !slices.EqualFunc(api.setScopedPeers, want, slices.Equal[[]string]) || !slices.Equal(api.decommission, []uint64{3}) {
		t.Fatalf("before the restart: SetScopedPeers %v, DecommissionHost %v; want %v once and [3] once", api.setScopedPeers, api.decommission, want)
	}

	// Down for a while: nothing is forgotten, nothing applied.
	api.down = true
	b.ApplyHeartbeat(ctx, scoped, nil, nil, nil)
	if _, inc, _, _ := b.HeartbeatMeta(); inc != 7 || len(api.setScopedPeers) != 1 {
		t.Fatalf("while down: incarnation %d, SetScopedPeers %v; want 7 and no new call", inc, api.setScopedPeers)
	}

	api.down, api.incarnation = false, 8
	b.ApplyHeartbeat(ctx, scoped, nil, []uint64{3}, nil)
	if _, inc, _, _ := b.HeartbeatMeta(); inc != 8 {
		t.Fatalf("incarnation after the restart = %d, want 8", inc)
	}
	want = append(want, want[0])
	if !slices.EqualFunc(api.setScopedPeers, want, slices.Equal[[]string]) || !slices.Equal(api.decommission, []uint64{3, 3}) {
		t.Fatalf("after the restart: SetScopedPeers %v, DecommissionHost %v; want %v and [3 3]", api.setScopedPeers, api.decommission, want)
	}
	if got := b.link.Peers(); !slices.Equal(got, []string{me, "10.0.0.2:9185"}) {
		t.Fatalf("applied peers = %v, want %v", got, []string{me, "10.0.0.2:9185"})
	}
}

// Standalone zero-ingress nodes set CladefsPeerSite without CladefsPeerAddr
// and must never invoke SetScopedPeers or SetPeers.
func TestCladefsdLinkSkipsSetScopedPeersOnStandaloneNode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	api := &fakeLinkCladefsd{incarnation: 9}
	st, err := cladefs.NewStore(ctx, cladefs.Config{CellRoot: t.TempDir()}, api, nil, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	b := newVMBackend("", statedir.VMConfig{CladefsPeerSite: "vultr-cdg"})
	b.link = cladefsdLink{incarnation: 9}
	b.store.Store(st)

	scoped := []*pb.CladefsPeerEndpoint{{Address: "10.0.0.1:9185", Site: "vultr-cdg"}}
	b.ApplyHeartbeat(ctx, scoped, []string{"10.0.0.1:9185"}, nil, nil)
	if len(api.setScopedPeers) != 0 {
		t.Fatalf("standalone node called peer RPCs: scoped=%v; want none", api.setScopedPeers)
	}
	if got := b.PeerSite(); got != "vultr-cdg" {
		t.Fatalf("PeerSite = %q, want vultr-cdg", got)
	}
}

func TestCladefsdLinkBacksOffFailedDecommissionHost(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC)
	api := &fakeLinkCladefsd{
		incarnation:     10,
		decommissionErr: status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
	}
	st, err := cladefs.NewStore(ctx, cladefs.Config{CellRoot: t.TempDir()}, api, nil, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	b := newVMBackend("", statedir.VMConfig{})
	b.link = cladefsdLink{incarnation: 10, now: func() time.Time { return now }}
	b.store.Store(st)

	// First failure triggers initial 30s backoff; heartbeats within 30s skip it.
	b.ApplyHeartbeat(ctx, nil, nil, []uint64{42}, nil)
	now = now.Add(10 * time.Second)
	b.ApplyHeartbeat(ctx, nil, nil, []uint64{42}, nil)
	if len(api.decommission) != 1 {
		t.Fatalf("decommission calls during 30s backoff = %v, want 1 call", api.decommission)
	}

	// Past 30s: retried once, then backed off for 60s.
	now = now.Add(25 * time.Second)
	b.ApplyHeartbeat(ctx, nil, nil, []uint64{42}, nil)
	now = now.Add(45 * time.Second)
	b.ApplyHeartbeat(ctx, nil, nil, []uint64{42}, nil)
	if len(api.decommission) != 2 {
		t.Fatalf("decommission calls during 60s backoff = %v, want 2 calls", api.decommission)
	}

	// Past 60s and daemon recovers: succeeds and marks incarnation decommissioned.
	api.decommissionErr = nil
	now = now.Add(20 * time.Second)
	b.ApplyHeartbeat(ctx, nil, nil, []uint64{42}, nil)
	now = now.Add(time.Hour)
	b.ApplyHeartbeat(ctx, nil, nil, []uint64{42}, nil)
	if len(api.decommission) != 3 {
		t.Fatalf("decommission calls after recovery = %v, want 3 calls", api.decommission)
	}
}

func (f *fakeLinkCladefsd) GetCellDiskUsage(_ context.Context, req *cladefsdv1.GetCellDiskUsageRequest, _ ...grpc.CallOption) (*cladefsdv1.GetCellDiskUsageResponse, error) {
	if f.probe != nil {
		if err := f.probe(req); err != nil {
			return nil, err
		}
	}
	return &cladefsdv1.GetCellDiskUsageResponse{ChargedBytes: 123}, nil
}

func TestCladefsdLinkProbesDiskUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	calls := make(chan uint64, 8)
	replies := make(chan codes.Code, 8)
	api := &fakeLinkCladefsd{incarnation: 7, probe: func(req *cladefsdv1.GetCellDiskUsageRequest) error {
		calls <- req.GetCell()
		return status.Error(<-replies, "probe")
	}}
	st, err := cladefs.NewStore(ctx, cladefs.Config{CellRoot: t.TempDir()}, api, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	l := cladefsdLink{now: func() time.Time { return now }}
	beat := func() { l.sync(ctx, st, "", nil, nil, nil) }
	check := func(code codes.Code, want bool) {
		t.Helper()
		beat()
		select {
		case cell := <-calls:
			if cell == 0 {
				t.Fatal("invalid probe cell")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing disk usage probe")
		}
		replies <- code
		deadline := time.Now().Add(3 * time.Second)
		for l.diskProbe.pending != nil && time.Now().Before(deadline) {
			beat()
			time.Sleep(time.Millisecond)
		}
		if l.diskProbe.pending != nil || l.diskProbe.supported != want {
			t.Fatalf("%v: probe %+v, want supported=%v", code, l.diskProbe, want)
		}
	}
	check(codes.Unavailable, false)
	now = now.Add(time.Minute)
	check(codes.Unimplemented, false)
	now = now.Add(time.Minute)
	beat()
	if l.diskProbe.pending != nil {
		t.Fatal("repeated probe on unchanged daemon")
	}
	api.incarnation++
	check(codes.NotFound, true)
	api.down = true
	beat()
	api.down = false
	check(codes.OK, true)
	api.incarnation++
	check(codes.PermissionDenied, false)

	// The old daemon answered after the last heartbeat. Never attribute that
	// success to a replacement daemon, even if the Store stayed connected.
	late := make(chan codes.Code, 1)
	late <- codes.OK
	l.diskProbe.pending = late
	api.incarnation++
	check(codes.Unimplemented, false)
}

type testLogCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *testLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *testLogCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.records = append(c.records, r.Clone())
	c.mu.Unlock()
	return nil
}
func (c *testLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *testLogCapture) WithGroup(string) slog.Handler      { return c }

func (c *testLogCapture) count(level slog.Level, msg string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.records {
		if r.Level == level && r.Message == msg {
			n++
		}
	}
	return n
}

func TestCladefsdOutageRateLimitsWarningsAndSkipsPeerCalls(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 12, 23, 19, 0, 0, 0, time.UTC)
	logs := &testLogCapture{}
	logger := slog.New(logs)

	api := &fakeLinkCladefsd{incarnation: 11, down: true}
	st, err := cladefs.NewStore(ctx, cladefs.Config{CellRoot: t.TempDir()}, api, nil, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	const me = "10.0.0.1:9185"
	const site = "home-lan"
	scoped := []*pb.CladefsPeerEndpoint{{Address: me, Site: site}}

	b := newVMBackend("", statedir.VMConfig{CladefsPeerAddr: me, CladefsPeerSite: site})
	b.link = cladefsdLink{
		incarnation: 11,
		now:         func() time.Time { return now },
		incarnationWarn: daemonlog.RepeatLimiter{
			Interval: 5 * time.Minute,
			Logger:   logger,
		},
	}
	b.metricsWarn = daemonlog.RepeatLimiter{
		Interval: 5 * time.Minute,
		Now:      func() time.Time { return now },
		Logger:   logger,
	}
	b.store.Store(st)

	// 10 consecutive heartbeats while cladefsd is down: 1 warning each, and
	// no SetScopedPeers or DecommissionHost calls attempted while Incarnation fails.
	for range 10 {
		b.ApplyHeartbeat(ctx, scoped, nil, []uint64{42}, nil)
		_, _ = b.SampleObjectStore(ctx)
		now = now.Add(5 * time.Second)
	}
	if len(api.setScopedPeers) != 0 || len(api.decommission) != 0 {
		t.Fatalf("while down: setScopedPeers=%v decommission=%v, want none", api.setScopedPeers, api.decommission)
	}
	if got := logs.count(slog.LevelWarn, "read cladefsd incarnation"); got != 1 {
		t.Fatalf("incarnation warnings = %d, want 1", got)
	}
	if got := logs.count(slog.LevelWarn, "sample cladefsd object-store counters"); got != 1 {
		t.Fatalf("metrics warnings = %d, want 1", got)
	}

	// Past 5m: one reminder each.
	now = now.Add(5 * time.Minute)
	b.ApplyHeartbeat(ctx, scoped, nil, []uint64{42}, nil)
	_, _ = b.SampleObjectStore(ctx)
	if got := logs.count(slog.LevelWarn, "read cladefsd incarnation"); got != 2 {
		t.Fatalf("incarnation warnings after reminder = %d, want 2", got)
	}
	if got := logs.count(slog.LevelWarn, "sample cladefsd object-store counters"); got != 2 {
		t.Fatalf("metrics warnings after reminder = %d, want 2", got)
	}

	// Recovery logs INFO once and immediately applies peers + decommission
	// (no backoff wasted during outage).
	api.down = false
	api.incarnation = 12
	now = now.Add(5 * time.Second)
	b.ApplyHeartbeat(ctx, scoped, nil, []uint64{42}, nil)
	if _, err := b.SampleObjectStore(ctx); err != nil {
		t.Fatalf("SampleObjectStore after recovery: %v", err)
	}
	if len(api.setScopedPeers) != 1 || !slices.Equal(api.decommission, []uint64{42}) {
		t.Fatalf("after recovery: setScopedPeers=%v decommission=%v, want 1 and [42]", api.setScopedPeers, api.decommission)
	}
	if got := logs.count(slog.LevelInfo, "cladefsd incarnation recovered"); got != 1 {
		t.Fatalf("incarnation recovery logs = %d, want 1", got)
	}
	if got := logs.count(slog.LevelInfo, "cladefsd object-store counters recovered"); got != 1 {
		t.Fatalf("metrics recovery logs = %d, want 1", got)
	}
}
