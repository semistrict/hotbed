package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"google.golang.org/protobuf/proto"
)

// projectBase is a warm project base: a version of a cell in the shared
// bucket, which any node of its arch and runtime can fork, with what a freshen
// or auto-capture on top of it needs to know of it.
type projectBase struct {
	Ref           cladefs.CellRef   `json:"ref"`
	BaseID        string            `json:"baseId"`
	Recipe        string            `json:"recipe"`
	BaseKey       string            `json:"baseKey,omitempty"`
	SetupHash     string            `json:"setupHash,omitempty"`
	ScratchEpoch  int64             `json:"scratchEpoch,omitempty"`
	Repos         map[string]string `json:"repos"`                // repoID -> checked-out HEAD / anchor commit
	CheckoutHeads map[string]string `json:"-"`                    // transient checkout HEADs, initialized from sync and refreshed by the guest probe
	RejectDirty   bool              `json:"-"`                    // transient capture-time flag: abort auto-capture if any guest repo has uncommitted edits (#20218)
	StepHashes    map[string]string `json:"stepHashes,omitempty"` // step name -> last executed script hash
	// The project's setup revision it was built for; nil for one built
	// before bases recorded it.
	SetupRevision  *int64 `json:"setupRevision,omitempty"`
	BaseCommitTime int64  `json:"baseCommitTime,omitempty"`
	CapturedAt     int64  `json:"capturedAt,omitempty"`
	AutoCaptured   bool   `json:"autoCaptured,omitempty"`
	FencingToken   uint64 `json:"fencingToken,omitempty"`
}

func (b *projectBase) usable() bool {
	return b != nil && b.Ref.Cell > 0 && b.Ref.Version > 0
}

// repoIDs names the repos b's checkouts hold, sorted; none for no base.
func (b *projectBase) repoIDs() []string {
	if b == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(b.Repos))
}

func (b *projectBase) clone() *projectBase {
	if b == nil {
		return nil
	}
	c := *b
	c.Repos = maps.Clone(b.Repos)
	c.CheckoutHeads = maps.Clone(b.CheckoutHeads)
	c.StepHashes = maps.Clone(b.StepHashes)
	c.SetupRevision = clonePtr(b.SetupRevision)
	return &c
}

// sharedProjectBase reads the base the controller sent: nil unless it is a
// whole version of a cell of tenant.
func sharedProjectBase(sb *pb.SharedBase, tenant uint64) *projectBase {
	c := sb.GetCell()
	if c.GetCell() == 0 || c.GetVersion() == 0 || c.GetTenant() != tenant {
		return nil
	}
	return &projectBase{
		Ref:            cladefs.CellRef{Tenant: c.GetTenant(), Cell: c.GetCell(), Version: c.GetVersion()},
		BaseID:         c.GetBaseId(),
		Recipe:         c.GetRecipe(),
		BaseKey:        sb.GetBaseKey(),
		SetupHash:      sb.GetSetupHash(),
		ScratchEpoch:   sb.GetScratchEpoch(),
		Repos:          maps.Clone(sb.GetRepos()),
		StepHashes:     maps.Clone(sb.GetStepHashes()),
		SetupRevision:  clonePtr(sb.SetupRevision),
		BaseCommitTime: sb.GetBaseCommitTime(),
		CapturedAt:     sb.GetCapturedAt(),
		AutoCaptured:   sb.GetAutoCaptured(),
		FencingToken:   c.GetFencingToken(),
	}
}

// shared describes b to the controller as project's base for rt on this arch.
func (b *projectBase) shared(project, rt string) *pb.SharedBase {
	return &pb.SharedBase{
		Cell: &pb.CladefsCell{
			Tenant:       b.Ref.Tenant,
			Cell:         b.Ref.Cell,
			Version:      b.Ref.Version,
			BaseId:       b.BaseID,
			Project:      project,
			Arch:         goruntime.GOARCH,
			Recipe:       b.Recipe,
			Runtime:      rt,
			FencingToken: b.FencingToken,
		},
		BaseKey:        b.BaseKey,
		SetupHash:      b.SetupHash,
		ScratchEpoch:   b.ScratchEpoch,
		Repos:          maps.Clone(b.Repos),
		StepHashes:     maps.Clone(b.StepHashes),
		SetupRevision:  clonePtr(b.SetupRevision),
		BaseCommitTime: b.BaseCommitTime,
		CapturedAt:     b.CapturedAt,
		AutoCaptured:   b.AutoCaptured,
	}
}

// hasAllProjectSteps reports whether b has recorded matching hashes for every
// setup step defined on p. Projects with no steps trivially satisfy it.
func hasAllProjectSteps(b *projectBase, p *pb.HostedProject) bool {
	if p == nil || len(p.GetSteps()) == 0 {
		return true
	}
	for _, s := range p.GetSteps() {
		h, ok := b.StepHashes[s.GetName()]
		if !ok || h != s.GetHash() {
			return false
		}
	}
	return true
}

