package worker

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/diskhold"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/sysinfo"
)

// CPU pressure (PSI some avg10, %) and sustained saturation past which more
// work makes all of it slower: the node holds new work once pressure reaches
// cpuHoldAt, OR once host CPUs stay saturated (busy >= cpuSatBusyAt with
// pressure >= cpuSatPressureAt) continuously for cpuSatWindow. On large hosts
// (e.g. 48 CPUs at 99.6% busy), a dozen stalled threads produce only 18-25%
// system-wide PSI — well under cpuHoldAt — while a single busy VM stays near
// 0-5% PSI because it has at most host-CPU vCPU threads, and short bursts under
// cpuSatWindow are allowed to fully utilize the CPUs (board 20514).
// High-PSI holds resume once pressure is under cpuResumeAt and has not reached
// cpuHoldAt for cpuWindow; saturation holds resume once busy drops under
// cpuSatResumeBusy or pressure drops under cpuSatResumePressure for cpuWindow.
// Measurements, on CPUs of their own, are not held.
const (
	cpuHoldAt            = 60.0
	cpuResumeAt          = 30.0
	cpuSatBusyAt         = 0.95
	cpuSatPressureAt     = 20.0
	cpuSatResumeBusy     = 0.85
	cpuSatResumePressure = 15.0
	cpuWindow            = 30 * time.Second
	cpuSatWindow         = 60 * time.Second
)

// pressureAt is one CPU pressure reading.
type pressureAt struct {
	at time.Time
	v  float64
}

// cpuGate holds new work while the CPUs are saturated.
type cpuGate struct {
	holding         bool
	saturated       bool
	saturatedSince  time.Time
	lastSaturatedAt time.Time
	// recent is the readings of the last cpuWindow, oldest first.
	recent []pressureAt
}

// peak is the highest reading of the last cpuWindow.
func (g *cpuGate) peak() float64 {
	var p float64
	for _, r := range g.recent {
		p = max(p, r.v)
	}
	return p
}

// weigh takes a CPU pressure (%) and CPU busy ([0,1]) reading and says whether
// the gate now holds new work.
func (g *cpuGate) weigh(now time.Time, v, busy float64) bool {
	g.recent = append(g.recent, pressureAt{now, v})
	drop := 0
	for drop < len(g.recent) && now.Sub(g.recent[drop].at) > cpuWindow {
		drop++
	}
	if drop > 0 {
		n := copy(g.recent, g.recent[drop:])
		clear(g.recent[n:])
		g.recent = g.recent[:n]
	}
	isSaturated := busy >= cpuSatBusyAt && v >= cpuSatPressureAt
	if isSaturated {
		if g.saturatedSince.IsZero() {
			g.saturatedSince = now
		}
		g.lastSaturatedAt = now
	} else {
		g.saturatedSince = time.Time{}
	}
	sustainedSaturation := isSaturated && now.Sub(g.saturatedSince) >= cpuSatWindow
	satClear := busy < cpuSatResumeBusy || v < cpuSatResumePressure
	satCool := g.lastSaturatedAt.IsZero() || now.Sub(g.lastSaturatedAt) >= cpuWindow

	switch {
	case v >= cpuHoldAt:
		g.holding = true
		g.saturated = false
	case sustainedSaturation:
		g.holding = true
		g.saturated = true
	case g.holding && v < cpuResumeAt && g.peak() < cpuHoldAt:
		if isSaturated {
			g.saturated = true
		} else if !g.saturated || (satClear && satCool) {
			g.holding = false
			g.saturated = false
			g.lastSaturatedAt = time.Time{}
		}
	}
	return g.holding
}

