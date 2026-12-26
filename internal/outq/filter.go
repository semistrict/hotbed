package outq

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/shell"
)

// FilterEmpty says whether f filters nothing: a nil filter, or one with no
// pattern and no count.
func FilterEmpty(f *pb.OutputFilter) bool {
	return f == nil || len(f.Grep) == 0 && len(f.Exclude) == 0 && f.Context == 0 && f.Head == 0 && f.Tail == 0
}

// ApplyFilter sets q's Grep, Exclude, Context, Head and Tail to f's
// (none for an empty f), saying which of f's patterns does not compile.
// Its ignore_case applies to its patterns; ignoreCase, the query's own,
// widens it.
func (q *Query) ApplyFilter(f *pb.OutputFilter, ignoreCase bool) error {
	q.Grep, q.Exclude, q.Context, q.Head, q.Tail = nil, nil, 0, 0, 0
	if FilterEmpty(f) {
		return nil
	}
	ic := ignoreCase || f.IgnoreCase
	var err error
	if q.Grep, err = anyOf("grep", f.Grep, ic); err != nil {
		return err
	}
	if q.Exclude, err = anyOf("exclude", f.Exclude, ic); err != nil {
		return err
	}
	q.Context, q.Head, q.Tail = int(f.Context), int(f.Head), int(f.Tail)
	return nil
}

// CheckFilter is whether f is a filter a query can apply: its patterns
// compile and its counts go together.
func CheckFilter(f *pb.OutputFilter) error {
	var q Query
	if err := q.ApplyFilter(f, false); err != nil {
		return err
	}
	return q.Check()
}

// PatternError is a filter's pattern that is no regular expression.
type PatternError struct {
	Flag, Pattern string
	Err           error
}

func (e *PatternError) Error() string {
	if e.Pattern == "" {
		return fmt.Sprintf("--%s is empty: %v", e.Flag, e.Err)
	}
	return fmt.Sprintf("--%s %q is not a regular expression: %v", e.Flag, e.Pattern, e.Err)
}

func (e *PatternError) Unwrap() error { return e.Err }

// anyOf compiles pats into one regular expression matching a line any of
// them matches; nil for none. flag names them in what it says of one that
// does not compile. They are joined as parsed, not as text: wrapping one's
// text in a group can break it (\Qa(b quotes to its end, the group's close
// included).
func anyOf(flag string, pats []string, ignoreCase bool) (*regexp.Regexp, error) {
	if len(pats) == 0 {
		return nil, nil
	}
	flags := syntax.Perl // as regexp.Compile parses
	if ignoreCase {
		flags |= syntax.FoldCase
	}
	alt := &syntax.Regexp{Op: syntax.OpAlternate, Flags: flags}
	for _, p := range pats {
		if p == "" {
			return nil, &PatternError{Flag: flag, Err: errors.New("an empty pattern matches every line")}
		}
		re, err := syntax.Parse(p, flags)
		if err != nil {
			return nil, &PatternError{Flag: flag, Pattern: p, Err: err}
		}
		alt.Sub = append(alt.Sub, re)
	}
	all := alt
	if len(alt.Sub) == 1 {
		all = alt.Sub[0]
	}
	re, err := regexp.Compile(all.String())
	if err != nil {
		return nil, &PatternError{Flag: flag, Pattern: strings.Join(pats, " | "), Err: err}
	}
	return re, nil
}

// DescribeFilter is f as the flags that give it, such as
// --grep 'FAIL' --tail 40; empty for an empty f.
func DescribeFilter(f *pb.OutputFilter) string {
	if FilterEmpty(f) {
		return ""
	}
	var parts []string
	for _, p := range f.Grep {
		parts = append(parts, "--grep "+shell.Quote(p))
	}
	for _, p := range f.Exclude {
		parts = append(parts, "--exclude "+shell.Quote(p))
	}
	if f.IgnoreCase {
		parts = append(parts, "-i")
	}
	for _, n := range []struct {
		flag string
		v    int32
	}{{"--context", f.Context}, {"--head", f.Head}, {"--tail", f.Tail}} {
		if n.v != 0 {
			parts = append(parts, n.flag+" "+strconv.Itoa(int(n.v)))
		}
	}
	return strings.Join(parts, " ")
}

// FilterMax is how many lines an answer of f holds when the query names no
// bound of its own: what its head or tail asks for (with each match's
// context), from DefaultMax up to MaxMax, so a filter's --tail 500 shows
// 500 lines.
func FilterMax(f *pb.OutputFilter) int {
	n := int(max(f.GetHead(), f.GetTail()))
	if n == 0 {
		return 0
	}
	if len(f.GetGrep()) > 0 {
		n *= 1 + 2*int(f.GetContext())
	}
	return min(max(n, DefaultMax), MaxMax)
}
