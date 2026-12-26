package kept

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Log is the kept log of one run, as the worker writes it (format.go). It is
// kept to a limit, as the run's own log is, by dropping bytes from its
// middle.
type Log struct {
	path  string
	limit cmdlog.Limit

	mu sync.Mutex
	f  *os.File
	tw *cmdlog.TimestampWriter
	// size is the log's: until it is opened here, as it was noted before.
	size int64
	last int32 // the highest number given out
	// open are the commands that have not ended, by number: any other
	// number given out has.
	open map[int32]*writer
	// partial is the command whose line the log ends in, unended: 0 for
	// none, -1 for one it cannot tell (its worker restarted).
	partial   int32
	compacted int64
	closed    bool
}

// A writer is a command that the log is being sent the output of.
type writer struct {
	id string // its caller's own, for its start
	// next is how much of its output the log has taken: -1 when it cannot
	// tell, its worker having died, and the next piece says.
	next int64
}

// ErrClosed is what a Log no longer written to answers.
var ErrClosed = errors.New("the run has ended")

const (
	// MaxID bounds a caller's start id (hotbed-keep uses a 26-byte rand.Text()).
	MaxID = 128
	// MaxOpen bounds concurrently unended kept commands per run so a guest
	// cannot grow KeptState.Open unboundedly (#20141).
	MaxOpen = 128
)

func validID(id string) error {
	if id == "" {
		return &wrongError{"id: want one of the caller's own"}
	}
	if len(id) > MaxID {
		return &wrongError{fmt.Sprintf("id: too long (%d bytes, max %d)", len(id), MaxID)}
	}
	if !utf8.ValidString(id) {
		return &wrongError{"id: must be valid UTF-8"}
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x20 || id[i] == 0x7f {
			return &wrongError{"id: must not contain control characters"}
		}
	}
	return nil
}

// wrongError is what a Log says of what it was never sent rightly, however
// often it is sent.
type wrongError struct{ msg string }

func (e *wrongError) Error() string { return e.msg }

// NewLog is the kept log at path, which starts as its first command does, or
// goes on where it was: last is the highest number given out, and was how it
// stood, as its run's record has them.
func NewLog(path string, limit cmdlog.Limit, last int32, was *pb.KeptState) *Log {
	l := &Log{path: path, limit: limit, last: last, open: map[int32]*writer{}, size: was.GetLogSize()}
	for _, w := range was.GetOpen() {
		l.open[w.Number] = &writer{id: w.Id, next: w.Next}
	}
	return l
}

// openFile opens the log's file. Call with l.mu held.
func (l *Log) openFile() error {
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

// resume reads where a log written before stands: its size, whether what is
// known of how much it has taken is of this size, and whose line it ends in,
// unended.
func (l *Log) resume(f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() != l.size {
		// Written to since that was noted, by a worker that died.
		for _, w := range l.open {
			w.next = -1
		}
	}
	l.size = st.Size()
	dropped, err := cmdlog.ReadDropped(l.path)
	if err != nil {
		return err
	}
	at, err := lastLine(f, dropped.To, l.size)
	if err != nil || at == l.size {
		return err
	}
	l.partial = -1
	start := make([]byte, min(maxMark, l.size-at))
	if _, err := f.ReadAt(start, at); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if n, kind, _, _ := parseMark(start); kind == markLine {
		l.partial = n
	}
	return nil
}

// lastLine is where the last line starts of what f has from from to size:
// from when it is all one line, size when it ends in a newline.
func lastLine(f io.ReaderAt, from, size int64) (int64, error) {
	buf := make([]byte, 256<<10)
	for end := size; end > from; {
		b := buf[:min(int64(len(buf)), end-from)]
		if _, err := f.ReadAt(b, end-int64(len(b))); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		end -= int64(len(b))
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			return end + int64(i) + 1, nil
		}
	}
	return from, nil
}

// State is how the log stands, for the worker that goes on with it.
func (l *Log) State() *pb.KeptState {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := &pb.KeptState{LogSize: l.size}
	for _, n := range slices.Sorted(maps.Keys(l.open)) {
		st.Open = append(st.Open, &pb.KeptWriter{Number: n, Id: l.open[n].id, Next: l.open[n].next})
	}
	return st
}

// Start starts keeping command, and gives it its number. id is the caller's
// own for this start: asked again, it answers the same.
func (l *Log) Start(id, command string) (n int32, again bool, err error) {
	if err := validID(id); err != nil {
		return 0, false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for n, w := range l.open {
		if w.id == id {
			return n, true, nil
		}
	}
	if len(l.open) >= MaxOpen {
		return 0, false, &wrongError{fmt.Sprintf("too many open kept commands (%d, max %d)", len(l.open), MaxOpen)}
	}
	if l.last == math.MaxInt32 {
		return 0, false, &wrongError{"kept command number overflow"}
	}
	if err := l.openFile(); err != nil {
		return 0, false, err
	}
	n = l.last + 1
	if err := l.write(n, note(n, markStart, Label(command)), false, false); err != nil {
		return 0, false, err
	}
	l.last, l.open[n] = n, &writer{id: id}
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
	w := l.open[n]
	if w == nil {
		return &wrongError{fmt.Sprintf("kept command %d has ended", n)}
	}
	if w.next >= 0 {
		if off > w.next {
			return &wrongError{fmt.Sprintf("kept command %d is at byte %d, not %d", n, w.next, off)}
		}
		if off+int64(len(p)) <= w.next {
			return nil
		}
		p = p[w.next-off:]
		off = w.next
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
	w.next = off + int64(len(p))
	return nil
}

// An End is how a kept command ended.
type End struct {
	Code *int32 // its exit status, nil for a pipe
	// CutOff says that what read its output had enough and left, and that it
	// ended of that (SIGPIPE), as it was to: it did not fail.
	CutOff bool
	// Lost is why the rest of what it wrote is not kept, empty when all of it
	// is.
	Lost string
}

// Failed says whether the command did.
func (e End) Failed() bool { return e.Code != nil && *e.Code != 0 && !e.CutOff }

// End notes how command n ended, and says whether it had been told already.
func (l *Log) End(n int32, end End) (again bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.known(n); err != nil {
		return false, err
	}
	if l.open[n] == nil {
		return true, nil
	}
	how := endedPipe
	if end.Code != nil {
		how = exitedPrefix + strconv.Itoa(int(*end.Code))
	}
	b := note(n, markEnd, how)
	if end.Lost != "" {
		b = append(note(n, markLost, end.Lost), b...)
	}
	if err := l.write(n, b, false, false); err != nil {
		return false, err
	}
	delete(l.open, n)
	return false, nil
}

// known opens the log, and says whether n is a number it gave out. Call with
// l.mu held.
func (l *Log) known(n int32) error {
	if err := l.openFile(); err != nil {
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

// Size is how many bytes the log has been given, marks included.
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
