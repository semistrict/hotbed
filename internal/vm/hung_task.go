package vm

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HungTask describes one Linux kernel hung_task report observed on a VM's
// serial console after boot.
type HungTask struct {
	Task           string
	PID            int
	BlockedSeconds int
	// AsyncPF is true when the call trace shows the task waiting in KVM's
	// paravirtual async page fault path (kvm_async_pf_task_wait_schedule /
	// __kvm_handle_async_pf), which can indicate a lost host page-ready
	// interrupt (board #19694).
	AsyncPF bool
	// Frame is the most relevant non-scheduler kernel symbol in the call trace
	// (always "kvm_async_pf_task_wait_schedule" when present).
	Frame string
}

const (
	// hungTaskMaxRead bounds a single incremental read of console.log so a
	// flooded serial console cannot allocate unbounded memory.
	hungTaskMaxRead = 512 * 1024
	// hungTaskFlushGrace is how long the scanner holds an incomplete trailing
	// "INFO: task ... blocked for more than" block waiting for its Call Trace
	// lines to finish flushing to console.log before emitting it as-is.
	hungTaskFlushGrace = 5 * time.Second
	// hungTaskMaxTraceLines bounds how many lines after an "INFO: task" header
	// belong to one report if "</TASK>" is absent.
	hungTaskMaxTraceLines = 48
)

var (
	hungTaskHeaderRe = regexp.MustCompile(`INFO: task (.+?):(\d+) blocked for more than (\d+) seconds\.`)
	hungTaskFrameRe  = regexp.MustCompile(`(?:^|\s)(?:\?\s+)?([A-Za-z_][A-Za-z0-9_.]*)\+0x[0-9a-fA-F]+/0x[0-9a-fA-F]+`)
)

// hungTaskBoilerplate lists generic scheduler frames at the top of every D-state
// hung-task trace so Frame points at the actual subsystem/blocker beneath them.
var hungTaskBoilerplate = map[string]bool{
	"__schedule":                     true,
	"schedule":                       true,
	"schedule_timeout":               true,
	"schedule_preempt_disabled":      true,
	"io_schedule":                    true,
	"io_schedule_timeout":            true,
	"dump_stack_lvl":                 true,
	"sched_show_task":                true,
	"check_hung_uninterruptible_tasks": true,
}

type hungTaskScanner struct {
	mu           sync.Mutex
	off          int64
	pendingOff   int64
	pendingSince time.Time
}

// init sets the starting byte offset in consoleLog. For freshly booted VMs
// (afterReconnect=false) we start at EOF so boot-time XFS journal recovery
// hung-task traces are not reported as runtime hangs. After a worker restart
// (afterReconnect=true) we start right after the last "hotbed-guestd ready"
// marker if present (falling back to EOF) so a still-running VM's post-boot
// hung tasks remain visible across rollouts.
func (s *hungTaskScanner) init(consoleLog string, afterReconnect bool) {
	if consoleLog == "" {
		return
	}
	fi, err := os.Stat(consoleLog)
	if err != nil {
		return
	}
	off := fi.Size()
	if afterReconnect && off > 0 {
		start := max(int64(0), off-hungTaskMaxRead)
		if buf, rerr := readFileSlice(consoleLog, start, off); rerr == nil {
			const readyMarker = "hotbed-guestd ready"
			if idx := bytes.LastIndex(buf, []byte(readyMarker)); idx >= 0 {
				nl := bytes.IndexByte(buf[idx:], '\n')
				if nl >= 0 {
					off = start + int64(idx+nl+1)
				} else {
					off = start + int64(idx+len(readyMarker))
				}
			}
		}
	}
	s.mu.Lock()
	s.off = off
	s.pendingOff = 0
	s.pendingSince = time.Time{}
	s.mu.Unlock()
}

// scan reads any newly appended bytes of consoleLog and returns newly observed
// HungTask reports. In the common case where console.log has not grown, it does
// a single os.Stat and zero file reads.
func (s *hungTaskScanner) scan(consoleLog string, now time.Time) []HungTask {
	if consoleLog == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	fi, err := os.Stat(consoleLog)
	if err != nil {
		return nil
	}
	size := fi.Size()
	if size < s.off {
		s.off = 0
		s.pendingOff = 0
		s.pendingSince = time.Time{}
	}
	if size == s.off {
		return nil
	}
	readStart := s.off
	if size-readStart > hungTaskMaxRead {
		readStart = size - hungTaskMaxRead
	}
	buf, err := readFileSlice(consoleLog, readStart, size)
	if err != nil || len(buf) == 0 {
		return nil
	}
	reports, holdFrom := parseHungTaskChunk(string(buf))
	if holdFrom >= 0 {
		absHold := readStart + int64(holdFrom)
		if s.pendingSince.IsZero() || s.pendingOff != absHold {
			s.pendingOff = absHold
			s.pendingSince = now
			s.off = absHold
			return reports
		}
		if now.Sub(s.pendingSince) < hungTaskFlushGrace {
			s.off = absHold
			return reports
		}
		// Flush grace elapsed: parse the trailing block as-is and advance to EOF.
		tailReports, _ := parseHungTaskChunkFinal(string(buf[holdFrom:]))
		reports = append(reports, tailReports...)
	}
	s.off = size
	s.pendingOff = 0
	s.pendingSince = time.Time{}
	return reports
}

