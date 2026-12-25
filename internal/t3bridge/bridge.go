package t3bridge

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	DefaultDebounce        = 5 * time.Second
	DefaultPollInterval    = 3 * time.Second
	DefaultMaxErrorBackoff = 60 * time.Second
)

// EventKind identifies a WebSocket stream event delivered to the bridge state machine.
type EventKind int

const (
	EventSnapshot EventKind = iota + 1
	EventUpdate
	EventDisconnected
	EventIntervention
	EventMemory
	EventAgent
	EventAgentMessage
	EventReview
	EventCIFailure
	EventThreadLaunch
)

// Event is an input from the controller WebSocket stream into Bridge.
type Event struct {
	Kind          EventKind
	EventName     string
	Questions     []*pb.Question
	AgentMessages []*pb.AgentMessageBridgeNotice
	ReviewBatches []*pb.ReviewBridgeNotice
	Intervention  *InterventionNotice
	Memory        *pb.MemoryBridgeNotice
	Agent         *pb.AgentBridgeNotice
	AgentMessage  *pb.AgentMessageBridgeNotice
	Review        *pb.ReviewBridgeNotice
	CIFailure     *pb.CIFailureBridgeNotice
}

// Status summarizes live bridge state for observers such as hotbed daemon / menubar.
type Status struct {
	Connected        bool      `json:"connected"`
	PendingQuestions int       `json:"pendingQuestions"`
	TrackedQuestions int       `json:"trackedQuestions"`
	LastWakeAt       time.Time `json:"lastWakeAt,omitempty"`
	LastWakeThread   string    `json:"lastWakeThread,omitempty"`
	LastWakeIDs      []int32   `json:"lastWakeIds,omitempty"`
	LastError        string    `json:"lastError,omitempty"`
}

// Config configures a Bridge instance.
type Config struct {
	ControllerURL   string
	TokenFunc       func(ctx context.Context) (string, error)
	HTTPClient      *http.Client
	T3              T3Client
	State           *StateStore
	Debounce        time.Duration
	PollInterval    time.Duration
	MaxErrorBackoff time.Duration
	LaunchRetry     time.Duration
	PingInterval    time.Duration
	ReadTimeout     time.Duration
	Logger          *slog.Logger
	Now             func() time.Time
	OnStatus        func(Status)
}

// dial connects to the controller's API, as host when given.
func (cfg Config) dial(ctx context.Context, host string) (*connect.Client, error) {
	var token string
	if cfg.TokenFunc != nil {
		var err error
		if token, err = cfg.TokenFunc(ctx); err != nil {
			return nil, err
		}
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	return api.Dial(cfg.ControllerURL, api.DefaultPort, hc, api.AuthInterceptor(token, "", host))
}

type threadWork struct {
	debounceUntil       time.Time
	memoryDebounceUntil time.Time
	agentDebounceUntil  time.Time
	directMessageDue    time.Time
	reviewDue           time.Time
	ciDue               time.Time
	ci                  map[string]pendingCIFailure
	timer               *time.Timer
	timerSeq            uint64
	inFlight            bool
	ignored             bool
	errBackoff          time.Duration
}

type timerFire struct {
	threadID string
	seq      uint64
}

type workerResultKind int

const (
	workerResStatus workerResultKind = iota + 1
	workerResSent
)

type workerResult struct {
	kind          workerResultKind
	threadID      string
	status        ThreadState
	batch         []*pb.Question
	interventions []*InterventionNotice
	memories      []*MemoryDelivery
	agents        []*AgentDelivery
	agentMessages []*AgentMessageDelivery
	reviews       []*ReviewDelivery
	ci            []*pb.CIFailureBridgeNotice
	ciSkipped     bool
	err           error
}

// Bridge tracks Hotbed question outbox updates, external command
// interventions, and newly deliverable memories for T3 Code threads and
// delivers debounced, deduplicated messages via the local T3 CLI.
type Bridge struct {
	cfg Config
	log *slog.Logger
	now func() time.Time

	events     chan Event
	timerFires chan timerFire
	workerDone chan workerResult
	done       chan struct{}
	doneOnce   sync.Once

	// Actor-owned state (accessed only inside RunLoop).
	connected             bool
	outbox                map[int32]*pb.Question
	notified              map[int32]int64
	pendingInterventions  map[string]*InterventionNotice
	notifiedInterventions map[string]int64
	pendingMemories       map[string]*MemoryDelivery
	notifiedMemories      map[string]int64
	pendingAgents         map[string]*AgentDelivery
	notifiedAgents        map[string]int64
	pendingAgentMessages  map[string]*AgentMessageDelivery
	notifiedAgentMessages map[string]int64
	pendingReviews        map[string]*ReviewDelivery
	notifiedReviews       map[string]int64
	notifiedCI            map[string]int64
	threads               map[string]*threadWork
	lastWakeAt            time.Time
	lastWakeThread        string
	lastWakeIDs           []int32
	lastError             string
	workerWG              sync.WaitGroup

	launches *launcher
}

// New constructs a Bridge and loads persisted notified revisions from cfg.State.
func New(cfg Config) (*Bridge, error) {
	if cfg.T3 == nil {
		return nil, errors.New("t3bridge: T3 client is required")
	}
	if cfg.Debounce <= 0 {
		cfg.Debounce = DefaultDebounce
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.MaxErrorBackoff <= 0 {
		cfg.MaxErrorBackoff = DefaultMaxErrorBackoff
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	stateData := StateData{
		Questions:     map[int32]int64{},
		Interventions: map[string]int64{},
		Memories:      map[string]int64{},
		Agents:        map[string]int64{},
		AgentMessages: map[string]int64{},
		Reviews:       map[string]int64{},
		CI:            map[string]int64{},
	}
	if cfg.State != nil {
		loaded, err := cfg.State.LoadAll()
		if err != nil {
			return nil, err
		}
		stateData = loaded
	}

	return &Bridge{
		cfg:                   cfg,
		log:                   log,
		now:                   nowFn,
		events:                make(chan Event, 128),
		timerFires:            make(chan timerFire, 128),
		workerDone:            make(chan workerResult, 128),
		done:                  make(chan struct{}),
		outbox:                map[int32]*pb.Question{},
		notified:              stateData.Questions,
		pendingInterventions:  map[string]*InterventionNotice{},
		notifiedInterventions: stateData.Interventions,
		pendingMemories:       map[string]*MemoryDelivery{},
		notifiedMemories:      stateData.Memories,
		pendingAgents:         map[string]*AgentDelivery{},
		notifiedAgents:        stateData.Agents,
		pendingAgentMessages:  map[string]*AgentMessageDelivery{},
		notifiedAgentMessages: stateData.AgentMessages,
		pendingReviews:        map[string]*ReviewDelivery{},
		notifiedReviews:       stateData.Reviews,
		notifiedCI:            stateData.CI,
		threads:               map[string]*threadWork{},
		launches:              newLauncher(cfg, log),
	}, nil
}

// Enqueue injects an event into the bridge's actor loop (used by the WS loop and tests).
func (b *Bridge) Enqueue(ctx context.Context, ev Event) {
	select {
	case b.events <- ev:
	case <-ctx.Done():
	}
}

// Run connects outbound to the controller's /ws/questions stream and runs the
// bridge event loop until ctx is cancelled.
func (b *Bridge) Run(ctx context.Context) error {
	if b.cfg.ControllerURL == "" {
		return errors.New("t3bridge: controller URL is required")
	}
	if _, err := WSURL(b.cfg.ControllerURL); err != nil {
		return err
	}

	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()

	var wg sync.WaitGroup
	var wsErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		wsErr = runWSLoop(
			loopCtx,
			b.cfg.ControllerURL,
			b.cfg.TokenFunc,
			b.cfg.HTTPClient,
			b.cfg.PingInterval,
			b.cfg.ReadTimeout,
			func(ev Event) { b.Enqueue(loopCtx, ev) },
			b.log,
		)
		loopCancel()
	}()

	wg.Go(func() { b.launches.run(loopCtx) })

	loopErr := b.RunLoop(loopCtx)
	loopCancel()
	wg.Wait()
	if wsErr != nil {
		return wsErr
	}
	return loopErr
}

// RunLoop executes the single-goroutine state machine until ctx is cancelled.
func (b *Bridge) RunLoop(ctx context.Context) error {
	defer b.shutdown()
	b.reportStatus()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-b.events:
			b.handleEvent(ctx, ev)
		case fire := <-b.timerFires:
			b.handleTimerFire(ctx, fire)
		case res := <-b.workerDone:
			b.handleWorkerResult(ctx, res)
		}
	}
}

