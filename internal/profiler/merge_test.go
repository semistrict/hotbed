package profiler

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

var (
	mergeStart  = time.UnixMilli(1_795_300_000_000 / bucketDurationMs * bucketDurationMs)
	mergeStatus = &pb.ProfilerStatus{Active: true, Engine: EngineName, SampleHz: 20}
)

func recordTimes(s *Store, n int, sample Sample) {
	if sample.Timestamp.IsZero() {
		sample.Timestamp = mergeStart
	}
	for range n {
		s.Record(sample)
	}
}

func native(names ...string) []ResolvedFrame {
	var out []ResolvedFrame
	for _, n := range names {
		out = append(out, ResolvedFrame{Name: n, FrameType: "native"})
	}
	return out
}

// vcpuSample is one a host takes while VM id runs its own code.
func vcpuSample(id string, vcpu int) Sample {
	return Sample{VM: id, Comm: fmt.Sprintf("fc_vcpu %d", vcpu), Process: "firecracker", Frames: native("Vcpu::run", "ioctl")}
}

func topOf(p *pb.CommandProfile) []string {
	var out []string
	for _, fn := range p.TopFunctions {
		if fn.SelfSamples > 0 {
			out = append(out, fmt.Sprintf("%s %d %.0f%%", p.Frames[fn.Frame].Name, fn.SelfSamples, fn.SelfPct))
		}
	}
	return out
}

// twoBuilds is a node on which two VMs each ran rustc, and one of them ld too.
// The guests sampled at other rates than the host saw them run: vm1 four times
// as often, vm2 half.
func twoBuilds(t *testing.T, req *pb.GetProfileRequest) *pb.CommandProfile {
	t.Helper()
	host, vm1, vm2 := NewStore(20), NewStore(20), NewStore(20)
	recordTimes(host, 5, vcpuSample("vm1", 0))
	recordTimes(host, 5, vcpuSample("vm1", 1))
	recordTimes(host, 20, vcpuSample("vm2", 0))
	// The host's own work for a VM stays the host's.
	exit := vcpuSample("vm2", 0)
	exit.Frames = append(exit.Frames, ResolvedFrame{Name: "kvm_mmu_page_fault", FrameType: "kernel"})
	recordTimes(host, 3, exit)
	recordTimes(host, 7, Sample{Comm: "tokio-rt-worker", Process: "machined", Frames: native("serve_read")})

	recordTimes(vm1, 20, Sample{Comm: "lto cgu.00", Process: "rustc", Frames: native("codegen")})
	recordTimes(vm1, 12, Sample{Comm: "lto cgu.01", Process: "rustc", Frames: native("codegen")})
	recordTimes(vm1, 8, Sample{Comm: "ld", Process: "ld", Frames: native("relocate")})
	recordTimes(vm2, 9, Sample{Comm: "rustc", Process: "rustc", Frames: native("codegen")})
	recordTimes(vm2, 1, Sample{Comm: "rcu_preempt", Frames: []ResolvedFrame{{Name: "rcu_gp_kthread", FrameType: "kernel"}}})

	vmReq := &pb.GetProfileRequest{Query: req.Query, Comm: req.Comm, FrameType: req.FrameType, FromMs: req.FromMs, ToMs: req.ToMs, Limit: VMStacks}
	vms := []VMProfile{
		{ID: "vm1", Profiles: []*pb.CommandProfile{vm1.QueryNode("vm1", vmReq, mergeStatus)}},
		{ID: "vm2", Profiles: []*pb.CommandProfile{vm2.QueryNode("vm2", vmReq, mergeStatus)}},
	}
	for _, vm := range vms {
		if err := AdmitVM(vm.Profiles[0]); err != nil {
			t.Fatalf("AdmitVM(%s): %v", vm.ID, err)
		}
	}
	p := MergeNode(host.QueryNode("node", req, mergeStatus), vms, req)
	if err := Admit(p); err != nil {
		t.Fatalf("Admit: %v", err)
	}
	return p
}

