// Package settle turns what a program wrote to a terminal into the lines a
// reader would see: carriage-return redraws (progress bars, spinners) and
// cursor-up redraws (multi-line progress) collapse to their final state,
// erases erase, and colors and other escape sequences go. A plain log, one
// that never redraws, passes through line for line.
//
// It is a small terminal emulator over a live window of the newest rows: a
// row that scrolls out of the window can no longer be redrawn, so it is
// settled and emitted. Nothing wraps; a row holds at most MaxCols runes, past
// which what is written to it is dropped.
package settle

import (
	"slices"
	"unicode/utf8"
)

const (
	// Window is how many of the newest rows a program can still redraw by
	// moving the cursor up: more than any multi-line progress display.
	Window = 64
	// ScreenRows and ScreenCols are the dimensions of the terminal a command
	// runs in (guestd's defaultTTYRows x defaultTTYCols): absolute positions
	// (CSI H) count from the top of the last ScreenRows rows, and TTY screens
	// auto-wrap at ScreenCols (VT100 DECAWM pending-wrap).
	ScreenRows = 50
	ScreenCols = 200
	// MaxCols bounds a row: a cursor moved past it, or text written past it,
	// goes nowhere, so a hostile or broken output cannot grow one row
	// without end.
	MaxCols = 1 << 16
)

// Screen is a terminal emulator that emits each row once it settles.
type Screen struct {
	rows        [][]rune
	rowTs       []int64 // receive timestamp (unix ms) for each row in rows
	row         int     // the cursor's row, an index into rows
	col         int
	cols        int  // wrap width (0 = no auto-wrap, bounded by MaxCols)
	pendingWrap bool // VT100 DECAWM delayed wrap after writing the rightmost cell
	emit        func(string, int64)
	curTs       int64 // timestamp of the WriteAt currently executing

	// An escape sequence in progress across writes.
	state   escState
	params  []byte
	partial []byte // the start of a UTF-8 rune split across writes

	// The cursor as saved (ESC 7, CSI s), its row an index into rows kept
	// current as rows settle; savedRow < 0 once that row has settled.
	saved              bool
	savedRow, savedCol int
}

type escState int

const (
	ground  escState = iota
	escape           // after ESC
	csi              // after ESC [
	osc              // after ESC ]: to BEL or ESC \
	oscEsc           // ESC inside an OSC, perhaps its ST
	charset          // after ESC ( and the like: one more byte
)

// New is a screen that calls emit with each settled line, in order.
func New(emit func(line string)) *Screen {
	return NewTimed(func(line string, _ int64) { emit(line) })
}

// NewCols is New with VT100 auto-wrap at cols columns (0 disables wrapping).
func NewCols(cols int, emit func(line string)) *Screen {
	return NewTimedCols(cols, func(line string, _ int64) { emit(line) })
}

// NewTimed is a screen that calls emit with each settled line and its received
// timestamp (unix ms, 0 when unknown), in order.
func NewTimed(emit func(line string, ts int64)) *Screen {
	return NewTimedCols(0, emit)
}

// NewTimedCols is NewTimed with VT100 pending-wrap at cols columns (0 disables
// wrapping, bounding rows at MaxCols).
func NewTimedCols(cols int, emit func(line string, ts int64)) *Screen {
	if cols < 0 {
		cols = 0
	}
	if cols > MaxCols {
		cols = MaxCols
	}
	rows := make([][]rune, 1, Window)
	rowTs := make([]int64, 1, Window)
	return &Screen{rows: rows, rowTs: rowTs, cols: cols, emit: emit}
}

// WriteAt feeds what the program wrote, stamped with the unix-ms time ts at
// which those bytes were received.
func (s *Screen) WriteAt(p []byte, ts int64) {
	prev := s.curTs
	s.curTs = ts
	s.Write(p)
	s.curTs = prev
}

