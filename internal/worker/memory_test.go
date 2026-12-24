package worker

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
)

// The node admits no more work than the memory its commands hold fits:
// a command with no guarantee reserves the most it has held of its own
// (anon and swap, not cache), and keeps reserving it once it holds less,
// until it ends (board 9128).
func TestAdmissionReservesWhatCommandsHeld(t *testing.T) {
	t.Parallel()
	e, units, _, now := parkEngine(t)
	e.start(t, units, now, "build-1", "a", "build")
	// 17 GiB of a 16 GiB slice: past the 16.0 GiB reservations may take.
	units.SetAnon("hotbed-build-1", 12<<30)
	units.SetSwap("hotbed-build-1", 5<<30)
	e.step(t.Context())
	if got := e.Heartbeat("cl").ReservedMemoryBytes; got != 17<<30 {
		t.Fatalf("reserved = %s, want 17.0 GiB, what build-1 held", gib(got))
	}

	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "next-1", WorkspaceId: "b", Args: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-next-1") })
	e.step(t.Context())
	next := e.commands["next-1"].cmd()
	if want := "waiting for memory: needs 2.0 GiB, and running commands hold, are guaranteed or expect 17.0 GiB (19.0 GiB with it, limit 16.0 GiB)"; next.State != queued || next.Reason != want {
		t.Fatalf("next-1 beside 17 GiB held is %v: %q, want queued: %q", next.State, next.Reason, want)
	}
	if s := signal(e.Heartbeat("cl").Admission, "memory-reserved"); s.Value != float64(17<<30) || !s.Holding || s.Waiting != 1 {
		t.Errorf("memory-reserved signal = %v", s)
	}

	// A command with an explicit memory guarantee waiting while reservations
	// already exceed admitLimit also reports the over-budget state cleanly.
	withGuarantee := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id:          "next-guaranteed",
			WorkspaceId: "c",
			Limits:      &pb.CommandLimits{MemoryLowBytes: 2 << 30},
		},
	})
	e.mu.Lock()
	kind, reason := e.room(withGuarantee)
	e.mu.Unlock()
	if want := "waiting for memory: needs 2.0 GiB, and running commands hold, are guaranteed or expect 17.0 GiB (19.0 GiB with it, limit 16.0 GiB)"; kind != "memory" || reason != want {
		t.Fatalf("guaranteed command beside 17 GiB held = (%q, %q), want (memory, %q)", kind, reason, want)
	}

	// Between links a build holds little, but needs it all again at the next.
	units.SetAnon("hotbed-build-1", 1<<30)
	units.SetSwap("hotbed-build-1", 0)
	e.step(t.Context())
	if s := next.State; s != queued {
		t.Fatalf("next-1 is %v once build-1 holds 1 GiB, want still queued behind what it held", s)
	}

	if _, err := e.Stop(t.Context(), "build-1", "done"); err != nil {
		t.Fatal(err)
	}
	e.step(t.Context())
	if s := next.State; s != running {
		t.Fatalf("next-1 is %v once build-1 ended: %q, want running", s, next.Reason)
	}
}

// A base build is guaranteed what the project's last one on the node
// held, so work admitted beside it leaves it room from its first step,
// before it holds any; and it waits itself while work holds too much for
// it to fit. Its guarantee is never more than reservations may take, so
// it can always start once the node drains (board 9128).
func TestABaseBuildIsGuaranteedWhatTheLastOneHeld(t *testing.T) {
	t.Parallel()
	e, units, _, now := parkEngine(t)
	project := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: "https://example.com/app.git"}}}
	h := heads{"app": strings.Repeat("a", 40)}

	// g1's freshen held 9 GiB; its base remembers, failed or not.
	g1 := &pb.Base{Id: baseSnapshot("app", 1), Project: "app", NodeId: "n", Generation: 1, State: building, Command: "f-app-g1"}
	c1 := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "f-app-g1", Kind: "freshen", State: failed},
		Project: "app", BaseId: g1.Id, PeakHeldBytes: 9 << 30,
	})
	e.mu.Lock()
	e.bases[g1.Id] = g1
	e.mu.Unlock()
	e.freshened(t.Context(), c1, false, 1, 0)
	if got := g1.PeakMemoryBytes; got != 9<<30 {
		t.Fatalf("g1's peak memory = %s, want 9.0 GiB, what its freshen held", gib(got))
	}

	// Work holding 8 GiB leaves 8.0 GiB: g2, needing 9, waits.
	e.start(t, units, now, "work-1", "a", "build")
	units.SetAnon("hotbed-work-1", 8<<30)
	e.step(t.Context())
	g2, err := e.startFreshen(t.Context(), project, 2, nil, "no_previous_base", h, "r2")
	if err != nil {
		t.Fatal(err)
	}
	f := e.commands[g2.Command]
	f.cmd().Args = []string{"sleep", "60"} // its script would fetch the repo
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+g2.Command) })
	if got := f.cmd().Limits.MemoryLowBytes; got != 9<<30 {
		t.Fatalf("g2's freshen is guaranteed %s, want 9.0 GiB, what g1's held", gib(got))
	}
	e.mu.Lock()
	kind, reason := e.room(f)
	e.mu.Unlock()
	if want := "waiting for memory: needs 9.0 GiB, and running commands hold, are guaranteed or expect 8.0 GiB (17.0 GiB with it, limit 16.0 GiB)"; kind != "memory" || reason != want {
		t.Fatalf("g2 beside 8 GiB of work: %s %q, want memory %q", kind, reason, want)
	}

	// Once the work holds less than it did it still reserves its peak; a
	// node that drains admits the base build, and then no more work than
	// fits beside its guarantee.
	if _, err := e.Stop(t.Context(), "work-1", "done"); err != nil {
		t.Fatal(err)
	}
	e.step(t.Context())
	if s := f.cmd().State; s != running {
		t.Fatalf("g2 on a drained node is %v: %q, want running", s, f.cmd().Reason)
	}
	work2 := e.start(t, units, now, "work-2", "b", "build")
	units.SetAnon("hotbed-work-2", 6<<30)
	e.step(t.Context())
	if s := work2.cmd().State; s != running {
		t.Fatalf("work-2 is %v", s)
	}
	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "work-3", WorkspaceId: "c", Args: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-work-3") })
	e.step(t.Context())
	if w3 := e.commands["work-3"].cmd(); w3.State != queued || !strings.HasPrefix(w3.Reason, "waiting for memory") {
		t.Fatalf("work-3 beside g2's 9 GiB guarantee and work-2's 6 GiB is %v: %q, want waiting for memory", w3.State, w3.Reason)
	}

	// A guarantee past what reservations may take is cut to it.
	e.mu.Lock()
	g1.PeakMemoryBytes = 40 << 30
	got, limit := e.freshenGuarantee("app"), e.admitLimit()
	e.mu.Unlock()
	if got != limit {
		t.Errorf("guarantee after a 40 GiB build = %s, want %s, all reservations may take", gib(got), gib(limit))
	}
}

