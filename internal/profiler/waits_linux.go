//go:build linux && (amd64 || arm64)

package profiler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	cebpf "github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/link"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/ebpf-profiler/kallsyms"
	"go.opentelemetry.io/ebpf-profiler/reporter/samples"
	"go.opentelemetry.io/ebpf-profiler/tracer"
)

// waitPeriod is how much waiting one sample stands for. A thread's wait is
// sampled when it ends, a shorter one with a chance of its share of waitPeriod:
// what is sampled adds up to the time waited, and a node that switches threads
// a million times a second for a microsecond each costs ten stacks a second.
//
// ebpf-profiler's own probes/offcpu takes a set share of all switches instead.
// At one that is cheap enough it misses nearly every long wait, and makes a
// hundred of the one it sees.
const waitPeriod = 100 * time.Millisecond

// maxWaiting is how many threads' waits are followed at once. Those of more are
// not seen.
const maxWaiting = 65536

// waitSamples is the kind of event waitProbe reports. Its value is a sampledWait.
var waitSamples = &samples.TypeMetadata{
	SampleTypes:  []samples.SampleType{{Type: "off_cpu", Unit: "nanoseconds"}},
	ReportValues: true,
	AppendValues: samples.AppendFirstContextValue,
}

// sampledWait is how many nanoseconds a thread was off its CPU, shifted left by
// one to make room for whether it could have run all the while.
type sampledWait uint64

func (w sampledWait) took() time.Duration { return time.Duration(w >> 1) }
func (w sampledWait) forCPU() bool        { return w&1 != 0 }

// stands is how much waiting the sample stands for.
func (w sampledWait) stands() time.Duration { return max(w.took(), waitPeriod) }

// waitProbe samples threads that were off their CPU as they get back on one,
// with the stack they left it in.
type waitProbe struct {
	// failed is told why the probe could not load, which leaves the receiver
	// it is for as it was: CPUs are sampled all the same.
	failed func(error)
	open   []interface{ Close() error } // the last opened last
}

func (p *waitProbe) Load(_ context.Context, _ tracer.ProbeRegistrar, pc *tracer.ProbeContext) error {
	if err := p.load(pc); err != nil {
		p.failed(errors.Join(err, p.Unload()))
	}
	return nil
}

func (p *waitProbe) load(pc *tracer.ProbeContext) error {
	collect, err := pc.RegisterCollectTrampoline(waitSamples, tracer.ProbeKProbe)
	if err != nil {
		return fmt.Errorf("load the unwinder of waiting threads: %w", err)
	}
	p.open = append(p.open, collect)
	next, err := cebpf.NewMap(&cebpf.MapSpec{Name: "wait_collect", Type: cebpf.ProgramArray, KeySize: 4, ValueSize: 4, MaxEntries: 1})
	if err != nil {
		return fmt.Errorf("create the map of the unwinder: %w", err)
	}
	p.open = append(p.open, next)
	if err := collect.InsertInto(next, 0); err != nil {
		return fmt.Errorf("link the unwinder of waiting threads: %w", err)
	}
	left, err := cebpf.NewMap(&cebpf.MapSpec{Name: "wait_left", Type: cebpf.Hash, KeySize: 4, ValueSize: 8, MaxEntries: maxWaiting})
	if err != nil {
		return fmt.Errorf("create the map of waiting threads: %w", err)
	}
	p.open = append(p.open, left)
	leave, err := p.program("wait_leave", cebpf.TracePoint, leaveCPU(left))
	if err != nil {
		return err
	}
	back, err := p.program("wait_back", cebpf.Kprobe, backOnCPU(left, collect.CtxMap, next))
	if err != nil {
		return err
	}
	return p.attach(leave, back, pc)
}

func (p *waitProbe) program(name string, typ cebpf.ProgramType, ins asm.Instructions) (*cebpf.Program, error) {
	prog, err := cebpf.NewProgram(&cebpf.ProgramSpec{Name: name, Type: typ, Instructions: ins, License: "GPL"})
	if err != nil {
		return nil, fmt.Errorf("load the eBPF program %s: %w", name, err)
	}
	p.open = append(p.open, prog)
	return prog, nil
}

