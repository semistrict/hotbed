package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/kept"
	"github.com/semistrict/hotbed/internal/outq"
	"github.com/semistrict/hotbed/internal/settle"
)

// Bounds on how long a query of output waits for --until or --wait.
const (
	defaultOutputWait = 60 * time.Second
	maxOutputWait     = 10 * time.Minute
	// outputPoll is how often a waiting query reads what the output gained:
	// output growing is no change of the engine's.
	outputPoll = 200 * time.Millisecond
)

// Why a waiting query of output stopped waiting.
const (
	waitedMatched = "matched"
	waitedEnded   = "ended"
	waitedPaused  = "paused"
	waitedTimeout = "timeout"
)

// CapOutputFilter is the capability of a worker that keeps a run's output
// filter and reads its output by it, and takes a query's exclude and more
// than one grep: the controller sends neither to a worker without it, which
// would ignore them and show what they leave out.
const CapOutputFilter = "output-filter"

// checkFilter is a run's filter f as the command keeps it: nil when it
// filters nothing, refused when a query could not apply it.
func checkFilter(f *pb.OutputFilter) (*pb.OutputFilter, error) {
	if outq.FilterEmpty(f) {
		return nil, nil
	}
	if err := outq.CheckFilter(f); err != nil {
		return nil, filterError(err)
	}
	return clone(f), nil
}

// filterError is what a filter that cannot be applied says to its caller.
func filterError(err error) *api.Error {
	e := api.Errorf(api.CodeInvalidArgs, "%v", err)
	if _, ok := errors.AsType[*outq.PatternError](err); ok {
		e = e.WithSuggestion("it takes RE2 syntax (https://github.com/google/re2/wiki/Syntax)")
	}
	return e
}

// requestFilter is the filter req gives of its own: nil when it gives none
// (ignore_case alone filters nothing: it widens what does).
func requestFilter(req *pb.QueryOutputRequest) *pb.OutputFilter {
	f := &pb.OutputFilter{
		Grep: req.Grep, Exclude: req.Exclude, IgnoreCase: req.IgnoreCase,
		Context: req.Context, Head: req.Head, Tail: req.Tail,
	}
	if outq.FilterEmpty(f) {
		return nil
	}
	return f
}

// appliedFilter is the filter that answers req of a command whose run gave
// run (nil for none): req's own, else, unless req is unfiltered or raw (its
// output as written, all of it), the run's, its ignore_case widened by req's.
func appliedFilter(req *pb.QueryOutputRequest, run *pb.OutputFilter) *pb.OutputFilter {
	if own := requestFilter(req); own != nil {
		return own
	}
	if req.Unfiltered || req.Raw || outq.FilterEmpty(run) {
		return nil
	}
	f := clone(run)
	f.IgnoreCase = f.IgnoreCase || req.IgnoreCase
	return f
}

// runFilter is the filter command id's run gave its output, logged at path:
// as the engine has it, else as its log records it once the engine has
// forgotten it.
func (e *Engine) runFilter(id, path string) (*pb.OutputFilter, error) {
	e.mu.Lock()
	c, ok := e.commands[id]
	var filter *pb.OutputFilter
	if ok {
		filter = clone(c.cmd().Filter)
	}
	e.mu.Unlock()
	if ok {
		return filter, nil
	}
	return cmdlog.ReadFilter(path)
}

