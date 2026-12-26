package kept

import (
	"bytes"
	"strconv"
	"strings"
	"unicode"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/outq"
)

// A run's kept log holds what every command it kept wrote, each line marked
// with the command's number, so commands that write at the same time stay
// apart and the log reads alone:
//
//	1$ perf record -q -a -- ./bench.sh
//	1| image round 1 FAILED
//	1= exited 1
//
// The mark is at the start of every line, so no output can pass for one. A
// line that ends in the log before the command ended it, as another command's
// comes in between or as the command ends, is followed by one that says so,
// written with it; the command's next line, if any, goes on with it:
//
//	1| test flush ...
//	1~ no newline
//	2| listening
//	1|  ok
//
// A command whose output could not all be kept says so before its end:
//
//	3| flushing
//	3! the worker did not take it for 5m0s: 503 Service Unavailable
//	3= exited 0
//
// cf-controller/src/kept-output.ts reads the same format.
const (
	markStart = '$' // the command, as it starts
	markLine  = '|' // a line it wrote
	markCut   = '~' // the line before has no newline
	markLost  = '!' // why the rest of what it wrote is not here
	markEnd   = '=' // how it ended
)

const cutNote = "no newline"

// lostMarker is what a reader of a command's output gets in place of the
// rest of it, which was not kept for the reason why.
func lostMarker(why string) string {
	return "[hotbed: the rest of its output was not kept: " + why + "]"
}

// maxLabel bounds a kept command as its start line, and what lists it, name it.
const maxLabel = 300

// endedPipe is how a pipe hotbed-keep read ended: whose exit status it was
// is the shell's to know.
const endedPipe = "ended"

const exitedPrefix = "exited "

// Label is a command as a kept log names it: on one line, and not too long.
func Label(command string) string {
	s := strings.Join(strings.FieldsFunc(command, func(r rune) bool { return unicode.IsControl(r) || r == ' ' }), " ")
	if r := []rune(strings.ToValidUTF8(s, "�")); len(r) > maxLabel {
		return string(r[:maxLabel-1]) + "…"
	}
	return strings.ToValidUTF8(s, "�")
}

// mark is what starts command n's line of kind.
func mark(n int32, kind byte) []byte {
	return append(strconv.AppendInt(nil, int64(n), 10), kind, ' ')
}

// maxMark is the longest a mark can be: ten digits, its kind and a space.
const maxMark = 12

// parseMark reads the mark at the start of b: whose line it starts, of what
// kind, and how long the mark is. more says b is too short to tell, but a
// mark so far; a line without one (n 0) is what is left of a line whose start
// was dropped.
func parseMark(b []byte) (n int32, kind byte, length int, more bool) {
	i := 0
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		i++
	}
	switch {
	case i > maxMark-2:
		return 0, 0, 0, false
	case i == len(b):
		return 0, 0, 0, true
	case i == 0 || !strings.ContainsRune("$|~!=", rune(b[i])):
		return 0, 0, 0, false
	case i+1 == len(b):
		return 0, 0, 0, true
	case b[i+1] != ' ':
		return 0, 0, 0, false
	}
	v, err := strconv.ParseInt(string(b[:i]), 10, 32)
	if err != nil || v == 0 {
		return 0, 0, 0, false
	}
	return int32(v), b[i], i + 2, false
}

// Selector reads one kept command's output out of a kept log fed to it in
// order: what the command wrote, without the marks.
type Selector struct {
	n    int32
	info *pb.KeptCommand

	state selecting
	// pending is the start of a line, until its mark can be told.
	pending []byte
	// note is the rest of the command's line of another kind, until it ends.
	note []byte
	kind byte
	// gap is the marker of bytes dropped since the command's last line: shown
	// once it is known they may have been its own.
	gap []byte
	// open says the last line passed out has no newline yet. Of one the log
	// ends, held says the newline is still to be passed out, at heldAt: the
	// command's own, unless the log's next line says it was cut.
	open   bool
	held   bool
	heldAt int64
	// ended says it saw the command's end.
	ended bool
	bytes int64
}

type selecting int

const (
	atMark   selecting = iota // at the start of a line
	passing                   // in a line the command wrote
	noting                    // in another line of its own, for its note
	skipping                  // in a line of no concern
)

// NewSelector selects what command n wrote.
func NewSelector(n int32) *Selector { return &Selector{n: n} }

// Out takes a piece of what a command wrote, received at ts (0 for unknown).
// It must not keep the piece.
type Out func(piece []byte, ts int64) error

var newline = []byte{'\n'}

