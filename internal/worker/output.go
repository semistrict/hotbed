package worker

import (
	"bytes"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// output is what the engine learns from a command's output: the units cargo
// compiled, signs of a failure's kind, and a freshen's step markers. It
// reads the log as it grows, from where it left off, so no log is ever read
// whole, and none under the engine's lock: the engine's tick and Stop catch
// it up, and the engine, under its lock, only asks what it found, which
// waits on no reading.
type output struct {
	read  sync.Mutex // held while reading the log
	lines *cmdlog.Lines
	mu    sync.Mutex // guards found and watch state, held only briefly
	found found

	// On Linux host-systemd commands (where systemd writes directly to the log
	// file rather than through cmdlog.TimestampWriter), an inotify watcher
	// stamps <path>.ts as bytes arrive.
	watchStop chan struct{}
	watchDone chan struct{}
}

// found is what output has read from a command's log so far.
type found struct {
	units                int
	compileErr, testFail bool
	// The freshen step started last: step of steps, and its name.
	step, steps int
	stepName    string
	stepStartMs int64              // unix ms when stepName was observed starting
	allDone     bool               // the freshen said its steps are done
	started     map[string]bool    // freshen steps started
	done        map[string]float64 // seconds each finished freshen step took
	phaseDone   map[string]float64 // seconds each finished freshen phase took (e.g. "git")
	repoHeads     map[string]string // repo -> commit SHA from ::hotbed-head:: lines
	repoHeadTimes map[string]int64  // repo -> unix seconds from ::hotbed-head-time:: lines
	gitPhase    string             // current git sub-phase from ::hotbed:: git-phase
	gitProgress string             // latest git --progress line during the git phase
	gitPct      float64            // latest percentage parsed from gitProgress
	hasGitPct   bool
}

func newOutput(path string) *output { return &output{lines: cmdlog.NewLines(path)} }

var (
	compiling   = regexp.MustCompile(`^\s+Compiling \S+ v`)
	rustError   = regexp.MustCompile(`^error(\[E\d+\])?: `)
	testFailure = regexp.MustCompile(`(^test result: FAILED|^\s+FAIL \[|^--- FAIL:|^FAIL\s|Tests:\s+\d+ failed)`)
	stepStart   = regexp.MustCompile(`^::hotbed:: step (\d+)/(\d+) (\S+)$`)
	stepDone    = regexp.MustCompile(`^::hotbed:: step-done (\S+) (\d+)$`)
	phaseDone   = regexp.MustCompile(`^::hotbed:: phase-done (\S+) (\d+)$`)
	gitPctRe    = regexp.MustCompile(`\b(\d{1,3})%`)
	stepsDone   = []byte("::hotbed:: steps done")

	compilingToken       = []byte("Compiling ")
	errorPrefix          = []byte("error")
	failUpperToken       = []byte("FAIL")
	failLowerToken       = []byte("failed")
	hotbedPrefix         = []byte("::hotbed")
	hotbedHeadPrefix     = []byte("::hotbed-head:: ")
	hotbedHeadTimePrefix = []byte("::hotbed-head-time:: ")
	hotbedGitPhasePrefix = []byte("::hotbed:: git-phase ")
	hotbedPhaseDonePref  = []byte("::hotbed:: phase-done ")
	hotbedStepPrefix     = []byte("::hotbed:: step")

	gitProgCloning      = []byte("Cloning into ")
	gitProgCheckingOut  = []byte("Checking out files:")
	gitProgRemoteCount  = []byte("remote: Counting objects:")
	gitProgRemoteComp   = []byte("remote: Compressing objects:")
	gitProgRemoteEnum   = []byte("remote: Enumerating objects:")
	gitProgReceiving    = []byte("Receiving objects:")
	gitProgResolving    = []byte("Resolving deltas:")
	gitProgUpdating     = []byte("Updating files:")
	gitProgFiltering    = []byte("Filtering content:")
	gitProgSubmodule    = []byte("Submodule ")
)

// catchUpBytes is the most of a command's output catchUp reads at once, so
// one that writes faster than it can be read is compacted meanwhile.
const catchUpBytes = 64 << 20

// catchUp reads what the command wrote since the last call, up to
// catchUpBytes. Call it without the engine's lock: the command may have
// written a lot.
func (o *output) catchUp() {
	o.read.Lock()
	defer o.read.Unlock()
	o.readLines(catchUpBytes)
}

// startTimestampWatch watches the command's log file for writes (via inotify on
// Linux) so host-systemd commands record sub-second per-line receive timestamps
// even though systemd appends directly to the log file. Safe to call multiple
// times; stopped automatically by finish().
func (o *output) startTimestampWatch() {
	path := o.lines.Path()
	if path == "" {
		return
	}
	o.mu.Lock()
	if o.watchStop != nil {
		o.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	o.watchStop = stop
	o.watchDone = done
	o.mu.Unlock()

	go func() {
		defer close(done)
		var watcher *logWatcher
		defer func() {
			if watcher != nil {
				watcher.Close()
			}
		}()
		stamp := func() {
			_, _ = cmdlog.RecordIfGrown(path, time.Now().UnixMilli())
		}
		stamp()
		for {
			if watcher == nil {
				watcher = newLogWatcher(path)
				if watcher != nil {
					stamp()
				}
			}
			wait := 250 * time.Millisecond
			var ch <-chan struct{}
			if watcher != nil {
				ch = watcher.Events()
				wait = 2 * time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-stop:
				timer.Stop()
				stamp()
				return
			case <-ch:
				timer.Stop()
				stamp()
			case <-timer.C:
				stamp()
			}
		}
	}()
}

func (o *output) stopTimestampWatch() {
	o.mu.Lock()
	stop, done := o.watchStop, o.watchDone
	o.watchStop, o.watchDone = nil, nil
	o.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

// finish reads the rest of a command's log, its last line too if that
// lacks a newline. Call it once the command's processes are gone, so the
// log is complete, and without the engine's lock.
func (o *output) finish() {
	o.stopTimestampWatch()
	o.read.Lock()
	defer o.read.Unlock()
	o.readLines(0)
	o.lines.Flush(o.add)
}

// compact keeps the log to l, and returns what the log has dropped. What
// output has yet to read of what it drops, it never reads: a command that
// writes faster than output reads keeps to l too.
func (o *output) compact(l cmdlog.Limit) (cmdlog.Dropped, error) {
	o.read.Lock()
	defer o.read.Unlock()
	if o.lines.Path() == "" {
		return cmdlog.Dropped{}, nil
	}
	return cmdlog.Compact(o.lines.Path(), l)
}

func (o *output) readLines(max int64) {
	path := o.lines.Path()
	if path == "" {
		return
	}
	prevOff := o.lines.Offset()
	if err := o.lines.Read(o.add, max); err != nil {
		slog.Error("read command output", "err", err)
	}
	if o.lines.Offset() == prevOff {
		return
	}
	if cr := o.lines.CarriageLine(); cr != "" {
		o.mu.Lock()
		o.found.observeGitProgress(cr)
		o.mu.Unlock()
	}
	_, _ = cmdlog.RecordIfGrown(path, time.Now().UnixMilli())
}

func (o *output) add(line []byte) {
	if !mightMatchOutputLine(line) {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.found.line(line)
}

// mightMatchOutputLine performs allocation-free byte checks so uninteresting
// lines (99%+ of command output) avoid taking o.mu or allocating strings.
func mightMatchOutputLine(l []byte) bool {
	if bytes.Contains(l, compilingToken) ||
		bytes.HasPrefix(l, errorPrefix) ||
		bytes.Contains(l, failUpperToken) ||
		bytes.Contains(l, failLowerToken) ||
		bytes.HasPrefix(l, hotbedPrefix) {
		return true
	}
	return isGitProgressBytes(lastCarriageSegmentBytes(l))
}

// result is the units cargo compiled and, if the command (of kind, ended in
// state with code) failed, the kind of failure.
func (o *output) result(state pb.CommandState, code *int32, kind string) (units int, failure string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.found.units, o.found.failure(state, code, kind)
}

// progress is how far a freshen got: step k of n starting means k-1 are
// done.
func (o *output) progress() float64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.found.steps == 0 {
		return 0
	}
	return float64(o.found.step-1) / float64(o.found.steps)
}

// freshenStep reports the current freshen step (1-based), total steps, step
// name, and whether all steps have finished.
func (o *output) freshenStep() (step, steps int, name string, allDone bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.found.step, o.found.steps, o.found.stepName, o.found.allDone
}

// stepDone says whether the step called name ran to its end, as its
// step-done marker says.
func (o *output) stepDone(name string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.found.done[name]
	return ok || o.found.allDone
}

// freshenLive reports live step progress, step start timestamp, and git phase
// duration parsed from the freshen log so far.
func (o *output) freshenLive() (step, steps int, name string, startMs int64, allDone bool, gitSec float64, gitDone bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	gitSec, gitDone = o.found.phaseDone["git"]
	return o.found.step, o.found.steps, o.found.stepName, o.found.stepStartMs, o.found.allDone, gitSec, gitDone
}

// gitLive reports the current live git phase/progress string and optional
// completion percentage (0..100) while a freshen is in its git phase.
func (o *output) gitLive() (status string, pct float64, hasPct bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.found.step > 0 || o.found.allDone {
		return "", 0, false
	}
	if _, done := o.found.phaseDone["git"]; done {
		return "", 0, false
	}
	switch {
	case o.found.gitPhase != "" && o.found.gitProgress != "":
		return o.found.gitPhase + " — " + o.found.gitProgress, o.found.gitPct, o.found.hasGitPct
	case o.found.gitPhase != "":
		return o.found.gitPhase, o.found.gitPct, o.found.hasGitPct
	case o.found.gitProgress != "":
		return o.found.gitProgress, o.found.gitPct, o.found.hasGitPct
	default:
		return "", 0, false
	}
}

// gitSeconds returns the elapsed seconds reported by ::hotbed:: phase-done git.
func (o *output) gitSeconds() float64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.found.phaseDone["git"]
}

// snapshotLive returns a copy of steps enriched with completed step timings
// while a freshen is still running, keeping not-yet-reached steps intact.
func (o *output) snapshotLive(steps []*pb.AppliedStep) []*pb.AppliedStep {
	o.mu.Lock()
	defer o.mu.Unlock()
	f := o.found
	out := make([]*pb.AppliedStep, len(steps))
	k := 0
	for i, s := range steps {
		cp := &pb.AppliedStep{
			Name:    s.Name,
			Hash:    s.Hash,
			Ran:     s.Ran,
			Ok:      s.Ok,
			Seconds: s.Seconds,
		}
		if cp.Ran {
			k++
			if secs, ok := f.done[cp.Name]; ok {
				cp.Ok = true
				cp.Seconds = secs
			} else if f.allDone || k < f.step {
				cp.Ok = true
			}
		}
		out[i] = cp
	}
	return out
}

// repoHeads returns a copy of repo -> HEAD SHA markers emitted during a freshen.
func (o *output) repoHeads() map[string]string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[string]string, len(o.found.repoHeads))
	for k, v := range o.found.repoHeads {
		out[k] = v
	}
	return out
}

