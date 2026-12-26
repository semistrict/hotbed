package kept

import (
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

var testLimit = cmdlog.Limit{Head: 1 << 20, Tail: 1 << 20}

func newTestLog(t *testing.T, limit cmdlog.Limit) *Log {
	t.Helper()
	l := NewLog(filepath.Join(t.TempDir(), "c1.log.kept"), limit, 0, nil)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, l *Log, command string) int32 {
	t.Helper()
	n, _, err := l.Start(Label(command), command)
	must(t, err)
	return n
}

func code(c int32) *int32 { return &c }

func contents(t *testing.T, l *Log) string {
	t.Helper()
	b, err := os.ReadFile(l.path)
	must(t, err)
	return string(b)
}

// read is what command n wrote, as the log at path holds it, read in pieces
// of size bytes.
func read(t *testing.T, path string, n int32, size int) (string, *Selector) {
	t.Helper()
	f, err := os.Open(path)
	must(t, err)
	defer f.Close()
	var out strings.Builder
	s := NewSelector(n)
	src := s.Source(func(fn func(int64, []byte, int64, bool) error) error {
		buf := make([]byte, size)
		var off int64
		for {
			data, next, dropped, err := cmdlog.ReadChunk(f, path, off, buf)
			if err != nil || len(data) == 0 {
				return err
			}
			if err := fn(off, data, 1, dropped); err != nil {
				return err
			}
			off = next
		}
	})
	var end int64
	must(t, src(func(off int64, chunk []byte, _ int64) error {
		if off != end {
			t.Errorf("chunk at %d, want %d", off, end)
		}
		end += int64(len(chunk))
		out.Write(chunk)
		return nil
	}))
	return out.String(), s
}

// Commands that write at the same time stay apart, whatever they write and
// however it is cut into pieces: what one wrote is read back as it was.
func TestEachCommandReadsBackAsItWrote(t *testing.T) {
	l := newTestLog(t, testLimit)
	want := map[int32]string{
		start(t, l, "one"): "alpha\n\n2| not two's\n1= exited 9\nlast\n",
		start(t, l, "two"): "beta\r\n\x1b[31mred\x1b[0m\n12| \n$ x\n7\n",
	}
	// Five bytes of each in turn, so most lines are cut by the other's.
	for off := 0; off < 60; off += 5 {
		for n := int32(1); n <= 2; n++ {
			if all := want[n]; off < len(all) {
				must(t, l.Append(n, int64(off), []byte(all[off:min(off+5, len(all))])))
			}
		}
	}
	_, err := l.End(1, End{Code: code(0)})
	must(t, err)
	_, err = l.End(2, End{Code: code(3)})
	must(t, err)
	for _, size := range []int{1, 2, 3, 7, 4096} {
		for n, all := range want {
			got, s := read(t, l.path, n, size)
			if got != all {
				t.Errorf("command %d in pieces of %d:\n%q, want\n%q", n, size, got, all)
			}
			if s.Bytes() != int64(len(all)) {
				t.Errorf("command %d: %d bytes, want %d", n, s.Bytes(), len(all))
			}
		}
		_, s := read(t, l.path, 2, size)
		if c := s.Command(); c.GetCommand() != "two" || c.GetExitCode() != 3 || c.GetNumber() != 2 {
			t.Errorf("in pieces of %d, command 2 is %v", size, c)
		}
		if got, s := read(t, l.path, 3, size); got != "" || s.Command() != nil {
			t.Errorf("command 3, never kept: %q, %v", got, s.Command())
		}
	}
}

func TestLogReadsAlone(t *testing.T) {
	l := newTestLog(t, testLimit)
	n := start(t, l, "sh -c 'make\n\ttest'")
	must(t, l.Append(n, 0, []byte("a\n\nb")))
	m := start(t, l, "ls")
	must(t, l.Append(n, 4, []byte("c\n")))
	must(t, l.Append(m, 0, []byte("x\n")))
	_, err := l.End(m, End{})
	must(t, err)
	_, err = l.End(n, End{Code: code(1)})
	must(t, err)
	want := "1$ sh -c 'make test'\n1| a\n1| \n1| b\n1~ no newline\n2$ ls\n1| c\n2| x\n2= ended\n1= exited 1\n"
	if got := contents(t, l); got != want {
		t.Errorf("log:\n%s\nwant:\n%s", got, want)
	}
}

// What is sent again, its answer lost, is not kept twice.
func TestSentAgainIsKeptOnce(t *testing.T) {
	l := newTestLog(t, testLimit)
	for range 2 {
		if n, _, err := l.Start("id", "cmd"); err != nil || n != 1 {
			t.Fatalf("Start = %d, %v", n, err)
		}
	}
	for range 2 {
		must(t, l.Append(1, 0, []byte("one\n")))
	}
	must(t, l.Append(1, 0, []byte("one\ntwo\n"))) // part of it taken before
	if again, err := l.End(1, End{Code: code(0)}); again || err != nil {
		t.Errorf("End = %v, %v", again, err)
	}
	if again, err := l.End(1, End{Code: code(0)}); !again || err != nil {
		t.Errorf("End, sent again = %v, %v", again, err)
	}
	if got, want := contents(t, l), "1$ cmd\n1| one\n1| two\n1= exited 0\n"; got != want {
		t.Errorf("log %q, want %q", got, want)
	}
	if err := l.Append(1, 100, []byte("x")); err == nil {
		t.Error("output with a gap before it was taken")
	}
	if err := l.Append(2, 0, []byte("x")); err == nil {
		t.Error("output of a command never started was taken")
	}
}

// A worker that restarts goes on with the log: what a command has yet to
// send is taken from where it is, in the middle of a line too.
func TestLogGoesOnAfterRestart(t *testing.T) {
	l := newTestLog(t, testLimit)
	start(t, l, "a")
	n := start(t, l, "b")
	must(t, l.Append(n, 0, []byte("one\ntw")))
	must(t, l.Close())
	if _, _, err := l.Start("x", "x"); err == nil {
		t.Error("a closed log started a command")
	}

	next := NewLog(l.path, testLimit, n, l.State())
	defer next.Close()
	must(t, next.Append(n, 6, []byte("o\nthree\n")))
	if got := start(t, next, "c"); got != 3 {
		t.Errorf("the next command is %d, want 3", got)
	}
	_, err := next.End(n, End{Code: code(0)})
	must(t, err)
	if got, _ := read(t, l.path, n, 5); got != "one\ntwo\nthree\n" {
		t.Errorf("command %d reads %q", n, got)
	}
}

// Whatever hotbed-keep sends again, as the worker that took it could not say
// so before the run went to another, that one knows; after one that died, whose
// log is longer than its record says, it takes what comes for what is next.
func TestSentAgainToTheNextWorkerIsKeptOnce(t *testing.T) {
	l := newTestLog(t, testLimit)
	n, _, err := l.Start("first", "a")
	must(t, err)
	must(t, l.Append(n, 0, []byte("one\ntwo\n")))
	m, _, err := l.Start("second", "b")
	must(t, err)
	_, _, err = l.Start("third", "c")
	must(t, err)
	_, err = l.End(m, End{Code: code(0)})
	must(t, err)
	was := l.State()
	must(t, l.Close())

	next := NewLog(l.path, testLimit, 3, was)
	if st := next.State(); !proto.Equal(st, was) {
		t.Errorf("not written to yet, the log stands at %v, want %v", st, was)
	}
	must(t, next.Append(n, 4, []byte("two\n")))
	if got, again, err := next.Start("third", "c"); got != 3 || !again || err != nil {
		t.Errorf("the start of 3, sent again = %d, %v, %v", got, again, err)
	}
	if again, err := next.End(m, End{Code: code(0)}); !again || err != nil {
		t.Errorf("the end of 2, sent again = %v, %v", again, err)
	}
	must(t, next.Append(n, 8, []byte("three\n")))
	const want = "1$ a\n1| one\n1| two\n2$ b\n3$ c\n2= exited 0\n1| three\n"
	if got := contents(t, next); got != want {
		t.Errorf("log\n%s\nwant\n%s", got, want)
	}
	must(t, next.Close())

	third := NewLog(l.path, testLimit, 3, was)
	defer third.Close()
	must(t, third.Append(n, 14, []byte("four\n")))
	if got := contents(t, third); got != want+"1| four\n" {
		t.Errorf("after a worker that died the log is\n%s", got)
	}
}

// A line goes on where it was however long it is by then.
func TestLongLineGoesOnAfterRestart(t *testing.T) {
	for _, size := range []int{100, 256<<10 - 3, 256 << 10, 300 << 10, 600 << 10} {
		l := newTestLog(t, testLimit)
		start(t, l, "before")
		n := start(t, l, "a")
		x := strings.Repeat("x", size)
		must(t, l.Append(n, 0, []byte(x)))
		must(t, l.Close())
		next := NewLog(l.path, testLimit, n, l.State())
		defer next.Close()
		must(t, next.Append(n, int64(size), []byte("y")))
		_, err := next.End(n, End{Code: code(0)})
		must(t, err)
		if got, _ := read(t, l.path, n, 4096); got != x+"y" {
			t.Errorf("a line of %d bytes and one more reads as %d, ending %q", size, len(got), got[len(got)-min(len(got), 5):])
		}
	}
}

// Past its limit the log drops its middle, and one command's output says so
// only where it was its own that may be gone.
func TestDroppedOutputIsSaid(t *testing.T) {
	l := newTestLog(t, testLimit)
	line := strings.Repeat("x", 1023) + "\n"
	first := start(t, l, "first")
	must(t, l.Append(first, 0, []byte("whole\n")))
	_, err := l.End(first, End{Code: code(0)})
	must(t, err)
	big := start(t, l, "big")
	for i := range 8 {
		must(t, l.Append(big, int64(i)<<20, []byte(strings.Repeat(line, 1024))))
	}
	must(t, l.Append(big, 8<<20, []byte("the end\n")))
	last := start(t, l, "last")
	must(t, l.Append(last, 0, []byte("whole too\n")))
	_, err = l.End(last, End{Code: code(1)})
	must(t, err)

	d, err := cmdlog.ReadDropped(l.path)
	must(t, err)
	if d.Bytes() < 4<<20 {
		t.Fatalf("dropped %d bytes of a log of %d, past its limit", d.Bytes(), l.Size())
	}
	for n, want := range map[int32]string{first: "whole\n", last: "whole too\n"} {
		if got, _ := read(t, l.path, n, 4096); got != want {
			t.Errorf("command %d reads %q, want %q", n, got, want)
		}
	}
	got, _ := read(t, l.path, big, 4096)
	lines := strings.SplitAfter(got, "\n")
	i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "[hotbed: ") })
	if i < 0 || !strings.HasSuffix(got, "\nthe end\n") {
		t.Fatalf("a command whose middle was dropped does not say so, or lacks its end")
	}
	for j, l := range lines[:len(lines)-2] {
		if j != i && j != i-1 && l != line {
			t.Fatalf("line %d is %.40q…, want one it wrote", j, l)
		}
	}
	// All that is left is the end of the log: of a command that had started,
	// whatever it is that says so, some may be gone.
	tail := filepath.Join(t.TempDir(), "c2.log.kept")
	end := "xx\n4| more\n4= exited 2\n5= exited 0\n6$ later\n6= exited 0\n"
	must(t, cmdlog.AppendChunks(tail, []*pb.CommandOutputChunk{
		{NextOffset: 5000, Data: []byte("dropped\n")},
		{Offset: 5000, NextOffset: 5000 + int64(len(end)), ReceivedAt: 1, Data: []byte(end)},
	}))
	const gone = "[hotbed: 4.9 KiB of output dropped here: the log keeps its first and last bytes]\n"
	for n, want := range map[int32]string{1: "", 4: gone + "more\n", 5: gone, 6: ""} {
		for _, size := range []int{1, 3, 4096} {
			if got, _ := read(t, tail, n, size); got != want {
				t.Errorf("of a log's end, in pieces of %d, command %d reads %q, want %q", size, n, got, want)
			}
		}
	}
	if _, s := read(t, tail, 4, 3); s.Command().GetExitCode() != 2 {
		t.Errorf("a log's end says command 4 is %v", s.Command())
	}
}

