package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// followRideOut is how long follow waits for a worker that stopped answering:
// long enough for it to fetch and start a new build.
var followRideOut = 10 * time.Minute

// follow waits on a command, printing its output until it ends or is paused
// (followLog), and returns its exit status: a shell's 128 plus the signal for
// one a signal killed, and exitPaused, saying so on stderr, for one paused.
// One someone stopped or paused by hand says who, what they wrote, and how
// to read the diagnostics taken of it. c is the command as it ended; nil
// when it did not see it end.
func follow(ctx context.Context, wk workerClients, id string, w, stderr io.Writer) (c *pb.Command, code int, err error) {
	return followMode(ctx, wk, id, true, w, stderr)
}

// followAttached is follow for a command `hotbed run` just started: it never
// sends FollowLogRequest.Wait, so attaching after a short --soft-limit has
// already paused the command (or reconnecting across a drop) reports the pause
// (exit 124) rather than silently resuming it (#20077).
func followAttached(ctx context.Context, wk workerClients, id string, w, stderr io.Writer) (c *pb.Command, code int, err error) {
	return followMode(ctx, wk, id, false, w, stderr)
}

func followMode(ctx context.Context, wk workerClients, id string, resumePaused bool, w, stderr io.Writer) (c *pb.Command, code int, err error) {
	c, err = followLogMode(ctx, wk, id, resumePaused, w, stderr)
	if err != nil {
		return nil, 0, err
	}
	code, err = followStatus(id, c, stderr)
	return c, code, err
}

func followTimed(ctx context.Context, wk workerClients, id string, w, stderr io.Writer) (int, error) {
	tw := &timestampLineWriter{w: w, now: time.Now()}
	c, err := followLogStream(ctx, wk, id, true, true, tw.WriteChunk, stderr)
	if ferr := tw.Flush(); err == nil && ferr != nil {
		err = ferr
	}
	if err != nil {
		return 0, err
	}
	return followStatus(id, c, stderr)
}

// timestampLineWriter buffers raw log chunks tagged with their received
// timestamp (unix ms) and writes each line prefixed with its formatted local
// wall time.
type timestampLineWriter struct {
	w      io.Writer
	now    time.Time
	buf    []byte
	lineTs int64
}

func (tw *timestampLineWriter) WriteChunk(p []byte, ts int64) error {
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if ts > 0 {
				tw.lineTs = ts
			}
			tw.buf = append(tw.buf, p...)
			return nil
		}
		if ts > 0 {
			tw.lineTs = ts
		}
		tw.buf = append(tw.buf, p[:i]...)
		if err := tw.emit(); err != nil {
			return err
		}
		p = p[i+1:]
	}
	return nil
}

func (tw *timestampLineWriter) Flush() error {
	if len(tw.buf) == 0 {
		return nil
	}
	return tw.emit()
}

func (tw *timestampLineWriter) emit() error {
	if _, err := fmt.Fprintf(tw.w, "%s  ", formatLogTimestamp(tw.lineTs, tw.now)); err != nil {
		return err
	}
	if _, err := tw.w.Write(tw.buf); err != nil {
		return err
	}
	if _, err := io.WriteString(tw.w, "\n"); err != nil {
		return err
	}
	tw.buf = tw.buf[:0]
	tw.lineTs = 0
	return nil
}

