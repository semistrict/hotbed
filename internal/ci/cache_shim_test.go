package ci

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeRemoteCacheServer mimics cf-controller's /ci-cache/{cluster}/{scope} route.
func newFakeRemoteCacheServer(t *testing.T, expectedTok string) *httptest.Server {
	t.Helper()
	type entry struct {
		rawKey string
		body   []byte
	}
	var mu sync.Mutex
	store := map[string]entry{}
	order := []string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+expectedTok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/")
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			store[key] = entry{rawKey: r.Header.Get("X-Hotbed-Cache-Key"), body: body}
			order = append(order, key)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"alreadyExists":false}`))
		case http.MethodGet:
			mu.Lock()
			defer mu.Unlock()
			if pref := r.URL.Query().Get("prefix"); pref != "" {
				for i := len(order) - 1; i >= 0; i-- {
					k := order[i]
					if strings.HasPrefix(k, pref) {
						e := store[k]
						w.Header().Set("X-Hotbed-Cache-Key", e.rawKey)
						_, _ = w.Write(e.body)
						return
					}
				}
				http.NotFound(w, r)
				return
			}
			e, ok := store[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("X-Hotbed-Cache-Key", e.rawKey)
			_, _ = w.Write(e.body)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestActionsCacheShimV2BlockBlobAndPrefixRestore(t *testing.T) {
	size := len("hello-gomod-cache")
	t.Run("protobuf JSON", func(t *testing.T) { testV2BlockBlobAndPrefixRestore(t, strconv.Itoa(size)) })
	t.Run("numeric size", func(t *testing.T) { testV2BlockBlobAndPrefixRestore(t, size) })
}

func testV2BlockBlobAndPrefixRestore(t *testing.T, size any) {
	remote := newFakeRemoteCacheServer(t, "remote-secret")
	shim, stop, err := startActionsCacheShimServer(t.Context(), remote.URL, "remote-secret", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	postTwirp := func(method string, payload any, withAuth bool) *http.Response {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			shim.listenURL+"/twirp/github.actions.results.api.v1.CacheService/"+method,
			bytes.NewReader(b),
		)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if withAuth {
			req.Header.Set("Authorization", "Bearer "+shim.localTok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Unauthorized call rejected.
	unauth := postTwirp("GetCacheEntryDownloadURL", map[string]any{"key": "k1", "version": "v1"}, false)
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauth.StatusCode)
	}

	// 2. Cold miss returns ok=false.
	missResp := postTwirp("GetCacheEntryDownloadURL", map[string]any{
		"key":     "setup-go-Linux-go-1.26-abc",
		"version": "sha256-ver1",
	}, true)
	var missBody struct {
		OK bool `json:"ok"`
	}
	_ = json.NewDecoder(missResp.Body).Decode(&missBody)
	missResp.Body.Close()
	if missBody.OK {
		t.Fatalf("expected cold miss ok=false")
	}

	// 3. CreateCacheEntry -> multi-block Azure BlockBlob upload -> FinalizeCacheEntryUpload.
	createResp := postTwirp("CreateCacheEntry", map[string]any{
		"key":     "setup-go-Linux-go-1.26-abc",
		"version": "sha256-ver1",
	}, true)
	var created struct {
		OK              bool   `json:"ok"`
		SignedUploadURL string `json:"signed_upload_url"`
	}
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	createResp.Body.Close()
	if !created.OK || created.SignedUploadURL == "" {
		t.Fatalf("CreateCacheEntry = %+v", created)
	}

	put := func(rawURL string, data []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, rawURL, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("PUT %s status = %d: %s", rawURL, resp.StatusCode, string(body))
		}
	}
	put(created.SignedUploadURL+"?comp=block&blockid="+url.QueryEscape("YmxrMQ=="), []byte("hello-"))
	put(created.SignedUploadURL+"?comp=block&blockid="+url.QueryEscape("YmxrMg=="), []byte("gomod-cache"))
	put(created.SignedUploadURL+"?comp=blocklist", []byte(`<?xml version="1.0" encoding="utf-8"?><BlockList><Latest>YmxrMQ==</Latest><Latest>YmxrMg==</Latest></BlockList>`))

	finResp := postTwirp("FinalizeCacheEntryUpload", map[string]any{
		"key":        "setup-go-Linux-go-1.26-abc",
		"version":    "sha256-ver1",
		"size_bytes": size,
	}, true)
	var fin struct {
		OK      bool   `json:"ok"`
		EntryID string `json:"entry_id"`
	}
	if err := json.NewDecoder(finResp.Body).Decode(&fin); err != nil {
		finResp.Body.Close()
		t.Fatalf("FinalizeCacheEntryUpload HTTP %d: %v", finResp.StatusCode, err)
	}
	finResp.Body.Close()
	if !fin.OK || fin.EntryID == "" {
		t.Fatalf("FinalizeCacheEntryUpload = %+v", fin)
	}

	// 4. Exact hit + download.
	hitResp := postTwirp("GetCacheEntryDownloadURL", map[string]any{
		"key":     "setup-go-Linux-go-1.26-abc",
		"version": "sha256-ver1",
	}, true)
	var hit struct {
		OK                bool   `json:"ok"`
		SignedDownloadURL string `json:"signed_download_url"`
		MatchedKey        string `json:"matched_key"`
	}
	_ = json.NewDecoder(hitResp.Body).Decode(&hit)
	hitResp.Body.Close()
	if !hit.OK || hit.MatchedKey != "setup-go-Linux-go-1.26-abc" || hit.SignedDownloadURL == "" {
		t.Fatalf("exact hit = %+v", hit)
	}
	dlResp, err := http.Get(hit.SignedDownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if string(gotBytes) != "hello-gomod-cache" {
		t.Fatalf("downloaded = %q, want %q", string(gotBytes), "hello-gomod-cache")
	}

	// 5. Prefix restore_keys hit returns original matched_key.
	prefResp := postTwirp("GetCacheEntryDownloadURL", map[string]any{
		"key":          "setup-go-Linux-go-1.26-xyz",
		"restore_keys": []string{"setup-go-Linux-go-1.26-"},
		"version":      "sha256-ver1",
	}, true)
	var prefHit struct {
		OK         bool   `json:"ok"`
		MatchedKey string `json:"matched_key"`
	}
	_ = json.NewDecoder(prefResp.Body).Decode(&prefHit)
	prefResp.Body.Close()
	if !prefHit.OK || prefHit.MatchedKey != "setup-go-Linux-go-1.26-abc" {
		t.Fatalf("prefix hit = %+v, want matched_key setup-go-Linux-go-1.26-abc", prefHit)
	}

	// 6. Different version misses (isolated).
	diffVerResp := postTwirp("GetCacheEntryDownloadURL", map[string]any{
		"key":     "setup-go-Linux-go-1.26-abc",
		"version": "sha256-ver2",
	}, true)
	var diffVer struct {
		OK bool `json:"ok"`
	}
	_ = json.NewDecoder(diffVerResp.Body).Decode(&diffVer)
	diffVerResp.Body.Close()
	if diffVer.OK {
		t.Fatalf("expected different version to miss")
	}
}

func TestActionsCacheShimV1RoundTrip(t *testing.T) {
	remote := newFakeRemoteCacheServer(t, "remote-secret")
	shim, stop, err := startActionsCacheShimServer(t.Context(), remote.URL, "remote-secret", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	doReq := func(method, path string, body []byte, headers map[string]string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, shim.listenURL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+shim.localTok)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Reserve -> PATCH chunks -> POST commit -> GET hit -> download.
	resResp := doReq(http.MethodPost, "/_apis/artifactcache/caches", []byte(`{"key":"v1-key-1","version":"v1hash"}`), map[string]string{"Content-Type": "application/json"})
	var reserved struct {
		CacheID int64 `json:"cacheId"`
	}
	_ = json.NewDecoder(resResp.Body).Decode(&reserved)
	resResp.Body.Close()
	if resResp.StatusCode != http.StatusCreated || reserved.CacheID == 0 {
		t.Fatalf("reserve status=%d body=%+v", resResp.StatusCode, reserved)
	}

	p1 := doReq(http.MethodPatch, "/_apis/artifactcache/caches/1", []byte("chunk1-"), map[string]string{"Content-Range": "bytes 0-6/*"})
	p1.Body.Close()
	if p1.StatusCode != http.StatusNoContent {
		t.Fatalf("patch1 status = %d", p1.StatusCode)
	}
	p2 := doReq(http.MethodPatch, "/_apis/artifactcache/caches/1", []byte("chunk2"), map[string]string{"Content-Range": "bytes 7-12/*"})
	p2.Body.Close()
	if p2.StatusCode != http.StatusNoContent {
		t.Fatalf("patch2 status = %d", p2.StatusCode)
	}

	cResp := doReq(http.MethodPost, "/_apis/artifactcache/caches/1", []byte(`{"size":13}`), map[string]string{"Content-Type": "application/json"})
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusNoContent {
		t.Fatalf("commit status = %d", cResp.StatusCode)
	}

	getResp := doReq(http.MethodGet, "/_apis/artifactcache/cache?keys=v1-key-miss,v1-key-&version=v1hash", nil, nil)
	var hit struct {
		CacheKey        string `json:"cacheKey"`
		ArchiveLocation string `json:"archiveLocation"`
	}
	_ = json.NewDecoder(getResp.Body).Decode(&hit)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || hit.CacheKey != "v1-key-1" || hit.ArchiveLocation == "" {
		t.Fatalf("v1 get status=%d hit=%+v", getResp.StatusCode, hit)
	}
	dlResp, err := http.Get(hit.ArchiveLocation)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if string(gotBytes) != "chunk1-chunk2" {
		t.Fatalf("v1 downloaded = %q, want %q", string(gotBytes), "chunk1-chunk2")
	}
}
