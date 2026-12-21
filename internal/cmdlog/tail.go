package cmdlog

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
)

// LineEntry is one line returned by TailEntries along with the unix-ms
// timestamp at which it was received (0 when unknown or synthetic marker).
type LineEntry struct {
	Text       string
	ReceivedAt int64
}

// Tail returns the last n lines of the log at path, without newlines (nor a
// carriage return before one) and as valid UTF-8 (bytes that are not, such
// as a binary's, are U+FFFD), reading backward from its end, so its cost
// is what it returns, not the log's size. Dropped bytes read as one line,
// their Marker. It returns at most maxBytes of output: when the last n
// lines are longer, it returns the lines that fit, and, when not even the
// last line fits, that line's last maxBytes. cut says it returned less
// than n lines while the log has more. A log not yet written has no lines.
func Tail(path string, n, maxBytes int) (lines []string, cut bool, err error) {
	entries, cut, err := tailWithRetry(path, n, maxBytes, false)
	if err != nil {
		return nil, false, err
	}
	lines = make([]string, len(entries))
	for i, e := range entries {
		lines[i] = e.Text
	}
	return lines, cut, nil
}

// TailEntries is Tail with each line's received timestamp (unix ms) from
// <path>.ts.
func TailEntries(path string, n, maxBytes int) (entries []LineEntry, cut bool, err error) {
	return tailWithRetry(path, n, maxBytes, true)
}

func tailWithRetry(path string, n, maxBytes int, withTimestamps bool) (entries []LineEntry, cut bool, err error) {
	// Bytes dropped while it reads read as zeros: it reads again.
	for {
		d, err := ReadDropped(path)
		if err != nil {
			return nil, false, err
		}
		entries, cut, err := tailEntries(path, d, n, maxBytes, withTimestamps)
		if err != nil {
			return nil, false, err
		}
		if after, err := ReadDropped(path); err != nil {
			return nil, false, err
		} else if after == d {
			return entries, cut, nil
		}
	}
}

type tailSeg struct {
	startOff int64 // logical byte offset in <path>; -1 for synthetic marker/separator
	data     []byte
}

var nlByte = []byte{'\n'}

type segLocator struct {
	ordered       []tailSeg
	tailLen       int
	end           int64
	hadTrailingNL bool
	segIdx        int
	segPos        int
}

// logicalOff maps an index into tail to its logical offset in <path> (or -1).
// It maintains a segment cursor so sequential scans across line spans are O(1).
func (l *segLocator) logicalOff(idx int) int64 {
	if idx < 0 || idx > l.tailLen {
		return -1
	}
	if idx == l.tailLen {
		// One past the end: if the log had a trailing newline, that newline sits at `end`.
		if l.hadTrailingNL {
			return l.end
		}
		return -1
	}
	for l.segIdx > 0 && idx < l.segPos {
		l.segIdx--
		l.segPos -= len(l.ordered[l.segIdx].data)
	}
	for l.segIdx < len(l.ordered) {
		seg := l.ordered[l.segIdx]
		if idx < l.segPos+len(seg.data) {
			if seg.startOff < 0 {
				return -1
			}
			return seg.startOff + int64(idx-l.segPos)
		}
		l.segPos += len(seg.data)
		l.segIdx++
	}
	return -1
}

