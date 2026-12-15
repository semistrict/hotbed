package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"golang.org/x/sys/unix"
)

// The refusal promises reuse of a pass from hotbed ci trigger only when the
// job's spec lets CI reuse it, and names every job that runs the command.
func TestCIRunsThisErrorSaysWhetherATriggeredPassIsReused(t *testing.T) {
	t.Parallel()
	job := func(reusable bool) *pb.CoveringCIJob {
		return &pb.CoveringCIJob{
			Workflow: "ci", JobKey: "test", JobName: "test (clippy)", Reusable: reusable,
			Events: []string{"pull_request", "push"},
			Steps:  []*pb.CoveredCIStep{{Index: 4, Name: "clippy"}, {Index: 5, Name: "rustfmt"}},
		}
	}
	e := ciRunsThisError([]*pb.CoveringCIJob{job(true), {Workflow: "nightly", JobKey: "lint", JobName: "lint", Events: []string{"push"}, Steps: []*pb.CoveredCIStep{{Index: 0, Name: "clippy"}}}})
	if e.Code != api.CodeCIRunsThis {
		t.Fatalf("code %s, want CI_RUNS_THIS", e.Code)
	}
	for _, want := range []string{
		`workflow ci, job "test (clippy)" (step #4 "clippy", #5 "rustfmt"), on every pull request and every branch push`,
		`workflow nightly, job "lint" (step #0 "clippy"), on every branch push`,
	} {
		if !strings.Contains(e.Message, want) {
			t.Errorf("message %q lacks %q", e.Message, want)
		}
	}
	if !strings.Contains(e.Suggestion, "`hotbed ci trigger ci --job test --event pull_request`: CI's own job, whose pass CI reuses for the same tree") {
		t.Errorf("reusable suggestion = %q", e.Suggestion)
	}
	if s := ciRunsThisError([]*pb.CoveringCIJob{job(false)}).Suggestion; strings.Contains(s, "reuses") || !strings.Contains(s, "CI runs it again once you push") {
		t.Errorf("non-reusable suggestion = %q, want it to say CI runs the job again", s)
	}
	changed := job(true)
	changed.WorkflowChanged = true
	if s := ciRunsThisError([]*pb.CoveringCIJob{changed}).Suggestion; strings.Contains(s, "hotbed ci trigger ci") || !strings.Contains(s, "your checkout changes workflow ci") {
		t.Errorf("suggestion for a changed workflow = %q, want no trigger of the registered copy", s)
	}
}

// CI runs a change's workflows as its checkout has them: run and ci covers
// send them, by path in the repo, so the controller reads those rather than
// the registered copies.
func TestCheckoutWorkflowsAreTheCheckoutsWorkflowFiles(t *testing.T) {
	t.Parallel()
	if got := checkoutWorkflows(""); got != nil {
		t.Errorf("no checkout: %v, want none", got)
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, ".github/workflows/ci.yml"), "name: ci\n")
	write(t, filepath.Join(dir, ".github/workflows/nightly.yaml"), "name: nightly\n")
	write(t, filepath.Join(dir, ".github/workflows/README.md"), "not a workflow\n")
	write(t, filepath.Join(dir, "ci.yml"), "not in workflows\n")
	got := checkoutWorkflows(dir)
	if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, []string{".github/workflows/ci.yml", ".github/workflows/nightly.yaml"}) {
		t.Fatalf("checkout workflows = %v", keys)
	}
	if got[".github/workflows/ci.yml"] != "name: ci\n" {
		t.Errorf("ci.yml = %q", got[".github/workflows/ci.yml"])
	}
	// A FIFO would block the run, and a huge file cost it: neither is read.
	if err := unix.Mkfifo(filepath.Join(dir, ".github/workflows/pipe.yml"), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, ".github/workflows/huge.yml"), strings.Repeat("#", maxWorkflowFileBytes+1))
	if keys := slices.Sorted(maps.Keys(checkoutWorkflows(dir))); !slices.Equal(keys, []string{".github/workflows/ci.yml", ".github/workflows/nightly.yaml"}) {
		t.Errorf("checkout workflows with a FIFO and a huge file = %v", keys)
	}
	if err := os.RemoveAll(filepath.Join(dir, ".github")); err != nil {
		t.Fatal(err)
	}
	if got := checkoutWorkflows(dir); len(got) != 0 {
		t.Errorf("a checkout without workflows: %v", got)
	}
}
