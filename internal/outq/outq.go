// Package outq answers questions about a command's output: the lines that
// match a pattern, with context; a range; its head or tail; what came after
// a line already read. It reads the output as its terminal shows it
// (settled: internal/settle) or as written (raw), numbers its lines from 1,
// and bounds every answer, saying what it left out and how to get it.
package outq

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/settle"
)

// Bounds on an answer.
const (
	DefaultMax = 200
	MaxMax     = 5000
	MaxContext = 50
	// MaxLineRunes is the longest line an answer shows whole.
	MaxLineRunes = 2000
)

// Query is what is asked of an output.
type Query struct {
	// Grep selects the lines it matches, with Context lines around each.
	Grep    *regexp.Regexp
	Context int
	// Exclude drops the lines it matches, as matches and as context.
	Exclude *regexp.Regexp
	// Head and Tail take the first or last N lines (or, with Grep, matches).
	Head, Tail int
	// From and To bound the lines by number (0 for no bound); After takes
	// only lines numbered past it; SinceOffset (>= 0) only the lines
	// written from that byte of the output on.
	From, To, After int64
	SinceOffset     int64
	// Raw reads lines as written, not settled.
	Raw bool
	// Cols is the terminal width for settled output auto-wrap (0 disables
	// wrapping, keeping non-TTY lines intact).
	Cols int
	// Max is the most lines an answer holds (0 for DefaultMax).
	Max int
}

// Answer is what a Query found.
type Answer struct {
	Lines []*pb.OutputLine
	Total int64 // lines in the output
	// Final is how many of its first lines can no longer change: past them
	// is the row the cursor is on (settled), or the line not yet ended
	// (raw), which a program still writing may yet redraw.
	Final   int64
	Matches int64 // lines in range that Grep matched
	// InRange is how many lines are in the range asked for, before Exclude
	// and Grep: what a filter that left none had to choose from.
	InRange int64
	Omitted string
}

// Source reads an output from the start, chunk by chunk, each with the byte
// offset it starts at, until fn returns an error or the output ends.
type Source func(fn func(off int64, chunk []byte) error) error

// TimedSource is Source with the unix-millisecond timestamp at which each chunk
// was received (0 when unknown).
type TimedSource func(fn func(off int64, chunk []byte, ts int64) error) error

func untimed(src Source) TimedSource {
	return func(fn func(off int64, chunk []byte, ts int64) error) error {
		return src(func(off int64, chunk []byte) error {
			return fn(off, chunk, 0)
		})
	}
}

// Check is q's own consistency: what it cannot ask together.
func (q *Query) Check() error {
	if q.Head > 0 && q.Tail > 0 {
		return fmt.Errorf("--head and --tail ask for both ends: take one")
	}
	if q.Head < 0 || q.Tail < 0 || q.Context < 0 || q.Max < 0 || q.From < 0 || q.To < 0 || q.After < 0 {
		return fmt.Errorf("counts and line numbers may not be negative")
	}
	if q.To > 0 && q.From > q.To {
		return fmt.Errorf("--from %d is past --to %d", q.From, q.To)
	}
	if q.Context > MaxContext {
		return fmt.Errorf("--context %d: at most %d", q.Context, MaxContext)
	}
	return nil
}

func (q *Query) max() int {
	switch {
	case q.Max == 0:
		return DefaultMax
	case q.Max > MaxMax:
		return MaxMax
	}
	return q.Max
}

// maxRawLine bounds a raw line held while it is read for non-grep queries.
// For --grep on raw output, maxRawGrepLine allows scanning much longer
// newline-less lines (such as raw progress redraws) so matches deep inside
// them are still found and surfaced via clipMatch.
const (
	maxRawLine     = 4 * settle.MaxCols
	maxRawGrepLine = 16 << 20
)

