// Package reapi implements Hotbed's native Remote Execution API v2 (REAPI v2)
// frontend, two-tier (local NVMe L1 + Cloudflare R2 L2) Content-Addressable
// Storage and Action Cache, and hermetic sandboxed action executor.
package reapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/cladefsconf"
)

const (
	// DefaultR2Prefix is the key prefix under the shared cladefs R2 bucket
	// holding REAPI v2 CAS and Action Cache objects. Leading underscore and
	// letter 'i' cannot match Crockford base32 CladeFS tenant IDs.
	DefaultR2Prefix = "_reapi/v2"

	// DefaultCacheTTLDays is the retention period for REAPI objects in R2.
	DefaultCacheTTLDays = 14

	// DefaultGuestAddr is the loopback gRPC address exposed inside guest VMs
	// by hotbed-guestd and bridged to the host worker over virtio-vsock.
	DefaultGuestAddr = "127.0.0.1:8980"

	// DefaultMaxLocalCacheBytes is the default per-worker NVMe L1 CAS quota.
	DefaultMaxLocalCacheBytes uint64 = 20 << 30 // 20 GiB

	// DefaultMaxActionTimeout is the upper bound on a single REAPI action.
	DefaultMaxActionTimeout = 15 * time.Minute
)

// ErrNotFound indicates a missing object in the backing object store.
var ErrNotFound = errors.New("reapi: object not found")

// ObjectStore is the minimal remote blob store interface used by CAS and AC
// (implemented by R2Client in production and in-memory stores in tests).
type ObjectStore interface {
	Head(ctx context.Context, key string) (size int64, ok bool, err error)
	Get(ctx context.Context, key string) (io.ReadCloser, int64, error)
	Put(ctx context.Context, key string, body io.ReadSeeker, size int64) error
	Delete(ctx context.Context, key string) error
}

// R2Config configures an S3-compatible Cloudflare R2 client.
type R2Config struct {
	Endpoint        string
	Bucket          string
	Prefix          string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Region          string
	HTTPClient      *http.Client
}

// ParseBucketSpec splits CLADEFSD_BUCKET forms such as "hotbed-cladefs",
// "s3://hotbed-cladefs", or "s3://hotbed-cladefs/sub/prefix" into bucket and
// optional base prefix.
func ParseBucketSpec(raw string) (bucket, basePrefix string) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "s3://")
	s = strings.TrimPrefix(s, "/")
	if s == "" {
		return "", ""
	}
	b, rest, ok := strings.Cut(s, "/")
	if !ok {
		return b, ""
	}
	return b, strings.Trim(rest, "/")
}

// R2ConfigFromCladefsEnv builds an R2Config from a worker's cladefsd.env
// contents plus optional overrides from WorkerREAPIConfig.
func R2ConfigFromCladefsEnv(envText, bucketOverride, endpointOverride, prefixOverride string) (R2Config, error) {
	env, err := cladefsconf.ParseEnv(envText)
	if err != nil {
		return R2Config{}, fmt.Errorf("parse cladefs env for REAPI R2 config: %w", err)
	}
	rawBucket := strings.TrimSpace(bucketOverride)
	if rawBucket == "" {
		rawBucket = env.Get("CLADEFSD_BUCKET")
	}
	bucket, basePrefix := ParseBucketSpec(rawBucket)
	if bucket == "" {
		return R2Config{}, errors.New("REAPI R2 bucket is unset (CLADEFSD_BUCKET missing)")
	}
	endpoint := strings.TrimSpace(endpointOverride)
	if endpoint == "" {
		endpoint = strings.TrimSpace(env.Get("AWS_ENDPOINT"))
	}
	if endpoint == "" {
		endpoint = strings.TrimSpace(env.Get("AWS_ENDPOINT_URL"))
	}
	if endpoint == "" {
		return R2Config{}, errors.New("REAPI R2 endpoint is unset (AWS_ENDPOINT missing)")
	}
	ak := strings.TrimSpace(env.Get("AWS_ACCESS_KEY_ID"))
	sk := strings.TrimSpace(env.Get("AWS_SECRET_ACCESS_KEY"))
	if ak == "" || sk == "" {
		return R2Config{}, errors.New("REAPI R2 credentials are unset (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY missing)")
	}
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if region == "" {
		region = strings.TrimSpace(env.Get("AWS_DEFAULT_REGION"))
	}
	if region == "" {
		region = "auto"
	}
	prefix := strings.Trim(strings.TrimSpace(prefixOverride), "/")
	if prefix == "" {
		prefix = DefaultR2Prefix
	}
	if basePrefix != "" {
		prefix = basePrefix + "/" + prefix
	}
	return R2Config{
		Endpoint:        strings.TrimRight(endpoint, "/"),
		Bucket:          bucket,
		Prefix:          prefix,
		AccessKeyID:     ak,
		SecretAccessKey: sk,
		SessionToken:    strings.TrimSpace(env.Get("AWS_SESSION_TOKEN")),
		Region:          region,
	}, nil
}

// R2Client is a lightweight, high-concurrency S3 SigV4 HTTP client targeting
// Cloudflare R2 (or any path-style S3-compatible endpoint).
type R2Client struct {
	endpoint        *url.URL
	bucket          string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	region          string
	httpClient      *http.Client
	now             func() time.Time
}

