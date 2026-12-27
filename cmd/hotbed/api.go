package main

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
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/apicmd"
	"github.com/semistrict/hotbed/internal/apicmd/spec"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1cli"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/outq"
)

// The commands hotbed.proto declares (see "commands and tools" there) are
// made from its descriptors at run time, for the command line here and as
// tools by hotbed mcp; what they need of this machine beyond literal/env
// defaults is cliHooks.

// apiCommands is hotbed.proto's commands, and their kong types.
var apiCommands = sync.OnceValues(func() (*apicmd.Kong, error) {
	s, err := apiSchema()
	if err != nil {
		return nil, err
	}
	return s.Kong()
})

var apiSchema = sync.OnceValues(func() (*apicmd.Schema, error) {
	return apicmd.Load(hotbedv1cli.Descriptors)
})

// apiCommand is one of hotbed.proto's commands, as parsed.
type apiCommand struct {
	controllerClient
	apicmd.Parsed
}

func (c *apiCommand) Exec(ctx context.Context, d deps) (any, error) {
	if err := c.Load(d.readFile); err != nil {
		return nil, err
	}
	if c.Args.Session != "" {
		d.call.inSession(c.Args.Session)
	}
	return c.runAPI(ctx, d, cliSessions{d}, c.Command, c.Args)
}

// passthrough is the param taking the words after --; nil for none.
func (c *apiCommand) passthrough() *spec.Param {
	for _, p := range c.Command.Params {
		if p.Passthrough {
			return p
		}
	}
	return nil
}

// SetDashArgs gives the passthrough param the words after --, handing back
// what kong had given it before.
func (c *apiCommand) SetDashArgs(args []string) (before []string) {
	p := c.passthrough()
	before, _ = c.Args.Given[p].([]string)
	c.Args.Given[p] = args
	return before
}

// runAPI executes a proto-declared API command for the CLI or MCP.
func (f controllerClient) runAPI(ctx context.Context, d deps, sessions apicmd.Sessions, cmd *apicmd.Command, args apicmd.Args) (proto.Message, error) {
	r, err := f.runner(d, sessions)
	if err != nil {
		return nil, err
	}
	return r.Run(ctx, cmd, args)
}

// runner runs hotbed.proto's commands against the controller.
func (f controllerClient) runner(d deps, sessions apicmd.Sessions) (*apicmd.Runner, error) {
	ic, err := f.interceptors(d.http)
	if err != nil {
		return nil, err
	}
	calls, err := api.Dial(f.Controller, api.DefaultPort, d.http, ic...)
	if err != nil {
		return nil, err
	}
	waits, err := api.Dial(f.Controller, api.DefaultPort, d.stream, ic...)
	if err != nil {
		return nil, err
	}
	baseURL, _ := api.ControllerBaseURL(f.Controller)
	hooks := cliHooks{
		here:              d.here,
		cache:             d.cache,
		stderr:            d.stderr,
		streamHTTP:        d.stream,
		controllerBaseURL: baseURL,
		gitAuth:           hotbedv1connect.NewGitAuthServiceClient(calls),
		cfAuth:            hotbedv1connect.NewCloudflareAuthServiceClient(calls),
		reviews:           hotbedv1connect.NewReviewServiceClient(calls),
		openURL:           d.openURL,
		t3URL:             d.t3codeThreadURL,
		checkT3Project:    d.checkT3Project,
		repo: func(ctx context.Context) (string, error) {
			return f.resolveRepo(ctx, d, "", "", "")
		},
	}
	workspaces := hotbedv1connect.NewWorkspaceServiceClient(waits)
	return &apicmd.Runner{
		Hooks: hotbedv1cli.Table(hooks), Calls: calls, Waits: waits, Sessions: sessions, Getenv: d.getenv,
		CheckoutRemote: d.checkoutRemote,
		Callers: map[protoreflect.FullName]apicmd.Caller{
			// A wait for output goes in bounded slices, each with its own
			// deadline, riding out the transport's failures.
			"hotbed.v1.WorkspaceService.QueryOutput": func(ctx context.Context, req proto.Message) (proto.Message, error) {
				return queryOutputBounded(ctx, workspaces, d.stream, d.rideOut, req.(*pb.QueryOutputRequest))
			},
		},
	}, nil
}

// cliSessions is the session a command on the command line acts as: -s,
// HOTBED_SESSION, or the one bound to this T3 thread or git worktree; none
// otherwise, which the controller refuses where a session is needed.
type cliSessions struct{ d deps }

func (s cliSessions) Session(ctx context.Context, given string) (string, error) {
	b, _, err := sessionFlag{Session: given}.lookupBinding(ctx, s.d)
	return b.ID, err
}

