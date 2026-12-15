package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// refuseCIStep refuses, before the run is placed or queued, a command the
// repo's CI runs anyway: one or more whole steps of a job its webhook runs on
// the change's pull request or branch push (FindCoveringCIJobs, hotbed ci
// covers), as the workflows in checkout (the run's synced checkout, if any)
// have them. Queued
// beside CI's own jobs, such a run waits for the room they need and then
// repeats what CI will do on the same commit.
//
// It asks only when the run could be CI's: one in a repo, placed as CI places
// its jobs. A measurement, a dev server, or a run that asks for a node,
// architecture or runtime of its own is something else by its nature, and
// --allow-ci-step says so of any other. The check never blocks a run it cannot
// make: a controller without it, or a failed call, lets the run go, saying
// why for the latter.
func (c *runCmd) refuseCIStep(ctx context.Context, d deps, session, repo, checkout string, args []string) error {
	if c.AllowCIStep || repo == "" || c.Bench || c.Port != 0 ||
		c.Node != "" || c.Arch != "" || c.Runtime != "" || c.CaptureBase || c.ResumeCapture != "" {
		return nil
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return err
	}
	res, err := cl.ci.FindCoveringCIJobs(ctx, &pb.FindCoveringCIJobsRequest{
		Args: args, Repo: repo, SessionId: session, CheckoutWorkflows: checkoutWorkflows(checkout),
	})
	if err != nil {
		if connect.CodeOf(err) != connect.CodeUnimplemented && !errors.Is(err, context.Canceled) {
			fmt.Fprintf(d.stderr, "hotbed: could not check whether CI runs this command (%v); running it\n", api.FromConnect(err))
		}
		return nil
	}
	if len(res.Jobs) == 0 {
		return nil
	}
	return ciRunsThisError(res.Jobs)
}

// ciRunsThisError says which CI jobs run the command, and what to do instead.
func ciRunsThisError(jobs []*pb.CoveringCIJob) *api.Error {
	names := make([]string, 0, len(jobs))
	for _, j := range jobs {
		steps := make([]string, 0, len(j.Steps))
		for _, s := range j.Steps {
			steps = append(steps, fmt.Sprintf("#%d %q", s.Index, s.Name))
		}
		names = append(names, fmt.Sprintf("workflow %s, job %q (step %s), on %s",
			j.Workflow, j.JobName, strings.Join(steps, ", "), strings.Join(eventNames(j.Events), " and ")))
	}
	first := jobs[0]
	// The event it runs on: a job or step may run on that event alone, and
	// ci trigger's default event (workflow_dispatch) would skip it.
	trigger := fmt.Sprintf("hotbed ci trigger %s --job %s --event %s", first.Workflow, first.JobKey, first.Events[0])
	var before string
	switch {
	case first.WorkflowChanged:
		// ci trigger of an unpushed commit runs the registered workflow, not
		// the checkout's: it may not even have this step.
		before = fmt.Sprintf("your checkout changes workflow %s, which hotbed ci trigger would run as registered until you push", first.Workflow)
	case first.Reusable:
		before = fmt.Sprintf("for its result before you push, commit and run `%s`: CI's own job, whose pass CI reuses for the same tree", trigger)
	default:
		before = fmt.Sprintf("`%s` runs CI's own job now, but CI runs it again once you push (the job reads run context such as github.sha)", trigger)
	}
	return api.Errorf(api.CodeCIRunsThis, "CI runs this command anyway: %s", strings.Join(names, "; ")).
		WithSuggestion(fmt.Sprintf("push and let CI run it; %s. Use hotbed run for what CI does not run (one failing test, a seed loop, a measurement); "+
			"if this run must differ from CI's (another environment, a debugging loop), pass --allow-ci-step", before))
}

// eventNames are events as a person reads them.
func eventNames(events []string) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		switch e {
		case "pull_request":
			out = append(out, "every pull request")
		case "push":
			out = append(out, "every branch push")
		default:
			out = append(out, e)
		}
	}
	return out
}

// Bounds on the workflow files a run reads from its checkout: far past any
// real workflow, short of what a stray file there could cost.
const (
	maxWorkflowFileBytes  = 1 << 20
	maxWorkflowFilesBytes = 8 << 20
)

// checkoutWorkflows are the workflow files of the checkout at dir, by path
// in the repo: what CI will run for the change in it. None without a
// checkout. Only regular files are read (a FIFO would block the run), and
// only within the bounds above; a file left out is read as registered by the
// controller, as are all when they cannot be read.
func checkoutWorkflows(dir string) map[string]string {
	if dir == "" {
		return nil
	}
	out := map[string]string{}
	total := 0
	for _, pattern := range []string{"*.yml", "*.yaml"} {
		paths, _ := filepath.Glob(filepath.Join(dir, ".github", "workflows", pattern))
		for _, p := range paths {
			info, err := os.Lstat(p)
			if err != nil || !info.Mode().IsRegular() || info.Size() > maxWorkflowFileBytes || total+int(info.Size()) > maxWorkflowFilesBytes {
				continue
			}
			b, err := readAtMost(p, maxWorkflowFileBytes)
			if err != nil {
				continue
			}
			total += len(b)
			out[filepath.ToSlash(filepath.Join(".github", "workflows", filepath.Base(p)))] = string(b)
		}
	}
	return out
}

// readAtMost reads path, failing if it holds more than limit bytes: a file
// may grow after its size was taken.
func readAtMost(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("%s is over %d bytes", path, limit)
	}
	return b, err
}
