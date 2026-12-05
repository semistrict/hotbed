package reapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/proto"
)

func putDirProto(t *testing.T, ctx context.Context, cas *CAS, d *re.Directory) *re.Digest {
	t.Helper()
	raw, err := proto.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	dig, err := cas.PutBytes(ctx, nil, raw)
	if err != nil {
		t.Fatal(err)
	}
	return dig
}

// buildSyntheticSubtree uploads a nested Merkle tree containing nFiles regular
// files, one executable file, and a relative symlink into cas.
func buildSyntheticSubtree(t *testing.T, ctx context.Context, cas *CAS, prefix string, nFiles int) *re.Digest {
	t.Helper()
	const shards = 8
	shardDirs := make([]*re.DirectoryNode, 0, shards)
	perShard := (nFiles + shards - 1) / shards
	created := 0
	for s := 0; s < shards && created < nFiles; s++ {
		dir := &re.Directory{}
		for j := 0; j < perShard && created < nFiles; j++ {
			payload := fmt.Sprintf("%s-file-%d-content", prefix, created)
			fd, err := cas.PutBytes(ctx, nil, []byte(payload))
			if err != nil {
				t.Fatal(err)
			}
			dir.Files = append(dir.Files, &re.FileNode{
				Name:   fmt.Sprintf("f_%04d.h", created),
				Digest: fd,
			})
			created++
		}
		sd := putDirProto(t, ctx, cas, dir)
		shardDirs = append(shardDirs, &re.DirectoryNode{
			Name:   fmt.Sprintf("d_%02d", s),
			Digest: sd,
		})
	}
	toolDig, err := cas.PutBytes(ctx, nil, []byte("#!/bin/sh\necho tool-ok\n"))
	if err != nil {
		t.Fatal(err)
	}
	root := &re.Directory{
		Files: []*re.FileNode{
			{Name: "tool.sh", Digest: toolDig, IsExecutable: true},
		},
		Symlinks: []*re.SymlinkNode{
			{Name: "first.h", Target: "d_00/f_0000.h"},
		},
		Directories: shardDirs,
	}
	return putDirProto(t, ctx, cas, root)
}

func TestWritablePlan(t *testing.T) {
	inputRoot := "/work/root"
	workRel := "out/Release"
	outputs := []string{
		filepath.Join(inputRoot, "out/Release/obj/base/foo.o"),
		filepath.Join(inputRoot, "out/Release/obj/base/foo.o.d"),
		filepath.Join(inputRoot, "out/clang-crashreports"),
	}
	plan := buildWritablePlan(inputRoot, workRel, outputs)

	mustBeWritable := []string{
		"",
		"out",
		"out/Release",
		"out/Release/obj",
		"out/Release/obj/base",
		"out/Release/obj/base/foo.o",
		"out/clang-crashreports",
		"out/clang-crashreports/nested/dir",
	}
	for _, rel := range mustBeWritable {
		if !plan.isWritable(rel) {
			t.Errorf("isWritable(%q) = false, want true", rel)
		}
	}

	mustBeImmutable := []string{
		"build",
		"build/linux/debian_bullseye_amd64-sysroot",
		"third_party/llvm-build/Release+Asserts",
		"third_party/libc++",
		"out/Release/gen",
		"out/Release/gen/third_party/blink",
		"out/other",
	}
	for _, rel := range mustBeImmutable {
		if plan.isWritable(rel) {
			t.Errorf("isWritable(%q) = true, want false", rel)
		}
	}

	// Output "." marks working directory subtree writable while leaving siblings immutable.
	dotPlan := buildWritablePlan(inputRoot, "w", []string{filepath.Join(inputRoot, "w")})
	if !dotPlan.isWritable("w/sub/dir") {
		t.Errorf("dotPlan.isWritable(w/sub/dir) = false, want true")
	}
	if dotPlan.isWritable("sysroot") {
		t.Errorf("dotPlan.isWritable(sysroot) = true, want false")
	}
}