// Write feeds what the program wrote.
func (s *Screen) Write(p []byte) {
	if len(s.partial) > 0 {
		p = append(s.partial, p...)
		s.partial = nil
	}
	for i := 0; i < len(p); {
		b := p[i]
		switch s.state {
		case escape:
			s.escapeByte(b)
			i++
			continue
		case csi:
			s.csiByte(b)
			i++
			continue
		case osc:
			switch b {
			case 0x07:
				s.state = ground
			case 0x1b:
				s.state = oscEsc
			}
			i++
			continue
		case oscEsc:
			// ESC \ ends it; any other ESC starts a new sequence.
			if b == '\\' {
				s.state = ground
			} else {
				s.state = escape
				s.escapeByte(b)
			}
			i++
			continue
		case charset:
			s.state = ground
			i++
			continue
		}
		switch {
		case b == 0x1b:
			// Fast path for complete SGR color sequences (ESC [ <params> m),
			// which dominate build/test output and never change screen state.
			if i+2 < len(p) && p[i+1] == '[' {
				j := i + 2
				for j < len(p) && p[j] >= 0x20 && p[j] <= 0x3f {
					j++
				}
				if j < len(p) && p[j] == 'm' {
					i = j + 1
					continue
				}
			}
			s.state = escape
			i++
		case b == '\n':
			// A newline starts the next line at its start, as a terminal
			// turns it into \r\n (onlcr) and as a log written to a file means.
			s.pendingWrap = false
			s.lineFeed()
			s.col = 0
			i++
		case b == '\r':
			s.pendingWrap = false
			s.col = 0
			i++
		case b == '\b':
			s.pendingWrap = false
			if s.col > 0 {
				s.col--
			}
			i++
		case b == '\t':
			s.pendingWrap = false
			s.col = min((s.col/8+1)*8, s.maxCol())
			i++
		case b < 0x20 || b == 0x7f:
			i++ // other controls (BEL, SI, SO, NUL) print nothing
		case b < utf8.RuneSelf:
			end := i + 1
			for end < len(p) && p[end] >= 0x20 && p[end] < 0x7f {
				end++
			}
			if s.cols == 0 {
				s.putASCII(p[i:end])
			} else {
				s.putASCIIWrap(p[i:end])
			}
			i = end
		default:
			if !utf8.FullRune(p[i:]) {
				s.partial = append([]byte(nil), p[i:]...)
				return
			}
			r, n := utf8.DecodeRune(p[i:])
			s.put(r)
			i += n
		}
	}
}

func (s *Screen) escapeByte(b byte) {
	switch b {
	case '[':
		s.state, s.params = csi, s.params[:0]
	case ']':
		s.state = osc
	case '(', ')', '*', '+', '#', '%':
		s.state = charset
	case '7': // save the cursor
		s.state = ground
		s.save()
	case '8': // restore it
		s.state = ground
		s.pendingWrap = false
		s.restore()
	case 'M': // reverse index: up a row
		s.state = ground
		s.pendingWrap = false
		s.up(1)
	case 'E': // next line
		s.state = ground
		s.pendingWrap = false
		s.lineFeed()
		s.col = 0
	case 'D': // index: down a row
		s.state = ground
		s.pendingWrap = false
		s.lineFeed()
	default:
		s.state = ground // ESC 7, ESC 8, ESC =, and the rest change nothing seen here
	}
}

func (s *Screen) csiByte(b byte) {
	if b >= 0x20 && b <= 0x3f { // parameters and intermediates
		s.params = append(s.params, b)
		return
	}
	s.state = ground
	if len(s.params) > 0 && (s.params[0] == '?' || s.params[0] == '>' || s.params[0] == '=') {
		return // private modes: cursor visibility, alternate screens and the like
	}
	n := func(i, def int) int {
		return csiParam(s.params, i, def)
	}
	switch b {
	case 'A': // cursor up
		s.pendingWrap = false
		s.up(n(0, 1))
	case 'B', 'e': // cursor down
		s.pendingWrap = false
		s.down(n(0, 1))
	case 'C', 'a': // cursor forward
		s.pendingWrap = false
		s.col = min(s.col+n(0, 1), s.maxCol())
	case 'D': // cursor back
		s.pendingWrap = false
		s.col = max(0, s.col-n(0, 1))
	case 'E': // next line
		s.pendingWrap = false
		s.down(n(0, 1))
		s.col = 0
	case 'F': // previous line
		s.pendingWrap = false
		s.up(n(0, 1))
		s.col = 0
	case 'G', '`': // column
		s.pendingWrap = false
		s.col = min(n(0, 1)-1, s.maxCol())
	case 'H', 'f': // position on the screen: its last ScreenRows rows
		s.pendingWrap = false
		top := max(0, len(s.rows)-ScreenRows)
		s.row = top + min(n(0, 1), ScreenRows) - 1
		for s.row >= len(s.rows) {
			s.rows = append(s.rows, nil)
			s.rowTs = append(s.rowTs, 0)
		}
		s.col = min(n(1, 1)-1, s.maxCol())
	case 's':
		s.save()
	case 'u':
		s.pendingWrap = false
		s.restore()
	case 'K': // erase in line
		s.eraseLine(n(0, 0))
	case 'J': // erase in display
		s.eraseDisplay(n(0, 0))
	case 'P': // delete characters
		r := s.rows[s.row]
		if s.col < len(r) {
			k := min(n(0, 1), len(r)-s.col)
			s.rows[s.row] = append(r[:s.col], r[s.col+k:]...)
			s.touchRow(s.row)
		}
	case 'X': // erase characters
		r := s.rows[s.row]
		for i := s.col; i < min(s.col+n(0, 1), len(r)); i++ {
			r[i] = ' '
		}
		s.touchRow(s.row)
	}
	// m (colors), h and l (modes), r (scroll region), s and u (save and
	// restore), and the rest change nothing seen here.
}

