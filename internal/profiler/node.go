package profiler

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/flame"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// A node's profile: everything sampled on it in a ring of 5-second buckets,
// its stacks rooted at the program they ran in. What its VMs ran it cannot
// see, only how long each ran; MergeNode fills that in.

type nodeBucket struct {
	t         int64
	startedAt int64
	updatedAt int64
	// samples counts them all: the VMs' in vms, the others' in stacks and as
	// kernel or user.
	samples    int64
	kernel     int64
	user       int64
	stacks     flame.Stacks // naming frames in Store.nodeFrames
	leafCounts map[uint32]int64
	types      map[string]bool
	// vms counts, by VM, the samples taken while its own code ran.
	vms map[string]int64
}

func (b *nodeBucket) top() uint32 { return topFrame(b.leafCounts) }

// vcpuThread is how Firecracker names the threads that run a VM's vCPUs:
// "fc_vcpu 3" runs vCPU 3.
const vcpuThread = "fc_vcpu "

// ranGuest reports whether the sample was taken while a VM ran its own code.
// To its node, a vCPU's thread is then in the ioctl that runs the VM, with
// nothing of the kernel below it. What the node itself does for the VM (KVM
// handling an exit, Firecracker emulating a device) has other leaves, and is
// the node's work like any other.
func (s *Sample) ranGuest() bool {
	if s.VM == "" || !strings.HasPrefix(s.Comm, vcpuThread) {
		return false
	}
	leaf := s.Frames[len(s.Frames)-1]
	return leaf.FrameType != "kernel" && leaf.Name == "ioctl"
}

// program is what a node's profile files the sample under: the program that
// ran, not the thread, which for one of rustc's may be "lto cgu.07". A kernel
// thread runs none and goes by its own name.
func (s *Sample) program() string {
	return cmp.Or(s.Process, strings.TrimSpace(s.Comm))
}

var (
	// machined puts a VM in a cgroup of its own, machined-vm-UNIT-PID-SEQ, and
	// a measurement's VM is moved to one named just UNIT (vm.placePIDInBenchSlice).
	machinedVMRe = regexp.MustCompile(`(?m)/machined-vm-hotbed-vm-([^/\n]+)-\d+-\d+(?:/|$)`)
	benchVMRe    = regexp.MustCompile(`(?m)/hotbed-vm-([^/\n]+)(?:/|$)`)
)

// ExtractVMFromCgroup is the ID of the VM that the process with this
// /proc/<pid>/cgroup runs, "" for one that runs none.
func ExtractVMFromCgroup(cgroupContent string) string {
	for _, re := range []*regexp.Regexp{machinedVMRe, benchVMRe} {
		if m := re.FindStringSubmatch(cgroupContent); m != nil {
			return m[1]
		}
	}
	return ""
}

func (s *Store) recordNodeLocked(tsMs, bt int64, sample Sample, leafType string, isKernel bool) {
	b := s.nodeBuckets[bt]
	if b == nil {
		if len(s.nodeBuckets) >= s.maxNodeBuckets {
			oldest := slices.Min(slices.Collect(maps.Keys(s.nodeBuckets)))
			if bt < oldest {
				return
			}
			delete(s.nodeBuckets, oldest)
		}
		b = &nodeBucket{
			t:          bt,
			startedAt:  tsMs,
			updatedAt:  tsMs,
			stacks:     flame.Stacks{},
			leafCounts: map[uint32]int64{},
			types:      map[string]bool{},
			vms:        map[string]int64{},
		}
		s.nodeBuckets[bt] = b
	}
	b.startedAt = min(b.startedAt, tsMs)
	b.updatedAt = max(b.updatedAt, tsMs)
	b.samples++
	if sample.ranGuest() {
		b.vms[sample.VM]++
		return
	}
	if isKernel {
		b.kernel++
	} else {
		b.user++
	}
	var keyScratch [256]byte
	key := keyScratch[:0]
	if need := 4 * (len(sample.Frames) + 1); need > len(keyScratch) {
		key = make([]byte, 0, need)
	}
	program := sample.program()
	if program != "" && sample.Frames[0].Name != program {
		key = flame.AppendID(key, frameID(&s.nodeFrames, ResolvedFrame{Name: program, FrameType: "process"}))
	}
	root := len(key)
	var leaf uint32
	for _, fr := range sample.Frames {
		if fr.FrameType != "" {
			b.types[fr.FrameType] = true
		}
		leaf = frameID(&s.nodeFrames, fr)
		key = flame.AppendID(key, leaf)
	}
	stack := flame.StackKey{Frames: string(key), LeafType: leafType, Comm: program}
	if _, known := b.stacks[stack]; !known && len(b.stacks) >= maxStacksPerBucket {
		// Too many differ in this bucket to keep each: count its program.
		stack.Frames = string(flame.AppendID(key[:root], s.nodeFrames.ID(flame.Rare)))
	}
	b.stacks[stack]++
	b.leafCounts[leaf]++
	if n := len(s.nodeFrames.Frames()); n > s.maxNodeFrames && n > 2*s.nodeKept {
		s.compactNodeFramesLocked()
	}
}

