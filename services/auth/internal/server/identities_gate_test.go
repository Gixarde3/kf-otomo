package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/server"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
	"github.com/otomo-live/otomo/services/gatepolicy/enforcer"
)

// refusingIdentities fails any test that reaches the store: a request the gate refuses
// must never get that far.
type refusingIdentities struct{ calls *atomic.Int32 }

func (r refusingIdentities) ListIdentities(context.Context, string) ([]store.Identity, error) {
	r.calls.Add(1)
	return nil, nil
}
func (r refusingIdentities) LinkIdentity(context.Context, store.LinkInput) (store.LinkOutcome, error) {
	r.calls.Add(1)
	return store.LinkAdded, nil
}
func (r refusingIdentities) UnlinkIdentity(context.Context, store.UnlinkInput) (store.UnlinkResult, error) {
	r.calls.Add(1)
	return store.UnlinkResult{Outcome: store.UnlinkRemoved}, nil
}
func (r refusingIdentities) RecordLoginEvent(context.Context, store.LoginEvent) error { return nil }

// errorCode reads the COM-5 error code of resp and closes it; "" for a body without one.
func errorCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&env)
	return env.Error.Code
}

// identitiesGateHarness is gateHarness with the identities routes registered and Steam
// not configured, so a request the gate lets through gets the route's own answer:
// provider_not_configured for the sign-in, a bearer refusal for the rest.
func identitiesGateHarness(t *testing.T, m gatepolicy.Maintenance, logins, stores *atomic.Int32) *harness {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := enforcer.New(enforcer.Settings{ClientVersion: clientgate.ModeEnforce, Maintenance: enforcer.MaintenanceEnforce},
		enforcer.Deps{Now: func() time.Time { return insideIt }})
	if err != nil {
		t.Fatal(err)
	}
	gate.Set(*authGate(t, m))
	return newHarnessWith(t, serverTestConfig(), server.Deps{
		JWKS:       emptyJWKS{},
		Logins:     countingLogins{stubLogins{id: uuid.New().String()}, logins},
		Refresh:    stubRefresh{},
		Identities: refusingIdentities{stores},
		Pepper:     testPepper(t),
		Signer: &token.Signer{Kid: "test", PrivateKey: priv, Issuer: "https://auth.otomo.internal",
			Audience: "otomo:player", TTL: 15 * time.Minute},
		Gate: gate,
	})
}

// TestIdentityRoutesModeByClass is the mode by class table (02-ops-gates §10.1) for the
// routes design/21 adds, at Auth, for a direct call that bypassed the gateway. Sign-in and
// link are auth.login, so a hard window lets them through unless block_login is set, and
// block_login blocks them whatever is exempt (R22). Unlink is session.write, so a hard
// window closes it unless session.write is exempt, and block_login has no say over it. The list is auth.refresh and, like the
// session list, runs no gate. An old build is told to update on every gated route. A
// blocked request never reaches the login or identities store.
func TestIdentityRoutesModeByClass(t *testing.T) {
	type route struct{ method, path, body string }
	signIn := route{http.MethodPost, "/auth/steam", `{"ticket":"` + strings.Repeat("ab", 32) + `"}`}
	link := route{http.MethodPost, "/auth/identities/steam", `{"ticket":"` + strings.Repeat("ab", 32) + `"}`}
	unlink := route{http.MethodDelete, "/auth/identities/steam", ""}
	list := route{http.MethodGet, "/auth/identities", ""}

	// What a request the gate lets through answers with no token and Steam off.
	passed := map[route]string{
		signIn: "provider_not_configured",
		link:   "missing_token",
		unlink: "missing_token",
		list:   "missing_token",
	}
	const blocked = "maintenance"

	for name, c := range map[string]struct {
		m       gatepolicy.Maintenance
		version string
		want    map[route]string
	}{
		"no window": {noWindow(), "2.0.0", passed},
		// R22: without block_login a hard window lets a player sign in to read the notice,
		// and a link is an auth.login like the sign-in. Unlink closes with the service.
		"hard": {hardWindow(false), "2.0.0", map[route]string{
			signIn: passed[signIn], link: passed[link], unlink: blocked, list: passed[list]}},
		"hard, session.write exempt": {hardWindow(false, "session.write"), "2.0.0", passed},
		"hard and block_login": {hardWindow(true), "2.0.0", map[route]string{
			signIn: blocked, link: blocked, unlink: blocked, list: passed[list]}},
		"block_login beats an auth.login exemption": {hardWindow(true, "auth.login"), "2.0.0", map[route]string{
			signIn: blocked, link: blocked, unlink: blocked, list: passed[list]}},
		"block_login leaves an exempt unlink open": {hardWindow(true, "session.write"), "2.0.0", map[route]string{
			signIn: blocked, link: blocked, unlink: passed[unlink], list: passed[list]}},
		"an old build, no window": {noWindow(), "1.0.0", map[route]string{
			signIn: "client_outdated", link: "client_outdated", unlink: "client_outdated", list: passed[list]}},
	} {
		t.Run(name, func(t *testing.T) {
			var logins, stores atomic.Int32
			h := identitiesGateHarness(t, c.m, &logins, &stores)
			// Google and the generic OAuth routes are the same classes as Steam's, so each
			// gets its mirror's answer, except that what a passed request answers differs:
			// Google is not configured, and no generic provider is named at all (404).
			want := map[route]string{}
			for rt, w := range c.want {
				want[rt] = w
			}
			code := `{"code":"c","code_verifier":"` + strings.Repeat("v", 43) + `","redirect_uri":"http://127.0.0.1:41234/"}`
			mirror := func(from route, to route, passedAnswer string) {
				w := c.want[from]
				if w == passed[from] {
					w = passedAnswer
				}
				want[to] = w
			}
			mirror(signIn, route{http.MethodPost, "/auth/google", code}, "provider_not_configured")
			mirror(link, route{http.MethodPost, "/auth/identities/google", code}, "missing_token")
			mirror(signIn, route{http.MethodPost, "/auth/oauth/discord", code}, "not_found")
			mirror(link, route{http.MethodPost, "/auth/identities/oauth/discord", code}, "not_found")
			mirror(unlink, route{http.MethodDelete, "/auth/identities/google", ""}, "missing_token")
			for rt, want := range want {
				req, _ := http.NewRequest(rt.method, h.public+rt.path, strings.NewReader(rt.body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(clientgate.HeaderVersion, c.version)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				code := errorCode(t, resp)
				if code != want {
					t.Errorf("%s %s: %d %q, want %q", rt.method, rt.path, resp.StatusCode, code, want)
				}
			}
			if logins.Load() != 0 || stores.Load() != 0 {
				t.Errorf("a store was reached: %d logins, %d identity calls", logins.Load(), stores.Load())
			}
		})
	}
}