func (s cliSessions) Named(_ context.Context, given string) (string, error) {
	return sessionFlag{Session: given}.named(), nil
}

// cliHooks is the Go hooks hotbed.proto's commands name.
type cliHooks struct {
	here
	cache             string // where this machine keeps cursors: each session's polls', each review's responses'
	stderr            io.Writer
	streamHTTP        *http.Client
	controllerBaseURL string
	gitAuth           hotbedv1connect.GitAuthServiceClient
	cfAuth            hotbedv1connect.CloudflareAuthServiceClient
	reviews           hotbedv1connect.ReviewServiceClient
	openURL           func(ctx context.Context, url string) error
	t3URL             func(ctx context.Context, threadID string) string
	// checkT3Project fails unless a folder is a project of the local T3 Code.
	checkT3Project func(ctx context.Context, dir string) error
	// repo is the registered repo this checkout is of.
	repo func(ctx context.Context) (string, error)
}

var _ hotbedv1cli.Hooks = cliHooks{}

// cursorFile persists an int64 read cursor in the CLI cache directory.
type cursorFile struct {
	path, label, suggestion string
}

func (c cursorFile) read() (int64, error) {
	b, err := os.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, api.Errorf(api.CodeInternal, "read the %s: %v", c.label, err)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		e := api.Errorf(api.CodeInternal, "the %s in %s: %v", c.label, c.path, err)
		if c.suggestion != "" {
			e = e.WithSuggestion(c.suggestion)
		}
		return 0, e
	}
	return n, nil
}

func (c cursorFile) write(cursor int64) error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return api.Errorf(api.CodeInternal, "save the %s: %v", c.label, err)
	}
	if err := os.WriteFile(c.path, []byte(strconv.FormatInt(cursor, 10)), 0o644); err != nil {
		return api.Errorf(api.CodeInternal, "save the %s: %v", c.label, err)
	}
	return nil
}

func (h cliHooks) pollCursor(session string) cursorFile {
	return cursorFile{
		path:       filepath.Join(h.cache, "sessions", session+".cursor"),
		label:      "poll cursor",
		suggestion: "remove the file to poll from the session's first event, or pass --after",
	}
}

// PollCursor is where this machine's last poll of the session left off: 0
// for none yet.
func (h cliHooks) PollCursor(_ context.Context, _ *apicmd.Call, req *pb.PollRequest) (int64, error) {
	return h.pollCursor(req.SessionId).read()
}

// SavePollCursor records where the poll left off, once its reply is in
// hand, so the next one goes on from there and a lost reply loses nothing.
func (h cliHooks) SavePollCursor(_ context.Context, _ *apicmd.Call, req *pb.PollRequest, res *pb.SessionEvents) error {
	return h.pollCursor(req.SessionId).write(res.Cursor)
}

// RepoToPut builds PutRepoRequest.Repo from the local id, url, and branch flags.
func (cliHooks) RepoToPut(_ context.Context, _ *apicmd.Call, req *pb.PutRepoRequest) (*pb.Repo, error) {
	return &pb.Repo{Id: req.Id, Url: req.Url, Branch: req.Branch}, nil
}

// PsSession resolves the active session for `hotbed ps` unless --all or -p
// was given.
func (cliHooks) PsSession(ctx context.Context, c *apicmd.Call, req *pb.ListCommandsRequest) (string, error) {
	if req.All || req.Project != "" {
		return "", nil
	}
	s, err := c.Session(ctx)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", api.Errorf(api.CodeInvalidArgs, "no session specified and none bound to this thread or worktree").
			WithSuggestion("run `hotbed session start`, set HOTBED_SESSION, or pass -s SESSION")
	}
	return s, nil
}

// StartGitHubLoginInteractive initiates the GitHub OAuth Device Flow on the
// controller when `hotbed auth login` is called without --login-id, prints the
// one-time code and verification URL to stderr, optionally opens a browser,
// and populates req.LoginId for CompleteGitHubLogin to poll.
func (h cliHooks) StartGitHubLoginInteractive(ctx context.Context, _ *apicmd.Call, req *pb.CompleteGitHubLoginRequest) error {
	if req.LoginId != "" {
		return nil
	}
	ch, err := h.gitAuth.StartGitHubLogin(ctx, &pb.StartGitHubLoginRequest{
		Name:     req.Name,
		Host:     req.Host,
		Repos:    req.Repos,
		Scopes:   req.Scopes,
		ClientId: req.ClientId,
		ApiUrl:   req.ApiUrl,
		OauthUrl: req.OauthUrl,
	})
	if err != nil {
		return err
	}
	errOut := h.stderr
	if errOut == nil {
		errOut = os.Stderr
	}
	fmt.Fprintf(errOut, "! First copy your one-time code: %s\n", ch.UserCode)
	fmt.Fprintf(errOut, "Open this URL in your browser to authorize Hotbed: %s\n", ch.VerificationUri)
	if req.Web {
		opener := h.openURL
		if opener == nil {
			opener = openDefaultBrowser
		}
		if oerr := opener(ctx, ch.VerificationUri); oerr != nil {
			fmt.Fprintf(errOut, "Could not open browser automatically: %v\n", oerr)
		}
	}
	fmt.Fprintf(errOut, "Waiting for GitHub authorization on the controller...\n")
	req.LoginId = ch.LoginId
	return nil
}

