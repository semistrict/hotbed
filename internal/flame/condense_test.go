package flame

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"google.golang.org/protobuf/testing/protocmp"
)

const rareID = 99

func weigh(comm string, samples float64, ids ...uint32) Weighted {
	return Weighted{StackKey{Frames: key(ids...), LeafType: "native", Comm: comm}, samples}
}

// Within its limit every stack stays as it was; over it, the rare ones are
// cut where they leave the common ones, and callers keep their samples.
func TestCondenseCutsRareStacks(t *testing.T) {
	stacks := func() []Weighted {
		return []Weighted{
			weigh("rustc", 40, 1, 10, 20),
			weigh("rustc", 2, 1, 10, 21, 30),
			weigh("rustc", 1, 1, 10, 21, 31),
			weigh("rustc", 2, 1, 10, 22),
			weigh("ld", 30, 2, 10),
			weigh("sh", 1, 3, 11),
		}
	}
	want := []*pb.FoldedStack{
		{Frames: []uint32{1, 10, 20}, Samples: 40, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{2, 10}, Samples: 30, LeafType: "native", Comm: "ld"},
		{Frames: []uint32{1, 10, 21, 30}, Samples: 2, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{1, 10, 22}, Samples: 2, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{1, 10, 21, 31}, Samples: 1, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{3, 11}, Samples: 1, LeafType: "native", Comm: "sh"},
	}
	if diff := cmp.Diff(want, Round(Condense(stacks(), 6, rareID)), protocmp.Transform()); diff != "" {
		t.Errorf("within the limit (-want +got):\n%s", diff)
	}
	want = []*pb.FoldedStack{
		{Frames: []uint32{1, 10, 20}, Samples: 40, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{2, 10}, Samples: 30, LeafType: "native", Comm: "ld"},
		{Frames: []uint32{1, 10, rareID}, Samples: 5, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{3, 11}, Samples: 1, LeafType: "native", Comm: "sh"},
	}
	if diff := cmp.Diff(want, Round(Condense(stacks(), 4, rareID)), protocmp.Transform()); diff != "" {
		t.Errorf("over the limit (-want +got):\n%s", diff)
	}
}