// QueryOutput answers req of command req.Id's output (internal/outq),
// waiting first, with until or wait, for a matching line or its end. It
// reads it filtered by the run's filter unless req is unfiltered or gives
// a filter of its own, and says so when a filter leaves no line.
func (e *Engine) QueryOutput(ctx context.Context, req *pb.QueryOutputRequest) (*pb.OutputQuery, error) {
	if err := validateID(req.Id); err != nil {
		return nil, err
	}
	if req.Timestamps {
		return nil, api.Errorf(api.CodeInvalidArgs, "timestamps is a client-only formatting option")
	}
	if own := requestFilter(req); own != nil {
		if err := outq.CheckFilter(own); err != nil {
			return nil, filterError(err)
		}
	}
	timeout := defaultOutputWait
	if req.TimeoutSeconds < 0 {
		return nil, api.Errorf(api.CodeInvalidArgs, "--timeout %ds may not be negative", req.TimeoutSeconds)
	}
	if req.TimeoutSeconds > 0 {
		timeout = min(time.Duration(req.TimeoutSeconds)*time.Second, maxOutputWait)
	}
	path, done, err := e.Follow(req.Id)
	if err != nil {
		return nil, err
	}
	defer done()
	read := outputRead{path: path, raw: req.Raw}
	var run *pb.OutputFilter
	if req.Kept != "" {
		if read.kept, err = keptQuery(req); err != nil {
			return nil, err
		}
		read.path = cmdlog.KeptPath(path)
	} else {
		if run, err = e.runFilter(req.Id, path); err != nil {
			return nil, err
		}
		read.cols = e.logTTYCols(req.Id, path)
	}
	if outq.FilterEmpty(run) {
		run = nil
	}
	filter := appliedFilter(req, run)
	q, until, err := outputQuery(req, filter)
	if err != nil {
		return nil, err
	}
	q.Cols = read.cols
	after := req.After
	if req.SinceSync {
		q.SinceOffset = e.syncedAt(req.Id)
		if until != nil {
			// Waiting for a line since the sync: lines before it are past.
			line, total, err := outq.LineAtCols(fileSource(path), q.SinceOffset, req.Raw, read.cols)
			if err != nil {
				return nil, err
			}
			if line == 0 {
				after = max(after, total)
			} else {
				after = max(after, line-1)
			}
		}
	}
	var waited string
	if until != nil || req.Wait {
		if waited, err = e.waitOutput(ctx, req.Id, read, until, after, timeout); err != nil {
			return nil, err
		}
	}
	if waited == waitedMatched && q.Grep == nil {
		// What it waited for, marked, with what came around it.
		q.Grep = until
	}
	src := fileSource(read.path)
	sel := read.selector()
	if sel != nil {
		src = sel.Source(logSource(read.path))
	}
	ans, err := outq.RunTimed(src, q)
	if err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	out := &pb.OutputQuery{
		CommandId: req.Id,
		Lines:     ans.Lines,
		Omitted:   ans.Omitted,
		Waited:    waited,
		Filter:    filter,
		RunFilter: run,
	}
	if q.Grep != nil {
		out.Matches = &ans.Matches
	}
	if filter != nil && len(ans.Lines) == 0 && ans.InRange > 0 && out.Omitted == "" {
		out.Omitted = noneMatched(filter, ans.InRange, ans.Total)
	}
	out.TotalLines = ans.Total
	// Read on after the lines that can no longer change: a row still being
	// drawn may yet end as the line waited for.
	out.NextLine = ans.Final
	if st, err := os.Stat(read.path); err == nil {
		out.TotalBytes = st.Size()
	}
	if d, err := cmdlog.ReadDropped(read.path); err == nil {
		out.DroppedBytes = d.Bytes()
	}
	if sel != nil {
		out.KeptCommand, out.TotalBytes = sel.Command(), sel.Bytes()
	}
	e.mu.Lock()
	if c, ok := e.commands[req.Id]; ok {
		cmd := c.cmd()
		out.State, out.ExitCode = cmd.State, cmd.ExitCode
		out.Progress = clone(cmd.Progress)
		out.Kept = clone(cmd.Kept)
		if cmd.State == running && strings.HasPrefix(cmd.Reason, "warning: ") {
			out.Warning = cmd.Reason
		}
		if !api.Live(cmd.State) {
			out.NextLine = ans.Total
		}
	} else {
		out.NextLine = ans.Total // forgotten: long ended
	}
	e.mu.Unlock()
	if req.Kept != "" && out.TotalBytes == 0 && out.KeptCommand == nil && waited == "" {
		if read.kept == kept.All || read.kept > out.Kept.GetCount() {
			return nil, errNotKept(req.Id, read.kept, out.Kept.GetCount())
		}
		out.Omitted = fmt.Sprintf("what its command %d wrote was dropped: a kept log over its limit loses its middle", read.kept)
	}
	return out, nil
}

// noneMatched is what an answer says when filter left none of the inRange
// lines it chose from (total in all): so an empty answer is never taken for
// an output with nothing in it.
func noneMatched(filter *pb.OutputFilter, inRange, total int64) string {
	of := fmt.Sprintf("its %d lines", total)
	if inRange != total {
		of = fmt.Sprintf("the %d lines in range (%d in all)", inRange, total)
	}
	return fmt.Sprintf("the filter %s matched none of %s: --unfiltered reads them all; --grep, --exclude, --head or --tail filters them differently",
		outq.DescribeFilter(filter), of)
}

// outputQuery is req, filtered by filter (nil for none), as an outq.Query,
// and the pattern it waits until.
func outputQuery(req *pb.QueryOutputRequest, filter *pb.OutputFilter) (outq.Query, *regexp.Regexp, error) {
	var until *regexp.Regexp
	if req.Until != "" {
		pat := req.Until
		if req.IgnoreCase {
			pat = "(?i)" + pat
		}
		var err error
		if until, err = regexp.Compile(pat); err != nil {
			return outq.Query{}, nil, filterError(&outq.PatternError{Flag: "until", Pattern: req.Until, Err: err})
		}
	}
	q := outq.Query{
		From: req.From, To: req.To, After: req.After,
		SinceOffset: -1,
		Raw:         req.Raw,
		Max:         int(req.MaxLines),
	}
	if err := q.ApplyFilter(filter, false); err != nil {
		return outq.Query{}, nil, filterError(err)
	}
	if q.Max == 0 {
		q.Max = outq.FilterMax(filter)
	}
	if err := q.Check(); err != nil {
		return outq.Query{}, nil, api.Errorf(api.CodeInvalidArgs, "%v", err)
	}
	return q, until, nil
}

