package ci

import (
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The controller reuses a job's pass in another run of the same source tree,
// unless the job reads something of its own run: the commit, ref or event, a
// value of a job it needs, or its matrix as a whole. The workflow's YAML shows
// the controller that (usesRunContext in cf-controller/src/ci-yaml.ts), but not
// what an action does. The runner reads an action's YAML the same way and
// reports what it finds.
var (
	runVariable = regexp.MustCompile(`(?i)\b(GITHUB_(SHA|REF|EVENT|ACTOR|HEAD|BASE|PR|RUN|WORKFLOW|REPOSITORY)(_\w+)?|HOTBED_CI_(RUN|JOB)_ID)\b`)
	expression  = regexp.MustCompile(`\$\{\{((?:'[^']*'|[^'])*?)\}\}`)
	quotedIndex = regexp.MustCompile(`\[\s*'([\w-]+)'\s*\]`)
	literal     = regexp.MustCompile(`'[^']*'`)
	// A context, with the property read of it. No property means all of it.
	contextRead = regexp.MustCompile(`(?i)(^|[^\w.-])(github|needs|strategy|env)(\s*\.\s*([\w-]+))?(\W|$)`)
	// Actions that set up a tool take nothing of the run.
	setupAction = regexp.MustCompile(`(?i)^(actions/setup-[\w-]+|pnpm/action-setup)@`)
)

// actionReadsRun reports whether an action, given its YAML, may read the run's
// context. What a script or program does by itself is out of sight: a program
// is taken to read it, a script in a composite action is not.
func actionReadsRun(uses string, action []byte) bool {
	if setupAction.MatchString(uses) {
		return false
	}
	var meta ActionMeta
	var doc any
	if yaml.Unmarshal(action, &meta) != nil || yaml.Unmarshal(action, &doc) != nil {
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(meta.Runs.Using), "composite") {
		return true
	}
	var text, evaluated strings.Builder
	collectYAML(doc, "", &text, &evaluated)
	if runVariable.MatchString(text.String()) {
		return true
	}
	for _, m := range expression.FindAllStringSubmatch(text.String(), -1) {
		fmt.Fprintln(&evaluated, m[1])
	}
	read := literal.ReplaceAllString(quotedIndex.ReplaceAllString(evaluated.String(), ".$1"), "''")
	for read != "" {
		m := contextRead.FindStringSubmatchIndex(read)
		if m == nil {
			return false
		}
		context, property := strings.ToLower(read[m[4]:m[5]]), ""
		if m[8] >= 0 {
			property = strings.ToLower(read[m[8]:m[9]])
		}
		switch {
		case context == "github" && property == "action_path":
		case context == "env" && property != "":
		default:
			return true
		}
		// The character after this read may be the one before the next.
		read = read[m[10]:]
	}
	return false
}

// collectYAML writes every key and value to text, and every `if:` to evaluated.
func collectYAML(value any, key string, text, evaluated *strings.Builder) {
	switch v := value.(type) {
	case map[string]any:
		for k, item := range v {
			fmt.Fprintln(text, k)
			collectYAML(item, k, text, evaluated)
		}
	case map[any]any:
		for k, item := range v {
			fmt.Fprintln(text, k)
			collectYAML(item, fmt.Sprint(k), text, evaluated)
		}
	case []any:
		for _, item := range v {
			collectYAML(item, "", text, evaluated)
		}
	case nil:
	default:
		fmt.Fprintln(text, v)
		if key == "if" {
			fmt.Fprintln(evaluated, v)
		}
	}
}
