package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/sysinfo"
)

// reclaimingUnits wraps fake.Units to simulate Linux cgroup memory.reclaim
// pushing anonymous RAM to swap, with optional error injection, partial-reclaim
// floor (leaveAnon), and physical memory accounting on sys.
type reclaimingUnits struct {
	*fake.Units
	mu         sync.Mutex
	reclaimErr error
	leaveAnon  int64
	sys        *fake.System
}

func (u *reclaimingUnits) Reclaim(cgroup string, n int64) error {
	u.mu.Lock()
	err := u.reclaimErr
	leave := u.leaveAnon
	sys := u.sys
	u.mu.Unlock()
	if err != nil {
		return err
	}
	m, merr := u.Units.Memory(cgroup)
	if merr != nil {
		return merr
	}
	reclaimable := max(int64(0), m.Anon-leave)
	moved := min(n, reclaimable)
	if moved <= 0 {
		return nil
	}
	name := strings.TrimSuffix(filepath.Base(cgroup), ".service")
	u.Units.SetAnon(name, m.Anon-moved)
	u.Units.SetSwap(name, m.Swap+moved)
	if sys != nil {
		cur, _ := sys.Meminfo()
		sys.SetUsed(max(int64(0), cur.Used()-moved))
	}
	return nil
}

func parkReclaimEngine(t *testing.T) (*Engine, *reclaimingUnits, *fake.System, *time.Time) {
	t.Helper()
	baseUnits := &fake.Units{}
	sys := fake.NewSystem()
	units := &reclaimingUnits{Units: baseUnits}
	store := &fake.Store{Root: t.TempDir()}
	now := time.Unix(1795400000, 0)
	e, err := NewEngine(t.Context(), EngineConfig{
		Dir: t.TempDir(), NodeID: "n", Host: "asahimbp",
		Store: store, BaseImage: fake.BaseImage(store), Units: units, System: sys, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	for _, w := range []string{"a", "b", "c"} {
		if err := os.MkdirAll(filepath.Join(store.Path("ws/"+w), "work", "app"), 0o755); err != nil {
			t.Fatal(err)
		}
		e.workspaces[w] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: w, Project: "app", Repos: []*pb.WorkspaceRepo{{Repo: "app"}}, State: idle}, Volume: "ws/" + w}}
	}
	return e, units, sys, &now
}

func startWithLimits(t *testing.T, e *Engine, units *fake.Units, now *time.Time, id, ws, kind string, limits *pb.CommandLimits) *command {
	t.Helper()
	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: id, WorkspaceId: ws, Args: []string{"sleep", "60"}, Kind: kind, Limits: limits,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+id) })
	e.step(t.Context())
	if s := e.state(id); s != running {
		t.Fatalf("%s is %v (%q), want running", id, s, e.commands[id].cmd().Reason)
	}
	return e.commands[id]
}

// TestSamePriorityDoesNotPreempt verifies that commands of equal priority do
// not preempt each other and follow normal FIFO / memory rules.
func TestSamePriorityDoesNotPreempt(t *testing.T) {
	t.Parallel()
	e, units, _, now := parkEngine(t)
	_ = startWithLimits(t, e, units, now, "norm-1", "a", "build", &pb.CommandLimits{Priority: 10})
	units.SetAnon("hotbed-norm-1", 15<<30)
	*now = now.Add(time.Second)
	e.step(t.Context())

	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: "norm-2", WorkspaceId: "b", Args: []string{"sleep", "60"}, Kind: "build",
		Limits: &pb.CommandLimits{Priority: 10},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-norm-2") })
	e.step(t.Context())

	if s1, s2 := e.state("norm-1"), e.state("norm-2"); s1 != running || s2 != queued {
		t.Fatalf("same priority: norm-1=%v norm-2=%v, want running/queued", s1, s2)
	}
}

