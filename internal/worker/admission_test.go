package worker

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/sysinfo"
)

// feedOf is the engine's feed events of a kind, oldest first.
func feedOf(t *testing.T, e *Engine, kind string) []string {
	t.Helper()
	evs, err := e.Events(0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Feed != nil && ev.Feed.Kind == kind {
			out = append(out, ev.Feed.Text)
		}
	}
	return out
}

func signal(a *pb.Admission, name string) *pb.AdmissionSignal {
	for _, s := range a.Signals {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// CPU pressure reaching 60% holds new work; it starts again only once
// pressure is under 30% and has not reached 60% for 30 seconds. Every hold,
// resume and wait is an event, and the heartbeat says why work waits.
func TestCPUPressureHoldsNewWork(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	sys := e.cfg.System.(*fake.System)

	sys.SetCPUPressure(70)
	e.Sample()
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "c-2", WorkspaceId: "w", Args: []string{"sleep", "300"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.cfg.Units.Stop(context.WithoutCancel(t.Context()), "hotbed-c-2") })
	e.admit(t.Context())
	c2 := e.commands["c-2"].cmd()
	if want := "waiting: CPU pressure 70% (peak 70% in the last 30s); the node holds new work until it is under 30%"; c2.State != queued || c2.Reason != want {
		t.Fatalf("c-2 at 70%% CPU pressure is %v: %q, want queued: %q", c2.State, c2.Reason, want)
	}
	if got, want := feedOf(t, e, "hold"), []string{"hold new work: CPU pressure 70% (peak 70% in the last 30s); new work starts again under 30%"}; !slices.Equal(got, want) {
		t.Errorf("hold events = %q, want %q", got, want)
	}
	if got := feedOf(t, e, "wait"); len(got) != 1 || !strings.HasPrefix(got[0], "wait sleep 300 · waiting: CPU pressure 70%") {
		t.Errorf("wait events = %q, want one for c-2", got)
	}
	a := e.Heartbeat("c").Admission
	cpu := signal(a, "cpu-pressure")
	if !a.Holding || a.Queued != 1 || cpu.Value != 70 || cpu.Limit != 60 || cpu.Resume != 30 || !cpu.Holding || cpu.Waiting != 1 {
		t.Errorf("admission while held = %v", a)
	}

	// Under 30%, but 70% was reached within 30 seconds: still held.
	now = now.Add(10 * time.Second)
	sys.SetCPUPressure(25)
	e.Sample()
	e.admit(t.Context())
	if s := e.state("c-2"); s != queued {
		t.Fatalf("10s after 70%%, at 25%%, c-2 is %v, want queued", s)
	}

	// Past the window, under 30%: work starts again.
	now = now.Add(25 * time.Second)
	e.Sample()
	e.admit(t.Context())
	if s := e.state("c-2"); s != running {
		t.Fatalf("35s after 70%%, at 25%%, c-2 is %v, want running", s)
	}
	if got, want := feedOf(t, e, "unhold"), []string{"start new work again after holding it 35s (cpu)"}; !slices.Equal(got, want) {
		t.Errorf("resume events = %q, want %q", got, want)
	}
	if a := e.Heartbeat("c").Admission; a.Holding || a.Reason != "" || signal(a, "cpu-pressure").Holding {
		t.Errorf("admission after resuming = %v", a)
	}

	// Between the marks, nothing holds work that is not already held.
	now = now.Add(5 * time.Second)
	sys.SetCPUPressure(50)
	e.Sample()
	if e.cpu.holding {
		t.Error("50% CPU pressure, never at 60% since resuming, holds new work")
	}
}

// cladefsd reporting host memory full (or evicting at/near its floor) holds
// new work even when the work slice itself reports 0% memory PSI — preventing
// new VMs from piling onto a node whose DAX cache is already starved.
func TestCladefsMemoryStarvationHoldsNewWork(t *testing.T) {
	t.Parallel()
	const GiB = 1 << 30
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)

	// 1. cladefsd host memory full -> holds new work despite 0% slice PSI.
	e.mu.Lock()
	e.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      4 * GiB,
		ExtentCacheLimitBytes: 4 * GiB,
		ExtentCacheFloorBytes: 4 * GiB,
		MemoryPressure:        true,
		MemoryFull:            true,
	}
	e.mu.Unlock()
	e.Sample()

	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "c-cladefs", WorkspaceId: "w", Args: []string{"sleep", "300"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.cfg.Units.Stop(context.WithoutCancel(t.Context()), "hotbed-c-cladefs") })
	e.admit(t.Context())

	c := e.commands["c-cladefs"].cmd()
	if c.State != queued || !strings.Contains(c.Reason, "cladefsd host memory full") {
		t.Fatalf("c-cladefs while cladefsd full = %v: %q, want queued for cladefsd host memory full", c.State, c.Reason)
	}
	a := e.Heartbeat("c").Admission
	sig := signal(a, "cladefs-memory")
	if !a.Holding || sig == nil || !sig.Holding || !sig.Floor || sig.Waiting != 1 || sig.Limit != float64(4*GiB) || sig.Resume != float64(4*GiB+1*GiB) {
		t.Fatalf("admission while cladefsd full = %+v (signal=%+v)", a, sig)
	}
	if holds := feedOf(t, e, "hold"); len(holds) != 1 || !strings.Contains(holds[0], "cladefsd host memory full") {
		t.Errorf("hold events = %q, want cladefsd full hold", holds)
	}

	// 2. No longer full, but still evicting within the 12.5% hold band -> still holds.
	now = now.Add(10 * time.Second)
	e.mu.Lock()
	e.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      4 * GiB,
		ExtentCacheLimitBytes: 4*GiB + 512<<20,
		ExtentCacheFloorBytes: 4 * GiB,
		MemoryPressure:        true,
		MemoryFull:            false,
	}
	e.mu.Unlock()
	e.Sample()
	e.admit(t.Context())
	if s := e.state("c-cladefs"); s != queued {
		t.Fatalf("c-cladefs while pressured near floor = %v, want queued", s)
	}

	// 2b. Limit briefly bounces above 1.125x floor (4.5 GiB) to 4.75 GiB while
	// still pressured (< 1.25x floor resume band) -> hysteresis keeps the hold
	// latched with zero unhold/hold flapping.
	now = now.Add(5 * time.Second)
	e.mu.Lock()
	e.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      4*GiB + 512<<20,
		ExtentCacheLimitBytes: 4*GiB + 768<<20,
		ExtentCacheFloorBytes: 4 * GiB,
		MemoryPressure:        true,
		MemoryFull:            false,
	}
	e.mu.Unlock()
	e.Sample()
	e.admit(t.Context())
	if s := e.state("c-cladefs"); s != queued {
		t.Fatalf("c-cladefs in hysteresis band = %v, want queued", s)
	}
	if unholds := feedOf(t, e, "unhold"); len(unholds) != 0 {
		t.Fatalf("unexpected unhold while oscillating in hysteresis band: %q", unholds)
	}
	if holds := feedOf(t, e, "hold"); len(holds) != 1 {
		t.Fatalf("hold events = %d, want 1 (no flapping)", len(holds))
	}

	// 3. Routine cold-cache trimming at/above the 25% resume band (5 GiB) -> resumes and admits!
	now = now.Add(10 * time.Second)
	e.mu.Lock()
	e.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      5 * GiB,
		ExtentCacheLimitBytes: 5 * GiB,
		ExtentCacheFloorBytes: 4 * GiB,
		MemoryPressure:        true,
		MemoryFull:            false,
	}
	e.mu.Unlock()
	e.Sample()
	e.admit(t.Context())
	if s := e.state("c-cladefs"); s != running {
		t.Fatalf("c-cladefs with warm cache above 12.5%% floor band = %v, want running", s)
	}
	if unholds := feedOf(t, e, "unhold"); len(unholds) != 1 || !strings.Contains(unholds[0], "cladefs-memory") {
		t.Errorf("unhold events = %q, want cladefs-memory unhold", unholds)
	}
	if a := e.Heartbeat("c").Admission; a.Holding || signal(a, "cladefs-memory").Holding {
		t.Errorf("admission after cladefsd recovery = %+v", a)
	}
}

