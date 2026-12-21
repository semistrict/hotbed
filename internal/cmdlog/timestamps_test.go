package cmdlog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestReadTimestampsFromBinarySearchAndLazyTrim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.log")
	const total = 600 // > tsBinarySearchMinRecords (256)
	const baseTs = int64(1_700_000_000_000)

	// Write 600 records (offset 10, 20, ..., 6000) with distinct timestamps every 2 records
	// plus an out-of-order raced duplicate near the middle.
	f, err := os.OpenFile(tsPath(path), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	var rec [tsRecordSize]byte
	for i := 1; i <= total; i++ {
		encodeTimestampEntry(&rec, int64(i*10), baseTs+int64(i/2)*100)
		if _, err := f.Write(rec[:]); err != nil {
			t.Fatal(err)
		}
		if i == 400 {
			// Simulate a raced recorder writing an older offset right after 4000.
			encodeTimestampEntry(&rec, 3980, baseTs+999_999)
			if _, err := f.Write(rec[:]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	full, err := ReadTimestamps(path)
	if err != nil {
		t.Fatal(err)
	}

	// Probe exact boundaries, mid-record offsets, around the raced duplicate, and past EOF.
	for _, minOff := range []int64{0, 1, 10, 3990, 3995, 4000, 4005, 5950, 5999, 6000, 9999} {
		sub, err := ReadTimestampsFrom(path, minOff)
		if err != nil {
			t.Fatalf("ReadTimestampsFrom(%d): %v", minOff, err)
		}
		if sub.MaxOffset() != full.MaxOffset() {
			t.Fatalf("minOff=%d: MaxOffset=%d, want %d", minOff, sub.MaxOffset(), full.MaxOffset())
		}
		if sub.fileBytes != full.fileBytes {
			t.Fatalf("minOff=%d: fileBytes=%d, want %d", minOff, sub.fileBytes, full.fileBytes)
		}
		for off := minOff; off <= 6010; off += 5 {
			if got, want := sub.At(off), full.At(off); got != want {
				t.Fatalf("minOff=%d At(%d) = %d, want %d", minOff, off, got, want)
			}
		}
	}

	// Tail read on large sidecar only loads a small tail slice, not all 300+ coalesced entries.
	tailIdx, err := ReadTimestampsFrom(path, 5950)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(tailIdx.live()); got > 10 {
		t.Fatalf("ReadTimestampsFrom(5950) kept %d entries, want <= 10", got)
	}

	// Appending after ReadTimestampsFrom works seamlessly via Refresh().
	if err := RecordTimestamp(path, 6050, baseTs+90_000); err != nil {
		t.Fatal(err)
	}
	if err := tailIdx.Refresh(path); err != nil {
		t.Fatal(err)
	}
	if got := tailIdx.At(6020); got != baseTs+90_000 {
		t.Fatalf("At(6020) after Refresh = %d, want %d", got, baseTs+90_000)
	}

	// Exercise lazy head advancement and compaction in TrimBefore across the full index.
	if err := full.Refresh(path); err != nil {
		t.Fatal(err)
	}
	for step := int64(20); step <= 6040; step += 20 {
		full.TrimBefore(step)
		if got, want := full.At(step), baseTs+int64((step/10+1)/2)*100; step < 6000 && got != want {
			t.Fatalf("after TrimBefore(%d): At(%d) = %d, want %d", step, step, got, want)
		}
	}
	full.TrimBefore(6050)
	if !full.Empty() || full.head != 0 || full.MaxOffset() != 6050 {
		t.Fatalf("after full trim: empty=%t head=%d maxOffset=%d", full.Empty(), full.head, full.MaxOffset())
	}
}

func TestTailEntriesMatchesFullTimestampsOnLargeLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "many.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	var now int64 = 1_700_000_000_000
	tw := NewTimestampWriter(path, f)
	tw.nowFn = func() int64 { return now }

	const lines = 400 // > tsBinarySearchMinRecords
	wantTs := make([]int64, lines)
	for i := 0; i < lines; i++ {
		now += 10
		wantTs[i] = now
		if _, err := tw.Write([]byte("line-payload\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	entries, cut, err := TailEntries(path, 15, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if cut || len(entries) != 15 {
		t.Fatalf("TailEntries = %d entries (cut=%t), want 15", len(entries), cut)
	}
	for i, e := range entries {
		want := wantTs[lines-15+i]
		if e.Text != "line-payload" || e.ReceivedAt != want {
			t.Fatalf("entry[%d] = %+v, want text=line-payload ts=%d", i, e, want)
		}
	}

	// Tail returns identical text without needing timestamps.
	plain, cut, err := Tail(path, 15, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if cut || len(plain) != 15 {
		t.Fatalf("Tail = %d lines (cut=%t), want 15", len(plain), cut)
	}
	for i, line := range plain {
		if line != "line-payload" {
			t.Fatalf("plain[%d] = %q, want line-payload", i, line)
		}
	}
}

func TestReadTimestampsChunkedAndMultiSegmentTailEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chunked.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	var now int64 = 1_700_000_000_000
	tw := NewTimestampWriter(path, f)
	tw.nowFn = func() int64 { return now }

	// > 5000 distinct timestamp records (> 80 KiB .ts sidecar, spanning > 1 64 KiB chunk)
	// and > 200 KiB of CRLF log lines (spanning multiple 64 KiB tail read chunks).
	const totalLines = 5200
	wantTs := make([]int64, totalLines)
	payload := strings.Repeat("x", 32)
	for i := range totalLines {
		now += 5
		wantTs[i] = now
		if _, err := fmt.Fprintf(tw, "line-%05d-%s\r\n", i, payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// ReadTimestamps streams across multiple 64 KiB chunks.
	full, err := ReadTimestamps(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.live()) != totalLines {
		t.Fatalf("full entries = %d, want %d", len(full.live()), totalLines)
	}

	// TailEntries spans multiple 64 KiB chunks (2500 lines ~ 115 KiB) with CRLF trimmed.
	const tailN = 2500
	entries, cut, err := TailEntries(path, tailN, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if cut || len(entries) != tailN {
		t.Fatalf("TailEntries = %d entries (cut=%t), want %d", len(entries), cut, tailN)
	}
	for i, e := range entries {
		lineIdx := totalLines - tailN + i
		wantText := fmt.Sprintf("line-%05d-%s", lineIdx, payload)
		if e.Text != wantText || e.ReceivedAt != wantTs[lineIdx] {
			t.Fatalf("entry[%d] = %+v, want text=%q ts=%d", i, e, wantText, wantTs[lineIdx])
		}
	}

	// Simulate a dropped range in the middle of the tail to exercise synthetic
	// marker segments alongside multi-chunk real segments in segLocator.
	lineLen := int64(len(fmt.Sprintf("line-00000-%s\r\n", payload)))
	dropFrom := int64(totalLines-20) * lineLen
	dropTo := int64(totalLines-10) * lineLen
	if err := writeDropped(path, Dropped{From: dropFrom, To: dropTo}); err != nil {
		t.Fatal(err)
	}
	droppedEntries, cut, err := TailEntries(path, 25, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if cut || len(droppedEntries) != 25 {
		t.Fatalf("dropped TailEntries = %d (cut=%t), want 25", len(droppedEntries), cut)
	}
	// Last 10 lines come after dropTo, preceded by the synthetic marker (ts=0), preceded by lines before dropFrom.
	markerIdx := len(droppedEntries) - 11
	if droppedEntries[markerIdx].ReceivedAt != 0 || !strings.HasPrefix(droppedEntries[markerIdx].Text, "[hotbed:") {
		t.Fatalf("marker entry = %+v, want dropped marker with ts=0", droppedEntries[markerIdx])
	}
	if got, want := droppedEntries[markerIdx-1].ReceivedAt, wantTs[totalLines-21]; got != want {
		t.Fatalf("entry before marker ts=%d, want %d", got, want)
	}
	if got, want := droppedEntries[markerIdx+1].ReceivedAt, wantTs[totalLines-10]; got != want {
		t.Fatalf("entry after marker ts=%d, want %d", got, want)
	}
}

func TestParseDropped(t *testing.T) {
	valid := []struct {
		in   string
		want Dropped
	}{
		{"0 0\n", Dropped{0, 0}},
		{"1048576 2097152\n", Dropped{1048576, 2097152}},
		{"  10   20 \r\n", Dropped{10, 20}},
	}
	for _, tc := range valid {
		got, ok := parseDropped([]byte(tc.in))
		if !ok || got != tc.want {
			t.Errorf("parseDropped(%q) = (%+v, %t), want (%+v, true)", tc.in, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"", "10\n", "-1 10\n", "20 10\n", "10 20 extra\n", "abc def\n"} {
		if got, ok := parseDropped([]byte(bad)); ok {
			t.Errorf("parseDropped(%q) = (%+v, true), want false", bad, got)
		}
	}
}