// A base freshen's guarantee comes from an earlier build's peak held memory
// (anon + swap), capped at admitLimit (86% of RAM), so other hotbed work
// leaves it room. Even on a completely idle node, OS/kernel/ZFS ARC overhead
// or a shared host's desktop routinely keeps MemAvailable below 86% of RAM
// (and fake.NewSystem itself has 12 GiB available of 16 GiB, below its
// 13.76 GiB admitLimit). The freshen must wait while other commands hold
// reservations, admit once the node drains despite want > MemAvailable, and
// still hold when the node is genuinely past parkAt (93%) or admitPressure
// (board 11078).
func TestFreshenAdmitsWhenIdleEvenIfGuaranteeExceedsMemAvailable(t *testing.T) {
	t.Parallel()
	t.Run("freshen capped at admitLimit admits on idle node with lower MemAvailable", func(t *testing.T) {
		e, units, sys, now := parkEngine(t)
		// Default fake.NewSystem: 16 GiB total, 12 GiB available (25% used),
		// admitLimit = 13.76 GiB. Previous freshen peaked at 18 GiB (anon + swap).
		project := &pb.HostedProject{Name: "cladefs", Repos: []*pb.Repo{{Id: "cladefs", Url: "https://example.com/cladefs.git"}}}
		h := heads{"cladefs": strings.Repeat("b", 40)}

		g1 := &pb.Base{Id: baseSnapshot("cladefs", 1), Project: "cladefs", NodeId: "n", Generation: 1, State: warm, Command: "f-cladefs-g1", PeakMemoryBytes: 18 << 30}
		e.mu.Lock()
		e.bases[g1.Id] = g1
		e.mu.Unlock()

		// While other work holds memory, the freshen waits for the node to drain.
		e.start(t, units, now, "work-1", "a", "build")
		units.SetAnon("hotbed-work-1", 4<<30)
		e.step(t.Context())

		g2, err := e.startFreshen(t.Context(), project, 2, nil, "no_previous_base", h, "r2")
		if err != nil {
			t.Fatal(err)
		}
		f := e.commands[g2.Command]
		f.cmd().Args = []string{"sleep", "60"}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+g2.Command) })

		e.step(t.Context())
		if s := f.cmd().State; s != queued {
			t.Fatalf("freshen beside 4 GiB work is %v, want queued", s)
		}

		// Once work-1 ends, the node is idle (0 reserved, 12 GiB physically
		// available < 13.76 GiB guarantee): the freshen MUST admit.
		if _, err := e.Stop(t.Context(), "work-1", "done"); err != nil {
			t.Fatal(err)
		}
		e.step(t.Context())
		if s := f.cmd().State; s != running {
			t.Fatalf("freshen on drained node (needs %s, %s MemAvailable) is %v: %q, want running",
				gib(f.cmd().Limits.MemoryLowBytes), gib(sys.Mem.Available), s, f.cmd().Reason)
		}
	})

	t.Run("freshen below admitLimit but above MemAvailable admits on shared host", func(t *testing.T) {
		e, units, sys, _ := parkEngine(t)
		// Simulate a shared desktop host (e.g. asahimbp): 65% used (5.6 GiB
		// available of 16 GiB), 0% PSI, previous freshen held 9 GiB.
		sys.SetUsed(sys.Mem.Total * 65 / 100)
		project := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: "https://example.com/app.git"}}}
		h := heads{"app": strings.Repeat("c", 40)}

		g1 := &pb.Base{Id: baseSnapshot("app", 1), Project: "app", NodeId: "n", Generation: 1, State: warm, Command: "f-app-g1", PeakMemoryBytes: 9 << 30}
		e.mu.Lock()
		e.bases[g1.Id] = g1
		e.mu.Unlock()

		g2, err := e.startFreshen(t.Context(), project, 2, nil, "no_previous_base", h, "r2")
		if err != nil {
			t.Fatal(err)
		}
		f := e.commands[g2.Command]
		f.cmd().Args = []string{"sleep", "60"}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+g2.Command) })

		e.step(t.Context())
		if s := f.cmd().State; s != running {
			t.Fatalf("9 GiB freshen on idle 65%%-used node is %v: %q, want running", s, f.cmd().Reason)
		}
	})

	t.Run("freshen still waits when node is past parkAt or under memory pressure", func(t *testing.T) {
		e, units, sys, _ := parkEngine(t)
		project := &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: "https://example.com/app.git"}}}
		h := heads{"app": strings.Repeat("d", 40)}

		g1 := &pb.Base{Id: baseSnapshot("app", 1), Project: "app", NodeId: "n", Generation: 1, State: warm, Command: "f-app-g1", PeakMemoryBytes: 18 << 30}
		e.mu.Lock()
		e.bases[g1.Id] = g1
		e.mu.Unlock()

		sys.SetUsed(sys.Mem.Total * 95 / 100)
		g2, err := e.startFreshen(t.Context(), project, 2, nil, "no_previous_base", h, "r2")
		if err != nil {
			t.Fatal(err)
		}
		f := e.commands[g2.Command]
		f.cmd().Args = []string{"sleep", "60"}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+g2.Command) })

		e.step(t.Context())
		if s := f.cmd().State; s != queued || !strings.HasPrefix(f.cmd().Reason, "waiting for memory") {
			t.Fatalf("freshen at 95%% memory used is %v: %q, want queued waiting for memory", s, f.cmd().Reason)
		}

		// Memory use drops under parkAt, but PSI is still past admitPressure: waits.
		sys.SetUsed(sys.Mem.Total * 30 / 100)
		sys.Psi = 30
		e.Sample()
		e.step(t.Context())
		if s := f.cmd().State; s != queued || !strings.Contains(f.cmd().Reason, "memory pressure") {
			t.Fatalf("freshen at 30%% memory PSI is %v: %q, want queued waiting for memory pressure", s, f.cmd().Reason)
		}

		// Pressure clears: freshen admits.
		sys.Psi = 0
		e.Sample()
		e.step(t.Context())
		if s := f.cmd().State; s != running {
			t.Fatalf("freshen once memory and pressure cleared is %v: %q, want running", s, f.cmd().Reason)
		}
	})

	t.Run("Exec strips user CPU and memory limits and does not enforce them", func(t *testing.T) {
		e, units, sys, _ := parkEngine(t)
		// 10 GiB used of 16 GiB (62.5%, under fullAt) -> 6 GiB physically available.
		sys.SetUsed(10 << 30)
		got, err := e.Exec(t.Context(), &pb.RunCommandRequest{
			Id: "no-limits", WorkspaceId: "a", Args: []string{"sleep", "60"},
			Limits: &pb.CommandLimits{CpuWeight: 50, MemoryLowBytes: 8 << 30, MemoryHighBytes: 4 << 30},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-no-limits") })
		if got.Limits.GetMemoryLowBytes() != 0 || got.Limits.GetMemoryHighBytes() != 0 || got.Limits.GetCpuWeight() != 100 {
			t.Fatalf("Exec preserved per-command limits: %+v", got.Limits)
		}
		e.step(t.Context())
		cmd := e.commands["no-limits"].cmd()
		if cmd.State != running {
			t.Fatalf("user command with stripped limits is %v: %q, want running", cmd.State, cmd.Reason)
		}
		spec, ok := units.Spec("hotbed-no-limits")
		if !ok {
			t.Fatal("unit spec missing for no-limits")
		}
		if spec.CPUWeight != 0 || spec.MemoryLow != 0 || spec.MemoryHigh != 0 {
			t.Fatalf("user unit spec has cgroup limits: cpu=%d low=%d high=%d, want all 0", spec.CPUWeight, spec.MemoryLow, spec.MemoryHigh)
		}
	})

	t.Run("cached sample keeps memory total and used from the same domain", func(t *testing.T) {
		e, _, sys, _ := parkEngine(t)
		// Simulate a cgroup-capped worker (10 GiB slice) whose fuller sampled
		// domain is the 18 GiB host with 12 GiB used (67% full, 6 GiB available).
		e.mu.Lock()
		e.resources.MemoryBytes = 10 << 30
		e.mu.Unlock()
		sys.Mem.Total = 18 << 30
		sys.Mem.Available = 6 << 30
		e.Sample()

		c := e.newCommand(&pb.CommandRecord{
			Command: &pb.Command{Id: "c-dom", Kind: "build", Limits: &pb.CommandLimits{MemoryLowBytes: 2 << 30}},
		})
		e.mu.Lock()
		kind, reason := e.room(c)
		e.mu.Unlock()
		if kind != "" {
			t.Fatalf("room() with 10 GiB slice and 12/18 GiB host sample = %q (%q), want admitted", kind, reason)
		}
	})

	t.Run("VM workspace commands are not deadlocked by host parkAt when PSI is low", func(t *testing.T) {
		e, _, sys, _ := parkEngine(t)
		runInVMs(t, e)
		e.vmWorkspaces.Store("vm-ws", struct{}{})
		// Host at 96% used (past parkAt=93%) because the VM's own guest RAM is
		// resident, but zero memory pressure.
		sys.SetUsed(sys.Mem.Total * 96 / 100)
		sys.Psi = 0
		e.Sample()

		c := e.newCommand(&pb.CommandRecord{
			Command: &pb.Command{Id: "c-vm", WorkspaceId: "vm-ws", Kind: "shell"},
		})
		e.mu.Lock()
		kind, reason := e.room(c)
		e.mu.Unlock()
		if kind != "" {
			t.Fatalf("VM command at 96%% host memory and 0%% PSI = %q (%q), want admitted", kind, reason)
		}

		// Real memory pressure (PSI >= admitPressure) still holds VM commands.
		sys.Psi = 30
		e.Sample()
		e.mu.Lock()
		kind, reason = e.room(c)
		e.mu.Unlock()
		if kind != "pressure" {
			t.Fatalf("VM command at 30%% PSI = %q (%q), want pressure hold", kind, reason)
		}

		// When another command is already running on the node, a new VM command
		// in a different workspace must NOT bypass host parkAt (96% used).
		sys.Psi = 0
		e.Sample()
		e.mu.Lock()
		e.commands["other-run"] = e.newCommand(&pb.CommandRecord{
			Command: &pb.Command{Id: "other-run", WorkspaceId: "other-ws", State: running},
		})
		kind, reason = e.room(c)
		e.mu.Unlock()
		if kind != "memory" {
			t.Fatalf("VM command at 96%% host memory with another running command = %q (%q), want memory hold", kind, reason)
		}
	})

}

// Memory full or tasks stalling for it freezes nothing already running: it
// swaps, and new work waits until the pressure falls.
func TestMemoryPressureFreezesNothing(t *testing.T) {
	t.Parallel()
	e, units, sys, now := parkEngine(t)
	cmds := []*command{
		e.start(t, units, now, "old-1", "a", "build"),
		e.start(t, units, now, "mid-1", "b", "build"),
	}
	sys.SetUsed(sys.Mem.Total * 95 / 100)
	sys.Psi = 45
	for range 5 {
		*now = now.Add(30 * time.Second)
		e.step(t.Context())
	}
	for _, c := range cmds {
		if s := c.cmd().State; s != running {
			t.Fatalf("%s is %v at 95%% memory and 45%% pressure, want running", c.cmd().Id, s)
		}
	}
	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "new-1", WorkspaceId: "c", Args: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-new-1") })
	e.step(t.Context())
	if w := e.commands["new-1"].cmd(); w.State != queued || w.Reason != "waiting for memory: 95% in use (0.8 GiB physically available on the node)" {
		t.Fatalf("new-1 = (%v, %q), want queued waiting for memory", w.State, w.Reason)
	}
}

func TestCommandAndShellMemoryBudgetEnv(t *testing.T) {
	t.Parallel()
	const GiB = 1 << 30
	e, _, _, _ := parkEngine(t)
	e.mu.Lock()
	e.resources.MemoryBytes = 10 * GiB
	e.cfg.VM = newVMBackend("", statedir.VMConfig{MemMiB: 6144})
	runInVMs(t, e)
	e.vmWorkspaces.Store("ws-vm", struct{}{})

	// Host-FUSE / chroot command (including base freshen) gets slice ceiling.
	hostCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "c-host", Kind: "freshen", Args: []string{"true"}, Limits: &pb.CommandLimits{CpuWeight: 100}},
		Dir:     WorkPath,
		Volume:  "v-host",
	})
	hostSpec, err := e.unitSpec(hostCmd)
	if err != nil {
		e.mu.Unlock()
		t.Fatalf("spec(hostCmd): %v", err)
	}
	if got, want := envValue(hostSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(10*GiB, 10); got != want {
		e.mu.Unlock()
		t.Fatalf("host command HOTBED_MEMORY_BYTES = %q, want %q", got, want)
	}

	// Explicit --mem-high tighter than the slice tightens HOTBED_MEMORY_BYTES.
	cappedCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "c-cap", Kind: "build", Args: []string{"true"}, Limits: &pb.CommandLimits{CpuWeight: 100, MemoryHighBytes: 4 * GiB}},
		Dir:     WorkPath,
		Volume:  "v-host",
	})
	cappedSpec, err := e.unitSpec(cappedCmd)
	if err != nil {
		e.mu.Unlock()
		t.Fatalf("spec(cappedCmd): %v", err)
	}
	if got, want := envValue(cappedSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(4*GiB, 10); got != want {
		e.mu.Unlock()
		t.Fatalf("capped command HOTBED_MEMORY_BYTES = %q, want %q", got, want)
	}

	// VM command and VM freshen get the Firecracker guest RAM size.
	vmCmd := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "c-vm", WorkspaceId: "ws-vm", Kind: "build", Args: []string{"true"}, Limits: &pb.CommandLimits{CpuWeight: 100}},
		Dir:     WorkPath,
		Volume:  "v-vm",
	})
	vmSpec, err := e.guestSpec(vmCmd)
	if err != nil {
		e.mu.Unlock()
		t.Fatalf("spec(vmCmd): %v", err)
	}
	if got, want := envValue(vmSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(6*GiB, 10); got != want {
		e.mu.Unlock()
		t.Fatalf("VM command HOTBED_MEMORY_BYTES = %q, want %q", got, want)
	}

	vmFreshen := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{Id: "f-vm", Kind: "freshen", Args: []string{"true"}, Limits: &pb.CommandLimits{CpuWeight: 100}},
		Dir:     WorkPath,
	})
	vmFreshen.managedFreshen = &managedFreshen{vmID: "base-vm-1"}
	vmFreshenSpec, err := e.guestSpec(vmFreshen)
	if err != nil {
		e.mu.Unlock()
		t.Fatalf("spec(vmFreshen): %v", err)
	}
	if got, want := envValue(vmFreshenSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(6*GiB, 10); got != want {
		e.mu.Unlock()
		t.Fatalf("VM freshen HOTBED_MEMORY_BYTES = %q, want %q", got, want)
	}

	// Shells receive the same budget.
	hostWS := &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "ws-host", SessionId: "s1"}, Volume: "v-host"}}
	hostShellSpec, _ := e.shellSpec("sh1", hostWS, "", []string{"bash"}, nil, nil, false)
	if got, want := envValue(hostShellSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(10*GiB, 10); got != want {
		e.mu.Unlock()
		t.Fatalf("host shell HOTBED_MEMORY_BYTES = %q, want %q", got, want)
	}
	vmWS := &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "ws-vm", SessionId: "s1"}, Volume: "v-vm"}}
	vmShellSpec := e.guestShellSpec(vmWS, "", []string{"bash"}, nil, nil, false)
	e.mu.Unlock()
	if got, want := envValue(vmShellSpec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(6*GiB, 10); got != want {
		t.Fatalf("VM shell HOTBED_MEMORY_BYTES = %q, want %q", got, want)
	}
}

