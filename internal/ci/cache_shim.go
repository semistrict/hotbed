package ci

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// actionsCacheShim exposes a local loopback HTTP server implementing both the
// GitHub Actions Cache Service v2 (Twirp + Azure BlockBlob upload) and v1
// (_apis/artifactcache REST) protocols, backed by Hotbed's project/trust-scoped
// R2 /ci-cache/ route. This lets JS actions using @actions/cache (such as
// actions/setup-go, actions/setup-node, Swatinem/rust-cache) share Hotbed's
// persistent CI cache transparently (board #17445).
type actionsCacheShim struct {
	baseURL    string // controller /ci-cache/{cluster}/{scope}
	remoteTok  string // controller R2 cache bearer token (never exposed to steps)
	localTok   string // per-job loopback bearer token exposed as ACTIONS_RUNTIME_TOKEN
	listenURL  string // http://127.0.0.1:<port>
	tmpRoot    string
	httpClient *http.Client
	logf       func(string, ...any)

	mu      sync.Mutex
	nextID  atomic.Int64
	uploads map[int64]*shimUpload
	blobs   map[string]string // blobID -> local file path
}

type shimUpload struct {
	id            int64
	key           string
	version       string
	dir           string
	assembledPath string
	blocks        map[string]string // raw blockid -> file path
}

func (jr *jobRunner) startActionsCacheShim(ctx context.Context) (func(), error) {
	if jr.spec.CacheBaseURL == "" || jr.spec.CacheToken == "" {
		return nil, nil
	}
	shim, stop, err := startActionsCacheShimServer(ctx, jr.spec.CacheBaseURL, jr.spec.CacheToken, jr.printf)
	if err != nil {
		return nil, err
	}
	jr.masker.Add(shim.localTok)
	jr.jobEnv["ACTIONS_CACHE_URL"] = shim.listenURL + "/"
	jr.jobEnv["ACTIONS_RESULTS_URL"] = shim.listenURL
	jr.jobEnv["ACTIONS_CACHE_SERVICE_V2"] = "true"
	jr.jobEnv["ACTIONS_RUNTIME_TOKEN"] = shim.localTok
	jr.evalCtx.Data["env"] = strMapToAny(jr.jobEnv)
	return stop, nil
}