func (s *Screen) touchRow(row int) {
	if s.curTs > 0 && row >= 0 && row < len(s.rowTs) {
		s.rowTs[row] = s.curTs
	}
}

func (s *Screen) save() { s.saved, s.savedRow, s.savedCol = true, s.row, s.col }

func (s *Screen) restore() {
	if s.saved && s.savedRow >= 0 {
		s.row, s.col = s.savedRow, s.savedCol
	}
}

func (s *Screen) maxCol() int {
	if s.cols > 0 {
		return s.cols - 1
	}
	return MaxCols
}

// maxRecycleRowCap caps the capacity of evicted []rune buffers recycled across
// scrolled rows so an unusually long line is released back to GC.
const maxRecycleRowCap = 4096

func csiParam(params []byte, idx, def int) int {
	cur := 0
	start := 0
	for i := 0; i <= len(params); i++ {
		if i < len(params) && params[i] != ';' {
			continue
		}
		if cur == idx {
			seg := params[start:i]
			if len(seg) == 0 {
				return def
			}
			if seg[0] == '+' {
				seg = seg[1:]
				if len(seg) == 0 {
					return def
				}
			}
			var v uint64
			const maxInt64 = 1<<63 - 1
			for _, c := range seg {
				if c < '0' || c > '9' {
					return def
				}
				d := uint64(c - '0')
				if v > (maxInt64-d)/10 {
					return def
				}
				v = v*10 + d
			}
			if v == 0 && def > 0 {
				return def
			}
			return min(int(v), MaxCols)
		}
		cur++
		start = i + 1
	}
	return def
}

func (s *Screen) putASCII(run []byte) {
	if s.col >= MaxCols {
		return
	}
	if avail := MaxCols - s.col; len(run) > avail {
		run = run[:avail]
	}
	row := s.rows[s.row]
	need := s.col + len(run)
	if need > len(row) {
		row = slices.Grow(row, need-len(row))
		for len(row) < s.col {
			row = append(row, ' ')
		}
		row = row[:need]
	}
	dst := row[s.col:need]
	for j, b := range run {
		dst[j] = rune(b)
	}
	s.rows[s.row] = row
	s.touchRow(s.row)
	s.col = need
}

func (s *Screen) putASCIIWrap(run []byte) {
	for len(run) > 0 {
		if s.pendingWrap {
			s.pendingWrap = false
			s.lineFeed()
			s.col = 0
		}
		avail := s.cols - s.col
		chunk := run
		if len(chunk) > avail {
			chunk = chunk[:avail]
		}
		row := s.rows[s.row]
		need := s.col + len(chunk)
		if need > len(row) {
			row = slices.Grow(row, need-len(row))
			for len(row) < s.col {
				row = append(row, ' ')
			}
			row = row[:need]
		}
		dst := row[s.col:need]
		for j, b := range chunk {
			dst[j] = rune(b)
		}
		s.rows[s.row] = row
		s.touchRow(s.row)
		if need >= s.cols {
			s.col = s.cols - 1
			s.pendingWrap = true
		} else {
			s.col = need
		}
		run = run[len(chunk):]
	}
}