func (b *Bridge) reportStatus() {
	if b.cfg.OnStatus == nil {
		return
	}
	pending := 0
	for _, q := range b.outbox {
		if q.GetT3CodeThreadId() != "" && isOutboxState(q.GetState()) && q.GetRevision() > b.notified[q.GetId()] {
			tw := b.threads[q.GetT3CodeThreadId()]
			if tw == nil || !tw.ignored {
				pending++
			}
		}
	}
	ids := make([]int32, len(b.lastWakeIDs))
	copy(ids, b.lastWakeIDs)
	b.cfg.OnStatus(Status{
		Connected:        b.connected,
		PendingQuestions: pending,
		TrackedQuestions: len(b.notified),
		LastWakeAt:       b.lastWakeAt,
		LastWakeThread:   b.lastWakeThread,
		LastWakeIDs:      ids,
		LastError:        b.lastError,
	})
}

func (b *Bridge) shutdown() {
	b.doneOnce.Do(func() { close(b.done) })
	for _, tw := range b.threads {
		if tw.timer != nil {
			tw.timer.Stop()
			tw.timer = nil
		}
	}
	// Workers still under way deliver their results here, as they always
	// do: a wake message sent just as the bridge stops is recorded, so the
	// next bridge does not send it again.
	finished := make(chan struct{})
	go func() {
		b.workerWG.Wait()
		close(finished)
	}()
	for {
		select {
		case res := <-b.workerDone:
			b.recordSent(res)
		case <-finished:
			for {
				select {
				case res := <-b.workerDone:
					b.recordSent(res)
				default:
					return
				}
			}
		}
	}
}

// recordSent records, if res is a wake message delivered, its batch's
// revisions as notified, persisted.
func (b *Bridge) recordSent(res workerResult) {
	if res.kind != workerResSent || res.err != nil {
		return
	}
	if len(res.ci) > 0 {
		tw := b.threads[res.threadID]
		for _, f := range res.ci {
			key := ciKey(res.threadID, f)
			delete(tw.ci, key)
			b.notifiedCI[key] = b.now().UnixMilli()
		}
		// Failures received in flight belong to the next rate-limit window.
		if len(tw.ci) > 0 {
			tw.ciDue = b.now().Add(ciWindow)
		}
	}
	for _, q := range res.batch {
		if q.GetRevision() > b.notified[q.GetId()] {
			b.notified[q.GetId()] = q.GetRevision()
		}
	}
	for _, iv := range res.interventions {
		if key := iv.Key(); key != "" {
			at := iv.At
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedInterventions[key] = at
			delete(b.pendingInterventions, key)
		}
	}
	for _, mem := range res.memories {
		if key := mem.Key(); key != "" {
			at := mem.At
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedMemories[key] = at
			delete(b.pendingMemories, key)
		}
	}
	for _, ag := range res.agents {
		if key := ag.Key(); key != "" {
			at := ag.At
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedAgents[key] = at
			delete(b.pendingAgents, key)
		}
	}
	for _, am := range res.agentMessages {
		if key := am.Key(); key != "" {
			at := am.Message.GetCreatedAt()
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedAgentMessages[key] = at
			delete(b.pendingAgentMessages, key)
		}
	}
	for _, rv := range res.reviews {
		if key := rv.Key(); key != "" {
			at := rv.Batch.GetBy().GetAt()
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedReviews[key] = at
			delete(b.pendingReviews, key)
		}
	}
	b.persistState()
}

