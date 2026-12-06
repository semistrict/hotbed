// Package cliauthtest fakes a controller's Bouncer sign-in routes for the
// CLI's tests: device login, session refresh, organization switches, sign-out
// and who-am-I, with Bouncer's rules for a session's refresh token: renewing
// a session spends it, and spending a session twice ends the whole sign-in
// (refresh token reuse).
package cliauthtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Org is an organization the fake user belongs to.
type Org struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type session struct {
	signIn    int // sessions of one sign-in share it; reuse ends them all
	org       string
	refreshAt time.Time
	spent     bool
}

// Controller is the fake. Its exported fields configure it; set them before use.
type Controller struct {
	// Sub, Username: the user every sign-in is.
	Sub, Username string
	Orgs          []Org
	// SessionTTL is how long a session is accepted before it must be renewed.
	SessionTTL time.Duration

	mu       sync.Mutex
	sessions map[string]*session
	ended    map[int]bool
	reused   bool
	seq      int
	pending  int // polls a device login answers "pending" before approving
	calls    []string
}

// New returns a fake controller for user sub (username) in orgs.
func New(sub, username string, orgs ...Org) *Controller {
	return &Controller{Sub: sub, Username: username, Orgs: orgs, SessionTTL: 5 * time.Minute}
}

// Calls returns the requests the fake answered, as "METHOD /path".
func (c *Controller) Calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

// Count returns how many requests the fake answered for "METHOD /path".
func (c *Controller) Count(call string) int {
	n := 0
	for _, got := range c.Calls() {
		if got == call {
			n++
		}
	}
	return n
}

// Issue mints a session for a sign-in of its own in org, accepted until refreshAt.
func (c *Controller) Issue(org string, refreshAt time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	return c.mint(c.seq, org, refreshAt)
}

// EndSignIns ends every sign-in, as Bouncer revoking the user does.
func (c *Controller) EndSignIns() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.sessions {
		c.endedSignIns()[s.signIn] = true
	}
}

// Reused reports whether a spent session was spent again, ending its sign-in.
func (c *Controller) Reused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reused
}

func (c *Controller) endedSignIns() map[int]bool {
	if c.ended == nil {
		c.ended = map[int]bool{}
	}
	return c.ended
}

func (c *Controller) mint(signIn int, org string, refreshAt time.Time) string {
	if c.sessions == nil {
		c.sessions = map[string]*session{}
	}
	token := fmt.Sprintf("bws1.%d.%d", signIn, len(c.sessions)+1)
	c.sessions[token] = &session{signIn: signIn, org: org, refreshAt: refreshAt}
	return token
}

func (c *Controller) orgNamed(id string) (Org, bool) {
	for _, o := range c.Orgs {
		if o.ID == id {
			return o, true
		}
	}
	return Org{}, false
}

func (c *Controller) user(org string) map[string]any {
	u := map[string]any{"sub": c.Sub, "username": c.Username, "role": "member"}
	if o, ok := c.orgNamed(org); ok {
		u["orgId"], u["orgName"], u["role"] = o.ID, o.Name, o.Role
	}
	return u
}

func (c *Controller) sessionBody(token string) map[string]any {
	s := c.sessions[token]
	return map[string]any{"user": c.user(s.org), "session": token, "refresh_at": s.refreshAt.Unix()}
}

// bearer returns the request's session, if it is one the controller accepts now.
func (c *Controller) bearer(r *http.Request) (string, *session) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s := c.sessions[token]
	if s == nil || c.endedSignIns()[s.signIn] {
		return "", nil
	}
	return token, s
}

