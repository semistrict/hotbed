// Package cmdprogress serves a zero-credential local loopback HTTP endpoint so
// any running hotbed command can report live status text and completion
// percentage (0–100) via curl.
//
// Each command receives a unique per-command URL token in HOTBED_PROGRESS_URL
// so concurrent commands never collide and no cluster credentials enter the VM:
//   - VM runtime: hotbed-guestd listens on 127.0.0.1:8982 and bridges over
//     virtio-vsock port 5006 to this server's host Unix socket.
//   - Non-VM host/cladefs runtime: commands reach this server directly over its
//     ephemeral host loopback TCP listener (127.0.0.1:<port>).
package cmdprogress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	// EnvVar is the environment variable injected into every command with its
	// scoped progress endpoint URL.
	EnvVar = "HOTBED_PROGRESS_URL"

	// DefaultGuestAddr is the guest loopback TCP address where hotbed-guestd
	// bridges vsock port 5006 to this host server.
	DefaultGuestAddr = "127.0.0.1:8982"

	// MaxStatusRunes caps normalized status text length.
	MaxStatusRunes = 256

	pathPrefix        = "/v1/progress/"
	maxBodyBytes      = 8192
	maxUnixSocketPath = 95
)

var (
	// ErrNotFound reports that no command exists for the token/ID.
	ErrNotFound = errors.New("command not found")
	// ErrNotLive reports that the command has already finished.
	ErrNotLive = errors.New("command is no longer live")
)

// Update describes a validated progress update (or clear on DELETE).
type Update struct {
	Clear         bool
	HasStatus     bool
	Status        string
	HasPercent    bool
	Percent       *float64
	HasDone       bool
	Done          *int64
	HasTotal      bool
	Total         *int64
	HasETASeconds bool
	ETASeconds    *int64
}

// Handler receives authenticated (token-resolved) progress reads and writes.
type Handler interface {
	GetProgress(cmdID string) (*pb.CommandProgress, bool, error)
	UpdateProgress(cmdID string, upd Update) (*pb.CommandProgress, error)
}

// Config configures a worker-side command progress HTTP server.
type Config struct {
	StateDir string
	Cred     *syscall.Credential
	Handler  Handler
}

// Server serves per-command progress updates over a host Unix socket (for VM
// vsock port 5006 bridging) and an ephemeral host loopback TCP port (for
// non-VM host/cladefs commands).
type Server struct {
	dir          string
	tempDir      bool
	sockPath     string
	loopbackAddr string
	unixLn       net.Listener
	tcpLn        net.Listener
	srv          *http.Server
	handler      Handler

	mu     sync.RWMutex
	tokens map[string]string                  // token -> commandID
	mounts map[string]map[string]http.Handler // token -> the first segment of a path under it -> what serves it

	closeOnce sync.Once
}

// NewToken returns a cryptographically random 128-bit hex token.
func NewToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("cmdprogress: crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b[:])
}

// Start creates and starts the command progress HTTP server.
func Start(cfg Config) (*Server, error) {
	if cfg.Handler == nil {
		return nil, errors.New("cmdprogress: Handler is required")
	}
	if cfg.StateDir == "" {
		return nil, errors.New("cmdprogress: StateDir is required")
	}

	dir := filepath.Join(cfg.StateDir, "cmd-progress")
	tempDir := false
	sockPath := filepath.Join(dir, "progress.sock")
	if len(sockPath) > maxUnixSocketPath {
		tmp, err := os.MkdirTemp("/tmp", "hb-prog-")
		if err != nil {
			return nil, fmt.Errorf("create cmd-progress socket dir: %w", err)
		}
		dir = tmp
		tempDir = true
		sockPath = filepath.Join(dir, "progress.sock")
	} else {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create cmd-progress dir %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			return nil, fmt.Errorf("chmod cmd-progress dir %s: %w", dir, err)
		}
	}

	cleanupDir := func() {
		if tempDir {
			_ = os.RemoveAll(dir)
		}
	}

	_ = os.Remove(sockPath)
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		cleanupDir()
		return nil, fmt.Errorf("listen on cmd-progress socket %s: %w", sockPath, err)
	}
	if cfg.Cred != nil && os.Geteuid() == 0 {
		if err := os.Chown(sockPath, int(cfg.Cred.Uid), int(cfg.Cred.Gid)); err != nil {
			_ = unixLn.Close()
			cleanupDir()
			return nil, fmt.Errorf("chown cmd-progress socket %s: %w", sockPath, err)
		}
		if err := os.Chmod(sockPath, 0o660); err != nil {
			_ = unixLn.Close()
			cleanupDir()
			return nil, fmt.Errorf("chmod cmd-progress socket %s: %w", sockPath, err)
		}
	} else {
		if err := os.Chmod(sockPath, 0o600); err != nil {
			_ = unixLn.Close()
			cleanupDir()
			return nil, fmt.Errorf("chmod cmd-progress socket %s: %w", sockPath, err)
		}
	}

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = unixLn.Close()
		_ = os.Remove(sockPath)
		cleanupDir()
		return nil, fmt.Errorf("listen on cmd-progress loopback TCP: %w", err)
	}

	s := &Server{
		dir:          dir,
		tempDir:      tempDir,
		sockPath:     sockPath,
		loopbackAddr: tcpLn.Addr().String(),
		unixLn:       unixLn,
		tcpLn:        tcpLn,
		handler:      cfg.Handler,
		tokens:       make(map[string]string),
		mounts:       make(map[string]map[string]http.Handler),
	}
	s.srv = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() { _ = s.srv.Serve(unixLn) }()
	go func() { _ = s.srv.Serve(tcpLn) }()
	return s, nil
}

