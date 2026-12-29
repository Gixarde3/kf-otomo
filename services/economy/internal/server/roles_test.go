package server_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// recordingClaims is a claim writer that remembers every row it was asked for, so a test can tell
// a refusal by the guard (nothing recorded) from a refusal by the handler.
type recordingClaims struct {
	mu  sync.Mutex
	got []store.MatchClaim
}

func (c *recordingClaims) ObserveMatch(_ context.Context, m store.MatchClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, m)
	return nil
}

func (c *recordingClaims) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.got)
}

// post performs one POST with a JSON body and returns the status and body.
func post(t *testing.T, url, authHeader, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(raw)
}

const (
	matchesPath = api.InternalPrefix + "/matches"
	claimBody   = `{"match_id":"018f4a3e-1c2d-7abc-8def-0123456789cd","source":"allocator","player_ids":["` + playerID + `"]}`
)

// TestGuardsByRole is T1 at the listener: each internal route admits exactly the roles the design
// gives it, with real keys for every configured role and the real match-claim handler behind
// /matches. The game server asks for payouts and cannot write the claim that authorises one; the
// matchmaker writes claims and cannot ask for a payout. A refused claim reaches no store.
func TestGuardsByRole(t *testing.T) {
	claims := &recordingClaims{}
	r := startWith(t, map[string]http.Handler{
		http.MethodPost + " " + matchesPath: api.Matches(api.Deps{Claims: claims}),
	})
	gameserver := "Bearer " + r.keys[servicekey.RoleGameServer]
	matchmaker := "Bearer " + r.keys[servicekey.RoleMatchmaker]
	player := "Bearer " + signToken(t, r.priv, playerIssuer, playerAudience)

	cases := []struct {
		name   string
		path   string
		header string
		status int
		code   string
	}{
		{"gameserver on /matches", matchesPath, gameserver, http.StatusForbidden, "forbidden"},
		{"no key on /matches", matchesPath, "", http.StatusUnauthorized, "unauthorized"},
		{"player token on /matches", matchesPath, player, http.StatusUnauthorized, "unauthorized"},
		{"unknown key on /matches", matchesPath, "Bearer " + strings.Repeat("A", 43), http.StatusUnauthorized, "unauthorized"},
		{"gameserver on /loot", api.InternalPrefix + "/loot", gameserver, http.StatusOK, ""},
		{"gameserver on /grants", api.InternalPrefix + "/grants", gameserver, http.StatusOK, ""},
		{"matchmaker on /loot", api.InternalPrefix + "/loot", matchmaker, http.StatusForbidden, "forbidden"},
		{"matchmaker on /grants", api.InternalPrefix + "/grants", matchmaker, http.StatusForbidden, "forbidden"},
	}
	for _, tc := range cases {
		status, body := post(t, r.internal+tc.path, tc.header, claimBody)
		if status != tc.status {
			t.Errorf("%s: status = %d, want %d (%s)", tc.name, status, tc.status, body)
		}
		if tc.code != "" && !strings.Contains(body, `"`+tc.code+`"`) {
			t.Errorf("%s: body %q does not carry the code %q", tc.name, body, tc.code)
		}
	}
	if n := claims.count(); n != 0 {
		t.Fatalf("%d claims written by refused callers, want 0", n)
	}

	// The one caller that may write a claim does, and the handler, not the stub, answered.
	status, body := post(t, r.internal+matchesPath, matchmaker, claimBody)
	if status != http.StatusNoContent {
		t.Fatalf("matchmaker on /matches: status = %d, want 204 (%s)", status, body)
	}
	if n := claims.count(); n != 1 {
		t.Fatalf("claims written = %d after the matchmaker's call, want 1", n)
	}
}

// TestGuardsTheOwnershipRead: the one route chat may call answers a boolean about a
// possession, and chat may call nothing else. A game server may ask it too (it checks an equip
// against what the player holds); the matchmaker may not. A chat key on a payout route is refused,
// so the read stays a narrow question rather than an internal route everyone shares.
//
// It is a GET on a path with two UUID-shaped segments, so the case list carries the concrete
// path rather than reusing the claim body the POST cases post.
func TestGuardsTheOwnershipRead(t *testing.T) {
	r := start(t)
	owned := api.InternalPrefix + "/players/" + playerID + "/items/item.one"
	chat := "Bearer " + r.keys[servicekey.RoleChat]
	gameserver := "Bearer " + r.keys[servicekey.RoleGameServer]
	matchmaker := "Bearer " + r.keys[servicekey.RoleMatchmaker]

	call := func(t *testing.T, method, path, header, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, r.internal+path, strings.NewReader(body))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	cases := []struct {
		name   string
		method string
		path   string
		header string
		status int
		code   string
	}{
		{"chat on the ownership read", http.MethodGet, owned, chat, http.StatusOK, ""},
		{"no key on the ownership read", http.MethodGet, owned, "", http.StatusUnauthorized, "unauthorized"},
		{"gameserver on the ownership read", http.MethodGet, owned, gameserver, http.StatusOK, ""},
		{"matchmaker on the ownership read", http.MethodGet, owned, matchmaker, http.StatusForbidden, "forbidden"},
		{"chat on /grants", http.MethodPost, api.InternalPrefix + "/grants", chat, http.StatusForbidden, "forbidden"},
		{"chat on /loot", http.MethodPost, api.InternalPrefix + "/loot", chat, http.StatusForbidden, "forbidden"},
		{"chat on /matches", http.MethodPost, api.InternalPrefix + "/matches", chat, http.StatusForbidden, "forbidden"},
		{"chat on /consume", http.MethodPost, api.InternalPrefix + "/consume", chat, http.StatusForbidden, "forbidden"},
		{"chat on /progress", http.MethodPost, api.InternalPrefix + "/progress", chat, http.StatusForbidden, "forbidden"},
	}
	for _, tc := range cases {
		status, body := call(t, tc.method, tc.path, tc.header, claimBody)
		if status != tc.status {
			t.Errorf("%s: status = %d, want %d (%s)", tc.name, status, tc.status, body)
		}
		if tc.code != "" && !strings.Contains(body, `"`+tc.code+`"`) {
			t.Errorf("%s: body %q does not carry the code %q", tc.name, body, tc.code)
		}
	}
}

// TestGuardsClaimRouteIsOnlyOnTheInternalListener: the other two listeners do not carry the claim
// route at all, so no key, however privileged, reaches it there. The metrics listener has no
// authentication of any kind, which is why this matters.
func TestGuardsClaimRouteIsOnlyOnTheInternalListener(t *testing.T) {
	claims := &recordingClaims{}
	r := startWith(t, map[string]http.Handler{
		http.MethodPost + " " + matchesPath: api.Matches(api.Deps{Claims: claims}),
	})
	matchmaker := "Bearer " + r.keys[servicekey.RoleMatchmaker]

	for name, base := range map[string]string{"player": r.public, "metrics": r.metrics} {
		for _, header := range []string{"", matchmaker} {
			if status, body := post(t, base+matchesPath, header, claimBody); status != http.StatusNotFound {
				t.Errorf("%s listener, header %t: status = %d, want 404 (%s)", name, header != "", status, body)
			}
		}
	}
	if n := claims.count(); n != 0 {
		t.Fatalf("%d claims written through a listener that does not serve the route, want 0", n)
	}
}
