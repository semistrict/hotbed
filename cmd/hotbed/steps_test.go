package main

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// TestStepLsAndShowIgnoreOtherProjectsCheckout guards against checkout bleed:
// step ls and step show must only include .hotbed/steps from the current
// checkout when that checkout's repo belongs to the target project.
func TestStepLsAndShowIgnoreOtherProjectsCheckout(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.setenv("HOTBED_PROJECT", "")
	c.setenv("HOTBED_REPO", "")

	appOrigin := upstream(t)
	c.ok(nil, "project", "add", "app", "--repo", appOrigin)
	c.ok(nil, "repo", "add", "app", appOrigin)

	otherOrigin := upstream(t)
	c.ok(nil, "project", "add", "other", "--repo", otherOrigin)
	c.ok(nil, "repo", "add", "other", otherOrigin)
	c.ok(nil, "step", "set", "-p", "other", "10-tool", "--", "echo from-other")
	c.ok(nil, "step", "set", "-p", "other", "build", "--", "echo build-other")

	thirdOrigin := upstream(t)
	c.ok(nil, "project", "add", "combo", "--shared", "--repo", appOrigin, "--repo", thirdOrigin)
	c.ok(nil, "repo", "add", "third", thirdOrigin, "--project", "combo")

	appDir := filepath.Join(t.TempDir(), "app")
	gitIn(t, filepath.Dir(appDir), "clone", "--quiet", appOrigin, appDir)
	write(t, filepath.Join(appDir, ".hotbed/steps/10-tool.sh"), "echo from-app\n")
	write(t, filepath.Join(appDir, ".hotbed/steps/20-only-app.sh"), "echo only-app\n")
	c.chdir(appDir)

	stepNames := func(args ...string) []string {
		t.Helper()
		ls := &pb.ListStepsResponse{}
		c.ok(ls, args...)
		var names []string
		for _, s := range ls.Steps {
			names = append(names, s.Step.Name)
		}
		return names
	}

	// 1. Listing another project from app's checkout must not include app's steps.
	if got := stepNames("step", "ls", "-p", "other"); !slices.Equal(got, []string{"10-tool", "build"}) {
		t.Errorf("step ls -p other = %v, want [10-tool build]", got)
	}

	// 2. step show for another project must not be shadowed by or leak app's checkout steps.
	if code, out, stderr := c.hotbed("step", "show", "-p", "other", "10-tool"); code != 0 || out != "echo from-other\n" {
		t.Errorf("step show -p other 10-tool: exit %d, out=%q, stderr=%q; want echo from-other", code, out, stderr)
	}
	for _, name := range []string{"20-only-app", "app/20-only-app"} {
		if _, e := c.fails("step", "show", "-p", "other", name); e.Code != api.CodeNotFound {
			t.Errorf("step show -p other %s = %+v, want NOT_FOUND", name, e)
		}
	}

	// 3. Explicit -r contradicting -p fails hard.
	if _, e := c.fails("step", "ls", "-p", "other", "-r", "app"); e.Code != api.CodeInvalidArgs {
		t.Errorf("step ls -p other -r app = %+v, want INVALID_ARGS", e)
	}
	if _, e := c.fails("step", "show", "-p", "other", "-r", "app", "10-tool"); e.Code != api.CodeInvalidArgs {
		t.Errorf("step show -p other -r app 10-tool = %+v, want INVALID_ARGS", e)
	}

	// 4. Inherited HOTBED_REPO in env does not break querying another project with -p.
	c.setenv("HOTBED_REPO", "app")
	if got := stepNames("step", "ls", "-p", "other"); !slices.Equal(got, []string{"10-tool", "build"}) {
		t.Errorf("step ls -p other with HOTBED_REPO=app = %v, want [10-tool build]", got)
	}
	if code, out, stderr := c.hotbed("step", "show", "-p", "other", "10-tool"); code != 0 || out != "echo from-other\n" {
		t.Errorf("step show -p other 10-tool with HOTBED_REPO=app: exit %d, out=%q, stderr=%q", code, out, stderr)
	}
	c.setenv("HOTBED_REPO", "")

	// 5. Session bound to other project while sitting in app's checkout.
	c.ok(nil, "session", "start", "-p", "other", "other-fox")
	if got := stepNames("step", "ls", "-s", "other-fox"); !slices.Equal(got, []string{"10-tool", "build"}) {
		t.Errorf("step ls -s other-fox = %v, want [10-tool build]", got)
	}
	if code, out, stderr := c.hotbed("step", "show", "-s", "other-fox", "10-tool"); code != 0 || out != "echo from-other\n" {
		t.Errorf("step show -s other-fox 10-tool: exit %d, out=%q, stderr=%q", code, out, stderr)
	}

	// 6. Own project and multi-repo project holding app DO include app's checkout steps.
	for _, proj := range []string{"app", "combo"} {
		if got := stepNames("step", "ls", "-p", proj); !slices.Equal(got, []string{"app/10-tool", "app/20-only-app"}) {
			t.Errorf("step ls -p %s = %v, want [app/10-tool app/20-only-app]", proj, got)
		}
		if code, out, stderr := c.hotbed("step", "show", "-p", proj, "10-tool"); code != 0 || out != "echo from-app\n" {
			t.Errorf("step show -p %s 10-tool: exit %d, out=%q, stderr=%q", proj, code, out, stderr)
		}
	}

	// 7. Unknown project returns NOT_FOUND even from a valid checkout.
	if _, e := c.fails("step", "ls", "-p", "nonexistent"); e.Code != api.CodeNotFound {
		t.Errorf("step ls -p nonexistent = %+v, want NOT_FOUND", e)
	}
	if _, e := c.fails("step", "show", "-p", "nonexistent", "10-tool"); e.Code != api.CodeNotFound {
		t.Errorf("step show -p nonexistent 10-tool = %+v, want NOT_FOUND", e)
	}
}