func (g *cpuGate) holdReason(pressure, busy float64) string {
	if g.saturated && g.peak() < cpuHoldAt {
		return fmt.Sprintf("CPU saturated (%.0f%% busy, %.0f%% pressure for %s); new work starts again under %.0f%% busy or %.0f%% pressure",
			busy*100, pressure, cpuSatWindow, cpuSatResumeBusy*100, cpuSatResumePressure)
	}
	return fmt.Sprintf("CPU pressure %.0f%% (peak %.0f%% in the last %s); new work starts again under %.0f%%",
		pressure, g.peak(), cpuWindow, cpuResumeAt)
}

func (g *cpuGate) waitReason(pressure, busy float64) string {
	if g.saturated && g.peak() < cpuHoldAt {
		return fmt.Sprintf("waiting: CPU saturated (%.0f%% busy, %.0f%% pressure for %s); the node holds new work until it is under %.0f%% busy or %.0f%% pressure",
			busy*100, pressure, cpuSatWindow, cpuSatResumeBusy*100, cpuSatResumePressure)
	}
	return fmt.Sprintf("waiting: CPU pressure %.0f%% (peak %.0f%% in the last %s); the node holds new work until it is under %.0f%%",
		pressure, g.peak(), cpuWindow, cpuResumeAt)
}

func (g *cpuGate) signalDetail(busy float64) string {
	if g.saturated && g.peak() < cpuHoldAt {
		return fmt.Sprintf("saturated (%.0f%% busy, peak %.0f%% pressure in the last %s; holds at %.0f%% busy + %.0f%% pressure for %s); measurements are not held",
			busy*100, g.peak(), cpuWindow, cpuSatBusyAt*100, cpuSatPressureAt, cpuSatWindow)
	}
	return fmt.Sprintf("peak %.0f%% in the last %s; measurements are not held", g.peak(), cpuWindow)
}

// hold is why the node holds new work, and since when; zero when it
// does not.
type hold struct {
	kind, reason string
	since        time.Time
}

// weighMemPressure updates e.memPressureHolding with hysteresis: holds once
// memory PSI (some avg10) reaches admitPressure and clears once it drops below
// memPressureResumeAt. Call with e.mu held.
func (e *Engine) weighMemPressure(p float64) bool {
	switch {
	case p >= admitPressure:
		e.memPressureHolding = true
	case e.memPressureHolding && p < memPressureResumeAt:
		e.memPressureHolding = false
	}
	return e.memPressureHolding
}

// weighCladefsMemory updates e.cladefsMemHolding with hysteresis: engages when
// the host is full (cache at floor) or actively evicting within 12.5% above
// floor (limit <= 1.125*floor), and stays held while still pressured until the
// cache allowance recovers to >= 25% above floor (limit >= 1.25*floor). This
// prevents 5s hold/unhold flapping when the DAX cache allowance oscillates
// near floor. Call with e.mu held.
func (e *Engine) weighCladefsMemory() bool {
	held, _ := e.cladefsMemoryStarved()
	e.cladefsMemHolding = held
	return held
}

// cladefsMemoryStarved reports whether cladefsd's memory governor currently
// holds new work (pure/read-only: does not mutate e.cladefsMemHolding).
// Call with e.mu held.
func (e *Engine) cladefsMemoryStarved() (bool, string) {
	os := e.objectStore
	if os == nil {
		return false, ""
	}
	floor := os.GetExtentCacheFloorBytes()
	limit := os.GetExtentCacheLimitBytes()
	used := os.GetExtentCacheBytes()
	holdBand := floor + floor/8
	resumeBand := floor + floor/4
	switch {
	case os.GetMemoryFull():
		if floor > 0 {
			return true, fmt.Sprintf("cladefsd host memory full (DAX cache %s at %s floor); new work waits for cache headroom", gib(int64(used)), gib(int64(floor)))
		}
		return true, "cladefsd host memory full (DAX cache at floor); new work waits for cache headroom"
	case os.GetMemoryPressure() && floor > 0 && limit > 0 && limit <= holdBand:
		return true, fmt.Sprintf("cladefsd memory pressure near floor (DAX cache limit %s, floor %s); new work waits for cache headroom", gib(int64(limit)), gib(int64(floor)))
	case e.cladefsMemHolding && os.GetMemoryPressure() && floor > 0 && limit > 0 && limit < resumeBand:
		return true, fmt.Sprintf("cladefsd memory pressure recovering (DAX cache limit %s, resumes at %s); new work waits for cache headroom", gib(int64(limit)), gib(int64(resumeBand)))
	default:
		return false, ""
	}
}

