package kept

import (
	"maps"
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// LossyPipe is a pipe of a shell script that takes a command's output, its
// errors too, through a program that lets only some of it by, with nothing
// before that program to keep the rest.
type LossyPipe struct {
	// Pipe is the pipe, as the script has it.
	Pipe string
	// Filter is the program that drops output: grep, rg, head, tail and the
	// like.
	Filter string
	// Kept is the pipe with hotbed-keep where it keeps all of the output.
	Kept string
}

// filterTools are the programs that let only some of their input by.
var filterTools = map[string]bool{
	"grep": true, "egrep": true, "fgrep": true, "rg": true, "ag": true, "ack": true,
	"head": true, "tail": true,
}

// LossyPipes finds the lossy pipes of the shell script that the command args
// runs (sh -c 'make 2>&1 | grep FAIL'), in order: nil for none, for a command
// that is no such script, or for a script that does not parse.
//
// A pipe of a command's output alone is not one, as its errors still show;
// nor is one inside what the script does for itself (a $(…), a <(…), an if's
// condition, a quiet grep, a filter whose output goes to a file) (#17034).
func LossyPipes(args []string) []LossyPipe {
	script, ok := shellScript(args)
	if !ok {
		return nil
	}
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(script), "")
	if err != nil {
		return nil
	}
	p := pipeFinder{script: script, funcs: map[string]*syntax.Stmt{}, calling: map[string]bool{}}
	syntax.Walk(f, func(n syntax.Node) bool {
		if d, ok := n.(*syntax.FuncDecl); ok && d.Name != nil {
			p.funcs[d.Name.Value] = d.Body
		}
		return true
	})
	p.walk(f)
	return p.found
}

type pipeFinder struct {
	script string
	funcs  map[string]*syntax.Stmt // the functions the script defines
	// calling are those whose bodies are being looked into.
	calling map[string]bool
	found   []LossyPipe
}

func (p *pipeFinder) walk(n syntax.Node) {
	syntax.Walk(n, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			return false
		case *syntax.IfClause:
			for _, s := range n.Then {
				p.walk(s)
			}
			if n.Else != nil {
				p.walk(n.Else)
			}
			return false
		case *syntax.WhileClause:
			for _, s := range n.Do {
				p.walk(s)
			}
			return false
		case *syntax.BinaryCmd:
			if !isPipe(n) {
				return true
			}
			stages := pipeStages(n)
			p.check(stages)
			for _, s := range stages {
				p.walk(s.stmt)
			}
			return false
		}
		return true
	})
}

// pipeStage is one of the commands of a pipe.
type pipeStage struct {
	stmt *syntax.Stmt
	// all says its errors go to the next one by |&.
	all bool
}

func isPipe(b *syntax.BinaryCmd) bool { return b.Op == syntax.Pipe || b.Op == syntax.PipeAll }

func pipeStages(b *syntax.BinaryCmd) []pipeStage {
	var stages []pipeStage
	for _, s := range []*syntax.Stmt{b.X, b.Y} {
		if inner, ok := s.Cmd.(*syntax.BinaryCmd); ok && isPipe(inner) && len(s.Redirs) == 0 {
			stages = append(stages, pipeStages(inner)...)
		} else {
			stages = append(stages, pipeStage{stmt: s})
		}
		if s == b.X && b.Op == syntax.PipeAll {
			stages[len(stages)-1].all = true
		}
	}
	return stages
}

// place is where a command's output or its errors go: down a pipe, each of
// which is a place of its own, or elsewhere, which is of no concern (a file,
// or the run's own output).
type place int

const elsewhere place = 0

// after is the place that stage i of a pipe writes to, the pipe's last one
// writing to out.
func after(stages []pipeStage, i int, out place) place {
	if i == len(stages)-1 {
		return out
	}
	return place(stages[i].stmt.Pos().Offset()) + 1
}

// check adds the pipe of stages to those found when it is lossy: by the
// first filter that a command's errors reach unkept.
func (p *pipeFinder) check(stages []pipeStage) {
	var loose []int // the stages whose errors come down the pipe unkept
	for i, s := range stages {
		if tool := filterOf(s.stmt); tool != "" && len(loose) > 0 {
			p.add(stages, loose, i, tool)
			return
		}
		if keepsInput(s.stmt) {
			loose = nil
		} else if down := after(stages, i, elsewhere); down != elsewhere && p.errorsOf(s, down, elsewhere)[down] {
			loose = append(loose, i)
		}
	}
}

// places are those that errors no one keeps go to.
type places map[place]bool

func (ps places) add(more places) places {
	if ps == nil {
		return more
	}
	maps.Copy(ps, more)
	return ps
}