// pickAutoCaptureBase picks the best warm project base to fork immediately for
// a workspace without running a freshen job. Returns nil when fresh is true or
// neither held nor shared matches the current OS base image key, scratch epoch,
// and project setup steps.
func pickAutoCaptureBase(held, shared *projectBase, fresh, heldFresh bool, p *pb.HostedProject, baseKey string) *projectBase {
	if fresh {
		return nil
	}
	compatible := func(b *projectBase) bool {
		if !b.usable() {
			return false
		}
		if p != nil && b.ScratchEpoch < p.GetScratchEpoch() {
			return false
		}
		if baseKey != "" && b.BaseKey != baseKey {
			return false
		}
		if !hasAllProjectSteps(b, p) {
			return false
		}
		return true
	}
	if !compatible(held) {
		held = nil
	}
	if !compatible(shared) {
		shared = nil
	}
	if held == nil {
		return shared
	}
	if shared == nil {
		return held
	}
	if held.Ref.Cell == shared.Ref.Cell && held.Ref.Version == shared.Ref.Version {
		return held
	}
	if heldFresh {
		return held
	}
	if held.CapturedAt > shared.CapturedAt {
		return held
	}
	return shared
}

// buildableOn reports whether a freshen of p can build on b.
func buildableOn(b *projectBase, p *pb.HostedProject, baseKey string) bool {
	_, cold := baseHasStructuralDrift(p, b, baseKey)
	return cold == ""
}

// pickBase picks the base to hand out or build on from the one this node
// holds and the cluster's newest (shared): whichever is up to date with recipe,
// else the newer of those a freshen can build on. The controller's newest is
// newer than the held one unless the node built that one since it last told
// the controller what it holds (fresh).
func pickBase(held, shared *projectBase, fresh bool, p *pb.HostedProject, baseKey, recipe string) *projectBase {
	if !held.usable() {
		held = nil
	}
	if !shared.usable() || (held != nil && held.Ref.Cell == shared.Ref.Cell) {
		return held
	}
	switch {
	case held != nil && held.Recipe == recipe:
		return held
	case shared.Recipe == recipe:
		return shared
	case !buildableOn(shared, p, baseKey):
		return held
	case held != nil && fresh && buildableOn(held, p, baseKey):
		return held
	}
	return shared
}

// heldBases is the base each project hands out on this node, for its one
// cladefs runtime. The node tells the controller it holds them
// (HeartbeatRequest.held_bases), so that no node deletes one while it is
// handed out here, and keeps them in its cache directory across restarts. The
// zero value holds nothing and keeps nothing on disk.
// errPeerBaseAdopted is the cancellation cause applied to an in-flight local
// base build's context when a peer publishes an equivalent or newer SharedBase.
var errPeerBaseAdopted = errors.New("adopted peer-published base")

type peerBaseAdoptedError struct {
	adoptedBaseID string
}

func (e *peerBaseAdoptedError) Error() string {
	return fmt.Sprintf("adopted base %s already published by a peer", e.adoptedBaseID)
}

func (e *peerBaseAdoptedError) Unwrap() error { return errPeerBaseAdopted }

type activeBaseBuild struct {
	project *pb.HostedProject
	baseID  string
	baseKey string
	recipe  string
	cancel  context.CancelCauseFunc
}

type heldBases struct {
	missing map[baseVersion]bool // immutable versions this store could not fork
	mu      sync.Mutex
	dir     string                  // cache directory, a project-<name>.json each
	bases   map[string]*projectBase // project -> base
	// Projects whose held base this node built since a heartbeat last told
	// the controller of it: newer than any the controller hands out.
	fresh       map[string]bool
	retired     []*pb.CladefsCell          // deleted as the controller asked, not yet reported
	deletes     *bucketCellDeletes         // paces those deletes; shared with the baseRetirer
	building    map[string]activeBaseBuild // project -> base currently being built under locks[project]
	adopted     map[string]*projectBase    // baseID -> peer-published base adopted while baseID was building
	adoptLogged map[string]string          // baseID -> last logged skip signature to avoid spamming
	locks       sync.Map                   // project -> *ctxLock, held while its base freshens
}

// ctxLock is a single-holder lock whose acquisition can be canceled via a
// context. Used for long-held per-project base-build and base-image locks so
// ReleaseWorkspace cancels a waiting prepare immediately instead of timing out.
type ctxLock struct {
	once sync.Once
	ch   chan struct{}
}

func (l *ctxLock) init() {
	l.once.Do(func() { l.ch = make(chan struct{}, 1) })
}

func (l *ctxLock) Lock() {
	l.init()
	l.ch <- struct{}{}
}

// tryLockContext acquires l without blocking unless ctx is already done.
// Unlike checking ctx.Err() before a bare TryLock, it re-checks ctx.Err()
// after acquiring l so a concurrent cancellation cannot enter the critical
// section with a cancelled context (#17899).
func (l *ctxLock) tryLockContext(ctx context.Context) (bool, error) {
	l.init()
	if ctx.Err() != nil {
		return false, context.Cause(ctx)
	}
	select {
	case l.ch <- struct{}{}:
		if ctx.Err() != nil {
			<-l.ch
			return false, context.Cause(ctx)
		}
		return true, nil
	default:
		return false, nil
	}
}