// A node's profile shows what its VMs run, by program across all of them, and
// counts each sample the host took once: a VM's time is what the host saw it
// use, however often its own clock ticked.
func TestMergeNodeShowsWhatRunsInsideVMs(t *testing.T) {
	p := twoBuilds(t, &pb.GetProfileRequest{})
	if p.TotalSamples != 40 || p.MatchedSamples != 40 || p.KernelSamples != 5 || p.UserSamples != 35 {
		t.Errorf("total %d, matched %d, kernel %d, user %d; want 40, 40, 5, 35", p.TotalSamples, p.MatchedSamples, p.KernelSamples, p.UserSamples)
	}
	want := []string{
		"rustc;codegen 26", // 8 of vm1's 10 and 18 of vm2's 20
		"machined;serve_read 7",
		"firecracker;Vcpu::run;ioctl;kvm_mmu_page_fault_[k] 3",
		"ld;relocate 2",
		"rcu_preempt;rcu_gp_kthread_[k] 2",
	}
	got := folded(p)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("stacks = %q, want %q", got, want)
	}
	if want := []string{"codegen 26 65%", "serve_read 7 18%", "kvm_mmu_page_fault 3 8%", "rcu_gp_kthread 2 5%", "relocate 2 5%"}; !slices.Equal(topOf(p), want) {
		t.Errorf("top functions = %q, want %q", topOf(p), want)
	}
	if want := []string{"rustc", "machined", "firecracker", "ld", "rcu_preempt"}; !slices.Equal(p.Comms, want) {
		t.Errorf("programs = %q, want %q", p.Comms, want)
	}
	if len(p.Vms) != 2 || p.Vms[0].Id != "vm2" || p.Vms[0].Samples != 20 || p.Vms[1].Id != "vm1" || p.Vms[1].Samples != 10 {
		t.Errorf("VMs = %v, want vm2 with 20 and vm1 with 10", p.Vms)
	}
	if len(p.Buckets) != 1 || p.Buckets[0].Samples != 40 || p.Buckets[0].KernelSamples != 5 || p.Frames[p.Buckets[0].TopFrame].Name != "codegen" {
		t.Errorf("timeline = %v, want one bucket of 40 samples, 5 in a kernel, codegen on top", p.Buckets)
	}
}

// Filters reach inside the VMs, and leave the shares of what they take right.
func TestMergeNodeFilters(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  *pb.GetProfileRequest
		want []string
	}{
		{"program", &pb.GetProfileRequest{Comm: "rustc"}, []string{"rustc;codegen 26"}},
		{"query", &pb.GetProfileRequest{Query: "relocate"}, []string{"ld;relocate 2"}},
		{"type", &pb.GetProfileRequest{FrameType: "kernel"}, []string{"firecracker;Vcpu::run;ioctl;kvm_mmu_page_fault_[k] 3", "rcu_preempt;rcu_gp_kthread_[k] 2"}},
		{"window", &pb.GetProfileRequest{FromMs: mergeStart.Add(time.Minute).UnixMilli()}, nil},
	} {
		p := twoBuilds(t, tc.req)
		if got := folded(p); !slices.Equal(got, tc.want) {
			t.Errorf("%s: stacks = %q, want %q", tc.name, got, tc.want)
		}
		sum := int64(0)
		for _, st := range p.Stacks {
			sum += st.Samples
		}
		if p.MatchedSamples != sum {
			t.Errorf("%s: matched %d, its stacks have %d", tc.name, p.MatchedSamples, sum)
		}
	}
}

// A VM whose profile cannot be had keeps its time, in one place that names it,
// and says why.
func TestMergeNodeNamesVMsWithoutProfile(t *testing.T) {
	host := NewStore(20)
	recordTimes(host, 6, vcpuSample("vm1", 0))
	recordTimes(host, 2, vcpuSample("vm2", 0))
	merge := func(req *pb.GetProfileRequest) *pb.CommandProfile {
		return MergeNode(host.QueryNode("node", req, mergeStatus), []VMProfile{{ID: "vm1", Note: "not running"}, {ID: "vm2"}}, req)
	}
	p := merge(&pb.GetProfileRequest{})
	if want := []string{noProfile + ";vm1 6", noProfile + ";vm2 2"}; !slices.Equal(folded(p), want) || p.MatchedSamples != 8 {
		t.Errorf("%d samples in %q, want 8 in %q", p.MatchedSamples, folded(p), want)
	}
	if len(p.Vms) != 2 || p.Vms[0].Note != "not running" || p.Vms[1].Note == "" {
		t.Errorf("VMs = %v, want a note on each", p.Vms)
	}
	if p := merge(&pb.GetProfileRequest{Query: "rustc"}); p.MatchedSamples != 0 {
		t.Errorf("a query for rustc took %q", folded(p))
	}
}

