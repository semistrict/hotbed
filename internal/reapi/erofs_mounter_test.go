package reapi

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/semistrict/hotbed/internal/storage"
)

// fakeEROFSBlockStore simulates a cladefsd instance's ImportRawImage + ublk
// MountDisk/UnmountDisk RPCs against a shared in-memory cluster cell registry.
type fakeEROFSCluster struct {
	mu      sync.Mutex
	nextID  uint64
	images  map[EROFSCellRef][]byte
	deleted map[EROFSCellRef]bool
}

func newFakeEROFSCluster() *fakeEROFSCluster {
	return &fakeEROFSCluster{
		images:  make(map[EROFSCellRef][]byte),
		deleted: make(map[EROFSCellRef]bool),
	}
}

type fakeEROFSNodeStore struct {
	cluster     *fakeEROFSCluster
	stageRoot   string
	notSup      bool
	mu          sync.Mutex
	mounted     map[EROFSCellRef]string
	importCalls atomic.Int32
	mountCalls  atomic.Int32
	unmounts    atomic.Int32
}

func newFakeEROFSNodeStore(t *testing.T, cluster *fakeEROFSCluster) *fakeEROFSNodeStore {
	t.Helper()
	return &fakeEROFSNodeStore{
		cluster:   cluster,
		stageRoot: t.TempDir(),
		mounted:   make(map[EROFSCellRef]string),
	}
}

func (s *fakeEROFSNodeStore) PickRoot() string { return s.stageRoot }

func (s *fakeEROFSNodeStore) ImportRawImage(_ context.Context, imagePath string, _ uint64) (EROFSCellRef, error) {
	s.importCalls.Add(1)
	if s.notSup {
		return EROFSCellRef{}, fmt.Errorf("cladefs: %w", syscall.ENOTSUP)
	}
	raw, err := os.ReadFile(imagePath)
	if err != nil {
		return EROFSCellRef{}, err
	}
	s.cluster.mu.Lock()
	s.cluster.nextID++
	ref := EROFSCellRef{Tenant: 0, Cell: s.cluster.nextID, Version: 1}
	s.cluster.images[ref] = raw
	s.cluster.mu.Unlock()
	return ref, nil
}

