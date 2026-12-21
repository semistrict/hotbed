package cmdlog

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sort"
	"sync"
	"time"
)

// A log's received timestamps live in a sibling append-only index (<path>.ts)
// made of fixed 16-byte little-endian records: (endOffset int64, timestampMs int64).
// Every byte in [prevEndOffset, endOffset) was received at timestampMs (unix ms).
// Because offsets are logical byte offsets in <path>, hole-punching compaction
// (Compact) never invalidates timestamps before or after the dropped range.

const tsRecordSize = 16

// TimestampEntry records that bytes up to EndOffset (exclusive) were received at TimestampMs.
type TimestampEntry struct {
	EndOffset   int64
	TimestampMs int64
}

func tsPath(path string) string { return path + ".ts" }

func encodeTimestampEntry(buf *[tsRecordSize]byte, endOffset, timestampMs int64) {
	binary.LittleEndian.PutUint64(buf[0:8], uint64(endOffset))
	binary.LittleEndian.PutUint64(buf[8:16], uint64(timestampMs))
}

func decodeTimestampEntry(b []byte) TimestampEntry {
	return TimestampEntry{
		EndOffset:   int64(binary.LittleEndian.Uint64(b[0:8])),
		TimestampMs: int64(binary.LittleEndian.Uint64(b[8:16])),
	}
}

