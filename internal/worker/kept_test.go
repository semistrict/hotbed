package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/kept"
	"github.com/semistrict/hotbed/internal/runtime"
	"github.com/semistrict/hotbed/internal/unit"
)

// keeper sends what hotbed-keep would, from inside command id of e.
type keeper struct {
	t   *testing.T
	url string
}

func keeperOf(t *testing.T, e *Engine, id string) keeper {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	// Not a guest's address: in a test that runs in a guest, that is of the
	// worker outside it.
	return keeper{t, e.progress.HostURL(e.commands[id].rec.ProgressToken) + kept.Path}
}

// send posts body, and returns the answer, whatever it is.
func (k keeper) send(path, body string) (status int, answer string) {
	k.t.Helper()
	resp, err := http.Post(k.url+path, "text/plain", strings.NewReader(body))
	if err != nil {
		k.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		k.t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func (k keeper) post(path, body string) string {
	k.t.Helper()
	status, answer := k.send(path, body)
	if status >= 300 {
		k.t.Fatalf("POST %s: %d %s", path, status, answer)
	}
	return answer
}

func (k keeper) start(command string) int32 {
	k.t.Helper()
	return k.startAs(cmdprogress.NewToken(), command)
}

// startAs is start by a hotbed-keep that calls itself id.
func (k keeper) startAs(id, command string) int32 {
	k.t.Helper()
	var ans struct{ Number int32 }
	if err := json.Unmarshal([]byte(k.post("?id="+id, command)), &ans); err != nil {
		k.t.Fatal(err)
	}
	return ans.Number
}

func (k keeper) wrote(n int32, off int, out string) {
	k.t.Helper()
	k.post(fmt.Sprintf("/%d?offset=%d", n, off), out)
}

func (k keeper) exited(n int32, code int) {
	k.t.Helper()
	k.post(fmt.Sprintf("/%d/end?exit=%d", n, code), "")
}

func queryKept(t *testing.T, e *Engine, req *pb.QueryOutputRequest) *pb.OutputQuery {
	t.Helper()
	q, err := e.QueryOutput(t.Context(), req)
	if err != nil {
		t.Fatalf("query %v: %v", req, err)
	}
	return q
}

// The loss this is all for: one run of three commands, each through a filter
// of its own. The middle one fails, its filter lets a line of it through that
// does not say why, and nothing else has the rest. The run reads as its
// script made it, and what each command wrote is still there, whole.
func TestEachCommandOfARunIsKeptWhateverItsFilter(t *testing.T) {
	t.Parallel()
	ctx, dir := t.Context(), t.TempDir()
	store := &fake.Store{Root: filepath.Join(dir, "store")}
	e, err := NewEngine(ctx, EngineConfig{
		Dir: dir, Host: "test-mac", NodeID: "node-mac", EnableNativeHost: true,
		System: fake.NewSystem(), Store: store, Units: &fake.Units{}, BaseImage: fake.BaseImage(store),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if _, err := e.CreateWorkspace(ctx, &pb.CreateWorkspaceRequest{
		Id: "ws", SessionId: "s", Agent: "a", Repo: "app", Runtime: runtime.KindHost,
		Project: &pb.HostedProject{Name: "app", Repos: []*pb.Repo{{Id: "app", Url: "https://example.com/app.git"}}},
	}); err != nil {
		t.Fatal(err)
	}
	cmd, err := e.Exec(ctx, &pb.RunCommandRequest{WorkspaceId: "ws", Repo: "app", Tty: pb.TtyMode_TTY_MODE_OFF, Args: []string{"bash", "-c", `
		set -o pipefail
		hotbed-keep sh -c 'echo making; echo made' 2>&1 | grep made
		hotbed-keep sh -c 'echo "round 1"; echo "flush lost 3 pages" >&2; echo "log removed"; exit 3' 2>&1 | grep round
		status=$?
		seq 5 2>&1 | hotbed-keep | tail -1
		exit $status`}})
	if err != nil {
		t.Fatal(err)
	}
	eventuallyTrue(t, "the run to end", func() bool {
		e.step(ctx)
		c, ok := e.Command(cmd.Id)
		return ok && !api.Live(c.State)
	})

	got, _ := e.Command(cmd.Id)
	if got.State != failed || got.GetExitCode() != 3 {
		t.Errorf("the run ended %v, exit %d; want it failed with its middle command's 3", got.State, got.GetExitCode())
	}
	if got.Kept.GetCount() != 3 || got.Kept.GetFailed() != 1 || len(got.Kept.GetCommands()) != 1 ||
		got.Kept.Commands[0].Number != 2 || got.Kept.Commands[0].GetExitCode() != 3 || !strings.HasPrefix(got.Kept.Commands[0].Command, "sh -c") {
		t.Fatalf("the run says it kept %v, want 3 commands, and that number 2 failed", got.Kept)
	}
	if out := texts(queryKept(t, e, &pb.QueryOutputRequest{Id: cmd.Id})); !slices.Equal(out, []string{" made", " round 1", " 5"}) {
		t.Errorf("the run's own output is %q, want what its filters let through", out)
	}
	for which, want := range map[string]struct {
		lines []string
		of    *pb.KeptCommand
	}{
		"1": {[]string{" making", " made"}, &pb.KeptCommand{Number: 1, Command: "sh -c 'echo making; echo made'", ExitCode: new(int32), Ended: true}},
		"2": {[]string{" round 1", " flush lost 3 pages", " log removed"}, got.Kept.GetCommands()[0]},
		"3": {[]string{" 1", " 2", " 3", " 4", " 5"}, &pb.KeptCommand{Number: 3, Command: "(a pipe)", Ended: true}},
	} {
		q := queryKept(t, e, &pb.QueryOutputRequest{Id: cmd.Id, Kept: which})
		if out := texts(q); !slices.Equal(out, want.lines) {
			t.Errorf("--kept %s reads %q, want %q", which, out, want.lines)
		}
		if !proto.Equal(q.KeptCommand, want.of) {
			t.Errorf("--kept %s says its command is %v, want %v", which, q.KeptCommand, want.of)
		}
	}
	q := queryKept(t, e, &pb.QueryOutputRequest{Id: cmd.Id, Kept: "all", Grep: []string{`^2[|=]`}})
	if out := texts(q); !slices.Equal(out, []string{":2| round 1", ":2| flush lost 3 pages", ":2| log removed", ":2= exited 3"}) {
		t.Errorf("--kept all --grep reads %q", out)
	}

	evs, err := e.db.events(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(evs, func(ev *pb.Event) bool {
		f := ev.GetCommand().GetFinished()
		return f.GetId() == cmd.Id && proto.Equal(f.Kept, got.Kept)
	}) {
		t.Errorf("no event has the ended run with what it kept, %v", got.Kept)
	}
}

// A query of what was not kept says so, and what to do instead; one that
// cannot be asked is refused.
func TestKeptQueryRefusals(t *testing.T) {
	t.Parallel()
	e := jobEngine(t, "c-k", "own\n")
	refused := func(what string, req *pb.QueryOutputRequest, code api.Code, want string) {
		t.Helper()
		req.Id = "c-k"
		if _, err := e.QueryOutput(t.Context(), req); api.CodeOf(err) != code || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s saying %q", what, err, code, want)
		}
	}
	refused("nothing kept", &pb.QueryOutputRequest{Kept: "all"}, api.CodeNotFound, "kept no output of the commands inside it")
	refused("nothing kept, by number", &pb.QueryOutputRequest{Kept: "1"}, api.CodeNotFound, "kept no output of the commands inside it")
	k := keeperOf(t, e, "c-k")
	k.wrote(k.start("make"), 0, "cc a.c\n")
	refused("no such number", &pb.QueryOutputRequest{Kept: "2"}, api.CodeNotFound, "kept the output of 1 commands: there is no number 2")
	for _, bad := range []string{"0", "-1", "+1", "one", "1.5", "99999999999"} {
		refused("--kept "+bad, &pb.QueryOutputRequest{Kept: bad}, api.CodeInvalidArgs, "want \"all\", or a kept command's number")
	}
	refused("since the sync", &pb.QueryOutputRequest{Kept: "1", SinceSync: true}, api.CodeInvalidArgs, "--since-sync is of the run's own output")
}

// What a running command keeps can be read, and waited on, as it comes: the
// run's own filter and output have no part in it.
func TestKeptOutputCanBeWaitedOn(t *testing.T) {
	t.Parallel()
	e := jobEngine(t, "c-w", "listening\n", withFilter(&pb.OutputFilter{Grep: []string{"nothing"}}))
	k := keeperOf(t, e, "c-w")
	n := k.start("serve")
	k.start("other")
	k.wrote(2, 0, "listening on 1\n")
	ans := make(chan *pb.OutputQuery, 1)
	go func() {
		q, err := e.QueryOutput(t.Context(), &pb.QueryOutputRequest{Id: "c-w", Kept: "1", Until: "listening", TimeoutSeconds: 60})
		if err != nil {
			t.Error(err)
		}
		ans <- q
	}()
	k.wrote(n, 0, "starting\nlisten")
	k.wrote(2, 15, "listening on 2\n")
	select {
	case q := <-ans:
		t.Fatalf("the wait ended before its line came: %v", q)
	case <-time.After(300 * time.Millisecond):
	}
	k.wrote(n, 15, "ing on 8080\n")
	q := <-ans
	if q.GetWaited() != "matched" || !slices.Contains(texts(q), ":listening on 8080") {
		t.Errorf("waited %q for %q, want the kept command's own line matched", q.GetWaited(), texts(q))
	}
	if q.State != running || q.KeptCommand.GetCommand() != "serve" || q.Kept.GetCount() != 2 {
		t.Errorf("the answer is of %v's %v, of %v kept", q.State, q.KeptCommand, q.Kept)
	}
}

// A worker that restarts goes on with what its commands keep, though it
// restarts too soon after to have saved each step as it came.
func TestKeptOutputGoesOnAcrossAWorkerRestart(t *testing.T) {
	t.Parallel()
	dir, now := t.TempDir(), time.Unix(1795300000, 0)
	units, store := &fake.Units{}, &fake.Store{Root: t.TempDir()}
	open := func() *Engine { return newInterventionEngine(t, dir, store, units, nil, &now) }
	e1 := open()
	startTestCommand(t, e1, "c-r")
	k := keeperOf(t, e1, "c-r")
	k.exited(k.start("false"), 1)
	n := k.startAs("its-id", "make test")
	k.wrote(n, 0, "ok 1\nok ")
	if err := e1.Close(); err != nil {
		t.Fatal(err)
	}

	e2 := open()
	c, ok := e2.Command("c-r")
	if !ok || c.Kept.GetCount() != 2 || c.Kept.GetFailed() != 1 {
		t.Fatalf("after the restart the run says it kept %v, want 2 commands, 1 failed", c.GetKept())
	}
	// What the first took, but could not say so of, comes again.
	k = keeperOf(t, e2, "c-r")
	if again := k.startAs("its-id", "make test"); again != n {
		t.Errorf("sent again, the start of command %d makes it number %d", n, again)
	}
	k.wrote(n, 5, "ok ")
	k.wrote(n, 8, "2\n")
	k.exited(n, 2)
	k.exited(n, 2)
	k.exited(1, 1)
	if third := k.start("make lint"); third != 3 {
		t.Errorf("the next kept command is number %d, want 3", third)
	}
	q := queryKept(t, e2, &pb.QueryOutputRequest{Id: "c-r", Kept: "2"})
	if out := texts(q); q.KeptCommand.GetExitCode() != 2 || !slices.Equal(out, []string{" ok 1", " ok 2"}) {
		t.Errorf("the command kept across the restart reads %q (%v)", out, q.KeptCommand)
	}
	if c, _ := e2.Command("c-r"); c.Kept.GetFailed() != 2 || c.Kept.GetUnended() != 1 {
		t.Errorf("the run says it kept %v, want 2 failed, and the last to end yet", c.Kept)
	}
}

// Nor does one that dies forget what it told hotbed-keep: how many commands it
// had numbered, which had ended, and how, whatever it was still to save.
func TestKeptOutputGoesOnAfterAWorkerDies(t *testing.T) {
	t.Parallel()
	dir, now := t.TempDir(), time.Unix(1795300000, 0)
	units, store := &fake.Units{}, &fake.Store{Root: t.TempDir()}
	e1 := newInterventionEngine(t, dir, store, units, nil, &now)
	startTestCommand(t, e1, "c-d")
	k := keeperOf(t, e1, "c-d")
	k.exited(k.start("false"), 1)
	k.exited(k.start("true"), 0)
	n := k.start("make test")
	k.start("make lint")
	k.wrote(n, 0, strings.Repeat("ok\n", 200<<10)) // so the log's end does not name the others
	k.wrote(n, 600<<10, "cut sh")

	e2 := newInterventionEngine(t, asIfDied(t, dir), store, units, nil, &now)
	c, ok := e2.Command("c-d")
	if !ok || c.Kept.GetCount() != 4 || c.Kept.GetFailed() != 1 || c.Kept.GetUnended() != 2 {
		t.Fatalf("after the crash the run says it kept %v, want 4 commands, 1 failed, 2 running", c.GetKept())
	}
	var named []int32
	for _, kc := range c.Kept.Commands {
		named = append(named, kc.Number)
	}
	if !slices.Equal(named, []int32{1, 3, 4}) {
		t.Errorf("after the crash it names %v, want 1, which failed, and 3 and 4, which run", named)
	}
	k = keeperOf(t, e2, "c-d")
	k.wrote(n, 600<<10+6, "ort\n")
	if next := k.start("make docs"); next != 5 {
		t.Errorf("the next kept command is number %d, want 5", next)
	}
	q := queryKept(t, e2, &pb.QueryOutputRequest{Id: "c-d", Kept: "3", Tail: 1})
	if out := texts(q); !slices.Equal(out, []string{" cut short"}) {
		t.Errorf("the command kept across the crash ends %q", out)
	}
}

// hotbed-keep hears that its command has started, or ended, only once the
// run's record says so, whatever becomes of this worker then: one that cannot
// save it is asked again, and counts it once.
func TestKeptIsOnRecordBeforeItIsAnswered(t *testing.T) {
	t.Parallel()
	e := jobEngine(t, "c-f", "")
	k := keeperOf(t, e, "c-f")
	k.exited(k.start("false"), 1)
	onRecord := func() *pb.KeptOutput {
		t.Helper()
		var rec pb.CommandRecord
		if err := e.db.all("command", func() proto.Message { return &pb.CommandRecord{} }, func(m proto.Message) {
			proto.Merge(&rec, m)
		}); err != nil {
			t.Fatal(err)
		}
		return rec.Command.GetKept()
	}
	refused := func(what, path, body string) {
		t.Helper()
		before, _ := e.Command("c-f")
		if _, err := e.db.sql.Exec(`PRAGMA query_only = ON`); err != nil {
			t.Fatal(err)
		}
		status, answer := k.send(path, body)
		if _, err := e.db.sql.Exec(`PRAGMA query_only = OFF`); err != nil {
			t.Fatal(err)
		}
		if status != http.StatusServiceUnavailable {
			t.Errorf("%s, with nowhere to save it: %d %s; want it told to come again", what, status, answer)
		}
		if after, _ := e.Command("c-f"); !proto.Equal(after.Kept, before.Kept) {
			t.Errorf("%s, not saved, leaves the run saying it kept %v, not %v", what, after.Kept, before.Kept)
		}
	}
	refused("a start", "?id=mine", "make")
	n := k.startAs("mine", "make")
	if got := onRecord(); n != 2 || got.GetCount() != 2 || got.GetUnended() != 1 {
		t.Errorf("command %d started with %v on record, want 2 commands, 1 running", n, got)
	}
	refused("an end", "/2/end?exit=3", "")
	k.exited(n, 3)
	k.exited(n, 3)
	if got := onRecord(); got.GetFailed() != 2 || got.GetUnended() != 0 {
		t.Errorf("command %d ended with %v on record, want 2 failed", n, got)
	}
}

// A hotbed-keep that is killed says nothing of its command's end: the run
// says that there is one, though many more came after it, and reading it says
// that some may be missing.
func TestKeptCommandWithNoWordOfItsEnd(t *testing.T) {
	t.Parallel()
	e := jobEngine(t, "c-u", "")
	k := keeperOf(t, e, "c-u")
	n := k.start("make")
	k.wrote(n, 0, "cc a.c\n")
	for range maxKeptNamed + 5 {
		k.exited(k.start("false"), 1)
	}
	if _, err := e.Stop(t.Context(), "c-u", "enough"); err != nil {
		t.Fatal(err)
	}
	eventuallyTrue(t, "the run to end", func() bool {
		e.step(t.Context())
		return !api.Live(e.state("c-u"))
	})
	c, _ := e.Command("c-u")
	if c.Kept.GetUnended() != 1 || len(c.Kept.Commands) != maxKeptNamed {
		t.Errorf("the run says it kept %v, want 1 that did not end, and no more than %d named", c.Kept, maxKeptNamed)
	}
	q := queryKept(t, e, &pb.QueryOutputRequest{Id: "c-u", Kept: "1"})
	if q.KeptCommand == nil || q.KeptCommand.Ended || q.KeptCommand.Lost != "" || !slices.Equal(texts(q), []string{" cc a.c"}) {
		t.Errorf("its command reads %q, and as %v; want no end", texts(q), q.KeptCommand)
	}
}

// A command its filter ended, having seen enough, is not named as one that
// failed.
func TestKeptCommandCutOffByItsFilter(t *testing.T) {
	t.Parallel()
	e := jobEngine(t, "c-c", "")
	k := keeperOf(t, e, "c-c")
	k.start("seq 1000000")
	k.post("/1/end?exit=141&cutoff=1", "")
	k.exited(k.start("other"), 141)
	c, _ := e.Command("c-c")
	if c.Kept.GetFailed() != 1 || len(c.Kept.Commands) != 1 || c.Kept.Commands[0].Number != 2 {
		t.Errorf("the run says it kept %v, want only the second failed", c.Kept)
	}
	if q := queryKept(t, e, &pb.QueryOutputRequest{Id: "c-c", Kept: "1"}); q.KeptCommand.GetExitCode() != 141 {
		t.Errorf("the first reads as %v, want its own exit status", q.KeptCommand)
	}
}

// asIfDied copies a worker's files as they are now, not as it would leave
// them were it told to stop, but for its sockets.
func asIfDied(t *testing.T, dir string) string {
	t.Helper()
	died := t.TempDir()
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(died, rel), 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(died, rel), b, 0o644)
	}); err != nil {
		t.Fatal(err)
	}
	return died
}

// movingRun is a run in a workspace that has been prepared to move from src,
// where hotbed-keep keeps the output of the commands inside it.
func movingRun(t *testing.T, src *Engine, wsID, id string) (*command, keeper) {
	t.Helper()
	idleWorkspace(t, src, wsID)
	if _, err := src.PrepareWorkspaceMigration(t.Context(), &pb.PrepareWorkspaceMigrationRequest{WorkspaceId: wsID, FencingToken: 1}); err != nil {
		t.Fatal(err)
	}
	c := &command{rec: &pb.CommandRecord{ProgressToken: cmdprogress.NewToken(), Command: &pb.Command{
		Id: id, WorkspaceId: wsID, SessionId: "s", State: queued,
	}}}
	src.mu.Lock()
	src.commands[id] = c
	src.registerProgress(c)
	src.mu.Unlock()
	return c, keeperOf(t, src, id)
}

// copyKept copies id's kept log from src to dst from byte off on, as the
// controller does, and returns where it got to.
func copyKept(t *testing.T, src, dst *Engine, id string, off int64) int64 {
	t.Helper()
	for {
		part, err := src.ReadKeptLog(&pb.ReadKeptLogRequest{CommandId: id, Offset: off})
		if err != nil {
			t.Fatal(err)
		}
		if len(part.Chunks) == 0 {
			if off != part.Size {
				t.Fatalf("nothing to read at %d of %d", off, part.Size)
			}
			return off
		}
		if _, err := dst.WriteKeptLog(&pb.WriteKeptLogRequest{CommandId: id, Chunks: part.Chunks}); err != nil {
			t.Fatal(err)
		}
		off = part.Chunks[len(part.Chunks)-1].NextOffset
	}
}

// A run that moves takes along all that it kept, what a command inside it
// wrote and which numbers are taken as the move froze it included, and goes on
// where it was. The worker it left lets go of it.
func TestWhatARunKeptMovesWhole(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	src, dst, _, _ := newMigrationEngines(t)
	c, k := movingRun(t, src, "ws-keep", "c-keep")
	line := strings.Repeat("x", 1023) + "\n"
	n := k.startAs("id-1", "make test")
	k.wrote(n, 0, "the first line\n")
	for i := range 6 {
		k.wrote(n, 15+i<<20, strings.Repeat(line, 1<<10))
	}
	ahead := copyKept(t, src, dst, "c-keep", 0)
	k.wrote(n, 15+6<<20, "cut sh")

	// A request let in before the freeze is recorded in what moves.
	done, err := src.admitKept(c)
	if err != nil {
		t.Fatal(err)
	}
	type froze struct {
		res *pb.FreezeWorkspaceMigrationResponse
		err error
	}
	freezing := make(chan froze, 1)
	go func() {
		res, err := src.FreezeWorkspaceMigration(ctx, &pb.FreezeWorkspaceMigrationRequest{WorkspaceId: "ws-keep", FencingToken: 2})
		freezing <- froze{res, err}
	}()
	eventuallyTrue(t, "the freeze to begin", func() bool {
		src.mu.Lock()
		defer src.mu.Unlock()
		return src.workspaces["ws-keep"].migrationFrozen
	})
	if late, err := src.admitKept(c); err == nil {
		late()
		t.Error("a request was let in as the run was frozen")
	}
	second, _, err := c.kept.Start("id-2", "make lint")
	if err != nil {
		t.Fatal(err)
	}
	if err := src.keptStarted(c, second, "id-2", "make lint"); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-freezing:
		t.Fatalf("the freeze did not wait for a request it had let in: %v", f.err)
	case <-time.After(50 * time.Millisecond):
	}
	done()
	f := <-freezing
	if f.err != nil {
		t.Fatal(f.err)
	}
	payload := f.res.Payload
	if len(payload.Commands) != 1 || payload.Commands[0].Command.Kept.GetCount() != 2 || payload.Commands[0].Command.Kept.GetUnended() != 2 {
		t.Fatalf("the move takes %v, want the run, with 2 kept commands, both running", payload.Commands)
	}

	// Without the rest of the log the run is not taken.
	take := &pb.ImportWorkspaceMigrationRequest{Payload: payload, FencingToken: 3}
	if _, err := dst.ImportWorkspaceMigration(ctx, take); err == nil || !strings.Contains(err.Error(), "kept log") {
		t.Fatalf("import without all of the kept log = %v, want it refused", err)
	}
	copyKept(t, src, dst, "c-keep", ahead)
	if _, err := dst.ImportWorkspaceMigration(ctx, take); err != nil {
		t.Fatal(err)
	}
	// What src took, but could not say so of before it froze, comes again.
	k2 := keeperOf(t, dst, "c-keep")
	if again := k2.startAs("id-1", "make test"); again != n {
		t.Errorf("sent again after the move, the start of command %d makes it number %d", n, again)
	}
	k2.wrote(n, 15+6<<20, "cut sh")
	k2.wrote(n, 15+6<<20+6, "ort\n")
	if third := k2.start("make docs"); third != 3 {
		t.Errorf("after the move the next kept command is number %d, want 3", third)
	}
	q := queryKept(t, dst, &pb.QueryOutputRequest{Id: "c-keep", Kept: "1", Exclude: []string{"^x*$"}})
	if out := texts(q); q.TotalLines != 6<<10+2 || len(out) != 2 || !strings.HasSuffix(out[0], "the first line") || !strings.HasSuffix(out[1], "cut short") {
		t.Errorf("after the move command 1 reads %d lines, of them %q; want all 6146 it wrote", q.TotalLines, out)
	}

	if _, err := src.FinalizeWorkspaceMigration(ctx, &pb.FinalizeWorkspaceMigrationRequest{WorkspaceId: "ws-keep"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.kept.Start("id-3", "late"); !errors.Is(err, kept.ErrClosed) {
		t.Errorf("the worker it left holds its kept log open: %v", err)
	}
	if late, err := src.admitKept(c); err == nil {
		late()
		t.Error("the worker it left lets a request in")
	}
	if err := src.keptEnded(c, 2, kept.End{Code: new(int32)}); !errors.Is(err, kept.ErrClosed) {
		t.Errorf("the worker it left takes the end of a command: %v", err)
	}
	if err := src.db.all("command", func() proto.Message { return &pb.CommandRecord{} }, func(m proto.Message) {
		t.Errorf("the worker it left has it on record again: %v", m)
	}); err != nil {
		t.Fatal(err)
	}
}

// The kept log has a limit of its own: past it, it loses its middle, and a
// command whose output went with it says that, not that there was none.
func TestKeptLogIsBounded(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{Head: 1 << 20, Tail: 1 << 20})
	startTestCommand(t, e, "c-b")
	k := keeperOf(t, e, "c-b")
	line := strings.Repeat("x", 1023) + "\n"
	flood := func(mib int) {
		n := k.start("flood")
		for off := range mib {
			k.wrote(n, off<<20, strings.Repeat(line, 1<<10))
		}
		k.exited(n, 0)
	}
	flood(3)
	lost := k.start("the one in the middle")
	k.wrote(lost, 0, "said\n")
	k.exited(lost, 1)
	flood(4)

	path := cmdlog.KeptPath(mustLogPath(t, e, "c-b"))
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if size := cmdlog.KeptBytes(path, st.Size()); size > 5<<20 {
		t.Errorf("the kept log takes %d bytes of the 7 MiB it was given, past a limit of 2 MiB", size)
	}
	q := queryKept(t, e, &pb.QueryOutputRequest{Id: "c-b", Kept: "2"})
	if len(q.Lines) != 0 || !strings.Contains(q.Omitted, "what its command 2 wrote was dropped") {
		t.Errorf("the command dropped from the middle reads %q, omitted %q", texts(q), q.Omitted)
	}
	q = queryKept(t, e, &pb.QueryOutputRequest{Id: "c-b", Kept: "3", Head: 1})
	if q.KeptCommand.GetExitCode() != 0 || q.KeptCommand == nil || !strings.Contains(strings.Join(texts(q), "|"), "dropped here") {
		t.Errorf("the last command starts with %q (%v), want the marker of what was dropped", texts(q), q.KeptCommand)
	}
}

// What a run keeps goes to the controller beside its own output, each as a
// stream of its own, to its end.
func TestOutputPusherPushesWhatIsKept(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{})
	startTestCommand(t, e, "c-p", func(r *pb.RunCommandRequest) { r.Args = []string{"sh", "-c", "echo own; exec sleep 300"} })
	k := keeperOf(t, e, "c-p")
	k.exited(k.start("make"), 1)
	if _, err := e.Stop(t.Context(), "c-p", "enough"); err != nil {
		t.Fatal(err)
	}
	eventuallyTrue(t, "the run to end", func() bool {
		e.step(t.Context())
		return !api.Live(e.state("c-p"))
	})

	got, eof := map[bool]string{}, map[bool]int{}
	p := newOutputPusher(e, &funcOutputCluster{fn: func(_ context.Context, req *pb.PushCommandOutputRequest) (*pb.PushCommandOutputResponse, error) {
		var next int64
		for _, c := range req.Chunks {
			got[req.Kept] += string(c.Data)
			next = c.NextOffset
		}
		if req.Eof {
			eof[req.Kept]++
		}
		return &pb.PushCommandOutputResponse{AckedOffset: next}, nil
	}})
	eventuallyTrue(t, "both logs to be pushed", func() bool {
		if _, err := p.once(t.Context()); err != nil {
			t.Fatal(err)
		}
		return !p.hasActiveWork()
	})
	if got[false] != "own\n" || got[true] != "1$ make\n1= exited 1\n" || eof[false] != 1 || eof[true] != 1 {
		t.Errorf("pushed %v, ends %v; want the run's own output and its kept log, each ended once", got, eof)
	}
}

