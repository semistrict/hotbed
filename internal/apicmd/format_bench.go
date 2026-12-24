package apicmd

import (
	"fmt"
	"math"
	"strings"
)

func strField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func mapField(m map[string]any, key string) map[string]any {
	sub, _ := m[key].(map[string]any)
	return sub
}

func sliceField(m map[string]any, key string) []any {
	s, _ := m[key].([]any)
	return s
}

func numField(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		if n, err := toInt64(v); err == nil {
			return float64(n), true
		}
		return 0, false
	}
}

func boolField(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func fmtBenchNum(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Sprint(v)
	}
	abs := math.Abs(v)
	switch {
	case abs == 0:
		return "0"
	case abs >= 1000:
		return fmt.Sprintf("%.1f", v)
	case abs >= 10:
		return fmt.Sprintf("%.2f", v)
	default:
		return fmt.Sprintf("%.3f", v)
	}
}

func fmtBenchDirection(raw string) string {
	switch raw {
	case "BENCHMARK_DIRECTION_LOWER_IS_BETTER":
		return "lower_is_better"
	case "BENCHMARK_DIRECTION_HIGHER_IS_BETTER":
		return "higher_is_better"
	case "BENCHMARK_DIRECTION_INFORMATIONAL":
		return "informational"
	default:
		return ""
	}
}

func fmtBenchVerdict(raw string) string {
	switch raw {
	case "BENCHMARK_COMPARE_VERDICT_IMPROVED":
		return "improved"
	case "BENCHMARK_COMPARE_VERDICT_REGRESSED":
		return "regressed"
	case "BENCHMARK_COMPARE_VERDICT_UNCHANGED":
		return "unchanged"
	case "BENCHMARK_COMPARE_VERDICT_NOISY":
		return "noisy"
	case "BENCHMARK_COMPARE_VERDICT_INFORMATIONAL":
		return "info"
	default:
		return "-"
	}
}

func metricSpreadPct(m map[string]any) (float64, int, bool) {
	samples := sliceField(m, "samples")
	if len(samples) < 2 {
		return 0, len(samples), false
	}
	val, ok := numField(m, "value")
	if !ok || val == 0 {
		return 0, len(samples), false
	}
	minV, maxV := math.Inf(1), math.Inf(-1)
	for _, s := range samples {
		f, ok := s.(float64)
		if !ok {
			continue
		}
		if f < minV {
			minV = f
		}
		if f > maxV {
			maxV = f
		}
	}
	if math.IsInf(minV, 1) || math.IsInf(maxV, -1) {
		return 0, len(samples), false
	}
	return (maxV - minV) / math.Abs(val) * 100.0, len(samples), true
}