// Stacks that are the same, among them those a VM's own profiler had cut, are
// one, and don't use up the limit.
func TestCondenseAddsUpTheSame(t *testing.T) {
	var stacks []Weighted
	for range 100 {
		stacks = append(stacks,
			weigh("rustc", 1, 1, 10),
			weigh("rustc", 1, 1, rareID),
			weigh("rustc", 0.001, 1, 11))
	}
	got := Condense(stacks, 2, rareID)
	if len(got) != 2 {
		t.Fatalf("%d stacks, want 2: %v", len(got), got)
	}
	want := []*pb.FoldedStack{
		{Frames: []uint32{1, 10}, Samples: 100, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{1, rareID}, Samples: 100, LeafType: "native", Comm: "rustc"},
	}
	if diff := cmp.Diff(want, Round(got), protocmp.Transform()); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// A few programs with a lot below them fill the limit, but don't cost the
// small ones beside them their names (#20249), and don't leave it half unused.
func TestCondenseKeepsSmallProgramsNames(t *testing.T) {
	var stacks []Weighted
	rnd := rand.New(rand.NewPCG(3, 4))
	for range 50_000 {
		proc := uint32(rnd.IntN(10))
		ids := []uint32{proc}
		for range 12 {
			ids = append(ids, 200+uint32(rnd.IntN(4)))
		}
		stacks = append(stacks, weigh("big", 1, ids...))
	}
	// 100 programs of 0.02% each, no two of whose samples are alike.
	const small = 100
	for proc := range uint32(small) {
		for i := range uint32(10) {
			stacks = append(stacks, weigh("small", 1, 20+proc, 1000+i))
		}
	}
	const limit = 1000
	got := Round(Condense(stacks, limit, rareID+100_000))
	named := 0
	for _, st := range got {
		if st.Comm == "small" {
			named++
			if st.Samples != 10 || len(st.Frames) != 2 {
				t.Errorf("a small program's stack is %v, want its 10 samples in one", st)
			}
		}
	}
	if named != small {
		t.Errorf("%d of %d small programs kept their names", named, small)
	}
	if len(got) > limit || len(got) < limit/2 {
		t.Errorf("%d stacks, want most of the %d allowed", len(got), limit)
	}
}

// When all stacks weigh the same, as many as fit are kept, not none.
func TestCondenseFillsItsLimitWithEquals(t *testing.T) {
	var stacks []Weighted
	for i := range uint32(1000) {
		stacks = append(stacks, weigh("java", 1, i%400, 500+i/400, 600+i, 1700+i))
	}
	for _, limit := range []int{1, 2, 200, 999, 1000} {
		if got := Round(Condense(slices.Clone(stacks), limit, rareID+100_000)); len(got) != limit {
			t.Errorf("%d stacks, want the %d allowed", len(got), limit)
		}
	}
}

// Under a program with more threads than there may be stacks, what they ran is
// still told apart, only not by thread.
func TestCondenseOfManyThreads(t *testing.T) {
	var stacks []Weighted
	for thread := range 300 {
		for i := range uint32(3) {
			stacks = append(stacks, weigh(fmt.Sprintf("t%03d", thread), 1, 1, 10+i, 100+uint32(thread)))
		}
	}
	got := Round(Condense(stacks, 100, rareID+100_000))
	perCaller := map[uint32]int64{}
	for _, st := range got {
		if len(st.Frames) < 2 {
			t.Fatalf("stack %v is cut at its root", st)
		}
		perCaller[st.Frames[1]] += st.Samples
	}
	if want := map[uint32]int64{10: 300, 11: 300, 12: 300}; !cmp.Equal(want, perCaller) {
		t.Errorf("samples by caller %v, want %v", perCaller, want)
	}
}

// However many stacks there are, how small a part of a sample each stands for
// and how low the limit, no sample is lost and each process keeps its share.
func TestCondenseLosesNoSamples(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	for _, limit := range []int{0, 1, 7, 100, 2000} {
		var stacks []Weighted
		total := 0.0
		byProcess := map[string]float64{}
		for range 20_000 {
			proc := uint32(rnd.IntN(3))
			ids := []uint32{proc}
			for range rnd.IntN(12) {
				ids = append(ids, 10+uint32(rnd.IntN(30)))
			}
			st := weigh([]string{"a", "b", "c"}[proc], 0.3, ids...)
			stacks = append(stacks, st)
			total += st.Samples
			byProcess[st.Comm] += st.Samples
		}
		got := Round(Condense(stacks, limit, rareID))
		if len(got) > max(limit, 1) {
			t.Errorf("limit %d: %d stacks", limit, len(got))
		}
		sum := int64(0)
		processes := map[string]int64{}
		for _, st := range got {
			sum += st.Samples
			processes[st.Comm] += st.Samples
			if i := slices.Index(st.Frames, rareID); i >= 0 && i != len(st.Frames)-1 {
				t.Fatalf("limit %d: stack %v goes on after it was cut", limit, st.Frames)
			}
		}
		if diff := float64(sum) - total; diff < -1 || diff > 1 {
			t.Errorf("limit %d: %d samples, want %.1f", limit, sum, total)
		}
		if limit < 7 {
			continue // too few stacks for each process to have one
		}
		for proc, want := range byProcess {
			if diff := float64(processes[proc]) - want; diff < -1 || diff > 1 {
				t.Errorf("limit %d: %d samples of process %s, want %.1f", limit, processes[proc], proc, want)
			}
		}
	}
}

func TestCondenseStacksMatchesCondenseAndMapsSources(t *testing.T) {
	in := []*pb.FoldedStack{
		{Frames: []uint32{1, 10, 20}, Samples: 40, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{1, 10, 21, 30}, Samples: 2, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{1, 10, 21, 31}, Samples: 1, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{1, 10, 22}, Samples: 2, LeafType: "native", Comm: "rustc"},
		{Frames: []uint32{2, 10}, Samples: 30, LeafType: "native", Comm: "ld"},
		{Frames: []uint32{3, 11}, Samples: 1, LeafType: "native", Comm: "sh"},
	}
	var weighted []Weighted
	for _, st := range in {
		weighted = append(weighted, weigh(st.Comm, float64(st.Samples), st.Frames...))
	}
	for _, limit := range []int{1, 2, 4, 6} {
		want := Round(Condense(slices.Clone(weighted), limit, rareID))
		got, origToOut := CondenseStacks(in, limit, rareID)
		if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
			t.Errorf("limit %d (-Condense +CondenseStacks):\n%s", limit, diff)
		}
		if len(origToOut) != len(in) {
			t.Fatalf("limit %d: origToOut len = %d, want %d", limit, len(origToOut), len(in))
		}
		sums := make([]int64, len(got))
		for i, outIdx := range origToOut {
			sums[outIdx] += in[i].Samples
		}
		for i, st := range got {
			if sums[i] != st.Samples {
				t.Errorf("limit %d: output stack %d samples = %d, mapped source sum = %d", limit, i, st.Samples, sums[i])
			}
		}
	}
}

// TestCondenseDeepStackDoesNotOverflow verifies that iterative Condense and
// CondenseStacks handle deeply nested stacks without growing the call stack (#20268).
func TestCondenseDeepStackDoesNotOverflow(t *testing.T) {
	const (
		depth      = 20_000
		deepRareID = uint32(depth + 100)
	)
	ids := make([]uint32, depth)
	for i := range ids {
		ids[i] = uint32(i + 1)
	}
	var kb []byte
	for _, id := range ids {
		kb = AppendID(kb, id)
	}
	gotW := Round(Condense([]Weighted{{StackKey: StackKey{Frames: string(kb), LeafType: "native", Comm: "deep"}, Samples: 5}}, 1, deepRareID))
	if len(gotW) != 1 || len(gotW[0].Frames) != depth || gotW[0].Samples != 5 {
		t.Fatalf("Condense(depth=%d) = %d stacks (frames=%d samples=%d)", depth, len(gotW), len(gotW[0].Frames), gotW[0].Samples)
	}
	gotS, orig := CondenseStacks([]*pb.FoldedStack{{Frames: ids, Samples: 5, LeafType: "native", Comm: "deep"}}, 1, deepRareID)
	if len(gotS) != 1 || len(gotS[0].Frames) != depth || gotS[0].Samples != 5 || len(orig) != 1 || orig[0] != 0 {
		t.Fatalf("CondenseStacks(depth=%d) = %d stacks (frames=%d samples=%d orig=%v)", depth, len(gotS), len(gotS[0].Frames), gotS[0].Samples, orig)
	}
}
