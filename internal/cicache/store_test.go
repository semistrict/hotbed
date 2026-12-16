package cicache

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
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

func TestWorkerCacheIsolationAndPublication(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	h := s.Handler("one", "source")
	cas := fmt.Sprintf("/cas/%x", sha256.Sum256([]byte("output")))
	ac := strings.Replace(cas, "/cas/", "/ac/", 1)
	request(t, h, "PUT", cas, "bad", 500)
	request(t, h, "GET", cas, "", 404)
	request(t, h, "PUT", cas, "output", 200)
	request(t, h, "GET", ac, "", 404)
	request(t, h, "PUT", ac, "action", 200)
	request(t, s.Handler("two", "source"), "GET", cas, "", 404)
	request(t, s.Handler("one", "other"), "GET", ac, "", 404)
	request(t, h, "GET", "/ac/"+strings.Repeat("../", 25), "", 404)
	// A new process must serve both entries from the old worker state.
	h = New(dir).Handler("one", "source")
	if request(t, h, "GET", cas, "", 200) != "output" || request(t, h, "GET", ac, "", 200) != "action" {
		t.Fatal("cache entries did not survive restart")
	}
}

func TestWorkerCacheConcurrentWritersAndEviction(t *testing.T) {
	s := New(t.TempDir())
	h := s.Handler("one", "source")
	key := func(i int) string { return fmt.Sprintf("/ac/%064x", i) }
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() { request(t, h, "PUT", key(1), strings.Repeat(fmt.Sprint(i%10), 1000), 200) })
	}
	wg.Wait()
	got := request(t, h, "GET", key(1), "", 200)
	if len(got) != 1000 || got != strings.Repeat(got[:1], 1000) || s.used != charge(1000) {
		t.Fatalf("partial or duplicate write: size %d, used %d", len(got), s.used)
	}
	s.limit = 2 * charge(1000)
	request(t, h, "PUT", key(2), "2", 200)
	request(t, h, "GET", key(1), "", 200)
	request(t, h, "PUT", key(3), "3", 200)
	request(t, h, "GET", key(2), "", 404)
	request(t, h, "GET", key(1), "", 200)
	request(t, h, "GET", key(3), "", 200)
}

func TestCommandCacheStats(t *testing.T) {
	s := New(t.TempDir())
	s.limit = charge(1)
	a, b := s.Handler("project", "repo"), s.Handler("project", "other")
	ac := "/ac/" + strings.Repeat("a", 64)
	cas := fmt.Sprintf("/cas/%x", sha256.Sum256([]byte("b")))
	request(t, a, "PUT", ac, "a", 200)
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
	cas := fmt.Sprintf("/cas/%x", sha256.Sum256([]byte("output")))
	request(t, h, "PUT", ac, "first", 200)
	request(t, h, "PUT", cas, "output", 200)
	request(t, h, "PUT", cas, "broken", 500)
	request(t, h, "PUT", cas, "output", 200)
	request(t, h, "PUT", ac, "second", 200)
	if got := h.Snapshot(); got.WorkerCapacityEvictions != 0 || got.WorkerSpaceEvictions != 0 || got.CASPuts != 2 || got.ACPuts != 2 || s.pending != 0 || s.used != s.limit {
		t.Fatalf("duplicate changed capacity or counts: %+v, used %d pending %d", got, s.used, s.pending)
	}
	// The successful AC duplicate refreshed the original value's recency.
	request(t, h, "PUT", "/ac/"+strings.Repeat("b", 64), "new", 200)
	request(t, h, "GET", cas, "", 404)
	if got := request(t, h, "GET", ac, "", 200); got != "first" {
		t.Fatalf("duplicate replaced first value with %q", got)
	}
}
