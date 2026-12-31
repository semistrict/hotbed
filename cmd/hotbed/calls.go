package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Every hotbed command and MCP tool call a session makes is recorded
// (pb.SessionCall), so that how agents get on with hotbed can be measured:
// which commands they reach for, which they get wrong, and where their time
// goes. A call is noted in a file of its own on this machine as it starts and
// again as it ends, and a later call sends it to the controller. So recording
// never makes a caller wait, covers a call that never reached the controller
// (a usage error), and one that was killed: its file is no longer locked, as
// it is while the call goes on, and says nothing of an end.

const (
	// callsPerSend is how many calls one RecordCalls takes.
	callsPerSend = 200
	// keepUnsentCalls is how long a call is kept that no controller took: as
	// long as the controller would have kept it.
	keepUnsentCalls = 30 * 24 * time.Hour
	callFileSuffix  = ".jsonl"
)

// callRecord is the record of a call going on. A nil one records nothing.
type callRecord struct {
	call *pb.SessionCall
	dir  string
	file *os.File // nil until its session is known
}

// recordsItsCall says whether running cmd is a call to record. A service is
// none: it runs for days, and of hotbed mcp it is the tools' calls that are.
// A command line that names no command (nil) is one: its error is what counts.
func recordsItsCall(cmd command) bool {
	switch c := cmd.(type) {
	case *sandboxCmd:
		return false // service operations have no build session
	case *mcpCmd, *serveCmd, *daemonRunCmd:
		return false
	case *upgradeCmd:
		return c.Automatic == 0 // else hotbed's own doing (followController)
	}
	return true
}

// beginCall starts the record of a call made at started.
func beginCall(ctx context.Context, d deps, started time.Time, client pb.CallClient, command string, flags []string) *callRecord {
	if d.cache == "" || d.controller == nil {
		return nil // nowhere to note it, or nobody to tell: a test's client
	}
	dir, err := callsDir(d)
	if err != nil {
		return nil // this machine has no controller
	}
	r := &callRecord{dir: dir, call: &pb.SessionCall{
		Id: rand.Text(), Command: command, Flags: flags, Client: client, Build: d.build, StartedAt: started.UnixMilli(),
	}}
	r.inSession(callerSession(ctx, d))
	return r
}

// callerSession is the session a call is made in when it names none.
func callerSession(ctx context.Context, d deps) string {
	b, _, _ := sessionFlag{Session: d.getenv("HOTBED_SESSION")}.lookupBinding(ctx, d)
	return b.ID
}

// inSession says which session the call is of, once that is known, or known
// better: the one it named, or started.
func (r *callRecord) inSession(id string) {
	if r == nil || id == "" || id == r.call.SessionId {
		return
	}
	r.call.SessionId = id
	r.note()
}

// ran says which command the call ran in a workspace.
func (r *callRecord) ran(commandID string) {
	if r == nil {
		return
	}
	r.call.CommandId = commandID
	r.note()
}

// end records how the call ended: with exit code, err being why hotbed itself
// failed, if it did.
func (r *callRecord) end(ctx context.Context, code int, err error) {
	if r == nil {
		return
	}
	r.call.EndedAt = proto.Int64(time.Now().UnixMilli())
	r.call.ExitCode = int32(code)
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		r.call.Outcome = pb.CallOutcome_CALL_OUTCOME_INTERRUPTED
	case err != nil:
		e := toAPIError(err)
		r.call.Outcome, r.call.ErrorCode, r.call.Error = pb.CallOutcome_CALL_OUTCOME_ERROR, string(e.Code), e.Message
	case code != exitOK:
		r.call.Outcome = pb.CallOutcome_CALL_OUTCOME_COMMAND_FAILED
	default:
		r.call.Outcome = pb.CallOutcome_CALL_OUTCOME_OK
	}
	r.note()
	if r.file != nil {
		_ = syscall.Flock(int(r.file.Fd()), syscall.LOCK_UN)
		r.file.Close() // and so unlocked, to be sent
	}
}

