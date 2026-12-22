package apicmd

import (
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// signal reads each unit an admission signal has as a person reads it.
func TestSignalFormat(t *testing.T) {
	f := formatFuncs["signal"].(func(any) string)
	for _, tc := range []struct {
		sig  map[string]any
		want string
	}{
		{map[string]any{"value": 72.0, "limit": 60.0, "resume": 30.0, "unit": "%"}, "72% (holds at 60%, resumes under 30%)"},
		{map[string]any{"value": float64(3 << 30), "limit": float64(5 << 30), "floor": true, "unit": "bytes"}, "3.0 GiB (holds under 5.0 GiB)"},
		{map[string]any{"value": float64(3 << 30), "limit": float64(5 << 30), "resume": float64(6 << 30), "floor": true, "unit": "bytes"}, "3.0 GiB (holds under 5.0 GiB, resumes above 6.0 GiB)"},
		{map[string]any{"value": 90.0, "limit": 180.0, "unit": "s"}, "1m30s (holds at 3m0s)"},
	} {
		if got := f(tc.sig); got != tc.want {
			t.Errorf("signal(%v) = %q, want %q", tc.sig, got, tc.want)
		}
	}
}

// bytes reads a byte count as a person does, whatever JSON gave it as.
func TestBytesFormat(t *testing.T) {
	f := formatFuncs["bytes"].(func(any) string)
	for _, tc := range []struct {
		v    any
		want string
	}{
		{float64(1073741848), "1.0 GiB"},
		{"5242880", "5.0 MiB"},
		{float64(4096), "4.0 KiB"},
		{float64(17), "17 B"},
		{nil, "<nil>"},
	} {
		if got := f(tc.v); got != tc.want {
			t.Errorf("bytes(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

func TestProgressFormat(t *testing.T) {
	f := formatFuncs["progress"].(func(any) string)
	for _, tc := range []struct {
		v    any
		want string
	}{
		{map[string]any{"status": "Linking chrome", "percent": 92.0}, "92% · Linking chrome"},
		{map[string]any{"status": "Running shard", "percent": 37.5, "done": "3", "total": "8"}, "37.5% (3/8) · Running shard"},
		{map[string]any{"status": "Uploading", "percent": 50.0, "etaSeconds": "90"}, "50% · Uploading · ETA 1m30s"},
		{map[string]any{"status": "Warming cache"}, "Warming cache"},
		{map[string]any{"percent": 0.0}, "0%"},
		{nil, ""},
	} {
		if got := f(tc.v); got != tc.want {
			t.Errorf("progress(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
	pct := 92.0
	if got := FormatCommandProgress(&pb.CommandProgress{Status: "Linking chrome", Percent: &pct}); got != "92% · Linking chrome" {
		t.Errorf("FormatCommandProgress = %q, want %q", got, "92% · Linking chrome")
	}
	if got := FormatCommandProgress(nil); got != "" {
		t.Errorf("FormatCommandProgress(nil) = %q, want empty", got)
	}
}

func TestOutputFilterNoteNamesTheFilterAndTheRuns(t *testing.T) {
	run := &pb.OutputFilter{Grep: []string{"FAIL"}, Tail: 40}
	own := &pb.OutputFilter{Exclude: []string{"noise"}}
	for _, tc := range []struct {
		applied, run *pb.OutputFilter
		want         string
	}{
		{nil, nil, ""},
		{run, run, "filter: --grep 'FAIL' --tail 40 (the run's; --unfiltered for all)"},
		{own, run, "filter: --exclude 'noise' (the run's: --grep 'FAIL' --tail 40)"},
		{own, nil, "filter: --exclude 'noise'"},
		{nil, run, "unfiltered (the run's filter: --grep 'FAIL' --tail 40)"},
	} {
		if got := OutputFilterNote(tc.applied, tc.run); got != tc.want {
			t.Errorf("OutputFilterNote(%v, %v) = %q, want %q", tc.applied, tc.run, got, tc.want)
		}
	}
}

func TestWorkerConfigFormat(t *testing.T) {
	f := formatFuncs["workerConfig"].(func(any) string)
	for _, tc := range []struct {
		cfg  map[string]any
		want string
	}{
		{
			map[string]any{"vm": map[string]any{"vcpus": 0.0, "memMib": 0.0}},
			"",
		},
		{
			map[string]any{
				"defaultRuntime": "vm",
				"vm":             map[string]any{"enabled": true, "memMib": 0.0},
			},
			"runtime=vm  vm(enabled=true)",
		},
		{
			map[string]any{
				"vm": map[string]any{"enabled": false, "vcpus": 6.0, "memMib": 8192.0},
			},
			"vm(enabled=false vcpus=6 memMiB=8192)",
		},
		{
			map[string]any{
				"controller": map[string]any{
					"defaultReviewProvider": "codex",
					"defaultReviewModel":    "gpt-6.3-astra",
					"gcSweepPaused":         true,
				},
			},
			"review=codex/gpt-6.3-astra  gc=paused",
		},
	} {
		if got := f(tc.cfg); got != tc.want {
			t.Errorf("workerConfig(%v) = %q, want %q", tc.cfg, got, tc.want)
		}
	}
}