// errorsOf is where the errors that stage s's own commands write unkept go,
// its output going to out and its errors to errs.
func (p *pipeFinder) errorsOf(s pipeStage, out, errs place) places {
	out, errs = redirected(s.stmt.Redirs, out, errs)
	if s.all {
		errs = out
	}
	switch c := s.stmt.Cmd.(type) {
	case *syntax.CallExpr:
		return p.errorsOfCall(c, out, errs)
	case *syntax.BinaryCmd:
		if isPipe(c) {
			return p.errorsOfPipe(pipeStages(c), out, errs)
		}
		return p.errorsOfAll([]*syntax.Stmt{c.X, c.Y}, out, errs)
	case *syntax.Block:
		return p.errorsOfAll(c.Stmts, out, errs)
	case *syntax.Subshell:
		return p.errorsOfAll(c.Stmts, out, errs)
	case *syntax.IfClause:
		var ps places
		for ; c != nil; c = c.Else {
			ps = ps.add(p.errorsOfAll(c.Cond, out, errs)).add(p.errorsOfAll(c.Then, out, errs))
		}
		return ps
	case *syntax.WhileClause:
		return p.errorsOfAll(c.Cond, out, errs).add(p.errorsOfAll(c.Do, out, errs))
	case *syntax.ForClause:
		return p.errorsOfAll(c.Do, out, errs)
	case *syntax.CaseClause:
		var ps places
		for _, item := range c.Items {
			ps = ps.add(p.errorsOfAll(item.Stmts, out, errs))
		}
		return ps
	case *syntax.TimeClause:
		if c.Stmt != nil {
			return p.errorsOfAll([]*syntax.Stmt{c.Stmt}, out, errs)
		}
	}
	return nil // a test, a declaration, arithmetic: nothing to keep
}

func (p *pipeFinder) errorsOfAll(stmts []*syntax.Stmt, out, errs place) places {
	var ps places
	for _, s := range stmts {
		ps = ps.add(p.errorsOf(pipeStage{stmt: s}, out, errs))
	}
	return ps
}

// errorsOfPipe is errorsOf for a pipe inside a stage: what comes down it goes
// where its last command's output does, unless one of them keeps it.
func (p *pipeFinder) errorsOfPipe(stages []pipeStage, out, errs place) places {
	var ps places
	from := elsewhere
	for i, s := range stages {
		loose := from != elsewhere && ps[from]
		delete(ps, from)
		from = after(stages, i, out)
		if keepsInput(s.stmt) {
			continue
		}
		if loose {
			to, _ := redirected(s.stmt.Redirs, from, errs)
			ps[to] = true
		}
		ps = ps.add(p.errorsOf(s, from, errs))
	}
	return ps
}

func (p *pipeFinder) errorsOfCall(call *syntax.CallExpr, out, errs place) places {
	if len(call.Args) == 0 || errs == elsewhere && out == elsewhere {
		return nil
	}
	name := call.Args[0].Lit()
	if body := p.funcs[name]; body != nil {
		if p.calling[name] {
			return nil // what it does is being looked into already
		}
		p.calling[name] = true
		defer delete(p.calling, name)
		return p.errorsOfAll([]*syntax.Stmt{body}, out, errs)
	}
	if errs == elsewhere || saysNothing[name] || namesKeep(call) {
		return nil
	}
	return places{errs: true}
}

// saysNothing are the shell's own commands that a script is held together by,
// with nothing to say that it does not know: no one looks for their errors.
var saysNothing = map[string]bool{
	":": true, "true": true, "false": true, "[": true, "test": true, "echo": true, "printf": true, "sleep": true,
	"cd": true, "pushd": true, "popd": true, "set": true, "shift": true, "unset": true, "export": true, "trap": true,
	"wait": true, "exit": true, "return": true, "break": true, "continue": true, "read": true, "umask": true, "ulimit": true,
}

// add adds the pipe of stages, whose filter is tool: loose are the stages
// before it whose errors reach it, at at, unkept.
func (p *pipeFinder) add(stages []pipeStage, loose []int, at int, tool string) {
	start, end := stages[0].stmt.Pos().Offset(), stages[len(stages)-1].stmt.End().Offset()
	pipe := p.script[start:end]
	// Before the one program all of it is from, hotbed-keep has its name and
	// how it ended too; else it keeps what reaches the filter.
	put, where := Name+" | ", stages[at].stmt.Pos().Offset()
	if len(loose) == 1 && p.canPrefix(stages[loose[0]]) {
		put, where = Name+" ", callOf(stages[loose[0]].stmt).Args[0].Pos().Offset()
	}
	trim := func(s string) string { return strings.TrimSpace(strings.TrimSuffix(s, ";")) }
	p.found = append(p.found, LossyPipe{
		Pipe: trim(pipe), Filter: tool, Kept: trim(pipe[:where-start] + put + pipe[where-start:]),
	})
}

