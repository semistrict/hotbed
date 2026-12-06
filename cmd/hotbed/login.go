package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cliauth"
)

type loginCmd struct {
	Controller string `arg:"" optional:"" env:"HOTBED_CONTROLLER" help:"Controller HTTPS URL (e.g. https://hotbed.semistrict.com). Defaults to HOTBED_CONTROLLER or your configured controller."`
	Device     bool   `name:"device" hidden:"" help:"Deprecated no-op: device-code login is always used."`
	NoOpen     bool   `name:"no-open" help:"Print the login URL and one-time code without opening a browser."`
	Org        string `name:"org" help:"Organization ID (org_...) or name to switch into once signed in."`
}

type loginResult struct {
	Controller   string                `json:"controller"`
	User         userView              `json:"user"`
	Organization *cliauth.Organization `json:"organization,omitempty"`
}

// userView is a signed-in user as hotbed shows them: never an email, which
// Bouncer does not give apps.
type userView struct {
	ID    string `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name,omitempty"`
}

func viewOf(creds cliauth.Credentials) (userView, *cliauth.Organization) {
	u := creds.User
	view := userView{ID: u.Sub, Login: u.Login(), Name: u.Name}
	if u.OrgID == "" {
		return view, nil
	}
	return view, &cliauth.Organization{ID: u.OrgID, Name: u.OrgName, Role: u.Role}
}

func isSSHSession(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	return getenv("SSH_CONNECTION") != "" || getenv("SSH_CLIENT") != "" || getenv("SSH_TTY") != ""
}

// browserOpener is how a device login shows its URL: d's opener, or none
// (print only) with --no-open or over SSH, where no browser is at hand.
func browserOpener(d deps, noOpen bool) func(context.Context, string) error {
	if noOpen || isSSHSession(d.getenv) {
		return nil
	}
	if d.openURL != nil {
		return d.openURL
	}
	return openDefaultBrowser
}

func (c *loginCmd) Exec(ctx context.Context, d deps) (any, error) {
	ctrl := strings.TrimSpace(c.Controller)
	if ctrl == "" && d.controller != nil {
		addr, err := d.controller()
		if err == nil {
			ctrl = addr
		}
	}
	if ctrl == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "controller URL is required").
			WithSuggestion("run `hotbed login https://hotbed.semistrict.com` or set HOTBED_CONTROLLER")
	}
	base, err := api.ControllerBaseURL(ctrl)
	if err != nil {
		return nil, err
	}
	creds, err := cliauth.LoginDevice(ctx, base, browserOpener(d, c.NoOpen), d.stderr, d.http)
	if err != nil {
		return nil, err
	}
	dir, err := defaultHotbedDir()
	if err != nil {
		return nil, err
	}
	if err := cliauth.SaveCredentials(dir, base, creds, true); err != nil {
		return nil, err
	}
	if org := strings.TrimSpace(c.Org); org != "" {
		sw := orgSwitchCmd{controllerClient: controllerClient{Controller: base}, Org: org}
		if creds, err = sw.switchTo(ctx, d, dir); err != nil {
			return nil, err
		}
	}
	user, org := viewOf(creds)
	return loginResult{Controller: base, User: user, Organization: org}, nil
}

type logoutCmd struct {
	Controller string `arg:"" optional:"" env:"HOTBED_CONTROLLER" help:"Controller URL to sign out of (default: current controller)."`
}

type logoutResult struct {
	Controller string `json:"controller"`
	LoggedOut  bool   `json:"loggedOut"`
}

func (c *logoutCmd) Exec(ctx context.Context, d deps) (any, error) {
	ctrl := strings.TrimSpace(c.Controller)
	if ctrl == "" && d.controller != nil {
		if addr, err := d.controller(); err == nil {
			ctrl = addr
		}
	}
	if ctrl == "" {
		return nil, api.Errorf(api.CodeInvalidArgs, "no controller configured to sign out of")
	}
	base, err := api.ControllerBaseURL(ctrl)
	if err != nil {
		return nil, err
	}
	dir, err := defaultHotbedDir()
	if err != nil {
		return nil, err
	}
	store, err := cliauth.Load(dir)
	if err != nil {
		return nil, err
	}
	if creds := store.Controllers[cliauth.NormalizeController(base)]; creds.Session != "" {
		// Bouncer revokes the session; signing out here completes either way.
		if err := cliauth.Logout(ctx, base, creds.Session, d.http); err != nil && d.stderr != nil {
			fmt.Fprintf(d.stderr, "warning: the controller did not end the session: %v\n", err)
		}
	}
	if err := cliauth.DeleteCredentials(dir, base); err != nil {
		return nil, err
	}
	return logoutResult{Controller: base, LoggedOut: true}, nil
}

