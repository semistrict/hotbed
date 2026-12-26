package cmdlog

import (
	"bytes"
	"fmt"
	"os"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// A log goes elsewhere (to the controller, to the worker its run moves to)
// in chunks: its bytes, by when they were received, and in place of those it
// dropped a marker whose offsets span more than its data.

// ReadChunks reads the log at path, open as f, from off into buf, as at most
// limit chunks, and returns where to read on from: off when there is nothing
// to read yet. idx has the log's timestamps from off on, and is refreshed as
// the log grows. Every recorder writes a byte before its timestamp
// (TimestampWriter, RecordIfGrown), so bytes without one wait for theirs
// unless the log is complete: a chunk's timestamp is kept for good.
func ReadChunks(f *os.File, path string, off int64, buf []byte, limit int, idx *TimestampIndex, complete bool) ([]*pb.CommandOutputChunk, int64, error) {
	data, next, dropped, err := ReadChunk(f, path, off, buf)
	if err != nil || len(data) == 0 {
		return nil, off, err
	}
	if dropped {
		return []*pb.CommandOutputChunk{{Offset: off, NextOffset: next, Data: bytes.Clone(data)}}, next, nil
	}
	if next > idx.MaxOffset() {
		_ = idx.Refresh(path)
	}
	if !complete {
		data = data[:min(int64(len(data)), max(0, idx.MaxOffset()-off))]
	}
	var chunks []*pb.CommandOutputChunk
	next = off
	_ = idx.SplitChunks(off, data, func(at int64, chunk []byte, ts int64) error {
		if len(chunks) >= limit {
			return errChunkLimit
		}
		next = at + int64(len(chunk))
		chunks = append(chunks, &pb.CommandOutputChunk{Offset: at, NextOffset: next, ReceivedAt: ts, Data: bytes.Clone(chunk)})
		return nil
	})
	return chunks, next, nil
}

var errChunkLimit = fmt.Errorf("as many chunks as asked for")

// AppendChunks adds chunks of a log kept elsewhere (ReadChunks) to its copy
// at path. They go on from where the copy ends; ones from byte 0 start it
// anew. What the log dropped, its copy has dropped too.
func AppendChunks(path string, chunks []*pb.CommandOutputChunk) error {
	if len(chunks) == 0 {
		return nil
	}
	if chunks[0].Offset == 0 {
		if err := Remove(path); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	at := st.Size()
	for _, c := range chunks {
		if c.Offset != at {
			return fmt.Errorf("%s ends at byte %d, and the next chunk starts at %d", path, at, c.Offset)
		}
		at = c.NextOffset
		if int64(len(c.Data)) != c.NextOffset-c.Offset {
			if err := appendDropped(f, path, Dropped{From: c.Offset, To: c.NextOffset}); err != nil {
				return err
			}
			continue
		}
		if _, err := f.WriteAt(c.Data, c.Offset); err != nil {
			return err
		}
		if err := RecordTimestamp(path, c.NextOffset, c.ReceivedAt); err != nil {
			return err
		}
	}
	return f.Close()
}

// appendDropped has the log at path, open as f, go on with bytes dropped. A
// log drops one range: with one dropped before, what is between them goes too.
func appendDropped(f *os.File, path string, d Dropped) error {
	before, err := ReadDropped(path)
	if err != nil {
		return err
	}
	if before.Bytes() > 0 {
		d.From = before.From
	}
	if err := writeDropped(path, d); err != nil {
		return err
	}
	return f.Truncate(d.To)
}