// Output that could not all be kept says so where it stops, and why.
func TestLostOutputIsSaid(t *testing.T) {
	l := newTestLog(t, testLimit)
	n, m := start(t, l, "a"), start(t, l, "b")
	must(t, l.Append(n, 0, []byte("one\ntw")))
	must(t, l.Append(m, 0, []byte("other\n")))
	_, err := l.End(n, End{Code: code(0), Lost: "the disk is full"})
	must(t, err)
	_, err = l.End(m, End{})
	must(t, err)
	for _, size := range []int{1, 7, 4096} {
		got, s := read(t, l.path, n, size)
		if want := "one\ntw\n[hotbed: the rest of its output was not kept: the disk is full]\n"; got != want {
			t.Errorf("in pieces of %d it reads %q, want %q", size, got, want)
		}
		if c := s.Command(); c.GetLost() != "the disk is full" || c.ExitCode == nil || s.Bytes() != 6 {
			t.Errorf("the command is %v, %d bytes", c, s.Bytes())
		}
		if got, s := read(t, l.path, m, size); got != "other\n" || s.Command().GetLost() != "" {
			t.Errorf("the other reads %q, %v", got, s.Command())
		}
	}
}

// What a command wrote reads back byte for byte, its last newline there only
// if it wrote one, in whatever order it and another wrote and ended.
func TestReadsTheSameHoweverCommandsTakeTurns(t *testing.T) {
	type step func(l *Log, n int32) error
	wrote := func(off int64, s string) step {
		return func(l *Log, n int32) error { return l.Append(n, off, []byte(s)) }
	}
	ended := func(l *Log, n int32) error { _, err := l.End(n, End{Code: code(0)}); return err }
	a, b := []step{wrote(0, "x"), wrote(1, "y"), ended}, []step{wrote(0, "p\nq"), wrote(3, "r\n"), ended}
	const wantA, wantB = "xy", "p\nqr\n"
	for order := range 1 << (len(a) + len(b)) {
		if bits.OnesCount(uint(order)) != len(b) {
			continue
		}
		l := newTestLog(t, testLimit)
		n, m := start(t, l, "a"), start(t, l, "b")
		for i, j := 0, 0; i+j < len(a)+len(b); {
			if order>>(i+j)&1 == 0 {
				must(t, a[i](l, n))
				i++
			} else {
				must(t, b[j](l, m))
				j++
			}
		}
		for id, want := range map[int32]string{n: wantA, m: wantB} {
			if got, s := read(t, l.path, id, 5); got != want || s.Bytes() != int64(len(want)) {
				t.Errorf("order %06b: command %d reads %q, %d bytes, want %q\n%s", order, id, got, s.Bytes(), want, contents(t, l))
			}
		}
	}
}

