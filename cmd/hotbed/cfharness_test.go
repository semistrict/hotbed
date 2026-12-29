package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/cfbundle"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/update"
)

// The cf-controller harness pool: a small pool of local Miniflare (workerd)
// instances shared across the test binary, giving each cluster its own
// isolated SQLite Durable Object via the X-Hotbed-Test-DO header while
// bounding active clusters per workerd event loop so high-core hosts do not
// stall workerd under parallel -race runs (board #17239).
const clustersPerHarness = 3

type harnessSlot struct {
	mu   sync.Mutex
	inst *cfbundle.Harness
	err  error
}

var (
	harnessPoolOnce sync.Once
	harnessBootMu   sync.Mutex // serialize workerd launches so cold page-ins do not thrash
	harnessPool     []*harnessSlot
	harnessSlotCh   chan *harnessSlot
	harnessSeq      atomic.Int64
)

func initHarnessPool() {
	harnessPoolOnce.Do(func() {
		n := min(max(goruntime.GOMAXPROCS(0)/4, 1), 4)
		harnessPool = make([]*harnessSlot, n)
		for i := range n {
			harnessPool[i] = &harnessSlot{}
		}
		harnessSlotCh = make(chan *harnessSlot, n*clustersPerHarness)
		// Interleave slots so concurrent tests spread evenly across harnesses
		// while sequential tests only boot harness 0.
		for range clustersPerHarness {
			for _, s := range harnessPool {
				harnessSlotCh <- s
			}
		}
	})
}

func (s *harnessSlot) get() (*cfbundle.Harness, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inst != nil || s.err != nil {
		return s.inst, s.err
	}
	harnessBootMu.Lock()
	defer harnessBootMu.Unlock()
	s.inst, s.err = cfbundle.StartHarness(context.Background(), cfbundle.HarnessOptions{})
	return s.inst, s.err
}

// acquireCFHarness checks out one cluster slot on a pooled workerd harness.
// The caller must invoke the returned release func after the cluster stops.
func acquireCFHarness() (*cfbundle.Harness, func(), error) {
	initHarnessPool()
	slot := <-harnessSlotCh
	h, err := slot.get()
	if err != nil {
		harnessSlotCh <- slot
		return nil, nil, err
	}
	var once sync.Once
	return h, func() {
		once.Do(func() { harnessSlotCh <- slot })
	}, nil
}

func stopCFHarness() {
	var wg sync.WaitGroup
	for _, s := range harnessPool {
		s.mu.Lock()
		h := s.inst
		s.inst = nil
		s.mu.Unlock()
		if h == nil {
			continue
		}
		wg.Add(1)
		go func(h *cfbundle.Harness) {
			defer wg.Done()
			if err := h.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "stop the cf-controller harness: %v\n", err)
			}
		}(h)
	}
	wg.Wait()
}

// testServerConfig replaces controller.ServerConfig in clusterOpts.server.
type testServerConfig struct {
	WakeWait time.Duration
	// ReconnectWait is how long the controller waits for a disconnected
	// worker before a call to it fails (default 5s).
	ReconnectWait        time.Duration
	AllowLocalRepos      *bool
	Builds               *buildCache
	Build                int64
	UpdatesRepo          string
	UpdatesAPIBase       string
	UpdatesDownloadBase  string
	UpdatesToken         string
	ControllerBuild      int64
	ControllerCommit     string
	ControllerSha256Sums string
}

type mockBuildPayload struct {
	Number int64                       `json:"number"`
	Assets map[string]mockAssetPayload `json:"assets"`
}

type mockAssetPayload struct {
	SHA256        string `json:"sha256"`
	ContentBase64 string `json:"contentBase64"`
}

func buildMockPayload(cache *buildCache, buildNum int64) (*mockBuildPayload, error) {
	assets := make(map[string]mockAssetPayload, len(update.Platforms))
	for _, p := range update.Platforms {
		path := filepath.Join(cache.Dir, fmt.Sprintf("%d", buildNum), p.Asset())
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read cached build %d asset %s: %w", buildNum, p.Asset(), err)
		}
		sum := sha256.Sum256(b)
		assets[p.Asset()] = mockAssetPayload{
			SHA256:        hex.EncodeToString(sum[:]),
			ContentBase64: base64.StdEncoding.EncodeToString(b),
		}
	}
	return &mockBuildPayload{Number: buildNum, Assets: assets}, nil
}

// testServer drives controller maintenance hooks on the test DO.
type testServer struct {
	h      *cfbundle.Harness
	doName string
}

func (s *testServer) ReapIdle(ctx context.Context) error {
	return s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/reap-idle", map[string]any{}, nil)
}

func (s *testServer) TickSchedules(ctx context.Context) error {
	return s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/tick-schedules", map[string]any{}, nil)
}

func (s *testServer) TickBoard(ctx context.Context) error {
	return s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/tick-board", map[string]any{}, nil)
}

// testStore inspects and seeds state in the test DO via /__test/* endpoints.
type testStore struct {
	h      *cfbundle.Harness
	doName string
}

var unmarshalProto = protojson.UnmarshalOptions{DiscardUnknown: true}

