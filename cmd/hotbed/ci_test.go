package main

import (
	"os"
	"path/filepath"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestCICommandsAndSurgicalDAGReruns(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "demo")

	wfPath := filepath.Join(t.TempDir(), "ci.yml")
	wfYAML := `name: Demo CI
on: [push, pull_request]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo build
  test:
    needs: build
    strategy:
      matrix:
        slot: [a, b]
    steps:
      - run: echo test
  deploy:
    needs: test
    steps:
      - run: echo deploy
`
	if err := os.WriteFile(wfPath, []byte(wfYAML), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}

	var run pb.CIRun
	c.ok(&run, "ci", "run", "-p", "demo", "--workflow", wfPath, "--workflow-file", ".github/workflows/ci.yml")
	if run.GetId() == "" || run.GetWorkflowName() != "Demo CI" || run.GetProject() != "demo" {
		t.Fatalf("ci run = %v", &run)
	}

	var listed pb.ListCIRunsResponse
	c.ok(&listed, "ci", "ls", "-p", "demo")
	if len(listed.GetRuns()) != 1 || listed.GetRuns()[0].GetId() != run.GetId() {
		t.Fatalf("ci ls = %v", &listed)
	}

	var detail pb.CIRunDetail
	c.ok(&detail, "ci", "show", run.GetId())
	if len(detail.GetJobs()) != 4 {
		t.Fatalf("expected 4 expanded DAG jobs (build + 2 matrix test legs + deploy), got %d", len(detail.GetJobs()))
	}

	// Surgical single-matrix-leg rerun: only test-1 increments attempt to 2; build, test-0, deploy stay at 1.
	var rerun pb.CIRunDetail
	c.ok(&rerun, "ci", "rerun-node", run.GetId(), "--mode", "single", "--job-id", run.GetId()+"/test-1", "--env", "DEBUG=1", "--vm-cpus", "4", "--vm-mem", "8G")
	attempts := map[string]int32{}
	for _, j := range rerun.GetJobs() {
		attempts[j.GetId()] = j.GetAttempt()
	}
	if attempts[run.GetId()+"/build"] != 1 || attempts[run.GetId()+"/test-0"] != 1 || attempts[run.GetId()+"/deploy"] != 1 || attempts[run.GetId()+"/test-1"] != 2 {
		t.Fatalf("unexpected attempts after single matrix leg rerun: %#v", attempts)
	}

	// Downstream rerun from `test` bumps test-0, test-1, and deploy while leaving `build` at 1.
	var rerunDS pb.CIRunDetail
	c.ok(&rerunDS, "ci", "rerun-node", run.GetId(), "--mode", "downstream", "--job", "test")
	for _, j := range rerunDS.GetJobs() {
		attempts[j.GetId()] = j.GetAttempt()
	}
	if attempts[run.GetId()+"/build"] != 1 || attempts[run.GetId()+"/deploy"] != 2 {
		t.Fatalf("unexpected attempts after downstream rerun: %#v", attempts)
	}

	// Read log & outputs + sweep expired R2 objects + cancel.
	var logResp pb.GetCILogResponse
	c.ok(&logResp, "ci", "log", run.GetId(), "--job-id", run.GetId()+"/build")

	var outResp pb.GetCIOutputResponse
	c.ok(&outResp, "ci", "output", run.GetId(), "--job-id", run.GetId()+"/build")

	var gcResp pb.SweepCIObjectsResponse
	c.ok(&gcResp, "ci", "gc", "--dry-run")

	var cancelled pb.CIRun
	c.ok(&cancelled, "ci", "cancel", run.GetId())
	if cancelled.GetConclusion() != "cancelled" {
		t.Fatalf("expected cancelled conclusion, got %q", cancelled.GetConclusion())
	}

	// Register, list, trigger, and unregister a workflow definition.
	var reg pb.CIWorkflow
	c.ok(&reg, "ci", "register", "ci", "-p", "demo", "--workflow", wfPath, "--workflow-file", ".github/workflows/ci.yml")
	if reg.GetName() != "ci" || reg.GetProject() != "demo" || reg.GetJobCount() != 3 || reg.GetMatrixJobCount() != 4 {
		t.Fatalf("ci register = %v", &reg)
	}

	var wfs pb.ListCIWorkflowsResponse
	c.ok(&wfs, "ci", "workflows", "-p", "demo")
	if len(wfs.GetWorkflows()) != 1 || wfs.GetWorkflows()[0].GetName() != "ci" {
		t.Fatalf("ci workflows = %v", &wfs)
	}

	var trig pb.CIRun
	c.ok(&trig, "ci", "trigger", "ci", "-p", "demo")
	if trig.GetId() == "" || trig.GetWorkflowName() != "Demo CI" {
		t.Fatalf("ci trigger = %v", &trig)
	}
	c.ok(nil, "ci", "cancel", trig.GetId())

	var unreg pb.UnregisterCIWorkflowResponse
	c.ok(&unreg, "ci", "unregister", "ci", "-p", "demo")
	if unreg.GetProject() != "demo" || unreg.GetName() != "ci" {
		t.Fatalf("ci unregister = %v", &unreg)
	}
}