// repoHeadTimes returns a copy of repo -> commit timestamp (unix seconds) markers.
func (o *output) repoHeadTimes() map[string]int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[string]int64, len(o.found.repoHeadTimes))
	for k, v := range o.found.repoHeadTimes {
		out[k] = v
	}
	return out
}

// settle marks the steps a freshen ran as done, with their times; the one
// it started and did not finish failed. Steps after it never ran, so the
// base does not have them and they are left out. The freshen runs its
// steps in order and stops at the first that fails, so a step before the
// last one started is done though its markers were in output a long log
// dropped (its time then unknown, 0).
func (o *output) settle(steps []*pb.AppliedStep) []*pb.AppliedStep {
	o.mu.Lock()
	defer o.mu.Unlock()
	f := o.found
	var kept []*pb.AppliedStep
	k := 0 // the step's place among those the freshen ran, from 1
	for _, s := range steps {
		if s.Ran {
			k++
			secs, ok := f.done[s.Name]
			ok = ok || f.allDone || k < f.step
			s.Ok, s.Seconds = ok, secs
			if !ok && !f.started[s.Name] && k != f.step {
				continue // never reached
			}
		}
		kept = append(kept, s)
	}
	return kept
}

// line notes what one line of output says. Most lines say nothing it looks
// for, so a cheap check of the bytes each pattern needs comes before it.
func (f *found) line(l []byte) {
	switch {
	case bytes.Contains(l, compilingToken) && compiling.Match(l):
		f.units++
	case bytes.HasPrefix(l, errorPrefix) && rustError.Match(l):
		f.compileErr = true
	case (bytes.Contains(l, failUpperToken) || bytes.Contains(l, failLowerToken)) && testFailure.Match(l):
		f.testFail = true
	}
	if bytes.HasPrefix(l, hotbedHeadPrefix) {
		fields := bytes.Fields(l[len(hotbedHeadPrefix):])
		if len(fields) == 2 {
			if f.repoHeads == nil {
				f.repoHeads = map[string]string{}
			}
			f.repoHeads[string(fields[0])] = string(fields[1])
		}
		return
	}
	if bytes.HasPrefix(l, hotbedHeadTimePrefix) {
		fields := bytes.Fields(l[len(hotbedHeadTimePrefix):])
		if len(fields) == 2 {
			if ts, err := strconv.ParseInt(string(fields[1]), 10, 64); err == nil && ts > 0 {
				if f.repoHeadTimes == nil {
					f.repoHeadTimes = map[string]int64{}
				}
				f.repoHeadTimes[string(fields[0])] = ts
			}
		}
		return
	}
	if bytes.HasPrefix(l, hotbedGitPhasePrefix) {
		f.gitPhase = strings.TrimSpace(string(l[len(hotbedGitPhasePrefix):]))
		f.gitProgress = ""
		f.gitPct = 0
		f.hasGitPct = false
		return
	}
	if bytes.HasPrefix(l, hotbedPhaseDonePref) {
		if m := phaseDone.FindSubmatch(l); m != nil {
			us, _ := strconv.ParseInt(string(m[2]), 10, 64)
			if f.phaseDone == nil {
				f.phaseDone = map[string]float64{}
			}
			f.phaseDone[string(m[1])] = float64(us) / 1e6
			if string(m[1]) == "git" {
				f.gitPhase = ""
				f.gitProgress = ""
				f.gitPct = 0
				f.hasGitPct = false
			}
		}
		return
	}
	if !bytes.HasPrefix(l, hotbedStepPrefix) {
		if f.step == 0 {
			if _, done := f.phaseDone["git"]; !done {
				f.observeGitProgressBytes(lastCarriageSegmentBytes(l))
			}
		}
		return
	}
	if bytes.Equal(l, stepsDone) {
		f.allDone = true
		return
	}
	if m := stepStart.FindSubmatch(l); m != nil {
		f.step, _ = strconv.Atoi(string(m[1]))
		f.steps, _ = strconv.Atoi(string(m[2]))
		f.stepName = string(m[3])
		f.stepStartMs = time.Now().UnixMilli()
		f.gitPhase = ""
		f.gitProgress = ""
		f.gitPct = 0
		f.hasGitPct = false
		if f.started == nil {
			f.started = map[string]bool{}
		}
		f.started[f.stepName] = true
	} else if m := stepDone.FindSubmatch(l); m != nil {
		us, _ := strconv.ParseInt(string(m[2]), 10, 64)
		if f.done == nil {
			f.done = map[string]float64{}
		}
		f.done[string(m[1])] = float64(us) / 1e6
	}
}