// TestStepLsShowRmWorkWithInRepoStepsEndToEnd verifies the full worker ->
// controller -> CLI flow for in-repo steps (.hotbed/steps): step ls and step
// show work outside a checkout or from another project's checkout, local edits
// overlay without duplicating, ambiguous short names conflict, and step rm
// tells the user where the repo step file lives.
func TestStepLsShowRmWorkWithInRepoStepsEndToEnd(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.setenv("HOTBED_PROJECT", "")
	c.setenv("HOTBED_REPO", "")

	commitStep := func(origin, file, body string) {
		t.Helper()
		write(t, filepath.Join(origin, ".hotbed/steps", file), body)
		gitIn(t, origin, "add", "-A")
		gitIn(t, origin, "commit", "--quiet", "-m", "step "+file)
	}

	appOrigin := upstream(t)
	commitStep(appOrigin, "10-shared.sh", "echo app-shared\n")
	commitStep(appOrigin, "20-app.sh", "echo app-committed\n")
	c.ok(nil, "project", "add", "app", "--repo", appOrigin)
	c.ok(nil, "repo", "add", "app", appOrigin)

	otherOrigin := upstream(t)
	commitStep(otherOrigin, "10-deps.sh", "echo other-deps\n")
	commitStep(otherOrigin, "20-build.sh", "# hotbed: every-pull\necho other-build\n")
	c.ok(nil, "project", "add", "other", "--repo", otherOrigin)
	c.ok(nil, "repo", "add", "other", otherOrigin)

	thirdOrigin := upstream(t)
	commitStep(thirdOrigin, "10-shared.sh", "echo third-shared\n")
	c.ok(nil, "project", "add", "combo", "--shared", "--repo", appOrigin, "--repo", thirdOrigin)
	c.ok(nil, "repo", "add", "third", thirdOrigin, "--project", "combo")

	// Build a base for each project so the worker reads .hotbed/steps and
	// reports ProjectSteps to the controller.
	c.chdir(t.TempDir())
	c.ok(nil, "session", "start", "-p", "other", "other-owl")
	if code, out, stderr := c.hotbed("run", "-s", "other-owl", "-r", "other", "--", "true"); code != 0 {
		t.Fatalf("warm other base: exit %d, out=%q, stderr=%q", code, out, stderr)
	}
	c.ok(nil, "session", "start", "-p", "app", "app-owl")
	if code, out, stderr := c.hotbed("run", "-s", "app-owl", "-r", "app", "--", "true"); code != 0 {
		t.Fatalf("warm app base: exit %d, out=%q, stderr=%q", code, out, stderr)
	}
	c.ok(nil, "session", "start", "-p", "combo", "combo-owl")
	if code, out, stderr := c.hotbed("run", "-s", "combo-owl", "-r", "third", "--", "true"); code != 0 {
		t.Fatalf("warm combo base: exit %d, out=%q, stderr=%q", code, out, stderr)
	}

	appDir := filepath.Join(t.TempDir(), "app")
	gitIn(t, filepath.Dir(appDir), "clone", "--quiet", appOrigin, appDir)
	c.chdir(appDir)

	// 1. From inside app's checkout, step ls -p other reports other's committed
	// in-repo steps and their APPLIED status on the worker.
	var otherLS *pb.ListStepsResponse
	c.eventually("step ls -p other to report in-repo steps", func() bool {
		ls := &pb.ListStepsResponse{}
		c.ok(ls, "step", "ls", "-p", "other")
		if len(ls.Steps) != 2 {
			return false
		}
		for _, s := range ls.Steps {
			if len(s.Nodes) == 0 || s.Nodes[0].State != pb.StepState_STEP_STATE_APPLIED {
				return false
			}
		}
		otherLS = ls
		return true
	})
	if got := []string{otherLS.Steps[0].Step.Name, otherLS.Steps[1].Step.Name}; !slices.Equal(got, []string{"other/10-deps", "other/20-build"}) {
		t.Fatalf("step ls -p other = %v, want [other/10-deps other/20-build]", got)
	}
	if otherLS.Steps[0].Step.EveryPull || !otherLS.Steps[1].Step.EveryPull {
		t.Errorf("everyPull = [%v %v], want [false true]", otherLS.Steps[0].Step.EveryPull, otherLS.Steps[1].Step.EveryPull)
	}

	// 2. step show -p other works with either short name or REPO/NAME, printing
	// the raw step file without the generated cd wrapper.
	for _, name := range []string{"10-deps", "other/10-deps"} {
		if code, out, stderr := c.hotbed("step", "show", "-p", "other", name); code != 0 || out != "echo other-deps\n" {
			t.Errorf("step show -p other %s: exit %d, out=%q, stderr=%q; want echo other-deps", name, code, out, stderr)
		}
	}

	// 3. step rm on an in-repo step gives an actionable INVALID_ARGS error.
	for _, name := range []string{"other/10-deps", "10-deps"} {
		if _, e := c.fails("step", "rm", "-p", "other", name); e.Code != api.CodeInvalidArgs {
			t.Errorf("step rm -p other %s = %+v, want INVALID_ARGS", name, e)
		}
	}

	// 4. Inside app's checkout with a local edit to 20-app.sh, step ls -p app
	// overlays app's local steps without duplicating worker-reported ones:
	// 10-shared stays APPLIED, edited 20-app becomes PENDING.
	write(t, filepath.Join(appDir, ".hotbed/steps/20-app.sh"), "echo app-local-edit\n")
	appLS := &pb.ListStepsResponse{}
	c.ok(appLS, "step", "ls", "-p", "app")
	var appNames []string
	var appStates []pb.StepState
	for _, s := range appLS.Steps {
		appNames = append(appNames, s.Step.Name)
		appStates = append(appStates, s.Nodes[0].State)
	}
	if !slices.Equal(appNames, []string{"app/10-shared", "app/20-app"}) {
		t.Fatalf("step ls -p app = %v, want [app/10-shared app/20-app]", appNames)
	}
	if !slices.Equal(appStates, []pb.StepState{pb.StepState_STEP_STATE_APPLIED, pb.StepState_STEP_STATE_PENDING}) {
		t.Errorf("step ls -p app states = %v, want [APPLIED PENDING]", appStates)
	}

	// 5. In multi-repo project combo, outside any checkout: step ls shows both
	// repos' steps, short name 10-shared conflicts, and full REPO/NAME succeeds.
	c.chdir(t.TempDir())
	c.eventually("step ls -p combo to report both repos' steps", func() bool {
		ls := &pb.ListStepsResponse{}
		c.ok(ls, "step", "ls", "-p", "combo")
		return len(ls.Steps) == 3
	})
	if _, e := c.fails("step", "show", "-p", "combo", "10-shared"); e.Code != api.CodeConflict {
		t.Errorf("ambiguous step show -p combo 10-shared = %+v, want CONFLICT", e)
	}
	if code, out, stderr := c.hotbed("step", "show", "-p", "combo", "third/10-shared"); code != 0 || out != "echo third-shared\n" {
		t.Errorf("step show -p combo third/10-shared: exit %d, out=%q, stderr=%q", code, out, stderr)
	}
}