// lines reads src's lines, numbered from 1, calling fn with each, its received
// timestamp (unix ms, 0 when unknown), and the first line written at or after
// q.SinceOffset: 0 while the reader has not passed that offset (or q has none).
// It is known before any line from it on is read. final is how many lines can
// no longer change (Answer.Final).
func (q *Query) lines(src TimedSource, fn func(n int64, text string, ts int64, sinceLine int64)) (total, final int64, err error) {
	var n, sinceLine int64
	emit := func(text string, ts int64) {
		n++
		fn(n, text, ts, sinceLine)
	}
	if q.Raw {
		rawCap := maxRawLine
		if q.Grep != nil || q.Exclude != nil {
			// A pattern sees the line whole, however long: one cut would
			// miss what it looks for past the cut.
			rawCap = maxRawGrepLine
		}
		var partial []byte
		var lineTs int64
		err = src(func(off int64, chunk []byte, ts int64) error {
			if q.SinceOffset >= 0 && sinceLine == 0 && off+int64(len(chunk)) > q.SinceOffset {
				// The line the offset falls in, begun before it or not.
				before := max(0, q.SinceOffset-off)
				sinceLine = n + 1 + int64(bytes.Count(chunk[:before], []byte("\n")))
			}
			for {
				i := bytes.IndexByte(chunk, '\n')
				if i < 0 {
					if len(chunk) > 0 && ts > 0 {
						lineTs = ts
					}
					partial = append(partial, chunk[:min(len(chunk), max(0, rawCap-len(partial)))]...)
					return nil
				}
				if ts > 0 {
					lineTs = ts
				}
				if len(partial) == 0 {
					emit(toText(chunk[:min(i, rawCap)]), lineTs)
				} else {
					partial = append(partial, chunk[:min(i, max(0, rawCap-len(partial)))]...)
					emit(toText(partial), lineTs)
					partial = partial[:0]
				}
				lineTs = 0
				chunk = chunk[i+1:]
			}
		})
		final = n
		if len(partial) > 0 {
			emit(toText(partial), lineTs)
		}
		return n, final, err
	}
	sc := settle.NewTimedCols(q.Cols, emit)
	err = src(func(off int64, chunk []byte, ts int64) error {
		if q.SinceOffset >= 0 && sinceLine == 0 && off+int64(len(chunk)) > q.SinceOffset {
			before := max(0, q.SinceOffset-off)
			sc.WriteAt(chunk[:before], ts)
			// The row the cursor is on as the offset passes, and every
			// row after it.
			sinceLine = n + int64(sc.Row()) + 1
			chunk = chunk[before:]
		}
		sc.WriteAt(chunk, ts)
		return nil
	})
	final = n + int64(sc.Row())
	sc.Flush()
	return n, final, err
}

func toText(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}

// clip cuts a line longer than MaxLineRunes, saying how much it cut.
func clip(s string) string {
	if len(s) <= MaxLineRunes || utf8.RuneCountInString(s) <= MaxLineRunes {
		return s
	}
	r := []rune(s)
	return string(r[:MaxLineRunes]) + fmt.Sprintf(" …[+%d characters]", len(r)-MaxLineRunes)
}

// clipMatch clips a matching line to MaxLineRunes, centering the window around
// the first match when it falls past MaxLineRunes so long lines never hide
// what --grep matched.
func clipMatch(s string, re *regexp.Regexp) string {
	if len(s) <= MaxLineRunes || utf8.RuneCountInString(s) <= MaxLineRunes {
		return s
	}
	if re == nil {
		return clip(s)
	}
	loc := re.FindStringIndex(s)
	if loc == nil {
		return clip(s)
	}
	matchStartRune := utf8.RuneCountInString(s[:loc[0]])
	matchEndRune := matchStartRune + utf8.RuneCountInString(s[loc[0]:loc[1]])
	r := []rune(s)
	if matchEndRune <= MaxLineRunes {
		return string(r[:MaxLineRunes]) + fmt.Sprintf(" …[+%d characters]", len(r)-MaxLineRunes)
	}
	start := max(0, matchStartRune-MaxLineRunes/4)
	end := min(len(r), start+MaxLineRunes)
	if end-start < MaxLineRunes {
		start = max(0, end-MaxLineRunes)
	}
	var b strings.Builder
	if start > 0 {
		fmt.Fprintf(&b, "…[+%d characters] ", start)
	}
	b.WriteString(string(r[start:end]))
	if rem := len(r) - end; rem > 0 {
		fmt.Fprintf(&b, " …[+%d characters]", rem)
	}
	return b.String()
}

