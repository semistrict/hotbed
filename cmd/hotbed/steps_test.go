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
