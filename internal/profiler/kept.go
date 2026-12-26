package profiler

import (
	"fmt"
	"slices"
	"sync"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	// A node's ring still has the time of a VM that stopped this long ago.
	keepStoppedVMs = defaultMaxNodeBuckets * bucketDurationMs * time.Millisecond
	// maxKeptVMBytes bounds what is kept of stopped VMs, encoded.
	maxKeptVMBytes = 32 << 20
	// VMStacks is how many stacks to ask a VM's profile for, to merge it with
	// others or keep it: enough that few are cut.
	VMStacks = 2000
)

// StoppedVMs keeps the profiles of VMs that stopped for as long as their
// node's ring has the time they used: a VM's profile is inside it, and it
// stops as soon as its command ends. The zero StoppedVMs is ready to use.
type StoppedVMs struct {
	mu    sync.Mutex
	vms   []stoppedVM // the one that stopped first, first
	bytes int
}

type stoppedVM struct {
	id                 string
	at                 time.Time
	startedAt, endedAt int64  // when it was first and last sampled
	profile            []byte // EncodeProfile's
}

// sampledIn reports whether the VM was sampled in the time req asks for, to the
// bucket, as its own ring would judge while it was up.
func (vm *stoppedVM) sampledIn(req *pb.GetProfileRequest) bool {
	first, last := bucketOf(vm.startedAt), bucketOf(vm.endedAt)
	return inWindow(req, first, last-first+bucketDurationMs)
}

// Keep keeps p, all that VM id's profiler saw until it stopped just now.
func (s *StoppedVMs) Keep(id string, p *pb.CommandProfile, now time.Time) error {
	if p.GetTotalSamples() == 0 {
		return nil
	}
	enc, err := EncodeProfile(p)
	if err != nil {
		return fmt.Errorf("keep the profile of VM %s: %w", id, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vms = append(s.vms, stoppedVM{id: id, at: now, startedAt: p.StartedAt, endedAt: p.UpdatedAt, profile: enc})
	s.bytes += len(enc)
	drop := 0
	for drop < len(s.vms) && (now.Sub(s.vms[drop].at) > keepStoppedVMs || s.bytes > maxKeptVMBytes) {
		s.bytes -= len(s.vms[drop].profile)
		drop++
	}
	s.vms = slices.Delete(s.vms, 0, drop)
	return nil
}

// Profiles is what req asks of VM id's profiles, one for each time it ran and
// stopped in the time req asks for. A profile does not say which stacks were
// sampled when, so one that only partly falls in that time counts whole.
func (s *StoppedVMs) Profiles(id string, req *pb.GetProfileRequest) ([]*pb.CommandProfile, error) {
	s.mu.Lock()
	var found [][]byte
	for _, vm := range s.vms {
		if vm.id == id && vm.sampledIn(req) {
			found = append(found, vm.profile)
		}
	}
	s.mu.Unlock()
	var out []*pb.CommandProfile
	for _, enc := range found {
		p, err := DecodeProfile(enc)
		if err != nil {
			return nil, fmt.Errorf("read the kept profile of VM %s: %w", id, err)
		}
		if !newStackFilter(p.Frames, req).all() {
			p = selectNode(p, req)
		}
		out = append(out, p)
	}
	return out, nil
}