func (b *Bridge) persistState() {
	if b.cfg.State == nil {
		return
	}
	if err := b.cfg.State.SaveAll(StateData{
		Questions:     b.notified,
		Interventions: b.notifiedInterventions,
		Memories:      b.notifiedMemories,
		Agents:        b.notifiedAgents,
		AgentMessages: b.notifiedAgentMessages,
		Reviews:       b.notifiedReviews,
		CI:            b.notifiedCI,
	}); err != nil {
		b.log.Warn("t3-bridge persist notified state failed", "path", b.cfg.State.Path, "err", err)
	}
}

func isOutboxState(s pb.QuestionState) bool {
	return s == pb.QuestionState_QUESTION_STATE_ANSWERED ||
		s == pb.QuestionState_QUESTION_STATE_DISMISSED
}

func (b *Bridge) handleEvent(ctx context.Context, ev Event) {
	switch ev.Kind {
	case EventDisconnected:
		b.connected = false
		for _, tw := range b.threads {
			if tw.timer != nil {
				tw.timer.Stop()
				tw.timer = nil
			}
		}

	case EventSnapshot:
		b.connected = true
		// Launches queued while this machine was away.
		b.launches.wake()
		for tid, tw := range b.threads {
			if len(tw.ci) > 0 && !tw.inFlight {
				b.armNextTimer(tid, tw)
			}
		}
		nextOutbox := make(map[int32]*pb.Question, len(ev.Questions))
		touchedThreads := map[string]bool{}
		for _, q := range ev.Questions {
			if q == nil || q.GetId() == 0 || q.GetT3CodeThreadId() == "" || !isOutboxState(q.GetState()) {
				continue
			}
			prev := b.outbox[q.GetId()]
			nextOutbox[q.GetId()] = q
			if prev == nil || prev.GetRevision() != q.GetRevision() || prev.GetState() != q.GetState() {
				touchedThreads[q.GetT3CodeThreadId()] = true
			} else if q.GetRevision() > b.notified[q.GetId()] {
				touchedThreads[q.GetT3CodeThreadId()] = true
			}
		}
		// Any thread that previously had pending questions no longer in the snapshot should be pruned.
		for _, oldQ := range b.outbox {
			if _, stillPresent := nextOutbox[oldQ.GetId()]; !stillPresent {
				touchedThreads[oldQ.GetT3CodeThreadId()] = true
			}
		}
		b.outbox = nextOutbox
		for tid := range touchedThreads {
			b.onThreadOutboxChanged(tid, true)
		}
		for _, am := range ev.AgentMessages {
			b.enqueueAgentMessage(am)
		}
		for _, rb := range ev.ReviewBatches {
			b.enqueueReviewNotice(rb)
		}

	case EventUpdate:
		b.connected = true
		touchedThreads := map[string]bool{}
		newOrRevisedThreads := map[string]bool{}
		for _, q := range ev.Questions {
			if q == nil || q.GetId() == 0 {
				continue
			}
			oldQ := b.outbox[q.GetId()]
			if oldQ != nil && oldQ.GetT3CodeThreadId() != "" {
				touchedThreads[oldQ.GetT3CodeThreadId()] = true
			}
			tid := q.GetT3CodeThreadId()
			if tid != "" && isOutboxState(q.GetState()) {
				b.outbox[q.GetId()] = q
				touchedThreads[tid] = true
				if q.GetRevision() > b.notified[q.GetId()] {
					newOrRevisedThreads[tid] = true
				}
			} else {
				delete(b.outbox, q.GetId())
				if tid != "" {
					touchedThreads[tid] = true
				}
			}
		}
		for tid := range touchedThreads {
			b.onThreadOutboxChanged(tid, newOrRevisedThreads[tid])
		}

	case EventIntervention:
		b.connected = true
		iv := ev.Intervention
		if iv != nil && iv.T3CodeThreadID != "" {
			if key := iv.Key(); key != "" && b.notifiedInterventions[key] == 0 {
				b.pendingInterventions[key] = iv
				b.onThreadIntervention(iv.T3CodeThreadID)
			}
		}

	case EventMemory:
		b.connected = true
		notice := ev.Memory
		if notice == nil || notice.GetMemory() == nil || notice.GetMemory().GetId() == 0 {
			break
		}
		at := notice.GetMemory().GetUpdatedAt()
		if at <= 0 {
			at = b.now().UnixMilli()
		}
		touched := map[string]bool{}
		for _, tgt := range notice.GetTargets() {
			tid := strings.TrimSpace(tgt.GetT3CodeThreadId())
			if tid == "" {
				continue
			}
			ref := strings.TrimSpace(tgt.GetRef())
			if ref == "" {
				ref = notice.GetMemory().GetSlug()
			}
			d := &MemoryDelivery{
				ThreadID:      tid,
				Ref:           ref,
				Event:         notice.GetEvent(),
				Reason:        notice.GetReason(),
				Memory:        notice.GetMemory(),
				SupersedesIDs: notice.GetSupersedesIds(),
				At:            at,
			}
			key := d.Key()
			if key == "" || b.notifiedMemories[key] > 0 {
				continue
			}
			// If an opposite unsent notice for the same (thread, memory) is
			// still sitting in the debounce buffer (e.g. created then archived
			// or archived then restored within the debounce window), they
			// cancel each other out cleanly.
			cancelled := false
			for prevKey, prev := range b.pendingMemories {
				if prev.ThreadID == tid && prev.Memory.GetId() == d.Memory.GetId() && prev.IsRevocation() != d.IsRevocation() {
					delete(b.pendingMemories, prevKey)
					cancelled = true
				}
			}
			if !cancelled {
				b.pendingMemories[key] = d
			}
			touched[tid] = true
		}
		for tid := range touched {
			b.onThreadMemoryChanged(tid)
		}

	case EventAgent:
		b.connected = true
		notice := ev.Agent
		if notice == nil || notice.GetAgent() == nil || notice.GetAgent().GetId() == 0 {
			break
		}
		at := notice.GetAgent().GetUpdatedAt()
		if at <= 0 {
			at = b.now().UnixMilli()
		}
		touched := map[string]bool{}
		for _, tgt := range notice.GetTargets() {
			tid := strings.TrimSpace(tgt.GetT3CodeThreadId())
			if tid == "" {
				continue
			}
			d := &AgentDelivery{
				ThreadID:     tid,
				IsSelf:       tgt.GetIsSelf(),
				Event:        notice.GetEvent(),
				PreviousName: notice.GetPreviousName(),
				Reason:       notice.GetReason(),
				Agent:        notice.GetAgent(),
				At:           at,
			}
			key := d.Key()
			if key == "" || b.notifiedAgents[key] > 0 {
				continue
			}
			// Coalesce rapid updates for the same (thread, agent, isSelf) within the debounce window.
			cancelled := false
			for prevKey, prev := range b.pendingAgents {
				if prev.ThreadID == tid && prev.Agent.GetId() == d.Agent.GetId() && prev.IsSelf == d.IsSelf {
					delete(b.pendingAgents, prevKey)
					if prev.IsRemoval() != d.IsRemoval() && (prev.Event == "created" || prev.Event == "restored") && d.IsRemoval() {
						cancelled = true
					}
				}
			}
			if !cancelled {
				b.pendingAgents[key] = d
			}
			touched[tid] = true
		}
		for tid := range touched {
			b.onThreadAgentChanged(tid)
		}

	case EventAgentMessage:
		b.connected = true
		b.enqueueAgentMessage(ev.AgentMessage)

	case EventThreadLaunch:
		b.launches.wake()

	case EventCIFailure:
		b.enqueueCIFailure(ev.CIFailure)

	case EventReview:
		b.connected = true
		b.enqueueReviewNotice(ev.Review)
	}
	b.reportStatus()
	_ = ctx
}