func (l *ctxLock) LockContext(ctx context.Context) error {
	l.init()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	select {
	case l.ch <- struct{}{}:
		if ctx.Err() != nil {
			<-l.ch
			return context.Cause(ctx)
		}
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (l *ctxLock) Unlock() {
	l.init()
	<-l.ch
}

// load reads the bases cached in dir, keeping tenant's, and keeps them there from now on.
func (h *heldBases) load(dir string, tenant uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dir = dir
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range ents {
		name, ok := strings.CutPrefix(ent.Name(), "project-")
		if !ok || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			slog.Warn("read cached project base", "file", ent.Name(), "err", err)
			continue
		}
		var b projectBase
		if err := json.Unmarshal(raw, &b); err != nil {
			slog.Warn("decode cached project base", "file", ent.Name(), "err", err)
			continue
		}
		if b.usable() && b.Ref.Tenant == tenant {
			if h.bases == nil {
				h.bases = map[string]*projectBase{}
			}
			h.bases[strings.TrimSuffix(name, ".json")] = &b
		}
	}
}

// get returns project's held base, and whether it is fresh.
func (h *heldBases) get(project string) (*projectBase, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.bases[project].clone(), h.fresh[project]
}

// hold makes b the base project hands out here, and returns the base it
// holds: b, or a fresh one this node built while b, not up to date, was
// picked from older ones. built says this node just built b; upToDate that b
// is up to date with the project's heads.
func (h *heldBases) hold(project string, b *projectBase, built, upToDate bool) *projectBase {
	h.mu.Lock()
	defer h.mu.Unlock()
	cur := h.bases[project]
	if cur != nil && cur.Ref == b.Ref {
		return cur.clone()
	}
	if cur != nil && h.fresh[project] && !built && !upToDate {
		return cur.clone()
	}
	if h.bases == nil {
		h.bases = map[string]*projectBase{}
	}
	if h.fresh == nil {
		h.fresh = map[string]bool{}
	}
	h.bases[project] = b.clone()
	if built {
		h.fresh[project] = true
	} else {
		delete(h.fresh, project)
	}
	h.saveLocked(project, b)
	return b.clone()
}

type baseVersion struct {
	tenant, cell, version uint64
}

func versionOf(ref cladefs.CellRef) baseVersion {
	return baseVersion{ref.Tenant, ref.Cell, ref.Version}
}

// candidates filters both paths through the same missing-version set. The
// controller can keep advertising a retired node's capture, even in the
// request that falls through from a failed fast fork to a freshen.
func (h *heldBases) candidates(project string, sb *pb.SharedBase, tenant uint64) (held, shared *projectBase, fresh bool) {
	shared = sharedProjectBase(sb, tenant)
	h.mu.Lock()
	defer h.mu.Unlock()
	if shared != nil && h.missing[versionOf(shared.Ref)] {
		shared = nil
	}
	held = h.bases[project]
	if held != nil && h.missing[versionOf(held.Ref)] {
		held = nil
	}
	return held.clone(), shared, held != nil && h.fresh[project]
}

// A remote version can fail before we ever hold it. A late failure must
// leave a newer version of the same cell alone.
func (h *heldBases) forget(project string, ref cladefs.CellRef) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.missing == nil {
		h.missing = make(map[baseVersion]bool)
	}
	h.missing[versionOf(ref)] = true
	if cur := h.bases[project]; cur == nil || versionOf(cur.Ref) != versionOf(ref) {
		return
	}
	delete(h.bases, project)
	delete(h.fresh, project)
	if h.dir != "" {
		if err := os.Remove(filepath.Join(h.dir, "project-"+project+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("remove cached project base", "project", project, "err", err)
		}
	}
	slog.Warn("forgot project base whose cell is gone", "project", project, "tenant", ref.Tenant, "cell", ref.Cell)
}

// forgetAll drops every base held and every retired cell not yet reported:
// cells of a bucket the node's daemon no longer keeps its cells in. Their
// cache files go with the cache directory (cladefsCore.forgetStore).
func (h *heldBases) forgetAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.bases, h.fresh, h.retired, h.missing = nil, nil, nil, nil
}

func (h *heldBases) saveLocked(project string, b *projectBase) {
	if h.dir == "" {
		return
	}
	if err := writeJSONAtomic(filepath.Join(h.dir, "project-"+project+".json"), b); err != nil {
		slog.Warn("cache project base", "project", project, "err", err)
	}
}