// canPrefix says whether hotbed-keep before the command of stage s keeps all
// that it sends down the pipe: a program's, whose output goes there too.
func (p *pipeFinder) canPrefix(s pipeStage) bool {
	call := callOf(s.stmt)
	if call == nil {
		return false
	}
	name := call.Args[0].Lit()
	const down place = 1
	out, _ := redirected(s.stmt.Redirs, down, elsewhere)
	return out == down && name != "" && p.funcs[name] == nil && !shellOnly[name]
}

// callOf is the simple command that s is, nil for any other.
func callOf(s *syntax.Stmt) *syntax.CallExpr {
	if call, ok := s.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
		return call
	}
	return nil
}

// shellOnly are the shell's own commands that produce output and have no
// program of their name, or one that does not do the same.
var shellOnly = map[string]bool{
	".": true, "source": true, "eval": true, "exec": true, "command": true, "builtin": true, "type": true,
	"set": true, "trap": true, "wait": true, "jobs": true, "fg": true, "bg": true, "cd": true, "pushd": true,
	"popd": true, "ulimit": true, "umask": true, "alias": true, "hash": true, "read": true,
}

// redirected is where a command's output and errors go, redirected by
// redirs, that went to out and errs.
func redirected(redirs []*syntax.Redirect, out, errs place) (place, place) {
	fds := map[string]place{"1": out, "2": errs}
	for _, r := range redirs {
		fd := "1"
		if r.N != nil {
			fd = r.N.Value
		}
		switch r.Op {
		case syntax.RdrOut, syntax.AppOut, syntax.ClbOut, syntax.RdrInOut:
			fds[fd] = elsewhere
		case syntax.RdrAll, syntax.AppAll:
			fds["1"], fds["2"] = elsewhere, elsewhere
		case syntax.DplOut:
			to := r.Word.Lit()
			if _, isFD := fds[to]; !isFD && r.N == nil {
				fds["1"], fds["2"] = elsewhere, elsewhere // >&file
			} else {
				fds[fd] = fds[to]
			}
		}
	}
	return fds["1"], fds["2"]
}

// namesKeep says whether call runs its command with hotbed-keep: before it,
// or after a program that runs it in turn (timeout 60 hotbed-keep make). To
// any other, hotbed-keep is but a word (make hotbed-keep).
func namesKeep(call *syntax.CallExpr) bool {
	isKeep := func(w *syntax.Word) bool { return path.Base(w.Lit()) == Name }
	return isKeep(call.Args[0]) || runners[path.Base(call.Args[0].Lit())] && slices.ContainsFunc(call.Args, isKeep)
}

// runners are the programs whose arguments are, or end in, a command to run.
var runners = map[string]bool{
	"timeout": true, "env": true, "nice": true, "ionice": true, "nohup": true, "setsid": true, "stdbuf": true, "unbuffer": true,
	"time": true, "command": true, "exec": true, "xargs": true, "sudo": true, "doas": true, "taskset": true, "numactl": true,
	"chrt": true, "flock": true, "prlimit": true, "strace": true, "ltrace": true, "perf": true, "unshare": true, "nsenter": true,
}

// keepsInput says whether s, a command of a pipe, keeps all that comes down
// it: hotbed-keep, or a tee into a file. One hotbed-keep runs that is no
// filter counts too: what it makes of its input is kept.
func keepsInput(s *syntax.Stmt) bool {
	call := callOf(s)
	if call == nil {
		return false
	}
	if path.Base(call.Args[0].Lit()) == "tee" {
		return slices.ContainsFunc(call.Args[1:], isFile)
	}
	return namesKeep(call) && filterOf(s) == ""
}

// isFile says whether w, an argument of tee, names a file that lasts.
func isFile(w *syntax.Word) bool {
	if len(w.Parts) > 0 {
		if _, ok := w.Parts[0].(*syntax.ProcSubst); ok {
			return false
		}
	}
	return !strings.HasPrefix(w.Lit(), "-") && !strings.HasPrefix(w.Lit(), "/dev/")
}

// filterOf is the filter that s is, when what it lets by goes on, down the
// pipe or to the script's output; "" for none.
func filterOf(s *syntax.Stmt) string {
	call := callOf(s)
	if call == nil || hasStdoutRedirect(s.Redirs) {
		return ""
	}
	args := call.Args
	if path.Base(args[0].Lit()) == Name && len(args) > 1 {
		args = args[1:] // it keeps what the filter lets by
	}
	tool := path.Base(args[0].Lit())
	if !filterTools[tool] || isQuietFilterCall(tool, args[1:]) {
		return ""
	}
	return tool
}

func hasStdoutRedirect(redirs []*syntax.Redirect) bool {
	for _, r := range redirs {
		switch r.Op {
		case syntax.RdrOut, syntax.AppOut, syntax.ClbOut, syntax.RdrAll, syntax.AppAll:
			if r.N == nil || r.N.Value == "1" {
				return true
			}
		}
	}
	return false
}

func isQuietFilterCall(tool string, args []*syntax.Word) bool {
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
