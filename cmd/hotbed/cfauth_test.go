package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cfauth"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestCentralizedCloudflareAuthCLIAndStreamingProxy(t *testing.T) {
	t.Parallel()
	c := newCluster(t)

	// Mock Cloudflare OAuth2 Device Flow + v4 API endpoints.
	fakeCF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth2/device/auth":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":               "cf_dev_1",
				"user_code":                 "CFHB-2026",
				"verification_uri":          "https://dash.cloudflare.com/oauth2/device",
				"verification_uri_complete": "https://dash.cloudflare.com/oauth2/device?user_code=CFHB-2026",
				"expires_in":                600,
				"interval":                  1,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/oauth2/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "cf_oauth_access_tok",
				"refresh_token": "cf_oauth_refresh_tok",
				"expires_in":    3600,
				"scope":         "account:read workers:write containers:write offline_access",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/client/v4/user":
			if r.Header.Get("Authorization") != "Bearer cf_oauth_access_tok" &&
				r.Header.Get("Authorization") != "Bearer cf_static_token" {
				http.Error(w, `{"success":false}`, http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result":  map[string]string{"email": "ramon@echophase.com"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/client/v4/accounts":
			if r.Header.Get("Authorization") != "Bearer cf_oauth_access_tok" &&
				r.Header.Get("Authorization") != "Bearer cf_static_token" {
				http.Error(w, `{"success":false}`, http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result": []map[string]string{
					{"id": "dd9cf48ce5d9bc2fcb6b14c4c4db16c7", "name": "Ramon Account"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/client/v4/accounts/dd9cf48ce5d9bc2fcb6b14c4c4db16c7/containers/registries/registry.cloudflare.com/credentials":
			if r.Header.Get("Authorization") != "Bearer cf_static_token" {
				http.Error(w, `{"success":false}`, http.StatusUnauthorized)
				return
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"result": map[string]any{
					"username": "v1",
					"password": "ephemeral-registry-jwt",
					"echo":     string(body),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fakeCF.Close)

	// 1. Two-step OAuth Device Flow (`auth cf login-start` + `auth cf login --login-id`).
	var ch pb.CloudflareLoginChallenge
	c.ok(&ch, "auth", "cf", "login-start", "--name", "cf-step", "--oauth-url", fakeCF.URL, "--api-url", fakeCF.URL+"/client/v4")
	if ch.UserCode != "CFHB-2026" || ch.LoginId == "" {
		t.Fatalf("auth cf login-start = %+v", &ch)
	}
	var stepCred pb.CloudflareCredential
	c.ok(&stepCred, "auth", "cf", "login", "--login-id", ch.LoginId)
	if stepCred.Name != "cf-step" || stepCred.Email != "ramon@echophase.com" || stepCred.AccountId != "dd9cf48ce5d9bc2fcb6b14c4c4db16c7" || !stepCred.Refreshable {
		t.Fatalf("auth cf login --login-id = %+v", &stepCred)
	}
	c.ok(nil, "auth", "cf", "rm", "cf-step")

	// 2. Interactive `auth cf login` via StartCloudflareLoginInteractive hook.
	code, out, errOut := c.hotbed("auth", "cf", "login", "--oauth-url", fakeCF.URL, "--api-url", fakeCF.URL+"/client/v4")
	if code != 0 || !strings.Contains(errOut, "CFHB-2026") || !strings.Contains(out, "email=ramon@echophase.com") {
		t.Fatalf("interactive auth cf login failed (code=%d): out=%q err=%q", code, out, errOut)
	}

	// 3. `auth cf api` proxies through the controller.
	var apiResp pb.ProxyCloudflareAPIResponse
	c.ok(&apiResp, "auth", "cf", "api", "/accounts")
	if apiResp.StatusCode != 200 || !strings.Contains(apiResp.Body, "dd9cf48ce5d9bc2fcb6b14c4c4db16c7") {
		t.Fatalf("auth cf api /accounts = %+v", &apiResp)
	}

	// 4. `auth cf set` with --token-file - replaces the credential cleanly.
	var staticCred pb.CloudflareCredential
	c.okIn("cf_static_token\n", &staticCred, "auth", "cf", "set", "cloudflare",
		"--token-file", "-",
		"--account-id", "dd9cf48ce5d9bc2fcb6b14c4c4db16c7",
		"--account-name", "Ramon Account",
		"--api-url", fakeCF.URL+"/client/v4")
	if staticCred.Name != "cloudflare" || staticCred.AccountId != "dd9cf48ce5d9bc2fcb6b14c4c4db16c7" {
		t.Fatalf("auth cf set = %+v", &staticCred)
	}

	// 5. `auth cf ls` returns metadata only (no secret).
	var listed pb.ListCloudflareCredentialsResponse
	c.ok(&listed, "auth", "cf", "ls")
	if len(listed.Credentials) != 1 || listed.Credentials[0].Name != "cloudflare" {
		t.Fatalf("auth cf ls = %+v", &listed)
	}

	// 6. Worker-side cfauth.Server streams requests (like cf deploy container registry credentials)
	// through the controller's /cf-api/ proxy with real token injection.
	cfSrv, err := cfauth.Start(cfauth.Config{
		StateDir:          t.TempDir(),
		ControllerBaseURL: c.ctrlSrv.URL,
		HTTPClient:        peerClient(c.nodes[0].peer),
	})
	if err != nil {
		t.Fatalf("cfauth.Start: %v", err)
	}
	defer cfSrv.Close()

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", cfSrv.SockPath())
			},
		},
	}
	req, err := http.NewRequest(
		http.MethodPost,
		"http://127.0.0.1:8981/client/v4/accounts/dd9cf48ce5d9bc2fcb6b14c4c4db16c7/containers/registries/registry.cloudflare.com/credentials",
		strings.NewReader(`{"expiration_minutes":15,"permissions":["push","pull"]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer hotbed-proxied")
	req.Header.Set("Content-Type", "application/json")
	resp, err := unixClient.Do(req)
	if err != nil {
		t.Fatalf("cfauth proxy request: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "ephemeral-registry-jwt") {
		t.Fatalf("cfauth proxy response = %d %s", resp.StatusCode, string(raw))
	}

	// 7. `auth cf rm` removes credential and subsequent `auth cf api` fails NOT_FOUND.
	var del pb.DeleteCloudflareCredentialResponse
	c.ok(&del, "auth", "cf", "rm", "cloudflare")
	if del.Name != "cloudflare" {
		t.Fatalf("auth cf rm = %+v", &del)
	}
	_, failErr := c.fails("auth", "cf", "api", "/accounts")
	if failErr.Code != api.CodeNotFound {
		t.Fatalf("auth cf api after rm = %+v, want NOT_FOUND", failErr)
	}
}