// whoamiResponse is the controller's GET /auth/me.
type whoamiResponse struct {
	Authenticated bool                   `json:"authenticated"`
	AuthMethod    string                 `json:"authMethod"`
	OrgsEnabled   bool                   `json:"orgsEnabled"`
	User          userView               `json:"user"`
	Organization  *cliauth.Organization  `json:"organization"`
	Organizations []cliauth.Organization `json:"organizations"`
	Controller    string                 `json:"controller,omitempty"`
}

type whoamiCmd struct {
	controllerClient
}

func (c *whoamiCmd) Exec(ctx context.Context, d deps) (any, error) {
	var out whoamiResponse
	if err := c.controllerJSON(ctx, d, http.MethodGet, "/auth/me", nil, &out); err != nil {
		return nil, err
	}
	out.Controller = cliauth.NormalizeController(c.Controller)
	return out, nil
}

type tokenCmd struct {
	controllerClient
}

type tokenResult struct {
	Controller string `json:"controller"`
	Token      string `json:"token"`
}

// Exec prints the bearer token hotbed sends the controller: HOTBED_TOKEN, else
// the stored session (renewed first when due), else ~/.hotbed/token. For a
// script calling the controller's HTTP API itself, as `gh auth token` is.
func (c *tokenCmd) Exec(ctx context.Context, d deps) (any, error) {
	tok, err := resolveControllerAuthToken(ctx, d.getenv, c.Controller, d.http)
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, api.Errorf(api.CodeNotAuthorized, "not signed in to %s", c.Controller).
			WithSuggestion("run `hotbed login`")
	}
	return tokenResult{Controller: cliauth.NormalizeController(c.Controller), Token: tok}, nil
}

type orgCmd struct {
	Ls        orgLsCmd        `cmd:"" help:"List organizations you belong to."`
	Switch    orgSwitchCmd    `cmd:"" help:"Switch your active organization (each organization has its own isolated Controller DO)."`
	Create    orgCreateCmd    `cmd:"" help:"Create a new organization and switch into it."`
	Members   orgMembersCmd   `cmd:"" help:"List members and pending invitations in the active organization."`
	Invite    orgInviteCmd    `cmd:"" help:"Invite a user by email to the active organization (Bouncer emails the invitation)."`
	JoinToken orgJoinTokenCmd `cmd:"" name:"join-token" help:"Mint, list, or revoke org-scoped worker join tokens (hbj_...)."`
	APIToken  orgAPITokenCmd  `cmd:"" name:"api-token" help:"Mint, list, or revoke org-scoped personal API tokens (hbu_...)."`
}

type orgLsCmd struct {
	controllerClient
}

type orgLsResult struct {
	Active        *cliauth.Organization  `json:"active,omitempty"`
	Organizations []cliauth.Organization `json:"organizations"`
}

func (c *orgLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	var me whoamiResponse
	if err := c.controllerJSON(ctx, d, http.MethodGet, "/auth/me", nil, &me); err != nil {
		return nil, err
	}
	return orgLsResult{Active: me.Organization, Organizations: me.Organizations}, nil
}

type orgSwitchCmd struct {
	controllerClient
	Org string `arg:"" help:"Organization ID (org_...) or organization name to switch to."`
}

type orgSwitchResult struct {
	Organization cliauth.Organization `json:"organization"`
}

func (c *orgSwitchCmd) Exec(ctx context.Context, d deps) (any, error) {
	dir, err := defaultHotbedDir()
	if err != nil {
		return nil, err
	}
	creds, err := c.switchTo(ctx, d, dir)
	if err != nil {
		return nil, err
	}
	_, org := viewOf(creds)
	return orgSwitchResult{Organization: *org}, nil
}