// note appends the call as it now is to its file, making the file the first
// time. A call that cannot be noted goes unrecorded: what the caller asked for
// is not to fail for it.
func (r *callRecord) note() {
	if r.call.SessionId == "" {
		return
	}
	line, err := protojson.Marshal(r.call)
	if err != nil {
		return
	}
	if r.file == nil {
		if r.file, err = newCallFile(r.dir, r.call.Id); err != nil {
			return
		}
	}
	_, _ = r.file.Write(append(line, '\n'))
}

// newCallFile makes the file of call id. It gets its name only once locked:
// an unlocked one is of a call that is over.
func newCallFile(dir, id string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, id+".*")
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, id+callFileSuffix))
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

// callsDir is where calls wait to be sent to the controller this machine's
// commands call, as whoever HOTBED_TOKEN says: another's controller, or
// organization, does not have their sessions.
func callsDir(d deps) (string, error) {
	addr, err := d.controller()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(addr + "\n" + strings.TrimSpace(d.getenv("HOTBED_TOKEN"))))
	return filepath.Join(d.cache, "calls", hex.EncodeToString(sum[:8])), nil
}

// sendEarlierCalls sends the calls noted before command name's own beside it,
// which waits for them only if it is to show calls. What is not sent by the
// time the process exits is left for the next one. The returned stop function
// cancels and joins any background send before the command ends so in-process
// callers (tests) cannot leak a send goroutine into subsequent commands.
func sendEarlierCalls(ctx context.Context, d deps, addr, name string) (func(), error) {
	if strings.HasPrefix(name, "call ") {
		return func() {}, sendCalls(ctx, d, addr)
	}
	sendCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = sendCalls(sendCtx, d, addr)
	}()
	return func() {
		cancel()
		<-done
	}, nil
}

// sendCalls sends the controller at addr the calls noted on this machine that
// are over, and forgets those it took.
func sendCalls(ctx context.Context, d deps, addr string) error {
	dir, err := callsDir(d)
	if err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*"+callFileSuffix))
	if err != nil || len(files) == 0 {
		return err
	}
	cl, err := controllerClient{Controller: addr, Getenv: d.getenv}.clients(d.http)
	if err != nil {
		return err
	}
	for len(files) > 0 {
		n := min(len(files), callsPerSend)
		if err := sendCallFiles(ctx, cl, files[:n]); err != nil {
			return err
		}
		files = files[n:]
	}
	return nil
}

func sendCallFiles(ctx context.Context, cl clients, files []string) error {
	req := &pb.RecordCallsRequest{}
	var over []*os.File // locked until sent, so that no other process sends them too
	defer func() {
		for _, f := range over {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			f.Close()
		}
	}()
	for _, path := range files {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			continue // sent meanwhile
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			f.Close() // going on, or being sent
			continue
		}
		call := lastNoted(f)
		if call == nil || time.Since(time.UnixMilli(call.StartedAt)) > keepUnsentCalls {
			os.Remove(path)
			f.Close()
			continue
		}
		if call.EndedAt == nil {
			call.Outcome = pb.CallOutcome_CALL_OUTCOME_KILLED
		}
		over = append(over, f)
		req.Calls = append(req.Calls, call)
	}
	if len(req.Calls) == 0 {
		return nil
	}
	if _, err := cl.sessions.RecordCalls(ctx, req); err != nil {
		return api.FromConnect(err)
	}
	for _, f := range over {
		os.Remove(f.Name())
	}
	return nil
}

// lastNoted is the call as f last says it is, nil when f says nothing whole:
// its process was killed as it wrote the first line.
func lastNoted(f *os.File) *pb.SessionCall {
	var last *pb.SessionCall
	lines := bufio.NewReader(f)
	for {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			return last
		}
		call := &pb.SessionCall{}
		if (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(bytes.TrimSpace(line), call) != nil {
			return last
		}
		last = call
	}
}