func (b *Bridge) enqueueReviewNotice(notice *pb.ReviewBridgeNotice) {
	if notice == nil || notice.GetBatch() == nil || notice.GetBatch().GetId() == 0 {
		return
	}
	for _, rawTid := range notice.GetTargetT3CodeThreadIds() {
		tid := strings.TrimSpace(rawTid)
		if tid == "" {
			continue
		}
		d := &ReviewDelivery{
			ThreadID: tid,
			Batch:    notice.GetBatch(),
		}
		key := d.Key()
		if key == "" || b.notifiedReviews[key] > 0 {
			continue
		}
		b.pendingReviews[key] = d
		b.onThreadReview(tid)
	}
}

func (b *Bridge) enqueueAgentMessage(notice *pb.AgentMessageBridgeNotice) {
	if notice == nil || notice.GetMessage() == nil || notice.GetMessage().GetId() == 0 {
		return
	}
	tid := strings.TrimSpace(notice.GetMessage().GetTargetT3CodeThreadId())
	if tid == "" {
		return
	}
	d := &AgentMessageDelivery{
		Message:   notice.GetMessage(),
		AgentSlug: notice.GetAgentSlug(),
		AgentName: notice.GetAgentName(),
	}
	key := d.Key()
	if key == "" || b.notifiedAgentMessages[key] > 0 {
		return
	}
	b.pendingAgentMessages[key] = d
	b.onThreadDirectMessage(tid)
}

func (b *Bridge) pendingInterventionsForThread(threadID string) []*InterventionNotice {
	var out []*InterventionNotice
	for key, iv := range b.pendingInterventions {
		if iv.T3CodeThreadID != threadID {
			continue
		}
		if b.notifiedInterventions[key] > 0 {
			continue
		}
		out = append(out, iv)
	}
	slices.SortFunc(out, func(a, c *InterventionNotice) int {
		if d := cmp.Compare(a.At, c.At); d != 0 {
			return d
		}
		if d := cmp.Compare(a.CommandID, c.CommandID); d != 0 {
			return d
		}
		return cmp.Compare(a.Seq, c.Seq)
	})
	return out
}

func (b *Bridge) pendingMemoriesForThread(threadID string) []*MemoryDelivery {
	var out []*MemoryDelivery
	for key, m := range b.pendingMemories {
		if m.ThreadID != threadID {
			continue
		}
		if b.notifiedMemories[key] > 0 {
			continue
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, c *MemoryDelivery) int {
		if d := cmp.Compare(a.Memory.GetId(), c.Memory.GetId()); d != 0 {
			return d
		}
		return cmp.Compare(a.Memory.GetRevision(), c.Memory.GetRevision())
	})
	return out
}

func (b *Bridge) dropPendingMemories(threadID string, recordNotified bool) []int32 {
	var droppedIDs []int32
	changed := false
	for key, m := range b.pendingMemories {
		if m.ThreadID != threadID {
			continue
		}
		delete(b.pendingMemories, key)
		droppedIDs = append(droppedIDs, m.Memory.GetId())
		if recordNotified {
			at := m.At
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedMemories[key] = at
			changed = true
		}
	}
	slices.Sort(droppedIDs)
	if changed {
		b.persistState()
	}
	return droppedIDs
}

func (b *Bridge) pendingAgentsForThread(threadID string) []*AgentDelivery {
	var out []*AgentDelivery
	for key, a := range b.pendingAgents {
		if a.ThreadID != threadID {
			continue
		}
		if b.notifiedAgents[key] > 0 {
			continue
		}
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, c *AgentDelivery) int {
		if a.IsSelf != c.IsSelf {
			if a.IsSelf {
				return -1
			}
			return 1
		}
		if d := cmp.Compare(a.Agent.GetId(), c.Agent.GetId()); d != 0 {
			return d
		}
		return cmp.Compare(a.Agent.GetRevision(), c.Agent.GetRevision())
	})
	return out
}

