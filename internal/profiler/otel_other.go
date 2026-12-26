//go:build !(linux && (amd64 || arm64))

package profiler

import (
	"context"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// OTelProfiler is a stub on non-Linux hosts; continuous eBPF profiling runs on
// Linux amd64/arm64 workers.
type OTelProfiler struct{ *Stores }

func NewOTel(sampleHz int, _ string) *OTelProfiler {
	if sampleHz <= 0 {
		sampleHz = DefaultSampleHz
	}
	status := func(kind pb.ProfileKind) *pb.ProfilerStatus {
		st := &pb.ProfilerStatus{Engine: EngineName, Error: "continuous eBPF profiling requires a Linux amd64/arm64 worker"}
		if kind != pb.ProfileKind_PROFILE_KIND_WAIT {
			st.SampleHz = int32(sampleHz)
		}
		return st
	}
	return &OTelProfiler{NewStores(int32(sampleHz), status)}
}

func (p *OTelProfiler) Start(context.Context) error { return nil }
func (p *OTelProfiler) Stop()                       {}

func (p *OTelProfiler) Status() *pb.ProfilerStatus {
	return p.StatusOf(pb.ProfileKind_PROFILE_KIND_CPU)
}
