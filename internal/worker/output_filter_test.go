package worker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const filterLog = "ok a\nFAIL x\nok b\nFAIL y\n"

func withFilter(f *pb.OutputFilter) func(*pb.RunCommandRequest) {
	return func(r *pb.RunCommandRequest) { r.Filter = f }
}

// A run's filter is how its output reads by default; unfiltered reads all
// of it, and a query's own filter replaces the run's.
func TestQueryOutputReadsTheRunsFilter(t *testing.T) {
	t.Parallel()
	run := &pb.OutputFilter{Grep: []string{"FAIL"}, Tail: 1}
	e := jobEngine(t, "c-f", filterLog, withFilter(run))
	cmd, _ := e.Command("c-f")
	if !proto.Equal(cmd.Filter, run) {
		t.Fatalf("the command keeps filter %v, want %v", cmd.Filter, run)
	}
	for _, tc := range []struct {
		name   string
		req    *pb.QueryOutputRequest
		want   string
		filter *pb.OutputFilter
	}{
		{"the run's", &pb.QueryOutputRequest{}, ":FAIL y", run},
		{"unfiltered", &pb.QueryOutputRequest{Unfiltered: true}, " ok a| FAIL x| ok b| FAIL y", nil},
		{"its own", &pb.QueryOutputRequest{Grep: []string{"ok"}}, ":ok a|:ok b", &pb.OutputFilter{Grep: []string{"ok"}}},
		{"its own exclude", &pb.QueryOutputRequest{Exclude: []string{"FAIL"}}, " ok a| ok b", &pb.OutputFilter{Exclude: []string{"FAIL"}}},
		{"unfiltered with its own", &pb.QueryOutputRequest{Unfiltered: true, Head: 1}, " ok a", &pb.OutputFilter{Head: 1}},
		{"raw: as written, all of it", &pb.QueryOutputRequest{Raw: true}, " ok a| FAIL x| ok b| FAIL y", nil},
		{"raw with its own", &pb.QueryOutputRequest{Raw: true, Grep: []string{"x$"}}, ":FAIL x", &pb.OutputFilter{Grep: []string{"x$"}}},
		{"ignore-case widens the run's", &pb.QueryOutputRequest{IgnoreCase: true}, ":FAIL y", &pb.OutputFilter{Grep: []string{"FAIL"}, Tail: 1, IgnoreCase: true}},
		{"a range within the run's", &pb.QueryOutputRequest{To: 3}, ":FAIL x", run},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Id = "c-f"
			q, err := e.QueryOutput(t.Context(), tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(texts(q), "|"); got != tc.want {
				t.Errorf("lines %q, want %q", got, tc.want)
			}
			if !proto.Equal(q.Filter, tc.filter) {
				t.Errorf("filter %v, want %v", q.Filter, tc.filter)
			}
			if !proto.Equal(q.RunFilter, run) {
				t.Errorf("run filter %v, want %v", q.RunFilter, run)
			}
		})
	}
}

// A filter that leaves no line says so, rather than look like an output
// with nothing in it; nothing new after a line read is no such miss.
func TestQueryOutputSaysAFilterMatchedNone(t *testing.T) {
	t.Parallel()
	e := jobEngine(t, "c-none", filterLog, withFilter(&pb.OutputFilter{Grep: []string{"test result"}}))
	q, err := e.QueryOutput(t.Context(), &pb.QueryOutputRequest{Id: "c-none"})
	if err != nil {
		t.Fatal(err)
	}
	want := "the filter --grep 'test result' matched none of its 4 lines: --unfiltered reads them all"
	if len(q.Lines) != 0 || q.GetMatches() != 0 || !strings.HasPrefix(q.Omitted, want) {
		t.Errorf("lines %q, omitted %q; want none, and %q", texts(q), q.Omitted, want)
	}
	q, err = e.QueryOutput(t.Context(), &pb.QueryOutputRequest{Id: "c-none", From: 2, To: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q.Omitted, "matched none of the 2 lines in range (4 in all)") {
		t.Errorf("in a range: omitted %q", q.Omitted)
	}
	q, err = e.QueryOutput(t.Context(), &pb.QueryOutputRequest{Id: "c-none", After: 4})
	if err != nil {
		t.Fatal(err)
	}
	if q.Omitted != "" {
		t.Errorf("nothing after the last line read: omitted %q, want nothing", q.Omitted)
	}
	// The same for a query's own filter.
	q, err = e.QueryOutput(t.Context(), &pb.QueryOutputRequest{Id: "c-none", Unfiltered: true, Grep: []string{"nope"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(q.Omitted, "the filter --grep 'nope' matched none of its 4 lines") {
		t.Errorf("its own filter: omitted %q", q.Omitted)
	}
}

// RunCommand refuses a filter a query could not apply, before the command
// is queued; a filter of nothing is kept as none.
func TestRunCommandChecksItsFilter(t *testing.T) {
	t.Parallel()
	e := jobEngine(t, "c-ok", "")
	for _, f := range []*pb.OutputFilter{
		{Grep: []string{"("}},
		{Exclude: []string{""}},
		{Head: 1, Tail: 1},
	} {
		_, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "c-bad", WorkspaceId: "w", Args: []string{"true"}, Filter: f})
		if api.CodeOf(err) != api.CodeInvalidArgs {
			t.Errorf("filter %v: %v, want INVALID_ARGS", f, err)
		}
	}
	if _, ok := e.Command("c-bad"); ok {
		t.Error("a command with a bad filter was queued")
	}
	cmd, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "c-none", WorkspaceId: "w", Args: []string{"true"}, Filter: &pb.OutputFilter{IgnoreCase: true}})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Filter != nil {
		t.Errorf("a filter of nothing kept as %v", cmd.Filter)
	}
}

