package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/skills"
)

// mcpClient is an agent's MCP client of hotbed mcp, run as the agent runs
// it: a process whose stdin and stdout are the client's.
type mcpClient struct {
	*mcp.ClientSession
	t      *testing.T
	stop   func() int
	stderr *bytes.Buffer
}

// mcp starts hotbed mcp and connects to it.
func (c *cluster) mcp() *mcpClient {
	c.t.Helper()
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	var stderr bytes.Buffer
	d := c.cli
	d.stdin, d.stdout, d.stderr = serverIn, serverOut, &stderr
	done := make(chan int, 1)
	go func() {
		code := run(c.t.Context(), []string{"mcp"}, d)
		serverOut.Close()
		done <- code
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1"}, nil)
	for _, method := range []string{"events/list", "events/poll"} {
		if err := mcp.AddSendingCustomMethod[*eventParams, *testEvents](client, method); err != nil {
			c.t.Fatal(err)
		}
	}
	sess, err := client.Connect(c.t.Context(), &mcp.IOTransport{Reader: clientIn, Writer: clientOut}, nil)
	if err != nil {
		c.t.Fatalf("connect to hotbed mcp: %v (stderr %q)", err, stderr.String())
	}
	m := &mcpClient{ClientSession: sess, t: c.t, stderr: &stderr}
	m.stop = func() int {
		sess.Close()
		clientOut.Close()
		return <-done
	}
	return m
}

// call calls a tool and decodes its result into res, failing on an error.
func (m *mcpClient) call(res proto.Message, tool string, args map[string]any) {
	m.t.Helper()
	out, err := m.CallTool(m.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		m.t.Fatalf("%s: %v", tool, err)
	}
	text := out.Content[0].(*mcp.TextContent).Text
	if out.IsError {
		m.t.Fatalf("%s: %s", tool, text)
	}
	if res != nil {
		if err := protojson.Unmarshal([]byte(text), res); err != nil {
			m.t.Fatal(err)
		}
	}
}

// fails calls a tool and returns the error it gave.
func (m *mcpClient) fails(tool string, args map[string]any) *api.Error {
	m.t.Helper()
	out, err := m.CallTool(m.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		m.t.Fatalf("%s: %v", tool, err)
	}
	text := out.Content[0].(*mcp.TextContent).Text
	if !out.IsError {
		m.t.Fatalf("%s gave %s, want an error", tool, text)
	}
	e := &api.Error{}
	if err := json.Unmarshal([]byte(text), e); err != nil {
		m.t.Fatalf("%s's error %q: %v", tool, text, err)
	}
	return e
}

// The MCP server is a session: it starts one bound where it runs, which
// its tools act as and hotbed commands run there use too; when it exits, the
// session stays live under the normal idle TTL so a restarted server reattaches
// seamlessly (and still resumes if the session was explicitly ended or expired).
func TestMCPServerIsASession(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.setenv("T3CODE_THREAD_ID", "thread-mcp")
	m := c.mcp()

	if instr := m.InitializeResult().Instructions; !strings.Contains(instr, "setup steps") || !strings.Contains(instr, "without downloading or compiling anything") {
		t.Errorf("MCP server instructions missing setup-steps reminder: %q", instr)
	}

	tools, err := m.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var rmTool *mcp.Tool
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Name == "question_rm" {
			rmTool = tool
		}
	}
	if slices.Contains(names, "question_add") {
		t.Errorf("tools %v must not advertise disabled question_add", names)
	}
	for _, disabled := range []string{"agent_set", "agent_takeover", "agent_edit", "agent_archive", "agent_restore", "agent_rm", "agent_move", "agent_send"} {
		if slices.Contains(names, disabled) {
			t.Errorf("tools %v must not advertise disabled %s", names, disabled)
		}
	}
	for _, want := range []string{"question_ls", "question_outbox", "question_move", "question_rm", "agent_ls", "agent_show", "agent_messages", "poll"} {
		if !slices.Contains(names, want) {
			t.Errorf("tools %v lack %s", names, want)
		}
	}
	var schema struct{ Properties map[string]any }
	b, err := json.Marshal(rmTool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	var params []string
	for k := range schema.Properties {
		params = append(params, k)
	}
	slices.Sort(params)
	if !slices.Equal(params, []string{"id", "if_revision", "reason"}) {
		t.Errorf("question_rm takes %v, want [id if_revision reason]: no session, the server is the session", params)
	}

	var current sessionBinding
	c.ok(&current, "session", "current")
	session := current.ID
	if session == "" || current.Source != "thread" {
		t.Fatalf("session current = %+v, want a session bound to the thread", current)
	}
	seeded := c.ask(session, storeQuestion)
	shownQ := &pb.Question{}
	m.call(shownQ, "question_show", map[string]any{"id": seeded[0].Id})
	if shownQ.Project != "test" {
		t.Fatalf("question in project %q, want test", shownQ.Project)
	}
	if want := c.cockpit().base + "/questions/" + fmt.Sprint(seeded[0].Id); shownQ.CockpitUrl != want {
		t.Errorf("question_show's question links to %q, want its page %s", shownQ.CockpitUrl, want)
	}
	listed := &pb.ListQuestionsResponse{}
	c.ok(listed, "question", "ls")
	if len(listed.Questions) != 1 {
		t.Errorf("hotbed question ls in the server's thread = %v, want its question", listed.Questions)
	}

	// Exiting the MCP server (e.g. client restart / stdin EOF) must NOT end
	// the session: it remains live under the normal idle TTL.
	if code := m.stop(); code != exitOK {
		t.Fatalf("hotbed mcp exited %d: %s", code, m.stderr)
	}
	stillLive := &pb.GetSessionResponse{}
	if err := c.getSession(session, stillLive); err != nil {
		t.Fatal(err)
	}
	if stillLive.Session.EndedAt != nil {
		t.Fatalf("session %s ended after its MCP server exited (reason=%q), want it to stay live under the normal TTL", session, stillLive.Session.EndReason)
	}

	// A restarted MCP server seamlessly reattaches to the still-live session.
	m = c.mcp()
	shown := &pb.ListQuestionsResponse{}
	m.call(shown, "question_ls", map[string]any{"state": []string{"all"}})
	if len(shown.Questions) != 1 {
		t.Errorf("question_ls = %v", shown.Questions)
	}
	reattached := &pb.GetSessionResponse{}
	if err := c.getSession(session, reattached); err != nil {
		t.Fatal(err)
	}
	if reattached.Session.EndedAt != nil {
		t.Errorf("session %s ended after MCP reattach", session)
	}
	if code := m.stop(); code != exitOK {
		t.Fatalf("hotbed mcp exited %d: %s", code, m.stderr)
	}

	// After the standard idle TTL passes with no MCP server running, the
	// controller abandons the session, and a subsequent MCP server started
	// in the same thread resumes it cleanly.
	c.clock.advance(61 * time.Minute)
	if err := c.server.ReapIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
	ended := &pb.GetSessionResponse{}
	if err := c.getSession(session, ended); err != nil {
		t.Fatal(err)
	}
	if ended.Session.EndedAt == nil {
		t.Fatalf("session %s still live after idle TTL expired", session)
	}

	m = c.mcp()
	defer m.stop()
	resumed := &pb.GetSessionResponse{}
	if err := c.getSession(session, resumed); err != nil {
		t.Fatal(err)
	}
	if resumed.Session.EndedAt != nil {
		t.Errorf("session %s did not resume with the next server started in its thread", session)
	}
}

// Stopping hotbed mcp (e.g. when T3 Code restarts) must leave the session's
// workspaces and running commands alive, and a restarted MCP server must
// reattach to the still-live session and see the ongoing work.
func TestMCPExitKeepsWorkspaceAndCommandAlive(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.addRepo(upstream(t))
	c.setenv("T3CODE_THREAD_ID", "thread-mcp-restart")
	m := c.mcp()

	var current sessionBinding
	c.ok(&current, "session", "current")
	session := current.ID
	if session == "" {
		t.Fatal("expected MCP server to bind a session")
	}

	ws := c.workspace(session, nil)
	cmd := &pb.Command{}
	c.ok(cmd, "run", "-s", session, "-r", "app", "--detach", "-d", "long build", "--mem", "1G", "--", "sleep", "300")
	c.eventually("command running", func() bool {
		got, ok := c.engine().Command(cmd.Id)
		return ok && got.State == pb.CommandState_COMMAND_STATE_RUNNING
	})

	// Simulate T3 Code restarting and closing hotbed mcp's stdin.
	if code := m.stop(); code != exitOK {
		t.Fatalf("hotbed mcp exited %d: %s", code, m.stderr)
	}

	gotSess := &pb.GetSessionResponse{}
	if err := c.getSession(session, gotSess); err != nil {
		t.Fatal(err)
	}
	if gotSess.Session.EndedAt != nil {
		t.Fatalf("session %s ended on MCP exit: %q", session, gotSess.Session.EndReason)
	}
	if !slices.Contains(gotSess.Session.WorkspaceIds, ws.Id) {
		t.Fatalf("workspace %s was released on MCP exit: live workspaces = %v", ws.Id, gotSess.Session.WorkspaceIds)
	}
	if liveCmd, ok := c.engine().Command(cmd.Id); !ok || liveCmd.State != pb.CommandState_COMMAND_STATE_RUNNING {
		t.Fatalf("command %s after MCP exit = %+v (ok=%v), want RUNNING", cmd.Id, liveCmd, ok)
	}

	// Reconnect a fresh hotbed mcp instance and verify it reattaches to the
	// same live session and sees the still-running command.
	m = c.mcp()
	defer m.stop()
	ps := &pb.ListCommandsResponse{}
	m.call(ps, "ps", nil)
	if !slices.ContainsFunc(ps.Commands, func(x *pb.Command) bool {
		return x.Id == cmd.Id && x.State == pb.CommandState_COMMAND_STATE_RUNNING
	}) {
		t.Fatalf("reattached MCP ps missing running command %s: %+v", cmd.Id, ps.Commands)
	}
}

// HOTBED_SESSION names the server's session: made, or taken up, by that
// name.
func TestMCPServerTakesTheNamedSession(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.setenv("HOTBED_SESSION", "named-otter")
	m := c.mcp()

	if instr := m.InitializeResult().Instructions; !strings.Contains(instr, "setup steps") || !strings.Contains(instr, "without downloading or compiling anything") {
		t.Errorf("MCP server instructions missing setup-steps reminder: %q", instr)
	}
	defer m.stop()
	c.ask("named-otter", storeQuestion)
	deleted := &pb.Question{}
	m.call(deleted, "question_rm", map[string]any{"id": 1, "reason": "done"})
	if got := deleted.Deleted.Session; got != "named-otter" {
		t.Errorf("deleted as %q, want named-otter", got)
	}
}

// A tool's failure is the tool's error, with hotbed's code, for the agent
// to read; arguments the tool does not take fail before anything is called.
func TestMCPToolErrors(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.setenv("T3CODE_THREAD_ID", "thread-errors")
	m := c.mcp()

	if instr := m.InitializeResult().Instructions; !strings.Contains(instr, "setup steps") || !strings.Contains(instr, "without downloading or compiling anything") {
		t.Errorf("MCP server instructions missing setup-steps reminder: %q", instr)
	}
	defer m.stop()
	if e := m.fails("question_show", map[string]any{"id": 99}); e.Code != api.CodeNotFound {
		t.Errorf("question_show 99 = %v, want NOT_FOUND", e)
	}
	if e := m.fails("question_ls", map[string]any{"session": "other-owl"}); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "takes no [session]") {
		t.Errorf("question_ls with a session = %v, want INVALID_ARGS: the server is the session", e)
	}
	if e := m.fails("question_ls", map[string]any{"sort": "sideways"}); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, `"sideways" is not one of newest, oldest, updated, rank`) {
		t.Errorf("question_ls sort sideways = %v, want INVALID_ARGS naming the words", e)
	}
	if e := m.fails("question_ls", map[string]any{"project": "test", "all_projects": true}); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "all_projects and project are one or the other") {
		t.Errorf("question_ls naming a project and all of them = %v, want INVALID_ARGS", e)
	}
	var current sessionBinding
	c.ok(&current, "session", "current")
	c.ask(current.ID, storeQuestion)
	moved := &pb.Question{}
	m.call(moved, "question_move", map[string]any{"id": 1, "last": true})
	if moved.Id != 1 {
		t.Errorf("question_move = %v", moved)
	}
}