// renameProject re-keys a warm held base when the controller announces that
// oldName was renamed to newName (via HostedProject.Aliases), remapping any
// renamed repo IDs in b.Repos so subsequent forks keep the warm base without
// triggering a cold rebuild.
func (h *heldBases) renameProject(oldName, newName string, repoRenames map[string]string) bool {
	if oldName == "" || newName == "" || oldName == newName {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.bases[oldName]
	if b == nil || h.bases[newName] != nil {
		return false
	}
	next := b.clone()
	if len(repoRenames) > 0 && len(next.Repos) > 0 {
		remapped := make(map[string]string, len(next.Repos))
		for k, v := range next.Repos {
			if nk, ok := repoRenames[k]; ok && nk != "" {
				if _, exists := remapped[nk]; !exists {
					remapped[nk] = v
				}
			} else {
				remapped[k] = v
			}
		}
		next.Repos = remapped
	}
	if h.bases == nil {
		h.bases = map[string]*projectBase{}
	}
	h.bases[newName] = next
	delete(h.bases, oldName)
	if h.fresh[oldName] {
		if h.fresh == nil {
			h.fresh = map[string]bool{}
		}
		h.fresh[newName] = true
		delete(h.fresh, oldName)
	}
	h.saveLocked(newName, next)
	if h.dir != "" {
		if err := os.Remove(filepath.Join(h.dir, "project-"+oldName+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("remove renamed cached project base", "project", oldName, "err", err)
		}
	}
	slog.Info("re-keyed held project base after project rename", "from", oldName, "to", newName, "base", next.BaseID)
	return true
}

func (h *heldBases) holds(tenant, cell uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, b := range h.bases {
		if b.Ref.Tenant == tenant && b.Ref.Cell == cell {
			return true
		}
	}
	return false
}

func (h *heldBases) lock(project string) *ctxLock {
	mu, _ := h.locks.LoadOrStore(project, &ctxLock{})
	return mu.(*ctxLock)
}

func (h *heldBases) setBuilding(project string, ab *activeBaseBuild) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ab == nil || ab.baseID == "" {
		if prev, ok := h.building[project]; ok {
			delete(h.adoptLogged, prev.baseID)
		}
		delete(h.building, project)
		return
	}
	if h.building == nil {
		h.building = map[string]activeBaseBuild{}
	}
	h.building[project] = *ab
}

func (h *heldBases) buildingBase(project string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.building[project].baseID
}

// adoptForBuild checks whether peer-published shared base sb already satisfies
// an active base build on this node (exact recipe/base_id match, or a newer
// non-drifted base captured after buildCreatedAtMs). When it does, h adopts sb
// immediately and records it under the cancelled build's baseID so settle
// returns the adopted base cleanly without recording a build failure.
func (h *heldBases) adoptForBuild(sb *pb.SharedBase, tenant uint64, buildCreatedAtMs func(baseID string) int64) (baseID string, proj *pb.HostedProject, adopted *projectBase, cancel context.CancelCauseFunc, ok bool) {
	cand := sharedProjectBase(sb, tenant)
	if !cand.usable() {
		return "", nil, nil, nil, false
	}
	project := sb.GetCell().GetProject()
	if project == "" {
		return "", nil, nil, nil, false
	}
	h.mu.Lock()
	if h.missing[versionOf(cand.Ref)] {
		h.mu.Unlock()
		return "", nil, nil, nil, false
	}
	ab, building := h.building[project]
	h.mu.Unlock()
	if !building || ab.baseID == "" {
		return "", nil, nil, nil, false
	}
	logSkipOnce := func(reason string) {
		sig := fmt.Sprintf("%d/%d:%s", cand.Ref.Cell, cand.Ref.Version, reason)
		h.mu.Lock()
		if h.adoptLogged == nil {
			h.adoptLogged = map[string]string{}
		}
		if h.adoptLogged[ab.baseID] == sig {
			h.mu.Unlock()
			return
		}
		h.adoptLogged[ab.baseID] = sig
		h.mu.Unlock()
		slog.Info("skipped peer base candidate during active base build",
			"project", project, "buildingBase", ab.baseID, "peerBase", cand.BaseID,
			"cell", cand.Ref.Cell, "reason", reason)
	}
	matched := (ab.recipe != "" && cand.Recipe == ab.recipe) ||
		(cand.BaseID != "" && cand.BaseID == ab.baseID)
	if !matched {
		switch {
		case ab.project == nil || ab.baseKey == "" || buildCreatedAtMs == nil:
			logSkipOnce("missing_build_metadata")
		default:
			createdAt := buildCreatedAtMs(ab.baseID)
			if createdAt <= 0 || cand.CapturedAt <= createdAt {
				logSkipOnce(fmt.Sprintf("not_newer(capturedAt=%d,createdAt=%d)", cand.CapturedAt, createdAt))
			} else if drift, cold := baseHasStructuralDrift(ab.project, cand, ab.baseKey); drift || cold != "" {
				logSkipOnce(fmt.Sprintf("drift(cold=%q,baseKeyMatch=%v,epoch=%d/%d,setupHash=%q/%q)",
					cold, cand.BaseKey == ab.baseKey, cand.ScratchEpoch, ab.project.GetScratchEpoch(),
					cand.SetupHash, projectSetupHash(ab.project)))
			} else {
				matched = true
			}
		}
	}
	if !matched {
		return "", nil, nil, nil, false
	}
	held := h.hold(project, cand, false, true)
	h.mu.Lock()
	if h.adopted == nil {
		h.adopted = map[string]*projectBase{}
	}
	h.adopted[ab.baseID] = held.clone()
	h.mu.Unlock()
	return ab.baseID, ab.project, held, ab.cancel, true
}

func (h *heldBases) takeAdopted(baseID string) *projectBase {
	if baseID == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.adopted[baseID]
	delete(h.adopted, baseID)
	return b.clone()
}

// report returns the bases held, as rt's, and the cells retired and not yet reported.
func (h *heldBases) report(rt string) (held []*pb.SharedBase, retired []*pb.CladefsCell) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for project, b := range h.bases {
		held = append(held, b.shared(project, rt))
	}
	for _, c := range h.retired {
		retired = append(retired, clone(c))
	}
	return held, retired
}

