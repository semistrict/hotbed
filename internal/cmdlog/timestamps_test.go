package cmdlog

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTimestampWriterAndTailEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cmd.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	var now int64 = 1_700_000_001_000
	tw := NewTimestampWriter(path, f)
	tw.nowFn = func() int64 { return now }

	if _, err := tw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	now = 1_700_000_002_500
	if _, err := tw.Write([]byte("second part ")); err != nil {
		t.Fatal(err)
	}
	now = 1_700_000_003_750
	if _, err := tw.Write([]byte("done\nthird\n")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	entries, cut, err := TailEntries(path, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if cut {
		t.Fatalf("unexpected cut=true")
	}
	want := []LineEntry{
		{Text: "first", ReceivedAt: 1_700_000_001_000},
		{Text: "second part done", ReceivedAt: 1_700_000_003_750},
		{Text: "third", ReceivedAt: 1_700_000_003_750},
	}
	if len(entries) != len(want) {
		t.Fatalf("TailEntries = %+v, want %+v", entries, want)
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Errorf("entry[%d] = %+v, want %+v", i, entries[i], want[i])
		}
	}

	// SplitChunks divides a single read across timestamp boundaries.
	idx, err := ReadTimestamps(path)
	if err != nil {
		t.Fatal(err)
	}
	all, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type chunk struct {
		text string
		ts   int64
	}
	var got []chunk
	if err := idx.SplitChunks(0, all, func(_ int64, p []byte, ts int64) error {
		got = append(got, chunk{text: string(p), ts: ts})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantChunks := []chunk{
		{text: "first\n", ts: 1_700_000_001_000},
		{text: "second part ", ts: 1_700_000_002_500},
		{text: "done\nthird\n", ts: 1_700_000_003_750},
	}
	if len(got) != len(wantChunks) {
		t.Fatalf("SplitChunks = %+v, want %+v", got, wantChunks)
	}
	for i := range wantChunks {
		if got[i] != wantChunks[i] {
			t.Errorf("chunk[%d] = %+v, want %+v", i, got[i], wantChunks[i])
		}
	}

	// Remove deletes both the log and its .ts sidecar.
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tsPath(path)); !os.IsNotExist(err) {
		t.Fatalf("expected .ts sidecar to be removed, stat err = %v", err)
	}
}

func TestRecordIfGrownAndLegacyMissingSidecar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.log")
	if err := os.WriteFile(path, []byte("old-1\nold-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Missing .ts degrades cleanly to 0 timestamps.
	entries, _, err := TailEntries(path, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].ReceivedAt != 0 || entries[1].ReceivedAt != 0 {
		t.Fatalf("legacy entries = %+v, want zero timestamps", entries)
	}

	// RecordIfGrown stamps existing bytes and then subsequent appends.
	if _, err := RecordIfGrown(path, 1_700_000_010_000); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("new-3\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := RecordIfGrown(path, 1_700_000_020_000); err != nil {
		t.Fatal(err)
	}

	entries, _, err = TailEntries(path, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 || entries[0].ReceivedAt != 1_700_000_010_000 || entries[1].ReceivedAt != 1_700_000_010_000 || entries[2].ReceivedAt != 1_700_000_020_000 {
		t.Fatalf("entries after RecordIfGrown = %+v", entries)
	}
}

func TestTimestampIndexRefreshCoalescesAndTrims(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stream.log")
	const ts1, ts2 = int64(1_700_000_100_000), int64(1_700_000_200_000)

	// 10 writes sharing the same millisecond coalesce into 1 entry.
	for i := 1; i <= 10; i++ {
		if err := RecordTimestamp(path, int64(i*4), ts1); err != nil {
			t.Fatal(err)
		}
	}
	idx := &TimestampIndex{}
	if err := idx.Refresh(path); err != nil {
		t.Fatal(err)
	}
	if len(idx.entries) != 1 || idx.entries[0] != (TimestampEntry{EndOffset: 40, TimestampMs: ts1}) {
		t.Fatalf("coalesced entries = %+v, want single [0..40)@ts1", idx.entries)
	}
	if idx.MaxOffset() != 40 || idx.fileBytes != 10*tsRecordSize {
		t.Fatalf("maxOffset=%d fileBytes=%d, want 40 and %d", idx.MaxOffset(), idx.fileBytes, 10*tsRecordSize)
	}

	// TrimBefore drops consumed entries while preserving MaxOffset() and Refresh() cursor.
	idx.TrimBefore(40)
	if len(idx.entries) != 0 || idx.MaxOffset() != 40 {
		t.Fatalf("after TrimBefore(40): entries=%+v maxOffset=%d", idx.entries, idx.MaxOffset())
	}

	// Appending new records reads only the delta and preserves ordering/dedup.
	if err := RecordTimestamp(path, 35, ts2); err != nil { // non-advancing duplicate ignored
		t.Fatal(err)
	}
	if err := RecordTimestamp(path, 50, ts2); err != nil {
		t.Fatal(err)
	}
	if err := RecordTimestamp(path, 60, ts2); err != nil {
		t.Fatal(err)
	}
	if err := idx.Refresh(path); err != nil {
		t.Fatal(err)
	}
	if len(idx.entries) != 1 || idx.entries[0] != (TimestampEntry{EndOffset: 60, TimestampMs: ts2}) {
		t.Fatalf("refreshed entries = %+v, want single [40..60)@ts2", idx.entries)
	}
	if got := idx.At(45); got != ts2 {
		t.Fatalf("At(45) = %d, want %d", got, ts2)
	}
	if idx.MaxOffset() != 60 || idx.fileBytes != 13*tsRecordSize {
		t.Fatalf("after delta refresh: maxOffset=%d fileBytes=%d", idx.MaxOffset(), idx.fileBytes)
	}
}
