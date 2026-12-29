package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/reposteps"
)

type sessionCmd struct {
	Start    sessionStartCmd    `cmd:"" help:"Start a session in a project (-p, or the one holding this checkout's repo), associate it with T3CODE_THREAD_ID when set, and bind it to this T3 thread or git worktree in ~/.hotbed/sessions.json. It is abandoned after an hour in which no call names it and no attached run or logs -f streams from it."`
	Status   sessionStatusCmd   `cmd:"" aliases:"show,get" help:"Show the active session's state, idle time, workspaces, and commands (or look up by --t3code-thread-id)."`
	Current  sessionCurrentCmd  `cmd:"" help:"Print the active session resolved from -s, HOTBED_SESSION, T3CODE_THREAD_ID, or the current git worktree."`
	Ls       sessionLsCmd       `cmd:"" aliases:"list" help:"A project's live sessions (default: this session's project, or the one holding this checkout's repo), the most recently active first."`
	Search   sessionSearchCmd   `cmd:"" help:"Search sessions by T3 Code thread ID across every project, live and ended (including sessions that ended more than a day ago), live ones first then most recently active."`
	Priority sessionPriorityCmd `cmd:"" help:"Put the session's commands ahead of other sessions' while the nodes are full, those queued already too. Raising it takes the user's approval: ask them first, and wait for their yes."`
	End      sessionEndCmd      `cmd:"" help:"End a session: stop its commands, release its workspaces, and clear its local mapping."`
}

type sessionStartCmd struct {
	controllerClient
	projectFlag
	Name           string `arg:"" optional:"" help:"adjective-noun, such as brave-otter (default: a random free one)."`
	Agent          string `env:"HOTBED_AGENT" help:"Who you are, for the cockpit (default: this machine)."`
	Model          string `env:"HOTBED_MODEL" help:"Exact model ID running this session (e.g. gemini-4-neon, claude-opus-4-6)."`
	T3CodeThreadID string `name:"t3code-thread-id" env:"T3CODE_THREAD_ID" help:"The T3 Code thread ID to associate with the session on the controller (default: T3CODE_THREAD_ID)."`
	Replace        bool   `help:"End the live session already bound to this T3 thread or git worktree and bind the new one in its place."`
	Resume         bool   `help:"Take up the session NAME if there is one, rather than refuse: live again if it ended (with no workspaces), as it is if not. It keeps its project."`
	OmitMemories   bool   `name:"omit-memories" help:"Do not include the compact memory briefing in the output."`
	OmitSkills     bool   `name:"omit-skills" help:"Do not include active skill descriptors in the output."`
}

func (c *sessionStartCmd) Exec(ctx context.Context, d deps) (any, error) {
	sess, alreadyBound, err := c.start(ctx, d)
	if err != nil {
		return nil, err
	}
	if !c.OmitSkills {
		if sess, err = withBuiltinSkills(sess); err != nil {
			return nil, err
		}
	}
	return sessionStarted{Session: sess, alreadyBound: alreadyBound}, nil
}