func (p *waitProbe) attach(leave, back *cebpf.Program, pc *tracer.ProbeContext) error {
	kernel, err := pc.KernelSymbolizer.Snapshot().GetModuleByName(kallsyms.Kernel)
	if err != nil {
		return fmt.Errorf("find the kernel's symbols: %w", err)
	}
	attached := false
	// The compiler may have made variants of it, such as finish_task_switch.isra.0.
	for _, sym := range kernel.LookupSymbolsByPrefix("finish_task_switch") {
		l, err := link.Kprobe(string(sym.Name), back, nil)
		if err != nil {
			slog.Warn("cannot see waits end in a variant of finish_task_switch", "symbol", string(sym.Name), "err", err)
			continue
		}
		p.open = append(p.open, l)
		attached = true
	}
	if !attached {
		return errors.New("this kernel has no finish_task_switch to see waits end in")
	}
	l, err := link.Tracepoint("sched", "sched_switch", leave, nil)
	if err != nil {
		return fmt.Errorf("attach to sched_switch: %w", err)
	}
	p.open = append(p.open, l)
	return nil
}

func (p *waitProbe) Unload() error {
	var err error
	for len(p.open) > 0 {
		last := len(p.open) - 1
		err = errors.Join(err, p.open[last].Close())
		p.open = p.open[:last]
	}
	return err
}

// Offsets into the tracepoint sched_switch's arguments, and values of its
// prev_state (/sys/kernel/tracing/events/sched/sched_switch/format).
const (
	prevStateOffset = 32
	stateGone       = 0x10 | 0x20 // it has exited
	stateIdle       = 0x80        // a kernel thread with nothing to do
	statePreempted  = 0x100       // it could go on: another took its CPU
)

// leaveCPU notes when the current thread, about to leave its CPU, did, as a
// sampledWait's time and mark:
//
//	u32 tid = bpf_get_current_pid_tgid();
//	if (tid == 0 || ctx->prev_state & (stateGone | stateIdle))
//		return 0;
//	u64 at = bpf_ktime_get_ns() << 1;
//	if (ctx->prev_state == 0 || ctx->prev_state & statePreempted)
//		at |= 1;
//	left[tid] = at;
func leaveCPU(left *cebpf.Map) asm.Instructions {
	return asm.Instructions{
		asm.LoadMem(asm.R6, asm.R1, prevStateOffset, asm.DWord),
		asm.FnGetCurrentPidTgid.Call(),
		asm.StoreMem(asm.RFP, -4, asm.R0, asm.Word),
		asm.LoadMem(asm.R1, asm.RFP, -4, asm.Word),
		asm.JEq.Imm(asm.R1, 0, "out"),
		asm.JSet.Imm(asm.R6, stateGone|stateIdle, "out"),
		asm.FnKtimeGetNs.Call(),
		asm.LSh.Imm(asm.R0, 1),
		asm.JEq.Imm(asm.R6, 0, "runnable"),
		asm.JSet.Imm(asm.R6, statePreempted, "runnable"),
		asm.Ja.Label("note"),
		asm.Or.Imm(asm.R0, 1).WithSymbol("runnable"),
		asm.StoreMem(asm.RFP, -16, asm.R0, asm.DWord).WithSymbol("note"),
		asm.LoadMapPtr(asm.R1, left.FD()),
		asm.Mov.Reg(asm.R2, asm.RFP),
		asm.Add.Imm(asm.R2, -4),
		asm.Mov.Reg(asm.R3, asm.RFP),
		asm.Add.Imm(asm.R3, -16),
		asm.Mov.Imm(asm.R4, 0),
		asm.FnMapUpdateElem.Call(),
		asm.Mov.Imm(asm.R0, 0).WithSymbol("out"),
		asm.Return(),
	}
}

