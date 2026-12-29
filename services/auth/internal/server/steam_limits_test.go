package server_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/config"
)

// Auth's own per-address limit on the provider routes. Past the burst a
// request is 429 rate_limit_exceeded with Retry-After, Steam is not called and no audit
// row is written; another address is unaffected.
func TestSteamRoutesAreRateLimitedPerAddress(t *testing.T) {
	e := newSteamE2E(t, func(c *config.Config) { c.ProviderRatePerMinute, c.ProviderRateBurst = 1, 2 }, nil)
	client := randomClient()
	for range 2 {
		e.login(t, "/auth/steam", steamBody(e.steam.ticket(t, randomSteamID(t))), client)
	}
	calls := e.steam.callCount()
	status, header, code, _ := e.doHeaders(t, http.MethodPost, "/auth/steam", steamBody(e.steam.ticket(t, randomSteamID(t))), "", client)
	if status != 429 || code != "rate_limit_exceeded" || header.Get("Retry-After") == "" {
		t.Errorf("the third request = %d %s Retry-After %q, want 429 rate_limit_exceeded", status, code, header.Get("Retry-After"))
	}
	if e.steam.callCount() != calls {
		t.Error("a rate-limited request reached Steam")
	}
	// By the refused request's own id: other packages' tests write steam events to the
	// same database at the same time.
	if id := header.Get("X-Request-Id"); id == "" {
		t.Error("the 429 carries no X-Request-Id")
	} else if n := e.count(t, `SELECT count(*) FROM auth_login_event WHERE request_id = $1`, id); n != 0 {
		t.Errorf("a rate-limited request wrote %d audit rows", n)
	}
	e.login(t, "/auth/steam", steamBody(e.steam.ticket(t, randomSteamID(t))), randomClient())
	if !strings.Contains(e.metrics(t), `auth_provider_checks_total{method="steam",result="rate_limited"} 1`) {
		t.Error("/metrics did not count the rate-limited request")
	}
}

// 01-auth R12 for Steam: after every Steam path (sign-in, replay, refusal,
// Steam down, link, refused link, unlink), no log line, no /metrics sample and no error
// body carries a ticket, the publisher key, the SteamID or an issued token.
func TestLogsNeverCarrySteamTicketsKeysOrIDs(t *testing.T) {
	e := newSteamE2E(t, nil, nil)
	client := randomClient()
	steamID, otherID := randomSteamID(t), randomSteamID(t)
	ticket := e.steam.ticket(t, steamID)
	signIn, _ := e.login(t, "/auth/steam", steamBody(ticket), client)
	// Only refusals are searched: a successful link answers with the player's own
	// identities, whose display hint is their SteamID by design (design/21 §5.3).
	var bodies []string
	keep := func(status int, _ string, raw []byte) {
		if status >= 400 {
			bodies = append(bodies, string(raw))
		}
	}
	keep(e.do(t, http.MethodPost, "/auth/steam", steamBody(ticket), "", client))
	unknown := strings.Repeat("cd", 60)
	keep(e.do(t, http.MethodPost, "/auth/steam", steamBody(unknown), "", client))
	e.steam.setDown(true)
	down := e.steam.ticket(t, otherID)
	keep(e.do(t, http.MethodPost, "/auth/steam", steamBody(down), "", client))
	e.steam.setDown(false)
	device, _ := e.deviceLogin(t, client)
	linkTicket := e.steam.ticket(t, otherID)
	keep(e.do(t, http.MethodPost, "/auth/identities/steam", steamBody(linkTicket), device.AccessToken, client))
	takenTicket := e.steam.ticket(t, steamID)
	keep(e.do(t, http.MethodPost, "/auth/identities/steam", steamBody(takenTicket), device.AccessToken, client))
	keep(e.do(t, http.MethodDelete, "/auth/identities/steam", "", device.AccessToken, client))

	logs := e.h.logs.String()
	if !strings.Contains(logs, "invalid_credential") {
		t.Fatalf("no refusal was logged, so this test is not looking at the right lines:\n%s", logs)
	}
	secrets := map[string]string{
		"sign-in ticket":         ticket,
		"unknown ticket":         unknown,
		"ticket sent while down": down,
		"link ticket":            linkTicket,
		"taken ticket":           takenTicket,
		"publisher key":          e2eSteamKey,
		"SteamID":                steamID,
		"other SteamID":          otherID,
		"access token":           signIn.AccessToken,
		"refresh token":          signIn.RefreshToken,
		"device access token":    device.AccessToken,
	}
	places := map[string]string{"logs": logs, "/metrics": e.metrics(t), "error bodies": strings.Join(bodies, "\n")}
	if len(bodies) != 4 {
		t.Fatalf("collected %d error bodies, want 4 (replay, unknown, down, taken)", len(bodies))
	}
	for where, text := range places {
		for name, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("the %s contain the %s", where, name)
			}
		}
	}
}
