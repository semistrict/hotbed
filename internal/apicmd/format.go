package apicmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/itchyny/gojq"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/outq"
)

// formatFuncs are the helper functions available in plain-text output templates.
var formatFuncs = template.FuncMap{
	// time renders unix milliseconds (protojson gives int64 as a string) as
	// Clock does.
	"time": func(v any) string {
		ms, err := toInt64(v)
		if err != nil {
			return "-"
		}
		return Clock(ms)
	},
	// signal renders an admission signal's value against its limit:
	// "72% (holds at 60%, resumes under 30%)", "3.1 GiB free (holds under 5.0 GiB)",
	// "1m30s (holds at 3m0s)".
	"signal": func(v any) string {
		m, _ := v.(map[string]any)
		value, _ := m["value"].(float64)
		limit, _ := m["limit"].(float64)
		resume, _ := m["resume"].(float64)
		floor, _ := m["floor"].(bool)
		unit, _ := m["unit"].(string)
		f := func(x float64) string {
			switch unit {
			case "bytes":
				return fmt.Sprintf("%.1f GiB", x/(1<<30))
			case "s":
				return (time.Duration(x) * time.Second).String()
			}
			return fmt.Sprintf("%.0f%%", x)
		}
		cmp, resumeCmp := "at", "under"
		if floor {
			cmp, resumeCmp = "under", "above"
		}
		s := fmt.Sprintf("%s (holds %s %s", f(value), cmp, f(limit))
		if resume > 0 {
			s += fmt.Sprintf(", resumes %s %s", resumeCmp, f(resume))
		}
		return s + ")"
	},
	"join": func(sep string, v any) string {
		switch s := v.(type) {
		case []string:
			return strings.Join(s, sep)
		case []any:
			parts := make([]string, len(s))
			for i, item := range s {
				parts[i] = fmt.Sprint(item)
			}
			return strings.Join(parts, sep)
		default:
			return fmt.Sprint(v)
		}
	},
	// len is a list's or map's length, and a string's; 0 for a field the
	// response leaves out (protojson leaves out empty lists too).
	"len": func(v any) int {
		switch v := v.(type) {
		case []any:
			return len(v)
		case map[string]any:
			return len(v)
		case string:
			return len(v)
		}
		return 0
	},
	"trim":  strings.TrimSpace,
	"lower": strings.ToLower,
	"upper": strings.ToUpper,
	// state turns enum names like QUESTION_STATE_OPEN, MEMORY_MODE_ON_DEMAND,
	// RUN_OUTCOME_NOT_STARTED, or REVIEW_VERDICT_REQUEST_CHANGES into "open",
	// "on-demand", "not-started", or "request-changes".
	"state": func(v any) string {
		// A field the response leaves out (an older peer's) is nil.
		s, _ := v.(string)
		matched := false
		for _, marker := range []string{
			"_STATE_",
			"_MODE_",
			"_SCOPE_",
			"_OUTCOME_",
			"_VERDICT_",
			"_KIND_",
			"_SEVERITY_",
			"_LEVEL_",
			"_DECISION_",
		} {
			if idx := strings.LastIndex(s, marker); idx >= 0 {
				s = s[idx+len(marker):]
				matched = true
				break
			}
		}
		if !matched {
			if i := strings.LastIndex(s, "_"); i >= 0 && s == strings.ToUpper(s) {
				s = s[i+1:]
			}
		}
		return strings.ToLower(strings.ReplaceAll(s, "_", "-"))
	},
	// what turns a What enum's name like WHAT_ISOLATION_LOST into
	// "isolation-lost".
	"what": func(v any) string {
		s, _ := v.(string)
		return strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(s, "WHAT_"), "_", "-"))
	},
	// bytes is a byte count (a JSON number, or protojson's int64 string)
	// as a person reads it: 1.0 GiB, 12.3 MiB, 4.0 KiB, 17 B. A plain
	// {{.n}} prints a large one as a float: 1.073741848e+09.
	"bytes": func(v any) string {
		n, err := toInt64(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		switch {
		case n >= 1<<30:
			return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
		case n >= 1<<20:
			return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
		case n >= 1<<10:
			return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
		default:
			return fmt.Sprintf("%d B", n)
		}
	},
	// pad right-pads s with spaces to at least width characters.
	"pad": func(width int, v any) string {
		s := fmt.Sprint(v)
		if len(s) >= width {
			return s
		}
		return s + strings.Repeat(" ", width-len(s))
	},
	// short is v as one line of at most n runes (Short).
	"short": func(n int, v any) string { return Short(n, fmt.Sprint(v)) },
	// progress renders a CommandProgress JSON object concisely, e.g. "92% · Linking chrome".
	"progress": func(v any) string { return formatProgressValue(v) },
	// ts formats a unix-millisecond timestamp (number or protojson string) as UTC RFC3339.
	"ts": func(v any) string {
		var ms int64
		switch x := v.(type) {
		case string:
			n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
			if err != nil {
				return x
			}
			ms = n
		case float64:
			ms = int64(x)
		case int64:
			ms = x
		case int:
			ms = int64(x)
		case json.Number:
			n, err := x.Int64()
			if err != nil {
				return x.String()
			}
			ms = n
		default:
			return fmt.Sprint(v)
		}
		if ms <= 0 {
			return "-"
		}
		return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
	},
	// filterNote is an OutputQuery's note of the filter it applied and
	// the run's (OutputFilterNote); empty when neither.
	"filterNote": func(v any) string {
		m, _ := v.(map[string]any)
		return OutputFilterNote(jsonMessage[pb.OutputFilter](m["filter"]), jsonMessage[pb.OutputFilter](m["runFilter"]))
	},
	// keptNote is an OutputQuery's note of what hotbed-keep kept of the
	// commands inside its run (KeptNote); empty when nothing.
	"keptNote": func(v any) string {
		q := jsonMessage[pb.OutputQuery](v)
		if q == nil {
			return ""
		}
		return KeptNote(q)
	},
	// placementReq summarizes what a PlacementDecision asked for (e.g.
	// "--node ubu1 --mem-low 4.0 GiB"), "any node" when unconstrained, or ""
	// for legacy decisions that predate PlacementDecision.request.
	"placementReq": func(v any) string {
		m, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		req, ok := m["request"].(map[string]any)
		if !ok {
			return ""
		}
		var parts []string
		if s, _ := req["node"].(string); s != "" {
			parts = append(parts, "--node "+s)
		}
		if s, _ := req["arch"].(string); s != "" {
			parts = append(parts, "--arch "+s)
		}
		if s, _ := req["runtime"].(string); s != "" {
			parts = append(parts, "--runtime "+s)
		}
		if b, _ := req["bench"].(bool); b {
			parts = append(parts, "--bench")
		}
		if n, err := toInt64(req["memoryLowBytes"]); err == nil && n > 0 {
			parts = append(parts, "--mem-low "+formatBytesShort(n))
		}
		if n, err := toInt64(req["memoryEstimateBytes"]); err == nil && n > 0 {
			parts = append(parts, "--mem "+formatBytesShort(n))
		}
		if n, err := toInt64(req["vmCpus"]); err == nil && n > 0 {
			parts = append(parts, fmt.Sprintf("--vm-cpus %d", n))
		}
		if n, err := toInt64(req["vmMemoryBytes"]); err == nil && n > 0 {
			parts = append(parts, "--vm-mem "+formatBytesShort(n))
		}
		// Not a flag: the disk the controller expects a new workspace of the
		// project to need.
		if n, err := toInt64(req["diskEstimateBytes"]); err == nil && n > 0 {
			parts = append(parts, "disk ~"+formatBytesShort(n))
		}
		if b, _ := m["noSync"].(bool); b {
			parts = append(parts, "--no-sync")
		}
		if b, _ := m["throwaway"].(bool); b {
			parts = append(parts, "--fork")
		}
		if len(parts) == 0 {
			return "any node"
		}
		return strings.Join(parts, " ")
	},
	// workerConfig summarizes the set fields of a WorkerConfig (runtime, VM
	// overrides, controller review/GC settings) without emitting "<no value>"
	// or zero placeholders for unset optional fields.
	"workerConfig": func(v any) string {
		m, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		var parts []string
		if rt, _ := m["defaultRuntime"].(string); rt != "" {
			parts = append(parts, "runtime="+rt)
		}
		if vm, ok := m["vm"].(map[string]any); ok {
			var vmParts []string
			if enabled, ok := vm["enabled"].(bool); ok {
				vmParts = append(vmParts, fmt.Sprintf("enabled=%t", enabled))
			}
			if n, err := toInt64(vm["vcpus"]); err == nil && n > 0 {
				vmParts = append(vmParts, fmt.Sprintf("vcpus=%d", n))
			}
			if n, err := toInt64(vm["memMib"]); err == nil && n > 0 {
				vmParts = append(vmParts, fmt.Sprintf("memMiB=%d", n))
			}
			if len(vmParts) > 0 {
				parts = append(parts, "vm("+strings.Join(vmParts, " ")+")")
			}
		}
		if ctrl, ok := m["controller"].(map[string]any); ok {
			prov, _ := ctrl["defaultReviewProvider"].(string)
			model, _ := ctrl["defaultReviewModel"].(string)
			switch {
			case prov != "" && model != "":
				parts = append(parts, "review="+prov+"/"+model)
			case prov != "":
				parts = append(parts, "review="+prov)
			case model != "":
				parts = append(parts, "review="+model)
			}
			if paused, _ := ctrl["gcSweepPaused"].(bool); paused {
				parts = append(parts, "gc=paused")
			}
		}
		return strings.Join(parts, "  ")
	},
	"benchShow":    formatBenchmarkShow,
	"benchCompare": formatBenchmarkCompare,
	"callList":     formatCallList,
	"callStats":    formatCallStats,
}