// Regression test for #20140: a guest slowly trickling a /kept POST body must
// not hold e.transfers or delay worker restarts; once tryBeginRestart latches
// e.restarting, the slow request is rejected with 503 after its body arrives.
func TestSlowKeptUploadDoesNotBlockWorkerRestart(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{})
	startTestCommand(t, e, "c-slow-kept", func(r *pb.RunCommandRequest) { r.Args = []string{"sleep", "300"} })
	k := keeperOf(t, e, "c-slow-kept")

	pr, pw := io.Pipe()
	reqSent := make(chan struct{})
	done := make(chan *http.Response, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, k.url+"?id=slow1", pr)
		if err != nil {
			t.Errorf("NewRequest: %v", err)
			return
		}
		close(reqSent)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("Do: %v", err)
			return
		}
		done <- resp
	}()
	<-reqSent
	// Write part of the body so the server handler is definitely inside io.ReadAll.
	if _, err := pw.Write([]byte("echo ")); err != nil {
		t.Fatal(err)
	}

	// Simulate an idle non-host command for restart eligibility (native-host live
	// commands hold restart on their own; here we verify transfers specifically).
	h := e.restartHold()
	if h.transfers != 0 {
		t.Fatalf("restartHold().transfers = %d while /kept body is still streaming, want 0", h.transfers)
	}
	e.mu.Lock()
	e.restarting = true
	e.mu.Unlock()

	if _, err := pw.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()

	resp := <-done
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 once restarting latched", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Errorf("missing Retry-After header on 503")
	}
	e.mu.Lock()
	keptCount := e.commands["c-slow-kept"].cmd().GetKept().GetCount()
	e.mu.Unlock()
	if keptCount != 0 {
		t.Fatalf("kept count = %d after 503 refusal, want 0", keptCount)
	}
}

