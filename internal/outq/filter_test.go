package outq

import (
	"errors"
	"slices"
	"strings"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// filtered is run of out filtered by f.
func filtered(t *testing.T, out string, f *pb.OutputFilter) Answer {
	t.Helper()
	var q Query
	if err := q.ApplyFilter(f, false); err != nil {
		t.Fatal(err)
	}
	q.Max = FilterMax(f)
	return run(t, out, q)
}

func TestFilterGrepsAnyOfItsPatterns(t *testing.T) {
	out := "compile a\nFAIL x\nok y\nthread 'z' panicked\ntest result: FAILED\n"
	a := filtered(t, out, &pb.OutputFilter{Grep: []string{"FAIL", "panicked"}})
	want := "2:FAIL x\n4:thread 'z' panicked\n5:test result: FAILED\n"
	if got := show(a); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if a.Matches != 3 || a.InRange != 5 {
		t.Errorf("matches %d of %d in range, want 3 of 5", a.Matches, a.InRange)
	}
}

func TestFilterExcludesLinesAsMatchesAndContext(t *testing.T) {
	out := "noise 1\nerror: a\nnoise 2\nerror: b (expected)\nkeep\n"
	// Excluded lines are neither matches nor context around one.
	a := filtered(t, out, &pb.OutputFilter{Grep: []string{"error"}, Exclude: []string{"noise", "expected"}, Context: 1})
	if got, want := show(a), "2:error: a\n"; got != want {
		t.Errorf("grep with exclude: got\n%s\nwant\n%s", got, want)
	}
	// Without grep, exclude alone drops lines and keeps their numbers.
	a = filtered(t, out, &pb.OutputFilter{Exclude: []string{"^noise"}})
	if got, want := show(a), "2 error: a\n4 error: b (expected)\n5 keep\n"; got != want {
		t.Errorf("exclude alone: got\n%s\nwant\n%s", got, want)
	}
}

func TestFilterIgnoresCaseOfEveryPattern(t *testing.T) {
	out := "Fail one\nfail two\nNOISE fail\nok\n"
	a := filtered(t, out, &pb.OutputFilter{Grep: []string{"FAIL"}, Exclude: []string{"noise"}, IgnoreCase: true})
	if got, want := show(a), "1:Fail one\n2:fail two\n"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// The query's own ignore-case widens a filter's.
	var q Query
	if err := q.ApplyFilter(&pb.OutputFilter{Grep: []string{"FAIL"}}, true); err != nil {
		t.Fatal(err)
	}
	if !q.Grep.MatchString("fail") {
		t.Error("ApplyFilter(ignoreCase) did not ignore case")
	}
}

func TestFilterTailTakesTheLastMatches(t *testing.T) {
	a := filtered(t, numbered(20), &pb.OutputFilter{Grep: []string{"line 1"}, Tail: 2})
	if got, want := show(a), "18:line 18\n19:line 19\n[showing 2 of 11 matching lines; earlier ones: --head, or --to before the first shown]\n"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestFilterMaxShowsWhatHeadOrTailAsks(t *testing.T) {
	for _, tc := range []struct {
		f    *pb.OutputFilter
		want int
	}{
		{nil, 0},
		{&pb.OutputFilter{Grep: []string{"x"}}, 0},
		{&pb.OutputFilter{Tail: 40}, DefaultMax},
		{&pb.OutputFilter{Tail: 500}, 500},
		{&pb.OutputFilter{Grep: []string{"x"}, Head: 100, Context: 2}, 500},
		{&pb.OutputFilter{Head: 100000}, MaxMax},
	} {
		if got := FilterMax(tc.f); got != tc.want {
			t.Errorf("FilterMax(%v) = %d, want %d", tc.f, got, tc.want)
		}
	}
	a := filtered(t, numbered(1000), &pb.OutputFilter{Tail: 500})
	if len(a.Lines) != 500 || a.Omitted == "" || a.Lines[0].Number != 501 {
		t.Errorf("--tail 500 of 1000 lines showed %d from line %d, omitted %q", len(a.Lines), a.Lines[0].Number, a.Omitted)
	}
}

func TestCheckFilterNamesThePatternAtFault(t *testing.T) {
	err := CheckFilter(&pb.OutputFilter{Grep: []string{"ok", "("}})
	pe, ok := errors.AsType[*PatternError](err)
	if !ok || pe.Flag != "grep" || pe.Pattern != "(" {
		t.Fatalf("CheckFilter = %v, want a PatternError naming --grep \"(\"", err)
	}
	if err := CheckFilter(&pb.OutputFilter{Exclude: []string{""}}); err == nil || !strings.Contains(err.Error(), "--exclude is empty") {
		t.Errorf("an empty exclude: %v", err)
	}
	if err := CheckFilter(&pb.OutputFilter{Head: 1, Tail: 1}); err == nil {
		t.Error("head and tail together passed")
	}
	if err := CheckFilter(&pb.OutputFilter{Grep: []string{"a"}, Exclude: []string{"b"}, Tail: 3}); err != nil {
		t.Errorf("a good filter: %v", err)
	}
}

func TestFilterEmptyIgnoresIgnoreCaseAlone(t *testing.T) {
	if !FilterEmpty(nil) || !FilterEmpty(&pb.OutputFilter{}) || !FilterEmpty(&pb.OutputFilter{IgnoreCase: true}) {
		t.Error("a filter of nothing is not empty")
	}
	for _, f := range []*pb.OutputFilter{{Grep: []string{"x"}}, {Exclude: []string{"x"}}, {Context: 1}, {Head: 1}, {Tail: 1}} {
		if FilterEmpty(f) {
			t.Errorf("%v is empty", f)
		}
	}
}

func TestDescribeFilterIsTheFlagsThatGiveIt(t *testing.T) {
	f := &pb.OutputFilter{Grep: []string{"FAIL|panicked", "it's"}, Exclude: []string{"noise"}, IgnoreCase: true, Context: 2, Tail: 40}
	want := `--grep 'FAIL|panicked' --grep 'it'\''s' --exclude 'noise' -i --context 2 --tail 40`
	if got := DescribeFilter(f); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := DescribeFilter(nil); got != "" {
		t.Errorf("nil filter: %q", got)
	}
}

func TestEmbeddedFiltersFindsPipesToFilteringPrograms(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"bash", "-c", `bazel test //... 2>&1 | rg "FAIL|Summary" | head -30`}, []string{"rg", "head"}},
		{[]string{"sh", "-c", "make |& grep -i error"}, []string{"grep"}},
		{[]string{"/bin/bash", "-lc", "cargo test 2>&1 | /usr/bin/tail -n 50"}, []string{"tail"}},
		{[]string{"bash", "-o", "pipefail", "-c", "go test ./... | grep FAIL"}, []string{"grep"}},
		{[]string{"bash", "-c", "cd x && (make 2>&1 | egrep warn)"}, []string{"egrep"}},
		{[]string{"bash", "-c", "a | b | c | head"}, []string{"head"}},
		{[]string{"bash", "-c", "LC_ALL=C make | rg x"}, []string{"rg"}},
		// No pipe to a filter: a pattern inside quotes, ||, a pipe to tee.
		{[]string{"bash", "-c", `echo "a | grep b"`}, nil},
		{[]string{"bash", "-c", "make || grep -r x ."}, nil},
		{[]string{"bash", "-c", "make 2>&1 | tee build.log"}, nil},
		{[]string{"bash", "-c", "grep FAIL log.txt"}, nil},
		// Internal script logic (variable capture, conditions, quiet checks,
		// process substitution, file redirects) must not trigger false positives (#17034).
		{[]string{"bash", "-c", `VAR=$(ls -t | head -n 1); echo "$VAR"`}, nil},
		{[]string{"bash", "-c", `if ! cat foo | grep -q "PyRuntime"; then echo missing; fi`}, nil},
		{[]string{"bash", "-c", `cmd | grep -iq pattern && echo ok`}, nil},
		{[]string{"bash", "-c", `diff <(sort a | grep x) <(sort b | head -5)`}, nil},
		{[]string{"bash", "-c", `make 2>&1 | grep WARN > warns.log`}, nil},
		// Still warns on top-level output pipes inside an if body.
		{[]string{"bash", "-c", `if true; then make 2>&1 | tail -n 20; fi`}, []string{"tail"}},
		// Not a shell script.
		{[]string{"cargo", "test", "|", "grep", "x"}, nil},
		{[]string{"bash", "script.sh"}, nil},
		{[]string{"bash", "-c", "unterminated 'quote | grep x"}, nil},
	} {
		if got := EmbeddedFilters(tc.args); !slices.Equal(got, tc.want) {
			t.Errorf("EmbeddedFilters(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

// A live command's last line, redrawn between the two passes a grep reads,
// is shown only as it now stands: never as a match it no longer is, nor
// past an exclude.
func TestGrepRechecksALineRedrawnBetweenItsPasses(t *testing.T) {
	reads := 0
	src := func(fn func(off int64, chunk []byte) error) error {
		reads++
		out := "ok\nFAIL a\n"
		if reads > 1 {
			out = "ok\nFAIL a (expected)\n"
		}
		return fn(0, []byte(out))
	}
	var q Query
	if err := q.ApplyFilter(&pb.OutputFilter{Grep: []string{"FAIL"}, Exclude: []string{"expected"}}, false); err != nil {
		t.Fatal(err)
	}
	q.SinceOffset = -1
	a, err := Run(src, q)
	if err != nil {
		t.Fatal(err)
	}
	if got := show(a); strings.Contains(got, "expected") {
		t.Errorf("an excluded line, redrawn, was shown:\n%s", got)
	}
}

// Raw, an exclude sees a long line whole, as a grep does: one past the
// usual cut is still excluded.
func TestRawExcludeSeesALongLineWhole(t *testing.T) {
	long := strings.Repeat("x", 3*maxRawLine) + " NOISE\nkeep\n"
	a := run(t, long, func() Query {
		var q Query
		if err := q.ApplyFilter(&pb.OutputFilter{Exclude: []string{"NOISE"}}, false); err != nil {
			t.Fatal(err)
		}
		q.Raw = true
		return q
	}())
	if got := show(a); got != "2 keep\n" {
		t.Errorf("got\n%.200s\nwant only line 2", got)
	}
}

// Patterns are joined as parsed, so each matches as it would alone: \Q
// quoting to the end, flags, alternations of their own, and case folding.
func TestFilterJoinsPatternsAsParsed(t *testing.T) {
	var q Query
	if err := q.ApplyFilter(&pb.OutputFilter{Grep: []string{`\Qa(b`, `x|y$`, `(?i)caps`}}, false); err != nil {
		t.Fatalf("valid patterns refused: %v", err)
	}
	for line, want := range map[string]bool{"a(b": true, "zzx": true, "y": true, "y!": false, "CAPS": true, "ab": false} {
		if got := q.Grep.MatchString(line); got != want {
			t.Errorf("%q matched %v, want %v", line, got, want)
		}
	}
	if err := q.ApplyFilter(&pb.OutputFilter{Grep: []string{"fail"}, Exclude: []string{`\Qnoise(`}, IgnoreCase: true}, false); err != nil {
		t.Fatal(err)
	}
	if !q.Grep.MatchString("FAIL") || !q.Exclude.MatchString("NOISE(1") {
		t.Error("ignore-case did not fold every pattern")
	}
}