// inRange says whether line n is in the range q asks for, given the first
// line since its offset.
func (q *Query) inRange(n, sinceLine int64) bool {
	if q.From > 0 && n < q.From || q.To > 0 && n > q.To || n <= q.After {
		return false
	}
	if q.SinceOffset >= 0 && (sinceLine == 0 || n < sinceLine) {
		return false
	}
	return true
}

// Run answers q of src.
func Run(src Source, q Query) (Answer, error) {
	return RunTimed(untimed(src), q)
}

// RunTimed answers q of timed source src, populating OutputLine.ReceivedAt.
func RunTimed(src TimedSource, q Query) (Answer, error) {
	if err := q.Check(); err != nil {
		return Answer{}, err
	}
	if q.Grep != nil {
		return q.grep(src)
	}
	return q.plain(src)
}

// tailRing keeps the last cap items in insertion order using O(cap) memory
// without leaking backing-array prefix slices.
type tailRing[T any] struct {
	buf  []T
	cap  int
	next int
	full bool
}

func (r *tailRing[T]) push(v T) {
	if r.cap <= 0 {
		return
	}
	if len(r.buf) < r.cap {
		r.buf = append(r.buf, v)
		if len(r.buf) == r.cap {
			r.full = true
		}
		return
	}
	r.buf[r.next] = v
	r.next++
	if r.next == r.cap {
		r.next = 0
	}
}

func (r *tailRing[T]) items() []T {
	if !r.full || r.next == 0 {
		return r.buf
	}
	out := make([]T, len(r.buf))
	n := copy(out, r.buf[r.next:])
	copy(out[n:], r.buf[:r.next])
	return out
}

// plain answers a query with no pattern: its range's head, its tail, or by
// default the last lines that fit.
func (q *Query) plain(src TimedSource) (Answer, error) {
	max := q.max()
	want, fromEnd := q.Head, false
	switch {
	case q.Head > 0:
	case q.Tail > 0:
		want, fromEnd = q.Tail, true
	case q.From > 0 || q.To > 0 || q.After > 0 || q.SinceOffset >= 0:
		want = max // a range reads from its start
	default:
		want, fromEnd = max, true
	}
	take := min(want, max)
	var picked []*pb.OutputLine
	tail := tailRing[bufferedLine]{cap: take}
	var inRange int64
	var all int64
	total, final, err := q.lines(src, func(n int64, text string, ts int64, sinceLine int64) {
		if !q.inRange(n, sinceLine) {
			return
		}
		all++
		if q.Exclude != nil && q.Exclude.MatchString(text) {
			return
		}
		inRange++
		if fromEnd {
			tail.push(bufferedLine{n: n, text: text, ts: ts})
		} else if len(picked) < take {
			picked = append(picked, &pb.OutputLine{Number: n, Text: clip(text), ReceivedAt: ts})
		}
	})
	if err != nil {
		return Answer{}, err
	}
	if fromEnd {
		kept := tail.items()
		if len(kept) > 0 {
			picked = make([]*pb.OutputLine, len(kept))
			for i, b := range kept {
				picked[i] = &pb.OutputLine{Number: b.n, Text: clip(b.text), ReceivedAt: b.ts}
			}
		}
	}
	a := Answer{Lines: picked, Total: total, Final: final, InRange: all}
	if left := inRange - int64(len(picked)); left > 0 {
		// The answer's bound, not what was asked, left lines out.
		capped := take == max && want >= max
		a.Omitted = plainOmitted(q, picked, inRange, left, capped, max)
	}
	return a, nil
}