// switchTo moves the stored session into c.Org, an organization's ID or name.
func (c *orgSwitchCmd) switchTo(ctx context.Context, d deps, dir string) (cliauth.Credentials, error) {
	target := strings.TrimSpace(c.Org)
	if target == "" {
		return cliauth.Credentials{}, api.Errorf(api.CodeInvalidArgs, "organization ID or name is required")
	}
	if !strings.HasPrefix(target, "org_") {
		var me whoamiResponse
		if err := c.controllerJSON(ctx, d, http.MethodGet, "/auth/me", nil, &me); err != nil {
			return cliauth.Credentials{}, err
		}
		found := false
		for _, o := range me.Organizations {
			if strings.EqualFold(o.Name, target) {
				target, found = o.ID, true
				break
			}
		}
		if !found {
			return cliauth.Credentials{}, api.Errorf(api.CodeNotFound, "you belong to no organization named %q", c.Org).
				WithSuggestion("list them with `hotbed org ls`")
		}
	}
	base, err := api.ControllerBaseURL(c.Controller)
	if err != nil {
		return cliauth.Credentials{}, err
	}
	creds, err := cliauth.SwitchOrg(ctx, dir, base, target, d.http)
	if err != nil {
		return cliauth.Credentials{}, err
	}
	if creds.User.OrgID == "" {
		return cliauth.Credentials{}, api.Errorf(api.CodeInternal, "the controller did not switch the session into %s", target)
	}
	return creds, nil
}

type orgCreateCmd struct {
	controllerClient
	Name    string   `arg:"" help:"Name of the new organization."`
	Domains []string `name:"domain" help:"Cluster admins: an email domain whose people join the organization when they sign in (repeatable). Sets it up for others instead of switching you into it."`
	Admin   string   `name:"admin" help:"Cluster admins: the email of the organization's admin. Sets it up for others instead of switching you into it."`
}

// orgSetUpResult is an organization a cluster admin set up for others.
type orgSetUpResult struct {
	Organization    cliauth.Organization `json:"organization"`
	Domains         []string             `json:"domains"`
	AutoJoinDomains bool                 `json:"autoJoinDomains"`
}