func lastCarriageSegmentBytes(l []byte) []byte {
	for len(l) > 0 {
		i := bytes.LastIndexByte(l, '\r')
		if i < 0 {
			return bytes.TrimSpace(l)
		}
		if seg := bytes.TrimSpace(l[i+1:]); len(seg) > 0 {
			return seg
		}
		l = l[:i]
	}
	return nil
}

func (f *found) observeGitProgressBytes(seg []byte) {
	if f.step > 0 || f.allDone {
		return
	}
	if _, done := f.phaseDone["git"]; done {
		return
	}
	seg = bytes.TrimSpace(seg)
	if !isGitProgressBytes(seg) {
		return
	}
	if len(seg) > 120 {
		seg = seg[:120]
	}
	s := string(seg)
	f.gitProgress = s
	if m := gitPctRe.FindStringSubmatch(s); m != nil {
		if v, err := strconv.Atoi(m[1]); err == nil && v >= 0 && v <= 100 {
			f.gitPct = float64(v)
			f.hasGitPct = true
		}
	}
}

func (f *found) observeGitProgress(seg string) {
	if f.step > 0 || f.allDone {
		return
	}
	if _, done := f.phaseDone["git"]; done {
		return
	}
	seg = strings.TrimSpace(seg)
	if seg == "" || !isGitProgressLine(seg) {
		return
	}
	if len(seg) > 120 {
		seg = seg[:120]
	}
	f.gitProgress = seg
	if m := gitPctRe.FindStringSubmatch(seg); m != nil {
		if v, err := strconv.Atoi(m[1]); err == nil && v >= 0 && v <= 100 {
			f.gitPct = float64(v)
			f.hasGitPct = true
		}
	}
}

