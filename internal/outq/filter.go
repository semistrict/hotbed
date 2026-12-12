package outq

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"

	shsyntax "mvdan.cc/sh/v3/syntax"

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
	f, err := shsyntax.NewParser(shsyntax.Variant(shsyntax.LangBash)).Parse(strings.NewReader(script), "")
	if err != nil {
		return nil
	}
	type found struct {
		at   uint
		tool string
	}
	var tools []found
	var walk func(n shsyntax.Node)
	walk = func(n shsyntax.Node) {
		if n == nil {
			return
		}
		shsyntax.Walk(n, func(cur shsyntax.Node) bool {
			switch x := cur.(type) {
			case *shsyntax.CmdSubst, *shsyntax.ProcSubst:
				// Variable capture ($(... | head -n 1)) and process substitution
				// (<(... | grep ...)) are internal script logic, not discarding stdout (#17034).
				return false
			case *shsyntax.IfClause:
				// Skip x.Cond (e.g. `if cmd | grep -q pat; then ...`), still inspect body/else.
				for _, s := range x.Then {
					walk(s)
				}
				if x.Else != nil {
					walk(x.Else)
				}
				return false
			case *shsyntax.WhileClause:
				// Skip x.Cond, still inspect loop body.
				for _, s := range x.Do {
					walk(s)
				}
				return false
			case *shsyntax.BinaryCmd:
				if x.Op != shsyntax.Pipe && x.Op != shsyntax.PipeAll {
					return true
				}
				// What is piped to: the first command of the right side (in
				// a | b | c, each pipe's own right side; the parser nests them).
				to := x.Y
				for {
					inner, ok := to.Cmd.(*shsyntax.BinaryCmd)
					if !ok || inner.Op != shsyntax.Pipe && inner.Op != shsyntax.PipeAll {
						break
					}
					to = inner.X
				}
				if hasStdoutRedirect(to.Redirs) {
					return true
				}
				if call, ok := to.Cmd.(*shsyntax.CallExpr); ok && len(call.Args) > 0 {
					tool := path.Base(call.Args[0].Lit())
					if filterTools[tool] && !isQuietFilterCall(tool, call.Args[1:]) {
						tools = append(tools, found{call.Args[0].Pos().Offset(), tool})
					}
				}
				return true
			}
			return true
		})
	}
	walk(f)
	slices.SortFunc(tools, func(a, b found) int { return cmp.Compare(a.at, b.at) })
	var names []string
	for _, t := range slices.CompactFunc(tools, func(a, b found) bool { return a.at == b.at }) {
		names = append(names, t.tool)
	}
	return names
}

func hasStdoutRedirect(redirs []*shsyntax.Redirect) bool {
	for _, r := range redirs {
		switch r.Op {
		case shsyntax.RdrOut, shsyntax.AppOut, shsyntax.ClbOut, shsyntax.RdrAll, shsyntax.AppAll:
			if r.N == nil || r.N.Value == "1" {
				return true
			}
		}
	}
	return false
}

func isQuietFilterCall(tool string, args []*shsyntax.Word) bool {
	switch tool {
	case "grep", "egrep", "fgrep", "rg":
	default:
		return false
	}
	for _, w := range args {
		lit := w.Lit()
		if lit == "--" {
			return false
		}
		if lit == "--quiet" || lit == "--silent" {
			return true
		}
		if strings.HasPrefix(lit, "-") && !strings.HasPrefix(lit, "--") && strings.Contains(lit[1:], "q") {
			return true
		}
	}
	return false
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
