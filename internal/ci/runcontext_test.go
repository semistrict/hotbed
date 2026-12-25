package ci

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobReportsActionsReadingTheRun(t *testing.T) {
	const run = "shell: bash\n      run: echo "
	for action, want := range map[string]bool{
		run + "make":                   false,
		run + "make ${{ github.sha }}": true,
		"uses: actions/upload-artifact@v4\n      with: {path: x}": true,
	} {
		dir := t.TempDir()
		// Reached through another action, as a job's setup often is.
		for name, step := range map[string]string{"outer": "uses: ./inner", "inner": action} {
			if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
				t.Fatal(err)
			}
			yml := "runs:\n  using: composite\n  steps:\n    - " + step + "\n"
			if err := os.WriteFile(filepath.Join(dir, name, "action.yml"), []byte(yml), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		res := ExecuteJob(context.Background(), JobSpec{
			RunID: "ci-1", JobID: "ci-1/a", JobKey: "a", WorkDir: dir,
			WorkflowYAML: "on: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: ./outer\n",
		}, io.Discard, io.Discard)
		if res.Conclusion != "success" || res.ReadsRun != want {
			t.Errorf("%q: conclusion %s (%s), ReadsRun %v, want %v", action, res.Conclusion, res.ErrorMsg, res.ReadsRun, want)
		}
	}
}

func TestActionReadsRun(t *testing.T) {
	composite := func(step string) string {
		return "name: a\ninputs:\n  who:\n    default: ${{ runner.os }}\nruns:\n  using: composite\n  steps:\n    - " +
			strings.ReplaceAll(step, "\n", "\n      ") + "\n"
	}
	for _, tc := range []struct {
		uses, action string
		want         bool
	}{
		{"./a", composite("run: make ${{ inputs.who }} ${{ steps.x.outputs.y }}"), false},
		{"./a", composite("run: $GITHUB_ACTION_PATH/x >> $GITHUB_OUTPUT # see github.com/a/b"), false},
		{"./a", composite("run: ${{ github.action_path }}/x ${{ env.HOME }} ${{ env['HOME'] }}"), false},
		{"./a", composite("run: echo 'it needs github, env and more' ${{ format('needs github {0}', 1) }}"), false},
		{"./a", composite("run: x\n# ${{ github.sha }} is in a comment"), false},
		{"./a", composite("run: echo ${{ github.action_path }}${{ github.sha }}"), true},
		{"./a", composite("run: echo ${{ github['sha'] }}"), true},
		{"./a", composite("run: echo ${{ github[inputs.who] }}"), true},
		{"./a", composite("run: echo '${{ toJSON (github) }}'"), true},
		{"./a", composite("run: echo '${{ toJSON(env) }}'"), true},
		{"./a", composite("run: echo $GITHUB_SHA"), true},
		{"./a", composite("run: echo $HOTBED_CI_RUN_ID"), true},
		{"./a", composite("run: echo ${{ needs.build.outputs.v }}"), true},
		{"./a", composite("run: test --shards ${{ strategy.job-total }}"), true},
		{"./a", composite("run: x\nif: github.ref == 'refs/heads/main'"), true},
		{"./a", composite("run: |\n  test \"${{\n  github.sha }}\""), true},
		{"./a", strings.Replace(composite("run: x"), "runner.os", "github.sha", 1), true},
		{"./a", "runs: [", true},
		{"o/a@v1", "runs:\n  using: node24\n  main: x.js\n", true},
		{"o/a@v1", "runs:\n  using: docker\n  image: x\n", true},
		{"actions/setup-node@v4", "runs:\n  using: node24\n  main: x.js\n", false},
	} {
		if got := actionReadsRun(tc.uses, []byte(tc.action)); got != tc.want {
			t.Errorf("actionReadsRun(%s) = %v, want %v\n%s", tc.uses, got, tc.want, tc.action)
		}
	}
}