func TestFeedCommandLabel(t *testing.T) {
	t.Parallel()
	if got := feedCommandLabel(&pb.Command{Argv: "sleep 60"}); got != "sleep 60" {
		t.Fatalf("short argv = %q, want %q", got, "sleep 60")
	}
	if got := feedCommandLabel(&pb.Command{
		Argv:        "sh -c 'exec hotbed-guestd __ci-exec'",
		Description: "  CI / test (madsim)\n  ",
	}); got != "CI / test (madsim)" {
		t.Fatalf("description preferred = %q, want %q", got, "CI / test (madsim)")
	}
	multiline := "bash -c '\nset -euo pipefail\n" + strings.Repeat("echo hello world\n", 20) + "'"
	got := feedCommandLabel(&pb.Command{Argv: multiline})
	if strings.ContainsAny(got, "\n\r\t") {
		t.Fatalf("label contains control whitespace: %q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("long label not truncated with ellipsis: %q", got)
	}
	if len([]rune(got)) != maxFeedCommandLabelRunes {
		t.Fatalf("len(runes) = %d, want %d", len([]rune(got)), maxFeedCommandLabelRunes)
	}
}

func TestAdmissionCladefsMemoryIsReadOnly(t *testing.T) {
	t.Parallel()
	const GiB = 1 << 30
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)

	// Setting objectStore without weighing must NOT let admission() mutate e.cladefsMemHolding.
	e.mu.Lock()
	e.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      4 * GiB,
		ExtentCacheLimitBytes: 4 * GiB,
		ExtentCacheFloorBytes: 4 * GiB,
		MemoryPressure:        true,
		MemoryFull:            true,
	}
	adm := e.admission()
	mutated := e.cladefsMemHolding
	e.mu.Unlock()
	if mutated {
		t.Fatal("admission() mutated e.cladefsMemHolding as a side effect")
	}
	if sig := signal(adm, "cladefs-memory"); sig == nil || !sig.Holding {
		t.Fatalf("cladefs-memory signal while full = %+v, want Holding=true", sig)
	}

	// weighHold latches e.cladefsMemHolding; reading admission() after recovery
	// before the next weighHold must not clear the latched hysteresis state.
	e.mu.Lock()
	e.weighHold(now)
	if !e.cladefsMemHolding {
		e.mu.Unlock()
		t.Fatal("weighHold did not latch e.cladefsMemHolding")
	}
	e.objectStore = &pb.ObjectStoreStats{
		ExtentCacheBytes:      5 * GiB,
		ExtentCacheLimitBytes: 5 * GiB,
		ExtentCacheFloorBytes: 4 * GiB,
		MemoryPressure:        true,
	}
	_ = e.admission()
	stillLatched := e.cladefsMemHolding
	e.weighHold(now.Add(5 * time.Second))
	clearedAfterWeigh := !e.cladefsMemHolding
	e.mu.Unlock()
	if !stillLatched {
		t.Fatal("admission() cleared latched e.cladefsMemHolding before weighHold")
	}
	if !clearedAfterWeigh {
		t.Fatal("weighHold did not clear e.cladefsMemHolding after recovery")
	}
}

