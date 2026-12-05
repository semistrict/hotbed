package ci

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Workflow represents a GitHub Actions `.github/workflows/*.yml` file.
type Workflow struct {
	Name        string            `yaml:"name" json:"name"`
	FilePath    string            `yaml:"-" json:"file_path,omitempty"`
	RawYAML     string            `yaml:"-" json:"-"`
	On          TriggerSet        `yaml:"on" json:"on"`
	Env         map[string]string `yaml:"env" json:"env,omitempty"`
	Defaults    Defaults          `yaml:"defaults" json:"defaults,omitempty"`
	Concurrency *Concurrency      `yaml:"concurrency" json:"concurrency,omitempty"`
	Jobs        map[string]*Job   `yaml:"jobs" json:"jobs"`
	JobOrder    []string          `yaml:"-" json:"job_order"`
}

// StringList unmarshals either a single YAML scalar string or a sequence of strings.
type StringList []string

func (s *StringList) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		if value.Value != "" {
			*s = []string{value.Value}
		}
		return nil
	case yaml.SequenceNode:
		var out []string
		for _, item := range value.Content {
			out = append(out, item.Value)
		}
		*s = out
		return nil
	case 0:
		return nil
	default:
		return fmt.Errorf("expected string or list of strings, got YAML kind %d", value.Kind)
	}
}

// TriggerSet models the `on:` section (scalar, list, or map of event filters).
type TriggerSet struct {
	Events map[string]*EventFilter `json:"events"`
}

// EventFilter captures branch/tag/path filters for an event trigger.
type EventFilter struct {
	Branches       []string `yaml:"branches" json:"branches,omitempty"`
	BranchesIgnore []string `yaml:"branches-ignore" json:"branches_ignore,omitempty"`
	Tags           []string `yaml:"tags" json:"tags,omitempty"`
	TagsIgnore     []string `yaml:"tags-ignore" json:"tags_ignore,omitempty"`
	Paths          []string `yaml:"paths" json:"paths,omitempty"`
	PathsIgnore    []string `yaml:"paths-ignore" json:"paths_ignore,omitempty"`
	Types          []string `yaml:"types" json:"types,omitempty"`
}

func (t *TriggerSet) UnmarshalYAML(value *yaml.Node) error {
	t.Events = make(map[string]*EventFilter)
	switch value.Kind {
	case yaml.ScalarNode:
		if value.Value != "" {
			t.Events[value.Value] = &EventFilter{}
		}
		return nil
	case yaml.SequenceNode:
		for _, item := range value.Content {
			t.Events[item.Value] = &EventFilter{}
		}
		return nil
	case yaml.MappingNode:
		for i := 0; i+1 < len(value.Content); i += 2 {
			evName := value.Content[i].Value
			evNode := value.Content[i+1]
			ef := &EventFilter{}
			if evNode.Kind == yaml.MappingNode {
				_ = evNode.Decode(ef)
			}
			t.Events[evName] = ef
		}
		return nil
	default:
		return nil
	}
}

// Defaults defines workflow-level or job-level default `run:` settings.
type Defaults struct {
	Run RunDefaults `yaml:"run" json:"run,omitempty"`
}

// RunDefaults specifies default shell and working-directory for `run:` steps.
type RunDefaults struct {
	Shell            string `yaml:"shell" json:"shell,omitempty"`
	WorkingDirectory string `yaml:"working-directory" json:"working_directory,omitempty"`
}

// Concurrency controls mutual exclusion and in-progress cancellation across runs/jobs.
type Concurrency struct {
	Group            string `yaml:"group" json:"group"`
	CancelInProgress bool   `yaml:"cancel-in-progress" json:"cancel_in_progress"`
}

func (c *Concurrency) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		c.Group = value.Value
		return nil
	}
	type alias Concurrency
	var a alias
	if err := value.Decode(&a); err != nil {
		return err
	}
	*c = Concurrency(a)
	return nil
}