func (b *Bridge) dropPendingAgents(threadID string, recordNotified bool) []int32 {
	var droppedIDs []int32
	changed := false
	for key, a := range b.pendingAgents {
		if a.ThreadID != threadID {
			continue
		}
		delete(b.pendingAgents, key)
		droppedIDs = append(droppedIDs, a.Agent.GetId())
		if recordNotified {
			at := a.At
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedAgents[key] = at
			changed = true
		}
	}
	slices.Sort(droppedIDs)
	if changed {
		b.persistState()
	}
	return droppedIDs
}

func (b *Bridge) pendingAgentMessagesForThread(threadID string) []*AgentMessageDelivery {
	var out []*AgentMessageDelivery
	for key, m := range b.pendingAgentMessages {
		if m.Message.GetTargetT3CodeThreadId() != threadID {
			continue
		}
		if b.notifiedAgentMessages[key] > 0 {
			continue
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, c *AgentMessageDelivery) int {
		return cmp.Compare(a.Message.GetId(), c.Message.GetId())
	})
	return out
}

func (b *Bridge) dropPendingAgentMessages(threadID string, recordNotified bool) {
	changed := false
	for key, m := range b.pendingAgentMessages {
		if m.Message.GetTargetT3CodeThreadId() != threadID {
			continue
		}
		delete(b.pendingAgentMessages, key)
		if recordNotified {
			at := m.Message.GetCreatedAt()
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedAgentMessages[key] = at
			changed = true
		}
	}
	if changed {
		b.persistState()
	}
}

func (b *Bridge) pendingReviewsForThread(threadID string) []*ReviewDelivery {
	var out []*ReviewDelivery
	for key, rv := range b.pendingReviews {
		if rv.ThreadID != threadID {
			continue
		}
		if b.notifiedReviews[key] > 0 {
			continue
		}
		out = append(out, rv)
	}
	slices.SortFunc(out, func(a, c *ReviewDelivery) int {
		return cmp.Compare(a.Batch.GetId(), c.Batch.GetId())
	})
	return out
}

func (b *Bridge) dropPendingReviews(threadID string, recordNotified bool) {
	changed := false
	for key, rv := range b.pendingReviews {
		if rv.ThreadID != threadID {
			continue
		}
		delete(b.pendingReviews, key)
		if recordNotified {
			at := rv.Batch.GetBy().GetAt()
			if at <= 0 {
				at = b.now().UnixMilli()
			}
			b.notifiedReviews[key] = at
			changed = true
		}
	}
	if changed {
		b.persistState()
	}
}

func (b *Bridge) hasPendingIdleWork(threadID string) bool {
	return len(b.pendingForThread(threadID)) > 0 || len(b.pendingInterventionsForThread(threadID)) > 0
}

func (b *Bridge) hasPendingMemories(threadID string) bool {
	return len(b.pendingMemoriesForThread(threadID)) > 0
}

func (b *Bridge) hasPendingAgents(threadID string) bool {
	return len(b.pendingAgentsForThread(threadID)) > 0
}

func (b *Bridge) hasPendingAgentMessages(threadID string) bool {
	return len(b.pendingAgentMessagesForThread(threadID)) > 0
}

func (b *Bridge) hasPendingReviews(threadID string) bool {
	return len(b.pendingReviewsForThread(threadID)) > 0
}

func (b *Bridge) hasPendingForThread(threadID string) bool {
	tw := b.threads[threadID]
	return (tw != nil && len(tw.ci) > 0) || b.hasPendingIdleWork(threadID) ||
		b.hasPendingMemories(threadID) ||
		b.hasPendingAgents(threadID) ||
		b.hasPendingAgentMessages(threadID) ||
		b.hasPendingReviews(threadID)
}

func (b *Bridge) nextDue(threadID string, tw *threadWork) (time.Time, bool) {
	var earliest time.Time
	set := false
	consider := func(t time.Time) {
		if !set || t.Before(earliest) {
			earliest = t
			set = true
		}
	}
	if len(tw.ci) > 0 {
		consider(tw.ciDue)
	}
	if b.hasPendingIdleWork(threadID) {
		consider(tw.debounceUntil)
	}
	if b.hasPendingMemories(threadID) {
		consider(tw.memoryDebounceUntil)
	}
	if b.hasPendingAgents(threadID) {
		consider(tw.agentDebounceUntil)
	}
	if b.hasPendingAgentMessages(threadID) {
		consider(tw.directMessageDue)
	}
	if b.hasPendingReviews(threadID) {
		consider(tw.reviewDue)
	}
	return earliest, set
}

func (b *Bridge) armNextTimer(threadID string, tw *threadWork) {
	due, ok := b.nextDue(threadID, tw)
	if !ok {
		delete(b.threads, threadID)
		return
	}
	delay := time.Until(due)
	if !b.cfg.NowIsDefault() {
		delay = due.Sub(b.now())
	}
	if delay < 0 {
		delay = 0
	}
	b.armTimer(threadID, tw, delay)
}

func (b *Bridge) onThreadMemoryChanged(threadID string) {
	if threadID == "" {
		return
	}
	if !b.hasPendingForThread(threadID) {
		if tw, ok := b.threads[threadID]; ok {
			if tw.timer != nil {
				tw.timer.Stop()
				tw.timer = nil
			}
			if !tw.inFlight {
				delete(b.threads, threadID)
			}
		}
		return
	}
	tw := b.threads[threadID]
	if tw == nil {
		tw = &threadWork{}
		b.threads[threadID] = tw
	}
	if b.hasPendingMemories(threadID) {
		tw.ignored = false
		tw.errBackoff = 0
		tw.memoryDebounceUntil = b.now().Add(b.cfg.Debounce)
	}
	if tw.ignored || !b.connected || tw.inFlight {
		return
	}
	b.armNextTimer(threadID, tw)
}