// Where the host itself is not sampled, its VMs' samples are all there is.
func TestMergeNodeWithoutHostSamples(t *testing.T) {
	vm := NewStore(20)
	recordTimes(vm, 3, Sample{Comm: "rustc", Process: "rustc", Frames: native("codegen")})
	req := &pb.GetProfileRequest{}
	p := MergeNode(&pb.CommandProfile{Node: "mac", Live: true, StatusNote: "needs Linux"}, []VMProfile{
		{ID: "vm1", Profiles: []*pb.CommandProfile{vm.QueryNode("vm1", req, mergeStatus)}},
	}, req)
	if !p.Active || p.StatusNote != "" || p.TotalSamples != 3 || p.StartedAt != mergeStart.UnixMilli() || !slices.Equal(folded(p), []string{"rustc;codegen 3"}) {
		t.Errorf("profile = %v", p)
	}
	if len(p.Buckets) != 1 || p.Buckets[0].Samples != 3 {
		t.Errorf("timeline = %v, want the VM's", p.Buckets)
	}
}

// A guest older than its worker leaves out stacks over its limit; what they
// held shows as such.
func TestMergeNodeCountsStacksAGuestLeftOut(t *testing.T) {
	host := NewStore(20)
	recordTimes(host, 10, vcpuSample("vm1", 0))
	old := &pb.CommandProfile{
		Active: true, TotalSamples: 10, MatchedSamples: 10, UserSamples: 10,
		Frames: []*pb.ProfileFrame{{Name: "rustc", FrameType: "process"}, {Name: "codegen", FrameType: "native"}},
		Stacks: []*pb.FoldedStack{{Frames: []uint32{0, 1}, Samples: 4, LeafType: "native", Comm: "rustc"}},
	}
	if err := AdmitVM(old); err != nil {
		t.Fatal(err)
	}
	req := &pb.GetProfileRequest{}
	p := MergeNode(host.QueryNode("node", req, mergeStatus), []VMProfile{{ID: "vm1", Profiles: []*pb.CommandProfile{old}}}, req)
	if want := []string{"[rare stacks] 6", "rustc;codegen 4"}; !slices.Equal(folded(p), want) {
		t.Errorf("stacks = %q, want %q", folded(p), want)
	}
}

// A big build's stacks nearly all differ. A node's profile still accounts for
// every sample, within its limit, with each program's share right.
func TestNodeProfileKeepsRareStacks(t *testing.T) {
	s := NewStore(20)
	const n = 3 * maxStacksPerBucket
	for i := range n {
		sample := Sample{Timestamp: mergeStart, Process: "rustc", Frames: native("main", fmt.Sprintf("pass%d", i%50), fmt.Sprintf("leaf%d", i))}
		if i%4 == 0 {
			sample.Process, sample.Frames[0].Name = "ld", "link"
		}
		s.Record(sample)
	}
	p := s.QueryNode("node", &pb.GetProfileRequest{Limit: 100}, mergeStatus)
	if len(p.Stacks) > 100 {
		t.Errorf("%d stacks, want at most 100", len(p.Stacks))
	}
	byProgram := map[string]int64{}
	for _, f := range folded(p) {
		var samples int64
		at := strings.LastIndexByte(f, ' ')
		fmt.Sscan(f[at:], &samples)
		program, _, _ := strings.Cut(f[:at], ";")
		byProgram[program] += samples
	}
	if byProgram["ld"] != n/4 || byProgram["rustc"] != n-n/4 || len(byProgram) != 2 {
		t.Errorf("samples by program = %v, want ld %d and rustc %d", byProgram, n/4, n-n/4)
	}
	for _, fn := range p.TopFunctions {
		if strings.Contains(p.Frames[fn.Frame].Name, "rare") {
			t.Errorf("%v listed as a function", p.Frames[fn.Frame])
		}
	}
}