// SockPath returns the host Unix socket path for vsock port 5006 bridging.
func (s *Server) SockPath() string {
	if s == nil {
		return ""
	}
	return s.sockPath
}

// LoopbackAddr returns the host loopback TCP address (127.0.0.1:<port>) for
// non-VM commands.
func (s *Server) LoopbackAddr() string {
	if s == nil {
		return ""
	}
	return s.loopbackAddr
}

// GuestURL returns the in-VM HOTBED_PROGRESS_URL for token.
func (s *Server) GuestURL(token string) string {
	if s == nil || token == "" {
		return ""
	}
	return "http://" + DefaultGuestAddr + pathPrefix + token
}

// HostURL returns the host-loopback HOTBED_PROGRESS_URL for token (non-VM
// commands).
func (s *Server) HostURL(token string) string {
	if s == nil || token == "" || s.loopbackAddr == "" {
		return ""
	}
	return "http://" + s.loopbackAddr + pathPrefix + token
}

// Register binds a per-command URL token to cmdID.
func (s *Server) Register(token, cmdID string) {
	if s == nil || token == "" || cmdID == "" {
		return
	}
	s.mu.Lock()
	s.tokens[token] = cmdID
	s.mu.Unlock()
}

// Mount has h serve the paths under a registered command's own, at name:
// <its URL>/<name>/..., which h sees without what comes before the last /.
// The VM uses the same private vsock bridge and lifetime as progress
// reporting.
func (s *Server) Mount(token, name string, h http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tokens[token]; !ok {
		return
	}
	if s.mounts[token] == nil {
		s.mounts[token] = map[string]http.Handler{}
	}
	s.mounts[token][name] = h
}

// Unregister removes a per-command URL token.
func (s *Server) Unregister(token string) {
	if s == nil || token == "" {
		return
	}
	s.mu.Lock()
	delete(s.tokens, token)
	delete(s.mounts, token)
	s.mu.Unlock()
}

// Close shuts down both listeners and removes the Unix socket.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	var err error
	s.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err = s.srv.Shutdown(ctx)
		_ = s.unixLn.Close()
		_ = s.tcpLn.Close()
		if s.sockPath != "" {
			_ = os.Remove(s.sockPath)
		}
		if s.tempDir && s.dir != "" {
			_ = os.RemoveAll(s.dir)
		}
	})
	return err
}

type progressJSON struct {
	Status     string   `json:"status,omitempty"`
	Percent    *float64 `json:"percent,omitempty"`
	Done       *int64   `json:"done,omitempty"`
	Total      *int64   `json:"total,omitempty"`
	ETASeconds *int64   `json:"etaSeconds,omitempty"`
	UpdatedAt  int64    `json:"updatedAt,omitempty"`
}

type responseJSON struct {
	OK        bool          `json:"ok"`
	CommandID string        `json:"commandId,omitempty"`
	Progress  *progressJSON `json:"progress,omitempty"`
	Error     string        `json:"error,omitempty"`
}