// jsonMessage reads v, a response's JSON as a template has it, as the message
// it is of; nil for none.
func jsonMessage[M any, P interface {
	*M
	proto.Message
}](v any) P {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	m := P(new(M))
	if protojson.Unmarshal(b, m) != nil {
		return nil
	}
	return m
}

// KeptHow says how c, a command that a run kept, ended, and what is not kept
// of it: "exit 1", "ended" (a pipe), "running" (of a live run), "no word of its
// end, so some of it may be missing", or "exit 0, not all kept (why)".
func KeptHow(c *pb.KeptCommand, live bool) string {
	var how []string
	switch {
	case c.ExitCode != nil:
		how = append(how, fmt.Sprintf("exit %d", *c.ExitCode))
	case c.Ended:
		how = append(how, "ended")
	case live:
		how = append(how, "running")
	default:
		how = append(how, "no word of its end, so some of it may be missing")
	}
	if c.Lost != "" {
		how = append(how, "not all kept ("+c.Lost+")")
	}
	return strings.Join(how, ", ")
}

// KeptNote says what hotbed-keep kept of the commands inside a run: of the
// one q reads which it is, or else how many there are, naming those that
// failed, have not ended, or are not kept whole; empty when it kept nothing.
func KeptNote(q *pb.OutputQuery) string {
	if c := q.KeptCommand; c != nil {
		return fmt.Sprintf("kept command %d, %s: %s", c.Number, KeptHow(c, api.Live(q.State)), c.Command)
	}
	k := q.Kept
	if k.GetCount() == 0 {
		return ""
	}
	s := "kept the output of 1 command inside it"
	if k.Count > 1 {
		s = fmt.Sprintf("kept the output of %d commands inside it", k.Count)
	}
	if k.Failed > 0 {
		s += fmt.Sprintf(", %d failed", k.Failed)
	}
	if k.Incomplete > 0 {
		s += fmt.Sprintf(", %d not whole", k.Incomplete)
	}
	switch {
	case k.Unended == 0:
	case api.Live(q.State):
		s += fmt.Sprintf(", %d running", k.Unended)
	default:
		s += fmt.Sprintf(", %d with no word of their end", k.Unended)
	}
	for _, c := range k.Commands {
		s += fmt.Sprintf("; %d, %s: %s", c.Number, KeptHow(c, api.Live(q.State)), Short(80, c.Command))
	}
	return s + " (--kept N reads one, --kept all reads all)"
}