// TestQueueAdmissionOrdersByPriorityThenFIFO verifies that higher-priority
// queued commands are admitted ahead of earlier-queued lower-priority commands.
func TestQueueAdmissionOrdersByPriorityThenFIFO(t *testing.T) {
	t.Parallel()
	e, units, _, now := parkEngine(t)
	// Queue low first (t+1), then high (t+2), each estimating 12 GiB on a 16 GiB
	// node (pooled growth √(12²+12²) = 17.0 GiB > 16 GiB admitLimit, so only one can start at once).
	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: "q-low", WorkspaceId: "a", Args: []string{"sleep", "60"},
		Limits:   &pb.CommandLimits{Priority: -10},
		Estimate: &pb.CommandEstimate{MemoryBytes: 12 << 30},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-q-low") })

	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: "q-high", WorkspaceId: "b", Args: []string{"sleep", "60"},
		Limits:   &pb.CommandLimits{Priority: 10},
		Estimate: &pb.CommandEstimate{MemoryBytes: 12 << 30},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-q-high") })

	e.admit(t.Context())
	if sHigh, sLow := e.state("q-high"), e.state("q-low"); sHigh != running || sLow != queued {
		t.Fatalf("queue admission order: q-high=%v q-low=%v, want running/queued", sHigh, sLow)
	}
}

// TestPriorityDoesNotBypassMemoryPressureAndRejectsOutOfRange verifies that
// urgent commands cannot preempt past a node-wide memory pressure hold and
// that Exec rejects out-of-range priorities.
func TestPriorityDoesNotBypassMemoryPressureAndRejectsOutOfRange(t *testing.T) {
	t.Parallel()
	e, units, sys, now := parkEngine(t)

	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: "bad-hi", WorkspaceId: "a", Args: []string{"sleep", "1"},
		Limits: &pb.CommandLimits{Priority: 101},
	}); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("priority 101 err = %v, want INVALID_ARGS", err)
	}
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: "bad-lo", WorkspaceId: "a", Args: []string{"sleep", "1"},
		Limits: &pb.CommandLimits{Priority: -101},
	}); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Fatalf("priority -101 err = %v, want INVALID_ARGS", err)
	}

	_ = startWithLimits(t, e, units, now, "low-1", "a", "build", &pb.CommandLimits{Priority: -10})
	sys.Psi = 30
	e.Sample()

	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: "urgent-1", WorkspaceId: "b", Args: []string{"sleep", "60"},
		Limits: &pb.CommandLimits{Priority: 20},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-urgent-1") })
	e.step(t.Context())

	if sUrgent, sLow := e.state("urgent-1"), e.state("low-1"); sUrgent != queued || sLow != running {
		t.Fatalf("under memory pressure: urgent-1=%v low-1=%v, want queued/running", sUrgent, sLow)
	}
}

// queueInSession queues a sleep of session in workspace ws, a second after the
// one before, expected to hold mem.
func queueInSession(t *testing.T, e *Engine, units *fake.Units, now *time.Time, id, ws, session string, mem int64, limits *pb.CommandLimits) {
	t.Helper()
	*now = now.Add(time.Second)
	e.workspaces[ws].ws().SessionId = session
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: id, WorkspaceId: ws, Args: []string{"sleep", "60"}, Limits: limits,
		Estimate: &pb.CommandEstimate{MemoryBytes: mem},
	}); err != nil {
		t.Fatal(err)
	}
	if got := e.commands[id].cmd().SessionId; got != session {
		t.Fatalf("%s is of session %q, want %q", id, got, session)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+id) })
}

// TestSessionPriorityOutranksCommandPriority verifies that a session's
// priority, which the user approved, puts its queued commands ahead of older
// ones whose agents gave them a priority of their own.
func TestSessionPriorityOutranksCommandPriority(t *testing.T) {
	t.Parallel()
	e, units, _, now := parkEngine(t)
	queueInSession(t, e, units, now, "urgent", "a", "plain", 12<<30, &pb.CommandLimits{Priority: maxPriority})
	queueInSession(t, e, units, now, "raised", "b", "bumped", 12<<30, nil)
	e.setSessionPriorities(map[string]int32{"bumped": 10})

	e.admit(t.Context())
	if raised, urgent := e.state("raised"), e.state("urgent"); raised != running || urgent != queued {
		t.Fatalf("raised=%v urgent=%v, want running/queued", raised, urgent)
	}
}

