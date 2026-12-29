package main

import (
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/authn"
)

// A service-account token through the production wiring: verified, liveness-checked
// against admin-auth, then held to its scope for every admin service. Other tokens are
// untouched.

func saClaims(role, jti string, sc *authn.Scope) authn.Claims {
	c := cliClaims(role, jti)
	c.SA = "sa-1"
	c.Scp = sc
	return c
}

func TestServiceAccountTokenIsHeldToItsScope(t *testing.T) {
	stub := &cliStub{status: http.StatusOK}
	gw := buildPolicyGWWithUpstream(t, stub.handler)
	devOnly := &authn.Scope{Ch: []string{"dev", "staging"}}
	proposeOnly := &authn.Scope{Ch: []string{"dev", "staging"}, Po: true}

	cases := []struct {
		name   string
		claims authn.Claims
		method string
		path   string
		want   int
		code   string
	}{
		{"read", saClaims("live_ops", "j1", devOnly), "GET", "/api/admin/config/namespaces", 200, ""},
		{"publish to dev", saClaims("live_ops", "j2", devOnly), "POST", "/api/admin/config/channels/dev/releases", 200, ""},
		{"publish to live is out of scope", saClaims("admin", "j3", devOnly), "POST", "/api/admin/config/channels/live/releases", 403, "scope_denied"},
		{"approve is never allowed, even for an admin account", saClaims("admin", "j4", devOnly), "POST", "/api/admin/config/proposals/1/approve", 403, "scope_denied"},
		{"propose-only cannot set maintenance", saClaims("live_ops", "j5", proposeOnly), "PUT", "/api/admin/ops/maintenance", 403, "scope_denied"},
		{"dev-only account cannot set maintenance", saClaims("live_ops", "j5a", devOnly), "PUT", "/api/admin/ops/maintenance", 403, "scope_denied"},
		{"dev-only account cannot write a live update gate", saClaims("live_ops", "j5b", devOnly), "PUT", "/api/admin/ops/update-gate", 403, "scope_denied"},
		{"live-scoped account may", saClaims("live_ops", "j5c", &authn.Scope{Ch: []string{"live"}}), "PUT", "/api/admin/ops/maintenance", 200, ""},
		{"propose-only can propose", saClaims("live_ops", "j6", proposeOnly), "POST", "/api/admin/config/proposals", 200, ""},
		{"economy is closed to agents", saClaims("admin", "j7", devOnly), "POST", "/api/admin/economy/grants", 403, "scope_denied"},
		{"user management is closed to agents", saClaims("admin", "j8", devOnly), "GET", "/api/admin/users", 403, "scope_denied"},
		{"service accounts are closed to agents", saClaims("admin", "j9", devOnly), "GET", "/api/admin/auth/service-accounts", 403, "scope_denied"},
		// Crash reports and their logs are text players' machines wrote: closed to agents, reads included.
		{"telemetry reads are closed to agents", saClaims("admin", "j9a", devOnly), "GET", "/api/admin/telemetry/crashes", 403, "scope_denied"},
		{"crash logs are closed to agents", saClaims("admin", "j9b", devOnly), "GET", "/api/admin/telemetry/crashes/1/events/2/log", 403, "scope_denied"},
		{"crash triage is closed to agents", saClaims("admin", "j9c", devOnly), "POST", "/api/admin/telemetry/crashes/1/resolve", 403, "scope_denied"},
		{"a token without scp fails closed", saClaims("live_ops", "j10", nil), "GET", "/api/admin/config/namespaces", 403, "scope_denied"},
		// Not service accounts: the scope gate does not touch them.
		{"a plain agent token still approves per its role", cliClaims("admin", "j11"), "POST", "/api/admin/config/proposals/1/approve", 200, ""},
	}
	for _, c := range cases {
		tok := gw.staff.sign(t, c.claims)
		before := stub.backHits.Load()
		status, code, _ := gw.doProxied(t, c.method, c.path, tok)
		if status != c.want || code != c.code {
			t.Errorf("%s: %d %q, want %d %q", c.name, status, code, c.want, c.code)
		}
		if c.want == 403 && stub.backHits.Load() != before {
			t.Errorf("%s: a refused request reached the upstream", c.name)
		}
	}
	browser := gw.tokens["admin"]
	if status, _, proxied := gw.doProxied(t, "POST", "/api/admin/config/proposals/1/approve", browser); status != 200 || !proxied {
		t.Errorf("a browser admin approving = %d proxied=%v, want it untouched", status, proxied)
	}
}

func TestServiceAccountStillNeedsALiveAccount(t *testing.T) {
	stub := &cliStub{status: http.StatusUnauthorized, code: "token_revoked"}
	gw := buildPolicyGWWithUpstream(t, stub.handler)
	tok := gw.staff.sign(t, saClaims("live_ops", "jr", &authn.Scope{Ch: []string{"dev"}}))
	status, code, _ := gw.doProxied(t, "GET", "/api/admin/config/namespaces", tok)
	if status != http.StatusUnauthorized || code != "token_revoked" {
		t.Errorf("revoked service account = %d %q, want 401 token_revoked (admin-auth's answer reaches the caller)", status, code)
	}
}

func TestMCPRouteExistsOnlyWithItsUpstream(t *testing.T) {
	without := buildPolicyGWWithUpstream(t, nil)
	if status, _, _ := without.doProxied(t, "POST", "/mcp", ""); status != http.StatusNotFound {
		t.Errorf("/mcp without the agent profile = %d, want 404", status)
	}
	stub := &cliStub{status: http.StatusOK}
	with := buildPolicyGWFull(t, map[string]string{"GATEWAY_DEV_UPSTREAM_MCP_URL": "on"}, stub.handler)
	// Public: no staff token is verified here; the MCP service holds the secret.
	if status, _, proxied := with.doProxied(t, "POST", "/mcp", ""); status != http.StatusOK || !proxied {
		t.Errorf("/mcp with the agent profile = %d proxied=%v, want 200 proxied", status, proxied)
	}
}
