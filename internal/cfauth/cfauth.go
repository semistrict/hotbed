// Package cfauth delegates a worker's Cloudflare API access to the controller:
// each guest VM exposes a loopback HTTP endpoint (127.0.0.1:8981) bridged over
// virtio-vsock to this host-side Unix socket server, which streams requests to
// the controller's /cf-api/ endpoint where the real Cloudflare API or OAuth
// token is injected. No long-lived Cloudflare tokens ever enter the VM.
package cfauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	// DefaultGuestAddr is the guest loopback TCP address where hotbed-guestd
	// exposes the bridged Cloudflare v4 API proxy.
	DefaultGuestAddr = "127.0.0.1:8981"

	// DefaultGuestAPIBaseURL is the CLOUDFLARE_API_BASE_URL injected into
	// workspaces when a Cloudflare credential is configured on the controller.
	DefaultGuestAPIBaseURL = "http://" + DefaultGuestAddr + "/client/v4"

	// ProxyTokenPlaceholder is the dummy CLOUDFLARE_API_TOKEN injected into
	// workspaces so `cf` and `wrangler` operate in non-interactive API-token
	// mode while the controller injects the real token upstream.
	ProxyTokenPlaceholder = "hotbed-proxied"

	// maxUnixSocketPath stays below macOS's 104-byte and Linux's 108-byte
	// sockaddr_un.sun_path limit.
	maxUnixSocketPath = 95
)

var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailers":            {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

// Client is the narrow controller RPC interface used to refresh Cloudflare
// credential metadata on demand. hotbedv1connect.CloudflareAuthServiceClient
// satisfies it directly.
type Client interface {
	ListCloudflareCredentials(ctx context.Context, req *pb.ListCloudflareCredentialsRequest) (*pb.ListCloudflareCredentialsResponse, error)
}

// Config configures a worker-side Cloudflare API proxy server.
type Config struct {
	StateDir          string
	ControllerBaseURL string       // e.g. https://hotbed.semistrict.com (no trailing slash)
	HTTPClient        *http.Client // authenticated client carrying worker Bearer token + node headers
	Cred              *syscall.Credential
	Client            Client // optional RPC client for initial / on-demand status refresh
}

// Server listens on a host Unix socket bridged into workspace VMs over vsock
// port 5005, streaming Cloudflare v4 API requests to the controller's /cf-api/
// proxy route with worker authentication.
type Server struct {
	dir        string
	tempDir    bool
	sockPath   string
	ctrlBase   string
	httpClient *http.Client
	rpcClient  Client
	listener   net.Listener
	srv        *http.Server

	mu         sync.RWMutex
	status     *pb.CloudflareAuthStatus
	lastSynced time.Time
	// updates counts the statuses set, so that a refresh can tell one set
	// while it was asking the controller, which is newer than its answer.
	updates uint64
}

// Start creates and starts the worker-side Cloudflare API proxy Unix socket.
func Start(cfg Config) (*Server, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.ControllerBaseURL), "/")
	if base == "" {
		return nil, errors.New("cfauth: ControllerBaseURL is required")
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("cfauth: invalid ControllerBaseURL %q: %w", base, err)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}

	dir := filepath.Join(cfg.StateDir, "cf-auth")
	tempDir := false
	sockPath := filepath.Join(dir, "cf-api.sock")
	if len(sockPath) > maxUnixSocketPath {
		tmp, err := os.MkdirTemp("/tmp", "hb-cf-")
		if err != nil {
			return nil, fmt.Errorf("create cf-auth socket dir: %w", err)
		}
		dir = tmp
		tempDir = true
		sockPath = filepath.Join(dir, "cf-api.sock")
	} else {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create cf-auth dir %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			return nil, fmt.Errorf("chmod cf-auth dir %s: %w", dir, err)
		}
	}

	cleanupDir := func() {
		if tempDir {
			_ = os.RemoveAll(dir)
		}
	}

	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		cleanupDir()
		return nil, fmt.Errorf("listen on cf-auth socket %s: %w", sockPath, err)
	}
	if cfg.Cred != nil && os.Geteuid() == 0 {
		if err := os.Chown(sockPath, int(cfg.Cred.Uid), int(cfg.Cred.Gid)); err != nil {
			_ = ln.Close()
			cleanupDir()
			return nil, fmt.Errorf("chown cf-auth socket %s: %w", sockPath, err)
		}
		if err := os.Chmod(sockPath, 0o660); err != nil {
			_ = ln.Close()
			cleanupDir()
			return nil, fmt.Errorf("chmod cf-auth socket %s: %w", sockPath, err)
		}
	} else {
		if err := os.Chmod(sockPath, 0o600); err != nil {
			_ = ln.Close()
			cleanupDir()
			return nil, fmt.Errorf("chmod cf-auth socket %s: %w", sockPath, err)
		}
	}

	s := &Server{
		dir:        dir,
		tempDir:    tempDir,
		sockPath:   sockPath,
		ctrlBase:   base,
		httpClient: hc,
		rpcClient:  cfg.Client,
		listener:   ln,
	}
	s.srv = &http.Server{
		Handler:           http.HandlerFunc(s.handleProxy),
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			slog.Warn("cf-auth socket server stopped", "err", err)
		}
	}()

	if s.rpcClient != nil {
		go func() {
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// Only a first status: any set since Start is newer.
			s.refresh(rctx, 0)
		}()
	}

	return s, nil
}

// Close shuts down the Unix socket server and cleans up socket files.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := s.srv.Shutdown(ctx)
	_ = os.Remove(s.sockPath)
	if s.tempDir {
		_ = os.RemoveAll(s.dir)
	}
	return err
}

