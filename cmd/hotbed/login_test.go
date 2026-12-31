package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cliauth"
	"github.com/semistrict/hotbed/internal/cliauth/cliauthtest"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// signInTest is a CLI pointed at a fake controller's Bouncer sign-in, with
// its own ~/.hotbed.
type signInTest struct {
	t      *testing.T
	dir    string
	ctrl   *cliauthtest.Controller
	srv    *httptest.Server
	where  *testHere
	opened []string
}

func newSignInTest(t *testing.T, env map[string]string) *signInTest {
	t.Helper()
	dir := t.TempDir()
	origDir := defaultHotbedDir
	defaultHotbedDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { defaultHotbedDir = origDir })
	ctrl := cliauthtest.New("usr_ramon", "ramon",
		cliauthtest.Org{ID: "org_alpha", Name: "Alpha", Role: "admin"},
		cliauthtest.Org{ID: "org_beta", Name: "Beta", Role: "member"},
	)
	srv := httptest.NewServer(ctrl)
	t.Cleanup(srv.Close)
	return &signInTest{t: t, dir: dir, ctrl: ctrl, srv: srv, where: newTestHere(t, env)}
}

func (s *signInTest) run(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	d := deps{
		here:       s.where.here(),
		http:       s.srv.Client(),
		stream:     s.srv.Client(),
		controller: at(s.srv.URL),
		stdout:     &stdout,
		stderr:     &stderr,
		openURL: func(_ context.Context, target string) error {
			s.opened = append(s.opened, target)
			return nil
		},
	}
	code := run(s.t.Context(), append([]string{"--json"}, args...), d)
	return code, stdout.String(), stderr.String()
}

// ok runs args, which must succeed, and decodes their result into out (if not nil).
func (s *signInTest) ok(out any, args ...string) {
	s.t.Helper()
	code, stdout, stderr := s.run(args...)
	if code != exitOK {
		s.t.Fatalf("hotbed %v failed (code=%d): stdout=%s stderr=%s", args, code, stdout, stderr)
	}
	if out == nil {
		return
	}
	var env output
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		s.t.Fatalf("decode output of %v: %v (%s)", args, err, stdout)
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		s.t.Fatalf("decode result of %v: %v (%s)", args, err, env.Data)
	}
}

func (s *signInTest) stored() cliauth.Credentials {
	s.t.Helper()
	st, err := cliauth.Load(s.dir)
	if err != nil {
		s.t.Fatalf("Load: %v", err)
	}
	return st.Controllers[cliauth.NormalizeController(s.srv.URL)]
}