// OutputFilterNote says which filter an answer of a command's output
// applied (applied, nil for none) beside the run's own (run, nil for none):
// "filter: --grep 'FAIL' (the run's; --unfiltered for all)", or
// "unfiltered (the run's filter: ...)"; empty when neither has one.
func OutputFilterNote(applied, run *pb.OutputFilter) string {
	a, r := outq.DescribeFilter(applied), outq.DescribeFilter(run)
	switch {
	case a != "" && r == "":
		return "filter: " + a
	case a != "" && a == r:
		return "filter: " + a + " (the run's; --unfiltered for all)"
	case a != "":
		return "filter: " + a + " (the run's: " + r + ")"
	case r != "":
		return "unfiltered (the run's filter: " + r + ")"
	}
	return ""
}

// Clock renders unix milliseconds as local wall time: 15:04:05 today, Jan 2
// 15:04 before; - for none.
func Clock(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	t := time.UnixMilli(ms).Local()
	if y, m, d := time.Now().Date(); t.Year() == y && t.Month() == m && t.Day() == d {
		return t.Format("15:04:05")
	}
	return t.Format("Jan 2 15:04")
}

// Short is s as one line of at most n runes, ending in "..." when cut.
func Short(n int, s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	r := []rune(s)
	if len(r) <= n || n < 4 {
		return s
	}
	return string(r[:n-3]) + "..."
}