// delivered notes that a heartbeat told the controller of held and retired:
// those held bases are fresh no longer, and those cells need no more reporting.
func (h *heldBases) delivered(held []*pb.SharedBase, retired []*pb.CladefsCell) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sb := range held {
		c := sb.GetCell()
		if cur := h.bases[c.GetProject()]; cur != nil && cur.Ref.Tenant == c.GetTenant() && cur.Ref.Cell == c.GetCell() {
			delete(h.fresh, c.GetProject())
		}
	}
	told := map[[2]uint64]bool{}
	for _, c := range retired {
		told[[2]uint64{c.GetTenant(), c.GetCell()}] = true
	}
	kept := h.retired[:0]
	for _, c := range h.retired {
		if !told[[2]uint64{c.GetTenant(), c.GetCell()}] {
			kept = append(kept, c)
		}
	}
	h.retired = kept
}

// retire deletes from the shared bucket the base cells the controller asks it
// to, but never one this node holds: its ask may predate this node taking it up.
// A cell whose delete keeps failing is asked for again only as its backoff
// allows, and is reported retired once given up on, so the controller stops
// asking (bucketCellDeletes).
func (h *heldBases) retire(ctx context.Context, store *cladefs.Store, cells []*pb.CladefsCell, now time.Time) {
	deletes := h.deleter()
	for _, c := range cells {
		if h.holds(c.GetTenant(), c.GetCell()) {
			continue
		}
		err := deletes.delete(ctx, store, c.GetTenant(), c.GetCell(), c.GetFencingToken(), now)
		switch {
		case errors.Is(err, errDeleteDeferred):
			continue
		case errors.Is(err, errDeleteGivenUp):
			if errors.Is(err, cladefs.ErrRemovedCellKind) {
				slog.Warn("retire project base cell: legacy removed cell kind; reporting it retired so the controller stops asking", "baseId", c.GetBaseId(), "tenant", c.GetTenant(), "cell", c.GetCell(), "err", err)
			} else {
				slog.Error("retire project base cell: given up; reporting it retired so the controller stops asking", "baseId", c.GetBaseId(), "tenant", c.GetTenant(), "cell", c.GetCell(), "err", err)
			}
		case err != nil:
			slog.Warn("retire project base cell failed; the controller asks again", "baseId", c.GetBaseId(), "tenant", c.GetTenant(), "cell", c.GetCell(), "err", err)
			continue
		default:
			slog.Info("retired project base cell", "baseId", c.GetBaseId(), "tenant", c.GetTenant(), "cell", c.GetCell())
		}
		h.mu.Lock()
		h.retired = append(h.retired, clone(c))
		h.mu.Unlock()
	}
}

// deleter is h's bucketCellDeletes, made on first use when none was given.
func (h *heldBases) deleter() *bucketCellDeletes {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.deletes == nil {
		h.deletes = &bucketCellDeletes{}
	}
	return h.deletes
}

// baseRequest asks for a project's base on this node, whatever its runtime.
type baseRequest struct {
	project *pb.HostedProject
	heads   map[string]string
	// The cluster's newest base of the project for this node's arch and
	// runtime, as the controller last saw it; nil when there is none.
	shared  *pb.SharedBase
	runtime string // runtime.KindVM or runtime.KindCladefs
	tenant  uint64
	baseKey string
	recipe  string
	baseID  string
	// Called with the base's ID before it is built.
	onBaseTarget func(baseID string)
	opts         ensureBaseOpts
	// build builds plan's base and uploads it to the shared bucket.
	build func(ctx context.Context, plan basePlan) (builtBase, error)
}

// basePlan is a base to build.
type basePlan struct {
	baseID string
	recipe string
	// The base to build on top of; nil builds it from the base image.
	prev       *projectBase
	coldReason string
	required   bool
	// fromID is the ID of the base it builds on when prev is not known
	// (a build a restart left running); "" for none.
	fromID string
}

// fromBaseID is the ID of the base p builds on; "" for one built from the
// base image.
func (p basePlan) fromBaseID() string {
	if p.prev != nil {
		return p.prev.BaseID
	}
	return p.fromID
}

// builtBase is what building a base made.
type builtBase struct {
	ref       cladefs.CellRef // with the version uploaded
	repoHeads map[string]string
	steps     int
	active    time.Duration // time the build ran, for the freshen budget
	// commit, when set, marks the base built on this node once it is held
	// (managedFreshenHandle.Finish): until then a restart finishes it again.
	commit func()
}

// baseBuildError is a failed build, as the freshen budget and a fallback note tell it.
type baseBuildError struct {
	cmdID      string
	summary    string
	stepFailed bool
	// interrupted is a freshen stopped before it finished through no fault
	// of its own: no failure, which the next run tries again (issue 49).
	interrupted bool
	active      time.Duration
	err         error
}