// ParseHungTasks parses all complete or trailing hung-task reports from text.
func ParseHungTasks(text string) []HungTask {
	reports, _ := parseHungTaskChunkFinal(text)
	return reports
}

// parseHungTaskChunk parses hung-task reports from chunk. If the last "INFO: task"
// block has not yet reached "</TASK>" (and is not followed by another header),
// it excludes that trailing block from the returned slice and returns its byte
// offset in chunk so the caller can wait briefly for the Call Trace to finish
// flushing. Otherwise holdFrom is -1.
func parseHungTaskChunk(chunk string) (reports []HungTask, holdFrom int) {
	return parseHungTaskBlocks(chunk, true)
}

func parseHungTaskChunkFinal(chunk string) (reports []HungTask, holdFrom int) {
	return parseHungTaskBlocks(chunk, false)
}

func parseHungTaskBlocks(chunk string, holdIncompleteTail bool) ([]HungTask, int) {
	matches := hungTaskHeaderRe.FindAllStringSubmatchIndex(chunk, -1)
	if len(matches) == 0 {
		return nil, -1
	}
	var out []HungTask
	for i, loc := range matches {
		blockStart := loc[0]
		blockEnd := len(chunk)
		isLast := i == len(matches)-1
		if !isLast {
			blockEnd = matches[i+1][0]
		}
		block := chunk[blockStart:blockEnd]
		complete := !isLast || strings.Contains(block, "</TASK>")
		if holdIncompleteTail && !complete {
			return out, blockStart
		}
		task := strings.TrimSpace(chunk[loc[2]:loc[3]])
		pid, _ := strconv.Atoi(chunk[loc[4]:loc[5]])
		secs, _ := strconv.Atoi(chunk[loc[6]:loc[7]])
		asyncPF, frame := parseHungTaskTrace(block[loc[1]-blockStart:])
		out = append(out, HungTask{
			Task:           task,
			PID:            pid,
			BlockedSeconds: secs,
			AsyncPF:        asyncPF,
			Frame:          frame,
		})
	}
	return out, -1
}

func parseHungTaskTrace(rest string) (asyncPF bool, frame string) {
	lines := strings.Split(rest, "\n")
	if len(lines) > hungTaskMaxTraceLines {
		lines = lines[:hungTaskMaxTraceLines]
	}
	inTrace := false
	for _, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		if strings.Contains(line, "</TASK>") {
			break
		}
		if strings.Contains(line, "Call Trace:") || strings.Contains(line, "<TASK>") {
			inTrace = true
			continue
		}
		if !inTrace {
			// Some kernels omit "Call Trace:" or print frames directly; allow
			// matching frames as soon as a symbol+0x.../0x... line appears.
			if !strings.Contains(line, "+0x") {
				continue
			}
			inTrace = true
		}
		m := hungTaskFrameRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		sym := m[1]
		if sym == "kvm_async_pf_task_wait_schedule" {
			return true, sym
		}
		if sym == "__kvm_handle_async_pf" {
			asyncPF = true
			if frame == "" {
				frame = sym
			}
			continue
		}
		if frame == "" && !hungTaskBoilerplate[sym] {
			frame = sym
		}
	}
	return asyncPF, frame
}

func readFileSlice(path string, start, end int64) ([]byte, error) {
	if end <= start {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, end-start))
}

// CheckHungTasks scans any newly written bytes of VM id's serial console log
// for post-boot Linux hung_task reports. Returns nil if the VM is unknown or
// has no new hung-task reports.
func (m *Manager) CheckHungTasks(id string) []HungTask {
	inst := m.Get(id)
	if inst == nil {
		return nil
	}
	return inst.hungScan.scan(inst.ConsoleLog, time.Now())
}

// SeedInstanceForTest registers inst on m with its hung-task scanner
// initialized at the current console.log EOF. For tests outside package vm.
func (m *Manager) SeedInstanceForTest(inst *Instance) {
	inst.hungScan.init(inst.ConsoleLog, false)
	m.mu.Lock()
	m.instances[inst.ID] = inst
	m.mu.Unlock()
}
