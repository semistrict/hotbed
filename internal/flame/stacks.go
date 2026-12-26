package flame

import (
	"cmp"
	"slices"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// StackKey is a folded stack as a map key: its frames (AppendID's key of
// their indexes, root first), its leaf's frame type and its process name.
type StackKey struct {
	Frames   string
	LeafType string
	Comm     string
}

// Stacks counts samples by stack.
type Stacks map[StackKey]int64

// Folded is the stacks as messages naming the frames of the table their
// keys were built from, most sampled first (ties by frames, then process).
func (s Stacks) Folded() []*pb.FoldedStack {
	out := make([]*pb.FoldedStack, 0, len(s))
	for k, n := range s {
		out = append(out, &pb.FoldedStack{Frames: IDs(k.Frames), Samples: n, LeafType: k.LeafType, Comm: k.Comm})
	}
	slices.SortFunc(out, func(a, b *pb.FoldedStack) int {
		return cmp.Or(cmp.Compare(b.Samples, a.Samples), slices.Compare(a.Frames, b.Frames), cmp.Compare(a.Comm, b.Comm), cmp.Compare(a.LeafType, b.LeafType))
	})
	return out
}

// Functions counts, for each function samples were in, the samples it was
// in (its total, a recursive function's counted once a stack) and those it
// was the leaf of (its self). The zero Functions is empty and ready to use.
type Functions struct {
	byID    []int32 // by frame index, one more than its entry's, 0 for none
	entries []funcEntry
	gen     uint64
}

type funcEntry struct {
	id          uint32
	self, total int64
	lastGen     uint64
}

// Add counts n samples of the stack of frame indexes ids, root first.
func (f *Functions) Add(ids []uint32, n int64) {
	if len(ids) == 0 {
		return
	}
	if n := int(slices.Max(ids)) + 1; n > len(f.byID) {
		f.byID = append(f.byID, make([]int32, n-len(f.byID))...)
	}
	f.gen++
	gen := f.gen
	last := len(ids) - 1
	for i, id := range ids {
		if f.byID[id] == 0 {
			f.entries = append(f.entries, funcEntry{id: id})
			f.byID[id] = int32(len(f.entries))
		}
		e := &f.entries[f.byID[id]-1]
		if e.lastGen != gen {
			e.lastGen = gen
			e.total += n
		}
		if i == last {
			e.self += n
		}
	}
}

// Top is the functions counted, as shares of samples (none when it is 0), in
// SortFunctions' order.
func (f *Functions) Top(frames []*pb.ProfileFrame, samples int64) []*pb.ProfileFunction {
	out := make([]*pb.ProfileFunction, 0, len(f.entries))
	for _, e := range f.entries {
		fn := &pb.ProfileFunction{Frame: e.id, SelfSamples: e.self, TotalSamples: e.total}
		if samples > 0 {
			fn.SelfPct = 100 * float64(e.self) / float64(samples)
			fn.TotalPct = 100 * float64(e.total) / float64(samples)
		}
		out = append(out, fn)
	}
	SortFunctions(out, frames)
	return out
}

// SortFunctions puts the functions with most self samples first, then those
// with most in total, then by name in frames, which they index, and by index.
func SortFunctions(fns []*pb.ProfileFunction, frames []*pb.ProfileFrame) {
	slices.SortFunc(fns, func(a, b *pb.ProfileFunction) int {
		return cmp.Or(
			cmp.Compare(b.SelfSamples, a.SelfSamples),
			cmp.Compare(b.TotalSamples, a.TotalSamples),
			cmp.Compare(frames[a.Frame].Name, frames[b.Frame].Name),
			cmp.Compare(a.Frame, b.Frame),
		)
	})
}