func TestVMFreshenCapsGuestSizeAndShrinksPeak(t *testing.T) {
	t.Parallel()
	const GiB = int64(1 << 30)
	e, _, _, _ := parkEngine(t)
	vmb := &VMBackend{}
	vmb.SetHostDefaults(48, 168*1024)
	e.mu.Lock()
	e.cfg.VM = vmb
	runInVMs(t, e)
	e.resources.Cpus = 48
	e.resources.MemoryBytes = 168 * GiB
	// Simulate an old 68 GiB base row + ratcheted freshenBudget measurement.
	e.bases["cladefs-vm-old"] = &pb.Base{
		Id:              "cladefs-vm-old",
		Project:         "cladefs",
		State:           stale,
		PeakMemoryBytes: 68 * GiB,
	}
	e.freshenBudget.recordHeld("cladefs", 68*GiB, true)
	e.mu.Unlock()

	// 1. VMBackend.buildVMSize caps guest dimensions to 16 vCPUs / 24 GiB.
	if gotVCPUs, gotMemMiB := vmb.buildVMSize(); gotVCPUs != defaultFreshenMaxVCPUs || gotMemMiB != int(defaultFreshenMaxMemoryBytes>>20) {
		t.Fatalf("buildVMSize() = (%d, %d MiB), want (%d, %d MiB)", gotVCPUs, gotMemMiB, defaultFreshenMaxVCPUs, int(defaultFreshenMaxMemoryBytes>>20))
	}

	// 2. startManagedFreshen caps VmCpus, VmMemoryBytes, HOTBED_MEMORY_BYTES,
	//    and admission MemoryLowBytes at 24 GiB even when history held 68 GiB.
	h, err := e.startManagedFreshen(t.Context(), managedFreshenSpec{
		Project: &pb.HostedProject{Name: "cladefs"},
		BaseID:  "cladefs-vm-new",
		VMID:    "base-cladefs-vm-new",
		Script:  "true",
	})
	if err != nil {
		t.Fatalf("startManagedFreshen: %v", err)
	}
	e.mu.Lock()
	c := e.commands[h.CommandID()]
	if c == nil {
		e.mu.Unlock()
		t.Fatalf("missing freshen command %s", h.CommandID())
	}
	if c.cmd().VmCpus != defaultFreshenMaxVCPUs || c.cmd().VmMemoryBytes != defaultFreshenMaxMemoryBytes {
		e.mu.Unlock()
		t.Fatalf("freshen VM size = (%d vcpus, %d bytes), want (%d, %d)",
			c.cmd().VmCpus, c.cmd().VmMemoryBytes, defaultFreshenMaxVCPUs, defaultFreshenMaxMemoryBytes)
	}
	if got := c.cmd().Limits.GetMemoryLowBytes(); got != defaultFreshenMaxMemoryBytes {
		e.mu.Unlock()
		t.Fatalf("freshen MemoryLowBytes = %s, want %s", gib(got), gib(defaultFreshenMaxMemoryBytes))
	}
	spec, err := e.guestSpec(c)
	if err != nil {
		e.mu.Unlock()
		t.Fatalf("guestSpec: %v", err)
	}
	if got, want := envValue(spec.Env, "HOTBED_MEMORY_BYTES"), strconv.FormatInt(defaultFreshenMaxMemoryBytes, 10); got != want {
		e.mu.Unlock()
		t.Fatalf("freshen HOTBED_MEMORY_BYTES = %q, want %q", got, want)
	}

	// 3. Once a completed build measures 14 GiB, freshenPeak shrinks to 14 GiB
	//    instead of staying pinned at the stale 68 GiB row in e.bases.
	e.freshenBudget.recordHeld("cladefs", 14*GiB, true)
	gotPeak := e.freshenPeak("cladefs")
	e.mu.Unlock()
	if gotPeak != 14*GiB {
		t.Fatalf("freshenPeak after smaller completed build = %s, want 14.0 GiB", gib(gotPeak))
	}

	// 4. Smaller nodes keep their natural VM defaults untouched.
	smallVMB := &VMBackend{}
	smallVMB.SetHostDefaults(8, 12*1024)
	if gotVCPUs, gotMemMiB := smallVMB.buildVMSize(); gotVCPUs != 8 || gotMemMiB != 12*1024 {
		t.Fatalf("small node buildVMSize() = (%d, %d MiB), want (8, 12288 MiB)", gotVCPUs, gotMemMiB)
	}
}