func followStatus(id string, c *pb.Command, stderr io.Writer) (int, error) {
	if c == nil {
		return 0, api.Errorf(api.CodeInternal, "%s ended with no command status", id)
	}
	cmdID := c.Id
	if cmdID == "" {
		cmdID = id
	}
	switch {
	case api.PausedByHand(c):
		fmt.Fprintf(stderr, "hotbed: %s was %s\n", cmdID, api.InterventionNote(c, api.ByHand(c)))
		return exitPaused, nil
	case c.State == pb.CommandState_COMMAND_STATE_PAUSED:
		fmt.Fprintf(stderr, "hotbed: %s\n", pausedHelp(c))
		return exitPaused, nil
	case api.StoppedByHand(c):
		iv := api.ByHand(c)
		err := api.Errorf(api.CodeCommandStopped, "%s was %s", cmdID, api.InterventionNote(c, iv))
		if iv.GetDiagnosed() {
			err = err.WithSuggestion(fmt.Sprintf("read the diagnostics: hotbed diagnostics %s", cmdID))
		}
		return 0, err
	case api.Live(c.State):
		return 0, api.Errorf(api.CodeInternal, "%s is still %s", id, enumWord(c.State))
	case c.State == pb.CommandState_COMMAND_STATE_UNSPECIFIED:
		return 0, api.Errorf(api.CodeInternal, "%s returned unspecified state", id)
	case strings.HasPrefix(c.Reason, "killed by the OOM killer"):
		fmt.Fprintf(stderr, "hotbed: %s: %s\n", id, c.Reason)
		if c.ExitCode != nil && *c.ExitCode > 0 {
			return int(*c.ExitCode), nil
		}
		return 137, nil
	case strings.HasPrefix(c.Reason, "its VM "):
		// Its VM ended under it: the command never exited, so there is no
		// code of its own to return, and running it again can succeed.
		err := api.Errorf(api.CodeWorkspaceFailed, "%s failed: %s", cmdID, c.Reason).
			WithSuggestion("its VM failed, not the command: run it again")
		err.Retryable = true
		return 0, err
	case strings.HasPrefix(c.Reason, api.WorkspaceFailedPrefix):
		// Its workspace failed under it (the worker's failWorkspaceLocked):
		// the session's next run gets a new one.
		err := api.Errorf(api.CodeWorkspaceFailed, "%s failed: %s", cmdID, c.Reason).
			WithSuggestion("its workspace failed, not the command: run it again for a new workspace")
		err.Retryable = true
		return 0, err
	case strings.HasPrefix(c.Reason, "killed by signal "):
		// Report it the way a shell would: 128 plus the signal.
		fmt.Fprintf(stderr, "hotbed: %s: %s\n", id, c.Reason)
		sigFields := strings.Fields(strings.TrimPrefix(c.Reason, "killed by signal "))
		sig := 0
		if len(sigFields) > 0 {
			sig, _ = strconv.Atoi(sigFields[0])
		}
		return 128 + sig, nil
	case c.State == pb.CommandState_COMMAND_STATE_SUCCEEDED:
		if c.ExitCode != nil {
			return int(*c.ExitCode), nil
		}
		return 0, nil
	case c.ExitCode != nil && *c.ExitCode > 0:
		if c.Reason != "" {
			fmt.Fprintf(stderr, "hotbed: %s: %s\n", id, c.Reason)
		}
		return int(*c.ExitCode), nil
	case c.State == pb.CommandState_COMMAND_STATE_CANCELLED && api.IsQueueExpiredReason(c.Reason):
		return 0, api.QueueExpired(id, c.Reason)
	case c.State == pb.CommandState_COMMAND_STATE_CANCELLED:
		return 0, api.Errorf(api.CodeInternal, "%s was cancelled: %s", id, c.Reason)
	default:
		if startErr := api.StartError(cmdID, c.Reason); startErr != nil {
			return 0, startErr
		}
		return 0, api.Errorf(api.CodeInternal, "%s failed: %s", id, c.Reason)
	}
}

// pausedHelp says that its soft time limit paused c, and what to do next.
func pausedHelp(c *pb.Command) string {
	soft := time.Duration(c.GetLimits().GetSoftLimitSeconds()) * time.Second
	stops := "it has no hard limit"
	if hard := c.GetLimits().GetHardLimitSeconds(); hard > 0 {
		stops = fmt.Sprintf("its hard limit stops it %s after it started", time.Duration(hard)*time.Second)
	}
	return fmt.Sprintf("%s is paused: it ran %s, its soft limit, without ending. "+
		"To wait on it %s more, which resumes it: hotbed logs -f -s %s %s (%s). "+
		"To end it: hotbed stop -s %s %s. For future runs, raise or disable with --soft-limit (e.g. --soft-limit 1h or --soft-limit 0)",
		c.Id, soft, soft, c.SessionId, c.Id, stops, c.SessionId, c.Id)
}

