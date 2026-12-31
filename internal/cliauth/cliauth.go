// Package cliauth keeps the hotbed CLI signed in to its controllers with
// Bouncer. A controller is a Bouncer web app whose sign-in routes give the CLI
// a session (token mode): device login (/auth/device/start, /auth/device/poll)
// issues it, /auth/refresh renews it before its refresh_at, /auth/switch-org
// moves it to another organization, and /auth/logout ends it. Each
// controller's session lives in ~/.hotbed/auth.json (0600).
package cliauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
)

const (
	authFileName = "auth.json"
	// refreshMargin renews a session this long before its refresh_at, after
	// which the controller stops accepting it.
	refreshMargin = 60 * time.Second
)

var devicePollMinInterval = time.Second

// Store is the on-disk ~/.hotbed/auth.json document.
type Store struct {
	DefaultController string                 `json:"defaultController,omitempty"`
	Controllers       map[string]Credentials `json:"controllers,omitempty"`
}

// Credentials are a signed-in user's Bouncer session on one controller.
type Credentials struct {
	// Session is the bearer token (bws1....): the sealed session, which only
	// the controller can open.
	Session string `json:"session"`
	// RefreshAt is when the controller stops accepting Session (unix
	// seconds) unless it is renewed first.
	RefreshAt int64 `json:"refreshAt"`
	User      User  `json:"user"`
}

// User is the signed-in user as a controller's session names them.
type User struct {
	// Sub is the user's anonymous ID for this controller (usr_...).
	Sub      string `json:"sub"`
	Username string `json:"username,omitempty"`
	Name     string `json:"name,omitempty"`
	// Role is the user's role in OrgID.
	Role    string `json:"role,omitempty"`
	OrgID   string `json:"orgId,omitempty"`
	OrgName string `json:"orgName,omitempty"`
}

// Login is the name the controller shows for u: their username, else their sub.
func (u User) Login() string {
	if u.Username != "" {
		return u.Username
	}
	return u.Sub
}

// Organization is one of a user's organizations as /auth/me lists them.
type Organization struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

// sessionResponse is a controller's token-mode session: a device poll's
// approval, /auth/refresh and /auth/switch-org all answer one.
type sessionResponse struct {
	User      User   `json:"user"`
	Session   string `json:"session"`
	RefreshAt int64  `json:"refresh_at"`
}

func (r sessionResponse) credentials() (Credentials, error) {
	if r.Session == "" {
		return Credentials{}, api.Errorf(api.CodeInternal, "the controller answered no session")
	}
	return Credentials{Session: r.Session, RefreshAt: r.RefreshAt, User: r.User}, nil
}

// NormalizeController normalizes a controller base URL key for auth.json.
func NormalizeController(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	base, err := api.ControllerBaseURL(trimmed)
	if err != nil {
		return strings.TrimRight(trimmed, "/")
	}
	return strings.TrimRight(base, "/")
}

func authFilePath(dir string) string {
	return filepath.Join(dir, authFileName)
}

