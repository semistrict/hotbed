package flame

import (
	"cmp"
	"math"
	"slices"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Rare is the frame that rare stacks end in where Condense cut them short.
var Rare = &pb.ProfileFrame{Name: "[rare stacks]", FrameType: "unknown"}

// IsRare reports whether f is Rare: no function, only where stacks were cut.
func IsRare(f *pb.ProfileFrame) bool {
	return f.GetName() == Rare.Name && f.GetFrameType() == Rare.FrameType
}

// Weighted is a stack and how many samples it stands for, which need not be
// whole: a VM's own sample can stand for part of one of its node's.
type Weighted struct {
	StackKey
	Samples float64
}

// Condense returns about limit stacks at most that account for every sample
// of stacks, which it reorders; ones alike become one. Nearly all stacks of a big build differ, so
// leaving out the rarest would lose most of its samples. Instead, where the
// stacks that go on alike have too few samples together, they are cut and end
// in the frame rare, which keeps every caller's share right.
//
// It cuts nothing worth half a sample while limit allows. Under a limit too
// small for even one stack, all of them end up in rare, one for each type of
// leaf.
func Condense(stacks []Weighted, limit int, rare uint32) []Weighted {
	limit = max(limit, 1)
	total := 0.0
	for _, st := range stacks {
		total += st.Samples
	}
	c := condenser{least: 0.5, rare: string(AppendID(nil, rare))}
	for {
		slices.SortFunc(stacks, compareWeighted)
		c.out = nil
		c.condense(stacks, 0)
		stacks = c.out
		if len(stacks) <= limit || c.least > total {
			return stacks
		}
		c.least = max(2*c.least, total/float64(4*limit))
	}
}

func compareWeighted(a, b Weighted) int {
	return cmp.Or(cmp.Compare(a.Frames, b.Frames), cmp.Compare(a.Comm, b.Comm), cmp.Compare(a.LeafType, b.LeafType))
}

// Round is the stacks as messages with whole samples, most sampled first. What
// rounding takes from one it gives to a neighbor in the tree, so they still
// add up to the same, and one left with none is dropped.
func Round(stacks []Weighted) []*pb.FoldedStack {
	slices.SortFunc(stacks, compareWeighted)
	whole := Stacks{}
	sum, given := 0.0, int64(0)
	for _, st := range stacks {
		sum += st.Samples
		if n := int64(math.Round(sum)) - given; n > 0 {
			whole[st.StackKey] += n
			given += n
		}
	}
	return whole.Folded()
}

// frameLen is how many bytes of a key AppendID gives each frame.
const frameLen = 4

type condenser struct {
	least float64
	rare  string
	out   []Weighted
}

// condense adds to c.out what becomes of stacks, which are sorted and alike in
// the first at bytes of their frames.
func (c *condenser) condense(stacks []Weighted, at int) {
	var cut map[StackKey]float64
	for len(stacks) > 0 {
		if len(stacks[0].Frames) == at {
			whole := stacks[0]
			for stacks = stacks[1:]; len(stacks) > 0 && stacks[0].StackKey == whole.StackKey; stacks = stacks[1:] {
				whole.Samples += stacks[0].Samples
			}
			c.out = append(c.out, whole)
			continue
		}
		next := stacks[0].Frames[at : at+frameLen]
		n, samples := 0, 0.0
		for n < len(stacks) && stacks[n].Frames[at:at+frameLen] == next {
			samples += stacks[n].Samples
			n++
		}
		alike := stacks[:n]
		stacks = stacks[n:]
		// Those cut before join those cut now, whatever they add up to.
		if samples >= c.least && next != c.rare {
			c.condense(alike, at+frameLen)
			continue
		}
		if cut == nil {
			cut = map[StackKey]float64{}
		}
		for _, st := range alike {
			k := StackKey{Frames: st.Frames[:at] + c.rare, LeafType: st.LeafType}
			if at > 0 { // else they are of many processes
				k.Comm = st.Comm
			}
			cut[k] += st.Samples
		}
	}
	for k, samples := range cut {
		c.out = append(c.out, Weighted{StackKey: k, Samples: samples})
	}
}