func plainOmitted(q *Query, picked []*pb.OutputLine, inRange, left int64, capped bool, max int) string {
	var b strings.Builder
	if len(picked) == 0 {
		fmt.Fprintf(&b, "%d lines in range not shown", left)
	} else {
		first, last := picked[0].Number, picked[len(picked)-1].Number
		fmt.Fprintf(&b, "showing lines %d–%d of the %d in range; %d not shown", first, last, inRange, left)
	}
	if capped {
		fmt.Fprintf(&b, " (an answer holds at most %d lines: --max raises it up to %d)", max, MaxMax)
	}
	b.WriteString(": page with --from/--to or --after, or find what matters with --grep")
	return b.String()
}

type bufferedLine struct {
	n    int64
	text string
	ts   int64
}

// grep answers a query with a pattern: the matches in range, with context;
// --head or --tail takes the first or last N, and by default the first
// that fit.
func (q *Query) grep(src TimedSource) (Answer, error) {
	max := q.max()
	want, fromEnd := 0, false
	switch {
	case q.Head > 0:
		want = q.Head
	case q.Tail > 0:
		want, fromEnd = q.Tail, true
	}
	take := min(want, max)

	// Fast single-pass path for every non-tail grep (default, --head, with or
	// without --context) and for --tail without context: avoids reading the
	// entire log file and running settle.Screen twice.
	if !fromEnd {
		var (
			lines         []*pb.OutputLine
			prev          = tailRing[bufferedLine]{cap: q.Context}
			matches, all  int64
			chosenMatches int
			lastEmitted   int64
			afterUntil    int64
			cut           bool
		)
		emit := func(n int64, text string, ts int64, isMatch bool) {
			if n <= lastEmitted {
				return
			}
			if len(lines) == max {
				cut = true
				return
			}
			txt := clip(text)
			if isMatch {
				txt = clipMatch(text, q.Grep)
			}
			lines = append(lines, &pb.OutputLine{Number: n, Text: txt, Match: isMatch, ReceivedAt: ts})
			lastEmitted = n
		}
		total, final, err := q.lines(src, func(n int64, text string, ts int64, sinceLine int64) {
			if !q.inRange(n, sinceLine) {
				return
			}
			all++
			if q.Exclude != nil && q.Exclude.MatchString(text) {
				return
			}
			if q.Grep.MatchString(text) {
				matches++
				choose := false
				if take > 0 {
					choose = chosenMatches < take
				} else {
					choose = chosenMatches*(2*q.Context+1) < max
				}
				if choose {
					chosenMatches++
					if q.Context > 0 {
						minBefore := n - int64(q.Context)
						for _, b := range prev.items() {
							if b.n >= minBefore {
								emit(b.n, b.text, b.ts, false)
							}
						}
					}
					emit(n, text, ts, true)
					if end := n + int64(q.Context); end > afterUntil {
						afterUntil = end
					}
				} else if n <= afterUntil {
					emit(n, text, ts, false)
				}
			} else if n <= afterUntil {
				emit(n, text, ts, false)
			}
			if q.Context > 0 {
				prev.push(bufferedLine{n: n, text: text, ts: ts})
			}
		})
		if err != nil {
			return Answer{}, err
		}
		if want > max && matches > int64(max) {
			cut = true
		}
		return q.finishGrep(lines, total, final, matches, all, fromEnd, cut, max), nil
	}

	if q.Context == 0 {
		tail := tailRing[bufferedLine]{cap: take}
		var matches, all int64
		total, final, err := q.lines(src, func(n int64, text string, ts int64, sinceLine int64) {
			if !q.inRange(n, sinceLine) {
				return
			}
			all++
			if q.Exclude != nil && q.Exclude.MatchString(text) || !q.Grep.MatchString(text) {
				return
			}
			matches++
			tail.push(bufferedLine{n: n, text: text, ts: ts})
		})
		if err != nil {
			return Answer{}, err
		}
		kept := tail.items()
		var lines []*pb.OutputLine
		if len(kept) > 0 {
			lines = make([]*pb.OutputLine, len(kept))
			for i, b := range kept {
				lines[i] = &pb.OutputLine{Number: b.n, Text: clipMatch(b.text, q.Grep), Match: true, ReceivedAt: b.ts}
			}
		}
		cut := want > max && matches > int64(max)
		return q.finishGrep(lines, total, final, matches, all, fromEnd, cut, max), nil
	}

	// Single-pass collector for --tail with --context: retains a bounded ring of
	// the last `take` matches along with each match's before/after context lines
	// so memory stays O(take * Context) without reading src or settling twice.
	type tailMatch struct {
		line   bufferedLine
		before []bufferedLine
		after  []bufferedLine
	}
	ring := make([]tailMatch, 0, take)
	ringNext := 0
	ringFull := false
	prev := tailRing[bufferedLine]{cap: q.Context}
	ctx := int64(q.Context)
	var matches, all int64
	total, final, err := q.lines(src, func(n int64, text string, ts int64, sinceLine int64) {
		if !q.inRange(n, sinceLine) {
			return
		}
		all++
		if q.Exclude != nil && q.Exclude.MatchString(text) {
			return
		}
		cur := bufferedLine{n: n, text: text, ts: ts}
		// Attach cur as after-context to any active recent matches in the ring.
		count := len(ring)
		for back := 1; back <= count; back++ {
			idx := ringNext - back
			if idx < 0 {
				idx += count
			}
			m := &ring[idx]
			if n > m.line.n+ctx {
				break
			}
			m.after = append(m.after, cur)
		}
		if q.Grep.MatchString(text) {
			matches++
			if take > 0 {
				minBefore := n - ctx
				var before []bufferedLine
				for _, b := range prev.items() {
					if b.n >= minBefore {
						before = append(before, b)
					}
				}
				tm := tailMatch{line: cur, before: before}
				if len(ring) < take {
					ring = append(ring, tm)
					ringNext = len(ring)
					if len(ring) == take {
						ringFull = true
						ringNext = 0
					}
				} else {
					ring[ringNext] = tm
					ringNext++
					if ringNext == take {
						ringNext = 0
					}
				}
			}
		}
		prev.push(cur)
	})
	if err != nil {
		return Answer{}, err
	}
	if len(ring) == 0 {
		return Answer{Total: total, Final: final, Matches: matches, InRange: all}, nil
	}
	ordered := ring
	if ringFull && ringNext != 0 {
		ordered = make([]tailMatch, len(ring))
		copied := copy(ordered, ring[ringNext:])
		copy(ordered[copied:], ring[:ringNext])
	}
	isMatch := make(map[int64]bool, len(ordered))
	for i := range ordered {
		isMatch[ordered[i].line.n] = true
	}
	var lines []*pb.OutputLine
	var lastEmitted int64
	cut := want > max && matches > int64(max)
	emit := func(b bufferedLine) {
		if b.n <= lastEmitted {
			return
		}
		if len(lines) == max {
			cut = true
			return
		}
		matched := isMatch[b.n]
		txt := clip(b.text)
		if matched {
			txt = clipMatch(b.text, q.Grep)
		}
		lines = append(lines, &pb.OutputLine{Number: b.n, Text: txt, Match: matched, ReceivedAt: b.ts})
		lastEmitted = b.n
	}
	for i := range ordered {
		m := &ordered[i]
		for _, b := range m.before {
			emit(b)
		}
		emit(m.line)
		for _, b := range m.after {
			emit(b)
		}
	}
	return q.finishGrep(lines, total, final, matches, all, fromEnd, cut, max), nil
}

