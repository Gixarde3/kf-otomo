package main

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/authn"
)

// Agent hand-off tokens through the production wiring: verified and role-checked like
// any staff token, then admitted only when admin-auth's /admin-auth/me says the token
// is still live (internal/authn/clicheck.go). The stub upstream stands in for every
// service and answers /admin-auth/me from meStatus/meCode.

type cliStub struct {
	mu       sync.Mutex
	status   int
	code     string
	meHits   atomic.Int64
	backHits atomic.Int64
}

func (s *cliStub) set(status int, code string) {
	s.mu.Lock()
	s.status, s.code = status, code
	s.mu.Unlock()
}

func (s *cliStub) handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/admin-auth/me" {
		s.meHits.Add(1)
		s.mu.Lock()
		status, code := s.status, s.code
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if code != "" {
			_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"x"}}`))
		} else {
			_, _ = w.Write([]byte(`{"id":"staff-1","roles":["viewer"]}`))
		}
		return
	}
	s.backHits.Add(1)
	w.WriteHeader(http.StatusOK)
}

func cliClaims(role, jti string) authn.Claims {
	c := policyStaffClaims(role)
	c.CLI = true
	c.Agent = "test-agent"
	c.ID = jti
	return c
}

func TestCLIToken_RoleEnforcementIsIdenticalToABrowserToken(t *testing.T) {
	stub := &cliStub{status: http.StatusOK}
	gw := buildPolicyGWWithUpstream(t, stub.handler)

	viewer := gw.staff.sign(t, cliClaims("viewer", "jti-viewer"))
	browserViewer := gw.tokens["viewer"]

	// The same bars, for the same role, through every staff route.
	for _, r := range staffRoutes() {
		bStatus, bCode, _ := gw.doProxied(t, probeMethod(r), probePath(r), browserViewer)
		cStatus, cCode, _ := gw.doProxied(t, probeMethod(r), probePath(r), viewer)
		if bStatus != cStatus || bCode != cCode {
			t.Errorf("%s %s: browser viewer %d %q, cli viewer %d %q", r.Method, r.Pattern, bStatus, bCode, cStatus, cCode)
		}
	}
	// One /me per token per cache window, however many routes it touched; a browser
	// token never asks.
	if got := stub.meHits.Load(); got != 1 {
		t.Errorf("/admin-auth/me was asked %d times, want 1 (cached)", got)
	}
}

func TestCLIToken_RevokedOrDemotedIsRefusedAndNeverProxied(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
	}{
		{"token_revoked", http.StatusUnauthorized},
		{"role_changed", http.StatusUnauthorized},
		{"invalid_token", http.StatusUnauthorized},
	} {
		stub := &cliStub{status: http.StatusUnauthorized, code: tc.code}
		gw := buildPolicyGWWithUpstream(t, stub.handler)
		tok := gw.staff.sign(t, cliClaims("admin", "jti-"+tc.code))
		status, code, _ := gw.doProxied(t, http.MethodGet, "/api/admin/config/namespaces", tok)
		if status != tc.status || code != tc.code {
			t.Errorf("%s: %d %q, want %d %q", tc.code, status, code, tc.status, tc.code)
		}
		if stub.backHits.Load() != 0 {
			t.Errorf("%s: a refused agent token reached the upstream", tc.code)
		}
	}
}

func TestCLIToken_FailsClosedWhenAdminAuthCannotAnswer(t *testing.T) {
	stub := &cliStub{status: http.StatusInternalServerError, code: "internal_error"}
	gw := buildPolicyGWWithUpstream(t, stub.handler)
	tok := gw.staff.sign(t, cliClaims("viewer", "jti-down"))

	for i := 0; i < 2; i++ {
		status, code, _ := gw.doProxied(t, http.MethodGet, "/api/admin/config/namespaces", tok)
		if status != http.StatusServiceUnavailable || code != "token_check_unavailable" {
			t.Fatalf("try %d: %d %q, want 503 token_check_unavailable", i, status, code)
		}
	}
	if stub.meHits.Load() != 2 {
		t.Errorf("an unavailable answer was cached: /me asked %d times, want 2", stub.meHits.Load())
	}
	if stub.backHits.Load() != 0 {
		t.Error("an unchecked agent token reached the upstream")
	}

	// Once admin-auth answers again, the token works.
	stub.set(http.StatusOK, "")
	if status, _, proxied := gw.doProxied(t, http.MethodGet, "/api/admin/config/namespaces", tok); status != http.StatusOK || !proxied {
		t.Errorf("after recovery: %d proxied=%v", status, proxied)
	}
}
