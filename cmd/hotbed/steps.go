package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/reposteps"
	"github.com/semistrict/hotbed/internal/shell"
)

type stepCmd struct {
	Add  stepAddCmd  `cmd:"" help:"Write a step to .hotbed/steps of this checkout and try it in the session's workspace, by syncing the checkout, then again to check it is idempotent; one that fails is taken out again. Commit it, and bases run it."`
	Set  stepSetCmd  `cmd:"" help:"Save a step on the project itself, in no repo, without trying it. Prefer a step file in a repo (hotbed step add)."`
	Ls   stepLsCmd   `cmd:"" aliases:"list" help:"A project's steps (its own, config repo, and repos' .hotbed/steps — using this checkout's when inside one), and whether each node's newest base has run them."`
	Show stepShowCmd `cmd:"" aliases:"get" help:"Print a step's script."`
	Rm   stepRmCmd   `cmd:"" help:"Remove one of the project's own steps; bases keep what it did. A repo's step goes when its file does."`
}

// stepScript is how a step's script is given.
type stepScript struct {
	EveryPull bool     `help:"Run it after every pull too, not only when its script changes: builds, and installs from a lockfile."`
	File      string   `type:"existingfile" help:"Read the script from this file instead of the words after --."`
	Args      []string `arg:"" optional:"" passthrough:"" help:"The script, after --: one word is a bash script; several are a command."`
}

func (s stepScript) script() (string, error) {
	args := s.Args
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	switch {
	case s.File != "" && len(args) > 0:
		return "", api.Errorf(api.CodeInvalidArgs, "give the script either with --file or after --, not both")
	case s.File != "":
		b, err := os.ReadFile(s.File)
		return string(b), err
	case len(args) == 1:
		return args[0], nil
	case len(args) > 1:
		return shell.Join(args), nil
	default:
		return "", api.Errorf(api.CodeInvalidArgs, "no script").
			WithSuggestion("hotbed step add 20-playwright -- 'pnpm exec playwright install chromium'")
	}
}

type stepAddCmd struct {
	controllerClient
	sessionFlag
	repoFlag
	Name string `arg:"" help:"The step's name: its file in .hotbed/steps, without .sh, such as 20-playwright. Steps run in name order; a step of that name is replaced."`
	stepScript
}

func (c *stepAddCmd) SetDashArgs(args []string) (before []string) {
	before, c.Args = c.Args, args
	return before
}

// Exec writes the step into .hotbed/steps of this checkout and syncs the
// checkout to the session's workspace, which runs it as a sync's steps run,
// so the agent has what it installs at once, against the code it will be
// committed with; then runs it again, because bases run a step on top of
// what they already have. A step that fails either run is taken out of the
// checkout again. It returns the step as bases run it.
func (c *stepAddCmd) Exec(ctx context.Context, d deps) (any, error) {
	script, err := c.script()
	if err != nil {
		return nil, err
	}
	file, err := reposteps.FileName(c.Name)
	if err != nil {
		return nil, err
	}
	if c.EveryPull && !slices.Contains(strings.Split(script, "\n"), reposteps.EveryPull) {
		script = reposteps.EveryPull + "\n" + script
	}
	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	session, err := c.sessionFlag.resolve(ctx, d)
	if err != nil {
		return nil, err
	}
	repo, err := c.resolveRepo(ctx, d, session, c.Repo, "")
	if err != nil {
		return nil, err
	}
	root, err := c.checkoutOf(ctx, d, session, c.Repo, repo)
	if err != nil {
		return nil, err
	}
	if root == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "this is no checkout of %s: step add writes the step into one", repo).
			WithSuggestion("run it in a checkout of the repo the step sets up")
	}
	steps, err := reposteps.Steps(repo, []reposteps.File{{Name: file, Script: script}})
	if err != nil {
		return nil, err
	}
	step := steps[0]
	path := filepath.Join(root, reposteps.Dir, file)
	undo, err := writeStepFile(path, script)
	if err != nil {
		return nil, err
	}
	if err := c.try(ctx, d, session, repo, root, step); err != nil {
		if uerr := undo(); uerr != nil {
			return nil, errors.Join(err, uerr)
		}
		return nil, err
	}
	fmt.Fprintf(d.stderr, "hotbed: wrote %s: commit it. Bases run the steps %s's default branch has, and each sync runs those its workspace lacks.\n", path, repo)
	return step, nil
}

// writeStepFile writes script to path and returns what puts back what was
// there before.
func writeStepFile(path, script string) (undo func() error, err error) {
	old, err := os.ReadFile(path)
	existed := err == nil
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		return nil, err
	}
	return func() error {
		if existed {
			return os.WriteFile(path, old, 0o644)
		}
		return os.Remove(path)
	}, nil
}

