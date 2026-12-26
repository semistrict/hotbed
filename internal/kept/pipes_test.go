package kept

import (
	"os/exec"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/syntax"
)

func TestLossyPipes(t *testing.T) {
	t.Parallel()
	bash := func(script string) []string { return []string{"bash", "-c", script} }
	for _, tc := range []struct {
		args    []string
		filters string // of the lossy pipes, in order
		kept    string // the script that keeps what they drop
	}{
		{bash(`bazel test //... 2>&1 | rg "FAIL|Summary" | head -30`), "rg", `hotbed-keep bazel test //... 2>&1 | rg "FAIL|Summary" | head -30`},
		{[]string{"sh", "-c", "make |& grep -i error"}, "grep", "hotbed-keep make |& grep -i error"},
		{[]string{"/bin/bash", "-lc", "cargo test 2>&1 | /usr/bin/tail -n 50"}, "tail", "hotbed-keep cargo test 2>&1 | /usr/bin/tail -n 50"},
		{[]string{"bash", "-o", "pipefail", "-c", "go test ./... 2>&1 | grep FAIL"}, "grep", "hotbed-keep go test ./... 2>&1 | grep FAIL"},
		{bash("cd x && (make 2>&1 | egrep warn)"), "egrep", "cd x && (hotbed-keep make 2>&1 | egrep warn)"},
		{bash("LC_ALL=C make 2>&1 | rg x"), "rg", "LC_ALL=C hotbed-keep make 2>&1 | rg x"},
		// hotbed-keep before a command keeps what goes to its output, so not
		// errors that go down the pipe without it.
		{bash("make 2>&1 >/dev/null | head"), "head", "make 2>&1 >/dev/null | hotbed-keep | head"},
		{bash("make 3>&1 1>&2 2>&3 | head"), "head", "make 3>&1 1>&2 2>&3 | hotbed-keep | head"},
		// Through other programs first, and each of several commands.
		{bash("make 2>&1 | sort | uniq | head; ls\n./bench.sh 2>&1 | grep round; echo done"), "head grep",
			"hotbed-keep make 2>&1 | sort | uniq | head; ls\nhotbed-keep ./bench.sh 2>&1 | grep round; echo done"},
		{bash("cat list | xargs make 2>&1 | tail"), "tail", "cat list | hotbed-keep xargs make 2>&1 | tail"},
		{bash("make 2>&1 | ./sum.sh 2>&1 | tail"), "tail", "make 2>&1 | ./sum.sh 2>&1 | hotbed-keep | tail"},
		// Errors go down the pipe from inside, too.
		{bash("{ make 2>&1; } | tail"), "tail", "{ make 2>&1; } | hotbed-keep | tail"},
		{bash("for t in a b; do ./$t.sh 2>&1; done | grep FAIL"), "grep", "for t in a b; do ./$t.sh 2>&1; done | hotbed-keep | grep FAIL"},
		{bash("t() { ./t.sh 2>&1; }; t | grep FAIL"), "grep", "t() { ./t.sh 2>&1; }; t | hotbed-keep | grep FAIL"},
		{bash("(make | sort) 2>&1 | tail"), "tail", "(make | sort) 2>&1 | hotbed-keep | tail"},
		// What is kept is not all that comes down the pipe.
		{bash("(hotbed-keep make; make test) 2>&1 | grep FAIL"), "grep", "(hotbed-keep make; make test) 2>&1 | hotbed-keep | grep FAIL"},
		{bash("if hotbed-keep make; then make test; fi 2>&1 | grep FAIL"), "grep", "if hotbed-keep make; then make test; fi 2>&1 | hotbed-keep | grep FAIL"},
		{bash("(make | hotbed-keep) 2>&1 | grep FAIL"), "grep", "(make | hotbed-keep) 2>&1 | hotbed-keep | grep FAIL"},
		{bash("cat input | tee copy | make 2>&1 | grep FAIL"), "grep", "cat input | tee copy | hotbed-keep make 2>&1 | grep FAIL"},
		{bash("make 2>&1 | hotbed-keep grep FAIL | head"), "grep", "hotbed-keep make 2>&1 | hotbed-keep grep FAIL | head"},
		{bash("make 2>&1 | tee /dev/stderr | grep FAIL"), "grep", "hotbed-keep make 2>&1 | tee /dev/stderr | grep FAIL"},
		{bash("make 2>&1 | tee >(wc -l >&2) | grep FAIL"), "grep", "hotbed-keep make 2>&1 | tee >(wc -l >&2) | grep FAIL"},
		// What only the script's shell can run is kept from the pipe.
		{bash("(make; make test) 2>&1 | tail"), "tail", "(make; make test) 2>&1 | hotbed-keep | tail"},
		{bash("{ make; } |& tail"), "tail", "{ make; } |& hotbed-keep | tail"},
		{bash("build() { make; }; build 2>&1 | tail"), "tail", "build() { make; }; build 2>&1 | hotbed-keep | tail"},
		{bash(". ./env.sh 2>&1 | tail"), "tail", ". ./env.sh 2>&1 | hotbed-keep | tail"},
		{bash("time make 2>&1 | tail"), "tail", "time hotbed-keep make 2>&1 | tail"},
		{bash("$CC x.c 2>&1 | tail"), "tail", "$CC x.c 2>&1 | hotbed-keep | tail"},
		// To make, hotbed-keep is but a target; to timeout, what it runs.
		{bash("make hotbed-keep 2>&1 | grep FAIL"), "grep", "hotbed-keep make hotbed-keep 2>&1 | grep FAIL"},
		{bash("go build -o bin/hotbed-keep ./cmd/hotbed 2>&1 | tail -3"), "tail", "hotbed-keep go build -o bin/hotbed-keep ./cmd/hotbed 2>&1 | tail -3"},
		{bash("make 2>&1 | ./install.sh hotbed-keep | grep x"), "grep", "hotbed-keep make 2>&1 | ./install.sh hotbed-keep | grep x"},
		{bash("if true; then make 2>&1 | tail -n 20; fi"), "tail", "if true; then hotbed-keep make 2>&1 | tail -n 20; fi"},
		{bash("source ./env.sh; build 2>&1 | grep x"), "grep", "source ./env.sh; build 2>&1 | hotbed-keep | grep x"},
		{bash(`eval "$(env.sh)" && ./build 2>&1 | grep x`), "grep", `eval "$(env.sh)" && hotbed-keep ./build 2>&1 | grep x`},
		// One more command in a pipe would shift those its script counts.
		{bash("build 2>&1 | grep x; exit ${PIPESTATUS[1]}"), "grep", "hotbed-keep build 2>&1 | grep x; exit ${PIPESTATUS[1]}"},
		{bash("(make; make test) 2>&1 | grep x |& tail; exit ${PIPESTATUS[1]}"), "grep",
			"(make; make test) 2>&1 | { hotbed-keep | grep x; } |& tail; exit ${PIPESTATUS[1]}"},
		{bash("(make; make test) 2>&1 | {\n  grep x || true\n}\nexit ${PIPESTATUS[1]}"), "grep",
			"(make; make test) 2>&1 | { hotbed-keep | {\n  grep x || true\n}; }\nexit ${PIPESTATUS[1]}"},
		{[]string{"zsh", "-c", "make 2>&1 | grep x; exit $pipestatus[1]"}, "grep", "make 2>&1 | { hotbed-keep | grep x; }; exit $pipestatus[1]"},
		// Nor is hotbed-keep found on a PATH of the command's own.
		{bash("PATH=/usr/bin:/bin make 2>&1 | grep x"), "grep", "PATH=/usr/bin:/bin make 2>&1 | hotbed-keep | grep x"},
		{bash("shopt 2>&1 | grep glob"), "grep", "shopt 2>&1 | hotbed-keep | grep glob"},
		{[]string{"zsh", "-c", "whence -v make 2>&1 | grep x"}, "grep", "whence -v make 2>&1 | hotbed-keep | grep x"},
		// A pipe that drops twice, or is in one that drops more.
		{bash("make 2>&1 | grep FAIL |& tail"), "grep", "hotbed-keep make 2>&1 | grep FAIL |& tail"},
		{bash("make 2>&1 | grep FAIL | ./sum.sh 2>&1 | tail"), "grep", "hotbed-keep make 2>&1 | grep FAIL | hotbed-keep ./sum.sh 2>&1 | tail"},
		{bash("(make 2>&1 | grep FAIL) | tail"), "grep tail", "(hotbed-keep make 2>&1 | grep FAIL) | tail"},
		{bash("(make 2>&1 | grep FAIL; make test) 2>&1 | tail"), "grep tail", "(hotbed-keep make 2>&1 | grep FAIL; make test) 2>&1 | hotbed-keep | tail"},
		// Its line alone is changed, not what it reads.
		{bash("cd x\npython3 - 2>&1 <<'PY' | tail\nprint(42)\nPY\nls"), "tail", "cd x\nhotbed-keep python3 - 2>&1 <<'PY' | tail\nprint(42)\nPY\nls"},
		{bash("make 2>&1 \\\n  | tail"), "tail", "hotbed-keep make 2>&1 \\\n  | tail"},
		// Words are what the shell makes of them, and options what the program
		// does.
		{bash(`make 2>&1 | "grep" FAIL`), "grep", `hotbed-keep make 2>&1 | "grep" FAIL`},
		{bash(`"./my build" 2>&1 | \grep FAIL`), "grep", `hotbed-keep "./my build" 2>&1 | \grep FAIL`},
		{bash("make 2>&1 | grep -equeue"), "grep", "hotbed-keep make 2>&1 | grep -equeue"},
		{bash("make 2>&1 | grep -A 3 -e -q"), "grep", "hotbed-keep make 2>&1 | grep -A 3 -e -q"},
		{bash("make 2>&1 | rg -- -q"), "rg", "hotbed-keep make 2>&1 | rg -- -q"},
		{bash("make 2>&1 | tail -n 1"), "tail", "hotbed-keep make 2>&1 | tail -n 1"},
		// A filter that another program runs.
		{bash("make 2>&1 | stdbuf -oL grep FAIL"), "grep", "hotbed-keep make 2>&1 | stdbuf -oL grep FAIL"},
		{bash("make 2>&1 | timeout -k 5 60 env -u X A=$b LC_ALL=C nice -n 5 grep FAIL"), "grep",
			"hotbed-keep make 2>&1 | timeout -k 5 60 env -u X A=$b LC_ALL=C nice -n 5 grep FAIL"},
		// A filter that reads for a group.
		{bash("make 2>&1 | { grep FAIL || true; }"), "grep", "hotbed-keep make 2>&1 | { grep FAIL || true; }"},
		{bash("make 2>&1 | (echo failed:; grep FAIL | sort) | cat"), "grep", "hotbed-keep make 2>&1 | (echo failed:; grep FAIL | sort) | cat"},
		{bash("fails() { grep FAIL; }; make 2>&1 | fails"), "grep", "fails() { grep FAIL; }; hotbed-keep make 2>&1 | fails"},
		// hotbed-keep has the errors only where they go with the output.
		{bash("hotbed-keep make 2>&1 >/dev/null | grep FAIL"), "grep", "hotbed-keep make 2>&1 >/dev/null | hotbed-keep | grep FAIL"},
		{bash("make 2>&1 | hotbed-keep sort 2>&1 >out | grep FAIL"), "grep", "make 2>&1 | hotbed-keep sort 2>&1 >out | hotbed-keep | grep FAIL"},

		// Only what it prints: its errors still show.
		{bash("ls -t | head -1; git log | grep x"), "", ""},
		{bash("make 2>/dev/null | grep x"), "", ""},
		{bash("make >&2 | grep x"), "", ""},
		{bash("make >out 2>&1 | grep x"), "", ""},
		{bash("make &>out | grep x"), "", ""},
		// Kept already.
		{bash("hotbed-keep make 2>&1 | grep x | head"), "", ""},
		{bash("make 2>&1 | hotbed-keep | grep x"), "", ""},
		{bash("make 2>&1 | sed s/a/b/ | /run/hotbed/bin/hotbed-keep | grep x"), "", ""},
		{bash("timeout 60 hotbed-keep make 2>&1 | grep x"), "", ""},
		{bash("(hotbed-keep make; hotbed-keep make test) 2>&1 | grep x"), "", ""},
		{bash("{ cd src && echo building; hotbed-keep make; } 2>&1 | grep x"), "", ""},
		{bash("for t in a b; do hotbed-keep ./$t.sh; done 2>&1 | grep x"), "", ""},
		{bash("t() { hotbed-keep ./t.sh; }; t 2>&1 | grep x"), "", ""},
		{bash("(make 2>&1 | hotbed-keep | sort) | grep x"), "", ""},
		{bash("r() { r; }; r 2>&1 | grep x"), "", ""},
		{bash("make 2>&1 | hotbed-keep sort | grep x"), "", ""},
		{bash("make 2>&1 | tee build.log | tail"), "", ""},
		{bash("make 2>&1 | tee -a build.log"), "", ""},
		{bash(`make 2>&1 | "hotbed-keep" | tail`), "", ""},
		{bash(`make 2>&1 | tee "build.log" | tail`), "", ""},
		{bash("make 2>&1 | stdbuf -oL tee build.log | tail"), "", ""},
		{bash("make 2>&1 | { tee build.log; } | tail"), "", ""},
		// Nothing is dropped, or it is but a filter's own errors.
		{bash("make 2>&1 | tail -n +1"), "", ""},
		{bash("make 2>&1 | tail -n+1"), "", ""},
		{bash("make 2>&1 | tail --lines=+1"), "", ""},
		{bash("make 2>&1 | rg --passthru FAIL"), "", ""},
		{bash("grep -rn FAIL logs 2>&1 | head -50"), "", ""},
		// A pattern inside quotes, ||, no pipe, no filter.
		{bash(`echo "a 2>&1 | grep b"`), "", ""},
		{bash("make 2>&1 || grep -r x ."), "", ""},
		{bash("make 2>&1 | grep x <<<text"), "", ""},
		{bash("grep FAIL log.txt 2>&1"), "", ""},
		{bash("make 2>&1 | wc -l"), "", ""},
		// What a script does for itself (#17034).
		{bash(`VAR=$(make 2>&1 | head -n 1); echo "$VAR"`), "", ""},
		{bash(`if ! cat foo 2>&1 | grep "PyRuntime"; then echo missing; fi`), "", ""},
		{bash(`while make 2>&1 | grep x; do sleep 1; done`), "", ""},
		{bash(`cmd 2>&1 | grep -iq pattern && echo ok`), "", ""},
		{bash(`cmd 2>&1 | grep "-q" pattern && echo ok`), "", ""},
		{bash(`cmd 2>&1 | grep pattern --quiet && echo ok`), "", ""},
		{bash(`diff <(sort a 2>&1 | grep x) <(sort b 2>&1 | head -5)`), "", ""},
		{bash(`make 2>&1 | grep WARN > warns.log`), "", ""},
		{bash(`(make 2>&1 | grep WARN) > warns.log`), "", ""},
		{bash(`for t in a b; do ./$t.sh 2>&1 | grep WARN; done >> warns.log`), "", ""},
		{bash(`make 2>&1 | { grep WARN || true; } > warns.log`), "", ""},
		{bash(`make 2>&1 | if grep -q WARN; then echo some; fi`), "", ""},
		{bash(`make 2>&1 | { grep -q WARN && echo some; }`), "", ""},
		{bash(`make 2>&1 | while read -r l; do echo "$l"; done`), "", ""},
		// Not a shell script.
		{[]string{"cargo", "test", "2>&1", "|", "grep", "x"}, "", ""},
		{[]string{"bash", "script.sh"}, "", ""},
		{bash("unterminated 'quote 2>&1 | grep x"), "", ""},
	} {
		pipes, keeping := LossyPipes(tc.args)
		var filters []string
		for _, l := range pipes {
			filters = append(filters, l.Filter)
		}
		if got := strings.Join(filters, " "); got != tc.filters {
			t.Errorf("LossyPipes(%q) finds %q, want %q", tc.args, got, tc.filters)
		}
		if tc.filters == "" {
			if keeping != nil {
				t.Errorf("LossyPipes(%q) would change %v, with nothing lost", tc.args, keeping)
			}
			continue
		}
		if got := changed(tc.args, keeping); got != tc.kept {
			t.Errorf("LossyPipes(%q) keeps it with\n     %q\nwant %q", tc.args, got, tc.kept)
		}
	}
}