// RecordTimestamp appends a single (endOffset, timestampMs) entry to <path>.ts.
func RecordTimestamp(path string, endOffset, timestampMs int64) error {
	if path == "" || endOffset <= 0 || timestampMs <= 0 {
		return nil
	}
	f, err := os.OpenFile(tsPath(path), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	var rec [tsRecordSize]byte
	encodeTimestampEntry(&rec, endOffset, timestampMs)
	_, werr := f.Write(rec[:])
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// RecordIfGrown checks <path>'s current logical size and, if it grew past the
// last offset recorded in <path>.ts, appends (size, timestampMs). This is used
// for runtimes (such as systemd StandardOutput=append:) that write directly to
// <path> without going through TimestampWriter.
func RecordIfGrown(path string, timestampMs int64) (int64, error) {
	if path == "" || timestampMs <= 0 {
		return 0, nil
	}
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	size := st.Size()
	if size <= 0 {
		return 0, nil
	}
	last, err := lastRecordedOffset(path)
	if err != nil {
		return 0, err
	}
	if size <= last {
		return last, nil
	}
	if err := RecordTimestamp(path, size, timestampMs); err != nil {
		return last, err
	}
	return size, nil
}

func lastRecordedOffset(path string) (int64, error) {
	f, err := os.Open(tsPath(path))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	full := (st.Size() / tsRecordSize) * tsRecordSize
	if full < tsRecordSize {
		return 0, nil
	}
	var rec [tsRecordSize]byte
	if _, err := f.ReadAt(rec[:], full-tsRecordSize); err != nil {
		return 0, err
	}
	return decodeTimestampEntry(rec[:]).EndOffset, nil
}

// TimestampWriter wraps a log file and records the receive timestamp of each
// Write into <path>.ts. It is safe for concurrent Write calls (e.g. stdout and
// stderr sharing one writer). Close closes only the sidecar timestamp file, not
// the underlying log file.
type TimestampWriter struct {
	mu     sync.Mutex
	path   string
	dst    *os.File
	tsFile *os.File
	offset int64
	nowFn  func() int64
}

// NewTimestampWriter wraps dst (already opened for append/write at path) so
// every non-empty Write appends a receive timestamp record to <path>.ts.
func NewTimestampWriter(path string, dst *os.File) *TimestampWriter {
	var off int64
	if dst != nil {
		if st, err := dst.Stat(); err == nil {
			off = st.Size()
		}
	}
	return &TimestampWriter{
		path:   path,
		dst:    dst,
		offset: off,
		nowFn:  func() int64 { return time.Now().UnixMilli() },
	}
}

// Write writes p to the underlying log file and appends a timestamp entry for
// the written byte range.
func (w *TimestampWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.dst.Write(p)
	if n > 0 {
		w.offset += int64(n)
		w.recordLocked(w.offset, w.nowFn())
	}
	return n, err
}

func (w *TimestampWriter) recordLocked(endOffset, timestampMs int64) {
	if w.path == "" || timestampMs <= 0 {
		return
	}
	if w.tsFile == nil {
		f, err := os.OpenFile(tsPath(w.path), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		w.tsFile = f
	}
	var rec [tsRecordSize]byte
	encodeTimestampEntry(&rec, endOffset, timestampMs)
	_, _ = w.tsFile.Write(rec[:])
}

// Close closes the sidecar timestamp file. The caller remains responsible for
// closing the wrapped log file.
func (w *TimestampWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tsFile == nil {
		return nil
	}
	err := w.tsFile.Close()
	w.tsFile = nil
	return err
}

// TimestampIndex maps logical byte offsets in a log to the unix-millisecond
// timestamp at which those bytes were received.
type TimestampIndex struct {
	entries   []TimestampEntry
	head      int   // first live index in entries; compacted lazily in TrimBefore
	fileBytes int64 // complete records already read from <path>.ts
	maxOffset int64 // highest EndOffset seen, preserved across TrimBefore
}

// ReadTimestamps loads <path>.ts. A missing sidecar returns an empty index and
// a nil error (for legacy logs created before per-line timestamps).
func ReadTimestamps(path string) (*TimestampIndex, error) {
	return ReadTimestampsFrom(path, 0)
}

// tsBinarySearchMinRecords is the minimum record count in <path>.ts before
// ReadTimestampsFrom uses binary-search ReadAt probes instead of a single read.
const tsBinarySearchMinRecords = 256

// tsBinarySearchBacktrack is how many records before the binary-search match
// ReadTimestampsFrom starts decoding so an occasional out-of-order duplicate
// from racing recorders does not hide a covering record or lower maxOffset.
const tsBinarySearchBacktrack = 16

// ReadTimestampsFrom loads only the records of <path>.ts needed to answer
// queries at logical byte offsets >= minOffset, while initializing Refresh()
// and MaxOffset() state to the end of the file. When minOffset > 0 on a large
// sidecar, it binary-searches fixed 16-byte records in O(log N) seeks instead
// of reading from byte 0.
func ReadTimestampsFrom(path string, minOffset int64) (*TimestampIndex, error) {
	idx := &TimestampIndex{}
	if path == "" {
		return idx, nil
	}
	if minOffset <= 0 {
		if err := idx.Refresh(path); err != nil {
			return nil, err
		}
		return idx, nil
	}
	f, err := os.Open(tsPath(path))
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	full := (st.Size() / tsRecordSize) * tsRecordSize
	if full <= 0 {
		return idx, nil
	}
	numRec := int(full / tsRecordSize)
	startRec := 0
	if numRec > tsBinarySearchMinRecords {
		var readErr error
		var recBuf [tsRecordSize]byte
		startRec = sort.Search(numRec, func(i int) bool {
			if readErr != nil {
				return true
			}
			if _, err := f.ReadAt(recBuf[:], int64(i)*tsRecordSize); err != nil {
				readErr = err
				return true
			}
			return decodeTimestampEntry(recBuf[:]).EndOffset > minOffset
		})
		if readErr != nil {
			return nil, readErr
		}
		startRec = max(0, startRec-tsBinarySearchBacktrack)
	}
	startByte := int64(startRec) * tsRecordSize
	if err := idx.readRecordsFrom(f, startByte, full-startByte, minOffset); err != nil {
		return nil, err
	}
	idx.fileBytes = full
	return idx, nil
}

// Refresh incrementally reads only newly appended 16-byte records from
// <path>.ts since the previous call, coalescing adjacent records that share
// the same millisecond timestamp. A missing sidecar leaves idx empty.
func (idx *TimestampIndex) Refresh(path string) error {
	if idx == nil || path == "" {
		return nil
	}
	f, err := os.Open(tsPath(path))
	if errors.Is(err, os.ErrNotExist) {
		if idx.fileBytes > 0 {
			idx.entries = idx.entries[:0]
			idx.head = 0
			idx.fileBytes = 0
			idx.maxOffset = 0
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return err
	}
	full := (st.Size() / tsRecordSize) * tsRecordSize
	if full < idx.fileBytes {
		// Sidecar was truncated or replaced; reload from scratch.
		idx.entries = idx.entries[:0]
		idx.head = 0
		idx.fileBytes = 0
		idx.maxOffset = 0
	}
	delta := full - idx.fileBytes
	if delta <= 0 {
		return nil
	}
	if err := idx.readRecordsFrom(f, idx.fileBytes, delta, 0); err != nil {
		return err
	}
	idx.fileBytes = full
	return nil
}

const tsReadChunkBytes = 64 << 10 // exact multiple of tsRecordSize (16)

func (idx *TimestampIndex) readRecordsFrom(f *os.File, startByte, totalBytes, minOffset int64) error {
	if totalBytes <= 0 {
		return nil
	}
	bufSize := min(totalBytes, int64(tsReadChunkBytes))
	buf := make([]byte, bufSize)
	pos := startByte
	rem := totalBytes
	for rem > 0 {
		want := min(rem, bufSize)
		if _, err := io.ReadFull(io.NewSectionReader(f, pos, want), buf[:want]); err != nil {
			return err
		}
		idx.appendRecords(buf[:want], minOffset)
		pos += want
		rem -= want
	}
	return nil
}

func (idx *TimestampIndex) appendRecords(buf []byte, minOffset int64) {
	count := len(buf) / tsRecordSize
	for i := 0; i < count; i++ {
		e := decodeTimestampEntry(buf[i*tsRecordSize : (i+1)*tsRecordSize])
		if e.EndOffset <= idx.maxOffset {
			// Skip non-advancing duplicates if two recorders raced.
			continue
		}
		idx.maxOffset = e.EndOffset
		if e.EndOffset <= minOffset {
			continue
		}
		if n := len(idx.entries); n > idx.head && idx.entries[n-1].TimestampMs == e.TimestampMs {
			idx.entries[n-1].EndOffset = e.EndOffset
		} else {
			idx.entries = append(idx.entries, e)
		}
	}
}

func (idx *TimestampIndex) live() []TimestampEntry {
	if idx == nil || idx.head >= len(idx.entries) {
		return nil
	}
	return idx.entries[idx.head:]
}

// TrimBefore drops entries whose EndOffset <= minOffset so streaming readers
// keep bounded memory while preserving MaxOffset() and Refresh() state.
// Compaction is amortized O(1) per call.
func (idx *TimestampIndex) TrimBefore(minOffset int64) {
	if idx == nil || minOffset <= 0 {
		return
	}
	live := idx.live()
	if len(live) == 0 {
		return
	}
	drop := sort.Search(len(live), func(i int) bool {
		return live[i].EndOffset > minOffset
	})
	if drop == 0 {
		return
	}
	idx.head += drop
	if idx.head >= len(idx.entries) {
		idx.entries = idx.entries[:0]
		idx.head = 0
		return
	}
	if idx.head >= 256 && idx.head*2 >= len(idx.entries) {
		remaining := copy(idx.entries, idx.entries[idx.head:])
		idx.entries = idx.entries[:remaining]
		idx.head = 0
	}
}

// Empty reports whether the index has no timestamp entries.
func (idx *TimestampIndex) Empty() bool { return len(idx.live()) == 0 }

// MaxOffset returns the highest end offset covered by idx, or 0 when empty.
func (idx *TimestampIndex) MaxOffset() int64 {
	if idx == nil {
		return 0
	}
	return idx.maxOffset
}

// At returns the receive timestamp (unix ms) for logical byte offset off, or 0
// if no timestamp entry covers off.
func (idx *TimestampIndex) At(off int64) int64 {
	live := idx.live()
	if len(live) == 0 || off < 0 {
		return 0
	}
	i := 0
	if live[0].EndOffset <= off {
		i = sort.Search(len(live), func(i int) bool {
			return live[i].EndOffset > off
		})
	}
	if i >= len(live) {
		return 0
	}
	return live[i].TimestampMs
}

// SplitChunks splits data (starting at logical byte offset off) along every
// timestamp boundary in idx and invokes fn for each contiguous sub-slice with
// its receive timestamp (0 for bytes not covered by idx).
func (idx *TimestampIndex) SplitChunks(off int64, data []byte, fn func(chunkOff int64, chunk []byte, ts int64) error) error {
	if len(data) == 0 {
		return nil
	}
	live := idx.live()
	if len(live) == 0 {
		return fn(off, data, 0)
	}
	i := 0
	if live[0].EndOffset <= off {
		i = sort.Search(len(live), func(i int) bool {
			return live[i].EndOffset > off
		})
	}
	pos := off
	rem := data
	for len(rem) > 0 {
		if i >= len(live) {
			return fn(pos, rem, 0)
		}
		e := live[i]
		take := min(int64(len(rem)), e.EndOffset-pos)
		if take <= 0 {
			i++
			continue
		}
		if err := fn(pos, rem[:take], e.TimestampMs); err != nil {
			return err
		}
		pos += take
		rem = rem[take:]
		if pos >= e.EndOffset {
			i++
		}
	}
	return nil
}

var _ io.WriteCloser = (*TimestampWriter)(nil)