// TestMCPRegistersEveryProtoCommand verifies that hotbed mcp registers an MCP
// tool for every option (command) RPC declared in hotbed.proto, with matching
// annotations, and exercises newly migrated CRUD tools end to end.
func TestMCPRegistersEveryProtoCommand(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.setenv("T3CODE_THREAD_ID", "thread-mcp-coverage")
	m := c.mcp()
	defer m.stop()

	schema, err := apiSchema()
	if err != nil {
		t.Fatal(err)
	}
	// Cross-check schema against the compiled proto descriptor directly so no
	// option (command) annotation can silently drop out.
	var wantTools []string
	for _, svc := range apiServices() {
		ms := svc.Methods()
		for j := range ms.Len() {
			method := ms.Get(j)
			if method.Options() == nil || !proto.HasExtension(method.Options(), pb.E_Command) {
				continue
			}
			for _, cs := range proto.GetExtension(method.Options(), pb.E_Command).([]*pb.CommandSpec) {
				if cs.GetDisabled() {
					continue
				}
				wantTools = append(wantTools, strings.Join(strings.Fields(cs.GetName()), "_"))
			}
		}
	}
	slices.Sort(wantTools)

	listed, err := m.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	gotByName := map[string]*mcp.Tool{}
	var gotTools []string
	for _, tool := range listed.Tools {
		gotTools = append(gotTools, tool.Name)
		gotByName[tool.Name] = tool
	}
	slices.Sort(gotTools)
	if !slices.Equal(gotTools, wantTools) {
		t.Fatalf("MCP tools = %v\nwant %v", gotTools, wantTools)
	}
	for _, cmd := range schema.Commands {
		tool := gotByName[cmd.Tool()]
		if cmd.Disabled {
			if tool != nil {
				t.Errorf("disabled command %q must not be registered as an MCP tool", cmd.Name())
			}
			continue
		}
		if tool == nil {
			t.Errorf("missing MCP tool %q for command %q", cmd.Tool(), cmd.Name())
			continue
		}
		if tool.Description == "" {
			t.Errorf("MCP tool %q has empty description", tool.Name)
		}
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != cmd.ReadOnly {
			t.Errorf("MCP tool %q ReadOnlyHint = %+v, want %v", tool.Name, tool.Annotations, cmd.ReadOnly)
		}
		if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint != cmd.Destructive {
			t.Errorf("MCP tool %q DestructiveHint = %+v, want %v", tool.Name, tool.Annotations, cmd.Destructive)
		}
	}

	// Exercise migrated CRUD tools over MCP end to end.
	nodes := &pb.ListNodesResponse{}
	m.call(nodes, "nodes", nil)
	if len(nodes.Nodes) != 1 {
		t.Errorf("nodes = %v, want 1 worker", nodes.Nodes)
	}

	proj := &pb.Project{}
	m.call(proj, "project_add", map[string]any{"name": "mcp-proj", "repo": []string{"https://github.com/o/mcp-app.git"}})
	if proj.Name != "mcp-proj" || !slices.Equal(proj.Repos, []string{"github.com/o/mcp-app"}) {
		t.Errorf("project_add = %v", proj)
	}
	shown := &pb.Project{}
	m.call(shown, "project_show", map[string]any{"name": "mcp-proj"})
	if shown.Name != "mcp-proj" {
		t.Errorf("project_show = %v", shown)
	}
	projs := &pb.ListProjectsResponse{}
	m.call(projs, "project_ls", nil)
	if !slices.ContainsFunc(projs.Projects, func(p *pb.Project) bool { return p.Name == "mcp-proj" }) {
		t.Errorf("project_ls missing mcp-proj: %v", projs.Projects)
	}

	repo := &pb.Repo{}
	m.call(repo, "repo_add", map[string]any{"id": "mcp-app", "url": "https://github.com/o/mcp-app.git", "project": "mcp-proj"})
	if repo.Id != "mcp-app" {
		t.Errorf("repo_add = %v", repo)
	}
	repos := &pb.ListReposResponse{}
	m.call(repos, "repo_ls", map[string]any{"project": "mcp-proj"})
	if len(repos.Repos) != 1 || repos.Repos[0].Id != "mcp-app" {
		t.Errorf("repo_ls = %v", repos.Repos)
	}
	m.call(nil, "repo_rm", map[string]any{"id": "mcp-app"})

	ps := &pb.ListCommandsResponse{}
	m.call(ps, "ps", map[string]any{"all": true, "limit": 0})
	snap := &pb.Snapshot{}
	m.call(snap, "snapshot", nil)
	if snap.ClusterId == "" {
		t.Errorf("snapshot returned empty cluster_id")
	}
}