func toProgressJSON(p *pb.CommandProgress) *progressJSON {
	if p == nil {
		return nil
	}
	return &progressJSON{
		Status:     p.Status,
		Percent:    p.Percent,
		Done:       p.Done,
		Total:      p.Total,
		ETASeconds: p.EtaSeconds,
		UpdatedAt:  p.UpdatedAt,
	}
}

func writeJSON(w http.ResponseWriter, code int, v responseJSON) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) lookupToken(token string) (string, bool) {
	s.mu.RLock()
	id, ok := s.tokens[token]
	s.mu.RUnlock()
	return id, ok
}

// ServeHTTP handles GET/POST/PUT/PATCH/DELETE on /v1/progress/<token>.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, pathPrefix) {
		writeJSON(w, http.StatusNotFound, responseJSON{OK: false, Error: "not found"})
		return
	}
	token := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, pathPrefix), "/")
	if tok, rest, ok := strings.Cut(token, "/"); ok {
		name, _, _ := strings.Cut(rest, "/")
		s.mu.RLock()
		h := s.mounts[tok][name]
		s.mu.RUnlock()
		if h == nil {
			writeJSON(w, http.StatusNotFound, responseJSON{OK: false, Error: "invalid progress path"})
			return
		}
		// Large transfers can exceed the small progress JSON deadline.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(2 * time.Minute))
		_ = rc.SetWriteDeadline(time.Now().Add(2 * time.Minute))
		http.StripPrefix(pathPrefix+tok+"/"+name, h).ServeHTTP(w, r)
		return
	}
	if token == "" {
		writeJSON(w, http.StatusNotFound, responseJSON{OK: false, Error: "invalid progress path"})
		return
	}
	cmdID, ok := s.lookupToken(token)
	if !ok {
		writeJSON(w, http.StatusNotFound, responseJSON{OK: false, Error: "unknown progress token"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		p, exists, err := s.handler.GetProgress(cmdID)
		if err != nil {
			writeHandlerErr(w, cmdID, err)
			return
		}
		if !exists {
			writeJSON(w, http.StatusNotFound, responseJSON{OK: false, Error: fmt.Sprintf("command %s not found", cmdID)})
			return
		}
		writeJSON(w, http.StatusOK, responseJSON{OK: true, CommandID: cmdID, Progress: toProgressJSON(p)})

	case http.MethodDelete:
		p, err := s.handler.UpdateProgress(cmdID, Update{Clear: true})
		if err != nil {
			writeHandlerErr(w, cmdID, err)
			return
		}
		writeJSON(w, http.StatusOK, responseJSON{OK: true, CommandID: cmdID, Progress: toProgressJSON(p)})

	case http.MethodPost, http.MethodPut, http.MethodPatch:
		upd, status, err := ParseRequest(r)
		if err != nil {
			writeJSON(w, status, responseJSON{OK: false, Error: err.Error()})
			return
		}
		p, err := s.handler.UpdateProgress(cmdID, upd)
		if err != nil {
			writeHandlerErr(w, cmdID, err)
			return
		}
		writeJSON(w, http.StatusOK, responseJSON{OK: true, CommandID: cmdID, Progress: toProgressJSON(p)})

	default:
		w.Header().Set("Allow", "GET, POST, PUT, PATCH, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, responseJSON{OK: false, Error: "method not allowed; use POST, PUT, PATCH, GET, or DELETE"})
	}
}

func writeHandlerErr(w http.ResponseWriter, cmdID string, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, responseJSON{OK: false, Error: fmt.Sprintf("command %s not found", cmdID)})
	case errors.Is(err, ErrNotLive):
		writeJSON(w, http.StatusConflict, responseJSON{OK: false, Error: fmt.Sprintf("command %s is no longer running", cmdID)})
	default:
		writeJSON(w, http.StatusInternalServerError, responseJSON{OK: false, Error: err.Error()})
	}
}

