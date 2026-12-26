package profiler

import (
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Stores holds what a profiler sampled, and answers for each kind of profile
// from the store of it: the part of a Profiler that does not sample.
type Stores struct {
	CPU, Waits *Store
	// StatusOf says whether a kind is being sampled.
	StatusOf func(pb.ProfileKind) *pb.ProfilerStatus
}

// NewStores creates the stores of a profiler that samples CPUs at sampleHz.
func NewStores(sampleHz int32, statusOf func(pb.ProfileKind) *pb.ProfilerStatus) *Stores {
	return &Stores{CPU: NewStore(sampleHz), Waits: NewWaitStore(), StatusOf: statusOf}
}

func (s *Stores) of(req *pb.GetProfileRequest) *Store {
	if req.GetKind() == pb.ProfileKind_PROFILE_KIND_WAIT {
		return s.Waits
	}
	return s.CPU
}

// recordWait records sample, a thread just back on its CPU, as the wait it is of.
func (s *Stores) recordWait(sample Sample, wait sampledWait) {
	sample.Frames = waitFrames(sample.Frames, wait.forCPU())
	sample.Waited = wait.stands().Milliseconds()
	if wait.took() >= waitPeriod {
		sample.Since = sample.Timestamp.Add(-wait.took())
	}
	s.Waits.Record(sample)
}

func (s *Stores) Query(cmdID string, req *pb.GetProfileRequest, live bool) *pb.CommandProfile {
	of := s.of(req)
	return of.Query(cmdID, req, live, s.StatusOf(of.kind))
}

func (s *Stores) QueryNode(node string, req *pb.GetProfileRequest) *pb.CommandProfile {
	of := s.of(req)
	return of.QueryNode(node, req, s.StatusOf(of.kind))
}

func (s *Stores) Snapshot(cmdID string) *pb.CommandProfile {
	return WithWaits(s.CPU.Snapshot(cmdID, s.StatusOf(s.CPU.kind)), s.Waits.Snapshot(cmdID, s.StatusOf(s.Waits.kind)))
}

// Follow does nothing: a Profiler that samples overrides it.
func (s *Stores) Follow(string, string) (unfollow func()) { return func() {} }

func (s *Stores) Forget(cmdID string) {
	s.CPU.Forget(cmdID)
	s.Waits.Forget(cmdID)
}

// WithWaits is cpu, to be stored, with the profile of waits from the same
// profiler, which QueryProfile finds there. It is cpu alone if nothing waited.
func WithWaits(cpu, waits *pb.CommandProfile) *pb.CommandProfile {
	if waits.GetTotalSamples() > 0 {
		cpu.Waits = waits
	}
	return cpu
}

// Sampled reports whether p, or the waits stored with it, has any samples.
func Sampled(p *pb.CommandProfile) bool {
	return p.GetTotalSamples() > 0 || p.GetWaits().GetTotalSamples() > 0
}

// IsKind reports whether p, the reply to req, is of the kind that asked for: one
// too old to know of kinds answers with its CPU profile whatever was asked.
func IsKind(p *pb.CommandProfile, req *pb.GetProfileRequest) bool {
	const wait = pb.ProfileKind_PROFILE_KIND_WAIT
	return (p.GetKind() == wait) == (req.GetKind() == wait)
}