var (
	followWaitNoticeAfter  = 3 * time.Second
	followWaitPollInterval = 5 * time.Second
)

// followLog waits on a command (FollowLog with wait, which resumes it if
// paused), copying its output to w until it ends or is paused, picking up
// where it left off if the stream drops, and returns it as it is then.
// When no output arrives for followWaitNoticeAfter and the command is queued or
// parked, it writes a deduplicated status line to stderr so the caller sees why
// it is waiting instead of staring at silence.
func followLog(ctx context.Context, wk workerClients, id string, w, stderr io.Writer) (*pb.Command, error) {
	return followLogMode(ctx, wk, id, true, w, stderr)
}

func followLogMode(ctx context.Context, wk workerClients, id string, resumePaused bool, w, stderr io.Writer) (*pb.Command, error) {
	return followLogStream(ctx, wk, id, false, resumePaused, func(p []byte, _ int64) error {
		_, err := w.Write(p)
		return err
	}, stderr)
}

func followLogStream(ctx context.Context, wk workerClients, id string, timestamps, resumePaused bool, writeChunk func([]byte, int64) error, stderr io.Writer) (*pb.Command, error) {
	var offset int64
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())

	watchCtx, cancelWatch := context.WithCancel(ctx)
	var watchWG sync.WaitGroup
	if stderr != nil {
		watchWG.Add(1)
		go func() {
			defer watchWG.Done()
			delay := followWaitNoticeAfter
			if delay <= 0 {
				delay = 3 * time.Second
			}
			interval := followWaitPollInterval
			if interval <= 0 {
				interval = 5 * time.Second
			}
			timer := time.NewTimer(delay)
			defer timer.Stop()
			lastMsg := ""
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-timer.C:
				}
				if time.Since(time.Unix(0, lastActivity.Load())) >= delay {
					qctx, qcancel := context.WithTimeout(watchCtx, 3*time.Second)
					cmd, err := wk.command(qctx, id)
					qcancel()
					if err == nil && cmd != nil && watchCtx.Err() == nil {
						switch cmd.State {
						case pb.CommandState_COMMAND_STATE_QUEUED, pb.CommandState_COMMAND_STATE_PARKED:
							stateWord := enumWord(cmd.State)
							msg := fmt.Sprintf("hotbed: %s %s\n", id, stateWord)
							if cmd.Reason != "" {
								msg = fmt.Sprintf("hotbed: %s %s: %s\n", id, stateWord, cmd.Reason)
							}
							if msg != lastMsg {
								_, _ = io.WriteString(stderr, msg)
								lastMsg = msg
							}
						case pb.CommandState_COMMAND_STATE_RUNNING:
							if cmd.Reason != "" {
								msg := fmt.Sprintf("hotbed: %s %s\n", id, cmd.Reason)
								if msg != lastMsg {
									_, _ = io.WriteString(stderr, msg)
									lastMsg = msg
								}
							} else {
								lastMsg = ""
							}
						}
					}
				}
				timer.Reset(interval)
			}
		}()
	}
	defer func() {
		cancelWatch()
		watchWG.Wait()
	}()

	// A worker that stops answering is waited for (riding out its restart,
	// such as a new build's) for followRideOut, from its first failure.
	var down time.Time
	wait := func(err error) bool {
		if ctx.Err() != nil || !api.FromConnect(err).Retryable {
			return false
		}
		if down.IsZero() {
			down = time.Now()
		}
		if time.Since(down) > followRideOut {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
			return true
		}
	}
	// Send Wait=true at most once (when explicitly resuming/waiting via logs -f
	// or output --wait): once a stream has connected and delivered any chunk or
	// ended cleanly, subsequent reconnects must not silently resume a command
	// whose soft limit paused it while disconnected (#20077).
	waitOnFirst := resumePaused
	for {
		in, err := wk.stream.FollowLog(ctx, &pb.FollowLogRequest{Id: id, Offset: offset, Follow: true, Wait: waitOnFirst, Timestamps: timestamps})
		if err != nil {
			if api.FromConnect(err).Retryable && wk.resetStream != nil {
				wk.resetStream()
			}
			if wait(err) {
				continue
			}
			return nil, err
		}
		// Why the stream ended, unless it ended as it should: a wait that
		// could not resume the command is that, not a new pause.
		var broke error
		var terminalState pb.CommandState
		var terminalEndedBy *pb.CommandIntervention
		for {
			chunk, err := in.Receive()
			if err != nil {
				if errors.Is(err, io.EOF) {
					waitOnFirst = false
					down = time.Time{}
				} else {
					broke = err
					if api.FromConnect(err).Retryable && down.IsZero() {
						down = time.Now()
					}
				}
				break
			}
			waitOnFirst = false
			down = time.Time{}
			if len(chunk.Data) > 0 {
				lastActivity.Store(time.Now().UnixNano())
				if werr := writeChunk(chunk.Data, chunk.ReceivedAt); werr != nil {
					in.Close()
					return nil, werr
				}
			}
			if chunk.NextOffset > offset {
				offset = chunk.NextOffset
			}
			if chunk.State != pb.CommandState_COMMAND_STATE_UNSPECIFIED {
				terminalState = chunk.State
			}
			if chunk.EndedBy != nil {
				terminalEndedBy = chunk.EndedBy
			}
		}
		in.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// If the stream ended cleanly with a terminal pause or manual stop
		// chunk, preserve that terminal state/intervention even if a subsequent
		// GetCommand sees a quick resume (RUNNING/SUCCEEDED) or concurrent edit.
		terminalHold := broke == nil && (terminalState == pb.CommandState_COMMAND_STATE_PAUSED ||
			(terminalState == pb.CommandState_COMMAND_STATE_CANCELLED && terminalEndedBy != nil))
		var c *pb.Command
		for {
			c, err = wk.command(ctx, id)
			if err == nil {
				break
			}
			if wait(err) {
				if terminalHold {
					continue
				}
				break
			}
			return nil, err
		}
		if err != nil {
			continue
		}
		if broke == nil {
			down = time.Time{}
		} else if api.FromConnect(broke).Retryable && wk.resetStream != nil {
			// What broke the stream (a deploy, or a stream that died
			// without a word, which api.HearKeepalives hears) may have left
			// its connection wedged: the next call goes on a fresh one.
			wk.resetStream()
		}
		if terminalHold {
			return applyFollowTerminal(id, c, terminalState, terminalEndedBy), nil
		}
		if c.State == pb.CommandState_COMMAND_STATE_PAUSED && broke != nil && !api.FromConnect(broke).Retryable {
			return nil, broke
		}
		if api.Live(c.State) && c.State != pb.CommandState_COMMAND_STATE_PAUSED {
			if broke != nil {
				if !api.FromConnect(broke).Retryable {
					return nil, broke
				}
				if !wait(broke) {
					return nil, broke
				}
			}
			continue
		}
		if broke != nil || terminalState == pb.CommandState_COMMAND_STATE_UNSPECIFIED {
			// The stream ended before delivering a terminal chunk from the
			// worker (e.g. a worker restart, or a clean idle EOF from an edge
			// proxy while the command was queued before exiting quickly); drain
			// any output written after offset without setting Wait (which would
			// resume a paused command).
			if err := drainLog(ctx, wk, id, offset, timestamps, true, writeChunk, wait); err != nil {
				return nil, err
			}
		}
		return c, nil
	}
}

