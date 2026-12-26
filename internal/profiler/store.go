// Package profiler runs OpenTelemetry's always-on eBPF continuous profiler
// (go.opentelemetry.io/ebpf-profiler) on Linux workers, attributes every
// sampled stack trace to its hotbed command via cgroup v2, symbolizes native
// ELF/Go/Rust/C++ frames alongside kernel and interpreter frames, and makes
// collected profiles immediately queryable both live and after commands end.
package profiler

import (
	"bytes"
	"cmp"
	"context"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/flame"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	EngineName       = "opentelemetry-ebpf-profiler"
	DefaultSampleHz  = 20
	bucketDurationMs = 5000 // 5-second timeline buckets
	// noTopFrame marks a ProfileBucket with no recorded leaf frame (e.g.
	// when the command frame table is saturated and only unseen leaves arrived).
	noTopFrame uint32 = math.MaxUint32
	// noStack is no index of cmdAcc.stackList: that of a stack left out.
	noStack uint32 = math.MaxUint32
	// maxCmdBuckets bounds a command's timeline: past it, its buckets
	// double in length, two merging into one.
	maxCmdBuckets    = 720
	maxStacksPerCmd  = 4000
	maxSnapshotStack = 500
	maxSnapshotFuncs = 200
	// The node's ring buffer: 30 minutes of active 5-second buckets, each
	// with at most so many distinct stacks, and the frames table they share
	// compacted to the frames they still name once it outgrows these.
	defaultMaxNodeBuckets = 360
	maxStacksPerBucket    = 1000
	defaultMaxNodeFrames  = 32768
	// Per-command bounds on interned frames and process comm names so
	// long-running commands with JIT/dynamic frames cannot grow RAM without bound.
	defaultMaxCmdFrames = 65536
	defaultMaxCmdComms  = 256
	// MaxProfileBytes bounds an encoded CommandProfile, a query's reply or
	// the snapshot a finished command's event carries to the controller,
	// well under the 4 MiB Connect lets a message have: the least sampled
	// stacks give way until it fits.
	MaxProfileBytes = 1 << 20
)

// Profiler runs continuous profiling on a worker and serves live and finished
// command profiles as well as host-wide node profiles.
type Profiler interface {
	Start(ctx context.Context) error
	Stop()
	Status() *pb.ProfilerStatus
	Query(cmdID string, req *pb.GetProfileRequest, live bool) *pb.CommandProfile
	// QueryNode is what was sampled across the whole machine (Store.QueryNode).
	QueryNode(node string, req *pb.GetProfileRequest) *pb.CommandProfile
	Snapshot(cmdID string) *pb.CommandProfile
	// Follow tells of command cmdID, before it starts, whose processes all run
	// in the cgroup at cgroupDir or below: without it, the waits of those that
	// live shortest are missing. unfollow is to be called once they are gone.
	Follow(cmdID, cgroupDir string) (unfollow func())
	Forget(cmdID string)
}

// ResolvedFrame is one symbolized frame in a captured stack trace.
type ResolvedFrame struct {
	Name       string
	Module     string
	FrameType  string // kernel, native, go, python, v8, ruby, php, hotspot, perl, dotnet, unknown
	SourceFile string
	SourceLine int32
}

// Sample is a single stack trace sample attributed to a hotbed command.
type Sample struct {
	CommandID string
	// VM is the ID of the VM whose process this is, if it is one's.
	VM        string
	Timestamp time.Time
	// Comm is the thread's name, and Process that of the program it runs,
	// empty for a kernel thread or where it is not known.
	Comm    string
	Process string
	// Waited is how many milliseconds of waiting the sample stands for, and
	// Since when the wait began: it lasted until Timestamp. Both are zero in a
	// CPU profile, whose samples count one each.
	Waited int64
	Since  time.Time
	// Frames ordered root -> leaf (outermost caller first, innermost leaf last).
	Frames []ResolvedFrame
}

var (
	cgroupCmdRe      = regexp.MustCompile(`/hotbed-([a-z0-9]+)\.service(?:/|$)`)
	guestCgroupCmdRe = regexp.MustCompile(`/hotbed/([a-zA-Z0-9][a-zA-Z0-9._-]*)(?:/|$)`)
)

var hotbedCommandEnvPrefix = []byte("HOTBED_COMMAND=")