// Write feeds chunk, received at ts, passing out what it holds of the
// command's output.
func (s *Selector) Write(chunk []byte, ts int64, out Out) error {
	for len(chunk) > 0 {
		if s.state == atMark {
			take := min(len(chunk), maxMark-len(s.pending))
			s.pending = append(s.pending, chunk[:take]...)
			n, kind, length, more := parseMark(s.pending)
			if more {
				return nil // all of chunk, which a whole mark would not be
			}
			// What the mark did not use is still to be read, but for what
			// earlier chunks held of it: a mark so far.
			held := len(s.pending) - take
			chunk = chunk[max(0, length-held):]
			s.pending = s.pending[:0]
			if err := s.begin(n, kind, out); err != nil {
				return err
			}
		}
		line, ended := chunk, false
		if i := bytes.IndexByte(chunk, '\n'); i >= 0 {
			line, ended = chunk[:i], true
		}
		chunk = chunk[len(line):]
		if ended {
			chunk = chunk[1:]
		}
		switch s.state {
		case passing:
			if len(line) > 0 {
				if err := s.pass(line, ts, out); err != nil {
					return err
				}
			}
			s.open, s.held, s.heldAt = true, ended, ts
		case noting:
			s.note = append(s.note, line[:min(len(line), max(0, 8*maxLabel-len(s.note)))]...)
		}
		if ended {
			if err := s.endLine(out); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Selector) pass(b []byte, ts int64, out Out) error {
	s.bytes += int64(len(b))
	return out(b, ts)
}

// begin starts a line of command n's, of kind (0 for one with no mark).
func (s *Selector) begin(n int32, kind byte, out Out) error {
	if n == s.n && kind == markCut {
		s.held = false // the log's newline, not the command's
	}
	if err := s.Settle(out); err != nil {
		return err
	}
	if n != s.n || kind == markCut {
		s.state = skipping
		return nil
	}
	if s.info == nil {
		s.info = &pb.KeptCommand{Number: s.n}
	}
	if kind == markLine {
		s.state = passing
	} else {
		s.state, s.kind, s.note = noting, kind, s.note[:0]
	}
	if kind == markStart {
		s.gap = nil // dropped before it began
	}
	return s.passGap(out)
}

// Settle passes out what waits for the log's next line, there being none:
// where the log ends for now, so does the line it ends in.
func (s *Selector) Settle(out Out) error {
	if !s.held {
		return nil
	}
	s.held, s.open = false, false
	return s.pass(newline, s.heldAt, out)
}

func (s *Selector) endLine(out Out) error {
	was := s.state
	s.state = atMark
	if was != noting {
		return nil
	}
	switch text := string(s.note); s.kind {
	case markStart:
		s.info.Command = text
	case markLost:
		s.info.Lost = text
		s.gap = []byte(lostMarker(text))
		return s.passGap(out)
	case markEnd:
		s.ended = true
		if code, ok := strings.CutPrefix(text, exitedPrefix); ok {
			if v, err := strconv.ParseInt(code, 10, 32); err == nil {
				c := int32(v)
				s.info.ExitCode = &c
			}
		}
	}
	return nil
}

// Dropped notes that marker stands in the log for bytes it dropped, which
// may have been the command's: the next line may lack its start.
func (s *Selector) Dropped(marker []byte) {
	s.pending = s.pending[:0]
	if !s.ended {
		s.gap = append(s.gap[:0], bytes.TrimSpace(marker)...)
	}
	s.state = skipping
}

// passGap passes out the marker of bytes that are not here, if any are not,
// on a line of its own.
func (s *Selector) passGap(out Out) error {
	if len(s.gap) == 0 {
		return nil
	}
	gap := append(s.gap, '\n')
	if s.open {
		gap = append([]byte{'\n'}, gap...)
	}
	s.gap, s.open = nil, false
	return out(gap, 0)
}

// Close ends the log, passing out the marker of bytes dropped at its end
// that may have been the command's.
func (s *Selector) Close(out Out) error {
	if err := s.Settle(out); err != nil {
		return err
	}
	if s.info == nil || s.ended {
		return nil
	}
	return s.passGap(out)
}

// Command is the command as the log so far names it: nil when it holds none
// of that number.
func (s *Selector) Command() *pb.KeptCommand { return s.info }

// Bytes is how much of what the command wrote the log so far holds.
func (s *Selector) Bytes() int64 { return s.bytes }

// All is the number that asks for everything a run kept, as its log has it.
const All = 0

// ParseWhich reads which of a run's kept commands a query asks for: "all"
// (All), or one's number.
func ParseWhich(which string) (n int32, ok bool) {
	if which == "all" {
		return All, true
	}
	v, err := strconv.ParseUint(which, 10, 31)
	if err != nil || v == 0 {
		return 0, false
	}
	return int32(v), true
}

// LogSource reads a log from its start, saying of each chunk whether it is a
// marker standing for bytes the log dropped.
type LogSource func(fn func(off int64, chunk []byte, ts int64, dropped bool) error) error

// Source is src as command n's output alone, read through s. The offsets it
// gives are the command's own output's, not the log's.
func (s *Selector) Source(src LogSource) outq.TimedSource {
	return func(fn func(off int64, chunk []byte, ts int64) error) error {
		var off int64
		pass := func(b []byte, ts int64) error {
			at := off
			off += int64(len(b))
			return fn(at, b, ts)
		}
		err := src(func(_ int64, chunk []byte, ts int64, dropped bool) error {
			if dropped {
				s.Dropped(chunk)
				return nil
			}
			return s.Write(chunk, ts, pass)
		})
		if err != nil {
			return err
		}
		return s.Close(pass)
	}
}