// TestLowerSessionsWaitBehindOneWaitingForRoom verifies that small commands of
// other sessions do not keep taking the room a command of a raised session
// waits for, while those of its own session, and all once it is lowered, start.
func TestLowerSessionsWaitBehindOneWaitingForRoom(t *testing.T) {
	t.Parallel()
	e, units, _, now := parkEngine(t)
	e.setSessionPriorities(map[string]int32{"bumped": 10})
	queueInSession(t, e, units, now, "holds", "a", "plain", 10<<30, nil)
	e.admit(t.Context())
	if s := e.state("holds"); s != running {
		t.Fatalf("holds is %v, want running", s)
	}
	queueInSession(t, e, units, now, "small", "b", "plain", 1<<30, nil)
	queueInSession(t, e, units, now, "big", "c", "bumped", 14<<30, nil)

	e.admit(t.Context())
	if big, small := e.state("big"), e.state("small"); big != queued || small != queued {
		t.Fatalf("big=%v small=%v, want both queued", big, small)
	}
	if got, want := e.commands["small"].cmd().Reason, "waiting behind big, which waits for room: its session bumped has a higher priority"; got != want {
		t.Errorf("small waits: %q, want %q", got, want)
	}

	e.setSessionPriorities(nil)
	e.admit(t.Context())
	if big, small := e.state("big"), e.state("small"); big != queued || small != running {
		t.Fatalf("once lowered: big=%v small=%v, want queued/running", big, small)
	}
}

// TestLowerSessionsLeaveKeptRoom verifies that queued commands do not take the
// room the controller keeps for a run of a session with a higher priority that
// has no command here yet, whether it still waits or is placed, and that they
// start once it is gone or the controller has long said nothing.
func TestLowerSessionsLeaveKeptRoom(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		kept  *pb.KeptRoom
		after time.Duration
		want  pb.CommandState
	}{
		{"waits at the controller", &pb.KeptRoom{SessionId: "bumped", Priority: 10}, 0, queued},
		{"is placed", &pb.KeptRoom{SessionId: "bumped", Priority: 10, MemoryBytes: 15 << 30}, 0, queued},
		{"is placed with room beside it", &pb.KeptRoom{SessionId: "bumped", Priority: 10, MemoryBytes: 1 << 30}, 0, running},
		{"has the same priority", &pb.KeptRoom{SessionId: "other"}, 0, running},
		{"was named long ago", &pb.KeptRoom{SessionId: "bumped", Priority: 10}, keptRoomsFor, running},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, units, _, now := parkEngine(t)
			queueInSession(t, e, units, now, "small", "a", "plain", 4<<30, nil)
			e.setKeptRooms([]*pb.KeptRoom{tc.kept})
			*now = now.Add(tc.after)
			e.admit(t.Context())
			if got := e.state("small"); got != tc.want {
				t.Fatalf("small is %v (%q), want %v", got, e.commands["small"].cmd().Reason, tc.want)
			}
			e.setKeptRooms(nil)
			e.admit(t.Context())
			if got := e.state("small"); got != running {
				t.Fatalf("once no room is kept, small is %v (%q)", got, e.commands["small"].cmd().Reason)
			}
		})
	}
}

// TestRestartedWorkerHoldsUntilHeard verifies that a worker which just started
// starts no queued command before the controller has told it whose go first,
// but for one started by hand, nor waits forever for a controller that is gone
// (#20327).
func TestRestartedWorkerHoldsUntilHeard(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		start func(e *Engine, now *time.Time)
		want  pb.CommandState
	}{
		{"nothing heard", func(*Engine, *time.Time) {}, queued},
		{"heard that a raised run waits", func(e *Engine, _ *time.Time) {
			e.setKeptRooms([]*pb.KeptRoom{{SessionId: "bumped", Priority: 10}})
		}, queued},
		{"heard that none does", func(e *Engine, _ *time.Time) { e.setKeptRooms(nil) }, running},
		{"no controller for long", func(_ *Engine, now *time.Time) { *now = now.Add(keptRoomsFor) }, running},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, units, _, now := parkEngine(t)
			queueInSession(t, e, units, now, "small", "a", "plain", 4<<30, nil)
			e.HoldUntilHeard()
			tc.start(e, now)
			e.admit(t.Context())
			if got := e.state("small"); got != tc.want {
				t.Fatalf("small is %v (%q), want %v", got, e.commands["small"].cmd().Reason, tc.want)
			}
		})
	}
}

// hookedSystem calls hook as the node's memory is read.
type hookedSystem struct {
	System
	hook func()
}

func (s hookedSystem) Meminfo() (sysinfo.Mem, error) {
	s.hook()
	return s.System.Meminfo()
}