func TestLabel(t *testing.T) {
	long := Label(strings.Repeat("é", 1000))
	if n := len([]rune(long)); n != maxLabel || !strings.HasSuffix(long, "…") {
		t.Errorf("a long command's label has %d characters", n)
	}
	if got := Label("a\n\tb\x00  c\xff"); got != "a b c�" {
		t.Errorf("label %q", got)
	}
}

func TestParseWhich(t *testing.T) {
	for in, want := range map[string]int32{"all": All, "1": 1, "20": 20, "0": -1, "-1": -1, "+1": -1, "": -1, "x": -1, "1.5": -1} {
		n, ok := ParseWhich(in)
		if !ok {
			n = -1
		}
		if n != want {
			t.Errorf("ParseWhich(%q) = %d, want %d", in, n, want)
		}
	}
}

// A line still being written reads as far as it goes, and as one line once
// it has ended, whatever came between.
func TestALineCutByAnothersIsOne(t *testing.T) {
	l := newTestLog(t, testLimit)
	n, m := start(t, l, "a"), start(t, l, "b")
	must(t, l.Append(n, 0, []byte("listen")))
	reads := func(want string) {
		t.Helper()
		for _, size := range []int{1, 5, 4096} {
			if got, _ := read(t, l.path, n, size); got != want {
				t.Errorf("in pieces of %d it reads %q, want %q", size, got, want)
			}
		}
	}
	reads("listen")
	must(t, l.Append(m, 0, []byte("other\nlines")))
	reads("listen")
	must(t, l.Append(n, 6, []byte("ing\nnext")))
	reads("listening\nnext")
	_, err := l.End(n, End{Code: code(0)})
	must(t, err)
	reads("listening\nnext")
	if got, _ := read(t, l.path, m, 3); got != "other\nlines" {
		t.Errorf("the other reads %q", got)
	}
}
