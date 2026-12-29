package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/server"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

// Google and generic OAuth sign-in, linking and unlinking through the real server and
// the real providers, against a fake identity provider and an in-memory store that
// follows design/21 §5.2 and §5.4. These need no database, so they run everywhere; the
// SQL behind the same routes is covered by the Postgres tests (steam_e2e_test.go,
// internal/store), which exercise the same store methods for every method name.

const (
	rtGoogleClient = "rt-google-client"
	rtGoogleSecret = "GOCSPX-route-test-secret"
	rtDiscordSec   = "discord-route-test-secret"
	rtVerifier     = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ0123456789"
	rtRedirect     = "http://127.0.0.1:41234/"
)

// fakeIdP serves a token endpoint, a JWKS and a Discord-style userinfo. A code is single
// use and was registered for a subject, as at a real provider.
type fakeIdP struct {
	mu        sync.Mutex
	key       *rsa.PrivateKey
	codes     map[string]string // code -> subject
	used      map[string]bool
	calls     int
	clientID  string
	redirects []string // the redirect_uri of every token request, as received
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeIdP{key: k, codes: map[string]string{}, used: map[string]bool{}}
}

func (f *fakeIdP) code(t *testing.T, sub string) string {
	t.Helper()
	raw := make([]byte, 12)
	_, _ = rand.Read(raw)
	c := "code-" + base64.RawURLEncoding.EncodeToString(raw)
	f.mu.Lock()
	f.codes[c] = sub
	f.mu.Unlock()
	return c
}

func (f *fakeIdP) callCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func (f *fakeIdP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/google/token", "/discord/token":
		f.calls++
		_ = r.ParseForm()
		secret := rtGoogleSecret
		if strings.HasPrefix(r.URL.Path, "/discord") {
			secret = rtDiscordSec
		}
		sub, ok := f.codes[r.PostForm.Get("code")]
		f.redirects = append(f.redirects, r.PostForm.Get("redirect_uri"))
		redirectOK := r.PostForm.Get("redirect_uri") == rtRedirect || r.PostForm.Get("redirect_uri") == "https://game.example/oauth/cb"
		switch {
		case r.PostForm.Get("client_secret") != secret:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		case !ok || !redirectOK || f.used[r.PostForm.Get("code")] || r.PostForm.Get("code_verifier") != rtVerifier:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		default:
			f.used[r.PostForm.Get("code")] = true
			if strings.HasPrefix(r.URL.Path, "/discord") {
				_, _ = w.Write([]byte(`{"access_token":"at-` + sub + `","token_type":"Bearer"}`))
				return
			}
			tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"iss": "https://accounts.google.com", "aud": rtGoogleClient, "azp": rtGoogleClient, "sub": sub,
				"iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(),
			})
			tok.Header["kid"] = "rt-key"
			signed, _ := tok.SignedString(f.key)
			b, _ := json.Marshal(map[string]string{"id_token": signed, "access_token": "unused"})
			_, _ = w.Write(b)
		}
	case "/discord/userinfo":
		f.calls++
		sub := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer at-")
		_, _ = w.Write([]byte(`{"id":"` + sub + `"}`))
	case "/certs":
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "rt-key", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes()),
		}}})
	default:
		http.NotFound(w, r)
	}
}

// memAuth is the account store in memory: one binding per (method, external id), the
// one-per-method and last-identity rules, single-use keys, and every other family
// revoked on unlink.
type memAuth struct {
	mu       sync.Mutex
	owner    map[[2]string]string // (method, external) -> account
	hints    map[[2]string]string
	accounts map[string]bool
	events   []string // "method:outcome"
	seen     map[string]bool
	revoked  map[string][]string // account -> kept family of each unlink
}

func newMemAuth() *memAuth {
	return &memAuth{owner: map[[2]string]string{}, hints: map[[2]string]string{}, accounts: map[string]bool{},
		seen: map[string]bool{}, revoked: map[string][]string{}}
}

func (m *memAuth) Login(_ context.Context, in store.LoginInput) (store.LoginResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if in.SingleUse != nil {
		k := in.SingleUse.Method + string(in.SingleUse.Hash)
		if m.seen[k] {
			return store.LoginResult{Replayed: true}, nil
		}
		m.seen[k] = true
	}
	key := [2]string{in.Method, in.ExternalID}
	acct, ok := m.owner[key]
	created := false
	if !ok {
		acct = uuid.New().String()
		m.owner[key], m.accounts[acct] = acct, true
		if in.DisplayHint != "" {
			m.hints[key] = in.DisplayHint
		}
		created = true
	}
	m.events = append(m.events, in.Method+":ok")
	return store.LoginResult{AccountID: acct, FamilyID: uuid.New().String(), Created: created}, nil
}