// When running reservations already equal admitLimit (room == 0), such as a
// base freshen whose guarantee was capped at admitLimit, a new command with no
// explicit --mem-low (want == 0) must NOT sneak onto the node, whatever its
// priority: it waits, and nothing running is preempted for it.
func TestFullAdmitLimitReservationBlocksZeroReservationWork(t *testing.T) {
	t.Parallel()
	t.Run("same-priority want==0 waits behind reservation == admitLimit", func(t *testing.T) {
		e, units, _, now := parkEngine(t)
		project := &pb.HostedProject{Name: "cladefs", Repos: []*pb.Repo{{Id: "cladefs", Url: "https://example.com/cladefs.git"}}}
		h := heads{"cladefs": strings.Repeat("d", 40)}

		// Previous freshen peaked past admitLimit (13.76 GiB on 16 GiB node),
		// so the next freshen reserves exactly admitLimit (room == 0).
		g1 := &pb.Base{Id: baseSnapshot("cladefs", 1), Project: "cladefs", NodeId: "n", Generation: 1, State: warm, Command: "f-cladefs-g1", PeakMemoryBytes: 18 << 30}
		e.mu.Lock()
		e.bases[g1.Id] = g1
		limit := e.admitLimit()
		e.mu.Unlock()

		g2, err := e.startFreshen(t.Context(), project, 2, nil, "no_previous_base", h, "r2")
		if err != nil {
			t.Fatal(err)
		}
		f := e.commands[g2.Command]
		f.cmd().Args = []string{"sleep", "60"}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+g2.Command) })
		e.step(t.Context())
		if f.cmd().State != running {
			t.Fatalf("freshen state = %v (%q), want running", f.cmd().State, f.cmd().Reason)
		}
		if got := f.cmd().Limits.MemoryLowBytes; got != limit {
			t.Fatalf("freshen MemoryLowBytes = %s, want admitLimit %s", gib(got), gib(limit))
		}

		// Queue a same-priority command with want == 0 (no --mem-low).
		*now = now.Add(time.Second)
		if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "work-zero", WorkspaceId: "a", Args: []string{"sleep", "60"}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-work-zero") })
		e.step(t.Context())
		w := e.commands["work-zero"].cmd()
		wantReason := "waiting for memory: needs 2.0 GiB, and running commands hold, are guaranteed or expect " + gib(limit) + " (" + gib(limit+2<<30) + " with it, limit " + gib(limit) + ")"
		if w.State != queued || w.Reason != wantReason {
			t.Fatalf("work-zero beside full-admitLimit freshen = (%v, %q), want (queued, %q)", w.State, w.Reason, wantReason)
		}

		// Once the freshen ends, work-zero admits cleanly.
		if _, err := e.Stop(t.Context(), g2.Command, "done"); err != nil {
			t.Fatal(err)
		}
		e.step(t.Context())
		if w.State != running {
			t.Fatalf("work-zero after freshen ended = %v (%q), want running", w.State, w.Reason)
		}
	})

	t.Run("higher-priority want==0 waits too: nothing is preempted", func(t *testing.T) {
		e, units, sys, now := parkEngine(t)
		sys.SetUsed(0)
		e.mu.Lock()
		limit := e.admitLimit()
		e.mu.Unlock()

		if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
			Id: "low-full", WorkspaceId: "a", Args: []string{"sleep", "60"},
			Limits:   &pb.CommandLimits{Priority: 0},
			Estimate: &pb.CommandEstimate{MemoryBytes: limit},
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-low-full") })
		e.step(t.Context())
		low := e.commands["low-full"]
		if low.cmd().State != running {
			t.Fatalf("low-full state = %v (%q), want running", low.cmd().State, low.cmd().Reason)
		}

		*now = now.Add(time.Second)
		if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
			Id: "urgent-zero", WorkspaceId: "b", Args: []string{"sleep", "60"},
			Limits: &pb.CommandLimits{Priority: 20},
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-urgent-zero") })
		e.step(t.Context())
		if low.cmd().State != running {
			t.Fatalf("low-full state = %v, want still running", low.cmd().State)
		}
		if urgent := e.commands["urgent-zero"].cmd(); urgent.State != queued {
			t.Fatalf("urgent-zero state = %v (%q), want queued", urgent.State, urgent.Reason)
		}
	})
}