// tailEntries is TailEntries of a log whose dropped bytes are d.
func tailEntries(path string, d Dropped, n, maxBytes int, withTimestamps bool) (entries []LineEntry, cut bool, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return []LineEntry{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	end := st.Size()
	if n <= 0 || end == 0 {
		return []LineEntry{}, false, nil
	}
	// The last byte, if a newline, ends the last line rather than starting
	// an empty one after it.
	var last [1]byte
	if _, err := f.ReadAt(last[:], end-1); err != nil {
		return nil, false, err
	}
	hadTrailingNL := last[0] == '\n'
	if hadTrailingNL {
		end--
	}
	// Read backward until the tail holds n line breaks (the start of the
	// n-th line from the end), reaches the start, or is maxBytes long,
	// stepping over the dropped bytes, which read as their marker's line.
	var segs []tailSeg // accumulated in reverse order (newest first)
	totalLen := 0
	nlCount := 0
	off := end
	const chunk = 64 << 10
	for off > 0 && nlCount < n && totalLen <= maxBytes {
		if d.Bytes() > 0 && off == d.To {
			m := []byte(Marker(d) + "\n")
			segs = append(segs, tailSeg{startOff: -1, data: m})
			totalLen += len(m)
			nlCount++
			off = d.From
			// The head's last line ends before the marker.
			if nl, err := endsLine(f, off); err != nil {
				return nil, false, err
			} else if !nl {
				segs = append(segs, tailSeg{startOff: -1, data: nlByte})
				totalLen++
				nlCount++
			}
			continue
		}
		floor := int64(0)
		if off > d.To {
			floor = d.To
		}
		size := min(int64(chunk), off-floor, int64(maxBytes+1-totalLen))
		buf := make([]byte, size)
		if _, err := f.ReadAt(buf, off-size); err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		off -= size
		segs = append(segs, tailSeg{startOff: off, data: buf})
		totalLen += len(buf)
		nlCount += bytes.Count(buf, nlByte)
	}
	// Assemble in chronological order (oldest first); reuse the single chunk
	// directly when the tail fit in one read.
	var tail []byte
	ordered := make([]tailSeg, len(segs))
	if len(segs) == 1 {
		ordered[0] = segs[0]
		tail = segs[0].data
	} else {
		tail = make([]byte, 0, totalLen)
		for i := len(segs) - 1; i >= 0; i-- {
			seg := segs[i]
			ordered[len(segs)-1-i] = seg
			tail = append(tail, seg.data...)
		}
	}

	loc := segLocator{
		ordered:       ordered,
		tailLen:       len(tail),
		end:           end,
		hadTrailingNL: hadTrailingNL,
	}

	// Split tail into line spans [start, end) within tail.
	type span struct{ start, end int }
	spans := make([]span, 0, nlCount+1)
	lineStart := 0
	for lineStart < len(tail) {
		rel := bytes.IndexByte(tail[lineStart:], '\n')
		if rel < 0 {
			break
		}
		spans = append(spans, span{start: lineStart, end: lineStart + rel})
		lineStart += rel + 1
	}
	spans = append(spans, span{start: lineStart, end: len(tail)})

	switch {
	case len(spans) > n:
		// It reached the n-th line's start.
		spans = spans[len(spans)-n:]
	case len(tail) > maxBytes:
		// It stopped at maxBytes, inside the first part: that goes, unless
		// it is all there is, when its end stays.
		cut = true
		if len(spans) > 1 {
			spans = spans[1:]
		} else {
			spans[0].start = spans[0].end - maxBytes
		}
	}

	// Prefer the logical offset of the terminating newline (when it came
	// from the log itself), else the last byte of the line.
	lineOffset := func(sp span) int64 {
		offForTs := loc.logicalOff(sp.end)
		if offForTs < 0 && sp.end > sp.start {
			offForTs = loc.logicalOff(sp.end - 1)
		}
		return offForTs
	}

	var tsIdx *TimestampIndex
	if withTimestamps && len(spans) > 0 {
		minOff := int64(-1)
		for _, sp := range spans {
			if o := lineOffset(sp); o >= 0 {
				minOff = o
				break
			}
		}
		if minOff >= 0 {
			tsIdx, _ = ReadTimestampsFrom(path, minOff)
		}
	}

	liveTs := tsIdx.live()
	tsPos := 0
	entries = make([]LineEntry, len(spans))
	for i, sp := range spans {
		raw := tail[sp.start:sp.end]
		if len(raw) > 0 && raw[len(raw)-1] == '\r' {
			raw = raw[:len(raw)-1]
		}
		text := strings.ToValidUTF8(string(raw), "\uFFFD")
		var ts int64
		if len(liveTs) > 0 {
			if offForTs := lineOffset(sp); offForTs >= 0 {
				if tsPos > 0 && liveTs[tsPos-1].EndOffset > offForTs {
					ts = tsIdx.At(offForTs)
				} else {
					for tsPos < len(liveTs) && liveTs[tsPos].EndOffset <= offForTs {
						tsPos++
					}
					if tsPos < len(liveTs) {
						ts = liveTs[tsPos].TimestampMs
					}
				}
			}
		}
		entries[i] = LineEntry{Text: text, ReceivedAt: ts}
	}
	return entries, cut, nil
}

// endsLine says whether the log's bytes before off end a line: off is its
// start, or follows a newline.
func endsLine(f *os.File, off int64) (bool, error) {
	if off == 0 {
		return true, nil
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], off-1); err != nil {
		return false, err
	}
	return b[0] == '\n', nil
}
