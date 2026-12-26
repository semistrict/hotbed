package profiler

import (
	"strings"
	"time"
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

// sampledWait is how many nanoseconds a thread was off its CPU, shifted left by
// one to make room for whether it could have run all the while.
type sampledWait uint64

func (w sampledWait) took() time.Duration { return time.Duration(w >> 1) }
func (w sampledWait) forCPU() bool        { return w&1 != 0 }

// stands is how much waiting the sample stands for.
func (w sampledWait) stands() time.Duration { return max(w.took(), waitPeriod) }

// noCPU is the frame that the stack of a thread which could have run ends in.
var noCPU = ResolvedFrame{Name: "[waiting for a CPU]", FrameType: "kernel"}

// waitFrames is the stack that frames, those of a thread just back on its CPU,
// say it waited in: without the scheduler's own, which end every one of them.
// If all it waited for was a CPU, what the kernel was doing as it took the
// thread's away says nothing of the thread, and noCPU stands for it.
func waitFrames(frames []ResolvedFrame, forCPU bool) []ResolvedFrame {
	n := len(frames)
	for n > 0 && frames[n-1].FrameType == "kernel" && (forCPU || isScheduler(frames[n-1].Name)) {
		n--
	}
	if forCPU || n == 0 {
		return append(frames[:n], noCPU)
	}
	return frames[:n]
}

// isScheduler reports whether the kernel's function name is how a thread leaves
// its CPU, whatever for.
func isScheduler(name string) bool {
	name, _, _ = strings.Cut(name, ".") // a compiler's variant
	switch name {
	case "finish_task_switch", "__schedule", "schedule", "schedule_idle", "schedule_preempt_disabled", "io_schedule", "schedule_timeout", "schedule_hrtimeout_range", "schedule_hrtimeout_range_clock", "io_schedule_timeout":
		return true
	}
	return false
}