func TestExtractVMFromCgroup(t *testing.T) {
	for cgroup, want := range map[string]string{
		"0::/machined-vms/machined-vm-hotbed-vm-pkf2rt3g-81234-17\n":                 "pkf2rt3g",
		"0::/machined-vms/machined-vm-hotbed-vm-base-build-9-81234-17/vcpu\n":        "base-build-9",
		"0::/hotbed_bench.slice/hotbed-vm-ws-m\n":                                    "ws-m",
		"0::/hotbed.slice/hotbed-abc123.service\n":                                   "",
		"0::/system.slice/machined.service\n":                                        "",
		"12:cpu:/x\n0::/machined-vms/machined-vm-hotbed-vm-abc-1-2\n1:name=foo:/y\n": "abc",
	} {
		if got := ExtractVMFromCgroup(cgroup); got != want {
			t.Errorf("ExtractVMFromCgroup(%q) = %q, want %q", cgroup, got, want)
		}
	}
}

// What a guest says is checked before it is merged: its commands may have made
// it up.
func TestAdmitVMRefusesMadeUpProfiles(t *testing.T) {
	good := func() *pb.CommandProfile {
		s := NewStore(20)
		recordTimes(s, 4, Sample{Comm: "a", Frames: native("f", "g")})
		return s.QueryNode("vm", &pb.GetProfileRequest{}, mergeStatus)
	}
	if err := AdmitVM(good()); err != nil {
		t.Fatalf("a good profile: %v", err)
	}
	for name, spoil := range map[string]func(*pb.CommandProfile){
		"frame out of range": func(p *pb.CommandProfile) { p.Stacks[0].Frames[0] = 1000 },
		"stack over total":   func(p *pb.CommandProfile) { p.Stacks[0].Samples = 5 },
		"negative stack":     func(p *pb.CommandProfile) { p.Stacks[0].Samples = -1 },
		"function over":      func(p *pb.CommandProfile) { p.TopFunctions[0].TotalSamples = 9 },
		"negative total":     func(p *pb.CommandProfile) { p.TotalSamples = -4 },
		"kernel over":        func(p *pb.CommandProfile) { p.KernelSamples = 5 },
		"VM over":            func(p *pb.CommandProfile) { p.Vms = []*pb.ProfileVM{{Id: "x", Samples: 5}} },
		"stack too deep": func(p *pb.CommandProfile) {
			p.Stacks[0].Frames = make([]uint32, MaxStackDepth+1)
		},
		"too many total stack frames": func(p *pb.CommandProfile) {
			deep := make([]uint32, MaxStackDepth)
			n := MaxTotalStackFrames/MaxStackDepth + 1
			p.TotalSamples = int64(n)
			p.MatchedSamples = int64(n)
			p.Stacks = make([]*pb.FoldedStack, n)
			for i := range n {
				p.Stacks[i] = &pb.FoldedStack{Frames: deep, Samples: 1, LeafType: "native", Comm: "a"}
			}
		},
		"too many frames": func(p *pb.CommandProfile) {
			p.Frames = make([]*pb.ProfileFrame, MaxProfileFrames+1)
		},
	} {
		p := good()
		spoil(p)
		if err := AdmitVM(p); err == nil {
			t.Errorf("%s: admitted", name)
		}
	}
	// A stack right at MaxStackDepth is still admitted.
	atLimit := good()
	atLimit.Stacks[0].Frames = make([]uint32, MaxStackDepth)
	if err := AdmitVM(atLimit); err != nil {
		t.Fatalf("stack at MaxStackDepth (%d): %v", MaxStackDepth, err)
	}
}

