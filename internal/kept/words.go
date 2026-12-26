package kept

import (
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// literal is what the shell makes of w, quotes and all: "" when only running
// the script tells ($CC).
func literal(w *syntax.Word) string {
	if plain := w.Lit(); plain != "" && !strings.ContainsAny(plain, "\\~{") {
		return plain // as nearly all are, and expanding one is slow
	}
	static := true
	syntax.Walk(w, func(n syntax.Node) bool {
		switch n.(type) {
		case nil, *syntax.Word, *syntax.Lit, *syntax.SglQuoted, *syntax.DblQuoted:
		default:
			static = false
		}
		return static
	})
	if !static {
		return ""
	}
	// Not a nil Config: all the calls with one share it, unguarded.
	made, err := expand.Fields(&expand.Config{}, w)
	if err != nil || len(made) != 1 {
		return ""
	}
	return made[0]
}

// program is the name of the program that w, a command's first word, runs,
// wherever it is: "" when that is not known.
func program(w *syntax.Word) string {
	if name := literal(w); name != "" {
		return path.Base(name)
	}
	return ""
}

// flags is how a program reads its options.
type flags struct {
	// valued are those that take a value, which may be the next word.
	valued string
	// operands is, for a program that runs another, how many words come
	// between its options and that.
	operands int
}

// option is one of a command's options: n and 5 for -n5, -n 5 and --n=5.
type option struct{ name, value string }

// options are those of args, a program's words after its name, and rest is
// what follows them. With anywhere, those after other words count too, as they
// do for GNU's programs and rg, and there is no rest.
func (f flags) options(args []*syntax.Word, anywhere bool) (opts []option, rest []*syntax.Word) {
	valued := strings.Fields(f.valued)
	for len(args) > 0 {
		word := literal(args[0])
		if !strings.HasPrefix(word, "-") || word == "-" {
			if !anywhere {
				break
			}
			args = args[1:]
			continue
		}
		args = args[1:]
		if word == "--" {
			break
		}
		names := strings.Split(word[1:], "")
		if long, ok := strings.CutPrefix(word, "--"); ok {
			name, value, given := strings.Cut(long, "=")
			if given {
				opts = append(opts, option{name, value})
				continue
			}
			names = []string{name}
		}
		for i, name := range names {
			if !slices.Contains(valued, name) {
				opts = append(opts, option{name: name})
				continue
			}
			value := strings.Join(names[i+1:], "")
			if value == "" && len(args) > 0 {
				value, args = literal(args[0]), args[1:]
			}
			opts = append(opts, option{name, value})
			break
		}
	}
	return opts, args
}

const (
	grepValued = "A B C D d e f m after-context before-context context devices directories regexp file max-count " +
		"binary-files label include exclude exclude-from exclude-dir group-separator"
	rgValued = "A B C E M T d e f g j m r t after-context before-context context encoding max-columns type-not max-depth " +
		"regexp file glob iglob threads max-count replace type color colors sort sortr path-separator pre pre-glob engine " +
		"ignore-file max-filesize context-separator field-context-separator field-match-separator"
)

// filters are the programs that let only some of their input by.
var filters = map[string]flags{
	"grep": {valued: grepValued}, "egrep": {valued: grepValued}, "fgrep": {valued: grepValued}, "rg": {valued: rgValued},
	"ag": {}, "ack": {},
	"head": {valued: "c n bytes lines"}, "tail": {valued: "c n s bytes lines sleep-interval pid max-unchanged-stats"},
}

// drops says whether the filter tool, run with args, lets only some of its
// input by: not when it shows nothing at all, and only says whether it found
// something (grep -q), nor when it was told to show everything.
func drops(tool string, args []*syntax.Word) bool {
	opts, _ := filters[tool].options(args, true)
	return !slices.ContainsFunc(opts, func(o option) bool {
		switch tool {
		case "grep", "egrep", "fgrep":
			return o.name == "q" || o.name == "quiet" || o.name == "silent"
		case "rg":
			return o.name == "q" || o.name == "quiet" || o.name == "passthru" || o.name == "passthrough"
		case "tail":
			return (o.name == "n" || o.name == "lines" || o.name == "c" || o.name == "bytes") && (o.value == "+1" || o.value == "+0")
		}
		return false
	})
}

// runners are the programs whose arguments are, or end in, a command to run:
// nil for one whose own words may be anything.
var runners = map[string]*flags{
	Name:      {},
	"timeout": {valued: "k s kill-after signal", operands: 1}, "env": {valued: "u C S unset chdir split-string"},
	"stdbuf": {valued: "i o e input output error"}, "unbuffer": {}, "nohup": {}, "setsid": {}, "command": {}, "exec": {valued: "a"},
	"nice": {valued: "n adjustment"}, "ionice": {valued: "c n class classdata"}, "time": {valued: "f o format output"},
	"sudo": {valued: "C D g h p R r T t U u chdir group host prompt user"}, "doas": {valued: "C u"},
	"xargs": nil, "taskset": nil, "numactl": nil, "chrt": nil, "flock": nil, "prlimit": nil, "strace": nil, "ltrace": nil, "perf": nil,
	"unshare": nil, "nsenter": nil,
}

// inner is the command that args, a command's words, run in the end, by way of
// the runners before it, as far as that can be told: stdbuf -oL grep x is a
// grep.
func inner(args []*syntax.Word) []*syntax.Word {
	for {
		f := runners[program(args[0])]
		if f == nil {
			return args
		}
		_, rest := f.options(args[1:], false)
		for len(rest) > 0 && program(args[0]) == "env" && isAssignment(rest[0]) {
			rest = rest[1:]
		}
		if len(rest) <= f.operands {
			return args
		}
		args = rest[f.operands:]
	}
}

// isAssignment says whether w, an argument of env, sets a variable.
func isAssignment(w *syntax.Word) bool {
	lit, ok := w.Parts[0].(*syntax.Lit)
	return ok && strings.Contains(lit.Value, "=") || strings.Contains(literal(w), "=")
}

// namesKeep says whether args run their command with hotbed-keep: before it,
// or after a program that runs it in turn (timeout 60 hotbed-keep make). To
// any other, hotbed-keep is but a word (make hotbed-keep).
func namesKeep(args []*syntax.Word) bool {
	_, runs := runners[program(args[0])]
	return runs && slices.ContainsFunc(args, func(w *syntax.Word) bool { return program(w) == Name })
}

// aside are the shell's own commands that hold a script together: they read
// nothing that comes down a pipe, and have nothing to say on stderr that a
// script would miss.
var aside = map[string]bool{
	":": true, "true": true, "false": true, "[": true, "test": true, "echo": true, "printf": true, "sleep": true,
	"cd": true, "pushd": true, "popd": true, "set": true, "shift": true, "unset": true, "export": true, "trap": true,
	"wait": true, "exit": true, "return": true, "break": true, "continue": true, "umask": true, "ulimit": true,
}

// sources are the shell's own commands that run more of a script.
var sources = map[string]bool{".": true, "source": true, "eval": true}

// builtins are all of bash's own commands (compgen -b), which hotbed-keep
// cannot run: there is no program of the name, or one that does not do the
// same to the script.
var builtins = func() map[string]bool {
	all := map[string]bool{}
	for name := range strings.FieldsSeq(`. : [ alias bg bind break builtin caller cd command compgen complete compopt continue
		declare dirs disown echo enable eval exec exit export false fc fg getopts hash help history jobs kill let local logout
		mapfile popd printf pushd pwd read readarray readonly return set shift shopt source suspend test times trap true type
		typeset ulimit umask unalias unset wait`) {
		all[name] = true
	}
	return all
}()
