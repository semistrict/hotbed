package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"text/template"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/apicmd"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestOutputModesPlainJSONAndJQ(t *testing.T) {
	t.Parallel()
	t.Run("plain text default", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"version"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
		if code != exitOK {
			t.Fatalf("code = %d, stderr = %q", code, stderr.String())
		}
		out := strings.TrimSpace(stdout.String())
		if strings.HasPrefix(out, "{") {
			t.Fatalf("plain text default printed JSON: %q", out)
		}
		if !strings.Contains(out, "/") {
			t.Errorf("expected os/arch in plain version output, got %q", out)
		}
	})

	t.Run("--json envelope", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"version", "--json"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
		if code != exitOK {
			t.Fatalf("code = %d, stderr = %q", code, stderr.String())
		}
		var env output
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("invalid JSON envelope %q: %v", stdout.String(), err)
		}
		if !env.OK || env.Command != "version" {
			t.Errorf("unexpected envelope: %+v", env)
		}
	})

	t.Run("--jq filter", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"version", "--jq", ".os"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
		if code != exitOK {
			t.Fatalf("code = %d, stderr = %q", code, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got == "" || strings.HasPrefix(got, "\"") {
			t.Errorf("expected raw string OS from --jq .os, got %q", got)
		}
	})

	t.Run("invalid --jq exits 2", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"version", "--jq", ".[invalid"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
		if code != exitInvalidArgs {
			t.Fatalf("code = %d, want %d", code, exitInvalidArgs)
		}
	})

	t.Run("plain error goes to stderr", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"no-such-command"}, deps{here: newTestHere(t, nil).here(), stdout: &stdout, stderr: &stderr})
		if code != exitInvalidArgs {
			t.Fatalf("code = %d, want %d", code, exitInvalidArgs)
		}
		if stdout.Len() != 0 {
			t.Errorf("want empty stdout on plain error, got %q", stdout.String())
		}
		if !strings.HasPrefix(stderr.String(), "error: ") {
			t.Errorf("want stderr starting with 'error: ', got %q", stderr.String())
		}
	})

	t.Run("proto command format template renders Question", func(t *testing.T) {
		schema, err := apiSchema()
		if err != nil {
			t.Fatal(err)
		}
		cmd := schema.Command("question show")
		if cmd == nil || cmd.FormatTmpl == nil {
			t.Fatal("question show missing compiled FormatTmpl")
		}
		var buf bytes.Buffer
		err = apicmd.FormatPlain(&buf, cmd.FormatTmpl, &pb.Question{
			Id:       7,
			State:    pb.QuestionState_QUESTION_STATE_OPEN,
			Revision: 2,
			Project:  "hotbed",
			Prompt:   &pb.Prompt{Question: "Which store?"},
		})
		if err != nil {
			t.Fatal(err)
		}
		got := buf.String()
		if !strings.Contains(got, "#7") || !strings.Contains(got, "open") || !strings.Contains(got, "rev=2") || !strings.Contains(got, "Which store?") {
			t.Errorf("unexpected rendered question: %q", got)
		}
	})
}

// Every format, cmd/hotbed's defaults and the API's, renders a response
// that leaves out the fields it names, as an older peer's does (a dev
// client's nodes, board 7259) or a new one's (a node that joined and has
// not beaten yet has no resources): each list it ranges over holds one
// empty item, and no object it reaches into is there at all.
func TestFormatsRenderMissingFields(t *testing.T) {
	t.Parallel()
	formats := map[string]*template.Template{}
	for name := range defaultFormatSpecs {
		formats[name] = compiledFormats()[name]
	}
	schema, err := apiSchema()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range schema.Commands {
		if c.FormatTmpl != nil {
			formats[c.Name()] = c.FormatTmpl
		}
	}
	ranged := regexp.MustCompile(`\{\{range \.(\w+)\}\}`)
	// What a format enters with is there, holding nothing it names (with
	// skips an empty object).
	scoped := regexp.MustCompile(`\{\{with \.(\w+)\}\}`)
	for name, tmpl := range formats {
		src := tmpl.Root.String()
		data := map[string]any{}
		for _, m := range scoped.FindAllStringSubmatch(src, -1) {
			data[m[1]] = map[string]any{"unnamed": true}
		}
		for _, m := range ranged.FindAllStringSubmatch(src, -1) {
			data[m[1]] = []any{map[string]any{}}
		}
		var out bytes.Buffer
		if err := apicmd.FormatPlain(&out, tmpl, data); err != nil {
			t.Errorf("%s's format, its fields left out: %v", name, err)
		}
	}
}

