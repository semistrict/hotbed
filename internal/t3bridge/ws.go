package t3bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/encoding/protojson"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	defaultWSPingInterval = 25 * time.Second
	defaultWSReadTimeout  = 75 * time.Second
)

// WSURL converts a Hotbed controller HTTP(S) URL into its /ws/questions WebSocket URL.
func WSURL(controllerBaseURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(controllerBaseURL))
	if err != nil {
		return "", fmt.Errorf("parse controller URL %q: %w", controllerBaseURL, err)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported controller scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/questions"
	return u.String(), nil
}

// InterventionNotice describes an external stop/pause of a session's command
// delivered over /ws/questions so the owning T3 Code thread sees the stop and
// its reason right away.
type InterventionNotice struct {
	CommandID      string `json:"commandId"`
	Seq            int32  `json:"seq"`
	Kind           string `json:"kind"`
	SessionID      string `json:"sessionId"`
	T3CodeThreadID string `json:"t3codeThreadId"`
	Argv           string `json:"argv"`
	By             string `json:"by"`
	Comment        string `json:"comment"`
	Diagnosed      bool   `json:"diagnosed"`
	At             int64  `json:"at"`
}

// Key uniquely identifies an intervention on a command for deduplication.
func (iv *InterventionNotice) Key() string {
	if iv == nil || iv.CommandID == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", iv.CommandID, iv.Seq)
}

// MemoryDelivery describes one newly deliverable or revoked memory targeted at
// a specific T3 Code thread, derived from a controller MemoryBridgeNotice.
type MemoryDelivery struct {
	ThreadID      string
	Ref           string
	Event         string
	Reason        string
	Memory        *pb.MemoryIndexEntry
	SupersedesIDs []int32
	At            int64
}

// IsRevocation reports whether this memory notice revokes a previously active
// memory (archived, deleted, unscoped, or superseded out of this project).
func (m *MemoryDelivery) IsRevocation() bool {
	if m == nil {
		return false
	}
	switch m.Event {
	case "archived", "deleted", "unscoped", "superseded":
		return true
	default:
		return false
	}
}

// Key uniquely identifies a memory delivery to a specific thread, revision, and event.
func (m *MemoryDelivery) Key() string {
	if m == nil || m.ThreadID == "" || m.Memory == nil || m.Memory.GetId() == 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d:%s", m.ThreadID, m.Memory.GetId(), m.Memory.GetRevision(), m.Event)
}

// AgentDelivery describes one persistent agent roster or self-identity update
// targeted at a specific T3 Code thread.
type AgentDelivery struct {
	ThreadID     string
	IsSelf       bool
	Event        string
	PreviousName string
	Reason       string
	Agent        *pb.AgentIndexEntry
	At           int64
}

// IsRemoval reports whether this notice removes/clears the persistent agent.
func (a *AgentDelivery) IsRemoval() bool {
	if a == nil {
		return false
	}
	switch a.Event {
	case "archived", "deleted", "taken_over":
		return true
	default:
		return false
	}
}

// Key uniquely identifies an agent roster delivery to a specific thread, revision, and event.
func (a *AgentDelivery) Key() string {
	if a == nil || a.ThreadID == "" || a.Agent == nil || a.Agent.GetId() == 0 {
		return ""
	}
	selfFlag := "other"
	if a.IsSelf {
		selfFlag = "self"
	}
	return fmt.Sprintf("%s:%d:%d:%s:%s", a.ThreadID, a.Agent.GetId(), a.Agent.GetRevision(), a.Event, selfFlag)
}

// AgentMessageDelivery describes one direct message sent to a persistent agent's T3 thread.
type AgentMessageDelivery struct {
	Message   *pb.PersistentAgentMessage
	AgentSlug string
	AgentName string
}

// Key uniquely identifies a direct agent message for deduplication.
func (m *AgentMessageDelivery) Key() string {
	if m == nil || m.Message == nil || m.Message.GetId() == 0 {
		return ""
	}
	return fmt.Sprintf("msg:%d", m.Message.GetId())
}

// ReviewDelivery describes one submitted PR review batch targeted at a specific
// T3 Code thread.
type ReviewDelivery struct {
	ThreadID string
	Batch    *pb.ReviewBatch
}

// Key uniquely identifies a review batch delivery to a specific thread.
func (r *ReviewDelivery) Key() string {
	if r == nil || r.ThreadID == "" || r.Batch == nil || r.Batch.GetId() == 0 {
		return ""
	}
	return fmt.Sprintf("review:%d:batch:%d:%s", r.Batch.GetReviewId(), r.Batch.GetId(), r.ThreadID)
}