func TestCPUGateWeighCompactsBackingArray(t *testing.T) {
	t.Parallel()
	var g cpuGate
	t0 := time.Unix(1795300000, 0)
	for i := range 1000 {
		g.weigh(t0.Add(time.Duration(i)*5*time.Second), 10, 0.5)
	}
	if len(g.recent) > 8 {
		t.Fatalf("len(g.recent) = %d, want <= 8 for 30s window at 5s interval", len(g.recent))
	}
	if cap(g.recent) > 32 {
		t.Fatalf("cap(g.recent) = %d, want bounded backing array after 1000 samples", cap(g.recent))
	}
}

// Sustained host CPU saturation (busy >= 95% with pressure >= 20% for 60s)
// holds new work even when PSI stays below 60% (board 20514: 48-CPU host at
// 99.6% busy with 18-25% PSI). A single busy VM with low PSI (<= 10%) or a
// burst under 60s never triggers it, and clearing pressure below 15% (e.g.
// down to one busy VM) or busy below 85% resumes admission after the cool-down
// window.
func TestCPUSaturationHoldsNewWork(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	e := limited(t, &now)
	sys := e.cfg.System.(*fake.System)

	// 1. A single busy VM (99% busy, 10% PSI) never locks out the node.
	sys.SetCPU(sysinfo.CPUShare{Busy: 0.99})
	sys.SetCPUPressure(10)
	for range 20 {
		e.Sample()
		now = now.Add(5 * time.Second)
	}
	if e.cpu.holding {
		t.Fatal("99% busy with 10% PSI held new work; a single busy VM must not lock out the node")
	}

	// 2. A 45s saturation burst does not trigger a hold (allows bursting).
	sys.SetCPU(sysinfo.CPUShare{Busy: 0.996})
	sys.SetCPUPressure(22)
	for range 10 { // spans 45s
		e.Sample()
		now = now.Add(5 * time.Second)
	}
	if e.cpu.holding {
		t.Fatal("45s saturation burst held new work before cpuSatWindow elapsed")
	}
	sys.SetCPU(sysinfo.CPUShare{Busy: 0.60})
	sys.SetCPUPressure(5)
	e.Sample()
	now = now.Add(5 * time.Second)

	// 3. Sustained 99.6% busy + 22% PSI across cpuSatWindow (60s) holds new work.
	sys.SetCPU(sysinfo.CPUShare{Busy: 0.996})
	sys.SetCPUPressure(22)
	for i := range 13 { // 0s, 5s, ..., 60s
		e.Sample()
		if i < 12 && e.cpu.holding {
			t.Fatalf("held too early at %ds", i*5)
		}
		if i < 12 {
			now = now.Add(5 * time.Second)
		}
	}
	if !e.cpu.holding {
		t.Fatal("sustained 99.6% busy + 22% PSI for 60s did not hold new work")
	}
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "c-sat", WorkspaceId: "w", Args: []string{"sleep", "300"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.cfg.Units.Stop(context.WithoutCancel(t.Context()), "hotbed-c-sat") })
	e.admit(t.Context())
	c := e.commands["c-sat"].cmd()
	if c.State != queued || !strings.Contains(c.Reason, "CPU saturated") {
		t.Fatalf("c-sat while saturated = %v: %q, want queued with CPU saturated reason", c.State, c.Reason)
	}
	a := e.Heartbeat("c").Admission
	sig := signal(a, "cpu-pressure")
	if !a.Holding || sig == nil || !sig.Holding || sig.Waiting != 1 || !strings.Contains(sig.Detail, "saturated") {
		t.Fatalf("admission while saturated = %+v (signal=%+v)", a, sig)
	}

	// 4. Contention clears to 12% PSI (even if one VM still keeps CPUs 99% busy):
	// holds during 30s cool-down, then resumes so one VM cannot lock out the node.
	now = now.Add(10 * time.Second)
	sys.SetCPU(sysinfo.CPUShare{Busy: 0.99})
	sys.SetCPUPressure(12)
	e.Sample()
	e.admit(t.Context())
	if s := e.state("c-sat"); s != queued {
		t.Fatalf("10s after saturation ended, c-sat is %v, want queued during cool-down", s)
	}
	now = now.Add(25 * time.Second) // 35s after last saturated reading
	e.Sample()
	e.admit(t.Context())
	if s := e.state("c-sat"); s != running {
		t.Fatalf("35s after saturation cleared to 12%% PSI, c-sat is %v, want running", s)
	}

	// 5. High-PSI hold (70%) dipping to 22% while CPUs stay 99% busy for >= 60s
	// transitions into sustained saturation hold instead of unholding onto a
	// saturated host.
	now = now.Add(5 * time.Second)
	sys.SetCPU(sysinfo.CPUShare{Busy: 0.99})
	sys.SetCPUPressure(70)
	e.Sample()
	if !e.cpu.holding {
		t.Fatal("70% PSI did not hold")
	}
	for range 13 { // 65s at 99% busy, 22% PSI (stays held: first by peak>=60%, then sustained saturation)
		now = now.Add(5 * time.Second)
		sys.SetCPUPressure(22)
		e.Sample()
	}
	if !e.cpu.holding {
		t.Fatal("prematurely unheld while host remained 99% busy with 22% PSI")
	}
	// Once CPU busy drops under 85% and cools down for 30s, it resumes.
	sys.SetCPU(sysinfo.CPUShare{Busy: 0.70})
	sys.SetCPUPressure(16)
	now = now.Add(5 * time.Second)
	e.Sample()
	if !e.cpu.holding {
		t.Fatal("resumed before cool-down elapsed")
	}
	now = now.Add(30 * time.Second)
	e.Sample()
	if e.cpu.holding {
		t.Fatal("still holding 35s after busy dropped to 70%")
	}
}
