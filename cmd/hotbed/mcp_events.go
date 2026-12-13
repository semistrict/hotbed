package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/version"
)

// The controller owns the event catalog, filters and cursors. Keep extension
// fields opaque here so a new event needs no CLI release.
type eventParams struct {
	mcp.ParamsBase
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Cursor    json.RawMessage `json:"cursor,omitempty"`
	MaxAgeMs  *int64          `json:"maxAgeMs,omitempty"`
	MaxEvents *int            `json:"maxEvents,omitempty"`
}

type eventResult struct {
	mcp.ResultBase
	raw json.RawMessage
}

func (e *eventResult) MarshalJSON() ([]byte, error) { return e.raw, nil }

func (s *mcpServer) registerEvents(server *mcp.Server) error {
	for _, method := range []string{"events/list", "events/poll"} {
		err := mcp.AddReceivingCustomMethod(server, method, func(ctx context.Context, _ *mcp.ServerSession, params *eventParams) (*eventResult, error) {
			return s.controllerEvents(ctx, method, params)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *mcpServer) controllerEvents(ctx context.Context, method string, params *eventParams) (*eventResult, error) {
	const protocol = "2026-07-28"
	base, err := api.ControllerBaseURL(s.Controller)
	if err != nil {
		return nil, err
	}
	if params == nil {
		params = &eventParams{}
	}
	params.Meta = mcp.Meta{
		"io.modelcontextprotocol/protocolVersion":    protocol,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/events": map[string]any{}}},
		"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "hotbed", "version": version.String()},
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id, _ := jsonrpc.MakeID("events")
	body, err := jsonrpc.EncodeMessage(&jsonrpc.Request{ID: id, Method: method, Params: data})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", protocol)
	req.Header.Set("Mcp-Method", method)
	if params.Name != "" {
		req.Header.Set("Mcp-Name", params.Name)
	}
	if err = s.authorize(ctx, s.d, req.Header); err != nil {
		return nil, err
	}
	res, err := s.d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil {
		return nil, err
	}
	msg, err := jsonrpc.DecodeMessage(b)
	reply, ok := msg.(*jsonrpc.Response)
	if err != nil || !ok || reply.ID != id || len(b) > 1<<20 {
		return nil, fmt.Errorf("hotbed %s: invalid controller response (HTTP %d)", method, res.StatusCode)
	}
	if reply.Error != nil {
		return nil, reply.Error
	}
	if res.StatusCode != http.StatusOK || len(reply.Result) == 0 {
		return nil, fmt.Errorf("hotbed %s: HTTP %d", method, res.StatusCode)
	}
	return &eventResult{raw: reply.Result}, nil
}