// NewR2Client validates cfg and returns an R2Client.
func NewR2Client(cfg R2Config) (*R2Client, error) {
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return nil, errors.New("reapi r2: endpoint is required")
	}
	if strings.TrimSpace(cfg.Bucket) == "" {
		return nil, errors.New("reapi r2: bucket is required")
	}
	if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return nil, errors.New("reapi r2: access key and secret key are required")
	}
	u, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil {
		return nil, fmt.Errorf("reapi r2: parse endpoint %q: %w", cfg.Endpoint, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("reapi r2: unsupported endpoint scheme %q", u.Scheme)
	}
	region := cfg.Region
	if region == "" {
		region = "auto"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = 512
		tr.MaxIdleConnsPerHost = 256
		tr.IdleConnTimeout = 90 * time.Second
		tr.ForceAttemptHTTP2 = true
		hc = &http.Client{Transport: tr}
	}
	return &R2Client{
		endpoint:        u,
		bucket:          strings.Trim(cfg.Bucket, "/"),
		accessKeyID:     cfg.AccessKeyID,
		secretAccessKey: cfg.SecretAccessKey,
		sessionToken:    cfg.SessionToken,
		region:          region,
		httpClient:      hc,
		now:             time.Now,
	}, nil
}

func (c *R2Client) objectURL(key string) (rawURL, canonicalURI string) {
	cleanKey := strings.TrimPrefix(key, "/")
	basePath := strings.TrimRight(c.endpoint.Path, "/")
	segments := []string{c.bucket}
	if cleanKey != "" {
		segments = append(segments, strings.Split(cleanKey, "/")...)
	}
	escaped := make([]string, len(segments))
	for i, seg := range segments {
		escaped[i] = awsURIEncodeSegment(seg)
	}
	canonicalURI = path.Join("/", basePath)
	if canonicalURI == "/" {
		canonicalURI = "/" + strings.Join(escaped, "/")
	} else {
		canonicalURI = canonicalURI + "/" + strings.Join(escaped, "/")
	}
	u := *c.endpoint
	u.Path = ""
	u.RawPath = ""
	return u.String() + canonicalURI, canonicalURI
}

func (c *R2Client) doWithRetry(ctx context.Context, build func() (*http.Request, error)) (*http.Response, error) {
	const maxAttempts = 4
	backoff := 100 * time.Millisecond
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient.Do(req)
		if err == nil && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return resp, nil
		}
		if err != nil {
			lastErr = err
		} else {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("r2 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		if attempt == maxAttempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
			backoff *= 2
		}
	}
	return nil, lastErr
}

// Head checks whether key exists in R2 and returns its size.
func (c *R2Client) Head(ctx context.Context, key string) (int64, bool, error) {
	rawURL, canonicalURI := c.objectURL(key)
	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
		if err != nil {
			return nil, err
		}
		c.signRequest(req, canonicalURI, emptySHA256Hex)
		return req, nil
	})
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return 0, false, fmt.Errorf("r2 HEAD %s: HTTP %d", key, resp.StatusCode)
	}
	return resp.ContentLength, true, nil
}

// Get fetches key from R2 as a streaming ReadCloser. Returns ErrNotFound on 404.
func (c *R2Client) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	rawURL, canonicalURI := c.objectURL(key)
	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		c.signRequest(req, canonicalURI, emptySHA256Hex)
		return req, nil
	})
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, 0, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, 0, fmt.Errorf("r2 GET %s: HTTP %d: %s", key, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return resp.Body, resp.ContentLength, nil
}

// Put uploads body (of exact length size) to key in R2.
func (c *R2Client) Put(ctx context.Context, key string, body io.ReadSeeker, size int64) error {
	rawURL, canonicalURI := c.objectURL(key)
	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		if body != nil {
			if _, err := body.Seek(0, io.SeekStart); err != nil {
				return nil, fmt.Errorf("rewind body for r2 PUT %s: %w", key, err)
			}
		}
		var r io.Reader = http.NoBody
		payloadHash := emptySHA256Hex
		if size > 0 && body != nil {
			r = io.NopCloser(body)
			payloadHash = "UNSIGNED-PAYLOAD"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, r)
		if err != nil {
			return nil, err
		}
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
		if size > 0 {
			req.Header.Set("Content-Length", strconv.FormatInt(size, 10))
		}
		c.signRequest(req, canonicalURI, payloadHash)
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("r2 PUT %s: HTTP %d: %s", key, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// Delete removes key from R2 (404 is treated as success).
func (c *R2Client) Delete(ctx context.Context, key string) error {
	rawURL, canonicalURI := c.objectURL(key)
	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, rawURL, nil)
		if err != nil {
			return nil, err
		}
		c.signRequest(req, canonicalURI, emptySHA256Hex)
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("r2 DELETE %s: HTTP %d: %s", key, resp.StatusCode, strings.TrimSpace(string(b)))
}

const emptySHA256Hex = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func (c *R2Client) signRequest(req *http.Request, canonicalURI, payloadHash string) {
	now := c.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	host := req.URL.Host
	req.Host = host
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if c.sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", c.sessionToken)
	}

	headersToSign := map[string]string{
		"host":                 host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if c.sessionToken != "" {
		headersToSign["x-amz-security-token"] = c.sessionToken
	}
	keys := make([]string, 0, len(headersToSign))
	for k := range headersToSign {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canonHeaders strings.Builder
	for _, k := range keys {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(strings.TrimSpace(headersToSign[k]))
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	canonicalQuery := canonicalQueryString(req.URL.Query())
	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	sum := sha256.Sum256([]byte(canonicalReq))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, c.region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(sum[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+c.secretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	auth := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKeyID, scope, signedHeaders, signature)
	req.Header.Set("Authorization", auth)
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func awsURIEncodeSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.' || ch == '~' {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func canonicalQueryString(vals url.Values) string {
	if len(vals) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	var pairs []kv
	for k, vs := range vals {
		ek := awsURIEncodeSegment(k)
		for _, v := range vs {
			pairs = append(pairs, kv{ek, awsURIEncodeSegment(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b bytes.Buffer
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}