func (q *Query) finishGrep(lines []*pb.OutputLine, total, final, matches, all int64, fromEnd, cut bool, max int) Answer {
	a := Answer{Lines: lines, Total: total, Final: final, Matches: matches, InRange: all}
	if len(lines) == 0 && matches == 0 {
		return a
	}
	shown := int64(0)
	for _, l := range a.Lines {
		if l.Match {
			shown++
		}
	}
	if left := matches - shown; left > 0 || cut {
		var b strings.Builder
		fmt.Fprintf(&b, "showing %d of %d matching lines", shown, matches)
		if cut {
			fmt.Fprintf(&b, " (an answer holds at most %d lines: --max raises it up to %d)", max, MaxMax)
		}
		switch {
		case fromEnd:
			b.WriteString("; earlier ones: --head, or --to before the first shown")
		default:
			b.WriteString("; later ones: --tail, or --after the last shown")
		}
		a.Omitted = b.String()
	}
	return a
}

// LineAt is the first line of src written at or after byte offset, or 0
// when src has not reached it yet; and how many lines src has.
func LineAt(src Source, offset int64, raw bool) (line, total int64, err error) {
	return LineAtCols(untimed(src), offset, raw, 0)
}

// LineAtCols is LineAt with settled auto-wrap at cols (0 disables wrapping).
func LineAtCols(src TimedSource, offset int64, raw bool, cols int) (line, total int64, err error) {
	q := Query{SinceOffset: offset, Raw: raw, Cols: cols}
	total, _, err = q.lines(src, func(_ int64, _ string, _ int64, since int64) { line = since })
	return line, total, err
}

