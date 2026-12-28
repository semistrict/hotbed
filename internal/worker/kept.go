package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/kept"
)

// A run's script can pipe each of its commands through a filter of its own,
// and what a filter drops never reaches the run's log. hotbed-keep, put
// before a command there, sends all of it here instead, to the run's kept
// log (internal/kept), beside its own.

// CapOutputKeep is the capability of a worker whose workspaces have
// hotbed-keep and whose queries read what it kept: one without it would
// ignore a query's kept and answer with the run's own output.
const CapOutputKeep = "output-keep"

// maxKeptNamed is how many kept commands a run's record names, of those that
// failed, have not ended, or are not kept whole: all of them are in the kept
// log.
const maxKeptNamed = 20

// registerKept has c's endpoint take what hotbed-keep sends. Call with e.mu
// held.
func (e *Engine) registerKept(c *command) {
	if !api.Live(c.cmd().State) {
		return
	}
	path, err := e.logPath(c.cmd().Id)
	if err != nil {
		return // no id a log could have
	}
	if c.kept == nil {
		c.kept = kept.NewLog(cmdlog.KeptPath(path), e.cfg.LogLimit, c.cmd().GetKept().GetCount(), c.rec.KeptState)
	}
	e.progress.Mount(c.rec.ProgressToken, "kept", &kept.Handler{
		Log:     c.kept,
		Started: func(n int32, id, command string) error { return e.keptStarted(c, n, id, command) },
		Ended:   func(n int32, end kept.End) error { return e.keptEnded(c, n, end) },
		Admit:   func() (func(), error) { return e.admitKept(c) },
	})
}

// keptStarted records on c that hotbed-keep, which calls itself id, keeps
// command, its nth.
func (e *Engine) keptStarted(c *command, n int32, id, command string) error {
	return e.updateKept(c, func(k *pb.KeptOutput, st *pb.KeptState) bool {
		if keptWriter(st, n) >= 0 {
			return false
		}
		st.Open = append(st.Open, &pb.KeptWriter{Number: n, Id: id})
		k.Count = max(k.Count, n)
		k.Commands = append(k.Commands, &pb.KeptCommand{Number: n, Command: command})
		if over := len(k.Commands) - maxKeptNamed; over > 0 {
			k.Commands = slices.Delete(k.Commands, 0, over)
		}
		return true
	})
}

// keptEnded records on c how its nth kept command ended. One that is kept
// whole and did not fail need not be named any more.
func (e *Engine) keptEnded(c *command, n int32, end kept.End) error {
	return e.updateKept(c, func(k *pb.KeptOutput, st *pb.KeptState) bool {
		open := keptWriter(st, n)
		if open < 0 {
			return false
		}
		st.Open = slices.Delete(st.Open, open, open+1)
		if end.Failed() {
			k.Failed++
		}
		if end.Lost != "" {
			k.Incomplete++
		}
		i := slices.IndexFunc(k.Commands, func(kc *pb.KeptCommand) bool { return kc.Number == n })
		switch {
		case i < 0:
		case end.Failed() || end.Lost != "":
			kc := k.Commands[i]
			kc.ExitCode, kc.Lost, kc.Ended = end.Code, end.Lost, true
		default:
			k.Commands = slices.Delete(k.Commands, i, i+1)
		}
		return true
	})
}

// keptWriter is where in st the kept command n is, not having ended: -1 when
// it has.
func keptWriter(st *pb.KeptState, n int32) int {
	return slices.IndexFunc(st.Open, func(w *pb.KeptWriter) bool { return w.Number == n })
}

// updateKept changes what c's record says it kept, unless update finds that it
// says so already, and saves it. It fails when it cannot, leaving the record as
// it was: hotbed-keep is answered only once this holds, so a worker that dies
// gives no number out twice, nor forgets a failure. The controller is told of
// many such changes at a time.
func (e *Engine) updateKept(c *command, update func(*pb.KeptOutput, *pb.KeptState) (changed bool)) error {
	size := c.kept.Size()
	e.mu.Lock()
	defer e.mu.Unlock()
	cmd := c.cmd()
	if e.commands[cmd.Id] != c || !api.Live(cmd.State) {
		return kept.ErrClosed
	}
	k, st := cmp.Or(clone(cmd.Kept), &pb.KeptOutput{}), cmp.Or(clone(c.rec.KeptState), &pb.KeptState{})
	if !update(k, st) {
		return nil
	}
	k.Bytes, k.Unended = max(k.Bytes, size), int32(len(st.Open))
	wasKept, wasState := cmd.Kept, c.rec.KeptState
	cmd.Kept, c.rec.KeptState = k, st
	if err := e.db.keepCommand(cmd.Id, c.rec); err != nil {
		cmd.Kept, c.rec.KeptState = wasKept, wasState
		return fmt.Errorf("save what the run kept: %w", err)
	}
	e.saveProgressLocked(c)
	return nil
}

// noteKept notes on c's record how its kept log stands, for the worker that
// goes on with it, once no request is let in any more (waitKept), and says
// whether it has one. Call with e.mu held.
func (c *command) noteKept() bool {
	if c.kept == nil || c.cmd().Kept == nil || !api.Live(c.cmd().State) {
		return false
	}
	c.rec.KeptState = c.kept.State()
	return true
}

// closeKept ends c's kept log with c: what still runs of it is told so. Call
// with e.mu held.
func (c *command) closeKept() {
	if c.kept == nil {
		return
	}
	if k := c.cmd().Kept; k != nil {
		k.Bytes = max(k.Bytes, c.kept.Size())
	}
	if err := c.kept.Close(); err != nil {
		slog.Error("close kept log", "command", c.cmd().Id, "err", err)
	}
}

