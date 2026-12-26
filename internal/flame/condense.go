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
// the first at bytes of their frames. Iterative (no call-stack recursion) so a
// deeply nested stack can never overflow the goroutine stack (#20268).
func (c *condenser) condense(stacks []Weighted, at int) {
	type span struct {
		stacks []Weighted
		at     int
	}
	work := []span{{stacks: stacks, at: at}}
	for len(work) > 0 {
		cur := work[len(work)-1]
		work = work[:len(work)-1]
		s, depth := cur.stacks, cur.at
		var cut map[StackKey]float64
		for len(s) > 0 {
			if len(s[0].Frames) == depth {
				whole := s[0]
				for s = s[1:]; len(s) > 0 && s[0].StackKey == whole.StackKey; s = s[1:] {
					whole.Samples += s[0].Samples
				}
				c.out = append(c.out, whole)
				continue
			}
			next := s[0].Frames[depth : depth+frameLen]
			n, samples := 0, 0.0
			for n < len(s) && s[n].Frames[depth:depth+frameLen] == next {
				samples += s[n].Samples
				n++
			}
			alike := s[:n]
			s = s[n:]
			// Those cut before join those cut now, whatever they add up to.
			if samples >= c.least && next != c.rare {
				work = append(work, span{stacks: alike, at: depth + frameLen})
				continue
			}
			if cut == nil {
				cut = map[StackKey]float64{}
			}
			for _, st := range alike {
				k := StackKey{Frames: st.Frames[:depth] + c.rare, LeafType: st.LeafType}
				if depth > 0 { // else they are of many processes
					k.Comm = st.Comm
				}
				cut[k] += st.Samples
			}
		}
		for k, samples := range cut {
			c.out = append(c.out, Weighted{StackKey: k, Samples: samples})
		}
	}
}

// CondenseStacks condenses integer-sampled stacks to about limit stacks at
// most using the same prefix-cutting rule as Condense, keeping every sample
// and returning (out, origToOut) where out is sorted most-sampled first (ties
// by frames, comm, leafType) and origToOut[i] is the index in out that
// received stacks[i]'s samples.
func CondenseStacks(stacks []*pb.FoldedStack, limit int, rare uint32) ([]*pb.FoldedStack, []int) {
	if len(stacks) == 0 {
		return nil, nil
	}
	limit = max(limit, 1)
	type item struct {
		key     StackKey
		samples int64
		pos     int // index in cur before sorting
	}
	cur := make([]item, len(stacks))
	origToCur := make([]int, len(stacks))
	total := 0.0
	for i, st := range stacks {
		var kb []byte
		for _, id := range st.Frames {
			kb = AppendID(kb, id)
		}
		cur[i] = item{
			key:     StackKey{Frames: string(kb), LeafType: st.LeafType, Comm: st.Comm},
			samples: st.Samples,
			pos:     i,
		}
		origToCur[i] = i
		total += float64(st.Samples)
	}
	rareBytes := string(AppendID(nil, rare))
	least := 0.5
	for {
		slices.SortFunc(cur, func(a, b item) int {
			return cmp.Or(cmp.Compare(a.key.Frames, b.key.Frames), cmp.Compare(a.key.Comm, b.key.Comm), cmp.Compare(a.key.LeafType, b.key.LeafType))
		})
		stepMap := make([]int, len(cur))
		var nextCur []item
		type span struct {
			slice []item
			at    int
		}
		work := []span{{slice: cur, at: 0}}
		for len(work) > 0 {
			sp := work[len(work)-1]
			work = work[:len(work)-1]
			slice, at := sp.slice, sp.at
			var cutIdx map[StackKey]int
			for len(slice) > 0 {
				if len(slice[0].key.Frames) == at {
					outIdx := len(nextCur)
					whole := item{key: slice[0].key, samples: slice[0].samples, pos: outIdx}
					stepMap[slice[0].pos] = outIdx
					for slice = slice[1:]; len(slice) > 0 && slice[0].key == whole.key; slice = slice[1:] {
						whole.samples += slice[0].samples
						stepMap[slice[0].pos] = outIdx
					}
					nextCur = append(nextCur, whole)
					continue
				}
				next := slice[0].key.Frames[at : at+frameLen]
				n := 0
				var samples int64
				for n < len(slice) && slice[n].key.Frames[at:at+frameLen] == next {
					samples += slice[n].samples
					n++
				}
				alike := slice[:n]
				slice = slice[n:]
				if float64(samples) >= least && next != rareBytes {
					work = append(work, span{slice: alike, at: at + frameLen})
					continue
				}
				if cutIdx == nil {
					cutIdx = map[StackKey]int{}
				}
				for _, st := range alike {
					k := StackKey{Frames: st.key.Frames[:at] + rareBytes, LeafType: st.key.LeafType}
					if at > 0 {
						k.Comm = st.key.Comm
					}
					outIdx, ok := cutIdx[k]
					if !ok {
						outIdx = len(nextCur)
						cutIdx[k] = outIdx
						nextCur = append(nextCur, item{key: k, pos: outIdx})
					}
					nextCur[outIdx].samples += st.samples
					stepMap[st.pos] = outIdx
				}
			}
		}
		for i, cIdx := range origToCur {
			origToCur[i] = stepMap[cIdx]
		}
		cur = nextCur
		if len(cur) <= limit || least > total {
			break
		}
		least = max(2*least, total/float64(4*limit))
	}

	type outEntry struct {
		curIdx int
		stack  *pb.FoldedStack
	}
	entries := make([]outEntry, len(cur))
	for i, it := range cur {
		entries[i] = outEntry{
			curIdx: i,
			stack: &pb.FoldedStack{
				Frames:   IDs(it.key.Frames),
				Samples:  it.samples,
				LeafType: it.key.LeafType,
				Comm:     it.key.Comm,
			},
		}
	}
	slices.SortFunc(entries, func(a, b outEntry) int {
		return cmp.Or(
			cmp.Compare(b.stack.Samples, a.stack.Samples),
			slices.Compare(a.stack.Frames, b.stack.Frames),
			cmp.Compare(a.stack.Comm, b.stack.Comm),
			cmp.Compare(a.stack.LeafType, b.stack.LeafType),
		)
	})
	curToFinal := make([]int, len(cur))
	out := make([]*pb.FoldedStack, len(entries))
	for i, e := range entries {
		curToFinal[e.curIdx] = i
		out[i] = e.stack
	}
	origToOut := make([]int, len(stacks))
	for i, cIdx := range origToCur {
		origToOut[i] = curToFinal[cIdx]
	}
	return out, origToOut
}