// Watcher reads an output as it grows, to tell when a line after a given
// one matches a pattern: what waiting --until a line watches.
type Watcher struct {
	re      *regexp.Regexp
	after   int64
	raw     bool
	n       int64 // lines read whole (settled, or ended by a newline)
	sc      *settle.Screen
	partial []byte
	match   int64
}

// NewWatcher watches for a line past after that re matches.
func NewWatcher(re *regexp.Regexp, after int64, raw bool) *Watcher {
	return NewWatcherCols(re, after, raw, 0)
}

// NewWatcherCols is NewWatcher with settled auto-wrap at cols (0 disables wrapping).
func NewWatcherCols(re *regexp.Regexp, after int64, raw bool, cols int) *Watcher {
	w := &Watcher{re: re, after: after, raw: raw}
	w.sc = settle.NewCols(cols, func(text string) {
		w.n++
		w.see(w.n, text)
	})
	return w
}

func (w *Watcher) see(n int64, text string) {
	if w.match == 0 && n > w.after && w.re.MatchString(text) {
		w.match = n
	}
}

// Write feeds what the output gained.
func (w *Watcher) Write(chunk []byte) {
	if !w.raw {
		w.sc.Write(chunk)
		return
	}
	for {
		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			w.partial = append(w.partial, chunk...)
			return
		}
		w.partial = append(w.partial, chunk[:i]...)
		w.n++
		w.see(w.n, toText(w.partial))
		w.partial = w.partial[:0]
		chunk = chunk[i+1:]
	}
}

// Match is the first line past after that matched, counting the lines
// still being drawn (or, raw, the line not yet ended) as they stand now;
// 0 for none yet.
func (w *Watcher) Match() int64 {
	if w.match > 0 {
		return w.match
	}
	if w.raw {
		if len(w.partial) > 0 && w.n+1 > w.after && w.re.Match(w.partial) {
			return w.n + 1
		}
		return 0
	}
	for i, text := range w.sc.Rows() {
		if n := w.n + int64(i) + 1; n > w.after && w.re.MatchString(text) {
			return n
		}
	}
	return 0
}