func (s *fakeEROFSNodeStore) MountDisk(_ context.Context, tenant, cell, version uint64) (string, uint64, error) {
	s.mountCalls.Add(1)
	if s.notSup {
		return "", 0, fmt.Errorf("cladefs: %w", syscall.ENOTSUP)
	}
	ref := EROFSCellRef{Tenant: tenant, Cell: cell, Version: version}
	s.cluster.mu.Lock()
	raw, ok := s.cluster.images[ref]
	gone := s.cluster.deleted[ref]
	s.cluster.mu.Unlock()
	if !ok || gone {
		return "", 0, fmt.Errorf("cladefs mount disk: %w", storage.ErrNotFound)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if dev, exists := s.mounted[ref]; exists {
		return dev, uint64(len(raw)), nil
	}
	dev := fmt.Sprintf("/dev/ublkb%d", len(s.mounted))
	s.mounted[ref] = dev
	return dev, uint64(len(raw)), nil
}

func (s *fakeEROFSNodeStore) UnmountDisk(_ context.Context, tenant, cell, version uint64, _ bool) error {
	s.unmounts.Add(1)
	ref := EROFSCellRef{Tenant: tenant, Cell: cell, Version: version}
	s.mu.Lock()
	delete(s.mounted, ref)
	s.mu.Unlock()
	return nil
}

// fakeValueAdapter mirrors worker's cladefsEROFSAdapter (value struct wrapping
// a pointer so StoreProvider can construct it per-call without breaking equality).
type fakeValueAdapter struct {
	inner *fakeEROFSNodeStore
}

func (a fakeValueAdapter) PickRoot() string { return a.inner.PickRoot() }
func (a fakeValueAdapter) ImportRawImage(ctx context.Context, imagePath string, capBytes uint64) (EROFSCellRef, error) {
	return a.inner.ImportRawImage(ctx, imagePath, capBytes)
}
func (a fakeValueAdapter) MountDisk(ctx context.Context, tenant, cell, version uint64) (string, uint64, error) {
	return a.inner.MountDisk(ctx, tenant, cell, version)
}
func (a fakeValueAdapter) UnmountDisk(ctx context.Context, tenant, cell, version uint64, force bool) error {
	return a.inner.UnmountDisk(ctx, tenant, cell, version, force)
}

func newFakeEROFSMounter(t *testing.T, storePtr *atomic.Pointer[fakeEROFSNodeStore], remote ObjectStore, hasMkfs bool, maxMounted int) (*CladeFSEROFSMounter, *atomic.Int32, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var buildCalls, mountCalls, unmountCalls atomic.Int32
	m, err := NewCladeFSEROFSMounter(CladeFSEROFSMounterConfig{
		WorkDir: t.TempDir(),
		StoreProvider: func() EROFSBlockStore {
			st := storePtr.Load()
			if st == nil {
				return nil
			}
			return fakeValueAdapter{inner: st}
		},
		Remote:     remote,
		MaxMounted: maxMounted,
		canMount:   func() bool { return true },
		hasMkfs:    func() bool { return hasMkfs },
		buildImage: func(_ context.Context, srcDir, imgPath string) error {
			buildCalls.Add(1)
			// Write a marker file representing the deterministic EROFS image.
			return os.WriteFile(imgPath, []byte("FAKE-EROFS:"+srcDir), 0o644)
		},
		mountFS: func(device, mountPoint string) error {
			mountCalls.Add(1)
			return os.WriteFile(filepath.Join(mountPoint, ".mounted-dev"), []byte(device), 0o444)
		},
		unmountFS: func(mountPoint string, _ bool) error {
			unmountCalls.Add(1)
			_ = os.Remove(filepath.Join(mountPoint, ".mounted-dev"))
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, &buildCalls, &mountCalls, &unmountCalls
}

func TestCladeFSEROFSMounterBuildPublishColdAttachAndClose(t *testing.T) {
	ctx := context.Background()
	cluster := newFakeEROFSCluster()
	remote := newMemObjectStore()

	// Node A: builds and publishes EROFS for a 260-file subtree under 8-way concurrency.
	nodeAStore := newFakeEROFSNodeStore(t, cluster)
	var ptrA atomic.Pointer[fakeEROFSNodeStore]
	ptrA.Store(nodeAStore)
	mounterA, buildsA, mountsA, unmountsA := newFakeEROFSMounter(t, &ptrA, remote, true, 16)

	casA := newTestCAS(t, remote)
	subDig := buildSyntheticSubtree(t, ctx, casA, "erofs-sysroot", 260)
	stats, err := casA.GetSubtreeStats(ctx, subDig)
	if err != nil {
		t.Fatal(err)
	}

	var matCalls atomic.Int32
	execA := newTestExecutor(t, ExecutorConfig{CAS: casA})
	materialize := func(bctx context.Context, dst string) error {
		matCalls.Add(1)
		return execA.materializeDirectory(bctx, subDig, dst)
	}

	var wg sync.WaitGroup
	paths := make([]string, 8)
	releases := make([]func(), 8)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mp, rel, err := mounterA.EnsureMounted(ctx, subDig, stats, materialize)
			if err != nil {
				t.Errorf("goroutine %d EnsureMounted: %v", idx, err)
				return
			}
			paths[idx] = mp
			releases[idx] = rel
		}(i)
	}
	wg.Wait()
	for i, rel := range releases {
		if paths[i] == "" || paths[i] != paths[0] {
			t.Fatalf("goroutine %d mountPath = %q, want %q", i, paths[i], paths[0])
		}
		rel()
	}
	if buildsA.Load() != 1 || nodeAStore.importCalls.Load() != 1 || mountsA.Load() != 1 || matCalls.Load() != 1 {
		t.Fatalf("Node A singleflight counts: builds=%d imports=%d mounts=%d mat=%d, want all 1",
			buildsA.Load(), nodeAStore.importCalls.Load(), mountsA.Load(), matCalls.Load())
	}

	// Second call on Node A with value-adapter StoreProvider must be a pure O(1) hit
	// (no spurious reconnect reset!).
	mpAgain, relAgain, ok, err := mounterA.TryAttachExisting(ctx, subDig)
	if err != nil || !ok || mpAgain != paths[0] {
		t.Fatalf("Node A warm hit: mp=%q ok=%v err=%v", mpAgain, ok, err)
	}
	relAgain()
	if mountsA.Load() != 1 || unmountsA.Load() != 0 {
		t.Fatalf("warm hit remounted unexpectedly: mounts=%d unmounts=%d", mountsA.Load(), unmountsA.Load())
	}

	// Node B: brand-new cold node WITHOUT mkfs.erofs attaches on sighting #1 via R2 index!
	nodeBStore := newFakeEROFSNodeStore(t, cluster)
	var ptrB atomic.Pointer[fakeEROFSNodeStore]
	ptrB.Store(nodeBStore)
	mounterB, buildsB, mountsB, unmountsB := newFakeEROFSMounter(t, &ptrB, remote, false, 16)

	mpB, relB, okB, err := mounterB.TryAttachExisting(ctx, subDig)
	if err != nil || !okB || mpB == "" {
		t.Fatalf("Node B cold TryAttachExisting: mp=%q ok=%v err=%v", mpB, okB, err)
	}
	relB()
	if buildsB.Load() != 0 || nodeBStore.importCalls.Load() != 0 || mountsB.Load() != 1 {
		t.Fatalf("Node B cold attach: builds=%d imports=%d mounts=%d, want 0, 0, 1",
			buildsB.Load(), nodeBStore.importCalls.Load(), mountsB.Load())
	}

	// Closing both mounters cleanly unmounts kernel erofs and detaches ublk disks.
	if err := mounterA.Close(); err != nil {
		t.Fatal(err)
	}
	if err := mounterB.Close(); err != nil {
		t.Fatal(err)
	}
	if unmountsA.Load() != 1 || nodeAStore.unmounts.Load() != 1 {
		t.Fatalf("Node A Close: fsUnmounts=%d diskUnmounts=%d, want 1, 1", unmountsA.Load(), nodeAStore.unmounts.Load())
	}
	if unmountsB.Load() != 1 || nodeBStore.unmounts.Load() != 1 {
		t.Fatalf("Node B Close: fsUnmounts=%d diskUnmounts=%d, want 1, 1", unmountsB.Load(), nodeBStore.unmounts.Load())
	}
}

func TestCladeFSEROFSMounterLRUPinsAndDaemonReconnect(t *testing.T) {
	ctx := context.Background()
	cluster := newFakeEROFSCluster()
	remote := newMemObjectStore()

	store1 := newFakeEROFSNodeStore(t, cluster)
	var ptr atomic.Pointer[fakeEROFSNodeStore]
	ptr.Store(store1)
	mounter, _, mounts, unmounts := newFakeEROFSMounter(t, &ptr, remote, true, 2)
	defer mounter.Close()

	cas := newTestCAS(t, remote)
	exec := newTestExecutor(t, ExecutorConfig{CAS: cas})
	mountSub := func(prefix string) (*re.Digest, string, func()) {
		t.Helper()
		d := buildSyntheticSubtree(t, ctx, cas, prefix, 260)
		st, _ := cas.GetSubtreeStats(ctx, d)
		mp, rel, err := mounter.EnsureMounted(ctx, d, st, func(bctx context.Context, dst string) error {
			return exec.materializeDirectory(bctx, d, dst)
		})
		if err != nil {
			t.Fatalf("EnsureMounted(%s): %v", prefix, err)
		}
		return d, mp, rel
	}

	dA, _, relA := mountSub("lru-a") // stays pinned!
	dB, _, relB := mountSub("lru-b")
	relB() // unpinned
	_, _, relC := mountSub("lru-c")
	relC()
	mounter.unmountWG.Wait()

	// B must have been evicted, A must remain mounted while pinned.
	if !mounter.isMounted(subtreeKey(dA)) {
		t.Fatalf("pinned EROFS mount A was evicted")
	}
	if mounter.isMounted(subtreeKey(dB)) {
		t.Fatalf("unpinned EROFS mount B should have been evicted")
	}
	relA()

	// Simulate cladefsd restart/reconnect (new store pointer): existing mounts
	// must be invalidated and re-mounted fresh on the new daemon.
	store2 := newFakeEROFSNodeStore(t, cluster)
	ptr.Store(store2)
	mountsBefore := mounts.Load()
	unmountsBefore := unmounts.Load()
	mpRe, relRe, ok, err := mounter.TryAttachExisting(ctx, dA)
	if err != nil || !ok || mpRe == "" {
		t.Fatalf("post-reconnect TryAttachExisting: mp=%q ok=%v err=%v", mpRe, ok, err)
	}
	relRe()
	mounter.unmountWG.Wait()
	if mounts.Load() != mountsBefore+1 {
		t.Fatalf("expected fresh mount after daemon reconnect, mounts=%d (was %d)", mounts.Load(), mountsBefore)
	}
	if unmounts.Load() <= unmountsBefore {
		t.Fatalf("expected stale pre-reconnect mounts to be detached, unmounts=%d (was %d)", unmounts.Load(), unmountsBefore)
	}

	// Evicting a mount while async unmount is still blocked must never collide
	// with immediately re-mounting the same digest on a fresh mountpoint.
	unmountStarted := make(chan string, 1)
	unmountRelease := make(chan struct{})
	slowStore := newFakeEROFSNodeStore(t, cluster)
	var slowPtr atomic.Pointer[fakeEROFSNodeStore]
	slowPtr.Store(slowStore)
	slowMounter, err := NewCladeFSEROFSMounter(CladeFSEROFSMounterConfig{
		WorkDir: t.TempDir(),
		StoreProvider: func() EROFSBlockStore {
			return fakeValueAdapter{inner: slowPtr.Load()}
		},
		Remote:     remote,
		MaxMounted: 1,
		canMount:   func() bool { return true },
		hasMkfs:    func() bool { return true },
		buildImage: func(_ context.Context, srcDir, imgPath string) error {
			return os.WriteFile(imgPath, []byte("FAKE:"+srcDir), 0o644)
		},
		mountFS: func(device, mountPoint string) error {
			return os.WriteFile(filepath.Join(mountPoint, ".mounted-dev"), []byte(device), 0o444)
		},
		unmountFS: func(mountPoint string, force bool) error {
			if !force {
				select {
				case unmountStarted <- mountPoint:
				default:
				}
				<-unmountRelease
			}
			_ = os.Remove(filepath.Join(mountPoint, ".mounted-dev"))
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mpFirst, relFirst, ok, err := slowMounter.TryAttachExisting(ctx, dA)
	if err != nil || !ok {
		t.Fatalf("slowMounter attach dA: ok=%v err=%v", ok, err)
	}
	relFirst()
	// Attaching dB evicts dA and blocks in unmountFS.
	_, relB2, ok, err := slowMounter.TryAttachExisting(ctx, dB)
	if err != nil || !ok {
		t.Fatalf("slowMounter attach dB: ok=%v err=%v", ok, err)
	}
	evictedMP := <-unmountStarted
	if evictedMP != mpFirst {
		t.Fatalf("evicted %q, want %q", evictedMP, mpFirst)
	}
	// Re-attaching dA WHILE mpFirst is still mid-unmount must succeed on a distinct mountpoint!
	mpSecond, relSecond, ok, err := slowMounter.TryAttachExisting(ctx, dA)
	if err != nil || !ok || mpSecond == mpFirst {
		close(unmountRelease)
		t.Fatalf("re-attach dA during slow unmount: mp=%q (first=%q) ok=%v err=%v", mpSecond, mpFirst, ok, err)
	}
	relSecond()
	relB2()
	close(unmountRelease)
	if err := slowMounter.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCladeFSEROFSMounterFallbacksAndStaleIndexRebuild(t *testing.T) {
	ctx := context.Background()
	cluster := newFakeEROFSCluster()
	remote := newMemObjectStore()
	cas := newTestCAS(t, remote)
	subDig := buildSyntheticSubtree(t, ctx, cas, "fallback-sysroot", 260)
	stats, _ := cas.GetSubtreeStats(ctx, subDig)

	// 1. ENOTSUP from cladefsd -> ErrSubtreeMountUnavailable -> local cache fallback!
	storeUnsup := newFakeEROFSNodeStore(t, cluster)
	storeUnsup.notSup = true
	var ptrUnsup atomic.Pointer[fakeEROFSNodeStore]
	ptrUnsup.Store(storeUnsup)
	mounterUnsup, _, _, _ := newFakeEROFSMounter(t, &ptrUnsup, remote, true, 8)
	defer mounterUnsup.Close()

	execFB := newTestExecutor(t, ExecutorConfig{
		CAS:                 cas,
		SubtreeMounter:      mounterUnsup,
		MinSubtreeSightings: 1,
	})
	src, rel, ok, err := execFB.subtrees.TryAcquire(ctx, subDig, stats, func(bctx context.Context, dst string) error {
		return execFB.materializeDirectory(bctx, subDig, dst)
	})
	if err != nil || !ok {
		t.Fatalf("expected local cache fallback on ENOTSUP, got ok=%v err=%v", ok, err)
	}
	rel()
	if filepath.Dir(filepath.Dir(src)) != filepath.Join(execFB.cfg.WorkDir, "subtrees") {
		t.Fatalf("fallback path %q is not under local subtrees/", src)
	}

	// 2. Stale R2 index pointing at a deleted/GC'd CladeFS cell -> TryAttachExisting
	// returns ok=false, and EnsureMounted rebuilds and overwrites the index cleanly.
	storeOK := newFakeEROFSNodeStore(t, cluster)
	var ptrOK atomic.Pointer[fakeEROFSNodeStore]
	ptrOK.Store(storeOK)
	mounterOK, buildsOK, _, _ := newFakeEROFSMounter(t, &ptrOK, remote, true, 8)
	defer mounterOK.Close()

	// Seed a stale index entry pointing to cell 9999 (does not exist).
	staleJSON := []byte(`{"tenant":0,"cell":9999,"version":1,"imageBytes":4096,"files":260}`)
	if err := remote.Put(ctx, mounterOK.indexKey(subtreeKey(subDig)), bytes.NewReader(staleJSON), int64(len(staleJSON))); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := mounterOK.TryAttachExisting(ctx, subDig); err != nil || ok {
		t.Fatalf("stale index TryAttachExisting: ok=%v err=%v, want false, nil", ok, err)
	}
	mp, rel2, err := mounterOK.EnsureMounted(ctx, subDig, stats, func(bctx context.Context, dst string) error {
		return execFB.materializeDirectory(bctx, subDig, dst)
	})
	if err != nil || mp == "" {
		t.Fatalf("EnsureMounted after stale index: mp=%q err=%v", mp, err)
	}
	rel2()
	if buildsOK.Load() != 1 {
		t.Fatalf("expected 1 rebuild after stale index, got %d", buildsOK.Load())
	}
}