// spend renews the session token (into org): spending one twice ends its sign-in.
func (c *Controller) spend(token string, s *session, org string) (string, bool) {
	if s.spent {
		c.reused = true
		c.endedSignIns()[s.signIn] = true
		return "", false
	}
	s.spent = true
	return c.mint(s.signIn, org, time.Now().Add(c.SessionTTL)), true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (c *Controller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, r.Method+" "+r.URL.Path)
	// The request's string fields (others, such as a list of domains, are only checked present).
	var raw map[string]any
	_ = json.NewDecoder(r.Body).Decode(&raw)
	body := map[string]string{}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			body[k] = s
		}
	}

	switch r.Method + " " + r.URL.Path {
	case "POST /auth/device/start":
		c.pending = 1
		writeJSON(w, 200, map[string]any{
			"user_code":                 "WXYZ-1234",
			"verification_uri":          "https://bouncer.example/device",
			"verification_uri_complete": "https://bouncer.example/device?user_code=WXYZ-1234",
			"expires_in":                300,
			"interval":                  1,
			"device_token":              "bdt.fake",
		})
		return
	case "POST /auth/device/poll":
		if body["device_token"] != "bdt.fake" || body["mode"] != "token" {
			writeJSON(w, 400, map[string]any{"status": "error", "error": "invalid_request"})
			return
		}
		if c.pending > 0 {
			c.pending--
			writeJSON(w, 200, map[string]any{"status": "pending", "interval": 1, "slow_down": false})
			return
		}
		c.seq++
		org := ""
		if len(c.Orgs) > 0 {
			org = c.Orgs[0].ID
		}
		resp := c.sessionBody(c.mint(c.seq, org, time.Now().Add(c.SessionTTL)))
		resp["status"] = "approved"
		writeJSON(w, 200, resp)
		return
	}

	token, s := c.bearer(r)
	if s == nil {
		writeJSON(w, 401, map[string]any{"error": "session_ended"})
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /auth/refresh":
		next, ok := c.spend(token, s, s.org)
		if !ok {
			writeJSON(w, 401, map[string]any{"error": "session_ended"})
			return
		}
		writeJSON(w, 200, c.sessionBody(next))
	case "POST /auth/switch-org":
		if _, member := c.orgNamed(body["organization_id"]); !member {
			writeJSON(w, 403, map[string]any{"error": "access_denied"})
			return
		}
		next, ok := c.spend(token, s, body["organization_id"])
		if !ok {
			writeJSON(w, 401, map[string]any{"error": "session_ended"})
			return
		}
		writeJSON(w, 200, c.sessionBody(next))
	case "POST /auth/logout":
		c.endedSignIns()[s.signIn] = true
		writeJSON(w, 200, map[string]any{"logged_out": true, "logout_url": "https://bouncer.example/oauth/logout"})
	default:
		// Every other route needs a session the controller still accepts.
		if time.Now().After(s.refreshAt) {
			writeJSON(w, 401, map[string]any{"code": "NOT_AUTHORIZED", "message": "this hotbed session has ended or needs refreshing"})
			return
		}
		c.serveApp(w, r, s, body)
	}
}

// serveApp answers the controller's own routes the CLI's commands call.
func (c *Controller) serveApp(w http.ResponseWriter, r *http.Request, s *session, body map[string]string) {
	switch r.Method + " " + r.URL.Path {
	case "GET /auth/me":
		var active any
		if o, ok := c.orgNamed(s.org); ok {
			active = o
		}
		writeJSON(w, 200, map[string]any{
			"authenticated": true,
			"authMethod":    "bouncer-token",
			"orgsEnabled":   true,
			"user":          map[string]any{"id": c.Sub, "login": c.Username, "name": c.Username},
			"organization":  active,
			"organizations": c.Orgs,
		})
	case "POST /auth/org/create":
		if body["admin"] != "" {
			// Set up for others: the caller does not join it.
			writeJSON(w, 201, map[string]any{
				"organization":    Org{ID: "org_" + strings.ToLower(body["name"]), Name: body["name"]},
				"domains":         []string{"set"},
				"autoJoinDomains": true,
			})
			return
		}
		org := Org{ID: "org_" + strings.ToLower(body["name"]), Name: body["name"], Role: "admin"}
		c.Orgs = append(c.Orgs, org)
		writeJSON(w, 201, map[string]any{"organization": org})
	case "POST /auth/org/invite":
		writeJSON(w, 201, map[string]any{"invitation": map[string]any{"id": "inv_1", "hint": "b***@beta.test", "role": body["role"]}})
	case "GET /auth/org/members":
		writeJSON(w, 200, map[string]any{"members": []any{}, "invitations": []any{}})
	case "POST /admin/join-tokens":
		writeJSON(w, 201, map[string]any{"id": "jt_1", "token": "hbj_" + s.org + ".secret", "orgId": s.org})
	case "POST /admin/api-tokens":
		writeJSON(w, 201, map[string]any{"id": "at_1", "token": "hbu_" + s.org + ".secret", "orgId": s.org})
	default:
		http.NotFound(w, r)
	}
}