func (e *baseBuildError) Error() string { return e.err.Error() }
func (e *baseBuildError) Unwrap() error { return e.err }

// incrementalForkError is a build that could not fork the base it was to
// build on.
type incrementalForkError struct{ err error }

func (e *incrementalForkError) Error() string { return "fork the base to build on: " + e.err.Error() }
func (e *incrementalForkError) Unwrap() error { return e.err }

// baseRetryWait bounds how long a caller waits through a base's retries
// (ensureBaseOpts.OnRetryWait): a cold base's backoff of 2, then 4, then 8
// minutes gives it three more tries.
const baseRetryWait = maxQueueWait

// baseRetryError is a base that failed to build for no step's fault, with
// none to fall back on, which the freshen budget builds again at retryAt.
type baseRetryError struct {
	err     error
	retryAt time.Time
}

func (e *baseRetryError) Error() string { return e.err.Error() }
func (e *baseRetryError) Unwrap() error { return e.err }

// ensure returns the base to fork a workspace of r.project from (ensureOnce).
// A caller that needs it now (OnRetryWait) waits through the base's retries,
// up to baseRetryWait from the first failure it saw, rather than fail with
// the first attempt's error while the base says it retries (issue 39).
func (h *heldBases) ensure(ctx context.Context, r baseRequest) (ensureBaseResult, error) {
	now := time.Now
	if r.opts.Now != nil {
		now = r.opts.Now
	}
	var firstFailure time.Time
	for {
		res, err := h.ensureOnce(ctx, r)
		retry := (*baseRetryError)(nil)
		if err == nil || r.opts.OnRetryWait == nil || !errors.As(err, &retry) || ctx.Err() != nil {
			return res, err
		}
		if firstFailure.IsZero() {
			firstFailure = now()
		}
		if retry.retryAt.Sub(firstFailure) > baseRetryWait {
			return res, err
		}
		r.opts.OnRetryWait(retry.err, retry.retryAt)
		t := time.NewTimer(max(retry.retryAt.Sub(now()), 0))
		select {
		case <-ctx.Done():
			t.Stop()
			return res, err
		case <-t.C:
		}
	}
}

// ensureOnce returns the base to fork a workspace of r.project from: the one this
// node holds or the cluster's newest, whichever is up to date, or else a new
// one built on top of the newer of them (or kept while the freshen budget says
// so). The base it returns is the one this node holds from then on.
func (h *heldBases) ensureOnce(ctx context.Context, r baseRequest) (ensureBaseResult, error) {
	opts := r.opts
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	p := r.project
	name := p.GetName()
	setupHash := projectSetupHash(p)
	pick := func() *projectBase {
		held, shared, fresh := h.candidates(name, r.shared, r.tenant)
		return pickBase(held, shared, fresh, p, r.baseKey, r.recipe)
	}
	handOut := func(b *projectBase, note string, deferBackground bool) (ensureBaseResult, error) {
		return h.handOut(r, b, note, deferBackground), nil
	}

	// A first look without the project's lock: hand out an up-to-date base,
	// or one the budget says to keep for now, rather than wait behind a
	// freshen under way.
	cur := pick()
	if cur.usable() && cur.Recipe == r.recipe {
		return handOut(cur, "", false)
	}
	if opts.Budget != nil {
		drift, cold := baseHasStructuralDrift(p, cur, r.baseKey)
		if !drift && cold == "" {
			dec := opts.Budget.decide(now(), name, r.runtime, r.recipe, setupHash,
				p.GetScratchEpoch(), cur.BaseID, true, false, opts.AllowBackground, opts.Background)
			switch dec.action {
			case freshenActionSkip:
				logThrottled(name, r.runtime, cur.BaseID, dec)
				return handOut(cur, dec.note, false)
			case freshenActionDeferBackground:
				return handOut(cur, "", true)
			}
		} else if opts.OnRequireBuild != nil {
			opts.OnRequireBuild()
		}
	}

	return h.withBaseLock(ctx, r, func(ctx context.Context) (ensureBaseResult, error) {
		fallback := pick()
		if fallback.usable() && fallback.Recipe == r.recipe {
			return handOut(fallback, "", false)
		}
		drift, coldReason := baseHasStructuralDrift(p, fallback, r.baseKey)
		plan := basePlan{baseID: r.baseID, recipe: r.recipe, coldReason: coldReason, required: drift}
		if coldReason == "" {
			plan.prev = fallback
		} else {
			// Never fall back to a base whose OS base image (disk size, filesystem
			// kind) or scratch epoch differs: handing out a legacy FXFS base to a
			// CELL_KIND_DISK runtime crashes TakeCell with EEXIST (boards 15779,
			// 15825), and handing out a pre-rebuild 64 GiB base defeats `project
			// rebuild` and triggers cell ENOSPC / exit 160 crashes (board 15822).
			fallback = nil
		}
		if opts.Budget != nil {
			prevID := ""
			if fallback != nil {
				prevID = fallback.BaseID
			}
			dec := opts.Budget.decide(now(), name, r.runtime, r.recipe, setupHash,
				p.GetScratchEpoch(), prevID, fallback != nil, plan.required, opts.AllowBackground, opts.Background)
			switch dec.action {
			case freshenActionSkip:
				if fallback == nil {
					if dec.retryAtMs > 0 {
						return ensureBaseResult{}, &baseRetryError{err: dec.err, retryAt: time.UnixMilli(dec.retryAtMs)}
					}
					return ensureBaseResult{}, dec.err
				}
				logThrottled(name, r.runtime, fallback.BaseID, dec)
				return handOut(fallback, dec.note, false)
			case freshenActionDeferBackground:
				return handOut(fallback, "", true)
			}
		}

		if r.onBaseTarget != nil {
			r.onBaseTarget(r.baseID)
		}
		buildCtx, cancelBuild := context.WithCancelCause(ctx)
		defer cancelBuild(nil)
		h.setBuilding(name, &activeBaseBuild{
			project: p,
			baseID:  r.baseID,
			baseKey: r.baseKey,
			recipe:  r.recipe,
			cancel:  cancelBuild,
		})
		defer h.setBuilding(name, nil)
		built, err := r.build(buildCtx, plan)
		// A base to build on that cannot be forked is gone (retired while this
		// node still had it to hand): build on the held base instead, if that is
		// another, else from the base image.
		for forkErr := (*incrementalForkError)(nil); errors.As(err, &forkErr); {
			failed := plan.prev
			slog.Warn("could not fork the base to build on",
				"project", name, "runtime", r.runtime, "prevBase", failed.BaseID, "err", forkErr.err)
			if cladefs.IsGone(forkErr.err) {
				h.forget(name, failed.Ref)
			}
			fallback, plan.prev = nil, nil
			plan.coldReason = "incremental_fork_failed"
			if held, _ := h.get(name); held.usable() && held.Ref != failed.Ref && buildableOn(held, p, r.baseKey) {
				fallback, plan.prev, plan.coldReason = held, held, ""
			}
			built, err = r.build(buildCtx, plan)
		}
		return h.settle(ctx, r, plan, fallback, built, err)
	})
}

