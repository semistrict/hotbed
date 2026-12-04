package reapi

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

// ControllerDispatcher routes REAPI v2 execution requests through the Hotbed
// controller's fleet scheduler (REAPIService.DispatchREAPIAction).
type ControllerDispatcher struct {
	Client hotbedv1connect.REAPIServiceClient
}

// Dispatch implements Dispatcher.
func (d *ControllerDispatcher) Dispatch(ctx context.Context, req *pb.RunREAPIActionRequest) (*pb.RunREAPIActionResponse, error) {
	if d == nil || d.Client == nil {
		return nil, status.Error(codes.Unavailable, "controller REAPI dispatcher not configured")
	}
	resp, err := d.Client.DispatchREAPIAction(ctx, req)
	if err != nil {
		ae := api.FromConnect(err)
		switch ae.Code {
		case api.CodeNodesBusy, api.CodeWorkerUnreachable:
			return nil, status.Error(codes.ResourceExhausted, ae.Message)
		case api.CodeInvalidArgs:
			return nil, status.Error(codes.InvalidArgument, ae.Message)
		case api.CodeNotFound:
			return nil, status.Error(codes.FailedPrecondition, ae.Message)
		default:
			return nil, status.Error(codes.Unavailable, ae.Message)
		}
	}
	return resp, nil
}

// LocalFirstDispatcher runs an action on this worker's own executor when it
// can start right now (free slot, admission passes, matching platform), and
// hands it to Remote (the controller's fleet scheduler) otherwise. A local
// action skips the round trip through the controller's WebSocket tunnel.
type LocalFirstDispatcher struct {
	Local  *Executor
	Remote Dispatcher
}

// Dispatch implements Dispatcher.
func (d *LocalFirstDispatcher) Dispatch(ctx context.Context, req *pb.RunREAPIActionRequest) (*pb.RunREAPIActionResponse, error) {
	if resp, ok := d.Local.TryRunAction(ctx, req); ok {
		return resp, nil
	}
	return d.Remote.Dispatch(ctx, req)
}