func startActionsCacheShimServer(ctx context.Context, remoteBaseURL, remoteToken string, logf func(string, ...any)) (*actionsCacheShim, func(), error) {
	tmpRoot, err := os.MkdirTemp("", "hotbed-ci-cache-shim-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create cache shim temp dir: %w", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(tmpRoot)
		return nil, nil, fmt.Errorf("listen loopback: %w", err)
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	shim := &actionsCacheShim{
		baseURL:    strings.TrimRight(remoteBaseURL, "/"),
		remoteTok:  remoteToken,
		localTok:   newShimRuntimeToken(),
		listenURL:  "http://" + ln.Addr().String(),
		tmpRoot:    tmpRoot,
		httpClient: &http.Client{Timeout: 15 * time.Minute},
		logf:       logf,
		uploads:    make(map[int64]*shimUpload),
		blobs:      make(map[string]string),
	}
	srv := &http.Server{
		Handler:           shim,
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	stop := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = os.RemoveAll(tmpRoot)
	}
	return shim, stop, nil
}

// newShimRuntimeToken creates a random JWT-shaped bearer token so both plain
// token checks and JWT-shape validators in @actions/cache accept it.
func newShimRuntimeToken() string {
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"scp":"Actions.Results:read Actions.Results:write","jti":"%x"}`, nonce)))
	sig := base64.RawURLEncoding.EncodeToString(nonce[:])
	return hdr + "." + pay + "." + sig
}

func shimVersionPrefix(version string) string {
	v := sanitizeCacheKey(strings.TrimSpace(version))
	if v == "" {
		v = "novers"
	}
	if len(v) > 16 {
		v = v[:16]
	}
	return "acv2-" + v + "-"
}

func shimCacheR2Key(version, key string) string {
	return shimVersionPrefix(version) + sanitizeCacheKey(key)
}

func (s *actionsCacheShim) authorized(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	return auth == "Bearer "+s.localTok
}

func (s *actionsCacheShim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	// Blob download (pre-signed loopback URL; no Authorization header sent by @actions/cache).
	case strings.HasPrefix(path, "/blob/"):
		s.handleBlobDownload(w, r, strings.TrimPrefix(path, "/blob/"))
		return
	// Azure BlockBlob upload target (pre-signed loopback URL; no Authorization header).
	case strings.HasPrefix(path, "/upload/"):
		s.handleBlobUpload(w, r, strings.TrimPrefix(path, "/upload/"))
		return
	// Cache Service v2 (Twirp).
	case path == "/twirp/github.actions.results.api.v1.CacheService/GetCacheEntryDownloadURL":
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.handleV2GetDownloadURL(w, r)
		return
	case path == "/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry":
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.handleV2CreateEntry(w, r)
		return
	case path == "/twirp/github.actions.results.api.v1.CacheService/FinalizeCacheEntryUpload":
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.handleV2FinalizeUpload(w, r)
		return
	// Cache Service v1 (REST).
	case path == "/_apis/artifactcache/cache" && r.Method == http.MethodGet:
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.handleV1GetCache(w, r)
		return
	case path == "/_apis/artifactcache/caches" && r.Method == http.MethodPost:
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.handleV1ReserveCache(w, r)
		return
	case strings.HasPrefix(path, "/_apis/artifactcache/caches/"):
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		idStr := strings.TrimPrefix(path, "/_apis/artifactcache/caches/")
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			http.Error(w, "invalid cache id", http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodPatch:
			s.handleV1UploadChunk(w, r, id)
		case http.MethodPost:
			s.handleV1CommitCache(w, r, id)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// lookupRemote downloads the first matching cache entry (exact key, then each
// restoreKey prefix) from Hotbed's /ci-cache/ route into a local temp blob and
// returns its loopback download URL and matched key.
func (s *actionsCacheShim) lookupRemote(ctx context.Context, version, key string, restoreKeys []string) (blobURL, matchedKey string, found bool, err error) {
	tryFetch := func(endpoint, fallbackKey string) (string, string, bool, error) {
		var resURL, resMatched string
		var resFound bool
		err := retryTransfer(ctx, func() (bool, error) {
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if rerr != nil {
				return false, rerr
			}
			req.Header.Set("Authorization", "Bearer "+s.remoteTok)
			resp, rerr := s.httpClient.Do(req)
			if rerr != nil {
				return true, rerr
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound {
				return false, nil
			}
			if code := resp.StatusCode; code < 200 || code >= 300 {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				return isRetryableHTTPStatus(code), fmt.Errorf("HTTP %d: %s", code, strings.TrimSpace(string(body)))
			}
			blobID := fmt.Sprintf("b-%d", s.nextID.Add(1))
			blobPath := filepath.Join(s.tmpRoot, blobID+".bin")
			f, cerr := os.Create(blobPath)
			if cerr != nil {
				return false, cerr
			}
			body := artifactReader{Reader: resp.Body}
			if _, cerr := io.Copy(f, &body); cerr != nil {
				_ = f.Close()
				_ = os.Remove(blobPath)
				return body.failed, cerr
			}
			if cerr := f.Close(); cerr != nil {
				_ = os.Remove(blobPath)
				return false, cerr
			}
			matched := strings.TrimSpace(resp.Header.Get("X-Hotbed-Cache-Key"))
			if matched == "" {
				matched = fallbackKey
			}
			s.mu.Lock()
			s.blobs[blobID] = blobPath
			s.mu.Unlock()
			resURL = s.listenURL + "/blob/" + blobID
			resMatched = matched
			resFound = true
			return false, nil
		})
		return resURL, resMatched, resFound, err
	}

	exactURL := s.baseURL + "/" + url.PathEscape(shimCacheR2Key(version, key))
	if u, m, ok, err := tryFetch(exactURL, key); err != nil || ok {
		return u, m, ok, err
	}
	for _, rk := range restoreKeys {
		rk = strings.TrimSpace(rk)
		if rk == "" {
			continue
		}
		prefixURL := s.baseURL + "?prefix=" + url.QueryEscape(shimCacheR2Key(version, rk))
		if u, m, ok, err := tryFetch(prefixURL, rk); err != nil || ok {
			return u, m, ok, err
		}
	}
	return "", "", false, nil
}

func (s *actionsCacheShim) handleBlobDownload(w http.ResponseWriter, r *http.Request, blobID string) {
	s.mu.Lock()
	blobPath, ok := s.blobs[blobID]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, blobPath)
}

func (s *actionsCacheShim) handleV2GetDownloadURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key         string   `json:"key"`
		RestoreKeys []string `json:"restore_keys"`
		Version     string   `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	blobURL, matched, found, err := s.lookupRemote(r.Context(), req.Version, req.Key, req.RestoreKeys)
	if err != nil {
		s.logf("[hotbed/ci/cache] @actions/cache v2 lookup %q failed: %v\n", req.Key, err)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false})
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"signed_download_url": blobURL,
		"matched_key":         matched,
	})
}