// Workspace builds belong to all callers waiting for the same recipe. The
// project lock still serializes different recipes, which must not keep each
// other's builds alive. Register before waiting for the lock (#18017).
type baseDemandKey struct {
	project, runtime, recipe string
	tenant                   uint64
}

type baseDemand struct {
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
}

func (e *Engine) joinBase(r baseRequest) (context.Context, func()) {
	key := baseDemandKey{r.project.GetName(), r.runtime, r.recipe, r.tenant}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.baseDemands == nil {
		e.baseDemands = make(map[baseDemandKey]*baseDemand)
	}
	d := e.baseDemands[key]
	if d == nil {
		ctx, cancel := context.WithCancel(e.bgCtx)
		d = &baseDemand{ctx: ctx, cancel: cancel}
		e.baseDemands[key] = d
	}
	d.waiters++
	return d.ctx, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		d.waiters--
		if d.waiters == 0 {
			delete(e.baseDemands, key)
			d.cancel()
		}
	}
}

func (h *heldBases) withBaseLock(ctx context.Context, r baseRequest, run func(context.Context) (ensureBaseResult, error)) (ensureBaseResult, error) {
	name := r.project.GetName()
	e := r.opts.WorkspaceEngine
	var buildCtx context.Context
	if e != nil {
		var leave func()
		buildCtx, leave = e.joinBase(r)
		defer leave()
	}
	lock := h.lock(name)
	locked, lockErr := lock.tryLockContext(ctx)
	if lockErr != nil {
		return ensureBaseResult{}, lockErr
	}
	if !locked {
		// Link a waiting workspace to the in-flight base build right away so
		// WatchWorkspace/Cockpit shows live freshen progress and queue reasons
		// instead of a static "preparing Firecracker VM base" (board 16730).
		if r.onBaseTarget != nil {
			r.onBaseTarget(cmp.Or(h.buildingBase(name), r.baseID))
		}
		if err := lock.LockContext(ctx); err != nil {
			return ensureBaseResult{}, err
		}
	}
	if e == nil {
		defer lock.Unlock()
		return run(ctx)
	}

	// ReleaseWorkspace waits for this caller to return. Let it detach while
	// the engine owns the lock through publication or cancellation cleanup.
	done := make(chan struct{})
	var result ensureBaseResult
	var err error
	e.mu.Lock()
	started := e.startBgLocked(func(context.Context) {
		defer close(done)
		defer lock.Unlock()
		result, err = run(buildCtx)
	})
	e.mu.Unlock()
	if !started {
		lock.Unlock()
		return ensureBaseResult{}, errWorkerStopping
	}
	select {
	case <-done:
		return result, err
	case <-ctx.Done():
		return ensureBaseResult{}, context.Cause(ctx)
	}
}