// Job defines a single job in a workflow.
type Job struct {
	ID              string                    `yaml:"-" json:"id"`
	Name            string                    `yaml:"name" json:"name,omitempty"`
	Needs           StringList                `yaml:"needs" json:"needs,omitempty"`
	If              string                    `yaml:"if" json:"if,omitempty"`
	RunsOn          StringList                `yaml:"runs-on" json:"runs_on,omitempty"`
	Concurrency     *Concurrency              `yaml:"concurrency" json:"concurrency,omitempty"`
	Env             map[string]string         `yaml:"env" json:"env,omitempty"`
	Defaults        Defaults                  `yaml:"defaults" json:"defaults,omitempty"`
	Outputs         map[string]string         `yaml:"outputs" json:"outputs,omitempty"`
	TimeoutMinutes  int                       `yaml:"timeout-minutes" json:"timeout_minutes,omitempty"`
	ContinueOnError bool                      `yaml:"continue-on-error" json:"continue_on_error,omitempty"`
	Strategy        *Strategy                 `yaml:"strategy" json:"strategy,omitempty"`
	Container       *ContainerSpec            `yaml:"container" json:"container,omitempty"`
	Services        map[string]*ContainerSpec `yaml:"services" json:"services,omitempty"`
	Steps           []*Step                   `yaml:"steps" json:"steps"`
}

// Strategy defines matrix fan-out and parallelism limits for a job.
type Strategy struct {
	Matrix      map[string]any `yaml:"matrix" json:"matrix,omitempty"`
	FailFast    *bool          `yaml:"fail-fast" json:"fail_fast,omitempty"`
	MaxParallel int            `yaml:"max-parallel" json:"max_parallel,omitempty"`
}

// IsFailFast returns true unless explicitly set to false.
func (s *Strategy) IsFailFast() bool {
	if s == nil || s.FailFast == nil {
		return true
	}
	return *s.FailFast
}

// ContainerSpec describes a job `container:` or `services.<name>:` definition.
type ContainerSpec struct {
	Image   string            `yaml:"image" json:"image"`
	Env     map[string]string `yaml:"env" json:"env,omitempty"`
	Ports   []string          `yaml:"ports" json:"ports,omitempty"`
	Volumes []string          `yaml:"volumes" json:"volumes,omitempty"`
	Options string            `yaml:"options" json:"options,omitempty"`
}

func (c *ContainerSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		c.Image = value.Value
		return nil
	}
	type alias ContainerSpec
	var a alias
	if err := value.Decode(&a); err != nil {
		return err
	}
	*c = ContainerSpec(a)
	return nil
}

// Step defines one step inside a job (`run:` or `uses:`).
type Step struct {
	ID               string            `yaml:"id" json:"id,omitempty"`
	Name             string            `yaml:"name" json:"name,omitempty"`
	If               string            `yaml:"if" json:"if,omitempty"`
	Uses             string            `yaml:"uses" json:"uses,omitempty"`
	Run              string            `yaml:"run" json:"run,omitempty"`
	Shell            string            `yaml:"shell" json:"shell,omitempty"`
	WorkingDirectory string            `yaml:"working-directory" json:"working_directory,omitempty"`
	With             map[string]string `yaml:"with" json:"with,omitempty"`
	Env              map[string]string `yaml:"env" json:"env,omitempty"`
	ContinueOnError  bool              `yaml:"continue-on-error" json:"continue_on_error,omitempty"`
	TimeoutMinutes   int               `yaml:"timeout-minutes" json:"timeout_minutes,omitempty"`
}

// ParseWorkflow parses workflow YAML bytes, preserves job declaration order, and validates the DAG.
func ParseWorkflow(data []byte) (*Workflow, error) {
	var wf Workflow
	if err := yaml.Unmarshal(data, &wf); err != nil {
		return nil, err
	}
	if len(wf.Jobs) == 0 {
		return nil, fmt.Errorf("workflow has no jobs")
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err == nil && len(doc.Content) > 0 {
		root := doc.Content[0]
		if root.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(root.Content); i += 2 {
				if root.Content[i].Value == "jobs" && root.Content[i+1].Kind == yaml.MappingNode {
					jobsNode := root.Content[i+1]
					for j := 0; j+1 < len(jobsNode.Content); j += 2 {
						wf.JobOrder = append(wf.JobOrder, jobsNode.Content[j].Value)
					}
				}
			}
		}
	}
	if len(wf.JobOrder) == 0 {
		for id := range wf.Jobs {
			wf.JobOrder = append(wf.JobOrder, id)
		}
		sort.Strings(wf.JobOrder)
	}

	for id, j := range wf.Jobs {
		j.ID = id
		if j.Name == "" {
			j.Name = id
		}
	}
	if err := ValidateDAG(&wf); err != nil {
		return nil, err
	}
	wf.RawYAML = string(data)
	return &wf, nil
}