// compactNodeFramesLocked rebuilds the node's frames table from the frames
// its buckets still name, dropping those of buckets the ring has let go.
func (s *Store) compactNodeFramesLocked() {
	old := s.nodeFrames.Frames()
	var t flame.Table
	remap := make([]uint32, len(old))
	resolve := func(id uint32) uint32 {
		if mapped := remap[id]; mapped != 0 {
			return mapped - 1
		}
		newID := t.ID(old[id])
		remap[id] = newID + 1
		return newID
	}
	var key []byte
	for _, b := range s.nodeBuckets {
		stacks := make(flame.Stacks, len(b.stacks))
		for k, cnt := range b.stacks {
			key = key[:0]
			flame.ForEachID(k.Frames, func(id uint32) {
				key = flame.AppendID(key, resolve(id))
			})
			k.Frames = string(key)
			stacks[k] += cnt
		}
		b.stacks = stacks
		leaves := make(map[uint32]int64, len(b.leafCounts))
		for id, cnt := range b.leafCounts {
			leaves[resolve(id)] += cnt
		}
		b.leafCounts = leaves
	}
	s.nodeFrames, s.nodeKept = t, len(t.Frames())
}

// QueryNode is what the ring holds of the time req asks for: the stacks its
// filters take, and in Vms how long each VM ran its own code, which no filter
// can judge and matched_samples leaves out (MergeNode settles both).
func (s *Store) QueryNode(node string, req *pb.GetProfileRequest, status *pb.ProfilerStatus) *pb.CommandProfile {
	raw := &pb.CommandProfile{
		Node:       node,
		Profiler:   EngineName,
		Live:       true,
		Active:     status.GetActive(),
		StatusNote: status.GetError(),
		SampleHz:   s.sampleHz,
	}
	stacks := flame.Stacks{}
	types := map[string]bool{}
	vms := map[string]int64{}
	s.mu.RLock()
	for _, b := range s.nodeBuckets {
		if !inWindow(req, b.t, bucketDurationMs) {
			continue
		}
		if raw.StartedAt == 0 || b.startedAt < raw.StartedAt {
			raw.StartedAt = b.startedAt
		}
		raw.UpdatedAt = max(raw.UpdatedAt, b.updatedAt)
		raw.TotalSamples += b.samples
		for sk, cnt := range b.stacks {
			stacks[sk] += cnt
		}
		for ft := range b.types {
			types[ft] = true
		}
		for id, cnt := range b.vms {
			vms[id] += cnt
		}
		raw.Buckets = append(raw.Buckets, &pb.ProfileBucket{
			T:             b.t,
			Samples:       b.samples,
			KernelSamples: b.kernel,
			UserSamples:   b.user,
			TopFrame:      b.top(),
			DurationMs:    bucketDurationMs,
		})
	}
	// Frames are never changed once recorded, so the copy shares them.
	raw.Frames = slices.Clone(s.nodeFrames.Frames())
	s.mu.RUnlock()

	slices.SortFunc(raw.Buckets, func(a, b *pb.ProfileBucket) int { return cmp.Compare(a.T, b.T) })
	raw.FrameTypes = sortedKeys(types)
	raw.Stacks = stacks.Folded()
	for id, n := range vms {
		raw.Vms = append(raw.Vms, &pb.ProfileVM{Id: id, Samples: n})
	}
	sortVMs(raw.Vms)
	return selectNode(raw, req)
}