// start starts the session, or takes up the one a concurrent start bound
// here first, and binds it. alreadyBound reports whether it idempotently
// resumed a live session already bound to this thread or git worktree.
func (c *sessionStartCmd) start(ctx context.Context, d deps) (*pb.Session, bool, error) {
	if c.Resume && c.Name == "" {
		return nil, false, api.Errorf(api.CodeInvalidArgs, "say which session to resume").WithSuggestion("hotbed session start NAME --resume")
	}
	tid := strings.TrimSpace(c.T3CodeThreadID)
	t3Bin := d.env("T3CODE_CLI_PATH")
	var (
		t3Link    string
		t3Warning string
		t3Done    chan struct{}
	)
	if tid != "" && t3Bin != "" {
		// Overlap the T3 Code CLI lookup (~200ms subprocess startup) with local
		// git inspection, repo fingerprinting, and the bound-session liveness RPC.
		t3Ctx, t3Cancel := context.WithCancel(ctx)
		t3Done = make(chan struct{})
		defer func() {
			t3Cancel()
			<-t3Done
		}()
		go func() {
			defer close(t3Done)
			t3Link, t3Warning = fetchT3CodeThreadURL(t3Ctx, t3Bin, tid)
		}()
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, false, err
	}
	remote, root, err := d.checkoutRemoteAndRoot(ctx)
	if err != nil {
		return nil, false, err
	}
	repoFiles := cachedRepoFingerprint(ctx, d.cache, root, "")
	path := sessionsFilePath(d)
	m, err := loadSessionMap(path)
	if err != nil {
		return nil, false, err
	}
	place, binds := d.startPlace(ctx)
	// prevBound is whatever was bound here before StartSession; replaced is the
	// live session bound here that the new one replaces.
	var prevBound, replaced string
	var alreadyBound bool
	reqID, reqResume := c.Name, c.Resume
	if binds {
		prevBound = m.bound(place)
		if prevBound != "" && !(c.Resume && prevBound == c.Name) {
			live, err := sessionLive(ctx, cl, prevBound)
			if err != nil {
				return nil, false, err
			}
			if live && !c.Replace {
				if c.Name == "" || c.Name == prevBound {
					// Idempotently resume the already-bound live session so the
					// caller receives the full startup briefing (memories, skills,
					// persistent agents, reminders) instead of failing (board #16844).
					reqID = prevBound
					reqResume = true
					alreadyBound = true
				} else {
					return nil, false, api.Errorf(api.CodeConflict, "%s is bound to session %s, which is live", place, prevBound).
						WithSuggestion(fmt.Sprintf("run `hotbed session start` to resume %s with its briefing (or `hotbed memory ls`), end it first (`hotbed session end`), or pass --replace to end it and start a new one", prevBound))
				}
			}
			if live && c.Replace {
				replaced = prevBound
			}
		}
	}
	if t3Done != nil {
		<-t3Done
		if t3Warning != "" {
			fmt.Fprint(d.stderr, t3Warning)
		}
	}
	sess, err := cl.sessions.StartSession(ctx, &pb.StartSessionRequest{
		Id:              reqID,
		Agent:           c.Agent,
		Model:           strings.TrimSpace(c.Model),
		Project:         c.Project,
		Remote:          remote,
		RepoFiles:       repoFiles,
		Resume:          reqResume,
		T3CodeThreadId:  tid,
		T3CodeThreadUrl: t3Link,
		OmitMemories:    c.OmitMemories,
		OmitSkills:      c.OmitSkills,
	})
	if err != nil {
		return nil, false, err
	}
	d.call.inSession(sess.Id)
	if binds {
		for {
			var winner string
			if err := updateSessionMapIf(path, func(m sessionMap) bool {
				if existing := m.bound(place); existing != "" && existing != prevBound && existing != sess.Id {
					winner = existing
					return false
				}
				if replaced != "" {
					m.unbind(replaced)
				}
				m.bind(place, sess.Id)
				return true
			}); err != nil {
				return nil, false, api.Errorf(api.CodeInternal, "started session %s, but could not bind it to %s: %v", sess.Id, place, err).
					WithSuggestion(fmt.Sprintf("pass -s %s to every command, or set HOTBED_SESSION=%s", sess.Id, sess.Id))
			}
			if winner == "" {
				break
			}
			res, err := cl.sessions.GetSession(ctx, &pb.GetSessionRequest{Id: winner})
			if err != nil {
				if api.CodeOf(err) == api.CodeNotFound {
					// The winning session is already gone; re-claim cleanly.
					prevBound = winner
					continue
				}
				_, _ = cl.sessions.EndSession(ctx, &pb.EndSessionRequest{Id: sess.Id})
				return nil, false, err
			}
			if res.Session.EndedAt != nil {
				// The winning session already ended; re-claim cleanly.
				prevBound = winner
				continue
			}
			// Another concurrent session start already won the race and bound a
			// live session: keep it bound, best-effort end our losing session,
			// and return the winning session.
			_, _ = cl.sessions.EndSession(ctx, &pb.EndSessionRequest{Id: sess.Id})
			if res.Session.Memories == nil && res.Session.Project == sess.Project {
				res.Session.Memories = sess.Memories
			}
			if res.Session.Skills == nil && res.Session.Project == sess.Project {
				res.Session.Skills = sess.Skills
			}
			return res.Session, true, nil
		}
	}
	if replaced != "" {
		if _, err := cl.sessions.EndSession(ctx, &pb.EndSessionRequest{Id: replaced}); err != nil && api.CodeOf(err) != api.CodeNotFound {
			return nil, false, api.Errorf(api.CodeInternal, "started session %s in place of %s, but could not end %s: %v", sess.Id, replaced, replaced, toAPIError(err)).
				WithSuggestion(fmt.Sprintf("hotbed session end -s %s", replaced))
		}
	}
	return sess, alreadyBound, nil
}