func (b *Bridge) onThreadAgentChanged(threadID string) {
	if threadID == "" {
		return
	}
	if !b.hasPendingForThread(threadID) {
		if tw, ok := b.threads[threadID]; ok {
			if tw.timer != nil {
				tw.timer.Stop()
				tw.timer = nil
			}
			if !tw.inFlight {
				delete(b.threads, threadID)
			}
		}
		return
	}
	tw := b.threads[threadID]
	if tw == nil {
		tw = &threadWork{}
		b.threads[threadID] = tw
	}
	if b.hasPendingAgents(threadID) {
		tw.ignored = false
		tw.errBackoff = 0
		tw.agentDebounceUntil = b.now().Add(b.cfg.Debounce)
	}
	if tw.ignored || !b.connected || tw.inFlight {
		return
	}
	b.armNextTimer(threadID, tw)
}

func (b *Bridge) onThreadDirectMessage(threadID string) {
	if threadID == "" || !b.hasPendingForThread(threadID) {
		return
	}
	tw := b.threads[threadID]
	if tw == nil {
		tw = &threadWork{}
		b.threads[threadID] = tw
	}
	tw.ignored = false
	tw.errBackoff = 0
	tw.directMessageDue = b.now()
	if !b.connected || tw.inFlight {
		return
	}
	b.armNextTimer(threadID, tw)
}

func (b *Bridge) onThreadReview(threadID string) {
	if threadID == "" || !b.hasPendingForThread(threadID) {
		return
	}
	tw := b.threads[threadID]
	if tw == nil {
		tw = &threadWork{}
		b.threads[threadID] = tw
	}
	tw.ignored = false
	tw.errBackoff = 0
	tw.reviewDue = b.now()
	if !b.connected || tw.inFlight {
		return
	}
	b.armNextTimer(threadID, tw)
}

func (b *Bridge) onThreadIntervention(threadID string) {
	if threadID == "" || !b.hasPendingForThread(threadID) {
		return
	}
	tw := b.threads[threadID]
	if tw == nil {
		tw = &threadWork{}
		b.threads[threadID] = tw
	}
	// Deliver external stop/pause interventions promptly without waiting for
	// the multi-answer question debounce window.
	tw.ignored = false
	tw.errBackoff = 0
	tw.debounceUntil = b.now()
	if !b.connected || tw.inFlight {
		return
	}
	b.armNextTimer(threadID, tw)
}

func (b *Bridge) pendingForThread(threadID string) []*pb.Question {
	var out []*pb.Question
	for _, q := range b.outbox {
		if q.GetT3CodeThreadId() != threadID {
			continue
		}
		if !isOutboxState(q.GetState()) {
			continue
		}
		if q.GetRevision() <= b.notified[q.GetId()] {
			continue
		}
		out = append(out, q)
	}
	slices.SortFunc(out, func(a, c *pb.Question) int {
		return cmp.Compare(a.GetId(), c.GetId())
	})
	return out
}

func (b *Bridge) onThreadOutboxChanged(threadID string, resetDebounce bool) {
	if threadID == "" {
		return
	}
	if !b.hasPendingForThread(threadID) {
		if tw, ok := b.threads[threadID]; ok {
			if tw.timer != nil {
				tw.timer.Stop()
				tw.timer = nil
			}
			if !tw.inFlight {
				delete(b.threads, threadID)
			}
		}
		return
	}
	tw := b.threads[threadID]
	if tw == nil {
		tw = &threadWork{}
		b.threads[threadID] = tw
	}
	if resetDebounce {
		// A new or revised answer clears any previous "not on this machine" marker
		// and extends the coalescing debounce window.
		tw.ignored = false
		tw.errBackoff = 0
		tw.debounceUntil = b.now().Add(b.cfg.Debounce)
	}
	if tw.ignored || !b.connected || tw.inFlight {
		return
	}
	b.armNextTimer(threadID, tw)
}

func (c Config) NowIsDefault() bool {
	return c.Now == nil
}

func (b *Bridge) armTimer(threadID string, tw *threadWork, delay time.Duration) {
	if tw.timer != nil {
		tw.timer.Stop()
	}
	tw.timerSeq++
	seq := tw.timerSeq
	tw.timer = time.AfterFunc(delay, func() {
		select {
		case b.timerFires <- timerFire{threadID: threadID, seq: seq}:
		case <-b.done:
		}
	})
}

func (b *Bridge) handleTimerFire(ctx context.Context, fire timerFire) {
	tw, ok := b.threads[fire.threadID]
	if !ok || tw.timerSeq != fire.seq {
		return
	}
	tw.timer = nil
	if !b.connected || tw.inFlight || tw.ignored {
		return
	}
	due, ok := b.nextDue(fire.threadID, tw)
	if !ok {
		delete(b.threads, fire.threadID)
		return
	}
	if rem := due.Sub(b.now()); rem > 0 {
		b.armTimer(fire.threadID, tw, rem)
		return
	}
	tw.inFlight = true
	b.workerWG.Add(1)
	go func(tid string) {
		defer b.workerWG.Done()
		st, err := b.cfg.T3.ThreadStatus(ctx, tid)
		// Delivered unconditionally: RunLoop, or shutdown after it, takes it.
		b.workerDone <- workerResult{kind: workerResStatus, threadID: tid, status: st, err: err}
	}(fire.threadID)
}