// cladefsMemoryTight reports whether cladefsd's memory governor is full or
// actively pressured with its DAX cache allowance squeezed close to its floor
// (<= 1.5x floor, ahead of cladefsMemoryStarved's 1.125x admission-hold band).
// Steady-state cache trimming at a comfortable allowance well above floor sets
// cladefsd_memory_pressure=1 (held > base.bytes in IdleOnly mode) and must not
// drop running guests' page caches or evict warm VMs. Call with e.mu held.
func (e *Engine) cladefsMemoryTight() (bool, string) {
	os := e.objectStore
	if os == nil {
		return false, ""
	}
	if os.GetMemoryFull() {
		return true, "cladefsd memory full"
	}
	if !os.GetMemoryPressure() {
		return false, ""
	}
	floor := os.GetExtentCacheFloorBytes()
	limit := os.GetExtentCacheLimitBytes()
	if floor > 0 && limit > 0 {
		if limit > floor+floor/2 {
			return false, ""
		}
		return true, fmt.Sprintf("cladefsd memory tight (DAX cache limit %s, floor %s)", gib(int64(limit)), gib(int64(floor)))
	}
	return true, "cladefsd memory pressure"
}

// swapFullLocked reports whether a fixed swap cap (non-dynamic swap) is
// >= 95% full while effective RAM is >= swapFullRAM and work is running.
// Call with e.mu held.
func (e *Engine) swapFullLocked(mem sysinfo.Mem, hasMem bool) (bool, string) {
	if !hasMem {
		mem = e.lastMem
		hasMem = mem.Total > 0
	}
	if !hasMem || mem.Total <= 0 || mem.SwapDynamic || mem.SwapTotal <= 0 {
		return false, ""
	}
	memUsed := e.effectiveMemUsedLocked(mem)
	if float64(mem.SwapTotal-mem.SwapFree) >= float64(mem.SwapTotal)*0.95 &&
		float64(memUsed) >= float64(mem.Total)*swapFullRAM && e.hasRunningWorkLocked() {
		return true, fmt.Sprintf("swap %.0f%% full (%s free) while RAM is %.0f%% in use",
			100*float64(mem.SwapTotal-mem.SwapFree)/float64(mem.SwapTotal),
			gib(max(0, mem.SwapFree)),
			100*float64(memUsed)/float64(mem.Total))
	}
	return false, ""
}

// nodeHold is what holds every new command on the node now, whatever it
// would need, or "": a cladefsd that cannot do its job, cladefsd memory
// starvation, saturated CPUs, memory pressure, a full fixed swap cap, or a
// full disk. Call with e.mu held.
func (e *Engine) nodeHold() (kind, reason string) {
	if e.cladefsd.holding {
		return "cladefsd", e.cladefsd.reason(e.now())
	}
	if cladefsHeld, cladefsReason := e.cladefsMemoryStarved(); cladefsHeld {
		return "cladefs-memory", cladefsReason
	}
	if swapHeld, swapReason := e.swapFullLocked(sysinfo.Mem{}, false); swapHeld {
		return "memory", swapReason
	}
	switch u := e.usage; {
	case e.cpu.holding:
		return "cpu", e.cpu.holdReason(u.GetCpuPressure(), u.GetCpuBusy())
	case e.memPressureHolding || u.GetMemoryPressure() >= admitPressure:
		return "pressure", fmt.Sprintf("memory pressure %.0f%%; new work starts again under %.0f%%", u.GetMemoryPressure(), memPressureResumeAt)
	case e.diskLow():
		return "disk", fmt.Sprintf("%s of disk free; new work starts again once %s is", gib(e.disk.FreeBytes), gib(e.minFreeBytes()))
	case e.governedFull():
		return "cladefs-disk", fmt.Sprintf("cladefsd's disk governor refuses the VMs' writes (ENOSPC): the cells commit %s of the %s it allows them (what they hold, and three times what they hold unframed or in open extents)", gib(e.governed.committed), gib(e.governed.allowance))
	}
	return "", ""
}