// applyFollowTerminal overlays a clean terminal LogChunk's state and manual
// intervention onto c so a quick resume after a hand pause (or a concurrent
// update after a hand stop) cannot hide the intervention that ended the wait.
func applyFollowTerminal(id string, c *pb.Command, state pb.CommandState, endedBy *pb.CommandIntervention) *pb.Command {
	if state == pb.CommandState_COMMAND_STATE_UNSPECIFIED && endedBy == nil {
		return c
	}
	var out *pb.Command
	if c != nil {
		out = proto.Clone(c).(*pb.Command)
	} else {
		out = &pb.Command{Id: id}
	}
	if out.Id == "" {
		out.Id = id
	}
	switch {
	case state == pb.CommandState_COMMAND_STATE_PAUSED && endedBy != nil:
		out.State = pb.CommandState_COMMAND_STATE_PAUSED
		out.Interventions = []*pb.CommandIntervention{proto.Clone(endedBy).(*pb.CommandIntervention)}
	case state == pb.CommandState_COMMAND_STATE_PAUSED:
		if out.State != pb.CommandState_COMMAND_STATE_PAUSED {
			out.State = pb.CommandState_COMMAND_STATE_PAUSED
			out.Interventions = nil
		}
	case state == pb.CommandState_COMMAND_STATE_CANCELLED && endedBy != nil:
		out.State = pb.CommandState_COMMAND_STATE_CANCELLED
		out.Interventions = []*pb.CommandIntervention{proto.Clone(endedBy).(*pb.CommandIntervention)}
	}
	return out
}