// backOnCPU decides whether to sample the wait of the current thread, just back
// on a CPU, and if so has its stack collected with the sampledWait:
//
//	u32 tid = bpf_get_current_pid_tgid();
//	u64 *at = left[tid];
//	if (tid == 0 || !at)
//		return 0;
//	u64 noted = *at;
//	delete left[tid];
//	u64 took = bpf_ktime_get_ns() - (noted >> 1);
//	if (took <= (u64)bpf_get_prandom_u32() * waitPeriod >> 32)
//		return 0;
//	value[0] = took << 1 | noted & 1;
//	bpf_tail_call(ctx, collect, 0);
func backOnCPU(left, value, collect *cebpf.Map) asm.Instructions {
	return asm.Instructions{
		asm.Mov.Reg(asm.R6, asm.R1),
		asm.FnGetCurrentPidTgid.Call(),
		asm.StoreMem(asm.RFP, -4, asm.R0, asm.Word),
		asm.LoadMem(asm.R1, asm.RFP, -4, asm.Word),
		asm.JEq.Imm(asm.R1, 0, "out"),
		asm.LoadMapPtr(asm.R1, left.FD()),
		asm.Mov.Reg(asm.R2, asm.RFP),
		asm.Add.Imm(asm.R2, -4),
		asm.FnMapLookupElem.Call(),
		asm.JEq.Imm(asm.R0, 0, "out"),
		asm.LoadMem(asm.R7, asm.R0, 0, asm.DWord),
		asm.LoadMapPtr(asm.R1, left.FD()),
		asm.Mov.Reg(asm.R2, asm.RFP),
		asm.Add.Imm(asm.R2, -4),
		asm.FnMapDeleteElem.Call(),
		asm.FnKtimeGetNs.Call(),
		// R8 is how long it waited, R7 whether for a CPU.
		asm.Mov.Reg(asm.R8, asm.R7),
		asm.RSh.Imm(asm.R8, 1),
		asm.Sub.Reg(asm.R0, asm.R8),
		asm.Mov.Reg(asm.R8, asm.R0),
		asm.And.Imm(asm.R7, 1),
		asm.FnGetPrandomU32.Call(),
		asm.LSh.Imm(asm.R0, 32),
		asm.RSh.Imm(asm.R0, 32),
		asm.Mul.Imm(asm.R0, int32(waitPeriod)),
		asm.RSh.Imm(asm.R0, 32),
		asm.JLE.Reg(asm.R8, asm.R0, "out"),
		asm.LSh.Imm(asm.R8, 1),
		asm.Or.Reg(asm.R8, asm.R7),
		asm.StoreImm(asm.RFP, -4, 0, asm.Word),
		asm.LoadMapPtr(asm.R1, value.FD()),
		asm.Mov.Reg(asm.R2, asm.RFP),
		asm.Add.Imm(asm.R2, -4),
		asm.FnMapLookupElem.Call(),
		asm.JEq.Imm(asm.R0, 0, "out"),
		asm.StoreMem(asm.R0, 0, asm.R8, asm.DWord),
		asm.Mov.Reg(asm.R1, asm.R6),
		asm.LoadMapPtr(asm.R2, collect.FD()),
		asm.Mov.Imm(asm.R3, 0),
		asm.FnTailCall.Call(),
		asm.Mov.Imm(asm.R0, 0).WithSymbol("out"),
		asm.Return(),
	}
}

// waitProbeID names waitProbe's extension to the receiver, which enables the
// probes of the extensions it is told of.
var waitProbeID = component.MustNewID("hotbed_waits")

type waitExtension struct{ probe *waitProbe }

func (waitExtension) Start(context.Context, component.Host) error { return nil }
func (waitExtension) Shutdown(context.Context) error              { return nil }
func (e waitExtension) Probe() tracer.Probe                       { return e.probe }

// receiverHost is the receiver's host, which runs only the extensions with the
// probes it is to enable.
type receiverHost map[component.ID]component.Component

func (h receiverHost) GetExtensions() map[component.ID]component.Component { return h }