// A run's filter is recorded beside its log as it starts, so its output
// still reads filtered once the engine forgets the ended command.
func TestRunFilterOutlivesTheCommand(t *testing.T) {
	t.Parallel()
	run := &pb.OutputFilter{Grep: []string{"FAIL"}, Exclude: []string{"y$"}}
	e := jobEngine(t, "c-rec", filterLog, withFilter(run))
	path, err := e.logPath("c-rec")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := cmdlog.ReadFilter(path); err != nil || !proto.Equal(got, run) {
		t.Fatalf("recorded filter %v (%v), want %v", got, err, run)
	}

	// Forgotten: only the log and its sidecars are left.
	e2, _ := outputEngine(t, cmdlog.Limit{})
	path2 := filepath.Join(e2.logsDir(), "c-gone.log")
	if err := os.WriteFile(path2, []byte(filterLog), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdlog.WriteFilter(path2, run); err != nil {
		t.Fatal(err)
	}
	q, err := e2.QueryOutput(t.Context(), &pb.QueryOutputRequest{Id: "c-gone"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(texts(q), "|"); got != ":FAIL x" || !proto.Equal(q.RunFilter, run) {
		t.Errorf("forgotten command's output: %q (run filter %v), want :FAIL x by %v", got, q.RunFilter, run)
	}
	if err := cmdlog.Remove(path2); err != nil {
		t.Fatal(err)
	}
	if got, _ := cmdlog.ReadFilter(path2); got != nil {
		t.Errorf("filter after Remove: %v", got)
	}
}

// A run's end, as history keeps it, carries its filter: the cockpit reads
// an ended command's filter from there.
func TestFinishedCommandCarriesTheFilter(t *testing.T) {
	t.Parallel()
	run := &pb.OutputFilter{Grep: []string{"FAIL"}}
	e := jobEngine(t, "c-end", filterLog, withFilter(run))
	if _, err := e.Stop(t.Context(), "c-end", "done"); err != nil {
		t.Fatal(err)
	}
	eventuallyTrue(t, "the command to end", func() bool {
		c, ok := e.Command("c-end")
		return ok && !api.Live(c.State)
	})
	events, err := e.Events(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var finished *pb.FinishedCommand
	for _, ev := range events {
		if c := ev.GetCommand(); c != nil && c.Command.Id == "c-end" && c.Finished != nil {
			finished = c.Finished
		}
	}
	if finished == nil || !proto.Equal(finished.Filter, run) {
		t.Errorf("finished %v, want its filter %v", finished, run)
	}
}

// A command whose filter cannot be recorded beside its log does not start:
// once the engine forgot it, its output would read unfiltered.
func TestCommandWhoseFilterCannotBeRecordedFails(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	units, store := &fake.Units{}, &fake.Store{Root: t.TempDir()}
	e := newInterventionEngine(t, t.TempDir(), store, units, nil, &now)
	path, err := e.logPath("c-norec")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path+".filter", 0o755); err != nil { // no file can be written there
		t.Fatal(err)
	}
	startTestCommand(t, e, "c-norec", withFilter(&pb.OutputFilter{Grep: []string{"FAIL"}}))
	eventuallyTrue(t, "the command to fail", func() bool {
		c, ok := e.Command("c-norec")
		return ok && !api.Live(c.State)
	})
	c, _ := e.Command("c-norec")
	if c.State != failed || !strings.Contains(c.Reason, "record its output filter") {
		t.Errorf("command %v: %q, want failed for its filter", c.State, c.Reason)
	}
}

func TestWorkerAdvertisesOutputFilters(t *testing.T) {
	t.Parallel()
	e := jobEngine(t, "c-cap", "")
	if !slices.Contains(e.resources.Capabilities, CapOutputFilter) {
		t.Errorf("capabilities %q lack %q: the controller would refuse every filter", e.resources.Capabilities, CapOutputFilter)
	}
}
