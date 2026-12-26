package profiler

import (
	"slices"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Every wait counts once, whichever of its two accounts comes, and in whatever
// order, with the whole stack if that comes in time.
func TestWaitNotes(t *testing.T) {
	start := time.UnixMilli(1_700_000_000_000)
	const wait300ms = sampledWait(uint64(300*time.Millisecond) << 1)
	id := waitID{thread: 7, wait: wait300ms}
	kernel := ResolvedFrame{Name: "do_nanosleep", FrameType: "kernel"}
	whole := Sample{CommandID: "c1", Timestamp: start, Comm: "nap", Frames: []ResolvedFrame{{Name: "main"}, kernel}}
	noted := Sample{CommandID: "c1", Timestamp: start, Comm: "nap", Frames: []ResolvedFrame{kernel}}

	for _, tc := range []struct {
		name string
		do   func(n *waitNotes, sampled func(at time.Time))
		want []string
	}{
		{"both", func(n *waitNotes, sampled func(time.Time)) {
			n.take(id, waitNote{noted, start})
			sampled(start.Add(notePatience / 4))
			n.settle("", start.Add(2*notePatience))
		}, []string{"main;do_nanosleep_[k] 300"}},
		{"sample first", func(n *waitNotes, sampled func(time.Time)) {
			sampled(start)
			n.take(id, waitNote{noted, start})
			n.settle("c1", start.Add(2*notePatience))
		}, []string{"main;do_nanosleep_[k] 300"}},
		{"no sample", func(n *waitNotes, _ func(time.Time)) {
			n.take(id, waitNote{noted, start})
			n.settle("", start.Add(notePatience))
			n.settle("c1", start.Add(2*notePatience))
		}, []string{"do_nanosleep_[k] 300"}},
		{"not yet", func(n *waitNotes, _ func(time.Time)) {
			n.take(id, waitNote{noted, start})
			n.settle("", start.Add(notePatience/2))
			n.settle("another", start.Add(notePatience/2))
		}, nil},
		{"command ended first", func(n *waitNotes, sampled func(time.Time)) {
			n.take(id, waitNote{noted, start})
			n.settle("c1", start)
			sampled(start.Add(notePatience / 4))
		}, []string{"do_nanosleep_[k] 300"}},
		{"another wait of the thread", func(n *waitNotes, sampled func(time.Time)) {
			n.take(id, waitNote{noted, start})
			n.take(waitID{id.thread, id.wait + 2}, waitNote{noted, start})
			sampled(start)
			n.settle("c1", start)
		}, []string{"do_nanosleep_[k] 300", "main;do_nanosleep_[k] 300"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStores(DefaultSampleHz, func(pb.ProfileKind) *pb.ProfilerStatus { return &pb.ProfilerStatus{Active: true} })
			n := newWaitNotes(s.recordWait)
			tc.do(n, func(at time.Time) {
				if n.sampled(id, at) {
					s.recordWait(whole, id.wait)
				}
			})
			p := s.Query("c1", &pb.GetProfileRequest{Kind: wait}, false)
			got := folded(p)
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("recorded %q, want %q", got, tc.want)
			}
			if len(n.open) != 0 && tc.name != "not yet" {
				t.Errorf("%d notes left open", len(n.open))
			}
			n.settle("", start.Add(time.Minute))
			n.settle("", start.Add(2*time.Minute))
			if len(n.told)+len(n.open) != 0 {
				t.Errorf("still remembers %d waits and %d notes minutes later", len(n.told), len(n.open))
			}
		})
	}
}