// ParseRequest parses a progress update from query parameters and/or request
// body (JSON, application/x-www-form-urlencoded, or text/plain).
//
// Because `curl -d '{"status":"...","percent":50}'` sends
// application/x-www-form-urlencoded by default unless -H Content-Type is
// passed, any body whose trimmed content starts with '{' is decoded as JSON.
func ParseRequest(r *http.Request) (Update, int, error) {
	var upd Update
	if q := r.URL.Query(); len(q) > 0 {
		if err := applyValues(&upd, q); err != nil {
			return Update{}, http.StatusBadRequest, err
		}
	}

	var body []byte
	if r.Body != nil {
		limited := io.LimitReader(r.Body, maxBodyBytes+1)
		var err error
		body, err = io.ReadAll(limited)
		if err != nil {
			return Update{}, http.StatusBadRequest, fmt.Errorf("read body: %w", err)
		}
		if len(body) > maxBodyBytes {
			return Update{}, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds %d bytes", maxBodyBytes)
		}
	}

	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" {
		ct := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
		switch {
		case ct == "application/json" || strings.HasPrefix(trimmed, "{"):
			if err := applyJSON(&upd, []byte(trimmed)); err != nil {
				return Update{}, http.StatusBadRequest, err
			}
		case ct == "text/plain":
			upd.HasStatus = true
			upd.Status = NormalizeStatus(trimmed)
		default:
			vals, err := url.ParseQuery(trimmed)
			if err != nil {
				return Update{}, http.StatusBadRequest, fmt.Errorf("parse form body: %w", err)
			}
			if err := applyValues(&upd, vals); err != nil {
				return Update{}, http.StatusBadRequest, err
			}
		}
	}

	if !upd.HasStatus && !upd.HasPercent && !upd.HasDone && !upd.HasTotal && !upd.HasETASeconds {
		return Update{}, http.StatusBadRequest, errors.New(`provide at least one field: status, percent, done/total, or eta_seconds (e.g. -d '{"status":"Building","percent":50}')`)
	}
	return upd, http.StatusOK, nil
}

func applyValues(upd *Update, vals url.Values) error {
	if vals.Has("status") {
		upd.HasStatus = true
		upd.Status = NormalizeStatus(vals.Get("status"))
	}
	if vals.Has("percent") {
		raw := strings.TrimSpace(vals.Get("percent"))
		upd.HasPercent = true
		if raw == "" || strings.EqualFold(raw, "null") {
			upd.Percent = nil
		} else {
			p, err := parsePercentString(raw)
			if err != nil {
				return err
			}
			upd.Percent = &p
		}
	}
	if vals.Has("done") {
		raw := strings.TrimSpace(vals.Get("done"))
		upd.HasDone = true
		if raw == "" || strings.EqualFold(raw, "null") {
			upd.Done = nil
		} else {
			n, err := parseNonNegInt64("done", raw)
			if err != nil {
				return err
			}
			upd.Done = &n
		}
	}
	if vals.Has("total") {
		raw := strings.TrimSpace(vals.Get("total"))
		upd.HasTotal = true
		if raw == "" || strings.EqualFold(raw, "null") {
			upd.Total = nil
		} else {
			n, err := parsePosInt64("total", raw)
			if err != nil {
				return err
			}
			upd.Total = &n
		}
	}
	for _, key := range []string{"eta_seconds", "etaSeconds"} {
		if vals.Has(key) {
			raw := strings.TrimSpace(vals.Get(key))
			upd.HasETASeconds = true
			if raw == "" || strings.EqualFold(raw, "null") {
				upd.ETASeconds = nil
			} else {
				n, err := parseNonNegInt64(key, raw)
				if err != nil {
					return err
				}
				upd.ETASeconds = &n
			}
		}
	}
	return nil
}

func applyJSON(upd *Update, raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if v, ok := fields["status"]; ok {
		upd.HasStatus = true
		if isJSONNull(v) {
			upd.Status = ""
		} else {
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				return fmt.Errorf("status must be a string: %w", err)
			}
			upd.Status = NormalizeStatus(s)
		}
	}
	if v, ok := fields["percent"]; ok {
		upd.HasPercent = true
		if isJSONNull(v) {
			upd.Percent = nil
		} else {
			p, err := parsePercentJSON(v)
			if err != nil {
				return err
			}
			upd.Percent = &p
		}
	}
	if v, ok := fields["done"]; ok {
		upd.HasDone = true
		if isJSONNull(v) {
			upd.Done = nil
		} else {
			n, err := parseInt64JSON("done", v, false)
			if err != nil {
				return err
			}
			upd.Done = &n
		}
	}
	if v, ok := fields["total"]; ok {
		upd.HasTotal = true
		if isJSONNull(v) {
			upd.Total = nil
		} else {
			n, err := parseInt64JSON("total", v, true)
			if err != nil {
				return err
			}
			upd.Total = &n
		}
	}
	for _, key := range []string{"eta_seconds", "etaSeconds"} {
		if v, ok := fields[key]; ok {
			upd.HasETASeconds = true
			if isJSONNull(v) {
				upd.ETASeconds = nil
			} else {
				n, err := parseInt64JSON(key, v, false)
				if err != nil {
					return err
				}
				upd.ETASeconds = &n
			}
		}
	}
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

