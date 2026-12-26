package profiler

import (
	"cmp"
	"errors"
	"math"
	"slices"

	"github.com/semistrict/hotbed/internal/flame"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// VMProfile is what the profilers inside one VM saw.
type VMProfile struct {
	ID string
	// Profiles are its boots' in the time asked for, each as QueryNode gave
	// it for the same request.
	Profiles []*pb.CommandProfile
	// Note says why there are none.
	Note string
}

// AdmitVM checks a profile from inside a VM, whose commands may have made it
// up, before it is merged with the node's: it must be one this build can read,
// and claim no more of any function or stack than it says was sampled.
func AdmitVM(p *pb.CommandProfile) error {
	if err := Admit(p); err != nil {
		return err
	}
	if p.Waits != nil {
		return errors.New("it has waits nobody asked for")
	}
	inStacks := int64(0)
	for _, st := range p.Stacks {
		if st.Samples < 0 || st.Samples > p.MatchedSamples-inStacks {
			return errors.New("its stacks have more samples than it took")
		}
		inStacks += st.Samples
	}
	for _, fn := range p.TopFunctions {
		if fn.SelfSamples < 0 || fn.SelfSamples > fn.TotalSamples || fn.TotalSamples > p.MatchedSamples {
			return errors.New("its functions have more samples than it took")
		}
	}
	for _, vm := range p.Vms {
		if vm.Samples < 0 || vm.Samples > p.TotalSamples {
			return errors.New("its VMs have more samples than it took")
		}
	}
	if p.KernelSamples < 0 || p.KernelSamples > p.MatchedSamples || p.MatchedSamples > p.TotalSamples {
		return errors.New("its counts of samples do not add up")
	}
	return nil
}

// noProfile roots the time of VMs that have no profile to break it down.
const noProfile = "VMs without a profile"

// MergeNode is node's profile with its VMs' time broken down by what ran
// inside them, by program across them all: ten VMs that each run rustc are one
// rustc.
//
// host's samples say how much CPU each VM used, and the VM's own say only on
// what: they are scaled to host's count. Taken as they are they would count
// that time twice, and wrongly: a guest's clock runs on while its vCPU waits
// for a CPU, so on a busy node it samples time it never got. Only when nothing
// was sampled on the host itself (a Mac's) do a VM's samples count as they are,
// and in a profile of waits: how long a guest's threads waited is theirs to say.
//
// It is VMTimeMeasured that tells these apart.
func MergeNode(host *pb.CommandProfile, vms []VMProfile, req *pb.GetProfileRequest) *pb.CommandProfile {
	m := nodeMerge{
		out:      nodeHeader(host),
		measured: VMTimeMeasured(host),
		stacks:   map[flame.StackKey]float64{},
		fns:      map[uint32]*mergedFunction{},
		comms:    map[string]float64{},
		types:    map[string]bool{},
		buckets:  map[int64]*mergedBucket{},
		req:      req,
	}
	m.out.Vms = nil
	used := map[string]int64{}
	for _, vm := range host.Vms {
		used[vm.Id] = vm.Samples
	}
	m.addBuckets(host, m.add(host, 1), 1, true)
	for _, vm := range vms {
		m.addVM(vm, used[vm.ID])
	}
	return m.profile()
}

// VMTimeMeasured reports whether host, a node's own profile, says how much of
// what it counts was each VM's, and lists all VMs that had any in Vms.
func VMTimeMeasured(host *pb.CommandProfile) bool {
	return host.Active && host.Kind != pb.ProfileKind_PROFILE_KIND_WAIT
}

type mergedFunction struct{ self, total float64 }

type mergedBucket struct {
	*pb.ProfileBucket
	kernel float64
	// top is how many samples the part of the node had here whose top frame
	// is the bucket's.
	top float64
}

type nodeMerge struct {
	out *pb.CommandProfile
	// measured says the host's own samples were taken, so they alone say how
	// much time there was.
	measured bool
	req      *pb.GetProfileRequest

	frames          flame.Table
	stacks          map[flame.StackKey]float64
	fns             map[uint32]*mergedFunction
	comms           map[string]float64
	types           map[string]bool
	buckets         map[int64]*mergedBucket
	matched, kernel float64
}

func (m *nodeMerge) addVM(vm VMProfile, used int64) {
	var sampled int64
	for _, p := range vm.Profiles {
		sampled += p.TotalSamples
	}
	if !m.measured {
		used = sampled
		m.out.TotalSamples += sampled
	}
	if used == 0 {
		return
	}
	entry := &pb.ProfileVM{Id: vm.ID, Samples: used}
	m.out.Vms = append(m.out.Vms, entry)
	if sampled == 0 {
		entry.Note = cmp.Or(vm.Note, "its profiler saw nothing run")
		m.addUnknown(vm.ID, float64(used))
		return
	}
	weight := float64(used) / float64(sampled)
	for _, p := range vm.Profiles {
		m.addBuckets(p, m.add(p, weight), weight, !m.measured)
		if !m.measured {
			m.out.Active = m.out.Active || p.Active
			m.out.SampleHz = cmp.Or(m.out.SampleHz, p.SampleHz)
			m.out.StartedAt = cmp.Or(min(m.out.StartedAt, p.StartedAt), m.out.StartedAt, p.StartedAt)
			m.out.UpdatedAt = max(m.out.UpdatedAt, p.UpdatedAt)
		}
		// VMs run inside this one, of which it knows as little.
		for _, inner := range p.Vms {
			m.addUnknown(vm.ID+"/"+inner.Id, weight*float64(inner.Samples))
		}
	}
	if m.out.Active {
		m.out.StatusNote = ""
	}
}

// addUnknown adds samples of a VM of which nothing more is known, should the
// request's filters take it by its name.
func (m *nodeMerge) addUnknown(id string, samples float64) {
	p := &pb.CommandProfile{
		Frames: []*pb.ProfileFrame{{Name: noProfile, FrameType: "process"}, {Name: id, FrameType: "unknown"}},
		Stacks: []*pb.FoldedStack{{Frames: []uint32{0, 1}, Samples: 1, LeafType: "unknown", Comm: noProfile}},
		Comms:  []string{noProfile},
	}
	if st := p.Stacks[0]; newStackFilter(p.Frames, m.req).takes(st.Frames, st.LeafType, st.Comm) {
		p.MatchedSamples = 1
		p.TopFunctions = []*pb.ProfileFunction{{Frame: 0, TotalSamples: 1}, {Frame: 1, SelfSamples: 1, TotalSamples: 1}}
	} else {
		p.Stacks = nil
	}
	m.add(p, samples)
}

// add adds what p, already as the request asks, sampled, each sample counting
// as weight. It returns where p's frames went.
func (m *nodeMerge) add(p *pb.CommandProfile, weight float64) []uint32 {
	remap := make([]uint32, len(p.Frames))
	for i, f := range p.Frames {
		remap[i] = m.frames.ID(f)
	}
	for _, c := range p.Comms {
		m.comms[c] += 0
	}
	for _, ft := range p.FrameTypes {
		m.types[ft] = true
	}
	m.matched += weight * float64(p.MatchedSamples)
	m.kernel += weight * float64(p.KernelSamples)
	left := p.MatchedSamples
	var key []byte
	for _, st := range p.Stacks {
		key = key[:0]
		for _, id := range st.Frames {
			key = flame.AppendID(key, remap[id])
		}
		n := weight * float64(st.Samples)
		m.stacks[flame.StackKey{Frames: string(key), LeafType: st.LeafType, Comm: st.Comm}] += n
		m.comms[st.Comm] += n
		left -= st.Samples
	}
	if left > 0 {
		// A guest that booted with an older hotbed-guestd leaves out its
		// rarest stacks.
		m.stacks[flame.StackKey{Frames: string(flame.AppendID(nil, m.frames.ID(flame.Rare)))}] += weight * float64(left)
	}
	for _, fn := range p.TopFunctions {
		id := remap[fn.Frame]
		f := m.fns[id]
		if f == nil {
			f = &mergedFunction{}
			m.fns[id] = f
		}
		f.self += weight * float64(fn.SelfSamples)
		f.total += weight * float64(fn.TotalSamples)
	}
	return remap
}

// addBuckets adds to the timeline what p, its frames now remap's, says of it:
// how many samples there were, if p's are the ones to count, how many of them
// a kernel's, and what ran most.
func (m *nodeMerge) addBuckets(p *pb.CommandProfile, remap []uint32, weight float64, count bool) {
	for _, b := range p.Buckets {
		mb := m.buckets[b.T]
		if mb == nil {
			if !count {
				continue // the node was not sampled then
			}
			mb = &mergedBucket{ProfileBucket: &pb.ProfileBucket{T: b.T, DurationMs: b.DurationMs, TopFrame: noTopFrame}}
			m.buckets[b.T] = mb
		}
		if count {
			mb.Samples += b.Samples
		}
		mb.kernel += weight * float64(b.KernelSamples)
		if own := weight * float64(b.KernelSamples+b.UserSamples); b.TopFrame != noTopFrame && own > mb.top {
			mb.top, mb.TopFrame = own, remap[b.TopFrame]
		}
	}
}

func (m *nodeMerge) profile() *pb.CommandProfile {
	out := m.out
	out.MatchedSamples = int64(math.Round(m.matched))
	out.KernelSamples = min(int64(math.Round(m.kernel)), out.MatchedSamples)
	out.UserSamples = out.MatchedSamples - out.KernelSamples
	out.Comms = rankComms(m.comms)
	out.FrameTypes = sortedKeys(m.types)
	sortVMs(out.Vms)

	stacks := make([]flame.Weighted, 0, len(m.stacks))
	for k, n := range m.stacks {
		stacks = append(stacks, flame.Weighted{StackKey: k, Samples: n})
	}
	frames := m.frames.Frames()
	fns := make([]*pb.ProfileFunction, 0, len(m.fns))
	for id, f := range m.fns {
		fn := &pb.ProfileFunction{Frame: id, SelfSamples: int64(math.Round(f.self)), TotalSamples: int64(math.Round(f.total))}
		if m.matched > 0 {
			fn.SelfPct, fn.TotalPct = 100*f.self/m.matched, 100*f.total/m.matched
		}
		fns = append(fns, fn)
	}
	flame.SortFunctions(fns, frames)
	buckets := make([]*pb.ProfileBucket, 0, len(m.buckets))
	for _, b := range m.buckets {
		b.KernelSamples = min(int64(math.Round(b.kernel)), b.Samples)
		b.UserSamples = b.Samples - b.KernelSamples
		buckets = append(buckets, b.ProfileBucket)
	}
	slices.SortFunc(buckets, func(a, b *pb.ProfileBucket) int { return cmp.Compare(a.T, b.T) })
	return fillNode(out, frames, stacks, fns, buckets, m.req)
}
