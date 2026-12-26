package flame

import (
	"cmp"
	"container/heap"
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

// condenseNamed is which part of the limit root frames have the first claim to.
// cf-controller's profile-query.ts condenses as Condense does and has the same.
const condenseNamed = 8

// Condense returns limit stacks at most that account for every sample of
// stacks, which it reorders; ones alike become one. Nearly all stacks of a big
// build differ, so leaving out the rarest would lose most of its samples.
// Instead it follows the stacks from their roots, always on along those with
// most samples together, for as long as limit has room for where they part.
// Those it does not follow are cut there and end in the frame rare, which
// keeps every caller's share right. Less than half a sample is not worth
// following.
//
// An eighth of limit goes to the root frames with most samples before anything
// is followed further. A node's stacks are rooted at the program they ran in: a
// few with a lot below them would otherwise leave the others no names.
//
// Under a limit too small for even one stack, there is one for each type of
// leaf.
func Condense(stacks []Weighted, limit int, rare uint32) []Weighted {
	return condense(stacks, limit, rare).condensed()
}

func condense(stacks []Weighted, limit int, rare uint32) *condenser {
	c := newCondenser(stacks, max(limit, 1), rare)
	root := &cut{}
	root.kinds = c.kindsOf(0, len(c.stacks), false)
	c.count = len(root.kinds)
	c.branch(root, 0, len(c.stacks))
	roots := c.next
	slices.SortFunc(roots, branch.compare)
	named := min(max(limit, 1)/condenseNamed, len(roots))
	c.next = slices.Clone(roots[named:])
	for _, b := range roots[:named] {
		c.follow(b)
	}
	heap.Init(&c.next)
	for len(c.next) > 0 {
		c.follow(heap.Pop(&c.next).(branch))
	}
	return c
}

// CondenseStacks is Condense for stacks of whole samples, most sampled first,
// with the index among them of the one each of stacks became part of.
func CondenseStacks(stacks []*pb.FoldedStack, limit int, rare uint32) (condensed []*pb.FoldedStack, into []int) {
	weighted := make([]Weighted, len(stacks))
	for i, st := range stacks {
		weighted[i] = Weighted{StackKey{Frames: Key(st.Frames), LeafType: st.LeafType, Comm: st.Comm}, float64(st.Samples)}
	}
	whole := Stacks{}
	became := make(map[StackKey]StackKey, len(stacks))
	condense(slices.Clone(weighted), limit, rare).each(func(st Weighted, as StackKey) {
		whole[as] += int64(math.Round(st.Samples))
		became[st.StackKey] = as
	})
	condensed = whole.Folded()
	at := make(map[StackKey]int, len(condensed))
	for i, st := range condensed {
		at[StackKey{Frames: Key(st.Frames), LeafType: st.LeafType, Comm: st.Comm}] = i
	}
	into = make([]int, len(stacks))
	for i, st := range weighted {
		into[i] = at[became[st.StackKey]]
	}
	return condensed, into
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

// cut is where stacks that began alike part, or end.
type cut struct {
	at int // how many bytes of their frames are alike
	// comms says that those cut here are kept apart by process. Else each
	// goes without the name of its own: they are of too many.
	comms bool
	// kinds counts the stacks cut here by what is left of them, which is one
	// stack for each kind.
	kinds map[int32]int
}

// branch is the stacks from lo to before hi, which were cut at from and are
// alike for one frame more.
type branch struct {
	from    *cut
	lo, hi  int
	samples float64
}

// compare puts the branch to follow first first.
func (b branch) compare(o branch) int {
	return cmp.Or(cmp.Compare(o.samples, b.samples), cmp.Compare(b.lo, o.lo))
}

type branches []branch

func (s branches) Len() int           { return len(s) }
func (s branches) Less(i, j int) bool { return s[i].compare(s[j]) < 0 }
func (s branches) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }
func (s *branches) Push(b any)        { *s = append(*s, b.(branch)) }
func (s *branches) Pop() any {
	last := len(*s) - 1
	b := (*s)[last]
	*s = (*s)[:last]
	return b
}

type condenser struct {
	limit  int
	rare   string
	stacks []Weighted // sorted, no two the same
	// kind and mixed are what is left of each of stacks where it is cut, its
	// type of leaf, with its process and without.
	kind, mixed []int32

	count int        // how many stacks there are by now
	next  branches   // those that may be followed
	left  []branch   // those that stay cut
	whole []Weighted // those that ended before they were cut
}

func newCondenser(stacks []Weighted, limit int, rare uint32) *condenser {
	slices.SortFunc(stacks, compareWeighted)
	n := 0
	for _, st := range stacks {
		if n > 0 && stacks[n-1].StackKey == st.StackKey {
			stacks[n-1].Samples += st.Samples
			continue
		}
		stacks[n] = st
		n++
	}
	stacks = stacks[:n]
	c := &condenser{limit: limit, rare: string(AppendID(nil, rare)), stacks: stacks, kind: make([]int32, n), mixed: make([]int32, n)}
	ids := map[[2]string]int32{}
	id := func(leafType, comm string) int32 {
		k := [2]string{leafType, comm}
		if _, known := ids[k]; !known {
			ids[k] = int32(len(ids))
		}
		return ids[k]
	}
	for i, st := range stacks {
		c.kind[i], c.mixed[i] = id(st.LeafType, st.Comm), id(st.LeafType, "")
	}
	return c
}

// kindsOf counts the stacks from lo to before hi by kind.
func (c *condenser) kindsOf(lo, hi int, comms bool) map[int32]int {
	of := c.mixed
	if comms {
		of = c.kind
	}
	kinds := map[int32]int{}
	for lo < hi {
		n := lo + 1
		for n < hi && of[n] == of[lo] {
			n++
		}
		kinds[of[lo]] += n - lo
		lo = n
	}
	return kinds
}

// branch adds the branches that the stacks from lo to before hi, cut at from,
// part into.
func (c *condenser) branch(from *cut, lo, hi int) {
	for lo < hi && len(c.stacks[lo].Frames) == from.at { // they end here
		c.whole = append(c.whole, c.stacks[lo])
		lo++
	}
	for lo < hi {
		next := c.stacks[lo].Frames[from.at : from.at+frameLen]
		b := branch{from: from, lo: lo}
		for lo < hi && c.stacks[lo].Frames[from.at:from.at+frameLen] == next {
			b.samples += c.stacks[lo].Samples
			lo++
		}
		b.hi = lo
		if next == c.rare || b.samples < 0.5 {
			c.left = append(c.left, b)
			continue
		}
		heap.Push(&c.next, b)
	}
}

// follow keeps one frame more of b's stacks, if there is room.
func (c *condenser) follow(b branch) {
	to := &cut{at: b.from.at + frameLen}
	ended := b.lo // the ones that end there come first
	for ended < b.hi && len(c.stacks[ended].Frames) == to.at {
		ended++
	}
	freed := 0
	gone := c.kindsOf(b.lo, b.hi, b.from.comms)
	for kind, n := range gone {
		if b.from.kinds[kind] == n {
			freed++
		}
	}
	for _, to.comms = range []bool{true, false} {
		to.kinds = c.kindsOf(ended, b.hi, to.comms)
		more := ended - b.lo + len(to.kinds) - freed
		if more > 0 && c.count+more > c.limit {
			continue
		}
		c.count += more
		for kind, n := range gone {
			if b.from.kinds[kind] -= n; b.from.kinds[kind] == 0 {
				delete(b.from.kinds, kind)
			}
		}
		c.branch(to, b.lo, b.hi)
		return
	}
	c.left = append(c.left, b)
}

// each calls fn with each of the stacks, which are no longer in the caller's
// order, and the one it became part of.
func (c *condenser) each(fn func(st Weighted, as StackKey)) {
	for _, st := range c.whole {
		fn(st, st.StackKey)
	}
	for _, b := range c.left {
		var as StackKey
		for i, st := range c.stacks[b.lo:b.hi] {
			if i == 0 {
				as.Frames = st.Frames[:b.from.at] + c.rare
			}
			as.LeafType = st.LeafType
			if b.from.comms {
				as.Comm = st.Comm
			}
			fn(st, as)
		}
	}
}

func (c *condenser) condensed() []Weighted {
	stacks := map[StackKey]float64{}
	c.each(func(st Weighted, as StackKey) { stacks[as] += st.Samples })
	out := make([]Weighted, 0, len(stacks))
	for k, samples := range stacks {
		out = append(out, Weighted{StackKey: k, Samples: samples})
	}
	return out
}