// A command that asked for no guarantee is expected to grow to
// defaultReservation until it holds more, and what it holds is owed from
// then on, however little it holds later. The growth commands still expect is
// pooled (the root of the sum of its squares), not summed: room for the
// largest to grow, and others beside it, not for all to peak at once.
func TestAdmissionAssumesADefaultReservationThatOnlyGrows(t *testing.T) {
	t.Parallel()
	e, units, sys, now := parkEngine(t)
	sys.SetUsed(0)
	// Three default 2 GiB growths pool to 2√3 = 3.46 GiB; a fourth would
	// make 2√4 = 4 GiB, past a 3.5 GiB budget, so it waits.
	e.mu.Lock()
	e.resources.MemoryBytes = 3<<30 + 512<<20
	e.mu.Unlock()
	for _, id := range []string{"b-1", "b-2", "b-3"} {
		ws := map[string]string{"b-1": "a", "b-2": "b", "b-3": "c"}[id]
		e.start(t, units, now, id, ws, "build")
	}
	e.mu.Lock()
	if got, want := e.reserved(), int64(math.Sqrt(3)*float64(defaultReservation)); got != want {
		t.Fatalf("reserved = %d, want %d, three default growths pooled", got, want)
	}
	e.mu.Unlock()
	if err := os.MkdirAll(filepath.Join(e.cfg.Store.Path("ws/d"), "work", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.workspaces["d"] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "d", Project: "app", Repos: []*pb.WorkspaceRepo{{Repo: "app"}}, State: idle}, Volume: "ws/d"}}
	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "b-4", WorkspaceId: "d", Args: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-b-4") })
	e.step(t.Context())
	if w := e.commands["b-4"].cmd(); w.State != queued || w.Reason != "waiting for memory: needs 2.0 GiB, and running commands hold, are guaranteed or expect 3.5 GiB (4.0 GiB with it, limit 3.5 GiB)" {
		t.Fatalf("b-4 = (%v, %q), want queued for memory", w.State, w.Reason)
	}

	// b-1 holds 3 GiB: that is owed, past its default, and stays owed when
	// it holds less again.
	units.SetAnon("hotbed-b-1", 3<<30)
	e.step(t.Context())
	units.SetAnon("hotbed-b-1", 1<<30)
	e.step(t.Context())
	e.mu.Lock()
	defer e.mu.Unlock()
	if owed, growth := e.charge(e.commands["b-1"]); owed != 3<<30 || growth != 0 {
		t.Fatalf("b-1 charge = (%s owed, %s growth), want (3.0 GiB, 0)", gib(owed), gib(growth))
	}
	if owed, growth := e.charge(e.commands["b-2"]); owed != 0 || growth != defaultReservation {
		t.Fatalf("b-2 charge = (%s owed, %s growth), want (0, the default %s)", gib(owed), gib(growth), gib(defaultReservation))
	}
	if got, want := e.reserved(), 3<<30+int64(math.Sqrt(2)*float64(defaultReservation)); got != want {
		t.Fatalf("reserved = %d, want %d, b-1's 3 GiB plus two default growths pooled", got, want)
	}
}