// sessionLive says whether the controller has session id and it has not
// ended.
func sessionLive(ctx context.Context, cl clients, id string) (bool, error) {
	res, err := cl.sessions.GetSession(ctx, &pb.GetSessionRequest{Id: id})
	if err != nil {
		if api.CodeOf(err) == api.CodeNotFound {
			return false, nil
		}
		return false, err
	}
	return res.Session.EndedAt == nil, nil
}

type sessionStatusCmd struct {
	controllerClient
	sessionFlag
	T3CodeThreadID string `name:"t3code-thread-id" help:"Look up the most relevant session for this T3 Code thread ID on the controller (live first, then most recently active)."`
}

type sessionStatusResult struct {
	Active             bool                     `json:"active"`
	State              string                   `json:"state"` // "active", "ended", "not_found", "none"
	ID                 string                   `json:"id,omitempty"`
	Source             string                   `json:"source,omitempty"`
	Key                string                   `json:"key,omitempty"`
	Agent              string                   `json:"agent,omitempty"`
	T3CodeThreadID     string                   `json:"t3codeThreadId,omitempty"`
	T3CodeThreadURL    string                   `json:"t3codeThreadUrl,omitempty"`
	StartedAt          int64                    `json:"startedAt,omitempty"`
	LastActiveAt       int64                    `json:"lastActiveAt,omitempty"`
	EndedAt            *int64                   `json:"endedAt,omitempty"`
	EndReason          string                   `json:"endReason,omitempty"`
	IdleSeconds        *int64                   `json:"idleSeconds,omitempty"`
	IdleTimeoutSeconds int64                    `json:"idleTimeoutSeconds,omitempty"`
	ExpiresInSeconds   *int64                   `json:"expiresInSeconds,omitempty"`
	Priority           int32                    `json:"priority,omitempty"`
	PriorityApproval   string                   `json:"priorityApproval,omitempty"`
	Schedule           string                   `json:"schedule,omitempty"`
	ScheduleRunning    bool                     `json:"scheduleRunning,omitempty"`
	CockpitURL         string                   `json:"cockpitUrl,omitempty"`
	LiveCommands       int                      `json:"liveCommands"`
	Workspaces         []sessionWorkspaceStatus `json:"workspaces"`
	Commands           []sessionCommandStatus   `json:"commands"`
}

type sessionWorkspaceStatus struct {
	ID         string              `json:"id"`
	Project    string              `json:"project,omitempty"`
	Node       string              `json:"node,omitempty"`
	NodeID     string              `json:"nodeId"`
	State      string              `json:"state"`
	BaseID     string              `json:"baseId,omitempty"`
	Repos      []*pb.WorkspaceRepo `json:"repos,omitempty"`
	SyncHost   string              `json:"syncHost,omitempty"`
	Reason     string              `json:"reason,omitempty"`
	CreatedAt  int64               `json:"createdAt,omitempty"`
	ReleasedAt *int64              `json:"releasedAt,omitempty"`
	CockpitURL string              `json:"cockpitUrl,omitempty"`
	Throwaway  bool                `json:"throwaway,omitempty"`
}

type sessionCommandProgress struct {
	Status     string   `json:"status,omitempty"`
	Percent    *float64 `json:"percent,omitempty"`
	Done       *int64   `json:"done,omitempty"`
	Total      *int64   `json:"total,omitempty"`
	ETASeconds *int64   `json:"etaSeconds,omitempty"`
	UpdatedAt  int64    `json:"updatedAt,omitempty"`
}

