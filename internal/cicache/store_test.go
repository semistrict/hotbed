package cicache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/semistrict/hotbed/internal/diskhold"
	"github.com/semistrict/hotbed/internal/storage"
)

func request(t *testing.T, h http.Handler, method, url, body string, status int) string {
	t.Helper()
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != status {
		t.Errorf("%s %s: got %d (%s), want %d", method, url, w.Code, w.Body, status)
	}
	return w.Body.String()
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func appendMsg(dst []byte, num protowire.Number, msg []byte) []byte {
	dst = protowire.AppendTag(dst, num, protowire.BytesType)
	return protowire.AppendBytes(dst, msg)
}

func encodeDigest(hash string, size int64) []byte {
	var b []byte
	if hash != "" {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, hash)
	}
	if size != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(size))
	}
	return b
}

func encodeOutputFile(path, hash string, size int64, inline string) []byte {
	var b []byte
	if path != "" {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, path)
	}
	if hash != "" || size != 0 {
		b = appendMsg(b, 2, encodeDigest(hash, size))
	}
	if inline != "" {
		b = protowire.AppendTag(b, 5, protowire.BytesType)
		b = protowire.AppendString(b, inline)
	}
	return b
}

func encodeOutputDir(path, treeHash string, treeSize int64, rootHash string, rootSize int64) []byte {
	var b []byte
	if path != "" {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, path)
	}
	if treeHash != "" || treeSize != 0 {
		b = appendMsg(b, 3, encodeDigest(treeHash, treeSize))
	}
	if rootHash != "" || rootSize != 0 {
		b = appendMsg(b, 5, encodeDigest(rootHash, rootSize))
	}
	return b
}

func encodeNode(name, hash string, size int64) []byte {
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendString(b, name)
	b = appendMsg(b, 2, encodeDigest(hash, size))
	return b
}

func encodeDirectory(files [][]byte, dirs [][]byte) []byte {
	var b []byte
	for _, f := range files {
		b = appendMsg(b, 1, f)
	}
	for _, d := range dirs {
		b = appendMsg(b, 2, d)
	}
	return b
}

func encodeTree(root []byte, children ...[]byte) []byte {
	var b []byte
	if len(root) > 0 {
		b = appendMsg(b, 1, root)
	}
	for _, c := range children {
		b = appendMsg(b, 2, c)
	}
	return b
}

func encodeActionResultStdout(stdout string) string {
	var b []byte
	if stdout != "" {
		b = protowire.AppendTag(b, 5, protowire.BytesType)
		b = protowire.AppendString(b, stdout)
	}
	return string(b)
}

func encodeActionResultFiles(blobs ...string) string {
	var b []byte
	for i, content := range blobs {
		of := encodeOutputFile(fmt.Sprintf("out-%d", i), sha256Hex(content), int64(len(content)), "")
		b = appendMsg(b, 2, of)
	}
	return string(b)
}

func TestWorkerCacheIsolationAndPublication(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	h := s.Handler("one", "source")
	cas := "/cas/" + sha256Hex("output")
	ac := strings.Replace(cas, "/cas/", "/ac/", 1)
	ar := encodeActionResultFiles("output")
	request(t, h, "PUT", cas, "bad", 500)
	request(t, h, "GET", cas, "", 404)
	request(t, h, "PUT", cas, "output", 200)
	request(t, h, "GET", ac, "", 404)
	request(t, h, "PUT", ac, ar, 200)
	request(t, s.Handler("two", "source"), "GET", cas, "", 404)
	request(t, s.Handler("one", "other"), "GET", ac, "", 404)
	request(t, h, "GET", "/ac/"+strings.Repeat("../", 25), "", 404)
	// A new process must serve both entries from the old worker state.
	h = New(dir).Handler("one", "source")
	if request(t, h, "GET", cas, "", 200) != "output" || request(t, h, "GET", ac, "", 200) != ar {
		t.Fatal("cache entries did not survive restart")
	}
}

func TestWorkerCacheConcurrentWritersAndEviction(t *testing.T) {
	s := New(t.TempDir())
	h := s.Handler("one", "source")
	key := func(i int) string { return fmt.Sprintf("/ac/%064x", i) }
	var wg sync.WaitGroup
	for i := range 12 {
		payload := encodeActionResultStdout(strings.Repeat(fmt.Sprint(i%10), 1000))
		wg.Go(func() { request(t, h, "PUT", key(1), payload, 200) })
	}
	wg.Wait()
	got := request(t, h, "GET", key(1), "", 200)
	wantPayload := encodeActionResultStdout(strings.Repeat("0", 1000))
	if len(got) != len(wantPayload) || s.used != charge(int64(len(wantPayload))) {
		t.Fatalf("partial or duplicate write: size %d, used %d", len(got), s.used)
	}
	s.limit = 2 * charge(int64(len(wantPayload)))
	request(t, h, "PUT", key(2), encodeActionResultStdout("2"), 200)
	request(t, h, "GET", key(1), "", 200)
	request(t, h, "PUT", key(3), encodeActionResultStdout("3"), 200)
	request(t, h, "GET", key(2), "", 404)
	request(t, h, "GET", key(1), "", 200)
	request(t, h, "GET", key(3), "", 200)
}