func TestGetSubtreeStatsMemoizesInDirCache(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore()
	writer := newTestCAS(t, store)
	subDig := buildSyntheticSubtree(t, ctx, writer, "stats", 40)

	cas := newTestCAS(t, store)
	stats1, err := cas.GetSubtreeStats(ctx, subDig)
	if err != nil {
		t.Fatal(err)
	}
	// 40 shard files + 1 tool.sh
	if stats1.Files != 41 {
		t.Fatalf("stats.Files = %d, want 41", stats1.Files)
	}
	if stats1.TotalBytes <= 0 {
		t.Fatalf("stats.TotalBytes = %d, want > 0", stats1.TotalBytes)
	}

	// Delete the Directory blob from L1 and remote: second call must serve from dirCache.
	_ = os.Remove(cas.localBlobPath(subDig))
	_ = store.Delete(ctx, cas.remoteBlobKey(subDig))
	stats2, err := cas.GetSubtreeStats(ctx, subDig)
	if err != nil {
		t.Fatalf("memoized GetSubtreeStats: %v", err)
	}
	if stats2 != stats1 {
		t.Fatalf("memoized stats = %+v, want %+v", stats2, stats1)
	}
}

func TestMaterializeInputRootCachesSharedSubtreesAndSkipsVolatileParents(t *testing.T) {
	ctx := context.Background()
	cas := newTestCAS(t, nil)
	exec := newTestExecutor(t, ExecutorConfig{CAS: cas})

	sysrootDig := buildSyntheticSubtree(t, ctx, cas, "sysroot", 600)
	llvmDig := buildSyntheticSubtree(t, ctx, cas, "llvm", 300)
	linuxDig := putDirProto(t, ctx, cas, &re.Directory{
		Directories: []*re.DirectoryNode{{Name: "debian_bullseye_amd64-sysroot", Digest: sysrootDig}},
	})

	// Build 3 distinct actions that share sysroot & llvm-build, while their
	// parent directories (build/, third_party/) have different digests per action.
	makeRoot := func(actionIdx int) *re.Digest {
		cfgDig, _ := cas.PutBytes(ctx, nil, []byte(fmt.Sprintf("cfg-%d", actionIdx)))
		buildDig := putDirProto(t, ctx, cas, &re.Directory{
			Files:       []*re.FileNode{{Name: fmt.Sprintf("cfg_%d.h", actionIdx), Digest: cfgDig}},
			Directories: []*re.DirectoryNode{{Name: "linux", Digest: linuxDig}},
		})
		abseilDig, _ := cas.PutBytes(ctx, nil, []byte(fmt.Sprintf("abseil-%d", actionIdx)))
		thirdPartyDig := putDirProto(t, ctx, cas, &re.Directory{
			Files:       []*re.FileNode{{Name: fmt.Sprintf("abs_%d.h", actionIdx), Digest: abseilDig}},
			Directories: []*re.DirectoryNode{{Name: "llvm-build", Digest: llvmDig}},
		})
		srcDig, _ := cas.PutBytes(ctx, nil, []byte(fmt.Sprintf("int main(){return %d;}", actionIdx)))
		baseDig := putDirProto(t, ctx, cas, &re.Directory{
			Files: []*re.FileNode{{Name: "main.cc", Digest: srcDig}},
		})
		return putDirProto(t, ctx, cas, &re.Directory{
			Directories: []*re.DirectoryNode{
				{Name: "base", Digest: baseDig},
				{Name: "build", Digest: buildDig},
				{Name: "third_party", Digest: thirdPartyDig},
			},
		})
	}

	materializeOnce := func(idx int) materializeResult {
		t.Helper()
		rootDst := t.TempDir()
		plan := buildWritablePlan(rootDst, "out/Release", []string{
			filepath.Join(rootDst, "out/Release/obj/base/main.o"),
		})
		res, err := exec.materializeInputRoot(ctx, makeRoot(idx), rootDst, plan, true)
		if err != nil {
			t.Fatalf("action %d materializeInputRoot: %v", idx, err)
		}
		return res
	}

	// Action 1 (sighting #1): records sightings, materializes all files flat.
	res1 := materializeOnce(1)
	defer res1.release()
	if len(res1.bindMounts) != 0 {
		t.Fatalf("action 1 bindMounts = %d, want 0 on first sighting", len(res1.bindMounts))
	}
	if res1.materializedFiles < 900 {
		t.Fatalf("action 1 materializedFiles = %d, want >= 900", res1.materializedFiles)
	}

	// Action 2 (sighting #2): shared subtrees (build/linux and third_party/llvm-build)
	// are promoted to cached read-only bind mounts; volatile build/ and third_party/
	// are NOT cached because their digests changed!
	res2 := materializeOnce(2)
	defer res2.release()
	if len(res2.bindMounts) != 2 {
		t.Fatalf("action 2 bindMounts = %+v, want 2", res2.bindMounts)
	}
	if res2.bindMounts[0].RelTarget != "build/linux" || res2.bindMounts[1].RelTarget != "third_party/llvm-build" {
		t.Fatalf("action 2 bindMount targets = [%s, %s], want [build/linux, third_party/llvm-build]",
			res2.bindMounts[0].RelTarget, res2.bindMounts[1].RelTarget)
	}
	if res2.materializedFiles != 3 {
		t.Fatalf("action 2 materializedFiles = %d, want 3 (main.cc, cfg_2.h, abs_2.h)", res2.materializedFiles)
	}

	// Verify meta.json is NOT inside the bind-mounted tree/ directory and that
	// files keep read-only 0444 / executable 0555 modes.
	for _, bm := range res2.bindMounts {
		if _, err := os.Stat(filepath.Join(bm.Src, "meta.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("meta.json leaked inside bind-mounted tree %s", bm.Src)
		}
	}
	if runtime.GOOS != "windows" {
		llvmTree := res2.bindMounts[1].Src
		if st, err := os.Stat(filepath.Join(llvmTree, "tool.sh")); err != nil || st.Mode().Perm() != 0o555 {
			t.Fatalf("cached executable tool.sh: err=%v mode=%v, want 0555", err, st)
		}
		if st, err := os.Stat(filepath.Join(llvmTree, "d_00/f_0000.h")); err != nil || st.Mode().Perm() != 0o444 {
			t.Fatalf("cached header f_0000.h: err=%v mode=%v, want 0444", err, st)
		}
	}

	// Action 3 (cache HIT): instant LookupAndPin, still 3 materialized files.
	res3 := materializeOnce(3)
	if len(res3.bindMounts) != 2 || res3.materializedFiles != 3 {
		res3.release()
		t.Fatalf("action 3: bindMounts=%d materializedFiles=%d, want 2 and 3", len(res3.bindMounts), res3.materializedFiles)
	}
	res3.release()
	res2.release()
	res1.release()

	// Verify startup scan preserves warm cached subtrees and sweeps stale .tmp dirs.
	staleTmp := filepath.Join(exec.cfg.WorkDir, "subtrees", "deadbeef.tmp-1234")
	if err := os.MkdirAll(filepath.Join(staleTmp, "tree"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = chmodDirsReadOnly(filepath.Join(staleTmp, "tree"))
	reloaded, err := newSubtreeCache(subtreeCacheConfig{Root: filepath.Join(exec.cfg.WorkDir, "subtrees")})
	if err != nil {
		t.Fatalf("reload subtreeCache: %v", err)
	}
	defer reloaded.Close()
	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale tmp dir %s was not swept on startup", staleTmp)
	}
	if _, rel, _, ok := reloaded.LookupAndPin(llvmDig); !ok {
		t.Fatalf("reloaded subtreeCache lost warm llvm-build entry")
	} else {
		rel()
	}
}

func TestSubtreeCacheLRUEvictionRespectsPins(t *testing.T) {
	ctx := context.Background()
	cas := newTestCAS(t, nil)

	// Each subtree has ~20 small files (~400 bytes total). Set maxBytes=900 so
	// 2 subtrees fit comfortably and a 3rd forces eviction.
	subA := buildSyntheticSubtree(t, ctx, cas, "evict-a", 20)
	subB := buildSyntheticSubtree(t, ctx, cas, "evict-b", 20)
	subC := buildSyntheticSubtree(t, ctx, cas, "evict-c", 20)
	statsA, err := cas.GetSubtreeStats(ctx, subA)
	if err != nil {
		t.Fatal(err)
	}
	statsB, err := cas.GetSubtreeStats(ctx, subB)
	if err != nil {
		t.Fatal(err)
	}
	statsC, err := cas.GetSubtreeStats(ctx, subC)
	if err != nil {
		t.Fatal(err)
	}

	budget := statsA.TotalBytes + statsB.TotalBytes + 10
	exec := newTestExecutor(t, ExecutorConfig{
		CAS:                  cas,
		MaxSubtreeCacheBytes: budget,
		MinLocalSubtreeFiles: 16,
		MinSubtreeSightings:  1,
	})

	acquire := func(d *re.Digest, st SubtreeStats) (string, func()) {
		t.Helper()
		src, rel, ok, err := exec.subtrees.TryAcquire(ctx, d, st, func(bctx context.Context, dst string) error {
			return exec.materializeDirectory(bctx, d, dst)
		})
		if err != nil || !ok {
			t.Fatalf("TryAcquire(%s): ok=%v err=%v", d.Hash[:8], ok, err)
		}
		return src, rel
	}

	srcA, relA := acquire(subA, statsA) // pinned!
	_, relB := acquire(subB, statsB)
	relB() // unpinned

	// Adding C exceeds budget: B (unpinned) must be evicted while A (pinned) stays intact!
	_, relC := acquire(subC, statsC)
	relC()
	exec.subtrees.evictWG.Wait()

	if _, err := os.Stat(filepath.Join(srcA, "tool.sh")); err != nil {
		t.Fatalf("pinned subtree A was evicted while in use: %v", err)
	}
	if _, _, _, ok := exec.subtrees.LookupAndPin(subB); ok {
		t.Fatalf("unpinned subtree B should have been evicted")
	}

	// Unpin A and add another subtree D: now A becomes evictable!
	relA()
	subD := buildSyntheticSubtree(t, ctx, cas, "evict-d", 20)
	statsD, _ := cas.GetSubtreeStats(ctx, subD)
	_, relD := acquire(subD, statsD)
	relD()
	exec.subtrees.evictWG.Wait()

	if _, _, _, ok := exec.subtrees.LookupAndPin(subA); ok {
		t.Fatalf("unpinned LRU subtree A should have been evicted after release")
	}
}

type fakeSubtreeMounter struct {
	mu          sync.Mutex
	existing    map[string]string
	mounted     map[string]string
	unavailable bool
	ensureCalls atomic.Int32
	closed      atomic.Bool
	baseDir     string
}

func (f *fakeSubtreeMounter) TryAttachExisting(_ context.Context, d *re.Digest) (string, func(), bool, error) {
	if f.unavailable {
		return "", nil, false, ErrSubtreeMountUnavailable
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.existing[subtreeKey(d)]; ok {
		return p, func() {}, true, nil
	}
	if p, ok := f.mounted[subtreeKey(d)]; ok {
		return p, func() {}, true, nil
	}
	return "", nil, false, nil
}

func (f *fakeSubtreeMounter) EnsureMounted(ctx context.Context, d *re.Digest, _ SubtreeStats, materializeLocal func(context.Context, string) error) (string, func(), error) {
	f.ensureCalls.Add(1)
	if f.unavailable {
		return "", nil, ErrSubtreeMountUnavailable
	}
	dst := filepath.Join(f.baseDir, subtreeKey(d))
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return "", nil, err
	}
	if err := materializeLocal(ctx, dst); err != nil {
		return "", nil, err
	}
	f.mu.Lock()
	if f.mounted == nil {
		f.mounted = make(map[string]string)
	}
	f.mounted[subtreeKey(d)] = dst
	f.mu.Unlock()
	return dst, func() {}, nil
}

func (f *fakeSubtreeMounter) Close() error {
	f.closed.Store(true)
	return nil
}

func TestSubtreeCacheMounterDelegationAndFallback(t *testing.T) {
	ctx := context.Background()
	cas := newTestCAS(t, nil)

	largeDig := buildSyntheticSubtree(t, ctx, cas, "large-erofs", 260)
	coldDig := buildSyntheticSubtree(t, ctx, cas, "cold-remote-erofs", 260)
	medDig := buildSyntheticSubtree(t, ctx, cas, "medium-local", 24)

	coldMountDir := t.TempDir()
	mounter := &fakeSubtreeMounter{
		existing: map[string]string{subtreeKey(coldDig): coldMountDir},
		baseDir:  t.TempDir(),
	}

	exec, err := NewExecutor(ExecutorConfig{
		WorkDir:        t.TempDir(),
		CAS:            cas,
		ExecuteEnabled: true,
		DisableSandbox: true,
		SubtreeMounter: mounter,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cold-node existing EROFS attaches immediately on sighting #1!
	coldStats, _ := cas.GetSubtreeStats(ctx, coldDig)
	src, rel, ok, err := exec.subtrees.TryAcquire(ctx, coldDig, coldStats, func(context.Context, string) error {
		t.Fatal("cold remote EROFS should not materialize locally")
		return nil
	})
	if err != nil || !ok || src != coldMountDir {
		t.Fatalf("cold attach: src=%q ok=%v err=%v", src, ok, err)
	}
	rel()

	// 2. Large subtree (>=256 files) stays in the fast local hardlink cache for
	// sightings 2..DefaultMinEROFSSubtreeSightings-1 (avoiding EROFS thrashing on
	// per-target Chromium gen/ trees) and promotes to SubtreeMounter at
	// DefaultMinEROFSSubtreeSightings.
	largeStats, _ := cas.GetSubtreeStats(ctx, largeDig)
	_, _, ok1, err := exec.subtrees.TryAcquire(ctx, largeDig, largeStats, func(bctx context.Context, dst string) error {
		return exec.materializeDirectory(bctx, largeDig, dst)
	})
	if err != nil || ok1 {
		t.Fatalf("large sighting #1: ok=%v err=%v, want false, nil", ok1, err)
	}
	for i := 2; i < DefaultMinEROFSSubtreeSightings; i++ {
		srcLocal, relLocal, okLocal, err := exec.subtrees.TryAcquire(ctx, largeDig, largeStats, func(bctx context.Context, dst string) error {
			return exec.materializeDirectory(bctx, largeDig, dst)
		})
		if err != nil || !okLocal || strings.HasPrefix(srcLocal, mounter.baseDir) {
			t.Fatalf("large sighting #%d: src=%q ok=%v err=%v, want local cache", i, srcLocal, okLocal, err)
		}
		relLocal()
	}
	if mounter.ensureCalls.Load() != 0 {
		t.Fatalf("mounter.EnsureMounted calls before threshold = %d, want 0", mounter.ensureCalls.Load())
	}
	srcPromoted, relPromoted, okPromoted, err := exec.subtrees.TryAcquire(ctx, largeDig, largeStats, func(bctx context.Context, dst string) error {
		return exec.materializeDirectory(bctx, largeDig, dst)
	})
	if err != nil || !okPromoted || !strings.HasPrefix(srcPromoted, mounter.baseDir) {
		t.Fatalf("large sighting #%d: src=%q ok=%v err=%v", DefaultMinEROFSSubtreeSightings, srcPromoted, okPromoted, err)
	}
	relPromoted()
	if mounter.ensureCalls.Load() != 1 {
		t.Fatalf("mounter.EnsureMounted calls = %d, want 1", mounter.ensureCalls.Load())
	}

	// 3. Medium subtree (16..255 files) uses local cache, never SubtreeMounter.
	medStats, _ := cas.GetSubtreeStats(ctx, medDig)
	_, _, _, _ = exec.subtrees.TryAcquire(ctx, medDig, medStats, func(bctx context.Context, dst string) error {
		return exec.materializeDirectory(bctx, medDig, dst)
	})
	srcMed, relMed, okMed, err := exec.subtrees.TryAcquire(ctx, medDig, medStats, func(bctx context.Context, dst string) error {
		return exec.materializeDirectory(bctx, medDig, dst)
	})
	if err != nil || !okMed || strings.HasPrefix(srcMed, mounter.baseDir) {
		t.Fatalf("medium subtree: src=%q ok=%v err=%v", srcMed, okMed, err)
	}
	relMed()
	if mounter.ensureCalls.Load() != 1 {
		t.Fatalf("medium subtree unexpectedly called SubtreeMounter")
	}

	// 4. Close tears down the SubtreeMounter.
	exec.Close()
	if !mounter.closed.Load() {
		t.Fatalf("Executor.Close did not close SubtreeMounter")
	}

	// 5. ErrSubtreeMountUnavailable falls back cleanly to local immutable directory cache.
	unavailMounter := &fakeSubtreeMounter{unavailable: true, baseDir: t.TempDir()}
	execFB := newTestExecutor(t, ExecutorConfig{
		CAS:                 cas,
		SubtreeMounter:      unavailMounter,
		MinSubtreeSightings: 1,
	})
	srcFB, relFB, okFB, err := execFB.subtrees.TryAcquire(ctx, largeDig, largeStats, func(bctx context.Context, dst string) error {
		return execFB.materializeDirectory(bctx, largeDig, dst)
	})
	if err != nil || !okFB || !strings.HasPrefix(srcFB, filepath.Join(execFB.cfg.WorkDir, "subtrees")) {
		t.Fatalf("fallback on unavailable mounter: src=%q ok=%v err=%v", srcFB, okFB, err)
	}
	relFB()
}

func TestMaterializeInputRootMissingBlobInSubtreeReportsMissing(t *testing.T) {
	ctx := context.Background()
	cas := newTestCAS(t, nil)
	exec := newTestExecutor(t, ExecutorConfig{
		CAS:                  cas,
		MinLocalSubtreeFiles: 16,
		MinSubtreeSightings:  1,
	})

	missingDig := DigestBytes([]byte("never-uploaded-blob"))
	sub := &re.Directory{}
	for i := range 20 {
		fd, _ := cas.PutBytes(ctx, nil, []byte(fmt.Sprintf("ok-%d", i)))
		sub.Files = append(sub.Files, &re.FileNode{Name: fmt.Sprintf("ok_%02d.h", i), Digest: fd})
	}
	sub.Files = append(sub.Files, &re.FileNode{Name: "missing.h", Digest: missingDig})
	subDig := putDirProto(t, ctx, cas, sub)
	rootDig := putDirProto(t, ctx, cas, &re.Directory{
		Directories: []*re.DirectoryNode{{Name: "sysroot", Digest: subDig}},
	})

	rootDst := t.TempDir()
	plan := buildWritablePlan(rootDst, "", []string{filepath.Join(rootDst, "out.o")})
	_, err := exec.materializeInputRoot(ctx, rootDig, rootDst, plan, true)
	var missingErr *MissingBlobsError
	if !errors.As(err, &missingErr) {
		t.Fatalf("err = %v, want *MissingBlobsError", err)
	}
	wantSubj := missingBlobSubject(missingDig)
	if len(missingErr.Subjects) != 1 || missingErr.Subjects[0] != wantSubj {
		t.Fatalf("missing subjects = %v, want [%s]", missingErr.Subjects, wantSubj)
	}
	if _, _, _, cached := exec.subtrees.LookupAndPin(subDig); cached {
		t.Fatalf("incomplete subtree with missing blob must not be cached")
	}
}