// Default formats print real newlines: a Go raw string's \n is a backslash
// and an n, which ran every row of ps onto one line (board 7237).
func TestDefaultFormatsUseRealNewlines(t *testing.T) {
	t.Parallel()
	for name, f := range defaultFormatSpecs {
		if strings.Contains(f.src, `\n`) {
			t.Errorf("%s's default format holds a literal \\n: %q", name, f.src)
		}
	}
	schema, err := apiSchema()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range schema.Commands {
		if strings.Contains(c.Format, `\n`) {
			t.Errorf("%s's proto format holds a literal \\n: %q", c.Name(), c.Format)
		}
	}
	psCmd := schema.Command("ps")
	if psCmd == nil || psCmd.FormatTmpl == nil {
		t.Fatal("ps command missing compiled FormatTmpl")
	}
	var out bytes.Buffer
	err = apicmd.FormatPlain(&out, psCmd.FormatTmpl, &pb.ListCommandsResponse{Commands: []*pb.Command{
		{Id: "a1", State: pb.CommandState_COMMAND_STATE_RUNNING, SessionId: "brave-otter", Argv: "make"},
		{Id: "b2", State: pb.CommandState_COMMAND_STATE_SUCCEEDED, SessionId: "brave-otter", Argv: "make test"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := "a1            running     brave-otter       make\nb2            succeeded   brave-otter       make test\n"
	if got := out.String(); got != want {
		t.Errorf("ps of two commands =\n%q\nwant\n%q", got, want)
	}
}

// review ls names each review's implementer and reviewer model(s), and says
// so when a review has none yet (requested, or legacy) (board 7788).
func TestReviewLsShowsTheModel(t *testing.T) {
	t.Parallel()
	schema, err := apiSchema()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = apicmd.FormatPlain(&out, schema.Command("review ls").FormatTmpl, &pb.ListReviewsResponse{Reviews: []*pb.Review{
		{Id: 2, State: pb.ReviewState_REVIEW_STATE_REQUESTED, Title: "Add B"},
		{Id: 1, State: pb.ReviewState_REVIEW_STATE_DONE, Title: "Add A", ImplementerModel: "gemini-4-neon", Model: "claude-opus-5-5"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := "#2     requested     impl=-                   rev=-                         Add B\n#1     done          impl=gemini-4-neon       rev=claude-opus-5-5           Add A\n"
	if got := out.String(); got != want {
		t.Errorf("review ls =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatByHandCommandsAndDiagnostics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cmd    string
		state  pb.CommandState
		reason string
		want   string
	}{
		{"stop", pb.CommandState_COMMAND_STATE_CANCELLED, `stopped by laptop: "hung".`, "c1  cancelled  stopped by laptop: \"hung\".\n"},
		{"pause", pb.CommandState_COMMAND_STATE_PAUSED, `paused by session s1 on laptop: "check".`, "c1  paused  paused by session s1 on laptop: \"check\".\n"},
		{"resume", pb.CommandState_COMMAND_STATE_RUNNING, "", "c1  running\n"},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			var out bytes.Buffer
			err := writeOutput(&out, tc.cmd, nil, &pb.Command{Id: "c1", State: tc.state, Reason: tc.reason}, outputOpts{})
			if err != nil {
				t.Fatal(err)
			}
			if got := out.String(); got != tc.want {
				t.Errorf("%s plain = %q, want %q", tc.cmd, got, tc.want)
			}
		})
	}

	t.Run("diagnostics empty", func(t *testing.T) {
		var out bytes.Buffer
		if err := writeOutput(&out, "diagnostics", nil, &pb.GetCommandDiagnosticsResponse{}, outputOpts{}); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); got != "(no diagnostics)\n" {
			t.Errorf("empty diagnostics = %q, want (no diagnostics)\\n", got)
		}
	})

	t.Run("diagnostics plain, json, and jq", func(t *testing.T) {
		resp := &pb.GetCommandDiagnosticsResponse{
			HasMore:      true,
			NextAfterSeq: 1,
			Diagnostics: []*pb.CommandDiagnostics{
				{
					CommandId: "cmd-1",
					Intervention: &pb.CommandIntervention{
						Seq:              1,
						Kind:             pb.InterventionKind_INTERVENTION_KIND_PAUSE,
						By:               &pb.Stamp{At: 1700000000000, Session: "deft-emu", Host: "laptop"},
						Comment:          "check locks",
						Diagnosed:        true,
						DiagnosticsError: "perf unavailable",
					},
					Sample: &pb.ProcessSample{
						CommandId:  "cmd-1",
						Hostname:   "ubu1",
						Arch:       "amd64",
						Kernel:     "6.8.0",
						UnitName:   "hotbed-cmd-1.scope",
						StartedAt:  1700000000000,
						EndedAt:    1700000002000,
						DurationMs: 2000,
						Procs: []*pb.SampledProcess{
							{Pid: 42, Comm: "worker", State: "S", Cmdline: "worker --test"},
						},
					},
					Inspect: &pb.InspectCommandResponse{
						CommandId:   "cmd-1",
						CollectedAt: 1700000002000,
						UnitName:    "hotbed-cmd-1.scope",
						Procs: []*pb.ProcessInfo{
							{Pid: 42, Ppid: 1, State: "S", Comm: "worker", ThreadsCount: 2, RssBytes: 4 << 20, Wchan: "futex_wait"},
						},
						Kstacks: []*pb.ThreadKernelStack{
							{Pid: 42, Tid: 42, Comm: "worker", State: "S", Wchan: "futex_wait", Frames: []string{"futex_wait_queue+0x60"}},
						},
						Files: []*pb.OpenFile{
							{Pid: 42, Fd: 3, Kind: "socket", Mode: "rw", Target: "socket:[123]", SocketProto: "tcp", SocketState: "ESTABLISHED", LocalAddr: "127.0.0.1:4000", RemoteAddr: "127.0.0.1:5432"},
						},
						CgroupStats: &pb.CgroupStats{
							CpuUsageUsec:       50000,
							MemoryCurrentBytes: 8 << 20,
							PidsCurrent:        1,
							PidsPeak:           2,
						},
						Maps: []*pb.ProcessMemoryMap{
							{Pid: 42, Comm: "worker", RssBytes: 4 << 20, PssBytes: 3 << 20, TopRegions: []*pb.MemoryRegion{{Perms: "rw-p", SizeBytes: 4 << 20, RssBytes: 4 << 20, PssBytes: 3 << 20, Path: "[heap]"}}},
						},
						Limits: []*pb.ProcessLimits{
							{Pid: 42, Comm: "worker", Seccomp: "0", CapEff: "0000000000000000", Items: []*pb.ResourceLimit{{Name: "Max open files", Soft: "1024", Hard: "65536", Units: "files"}}},
						},
					},
				},
			},
		}

		var plain bytes.Buffer
		if err := writeOutput(&plain, "diagnostics", nil, resp, outputOpts{}); err != nil {
			t.Fatal(err)
		}
		got := plain.String()
		for _, want := range []string{
			"== 1: pause by session deft-emu on laptop (2023-11-14T22:13:20Z): check locks",
			"not all taken: perf unavailable",
			"Sampling command cmd-1 (hotbed-cmd-1.scope)",
			"=== Process 42: worker [S] ===",
			"=== Inspection (hotbed-cmd-1.scope) ===",
			"Processes (1):",
			"Kernel Stacks (1):",
			"futex_wait_queue+0x60",
			"Open Files (1):",
			"Cgroup Stats:",
			"Memory Maps (1):",
			"Limits (1):",
			"(more diagnostics available: hotbed diagnostics cmd-1 --after-seq 1)",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("diagnostics plain output missing %q:\n%s", want, got)
			}
		}

		var jsonOut bytes.Buffer
		if err := writeOutput(&jsonOut, "diagnostics", nil, resp, outputOpts{JSON: true}); err != nil {
			t.Fatal(err)
		}
		var env output
		if err := json.Unmarshal(jsonOut.Bytes(), &env); err != nil || !env.OK || env.Command != "diagnostics" {
			t.Fatalf("diagnostics --json envelope invalid: err=%v env=%+v", err, env)
		}
		if !strings.Contains(jsonOut.String(), `"hasMore": true`) || !strings.Contains(jsonOut.String(), `"nextAfterSeq": 1`) {
			t.Errorf("diagnostics --json missing pagination fields:\n%s", jsonOut.String())
		}

		var jqOut bytes.Buffer
		if err := writeOutput(&jqOut, "diagnostics", nil, resp, outputOpts{JQ: ".diagnostics[0].intervention.comment"}); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(jqOut.String()) != "check locks" {
			t.Errorf("diagnostics --jq = %q, want check locks", jqOut.String())
		}
	})
}

// A response whose name has a report written in Go, but which will not
// decode as this client's message of that name, is the client's schema out
// of step with the controller's: printing fails, saying so, rather than
// printing it some other way.
func TestReportFailsOnSchemaSkew(t *testing.T) {
	t.Parallel()
	fd, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name:    proto.String("skew.proto"),
		Package: proto.String("hotbed.v1"),
		Syntax:  proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("GetFreshenResponse"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name: proto.String("freshen"), JsonName: proto.String("freshen"), Number: proto.Int32(1),
				Type: descriptorpb.FieldDescriptorProto_TYPE_BYTES.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			}},
		}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	newer := dynamicpb.NewMessage(fd.Messages().Get(0))
	newer.Set(newer.Descriptor().Fields().Get(0), protoreflect.ValueOfBytes([]byte{0xff, 0xff}))
	var out bytes.Buffer
	err = writeOutput(&out, "freshen show", nil, newer, outputOpts{})
	if e, ok := errors.AsType[*api.Error](err); !ok || !strings.Contains(e.Message, "read the hotbed.v1.GetFreshenResponse response as this client's") || !strings.Contains(e.Suggestion, "hotbed upgrade") {
		t.Errorf("writeOutput of a skewed response = %v (printed %q), want it refused, suggesting an upgrade", err, out.String())
	}
}

// A claimed task names the session at work on it, so a reader can find that agent.
func TestFormatBoardTasksReportNamesClaimSession(t *testing.T) {
	t.Parallel()
	got := formatBoardTasksReport(&pb.ListBoardTasksResponse{
		Tasks: []*pb.BoardThreadSummary{
			{Message: &pb.BoardMessage{Id: 14537, Project: "cladefs", Text: "serve the extent device", Task: &pb.BoardTask{
				State: pb.BoardTaskState_BOARD_TASK_STATE_CLAIMED,
				Claim: &pb.BoardTaskClaimView{Actor: "user:ramon@echophase.com+amazing-phoenix", SessionId: "super-plover"},
			}}},
			{Message: &pb.BoardMessage{Id: 14538, Project: "cladefs", Text: "claimed outside a session", Task: &pb.BoardTask{
				State: pb.BoardTaskState_BOARD_TASK_STATE_CLAIMED,
				Claim: &pb.BoardTaskClaimView{Actor: "user:ramon@echophase.com"},
			}}},
		},
		Cursor: 7,
	})
	want := "#14537   claimed    cladefs         serve the extent device  claimed-by=user:ramon@echophase.com+amazing-phoenix  session=super-plover\n" +
		"#14538   claimed    cladefs         claimed outside a session  claimed-by=user:ramon@echophase.com\n" +
		"cursor=7\n"
	if got != want {
		t.Fatalf("formatBoardTasksReport:\n got %q\nwant %q", got, want)
	}
}

func TestFormatCIReportsHumanReadable(t *testing.T) {
	t.Parallel()
	if got := formatCIRunListReport(&pb.ListCIRunsResponse{}); got != "(no CI runs)\n" {
		t.Fatalf("empty ci ls = %q, want (no CI runs)", got)
	}

	var listOut bytes.Buffer
	listResp := &pb.ListCIRunsResponse{
		Runs: []*pb.CIRun{
			{Id: "ci-1", WorkflowName: "CI", Project: "cladefs", Status: "completed", Conclusion: "success", DurationMs: 202058, GithubPrNumber: 289, Sha: "403342c6d6", JobsTotal: 10, JobsCompleted: 10, JobsReused: 3, JobsSkipped: 1},
			{Id: "ci-2", WorkflowName: "build", Project: "hotbed", Status: "completed", Conclusion: "success", DurationMs: 652, JobsTotal: 2, JobsCompleted: 2},
			{Id: "ci-3", WorkflowName: "nightly", Project: "cladefs", Status: "completed", Conclusion: "failure", DurationMs: 4217892, JobsTotal: 4, JobsCompleted: 4, JobsFailed: 1},
		},
	}
	if err := writeOutput(&listOut, "ci ls", nil, listResp, outputOpts{}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"3m22s", "#289", "403342c", "3 reused", "1 skipped", "652ms", "1h10m17s", "1 failed"} {
		if !strings.Contains(listOut.String(), want) {
			t.Errorf("ci ls output missing %q:\n%s", want, listOut.String())
		}
	}
	if strings.Contains(listOut.String(), "202058ms") || strings.Contains(listOut.String(), "4217892ms") {
		t.Errorf("ci ls should format long durations human-readably, got:\n%s", listOut.String())
	}

	var showOut bytes.Buffer
	detailResp := &pb.CIRunDetail{
		Run: &pb.CIRun{
			Id: "ci-1", WorkflowName: "CI", Project: "cladefs", Status: "completed", Conclusion: "success",
			DurationMs: 202058, Event: "pull_request", GithubPrNumber: 289, Ref: "refs/heads/main", Sha: "403342c6d6abcdef", Actor: "ramon",
		},
		Perf: &pb.CIPerfSummary{WallClockMs: 202058, TotalJobWorkMs: 540000, ParallelismRatio: 2.7},
		Jobs: []*pb.CIJob{
			{Id: "ci-1/test", JobKey: "test", Name: "test (madsim)", Layer: 1, Status: "completed", Conclusion: "success", DurationMs: 185400, Attempt: 2, CommandId: "cmd-2"},
			{Id: "ci-1/changes", JobKey: "changes", Name: "changes", Layer: 0, Status: "completed", Conclusion: "success", DurationMs: 16225, Outputs: map[string]string{"linux": `[{"giant":"json"}]`}},
			{Id: "ci-1/lint", JobKey: "lint", Name: "lint", Layer: 1, Status: "completed", Conclusion: "skipped", SkipReason: "already green on GitHub"},
		},
		Annotations: []*pb.CIAnnotation{{Level: "error", File: "src/lib.rs", Line: 42, Message: "unused import"}},
		Blobs:       []*pb.CIBlob{{Kind: "log", JobId: "ci-1/changes"}},
	}
	if err := writeOutput(&showOut, "ci show", nil, detailResp, outputOpts{}); err != nil {
		t.Fatal(err)
	}
	out := showOut.String()
	for _, want := range []string{
		"ci-1  CI  [cladefs]  completed (success)  3m22s",
		"pr=#289", "sha=403342c6d6", "wall=3m22s", "parallel=2.7x",
		"Jobs (3):", "ci-1/changes", "16.2s", "ci-1/test", "3m05s", "attempt=2", "skip=already green on GitHub",
		"Annotations (1):", "[error] src/lib.rs:42: unused import",
		"Blobs: 1 archived",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("ci show output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `[{"giant":"json"}]`) {
		t.Errorf("ci show plain-text report should not dump raw job outputs JSON:\n%s", out)
	}
	if strings.Index(out, "ci-1/changes") > strings.Index(out, "ci-1/test") {
		t.Errorf("ci show should order jobs by layer (changes before test):\n%s", out)
	}

	manyAnns := make([]*pb.CIAnnotation, 65)
	for i := range manyAnns {
		manyAnns[i] = &pb.CIAnnotation{Level: "error", Message: fmt.Sprintf("err %d", i)}
	}
	bigOut := formatCIRunDetailReport(&pb.CIRunDetail{
		Run:         detailResp.Run,
		Annotations: manyAnns,
	})
	if !strings.Contains(bigOut, "Annotations (65):") || !strings.Contains(bigOut, "... and 15 more annotations (use --json to inspect all)") {
		t.Errorf("ci show should cap terminal annotations output, got:\n%s", bigOut)
	}
	if strings.Contains(bigOut, "err 55") {
		t.Errorf("ci show printed annotation past terminal cap:\n%s", bigOut)
	}
}

func TestOutputQueryWarningFormat(t *testing.T) {
	t.Parallel()
	schema, err := apiSchema()
	if err != nil {
		t.Fatal(err)
	}
	outCmd := schema.Command("output")
	if outCmd == nil || outCmd.FormatTmpl == nil {
		t.Fatal("output command missing FormatTmpl")
	}
	res := &pb.OutputQuery{
		CommandId:  "cmd-1",
		State:      pb.CommandState_COMMAND_STATE_RUNNING,
		TotalLines: 1,
		Lines:      []*pb.OutputLine{{Number: 1, Text: "running"}},
		Warning:    "warning: guest kernel hung task cladefsd:37653 blocked >120s in kvm_async_pf_task_wait_schedule",
	}
	var plain bytes.Buffer
	if err := apicmd.FormatPlain(&plain, outCmd.FormatTmpl, res); err != nil {
		t.Fatal(err)
	}
	wantLine := "[" + res.Warning + "]"
	if !strings.Contains(plain.String(), wantLine) {
		t.Errorf("plain output format missing %q:\n%s", wantLine, plain.String())
	}
	ts := formatOutputQueryWithTimestamps(res, time.Unix(1_700_000_000, 0))
	if !strings.Contains(ts, wantLine) {
		t.Errorf("timestamped output format missing %q:\n%s", wantLine, ts)
	}
}

func TestEmptyListFormatMessages(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		data any
		want string
	}{
		{"session ls", &pb.ListSessionsResponse{}, "(no sessions)\n"},
		{"session search", &pb.SearchSessionsResponse{}, "(no matching sessions)\n"},
		{"step ls", &pb.ListStepsResponse{}, "(no setup steps)\n"},
		{"workspace snapshots", &pb.ListWorkspaceSnapshotsResponse{}, "(no snapshots)\n"},
		{"workspace captures", &pb.ListWorkspaceCapturesResponse{}, "(no captures)\n"},
	}
	for _, tc := range cases {
		var out bytes.Buffer
		if err := writeOutput(&out, tc.name, nil, tc.data, outputOpts{}); err != nil {
			t.Fatalf("%s: writeOutput: %v", tc.name, err)
		}
		if got := out.String(); got != tc.want {
			t.Errorf("%s empty output = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestScheduleAndEnumStateFormats(t *testing.T) {
	t.Parallel()
	schema, err := apiSchema()
	if err != nil {
		t.Fatal(err)
	}
	nextAt := int64(1798270200000)
	startedAt := int64(1798183814901)
	sched := &pb.ScheduledCommand{
		Name:    "perf-nightly",
		Project: "cladefs",
		Repo:    "cladefs",
		Arch:    "amd64",
		Cron:    "CRON_TZ=UTC 30 7 * * *",
		NextAt:  &nextAt,
		Command: &pb.RunCommandRequest{
			Args:        []string{"python3", "scripts/perf_nightly.py", "run"},
			Description: "Nightly perf",
			Bench:       true,
		},
		Runs: []*pb.ScheduledRun{
			{
				Id:        33,
				Schedule:  "perf-nightly",
				StartedAt: startedAt,
				Outcome:   pb.RunOutcome_RUN_OUTCOME_NOT_STARTED,
				SessionId: "perf-nightly-20261225-0730",
				Reason:    "no node available",
			},
		},
	}

	var lsOut bytes.Buffer
	if err := apicmd.FormatPlain(&lsOut, schema.Command("schedule ls").FormatTmpl, &pb.ListSchedulesResponse{
		Schedules: []*pb.ScheduledCommand{sched},
	}); err != nil {
		t.Fatalf("schedule ls format: %v", err)
	}
	if !strings.Contains(lsOut.String(), "last=not-started") {
		t.Errorf("schedule ls output = %q, want last=not-started", lsOut.String())
	}
	if strings.Contains(lsOut.String(), "RUN_OUTCOME_") {
		t.Errorf("schedule ls output leaked raw enum: %q", lsOut.String())
	}

	var showOut bytes.Buffer
	if err := apicmd.FormatPlain(&showOut, schema.Command("schedule show").FormatTmpl, sched); err != nil {
		t.Fatalf("schedule show format: %v", err)
	}
	for _, want := range []string{
		"perf-nightly  [cladefs]  CRON_TZ=UTC 30 7 * * *",
		"repo     cladefs  arch=amd64",
		"command  Nightly perf · python3 scripts/perf_nightly.py run  (bench)",
		"runs (1):",
		"#33    not-started",
		"session=perf-nightly-20261225-0730",
		"no node available",
	} {
		if !strings.Contains(showOut.String(), want) {
			t.Errorf("schedule show missing %q:\n%s", want, showOut.String())
		}
	}
	if strings.Contains(showOut.String(), "RUN_OUTCOME_") {
		t.Errorf("schedule show leaked raw enum:\n%s", showOut.String())
	}

	var runOut bytes.Buffer
	if err := apicmd.FormatPlain(&runOut, schema.Command("schedule run").FormatTmpl, sched.Runs[0]); err != nil {
		t.Fatalf("schedule run format: %v", err)
	}
	if !strings.Contains(runOut.String(), "#33  perf-nightly  not-started  session=perf-nightly-20261225-0730") {
		t.Errorf("schedule run output = %q", runOut.String())
	}

	var submitOut bytes.Buffer
	if err := apicmd.FormatPlain(&submitOut, schema.Command("review submit").FormatTmpl, &pb.ReviewBatch{
		Id:       7,
		ReviewId: 42,
		Verdict:  pb.ReviewVerdict_REVIEW_VERDICT_REQUEST_CHANGES,
	}); err != nil {
		t.Fatalf("review submit format: %v", err)
	}
	if !strings.Contains(submitOut.String(), "verdict=request-changes") {
		t.Errorf("review submit output = %q, want verdict=request-changes", submitOut.String())
	}

	var watchOut bytes.Buffer
	if err := apicmd.FormatPlain(&watchOut, schema.Command("on-failure show").FormatTmpl, &pb.FailureWatch{
		Name:     "cladefs-hunt",
		Job:      &pb.FailureWatch_Workflow{Workflow: "hunt"},
		Project:  "cladefs",
		Events:   []string{"schedule"},
		Host:     "Ramons-MacBook-Pro.local",
		Dir:      "/Users/ramon/src/fxdax",
		Base:     "origin/main",
		Provider: "antigravity",
		Model:    "gemini-4-neon",
		Launches: []*pb.ThreadLaunch{
			{
				Id:        12,
				State:     pb.ThreadLaunchState_THREAD_LAUNCH_STATE_STARTED,
				CreatedAt: startedAt,
				Failure:   &pb.JobFailure{RunId: "ci-d4563cf4"},
				ThreadUrl: "https://t3.example/threads/abc",
			},
		},
	}); err != nil {
		t.Fatalf("on-failure show format: %v", err)
	}
	for _, want := range []string{
		"cladefs-hunt  workflow cladefs/hunt  active",
		"project  cladefs  events=schedule",
		"target   Ramons-MacBook-Pro.local:/Users/ramon/src/fxdax  base=origin/main",
		"model    antigravity/gemini-4-neon",
		"launches (1):",
		"#12    started",
		"ci-d4563cf4",
		"https://t3.example/threads/abc",
	} {
		if !strings.Contains(watchOut.String(), want) {
			t.Errorf("on-failure show missing %q:\n%s", want, watchOut.String())
		}
	}
	if strings.Contains(watchOut.String(), "THREAD_LAUNCH_STATE_") {
		t.Errorf("on-failure show leaked raw enum:\n%s", watchOut.String())
	}
}