// logTTYCols returns the PTY column width for command id's log at path, or 0
// when the command did not run in a TTY.
func (e *Engine) logTTYCols(id, path string) int {
	e.mu.Lock()
	c, ok := e.commands[id]
	isTTY := ok && c.cmd().Tty
	e.mu.Unlock()
	if ok && !isTTY {
		return 0
	}
	if cols := cmdlog.ReadTTYCols(path); cols > 0 {
		return cols
	}
	if isTTY {
		return settle.ScreenCols
	}
	return 0
}

// goingOrMigrating reports whether command id is still active (not ended or
// paused) and whether its workspace is frozen for live migration, together
// with the engine's change channel captured atomically under e.mu.
func (e *Engine) goingOrMigrating(id string) (going, migrating bool, state pb.CommandState, changed <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	changed = e.updated
	c, ok := e.commands[id]
	if !ok {
		return false, false, pb.CommandState_COMMAND_STATE_UNSPECIFIED, changed
	}
	cmd := c.cmd()
	state = cmd.State
	if w := e.workspaces[cmd.WorkspaceId]; w != nil && w.migrationFrozen {
		return false, true, state, changed
	}
	return api.Live(state) && state != paused, false, state, changed
}

// outputRead is what a query reads: the log at path, raw or settled at cols
// columns, and of a kept log one command's part, kept (0 for all of the log).
type outputRead struct {
	path string
	raw  bool
	cols int
	kept int32
}

// selector picks out of the log the part to read: nil for all of it.
func (r outputRead) selector() *kept.Selector {
	if r.kept == kept.All {
		return nil
	}
	return kept.NewSelector(r.kept)
}

// waitOutput waits, at most timeout, until a line past after of what read
// says to read of command id's output matches until (when given), or the
// command ends or pauses, and says which.
func (e *Engine) waitOutput(ctx context.Context, id string, read outputRead, until *regexp.Regexp, after int64, timeout time.Duration) (string, error) {
	// A command not yet started has no log: it reads as empty until it does.
	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	var w *outq.Watcher
	sel := read.selector()
	watch := func(b []byte, _ int64) error {
		w.Write(b)
		return nil
	}
	var buf []byte
	var pollTimer *time.Timer
	var pollCh <-chan time.Time
	if until != nil {
		w = outq.NewWatcherCols(until, after, read.raw, read.cols)
		buf = make([]byte, 256<<10)
		pollTimer = time.NewTimer(outputPoll)
		defer pollTimer.Stop()
		pollCh = pollTimer.C
	}
	var off int64
	// readAll feeds the watcher what the output gained, and says whether a
	// line matched.
	readAll := func() (bool, error) {
		if w == nil {
			return false, nil
		}
		if f == nil {
			var err error
			if f, err = os.Open(read.path); errors.Is(err, fs.ErrNotExist) {
				return false, nil
			} else if err != nil {
				return false, err
			}
		}
		for {
			data, next, dropped, err := cmdlog.ReadChunk(f, read.path, off, buf)
			if err != nil {
				return false, err
			}
			switch {
			case len(data) == 0:
				if sel != nil {
					_ = sel.Settle(watch)
				}
				return w.Match() > 0, nil
			case sel == nil:
				_ = watch(data, 0)
			case dropped:
				sel.Dropped(data)
			default:
				_ = sel.Write(data, 0, watch)
			}
			off = next
		}
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		// Whether it goes on (or froze for migration) is read before its
		// output, so output written just before it ended is read too.
		going, migrating, state, changed := e.goingOrMigrating(id)
		if migrating {
			return "", &api.Error{Code: api.CodeWorkerUnreachable, Message: "command is migrating to another node", Retryable: true}
		}
		matched, err := readAll()
		if err != nil {
			return "", err
		}
		switch {
		case matched:
			return waitedMatched, nil
		case !going:
			if state == paused {
				return waitedPaused, nil
			}
			return waitedEnded, nil
		}
		if pollTimer != nil {
			pollTimer.Reset(outputPoll)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-e.streamsDone:
			return "", &api.Error{Code: api.CodeWorkerUnreachable, Message: "worker is shutting down", Retryable: true}
		case <-deadline.C:
			return waitedTimeout, nil
		case <-changed:
		case <-pollCh:
		}
	}
}