func (e *Engine) minFreeBytes() int64 { return int64(float64(e.diskBytes) * diskhold.Share) }

func (e *Engine) diskLow() bool {
	return e.diskBytes > 0 && e.disk.GetFreeBytes() < e.minFreeBytes()
}

// idleDiskReserveTTL is how long an idle workspace (no running command) keeps
// its unallocated DiskReserveBytes growth headroom. After this window its
// actual bytes on disk (ExclusiveBytes) remain accounted for in free/governed
// disk, while stale reservations from an earlier larger estimate no longer
// lock out the node (board #16822).
const idleDiskReserveTTL = 5 * time.Minute

// reservedDiskByStorage splits the disk kept for workspaces to grow into
// between workspaces on the local worker store filesystem and workspaces
// backed by cladefs cells (which grow on cladefsd's governed disks, often
// separate multi-NVMe pools much larger than the worker's root filesystem).
// Call with e.mu held.
func (e *Engine) reservedDiskByStorage() (local, cladefs int64) {
	if e.governed != nil && e.governed.allowance > 0 {
		cladefs = int64(len(e.sandboxes)) * sandboxDisk
	} else {
		local = int64(len(e.sandboxes)) * sandboxDisk
	}
	b := e.cladefs()
	nowMs := e.nowMs()
	for _, w := range e.workspaces {
		ws := w.ws()
		if st := ws.State; st == released || st == failedWS {
			continue
		}
		if ws.State == idle && ws.LastActiveAt > 0 && time.Duration(nowMs-ws.LastActiveAt)*time.Millisecond >= idleDiskReserveTTL {
			continue
		}
		rem := max(0, w.rec.DiskReserveBytes-ws.ExclusiveBytes)
		if rem == 0 {
			continue
		}
		if ws.GetCladefsCell() != nil || (b != nil && ws.Runtime == b.Kind()) {
			cladefs += rem
		} else {
			local += rem
		}
	}
	return local, cladefs
}

// reservedDisk is the disk kept for workspaces to grow into: for each one
// not yet released, what it was created to need
// (CreateWorkspaceRequest.disk_reserve_bytes) beyond what it holds now.
// Call with e.mu held.
func (e *Engine) reservedDisk() int64 {
	local, cladefs := e.reservedDiskByStorage()
	return local + cladefs
}

// diskRoomFor is the disk a new workspace of the given storage class may take
// now, and what limits it. When forCladefs is true and cladefsd reports its
// governed disk allowance, capacity comes from cladefsd's governed pool
// (minus cladefs workspace reservations) rather than the worker's local root
// store (which on multi-NVMe nodes is much smaller than the cladefs pool and
// does not hold cell data). ok is false until the node has measured its disk.
// Call with e.mu held.
func (e *Engine) diskRoomFor(forCladefs bool) (room int64, limit string, ok bool) {
	if e.diskBytes == 0 {
		return 0, "", false
	}
	localKept, cladefsKept := e.reservedDiskByStorage()
	if g := e.governed; forCladefs && g != nil && g.allowance > 0 {
		limit = fmt.Sprintf(
			"cladefsd's disk governor allows the cells %s and they commit %s of it (what they hold, and three times what they hold unframed or in open extents), and it keeps %s for its workspaces to grow into",
			gib(g.allowance), gib(g.committed), gib(cladefsKept),
		)
		return g.spare() - cladefsKept, limit, true
	}
	free, keep := e.disk.GetFreeBytes(), e.minFreeBytes()
	room = free - keep
	limit = fmt.Sprintf("%s free, of which it keeps %s free", gib(free), gib(keep))
	if g := e.governed; g != nil && g.spare() < room {
		room = g.spare()
		limit = fmt.Sprintf("cladefsd's disk governor allows the cells %s and they commit %s of it (what they hold, and three times what they hold unframed or in open extents)", gib(g.allowance), gib(g.committed))
	}
	return room - localKept, fmt.Sprintf("%s, and it keeps %s for its workspaces to grow into", limit, gib(localKept)), true
}