func formatBenchmarkShow(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	id, _ := toInt64(m["id"])
	title := strField(m, "title")
	slug := strField(m, "slug")
	project := strField(m, "project")
	kind := strField(m, "kind")
	fmt.Fprintf(&b, "#%d  %s", id, title)
	if slug != "" {
		fmt.Fprintf(&b, "  (%s)", slug)
	}
	b.WriteByte('\n')

	var meta []string
	if project != "" {
		meta = append(meta, "project="+project)
	}
	if kind != "" {
		meta = append(meta, "kind="+kind)
	}
	if rec, err := toInt64(m["recordedAt"]); err == nil && rec > 0 {
		meta = append(meta, "recorded="+Clock(rec))
	}
	if tags := sliceField(m, "tags"); len(tags) > 0 {
		parts := make([]string, 0, len(tags))
		for _, t := range tags {
			if s, ok := t.(string); ok && s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			meta = append(meta, "tags="+strings.Join(parts, ","))
		}
	}
	if baseID, err := toInt64(m["baselineId"]); err == nil && baseID > 0 {
		baseSlug := strField(m, "baselineSlug")
		if baseSlug != "" {
			meta = append(meta, fmt.Sprintf("baseline=#%d (%s)", baseID, baseSlug))
		} else {
			meta = append(meta, fmt.Sprintf("baseline=#%d", baseID))
		}
	} else if baseRef := strField(m, "baselineRef"); baseRef != "" {
		meta = append(meta, "baseline="+baseRef)
	}
	if len(meta) > 0 {
		b.WriteString(strings.Join(meta, "  "))
		b.WriteByte('\n')
	}

	if sess := mapField(m, "session"); len(sess) > 0 {
		var sp []string
		if s := strField(sess, "sessionId"); s != "" {
			sp = append(sp, s)
		}
		if s := strField(sess, "agent"); s != "" {
			sp = append(sp, "agent="+s)
		}
		if s := strField(sess, "model"); s != "" {
			sp = append(sp, "model="+s)
		}
		if s := strField(sess, "subagent"); s != "" {
			sp = append(sp, "subagent="+s)
		}
		if s := strField(sess, "user"); s != "" {
			sp = append(sp, "user="+s)
		}
		if s := strField(sess, "host"); s != "" {
			sp = append(sp, "host="+s)
		}
		if s := strField(sess, "t3codeThreadId"); s != "" {
			sp = append(sp, "t3="+s)
		}
		if s := strField(sess, "schedule"); s != "" {
			sp = append(sp, "schedule="+s)
		}
		if len(sp) > 0 {
			fmt.Fprintf(&b, "session:  %s\n", strings.Join(sp, "  "))
		}
	}

	if git := mapField(m, "git"); len(git) > 0 {
		var gp []string
		if s := strField(git, "repo"); s != "" {
			gp = append(gp, s)
		}
		if s := strField(git, "branch"); s != "" {
			gp = append(gp, "@ "+s)
		}
		if s := strField(git, "commit"); s != "" {
			short := s
			if len(short) > 12 {
				short = short[:12]
			}
			gp = append(gp, short)
		}
		if boolField(git, "dirty") {
			if df, err := toInt64(git["dirtyFiles"]); err == nil && df > 0 {
				gp = append(gp, fmt.Sprintf("dirty (%d files)", df))
			} else {
				gp = append(gp, "dirty")
			}
		}
		if pr, err := toInt64(git["pr"]); err == nil && pr > 0 {
			gp = append(gp, fmt.Sprintf("PR #%d", pr))
		}
		if bt, err := toInt64(git["boardTask"]); err == nil && bt > 0 {
			gp = append(gp, fmt.Sprintf("board #%d", bt))
		}
		if len(gp) > 0 {
			fmt.Fprintf(&b, "git:      %s\n", strings.Join(gp, "  "))
		}
		if subj := strField(git, "commitSubject"); subj != "" {
			fmt.Fprintf(&b, "commit:   %s\n", subj)
		}
	}

	if env := mapField(m, "environment"); len(env) > 0 {
		var ep []string
		if s := strField(env, "host"); s != "" {
			ep = append(ep, s)
		}
		if s := strField(env, "os"); s != "" {
			if a := strField(env, "arch"); a != "" {
				ep = append(ep, s+"/"+a)
			} else {
				ep = append(ep, s)
			}
		} else if a := strField(env, "arch"); a != "" {
			ep = append(ep, a)
		}
		if cpus, err := toInt64(env["cpus"]); err == nil && cpus > 0 {
			ep = append(ep, fmt.Sprintf("%d cpus", cpus))
		}
		if s := strField(env, "cpuModel"); s != "" {
			ep = append(ep, s)
		}
		if s := strField(env, "filesystem"); s != "" {
			ep = append(ep, "fs="+s)
		}
		if boolField(env, "isolatedBench") {
			ep = append(ep, "isolated=true")
		}
		if s := strField(env, "buildConfig"); s != "" {
			ep = append(ep, "build="+s)
		}
		if len(ep) > 0 {
			fmt.Fprintf(&b, "env:      %s\n", strings.Join(ep, "  "))
		}
	}

	if cmd := strField(m, "command"); cmd != "" {
		fmt.Fprintf(&b, "command:  %s\n", Short(120, cmd))
	}
	if cid := strField(m, "commandId"); cid != "" {
		fmt.Fprintf(&b, "cmd-id:   %s\n", cid)
	}
	if ci := strField(m, "ciRunId"); ci != "" {
		fmt.Fprintf(&b, "ci-run:   %s\n", ci)
	}
	if url := strField(m, "cockpitUrl"); url != "" {
		fmt.Fprintf(&b, "cockpit:  %s\n", url)
	}

	if s := strings.TrimSpace(strField(m, "description")); s != "" {
		fmt.Fprintf(&b, "\nDescription:\n%s\n", s)
	}
	if s := strings.TrimSpace(strField(m, "expectations")); s != "" {
		fmt.Fprintf(&b, "\nExpectations:\n%s\n", s)
	}
	if s := strings.TrimSpace(strField(m, "interpretation")); s != "" {
		fmt.Fprintf(&b, "\nInterpretation:\n%s\n", s)
	}
	if s := strings.TrimSpace(strField(m, "notes")); s != "" {
		fmt.Fprintf(&b, "\nNotes:\n%s\n", s)
	}

	if cases := sliceField(m, "cases"); len(cases) > 0 {
		b.WriteString("\nCases:\n")
		for _, rawCase := range cases {
			c, ok := rawCase.(map[string]any)
			if !ok {
				continue
			}
			suite := strField(c, "suite")
			name := strField(c, "name")
			fmt.Fprintf(&b, "  %s / %s", suite, name)
			if params := sliceField(c, "parameters"); len(params) > 0 {
				var pp []string
				for _, rp := range params {
					if pm, ok := rp.(map[string]any); ok {
						pp = append(pp, strField(pm, "key")+"="+strField(pm, "value"))
					}
				}
				if len(pp) > 0 {
					fmt.Fprintf(&b, "  [%s]", strings.Join(pp, ", "))
				}
			}
			b.WriteByte('\n')
			for _, rawMet := range sliceField(c, "metrics") {
				met, ok := rawMet.(map[string]any)
				if !ok {
					continue
				}
				val, _ := numField(met, "value")
				unit := strField(met, "unit")
				dir := fmtBenchDirection(strField(met, "direction"))
				var detail []string
				if dir != "" {
					detail = append(detail, dir)
				}
				if sp, n, ok := metricSpreadPct(met); ok {
					detail = append(detail, fmt.Sprintf("spread %.1f%% of %d", sp, n))
				} else if n := len(sliceField(met, "samples")); n > 0 {
					detail = append(detail, fmt.Sprintf("%d samples", n))
				}
				if exp := mapField(met, "expected"); len(exp) > 0 {
					if passed, ok := exp["passed"].(bool); ok {
						if passed {
							detail = append(detail, "pass")
						} else {
							detail = append(detail, "FAIL")
						}
					}
					if target, ok := numField(exp, "target"); ok {
						detail = append(detail, "target "+fmtBenchNum(target))
					}
				}
				suffix := ""
				if len(detail) > 0 {
					suffix = " (" + strings.Join(detail, ", ") + ")"
				}
				fmt.Fprintf(&b, "    %-28s %12s %-8s%s\n", strField(met, "name"), fmtBenchNum(val), unit, suffix)
			}
			if bd := sliceField(c, "breakdown"); len(bd) > 0 {
				var parts []string
				for _, rp := range bd {
					if pm, ok := rp.(map[string]any); ok {
						mean, _ := numField(pm, "meanUs")
						s := fmt.Sprintf("%s=%sus", strField(pm, "phase"), fmtBenchNum(mean))
						if sp, ok := numField(pm, "sharePct"); ok {
							s += fmt.Sprintf(" (%.1f%%)", sp)
						}
						parts = append(parts, s)
					}
				}
				if len(parts) > 0 {
					fmt.Fprintf(&b, "    breakdown: %s\n", strings.Join(parts, ", "))
				}
			}
			if hs := sliceField(c, "hotspots"); len(hs) > 0 {
				var parts []string
				for i, rh := range hs {
					if i >= 5 {
						break
					}
					if hm, ok := rh.(map[string]any); ok {
						pct, _ := numField(hm, "selfPct")
						parts = append(parts, fmt.Sprintf("%s=%.1f%%", strField(hm, "symbol"), pct))
					}
				}
				if len(parts) > 0 {
					fmt.Fprintf(&b, "    hotspots: %s\n", strings.Join(parts, ", "))
				}
			}
			if cts := sliceField(c, "counters"); len(cts) > 0 {
				var parts []string
				for _, rc := range cts {
					if cm, ok := rc.(map[string]any); ok {
						val, _ := numField(cm, "value")
						s := fmt.Sprintf("%s=%s", strField(cm, "name"), fmtBenchNum(val))
						if unit := strField(cm, "unit"); unit != "" {
							s += " " + unit
						}
						parts = append(parts, s)
					}
				}
				if len(parts) > 0 {
					fmt.Fprintf(&b, "    counters: %s\n", strings.Join(parts, ", "))
				}
			}
			if hists := sliceField(c, "histograms"); len(hists) > 0 {
				var parts []string
				for _, rh := range hists {
					if hm, ok := rh.(map[string]any); ok {
						s := fmt.Sprintf("%s (%d buckets)", strField(hm, "name"), len(sliceField(hm, "buckets")))
						parts = append(parts, s)
					}
				}
				if len(parts) > 0 {
					fmt.Fprintf(&b, "    histograms: %s\n", strings.Join(parts, ", "))
				}
			}
			if sers := sliceField(c, "series"); len(sers) > 0 {
				var parts []string
				for _, rs := range sers {
					if sm, ok := rs.(map[string]any); ok {
						s := fmt.Sprintf("%s (%d pts)", strField(sm, "name"), len(sliceField(sm, "points")))
						parts = append(parts, s)
					}
				}
				if len(parts) > 0 {
					fmt.Fprintf(&b, "    series: %s\n", strings.Join(parts, ", "))
				}
			}
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func formatBenchmarkCompare(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	base := mapField(m, "baseline")
	cand := mapField(m, "candidate")
	baseLabel := strField(base, "slug")
	if baseLabel == "" {
		if id, err := toInt64(base["id"]); err == nil && id > 0 {
			baseLabel = fmt.Sprintf("#%d", id)
		}
	}
	candLabel := strField(cand, "slug")
	if candLabel == "" {
		if id, err := toInt64(cand["id"]); err == nil && id > 0 {
			candLabel = fmt.Sprintf("#%d", id)
		}
	}
	fmt.Fprintf(&b, "Compare: %s -> %s\n", baseLabel, candLabel)

	for _, rw := range sliceField(m, "warnings") {
		if w, ok := rw.(string); ok && w != "" {
			fmt.Fprintf(&b, "  warning: %s\n", w)
		}
	}

	rows := sliceField(m, "rows")
	if len(rows) == 0 {
		b.WriteString("(no shared metrics to compare)\n")
		return strings.TrimRight(b.String(), "\n")
	}

	hasSpread := false
	for _, rr := range rows {
		rm, ok := rr.(map[string]any)
		if !ok {
			continue
		}
		if _, ok := numField(rm, "baselineSpreadPct"); ok {
			hasSpread = true
			break
		}
		if _, ok := numField(rm, "candidateSpreadPct"); ok {
			hasSpread = true
			break
		}
	}

	b.WriteByte('\n')
	if hasSpread {
		b.WriteString("| Suite | Case | Metric | Unit | Baseline | Candidate | Delta | Speedup | Spread (base / cand) | Verdict |\n")
		b.WriteString("|---|---|---|---|---:|---:|---:|---:|---:|---|\n")
	} else {
		b.WriteString("| Suite | Case | Metric | Unit | Baseline | Candidate | Delta | Speedup | Verdict |\n")
		b.WriteString("|---|---|---|---|---:|---:|---:|---:|---|\n")
	}
	for _, rr := range rows {
		rm, ok := rr.(map[string]any)
		if !ok {
			continue
		}
		bv, _ := numField(rm, "baselineValue")
		cv, _ := numField(rm, "candidateValue")
		deltaStr := "n/a"
		if dp, ok := numField(rm, "deltaPct"); ok {
			deltaStr = fmt.Sprintf("%+.1f%%", dp)
		}
		spdStr := "-"
		if sp, ok := numField(rm, "speedup"); ok {
			spdStr = fmt.Sprintf("%.2fx", sp)
		}
		verdict := fmtBenchVerdict(strField(rm, "verdict"))
		if hasSpread {
			bs, cs := "-", "-"
			if x, ok := numField(rm, "baselineSpreadPct"); ok {
				bs = fmt.Sprintf("%.1f%%", x)
			}
			if x, ok := numField(rm, "candidateSpreadPct"); ok {
				cs = fmt.Sprintf("%.1f%%", x)
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s / %s | %s |\n",
				escapeMDCell(strField(rm, "suite")), escapeMDCell(strField(rm, "caseName")),
				escapeMDCell(strField(rm, "metric")), escapeMDCell(strField(rm, "unit")),
				fmtBenchNum(bv), fmtBenchNum(cv), deltaStr, spdStr, bs, cs, verdict)
		} else {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
				escapeMDCell(strField(rm, "suite")), escapeMDCell(strField(rm, "caseName")),
				escapeMDCell(strField(rm, "metric")), escapeMDCell(strField(rm, "unit")),
				fmtBenchNum(bv), fmtBenchNum(cv), deltaStr, spdStr, verdict)
		}
	}
	if bo := sliceField(m, "baselineOnly"); len(bo) > 0 {
		fmt.Fprintf(&b, "\nBaseline only: %d metric(s)\n", len(bo))
	}
	if co := sliceField(m, "candidateOnly"); len(co) > 0 {
		fmt.Fprintf(&b, "\nCandidate only: %d metric(s)\n", len(co))
	}
	return strings.TrimRight(b.String(), "\n")
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return s
}