func (s *Screen) put(r rune) {
	if s.cols > 0 {
		if s.pendingWrap {
			s.pendingWrap = false
			s.lineFeed()
			s.col = 0
		}
		row := s.rows[s.row]
		for len(row) < s.col {
			row = append(row, ' ')
		}
		if s.col < len(row) {
			row[s.col] = r
		} else {
			row = append(row, r)
		}
		s.rows[s.row] = row
		s.touchRow(s.row)
		if s.col+1 >= s.cols {
			s.pendingWrap = true
		} else {
			s.col++
		}
		return
	}
	if s.col >= MaxCols {
		return
	}
	row := s.rows[s.row]
	for len(row) < s.col {
		row = append(row, ' ')
	}
	if s.col < len(row) {
		row[s.col] = r
	} else {
		row = append(row, r)
	}
	s.rows[s.row] = row
	s.touchRow(s.row)
	s.col++
}

// lineFeed moves the cursor down a row, adding one at the bottom, where
// the oldest row scrolls out of the window and settles.
func (s *Screen) lineFeed() {
	if s.curTs > 0 && s.rowTs[s.row] == 0 {
		s.rowTs[s.row] = s.curTs
	}
	s.row++
	if s.row == len(s.rows) {
		if len(s.rows) == Window {
			evicted := s.rows[0]
			s.emit(line(evicted), s.rowTs[0])
			copy(s.rows, s.rows[1:])
			copy(s.rowTs, s.rowTs[1:])
			if cap(evicted) <= maxRecycleRowCap {
				s.rows[Window-1] = evicted[:0]
			} else {
				s.rows[Window-1] = nil
			}
			s.rowTs[Window-1] = 0
			s.row--
			s.savedRow--
		} else {
			s.rows = append(s.rows, nil)
			s.rowTs = append(s.rowTs, 0)
		}
	}
}

func (s *Screen) up(k int)   { s.row = max(0, s.row-k) }
func (s *Screen) down(k int) { s.row = min(len(s.rows)-1, s.row+k) }

func (s *Screen) eraseLine(mode int) {
	r := s.rows[s.row]
	switch mode {
	case 0:
		if s.col < len(r) {
			s.rows[s.row] = r[:s.col]
		}
	case 1:
		for i := 0; i <= s.col && i < len(r); i++ {
			r[i] = ' '
		}
	default:
		s.rows[s.row] = nil
	}
	s.touchRow(s.row)
}

func (s *Screen) eraseDisplay(mode int) {
	switch mode {
	case 0:
		s.eraseLine(0)
		for i := s.row + 1; i < len(s.rows); i++ {
			s.rows[i] = nil
			s.rowTs[i] = 0
		}
	case 1:
		for i := 0; i < s.row; i++ {
			s.rows[i] = nil
			s.rowTs[i] = 0
		}
		s.eraseLine(1)
	default:
		// A cleared screen keeps what scrolled before it: drop the window's
		// rows, as a reader of the log would not see them again.
		for i := range s.rows {
			s.rows[i] = nil
			s.rowTs[i] = 0
		}
	}
}

// Row is the cursor's row in the live window, 0 for its oldest: its line in
// the output is the lines emitted so far plus Row()+1.
func (s *Screen) Row() int { return s.row }

func (s *Screen) lastLiveRow() int {
	last := len(s.rows) - 1
	for last > s.row && len(s.rows[last]) == 0 {
		last--
	}
	if last == s.row && len(s.rows[last]) == 0 {
		last--
	}
	return last
}

// Rows is the live window as it stands, oldest first, not yet settled:
// what a reader sees now at the end of the output. It ends at the
// cursor's row or the last row written, whichever is lower, so an empty
// row the program has only moved into does not show.
func (s *Screen) Rows() []string {
	last := s.lastLiveRow()
	out := make([]string, 0, last+1)
	for _, r := range s.rows[:last+1] {
		out = append(out, line(r))
	}
	return out
}

// Flush emits the live window's rows (Rows), as the output ended: nothing
// can redraw them now.
func (s *Screen) Flush() {
	last := s.lastLiveRow()
	for i := 0; i <= last; i++ {
		s.emit(line(s.rows[i]), s.rowTs[i])
	}
	s.rows = make([][]rune, 1, Window)
	s.rowTs = make([]int64, 1, Window)
	s.row, s.col, s.pendingWrap = 0, 0, false
}

func line(r []rune) string {
	end := len(r)
	for end > 0 && r[end-1] == ' ' {
		end--
	}
	return string(r[:end])
}

// Lines settles all of out at once.
func Lines(out []byte) []string {
	var lines []string
	s := New(func(l string) { lines = append(lines, l) })
	s.Write(out)
	s.Flush()
	return lines
}