func (b *Bridge) handleWorkerResult(ctx context.Context, res workerResult) {
	tw, ok := b.threads[res.threadID]
	if !ok {
		return
	}
	tw.inFlight = false

	switch res.kind {
	case workerResStatus:
		if res.err != nil {
			b.lastError = res.err.Error()
			b.log.Warn("t3-bridge thread status check failed; will retry", "threadId", res.threadID, "err", res.err)
			if !b.hasPendingForThread(res.threadID) {
				delete(b.threads, res.threadID)
				b.reportStatus()
				return
			}
			if b.connected {
				b.armErrorBackoff(res.threadID, tw)
			}
			b.reportStatus()
			return
		}
		b.lastError = ""
		tw.errBackoff = 0
		if !res.status.Exists {
			b.log.Debug("t3-bridge skipping thread not present on this machine", "threadId", res.threadID)
			b.dropPendingMemories(res.threadID, false)
			b.dropPendingAgents(res.threadID, false)
			b.dropPendingAgentMessages(res.threadID, false)
			b.dropPendingReviews(res.threadID, false)
			tw.ci = nil
			tw.ignored = true
			b.reportStatus()
			return
		}
		if !b.connected {
			b.reportStatus()
			return
		}
		if b.startCISend(ctx, tw, res.threadID, res.status) {
			return
		}
		pending := b.pendingForThread(res.threadID)
		pendingIvs := b.pendingInterventionsForThread(res.threadID)
		pendingMems := b.pendingMemoriesForThread(res.threadID)
		pendingAgs := b.pendingAgentsForThread(res.threadID)
		pendingDirect := b.pendingAgentMessagesForThread(res.threadID)
		pendingReviews := b.pendingReviewsForThread(res.threadID)
		hasIdle := len(pending) > 0 || len(pendingIvs) > 0
		hasMem := len(pendingMems) > 0
		hasAgent := len(pendingAgs) > 0
		hasDirect := len(pendingDirect) > 0
		hasReview := len(pendingReviews) > 0
		if !hasIdle && !hasMem && !hasAgent && !hasDirect && !hasReview {
			b.armNextTimer(res.threadID, tw)
			b.reportStatus()
			return
		}

		// Submitted PR reviews wake an idle owning thread or queue onto a
		// running one via `t3 thread send`, skipping only archived threads.
		if hasReview {
			if res.status.Archived {
				b.dropPendingReviews(res.threadID, true)
				b.log.Debug("t3-bridge skipping PR review feedback for archived thread", "threadId", res.threadID)
				if !hasIdle && !hasMem && !hasAgent && !hasDirect {
					b.armNextTimer(res.threadID, tw)
					b.reportStatus()
					return
				}
			} else {
				msg := FormatReviewBatchMessage(pendingReviews)
				tw.inFlight = true
				b.workerWG.Add(1)
				go func(tid string, rvs []*ReviewDelivery, text string) {
					defer b.workerWG.Done()
					err := b.cfg.T3.SendMessage(ctx, tid, text)
					b.workerDone <- workerResult{kind: workerResSent, threadID: tid, reviews: rvs, err: err}
				}(res.threadID, pendingReviews, msg)
				return
			}
		}

		// Direct messages to a persistent agent (`hotbed agent send`) wake an
		// idle thread or queue onto a running one, skipping only archived threads.
		if hasDirect {
			if res.status.Archived {
				b.dropPendingAgentMessages(res.threadID, true)
				b.log.Debug("t3-bridge skipping direct agent message for archived thread", "threadId", res.threadID)
				if !hasIdle && !hasMem && !hasAgent {
					b.armNextTimer(res.threadID, tw)
					b.reportStatus()
					return
				}
			} else {
				msg := FormatDirectAgentMessages(pendingDirect)
				tw.inFlight = true
				b.workerWG.Add(1)
				go func(tid string, msgs []*AgentMessageDelivery, text string) {
					defer b.workerWG.Done()
					err := b.cfg.T3.SendMessage(ctx, tid, text)
					b.workerDone <- workerResult{kind: workerResSent, threadID: tid, agentMessages: msgs, err: err}
				}(res.threadID, pendingDirect, msg)
				return
			}
		}

		// Persistent agent roster updates follow the same policy as memories:
		// deliver only to currently running threads once their debounce elapses,
		// so idle/archived/settled sessions are never woken by roster churn.
		if hasAgent {
			if res.status.IsRunning() {
				if rem := tw.agentDebounceUntil.Sub(b.now()); rem <= 0 {
					msg := FormatAgentUpdatesMessage(pendingAgs)
					// Remove dispatched deliveries from the debounce buffer so an
					// arriving update/removal while SendMessage is in flight cannot
					// cancel an already-dispatched notice.
					for _, ag := range pendingAgs {
						delete(b.pendingAgents, ag.Key())
					}
					tw.inFlight = true
					b.workerWG.Add(1)
					go func(tid string, ags []*AgentDelivery, text string) {
						defer b.workerWG.Done()
						err := b.cfg.T3.SendMessage(ctx, tid, text)
						b.workerDone <- workerResult{kind: workerResSent, threadID: tid, agents: ags, err: err}
					}(res.threadID, pendingAgs, msg)
					return
				}
				if !hasMem && !hasIdle {
					b.armPollTimer(res.threadID, tw, tw.agentDebounceUntil.Sub(b.now()))
					b.reportStatus()
					return
				}
			} else {
				dropped := b.dropPendingAgents(res.threadID, true)
				b.log.Debug("t3-bridge skipping persistent agent update for non-running thread",
					"threadId", res.threadID,
					"status", res.status.Status,
					"archived", res.status.Archived,
					"settled", res.status.Settled,
					"agentIds", dropped,
				)
				hasAgent = false
				if !hasIdle && !hasMem {
					b.armNextTimer(res.threadID, tw)
					b.reportStatus()
					return
				}
			}
		}

		// Memory notifications target only currently running T3 threads:
		// deliver them once their debounce elapses (`t3 thread send` queues on
		// a busy thread without interrupting), and skip them for idle,
		// archived, or settled threads so finished sessions are never woken.
		if hasMem {
			if res.status.IsRunning() {
				if rem := tw.memoryDebounceUntil.Sub(b.now()); rem <= 0 {
					msg := FormatMemoryMessage(pendingMems)
					// Remove dispatched deliveries from the debounce buffer so an
					// arriving revocation/addition while SendMessage is in flight
					// cannot cancel an already-dispatched notice.
					for _, mem := range pendingMems {
						delete(b.pendingMemories, mem.Key())
					}
					tw.inFlight = true
					b.workerWG.Add(1)
					go func(tid string, mems []*MemoryDelivery, text string) {
						defer b.workerWG.Done()
						err := b.cfg.T3.SendMessage(ctx, tid, text)
						// Delivered unconditionally: RunLoop, or shutdown after it,
						// records what was sent.
						b.workerDone <- workerResult{kind: workerResSent, threadID: tid, memories: mems, err: err}
					}(res.threadID, pendingMems, msg)
					return
				}
				wait := tw.memoryDebounceUntil.Sub(b.now())
				if hasAgent {
					if arem := tw.agentDebounceUntil.Sub(b.now()); arem < wait {
						wait = max(0, arem)
					}
				}
				if hasIdle && b.cfg.PollInterval < wait {
					wait = b.cfg.PollInterval
				}
				b.armPollTimer(res.threadID, tw, wait)
				b.reportStatus()
				return
			}
			dropped := b.dropPendingMemories(res.threadID, true)
			b.log.Debug("t3-bridge skipping memory notification for non-running thread",
				"threadId", res.threadID,
				"status", res.status.Status,
				"archived", res.status.Archived,
				"settled", res.status.Settled,
				"memoryIds", dropped,
			)
			if !hasIdle && !hasAgent {
				b.armNextTimer(res.threadID, tw)
				b.reportStatus()
				return
			}
		}

		if !hasIdle {
			b.armNextTimer(res.threadID, tw)
			b.reportStatus()
			return
		}

		if res.status.IsBusy() {
			b.log.Debug("t3-bridge thread busy; waiting for idle", "threadId", res.threadID, "status", res.status.Status, "pendingRequests", res.status.PendingRequestCount)
			wait := b.cfg.PollInterval
			if hasAgent {
				if arem := tw.agentDebounceUntil.Sub(b.now()); arem > 0 && arem < wait {
					wait = arem
				}
			}
			b.armPollTimer(res.threadID, tw, wait)
			b.reportStatus()
			return
		}

		if rem := tw.debounceUntil.Sub(b.now()); rem > 0 {
			b.armPollTimer(res.threadID, tw, rem)
			b.reportStatus()
			return
		}

		msg := FormatWakePayload(pending, pendingIvs)
		tw.inFlight = true
		b.workerWG.Add(1)
		go func(tid string, batch []*pb.Question, ivs []*InterventionNotice, text string) {
			defer b.workerWG.Done()
			err := b.cfg.T3.SendMessage(ctx, tid, text)
			// Delivered unconditionally: RunLoop, or shutdown after it,
			// records what was sent.
			b.workerDone <- workerResult{kind: workerResSent, threadID: tid, batch: batch, interventions: ivs, err: err}
		}(res.threadID, pending, pendingIvs, msg)

	case workerResSent:
		if res.err != nil {
			b.restoreFailedMemories(res.memories)
			b.restoreFailedAgents(res.agents)
			b.lastError = res.err.Error()
			b.log.Warn("t3-bridge send wake message failed; will retry", "threadId", res.threadID, "err", res.err)
			if !b.hasPendingForThread(res.threadID) {
				delete(b.threads, res.threadID)
				b.reportStatus()
				return
			}
			if b.connected {
				b.armErrorBackoff(res.threadID, tw)
			}
			b.reportStatus()
			return
		}
		b.lastError = ""
		tw.errBackoff = 0
		b.recordSent(res)
		if res.ciSkipped {
			b.armNextTimer(res.threadID, tw)
			return
		}
		ids := make([]int32, 0, len(res.batch))
		for _, q := range res.batch {
			ids = append(ids, q.GetId())
		}
		memIDs := make([]int32, 0, len(res.memories))
		for _, m := range res.memories {
			memIDs = append(memIDs, m.Memory.GetId())
		}
		b.lastWakeAt = b.now()
		b.lastWakeThread = res.threadID
		b.lastWakeIDs = ids
		b.log.Info("t3-bridge notified thread", "threadId", res.threadID, "questionIds", ids, "interventions", len(res.interventions), "memoryIds", memIDs, "reviews", len(res.reviews), "ciFailures", len(res.ci))

		// If newer questions, revisions, interventions, or memories remain or
		// arrived while SendMessage was in flight, schedule the next check.
		if due, ok := b.nextDue(res.threadID, tw); ok {
			if b.connected {
				wait := max(b.cfg.PollInterval, due.Sub(b.now()))
				b.armTimer(res.threadID, tw, wait)
			}
			b.reportStatus()
			return
		}
		delete(b.threads, res.threadID)
		b.reportStatus()
	}
}