// getSession is the session as the controller has it.
func (c *cluster) getSession(id string, res *pb.GetSessionResponse) error {
	addr, err := c.cli.controller()
	if err != nil {
		return err
	}
	cl, err := controllerClient{Controller: addr, Getenv: c.cli.getenv}.clients(c.cli.http)
	if err != nil {
		return err
	}
	got, err := cl.sessions.GetSession(c.t.Context(), &pb.GetSessionRequest{Id: id})
	if err != nil {
		return err
	}
	proto.Merge(res, got)
	return nil
}

// hotbed's built-in skills are compiled in, so hotbed mcp lists them in its
// instructions even when it cannot start its session.
func TestMCPInstructionsListBuiltinSkillsWithoutASession(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"code":"permission_denied","message":"not this one"}`)
	}))
	defer refusing.Close()
	c.cli.controller = func() (string, error) { return refusing.URL, nil }
	m := c.mcp()
	defer m.stop()

	instr := m.InitializeResult().Instructions
	want := "\n  hotbed-questions — " + mustBuiltin(t, "hotbed-questions").Description + " (skill://builtin/hotbed-questions/SKILL.md)"
	if !strings.Contains(instr, "Skills (read one with `resources/read` of its URI, or `hotbed skills get NAME` when its description applies):") || !strings.Contains(instr, want) {
		t.Errorf("instructions without a session = %q, want the built-in skills, such as %q", instr, want)
	}
	if strings.Contains(instr, "The tools act as session") {
		t.Errorf("instructions name a session though none started: %q", instr)
	}
}

func mustBuiltin(t *testing.T, name string) skills.Skill {
	t.Helper()
	list, err := skills.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no built-in skill %s", name)
	return skills.Skill{}
}

type testEvents struct {
	mcp.ResultBase
	Events []struct {
		Name string `json:"name"`
		Data struct {
			QuestionID int32 `json:"questionId"`
			Answer     struct {
				Picked []string `json:"picked"`
			} `json:"answer"`
		} `json:"data"`
	} `json:"events"`
	Cursor string `json:"cursor"`
}

func TestMCPAnswerEvents(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.setenv("T3CODE_THREAD_ID", "thread-mcp-events")
	m := c.mcp()
	defer m.stop()
	call := func(method string, p *eventParams) *testEvents {
		t.Helper()
		r, err := mcp.CallCustomMethod[*eventParams, *testEvents](t.Context(), m.ClientSession, method, p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	const name = "question.answered"
	if list := call("events/list", &eventParams{}); len(list.Events) == 0 || list.Events[0].Name != name {
		t.Fatalf("missing answer event: %+v", list)
	}
	var current sessionBinding
	c.ok(&current, "session", "current")
	req := &pb.AddQuestionsRequest{}
	if err := protojson.Unmarshal([]byte(storeQuestion), req); err != nil {
		t.Fatal(err)
	}
	req.SessionId = current.ID
	req.NoAnswerWake = true
	id := c.askReq(req)[0].Id
	args, _ := json.Marshal(map[string]any{"questionId": id})
	poll := func(cursor string) *testEvents {
		raw, _ := json.Marshal(cursor)
		if cursor == "" {
			raw = nil
		}
		return call("events/poll", &eventParams{Name: name, Arguments: args, Cursor: raw})
	}
	start := poll("")
	if len(start.Events) != 0 || start.Cursor == "" {
		t.Fatalf("start: %+v", start)
	}
	c.ok(nil, "question", "answer", fmt.Sprint(id), "--pick", "SQLite")
	answer := poll(start.Cursor)
	if len(answer.Events) != 1 || answer.Events[0].Data.QuestionID != id || !slices.Equal(answer.Events[0].Data.Answer.Picked, []string{"SQLite"}) || answer.Cursor == start.Cursor {
		t.Fatalf("answer: %+v", answer)
	}
	if next := poll(answer.Cursor); len(next.Events) != 0 {
		t.Fatalf("repeated answer: %+v", next)
	}
}
