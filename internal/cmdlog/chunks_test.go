package cmdlog

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// readChunks is the log at path from off on, read size bytes at a time.
func readChunks(t *testing.T, path string, off int64, size, limit int) []*pb.CommandOutputChunk {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	idx, err := ReadTimestampsFrom(path, off)
	if err != nil {
		t.Fatal(err)
	}
	var all []*pb.CommandOutputChunk
	for {
		chunks, next, err := ReadChunks(f, path, off, make([]byte, size), limit, idx, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(chunks) == 0 {
			return all
		}
		if len(chunks) > limit || chunks[0].Offset != off || chunks[len(chunks)-1].NextOffset != next {
			t.Fatalf("read %d chunks from %d to %d, of at most %d from %d to %d", len(chunks), chunks[0].Offset, chunks[len(chunks)-1].NextOffset, limit, off, next)
		}
		all, off = append(all, chunks...), next
	}
}

// A log copied in parts reads as the one it is a copy of, though that one
// drops more of its middle meanwhile, and goes on from where it is.
func TestCopiedLogReadsTheSame(t *testing.T) {
	dir := t.TempDir()
	path, copied := filepath.Join(dir, "a.log.kept"), filepath.Join(dir, "b.log.kept")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := NewTimestampWriter(path, f)
	now := int64(1000)
	w.nowFn = func() int64 { now++; return now }
	limit := Limit{Head: 1 << 20, Tail: 1 << 20}
	write := func(mib int) {
		t.Helper()
		for i := range mib << 2 {
			if _, err := w.Write(bytes.Repeat([]byte{byte('a' + i%26)}, 1<<18)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Compact(path, limit); err != nil {
			t.Fatal(err)
		}
	}

	write(6)
	ahead := readChunks(t, path, 0, 300<<10, 100)
	if err := AppendChunks(copied, ahead[:len(ahead)/2]); err != nil {
		t.Fatal(err)
	}
	write(4) // and what was read of it so far is partly dropped since
	at := ahead[len(ahead)/2-1].NextOffset
	for _, c := range readChunks(t, path, at, 100<<10, 3) {
		if err := AppendChunks(copied, []*pb.CommandOutputChunk{c}); err != nil {
			t.Fatal(err)
		}
	}
	want, got := readChunks(t, path, 0, 1<<20, 100), readChunks(t, copied, 0, 1<<20, 100)
	if !proto.Equal(&pb.PushCommandOutputRequest{Chunks: want}, &pb.PushCommandOutputRequest{Chunks: got}) {
		t.Errorf("the copy has %d chunks, the log %d, and they differ", len(got), len(want))
	}
	if d, err := ReadDropped(copied); err != nil || d.Bytes() < 7<<20 {
		t.Errorf("the copy dropped %v, %v", d, err)
	}

	// One that does not go on from its end is refused, and one from the
	// start is another copy.
	if err := AppendChunks(copied, []*pb.CommandOutputChunk{{Offset: 5, NextOffset: 6, Data: []byte("x")}}); err == nil {
		t.Error("a chunk from the middle of the copy was taken")
	}
	if err := AppendChunks(copied, []*pb.CommandOutputChunk{{NextOffset: 3, ReceivedAt: 7, Data: []byte("new")}}); err != nil {
		t.Fatal(err)
	}
	if got := readChunks(t, copied, 0, 100, 100); len(got) != 1 || string(got[0].Data) != "new" || got[0].ReceivedAt != 7 {
		t.Errorf("a copy started anew has %v", got)
	}
}