// admitKept lets a request of c's hotbed-keep in AFTER its body has been read,
// returning what to call once it is done with, or refuses it for now: it will
// come again, to the worker that has the run then. Counting e.transfers here
// instead of before body read prevents a slow guest POST from holding off
// worker restarts indefinitely (#20140), while still letting an admitted write
// and its HTTP answer finish before re-exec.
func (e *Engine) admitKept(c *command) (done func(), err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	w := e.workspaces[c.cmd().WorkspaceId]
	switch {
	case e.closing || e.restarting || e.drainingTransfers:
		return nil, errWorkerStopping
	case e.commands[c.cmd().Id] != c, w != nil && w.migrationFrozen:
		return nil, errors.New("the run is moving to another worker")
	}
	c.keeping++
	e.transfers++
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.transfers--
		if c.keeping--; c.keeping == 0 {
			e.notify()
		}
	}, nil
}

// waitKept waits for the requests let in (admitKept) of the commands in
// workspace wsID, "" for all. Call with e.mu held, which it lets go of
// meanwhile, once no more are let in.
func (e *Engine) waitKept(ctx context.Context, wsID string) error {
	for {
		under := false
		for _, c := range e.commands {
			under = under || c.keeping > 0 && (wsID == "" || c.cmd().WorkspaceId == wsID)
		}
		if !under {
			return nil
		}
		updated := e.updated
		e.mu.Unlock()
		select {
		case <-updated:
		case <-ctx.Done():
		}
		e.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

const (
	// keptPart bounds what of a kept log one ReadKeptLog carries, and
	// keptPartChunks in how many chunks: well within what a tunnel takes.
	keptPart       = 4 << 20
	keptPartChunks = 1 << 14
)

// ReadKeptLog reads part of the kept log of a command that is moving from
// this worker with its workspace. Frozen, the log is complete.
func (e *Engine) ReadKeptLog(req *pb.ReadKeptLogRequest) (*pb.ReadKeptLogResponse, error) {
	path, err := e.logPath(req.CommandId)
	if err != nil {
		return nil, err
	}
	path = cmdlog.KeptPath(path)
	e.mu.Lock()
	c := e.commands[req.CommandId]
	if c == nil {
		e.mu.Unlock()
		return nil, notFound("command", req.CommandId)
	}
	w := e.workspaces[c.cmd().WorkspaceId]
	if w == nil || !w.migrating {
		e.mu.Unlock()
		return nil, api.Errorf(api.CodeConflict, "command %s is not moving to another worker", req.CommandId)
	}
	w.migratingSince = e.now() // the move goes on (reapStaleMigrations)
	complete := w.migrationFrozen && w.migrationOps == 0
	e.mu.Unlock()

	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &pb.ReadKeptLogResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	idx, err := cmdlog.ReadTimestampsFrom(path, req.Offset)
	if err != nil {
		return nil, err
	}
	chunks, _, err := cmdlog.ReadChunks(f, path, req.Offset, make([]byte, keptPart), keptPartChunks, idx, complete)
	if err != nil {
		return nil, err
	}
	return &pb.ReadKeptLogResponse{Chunks: chunks, Size: st.Size()}, nil
}

// WriteKeptLog adds to the copy here of the kept log of a command that is
// moving to this worker, before it is imported with its workspace.
func (e *Engine) WriteKeptLog(req *pb.WriteKeptLogRequest) (*pb.WriteKeptLogResponse, error) {
	path, err := e.logPath(req.CommandId)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	_, here := e.commands[req.CommandId]
	e.mu.Unlock()
	if here {
		// Its workspace was imported with the whole of it, and the move is
		// gone through again as the controller never heard so.
		return &pb.WriteKeptLogResponse{}, nil
	}
	if err := cmdlog.AppendChunks(cmdlog.KeptPath(path), req.Chunks); err != nil {
		return nil, fmt.Errorf("copy command %s's kept log: %w", req.CommandId, err)
	}
	return &pb.WriteKeptLogResponse{}, nil
}

// keptLogSize is the size of the kept log beside the log at path, 0 for none.
func keptLogSize(path string) (int64, error) {
	st, err := os.Stat(cmdlog.KeptPath(path))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// keptQuery is which of a run's kept commands req asks for.
func keptQuery(req *pb.QueryOutputRequest) (n int32, err error) {
	n, ok := kept.ParseWhich(req.Kept)
	switch {
	case !ok:
		return 0, api.Errorf(api.CodeInvalidArgs, "--kept %q: want \"all\", or a kept command's number, from 1", req.Kept)
	case req.SinceSync:
		return 0, api.Errorf(api.CodeInvalidArgs, "--since-sync is of the run's own output, not of what it kept").
			WithSuggestion("read on from a line of it with --after")
	}
	return n, nil
}

// errNotKept is what a query of what a run did not keep says: nothing at all
// (kept 0), or no command of that number.
func errNotKept(id string, n, count int32) error {
	if count > 0 && n > 0 {
		return api.Errorf(api.CodeNotFound, "command %s kept the output of %d commands: there is no number %d", id, count, n).
			WithSuggestion(fmt.Sprintf("see which: hotbed output %s --kept all --grep '^[0-9]+[$=]'", id))
	}
	return api.Errorf(api.CodeNotFound, "command %s kept no output of the commands inside it", id).
		WithSuggestion(fmt.Sprintf("read its own output: hotbed output %s; to keep all of a command that a pipe filters, put hotbed-keep before it in the script", id))
}