// Estimates (--mem) are owed only as far as a command has held; the growth
// still expected past that is pooled, so a node whose runs use far less than
// they estimated admits more beside them. A guarantee (--mem-low) is never
// pooled. As on ubu1, where 16 GiB of estimates held 8 GiB and kept the
// node from admitting a 2 GiB run.
func TestAdmissionPoolsTheGrowthEstimatesStillExpect(t *testing.T) {
	t.Parallel()
	e, units, sys, now := parkEngine(t)
	sys.SetUsed(0)
	e.mu.Lock()
	limit := e.admitLimit()
	e.mu.Unlock()
	if limit != 16<<30 {
		t.Fatalf("admitLimit = %s, want 16.0 GiB", gib(limit))
	}
	run := func(id, ws string, est, low int64) *command {
		t.Helper()
		*now = now.Add(time.Second)
		req := &pb.RunCommandRequest{Id: id, WorkspaceId: ws, Args: []string{"sleep", "60"}, Limits: &pb.CommandLimits{MemoryLowBytes: low}}
		if est > 0 {
			req.Estimate = &pb.CommandEstimate{MemoryBytes: est}
		}
		if _, err := e.Exec(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+id) })
		e.step(t.Context())
		return e.commands[id]
	}
	e2e := run("e2e", "a", 8<<30, 0)
	tests := run("tests", "b", 6<<30, 0)
	small := run("small", "c", 2<<30, 0)
	for _, c := range []*command{e2e, tests, small} {
		if s := c.cmd().State; s != running {
			t.Fatalf("%s is %v: %q, want running", c.cmd().Id, s, c.cmd().Reason)
		}
	}
	units.SetAnon("hotbed-e2e", 2<<30)
	units.SetAnon("hotbed-tests", 4<<30)
	units.SetAnon("hotbed-small", 2<<30)
	e.step(t.Context())
	// Owed 8 GiB; growth 6 and 2 GiB pool to √40 = 6.32 GiB: 14.3 GiB, where
	// summing every estimate made all 16.
	e.mu.Lock()
	want := int64(8<<30) + int64(math.Sqrt(40)*float64(1<<30))
	if got := e.reserved(); got != want {
		t.Fatalf("reserved = %d, want %d", got, want)
	}
	e.mu.Unlock()

	for _, w := range []string{"d", "e", "f"} {
		if err := os.MkdirAll(filepath.Join(e.cfg.Store.Path("ws/"+w), "work", "app"), 0o755); err != nil {
			t.Fatal(err)
		}
		e.workspaces[w] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: w, Project: "app", Repos: []*pb.WorkspaceRepo{{Repo: "app"}}, State: idle}, Volume: "ws/" + w}}
	}
	// A 2 GiB estimate pools in: √44 = 6.63 GiB of growth, 14.6 GiB in all.
	if c := run("next", "d", 2<<30, 0); c.cmd().State != running {
		t.Fatalf("next is %v: %q, want running beside estimates that held little", c.cmd().State, c.cmd().Reason)
	}
	// An 8 GiB estimate would pool to √108 = 10.4 GiB: 18.4 GiB, past 16.
	if c := run("big", "e", 8<<30, 0); c.cmd().State != queued || c.cmd().Reason != "waiting for memory: needs 8.0 GiB, and running commands hold, are guaranteed or expect 14.6 GiB (18.4 GiB with it, limit 16.0 GiB)" {
		t.Fatalf("big = (%v, %q), want queued for memory", c.cmd().State, c.cmd().Reason)
	}
	// A freshen's 7 GiB guarantee (internal MemoryLowBytes) is owed in full:
	// 8 + 7 = 15 GiB owed, and the 6.63 GiB of growth beside it does not fit.
	guaranteed := e.newCommand(&pb.CommandRecord{
		Command: &pb.Command{
			Id: "guaranteed", WorkspaceId: "f", Kind: "freshen", Args: []string{"sleep", "60"},
			State: queued, QueuedAt: now.UnixMilli(),
			Limits: &pb.CommandLimits{MemoryLowBytes: 7 << 30},
		},
		Volume: "ws/f", Dir: WorkPath,
	})
	e.mu.Lock()
	e.commands["guaranteed"] = guaranteed
	e.mu.Unlock()
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-guaranteed") })
	e.step(t.Context())
	if guaranteed.cmd().State != queued || guaranteed.cmd().Reason != "waiting for memory: needs 7.0 GiB, and running commands hold, are guaranteed or expect 14.6 GiB (21.6 GiB with it, limit 16.0 GiB)" {
		t.Fatalf("guaranteed = (%v, %q), want queued for memory", guaranteed.cmd().State, guaranteed.cmd().Reason)
	}
}

// cladefsd's DAX extent cache lives in memfd/shmem, which Linux /proc/meminfo
// excludes from MemAvailable even though cladefsd evicts everything above its
// protected floor on demand. Both host-domain admission checks and reported
// heartbeat usage must credit reclaimable DAX cache above floor, while cgroup
// slice-domain readings (which exclude cladefsd) must not double-credit it.
func TestReclaimableCladefsDAXCacheCreditedOnHostDomain(t *testing.T) {
	t.Parallel()
	const GiB = int64(1 << 30)
	e, units, sys, now := parkEngine(t)

	// Simulate ubu1: 28 GiB physical RAM, 18 GiB work slice (backstop.High),
	// 27 GiB raw host used (~96.4% >= fullAt 95%) because cladefsd holds
	// 9 GiB of DAX cache above its 3.5 GiB floor (5.5 GiB reclaimable).
	e.mu.Lock()
	e.resources.MemoryBytes = 18 * GiB
	e.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      uint64(9 * GiB),
		ExtentCacheFloorBytes: uint64(3*GiB + 512<<20),
		ExtentCacheLimitBytes: uint64(12 * GiB),
	}
	e.mu.Unlock()
	sys.Mem.Total = 28 * GiB
	sys.Mem.Available = 1 * GiB // 27 GiB raw used (96.4%), 6.5 GiB effective available (76.8% used)
	sys.Mem.Domain = ""
	e.Sample()

	// Heartbeat MemoryUsedBytes must project effective available RAM (6.5 GiB)
	// against the 18 GiB slice budget (18 - 6.5 = 11.5 GiB), never raw 27 GiB.
	if got, want := e.Heartbeat("cl").Usage.GetMemoryUsedBytes(), 11*GiB+512<<20; got != want {
		t.Fatalf("reported MemoryUsedBytes = %s, want %s (18 GiB slice minus 6.5 GiB effective avail)", gib(got), gib(want))
	}

	// Start one command, then admit a second with explicit --mem-low 4G:
	// raw MemAvailable is only 1 GiB, but effective available is 6.5 GiB.
	_ = e.start(t, units, now, "run-1", "a", "build")
	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: "run-2", WorkspaceId: "b", Args: []string{"sleep", "60"},
		Limits: &pb.CommandLimits{MemoryLowBytes: 4 * GiB},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-run-2") })
	e.step(t.Context())
	if got := e.commands["run-2"].cmd(); got.State != running {
		t.Fatalf("run-2 with 5.5 GiB reclaimable DAX cache = %v (%q), want running", got.State, got.Reason)
	}

	// Once cladefsd cache is at or below its floor, zero credit applies and
	// 96.4% host RAM used still holds new work at fullAt.
	e.mu.Lock()
	e.objectStore.ExtentCacheBytes = uint64(3 * GiB)
	e.mu.Unlock()
	e.Sample()
	*now = now.Add(time.Second)
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{
		Id: "wait-floor", WorkspaceId: "c", Args: []string{"sleep", "60"},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-wait-floor") })
	e.step(t.Context())
	if got := e.commands["wait-floor"].cmd(); got.State != queued || !strings.Contains(got.Reason, "in use") {
		t.Fatalf("wait-floor at 96%% host RAM with cache below floor = %v (%q), want queued at fullAt", got.State, got.Reason)
	}

	// On a cgroup slice domain (mem.Domain != ""), cladefsd runs outside the
	// slice so warm DAX cache above floor must NOT be subtracted from slice use.
	e.mu.Lock()
	e.objectStore.ExtentCacheBytes = uint64(9 * GiB)
	e.mu.Unlock()
	sys.Mem.Total = 18 * GiB
	sys.Mem.Available = 512 << 20 // 97.2% of slice used
	sys.Mem.Domain = "/user.slice/user-1000-hotbed.slice"
	e.Sample()
	e.step(t.Context())
	if got := e.commands["wait-floor"].cmd(); got.State != queued || !strings.Contains(got.Reason, "in use") {
		t.Fatalf("wait-floor at 97%% slice RAM = %v (%q), want queued (no DAX credit on slice domain)", got.State, got.Reason)
	}
}