// Regression test for #20141: /kept?id=... rejects invalid UTF-8, control
// characters, oversized IDs, and opening more than kept.MaxOpen concurrent
// commands, without poisoning worker.db or blocking subsequent valid starts.
func TestKeptStartRejectsInvalidIDAndCapsOpen(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{})
	startTestCommand(t, e, "c-bounds", func(r *pb.RunCommandRequest) { r.Args = []string{"sleep", "300"} })
	k := keeperOf(t, e, "c-bounds")

	for _, bad := range []struct {
		name  string
		query string
	}{
		{"empty", "?id="},
		{"invalid-utf8", "?id=%ff%fe"},
		{"control-char", "?id=abc%00def"},
		{"newline", "?id=abc%0adef"},
		{"too-long", "?id=" + strings.Repeat("a", kept.MaxID+1)},
	} {
		status, body := k.send(bad.query, "echo bad")
		if status != http.StatusBadRequest {
			t.Errorf("%s: status = %d (%q), want 400", bad.name, status, body)
		}
	}

	// Open kept.MaxOpen commands concurrently; retries of an open ID succeed,
	// while one more new ID is rejected with 400, and ending one frees a slot.
	for i := range kept.MaxOpen {
		n := k.startAs(fmt.Sprintf("id-%03d", i), "echo ok")
		if n != int32(i+1) {
			t.Fatalf("start %d = %d, want %d", i, n, i+1)
		}
	}
	if n := k.startAs("id-000", "echo ok"); n != 1 {
		t.Fatalf("idempotent retry at MaxOpen = %d, want 1", n)
	}
	if status, body := k.send("?id=overflow-id", "echo over"); status != http.StatusBadRequest {
		t.Fatalf("start past MaxOpen: status = %d (%q), want 400", status, body)
	}
	k.exited(1, 0)
	if n := k.startAs("after-close", "echo ok"); n != int32(kept.MaxOpen+1) {
		t.Fatalf("start after closing one = %d, want %d", n, kept.MaxOpen+1)
	}
}