// diskRoom is the disk a new workspace may take now, and what limits it:
// when cladefsd's disk governor is active, new workspaces grow on cladefsd's
// governed pool rather than the worker's root filesystem. ok is false until
// the node has measured its disk. Call with e.mu held.
func (e *Engine) diskRoom() (room int64, limit string, ok bool) {
	return e.diskRoomFor(e.governed != nil && e.governed.allowance > 0)
}

// diskRoomForWorkspace refuses a new workspace expected to need reserve
// bytes of disk when the node has not the room for it (diskRoom), or holds
// new work on its disk. NODES_BUSY, so the controller places it elsewhere,
// or waits for room, rather than leave its run to wait here, or start a
// build that runs out of disk midway. Call with e.mu held.
func (e *Engine) diskRoomForWorkspace(reserve int64) error {
	return e.diskRoomForWorkspaceKind(reserve, e.governed != nil && e.governed.allowance > 0)
}

func (e *Engine) diskRoomForWorkspaceKind(reserve int64, forCladefs bool) error {
	room, limit, ok := e.diskRoomFor(forCladefs)
	if !ok {
		return nil
	}
	if e.diskLow() || (forCladefs && e.governedFull()) || room < reserve {
		msg := "too little disk for a new workspace: " + limit
		if reserve > 0 {
			msg += fmt.Sprintf("; the new one is expected to need %s", gib(reserve))
		}
		return &api.Error{Code: api.CodeNodesBusy, Message: msg, Retryable: true}
	}
	return nil
}

// governedFull says whether cladefsd's disk governor allows the cells no
// more: it refuses their writes, ENOSPC to the VMs' guests, however much
// the disk has free. Call with e.mu held.
func (e *Engine) governedFull() bool {
	return e.governed != nil && e.governed.allowance > 0 && e.governed.spare() == 0
}

// weighHold notes whether the node holds new work after a sample, and says
// so in the events when that changes. Call with e.mu held.
func (e *Engine) weighHold(now time.Time) {
	e.weighCladefsMemory()
	kind, reason := e.nodeHold()
	was := e.held
	switch {
	case kind == was.kind:
		e.held.reason = reason // the numbers move; the hold does not
		return
	case kind == "":
		e.held = hold{}
		e.note(feed(feedUnhold, fmt.Sprintf("start new work again after holding it %s (%s)", now.Sub(was.since).Round(time.Second), was.kind), ref("node", e.cfg.NodeID)))
	default:
		e.held = hold{kind: kind, reason: reason, since: now}
		e.note(feed(feedHold, "hold new work: "+reason, ref("node", e.cfg.NodeID)))
	}
	slog.Info("admission changed", "holding", kind, "reason", reason)
}