type wireMessage struct {
	Type          string              `json:"type"`
	Event         string              `json:"event,omitempty"`
	Questions     []json.RawMessage   `json:"questions,omitempty"`
	AgentMessages []json.RawMessage   `json:"agentMessages,omitempty"`
	ReviewBatches []json.RawMessage   `json:"reviewBatches,omitempty"`
	Intervention  *InterventionNotice `json:"intervention,omitempty"`
	Memory        json.RawMessage     `json:"memory,omitempty"`
	Agent         json.RawMessage     `json:"agent,omitempty"`
	AgentMessage  json.RawMessage     `json:"agentMessage,omitempty"`
	Review        json.RawMessage     `json:"review,omitempty"`
	CIFailure     json.RawMessage     `json:"ciFailure,omitempty"`
	CIFailures    []json.RawMessage   `json:"ciFailures,omitempty"`
}

func decodeReviewBatches(raws []json.RawMessage) ([]*pb.ReviewBridgeNotice, error) {
	if len(raws) == 0 {
		return nil, nil
	}
	unmarshaler := protojson.UnmarshalOptions{DiscardUnknown: true}
	out := make([]*pb.ReviewBridgeNotice, 0, len(raws))
	for _, raw := range raws {
		var n pb.ReviewBridgeNotice
		if err := unmarshaler.Unmarshal(raw, &n); err != nil {
			return nil, fmt.Errorf("decode reviewBatch protojson: %w", err)
		}
		if n.GetBatch().GetId() != 0 && len(n.GetTargetT3CodeThreadIds()) > 0 {
			out = append(out, &n)
		}
	}
	return out, nil
}

func decodeAgentMessages(raws []json.RawMessage) ([]*pb.AgentMessageBridgeNotice, error) {
	if len(raws) == 0 {
		return nil, nil
	}
	unmarshaler := protojson.UnmarshalOptions{DiscardUnknown: true}
	out := make([]*pb.AgentMessageBridgeNotice, 0, len(raws))
	for _, raw := range raws {
		var m pb.AgentMessageBridgeNotice
		if err := unmarshaler.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("decode agentMessage protojson: %w", err)
		}
		if m.GetMessage().GetId() != 0 && m.GetMessage().GetTargetT3CodeThreadId() != "" {
			out = append(out, &m)
		}
	}
	return out, nil
}

func decodeQuestions(raws []json.RawMessage) ([]*pb.Question, error) {
	unmarshaler := protojson.UnmarshalOptions{DiscardUnknown: true}
	out := make([]*pb.Question, 0, len(raws))
	for _, raw := range raws {
		var q pb.Question
		if err := unmarshaler.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("decode question protojson: %w", err)
		}
		out = append(out, &q)
	}
	return out, nil
}

func runWSLoop(
	ctx context.Context,
	controllerBaseURL string,
	tokenFn func(context.Context) (string, error),
	hc *http.Client,
	pingInterval time.Duration,
	readTimeout time.Duration,
	emit func(Event),
	log *slog.Logger,
) error {
	wsURL, err := WSURL(controllerBaseURL)
	if err != nil {
		return err
	}
	if pingInterval <= 0 {
		pingInterval = defaultWSPingInterval
	}
	if readTimeout <= 0 {
		readTimeout = defaultWSReadTimeout
	}
	if log == nil {
		log = slog.Default()
	}

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		connectedAt := time.Now()
		err := serveWSOnce(ctx, wsURL, tokenFn, hc, pingInterval, readTimeout, emit, log)
		emit(Event{Kind: EventDisconnected})
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(connectedAt) > 15*time.Second {
			backoff = time.Second
		}
		log.Warn("t3-bridge WebSocket disconnected; reconnecting", "url", wsURL, "backoff", backoff, "err", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
			backoff = min(backoff*2, 30*time.Second)
		}
	}
}