func commandProgressStatus(p *pb.CommandProgress) *sessionCommandProgress {
	if p == nil {
		return nil
	}
	return &sessionCommandProgress{
		Status:     p.Status,
		Percent:    p.Percent,
		Done:       p.Done,
		Total:      p.Total,
		ETASeconds: p.EtaSeconds,
		UpdatedAt:  p.UpdatedAt,
	}
}

type sessionCommandStatus struct {
	ID          string                  `json:"id"`
	WorkspaceID string                  `json:"workspaceId"`
	Node        string                  `json:"node,omitempty"`
	Description string                  `json:"description,omitempty"`
	Argv        string                  `json:"argv"`
	Kind        string                  `json:"kind,omitempty"`
	State       string                  `json:"state"`
	ExitCode    *int32                  `json:"exitCode,omitempty"`
	URL         string                  `json:"url,omitempty"`
	Reason      string                  `json:"reason,omitempty"`
	Progress    *sessionCommandProgress `json:"progress,omitempty"`
	QueuedAt    int64                   `json:"queuedAt,omitempty"`
	StartedAt   *int64                  `json:"startedAt,omitempty"`
	EndedAt     *int64                  `json:"endedAt,omitempty"`
	CockpitURL  string                  `json:"cockpitUrl,omitempty"`
}