// SockPath returns the host Unix socket path for vsock port 5005 bridging.
func (s *Server) SockPath() string {
	if s == nil {
		return ""
	}
	return s.sockPath
}

// SetStatus updates the cached Cloudflare credential status (typically from
// HeartbeatResponse.cloudflare_auth).
func (s *Server) SetStatus(st *pb.CloudflareAuthStatus) {
	if s == nil || st == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setStatusLocked(st)
}

func (s *Server) setStatusLocked(st *pb.CloudflareAuthStatus) {
	s.status = &pb.CloudflareAuthStatus{
		Configured:  st.GetConfigured(),
		Credential:  st.GetCredential(),
		AccountId:   st.GetAccountId(),
		AccountName: st.GetAccountName(),
	}
	s.lastSynced = time.Now()
	s.updates++
}

// Refresh fetches the current Cloudflare credential summary from the
// controller. Transient failures leave the last known status untouched, and
// so does an answer overtaken by a heartbeat's status.
func (s *Server) Refresh(ctx context.Context) {
	if s == nil || s.rpcClient == nil {
		return
	}
	s.mu.RLock()
	seen := s.updates
	s.mu.RUnlock()
	s.refresh(ctx, seen)
}

// refresh sets the controller's answer unless a status was set after the
// first seen ones.
func (s *Server) refresh(ctx context.Context, seen uint64) {
	resp, err := s.rpcClient.ListCloudflareCredentials(ctx, &pb.ListCloudflareCredentialsRequest{})
	if err != nil {
		return
	}
	st := statusOf(resp.GetCredentials())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updates == seen {
		s.setStatusLocked(st)
	}
}

// statusOf summarizes the controller's credentials: the one named cloudflare,
// else the first, is used.
func statusOf(creds []*pb.CloudflareCredential) *pb.CloudflareAuthStatus {
	if len(creds) == 0 {
		return &pb.CloudflareAuthStatus{Configured: false}
	}
	chosen := creds[0]
	for _, c := range creds {
		if c.GetName() == "cloudflare" {
			chosen = c
			break
		}
	}
	return &pb.CloudflareAuthStatus{
		Configured:  true,
		Credential:  chosen.GetName(),
		AccountId:   chosen.GetAccountId(),
		AccountName: chosen.GetAccountName(),
	}
}

// RefreshIfStale refreshes credential status from the controller when no update
// has arrived within maxAge (e.g. immediately after `hotbed auth cf set`).
func (s *Server) RefreshIfStale(ctx context.Context, maxAge time.Duration) {
	if s == nil || s.rpcClient == nil {
		return
	}
	s.mu.RLock()
	fresh := !s.lastSynced.IsZero() && time.Since(s.lastSynced) < maxAge
	s.mu.RUnlock()
	if fresh {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	s.Refresh(rctx)
}

// WorkspaceEnv returns the Cloudflare proxy environment variables to inject
// into a guest command or shell. Returns nil if no Cloudflare credential is
// configured on the controller, or if existingEnv already explicitly supplies
// CLOUDFLARE_API_TOKEN / CF_API_TOKEN / CLOUDFLARE_API_BASE_URL / CF_API_BASE_URL.
func (s *Server) WorkspaceEnv(existingEnv []string) []string {
	if s == nil {
		return nil
	}
	if hasAnyEnv(existingEnv, "CLOUDFLARE_API_TOKEN", "CF_API_TOKEN", "CLOUDFLARE_API_BASE_URL", "CF_API_BASE_URL") {
		return nil
	}
	s.mu.RLock()
	st := s.status
	s.mu.RUnlock()
	if st == nil || !st.GetConfigured() {
		return nil
	}
	env := []string{
		"CLOUDFLARE_API_BASE_URL=" + DefaultGuestAPIBaseURL,
		"CLOUDFLARE_API_TOKEN=" + ProxyTokenPlaceholder,
	}
	if acc := strings.TrimSpace(st.GetAccountId()); acc != "" && !hasAnyEnv(existingEnv, "CLOUDFLARE_ACCOUNT_ID", "CF_ACCOUNT_ID") {
		env = append(env, "CLOUDFLARE_ACCOUNT_ID="+acc)
	}
	return env
}

func hasAnyEnv(env []string, keys ...string) bool {
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		for _, want := range keys {
			if k == want {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	subpath := r.URL.Path
	if rest, ok := strings.CutPrefix(subpath, "/client/v4"); ok {
		subpath = rest
	}
	if !strings.HasPrefix(subpath, "/") || strings.HasPrefix(subpath, "//") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":400,"message":"hotbed-cf-auth: invalid request path"}],"messages":[],"result":null}`)
		return
	}

	target := s.ctrlBase + "/cf-api" + subpath
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}

	var body io.Reader
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		body = r.Body
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"success":false,"errors":[{"code":400,"message":"hotbed-cf-auth: build upstream request: %s"}],"messages":[],"result":null}`, jsonEscape(err.Error()))
		return
	}
	if r.ContentLength > 0 {
		upReq.ContentLength = r.ContentLength
	}
	for k, vals := range r.Header {
		low := strings.ToLower(k)
		if _, hop := hopByHopHeaders[low]; hop {
			continue
		}
		if low == "host" || low == "authorization" || low == "cookie" {
			continue
		}
		for _, v := range vals {
			upReq.Header.Add(k, v)
		}
	}

	resp, err := s.httpClient.Do(upReq)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintf(w, `{"success":false,"errors":[{"code":502,"message":"hotbed-cf-auth: controller proxy failed: %s"}],"messages":[],"result":null}`, jsonEscape(err.Error()))
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		low := strings.ToLower(k)
		if _, hop := hopByHopHeaders[low]; hop {
			continue
		}
		if low == "set-cookie" || low == "authorization" {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}

func jsonEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`)
	return r.Replace(s)
}