func parsePercentString(raw string) (float64, error) {
	raw = strings.TrimSuffix(strings.TrimSpace(raw), "%")
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("invalid percent %q: must be a number between 0 and 100", raw)
	}
	return ClampPercent(v), nil
}

func parsePercentJSON(raw json.RawMessage) (float64, error) {
	var num float64
	if err := json.Unmarshal(raw, &num); err == nil {
		if math.IsNaN(num) || math.IsInf(num, 0) {
			return 0, errors.New("percent must be a finite number")
		}
		return ClampPercent(num), nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return parsePercentString(s)
	}
	return 0, errors.New("percent must be a number between 0 and 100")
}

func parseNonNegInt64(name, raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be an integer >= 0", name, raw)
	}
	return n, nil
}

func parsePosInt64(name, raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid %s %q: must be an integer > 0", name, raw)
	}
	return n, nil
}

func parseInt64JSON(name string, raw json.RawMessage, positive bool) (int64, error) {
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		if positive && n <= 0 {
			return 0, fmt.Errorf("%s must be > 0", name)
		}
		if !positive && n < 0 {
			return 0, fmt.Errorf("%s must be >= 0", name)
		}
		return n, nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
		n = int64(f)
		if positive && n <= 0 {
			return 0, fmt.Errorf("%s must be > 0", name)
		}
		if !positive && n < 0 {
			return 0, fmt.Errorf("%s must be >= 0", name)
		}
		return n, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if positive {
			return parsePosInt64(name, strings.TrimSpace(s))
		}
		return parseNonNegInt64(name, strings.TrimSpace(s))
	}
	if positive {
		return 0, fmt.Errorf("%s must be an integer > 0", name)
	}
	return 0, fmt.Errorf("%s must be an integer >= 0", name)
}

// ClampPercent clamps v to [0, 100] and rounds to 2 decimal places.
func ClampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*100) / 100
}

// NormalizeStatus strips control characters, collapses whitespace to single
// spaces, and caps length to MaxStatusRunes.
func NormalizeStatus(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.Join(strings.Fields(b.String()), " ")
	runes := []rune(clean)
	if len(runes) > MaxStatusRunes {
		return string(runes[:MaxStatusRunes])
	}
	return clean
}

// Apply merges upd onto prev (which is not mutated) at timestamp nowMs.
func Apply(prev *pb.CommandProgress, upd Update, nowMs int64) *pb.CommandProgress {
	if upd.Clear {
		return nil
	}
	next := &pb.CommandProgress{}
	if prev != nil {
		next.Status = prev.Status
		next.Percent = cloneFloat64(prev.Percent)
		next.Done = cloneInt64(prev.Done)
		next.Total = cloneInt64(prev.Total)
		next.EtaSeconds = cloneInt64(prev.EtaSeconds)
	}
	if upd.HasStatus {
		next.Status = NormalizeStatus(upd.Status)
	}
	if upd.HasDone {
		next.Done = cloneInt64(upd.Done)
	}
	if upd.HasTotal {
		next.Total = cloneInt64(upd.Total)
	}
	if upd.HasPercent {
		if upd.Percent != nil {
			p := ClampPercent(*upd.Percent)
			next.Percent = &p
		} else {
			next.Percent = nil
		}
		if !upd.HasDone && !upd.HasTotal {
			next.Done = nil
			next.Total = nil
		}
	} else if (upd.HasDone || upd.HasTotal) && next.Total != nil && *next.Total > 0 {
		var done int64
		if next.Done != nil {
			done = *next.Done
		}
		p := ClampPercent(100 * float64(done) / float64(*next.Total))
		next.Percent = &p
	}
	if upd.HasETASeconds {
		next.EtaSeconds = cloneInt64(upd.ETASeconds)
	}
	if next.Status == "" && next.Percent == nil && next.Done == nil && next.Total == nil && next.EtaSeconds == nil {
		return nil
	}
	next.UpdatedAt = nowMs
	return next
}

func cloneFloat64(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt64(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