// Regression test for #20170: guest-reported memory peaks are clamped to
// physical host/VM bounds so a compromised guest cannot poison history.
func TestObserveClampsGuestReportedMemory(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{})
	e.mu.Lock()
	e.resources = &pb.Resources{
		MemoryBytes: 16 << 30,
		SwapBytes:   8 << 30,
	}
	e.workspaces["ws-vm"] = &workspace{
		rec:    &pb.WorkspaceRecord{Workspace: &pb.Workspace{Id: "ws-vm", Runtime: runtime.KindVM}},
		vmBoot: unit.VMBoot{MemMiB: 4096}, // 4 GiB VM -> 8 GiB cap (< 24 GiB host)
	}
	e.vmWorkspaces.Store("ws-vm", struct{}{})
	c := &command{
		rec: &pb.CommandRecord{
			Command: &pb.Command{Id: "c-bogus-mem", WorkspaceId: "ws-vm", State: pb.CommandState_COMMAND_STATE_RUNNING},
		},
	}
	e.commands["c-bogus-mem"] = c
	e.mu.Unlock()
	const bogus = int64(1 << 60)
	e.observe(t.Context(), c, unit.State{
		Loaded:         true,
		Running:        true,
		Memory:         bogus,
		MemoryUse:      &unit.MemoryUse{Anon: bogus, Swap: bogus},
		MemoryAnon:     bogus,
		MemoryAnonPeak: bogus,
		MemoryPeak:     bogus,
	}, e.now())
	e.mu.Lock()
	peak := c.rec.PeakMemoryBytes
	cur := c.cmd().MemoryBytes
	swap := c.cmd().SwapBytes
	e.mu.Unlock()

	const wantCap = int64(4096) << 21 // 8 GiB
	if peak != wantCap || cur != wantCap || swap != wantCap {
		t.Fatalf("clamped memory = (peak=%d, cur=%d, swap=%d), want all %d", peak, cur, swap, wantCap)
	}
}