// drainLog reads any remaining output of id from offset without following or
// setting Wait (so it never resumes a paused command). When allowNotFound is
// true, a NotFound response (e.g. a command cancelled before producing a log)
// finishes cleanly without error.
func drainLog(ctx context.Context, wk workerClients, id string, offset int64, timestamps, allowNotFound bool, writeChunk func([]byte, int64) error, wait func(error) bool) error {
	for {
		in, err := wk.stream.FollowLog(ctx, &pb.FollowLogRequest{Id: id, Offset: offset, Timestamps: timestamps})
		if err != nil {
			if allowNotFound && api.CodeOf(err) == api.CodeNotFound {
				return nil
			}
			if wait(err) {
				continue
			}
			return err
		}
		var recvErr error
		for {
			chunk, err := in.Receive()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					recvErr = err
				}
				break
			}
			if len(chunk.Data) > 0 {
				if werr := writeChunk(chunk.Data, chunk.ReceivedAt); werr != nil {
					in.Close()
					return werr
				}
			}
			offset = chunk.NextOffset
		}
		in.Close()
		if recvErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if allowNotFound && api.CodeOf(recvErr) == api.CodeNotFound {
			return nil
		}
		if wk.resetStream != nil {
			wk.resetStream()
		}
		if wait(recvErr) {
			continue
		}
		return recvErr
	}
}

type logsCmd struct {
	controllerClient
	sessionFlag
	Command    string `arg:"" help:"The command's ID."`
	Follow     bool   `short:"f" xor:"tail" help:"Wait on the command: print its output until it ends, and exit with its status (124 if its soft time limit pauses it; waiting resumes a paused one)."`
	Tail       int    `short:"n" xor:"tail" help:"Print only the last N lines."`
	Timestamps bool   `short:"t" help:"Prefix each line with the local time it was received (HH:MM:SS.mmm)."`
}