func (m *memAuth) RecordLoginEvent(_ context.Context, ev store.LoginEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev.Method+":"+ev.Outcome)
	return nil
}

func (m *memAuth) ListIdentities(_ context.Context, account string) ([]store.Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Identity
	for k, a := range m.owner {
		if a == account {
			id := store.Identity{Method: k[0], LinkedAt: time.Now()}
			if h, ok := m.hints[k]; ok {
				id.DisplayHint = &h
			}
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Method < out[j].Method })
	return out, nil
}

func (m *memAuth) LinkIdentity(_ context.Context, in store.LinkInput) (store.LinkOutcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if in.SingleUse != nil {
		k := in.SingleUse.Method + string(in.SingleUse.Hash)
		if m.seen[k] {
			return store.LinkReplayed, nil
		}
		m.seen[k] = true
	}
	if !m.accounts[in.AccountID] {
		return store.LinkNoAccount, nil
	}
	key := [2]string{in.Method, in.ExternalID}
	if a, ok := m.owner[key]; ok {
		if a == in.AccountID {
			m.events = append(m.events, store.LinkEventMethod(in.Method)+":ok")
			return store.LinkAlreadyLinked, nil
		}
		return store.LinkTaken, nil
	}
	for k, a := range m.owner {
		if a == in.AccountID && k[0] == in.Method {
			return store.LinkMethodTaken, nil
		}
	}
	m.owner[key] = in.AccountID
	if in.DisplayHint != "" {
		m.hints[key] = in.DisplayHint
	}
	m.events = append(m.events, store.LinkEventMethod(in.Method)+":ok")
	return store.LinkAdded, nil
}

func (m *memAuth) UnlinkIdentity(_ context.Context, in store.UnlinkInput) (store.UnlinkResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.accounts[in.AccountID] {
		return store.UnlinkResult{Outcome: store.UnlinkNoAccount}, nil
	}
	total, of := 0, 0
	for k, a := range m.owner {
		if a == in.AccountID {
			total++
			if k[0] == in.Method {
				of++
			}
		}
	}
	switch {
	case of == 0:
		return store.UnlinkResult{Outcome: store.UnlinkNotLinked}, nil
	case of == total:
		return store.UnlinkResult{Outcome: store.UnlinkLast}, nil
	}
	for k, a := range m.owner {
		if a == in.AccountID && k[0] == in.Method {
			delete(m.owner, k)
		}
	}
	m.revoked[in.AccountID] = append(m.revoked[in.AccountID], in.KeepFamily)
	m.events = append(m.events, store.UnlinkEventMethod(in.Method)+":ok")
	return store.UnlinkResult{Outcome: store.UnlinkRemoved}, nil
}

type oauthRig struct {
	h    *harness
	idp  *fakeIdP
	mem  *memAuth
	logs *syncBuffer
}