// ValidateDAG verifies that all `needs:` references exist and there are no cycles.
func ValidateDAG(wf *Workflow) error {
	for id, j := range wf.Jobs {
		for _, dep := range j.Needs {
			if _, ok := wf.Jobs[dep]; !ok {
				return fmt.Errorf("job %q needs unknown job %q", id, dep)
			}
		}
	}
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]int, len(wf.Jobs))
	var dfs func(id string) error
	dfs = func(id string) error {
		color[id] = visiting
		for _, dep := range wf.Jobs[id].Needs {
			if color[dep] == visiting {
				return fmt.Errorf("cyclic job dependency involving %q and %q", id, dep)
			}
			if color[dep] == unvisited {
				if err := dfs(dep); err != nil {
					return err
				}
			}
		}
		color[id] = visited
		return nil
	}
	for _, id := range wf.JobOrder {
		if color[id] == unvisited {
			if err := dfs(id); err != nil {
				return err
			}
		}
	}
	return nil
}

// ExpandMatrix computes all matrix combinations for a job strategy, applying `exclude` and `include`.
func ExpandMatrix(st *Strategy) []map[string]any {
	if st == nil || len(st.Matrix) == 0 {
		return []map[string]any{nil}
	}

	var keys []string
	for k := range st.Matrix {
		if k == "include" || k == "exclude" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	combos := []map[string]any{{}}
	for _, k := range keys {
		vals, ok := toSlice(st.Matrix[k])
		if !ok || len(vals) == 0 {
			continue
		}
		var next []map[string]any
		for _, base := range combos {
			for _, v := range vals {
				cp := cloneAnyMap(base)
				cp[k] = v
				next = append(next, cp)
			}
		}
		combos = next
	}
	if len(keys) == 0 {
		combos = nil
	}

	if exRaw, ok := st.Matrix["exclude"]; ok {
		if exList, ok := toSlice(exRaw); ok {
			var filtered []map[string]any
			for _, c := range combos {
				excluded := false
				for _, item := range exList {
					if m, ok := item.(map[string]any); ok && mapContainsAll(c, m) {
						excluded = true
						break
					}
				}
				if !excluded {
					filtered = append(filtered, c)
				}
			}
			combos = filtered
		}
	}

	if incRaw, ok := st.Matrix["include"]; ok {
		if incList, ok := toSlice(incRaw); ok {
			for _, item := range incList {
				incMap, ok := item.(map[string]any)
				if !ok {
					continue
				}
				matchedAny := false
				for _, c := range combos {
					matches := true
					shared := 0
					for _, k := range keys {
						if iv, exists := incMap[k]; exists {
							shared++
							if fmt.Sprint(c[k]) != fmt.Sprint(iv) {
								matches = false
								break
							}
						}
					}
					if shared > 0 && matches {
						matchedAny = true
						for ik, iv := range incMap {
							c[ik] = iv
						}
					}
				}
				if !matchedAny {
					combos = append(combos, cloneAnyMap(incMap))
				}
			}
		}
	}

	if len(combos) == 0 {
		return []map[string]any{nil}
	}
	return combos
}

func globMatch(pattern, s string) bool {
	if pattern == "*" || pattern == "**" || pattern == s {
		return true
	}
	if strings.Contains(pattern, "**") {
		parts := strings.Split(pattern, "**")
		if len(parts) == 2 {
			prefix := strings.TrimSuffix(parts[0], "/")
			suffix := strings.TrimPrefix(parts[1], "/")
			return (prefix == "" || strings.HasPrefix(s, prefix)) && (suffix == "" || strings.HasSuffix(s, suffix))
		}
	}
	matched, _ := filepath.Match(pattern, s)
	return matched
}

func toSlice(v any) ([]any, bool) {
	switch t := v.(type) {
	case []any:
		return t, true
	case []string:
		out := make([]any, len(t))
		for i, s := range t {
			out[i] = s
		}
		return out, true
	default:
		return nil, false
	}
}

func cloneAnyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mapContainsAll(target, subset map[string]any) bool {
	for k, v := range subset {
		tv, ok := target[k]
		if !ok || fmt.Sprint(tv) != fmt.Sprint(v) {
			return false
		}
	}
	return true
}