// Raw prints the command's output as is, from its worker: any session's
// command, or a base's freshen, whose log a failed add names. Waiting on
// one (-f) resumes it if paused and keeps its session in use, so it takes
// the session's own command, or a freshen.
func (c *logsCmd) Raw(ctx context.Context, d deps) (int, bool, error) {
	if c.Tail < 0 {
		return 0, false, api.Errorf(api.CodeInvalidArgs, "--tail %d is negative", c.Tail).WithSuggestion("pass --tail N with N > 0")
	}
	session, err := c.sessionFlag.optional(ctx, d)
	if err != nil {
		return 0, false, err
	}
	cmd, w, err := c.findCommand(ctx, d, session, c.Command)
	if err != nil {
		return 0, false, err
	}
	if c.Follow && cmd.SessionId != "" && cmd.SessionId != session {
		return 0, false, api.Errorf(api.CodeInvalidArgs, "waiting on %s would resume it and keep session %s in use", c.Command, cmd.SessionId).
			WithSuggestion(ownerSuggestion(cmd) + "; or read it without -f")
	}
	if c.Tail > 0 {
		log, err := w.calls.GetLogLines(ctx, &pb.GetLogLinesRequest{Id: c.Command, Tail: int32(c.Tail)})
		if err != nil {
			return 0, false, err
		}
		if log.Cut {
			fmt.Fprintf(d.stderr, "hotbed: only the last %d lines fit in one response; hotbed logs %s without -n prints it all\n", len(log.Lines), c.Command)
		}
		now := time.Now()
		for i, line := range log.Lines {
			if c.Timestamps {
				var ts int64
				if i < len(log.LineTimestamps) {
					ts = log.LineTimestamps[i]
				}
				if _, err := fmt.Fprintf(d.stdout, "%s  %s\n", formatLogTimestamp(ts, now), line); err != nil {
					return 0, true, err
				}
				continue
			}
			if _, err := fmt.Fprintln(d.stdout, line); err != nil {
				return 0, true, err
			}
		}
		return exitOK, true, nil
	}
	if c.Follow {
		// Until it ends or is paused, across its worker's restarts, exiting
		// with its status as attached run does.
		var code int
		var err error
		if c.Timestamps {
			code, err = followTimed(ctx, w, c.Command, d.stdout, d.stderr)
		} else {
			_, code, err = follow(ctx, w, c.Command, d.stdout, d.stderr)
		}
		if ctx.Err() != nil {
			return signalExitCode(cancelSignal(ctx)), true, nil
		}
		if (err != nil || (code != exitOK && code != exitPaused)) && cmd.WorkspaceId != "" {
			qctx, qcancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			ws, werr := w.calls.GetWorkspace(qctx, &pb.GetWorkspaceRequest{Id: cmd.WorkspaceId})
			qcancel()
			if werr == nil && ws.GetCaptureId() != "" && ws.GetCaptureBase() {
				resume := "hotbed run --resume-capture " + ws.GetCaptureId()
				if cmd.Description != "" {
					resume += " -d " + shellQuoteArg(cmd.Description)
				}
				if cmd.Argv != "" {
					resume += " -- " + cmd.Argv
				}
				printCaptureResumeHint(d.stderr, ws.GetCaptureId(), ws.GetCladefsCell(), resume)
			}
		}
		return code, true, err
	}
	var tw *timestampLineWriter
	if c.Timestamps {
		tw = &timestampLineWriter{w: d.stdout, now: time.Now()}
	}
	writeChunk := func(data []byte, receivedAt int64) error {
		if tw != nil {
			return tw.WriteChunk(data, receivedAt)
		}
		_, err := d.stdout.Write(data)
		return err
	}
	var down time.Time
	wait := func(err error) bool {
		if ctx.Err() != nil || !api.FromConnect(err).Retryable {
			return false
		}
		if down.IsZero() {
			down = time.Now()
		}
		if time.Since(down) > followRideOut {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
			return true
		}
	}
	if err := drainLog(ctx, w, c.Command, 0, c.Timestamps, false, writeChunk, wait); err != nil {
		if ctx.Err() != nil {
			return signalExitCode(cancelSignal(ctx)), true, nil
		}
		return 0, true, err
	}
	if tw != nil {
		if ferr := tw.Flush(); ferr != nil {
			return 0, true, ferr
		}
	}
	return exitOK, true, nil
}

func (c *logsCmd) Exec(context.Context, deps) (any, error) { return nil, errors.New("logs is raw") }

// byHandFlags are what a stop or pause by hand says and does first.
type byHandFlags struct {
	Comment  string `short:"m" help:"Why, for whoever waits on the command: the agent waiting on it is told."`
	Diagnose bool   `help:"Take the command's diagnostics first (its activity sample and inspection), kept for hotbed diagnostics."`
}