// envValue is the value env sets key to, or "".
func envValue(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

// runInVMs has e, made without a runtime, run its VM workspaces' commands
// in VMs of a trackingRuntime, as NewEngine has an engine with a runtime.
func runInVMs(t *testing.T, e *Engine) {
	t.Helper()
	e.cfg.Runtime = &trackingRuntime{}
	e.cfg.RuntimeFor = e.isVMWorkspace
	e.guest = newGuestExecutor(t.Context(), e.cfg.Runtime, e.cfg.Units, 0, 0)
	t.Cleanup(e.guest.Close)
}

// A queued command started by hand goes past the node's holds: here memory
// reserved past the limit. It is recorded as an intervention, and still waits
// for what it cannot start without, such as its workspace being ready. A
// measurement, or one not queued, cannot be started so.
func TestStartByHandGoesPastTheNodesHolds(t *testing.T) {
	t.Parallel()
	e, units, _, now := parkEngine(t)
	e.start(t, units, now, "build-1", "a", "build")
	units.SetAnon("hotbed-build-1", 17<<30) // past the 16 GiB limit
	e.step(t.Context())
	run := func(id, ws string, bench bool) *command {
		t.Helper()
		*now = now.Add(time.Second)
		if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: id, WorkspaceId: ws, Args: []string{"sleep", "60"}, Bench: bench}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { units.Stop(context.WithoutCancel(t.Context()), "hotbed-"+id) })
		e.step(t.Context())
		return e.commands[id]
	}
	next := run("next-1", "b", false)
	if s := next.cmd().State; s != queued || !strings.HasPrefix(next.cmd().Reason, "waiting for memory") {
		t.Fatalf("next-1 = (%v, %q), want queued for memory", s, next.cmd().Reason)
	}

	got, err := e.Start(t.Context(), "next-1", Intervention{Host: "laptop", Comment: "it is small"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != queued || len(got.Interventions) != 1 || got.Interventions[0].Kind != pb.InterventionKind_INTERVENTION_KIND_START ||
		got.Interventions[0].Comment != "it is small" || got.Interventions[0].By.GetHost() != "laptop" {
		t.Fatalf("Start = %v with interventions %v, want still queued with the start recorded", got.State, got.Interventions)
	}
	if _, err := e.Start(t.Context(), "next-1", Intervention{Host: "laptop"}); api.CodeOf(err) != api.CodeConflict {
		t.Errorf("starting it twice: err = %v, want CodeConflict", err)
	}
	e.step(t.Context())
	if s := next.cmd().State; s != running {
		t.Fatalf("next-1 after Start = (%v, %q), want running past memory", s, next.cmd().Reason)
	}
	tl := next.cmd().Timeline
	if i := slices.IndexFunc(tl, func(ev *pb.CommandEvent) bool { return ev.What == "started by hand" }); i < 0 ||
		tl[i].Detail != `started by laptop: "it is small".` || tl[i+1].What != "admitted" {
		t.Errorf("timeline = %v, want started by hand, then admitted", tl)
	}
	if _, err := e.Start(t.Context(), "next-1", Intervention{Host: "laptop"}); api.CodeOf(err) != api.CodeConflict ||
		message(err) != "command next-1 is running, not queued: there is nothing to start" {
		t.Errorf("starting it once running: err = %v", err)
	}

	// Its workspace not ready: it still waits for that.
	e.workspaces["c"].ws().State = preparing
	e.workspaces["c"].ws().Reason = "forking"
	waits := run("next-2", "c", false)
	if _, err := e.Start(t.Context(), "next-2", Intervention{Host: "laptop"}); err != nil {
		t.Fatal(err)
	}
	e.step(t.Context())
	if s := waits.cmd().State; s != queued || waits.cmd().Reason != "forking" {
		t.Fatalf("next-2 in a preparing workspace = (%v, %q), want queued, forking", s, waits.cmd().Reason)
	}
	e.workspaces["c"].ws().State = idle
	e.step(t.Context())
	if s := waits.cmd().State; s != running {
		t.Fatalf("next-2 once its workspace is ready = (%v, %q), want running", s, waits.cmd().Reason)
	}

	// A measurement cannot be started past the node's holds.
	e.mu.Lock()
	e.commands["bench-1"] = e.newCommand(&pb.CommandRecord{Command: &pb.Command{Id: "bench-1", WorkspaceId: "d", State: queued, Bench: true}})
	e.mu.Unlock()
	if _, err := e.Start(t.Context(), "bench-1", Intervention{Host: "laptop"}); api.CodeOf(err) != api.CodeConflict ||
		!strings.Contains(err.Error(), "is a measurement") {
		t.Errorf("starting a measurement: err = %v, want CodeConflict, a measurement", err)
	}
}

func TestAttachedVMCommandReservesDefaultMemory(t *testing.T) {
	t.Parallel()
	e, _, _, _ := parkEngine(t)
	e.mu.Lock()
	e.workspaces["w-chroot"] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "w-chroot", Runtime: "cladefs", State: idle}}}
	e.workspaces["w-vm"] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "w-vm", Runtime: "vm", State: idle}}}
	e.vmWorkspaces.Store("w-vm", struct{}{})
	attachedChroot := e.newCommand(&pb.CommandRecord{Command: &pb.Command{Id: "c-chroot", WorkspaceId: "w-chroot", Runtime: "cladefs", Attached: true, State: running}})
	attachedVM := e.newCommand(&pb.CommandRecord{Command: &pb.Command{Id: "c-vm", WorkspaceId: "w-vm", Runtime: "vm", Attached: true, State: running}})
	gotChroot := e.reservation(attachedChroot)
	gotVM := e.reservation(attachedVM)
	e.mu.Unlock()

	if gotChroot != quickReservation {
		t.Fatalf("attached chroot reservation = %d, want quickReservation %d", gotChroot, quickReservation)
	}
	if gotVM != defaultReservation {
		t.Fatalf("attached VM reservation = %d, want defaultReservation %d (board 16511)", gotVM, defaultReservation)
	}
}