// StartCloudflareLoginInteractive initiates the Cloudflare OAuth2 Device Flow
// on the controller when `hotbed auth cf login` is called without --login-id,
// prints the one-time code and verification URL to stderr, optionally opens a
// browser, and populates req.LoginId for CompleteCloudflareLogin to poll.
func (h cliHooks) StartCloudflareLoginInteractive(ctx context.Context, _ *apicmd.Call, req *pb.CompleteCloudflareLoginRequest) error {
	if req.LoginId != "" {
		return nil
	}
	ch, err := h.cfAuth.StartCloudflareLogin(ctx, &pb.StartCloudflareLoginRequest{
		Name:      req.Name,
		AccountId: req.AccountId,
		Scopes:    req.Scopes,
		ClientId:  req.ClientId,
		ApiUrl:    req.ApiUrl,
		OauthUrl:  req.OauthUrl,
	})
	if err != nil {
		return err
	}
	errOut := h.stderr
	if errOut == nil {
		errOut = os.Stderr
	}
	targetURL := ch.VerificationUriComplete
	if targetURL == "" {
		targetURL = ch.VerificationUri
	}
	fmt.Fprintf(errOut, "! First copy your one-time code: %s\n", ch.UserCode)
	fmt.Fprintf(errOut, "Open this URL in your browser to authorize Hotbed with Cloudflare: %s\n", targetURL)
	if req.Web {
		opener := h.openURL
		if opener == nil {
			opener = openDefaultBrowser
		}
		if oerr := opener(ctx, targetURL); oerr != nil {
			fmt.Fprintf(errOut, "Could not open browser automatically: %v\n", oerr)
		}
	}
	fmt.Fprintf(errOut, "Waiting for Cloudflare authorization on the controller...\n")
	req.LoginId = ch.LoginId
	return nil
}

// AskedFrom is where this agent asks from (askedFrom).
func (h cliHooks) AskedFrom(ctx context.Context, _ *apicmd.Call) (*pb.AskedFrom, error) {
	return h.askedFrom(ctx)
}

// SetAgentT3CodeThreadURL resolves the HTTPS link for SetAgentRequest.t3code_thread_id
// from the local T3 Code CLI when available.
func (h cliHooks) SetAgentT3CodeThreadURL(ctx context.Context, _ *apicmd.Call, req *pb.SetAgentRequest) (string, error) {
	if h.t3URL == nil || req.T3CodeThreadId == "" {
		return "", nil
	}
	return h.t3URL(ctx, req.T3CodeThreadId), nil
}

// TakeoverAgentT3CodeThreadURL resolves the HTTPS link for TakeoverAgentRequest.t3code_thread_id
// from the local T3 Code CLI when available.
func (h cliHooks) TakeoverAgentT3CodeThreadURL(ctx context.Context, _ *apicmd.Call, req *pb.TakeoverAgentRequest) (string, error) {
	if h.t3URL == nil || req.T3CodeThreadId == "" {
		return "", nil
	}
	return h.t3URL(ctx, req.T3CodeThreadId), nil
}

// CheckoutRepo is the registered repo this checkout is of, which a
// scheduled command runs in when no repo is named.
func (h cliHooks) CheckoutRepo(ctx context.Context, _ *apicmd.Call, _ *pb.PutScheduleRequest) (string, error) {
	return h.repo(ctx)
}