func TestCommandCacheStats(t *testing.T) {
	s := New(t.TempDir())
	s.limit = charge(1)
	a, b := s.Handler("project", "repo"), s.Handler("project", "other")
	ac := "/ac/" + strings.Repeat("a", 64)
	cas := "/cas/" + sha256Hex("b")
	request(t, a, "PUT", ac, encodeActionResultStdout("a"), 200)
	request(t, a, "HEAD", ac, "", 200)
	request(t, b, "GET", ac, "", 404)
	request(t, b, "PUT", cas, "b", 200)
	request(t, b, "GET", cas, "", 200)
	request(t, a, "GET", cas, "", 404)
	next := s.Handler("project", "repo").Snapshot()
	if next.Namespace == "" || next.Namespace == b.Snapshot().Namespace || next != (Stats{Namespace: next.Namespace}) {
		t.Fatalf("new session: %+v", next)
	}
	if got := a.Snapshot(); got != (Stats{Namespace: next.Namespace, ACPuts: 1, ACHits: 1, CASMisses: 1, WorkerCapacityEvictions: 1}) {
		t.Fatalf("first: %+v", got)
	}
	if got := b.Snapshot(); got != (Stats{Namespace: got.Namespace, ACMisses: 1, CASPuts: 1, CASHits: 1, WorkerCapacityEvictions: 1}) {
		t.Fatalf("second: %+v", got)
	}
}

func TestDuplicatePutAtCapacity(t *testing.T) {
	s := New(t.TempDir())
	s.limit = 2 * charge(1)
	h := s.Handler("one", "source")
	ac := "/ac/" + strings.Repeat("a", 64)
	cas := "/cas/" + sha256Hex("output")
	first := encodeActionResultStdout("first")
	second := encodeActionResultStdout("second")
	request(t, h, "PUT", ac, first, 200)
	request(t, h, "PUT", cas, "output", 200)
	request(t, h, "PUT", cas, "broken", 500)
	request(t, h, "PUT", cas, "output", 200)
	request(t, h, "PUT", ac, second, 200)
	if got := h.Snapshot(); got.WorkerCapacityEvictions != 0 || got.WorkerSpaceEvictions != 0 || got.CASPuts != 2 || got.ACPuts != 2 || s.pending != 0 || s.used != s.limit {
		t.Fatalf("duplicate changed capacity or counts: %+v, used %d pending %d", got, s.used, s.pending)
	}
	// Replacing an AC entry updates its value and recency without evicting at capacity.
	request(t, h, "PUT", "/ac/"+strings.Repeat("b", 64), encodeActionResultStdout("new"), 200)
	request(t, h, "GET", cas, "", 404)
	if got := request(t, h, "GET", ac, "", 200); got != second {
		t.Fatalf("AC overwrite kept stale value %q, want %q", got, second)
	}
}

// Under --remote_download_toplevel (Build without the Bytes), Bazel hits /ac/
// repeatedly without fetching /cas/. AC hits must refresh referenced CAS blobs
// behind the AC entry in LRU order so CAS blobs are never evicted while their
// AC entry stays hot, and if a CAS blob is missing anyway, /ac/ must return 404
// and evict the dangling entry instead of causing Bazel exit 39.
func TestActionResultRefreshesAndValidatesCAS(t *testing.T) {
	s := New(t.TempDir())
	// Room for 3 entries: [ac, cas, filler].
	s.limit = 3 * charge(1)
	h := s.Handler("cladefs", "cladefs")

	const rmeta = "librgb.rmeta-bytes"
	casURL := "/cas/" + sha256Hex(rmeta)
	acURL := "/ac/" + strings.Repeat("1", 64)
	ar := encodeActionResultFiles(rmeta)

	request(t, h, "PUT", casURL, rmeta, 200)
	request(t, h, "PUT", acURL, ar, 200)

	// Repeatedly hit /ac/ (never /cas/) while churning unrelated entries through
	// the third slot. Neither ac nor its referenced cas blob may be evicted.
	for i := range 6 {
		request(t, h, "GET", acURL, "", 200)
		filler := fmt.Sprintf("filler-%d", i)
		request(t, h, "PUT", "/cas/"+sha256Hex(filler), filler, 200)
	}
	if got := request(t, h, "GET", acURL, "", 200); got != ar {
		t.Fatalf("AC evicted despite active hits: %q", got)
	}
	if got := request(t, h, "GET", casURL, "", 200); got != rmeta {
		t.Fatalf("CAS evicted while its AC stayed hot: %q", got)
	}

	// Now let ac age out: because CAS sits behind AC in the LRU, inserting two
	// new entries evicts ac BEFORE cas (never leaving a dangling AC).
	request(t, h, "GET", acURL, "", 200) // order: [filler-5, ac, cas]
	request(t, h, "PUT", "/cas/"+sha256Hex("x1"), "x1", 200)
	request(t, h, "PUT", "/cas/"+sha256Hex("x2"), "x2", 200)
	// filler-5 and ac were evicted; cas is still present.
	request(t, h, "GET", acURL, "", 404)
	request(t, h, "GET", casURL, "", 200)
}