func serveWSOnce(
	ctx context.Context,
	wsURL string,
	tokenFn func(context.Context) (string, error),
	hc *http.Client,
	pingInterval time.Duration,
	readTimeout time.Duration,
	emit func(Event),
	log *slog.Logger,
) error {
	headers := http.Header{}
	if tokenFn != nil {
		tokCtx, tokCancel := context.WithTimeout(ctx, 20*time.Second)
		tok, err := tokenFn(tokCtx)
		tokCancel()
		if err != nil {
			return fmt.Errorf("resolve controller auth token: %w", err)
		}
		if strings.TrimSpace(tok) != "" {
			headers.Set("Authorization", "Bearer "+strings.TrimSpace(tok))
		}
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		headers.Set("X-Hotbed-Host", host)
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 20*time.Second)
	defer dialCancel()

	opts := &websocket.DialOptions{HTTPHeader: headers}
	if hc != nil {
		opts.HTTPClient = hc
	}
	conn, _, err := websocket.Dial(dialCtx, wsURL, opts)
	if err != nil {
		return fmt.Errorf("dial %s: %w", wsURL, err)
	}
	conn.SetReadLimit(16 * 1024 * 1024)
	defer conn.CloseNow()

	log.Info("t3-bridge connected to controller", "url", wsURL)

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	var writeMu sync.Mutex
	sendText := func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, cancel := context.WithTimeout(connCtx, 15*time.Second)
		defer cancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}

	go func() {
		t := time.NewTicker(pingInterval)
		defer t.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-t.C:
				if err := sendText([]byte("ping")); err != nil {
					connCancel()
					return
				}
			}
		}
	}()

	for {
		readCtx, readCancel := context.WithTimeout(connCtx, readTimeout)
		_, data, err := conn.Read(readCtx)
		readCancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && connCtx.Err() == nil {
				return fmt.Errorf("read timeout after %s (no pong/frame received): %w", readTimeout, err)
			}
			return err
		}
		if bytes.Equal(data, []byte("pong")) || bytes.Equal(data, []byte("ping")) {
			continue
		}
		var frame wireMessage
		if err := json.Unmarshal(data, &frame); err != nil {
			log.Warn("t3-bridge ignoring malformed frame", "err", err)
			continue
		}
		switch frame.Type {
		case "snapshot":
			qs, err := decodeQuestions(frame.Questions)
			if err != nil {
				log.Warn("t3-bridge ignoring frame with undecodable question", "type", frame.Type, "err", err)
				continue
			}
			ams, err := decodeAgentMessages(frame.AgentMessages)
			if err != nil {
				log.Warn("t3-bridge ignoring undecodable snapshot agentMessages", "err", err)
			}
			rbs, err := decodeReviewBatches(frame.ReviewBatches)
			if err != nil {
				log.Warn("t3-bridge ignoring undecodable snapshot reviewBatches", "err", err)
			}
			emit(Event{Kind: EventSnapshot, Questions: qs, AgentMessages: ams, ReviewBatches: rbs})
			for _, raw := range frame.CIFailures {
				emitCIFailure(raw, emit, log)
			}
		case "thread_launch":
			emit(Event{Kind: EventThreadLaunch})
		case "ci_failure":
			emitCIFailure(frame.CIFailure, emit, log)
		case "update":
			qs, err := decodeQuestions(frame.Questions)
			if err != nil {
				log.Warn("t3-bridge ignoring frame with undecodable question", "type", frame.Type, "err", err)
				continue
			}
			emit(Event{Kind: EventUpdate, EventName: frame.Event, Questions: qs})
		case "intervention":
			if frame.Intervention != nil && frame.Intervention.CommandID != "" && frame.Intervention.T3CodeThreadID != "" {
				emit(Event{Kind: EventIntervention, Intervention: frame.Intervention})
			}
		case "memory":
			if len(frame.Memory) == 0 {
				continue
			}
			var notice pb.MemoryBridgeNotice
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(frame.Memory, &notice); err != nil {
				log.Warn("t3-bridge ignoring frame with undecodable memory notice", "err", err)
				continue
			}
			if notice.GetMemory().GetId() != 0 && len(notice.GetTargets()) > 0 {
				emit(Event{Kind: EventMemory, Memory: &notice})
			}
		case "agent":
			if len(frame.Agent) == 0 {
				continue
			}
			var notice pb.AgentBridgeNotice
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(frame.Agent, &notice); err != nil {
				log.Warn("t3-bridge ignoring frame with undecodable agent notice", "err", err)
				continue
			}
			if notice.GetAgent().GetId() != 0 && len(notice.GetTargets()) > 0 {
				emit(Event{Kind: EventAgent, Agent: &notice})
			}
		case "agent_message":
			if len(frame.AgentMessage) == 0 {
				continue
			}
			var notice pb.AgentMessageBridgeNotice
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(frame.AgentMessage, &notice); err != nil {
				log.Warn("t3-bridge ignoring frame with undecodable agent message notice", "err", err)
				continue
			}
			if notice.GetMessage().GetId() != 0 && notice.GetMessage().GetTargetT3CodeThreadId() != "" {
				emit(Event{Kind: EventAgentMessage, AgentMessage: &notice})
			}
		case "review":
			if len(frame.Review) == 0 {
				continue
			}
			var notice pb.ReviewBridgeNotice
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(frame.Review, &notice); err != nil {
				log.Warn("t3-bridge ignoring frame with undecodable review notice", "err", err)
				continue
			}
			if notice.GetBatch().GetId() != 0 && len(notice.GetTargetT3CodeThreadIds()) > 0 {
				emit(Event{Kind: EventReview, Review: &notice})
			}
		}
	}
}

func emitCIFailure(raw json.RawMessage, emit func(Event), log *slog.Logger) {
	var n pb.CIFailureBridgeNotice
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, &n); err != nil {
		log.Warn("t3-bridge ignoring undecodable CI failure", "err", err)
		return
	}
	emit(Event{Kind: EventCIFailure, CIFailure: &n})
}