func TestWorkDiskFullNote(t *testing.T) {
	t.Parallel()
	// Healthy disks produce no warning.
	if got := workDiskFullNote(0, 0); got != "" {
		t.Fatalf("zero total = %q, want empty", got)
	}
	if got := workDiskFullNote(256<<30, 100<<30); got != "" {
		t.Fatalf("healthy 256G disk = %q, want empty", got)
	}
	if got := workDiskFullNote(4<<30, 1500<<20); got != "" {
		t.Fatalf("small 4G test disk at 62%% = %q, want empty", got)
	}

	// 255 / 256 GiB used (1 GiB free) and 0 B free both surface clear disk-full notes.
	nearly := workDiskFullNote(256<<30, 900<<20)
	if !strings.Contains(nearly, "workspace disk nearly full") || !strings.Contains(nearly, "900 MiB free on /work") {
		t.Fatalf("nearly full note = %q", nearly)
	}
	full := workDiskFullNote(256<<30, 0)
	if !strings.Contains(full, "workspace disk full") || !strings.Contains(full, "0 B free on /work") {
		t.Fatalf("full note = %q", full)
	}
}

// Board 16689: when 6 freshly-admitted VM commands ([2G, 4G, 4G, 4G, 4G, 6G])
// all started with PeakHeldBytes == 0 after a --bench hold lifted on 18.48 GiB
// ubu1, pooling 100% of their estimates under sqrt() computed 10.20 GiB and
// admitted all 6 VMs in 19s, thrashing host swap for 25 minutes. Charging a
// linear steady-state baseline for VM commands prevents the burst stampede.
func TestVMAdmissionChargesLinearSteadyStateBaseline(t *testing.T) {
	t.Parallel()
	e, _, _, _ := parkEngine(t)
	const gib = int64(1 << 30)
	limit := 18*gib + 492<<20 // ~18.48 GiB (ubu1's admitLimit)

	e.mu.Lock()
	defer e.mu.Unlock()
	e.resources.MemoryBytes = limit

	mkVM := func(id string, estGiB int64, st pb.CommandState) *command {
		ws := "ws-" + id
		e.workspaces[ws] = &workspace{rec: &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: ws, Runtime: "vm", State: idle}}}
		e.vmWorkspaces.Store(ws, struct{}{})
		var est *pb.CommandEstimate
		if estGiB > 0 {
			est = &pb.CommandEstimate{MemoryBytes: estGiB * gib}
		}
		return e.newCommand(&pb.CommandRecord{Command: &pb.Command{
			Id: id, WorkspaceId: ws, Runtime: "vm", State: st, Estimate: est,
		}})
	}

	for _, spec := range []struct {
		id  string
		est int64
	}{
		{"c1", 0}, // 2G default
		{"c2", 4},
		{"c3", 4},
		{"c4", 4},
		{"c5", 4},
	} {
		c := mkVM(spec.id, spec.est, running)
		e.commands[c.cmd().Id] = c
	}
	sixth := mkVM("c6", 6, queued)
	withSixth := e.reservedWith(sixth)
	if withSixth <= limit {
		t.Fatalf("reservedWith(6th VM) = %s <= limit %s; VM steady-state baseline must prevent 6-VM burst stampede", gibStr(withSixth), gibStr(limit))
	}

	// Single VM alone still reserves exactly its estimate (owed + growth == r).
	o, g := e.charge(sixth)
	if o != 6*gib*vmSteadyStateBaselinePct/100 || o+g != 6*gib {
		t.Fatalf("charge(6G VM) = (%d, %d), want owed=%d total=%d", o, g, 6*gib*vmSteadyStateBaselinePct/100, 6*gib)
	}
}

func gibStr(b int64) string { return gib(b) }

// On macOS two lightly loaded guests can each grow to the entire worker
// budget before pressure telemetry catches up (#16823).
func TestDarwinVMAdmissionBudgetsDistinctGuests(t *testing.T) {
	t.Parallel()
	e, _, _, _ := parkEngine(t)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resources.Os = "darwin"
	e.resources.MemoryBytes = 36 << 30
	vm := func(id, ws string, size int64, state pb.CommandState) *command {
		return e.newCommand(&pb.CommandRecord{Command: &pb.Command{
			Id: id, WorkspaceId: ws, Runtime: "vm", State: state, VmMemoryBytes: size,
			Estimate: &pb.CommandEstimate{MemoryBytes: 1 << 30},
		}})
	}
	first := vm("first", "a", 0, running)
	e.commands["first"] = first
	next := vm("next", "b", 0, queued)
	check := func(wantBlock bool) {
		t.Helper()
		kind, why := e.room(next)
		if wantBlock {
			if kind != "memory" || !strings.Contains(why, "VM RAM") {
				t.Fatalf("expected guest RAM hold, got %q %q", kind, why)
			}
		} else if why != "" {
			t.Fatalf("unexpected hold: %s", why)
		}
	}
	check(true)
	e.resources.Os = "linux"
	check(false)
	e.resources.Os = "darwin"
	next.cmd().Runtime = "host"
	check(false)
	next.cmd().Runtime = "vm"
	first.cmd().VmMemoryBytes = 20 << 30
	next.cmd().VmMemoryBytes = 16 << 30
	e.commands["server"] = vm("server", "a", 20<<30, running)
	e.workspaces["a"].vmUsed = true
	e.workspaces["a"].vmBoot = e.vmBoot(first)
	first.cmd().VmMemoryBytes = 0 // joined the server without specifying a size
	check(false)
	next.cmd().VmMemoryBytes++
	check(true)
	next.cmd().WorkspaceId = "a"
	check(false)
	next.cmd().WorkspaceId = "b"
	delete(e.commands, "server")
	next.cmd().VmMemoryBytes = 16 << 30
	check(false)
	first.cmd().State = succeeded
	next.cmd().VmMemoryBytes = 0
	check(false)
	// A base freshen uses its own temporary VM, even without a workspace.
	build := vm("freshen", "", 0, running)
	build.cmd().Runtime = ""
	build.managedFreshen = &managedFreshen{vmID: "base-demo"}
	e.commands["freshen"] = build
	check(true)
}
