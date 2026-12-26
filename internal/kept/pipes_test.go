package kept

import (
	"os/exec"
	"slices"
	"testing"
)

func TestLossyPipes(t *testing.T) {
	bash := func(script string) []string { return []string{"bash", "-c", script} }
	type pipe struct{ filter, kept string }
	for _, tc := range []struct {
		args []string
		want []pipe
	}{
		{bash(`bazel test //... 2>&1 | rg "FAIL|Summary" | head -30`), []pipe{{"rg", `hotbed-keep bazel test //... 2>&1 | rg "FAIL|Summary" | head -30`}}},
		{[]string{"sh", "-c", "make |& grep -i error"}, []pipe{{"grep", "hotbed-keep make |& grep -i error"}}},
		{[]string{"/bin/bash", "-lc", "cargo test 2>&1 | /usr/bin/tail -n 50"}, []pipe{{"tail", "hotbed-keep cargo test 2>&1 | /usr/bin/tail -n 50"}}},
		{[]string{"bash", "-o", "pipefail", "-c", "go test ./... 2>&1 | grep FAIL"}, []pipe{{"grep", "hotbed-keep go test ./... 2>&1 | grep FAIL"}}},
		{bash("cd x && (make 2>&1 | egrep warn)"), []pipe{{"egrep", "hotbed-keep make 2>&1 | egrep warn"}}},
		{bash("LC_ALL=C make 2>&1 | rg x"), []pipe{{"rg", "LC_ALL=C hotbed-keep make 2>&1 | rg x"}}},
		// hotbed-keep before a command keeps what goes to its output, so not
		// errors that go down the pipe without it.
		{bash("make 2>&1 >/dev/null | head"), []pipe{{"head", "make 2>&1 >/dev/null | hotbed-keep | head"}}},
		{bash("make 3>&1 1>&2 2>&3 | head"), []pipe{{"head", "make 3>&1 1>&2 2>&3 | hotbed-keep | head"}}},
		// Through other programs first, and each of several commands.
		{bash("make 2>&1 | sort | uniq | head; ls\n./bench.sh 2>&1 | grep round; echo done"),
			[]pipe{{"head", "hotbed-keep make 2>&1 | sort | uniq | head"}, {"grep", "hotbed-keep ./bench.sh 2>&1 | grep round"}}},
		{bash("cat list | xargs make 2>&1 | tail"), []pipe{{"tail", "cat list | hotbed-keep xargs make 2>&1 | tail"}}},
		{bash("make 2>&1 | ./sum.sh 2>&1 | tail"), []pipe{{"tail", "make 2>&1 | ./sum.sh 2>&1 | hotbed-keep | tail"}}},
		// Errors go down the pipe from inside, too.
		{bash("{ make 2>&1; } | tail"), []pipe{{"tail", "{ make 2>&1; } | hotbed-keep | tail"}}},
		{bash("for t in a b; do ./$t.sh 2>&1; done | grep FAIL"), []pipe{{"grep", "for t in a b; do ./$t.sh 2>&1; done | hotbed-keep | grep FAIL"}}},
		{bash("t() { ./t.sh 2>&1; }; t | grep FAIL"), []pipe{{"grep", "t | hotbed-keep | grep FAIL"}}},
		{bash("(make | sort) 2>&1 | tail"), []pipe{{"tail", "(make | sort) 2>&1 | hotbed-keep | tail"}}},
		// What is kept is not all that comes down the pipe.
		{bash("(hotbed-keep make; make test) 2>&1 | grep FAIL"), []pipe{{"grep", "(hotbed-keep make; make test) 2>&1 | hotbed-keep | grep FAIL"}}},
		{bash("if hotbed-keep make; then make test; fi 2>&1 | grep FAIL"), []pipe{{"grep", "if hotbed-keep make; then make test; fi 2>&1 | hotbed-keep | grep FAIL"}}},
		{bash("(make | hotbed-keep) 2>&1 | grep FAIL"), []pipe{{"grep", "(make | hotbed-keep) 2>&1 | hotbed-keep | grep FAIL"}}},
		{bash("cat input | tee copy | make 2>&1 | grep FAIL"), []pipe{{"grep", "cat input | tee copy | hotbed-keep make 2>&1 | grep FAIL"}}},
		{bash("make 2>&1 | hotbed-keep grep FAIL | head"), []pipe{{"grep", "hotbed-keep make 2>&1 | hotbed-keep grep FAIL | head"}}},
		{bash("make 2>&1 | tee /dev/stderr | grep FAIL"), []pipe{{"grep", "hotbed-keep make 2>&1 | tee /dev/stderr | grep FAIL"}}},
		{bash("make 2>&1 | tee >(wc -l >&2) | grep FAIL"), []pipe{{"grep", "hotbed-keep make 2>&1 | tee >(wc -l >&2) | grep FAIL"}}},
		// What only the script's shell can run is kept from the pipe.
		{bash("(make; make test) 2>&1 | tail"), []pipe{{"tail", "(make; make test) 2>&1 | hotbed-keep | tail"}}},
		{bash("{ make; } |& tail"), []pipe{{"tail", "{ make; } |& hotbed-keep | tail"}}},
		{bash("build() { make; }; build 2>&1 | tail"), []pipe{{"tail", "build 2>&1 | hotbed-keep | tail"}}},
		{bash(". ./env.sh 2>&1 | tail"), []pipe{{"tail", ". ./env.sh 2>&1 | hotbed-keep | tail"}}},
		{bash("time make 2>&1 | tail"), []pipe{{"tail", "hotbed-keep make 2>&1 | tail"}}},
		{bash("$CC x.c 2>&1 | tail"), []pipe{{"tail", "$CC x.c 2>&1 | hotbed-keep | tail"}}},
		// To make, hotbed-keep is but a target; to timeout, what it runs.
		{bash("make hotbed-keep 2>&1 | grep FAIL"), []pipe{{"grep", "hotbed-keep make hotbed-keep 2>&1 | grep FAIL"}}},
		{bash("go build -o bin/hotbed-keep ./cmd/hotbed 2>&1 | tail -3"), []pipe{{"tail", "hotbed-keep go build -o bin/hotbed-keep ./cmd/hotbed 2>&1 | tail -3"}}},
		{bash("make 2>&1 | ./install.sh hotbed-keep | grep x"), []pipe{{"grep", "hotbed-keep make 2>&1 | ./install.sh hotbed-keep | grep x"}}},
		{bash("if true; then make 2>&1 | tail -n 20; fi"), []pipe{{"tail", "hotbed-keep make 2>&1 | tail -n 20"}}},

		// Only what it prints: its errors still show.
		{bash("ls -t | head -1; git log | grep x"), nil},
		{bash("make 2>/dev/null | grep x"), nil},
		{bash("make >&2 | grep x"), nil},
		{bash("make >out 2>&1 | grep x"), nil},
		{bash("make &>out | grep x"), nil},
		// Kept already.
		{bash("hotbed-keep make 2>&1 | grep x | head"), nil},
		{bash("make 2>&1 | hotbed-keep | grep x"), nil},
		{bash("make 2>&1 | sed s/a/b/ | /run/hotbed/bin/hotbed-keep | grep x"), nil},
		{bash("timeout 60 hotbed-keep make 2>&1 | grep x"), nil},
		{bash("(hotbed-keep make; hotbed-keep make test) 2>&1 | grep x"), nil},
		{bash("{ cd src && echo building; hotbed-keep make; } 2>&1 | grep x"), nil},
		{bash("for t in a b; do hotbed-keep ./$t.sh; done 2>&1 | grep x"), nil},
		{bash("t() { hotbed-keep ./t.sh; }; t 2>&1 | grep x"), nil},
		{bash("(make 2>&1 | hotbed-keep | sort) | grep x"), nil},
		{bash("r() { r; }; r 2>&1 | grep x"), nil},
		{bash("make 2>&1 | hotbed-keep sort | grep x"), nil},
		{bash("make 2>&1 | tee build.log | tail"), nil},
		{bash("make 2>&1 | tee -a build.log"), nil},
		// A pattern inside quotes, ||, no pipe, no filter.
		{bash(`echo "a 2>&1 | grep b"`), nil},
		{bash("make 2>&1 || grep -r x ."), nil},
		{bash("grep FAIL log.txt 2>&1"), nil},
		{bash("make 2>&1 | wc -l"), nil},
		// What a script does for itself (#17034).
		{bash(`VAR=$(make 2>&1 | head -n 1); echo "$VAR"`), nil},
		{bash(`if ! cat foo 2>&1 | grep "PyRuntime"; then echo missing; fi`), nil},
		{bash(`while make 2>&1 | grep x; do sleep 1; done`), nil},
		{bash(`cmd 2>&1 | grep -iq pattern && echo ok`), nil},
		{bash(`diff <(sort a 2>&1 | grep x) <(sort b 2>&1 | head -5)`), nil},
		{bash(`make 2>&1 | grep WARN > warns.log`), nil},
		// Not a shell script.
		{[]string{"cargo", "test", "2>&1", "|", "grep", "x"}, nil},
		{[]string{"bash", "script.sh"}, nil},
		{bash("unterminated 'quote 2>&1 | grep x"), nil},
	} {
		var got []pipe
		for _, l := range LossyPipes(tc.args) {
			got = append(got, pipe{l.Filter, l.Kept})
			// What it says to write instead is a script, and keeps.
			if err := exec.Command("bash", "-n", "-c", l.Kept).Run(); err != nil {
				t.Errorf("%q does not parse: %v", l.Kept, err)
			}
			if again := LossyPipes(bash(l.Kept)); again != nil {
				t.Errorf("%q is lossy too: %v", l.Kept, again)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("LossyPipes(%q)\n got %q\nwant %q", tc.args, got, tc.want)
		}
	}
}