func TestLoginWhoamiOrgAndLogoutCommands(t *testing.T) {
	s := newSignInTest(t, nil)

	var login loginResult
	s.ok(&login, "login", s.srv.URL)
	if login.User.Login != "ramon" || login.User.ID != "usr_ramon" || login.Organization == nil || login.Organization.ID != "org_alpha" {
		t.Fatalf("login result = %+v", login)
	}
	if len(s.opened) != 1 || s.opened[0] != "https://bouncer.example/device?user_code=WXYZ-1234" {
		t.Fatalf("opened URLs = %v, want the device verification URL", s.opened)
	}
	if !strings.HasPrefix(s.stored().Session, "bws1.") {
		t.Fatalf("stored credentials = %+v", s.stored())
	}

	var tok tokenResult
	s.ok(&tok, "token")
	if tok.Token != s.stored().Session {
		t.Fatalf("hotbed token = %+v, want the stored session", tok)
	}

	var who whoamiResponse
	s.ok(&who, "whoami")
	if who.User.Login != "ramon" || !who.OrgsEnabled || len(who.Organizations) != 2 {
		t.Fatalf("whoami = %+v", who)
	}

	// Switch by name, then by ID.
	var sw orgSwitchResult
	s.ok(&sw, "org", "switch", "Beta")
	if sw.Organization != (cliauth.Organization{ID: "org_beta", Name: "Beta", Role: "member"}) {
		t.Fatalf("org switch Beta = %+v", sw)
	}
	s.ok(&sw, "org", "switch", "org_alpha")
	if sw.Organization.ID != "org_alpha" || s.stored().User.OrgID != "org_alpha" {
		t.Fatalf("org switch org_alpha = %+v, stored %+v", sw, s.stored())
	}
	if code, stdout, _ := s.run("org", "switch", "Nowhere"); code == exitOK || !strings.Contains(stdout, "no organization named") {
		t.Fatalf("org switch to an unknown name: code %d, output %s", code, stdout)
	}

	// Creating an organization switches into it.
	s.ok(&sw, "org", "create", "Gamma")
	if sw.Organization.ID != "org_gamma" || s.stored().User.OrgID != "org_gamma" {
		t.Fatalf("org create Gamma = %+v, stored %+v", sw, s.stored())
	}

	// Setting one up for others (a cluster admin) leaves your session where it is.
	var setUp orgSetUpResult
	s.ok(&setUp, "org", "create", "LangChain", "--domain", "langchain.dev", "--admin", "dan@langchain.dev")
	if setUp.Organization.ID != "org_langchain" || !setUp.AutoJoinDomains || s.stored().User.OrgID != "org_gamma" {
		t.Fatalf("org create --domain = %+v, stored %+v", setUp, s.stored())
	}

	s.ok(nil, "org", "invite", "bob@beta.test", "--role", "member")
	s.ok(nil, "org", "join-token", "create", "--label", "build-box")
	s.ok(nil, "org", "api-token", "create", "ci")

	// Signing out ends the session at the controller and forgets it here.
	s.ok(nil, "logout", s.srv.URL)
	if s.ctrl.Count("POST /auth/logout") != 1 {
		t.Fatalf("logout did not end the session at the controller: %v", s.ctrl.Calls())
	}
	st, err := cliauth.Load(s.dir)
	if err != nil || len(st.Controllers) != 0 {
		t.Fatalf("auth store after logout = %+v, %v", st.Controllers, err)
	}
	if s.ctrl.Reused() {
		t.Fatalf("a session was spent twice: %v", s.ctrl.Calls())
	}
}

func TestLoginWithOrgSwitchesIntoIt(t *testing.T) {
	s := newSignInTest(t, nil)
	var login loginResult
	s.ok(&login, "login", s.srv.URL, "--org", "Beta")
	if login.Organization == nil || login.Organization.ID != "org_beta" || s.stored().User.OrgID != "org_beta" {
		t.Fatalf("login --org Beta = %+v, stored %+v", login, s.stored())
	}
}

// A session past its refresh_at is renewed before a command uses it, once.
func TestCommandsRenewTheSessionWhenDue(t *testing.T) {
	s := newSignInTest(t, nil)
	due := s.ctrl.Issue("org_alpha", time.Now().Add(20*time.Second))
	if err := cliauth.SaveCredentials(s.dir, s.srv.URL, cliauth.Credentials{
		Session:   due,
		RefreshAt: time.Now().Add(20 * time.Second).Unix(),
	}, true); err != nil {
		t.Fatal(err)
	}
	var who whoamiResponse
	s.ok(&who, "whoami")
	s.ok(&who, "whoami")
	if n := s.ctrl.Count("POST /auth/refresh"); n != 1 {
		t.Fatalf("renewed %d times, want once: %v", n, s.ctrl.Calls())
	}
	if s.stored().Session == due {
		t.Fatalf("the renewed session was not stored")
	}
}