func (c *sessionStatusCmd) Exec(ctx context.Context, d deps) (any, error) {
	var (
		binding sessionBinding
		req     *pb.GetSessionRequest
	)
	if tid := strings.TrimSpace(c.T3CodeThreadID); tid != "" {
		if s := strings.TrimSpace(c.Session); s != "" && s != d.env("HOTBED_SESSION") {
			return nil, api.Errorf(api.CodeInvalidArgs, "--session and --t3code-thread-id can't be used together")
		}
		binding = sessionBinding{Source: "t3code-thread", Key: tid}
		req = &pb.GetSessionRequest{T3CodeThreadId: tid}
	} else {
		var found bool
		var err error
		binding, found, err = c.sessionFlag.lookupBinding(ctx, d)
		if err != nil {
			return nil, err
		}
		if !found {
			return sessionStatusResult{
				Active:     false,
				State:      "none",
				Workspaces: []sessionWorkspaceStatus{},
				Commands:   []sessionCommandStatus{},
			}, nil
		}
		req = &pb.GetSessionRequest{Id: binding.ID}
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	res, err := cl.sessions.GetSession(ctx, req)
	if err != nil {
		if api.CodeOf(err) == api.CodeNotFound && (binding.Source == "thread" || binding.Source == "worktree") {
			return sessionStatusResult{
				Active:     false,
				State:      "not_found",
				ID:         binding.ID,
				Source:     binding.Source,
				Key:        binding.Key,
				Workspaces: []sessionWorkspaceStatus{},
				Commands:   []sessionCommandStatus{},
			}, nil
		}
		return nil, err
	}
	sess := res.Session
	out := sessionStatusResult{
		Active:             sess.EndedAt == nil,
		State:              "active",
		ID:                 sess.Id,
		Source:             binding.Source,
		Key:                binding.Key,
		Agent:              sess.Agent,
		T3CodeThreadID:     sess.T3CodeThreadId,
		T3CodeThreadURL:    sess.T3CodeThreadUrl,
		StartedAt:          sess.StartedAt,
		LastActiveAt:       sess.LastActiveAt,
		EndedAt:            sess.EndedAt,
		EndReason:          sess.EndReason,
		IdleTimeoutSeconds: res.IdleTimeoutSeconds,
		Priority:           sess.Priority,
		PriorityApproval:   sess.PriorityApproval,
		Schedule:           sess.Schedule,
		ScheduleRunning:    sess.ScheduleRunning,
		CockpitURL:         d.cockpit.session(sess.Id),
		Workspaces:         make([]sessionWorkspaceStatus, 0, len(sess.Workspaces)),
		Commands:           make([]sessionCommandStatus, 0, len(res.Commands)),
	}
	if sess.EndedAt != nil {
		out.State = "ended"
	} else {
		idleSec := max(int64(0), (res.Now-sess.LastActiveAt)/1000)
		out.IdleSeconds = &idleSec
		if !sess.ScheduleRunning && res.IdleTimeoutSeconds > 0 {
			exp := max(int64(0), res.IdleTimeoutSeconds-idleSec)
			out.ExpiresInSeconds = &exp
		}
	}
	liveWS := make(map[string]*pb.Workspace, len(res.Workspaces))
	for _, ws := range res.Workspaces {
		liveWS[ws.Id] = ws
	}
	seen := make(map[string]bool, len(sess.Workspaces))
	for _, sw := range sess.Workspaces {
		seen[sw.Id] = true
		if ws, ok := liveWS[sw.Id]; ok {
			out.Workspaces = append(out.Workspaces, liveWorkspaceStatus(ws, res.NodeHosts, d.cockpit))
			continue
		}
		state := "released"
		if sw.ReleasedAt == nil {
			state = "unknown"
		}
		out.Workspaces = append(out.Workspaces, sessionWorkspaceStatus{
			ID:         sw.Id,
			Project:    sess.Project,
			Node:       res.NodeHosts[sw.NodeId],
			NodeID:     sw.NodeId,
			State:      state,
			CreatedAt:  sw.CreatedAt,
			ReleasedAt: sw.ReleasedAt,
			CockpitURL: d.cockpit.workspace(sw.Id),
		})
	}
	for _, ws := range res.Workspaces {
		if seen[ws.Id] {
			continue
		}
		out.Workspaces = append(out.Workspaces, liveWorkspaceStatus(ws, res.NodeHosts, d.cockpit))
	}
	for _, cmd := range res.Commands {
		if api.Live(cmd.State) {
			out.LiveCommands++
		}
		out.Commands = append(out.Commands, sessionCommandStatus{
			ID:          cmd.Id,
			WorkspaceID: cmd.WorkspaceId,
			Node:        res.NodeHosts[cmd.NodeId],
			Description: cmd.Description,
			Argv:        cmd.Argv,
			Kind:        cmd.Kind,
			State:       enumWord(cmd.State),
			ExitCode:    cmd.ExitCode,
			URL:         cmd.Url,
			Reason:      cmd.Reason,
			Progress:    commandProgressStatus(cmd.Progress),
			QueuedAt:    cmd.QueuedAt,
			StartedAt:   cmd.StartedAt,
			EndedAt:     cmd.EndedAt,
			CockpitURL:  d.cockpit.command(cmd.Id),
		})
	}
	return out, nil
}

// liveWorkspaceStatus is a workspace its node still has, as session status
// shows it.
func liveWorkspaceStatus(ws *pb.Workspace, nodeHosts map[string]string, c cockpit) sessionWorkspaceStatus {
	return sessionWorkspaceStatus{
		ID:         ws.Id,
		Project:    ws.Project,
		Node:       nodeHosts[ws.NodeId],
		NodeID:     ws.NodeId,
		State:      enumWord(ws.State),
		BaseID:     ws.BaseId,
		Repos:      ws.Repos,
		SyncHost:   ws.SyncHost,
		Reason:     ws.Reason,
		CreatedAt:  ws.CreatedAt,
		CockpitURL: c.workspace(ws.Id),
		Throwaway:  ws.Throwaway,
	}
}

type sessionCurrentCmd struct {
	sessionFlag
}

func (c *sessionCurrentCmd) Exec(ctx context.Context, d deps) (any, error) {
	return c.sessionFlag.resolveBinding(ctx, d)
}

type sessionLsCmd struct {
	controllerClient
	sessionFlag
	projectFlag
	AllProjects    bool   `help:"Every project's sessions."`
	Ended          bool   `help:"Those that ended in the last day too."`
	T3CodeThreadID string `name:"t3code-thread-id" help:"Only sessions associated with this T3 Code thread ID."`
}

func (c *sessionLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	sc, err := c.listing(ctx, d, c.sessionFlag, c.AllProjects)
	if err != nil {
		return nil, err
	}
	req := &pb.ListSessionsRequest{
		SessionId:      sc.session,
		Remote:         sc.remote,
		Ended:          c.Ended,
		T3CodeThreadId: strings.TrimSpace(c.T3CodeThreadID),
	}
	switch {
	case sc.all:
		req.Scope = &pb.ListSessionsRequest_AllProjects{AllProjects: true}
	case sc.project != "":
		req.Scope = &pb.ListSessionsRequest_Project{Project: sc.project}
	}
	return cl.sessions.ListSessions(ctx, req)
}

type sessionSearchCmd struct {
	controllerClient
	ThreadID       string `arg:"" optional:"" name:"thread-id" help:"The T3 Code thread ID to search for (default: --t3code-thread-id or T3CODE_THREAD_ID)."`
	T3CodeThreadID string `name:"t3code-thread-id" help:"The T3 Code thread ID to search for (default: T3CODE_THREAD_ID)."`
	Project        string `short:"p" help:"Only sessions in this project (default: every project)."`
	Live           bool   `help:"Only live (not yet ended) sessions."`
	Limit          *int32 `short:"n" help:"At most this many matching sessions (default 50; 0 for every one)."`
}

func (c *sessionSearchCmd) Exec(ctx context.Context, d deps) (any, error) {
	tid := strings.TrimSpace(c.ThreadID)
	flagTID := strings.TrimSpace(c.T3CodeThreadID)
	if tid != "" && flagTID != "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "give the T3 Code thread ID either as an argument or with --t3code-thread-id, not both")
	}
	if tid == "" {
		tid = flagTID
	}
	if tid == "" {
		tid = d.t3codeThreadID()
	}
	if tid == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "no T3 Code thread ID specified and T3CODE_THREAD_ID is not set").
			WithSuggestion("pass a T3 Code thread ID: hotbed session search THREAD_ID")
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.sessions.SearchSessions(ctx, &pb.SearchSessionsRequest{
		T3CodeThreadId: tid,
		Project:        strings.TrimSpace(c.Project),
		LiveOnly:       c.Live,
		Limit:          c.Limit,
	})
}