// newOAuthRig wires Google and a Discord-style generic provider to the fake. mutate may
// change the server config.
func newOAuthRig(t *testing.T, mutate func(*config.Config), discordConfigured bool) *oauthRig {
	t.Helper()
	pub, priv, err := token.Generate()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := token.BuildJWKS([]token.PublicKey{{Kid: "rt", Key: ed25519.PublicKey(pub)}})
	if err != nil {
		t.Fatal(err)
	}
	jwks := &token.JWKSCache{}
	jwks.Swap(raw)

	idp := newFakeIdP(t)
	srv := httptest.NewServer(idp)
	t.Cleanup(srv.Close)

	cfg := serverTestConfig()
	cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	cfg.CreateQuotaPerIPHour = 0
	if mutate != nil {
		mutate(&cfg)
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mem := newMemAuth()

	secret := ""
	if discordConfigured {
		secret = rtDiscordSec
	}
	discord := identity.NewOAuth(identity.OAuthSettings{
		Method: "discord", Label: "Discord", ClientID: "discord-client", ClientSecret: secret,
		TokenURL: srv.URL + "/discord/token", UserinfoURL: srv.URL + "/discord/userinfo",
		RedirectURIs: []string{"https://game.example/oauth/cb"}, Timeout: 2 * time.Second,
	}, nil, log)

	h := newHarnessWith(t, cfg, server.Deps{
		JWKS: jwks,
		Signer: &token.Signer{Kid: "rt", PrivateKey: priv, Issuer: "https://auth.otomo.internal",
			Audience: "otomo:player", TTL: 15 * time.Minute},
		Logins: mem, Refresh: stubRefresh{}, Identities: mem,
		Google: identity.NewGoogle(rtGoogleClient, rtGoogleSecret, srv.URL+"/google/token", srv.URL+"/certs", 2*time.Second, nil, log),
		OAuth:  []*identity.OAuth{discord},
		Pepper: testPepper(t), Logger: log,
	})
	h.logs = logs
	return &oauthRig{h: h, idp: idp, mem: mem, logs: logs}
}

func (r *oauthRig) do(t *testing.T, method, path, body, bearer string) (int, http.Header, string, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, r.h.public+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	return resp.StatusCode, resp.Header, env.Error.Code, raw
}

func codeJSON(code, redirect string) string {
	b, _ := json.Marshal(map[string]string{"code": code, "code_verifier": rtVerifier, "redirect_uri": redirect})
	return string(b)
}

func (r *oauthRig) signIn(t *testing.T, path, code, redirect string) (session, string) {
	t.Helper()
	status, _, ecode, raw := r.do(t, http.MethodPost, path, codeJSON(code, redirect), "")
	if status != http.StatusOK {
		t.Fatalf("POST %s = %d %s %s", path, status, ecode, raw)
	}
	var s session
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s, subjectOf(t, s.AccessToken)
}

func (r *oauthRig) metrics(t *testing.T) string {
	t.Helper()
	_, _, body := get(t, r.h.metrics+"/metrics")
	return body
}

// A device account, signed in through the in-memory store directly (the device login is
// not what these tests are about), with a bearer token the server will accept.
func (r *oauthRig) deviceAccount(t *testing.T) (account, bearer string) {
	t.Helper()
	status, _, code, raw := r.do(t, http.MethodPost, "/auth/anonymous", `{"device_id":"`+newDeviceID(t)+`"}`, "")
	if status != 200 {
		t.Fatalf("device login = %d %s", status, code)
	}
	var s session
	_ = json.Unmarshal(raw, &s)
	return subjectOf(t, s.AccessToken), s.AccessToken
}

func TestGoogleSignInCreatesThenFindsTheSameAccountAndCodesAreSingleUse(t *testing.T) {
	r := newOAuthRig(t, nil, true)
	sub := "1101" + strings.Repeat("7", 17)
	first, account := r.signIn(t, "/auth/google", r.idp.code(t, sub), rtRedirect)
	if first.AccessToken == "" || first.RefreshToken == "" || first.ExpiresIn != 900 || first.SchemaVersion != 1 {
		t.Errorf("login body = %+v", first)
	}
	if got := r.idp.redirects; len(got) != 1 || got[0] != rtRedirect {
		t.Errorf("redirect_uri forwarded to the provider = %v, want exactly [%s]", got, rtRedirect)
	}
	_, again := r.signIn(t, "/auth/google", r.idp.code(t, sub), rtRedirect)
	if again != account {
		t.Errorf("the same Google subject is two accounts: %s %s", account, again)
	}
	_, other := r.signIn(t, "/auth/google", r.idp.code(t, "another-sub"), rtRedirect)
	if other == account {
		t.Error("two Google subjects are one account")
	}
	// A used code is refused by Google, and Auth answers the one code for it.
	used := r.idp.code(t, sub)
	r.signIn(t, "/auth/google", used, rtRedirect)
	status, _, code, _ := r.do(t, http.MethodPost, "/auth/google", codeJSON(used, rtRedirect), "")
	if status != 401 || code != "invalid_credential" {
		t.Errorf("a replayed code = %d %s", status, code)
	}
	m := r.metrics(t)
	for _, want := range []string{
		`auth_provider_checks_total{method="google",result="ok"} 4`,
		`auth_provider_checks_total{method="google",result="invalid"} 1`,
		`auth_provider_checks_total{method="discord",result="ok"} 0`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
}

func TestOAuthRefusesRedirectsOutsideTheAllowListBeforeCallingTheProvider(t *testing.T) {
	r := newOAuthRig(t, nil, true)
	for _, c := range []struct{ path, uri string }{
		{"/auth/google", "https://evil.example/cb"},
		{"/auth/google", "http://localhost:41234/"},
		{"/auth/google", "http://127.0.0.1:41234/?next=https://evil.example"},
		{"/auth/oauth/discord", "http://127.0.0.1:41234/"}, // loopback not enabled for it
		{"/auth/oauth/discord", "https://game.example/oauth/cb/../evil"},
	} {
		status, _, code, _ := r.do(t, http.MethodPost, c.path, codeJSON(r.idp.code(t, "x"), c.uri), "")
		if status != 400 || code != "invalid_redirect_uri" {
			t.Errorf("%s %s = %d %s", c.path, c.uri, status, code)
		}
	}
	if r.idp.callCount() != 0 {
		t.Errorf("the provider was called %d times for a refused redirect", r.idp.callCount())
	}
}

func TestGenericProviderSignInRouteAndUnknownOrUnconfiguredProviders(t *testing.T) {
	r := newOAuthRig(t, nil, true)
	_, account := r.signIn(t, "/auth/oauth/discord", r.idp.code(t, "80351110224678912"), "https://game.example/oauth/cb")
	_, again := r.signIn(t, "/auth/oauth/discord", r.idp.code(t, "80351110224678912"), "https://game.example/oauth/cb")
	if account != again {
		t.Error("the same Discord id is two accounts")
	}
	// Every name that is not a configured provider is exactly 404, authenticated or not.
	for _, p := range []string{"/auth/oauth/twitter", "/auth/oauth/Discord", "/auth/oauth/..%2fgoogle", "/auth/identities/oauth/nope"} {
		if status, _, code, _ := r.do(t, http.MethodPost, p, codeJSON("c", rtRedirect), ""); status != http.StatusNotFound || code != "not_found" {
			t.Errorf("%s = %d %s, want 404 not_found", p, status, code)
		}
	}
	status, _, code, _ := r.do(t, http.MethodPost, "/auth/oauth/twitter", codeJSON("c", rtRedirect), "")
	if status != 404 || code != "not_found" {
		t.Errorf("unknown provider = %d %s", status, code)
	}

	off := newOAuthRig(t, nil, false)
	status, _, code, _ = off.do(t, http.MethodPost, "/auth/oauth/discord", codeJSON(off.idp.code(t, "x"), "https://game.example/oauth/cb"), "")
	if status != 503 || code != "provider_not_configured" {
		t.Errorf("an unconfigured generic provider = %d %s", status, code)
	}
}

func TestUnconfiguredGoogleAnswers503OnBothRoutes(t *testing.T) {
	r := newOAuthRig(t, nil, true)
	pub, priv, _ := token.Generate()
	_ = pub
	_ = priv
	h := newHarnessWith(t, serverTestConfig(), server.Deps{
		JWKS: emptyJWKS{}, Logins: stubLogins{id: uuid.New().String()}, Refresh: stubRefresh{}, Identities: newMemAuth(),
		Pepper: testPepper(t), Signer: &token.Signer{Kid: "x", PrivateKey: priv, Issuer: "https://auth.otomo.internal", Audience: "otomo:player", TTL: time.Minute},
	})
	for _, path := range []string{"/auth/google", "/auth/oauth/discord"} {
		resp, err := http.Post(h.public+path, "application/json", strings.NewReader(codeJSON("c", rtRedirect)))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		want := 503
		if strings.Contains(path, "oauth") {
			want = 404 // no generic provider is configured at all
		}
		if resp.StatusCode != want {
			t.Errorf("%s = %d, want %d", path, resp.StatusCode, want)
		}
	}
	_ = r
}

func TestLinkUnlinkAndMergeRulesOverTheRoutes(t *testing.T) {
	r := newOAuthRig(t, nil, true)
	account, bearer := r.deviceAccount(t)
	sub := "google-sub-0001234"

	// Link: a credential only, the list comes back with the display hint.
	status, _, code, raw := r.do(t, http.MethodPost, "/auth/identities/google", codeJSON(r.idp.code(t, sub), rtRedirect), bearer)
	if status != 200 {
		t.Fatalf("link = %d %s %s", status, code, raw)
	}
	var list identitiesBody
	_ = json.Unmarshal(raw, &list)
	if list.methods() != "device,google" || list.Identities[1].DisplayHint == nil || *list.Identities[1].DisplayHint != "1234" {
		t.Errorf("identities = %s", raw)
	}
	if strings.Contains(string(raw), sub) {
		t.Error("the identity list carries the provider subject, not only its hint")
	}
	// Linking the same identity again is a no-op 200.
	if status, _, _, _ = r.do(t, http.MethodPost, "/auth/identities/google", codeJSON(r.idp.code(t, sub), rtRedirect), bearer); status != 200 {
		t.Errorf("relinking the same identity = %d", status)
	}
	// A second, different Google identity on this account is refused.
	status, _, code, _ = r.do(t, http.MethodPost, "/auth/identities/google", codeJSON(r.idp.code(t, "a-different-sub"), rtRedirect), bearer)
	if status != 409 || code != "method_already_linked" {
		t.Errorf("a second google identity = %d %s", status, code)
	}
	// Another account cannot take it: no merge.
	_, bearer2 := r.deviceAccount(t)
	status, _, code, _ = r.do(t, http.MethodPost, "/auth/identities/google", codeJSON(r.idp.code(t, sub), rtRedirect), bearer2)
	if status != 409 || code != "identity_taken" {
		t.Errorf("an identity on another account = %d %s", status, code)
	}
	// A failed credential on a link is 422 (never a 401, which would sign the player out).
	status, _, code, _ = r.do(t, http.MethodPost, "/auth/identities/google", codeJSON("not-a-real-code", rtRedirect), bearer)
	if status != 422 || code != "invalid_credential" {
		t.Errorf("a bad credential on a link = %d %s", status, code)
	}
	// Linking needs a bearer, and a body that is only an external id is not a link.
	if status, _, code, _ = r.do(t, http.MethodPost, "/auth/identities/google", codeJSON(r.idp.code(t, "z"), rtRedirect), ""); status != 401 {
		t.Errorf("link without a bearer = %d %s", status, code)
	}
	status, _, code, _ = r.do(t, http.MethodPost, "/auth/identities/google", `{"external_id":"`+sub+`"}`, bearer2)
	if status != 400 || code != "validation_failed" {
		t.Errorf("a link by external id = %d %s", status, code)
	}
	// A generic provider links alongside.
	status, _, _, raw = r.do(t, http.MethodPost, "/auth/identities/oauth/discord", codeJSON(r.idp.code(t, "98765432109876543"), "https://game.example/oauth/cb"), bearer)
	_ = json.Unmarshal(raw, &list)
	if status != 200 || list.methods() != "device,discord,google" {
		t.Errorf("link discord = %d %s", status, raw)
	}

	// Unlink: allowed while another method remains, a no-op for one not linked, 409 for the last.
	for _, m := range []string{"google", "discord"} {
		if status, _, code, _ = r.do(t, http.MethodDelete, "/auth/identities/"+m, "", bearer); status != 204 {
			t.Errorf("unlink %s = %d %s", m, status, code)
		}
	}
	if status, _, _, _ = r.do(t, http.MethodDelete, "/auth/identities/google", "", bearer); status != 204 {
		t.Errorf("unlinking a method not linked = %d", status)
	}
	status, _, code, _ = r.do(t, http.MethodDelete, "/auth/identities/device", "", bearer)
	if status != 409 || code != "last_identity" {
		t.Errorf("unlinking the last identity = %d %s", status, code)
	}
	if status, _, code, _ = r.do(t, http.MethodDelete, "/auth/identities/Not%20A%20Method", "", bearer); status != 400 || code != "invalid_method" {
		t.Errorf("a malformed method = %d %s", status, code)
	}
	if got := r.mem.revoked[account]; len(got) != 2 {
		t.Errorf("unlink revoked other sessions %d times, want 2 (once per removal)", len(got))
	}

	// Unlinking a method the account never had is a no-op: no audit row for a made-up name.
	if status, _, _, _ = r.do(t, http.MethodDelete, "/auth/identities/madeupname", "", bearer); status != 204 {
		t.Errorf("unlinking a made-up method = %d", status)
	}
	for _, e := range r.mem.events {
		if strings.Contains(e, "madeupname") {
			t.Errorf("an audit event was written for a method the account never had: %s", e)
		}
	}

	// The audit trail names every attempt, with no credential in it.
	joined := strings.Join(r.mem.events, " ")
	for _, want := range []string{"link:google:ok", "link:google:invalid", "unlink:google:ok", "unlink:device:invalid", "link:discord:ok"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no audit event %s in %s", want, joined)
		}
	}
}

func TestMetricsStayLowCardinality(t *testing.T) {
	r := newOAuthRig(t, nil, true)
	_, bearer := r.deviceAccount(t)
	for _, m := range []string{"removedprovider", "zzzz", "abc123"} {
		r.do(t, http.MethodDelete, "/auth/identities/"+m, "", bearer)
	}
	body := r.metrics(t)
	if strings.Contains(body, "removedprovider") || strings.Contains(body, `method="zzzz"`) || strings.Contains(body, `method="abc123"`) {
		t.Error("a request-chosen method became a metric label")
	}
	if !strings.Contains(body, `auth_identity_changes_total{action="unlink",method="other",result="ok"} 3`) {
		t.Errorf("unknown methods are not counted as other:\n%s", grepLines(body, "auth_identity_changes_total"))
	}
	for _, want := range []string{`method="discord"`, `method="google"`, `method="steam"`} {
		if !strings.Contains(body, want) {
			t.Errorf("no series for %s from the first scrape", want)
		}
	}
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func TestGoogleRoutesAreRateLimitedPerAddressAndShareOneBudget(t *testing.T) {
	r := newOAuthRig(t, func(c *config.Config) { c.ProviderRatePerMinute, c.ProviderRateBurst = 1, 2 }, true)
	r.signIn(t, "/auth/google", r.idp.code(t, "s1"), rtRedirect)
	r.signIn(t, "/auth/oauth/discord", r.idp.code(t, "s2"), "https://game.example/oauth/cb")
	calls := r.idp.callCount()
	status, header, code, _ := r.do(t, http.MethodPost, "/auth/google", codeJSON(r.idp.code(t, "s3"), rtRedirect), "")
	if status != 429 || code != "rate_limit_exceeded" || header.Get("Retry-After") == "" {
		t.Errorf("third request = %d %s", status, code)
	}
	if r.idp.callCount() != calls {
		t.Error("a rate-limited request reached the provider")
	}
	if !strings.Contains(r.metrics(t), `auth_provider_checks_total{method="google",result="rate_limited"} 1`) {
		t.Error("the refusal is not counted")
	}
}

// No log line, metric or error body carries a code, a verifier, a secret, a provider
// subject, an ID token or an issued token (design/21 §6).
func TestLogsNeverCarryCodesSecretsSubjectsOrTokens(t *testing.T) {
	r := newOAuthRig(t, nil, true)
	sub := "SUBJECT-MUST-NOT-BE-LOGGED-98765"
	code := r.idp.code(t, sub)
	signed, _ := r.signIn(t, "/auth/google", code, rtRedirect)
	var bodies []string
	keep := func(status int, _ http.Header, _ string, raw []byte) {
		if status >= 400 {
			bodies = append(bodies, string(raw))
		}
	}
	keep(r.do(t, http.MethodPost, "/auth/google", codeJSON(code, rtRedirect), ""))
	keep(r.do(t, http.MethodPost, "/auth/google", codeJSON("bad-"+code, "https://evil.example/cb"), ""))
	keep(r.do(t, http.MethodPost, "/auth/google", codeJSON("bad2-"+code, rtRedirect), ""))
	_, bearer := r.deviceAccount(t)
	keep(r.do(t, http.MethodPost, "/auth/identities/google", codeJSON(code, rtRedirect), bearer))
	keep(r.do(t, http.MethodPost, "/auth/identities/oauth/discord", codeJSON(r.idp.code(t, sub), rtRedirect), bearer))
	r.do(t, http.MethodDelete, "/auth/identities/google", "", bearer)

	ru, _ := url.Parse(rtRedirect)
	port := ru.Port()
	haystack := r.logs.String() + "\n" + r.metrics(t) + "\n" + strings.Join(bodies, "\n")
	for name, secret := range map[string]string{
		"code": code, "verifier": rtVerifier, "google client secret": rtGoogleSecret, "discord client secret": rtDiscordSec,
		"subject": sub, "access token": signed.AccessToken, "refresh token": signed.RefreshToken, "redirect port": ":" + port,
		"redirect uri": rtRedirect, "id_token": "eyJ",
	} {
		if strings.Contains(haystack, secret) {
			t.Errorf("%s appears in the logs, /metrics or an error body: %s", name, grepLines(haystack, secret))
		}
	}
}