// FormatCommandProgress formats a CommandProgress proto concisely for CLI
// tables and footers (e.g. "92% · Linking chrome" or "37.5% (3/8) · Testing").
func FormatCommandProgress(p *pb.CommandProgress) string {
	if p == nil {
		return ""
	}
	return formatProgressParts(p.Status, p.Percent, p.Done, p.Total, p.EtaSeconds)
}

func formatProgressValue(v any) string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return ""
	}
	status, _ := m["status"].(string)
	var pct *float64
	if raw, ok := m["percent"]; ok && raw != nil {
		if f, err := toFloat64(raw); err == nil {
			pct = &f
		}
	}
	var done, total, eta *int64
	if raw, ok := m["done"]; ok && raw != nil {
		if n, err := toInt64(raw); err == nil {
			done = &n
		}
	}
	if raw, ok := m["total"]; ok && raw != nil {
		if n, err := toInt64(raw); err == nil {
			total = &n
		}
	}
	if raw, ok := m["etaSeconds"]; ok && raw != nil {
		if n, err := toInt64(raw); err == nil {
			eta = &n
		}
	}
	return formatProgressParts(status, pct, done, total, eta)
}

func formatProgressParts(status string, pct *float64, done, total, eta *int64) string {
	var head string
	if pct != nil {
		r := math.Round(*pct*10) / 10
		if math.Trunc(r) == r {
			head = fmt.Sprintf("%.0f%%", r)
		} else {
			head = fmt.Sprintf("%.1f%%", r)
		}
	}
	if total != nil && *total > 0 {
		var d int64
		if done != nil {
			d = *done
		}
		if head != "" {
			head = fmt.Sprintf("%s (%d/%d)", head, d, *total)
		} else {
			head = fmt.Sprintf("%d/%d", d, *total)
		}
	}
	var parts []string
	if head != "" {
		parts = append(parts, head)
	}
	if s := Short(60, status); s != "" {
		parts = append(parts, s)
	}
	if eta != nil && *eta > 0 {
		parts = append(parts, "ETA "+(time.Duration(*eta)*time.Second).String())
	}
	return strings.Join(parts, " · ")
}

func toFloat64(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case int64:
		return float64(x), nil
	case int:
		return float64(x), nil
	case string:
		return strconv.ParseFloat(strings.TrimSpace(x), 64)
	case json.Number:
		return x.Float64()
	default:
		return 0, fmt.Errorf("not a number: %T", v)
	}
}

func formatBytesShort(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(b)/(1<<20))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func toInt64(v any) (int64, error) {
	switch x := v.(type) {
	case float64:
		return int64(x), nil
	case string:
		return strconv.ParseInt(x, 10, 64)
	default:
		return 0, fmt.Errorf("not a number: %T", v)
	}
}