type sessionPriorityCmd struct {
	controllerClient
	sessionFlag
	Level    string `arg:"" help:"low (-10), normal (0), high (10), urgent (20), or an integer from -100 to 100. A session's commands go ahead of those of every session with a lower one, whatever --priority those ran with; nothing running is preempted."`
	Approved string `placeholder:"WORDS" help:"How the user approved raising it, in their words: required to raise it above normal and above what it is. Never pass it unless the user said yes to this session's priority."`
}

func (c *sessionPriorityCmd) Exec(ctx context.Context, d deps) (any, error) {
	priority, err := parsePriority(c.Level)
	if err != nil {
		return nil, err
	}
	sessID, err := c.sessionFlag.resolve(ctx, d)
	if err != nil {
		return nil, err
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	return cl.sessions.SetSessionPriority(ctx, &pb.SetSessionPriorityRequest{Id: sessID, Priority: priority, Approval: c.Approved})
}

type sessionEndCmd struct {
	controllerClient
	sessionFlag
}

func (c *sessionEndCmd) Exec(ctx context.Context, d deps) (any, error) {
	sessID, err := c.sessionFlag.resolve(ctx, d)
	if err != nil {
		return nil, err
	}
	cl, err := c.clients(d.http)
	if err != nil {
		return nil, err
	}
	res, err := cl.sessions.EndSession(ctx, &pb.EndSessionRequest{Id: sessID})
	if err != nil {
		return nil, err
	}
	if err := unbindSession(d, sessID); err != nil {
		return nil, api.Errorf(api.CodeInternal, "ended session %s, but could not clear its binding in %s: %v", sessID, tildePath(sessionsFilePath(d)), err)
	}
	return res, nil
}

// waitReady waits for a preparing workspace (its base being pulled and
// freshened) to be ready, watching it on its worker and saying what it waits
// for on stderr.
func waitReady(ctx context.Context, w workerClients, ws *pb.Workspace, stderr io.Writer) (*pb.Workspace, error) {
	// The worker's copy lacks what the controller filled in.
	node, project := ws.Node, ws.Project
	where := ""
	if node != "" {
		where = " on " + node
	}
	updateWaitPhase := func(reason string) {
		if reason != "" {
			startupPhase(stderr, "waiting for workspace %s%s (%s)", ws.Id, where, reason)
		} else {
			startupPhase(stderr, "waiting for workspace %s%s to be ready", ws.Id, where)
		}
	}
	updateWaitPhase(ws.Reason)
	defer func() {
		if ws == nil {
			return
		}
		ws.Node = node
		if ws.Project == "" {
			ws.Project = project
		}
	}()
	said := ""
	var lost time.Time // when the watch first dropped, of the drops since it last worked
	for ws.State == pb.WorkspaceState_WORKSPACE_STATE_PREPARING {
		in, err := w.stream.WatchWorkspace(ctx, &pb.WatchWorkspaceRequest{Id: ws.Id})
		if err == nil {
			for ws.State == pb.WorkspaceState_WORKSPACE_STATE_PREPARING {
				updateWaitPhase(ws.Reason)
				if ws.Reason != "" && ws.Reason != said {
					fmt.Fprintf(stderr, "hotbed: %s%s is preparing: %s\n", ws.Id, where, ws.Reason)
					said = ws.Reason
				}
				var next *pb.Workspace
				if next, err = in.Receive(); err != nil {
					break
				}
				reconnected := !lost.IsZero()
				ws, lost = next, time.Time{}
				if reconnected && ws.State == pb.WorkspaceState_WORKSPACE_STATE_PREPARING {
					// Re-announce current status after a dropped watch so the user
					// sees the watch recovered and what setup/freshen step is active (#20858).
					said = ""
					if ws.Reason == "" {
						fmt.Fprintf(stderr, "hotbed: reconnected watch of %s%s (still preparing)\n", ws.Id, where)
					}
				}
			}
			in.Close()
		}
		if ws.State != pb.WorkspaceState_WORKSPACE_STATE_PREPARING {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The watch ends while the workspace still prepares when the controller or its
		// worker restarts (a deploy): watch again, unless the workspace is gone or the
		// cluster stays out of reach.
		if e := api.FromConnect(err); e != nil && e.Code == api.CodeNotFound {
			return nil, e
		}
		switch {
		case lost.IsZero():
			lost = time.Now()
			fmt.Fprintf(stderr, "hotbed: lost the watch of %s (%v); watching again\n", ws.Id, err)
		case time.Since(lost) > 2*time.Minute:
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if ws.State == pb.WorkspaceState_WORKSPACE_STATE_RELEASED {
		return nil, api.Errorf(api.CodeNotFound, "workspace %s was released while it prepared", ws.Id)
	}
	if ws.State != pb.WorkspaceState_WORKSPACE_STATE_FAILED && ws.Reason != "" {
		fmt.Fprintf(stderr, "hotbed: warning: %s %s\n", ws.Id, ws.Reason)
	}
	if ws.State == pb.WorkspaceState_WORKSPACE_STATE_FAILED {
		suggestion := ws.Suggestion
		if suggestion == "" {
			suggestion = reposteps.FixFailed
		}
		return nil, api.Errorf(api.CodeWorkspaceFailed, "workspace %s failed: %s", ws.Id, ws.Reason).WithSuggestion(suggestion)
	}
	return ws, nil
}

// watchSession returns the session's first update with events (or its end),
// or how it stands when the watch times out.
func watchSession(ctx context.Context, stream clients, req *pb.WatchSessionRequest) (*pb.SessionEvents, error) {
	in, err := stream.sessions.WatchSession(ctx, req)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	var last *pb.SessionEvents
	for {
		res, err := in.Receive()
		if err != nil && last != nil && (errors.Is(err, io.EOF) || api.FromConnect(err).Retryable) {
			// Its two minutes are up, or the controller went away under it
			// (a restart, or a deploy that cut the watch off without a word,
			// which api.HearKeepalives hears): nothing happened yet; the
			// next wait goes on.
			return last, nil
		}
		if err != nil {
			return nil, err
		}
		if len(res.Events) > 0 || res.Ended {
			return res, nil
		}
		last = res
	}
}