// handOut hands b out for r and holds it from now on.
func (h *heldBases) handOut(r baseRequest, b *projectBase, note string, deferBackground bool) ensureBaseResult {
	name := r.project.GetName()
	if held, _ := h.get(name); b.Recipe == r.recipe && (held == nil || held.Ref != b.Ref) {
		r.opts.Budget.recordAdopted(name, r.runtime)
	}
	b = h.hold(name, b, false, b.Recipe == r.recipe)
	return ensureBaseResult{Base: b, Note: note, DeferBackground: deferBackground}
}

// settle ends r's build of plan's base, which made built or failed with
// err: it holds the base built, or accounts for the failure and falls back
// on fallback, if there is one to hand out. Call with r.project's lock held.
func (h *heldBases) settle(ctx context.Context, r baseRequest, plan basePlan, fallback *projectBase, built builtBase, err error) (ensureBaseResult, error) {
	opts := r.opts
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	p := r.project
	name := p.GetName()
	setupHash := projectSetupHash(p)
	if errors.Is(err, errWorkerStopping) {
		// The build carries on once the worker is back (resumeBaseBuild).
		return ensureBaseResult{}, err
	}
	adopted := h.takeAdopted(r.baseID)
	if adopted != nil && err != nil {
		opts.Budget.recordAdopted(name, r.runtime)
		slog.Info("adopted peer-published base; cancelled duplicate local build",
			"project", name, "runtime", r.runtime, "cancelledBase", r.baseID, "adoptedBase", adopted.BaseID)
		return ensureBaseResult{Base: adopted}, nil
	}
	if err != nil {
		be := (*baseBuildError)(nil)
		if !errors.As(err, &be) {
			be = &baseBuildError{summary: fmt.Sprintf("base %s failed: %v", r.baseID, err), err: err}
		}
		gone := ctx.Err() != nil
		if gone || be.interrupted {
			opts.Budget.recordInterrupted(now(), name, r.runtime, be.active)
		} else {
			opts.Budget.recordFailure(now(), name, r.runtime, r.recipe, setupHash,
				p.GetScratchEpoch(), r.baseID, be.cmdID, be.summary, be.stepFailed, fallback != nil, be.active)
		}
		if fallback != nil && !opts.Background && !gone {
			slog.Warn("project base freshen failed; falling back to the warm base",
				"project", name, "runtime", r.runtime, "failedBase", r.baseID, "fallbackBase", fallback.BaseID, "err", be.err)
			return h.handOut(r, fallback, freshenFallbackNote(fallback.BaseID, be.summary), false), nil
		}
		if be.interrupted && !gone {
			return ensureBaseResult{}, (&api.Error{Code: api.CodeWorkspaceFailed, Message: be.summary, Retryable: true}).
				WithSuggestion("run again: the next run freshens the base again")
		}
		if at, ok := opts.Budget.retryAt(name, r.runtime); ok && !gone && !be.stepFailed {
			return ensureBaseResult{}, &baseRetryError{err: be.err, retryAt: at}
		}
		return ensureBaseResult{}, be.err
	}
	opts.Budget.recordSuccess(now(), name, r.runtime, built.active)

	repos := built.repoHeads
	if len(repos) == 0 {
		repos = maps.Clone(r.heads)
	}
	res := h.hold(name, &projectBase{
		Ref:           built.ref,
		BaseID:        r.baseID,
		Recipe:        r.recipe,
		BaseKey:       r.baseKey,
		SetupHash:     setupHash,
		ScratchEpoch:  p.GetScratchEpoch(),
		Repos:         repos,
		StepHashes:    projectStepHashes(p),
		SetupRevision: proto.Int64(p.GetSetupRevision()),
		CapturedAt:    now().UnixMilli(),
	}, true, true)
	if built.commit != nil {
		built.commit()
	}
	slog.Info("project base built and uploaded to the shared bucket",
		"project", name, "runtime", r.runtime, "baseId", r.baseID, "from", plan.fromBaseID(),
		"optional", !plan.required, "steps", built.steps, "cell", built.ref.Cell, "version", built.ref.Version)
	return ensureBaseResult{Base: res}, nil
}

// resume carries on r's build of plan's base, which a restart left
// running, with run, and settles it as ensure would have: with nothing to
// fall back on, since no caller waits on it now (a workspace that waited
// asks again). Call with r.project's lock held.
func (h *heldBases) resume(ctx context.Context, r baseRequest, plan basePlan, run func(context.Context) (builtBase, error)) (ensureBaseResult, error) {
	buildCtx, cancelBuild := context.WithCancelCause(ctx)
	defer cancelBuild(nil)
	h.setBuilding(r.project.GetName(), &activeBaseBuild{
		project: r.project,
		baseID:  plan.baseID,
		baseKey: r.baseKey,
		recipe:  r.recipe,
		cancel:  cancelBuild,
	})
	defer h.setBuilding(r.project.GetName(), nil)
	built, err := run(buildCtx)
	return h.settle(ctx, r, plan, nil, built, err)
}

func logThrottled(project, rt, warmBase string, dec freshenDecision) {
	if dec.throttledUntilMs > 0 {
		slog.Info("skipping optional base freshen (throttled)",
			"project", project, "runtime", rt, "warmBase", warmBase,
			"nextAllowedAt", time.UnixMilli(dec.throttledUntilMs).Format(time.RFC3339))
	}
}
