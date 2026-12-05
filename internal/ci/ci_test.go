package ci

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkflowExecuteJobCompositeCacheMaskingAndOverrides(t *testing.T) {
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, ".github", "actions", "greet"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, "go.sum"), []byte("v1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, ".github", "actions", "greet", "action.yml"), []byte(`
name: Greet
inputs:
  who:
    default: world
outputs:
  msg:
    value: ${{ steps.say.outputs.msg }}
runs:
  using: composite
  steps:
    - id: say
      shell: bash
      run: echo "msg=hi-${{ inputs.who }}" >> "$GITHUB_OUTPUT"
`), 0o644)

	wfYAML := `
name: Hotbed CI Test
on: push
jobs:
  build:
    runs-on: ubuntu-latest
    outputs:
      greeting: ${{ steps.g.outputs.msg }}
      upstream: ${{ needs.prep.outputs.token }}
      hash: ${{ steps.h.outputs.val }}
    steps:
      - uses: actions/checkout@v4
      - id: g
        uses: ./.github/actions/greet
        with:
          who: ${{ matrix.target }}
      - id: h
        run: |
          echo "SECRET_TOKEN_XYZ"
          echo "::add-mask::DYN_MASK_123"
          echo "DYN_MASK_123 leaked?"
          echo "::warning file=go.sum,line=1::check hash"
          echo "val=${{ hashFiles('go.sum') }}" >> "$GITHUB_OUTPUT"
          echo "## Summary" >> "$GITHUB_STEP_SUMMARY"
      - name: Override Target
        run: exit 1
`
	var stdout, stderr bytes.Buffer
	res := ExecuteJob(context.Background(), JobSpec{
		RunID:        "ci-1",
		JobID:        "ci-1/build",
		JobKey:       "build",
		Attempt:      2,
		Repo:         "semistrict/hotbed",
		Ref:          "refs/heads/main",
		Event:        "push",
		WorkflowYAML: wfYAML,
		WorkDir:      tmp,
		Matrix:       map[string]any{"target": "hotbed"},
		Needs: map[string]NeedsContext{
			"prep": {Result: "success", Outputs: map[string]string{"token": "from-r2"}},
		},
		Secrets:       map[string]string{"TOK": "SECRET_TOKEN_XYZ"},
		StepOverrides: map[int]string{3: "echo overridden-ok"},
	}, &stdout, &stderr)

	if res.Conclusion != "success" {
		t.Fatalf("expected success, got %s (err=%s)\nstdout:\n%s\nstderr:\n%s", res.Conclusion, res.ErrorMsg, stdout.String(), stderr.String())
	}
	if res.Outputs["greeting"] != "hi-hotbed" || res.Outputs["upstream"] != "from-r2" || len(res.Outputs["hash"]) != 64 {
		t.Fatalf("unexpected outputs: %#v", res.Outputs)
	}
	if strings.Contains(stdout.String(), "SECRET_TOKEN_XYZ") || strings.Contains(stdout.String(), "DYN_MASK_123") {
		t.Fatalf("secret leaked in stdout: %s", stdout.String())
	}
	if len(res.Annotations) != 1 || res.Annotations[0].Level != "warning" || res.Annotations[0].File != "go.sum" {
		t.Fatalf("unexpected annotations: %#v", res.Annotations)
	}
	if !strings.Contains(res.Summary, "## Summary") {
		t.Fatalf("missing step summary: %q", res.Summary)
	}
}