func TestActionResultEvictedCASReturnsMissAndEvictsAC(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	h := s.Handler("cladefs", "cladefs")

	const blob = "missing-rmeta"
	casHash := sha256Hex(blob)
	acURL := "/ac/" + strings.Repeat("2", 64)
	ar := encodeActionResultFiles(blob)

	request(t, h, "PUT", "/cas/"+casHash, blob, 200)
	request(t, h, "PUT", acURL, ar, 200)
	request(t, h, "HEAD", acURL, "", 200)

	// Simulate CAS blob eviction (e.g. from another job or restart).
	s.mu.Lock()
	casKey := h.scope + "-cas-" + casHash
	if err := s.removeEntryLocked(s.entries[casKey]); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()

	// Both HEAD and GET must treat the dangling AC as a miss and evict it.
	request(t, h, "HEAD", acURL, "", 404)
	request(t, h, "GET", acURL, "", 404)
	s.mu.Lock()
	_, stillThere := s.entries[h.scope+"-ac-"+strings.Repeat("2", 64)]
	s.mu.Unlock()
	if stillThere {
		t.Fatal("dangling AC entry remained in store after miss")
	}

	// Verify the same validation works after a worker restart (cold deps cache).
	request(t, h, "PUT", "/cas/"+casHash, blob, 200)
	request(t, h, "PUT", acURL, ar, 200)
	if err := os.Remove(filepath.Join(dir, casKey)); err != nil {
		t.Fatal(err)
	}
	restarted := New(dir).Handler("cladefs", "cladefs")
	request(t, restarted, "GET", acURL, "", 404)
}

func TestActionResultOutputDirectoryTreeAndRootValidation(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	h := s.Handler("cladefs", "cladefs")

	// 1. OutputDirectory via tree_digest (like aws-lc-sys/_bs.out_dir).
	const headerBytes = "#define AWS_LC 1\n"
	headerHash := sha256Hex(headerBytes)
	subDir := encodeDirectory([][]byte{encodeNode("openssl.h", headerHash, int64(len(headerBytes)))}, nil)
	subDirHash := sha256Hex(string(subDir))
	rootDir := encodeDirectory(nil, [][]byte{encodeNode("include", subDirHash, int64(len(subDir)))})
	treeBytes := string(encodeTree(rootDir, subDir))
	treeHash := sha256Hex(treeBytes)

	var arBytes []byte
	arBytes = appendMsg(arBytes, 3, encodeOutputDir("_bs.out_dir", treeHash, int64(len(treeBytes)), "", 0))
	acURL := "/ac/" + strings.Repeat("3", 64)

	request(t, h, "PUT", "/cas/"+headerHash, headerBytes, 200)
	request(t, h, "PUT", "/cas/"+treeHash, treeBytes, 200)
	request(t, h, "PUT", acURL, string(arBytes), 200)
	request(t, h, "GET", acURL, "", 200)

	// Evict only the nested header file inside the tree -> AC must return 404.
	s.mu.Lock()
	if err := s.removeEntryLocked(s.entries[h.scope+"-cas-"+headerHash]); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	request(t, h, "GET", acURL, "", 404)

	// 2. OutputDirectory via root_directory_digest (directory-only mode).
	rootHash := sha256Hex(string(rootDir))
	var arRootOnly []byte
	arRootOnly = appendMsg(arRootOnly, 3, encodeOutputDir("_bs.out_dir", "", 0, rootHash, int64(len(rootDir))))
	acRootURL := "/ac/" + strings.Repeat("4", 64)

	request(t, h, "PUT", "/cas/"+headerHash, headerBytes, 200)
	request(t, h, "PUT", "/cas/"+subDirHash, string(subDir), 200)
	request(t, h, "PUT", "/cas/"+rootHash, string(rootDir), 200)
	request(t, h, "PUT", acRootURL, string(arRootOnly), 200)
	request(t, h, "GET", acRootURL, "", 200)

	// Restart and drop nested file: cold resolution must catch missing nested file.
	if err := os.Remove(filepath.Join(dir, h.scope+"-cas-"+headerHash)); err != nil {
		t.Fatal(err)
	}
	restarted := New(dir).Handler("cladefs", "cladefs")
	request(t, restarted, "GET", acRootURL, "", 404)
}

