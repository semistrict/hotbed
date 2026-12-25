package apicmd

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"
)

// callOutcome turns CALL_OUTCOME_COMMAND_FAILED into "command-failed".
func callOutcome(v any) string {
	s, _ := v.(string)
	return strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(s, "CALL_OUTCOME_"), "_", "-"))
}

// tookText is a length of time as one reads it: 85ms, 3.2s, 4m10s.
func tookText(seconds float64) string {
	d := time.Duration(seconds * float64(time.Second))
	switch {
	case d < time.Second:
		return d.Round(time.Millisecond).String()
	case d < time.Minute:
		return d.Round(100 * time.Millisecond).String()
	default:
		return d.Round(time.Second).String()
	}
}

// formatCallList is hotbed call ls: a call a line.
func formatCallList(v any) string {
	m, _ := v.(map[string]any)
	calls := sliceField(m, "calls")
	if len(calls) == 0 {
		return "(no calls)\n"
	}
	return aligned(func(w *tabwriter.Writer) {
		for _, c := range calls {
			c, _ := c.(map[string]any)
			started, _ := numField(c, "startedAt")
			took := "-"
			if ended, ok := numField(c, "endedAt"); ok {
				took = tookText((ended - started) / 1000)
			}
			words := []string{strField(c, "command")}
			if words[0] == "" {
				words[0] = "(no command)"
			}
			for _, f := range sliceField(c, "flags") {
				words = append(words, fmt.Sprintf("--%v", f))
			}
			if id := strField(c, "commandId"); id != "" {
				words = append(words, "-> "+id)
			}
			if e := strField(c, "error"); e != "" {
				words = append(words, " "+strField(c, "errorCode")+": "+Short(100, e))
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", Clock(int64(started)), strField(c, "sessionId"), callOutcome(c["outcome"]), took, strings.Join(words, " "))
		}
	}) + moreCalls(m)
}

func moreCalls(m map[string]any) string {
	if n, ok := numField(m, "more"); ok && n > 0 {
		return fmt.Sprintf("(+%.0f older, not shown: --limit)\n", n)
	}
	return ""
}

// formatCallStats is hotbed call stats: a group a line, then all of them.
func formatCallStats(v any) string {
	m, _ := v.(map[string]any)
	groups := sliceField(m, "groups")
	if len(groups) == 0 {
		return "(no calls)\n"
	}
	return aligned(func(w *tabwriter.Writer) {
		fmt.Fprintln(w, "\tcalls\tsessions\tok\tcmd failed\terrors\tinterrupted\tkilled\tp50\tp95\tmax\ttotal")
		row := func(key string, g map[string]any) {
			fmt.Fprint(w, key)
			for _, f := range []string{"calls", "sessions", "ok", "commandFailed", "errors", "interrupted", "killed"} {
				n, _ := numField(g, f)
				fmt.Fprintf(w, "\t%.0f", n)
			}
			d := mapField(g, "duration")
			for _, f := range []string{"p50Seconds", "p95Seconds", "maxSeconds", "totalSeconds"} {
				n, _ := numField(d, f)
				fmt.Fprintf(w, "\t%s", tookText(n))
			}
			fmt.Fprintln(w)
		}
		for _, g := range groups {
			g, _ := g.(map[string]any)
			key := strField(g, "key")
			if key == "" {
				key = "(none)"
			}
			row(key, g)
		}
		row("total", mapField(m, "total"))
	})
}

// aligned is what write writes, its tab-separated cells in columns.
func aligned(write func(*tabwriter.Writer)) string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	write(w)
	_ = w.Flush() // a strings.Builder takes every write
	return b.String()
}