// try syncs root, a checkout of repo with step written into it, to the
// session's workspace, where the sync runs it (with any other steps the
// workspace lacks), then runs it once more.
func (c *stepAddCmd) try(ctx context.Context, d deps, session, repo, root string, step *pb.Step) error {
	ws, w, err := c.workspaceFor(ctx, d, &pb.CreateWorkspaceRequest{SessionId: session, Repo: repo, SyncDir: root, Placement: &pb.Placement{}})
	if err != nil {
		return err
	}
	if ws, err = waitReady(ctx, w, ws, d.stderr); err != nil {
		return err
	}
	res, err := syncTo(ctx, w, ws, repo, root, nil)
	if err != nil {
		return err
	}
	if len(res.StepsWaiting) > 0 {
		return api.Errorf(api.CodeConflict, "%s cannot run step %s now: a command or shell is running in it", ws.Id, step.Name).
			WithSuggestion(fmt.Sprintf("stop it (hotbed ps -s %s), or wait for it, then add the step again", session))
	}
	first := res.SetupCommand
	for try := 1; try <= 2; try++ {
		id := first
		if try == 2 || id == "" {
			// In /work, as a base runs it: its script cds into the repo.
			cmd, err := w.calls.RunCommand(ctx, &pb.RunCommandRequest{
				WorkspaceId: ws.Id, Args: []string{"bash", "-eo", "pipefail", "-c", step.Script}, Kind: "shell", Attached: true,
				Limits: &pb.CommandLimits{CpuWeight: 100},
			})
			if err != nil {
				return err
			}
			id = cmd.Id
		}
		fmt.Fprintf(d.stderr, "hotbed: trying step %s in %s, run %d of 2 (%s)\n", step.Name, ws.Id, try, id)
		// The step's output goes to stderr: stdout is the envelope.
		_, code, err := attach(ctx, w, id, session, d.interactive(), d.stderr, d.stderr)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case code != 0 && try == 1:
			return api.Errorf(api.CodeStepFailed, "step %s exited %d in %s; it was not written", step.Name, code, ws.Id).
				WithSuggestion(fmt.Sprintf("read its output (hotbed logs -s %s %s), fix the script and add it again", session, id))
		case code != 0:
			return api.Errorf(api.CodeStepNotIdempotent, "step %s worked once but exited %d run again in %s; it was not written", step.Name, code, ws.Id).
				WithSuggestion("bases run steps over what they already have: make the script safe to repeat (check before installing, mkdir -p, --force), then add it again")
		}
	}
	return nil
}

type stepSetCmd struct {
	controllerClient
	sessionFlag
	projectFlag
	Name       string `arg:"" help:"The step's name; a step of that name is replaced."`
	Before     string `help:"Put it before this step (default: where it was, or last)."`
	IfRevision int64  `name:"if-revision" help:"Refuse with CONFLICT unless the project's setup revision matches."`
	stepScript
}

func (c *stepSetCmd) SetDashArgs(args []string) (before []string) {
	before, c.Args = c.Args, args
	return before
}

func (c *stepSetCmd) Exec(ctx context.Context, d deps) (any, error) {
	script, err := c.script()
	if err != nil {
		return nil, err
	}
	project, err := c.projectFlag.resolve(ctx, d, c.controllerClient, c.sessionFlag)
	if err != nil {
		return nil, err
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.cluster.PutStep(ctx, &pb.PutStepRequest{
		Project: project, Before: c.Before, IfRevision: c.IfRevision, Step: &pb.Step{Name: c.Name, Script: script, EveryPull: c.EveryPull},
	})
}

type stepLsCmd struct {
	controllerClient
	sessionFlag
	projectFlag
	repoFlag
}

// checkoutSteps returns the repo ID and steps the checkout this is run in
// carries, as it is now, when it is a checkout of a repo in project; empty
// otherwise.
func (c controllerClient) checkoutSteps(ctx context.Context, d deps, project, session, explicit string) (string, []*pb.Step, error) {
	explicitFlag := explicit != "" && explicit != d.env("HOTBED_REPO")
	if !explicitFlag {
		if in, err := d.inCheckout(ctx); err != nil || !in {
			return "", nil, err
		}
	}
	repo, err := c.resolveRepo(ctx, d, session, explicit, "")
	if explicit == "" && api.CodeOf(err) == api.CodeInvalidArgs {
		return "", nil, nil // a checkout of no repo the cluster has
	}
	if err != nil {
		return "", nil, err
	}
	inProject, err := c.repoInProject(ctx, d, repo, project)
	if err != nil {
		return "", nil, err
	}
	if !inProject {
		if explicitFlag {
			return "", nil, api.Errorf(api.CodeInvalidArgs, "repo %s is not in project %s", repo, project)
		}
		return "", nil, nil
	}
	root, err := c.checkoutOf(ctx, d, session, explicit, repo)
	if err != nil || root == "" {
		return "", nil, err
	}
	files, err := reposteps.FromDir(root)
	if err != nil {
		return "", nil, err
	}
	steps, err := reposteps.Steps(repo, files)
	if err != nil {
		return "", nil, err
	}
	return repo, steps, nil
}

// repoInProject reports whether repo belongs to project.
func (c controllerClient) repoInProject(ctx context.Context, d deps, repo, project string) (bool, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return false, err
	}
	proj, err := cl.cluster.GetProject(ctx, &pb.GetProjectRequest{Name: project})
	if err != nil {
		return false, err
	}
	repos, err := cl.cluster.ListRepos(ctx, &pb.ListReposRequest{})
	if err != nil {
		return false, err
	}
	for _, r := range repos.Repos {
		if r.Id != repo {
			continue
		}
		remote := gitops.CanonicalRemote(r.Url)
		if remote == "" {
			return false, nil
		}
		return slices.ContainsFunc(proj.Repos, func(p string) bool {
			return gitops.CanonicalRemote(p) == remote
		}), nil
	}
	return false, nil
}

