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
}

// Line is a line of a script.
type Line struct {
	Number int // from 1; 0 for the only one
	Text   string
}

// LossyPipes finds the lossy pipes of the shell script that the command args
// runs (sh -c 'make 2>&1 | grep FAIL'): none for a command that is no such
// script, or for a script that does not parse. keeping are the lines that,
// in place of the script's own, have hotbed-keep keep all of it.
//
// A pipe of a command's output alone is not one, as its errors still show;
// nor is one inside what the script does for itself (a $(…), a <(…), an if's
// condition, a quiet grep, a filter whose output goes to a file) (#17034).
func LossyPipes(args []string) (lossy []LossyPipe, keeping []Line) {
	shell, script, ok := shellScript(args)
	if !ok {
		return nil, nil
	}
	for _, l := range findLossy(shell, script) {
		lossy = append(lossy, l.LossyPipe)
	}
	if lossy == nil {
		return nil, nil
	}
	was, now := strings.Split(script, "\n"), strings.Split(keepAll(shell, script), "\n")
	for i := range now {
		switch {
		case len(now) == 1:
			keeping = append(keeping, Line{Text: now[i]})
		case now[i] != was[i]:
			keeping = append(keeping, Line{Number: i + 1, Text: now[i]})
		}
	}
	return lossy, keeping
}

// keepAll is script with hotbed-keep wherever it drops output. One pipe is
// mended at a time, and what comes of it looked at anew: that may be all
// another one needed, or not yet all that this one does.
func keepAll(shell, script string) string {
	for {
		lossy := findLossy(shell, script)
		if len(lossy) == 0 {
			return script
		}
		fix := lossy[0]
		script = script[:fix.at] + fix.put + script[fix.at:fix.to] + fix.end + script[fix.to:]
	}
}

// lossyPipe is one found, and what to put where in its script to keep what its
// Filter drops: put at at, and end at to, after it. That adds no line.
type lossyPipe struct {
	LossyPipe
	put, end string
	at, to   uint
}

// findLossy finds the lossy pipes of script, those inside others first.
func findLossy(shell, script string) []lossyPipe {
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(script), "")
	if err != nil {
		return nil
	}
	p := pipeFinder{shell: shell, script: script, funcs: map[string]*syntax.Stmt{}, calling: map[string]bool{}}
	syntax.Walk(f, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.FuncDecl:
			if n.Name != nil {
				p.funcs[n.Name.Value] = n.Body
			}
		case *syntax.CallExpr:
			p.sources = p.sources || len(n.Args) > 0 && sources[literal(n.Args[0])]
		}
		return true
	})
	p.walk(f)
	return p.found
}

type pipeFinder struct {
	shell, script string
	funcs         map[string]*syntax.Stmt // the functions the script defines
	// sources says that it runs more of a script from elsewhere, which may
	// define others.
	sources bool
	// calling are the functions whose bodies are being looked into.
	calling map[string]bool
	found   []lossyPipe
}

func (p *pipeFinder) walk(n syntax.Node) {
	syntax.Walk(n, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			return false
		case *syntax.Stmt:
			// What a group's filters let by goes to its file, as one's own does.
			return !hasStdoutRedirect(n.Redirs)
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
			for _, s := range stages {
				p.walk(s.stmt)
			}
			p.check(stages)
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
		if tool := p.filterOf(s.stmt); tool != "" && len(loose) > 0 {
			p.add(stages, loose, i, tool)
			return
		}
		if p.keepsInput(s.stmt) {
			loose = nil
		}
		if down := after(stages, i, elsewhere); down != elsewhere && p.errorsOf(s, down, elsewhere)[down] {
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
		if loose && !p.keepsInput(s.stmt) {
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
	name := literal(call.Args[0])
	if body := p.funcs[name]; body != nil {
		if p.calling[name] {
			return nil // what it does is being looked into already
		}
		p.calling[name] = true
		defer delete(p.calling, name)
		return p.errorsOfAll([]*syntax.Stmt{body}, out, errs)
	}
	if errs == elsewhere || namesKeep(call.Args) && errs == out {
		return nil // hotbed-keep has the errors that go where the output does
	}
	tool := program(inner(call.Args)[0])
	if _, filter := filters[tool]; filter || aside[tool] || tool == "read" || tool == "tee" || tool == Name {
		return nil
	}
	return places{errs: true}
}

// add adds the pipe of stages, whose filter is tool: loose are the stages
// before it whose errors reach it, at at, unkept.
func (p *pipeFinder) add(stages []pipeStage, loose []int, at int, tool string) {
	start, end := stages[0].stmt.Pos().Offset(), stages[len(stages)-1].stmt.End().Offset()
	l := lossyPipe{
		LossyPipe: LossyPipe{Pipe: strings.TrimSpace(strings.TrimSuffix(p.script[start:end], ";")), Filter: tool},
		// Before the one program all of it is from, hotbed-keep has its name
		// and how it ended too; else it keeps what reaches the filter.
		put: Name + " | ", at: stages[at].stmt.Pos().Offset(), to: stages[at].stmt.End().Offset(),
	}
	if len(loose) == 1 && p.canPrefix(stages[loose[0]]) {
		l.put, l.at = Name+" ", callOf(stages[loose[0]].stmt).Args[0].Pos().Offset()
	} else if strings.Contains(strings.ToUpper(p.script), "PIPESTATUS") {
		// The script counts the pipe's commands, so there may be no more.
		l.put, l.end = "{ "+Name+" | ", "; }"
	}
	p.found = append(p.found, l)
}

// canPrefix says whether hotbed-keep before the command of stage s keeps all
// that it sends down the pipe: a program's, whose output goes there too, and
// that is known not to be the shell's own, nor to have a PATH of its own, on
// which hotbed-keep would not be found.
func (p *pipeFinder) canPrefix(s pipeStage) bool {
	call := callOf(s.stmt)
	if call == nil || p.shell != "sh" && p.shell != "bash" && p.shell != "dash" {
		return false
	}
	name := literal(call.Args[0])
	if p.sources && !strings.Contains(name, "/") ||
		slices.ContainsFunc(call.Assigns, func(a *syntax.Assign) bool { return a.Name != nil && a.Name.Value == "PATH" }) {
		return false
	}
	const down place = 1
	out, _ := redirected(s.stmt.Redirs, down, elsewhere)
	return out == down && name != "" && p.funcs[name] == nil && !builtins[name]
}

// callOf is the simple command that s is, nil for any other, or for none.
func callOf(s *syntax.Stmt) *syntax.CallExpr {
	if s == nil {
		return nil
	}
	if call, ok := s.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
		return call
	}
	return nil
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
			to := literal(r.Word)
			if _, isFD := fds[to]; !isFD && r.N == nil {
				fds["1"], fds["2"] = elsewhere, elsewhere // >&file
			} else {
				fds[fd] = fds[to]
			}
		}
	}
	return fds["1"], fds["2"]
}