// Whatever the pipe, what LossyPipes says to run instead is a script that
// loses nothing itself, with as many lines as it had.
func TestKeepingIsNotLossy(t *testing.T) {
	t.Parallel()
	sources := []string{"make 2>&1 |", "make |&", "make 2>&1 >/dev/null |", "shopt |&", "(make; ./t.sh) 2>&1 |", "f 2>&1 |",
		"(make 2>&1 | grep x; ls) 2>&1 |", "hotbed-keep make |&", "for i in 1 2; do make |& tail; done |&", "PATH=/bin make |&", "cat 2>&1 <<X |\nbody\nX\n"}
	stages := []string{"", "grep x |", "grep x |&", "sort |&", "tee log |", "hotbed-keep sort |", "hotbed-keep sort 2>&1 >out |", "(make | tail) |&",
		"{ make |& hotbed-keep grep x; } |", "{ grep x || true; } |&"}
	filters := []string{"tail", "env A=b hotbed-keep head", "(sort | tail) 2>&1 | head", "f", "{ grep x || f; }"}
	for _, source := range sources {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			for _, a := range stages {
				for _, b := range stages {
					for i, filter := range filters {
						last := []string{"echo done", "echo ${PIPESTATUS[1]}"}[i%2]
						script := "f() { make |& tail; }; " + strings.Join([]string{source, a, b, filter}, " ") + "\n" + last
						args := []string{"bash", "-c", script}
						_, keeping := LossyPipes(args)
						args[2] = changed(args, keeping)
						if _, err := syntax.NewParser().Parse(strings.NewReader(args[2]), ""); err != nil {
							t.Errorf("%q does not parse: %v", args[2], err)
						}
						if again, _ := LossyPipes(args); again != nil {
							t.Errorf("%q, for %q, is lossy too: %v", args[2], script, again)
						}
						bare := strings.NewReplacer("{ "+Name+" | ", "", Name+" | ", "", Name+" ", "", "; }", "")
						if bare.Replace(args[2]) != bare.Replace(script) {
							t.Errorf("%q changes more of %q than to keep what it drops", args[2], script)
						}
					}
				}
			}
		})
	}
}

// hotbed-keep cannot run any of bash's own commands.
func TestBuiltins(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("bash", "-c", "compgen -b").Output()
	must(t, err)
	for name := range strings.FieldsSeq(string(out)) {
		if !builtins[name] {
			t.Errorf("bash has a builtin %s that LossyPipes would put hotbed-keep before", name)
		}
	}
}

// changed is the script of args, its last word, with the lines of keeping in
// place of its own.
func changed(args []string, keeping []Line) string {
	lines := strings.Split(args[len(args)-1], "\n")
	for _, l := range keeping {
		lines[max(l.Number-1, 0)] = l.Text
	}
	return strings.Join(lines, "\n")
}
