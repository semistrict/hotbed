package outq

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"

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
// does not compile.
func anyOf(flag string, pats []string, ignoreCase bool) (*regexp.Regexp, error) {
	if len(pats) == 0 {
		return nil, nil
	}
	alts := make([]string, len(pats))
	for i, p := range pats {
		if p == "" {
			return nil, &PatternError{Flag: flag, Err: errors.New("an empty pattern matches every line")}
		}
		// Each alone, so the one at fault is named.
		if _, err := regexp.Compile(p); err != nil {
			return nil, &PatternError{Flag: flag, Pattern: p, Err: err}
		}
		alts[i] = "(?:" + p + ")"
	}
	all := strings.Join(alts, "|")
	if ignoreCase {
		all = "(?i)" + all
	}
	return regexp.Compile(all)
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

// filterTools are the programs that, piped to inside a command, filter its
// output: what a run's filter does without losing the rest.
var filterTools = map[string]bool{
	"grep": true, "egrep": true, "fgrep": true, "rg": true, "ag": true, "ack": true,
	"head": true, "tail": true,
}

// EmbeddedFilters names the filtering programs (grep, rg, head, tail and
// the like) that the command args pipes output through inside a shell
// script it runs (sh -c 'make 2>&1 | rg FAIL | head -30'), in the order
// the script names them; nil for none, or for a script that does not
// parse. It is for a warning: hotbed runs the command as written.
func EmbeddedFilters(args []string) []string {
	script, ok := shellScript(args)
	if !ok {
		return nil
	}
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(script), "")
	if err != nil {
		return nil
	}
	type found struct {
		at   uint
		tool string
	}
	var tools []found
	syntax.Walk(f, func(n syntax.Node) bool {
		b, ok := n.(*syntax.BinaryCmd)
		if !ok || b.Op != syntax.Pipe && b.Op != syntax.PipeAll {
			return true
		}
		// What is piped to: the first command of the right side (in
		// a | b | c, each pipe's own right side; the parser nests them).
		to := b.Y
		for {
			inner, ok := to.Cmd.(*syntax.BinaryCmd)
			if !ok || inner.Op != syntax.Pipe && inner.Op != syntax.PipeAll {
				break
			}
			to = inner.X
		}
		if call, ok := to.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			if tool := path.Base(call.Args[0].Lit()); filterTools[tool] {
				tools = append(tools, found{call.Args[0].Pos().Offset(), tool})
			}
		}
		return true
	})
	slices.SortFunc(tools, func(a, b found) int { return cmp.Compare(a.at, b.at) })
	var names []string
	for _, t := range slices.CompactFunc(tools, func(a, b found) bool { return a.at == b.at }) {
		names = append(names, t.tool)
	}
	return names
}

// shellScript is the script of a command that runs one in a shell:
// sh -c SCRIPT, bash -lc SCRIPT, bash -o pipefail -c SCRIPT and the like.
func shellScript(args []string) (string, bool) {
	if len(args) < 3 {
		return "", false
	}
	switch path.Base(args[0]) {
	case "sh", "bash", "zsh", "dash", "ksh":
	default:
		return "", false
	}
	for i := 1; i < len(args)-1; i++ {
		a := args[i]
		if a == "-o" || a == "+o" {
			i++ // -o pipefail
			continue
		}
		if !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") {
			return "", false // the script is a file, not -c
		}
		if strings.Contains(a, "c") {
			return args[i+1], true
		}
	}
	return "", false
}
