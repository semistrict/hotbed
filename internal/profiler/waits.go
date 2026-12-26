package profiler

import "strings"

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