// sortVMs puts the VMs that used most first.
func sortVMs(vms []*pb.ProfileVM) {
	slices.SortFunc(vms, func(a, b *pb.ProfileVM) int {
		return cmp.Or(cmp.Compare(b.Samples, a.Samples), cmp.Compare(a.Id, b.Id))
	})
}

// selectNode is raw, a node's profile, with only the stacks req's filters
// take, and the functions in those.
func selectNode(raw *pb.CommandProfile, req *pb.GetProfileRequest) *pb.CommandProfile {
	filter := newStackFilter(raw.Frames, req)
	out := nodeHeader(raw)
	var taken []flame.Weighted
	var fns flame.Functions
	comms := map[string]float64{}
	var key []byte
	for _, st := range raw.Stacks {
		// Every program is listed, also those the filters leave out, for the
		// next query to pick from.
		comms[st.Comm] += 0
		if !filter.takes(st) {
			continue
		}
		comms[st.Comm] += float64(st.Samples)
		out.MatchedSamples += st.Samples
		if st.LeafType == "kernel" {
			out.KernelSamples += st.Samples
		} else {
			out.UserSamples += st.Samples
		}
		fns.Add(st.Frames, st.Samples)
		key = key[:0]
		for _, id := range st.Frames {
			key = flame.AppendID(key, id)
		}
		taken = append(taken, flame.Weighted{
			StackKey: flame.StackKey{Frames: string(key), LeafType: st.LeafType, Comm: st.Comm},
			Samples:  float64(st.Samples),
		})
	}
	out.Comms = rankComms(comms)
	return fillNode(out, raw.Frames, taken, fns.Top(raw.Frames, out.MatchedSamples), raw.Buckets, req)
}

// nodeHeader is what p says of itself, without what it sampled.
func nodeHeader(p *pb.CommandProfile) *pb.CommandProfile {
	return &pb.CommandProfile{
		Node:         p.Node,
		Profiler:     p.Profiler,
		Live:         p.Live,
		Active:       p.Active,
		StatusNote:   p.StatusNote,
		SampleHz:     p.SampleHz,
		StartedAt:    p.StartedAt,
		UpdatedAt:    p.UpdatedAt,
		TotalSamples: p.TotalSamples,
		FrameTypes:   slices.Clone(p.FrameTypes),
		Vms:          p.Vms,
	}
}

// rankComms lists the programs sampled most first.
func rankComms(samples map[string]float64) []string {
	delete(samples, "")
	return slices.SortedFunc(maps.Keys(samples), func(a, b string) int {
		return cmp.Or(cmp.Compare(samples[b], samples[a]), cmp.Compare(a, b))
	})
}

// fillNode gives out these stacks, functions and buckets, which name frames
// by index, with a frames table of only those named. Stacks are condensed to
// the limit req asks for, and further until out fits MaxProfileBytes.
func fillNode(out *pb.CommandProfile, frames []*pb.ProfileFrame, stacks []flame.Weighted, fns []*pb.ProfileFunction, buckets []*pb.ProfileBucket, req *pb.GetProfileRequest) *pb.CommandProfile {
	limit := requestLimit(req)
	fns = slices.DeleteFunc(fns, func(fn *pb.ProfileFunction) bool { return flame.IsRare(frames[fn.Frame]) })
	fns = fns[:min(len(fns), limit, maxSnapshotFuncs)]
	rare := slices.IndexFunc(frames, flame.IsRare)
	if rare < 0 {
		rare = len(frames)
		frames = append(slices.Clip(frames), flame.Rare)
	}
	for ; ; limit /= 2 {
		stacks = flame.Condense(stacks, limit, uint32(rare))
		var kept []indexedStack
		for i, st := range flame.Round(stacks) {
			kept = append(kept, indexedStack{rawIdx: uint32(i), stack: st})
		}
		keepTop(out, frames, kept, fns, buckets)
		if limit <= 1 || proto.Size(out) <= MaxProfileBytes {
			return out
		}
	}
}
