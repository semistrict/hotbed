package profiler

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const wait = pb.ProfileKind_PROFILE_KIND_WAIT

func testStores() *Stores {
	return NewStores(20, func(pb.ProfileKind) *pb.ProfilerStatus { return mergeStatus })
}

// waitOf is a wait of ms that ended at end, for cmd.
func waitOf(cmd string, end time.Time, ms int64, frames ...string) Sample {
	return Sample{CommandID: cmd, Timestamp: end, Since: end.Add(-time.Duration(ms) * time.Millisecond), Waited: ms, Comm: "make", Process: "make", Frames: native(frames...)}
}

func bucketsOf(p *pb.CommandProfile) map[int64]int64 {
	out := map[int64]int64{}
	for _, b := range p.Buckets {
		if b.Samples > 0 {
			out[(b.T-mergeStart.UnixMilli())/1000] = b.Samples
		}
	}
	return out
}

func equalBuckets(got, want map[int64]int64) bool {
	if len(got) != len(want) {
		return false
	}
	for t, n := range want {
		if got[t] != n {
			return false
		}
	}
	return true
}

// A wait is seen as it ends, but went on in every bucket since it began: a
// command that waited a minute for its child did so in all of that minute.
func TestWaitCountsWhereItWasWaited(t *testing.T) {
	s := testStores()
	s.Waits.Record(waitOf("c", mergeStart.Add(12*time.Second), 11_000, "main", "wait4"))
	want := map[int64]int64{0: 4000, 5: 5000, 10: 2000}
	req := &pb.GetProfileRequest{Kind: wait}
	for name, p := range map[string]*pb.CommandProfile{"command": s.Query("c", req, true), "node": s.QueryNode("n", req)} {
		if p.Kind != wait || p.TotalSamples != 11_000 || p.MatchedSamples != 11_000 || p.SampleHz != 0 {
			t.Errorf("%s: kind %v, %d of %d ms at %d Hz, want 11000 waited", name, p.Kind, p.MatchedSamples, p.TotalSamples, p.SampleHz)
		}
		if got := bucketsOf(p); !equalBuckets(got, want) {
			t.Errorf("%s: buckets %v, want %v", name, got, want)
		}
	}
	part := s.Query("c", &pb.GetProfileRequest{Kind: wait, FromMs: mergeStart.Add(5 * time.Second).UnixMilli(), ToMs: mergeStart.Add(9 * time.Second).UnixMilli()}, true)
	if part.MatchedSamples != 5000 {
		t.Errorf("in the middle 5 s it waited %d ms, want all 5000", part.MatchedSamples)
	}
}

// Sharing a sample out over buckets neither loses nor makes up any of it.
func TestSpansAddUp(t *testing.T) {
	for _, tc := range []struct {
		name           string
		ago, waited    int64 // ms
		spans          int
		unlikeDuration bool
	}{
		{"a CPU's", 0, 0, 1, false},
		{"a short wait, which stands for more", 0, 100, 1, true},
		{"within a bucket", 1500, 1500, 1, false},
		{"over odd parts of many", 33_333, 33_333, 8, false},
		{"for a week", 7 * 24 * 3600 * 1000, 7 * 24 * 3600 * 1000, 7*24*720 + 1, false},
	} {
		s := Sample{Timestamp: mergeStart.Add(2777 * time.Millisecond), Waited: tc.waited}
		if tc.ago > 0 {
			s.Since = s.Timestamp.Add(-time.Duration(tc.ago) * time.Millisecond)
		}
		spans := s.spans(bucketDurationMs, 1<<40)
		var sum int64
		for _, sp := range spans {
			sum += sp.samples
			if sp.from < sp.bucket || sp.to >= sp.bucket+bucketDurationMs || sp.from > sp.to {
				t.Fatalf("%s: span %+v is not in its bucket", tc.name, sp)
			}
			if over := sp.samples - (sp.to - sp.from); !tc.unlikeDuration && (over < -1 || over > 2) {
				t.Fatalf("%s: %d ms of the %d ms span %+v", tc.name, sp.samples, sp.to-sp.from, sp)
			}
		}
		if len(spans) != tc.spans || sum != max(1, tc.waited) {
			t.Errorf("%s: %d spans of %d in all, want %d of %d", tc.name, len(spans), sum, tc.spans, max(1, tc.waited))
		}
	}
	// A node keeps its last half hour: a wait of a week has no more of it. One
	// that ended as a bucket began was not in it.
	s := waitOf("", mergeStart, 7*24*3600*1000, "main")
	if got := s.spans(bucketDurationMs, 3); len(got) != 3 || got[0].bucket != mergeStart.UnixMilli()-bucketDurationMs || got[2].bucket != mergeStart.UnixMilli()-3*bucketDurationMs {
		t.Errorf("the last 3 buckets of a week = %+v", got)
	}
}

