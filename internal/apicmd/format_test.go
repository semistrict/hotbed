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

func TestKeptNoteNamesWhatFailed(t *testing.T) {
	running, failed := pb.CommandState_COMMAND_STATE_RUNNING, pb.CommandState_COMMAND_STATE_FAILED
	exit := func(code int32) *int32 { return &code }
	three := &pb.KeptOutput{Count: 3, Failed: 1, Unended: 1, Commands: []*pb.KeptCommand{{Number: 2, Command: "./bench.sh", ExitCode: exit(4), Ended: true}, {Number: 3, Command: "make"}}}
	lossy := &pb.KeptOutput{Count: 1, Incomplete: 1, Commands: []*pb.KeptCommand{{Number: 1, Command: "(a pipe)", Lost: "the disk is full", Ended: true}}}
	const how = " (--kept N reads one, --kept all reads all)"
	for _, tc := range []struct {
		q    *pb.OutputQuery
		want string
	}{
		{&pb.OutputQuery{}, ""},
		{&pb.OutputQuery{Kept: &pb.KeptOutput{Count: 2}}, "kept the output of 2 commands inside it" + how},
		{&pb.OutputQuery{State: running, Kept: three}, "kept the output of 3 commands inside it, 1 failed, 1 running; 2, exit 4: ./bench.sh; 3, running: make" + how},
		{&pb.OutputQuery{State: failed, Kept: three}, "kept the output of 3 commands inside it, 1 failed, 1 with no word of their end; 2, exit 4: ./bench.sh; 3, no word of its end, so some of it may be missing: make" + how},
		{&pb.OutputQuery{Kept: three, KeptCommand: three.Commands[0]}, "kept command 2, exit 4: ./bench.sh"},
		{&pb.OutputQuery{Kept: three, KeptCommand: three.Commands[1]}, "kept command 3, no word of its end, so some of it may be missing: make"},
		{&pb.OutputQuery{State: running, Kept: three, KeptCommand: three.Commands[1]}, "kept command 3, running: make"},
		{&pb.OutputQuery{Kept: three, KeptCommand: &pb.KeptCommand{Number: 1, Command: "(a pipe)", Ended: true}}, "kept command 1, ended: (a pipe)"},
		// One whose output could not all be kept is never passed off as whole.
		{&pb.OutputQuery{State: running, Kept: lossy}, "kept the output of 1 command inside it, 1 not whole; 1, ended, not all kept (the disk is full): (a pipe)" + how},
		{&pb.OutputQuery{Kept: lossy, KeptCommand: &pb.KeptCommand{Number: 1, Command: "make", ExitCode: exit(0), Lost: "the disk is full", Ended: true}}, "kept command 1, exit 0, not all kept (the disk is full): make"},
	} {
		if got := KeptNote(tc.q); got != tc.want {
			t.Errorf("KeptNote(%v) = %q, want %q", tc.q, got, tc.want)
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
