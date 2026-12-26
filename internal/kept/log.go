package kept

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"sync"

	"github.com/semistrict/hotbed/internal/cmdlog"
)

// Log is the kept log of one run, as the worker writes it (format.go). It is
// kept to a limit, as the run's own log is, by dropping bytes from its
// middle.
type Log struct {
	path  string
	limit cmdlog.Limit

	mu     sync.Mutex
	f      *os.File
	tw     *cmdlog.TimestampWriter
	size   int64
	last   int32 // the highest number given out
	opened map[string]int32
	// next is how much of each command's output the log has taken; one it
	// does not know (its worker restarted) goes on from where its next
	// piece says.
	next  map[int32]int64
	ended map[int32]bool
	// partial is the command whose line the log ends in, unended: 0 for
	// none, -1 for one it cannot tell (its worker restarted).
	partial   int32
	compacted int64
	closed    bool
}

// ErrClosed is what a Log no longer written to answers.
var ErrClosed = errors.New("the run has ended")

// wrongError is what a Log says of what it was never sent rightly, however
// often it is sent.
type wrongError struct{ msg string }

func (e *wrongError) Error() string { return e.msg }

// NewLog is the kept log at path, which starts as its first command does, or
// goes on where it was, last having been the highest number given out: its
// run's record has that before hotbed-keep does (Handler.Started).
func NewLog(path string, limit cmdlog.Limit, last int32) *Log {
	return &Log{path: path, limit: limit, last: last,
		opened: map[string]int32{}, next: map[int32]int64{}, ended: map[int32]bool{}}
}

// open opens the log's file. Call with l.mu held.
func (l *Log) open() error {
	if l.closed {
		return ErrClosed
	}
	if l.f != nil {
		return nil
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if err := l.resume(f); err != nil {
		f.Close()
		return err
	}
	l.f, l.tw = f, cmdlog.NewTimestampWriter(l.path, f)
	return nil
}

// resume reads where a log written before stands: its size, and whose line
// it ends in, unended.
func (l *Log) resume(f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	l.size = st.Size()
	if l.size == 0 {
		return nil
	}
	buf := make([]byte, min(l.size, 256<<10))
	if _, err := f.ReadAt(buf, l.size-int64(len(buf))); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	at := bytes.LastIndexByte(buf, '\n') + 1
	if at == len(buf) {
		return nil
	}
	l.partial = -1
	if at > 0 || int64(len(buf)) == l.size {
		if n, kind, _, _ := parseMark(buf[at:]); kind == markLine {
			l.partial = n
		}
	}
	return nil
}

// Start starts keeping command, and gives it its number. id is the caller's
// own for this start: asked again, it answers the same.
func (l *Log) Start(id, command string) (n int32, again bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n, ok := l.opened[id]; ok {
		return n, true, nil
	}
	if err := l.open(); err != nil {
		return 0, false, err
	}
	n = l.last + 1
	if err := l.write(n, note(n, markStart, Label(command)), false, false); err != nil {
		return 0, false, err
	}
	l.last, l.opened[id], l.next[n] = n, n, 0
	return n, false, nil
}

// Append adds p, the bytes of command n's output from its byte off on. What
// it has of them already it does not add again.
func (l *Log) Append(n int32, off int64, p []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.known(n); err != nil {
		return err
	}
	if next, ok := l.next[n]; ok {
		if off > next {
			return &wrongError{fmt.Sprintf("kept command %d is at byte %d, not %d", n, next, off)}
		}
		if off+int64(len(p)) <= next {
			return nil
		}
		p = p[next-off:]
		off = next
	}
	if err := l.open(); err != nil {
		return err
	}
	if len(p) > 0 {
		// Marks and all, in one write: what comes with it has one time.
		out := make([]byte, 0, len(p)+len(p)/16+maxMark+1)
		goesOn := l.partial == n
		for line := range bytes.Lines(p) {
			if !goesOn || len(out) > 0 {
				out = append(out, mark(n, markLine)...)
			}
			out = append(out, line...)
		}
		if err := l.write(n, out, goesOn, p[len(p)-1] != '\n'); err != nil {
			return err
		}
	}
	l.next[n] = off + int64(len(p))
	return nil
}

// End notes that command n ended, with code, or without one for a pipe, and
// why the rest of what it wrote is not here (lost, empty when it all is). It
// says whether it had been told already.
func (l *Log) End(n int32, code *int32, lost string) (again bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.known(n); err != nil {
		return false, err
	}
	if l.ended[n] {
		return true, nil
	}
	if err := l.open(); err != nil {
		return false, err
	}
	how := endedPipe
	if code != nil {
		how = exitedPrefix + strconv.Itoa(int(*code))
	}
	b := note(n, markEnd, how)
	if lost != "" {
		b = append(note(n, markLost, lost), b...)
	}
	if err := l.write(n, b, false, false); err != nil {
		return false, err
	}
	l.ended[n] = true
	return false, nil
}

// known says whether n is a number this log gave out. Call with l.mu held.
func (l *Log) known(n int32) error {
	if l.closed {
		return ErrClosed
	}
	if err := l.open(); err != nil {
		return err
	}
	if n <= 0 || n > l.last {
		return &wrongError{fmt.Sprintf("no kept command %d: %d started", n, l.last)}
	}
	return nil
}

// note is a line of command n's of kind, a word on it.
func note(n int32, kind byte, text string) []byte {
	return append(append(mark(n, kind), text...), '\n')
}

// write adds b, command by's: whole lines, marks and all, but for a first
// one that goes on with the line the log ends in (goesOn), and a last one
// that is partial. A line the log ends in that b does not go on with is cut
// short there, and said to be. A write that fails leaves the log as it was,
// for its caller to try again. Call with l.mu held.
func (l *Log) write(by int32, b []byte, goesOn, partial bool) error {
	switch {
	case l.partial == 0 || goesOn:
	case l.partial < 0:
		b = append([]byte{'\n'}, b...)
	default:
		b = append(append([]byte{'\n'}, note(l.partial, markCut, cutNote)...), b...)
	}
	n, err := l.tw.Write(b)
	if err != nil {
		if n > 0 {
			err = errors.Join(err, l.f.Truncate(l.size), l.tw.Close())
			l.tw = cmdlog.NewTimestampWriter(l.path, l.f)
		}
		return err
	}
	l.size += int64(n)
	if l.partial = 0; partial {
		l.partial = by
	}
	if l.size-l.compacted >= compactEvery {
		l.compacted = l.size
		if _, err := cmdlog.Compact(l.path, l.limit); err != nil {
			slog.Error("compact kept log", "path", l.path, "err", err)
		}
	}
	return nil
}

// compactEvery is how much a log grows between looks at its limit.
const compactEvery = 1 << 20

// Size is how many bytes the log has been given, marks included, once it has
// been written to.
func (l *Log) Size() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.size
}

// Close ends the log: its run has.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.f == nil {
		return nil
	}
	err := errors.Join(l.tw.Close(), l.f.Close())
	l.f, l.tw = nil, nil
	return err
}
