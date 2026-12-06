package cliauth

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cliauth/cliauthtest"
)

func init() { devicePollMinInterval = time.Millisecond }

func fakeController(t *testing.T) (*cliauthtest.Controller, *httptest.Server) {
	t.Helper()
	ctrl := cliauthtest.New("usr_ramon", "ramon",
		cliauthtest.Org{ID: "org_alpha", Name: "Alpha", Role: "admin"},
		cliauthtest.Org{ID: "org_beta", Name: "Beta", Role: "member"},
	)
	srv := httptest.NewServer(ctrl)
	t.Cleanup(srv.Close)
	return ctrl, srv
}

func TestLoginDeviceSignsInWithTheControllersSession(t *testing.T) {
	ctrl, srv := fakeController(t)
	var stderr bytes.Buffer
	var opened []string
	open := func(_ context.Context, u string) error { opened = append(opened, u); return nil }
	creds, err := LoginDevice(t.Context(), srv.URL, open, &stderr, srv.Client())
	if err != nil {
		t.Fatalf("LoginDevice: %v", err)
	}
	if !strings.HasPrefix(creds.Session, "bws1.") || creds.RefreshAt <= time.Now().Unix() {
		t.Fatalf("credentials = %+v, want a session with a future refresh_at", creds)
	}
	if creds.User.Sub != "usr_ramon" || creds.User.Login() != "ramon" || creds.User.OrgID != "org_alpha" || creds.User.Role != "admin" {
		t.Fatalf("user = %+v", creds.User)
	}
	if len(opened) != 1 || opened[0] != "https://bouncer.example/device?user_code=WXYZ-1234" {
		t.Fatalf("opened = %v", opened)
	}
	if !strings.Contains(stderr.String(), "WXYZ-1234") {
		t.Fatalf("stderr lacks the one-time code: %s", stderr.String())
	}
	if n := ctrl.Count("POST /auth/device/poll"); n != 2 {
		t.Fatalf("polled %d times, want 2 (pending, then approved)", n)
	}
}

func TestSaveLoadAndDefaultController(t *testing.T) {
	dir := t.TempDir()
	creds := Credentials{Session: "bws1.a", RefreshAt: 42, User: User{Sub: "usr_1", OrgID: "org_alpha"}}
	if err := SaveCredentials(dir, "https://hotbed.example.com/", creds, true); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, "auth.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("auth.json mode = %v (err %v), want 0600", fi.Mode().Perm(), err)
	}
	s, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := s.Controllers["https://hotbed.example.com"]; got != creds {
		t.Fatalf("stored %+v, want %+v", got, creds)
	}
	if got := DefaultController(dir); got != "https://hotbed.example.com" {
		t.Fatalf("DefaultController = %q", got)
	}
	if err := DeleteCredentials(dir, "https://hotbed.example.com"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if got := DefaultController(dir); got != "" {
		t.Fatalf("DefaultController after delete = %q", got)
	}
}

func TestResolveTokenRenewsTheSessionBeforeItsRefreshAt(t *testing.T) {
	ctrl, srv := fakeController(t)
	dir := t.TempDir()

	fresh := ctrl.Issue("org_alpha", time.Now().Add(5*time.Minute))
	if err := SaveCredentials(dir, srv.URL, Credentials{Session: fresh, RefreshAt: time.Now().Add(5 * time.Minute).Unix()}, true); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveToken(t.Context(), dir, srv.URL, srv.Client()); err != nil || got != fresh {
		t.Fatalf("ResolveToken = %q, %v; want the stored session unrenewed", got, err)
	}
	if n := ctrl.Count("POST /auth/refresh"); n != 0 {
		t.Fatalf("renewed a session that was not due (%d calls)", n)
	}

	due := ctrl.Issue("org_alpha", time.Now().Add(30*time.Second))
	if err := SaveCredentials(dir, srv.URL, Credentials{Session: due, RefreshAt: time.Now().Add(30 * time.Second).Unix()}, true); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveToken(t.Context(), dir, srv.URL, srv.Client())
	if err != nil || got == due || !strings.HasPrefix(got, "bws1.") {
		t.Fatalf("ResolveToken = %q, %v; want a renewed session", got, err)
	}
	s, _ := Load(dir)
	if stored := s.Controllers[NormalizeController(srv.URL)]; stored.Session != got || stored.User.OrgID != "org_alpha" {
		t.Fatalf("stored %+v, want the renewed session", stored)
	}
}

