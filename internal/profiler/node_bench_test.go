package profiler

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// BenchmarkQueryNode is what a full ring costs to read in a VM of 8 vCPUs that
// has built for 30 minutes: hardly two of its deep stacks are the same. It
// runs in the VM, on CPU its command also wants.
func BenchmarkQueryNode(b *testing.B) {
	for _, minutes := range []int{2, 30} {
		s := NewStore(20)
		rnd := rand.New(rand.NewPCG(1, 2))
		start := time.UnixMilli(bucketOf(1_795_300_000_000))
		for i := range minutes * 60 * 20 * 8 {
			frames := make([]ResolvedFrame, 0, 48)
			at := 0
			for d := range 20 + rnd.IntN(28) {
				at = at*3%4001 + int(rnd.ExpFloat64()*3)
				frames = append(frames, ResolvedFrame{Name: fmt.Sprintf("crate::module%d::function%d", d%7, at), Module: "librustc_driver.so", FrameType: "native"})
			}
			s.Record(Sample{Timestamp: start.Add(time.Duration(i) * time.Second / 160), Comm: "rustc", Process: "rustc", Frames: frames})
		}
		b.Run(fmt.Sprintf("%dm", minutes), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s.QueryNode("vm", &pb.GetProfileRequest{Limit: VMStacks}, &pb.ProfilerStatus{Active: true})
			}
		})
	}
}