func unmarshalRawProto(raw json.RawMessage, m proto.Message) error {
	return unmarshalProto.Unmarshal(raw, m)
}

func (s *testStore) ConnectedWorkers(ctx context.Context) ([]string, error) {
	var res struct {
		NodeIDs []string `json:"nodeIds"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=connectedWorkers", nil, &res); err != nil {
		return nil, err
	}
	return res.NodeIDs, nil
}

func (s *testStore) LogDaemon(ctx context.Context, level, msg string, attrs map[string]any, at time.Time) error {
	payload := map[string]any{
		"level": level,
		"msg":   msg,
	}
	if len(attrs) > 0 {
		payload["attrs"] = attrs
	}
	if !at.IsZero() {
		payload["at"] = at.UnixMilli()
	}
	return s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/daemon-log", payload, nil)
}

func (s *testStore) AddProject(ctx context.Context, name string, remotes []string, stamp *pb.Stamp) (*pb.Project, error) {
	proj := map[string]any{
		"name":    name,
		"remotes": remotes,
	}
	if stamp != nil {
		if stamp.At > 0 {
			proj["at"] = stamp.At
		}
		if stamp.Reason != "" {
			proj["reason"] = stamp.Reason
		}
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"project": proj}, nil); err != nil {
		return nil, err
	}
	return &pb.Project{Name: name, Repos: remotes}, nil
}

func (s *testStore) StartSession(ctx context.Context, id, agent, project, t3codeThreadID string, at time.Time) (*pb.Session, error) {
	sess := map[string]any{
		"id":             id,
		"agent":          agent,
		"project":        project,
		"t3codeThreadId": t3codeThreadID,
	}
	if !at.IsZero() {
		sess["at"] = at.UnixMilli()
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"session": sess}, nil); err != nil {
		return nil, err
	}
	return &pb.Session{Id: id, Agent: agent, Project: project}, nil
}

func (s *testStore) AddWorkspace(ctx context.Context, id, sessionID, nodeID, agent string, at time.Time) error {
	ws := map[string]any{
		"id":        id,
		"sessionId": sessionID,
		"nodeId":    nodeID,
		"agent":     agent,
	}
	if !at.IsZero() {
		ws["at"] = at.UnixMilli()
	}
	return s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"workspace": ws}, nil)
}

func (s *testStore) AddRun(ctx context.Context, run *pb.ScheduledRun) error {
	r := map[string]any{
		"schedule":  run.Schedule,
		"sessionId": run.SessionId,
		"startedAt": run.StartedAt,
		"outcome":   int32(run.Outcome),
	}
	if run.SlotAt != nil {
		r["slotAt"] = run.GetSlotAt()
	}
	return s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"run": r}, nil)
}

func (s *testStore) SeedQuestions(ctx context.Context, req *pb.AddQuestionsRequest) ([]*pb.Question, error) {
	prompts := make([]json.RawMessage, len(req.Questions))
	for i, p := range req.Questions {
		b, err := protojson.Marshal(p)
		if err != nil {
			return nil, err
		}
		prompts[i] = b
	}
	q := map[string]any{
		"sessionId":      req.SessionId,
		"repo":           req.Repo,
		"t3codeThreadId": req.T3CodeThreadId,
		"noAnswerWake":   req.NoAnswerWake,
		"answered":       req.Answered,
		"prompts":        prompts,
	}
	if req.AskedFrom != nil {
		b, err := protojson.Marshal(req.AskedFrom)
		if err != nil {
			return nil, err
		}
		q["askedFrom"] = json.RawMessage(b)
	}
	var res struct {
		Questions []json.RawMessage `json:"questions"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"questions": q}, &res); err != nil {
		return nil, err
	}
	out := make([]*pb.Question, len(res.Questions))
	for i, raw := range res.Questions {
		item := &pb.Question{}
		if err := unmarshalRawProto(raw, item); err != nil {
			return nil, err
		}
		out[i] = item
	}
	return out, nil
}