// Whether a VM ran in the time asked for does not change as it stops: its kept
// profile counts by whole buckets, as its ring did.
func TestKeptVMRanWhenItsRingSaysSo(t *testing.T) {
	at := time.UnixMilli(bucketOf(mergeStart.UnixMilli())).Add(2 * time.Second)
	s := NewStore(20)
	recordTimes(s, 1, Sample{Timestamp: at, Comm: "a", Frames: native("fn")})
	recordTimes(s, 1, Sample{Timestamp: at.Add(20 * time.Second), Comm: "a", Frames: native("fn")})
	var kept VMProfiles
	if err := kept.Keep("vm", s.QueryNode("vm", &pb.GetProfileRequest{}, mergeStatus), at); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		from, to time.Duration
		want     bool
	}{
		{"to the last bucket before it", -time.Minute, -2*time.Second - time.Millisecond, false},
		{"to before its first sample, in that bucket", -time.Minute, -time.Second, true},
		{"from after its last sample, in that bucket", 21 * time.Second, time.Minute, true},
		{"from the bucket after it", 23 * time.Second, time.Minute, false},
	} {
		req := &pb.GetProfileRequest{FromMs: at.Add(tc.from).UnixMilli(), ToMs: at.Add(tc.to).UnixMilli()}
		if live := s.QueryNode("vm", req, mergeStatus).TotalSamples > 0; live != tc.want {
			t.Errorf("%s: in its ring %v, want %v", tc.name, live, tc.want)
		}
		ps, err := kept.Profiles("vm", nil, req)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(ps) > 0; got != tc.want {
			t.Errorf("%s: kept %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A stopped VM's profile is kept as long as its node has its time, each boot's
// where it falls in the time asked for, within a bound in all.
func TestVMProfiles(t *testing.T) {
	var kept VMProfiles
	profileAt := func(at time.Time, fn string) *pb.CommandProfile {
		s := NewStore(20)
		recordTimes(s, 2, Sample{Timestamp: at, Comm: "a", Frames: native(fn)})
		return s.QueryNode("vm", &pb.GetProfileRequest{}, mergeStatus)
	}
	keep := func(id, fn string, at time.Time) {
		t.Helper()
		if err := kept.Keep(id, profileAt(at, fn), at); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string, req *pb.GetProfileRequest) []string {
		t.Helper()
		ps, err := kept.Profiles(id, nil, req)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range ps {
			out = append(out, folded(p)...)
		}
		return out
	}
	keep("vm1", "first", mergeStart)
	keep("vm2", "other", mergeStart.Add(time.Minute))
	keep("vm1", "second", mergeStart.Add(10*time.Minute))
	if got, want := read("vm1", &pb.GetProfileRequest{}), []string{"a;first 2", "a;second 2"}; !slices.Equal(got, want) {
		t.Errorf("vm1's boots = %q, want %q", got, want)
	}
	if got, want := read("vm1", &pb.GetProfileRequest{FromMs: mergeStart.Add(5 * time.Minute).UnixMilli()}), []string{"a;second 2"}; !slices.Equal(got, want) {
		t.Errorf("vm1's last boot = %q, want %q", got, want)
	}
	if got, want := read("vm1", &pb.GetProfileRequest{Query: "first"}), []string{"a;first 2"}; !slices.Equal(got, want) {
		t.Errorf("vm1's first = %q, want %q", got, want)
	}
	keep("vm3", "late", mergeStart.Add(keepVMs+5*time.Minute))
	if got := append(read("vm2", &pb.GetProfileRequest{}), read("vm1", &pb.GetProfileRequest{})...); !slices.Equal(got, []string{"a;second 2"}) {
		t.Errorf("after %v = %q, want only what stopped since", keepVMs, got)
	}
}

// A VM read again while it is up replaces what was kept of that boot, and what
// it answers now stands for both; an earlier boot's stays beside it.
func TestVMProfilesOneForEachBoot(t *testing.T) {
	var kept VMProfiles
	read := func(fn string, from, to time.Duration) *pb.CommandProfile {
		s := NewStore(20)
		for _, at := range []time.Duration{from, to} {
			recordTimes(s, 1, Sample{Timestamp: mergeStart.Add(at), Comm: "a", Frames: native(fn)})
		}
		return s.QueryNode("vm", &pb.GetProfileRequest{}, mergeStatus)
	}
	profiles := func(live *pb.CommandProfile) []string {
		t.Helper()
		ps, err := kept.Profiles("vm", live, &pb.GetProfileRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range ps {
			out = append(out, folded(p)...)
		}
		return out
	}
	for _, p := range []*pb.CommandProfile{
		read("first_boot", 0, time.Minute),
		read("early", 3*time.Minute, 5*time.Minute),
		// Its ring has let go of its first bucket since.
		read("later", 4*time.Minute, 7*time.Minute),
	} {
		if err := kept.Keep("vm", p, mergeStart.Add(8*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := profiles(nil), []string{"a;first_boot 2", "a;later 2"}; !slices.Equal(got, want) {
		t.Errorf("while it does not answer = %q, want %q", got, want)
	}
	if got, want := profiles(read("now", 4*time.Minute, 8*time.Minute)), []string{"a;first_boot 2", "a;now 2"}; !slices.Equal(got, want) {
		t.Errorf("as it answers = %q, want %q", got, want)
	}
}