func (b *Bridge) restoreFailedMemories(mems []*MemoryDelivery) {
	for _, mem := range mems {
		key := mem.Key()
		if key == "" || b.notifiedMemories[key] > 0 {
			continue
		}
		if _, exists := b.pendingMemories[key]; exists {
			continue
		}
		superseded := false
		for _, pending := range b.pendingMemories {
			if pending.ThreadID == mem.ThreadID && pending.Memory.GetId() == mem.Memory.GetId() && pending.IsRevocation() != mem.IsRevocation() {
				superseded = true
				break
			}
		}
		if !superseded {
			b.pendingMemories[key] = mem
		}
	}
}

func (b *Bridge) restoreFailedAgents(ags []*AgentDelivery) {
	for _, ag := range ags {
		key := ag.Key()
		if key == "" || b.notifiedAgents[key] > 0 {
			continue
		}
		if _, exists := b.pendingAgents[key]; exists {
			continue
		}
		superseded := false
		for _, pending := range b.pendingAgents {
			if pending.ThreadID == ag.ThreadID && pending.Agent.GetId() == ag.Agent.GetId() && pending.IsSelf == ag.IsSelf {
				superseded = true
				break
			}
		}
		if !superseded {
			b.pendingAgents[key] = ag
		}
	}
}

func (b *Bridge) armErrorBackoff(threadID string, tw *threadWork) {
	if tw.errBackoff <= 0 {
		tw.errBackoff = b.cfg.PollInterval
	} else {
		tw.errBackoff = min(tw.errBackoff*2, b.cfg.MaxErrorBackoff)
	}
	b.armTimer(threadID, tw, tw.errBackoff)
}