// Load reads ~/.hotbed/auth.json (returning an empty Store when missing).
func Load(dir string) (Store, error) {
	b, err := os.ReadFile(authFilePath(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return Store{Controllers: map[string]Credentials{}}, nil
	}
	if err != nil {
		return Store{}, err
	}
	var s Store
	if err := json.Unmarshal(b, &s); err != nil {
		return Store{}, fmt.Errorf("parse %s: %w", authFilePath(dir), err)
	}
	if s.Controllers == nil {
		s.Controllers = map[string]Credentials{}
	}
	return s, nil
}

// Save atomically writes s to <dir>/auth.json with mode 0600.
func Save(dir string, s Store) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := authFilePath(dir)
	tmp, err := os.CreateTemp(dir, authFileName+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// SaveCredentials updates a single controller entry in auth.json under a file lock.
func SaveCredentials(dir, controller string, creds Credentials, setDefault bool) error {
	key := NormalizeController(controller)
	if key == "" {
		return errors.New("empty controller address")
	}
	return withFileLock(dir, func() error {
		s, err := Load(dir)
		if err != nil {
			return err
		}
		s.Controllers[key] = creds
		if setDefault || s.DefaultController == "" {
			s.DefaultController = key
		}
		return Save(dir, s)
	})
}

// DeleteCredentials removes stored credentials for controller from auth.json.
func DeleteCredentials(dir, controller string) error {
	key := NormalizeController(controller)
	return withFileLock(dir, func() error {
		s, err := Load(dir)
		if err != nil {
			return err
		}
		delete(s.Controllers, key)
		if s.DefaultController == key {
			s.DefaultController = ""
			for k := range s.Controllers {
				s.DefaultController = k
				break
			}
		}
		return Save(dir, s)
	})
}

// DefaultController returns the default controller recorded by `hotbed login`, if any.
func DefaultController(dir string) string {
	s, err := Load(dir)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(s.DefaultController)
}

// errSignInAgain is the error for a controller whose stored sign-in cannot be used.
func errSignInAgain(controller, why string) error {
	return api.Errorf(api.CodeNotAuthorized, "%s: %s", controller, why).
		WithSuggestion("run `hotbed login " + controller + "`")
}

// ResolveToken returns the bearer token for controller from <dir>/auth.json:
// its session, renewed first when its refresh_at is near. "" when there is
// no sign-in for controller.
func ResolveToken(ctx context.Context, dir, controller string, hc *http.Client) (string, error) {
	creds, err := ResolveCredentials(ctx, dir, controller, hc)
	return creds.Session, err
}

// ResolveCredentials returns the current session and its identity together.
// A client spanning many calls can keep its original user and organization
// while following renewals by other CLI processes.
func ResolveCredentials(ctx context.Context, dir, controller string, hc *http.Client) (Credentials, error) {
	key := NormalizeController(controller)
	if key == "" {
		return Credentials{}, nil
	}
	s, err := Load(dir)
	if err != nil {
		return Credentials{}, err
	}
	creds, ok := s.Controllers[key]
	if !ok {
		return Credentials{}, nil
	}
	if creds.Session == "" {
		// A sign-in from before the controller moved to Bouncer.
		return Credentials{}, errSignInAgain(key, "this sign-in is from before hotbed signed in with Bouncer")
	}
	if !needsRefresh(creds, time.Now()) {
		return creds, nil
	}
	var renewed Credentials
	err = withFileLock(dir, func() error {
		// Re-read under the lock: a sibling CLI process may have renewed it already.
		s, err := Load(dir)
		if err != nil {
			return err
		}
		creds, ok := s.Controllers[key]
		if !ok || creds.Session == "" {
			return errSignInAgain(key, "signed out meanwhile")
		}
		if !needsRefresh(creds, time.Now()) {
			renewed = creds
			return nil
		}
		next, err := Refresh(ctx, key, creds.Session, hc)
		if err != nil {
			return err
		}
		s.Controllers[key] = next
		if err := Save(dir, s); err != nil {
			return err
		}
		renewed = next
		return nil
	})
	return renewed, err
}

// SwitchOrg moves controller's stored session into organization orgID and
// stores the result, under the auth.json lock so no sibling CLI process uses
// the session it replaces.
func SwitchOrg(ctx context.Context, dir, controller, orgID string, hc *http.Client) (Credentials, error) {
	key := NormalizeController(controller)
	if key == "" {
		return Credentials{}, errors.New("empty controller address")
	}
	var next Credentials
	err := withFileLock(dir, func() error {
		s, err := Load(dir)
		if err != nil {
			return err
		}
		creds, ok := s.Controllers[key]
		if !ok || creds.Session == "" {
			return errSignInAgain(key, "not signed in")
		}
		if next, err = SwitchSession(ctx, key, creds.Session, orgID, hc); err != nil {
			return err
		}
		s.Controllers[key] = next
		return Save(dir, s)
	})
	return next, err
}

// SwitchSession moves session into organization orgID with POST
// <controller>/auth/switch-org; the session it replaces must not be used again.
func SwitchSession(ctx context.Context, controllerBaseURL, session, orgID string, hc *http.Client) (Credentials, error) {
	var resp sessionResponse
	endpoint := strings.TrimRight(controllerBaseURL, "/") + "/auth/switch-org"
	if err := postJSON(ctx, hc, endpoint, session, map[string]string{"organization_id": orgID}, &resp); err != nil {
		return Credentials{}, err
	}
	return resp.credentials()
}

func needsRefresh(c Credentials, now time.Time) bool {
	return now.Add(refreshMargin).Unix() >= c.RefreshAt
}

// Refresh renews session with POST <controller>/auth/refresh.
func Refresh(ctx context.Context, controllerBaseURL, session string, hc *http.Client) (Credentials, error) {
	base := strings.TrimRight(controllerBaseURL, "/")
	var resp sessionResponse
	if err := postJSON(ctx, hc, base+"/auth/refresh", session, nil, &resp); err != nil {
		var ae *api.Error
		if errors.As(err, &ae) && ae.Code == api.CodeNotAuthorized {
			return Credentials{}, errSignInAgain(base, "your session has ended")
		}
		return Credentials{}, err
	}
	return resp.credentials()
}

// Logout ends session with POST <controller>/auth/logout: Bouncer revokes it.
func Logout(ctx context.Context, controllerBaseURL, session string, hc *http.Client) error {
	return postJSON(ctx, hc, strings.TrimRight(controllerBaseURL, "/")+"/auth/logout", session, nil, nil)
}

// LoginDevice signs in with device login through the controller
// (/auth/device/start and /auth/device/poll, which keep Bouncer's device code
// to themselves): the user approves in a browser, on this machine or another,
// so it works the same over SSH.
func LoginDevice(
	ctx context.Context,
	controllerBaseURL string,
	openURL func(context.Context, string) error,
	stderr io.Writer,
	hc *http.Client,
) (Credentials, error) {
	base := strings.TrimRight(controllerBaseURL, "/")
	var start struct {
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
		DeviceToken             string `json:"device_token"`
	}
	if err := postJSON(ctx, hc, base+"/auth/device/start", "", nil, &start); err != nil {
		return Credentials{}, err
	}
	verifyURL := strings.TrimSpace(start.VerificationURIComplete)
	if verifyURL == "" {
		verifyURL = strings.TrimSpace(start.VerificationURI)
	}
	if stderr != nil {
		fmt.Fprintf(stderr, "Open this URL in your browser to sign in to hotbed:\n  %s\n", verifyURL)
		if start.UserCode != "" {
			fmt.Fprintf(stderr, "One-time code: %s\n", start.UserCode)
		}
	}
	if openURL != nil && verifyURL != "" {
		if oerr := openURL(ctx, verifyURL); oerr != nil && stderr != nil {
			fmt.Fprintf(stderr, "Could not open browser automatically: %v\n", oerr)
		}
	}
	if stderr != nil {
		fmt.Fprintf(stderr, "Waiting for authorization...\n")
	}

	interval := max(time.Duration(start.Interval)*time.Second, devicePollMinInterval)
	deadline := time.Now().Add(time.Duration(max(start.ExpiresIn, 300)) * time.Second)
	pollBody := map[string]string{"device_token": start.DeviceToken, "mode": "token"}
	for {
		if time.Now().After(deadline) {
			return Credentials{}, api.Errorf(api.CodeNotAuthorized, "device login timed out before authorization completed").
				WithSuggestion("run `hotbed login` again")
		}
		select {
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		case <-time.After(interval):
		}
		var poll struct {
			sessionResponse
			Status           string `json:"status"`
			Interval         int    `json:"interval"`
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		if err := postJSON(ctx, hc, base+"/auth/device/poll", "", pollBody, &poll); err != nil {
			return Credentials{}, err
		}
		switch poll.Status {
		case "pending":
			if poll.Interval > 0 {
				interval = max(time.Duration(poll.Interval)*time.Second, devicePollMinInterval)
			}
		case "approved":
			return poll.credentials()
		default:
			return Credentials{}, api.Errorf(api.CodeNotAuthorized, "device login failed: %s", cmpOr(poll.ErrorDescription, poll.Error, poll.Status))
		}
	}
}

func cmpOr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// postJSON posts reqBody (nil: no body) to endpoint with bearer (if any) and
// decodes the JSON answer into out. An error answer is Hotbed's ({code,
// message}) or the Bouncer SDK's ({error, error_description}).
func postJSON(ctx context.Context, hc *http.Client, endpoint, bearer string, reqBody any, out any) error {
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return api.Errorf(api.CodeControllerUnreachable, "POST %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := api.CodeNotAuthorized
		if resp.StatusCode >= 500 {
			code = api.CodeControllerUnreachable
		}
		var ae api.Error
		if json.Unmarshal(raw, &ae) == nil && ae.Message != "" {
			if ae.Code == "" {
				ae.Code = code
			}
			return &ae
		}
		var oe struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		if json.Unmarshal(raw, &oe) == nil && oe.Error != "" {
			return api.Errorf(code, "POST %s: %s", endpoint, cmpOr(oe.ErrorDescription, oe.Error))
		}
		return api.Errorf(code, "POST %s: HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}