func TestActionResultZeroByteInlinedAndCorruptPayloads(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	h := s.Handler("cladefs", "cladefs")

	// Zero-byte file and inlined file need no CAS blobs.
	var ar []byte
	ar = appendMsg(ar, 2, encodeOutputFile("empty", sha256Hex(""), 0, ""))
	ar = appendMsg(ar, 2, encodeOutputFile("inline", sha256Hex("abc"), 3, "abc"))
	acURL := "/ac/" + strings.Repeat("5", 64)
	request(t, h, "PUT", acURL, string(ar), 200)
	request(t, h, "GET", acURL, "", 200)

	// Corrupt non-protobuf AC upload is rejected.
	request(t, h, "PUT", "/ac/"+strings.Repeat("6", 64), "not-a-protobuf", 500)

	// Corrupt AC file found on disk after restart is evicted as a miss.
	badName := h.scope + "-ac-" + strings.Repeat("7", 64)
	if err := os.WriteFile(filepath.Join(dir, badName), []byte("not-a-protobuf"), 0600); err != nil {
		t.Fatal(err)
	}
	restarted := New(dir).Handler("cladefs", "cladefs")
	request(t, restarted, "GET", "/ac/"+strings.Repeat("7", 64), "", 404)
}

func TestActionResultPutReplacesStaleEntry(t *testing.T) {
	s := New(t.TempDir())
	h := s.Handler("cladefs", "cladefs")

	acURL := "/ac/" + strings.Repeat("8", 64)
	ar1 := encodeActionResultFiles("old-output")
	ar2 := encodeActionResultFiles("new-output")

	request(t, h, "PUT", "/cas/"+sha256Hex("old-output"), "old-output", 200)
	request(t, h, "PUT", acURL, ar1, 200)
	// Evict old-output, then rebuild produces new-output and overwrites the same AC key.
	s.mu.Lock()
	if err := s.removeEntryLocked(s.entries[h.scope+"-cas-"+sha256Hex("old-output")]); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()

	request(t, h, "PUT", "/cas/"+sha256Hex("new-output"), "new-output", 200)
	request(t, h, "PUT", acURL, ar2, 200)
	if got := request(t, h, "GET", acURL, "", 200); got != ar2 {
		t.Fatalf("GET after AC overwrite got %q, want %q", got, ar2)
	}
}

// Delayed unlink accounting must not let a burst of writers discard the
// entire cache before the filesystem confirms any space was recovered.
func TestDelayedSpaceRecovery(t *testing.T) {
	s := New(t.TempDir())
	h := s.Handler("one", "source")
	const disk int64 = 100 << 30
	const floor = disk*diskhold.Percent/100 + (2 << 30)
	free := floor + charge(1)
	s.space = func(context.Context) (storage.Space, error) { return storage.Space{Size: disk, Free: free}, nil }
	// Simulate large files without allocating their contents.
	for i := range 32 {
		name := filepath.Join(s.dir, fmt.Sprint(i))
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(name, 16<<20); err != nil {
			t.Fatal(err)
		}
	}
	key := "/ac/" + strings.Repeat("b", 64)
	large := encodeActionResultStdout(strings.Repeat("x", 128<<10))
	for i := range 3 {
		request(t, h, "PUT", key, large, http.StatusInsufficientStorage)
		// Smaller writes fit without any improvement in the filesystem reading.
		request(t, h, "PUT", fmt.Sprintf("/ac/%064x", i), encodeActionResultStdout("small"), 200)
	}
	if n := h.Snapshot().WorkerSpaceEvictions; n == 0 || n > 4 || s.pending != 0 {
		t.Fatalf("evicted %d entries with no free space progress, pending %d", n, s.pending)
	}
	free += int64(len(large))
	request(t, h, "PUT", key, large, 200)
	request(t, h, "GET", key, "", 200)
}

func TestReclaimWindow(t *testing.T) {
	var w reclaimWindow
	now := time.Now()
	w.observe(100, now)
	w.discarded = maxUnconfirmed
	for _, free := range []int64{90, 100} {
		w.observe(free, now.Add(time.Second))
		if w.discarded == 0 {
			t.Fatal("fluctuation reset stalled reclamation")
		}
	}
	w.observe(101, now.Add(time.Second))
	if w.discarded != 0 {
		t.Fatal("free space progress did not allow further eviction")
	}
	w.discarded = maxUnconfirmed
	w.observe(90, now.Add(6*time.Second))
	if w.discarded != 0 {
		t.Fatal("stalled reclamation never retried")
	}
}