func isGitProgressBytes(b []byte) bool {
	if len(b) < len(gitProgSubmodule) {
		return false
	}
	switch b[0] {
	case 'C':
		return bytes.HasPrefix(b, gitProgCloning) || bytes.HasPrefix(b, gitProgCheckingOut)
	case 'r':
		return bytes.HasPrefix(b, gitProgRemoteCount) ||
			bytes.HasPrefix(b, gitProgRemoteComp) ||
			bytes.HasPrefix(b, gitProgRemoteEnum)
	case 'R':
		return bytes.HasPrefix(b, gitProgReceiving) || bytes.HasPrefix(b, gitProgResolving)
	case 'U':
		return bytes.HasPrefix(b, gitProgUpdating)
	case 'F':
		return bytes.HasPrefix(b, gitProgFiltering)
	case 'S':
		return bytes.HasPrefix(b, gitProgSubmodule)
	default:
		return false
	}
}

func isGitProgressLine(s string) bool {
	if len(s) < len(gitProgSubmodule) {
		return false
	}
	switch s[0] {
	case 'C':
		return strings.HasPrefix(s, "Cloning into ") || strings.HasPrefix(s, "Checking out files:")
	case 'r':
		return strings.HasPrefix(s, "remote: Counting objects:") ||
			strings.HasPrefix(s, "remote: Compressing objects:") ||
			strings.HasPrefix(s, "remote: Enumerating objects:")
	case 'R':
		return strings.HasPrefix(s, "Receiving objects:") || strings.HasPrefix(s, "Resolving deltas:")
	case 'U':
		return strings.HasPrefix(s, "Updating files:")
	case 'F':
		return strings.HasPrefix(s, "Filtering content:")
	case 'S':
		return strings.HasPrefix(s, "Submodule ")
	default:
		return false
	}
}

// failure sorts how a command that ended in state failed into a kind people
// recognise; empty when it did not fail.
func (f found) failure(state pb.CommandState, code *int32, kind string) string {
	switch {
	case state != failed:
		return ""
	case code == nil:
		return "signal"
	case f.testFail:
		return "test"
	case f.compileErr && kind == "check":
		return "lint"
	case f.compileErr:
		return "compile"
	default:
		return "exit"
	}
}