// Renewing spends a session: CLI processes renewing the same one at once
// must renew it once, or Bouncer sees its refresh token reused and ends the
// sign-in.
func TestConcurrentResolveTokenRenewsASessionOnce(t *testing.T) {
	ctrl, srv := fakeController(t)
	dir := t.TempDir()
	due := ctrl.Issue("org_alpha", time.Now().Add(10*time.Second))
	if err := SaveCredentials(dir, srv.URL, Credentials{Session: due, RefreshAt: time.Now().Add(10 * time.Second).Unix()}, true); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	tokens := make([]string, 8)
	errs := make([]error, 8)
	for i := range tokens {
		wg.Go(func() { tokens[i], errs[i] = ResolveToken(t.Context(), dir, srv.URL, srv.Client()) })
	}
	// And an organization switch at the same time, which spends it too.
	var switched Credentials
	var switchErr error
	wg.Go(func() { switched, switchErr = SwitchOrg(t.Context(), dir, srv.URL, "org_beta", srv.Client()) })
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("ResolveToken %d: %v", i, err)
		}
	}
	if switchErr != nil || switched.User.OrgID != "org_beta" {
		t.Fatalf("SwitchOrg = %+v, %v", switched, switchErr)
	}
	if ctrl.Reused() {
		t.Fatalf("a session was spent twice, which ends the sign-in: calls %v", ctrl.Calls())
	}
}

func TestSwitchOrgStoresTheSwitchedSession(t *testing.T) {
	ctrl, srv := fakeController(t)
	dir := t.TempDir()
	session := ctrl.Issue("org_alpha", time.Now().Add(5*time.Minute))
	if err := SaveCredentials(dir, srv.URL, Credentials{Session: session, RefreshAt: time.Now().Add(5 * time.Minute).Unix()}, true); err != nil {
		t.Fatal(err)
	}
	creds, err := SwitchOrg(t.Context(), dir, srv.URL, "org_beta", srv.Client())
	if err != nil || creds.User.OrgID != "org_beta" || creds.User.Role != "member" {
		t.Fatalf("SwitchOrg = %+v, %v", creds, err)
	}
	if _, err := SwitchOrg(t.Context(), dir, srv.URL, "org_gamma", srv.Client()); err == nil {
		t.Fatalf("SwitchOrg into an organization the user is not in succeeded")
	}
	s, _ := Load(dir)
	if stored := s.Controllers[NormalizeController(srv.URL)]; stored.User.OrgID != "org_beta" {
		t.Fatalf("stored %+v, want the org_beta session kept after a refused switch", stored)
	}
}

func TestResolveTokenAsksToSignInAgain(t *testing.T) {
	ctrl, srv := fakeController(t)
	dir := t.TempDir()

	// A sign-in from before hotbed signed in with Bouncer (a WorkOS token, no session).
	legacy := `{"defaultController":"` + srv.URL + `","controllers":{"` + srv.URL + `":{"accessToken":"eyJ.old","refreshToken":"rt_1","expiresAt":1}}}`
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveToken(t.Context(), dir, srv.URL, srv.Client()); err == nil || !strings.Contains(err.Error(), "before hotbed signed in with Bouncer") {
		t.Fatalf("ResolveToken of a pre-Bouncer sign-in = %v, want an error asking to sign in again", err)
	}

	// A session Bouncer ended (revoked, removed from the waitlist).
	due := ctrl.Issue("org_alpha", time.Now().Add(10*time.Second))
	if err := SaveCredentials(dir, srv.URL, Credentials{Session: due, RefreshAt: time.Now().Add(10 * time.Second).Unix()}, true); err != nil {
		t.Fatal(err)
	}
	ctrl.EndSignIns()
	_, err := ResolveToken(t.Context(), dir, srv.URL, srv.Client())
	var ae *api.Error
	if !errors.As(err, &ae) || !strings.Contains(ae.Message, "your session has ended") || !strings.Contains(ae.Suggestion, "hotbed login") {
		t.Fatalf("ResolveToken of an ended session = %v", err)
	}

	// No sign-in at all: no token, and no error.
	if got, err := ResolveToken(t.Context(), dir, "https://other.example.com", srv.Client()); got != "" || err != nil {
		t.Fatalf("ResolveToken without a sign-in = %q, %v", got, err)
	}
}