// FailureWatchCheckout fills in the T3 Code project a failure watch starts
// its threads in, by default this checkout, and reads which repo it is of. A
// linked worktree stands for its main one: it may be gone when a job fails.
func (h cliHooks) FailureWatchCheckout(ctx context.Context, _ *apicmd.Call, req *pb.PutFailureWatchRequest) error {
	w := req.Watch
	if w.D7Thread != "" {
		return nil
	}
	local, err := os.Hostname()
	if err != nil {
		return err
	}
	if w.Host != "" && w.Host != local {
		return nil // another machine's folder, which only it can read
	}
	// Named as its daemon names itself when it claims (t3bridge's launcher).
	w.Host = local
	cwd, err := h.getwd()
	if err != nil {
		return err
	}
	dir := cwd
	if filepath.IsAbs(w.Dir) {
		dir = w.Dir
	} else if w.Dir != "" {
		dir = filepath.Join(cwd, w.Dir)
	}
	root, err := gitMainCheckout(ctx, dir)
	if err != nil {
		return api.Errorf(api.CodeInvalidArgs, "%s is in no git checkout, which the threads' worktrees come from", dir).
			WithSuggestion("pass --dir with the T3 Code project's folder, or run it there")
	}
	urls := gitRemoteURLs(ctx, root)
	if len(urls) == 0 {
		return api.Errorf(api.CodeInvalidArgs, "%s has no git remote to tell which project it is of", root).
			WithSuggestion("pass --dir with the T3 Code project's folder")
	}
	w.Dir, req.DirRemote = root, gitops.CanonicalRemote(urls[0])
	return h.checkT3Project(ctx, root)
}

// Size reads 512M, 2G, 1.5G or a plain byte count.
func (cliHooks) Size(_ context.Context, _ *apicmd.Call, text string) (int64, error) {
	return parseSize(text)
}

// Seconds reads a duration of whole seconds, such as 30m or 2h; 0 for none.
func (cliHooks) Seconds(_ context.Context, _ *apicmd.Call, text string) (int64, error) {
	d, err := parseDuration(text)
	return int64(d / time.Second), err
}

// Priority reads a scheduling priority: a word or an integer.
// Pattern reads an output filter's pattern, refusing one the worker could not
// compile. The controller cannot: it has no RE2.
func (cliHooks) Pattern(_ context.Context, _ *apicmd.Call, text string) (string, error) {
	err := outq.CheckFilter(&pb.OutputFilter{Grep: []string{text}})
	if pe, ok := errors.AsType[*outq.PatternError](err); ok {
		return "", pe.Err
	}
	return text, err
}

func (cliHooks) Priority(_ context.Context, _ *apicmd.Call, text string) (int32, error) {
	return parsePriority(text)
}

const editExample = `hotbed question edit 12 <<'EOF'
{"question": "Which store should sessions use?", "header": "Store",
 "options": [{"label": "SQLite", "description": "One file"}, {"label": "Postgres", "description": "A server"}]}
EOF`

// Prompt is the question question edit and question revise rewrite one to.
func (cliHooks) Prompt(_ context.Context, _ *apicmd.Call, input []byte) (*pb.Prompt, error) {
	return onePrompt(input)
}

// onePrompt is one question: its JSON as in question add's list, or
// question add's input holding just it.
func onePrompt(input []byte) (*pb.Prompt, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(input, &keys); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "read the question's JSON: %v", err).WithSuggestion(editExample)
	}
	if _, wrapped := keys["questions"]; wrapped {
		req := &pb.AddQuestionsRequest{}
		if err := protojson.Unmarshal(input, req); err != nil {
			return nil, api.Errorf(api.CodeInvalidArgs, "read the question's JSON: %v", err).WithSuggestion(editExample)
		}
		if len(req.Questions) != 1 || len(keys) != 1 {
			return nil, api.Errorf(api.CodeInvalidArgs, "a question is edited into one question, and nothing else; the JSON has %d questions", len(req.Questions)).WithSuggestion(editExample)
		}
		return req.Questions[0], nil
	}
	p := &pb.Prompt{}
	if err := protojson.Unmarshal(input, p); err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "read the question's JSON: %v", err).WithSuggestion(editExample)
	}
	return p, nil
}

// dirtyShown is how many lines of git status a question keeps.
const dirtyShown = 20

// askedFrom is where this agent asks from: its directory and, in a git
// checkout, the checkout's top, origin, branch, commit and changed files.
func (h here) askedFrom(ctx context.Context) (*pb.AskedFrom, error) {
	dir, err := h.getwd()
	if err != nil {
		return nil, err
	}
	from := &pb.AskedFrom{Dir: dir}
	g := gitops.Git{Dir: dir}
	root, err := g.Run(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return from, nil // not in a checkout: the directory is all there is
	}
	from.Dir = root
	g.Dir = root
	// Each of these may well be missing: a checkout with no origin, a
	// detached HEAD, a branch with no commit yet.
	from.Remote, _ = g.Run(ctx, "remote", "get-url", "origin")
	from.Branch, _ = g.Run(ctx, "branch", "--show-current")
	from.Head, _ = g.Run(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
	dirty, err := g.Lines(ctx, "status", "--porcelain=v1")
	if err != nil {
		return nil, err
	}
	from.DirtyFiles = int32(len(dirty))
	from.Dirty = dirty[:min(len(dirty), dirtyShown)]
	return from, nil
}
