package profiler

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/flame"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	// A node's ring still has the time a VM used up to this long ago.
	keepVMs = defaultMaxNodeBuckets * bucketDurationMs * time.Millisecond
	// maxKeptVMBytes bounds what is kept of VMs, encoded.
	maxKeptVMBytes = 32 << 20
	// VMStacks is how many stacks to ask a VM's profile for, to merge it with
	// others or keep it: enough that few are cut.
	VMStacks = 2000
)

// VMProfiles keeps the last profile read of each boot of a node's VMs, for as
// long as the node's ring has the time they used. A VM's own is inside it: gone
// once it stops or is killed, and slow to come while its command takes all its
// CPU. The zero VMProfiles is ready to use.
type VMProfiles struct {
	mu    sync.Mutex
	vms   []keptVM // the one read first, first
	bytes int
}

type keptVM struct {
	id                 string
	at                 time.Time
	startedAt, endedAt int64  // when it was first and last sampled
	profile            []byte // EncodeProfile's
}

// sampledIn reports whether the VM was sampled in the time req asks for, to the
// bucket, as its own ring would judge while it was up.
func (vm *keptVM) sampledIn(req *pb.GetProfileRequest) bool {
	first, last := bucketOf(vm.startedAt), bucketOf(vm.endedAt)
	return inWindow(req, first, last-first+bucketDurationMs)
}

// sameBoot reports whether p, read of the same VM later, is of the same boot:
// a VM's profiler starts over with it.
func (vm *keptVM) sameBoot(p *pb.CommandProfile) bool { return p.StartedAt <= vm.endedAt }

// IDs lists the VMs of which there is a profile of the time req asks for.
func (s *VMProfiles) IDs(req *pb.GetProfileRequest) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, vm := range s.vms {
		if vm.sampledIn(req) {
			ids = append(ids, vm.id)
		}
	}
	return ids
}

// Keep keeps p, all that VM id's profiler has seen by now (WithWaits), in place
// of what was kept of the same boot.
func (s *VMProfiles) Keep(id string, p *pb.CommandProfile, now time.Time) error {
	if p.GetTotalSamples() == 0 {
		return nil
	}
	enc, err := EncodeProfile(p)
	if err != nil {
		return fmt.Errorf("keep the profile of VM %s: %w", id, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vms = slices.DeleteFunc(s.vms, func(vm keptVM) bool { return vm.id == id && vm.sameBoot(p) })
	s.vms = append(s.vms, keptVM{id: id, at: now, startedAt: p.StartedAt, endedAt: p.UpdatedAt, profile: enc})
	s.bytes = 0
	for _, vm := range s.vms {
		s.bytes += len(vm.profile)
	}
	drop := 0
	for drop < len(s.vms) && (now.Sub(s.vms[drop].at) > keepVMs || s.bytes > maxKeptVMBytes) {
		s.bytes -= len(s.vms[drop].profile)
		drop++
	}
	s.vms = slices.Delete(s.vms, 0, drop)
	return nil
}

// Profiles is what req asks of VM id's profiles, one for each time it booted in
// the time req asks for. live is what the VM itself just answered to req, nil if
// it did not, and stands for its boot. A kept profile does not say which stacks
// were sampled when, so one that only partly falls in that time counts whole.
func (s *VMProfiles) Profiles(id string, live *pb.CommandProfile, req *pb.GetProfileRequest) ([]*pb.CommandProfile, error) {
	answered := live.GetTotalSamples() > 0
	s.mu.Lock()
	var found [][]byte
	for _, vm := range s.vms {
		if vm.id == id && vm.sampledIn(req) && !(answered && vm.sameBoot(live)) {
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
		if req.GetKind() == pb.ProfileKind_PROFILE_KIND_WAIT {
			if p = p.Waits; p == nil {
				continue
			}
		} else {
			p.Waits = nil
		}
		if !newStackFilter(p.Frames, req).all() {
			p = selectNode(p, keyed(p.Stacks), req)
		}
		out = append(out, p)
	}
	if answered {
		out = append(out, live)
	}
	return out, nil
}

// keyed is stacks by what they are, naming the same frames.
func keyed(stacks []*pb.FoldedStack) flame.Stacks {
	out := make(flame.Stacks, len(stacks))
	var key []byte
	for _, st := range stacks {
		key = key[:0]
		for _, id := range st.Frames {
			key = flame.AppendID(key, id)
		}
		out[flame.StackKey{Frames: string(key), LeafType: st.LeafType, Comm: st.Comm}] += st.Samples
	}
	return out
}