// CompileFormat parses a Go text/template for rendering a command's output.
func CompileFormat(src string) (*template.Template, error) {
	return template.New("format").Funcs(formatFuncs).Option("missingkey=zero").Parse(src)
}

// ToJSONValue turns data (a protobuf message or any Go value) into a plain
// JSON value (map[string]any, []any, string, float64, bool, nil) suitable for
// both Go templates and gojq.
func ToJSONValue(data any) (any, error) {
	if data == nil {
		return nil, nil
	}
	var raw []byte
	var err error
	if m, ok := data.(proto.Message); ok {
		raw, err = protojson.MarshalOptions{EmitDefaultValues: true}.Marshal(m)
	} else {
		raw, err = json.Marshal(data)
	}
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// FormatPlain renders data to w using tmpl when non-nil, or a concise
// key/value plain-text fallback otherwise.
func FormatPlain(w io.Writer, tmpl *template.Template, data any) error {
	val, err := ToJSONValue(data)
	if err != nil {
		return err
	}
	if tmpl != nil {
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, val); err != nil {
			return err
		}
		s := strings.TrimRight(buf.String(), "\n")
		if s == "" {
			return nil
		}
		_, err := fmt.Fprintln(w, s)
		return err
	}
	return formatGeneric(w, val, 0)
}

// FormatJQ evaluates query against data's JSON value and writes each result
// to w (strings raw, other values as compact JSON).
func FormatJQ(w io.Writer, query *gojq.Query, data any) error {
	val, err := ToJSONValue(data)
	if err != nil {
		return err
	}
	iter := query.Run(val)
	for {
		v, ok := iter.Next()
		if !ok {
			return nil
		}
		if err, isErr := v.(error); isErr {
			return err
		}
		switch x := v.(type) {
		case string:
			if _, err := fmt.Fprintln(w, x); err != nil {
				return err
			}
		default:
			b, err := json.Marshal(x)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "%s\n", b); err != nil {
				return err
			}
		}
	}
}

func formatGeneric(w io.Writer, val any, indent int) error {
	pad := strings.Repeat("  ", indent)
	switch v := val.(type) {
	case nil:
		return nil
	case map[string]any:
		keys := make([]string, 0, len(v))
		maxKey := 0
		for k, fv := range v {
			if isEmptyValue(fv) {
				continue
			}
			keys = append(keys, k)
			if len(k) > maxKey {
				maxKey = len(k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			fv := v[k]
			switch child := fv.(type) {
			case map[string]any:
				if _, err := fmt.Fprintf(w, "%s%s\n", pad, k); err != nil {
					return err
				}
				if err := formatGeneric(w, child, indent+1); err != nil {
					return err
				}
			case []any:
				if allScalars(child) {
					parts := make([]string, len(child))
					for i, item := range child {
						parts[i] = formatScalar(item)
					}
					if _, err := fmt.Fprintf(w, "%s%-*s  %s\n", pad, maxKey, k, strings.Join(parts, ", ")); err != nil {
						return err
					}
				} else {
					if _, err := fmt.Fprintf(w, "%s%s\n", pad, k); err != nil {
						return err
					}
					for _, item := range child {
						if err := formatGeneric(w, item, indent+1); err != nil {
							return err
						}
					}
				}
			default:
				if _, err := fmt.Fprintf(w, "%s%-*s  %s\n", pad, maxKey, k, formatScalar(fv)); err != nil {
					return err
				}
			}
		}
		return nil
	case []any:
		for _, item := range v {
			if err := formatGeneric(w, item, indent); err != nil {
				return err
			}
		}
		return nil
	default:
		_, err := fmt.Fprintf(w, "%s%s\n", pad, formatScalar(v))
		return err
	}
}

func isEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

func allScalars(xs []any) bool {
	for _, x := range xs {
		switch x.(type) {
		case map[string]any, []any:
			return false
		}
	}
	return true
}

func formatScalar(v any) string {
	switch x := v.(type) {
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%g", x)
	default:
		return fmt.Sprint(x)
	}
}