// reader is the command that what comes down the pipe to s goes to: s, or the
// first in it to read anything when it is a group of them ({ grep x || true; })
// or a function. It is nil when none does. filed says that its output goes to
// a file.
func (p *pipeFinder) reader(s *syntax.Stmt) (r *syntax.Stmt, filed bool) {
	filed = hasStdoutRedirect(s.Redirs)
	if slices.ContainsFunc(s.Redirs, isInput) {
		return nil, filed
	}
	var inside []*syntax.Stmt
	switch c := s.Cmd.(type) {
	case *syntax.Block:
		inside = c.Stmts
	case *syntax.Subshell:
		inside = c.Stmts
	case *syntax.BinaryCmd:
		inside = []*syntax.Stmt{c.X}
		if !isPipe(c) {
			inside = append(inside, c.Y)
		}
	case *syntax.CallExpr:
		if len(c.Args) == 0 {
			return nil, filed
		}
		name := literal(c.Args[0])
		if body := p.funcs[name]; body != nil && !p.calling[name] {
			p.calling[name] = true
			defer delete(p.calling, name)
			inside = []*syntax.Stmt{body}
		} else if aside[program(inner(c.Args)[0])] {
			return nil, filed
		} else {
			return s, filed
		}
	default:
		return s, filed
	}
	for _, s := range inside {
		if r, to := p.reader(s); r != nil {
			return r, filed || to
		}
	}
	return nil, filed
}

// keepsInput says whether s, a command of a pipe, keeps all that comes down
// it: hotbed-keep, or a tee into a file. One hotbed-keep runs that is no
// filter counts too: what it makes of its input is kept.
func (p *pipeFinder) keepsInput(s *syntax.Stmt) bool {
	r, _ := p.reader(s)
	call := callOf(r)
	if call == nil {
		return false
	}
	if args := inner(call.Args); program(args[0]) == "tee" {
		return slices.ContainsFunc(args[1:], isFile)
	}
	return namesKeep(call.Args) && p.filterOf(s) == ""
}

// isFile says whether w, an argument of tee, names a file that lasts.
func isFile(w *syntax.Word) bool {
	if len(w.Parts) > 0 {
		if _, ok := w.Parts[0].(*syntax.ProcSubst); ok {
			return false
		}
	}
	name := literal(w)
	return !strings.HasPrefix(name, "-") && !strings.HasPrefix(name, "/dev/")
}

// filterOf is the filter that s is, when what it lets by goes on, down the
// pipe or to the script's output; "" for none.
func (p *pipeFinder) filterOf(s *syntax.Stmt) string {
	r, filed := p.reader(s)
	call := callOf(r)
	if call == nil || filed {
		return ""
	}
	args := inner(call.Args) // hotbed-keep grep keeps only what grep lets by
	tool := program(args[0])
	if _, ok := filters[tool]; !ok || !drops(tool, args[1:]) {
		return ""
	}
	return tool
}

// isInput says whether r has a command read something else than the pipe.
func isInput(r *syntax.Redirect) bool {
	switch r.Op {
	case syntax.RdrIn, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc, syntax.DplIn:
		return r.N == nil || r.N.Value == "0"
	}
	return false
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

// shellScript is the shell and the script of a command that runs one:
// sh -c SCRIPT, bash -lc SCRIPT, bash -o pipefail -c SCRIPT and the like.
func shellScript(args []string) (shell, script string, ok bool) {
	if len(args) < 3 {
		return "", "", false
	}
	shell = path.Base(args[0])
	switch shell {
	case "sh", "bash", "zsh", "dash", "ksh":
	default:
		return "", "", false
	}
	for i := 1; i < len(args)-1; i++ {
		a := args[i]
		if a == "-o" || a == "+o" {
			i++ // -o pipefail
			continue
		}
		if !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") {
			return "", "", false // the script is a file, not -c
		}
		if strings.Contains(a, "c") {
			return shell, args[i+1], true
		}
	}
	return "", "", false
}
