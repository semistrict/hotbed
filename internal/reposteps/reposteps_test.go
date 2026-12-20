package reposteps

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/gitops"
)

func TestStepsRunInTheRepoInFileNameOrder(t *testing.T) {
	steps, err := Steps("ratel", []File{
		{Name: "20-build.sh", Script: "# hotbed: every-pull\ngo build ./...\n"},
		{Name: "10-go.sh", Script: "install-go\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("got %d steps, want 2", len(steps))
	}
	if got := steps[0].Name + " " + steps[1].Name; got != "ratel/10-go ratel/20-build" {
		t.Fatalf("names in order = %q", got)
	}
	if steps[0].Script != "cd 'ratel'\ninstall-go\n" {
		t.Fatalf("script = %q", steps[0].Script)
	}
	if steps[0].EveryPull || !steps[1].EveryPull {
		t.Fatalf("every-pull = %v, %v; want false, true", steps[0].EveryPull, steps[1].EveryPull)
	}
	if steps[0].Hash != api.StepHash(steps[0].Script) || len(steps[0].Hash) != 12 {
		t.Fatalf("hash = %q, want api.StepHash of the script it runs", steps[0].Hash)
	}
}

func TestStepsRefuseWhatIsNotAStep(t *testing.T) {
	for _, tc := range []struct {
		file File
		want string
	}{
		{File{Name: "README.md", Script: "notes"}, "ratel's .hotbed/steps/README.md is not a step file: each file there is a step, named like 20-playwright.sh"},
		{File{Name: "Build.sh", Script: "make"}, "ratel's .hotbed/steps/Build.sh is not a step file: each file there is a step, named like 20-playwright.sh"},
		{File{Name: "10-go.sh", Script: "# hotbed: everypull\n"}, `ratel's .hotbed/steps/10-go.sh: unknown directive "# hotbed: everypull"`},
		{File{Name: "10-go.sh", Script: "\n  \n"}, "ratel's .hotbed/steps/10-go.sh is empty"},
	} {
		_, err := Steps("ratel", []File{tc.file})
		if api.CodeOf(err) != api.CodeInvalidArgs || api.FromConnect(err).Message != tc.want {
			t.Errorf("Steps(%s) = %v, want INVALID_ARGS %q", tc.file.Name, err, tc.want)
		}
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFromTreeReadsTheCommitsStepsAndFromDirTheWorktrees(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	write(t, filepath.Join(dir, "main.go"), "package main\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "no steps")
	none := git(t, dir, "rev-parse", "HEAD")
	write(t, filepath.Join(dir, Dir, "10-go.sh"), "install-go\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "a step")
	one := git(t, dir, "rev-parse", "HEAD")
	write(t, filepath.Join(dir, Dir, "10-go.sh"), "install-go 1.27\n")

	g := gitops.Git{Dir: dir}
	got, err := FromTree(t.Context(), g, none)
	if err != nil || len(got) != 0 {
		t.Fatalf("FromTree(no steps) = %v, %v; want none", got, err)
	}
	got, err = FromTree(t.Context(), g, one)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (File{Name: "10-go.sh", Script: "install-go\n"}) {
		t.Fatalf("FromTree(one step) = %q", got)
	}
	got, err = FromDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (File{Name: "10-go.sh", Script: "install-go 1.27\n"}) {
		t.Fatalf("FromDir = %q", got)
	}
	got, err = FromDir(t.TempDir())
	if err != nil || len(got) != 0 {
		t.Fatalf("FromDir(no steps) = %v, %v; want none", got, err)
	}
}

func TestFromTreeRefusesADirectoryInSteps(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	write(t, filepath.Join(dir, Dir, "lib", "helper.sh"), "true\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "nested")
	_, err := FromTree(t.Context(), gitops.Git{Dir: dir}, "HEAD")
	if api.CodeOf(err) != api.CodeInvalidArgs || api.FromConnect(err).Message != ".hotbed/steps/lib is not a step file (a tree of mode 040000)" {
		t.Fatalf("FromTree = %v", err)
	}
}

// The config repo's steps of a project run in /work, beside every checkout
// of it: no cd, named .hotbed/<name>.
func TestConfigStepsRunInWork(t *testing.T) {
	steps, err := ConfigSteps("rewindvm", []File{{Name: "10-deps.sh", Script: "cd rewindvm && make deps\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].Name != ".hotbed/10-deps" || steps[0].Script != "cd rewindvm && make deps\n" || steps[0].Hash != api.StepHash(steps[0].Script) {
		t.Fatalf("ConfigSteps = %v", steps)
	}
	_, err = ConfigSteps("rewindvm", []File{{Name: "notes.txt", Script: "x"}})
	if api.CodeOf(err) != api.CodeInvalidArgs || api.FromConnect(err).Message != "the config repo's projects/rewindvm/steps/notes.txt is not a step file: each file there is a step, named like 20-playwright.sh" {
		t.Fatalf("ConfigSteps(notes.txt) = %v", err)
	}
}

func TestFromTreeReadsMultipleStepsInBatch(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	want := []File{
		{Name: "10-one.sh", Script: "echo one\n"},
		{Name: "20-two.sh", Script: "echo two"}, // no trailing newline
		{Name: "30-three.sh", Script: "# hotbed: every-pull\nmake build\n"},
	}
	for _, f := range want {
		write(t, filepath.Join(dir, Dir, f.Name), f.Script)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "three steps")

	got, err := FromTree(t.Context(), gitops.Git{Dir: dir}, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("FromTree = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("step[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