// ownCommand is the command a stop, pause or resume acts on, as the session
// that runs it.
type ownCommand struct {
	controllerClient
	sessionFlag
	Command string `arg:"" help:"The command's ID."`
}

// locate resolves the command and its worker, enforcing session ownership for
// session-owned commands while allowing session-less commands (such as base
// freshens) to be acted on directly without -s, even when a session is bound.
func (c ownCommand) locate(ctx context.Context, d deps) (string, *pb.Command, workerClients, error) {
	cmd, w, err := c.findCommand(ctx, d, "", c.Command)
	if err != nil {
		return "", nil, workerClients{}, err
	}
	if cmd.SessionId == "" {
		if b, found, err := c.sessionFlag.lookupBinding(ctx, d); err == nil && found && b.Source == "flag" {
			return "", nil, workerClients{}, api.Errorf(api.CodeNotFound, "session %s has no command %s", b.ID, c.Command).
				WithSuggestion(ownerSuggestion(cmd))
		}
		return "", cmd, w, nil
	}
	session, err := c.sessionFlag.resolve(ctx, d)
	if err != nil {
		if apiErr := api.FromConnect(err); apiErr != nil && apiErr.Code == api.CodeInvalidArgs {
			return "", nil, workerClients{}, api.Errorf(api.CodeInvalidArgs, "%s", apiErr.Message).
				WithSuggestion(ownerSuggestion(cmd))
		}
		return "", nil, workerClients{}, err
	}
	if cmd.SessionId != session {
		return "", nil, workerClients{}, api.Errorf(api.CodeNotFound, "session %s has no command %s", session, c.Command).
			WithSuggestion(ownerSuggestion(cmd))
	}
	return session, cmd, w, nil
}

type stopCmd struct {
	ownCommand
	byHandFlags
}

func (c *stopCmd) Exec(ctx context.Context, d deps) (any, error) {
	session, cmd, w, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	if !api.Live(cmd.State) {
		// It has ended: as it ended, as stopping it would say, even once
		// its worker has forgotten it.
		return cmd, nil
	}
	callCtx, cancel, client := w.interventionClient(ctx, c.Diagnose)
	defer cancel()
	return client.StopCommand(callCtx, &pb.StopCommandRequest{
		Id:        c.Command,
		Comment:   c.Comment,
		Diagnose:  c.Diagnose,
		SessionId: session,
	})
}

type pauseCmd struct {
	ownCommand
	byHandFlags
}

// Exec pauses a command by hand: it stays paused, whoever waits on it, until
// hotbed resume.
func (c *pauseCmd) Exec(ctx context.Context, d deps) (any, error) {
	session, _, w, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	callCtx, cancel, client := w.interventionClient(ctx, c.Diagnose)
	defer cancel()
	return client.PauseCommand(callCtx, &pb.PauseCommandRequest{
		Id:        c.Command,
		Comment:   c.Comment,
		Diagnose:  c.Diagnose,
		SessionId: session,
	})
}

type resumeCmd struct {
	ownCommand
	Comment string `short:"m" help:"Why, for the command's record."`
}

func (c *resumeCmd) Exec(ctx context.Context, d deps) (any, error) {
	session, _, w, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	return w.calls.ResumeCommand(ctx, &pb.ResumeCommandRequest{
		Id:        c.Command,
		Comment:   c.Comment,
		SessionId: session,
	})
}

type startCmd struct {
	ownCommand
	Comment string `short:"m" help:"Why, for the command's record."`
}

// Exec starts a queued command now, past what holds work on its node.
func (c *startCmd) Exec(ctx context.Context, d deps) (any, error) {
	session, _, w, err := c.locate(ctx, d)
	if err != nil {
		return nil, err
	}
	return w.calls.StartCommand(ctx, &pb.StartCommandRequest{
		Id:        c.Command,
		Comment:   c.Comment,
		SessionId: session,
	})
}