// admission is how the node decides whether to start new work, for its
// heartbeat. Call with e.mu held.
func (e *Engine) admission() *pb.Admission {
	waiting := map[string]int32{}
	var nQueued int32
	for _, c := range e.commands {
		if c.cmd().State == queued {
			nQueued++
			waiting[c.waiting]++
		}
	}
	now := e.now()
	holding := e.held.kind != ""
	reason := e.held.reason
	since := e.held.since
	if e.systemUpgrading {
		holding = true
		reason = "upgrading cladefs"
		if since.IsZero() {
			since = now
		}
	}
	u := e.usage
	a := &pb.Admission{Holding: holding, Reason: reason, Queued: nQueued}
	if a.Holding {
		a.Since = since.UnixMilli()
	}
	localKept, cladefsKept := e.reservedDiskByStorage()
	a.Signals = []*pb.AdmissionSignal{
		{
			Name: "cpu-pressure", Value: u.GetCpuPressure(), Limit: cpuHoldAt, Resume: cpuResumeAt, Unit: "%",
			Holding: e.cpu.holding, Waiting: waiting["cpu"],
			Detail: e.cpu.signalDetail(u.GetCpuBusy()),
		},
		{
			Name: "memory-pressure", Value: u.GetMemoryPressure(), Limit: admitPressure, Resume: memPressureResumeAt, Unit: "%",
			Holding: e.memPressureHolding || u.GetMemoryPressure() >= admitPressure, Waiting: waiting["pressure"],
		},
		{
			Name: "memory-reserved", Value: float64(e.reserved()), Limit: float64(e.admitLimit()), Unit: "bytes",
			Holding: waiting["memory"] > 0 || e.held.kind == "memory", Waiting: waiting["memory"],
			Detail: "held at most or guaranteed by running and parked commands, base builds too, plus the growth their estimates still expect, pooled (not all peak at once), of the work slice's memory budget",
		},
		{
			Name: "disk-free", Value: float64(e.disk.GetFreeBytes()), Limit: float64(e.minFreeBytes()), Unit: "bytes", Floor: true,
			Holding: e.diskLow(), Waiting: waiting["disk"],
			Detail: fmt.Sprintf("%s of it kept for workspaces to grow into, which a new workspace must also fit beside", gib(localKept)),
		},
	}
	if e.diskBytes == 0 {
		a.Signals[3].Detail = "not measured yet"
	}
	if g := e.governed; g != nil {
		detail := "what the VMs' cells commit (what they hold, and three times what they hold unframed or in open extents) of what cladefsd's disk governor allows them; it refuses their writes past it, ENOSPC to the guest"
		if cladefsKept > 0 {
			detail = fmt.Sprintf("%s (%s of its spare kept for workspaces to grow into)", detail, gib(cladefsKept))
		}
		a.Signals = append(a.Signals, &pb.AdmissionSignal{
			Name: "cladefs-disk", Value: float64(g.committed), Limit: float64(g.allowance), Unit: "bytes",
			Holding: e.governedFull(), Waiting: waiting["cladefs-disk"],
			Detail: detail,
		})
	}
	if e.cladefsd.sampled() {
		a.Signals = append(a.Signals, e.cladefsd.signal(now, waiting["cladefsd"]))
	}
	if os := e.objectStore; os != nil && (os.GetMemoryFull() || os.GetMemoryPressure() || os.GetExtentCacheFloorBytes() > 0) {
		cladefsHeld, _ := e.cladefsMemoryStarved()
		val := float64(os.GetExtentCacheLimitBytes())
		if val == 0 {
			val = float64(os.GetExtentCacheBytes())
		}
		floor := os.GetExtentCacheFloorBytes()
		resume := floor + floor/4
		detail := fmt.Sprintf("DAX cache holding %s", gib(int64(os.GetExtentCacheBytes())))
		if os.GetMemoryFull() {
			detail += " (host memory full)"
		} else if os.GetMemoryPressure() {
			detail += " (evicting)"
		}
		a.Signals = append(a.Signals, &pb.AdmissionSignal{
			Name: "cladefs-memory", Value: val, Limit: float64(floor), Resume: float64(resume), Unit: "bytes",
			Floor: true, Holding: cladefsHeld, Waiting: waiting["cladefs-memory"], Detail: detail,
		})
	}
	return a
}
