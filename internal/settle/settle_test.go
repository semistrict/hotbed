package settle

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{"plain log passes line for line", "one\ntwo\n\nfour\n", []string{"one", "two", "", "four"}},
		{"no final newline", "one\ntwo", []string{"one", "two"}},
		{"empty", "", nil},
		{"carriage-return progress keeps its last state", "  10%\r  55%\r 100% done\n", []string{" 100% done"}},
		{"a shorter redraw over a longer one needs an erase", "downloading 9999 KB\r\x1b[Kdone\n", []string{"done"}},
		{"without the erase the tail of the old text stays, as on a terminal", "abcdef\rXY\n", []string{"XYcdef"}},
		{"colors go", "\x1b[1;31merror\x1b[0m: bad\n", []string{"error: bad"}},
		{"OSC titles and hyperlinks go", "\x1b]0;title\x07\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\\n", []string{"link"}},
		{"multi-line progress redrawn by cursor up", "a: 1%\nb: 1%\n\x1b[2Aa: 100%\n\x1b[Kb: 100%\n", []string{"a: 100%", "b: 100%"}},
		{"cursor up then erase below clears the redrawn rows", "x\nprogress 1\nprogress 2\n\x1b[2A\x1b[Jfinal\n", []string{"x", "final"}},
		{"backspace spinner", "working |\b/\b-\b\\\bdone\n", []string{"working done"}},
		{"tabs move to the next stop", "a\tb\n", []string{"a       b"}},
		{"private modes change nothing seen", "\x1b[?25lhidden cursor\x1b[?25h\n", []string{"hidden cursor"}},
		{"UTF-8 passes", "héllo → ✓\n", []string{"héllo → ✓"}},
		{"column move", "abc\x1b[1GX\n", []string{"Xbc"}},
		{"trailing spaces trim", "padded   \n", []string{"padded"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Lines([]byte(tc.in)); !slices.Equal(got, tc.want) {
				t.Errorf("Lines(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Writes split anywhere, even inside an escape sequence or a rune, settle
// the same as one write.
func TestSplitWrites(t *testing.T) {
	in := []byte("\x1b[1;32mok\x1b[0m héllo ✓\r\x1b[Kfinal ✓\n\x1b]0;t\x07next\n")
	want := Lines(in)
	for cut := 1; cut < len(in); cut++ {
		var got []string
		s := New(func(l string) { got = append(got, l) })
		s.Write(in[:cut])
		s.Write(in[cut:])
		s.Flush()
		if !slices.Equal(got, want) {
			t.Fatalf("split at %d: %q, want %q", cut, got, want)
		}
	}
}

// Rows past the window settle as they scroll out, in order, and the live
// window shows what a reader sees now.
func TestWindowSettles(t *testing.T) {
	var emitted []string
	s := New(func(l string) { emitted = append(emitted, l) })
	var b strings.Builder
	for i := range Window + 10 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	b.WriteString("progress 50%")
	s.Write([]byte(b.String()))
	if len(emitted) != 11 || emitted[0] != "line 0" || emitted[10] != "line 10" {
		t.Fatalf("emitted %d rows, first %q last %q; want the 11 that scrolled out", len(emitted), emitted[0], emitted[len(emitted)-1])
	}
	rows := s.Rows()
	if rows[len(rows)-1] != "progress 50%" || rows[0] != "line 11" {
		t.Fatalf("live rows %q … %q, want line 11 … progress 50%%", rows[0], rows[len(rows)-1])
	}
	// Moving up past the window cannot reach a settled row.
	s.Write([]byte("\x1b[999A\r\x1b[Kchanged\n"))
	s.Flush()
	if emitted[11] != "changed" {
		t.Fatalf("the window's top row after a long cursor up = %q, want it changed", emitted[11])
	}
}

// A cursor move to a huge column, or a line with no end, cannot grow a row
// past MaxCols.
func TestRowsAreBounded(t *testing.T) {
	for _, in := range []string{
		"\x1b[1099511627776Gx\n",
		"\x1b[9223372036854775807Cx\n",
		strings.Repeat("y", MaxCols+100) + "\n",
		"\t" + strings.Repeat("\x1b[99999999Cz", 3) + "\n",
	} {
		lines := Lines([]byte(in))
		if len(lines) != 1 || len([]rune(lines[0])) > MaxCols {
			t.Errorf("Lines(%.30q…) = %d lines, first %d runes; want one, at most %d", in, len(lines), len([]rune(lines[0])), MaxCols)
		}
	}
}

// A tool that saves the cursor, draws a status line at the bottom of its
// screen, and restores the cursor leaves the log lines it wrote as they
// were, and goes on below them.
func TestStatusLineDrawnWithSaveAndRestore(t *testing.T) {
	var b strings.Builder
	b.WriteString("one\ntwo\n")
	b.WriteString("\x1b7\x1b[50;1H\x1b[Kbuilding 3/9\x1b8")
	b.WriteString("three\n")
	b.WriteString("\x1b[s\x1b[50;1H\x1b[K\x1b[u")
	got := Lines([]byte(b.String()))
	want := []string{"one", "two", "three"}
	// The status row the tool cleared is blank at the screen's bottom.
	for len(got) > len(want) && got[len(got)-1] == "" {
		got = got[:len(got)-1]
	}
	if !slices.Equal(got, want) {
		t.Errorf("Lines = %q, want %q", got, want)
	}
}

// A TTY tool like cargo-nextest/indicatif pads each progress row to the PTY
// width without writing '\n', relying on VT100 DECAWM auto-wrap, and redraws
// its progress block with CSI n A / CSI 2 K. With cols set, settled output
// wraps onto distinct rows so FAIL lines survive progress redraws instead of
// collapsing onto row 0 and being erased.
func TestPendingWrapPreservesNextestFailLines(t *testing.T) {
	pad := func(s string) string {
		if len(s) >= ScreenCols {
			return s[:ScreenCols]
		}
		return s + strings.Repeat(" ", ScreenCols-len(s))
	}
	var b strings.Builder
	// Initial 3-row progress block (no newlines, relying on 200-col wrap).
	b.WriteString(pad("   Running [ 00:00:01] 0/2: 2 running"))
	b.WriteString(pad("   [ 00:00:01] crate::test_a"))
	b.WriteString(pad("   [ 00:00:01] crate::test_b"))
	// Erase the 3-row progress block, emit a FAIL line, then redraw 2-row block.
	b.WriteString("\x1b[2A\r\x1b[2K\x1b[1B\x1b[2K\x1b[1B\x1b[2K\x1b[2A")
	b.WriteString("\x1b[1;31m        FAIL\x1b[0m [   0.042s] (1/2) crate::test_a\r\n")
	b.WriteString("  stderr: assertion `left == right` failed\r\n")
	b.WriteString(pad("   Running [ 00:00:02] 1/2: 1 running, 1 failed"))
	b.WriteString(pad("   [ 00:00:02] crate::test_b"))
	// Final erase of the 2-row block and summary.
	b.WriteString("\x1b[1A\r\x1b[2K\x1b[1B\x1b[2K\x1b[1A")
	b.WriteString("     Summary [   0.100s] 2 tests run: 1 passed, 1 failed\r\n")

	var got []string
	s := NewCols(ScreenCols, func(l string) { got = append(got, l) })
	s.Write([]byte(b.String()))
	s.Flush()

	want := []string{
		"        FAIL [   0.042s] (1/2) crate::test_a",
		"  stderr: assertion `left == right` failed",
		"     Summary [   0.100s] 2 tests run: 1 passed, 1 failed",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("NewCols(%d) settled =\n%q\nwant =\n%q", ScreenCols, got, want)
	}
}

func TestScreenSteadyStateRecyclesRowsAndParsesCSIZeroAlloc(t *testing.T) {
	// Warm the 64-row sliding window, then verify steady-state ASCII line
	// emission does only 1 alloc per line (the emitted Go string itself), with
	// zero []rune or CSI parameter allocations.
	s := New(func(string) {})
	lineBytes := []byte("\x1b[32mCompiling\x1b[0m crate_name v0.1.0 (/work/repo)\n")
	for range Window + 10 {
		s.Write(lineBytes)
	}
	allocs := testing.AllocsPerRun(200, func() {
		s.Write(lineBytes)
	})
	if allocs > 1 {
		t.Fatalf("steady-state Write(lineBytes) allocs = %v, want <= 1", allocs)
	}
	if allocs := testing.AllocsPerRun(200, func() {
		if got := csiParam([]byte("12;34"), 1, 1); got != 34 {
			t.Fatalf("csiParam = %d, want 34", got)
		}
	}); allocs != 0 {
		t.Fatalf("csiParam allocs = %v, want 0", allocs)
	}

	// Verify putASCII handles cursor-back overwrite and cursor-forward padding.
	got := Lines([]byte("abcdef\rXY\x1b[2CZ\n"))
	if !slices.Equal(got, []string{"XYcdZf"}) {
		t.Fatalf("overwrite/pad = %q, want [XYcdZf]", got)
	}

	// Steady-state TTY (cols > 0) ASCII line emission also does <= 1 alloc/line
	// and preserves VT100 DECAWM pending-wrap across exact-width and multi-wrap runs.
	tty := NewCols(ScreenCols, func(string) {})
	for range Window + 10 {
		tty.Write(lineBytes)
	}
	if ttyAllocs := testing.AllocsPerRun(200, func() {
		tty.Write(lineBytes)
	}); ttyAllocs > 1 {
		t.Fatalf("steady-state TTY Write(lineBytes) allocs = %v, want <= 1", ttyAllocs)
	}
	var wrapped []string
	w := NewCols(5, func(l string) { wrapped = append(wrapped, l) })
	w.Write([]byte("abcde\n"))     // exact width + newline -> single row, no blank line
	w.Write([]byte("1234567890X")) // 11 chars -> 5 + 5 + 1
	w.Flush()
	if want := []string{"abcde", "12345", "67890", "X"}; !slices.Equal(wrapped, want) {
		t.Fatalf("putASCIIWrap = %q, want %q", wrapped, want)
	}
}
