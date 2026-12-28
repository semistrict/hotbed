//go:build !linux

package worker

import (
	"context"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/statedir"
)

func reconcileLinuxMachinedHostUnits(_ context.Context) (bool, error) {
	return false, nil
}

func ensureLinuxMachined(
	_ context.Context,
	_ hotbedv1connect.ClusterServiceClient,
	_, _ string,
	_ *ArtifactStore,
	remote *pb.WorkerConfig,
	_ statedir.VMConfig,
) (*pb.WorkerConfig, error) {
	return remote, nil
}
