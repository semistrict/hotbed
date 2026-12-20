// Package reposteps reads the setup steps a repo carries, committed beside
// its code in .hotbed/steps: one bash script per step, <name>.sh, run in the
// repo's checkout (/work/<repo>) in file name order. A line
//
//	# hotbed: every-pull
//
// in a script makes it an every-pull step. Bases read a repo's steps at the
// commit they check out, and a session's workspace at the tree its sync
// brings, so the steps always match the code they set up.
package reposteps

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/shell"
)

// Dir is where a repo keeps its steps, relative to its top directory.
const Dir = ".hotbed/steps"

// Ext ends every step file's name.
const Ext = ".sh"

// directive starts a line of a step file that says something to hotbed.
const directive = "# hotbed:"

// EveryPull is the line that makes a step an every-pull step.
const EveryPull = directive + " every-pull"

var nameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// FixFailed is what to do about a step that failed a base.
const FixFailed = "fix the failing step (hotbed step ls shows them; a repo's are the files in its " + Dir + ", to commit), then run again"

// File is one step file: its name in Dir and its contents.
type File struct {
	Name   string
	Script string
}

// StepName is the name the step in file name of repo has in its project.
func StepName(repo, file string) string {
	return repo + "/" + strings.TrimSuffix(file, Ext)
}

// FileName is the file in Dir that holds the step called name (without its
// repo), refusing a name a step file cannot have.
func FileName(name string) (string, error) {
	if !nameRE.MatchString(name) || len(name) > 60 {
		return "", api.Errorf(api.CodeInvalidArgs, "step name %q must be lowercase letters and digits joined by dashes (at most 60)", name).
			WithSuggestion("such as 20-playwright: steps run in file name order, so a number in front orders them")
	}
	return name + Ext, nil
}

// Steps are the steps repo's step files make, in file name order: each run
// in /work/<repo> (the step's script cds there first), named
// <repo>/<file name without .sh>.
func Steps(repo string, files []File) ([]*pb.Step, error) {
	return steps(repo, fmt.Sprintf("%s's %s", repo, Dir), "cd "+shell.Quote(repo)+"\n", files)
}

// ConfigRepo is the id the cluster's config repo has in step names.
const ConfigRepo = ".hotbed"

// ConfigDir is where the cluster's config repo keeps project's steps.
func ConfigDir(project string) string { return "projects/" + project + "/steps" }

// ConfigSteps are the steps of project the cluster's config repo keeps
// (ConfigDir), in file name order: each run in /work, beside every checkout
// of the project, named .hotbed/<file name without .sh>.
func ConfigSteps(project string, files []File) ([]*pb.Step, error) {
	return steps(ConfigRepo, fmt.Sprintf("the config repo's %s", ConfigDir(project)), "", files)
}

// steps makes a step of each of files, named <owner>/<name>, its script
// prefix then the file; where names the files' directory in errors.
func steps(owner, where, prefix string, files []File) ([]*pb.Step, error) {
	files = append([]File(nil), files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	out := make([]*pb.Step, 0, len(files))
	for _, f := range files {
		file := where + "/" + f.Name
		if _, err := FileName(strings.TrimSuffix(f.Name, Ext)); err != nil || !strings.HasSuffix(f.Name, Ext) {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s is not a step file: each file there is a step, named like 20-playwright%s", file, Ext).
				WithSuggestion("rename it, or move it out of there (helpers a step runs can live elsewhere)")
		}
		everyPull, err := directives(f.Script)
		if err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s: %v", file, err).WithSuggestion("the one directive is the line " + EveryPull)
		}
		if strings.TrimSpace(f.Script) == "" {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s is empty", file)
		}
		script := prefix + f.Script
		out = append(out, &pb.Step{Name: StepName(owner, f.Name), Script: script, EveryPull: everyPull, Hash: api.StepHash(script)})
	}
	return out, nil
}

// directives reads a step file's # hotbed: lines.
func directives(script string) (everyPull bool, err error) {
	for line := range strings.SplitSeq(script, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, directive) {
			continue
		}
		if line != EveryPull {
			return false, fmt.Errorf("unknown directive %q", line)
		}
		everyPull = true
	}
	return everyPull, nil
}

// FromTree reads the step files of treeish (a commit or tree) in the git
// repo g runs in. A tree without Dir has none.
func FromTree(ctx context.Context, g gitops.Git, treeish string) ([]File, error) {
	return FromTreeDir(ctx, g, treeish, Dir)
}

// FromTreeDir reads the step files in dir of treeish (a commit or tree) in
// the git repo g runs in. A tree without dir has none.
func FromTreeDir(ctx context.Context, g gitops.Git, treeish, dir string) ([]File, error) {
	// The trailing slash lists what is in dir, and nothing when it is not there.
	entries, err := g.Raw(ctx, "ls-tree", "-z", treeish, "--", dir+"/")
	if err != nil {
		return nil, err
	}
	var names []string
	var oids []string
	for entry := range strings.SplitSeq(strings.TrimSuffix(entries, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		meta, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		name, inDir := strings.CutPrefix(path, dir+"/")
		if !ok || len(fields) != 3 || !inDir {
			return nil, fmt.Errorf("unexpected ls-tree entry %q in %s", entry, treeish)
		}
		if fields[0] != "100644" && fields[0] != "100755" {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s/%s is not a step file (a %s of mode %s)", dir, name, fields[1], fields[0]).
				WithSuggestion(fmt.Sprintf("keep only step files (NAME%s) in %s", Ext, dir))
		}
		names = append(names, name)
		oids = append(oids, fields[2])
	}
	blobs, err := g.ReadBlobs(ctx, oids)
	if err != nil {
		return nil, err
	}
	files := make([]File, len(names))
	for i := range names {
		files[i] = File{Name: names[i], Script: blobs[i]}
	}
	return files, nil
}

// FromDir reads the step files in a checkout's directory, as they are on
// disk now.
func FromDir(root string) ([]File, error) {
	dir := filepath.Join(root, Dir)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []File
	for _, e := range entries {
		if !e.Type().IsRegular() {
			return nil, api.Errorf(api.CodeInvalidArgs, "%s/%s is not a step file", Dir, e.Name()).
				WithSuggestion(fmt.Sprintf("keep only step files (NAME%s) in %s", Ext, Dir))
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		files = append(files, File{Name: e.Name(), Script: string(b)})
	}
	return files, nil
}