func (s *actionsCacheShim) newUpload(key, version string) (*shimUpload, error) {
	id := s.nextID.Add(1)
	dir := filepath.Join(s.tmpRoot, fmt.Sprintf("up-%d", id))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	u := &shimUpload{
		id:            id,
		key:           key,
		version:       version,
		dir:           dir,
		assembledPath: filepath.Join(dir, "assembled.bin"),
		blocks:        make(map[string]string),
	}
	s.mu.Lock()
	s.uploads[id] = u
	s.mu.Unlock()
	return u, nil
}

func (s *actionsCacheShim) handleV2CreateEntry(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key     string `json:"key"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Key == "" {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	u, err := s.newUpload(req.Key, req.Version)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"signed_upload_url": fmt.Sprintf("%s/upload/%d", s.listenURL, u.id),
	})
}

func (s *actionsCacheShim) handleBlobUpload(w http.ResponseWriter, r *http.Request, idStr string) {
	if r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid upload id", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	u, ok := s.uploads[id]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	comp := r.URL.Query().Get("comp")
	w.Header().Set("x-ms-request-id", fmt.Sprintf("hotbed-%d", id))
	switch comp {
	case "block":
		blockID := r.URL.Query().Get("blockid")
		if blockID == "" {
			http.Error(w, "missing blockid", http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256([]byte(blockID))
		blockPath := filepath.Join(u.dir, "blk-"+hex.EncodeToString(sum[:8]))
		f, err := os.Create(blockPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := io.Copy(f, r.Body); err != nil {
			_ = f.Close()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := f.Close(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Lock()
		u.blocks[blockID] = blockPath
		s.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case "blocklist":
		var bl struct {
			XMLName xml.Name `xml:"BlockList"`
			Items   []struct {
				XMLName xml.Name
				ID      string `xml:",chardata"`
			} `xml:",any"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&bl); err != nil {
			http.Error(w, "invalid BlockList XML: "+err.Error(), http.StatusBadRequest)
			return
		}
		out, err := os.Create(u.assembledPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Lock()
		blocks := make(map[string]string, len(u.blocks))
		for k, v := range u.blocks {
			blocks[k] = v
		}
		s.mu.Unlock()
		for _, item := range bl.Items {
			bp, ok := blocks[strings.TrimSpace(item.ID)]
			if !ok {
				_ = out.Close()
				http.Error(w, "unknown blockid", http.StatusBadRequest)
				return
			}
			in, err := os.Open(bp)
			if err != nil {
				_ = out.Close()
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, err = io.Copy(out, in)
			_ = in.Close()
			if err != nil {
				_ = out.Close()
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if err := out.Close(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf(`"hotbed-%d"`, id))
		w.WriteHeader(http.StatusCreated)
	default:
		// Single-shot BlockBlob PUT.
		out, err := os.Create(u.assembledPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := io.Copy(out, r.Body); err != nil {
			_ = out.Close()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := out.Close(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf(`"hotbed-%d"`, id))
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *actionsCacheShim) finalizeUpload(ctx context.Context, u *shimUpload) (bool, error) {
	defer func() {
		s.mu.Lock()
		delete(s.uploads, u.id)
		s.mu.Unlock()
		_ = os.RemoveAll(u.dir)
	}()
	f, err := os.Open(u.assembledPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	_, already, err := uploadRemoteCacheFile(
		ctx,
		s.baseURL,
		s.remoteTok,
		u.key,
		shimCacheR2Key(u.version, u.key),
		f,
		fi.Size(),
		ciArtifactSinglePutMax,
		ciArtifactMultipartPart,
	)
	if err != nil {
		return false, err
	}
	return already, nil
}

func (s *actionsCacheShim) handleV2FinalizeUpload(w http.ResponseWriter, r *http.Request) {
	// Protobuf JSON can send size_bytes as a decimal string. finalizeUpload
	// measures the assembled file itself, so only decode the cache identity.
	var req struct {
		Key     string `json:"key"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	var match *shimUpload
	for _, u := range s.uploads {
		if u.key == req.Key && u.version == req.Version {
			match = u
			break
		}
	}
	s.mu.Unlock()
	if match == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false})
		return
	}
	if _, err := s.finalizeUpload(r.Context(), match); err != nil {
		if errors.Is(err, errCacheReadOnly) {
			s.logf("[hotbed/ci/cache] @actions/cache v2 save %q skipped (read-only cache scope)\n", req.Key)
		} else {
			s.logf("[hotbed/ci/cache] @actions/cache v2 save %q failed: %v\n", req.Key, err)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"entry_id": strconv.FormatInt(match.id, 10),
	})
}

func (s *actionsCacheShim) handleV1GetCache(w http.ResponseWriter, r *http.Request) {
	keysCSV := r.URL.Query().Get("keys")
	version := r.URL.Query().Get("version")
	var keys []string
	for _, k := range strings.Split(keysCSV, ",") {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	blobURL, matched, found, err := s.lookupRemote(r.Context(), version, keys[0], keys[1:])
	if err != nil {
		s.logf("[hotbed/ci/cache] @actions/cache v1 lookup %q failed: %v\n", keys[0], err)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cacheKey":        matched,
		"scope":           "hotbed",
		"archiveLocation": blobURL,
	})
}

func (s *actionsCacheShim) handleV1ReserveCache(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key     string `json:"key"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Key == "" {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	u, err := s.newUpload(req.Key, req.Version)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"cacheId": u.id})
}

func (s *actionsCacheShim) handleV1UploadChunk(w http.ResponseWriter, r *http.Request, id int64) {
	s.mu.Lock()
	u, ok := s.uploads[id]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	var start int64
	if cr := strings.TrimSpace(r.Header.Get("Content-Range")); cr != "" {
		// Format: "bytes <start>-<end>/*"
		cr = strings.TrimPrefix(cr, "bytes ")
		if dash := strings.IndexByte(cr, '-'); dash > 0 {
			if n, err := strconv.ParseInt(cr[:dash], 10, 64); err == nil && n >= 0 {
				start = n
			}
		}
	}
	f, err := os.OpenFile(u.assembledPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := io.Copy(f, r.Body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *actionsCacheShim) handleV1CommitCache(w http.ResponseWriter, r *http.Request, id int64) {
	s.mu.Lock()
	u, ok := s.uploads[id]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if _, err := s.finalizeUpload(r.Context(), u); err != nil {
		if errors.Is(err, errCacheReadOnly) {
			s.logf("[hotbed/ci/cache] @actions/cache v1 save %q skipped (read-only cache scope)\n", u.key)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.logf("[hotbed/ci/cache] @actions/cache v1 save %q failed: %v\n", u.key, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