// logSource reads the log at path from its start with per-chunk received
// timestamps from <path>.ts; dropped-byte markers carry timestamp 0.
func logSource(path string) kept.LogSource {
	return func(fn func(off int64, chunk []byte, ts int64, dropped bool) error) error {
		f, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // not started: no output yet
		}
		if err != nil {
			return err
		}
		defer f.Close()
		tsIdx, _ := cmdlog.ReadTimestamps(path)
		buf := make([]byte, 256<<10)
		var off int64
		for {
			data, next, dropped, err := cmdlog.ReadChunk(f, path, off, buf)
			if err != nil {
				return err
			}
			if len(data) == 0 {
				return nil
			}
			if dropped {
				if err := fn(off, data, 0, true); err != nil {
					return err
				}
			} else if err := tsIdx.SplitChunks(off, data, func(off int64, chunk []byte, ts int64) error {
				return fn(off, chunk, ts, false)
			}); err != nil {
				return err
			}
			tsIdx.TrimBefore(next)
			off = next
		}
	}
}

// fileSource reads the log at path from its start, as cmdlog.ReadChunk shows
// it: dropped bytes as their marker.
func fileSource(path string) outq.TimedSource {
	src := logSource(path)
	return func(fn func(off int64, chunk []byte, ts int64) error) error {
		return src(func(off int64, chunk []byte, ts int64, _ bool) error { return fn(off, chunk, ts) })
	}
}

// syncedAt is the byte of command id's log written when its workspace last
// synced while it ran: what it wrote since an edit reached it. 0, the
// start, for one that has seen no sync since it started.
func (e *Engine) syncedAt(id string) int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c, ok := e.commands[id]; ok {
		return c.rec.SyncedAtOffset
	}
	return 0
}

// markSynced notes, for each live command in workspace w, where its log
// stood as w synced. Call with e.mu held.
func (e *Engine) markSyncedLocked(wsID string) {
	for _, c := range e.commands {
		if c.cmd().WorkspaceId != wsID || !started(c.cmd().State) {
			continue
		}
		path, err := e.logPath(c.cmd().Id)
		if err != nil {
			continue
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		c.rec.SyncedAtOffset = st.Size()
		e.saveCommand(c, change{what: "synced"})
	}
}

// Detach lets attached command id run on with no one following it, as a
// detached command does: left to its hard time limit, its soft one gone
// (a soft limit pauses a command that a waiting agent may have forgotten;
// a detached one no agent waits on). hotbed run detaches a command that
// outlasts its --wait.
func (e *Engine) Detach(id string) (*pb.Command, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.commandLocked(id)
	if !ok {
		if err := validateID(id); err != nil {
			return nil, err
		}
		return nil, notFound("command", id)
	}
	cmd := c.cmd()
	switch {
	case !api.Live(cmd.State):
		return nil, api.Errorf(api.CodeConflict, "command %s has ended: there is nothing to detach", id)
	case cmd.Ssh:
		return nil, shellOnly(id, "detached")
	case cmd.State == paused:
		return nil, api.Errorf(api.CodeConflict, "command %s is paused: %s", id, cmd.Reason).
			WithSuggestion("resume it (hotbed resume), which leaves it running detached")
	case !cmd.Attached:
		return clone(cmd), nil
	}
	cmd.Attached = false
	if cmd.Limits != nil {
		cmd.Limits.SoftLimitSeconds = 0
	}
	const detail = "runs on with no one following it"
	cmd.Timeline = append(cmd.Timeline, &pb.CommandEvent{At: e.nowMs(), What: "detached", Detail: detail})
	e.saveCommand(c, change{what: "detached", detail: detail})
	return clone(cmd), nil
}

// SendInput writes data to the terminal of command id, run in one.
func (e *Engine) SendInput(ctx context.Context, id string, data []byte) error {
	e.mu.Lock()
	c, ok := e.commandLocked(id)
	if !ok {
		e.mu.Unlock()
		if err := validateID(id); err != nil {
			return err
		}
		return notFound("command", id)
	}
	cmd, target := c.cmd(), c.runtimeTarget()
	state, input, ssh := cmd.State, cmd.TtyInput, cmd.Ssh
	e.mu.Unlock()
	switch {
	case ssh:
		return shellOnly(id, "sent input")
	case !input:
		return api.Errorf(api.CodeConflict, "command %s does not read its input from a terminal: it reads no input", id).
			WithSuggestion("run it with one: hotbed run --detach --tty")
	case state != running:
		return api.Errorf(api.CodeConflict, "command %s is %s, not running: nothing reads its input", id, stateName(state))
	case e.cfg.Runtime == nil:
		return api.Errorf(api.CodeConflict, "command %s runs on the host: only a VM's commands have a terminal", id)
	}
	return e.cfg.Runtime.SendInput(ctx, target, id, data)
}