// TestAdmissionUnderWayStaysUnheard verifies that an admission which put the
// queue in order before the controller said whose work goes first starts none of
// it when the word comes meanwhile, and the next one goes by it.
func TestAdmissionUnderWayStaysUnheard(t *testing.T) {
	t.Parallel()
	e, units, _, now := parkEngine(t)
	queueInSession(t, e, units, now, "urgent", "a", "plain", 12<<30, &pb.CommandLimits{Priority: maxPriority})
	queueInSession(t, e, units, now, "raised", "b", "bumped", 12<<30, nil)
	e.HoldUntilHeard()
	e.cfg.System = hookedSystem{e.cfg.System, func() {
		e.setSessionPriorities(map[string]int32{"bumped": 10})
		e.setKeptRooms(nil)
	}}

	e.admit(t.Context())
	if raised, urgent := e.state("raised"), e.state("urgent"); raised != queued || urgent != queued {
		t.Fatalf("as the word comes: raised=%v urgent=%v, want both queued", raised, urgent)
	}
	e.admit(t.Context())
	if raised, urgent := e.state("raised"), e.state("urgent"); raised != running || urgent != queued {
		t.Fatalf("after it: raised=%v urgent=%v, want running/queued", raised, urgent)
	}
}

// guestBudgetEngine is a parkEngine whose workspaces are VMs that may take
// mib MiB of RAM together, as on a Mac. A boot it lets through fails, for want
// of a cell.
func guestBudgetEngine(t *testing.T, mib int) (*Engine, *fake.Units, *time.Time, *VMBackend) {
	t.Helper()
	e, units, _, now := parkEngine(t)
	b, _ := newTestVMBackend(t, newStrictVMCladefsClient(), newFakeVMLauncher())
	b.mgr.SetMemoryBudget(mib)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg.VM = b
	runInVMs(t, e)
	e.guest = newGuestExecutor(t.Context(), b.rt, units, 0, 0)
	t.Cleanup(e.guest.Close)
	return e, units, now, b
}

// queueGuest is queueInSession for a guest of vmMem, expected to use little of
// it.
func queueGuest(t *testing.T, e *Engine, units *fake.Units, now *time.Time, id, ws, session string, vmMem int64) {
	t.Helper()
	queueInSession(t, e, units, now, id, ws, session, 1<<30, nil)
	e.vmWorkspaces.Store(ws, struct{}{})
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commands[id].cmd().VmMemoryBytes = vmMem
}

// TestLowerSessionsWaitBehindOneWaitingForVMRAM verifies that a command which
// only its guest's boot finds no RAM for, the other guests' having no command,
// holds back lower sessions' work as any other wait for room does.
func TestLowerSessionsWaitBehindOneWaitingForVMRAM(t *testing.T) {
	t.Parallel()
	e, units, now, b := guestBudgetEngine(t, 16<<10)
	release, wait, _ := b.mgr.TryReserveBoot("syncing", 8<<10)
	if release == nil {
		t.Fatal(wait)
	}
	defer release()
	queueGuest(t, e, units, now, "small", "a", "plain", 4<<30)
	queueGuest(t, e, units, now, "big", "b", "bumped", 12<<30)
	e.setSessionPriorities(map[string]int32{"bumped": 10})

	e.admit(t.Context())
	if big := e.commands["big"].cmd(); big.State != queued || !strings.HasPrefix(big.Reason, "waiting for VM RAM") {
		t.Fatalf("big is %v (%q), want queued for VM RAM", big.State, big.Reason)
	}
	if small := e.commands["small"].cmd(); small.State != queued || !strings.HasPrefix(small.Reason, "waiting behind big") {
		t.Fatalf("small is %v (%q), want queued behind big", small.State, small.Reason)
	}
}

// TestLowerGuestsLeavePlacedRunVMRAM verifies that where guests share a budget,
// one of a lower session does not boot while a placed run, whose guest's size
// is not known yet, has no command here, however little both expect to use.
func TestLowerGuestsLeavePlacedRunVMRAM(t *testing.T) {
	t.Parallel()
	e, units, now, _ := guestBudgetEngine(t, 16<<10)
	queueGuest(t, e, units, now, "small", "a", "plain", 8<<30)
	e.setKeptRooms([]*pb.KeptRoom{{SessionId: "bumped", Priority: 10, MemoryBytes: 1 << 30}})
	e.admit(t.Context())
	if small := e.commands["small"].cmd(); small.State != queued || !strings.HasPrefix(small.Reason, "waiting: the node's next room is for a run of session bumped") {
		t.Fatalf("small is %v (%q), want queued for the placed run", small.State, small.Reason)
	}
	e.setKeptRooms(nil)
	e.admit(t.Context())
	if s := e.state("small"); s == queued {
		t.Fatalf("small still waits once no room is kept: %q", e.commands["small"].cmd().Reason)
	}
}