// ExtractCommandIDFromCgroup extracts the hotbed command ID from /proc/<pid>/cgroup content.
func ExtractCommandIDFromCgroup(cgroupContent string) string {
	for line := range strings.SplitSeq(cgroupContent, "\n") {
		if m := cgroupCmdRe.FindStringSubmatch(line); len(m) == 2 {
			return m[1]
		}
		if m := guestCgroupCmdRe.FindStringSubmatch(line); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

// ExtractCommandIDFromEnviron extracts HOTBED_COMMAND=<id> from NUL-delimited /proc/<pid>/environ.
func ExtractCommandIDFromEnviron(environ []byte) string {
	for entry := range bytes.SplitSeq(environ, []byte{0}) {
		if v, ok := bytes.CutPrefix(entry, hotbedCommandEnvPrefix); ok && len(v) > 0 {
			return string(v)
		}
	}
	return ""
}

type bucketAcc struct {
	t          int64
	samples    int64
	kernel     int64
	user       int64
	stacks     map[uint32]int64 // stackID in cmdAcc.stackList -> samples
	leafCounts map[uint32]int64
}

// topFrame returns the leaf sampled most in leafCounts, the first frame among
// equals, or noTopFrame if empty.
func topFrame(leafCounts map[uint32]int64) uint32 {
	if len(leafCounts) == 0 {
		return noTopFrame
	}
	var top uint32
	var topCnt int64
	for id, cnt := range leafCounts {
		if cnt > topCnt || (cnt == topCnt && id < top) {
			top, topCnt = id, cnt
		}
	}
	return top
}

func (b *bucketAcc) top() uint32 { return topFrame(b.leafCounts) }

type cmdAcc struct {
	startedAt int64
	updatedAt int64
	total     int64
	kernel    int64
	user      int64
	// frames lists each function seen once; stacks and leafCounts name frames
	// by index here.
	frames flame.Table
	// stackIndex and stackList intern distinct stacks per command (capped at
	// Store.maxCmdStacks) so buckets only hold compact uint32 stack IDs.
	stackIndex map[flame.StackKey]uint32
	stackList  []flame.StackKey
	comms      map[string]bool
	types      map[string]bool
	buckets    map[int64]*bucketAcc
	// bucketMs is how long each of buckets is.
	bucketMs int64
}

// frameID is fr's index in t, added if t lacks its function.
func frameID(t *flame.Table, fr ResolvedFrame) uint32 {
	if id, ok := t.Lookup(fr.Name, fr.FrameType); ok {
		return id
	}
	return t.ID(&pb.ProfileFrame{
		Name: fr.Name, Module: fr.Module, FrameType: fr.FrameType, SourceFile: fr.SourceFile, SourceLine: fr.SourceLine,
	})
}

// Store accumulates continuous profile samples per command and in a bounded
// host-wide ring buffer of 5-second buckets for the node.
type Store struct {
	kind           pb.ProfileKind
	sampleHz       int32
	maxNodeBuckets int
	maxNodeFrames  int
	maxCmdFrames   int
	maxCmdComms    int
	maxCmdStacks   int
	totalSamples   atomic.Int64

	mu          sync.RWMutex
	cmds        map[string]*cmdAcc
	nodeBuckets map[int64]*nodeBucket
	// nodeFrames lists the functions the node's buckets name; nodeKept is
	// how many it had after it was last compacted.
	nodeFrames flame.Table
	nodeKept   int
}

// NewStore creates a new in-memory continuous profile store.
func NewStore(sampleHz int32) *Store {
	if sampleHz <= 0 {
		sampleHz = DefaultSampleHz
	}
	return &Store{
		kind:           pb.ProfileKind_PROFILE_KIND_CPU,
		sampleHz:       sampleHz,
		maxNodeBuckets: defaultMaxNodeBuckets,
		maxNodeFrames:  defaultMaxNodeFrames,
		maxCmdFrames:   defaultMaxCmdFrames,
		maxCmdComms:    defaultMaxCmdComms,
		maxCmdStacks:   maxStacksPerCmd,
		cmds:           map[string]*cmdAcc{},
		nodeBuckets:    map[int64]*nodeBucket{},
	}
}

// NewWaitStore creates a Store for a profile of waits.
func NewWaitStore() *Store {
	s := NewStore(0)
	s.kind, s.sampleHz = pb.ProfileKind_PROFILE_KIND_WAIT, 0
	return s
}

// TotalSamples returns total samples observed across the node.
func (s *Store) TotalSamples() int64 { return s.totalSamples.Load() }

// span is the part of a sample that falls in one bucket.
type span struct {
	bucket   int64 // when it starts
	from, to int64
	samples  int64
}

// spans shares sample out over the buckets, width long, that it lasted through,
// the last first and no more of them than most: what was before those is left
// out.
func (s *Sample) spans(width int64, most int) []span {
	to := s.Timestamp.UnixMilli()
	from := to
	if !s.Since.IsZero() {
		from = min(to, s.Since.UnixMilli())
	}
	samples := max(1, s.Waited)
	took := max(1, to-from)
	var out []span
	left := samples
	for end := to; len(out) < most; {
		sp := span{bucket: end / width * width, to: end}
		sp.from = max(from, sp.bucket)
		// What is left before it: rounding must not lose any.
		before := int64(float64(samples) * float64(sp.from-from) / float64(took))
		if sp.from == from {
			before = 0
		}
		sp.samples = left - before
		left = before
		if sp.samples > 0 {
			out = append(out, sp)
		}
		if sp.from == from {
			break
		}
		end = sp.bucket - 1
	}
	return out
}

// Record ingests one stack sample into the node ring buffer and, when
// attributed to a hotbed command, into that command's accumulator.
func (s *Store) Record(sample Sample) {
	s.totalSamples.Add(1)
	if len(sample.Frames) == 0 {
		return
	}
	if sample.Timestamp.UnixMilli() == 0 {
		sample.Timestamp = time.Now()
	}
	leafType := sample.Frames[len(sample.Frames)-1].FrameType
	if leafType == "" {
		leafType = "native"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordNodeLocked(&sample, leafType)
	if sample.CommandID != "" {
		s.recordCmdLocked(&sample, leafType)
	}
}

func (s *Store) recordCmdLocked(sample *Sample, leafType string) {
	acc := s.cmds[sample.CommandID]
	if acc == nil {
		acc = &cmdAcc{
			startedAt:  sample.Timestamp.UnixMilli(),
			stackIndex: map[flame.StackKey]uint32{},
			comms:      map[string]bool{},
			types:      map[string]bool{},
			buckets:    map[int64]*bucketAcc{},
			bucketMs:   bucketDurationMs,
		}
		s.cmds[sample.CommandID] = acc
	}
	if sample.Comm != "" {
		if _, ok := acc.comms[sample.Comm]; ok || len(acc.comms) < s.maxCmdComms {
			acc.comms[sample.Comm] = true
		}
	}
	if !sample.Since.IsZero() {
		for sample.Timestamp.Sub(sample.Since).Milliseconds()/acc.bucketMs > maxCmdBuckets {
			acc.coarsen()
		}
	}
	stack, leaf := noStack, noTopFrame
	for i, sp := range sample.spans(acc.bucketMs, math.MaxInt) {
		b := acc.buckets[sp.bucket]
		if b == nil {
			b = &bucketAcc{
				t:          sp.bucket,
				stacks:     map[uint32]int64{},
				leafCounts: map[uint32]int64{},
			}
			acc.buckets[sp.bucket] = b
		}
		if i == 0 {
			stack, leaf = s.internCmdStack(acc, sample, leafType, len(b.stacks) < maxStacksPerBucket)
		}
		acc.startedAt = min(acc.startedAt, sp.from)
		acc.updatedAt = max(acc.updatedAt, sp.to)
		acc.total += sp.samples
		b.samples += sp.samples
		if leafType == "kernel" {
			acc.kernel += sp.samples
			b.kernel += sp.samples
		} else {
			acc.user += sp.samples
			b.user += sp.samples
		}
		if stack != noStack {
			if _, exists := b.stacks[stack]; exists || len(b.stacks) < maxStacksPerBucket {
				b.stacks[stack] += sp.samples
			}
		}
		if leaf != noTopFrame {
			b.leafCounts[leaf] += sp.samples
		}
	}
	for len(acc.buckets) > maxCmdBuckets {
		acc.coarsen()
	}
}

// internCmdStack is the ID of sample's stack in acc.stackList and of its leaf in
// acc.frames, added if they are new and there is room, which roomInBucket says
// of the bucket it is for: else noStack, and noTopFrame.
func (s *Store) internCmdStack(acc *cmdAcc, sample *Sample, leafType string, roomInBucket bool) (stack, leaf uint32) {
	// Look up all frames before interning so rejected stacks never grow
	// acc.frames or acc.stackList. Stack-allocate the scratch buffer for stacks
	// up to 64 frames deep.
	var idsScratch [256]byte
	ids := idsScratch[:0]
	if need := 4 * len(sample.Frames); need > len(idsScratch) {
		ids = make([]byte, 0, need)
	}
	allKnown := true
	for _, fr := range sample.Frames {
		id, ok := acc.frames.Lookup(fr.Name, fr.FrameType)
		if !ok {
			allKnown = false
			break
		}
		leaf = id
		ids = flame.AppendID(ids, id)
	}
	if allKnown {
		if sid, known := acc.stackIndex[flame.StackKey{Frames: string(ids), LeafType: leafType, Comm: sample.Comm}]; known {
			return sid, leaf
		}
	}
	room := roomInBucket && len(acc.stackList) < s.maxCmdStacks
	if !allKnown {
		if !room || !canInternFrames(&acc.frames, sample.Frames, s.maxCmdFrames) {
			leafFr := sample.Frames[len(sample.Frames)-1]
			if id, ok := acc.frames.Lookup(leafFr.Name, leafFr.FrameType); ok {
				return noStack, id
			}
			return noStack, noTopFrame
		}
		ids = ids[:0]
		for _, fr := range sample.Frames {
			if fr.FrameType != "" {
				acc.types[fr.FrameType] = true
			}
			leaf = frameID(&acc.frames, fr)
			ids = flame.AppendID(ids, leaf)
		}
	}
	if !room {
		return noStack, leaf
	}
	stack = uint32(len(acc.stackList))
	sk := flame.StackKey{Frames: string(ids), LeafType: leafType, Comm: sample.Comm}
	acc.stackList = append(acc.stackList, sk)
	acc.stackIndex[sk] = stack
	return stack, leaf
}

// canInternFrames reports whether interning all frames of stack into t stays
// within maxFrames without mutating t.
func canInternFrames(t *flame.Table, frames []ResolvedFrame, maxFrames int) bool {
	cur := len(t.Frames())
	if cur >= maxFrames {
		return false
	}
	if cur+len(frames) <= maxFrames {
		return true
	}
	seen := make(map[[2]string]struct{}, len(frames))
	missing := 0
	for _, fr := range frames {
		if _, ok := t.Lookup(fr.Name, fr.FrameType); ok {
			continue
		}
		k := [2]string{fr.Name, fr.FrameType}
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			missing++
			if cur+missing > maxFrames {
				return false
			}
		}
	}
	return true
}

// coarsen doubles the length of a's buckets, merging the two that each new
// one spans, so a command that runs for days keeps a timeline of at most
// maxCmdBuckets.
func (a *cmdAcc) coarsen() {
	a.bucketMs *= 2
	merged := make(map[int64]*bucketAcc, len(a.buckets)/2+1)
	for _, b := range a.buckets {
		t := b.t / a.bucketMs * a.bucketMs
		m := merged[t]
		if m == nil {
			m = &bucketAcc{
				t:          t,
				stacks:     make(map[uint32]int64, len(b.stacks)),
				leafCounts: make(map[uint32]int64, len(b.leafCounts)),
			}
			merged[t] = m
		}
		m.samples += b.samples
		m.kernel += b.kernel
		m.user += b.user
		for sid, n := range b.stacks {
			m.stacks[sid] += n
		}
		for id, n := range b.leafCounts {
			m.leafCounts[id] += n
		}
	}
	a.buckets = merged
}

// Snapshot returns a compact, self-contained CommandProfile suitable for
// persisting to disk or sending to the controller when a command finishes.
func (s *Store) Snapshot(cmdID string, status *pb.ProfilerStatus) *pb.CommandProfile {
	return s.Query(cmdID, &pb.GetProfileRequest{
		Target: &pb.GetProfileRequest_CommandId{CommandId: cmdID},
		Limit:  maxSnapshotStack,
	}, false, status)
}

// Forget drops in-memory profile data for a command after it has been persisted.
func (s *Store) Forget(cmdID string) {
	s.mu.Lock()
	delete(s.cmds, cmdID)
	s.mu.Unlock()
}

// Query builds a filtered CommandProfile view from live in-memory samples.
// Time-range filtering (from_ms / to_ms) filters buckets, stacks, and top functions.
func (s *Store) Query(cmdID string, req *pb.GetProfileRequest, live bool, status *pb.ProfilerStatus) *pb.CommandProfile {
	s.mu.RLock()
	acc := s.cmds[cmdID]
	if acc == nil {
		s.mu.RUnlock()
		p := emptyProfile(cmdID, live, s.sampleHz, status)
		p.Kind = s.kind
		return p
	}
	// Frames are never changed once recorded, so the copy shares them.
	raw := &pb.CommandProfile{
		CommandId:    cmdID,
		Kind:         s.kind,
		Profiler:     EngineName,
		Live:         live,
		Active:       status.GetActive(),
		StatusNote:   status.GetError(),
		SampleHz:     s.sampleHz,
		StartedAt:    acc.startedAt,
		UpdatedAt:    acc.updatedAt,
		TotalSamples: acc.total,
		Comms:        sortedKeys(acc.comms),
		FrameTypes:   sortedKeys(acc.types),
		Frames:       slices.Clone(acc.frames.Frames()),
	}
	type bucketStackSnap struct {
		sid     uint32
		samples int64
	}
	type bucketSnap struct {
		pb     *pb.ProfileBucket
		stacks []bucketStackSnap
	}
	stackTotals := map[uint32]int64{}
	bucketSnaps := make([]bucketSnap, 0, len(acc.buckets))
	for _, b := range acc.buckets {
		if !inWindow(req, b.t, acc.bucketMs) {
			continue
		}
		raw.KernelSamples += b.kernel
		raw.UserSamples += b.user
		bs := make([]bucketStackSnap, 0, len(b.stacks))
		for sid, cnt := range b.stacks {
			stackTotals[sid] += cnt
			bs = append(bs, bucketStackSnap{sid: sid, samples: cnt})
		}
		bucketSnaps = append(bucketSnaps, bucketSnap{
			pb: &pb.ProfileBucket{
				T:             b.t,
				Samples:       b.samples,
				KernelSamples: b.kernel,
				UserSamples:   b.user,
				TopFrame:      b.top(),
				DurationMs:    acc.bucketMs,
			},
			stacks: bs,
		})
	}
	type presentStack struct {
		sid     uint32
		key     flame.StackKey
		samples int64
	}
	present := make([]presentStack, 0, len(stackTotals))
	for sid, cnt := range stackTotals {
		present = append(present, presentStack{
			sid:     sid,
			key:     acc.stackList[sid],
			samples: cnt,
		})
	}
	s.mu.RUnlock()

	raw.Stacks = make([]*pb.FoldedStack, len(present))
	sidToRaw := make(map[uint32]uint32, len(present))
	for i, ps := range present {
		sidToRaw[ps.sid] = uint32(i)
		raw.Stacks[i] = &pb.FoldedStack{
			Frames:   flame.IDs(ps.key.Frames),
			Samples:  ps.samples,
			LeafType: ps.key.LeafType,
			Comm:     ps.key.Comm,
		}
	}
	slices.SortFunc(bucketSnaps, func(a, b bucketSnap) int { return cmp.Compare(a.pb.T, b.pb.T) })
	raw.Buckets = make([]*pb.ProfileBucket, len(bucketSnaps))
	for i, bs := range bucketSnaps {
		if len(bs.stacks) > 0 {
			bs.pb.StackIndexes = make([]uint32, len(bs.stacks))
			bs.pb.StackSamples = make([]int64, len(bs.stacks))
			for j, st := range bs.stacks {
				bs.pb.StackIndexes[j] = sidToRaw[st.sid]
				bs.pb.StackSamples[j] = st.samples
			}
		}
		raw.Buckets[i] = bs.pb
	}
	return summarize(raw, req)
}

// QueryProfile applies GetProfileRequest filters to an already-persisted
// CommandProfile (e.g. loaded from controller SQLite for a finished command).
func QueryProfile(raw *pb.CommandProfile, req *pb.GetProfileRequest) *pb.CommandProfile {
	if raw == nil {
		return nil
	}
	if req.GetKind() == pb.ProfileKind_PROFILE_KIND_WAIT && raw.Kind != pb.ProfileKind_PROFILE_KIND_WAIT {
		if raw.Waits == nil {
			return &pb.CommandProfile{CommandId: raw.CommandId, Kind: req.Kind, Profiler: raw.Profiler, StatusNote: noWaits}
		}
		raw = raw.Waits
	}
	return summarize(raw, req)
}

// noWaits is what a finished command's profile of waits says when it has none.
const noWaits = "no waits were sampled for this command"

// bucketOf is when the 5-second bucket that holds tsMs starts.
func bucketOf(tsMs int64) int64 { return tsMs / bucketDurationMs * bucketDurationMs }

// inWindow reports whether a bucket is in the time req asks for.
func inWindow(req *pb.GetProfileRequest, t, durationMs int64) bool {
	from, to := req.GetFromMs(), req.GetToMs()
	return (from <= 0 || t+durationMs > from) && (to <= 0 || t <= to)
}

func requestLimit(req *pb.GetProfileRequest) int {
	if limit := int(req.GetLimit()); limit > 0 {
		return limit
	}
	return 200
}

// stackFilter is which stacks a request asks for.
type stackFilter struct {
	query, frameType, comm string
	// queried and typed say which frames the query and the type filter take,
	// decided once a frame.
	queried, typed []bool
}

// newStackFilter is req's, for stacks that name frames in frames.
func newStackFilter(frames []*pb.ProfileFrame, req *pb.GetProfileRequest) *stackFilter {
	f := &stackFilter{
		query:     strings.ToLower(strings.TrimSpace(req.GetQuery())),
		frameType: strings.ToLower(strings.TrimSpace(req.GetFrameType())),
		comm:      strings.TrimSpace(req.GetComm()),
	}
	if f.query != "" {
		f.queried = make([]bool, len(frames))
		for i, fr := range frames {
			f.queried[i] = strings.Contains(strings.ToLower(flame.Label(fr)), f.query) || strings.Contains(strings.ToLower(fr.Module), f.query)
		}
	}
	if f.frameType != "" {
		f.typed = make([]bool, len(frames))
		for i, fr := range frames {
			f.typed[i] = strings.ToLower(fr.FrameType) == f.frameType
		}
	}
	return f
}

// all reports whether the filter takes every stack.
func (f *stackFilter) all() bool { return f.query == "" && f.frameType == "" && f.comm == "" }

// takes reports whether the request asks for the stack of these frames, root
// first, sampled in comm with a leaf of leafType.
func (f *stackFilter) takes(frames []uint32, leafType, comm string) bool {
	anyFrame := func(take []bool) bool {
		return slices.ContainsFunc(frames, func(id uint32) bool { return int(id) < len(take) && take[id] })
	}
	if f.comm != "" && comm != f.comm {
		return false
	}
	if f.frameType != "" && strings.ToLower(leafType) != f.frameType && !anyFrame(f.typed) {
		return false
	}
	return f.query == "" || anyFrame(f.queried) || strings.Contains(strings.ToLower(comm), f.query)
}

// summarize filters raw's stacks and buckets as req asks, ranks the stacks
// that match and the functions in them, and returns the top ones, with a
// frames table of only the frames they name. Stacks give way, the least
// sampled first, until it fits MaxProfileBytes; the timeline is bounded
// where it is recorded (maxCmdBuckets, maxNodeBuckets).
func summarize(raw *pb.CommandProfile, req *pb.GetProfileRequest) *pb.CommandProfile {
	filter := newStackFilter(raw.Frames, req)
	fromMs := req.GetFromMs()
	toMs := req.GetToMs()
	limit := requestLimit(req)

	// Filter timeline buckets by optional time window.
	var buckets []*pb.ProfileBucket
	var bucketSamples, bucketKernel, bucketUser int64
	hasBucketStacks := false
	for _, b := range raw.Buckets {
		if len(b.StackIndexes) > 0 && len(b.StackSamples) > 0 {
			hasBucketStacks = true
		}
		if !inWindow(req, b.T, b.DurationMs) {
			continue
		}
		buckets = append(buckets, b)
		bucketSamples += b.Samples
		bucketKernel += b.KernelSamples
		bucketUser += b.UserSamples
	}

	// Build the candidate stacks for this query. When a time window is active
	// and the profile carries per-bucket stack counts, reconstruct stack counts
	// strictly from the in-window buckets so persisted profiles filter by time
	// window just like live ones.
	var candidates []indexedStack
	if (fromMs > 0 || toMs > 0) && hasBucketStacks {
		windowCounts := make(map[uint32]int64)
		for _, b := range buckets {
			m := min(len(b.StackIndexes), len(b.StackSamples))
			for i := 0; i < m; i++ {
				idx := b.StackIndexes[i]
				cnt := b.StackSamples[i]
				if int(idx) < len(raw.Stacks) && cnt > 0 {
					windowCounts[idx] += cnt
				}
			}
		}
		candidates = make([]indexedStack, 0, len(windowCounts))
		for rawIdx, st := range raw.Stacks {
			if cnt := windowCounts[uint32(rawIdx)]; cnt > 0 {
				candidates = append(candidates, indexedStack{
					rawIdx: uint32(rawIdx),
					stack: &pb.FoldedStack{
						Frames:   st.Frames,
						Samples:  cnt,
						LeafType: st.LeafType,
						Comm:     st.Comm,
					},
				})
			}
		}
	} else if (fromMs > 0 || toMs > 0) && len(raw.Buckets) > 0 && len(buckets) == 0 {
		// Empty time window selects no buckets and no stacks.
	} else {
		candidates = make([]indexedStack, len(raw.Stacks))
		for rawIdx, st := range raw.Stacks {
			candidates[rawIdx] = indexedStack{rawIdx: uint32(rawIdx), stack: st}
		}
	}

	var matchedStacks []indexedStack
	var matchedSamples, matchedKernel, matchedUser int64
	var fns flame.Functions
	for _, cand := range candidates {
		st := cand.stack
		if !filter.takes(st.Frames, st.LeafType, st.Comm) {
			continue
		}
		matchedStacks = append(matchedStacks, cand)
		matchedSamples += st.Samples
		if st.LeafType == "kernel" {
			matchedKernel += st.Samples
		} else {
			matchedUser += st.Samples
		}
		fns.Add(st.Frames, st.Samples)
	}

	sort.Slice(matchedStacks, func(i, j int) bool {
		a, b := matchedStacks[i].stack, matchedStacks[j].stack
		if a.Samples != b.Samples {
			return a.Samples > b.Samples
		}
		if c := slices.Compare(a.Frames, b.Frames); c != 0 {
			return c < 0
		}
		if a.Comm != b.Comm {
			return a.Comm < b.Comm
		}
		return a.LeafType < b.LeafType
	})

	topFns := slices.DeleteFunc(fns.Top(raw.Frames, matchedSamples), func(fn *pb.ProfileFunction) bool {
		return int(fn.Frame) < len(raw.Frames) && flame.IsRare(raw.Frames[fn.Frame])
	})
	topFns = topFns[:min(len(topFns), limit, maxSnapshotFuncs)]

	out := &pb.CommandProfile{
		CommandId:      raw.CommandId,
		Kind:           raw.Kind,
		Node:           raw.Node,
		Profiler:       raw.Profiler,
		Live:           raw.Live,
		Active:         raw.Active,
		StatusNote:     raw.StatusNote,
		SampleHz:       raw.SampleHz,
		StartedAt:      raw.StartedAt,
		UpdatedAt:      raw.UpdatedAt,
		TotalSamples:   raw.TotalSamples,
		MatchedSamples: matchedSamples,
		KernelSamples:  matchedKernel,
		UserSamples:    matchedUser,
		Comms:          slices.Clone(raw.Comms),
		FrameTypes:     slices.Clone(raw.FrameTypes),
	}
	// If only a time-window filter was applied without stack filters, reflect bucket totals.
	if (fromMs > 0 || toMs > 0) && filter.all() && bucketSamples > 0 {
		out.MatchedSamples = bucketSamples
		out.KernelSamples = bucketKernel
		out.UserSamples = bucketUser
	}
	if len(matchedStacks) <= limit {
		keepTop(out, raw.Frames, matchedStacks, topFns, buckets, nil)
		if len(matchedStacks) == 0 || proto.Size(out) <= MaxProfileBytes {
			return out
		}
	}
	frames := raw.Frames
	rare := slices.IndexFunc(frames, flame.IsRare)
	if rare < 0 {
		rare = len(frames)
		frames = append(slices.Clip(frames), flame.Rare)
	}
	rawStacks := make([]*pb.FoldedStack, len(matchedStacks))
	for i, ms := range matchedStacks {
		rawStacks[i] = ms.stack
	}
	n := min(limit, len(matchedStacks))
	if len(matchedStacks) <= limit {
		n = max(len(matchedStacks)/2, 1)
	}
	for ; ; n = max(n/2, 1) {
		condensed, origToOut := flame.CondenseStacks(rawStacks, n, uint32(rare))
		kept := make([]indexedStack, len(condensed))
		for i, st := range condensed {
			kept[i] = indexedStack{rawIdx: uint32(i), stack: st}
		}
		oldToNew := make(map[uint32]uint32, len(matchedStacks))
		for i, ms := range matchedStacks {
			oldToNew[ms.rawIdx] = uint32(origToOut[i])
		}
		keepTop(out, frames, kept, topFns, buckets, oldToNew)
		if n <= 1 || proto.Size(out) <= MaxProfileBytes {
			return out
		}
	}
}

type indexedStack struct {
	rawIdx uint32
	stack  *pb.FoldedStack
}

// keepTop sets out's stacks, functions and buckets to copies of these,
// which name frames in from, naming them instead in a frames table of out's
// own that lists only the frames they name. Per-bucket stack references are
// remapped to the surviving indices in out.Stacks (summing samples when
// multiple input stacks were condensed into one output stack).
func keepTop(out *pb.CommandProfile, from []*pb.ProfileFrame, stacks []indexedStack, fns []*pb.ProfileFunction, buckets []*pb.ProfileBucket, oldToNew map[uint32]uint32) {
	var t flame.Table
	out.Stacks = make([]*pb.FoldedStack, len(stacks))
	if oldToNew == nil {
		oldToNew = make(map[uint32]uint32, len(stacks))
		for i, e := range stacks {
			out.Stacks[i] = &pb.FoldedStack{Frames: slices.Clone(e.stack.Frames), Samples: e.stack.Samples, LeafType: e.stack.LeafType, Comm: e.stack.Comm}
			oldToNew[e.rawIdx] = uint32(i)
		}
	} else {
		for i, e := range stacks {
			out.Stacks[i] = &pb.FoldedStack{Frames: slices.Clone(e.stack.Frames), Samples: e.stack.Samples, LeafType: e.stack.LeafType, Comm: e.stack.Comm}
		}
	}
	out.TopFunctions = make([]*pb.ProfileFunction, len(fns))
	for i, fn := range fns {
		out.TopFunctions[i] = proto.CloneOf(fn)
	}
	t.Rebase(from, out.Stacks, out.TopFunctions)
	out.Buckets = make([]*pb.ProfileBucket, len(buckets))
	type bucketRef struct {
		idx     uint32
		samples int64
	}
	var refs []bucketRef
	var merged map[uint32]int64
	for i, b := range buckets {
		nb := &pb.ProfileBucket{
			T:             b.T,
			Samples:       b.Samples,
			KernelSamples: b.KernelSamples,
			UserSamples:   b.UserSamples,
			TopFrame:      noTopFrame,
			DurationMs:    b.DurationMs,
		}
		if b.TopFrame != noTopFrame && int(b.TopFrame) < len(from) {
			nb.TopFrame = t.ID(from[b.TopFrame])
		}
		if m := min(len(b.StackIndexes), len(b.StackSamples)); m > 0 && len(oldToNew) > 0 {
			if merged == nil {
				merged = make(map[uint32]int64, m)
			} else {
				clear(merged)
			}
			for j := 0; j < m; j++ {
				if newIdx, ok := oldToNew[b.StackIndexes[j]]; ok && b.StackSamples[j] > 0 {
					merged[newIdx] += b.StackSamples[j]
				}
			}
			if len(merged) > 0 {
				refs = refs[:0]
				for idx, samples := range merged {
					refs = append(refs, bucketRef{idx: idx, samples: samples})
				}
				slices.SortFunc(refs, func(a, b bucketRef) int { return cmp.Compare(a.idx, b.idx) })
				nb.StackIndexes = make([]uint32, len(refs))
				nb.StackSamples = make([]int64, len(refs))
				for j, r := range refs {
					nb.StackIndexes[j] = r.idx
					nb.StackSamples[j] = r.samples
				}
			}
		}
		out.Buckets[i] = nb
	}
	out.Frames = t.Frames()
}

func emptyProfile(cmdID string, live bool, hz int32, status *pb.ProfilerStatus) *pb.CommandProfile {
	return &pb.CommandProfile{
		CommandId:  cmdID,
		Profiler:   EngineName,
		Live:       live,
		Active:     status.GetActive(),
		StatusNote: status.GetError(),
		SampleHz:   hz,
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