// A long wait must not grow a command's timeline past its bound, before or
// after others were recorded.
func TestLongWaitKeepsTimelineBounded(t *testing.T) {
	s := NewWaitStore()
	const day = 24 * 3600 * 1000
	s.Record(waitOf("c", mergeStart, 5000, "main"))
	s.Record(waitOf("c", mergeStart.Add(day*time.Millisecond), day, "main", "poll"))
	p := s.Query("c", &pb.GetProfileRequest{}, true, mergeStatus)
	var sum int64
	for _, b := range p.Buckets {
		sum += b.Samples
	}
	if len(p.Buckets) > maxCmdBuckets || p.TotalSamples != day+5000 || sum != p.TotalSamples {
		t.Errorf("%d buckets of %d ms in all, of %d waited; want at most %d of %d", len(p.Buckets), sum, p.TotalSamples, maxCmdBuckets, day+5000)
	}
}

func TestWaitFrames(t *testing.T) {
	frames := func(kernel ...string) []ResolvedFrame {
		out := native("main", "read")
		for _, n := range kernel {
			out = append(out, ResolvedFrame{Name: n, FrameType: "kernel"})
		}
		return out
	}
	names := func(frames []ResolvedFrame) []string {
		var out []string
		for _, f := range frames {
			out = append(out, f.Name)
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		in     []ResolvedFrame
		forCPU bool
		want   []string
	}{
		{"blocked", frames("ksys_read", "pipe_read", "schedule", "__schedule", "finish_task_switch.isra.0"), false, []string{"main", "read", "ksys_read", "pipe_read"}},
		{"preempted in a fault", frames("asm_exc_page_fault", "preempt_schedule_irq", "__schedule"), true, []string{"main", "read", noCPU.Name}},
		{"preempted in its own code", frames(), true, []string{"main", "read", noCPU.Name}},
		{"of a scheduler of its own", append(frames(), ResolvedFrame{Name: "schedule", FrameType: "native"}), false, []string{"main", "read", "schedule"}},
		{"with nothing but the scheduler", frames("schedule")[2:], false, []string{noCPU.Name}},
	} {
		if got := names(waitFrames(tc.in, tc.forCPU)); !slices.Equal(got, tc.want) {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// What a thread ran and what it waited in are never added up: they are of
// different units.
func TestStoresKeepKindsApart(t *testing.T) {
	s := testStores()
	recordTimes(s.CPU, 3, Sample{CommandID: "c", Comm: "make", Process: "make", Frames: native("main", "parse")})
	s.Waits.Record(waitOf("c", mergeStart, 700, "main", "wait4"))
	for _, tc := range []struct {
		kind pb.ProfileKind
		want []string
	}{
		{pb.ProfileKind_PROFILE_KIND_UNSPECIFIED, []string{"main;parse 3"}},
		{pb.ProfileKind_PROFILE_KIND_CPU, []string{"main;parse 3"}},
		{wait, []string{"main;wait4 700"}},
	} {
		req := &pb.GetProfileRequest{Kind: tc.kind}
		p := s.Query("c", req, true)
		if !slices.Equal(folded(p), tc.want) || !IsKind(p, req) {
			t.Errorf("%v of the command = %q, kind %v; want %q", tc.kind, folded(p), p.Kind, tc.want)
		}
		if got := folded(s.QueryNode("n", req)); len(got) != 1 || got[0] != "make;"+tc.want[0] {
			t.Errorf("%v of the node = %q, want make;%s", tc.kind, got, tc.want[0])
		}
	}

	// Its stored profile holds both, through the disk.
	path := filepath.Join(t.TempDir(), "c.pb.gz")
	if err := SaveProfile(path, s.Snapshot("c")); err != nil {
		t.Fatal(err)
	}
	stored, err := LoadProfile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := QueryProfile(stored, &pb.GetProfileRequest{Kind: wait}); got.Kind != wait || !slices.Equal(folded(got), []string{"main;wait4 700"}) {
		t.Errorf("stored waits = %q, kind %v", folded(got), got.Kind)
	}
	if got := QueryProfile(stored, &pb.GetProfileRequest{}); got.Waits != nil || !slices.Equal(folded(got), []string{"main;parse 3"}) {
		t.Errorf("stored CPU profile = %q, waits %v", folded(got), got.Waits)
	}

	s.Forget("c")
	if p := s.Snapshot("c"); Sampled(p) {
		t.Errorf("after Forget it has %v", p)
	}
}

// A command that never got to run on a CPU as it was sampled still has waits,
// and one stored before they were sampled says it has none.
func TestStoredProfileWithOneKind(t *testing.T) {
	s := testStores()
	s.Waits.Record(waitOf("c", mergeStart, 700, "nanosleep"))
	p := s.Snapshot("c")
	if !Sampled(p) || p.TotalSamples != 0 {
		t.Fatalf("snapshot of a command that only waited: sampled=%v, %d CPU samples", Sampled(p), p.TotalSamples)
	}
	if got := QueryProfile(p, &pb.GetProfileRequest{Kind: wait}); got.TotalSamples != 700 {
		t.Errorf("its waits = %d ms, want 700", got.TotalSamples)
	}
	req := &pb.GetProfileRequest{Kind: wait}
	if old := QueryProfile(&pb.CommandProfile{CommandId: "old", TotalSamples: 5}, req); !IsKind(old, req) || old.TotalSamples != 0 || old.StatusNote != noWaits {
		t.Errorf("waits of an older profile = %v, want none and why", old)
	}
}

// How long threads waited is not scaled to CPU time, as what they ran is, and a
// stopped VM's still counts.
func TestMergeNodeOfWaits(t *testing.T) {
	req := &pb.GetProfileRequest{Kind: wait}
	vmReq := &pb.GetProfileRequest{Kind: wait, Limit: VMStacks}
	vm1, vm2 := testStores(), testStores()
	recordTimes(vm1.CPU, 9, Sample{Comm: "make", Process: "make", Frames: native("parse")})
	vm1.Waits.Record(waitOf("", mergeStart, 700, "wait4"))
	vm2.Waits.Record(waitOf("", mergeStart, 300, "wait4"))

	all := func(s *Stores) *pb.CommandProfile {
		return WithWaits(s.QueryNode("vm", &pb.GetProfileRequest{Limit: VMStacks}), s.QueryNode("vm", vmReq))
	}
	var kept VMProfiles
	if err := kept.Keep("vm1", all(vm1), mergeStart); err != nil {
		t.Fatal(err)
	}
	stopped, err := kept.Profiles("vm1", nil, vmReq)
	if err != nil {
		t.Fatal(err)
	}
	host := NewStores(20, func(kind pb.ProfileKind) *pb.ProfilerStatus {
		return &pb.ProfilerStatus{Active: kind != wait, Error: "not on hosts"}
	})
	recordTimes(host.CPU, 2, vcpuSample("vm1", 0))
	p := MergeNode(host.QueryNode("n", req), []VMProfile{
		{ID: "vm1", Profiles: stopped},
		{ID: "vm2", Profiles: []*pb.CommandProfile{vm2.QueryNode("vm2", vmReq)}},
	}, req)
	if p.Kind != wait || !p.Active || p.StatusNote != "" || p.TotalSamples != 1000 || !slices.Equal(folded(p), []string{"make;wait4 1000"}) {
		t.Errorf("profile = %v, want the 1000 ms both waited", p)
	}

	cpu, err := kept.Profiles("vm1", nil, &pb.GetProfileRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cpu) != 1 || cpu[0].Waits != nil || !slices.Equal(folded(cpu[0]), []string{"make;parse 9"}) {
		t.Errorf("the stopped VM's CPU profile = %v, want what it ran alone", cpu)
	}
	if ids := kept.IDs(req); !slices.Equal(ids, []string{"vm1"}) {
		t.Errorf("VMs with a kept profile = %q", ids)
	}
}

// One too old to know of kinds answers with its CPU profile, which must not pass
// for one of waits.
func TestIsKindOfOldReply(t *testing.T) {
	for _, tc := range []struct {
		got, asked pb.ProfileKind
		want       bool
	}{
		{0, wait, false},
		{0, 0, true},
		{0, pb.ProfileKind_PROFILE_KIND_CPU, true},
		{pb.ProfileKind_PROFILE_KIND_CPU, 0, true},
		{wait, wait, true},
	} {
		if got := IsKind(&pb.CommandProfile{Kind: tc.got}, &pb.GetProfileRequest{Kind: tc.asked}); got != tc.want {
			t.Errorf("IsKind(%v, asked for %v) = %v, want %v", tc.got, tc.asked, got, tc.want)
		}
	}
}

// Stored waits are checked as the profile they are in is.
func TestAdmitChecksWaits(t *testing.T) {
	bad := &pb.CommandProfile{Waits: &pb.CommandProfile{Stacks: []*pb.FoldedStack{{Frames: []uint32{7}, Samples: 1}}}}
	if err := Admit(bad); err == nil {
		t.Error("Admit took waits with a stack of a frame they do not list")
	}
	nested := &pb.CommandProfile{Waits: &pb.CommandProfile{Waits: &pb.CommandProfile{}}}
	if err := Admit(nested); err == nil {
		t.Error("Admit took waits within waits")
	}
	if err := AdmitVM(&pb.CommandProfile{Waits: &pb.CommandProfile{}}); err == nil {
		t.Error("AdmitVM took waits nobody asked for")
	}
}