func (s *testStore) SeedReview(ctx context.Context, review map[string]any) (*pb.Review, error) {
	var res struct {
		Review json.RawMessage `json:"review"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"review": review}, &res); err != nil {
		return nil, err
	}
	out := &pb.Review{}
	if err := unmarshalRawProto(res.Review, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *testStore) SeedAgent(ctx context.Context, agent map[string]any) (*pb.PersistentAgent, error) {
	var res struct {
		Agent json.RawMessage `json:"agent"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"agent": agent}, &res); err != nil {
		return nil, err
	}
	out := &pb.PersistentAgent{}
	if err := unmarshalRawProto(res.Agent, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *testStore) SeedAgentMessage(ctx context.Context, msg map[string]any) (*pb.PersistentAgentMessage, error) {
	var res struct {
		AgentMessage json.RawMessage `json:"agentMessage"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"agentMessage": msg}, &res); err != nil {
		return nil, err
	}
	out := &pb.PersistentAgentMessage{}
	if err := unmarshalRawProto(res.AgentMessage, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *testStore) SeedAgentMemory(ctx context.Context, mem map[string]any) (*pb.Memory, error) {
	var res struct {
		AgentMemory json.RawMessage `json:"agentMemory"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodPost, "/__test/seed", map[string]any{"agentMemory": mem}, &res); err != nil {
		return nil, err
	}
	out := &pb.Memory{}
	if err := unmarshalRawProto(res.AgentMemory, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *testStore) Session(ctx context.Context, id string) (*pb.Session, error) {
	var res struct {
		Found bool            `json:"found"`
		Data  json.RawMessage `json:"data"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=session&id="+url.QueryEscape(id), nil, &res); err != nil {
		return nil, err
	}
	if !res.Found {
		return nil, fmt.Errorf("session %s not found", id)
	}
	out := &pb.Session{}
	if err := unmarshalRawProto(res.Data, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *testStore) SessionEvents(ctx context.Context, session string, after int64) ([]*pb.SessionEvent, error) {
	var res struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=sessionEvents&id="+url.QueryEscape(session), nil, &res); err != nil {
		return nil, err
	}
	out := make([]*pb.SessionEvent, 0, len(res.Data))
	for _, raw := range res.Data {
		ev := &pb.SessionEvent{}
		if err := unmarshalRawProto(raw, ev); err != nil {
			return nil, err
		}
		if ev.Seq > after {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (s *testStore) NodeView(ctx context.Context, nodeID string) (*pb.Checkpoint, error) {
	var res struct {
		Seq        int64             `json:"seq"`
		Bases      []json.RawMessage `json:"bases"`
		Workspaces []json.RawMessage `json:"workspaces"`
		Commands   []json.RawMessage `json:"commands"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=nodeView&id="+url.QueryEscape(nodeID), nil, &res); err != nil {
		return nil, err
	}
	cp := &pb.Checkpoint{Seq: res.Seq}
	for _, raw := range res.Bases {
		b := &pb.Base{}
		if err := unmarshalRawProto(raw, b); err != nil {
			return nil, err
		}
		cp.Bases = append(cp.Bases, b)
	}
	for _, raw := range res.Workspaces {
		w := &pb.Workspace{}
		if err := unmarshalRawProto(raw, w); err != nil {
			return nil, err
		}
		cp.Workspaces = append(cp.Workspaces, w)
	}
	for _, raw := range res.Commands {
		c := &pb.Command{}
		if err := unmarshalRawProto(raw, c); err != nil {
			return nil, err
		}
		cp.Commands = append(cp.Commands, c)
	}
	return cp, nil
}

func (s *testStore) Finished(ctx context.Context, id string) (*pb.FinishedCommand, bool, error) {
	var res struct {
		Found bool            `json:"found"`
		Data  json.RawMessage `json:"data"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=finished&id="+url.QueryEscape(id), nil, &res); err != nil {
		return nil, false, err
	}
	if !res.Found {
		return nil, false, nil
	}
	out := &pb.FinishedCommand{}
	if err := unmarshalRawProto(res.Data, out); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func (s *testStore) History(ctx context.Context, since time.Time) ([]*pb.FinishedCommand, error) {
	var res struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=history", nil, &res); err != nil {
		return nil, err
	}
	sinceMs := int64(0)
	if !since.IsZero() {
		sinceMs = since.UnixMilli()
	}
	out := make([]*pb.FinishedCommand, 0, len(res.Data))
	for _, raw := range res.Data {
		f := &pb.FinishedCommand{}
		if err := unmarshalRawProto(raw, f); err != nil {
			return nil, err
		}
		if sinceMs == 0 || f.EndedAt >= sinceMs {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *testStore) CommandProfile(ctx context.Context, id string) (*pb.CommandProfile, bool, error) {
	var res struct {
		Found bool            `json:"found"`
		Data  json.RawMessage `json:"data"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=commandProfile&id="+url.QueryEscape(id), nil, &res); err != nil {
		return nil, false, err
	}
	if !res.Found {
		return nil, false, nil
	}
	out := &pb.CommandProfile{}
	if err := unmarshalRawProto(res.Data, out); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func (s *testStore) BaseByCommand(ctx context.Context, cmdID string) (string, *pb.Base, bool, error) {
	var res struct {
		Found  bool            `json:"found"`
		NodeID string          `json:"nodeId"`
		Base   json.RawMessage `json:"base"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=baseByCommand&id="+url.QueryEscape(cmdID), nil, &res); err != nil {
		return "", nil, false, err
	}
	if !res.Found {
		return "", nil, false, nil
	}
	b := &pb.Base{}
	if err := unmarshalRawProto(res.Base, b); err != nil {
		return "", nil, false, err
	}
	return res.NodeID, b, true, nil
}

func (s *testStore) Command(ctx context.Context, id string) (string, string, error) {
	var res struct {
		Found   bool   `json:"found"`
		Session string `json:"session"`
		Node    string `json:"node"`
	}
	if err := s.h.DoJSON(ctx, s.doName, http.MethodGet, "/__test/inspect?kind=command&id="+url.QueryEscape(id), nil, &res); err != nil {
		return "", "", err
	}
	if !res.Found {
		return "", "", fmt.Errorf("command %s not found", id)
	}
	return res.Session, res.Node, nil
}