// A sign-in that cannot be used fails the command: it never falls back to
// ~/.hotbed/token, which may be another identity's.
func TestControllerAuthTokenFailsClosedOnAnUnusableSignIn(t *testing.T) {
	s := newSignInTest(t, nil)
	if err := os.WriteFile(filepath.Join(s.dir, "token"), []byte("legacy_owner_token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	due := s.ctrl.Issue("org_alpha", time.Now().Add(10*time.Second))
	if err := cliauth.SaveCredentials(s.dir, s.srv.URL, cliauth.Credentials{
		Session:   due,
		RefreshAt: time.Now().Add(10 * time.Second).Unix(),
	}, true); err != nil {
		t.Fatal(err)
	}
	s.ctrl.EndSignIns()
	if got := controllerAuthToken(s.where.getenv, s.srv.URL); got != "" {
		t.Fatalf("controllerAuthToken fell back to %q after the session ended; want none", got)
	}
	if _, err := resolveControllerAuthToken(t.Context(), s.where.getenv, s.srv.URL, s.srv.Client()); err == nil {
		t.Fatalf("resolveControllerAuthToken of an ended session returned no error")
	}
}

func TestLoginSkipsBrowserOpenOverSSH(t *testing.T) {
	s := newSignInTest(t, map[string]string{"SSH_CONNECTION": "10.0.0.2 54321 10.0.0.1 22"})
	code, stdout, stderr := s.run("login", s.srv.URL)
	if code != exitOK {
		t.Fatalf("hotbed login over SSH failed (code=%d): stdout=%s stderr=%s", code, stdout, stderr)
	}
	if len(s.opened) != 0 {
		t.Fatalf("hotbed login over SSH tried to open a local browser: %v", s.opened)
	}
	if !strings.Contains(stderr, "WXYZ-1234") || !strings.Contains(stderr, "https://bouncer.example/device?user_code=WXYZ-1234") {
		t.Fatalf("stderr lacks the code or URL: %s", stderr)
	}
}

func TestAttachedClientRenewsBeforeNextRPC(t *testing.T) {
	s := newSignInTest(t, nil)
	requests := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/refresh" {
			s.ctrl.ServeHTTP(w, r)
			return
		}
		requests <- r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	save := func(c cliauth.Credentials) {
		t.Helper()
		if err := cliauth.SaveCredentials(s.dir, srv.URL, c, true); err != nil {
			t.Fatal(err)
		}
	}
	expiry := time.Now().Add(time.Hour)
	creds := cliauth.Credentials{Session: s.ctrl.Issue("org_alpha", expiry), RefreshAt: expiry.Unix(),
		User: cliauth.User{Sub: "usr_ramon", OrgID: "org_alpha"}}
	save(creds)
	cl, err := (controllerClient{Controller: srv.URL, Getenv: s.where.getenv}).clients(srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	call := func() error {
		_, err := cl.cluster.ListNodes(t.Context(), &pb.ListNodesRequest{})
		return err
	}
	if err := call(); err != nil || <-requests != "Bearer "+creds.Session {
		t.Fatalf("initial call failed: %v", err)
	}
	// Advance the stored renewal deadline without a wall-clock wait.
	creds.RefreshAt = time.Now().Unix()
	save(creds)
	if err := call(); err != nil {
		t.Fatal(err)
	}
	store, err := cliauth.Load(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	fresh := store.Controllers[cliauth.NormalizeController(srv.URL)]
	if fresh.Session == creds.Session || <-requests != "Bearer "+fresh.Session || s.ctrl.Count("POST /auth/refresh") != 1 {
		t.Fatal("existing client did not use the renewed sign-in")
	}
	// A second CLI renews while this client is between polls. The next
	// call must pick up the stored session without spending the old one again.
	fresh.RefreshAt = time.Now().Unix()
	save(fresh)
	sibling, err := cliauth.ResolveCredentials(t.Context(), s.dir, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := call(); err != nil {
		t.Fatal(err)
	}
	if sibling.Session == fresh.Session || <-requests != "Bearer "+sibling.Session {
		t.Fatal("attached client missed a renewal by another CLI")
	}
	if s.ctrl.Count("POST /auth/refresh") != 2 || s.ctrl.Reused() {
		t.Fatal("expected a single renewal per expiry")
	}

	sibling.User.OrgID = "org_beta"
	save(sibling)
	if call() == nil || len(requests) != 0 {
		t.Fatal("command continued after organization changed")
	}
	if err := cliauth.Save(s.dir, cliauth.Store{}); err != nil {
		t.Fatal(err)
	}
	if call() == nil || len(requests) != 0 {
		t.Fatal("command continued after sign-out")
	}
}
