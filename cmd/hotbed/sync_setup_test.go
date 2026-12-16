package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

type fakeSetupClient struct {
	hotbedv1connect.WorkspaceServiceClient
	cmd *pb.Command
}

func (f *fakeSetupClient) GetCommand(_ context.Context, _ *pb.GetCommandRequest) (*pb.Command, error) {
	return f.cmd, nil
}

// Regression test for board #17291: when a workspace's setup command is
// cancelled (e.g. timed out waiting on CPU pressure on a saturated node),
// checkSetupCompleted must return a *setupCancelledError (CodeResourceExhausted)
// rather than silently allowing the caller to proceed without setup.
func TestCheckSetupCompletedRejectsCancelledSetup(t *testing.T) {
	t.Parallel()
	fc := &fakeSetupClient{}
	w := workerClients{calls: fc}
	ws := &pb.Workspace{Id: "y4ylku4x", Node: "vultr-cdg-2d98"}

	fc.cmd = &pb.Command{
		Id:     "u4g6ioalgu",
		State:  pb.CommandState_COMMAND_STATE_CANCELLED,
		Reason: "queued 15m0s without starting (waiting: CPU pressure 65%)",
	}
	err := checkSetupCompleted(t.Context(), w, ws, "u4g6ioalgu")
	if err == nil {
		t.Fatal("checkSetupCompleted(CANCELLED) = nil, want error")
	}
	var sc *setupCancelledError
	if !errors.As(err, &sc) {
		t.Fatalf("err = %T (%v), want *setupCancelledError", err, err)
	}
	if sc.workspaceID != "y4ylku4x" || sc.node != "vultr-cdg-2d98" || sc.commandID != "u4g6ioalgu" {
		t.Errorf("setupCancelledError = %+v", sc)
	}
	ae := api.FromConnect(err)
	if ae.Code != api.CodeNodesBusy {
		t.Errorf("api.Error.Code = %v, want CodeNodesBusy", ae.Code)
	}
	if !strings.Contains(ae.Message, "refusing to run without setup") {
		t.Errorf("api.Error.Message = %q, want refusal message", ae.Message)
	}
	if !strings.Contains(ae.Suggestion, "hotbed workspace release -w "+ws.GetId()) {
		t.Errorf("setup cancellation must suggest releasing the affected workspace, got %q", ae.Suggestion)
	}

	fc.cmd = &pb.Command{
		Id:    "u4g6ioalgu",
		State: pb.CommandState_COMMAND_STATE_SUCCEEDED,
	}
	if err := checkSetupCompleted(t.Context(), w, ws, "u4g6ioalgu"); err != nil {
		t.Errorf("checkSetupCompleted(SUCCEEDED) = %v, want nil", err)
	}
}