func (c *stepLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	project, err := c.projectFlag.resolve(ctx, d, c.controllerClient, c.sessionFlag)
	if err != nil {
		return nil, err
	}
	session, _ := c.sessionFlag.resolve(ctx, d) // none is fine: repos are inferred without one
	repo, steps, err := c.checkoutSteps(ctx, d, project, session, c.Repo)
	if err != nil {
		return nil, err
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.cluster.ListSteps(ctx, &pb.ListStepsRequest{Project: project, Steps: steps, CheckoutRepo: repo})
}

type stepShowCmd struct {
	controllerClient
	sessionFlag
	projectFlag
	repoFlag
	Name string `arg:"" help:"The step's name (such as 20-playwright, REPO/20-playwright, or .hotbed/20-playwright)."`
}

func formatStepScript(s *pb.Step) string {
	script := s.Script
	if owner, _, ok := strings.Cut(s.Name, "/"); ok && owner != ".hotbed" {
		// Repo steps run in /work with a generated cd into their repo; strip
		// it so step show prints the step file as written in .hotbed/steps.
		script = strings.TrimPrefix(script, "cd "+shell.Quote(owner)+"\n")
	}
	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	return script
}

// Raw prints the script as is, to read or to edit and add again: a step
// file of this checkout as it is on disk, or as workers last read it from
// the project's config repo and repos.
func (c *stepShowCmd) Raw(ctx context.Context, d deps) (int, bool, error) {
	project, err := c.projectFlag.resolve(ctx, d, c.controllerClient, c.sessionFlag)
	if err != nil {
		return 0, false, err
	}
	session, _ := c.sessionFlag.resolve(ctx, d)
	repo, steps, err := c.checkoutSteps(ctx, d, project, session, c.Repo)
	if err != nil {
		return 0, false, err
	}
	for _, s := range steps {
		if _, name, _ := strings.Cut(s.Name, "/"); c.Name == name || c.Name == s.Name {
			_, err := io.WriteString(d.stdout, formatStepScript(s))
			return exitOK, true, err
		}
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return 0, false, err
	}
	res, err := cl.cluster.ListSteps(ctx, &pb.ListStepsRequest{Project: project, Steps: steps, CheckoutRepo: repo})
	if err != nil {
		return 0, false, err
	}
	var shortMatches []*pb.Step
	for _, s := range res.Steps {
		if s.Step.Name == c.Name {
			_, err := io.WriteString(d.stdout, formatStepScript(s.Step))
			return exitOK, true, err
		}
		if _, short, ok := strings.Cut(s.Step.Name, "/"); ok && short == c.Name {
			shortMatches = append(shortMatches, s.Step)
		}
	}
	if len(shortMatches) == 1 {
		_, err := io.WriteString(d.stdout, formatStepScript(shortMatches[0]))
		return exitOK, true, err
	}
	if len(shortMatches) > 1 {
		names := make([]string, len(shortMatches))
		for i, s := range shortMatches {
			names[i] = s.Name
		}
		return 0, false, api.Errorf(api.CodeConflict, "step %s is in more than one repo of project %s: %s", c.Name, project, strings.Join(names, ", ")).
			WithSuggestion("name it as " + names[0])
	}
	return 0, false, api.Errorf(api.CodeNotFound, "project %s has no step %s", project, c.Name).WithSuggestion("hotbed step ls -p " + project)
}

func (c *stepShowCmd) Exec(context.Context, deps) (any, error) {
	return nil, errors.New("step show is raw")
}

type stepRmCmd struct {
	controllerClient
	sessionFlag
	projectFlag
	IfRevision int64  `name:"if-revision" help:"Refuse with CONFLICT unless the project's setup revision matches."`
	Name       string `arg:"" help:"The step."`
}

func (c *stepRmCmd) Exec(ctx context.Context, d deps) (any, error) {
	project, err := c.projectFlag.resolve(ctx, d, c.controllerClient, c.sessionFlag)
	if err != nil {
		return nil, err
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.cluster.DeleteStep(ctx, &pb.DeleteStepRequest{Project: project, Name: c.Name, IfRevision: c.IfRevision})
}