func (c *orgCreateCmd) Exec(ctx context.Context, d deps) (any, error) {
	body := map[string]any{"name": strings.TrimSpace(c.Name)}
	if len(c.Domains) > 0 || strings.TrimSpace(c.Admin) != "" {
		body["domains"] = c.Domains
		body["admin"] = strings.TrimSpace(c.Admin)
		var out orgSetUpResult
		if err := c.controllerJSON(ctx, d, http.MethodPost, "/auth/org/create", body, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
	var out orgSwitchResult
	if err := c.controllerJSON(ctx, d, http.MethodPost, "/auth/org/create", body, &out); err != nil {
		return nil, err
	}
	dir, err := defaultHotbedDir()
	if err != nil {
		return nil, err
	}
	sw := orgSwitchCmd{controllerClient: c.controllerClient, Org: out.Organization.ID}
	creds, err := sw.switchTo(ctx, d, dir)
	if err != nil {
		return nil, fmt.Errorf("created organization %s, but switching into it failed: %w", out.Organization.ID, err)
	}
	_, org := viewOf(creds)
	return orgSwitchResult{Organization: *org}, nil
}

type orgMembersCmd struct {
	controllerClient
}

func (c *orgMembersCmd) Exec(ctx context.Context, d deps) (any, error) {
	var out map[string]any
	if err := c.controllerJSON(ctx, d, http.MethodGet, "/auth/org/members", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type orgInviteCmd struct {
	controllerClient
	Email string `arg:"" help:"Email address to invite to the active organization."`
	Role  string `name:"role" default:"member" help:"Role slug to assign (e.g. viewer, member, admin)."`
}

func (c *orgInviteCmd) Exec(ctx context.Context, d deps) (any, error) {
	var out map[string]any
	if err := c.controllerJSON(ctx, d, http.MethodPost, "/auth/org/invite", map[string]string{
		"email": strings.TrimSpace(c.Email),
		"role":  strings.TrimSpace(c.Role),
	}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type orgJoinTokenCmd struct {
	Create orgJoinTokenCreateCmd `cmd:"" help:"Mint a new org-scoped worker join token (hbj_...)."`
	Ls     orgJoinTokenLsCmd     `cmd:"" help:"List worker join tokens for the active organization."`
	Rm     orgJoinTokenRmCmd     `cmd:"" help:"Revoke a worker join token by ID."`
}

type orgJoinTokenCreateCmd struct {
	controllerClient
	Label          string  `name:"label" help:"Optional label for the join token (e.g. linux-fleet)."`
	ExpiresInHours float64 `name:"expires-in-hours" default:"24" help:"Hours until expiry (0 for no expiry)."`
}

func (c *orgJoinTokenCreateCmd) Exec(ctx context.Context, d deps) (any, error) {
	body := map[string]any{"label": strings.TrimSpace(c.Label)}
	if c.ExpiresInHours > 0 {
		body["expiresInHours"] = c.ExpiresInHours
	}
	var out map[string]any
	if err := c.controllerJSON(ctx, d, http.MethodPost, "/admin/join-tokens", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type orgJoinTokenLsCmd struct {
	controllerClient
}

func (c *orgJoinTokenLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	var out map[string]any
	if err := c.controllerJSON(ctx, d, http.MethodGet, "/admin/join-tokens", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type orgJoinTokenRmCmd struct {
	controllerClient
	ID string `arg:"" help:"Join token ID (jt_...) to revoke."`
}

func (c *orgJoinTokenRmCmd) Exec(ctx context.Context, d deps) (any, error) {
	var out map[string]any
	if err := c.controllerJSON(ctx, d, http.MethodDelete, "/admin/join-tokens/"+url.PathEscape(strings.TrimSpace(c.ID)), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type orgAPITokenCmd struct {
	Create orgAPITokenCreateCmd `cmd:"" help:"Create an org-scoped personal API token (hbu_...) for CI or headless scripts."`
	Ls     orgAPITokenLsCmd     `cmd:"" help:"List personal API tokens."`
	Rm     orgAPITokenRmCmd     `cmd:"" help:"Revoke a personal API token by ID."`
}

type orgAPITokenCreateCmd struct {
	controllerClient
	Name          string  `arg:"" help:"Descriptive name for the API token (e.g. github-ci)."`
	ExpiresInDays float64 `name:"expires-in-days" default:"90" help:"Days until expiry (0 for no expiry)."`
}

func (c *orgAPITokenCreateCmd) Exec(ctx context.Context, d deps) (any, error) {
	body := map[string]any{"name": strings.TrimSpace(c.Name)}
	if c.ExpiresInDays > 0 {
		body["expiresInDays"] = c.ExpiresInDays
	}
	var out map[string]any
	if err := c.controllerJSON(ctx, d, http.MethodPost, "/admin/api-tokens", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type orgAPITokenLsCmd struct {
	controllerClient
}

func (c *orgAPITokenLsCmd) Exec(ctx context.Context, d deps) (any, error) {
	var out map[string]any
	if err := c.controllerJSON(ctx, d, http.MethodGet, "/admin/api-tokens", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type orgAPITokenRmCmd struct {
	controllerClient
	ID string `arg:"" help:"API token ID (at_...) to revoke."`
}

func (c *orgAPITokenRmCmd) Exec(ctx context.Context, d deps) (any, error) {
	var out map[string]any
	if err := c.controllerJSON(ctx, d, http.MethodDelete, "/admin/api-tokens/"+url.PathEscape(strings.TrimSpace(c.ID)), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (f controllerClient) controllerJSON(ctx context.Context, d deps, method, path string, reqBody any, out any) error {
	tok, err := resolveControllerAuthToken(ctx, d.getenv, f.Controller, d.http)
	if err != nil {
		return err
	}
	return f.controllerJSONWithToken(ctx, d, method, path, tok, reqBody, out)
}

func (f controllerClient) controllerJSONWithToken(ctx context.Context, d deps, method, path, tok string, reqBody any, out any) error {
	base, err := api.ControllerBaseURL(f.Controller)
	if err != nil {
		return err
	}
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	identify(req.Header, tok)
	hc := d.http
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return api.Errorf(api.CodeControllerUnreachable, "%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var ae api.Error
		if json.Unmarshal(raw, &ae) == nil && ae.Message != "" {
			if ae.Code == "" {
				ae.Code = api.CodeInternal
			}
			return &ae
		}
		return api.Errorf(api.CodeInternal, "%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return nil
}
