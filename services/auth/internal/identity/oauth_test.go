package identity_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
)

const (
	gClient   = "client-id.apps.example"
	gSecret   = "GOCSPX-supersecretvalue"
	gSub      = "110169484474386276334"
	gRedirect = "http://127.0.0.1:53682/"
	gCode     = "4/0AanotherCodeValue"
)

var gVerifier = strings.Repeat("v", 43)

type rsaTestKey struct {
	kid string
	key *rsa.PrivateKey
}

func newTestKey(t *testing.T, kid string) rsaTestKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return rsaTestKey{kid, k}
}

func (k rsaTestKey) jwk() map[string]string {
	return map[string]string{
		"kty": "RSA", "kid": k.kid, "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(k.key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.key.E)).Bytes()),
	}
}

// fakeIdP is a token endpoint, a userinfo endpoint and a JWKS endpoint in one server.
type fakeIdP struct {
	mu sync.Mutex

	tokenStatus int
	tokenBody   func(r *http.Request) string // default: {"id_token": idToken}
	idToken     string
	accessToken string
	tokenForms  []url.Values
	tokenDelay  time.Duration

	userinfoStatus int
	userinfoBody   string
	userinfoAuth   []string

	jwksStatus  int
	jwksKeys    []rsaTestKey
	jwksCache   string
	jwksFetches atomic.Int32
	jwksJunk    string
	jwksDelay   time.Duration
}

func (f *fakeIdP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/token":
		_ = r.ParseForm()
		f.tokenForms = append(f.tokenForms, r.PostForm)
		if f.tokenDelay > 0 {
			f.mu.Unlock()
			select {
			case <-time.After(f.tokenDelay):
			case <-r.Context().Done():
			}
			f.mu.Lock()
		}
		if f.tokenStatus != 0 {
			w.WriteHeader(f.tokenStatus)
		}
		if f.tokenBody != nil {
			_, _ = w.Write([]byte(f.tokenBody(r)))
			return
		}
		b, _ := json.Marshal(map[string]string{"id_token": f.idToken, "access_token": f.accessToken, "token_type": "Bearer"})
		_, _ = w.Write(b)
	case "/userinfo":
		f.userinfoAuth = append(f.userinfoAuth, r.Header.Get("Authorization"))
		if f.userinfoStatus != 0 {
			w.WriteHeader(f.userinfoStatus)
		}
		_, _ = w.Write([]byte(f.userinfoBody))
	case "/certs":
		f.jwksFetches.Add(1)
		if d := f.jwksDelay; d > 0 {
			f.mu.Unlock()
			time.Sleep(d)
			f.mu.Lock()
		}
		if f.jwksStatus != 0 {
			w.WriteHeader(f.jwksStatus)
			return
		}
		if f.jwksCache != "" {
			w.Header().Set("Cache-Control", f.jwksCache)
		}
		if f.jwksJunk != "" {
			_, _ = w.Write([]byte(f.jwksJunk))
			return
		}
		var keys []map[string]string
		for _, k := range f.jwksKeys {
			keys = append(keys, k.jwk())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	default:
		http.NotFound(w, r)
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var epoch = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

func signRS256(t *testing.T, k rsaTestKey, claims jwt.MapClaims, mutateHeader func(map[string]any)) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = k.kid
	if mutateHeader != nil {
		mutateHeader(tok.Header)
	}
	s, err := tok.SignedString(k.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func goodClaims() jwt.MapClaims {
	return jwt.MapClaims{
		"iss": "https://accounts.google.com", "aud": gClient, "azp": gClient, "sub": gSub,
		"iat": epoch.Add(-time.Minute).Unix(), "exp": epoch.Add(50 * time.Minute).Unix(),
	}
}

type googleRig struct {
	idp  *fakeIdP
	g    *identity.OAuth
	obs  *recordingObserver
	logs *bytes.Buffer
	key  rsaTestKey
	clk  *clock
}

// newGoogleRig points a Google provider at a fake. Its clock is the fake's, so tokens are
// issued and checked at the same instant.
func newGoogleRig(t *testing.T) *googleRig {
	t.Helper()
	key := newTestKey(t, "k1")
	idp := &fakeIdP{jwksKeys: []rsaTestKey{key}}
	srv := httptest.NewServer(idp)
	t.Cleanup(srv.Close)
	logs := &bytes.Buffer{}
	g := identity.NewGoogle(gClient, gSecret, srv.URL+"/token", srv.URL+"/certs", 2*time.Second, nil,
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	obs := &recordingObserver{}
	g.SetObserver(obs)
	clk := &clock{t: epoch}
	identity.SetOAuthClock(g, clk.now)
	return &googleRig{idp: idp, g: g, obs: obs, logs: logs, key: key, clk: clk}
}

func codeBody(code, verifier, redirect string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier, "redirect_uri": redirect})
	return b
}

func goodBody() json.RawMessage { return codeBody(gCode, gVerifier, gRedirect) }

func (r *googleRig) refusal(t *testing.T, err error, status int, code, check string) {
	t.Helper()
	var ref *identity.Refusal
	if !errors.As(err, &ref) {
		t.Fatalf("got %v, want a refusal %d %s/%s", err, status, code, check)
	}
	if ref.Status != status || ref.Code != code || ref.Check != check {
		t.Fatalf("refusal = %d %s/%s, want %d %s/%s", ref.Status, ref.Code, ref.Check, status, code, check)
	}
}

func TestGoogle_SignsInAndSendsThePKCEExchange(t *testing.T) {
	r := newGoogleRig(t)
	r.idp.idToken = signRS256(t, r.key, goodClaims(), nil)
	sub, err := r.g.Authenticate(context.Background(), goodBody())
	if err != nil {
		t.Fatal(err)
	}
	if sub.Method != "google" || sub.ExternalID != gSub || sub.DisplayHint != "6334" || sub.SingleUse != nil {
		t.Errorf("subject = %+v", sub)
	}
	form := r.idp.tokenForms[0]
	for k, want := range map[string]string{
		"grant_type": "authorization_code", "code": gCode, "code_verifier": gVerifier,
		"redirect_uri": gRedirect, "client_id": gClient, "client_secret": gSecret,
	} {
		if form.Get(k) != want {
			t.Errorf("token form %s = %q, want %q", k, form.Get(k), want)
		}
	}
	if form.Has("nonce") {
		t.Error("a nonce is sent: design/21 §3.2 sends none")
	}
	if got := r.obs.checks; len(got) != 1 || got[0] != "google:ok" {
		t.Errorf("checks = %v", got)
	}
}

func TestGoogle_BodyAndRedirectValidation(t *testing.T) {
	r := newGoogleRig(t)
	r.idp.idToken = signRS256(t, r.key, goodClaims(), nil)
	malformed := []json.RawMessage{
		json.RawMessage(`not json`),
		json.RawMessage(`{}`),
		json.RawMessage(`{"code":"x","code_verifier":"` + gVerifier + `"}`),
		codeBody("", gVerifier, gRedirect),
		codeBody(strings.Repeat("c", 2049), gVerifier, gRedirect),
		codeBody(gCode, strings.Repeat("v", 42), gRedirect),
		codeBody(gCode, strings.Repeat("v", 129), gRedirect),
		codeBody(gCode, strings.Repeat("v", 42)+"+", gRedirect),
		json.RawMessage(`{"code":1,"code_verifier":"1","redirect_uri":"x"}`),
	}
	for i, b := range malformed {
		if _, err := r.g.Authenticate(context.Background(), b); !errors.Is(err, identity.ErrMalformed) {
			t.Errorf("malformed %d: %v", i, err)
		}
	}
	badRedirects := []string{
		"", "http://localhost:53682/", "https://127.0.0.1:53682/", "http://127.0.0.1/", "http://127.0.0.1:80/",
		"http://127.0.0.1:1023/", "http://127.0.0.1:65536/", "http://127.0.0.1:0053682/", "http://user@127.0.0.1:53682/",
		"http://127.0.0.1:53682/?x=1", "http://127.0.0.1:53682/#f", "http://127.0.0.1:53682/?", "http://192.168.1.1:53682/",
		"http://127.0.0.1.evil.example:53682/", "http://evil.example:53682/", "https://evil.example/cb",
		"http://127.0.0.1:53682@evil.example/", `http://127.0.0.1:53682\@evil.example/`, "http://[::2]:53682/",
		"http://127.0.0.1:53682/ x", "javascript:alert(1)", "//127.0.0.1:53682/", "http://127.0.0.1:5368a/",
		"http://127.0.0.1:53682/" + strings.Repeat("a", 600),
	}
	for _, uri := range badRedirects {
		_, err := r.g.Authenticate(context.Background(), codeBody(gCode, gVerifier, uri))
		r.refusal(t, err, 400, "invalid_redirect_uri", "redirect_uri")
	}
	if len(r.idp.tokenForms) != 0 {
		t.Errorf("the provider was called %d times for requests refused before any outbound call", len(r.idp.tokenForms))
	}
	for _, uri := range []string{"http://127.0.0.1:1024/", "http://127.0.0.1:65535/cb/path", "http://[::1]:53682/"} {
		if _, err := r.g.Authenticate(context.Background(), codeBody(gCode, gVerifier, uri)); err != nil {
			t.Errorf("%s: %v", uri, err)
		}
	}
}

func TestGoogle_TokenEndpointFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   int
		code   string
		check  string
		result string
	}{
		{"5xx", 502, `{}`, 503, "provider_unavailable", "token_status", "google:unavailable"},
		{"429", 429, `{}`, 503, "provider_unavailable", "token_status", "google:unavailable"},
		{"redirect", 302, ``, 503, "provider_unavailable", "token_status", "google:unavailable"},
		{"401 client refused", 401, `{"error":"invalid_client"}`, 503, "provider_unavailable", "token_client_refused", "google:key_refused"},
		{"400 invalid_client", 400, `{"error":"invalid_client"}`, 503, "provider_unavailable", "token_client_refused", "google:key_refused"},
		{"invalid_grant", 400, `{"error":"invalid_grant"}`, 401, "invalid_credential", "token_rejected", "google:invalid"},
		{"403", 403, `{}`, 401, "invalid_credential", "token_rejected", "google:invalid"},
		{"200 not json", 200, `<html>`, 503, "provider_unavailable", "token_body", "google:unavailable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newGoogleRig(t)
			r.idp.tokenStatus = c.status
			r.idp.tokenBody = func(*http.Request) string { return c.body }
			_, err := r.g.Authenticate(context.Background(), goodBody())
			r.refusal(t, err, c.want, c.code, c.check)
			if got := r.obs.checks; len(got) != 1 || got[0] != c.result {
				t.Errorf("checks = %v, want %s", got, c.result)
			}
			if strings.Contains(r.logs.String(), gSecret) {
				t.Error("the client secret was logged")
			}
		})
	}
}

func TestGoogle_TimeoutAndNetworkErrorAreUnavailableAndLogNoURL(t *testing.T) {
	r := newGoogleRig(t)
	r.idp.tokenDelay = 3 * time.Second
	start := time.Now()
	_, err := r.g.Authenticate(context.Background(), goodBody())
	r.refusal(t, err, 503, "provider_unavailable", "token_timeout")
	if time.Since(start) > 2800*time.Millisecond {
		t.Errorf("the deadline did not bound the call: %v", time.Since(start))
	}

	dead := identity.NewGoogle(gClient, gSecret, "http://127.0.0.1:1/token?secretq=1", "http://127.0.0.1:1/certs", time.Second, nil, slog.New(slog.NewTextHandler(r.logs, nil)))
	_, err = dead.Authenticate(context.Background(), goodBody())
	r.refusal(t, err, 503, "provider_unavailable", "token_network")
	for _, leak := range []string{"secretq", "127.0.0.1:1", gCode, gVerifier, gSecret} {
		if strings.Contains(r.logs.String(), leak) {
			t.Errorf("log contains %q:\n%s", leak, r.logs)
		}
	}
}

func TestGoogle_TokenResponseIsSizeCapped(t *testing.T) {
	r := newGoogleRig(t)
	r.idp.tokenBody = func(*http.Request) string { return `{"id_token":"` + strings.Repeat("a", 70<<10) + `"}` }
	_, err := r.g.Authenticate(context.Background(), goodBody())
	r.refusal(t, err, 503, "provider_unavailable", "token_body")
}

func TestGoogle_IDTokenChecks(t *testing.T) {
	other := newTestKey(t, "k1") // same kid, a different private key
	cases := []struct {
		name  string
		token func(r *googleRig) string
		check string
	}{
		{"wrong signature", func(r *googleRig) string { return signRS256(t, other, goodClaims(), nil) }, "signature"},
		{"unknown kid", func(r *googleRig) string {
			return signRS256(t, r.key, goodClaims(), func(h map[string]any) { h["kid"] = "nope" })
		}, "signature"},
		{"no kid", func(r *googleRig) string {
			return signRS256(t, r.key, goodClaims(), func(h map[string]any) { delete(h, "kid") })
		}, "alg"},
		{"alg none", func(r *googleRig) string {
			tok := jwt.NewWithClaims(jwt.SigningMethodNone, goodClaims())
			tok.Header["kid"] = "k1"
			s, _ := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
			return s
		}, "alg"},
		{"alg HS256 with the public key as secret", func(r *googleRig) string {
			tok := jwt.NewWithClaims(jwt.SigningMethodHS256, goodClaims())
			tok.Header["kid"] = "k1"
			s, _ := tok.SignedString(r.key.key.N.Bytes())
			return s
		}, "alg"},
		{"alg RS512", func(r *googleRig) string {
			tok := jwt.NewWithClaims(jwt.SigningMethodRS512, goodClaims())
			tok.Header["kid"] = "k1"
			s, _ := tok.SignedString(r.key.key)
			return s
		}, "alg"},
		{"garbage", func(*googleRig) string { return "a.b.c" }, "alg"},
		{"empty", func(*googleRig) string { return "" }, "id_token"},
		{"wrong issuer", func(r *googleRig) string {
			c := goodClaims()
			c["iss"] = "https://evil.example"
			return signRS256(t, r.key, c, nil)
		}, "iss"},
		{"issuer lookalike", func(r *googleRig) string {
			c := goodClaims()
			c["iss"] = "accounts.google.com.evil.example"
			return signRS256(t, r.key, c, nil)
		}, "iss"},
		{"wrong audience", func(r *googleRig) string {
			c := goodClaims()
			c["aud"] = "another-client"
			return signRS256(t, r.key, c, nil)
		}, "aud"},
		{"audience list without ours", func(r *googleRig) string {
			c := goodClaims()
			c["aud"] = []string{"a", "b"}
			return signRS256(t, r.key, c, nil)
		}, "aud"},
		{"wrong azp", func(r *googleRig) string {
			c := goodClaims()
			c["azp"] = "another-client"
			return signRS256(t, r.key, c, nil)
		}, "aud"},
		{"expired", func(r *googleRig) string {
			c := goodClaims()
			c["exp"] = epoch.Add(-61 * time.Second).Unix()
			return signRS256(t, r.key, c, nil)
		}, "exp"},
		{"no exp", func(r *googleRig) string {
			c := goodClaims()
			delete(c, "exp")
			return signRS256(t, r.key, c, nil)
		}, "exp"},
		{"issued in the future", func(r *googleRig) string {
			c := goodClaims()
			c["iat"] = epoch.Add(2 * time.Minute).Unix()
			return signRS256(t, r.key, c, nil)
		}, "exp"},
		{"empty sub", func(r *googleRig) string {
			c := goodClaims()
			c["sub"] = ""
			return signRS256(t, r.key, c, nil)
		}, "sub"},
		{"long sub", func(r *googleRig) string {
			c := goodClaims()
			c["sub"] = strings.Repeat("9", 256)
			return signRS256(t, r.key, c, nil)
		}, "sub"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newGoogleRig(t)
			r.idp.idToken = c.token(r)
			_, err := r.g.Authenticate(context.Background(), goodBody())
			r.refusal(t, err, 401, "invalid_credential", c.check)
			if got := r.obs.checks; len(got) != 1 || got[0] != "google:invalid" {
				t.Errorf("checks = %v", got)
			}
		})
	}
}

func TestGoogle_AcceptsBareIssuerAudienceListAndClockLeeway(t *testing.T) {
	r := newGoogleRig(t)
	c := goodClaims()
	c["iss"] = "accounts.google.com"
	c["aud"] = []string{"other", gClient}
	delete(c, "azp")
	c["exp"] = epoch.Add(-59 * time.Second).Unix() // inside the 60 s leeway
	c["iat"] = epoch.Add(59 * time.Second).Unix()
	r.idp.idToken = signRS256(t, r.key, c, nil)
	if _, err := r.g.Authenticate(context.Background(), goodBody()); err != nil {
		t.Fatal(err)
	}
}

func TestGoogle_NotConfigured(t *testing.T) {
	for name, g := range map[string]*identity.OAuth{
		"nil":       nil,
		"no id":     identity.NewGoogle("", gSecret, "", "", time.Second, nil, nil),
		"no secret": identity.NewGoogle(gClient, "", "", "", time.Second, nil, nil),
	} {
		_, err := g.Authenticate(context.Background(), goodBody())
		var ref *identity.Refusal
		if !errors.As(err, &ref) || ref.Status != 503 || ref.Code != "provider_not_configured" {
			t.Errorf("%s: %v", name, err)
		}
		if g.Configured() {
			t.Errorf("%s: configured", name)
		}
	}
}

func TestJWKSCache_RefetchRulesAndTTL(t *testing.T) {
	r := newGoogleRig(t)
	r.idp.jwksCache = "public, max-age=3600"
	r.idp.idToken = signRS256(t, r.key, goodClaims(), nil)
	auth := func() error { _, err := r.g.Authenticate(context.Background(), goodBody()); return err }

	// Twenty sign-ins fetch the keys once.
	for range 20 {
		if err := auth(); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.idp.jwksFetches.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1", n)
	}

	// A forged kid does not refetch inside a minute, however often it comes.
	forged := signRS256(t, r.key, goodClaims(), func(h map[string]any) { h["kid"] = "forged" })
	r.idp.idToken = forged
	for range 10 {
		r.clk.add(time.Second)
		r.refusal(t, auth(), 401, "invalid_credential", "signature")
	}
	if n := r.idp.jwksFetches.Load(); n != 1 {
		t.Fatalf("a forged kid refetched: fetches = %d", n)
	}

	// After a minute it refetches once, and still refuses.
	r.clk.add(time.Minute)
	r.refusal(t, auth(), 401, "invalid_credential", "signature")
	r.refusal(t, auth(), 401, "invalid_credential", "signature")
	if n := r.idp.jwksFetches.Load(); n != 2 {
		t.Fatalf("fetches = %d, want 2", n)
	}

	// Google rotates: a new key under a new kid verifies after one refetch.
	k2 := newTestKey(t, "k2")
	r.idp.mu.Lock()
	r.idp.jwksKeys = []rsaTestKey{r.key, k2}
	r.idp.mu.Unlock()
	r.clk.add(time.Minute)
	r.idp.idToken = signRS256(t, k2, goodClaims(), nil)
	if err := auth(); err != nil {
		t.Fatalf("a rotated-in key: %v", err)
	}

	// Past the max-age a failing endpoint is a 503, and a rotated-out key stops working.
	r.idp.mu.Lock()
	r.idp.jwksStatus = 500
	r.idp.mu.Unlock()
	r.clk.add(2 * time.Hour)
	r.idp.idToken = signRS256(t, k2, goodClaimsAt(r.clk.now()), nil)
	r.refusal(t, auth(), 503, "provider_unavailable", "jwks")
	if got := r.obs.checks[len(r.obs.checks)-1]; got != "google:unavailable" {
		t.Errorf("last check = %s", got)
	}

	// And a still-fresh set stays usable while a refetch for an unknown kid fails.
	r.idp.mu.Lock()
	r.idp.jwksStatus = 0
	r.idp.mu.Unlock()
	r.clk.add(time.Minute) // the refetch limit applies to an expired set too
	if err := auth(); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	r.idp.mu.Lock()
	r.idp.jwksStatus = 500
	r.idp.mu.Unlock()
	r.clk.add(2 * time.Minute)
	r.idp.idToken = signRS256(t, k2, goodClaimsAt(r.clk.now()), nil)
	if err := auth(); err != nil {
		t.Fatalf("a held key must verify while the endpoint is down: %v", err)
	}
	r.idp.idToken = signRS256(t, r.key, goodClaimsAt(r.clk.now()), func(h map[string]any) { h["kid"] = "unseen" })
	r.refusal(t, auth(), 503, "provider_unavailable", "jwks")
}

func goodClaimsAt(now time.Time) jwt.MapClaims {
	c := goodClaims()
	c["iat"] = now.Add(-time.Minute).Unix()
	c["exp"] = now.Add(50 * time.Minute).Unix()
	return c
}

func TestJWKSCache_RejectsWeakAndMalformedKeys(t *testing.T) {
	r := newGoogleRig(t)
	weak, _ := rsa.GenerateKey(rand.Reader, 1024)
	wk := rsaTestKey{"k1", weak}
	r.idp.jwksKeys = []rsaTestKey{wk}
	r.idp.idToken = signRS256(t, wk, goodClaims(), nil)
	_, err := r.g.Authenticate(context.Background(), goodBody())
	r.refusal(t, err, 503, "provider_unavailable", "jwks")

	r2 := newGoogleRig(t)
	r2.idp.jwksJunk = `{"keys":[{"kty":"EC","kid":"k1"},{"kty":"RSA","kid":"k1","n":"!!","e":"AQAB"}]}`
	r2.idp.idToken = signRS256(t, r2.key, goodClaims(), nil)
	_, err = r2.g.Authenticate(context.Background(), goodBody())
	r2.refusal(t, err, 503, "provider_unavailable", "jwks")

	r3 := newGoogleRig(t)
	r3.idp.jwksJunk = `{"keys":[` + strings.Repeat(" ", 200<<10) + `]}`
	r3.idp.idToken = signRS256(t, r3.key, goodClaims(), nil)
	_, err = r3.g.Authenticate(context.Background(), goodBody())
	r3.refusal(t, err, 503, "provider_unavailable", "jwks")
}

// A token signed by Auth's own player key (or any other issuer's key) never verifies as a
// Google token: the key set is Google's alone.
func TestGoogle_AKeyOutsideGoogleSetNeverVerifies(t *testing.T) {
	r := newGoogleRig(t)
	foreign := newTestKey(t, "player-key")
	r.idp.idToken = signRS256(t, foreign, goodClaims(), nil)
	_, err := r.g.Authenticate(context.Background(), goodBody())
	r.refusal(t, err, 401, "invalid_credential", "signature")
}

// A generic userinfo provider (Discord's shape).
func newDiscordRig(t *testing.T, mutate func(*identity.OAuthSettings)) (*fakeIdP, *identity.OAuth, *recordingObserver) {
	t.Helper()
	idp := &fakeIdP{accessToken: "at-123", userinfoBody: `{"id":"80351110224678912","username":"nelly"}`}
	srv := httptest.NewServer(idp)
	t.Cleanup(srv.Close)
	s := identity.OAuthSettings{
		Method: "discord", Label: "Discord", ClientID: "dc", ClientSecret: "dsecret",
		TokenURL: srv.URL + "/token", UserinfoURL: srv.URL + "/userinfo",
		RedirectURIs: []string{"https://game.example/oauth/cb"}, Timeout: 2 * time.Second,
	}
	if mutate != nil {
		mutate(&s)
	}
	o := identity.NewOAuth(s, nil, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	obs := &recordingObserver{}
	o.SetObserver(obs)
	return idp, o, obs
}

func TestGenericOAuth_UserinfoMode(t *testing.T) {
	idp, o, obs := newDiscordRig(t, nil)
	sub, err := o.Authenticate(context.Background(), codeBody(gCode, gVerifier, "https://game.example/oauth/cb"))
	if err != nil {
		t.Fatal(err)
	}
	if sub.Method != "discord" || sub.ExternalID != "80351110224678912" || sub.DisplayHint != "8912" {
		t.Errorf("subject = %+v", sub)
	}
	if idp.userinfoAuth[0] != "Bearer at-123" {
		t.Errorf("userinfo auth = %q", idp.userinfoAuth[0])
	}
	if got := obs.checks; len(got) != 1 || got[0] != "discord:ok" {
		t.Errorf("checks = %v", got)
	}

	// An allow-listed redirect is exact: a different path, or a loopback (not enabled), is refused.
	for _, u := range []string{"https://game.example/oauth/cb2", "https://game.example/oauth/", "http://127.0.0.1:53682/"} {
		_, err := o.Authenticate(context.Background(), codeBody(gCode, gVerifier, u))
		var ref *identity.Refusal
		if !errors.As(err, &ref) || ref.Code != "invalid_redirect_uri" {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestGenericOAuth_UserinfoFailuresAndSubjects(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"401 token refused", 401, `{}`, "invalid_credential"},
		{"500", 500, `{}`, "provider_unavailable"},
		{"not json", 200, `nope`, "provider_unavailable"},
		{"missing field", 200, `{"name":"x"}`, "invalid_credential"},
		{"object subject", 200, `{"id":{"a":1}}`, "invalid_credential"},
		{"float subject", 200, `{"id":1.5}`, "invalid_credential"},
		{"whitespace subject", 200, `{"id":"a b"}`, "invalid_credential"},
		{"long subject", 200, `{"id":"` + strings.Repeat("1", 256) + `"}`, "invalid_credential"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			idp, o, _ := newDiscordRig(t, nil)
			idp.userinfoStatus, idp.userinfoBody = c.status, c.body
			_, err := o.Authenticate(context.Background(), codeBody(gCode, gVerifier, "https://game.example/oauth/cb"))
			var ref *identity.Refusal
			if !errors.As(err, &ref) || ref.Code != c.want {
				t.Fatalf("got %v, want %s", err, c.want)
			}
		})
	}
	// A numeric id keeps its digits exactly (above 2^53).
	idp, o, _ := newDiscordRig(t, nil)
	idp.userinfoBody = `{"id":9007199254740993}`
	sub, err := o.Authenticate(context.Background(), codeBody(gCode, gVerifier, "https://game.example/oauth/cb"))
	if err != nil || sub.ExternalID != "9007199254740993" {
		t.Errorf("numeric subject: %v %+v", err, sub)
	}
	// A custom subject field.
	idp, o, _ = newDiscordRig(t, func(s *identity.OAuthSettings) { s.SubjectField = "user_id" })
	idp.userinfoBody = `{"user_id":"abc"}`
	if sub, err := o.Authenticate(context.Background(), codeBody(gCode, gVerifier, "https://game.example/oauth/cb")); err != nil || sub.ExternalID != "abc" {
		t.Errorf("custom field: %v %+v", err, sub)
	}
}

func TestGenericOAuth_OIDCModeWithOwnIssuer(t *testing.T) {
	key := newTestKey(t, "ok")
	idp := &fakeIdP{jwksKeys: []rsaTestKey{key}}
	srv := httptest.NewServer(idp)
	t.Cleanup(srv.Close)
	o := identity.NewOAuth(identity.OAuthSettings{
		Method: "keycloak", ClientID: "kc", ClientSecret: "s", TokenURL: srv.URL + "/token", JWKSURL: srv.URL + "/certs",
		Issuers: []string{"https://id.example/realms/game"}, RedirectURIs: []string{"https://game.example/cb"}, Timeout: time.Second,
	}, nil, nil)
	now := time.Now()
	idp.idToken = signRS256(t, key, jwt.MapClaims{"iss": "https://id.example/realms/game", "aud": "kc", "sub": "u-1", "exp": now.Add(time.Hour).Unix()}, nil)
	sub, err := o.Authenticate(context.Background(), codeBody(gCode, gVerifier, "https://game.example/cb"))
	if err != nil || sub.Method != "keycloak" || sub.ExternalID != "u-1" {
		t.Fatalf("%v %+v", err, sub)
	}
	// Google's issuer is not this provider's.
	idp.idToken = signRS256(t, key, jwt.MapClaims{"iss": "https://accounts.google.com", "aud": "kc", "sub": "u-1", "exp": now.Add(time.Hour).Unix()}, nil)
	if _, err := o.Authenticate(context.Background(), codeBody(gCode, gVerifier, "https://game.example/cb")); err == nil {
		t.Error("a token from another issuer verified")
	}
}

func TestOAuth_NeverFollowsRedirects(t *testing.T) {
	var hit atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit.Add(1) }))
	defer evil.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL, http.StatusFound)
	}))
	defer srv.Close()
	g := identity.NewGoogle(gClient, gSecret, srv.URL, srv.URL, time.Second, nil, nil)
	_, err := g.Authenticate(context.Background(), goodBody())
	var ref *identity.Refusal
	if !errors.As(err, &ref) || ref.Status != 503 {
		t.Fatalf("got %v", err)
	}
	if hit.Load() != 0 {
		t.Error("a redirect was followed, and the client secret went with it")
	}
}

func TestIsLoopbackRedirectTable(t *testing.T) {
	for uri, want := range map[string]bool{
		"http://127.0.0.1:53682/":                   true,
		"http://127.0.0.1:53682":                    true,
		"http://[::1]:5000/cb":                      true,
		"http://127.0.0.1:53682/a/b":                true,
		"http://localhost:53682/":                   false,
		fmt.Sprint("http://127.0.0.1:", 70000, "/"): false,
	} {
		if got := identity.IsLoopbackRedirect(uri); got != want {
			t.Errorf("%s = %v, want %v", uri, got, want)
		}
	}
}

// M1: once the held keys have expired, a failing endpoint is called once a minute, not once
// per request, and every other request is a fast 503.
func TestJWKSCache_ExpiredKeysAndAFailingEndpointDoNotRefetchPerRequest(t *testing.T) {
	r := newGoogleRig(t)
	r.idp.jwksCache = "max-age=60"
	r.idp.idToken = signRS256(t, r.key, goodClaims(), nil)
	auth := func() error { _, err := r.g.Authenticate(context.Background(), goodBody()); return err }
	if err := auth(); err != nil {
		t.Fatal(err)
	}
	r.idp.mu.Lock()
	r.idp.jwksStatus = 500
	r.idp.mu.Unlock()
	r.clk.add(61 * time.Second) // expired, and the last fetch is a minute old
	r.idp.idToken = signRS256(t, r.key, goodClaimsAt(r.clk.now()), nil)
	before := r.idp.jwksFetches.Load()
	for range 25 {
		r.refusal(t, auth(), 503, "provider_unavailable", "jwks")
	}
	if n := r.idp.jwksFetches.Load() - before; n != 1 {
		t.Fatalf("expired keys and a failing endpoint fetched %d times for 25 requests, want 1", n)
	}
	r.clk.add(time.Minute)
	r.refusal(t, auth(), 503, "provider_unavailable", "jwks")
	if n := r.idp.jwksFetches.Load() - before; n != 2 {
		t.Fatalf("a minute later: %d fetches, want 2", n)
	}
}

// M1: concurrent sign-ins share one fetch of a slow endpoint, and none of them waits on a
// lock while it runs.
func TestJWKSCache_ConcurrentRequestsShareOneSlowFetch(t *testing.T) {
	r := newGoogleRig(t)
	r.idp.jwksDelay = 300 * time.Millisecond
	r.idp.idToken = signRS256(t, r.key, goodClaims(), nil)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.g.Authenticate(context.Background(), goodBody())
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := r.idp.jwksFetches.Load(); n != 1 {
		t.Fatalf("20 concurrent sign-ins fetched the keys %d times, want 1", n)
	}
}

// M1: a client that hangs up mid-fetch neither cancels the fetch nor burns the minute: the
// next request finds the keys the fetch fetched.
func TestJWKSCache_ACancelledRequestDoesNotCancelOrBurnTheFetch(t *testing.T) {
	r := newGoogleRig(t)
	r.idp.jwksDelay = 200 * time.Millisecond
	r.idp.idToken = signRS256(t, r.key, goodClaims(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.g.Authenticate(ctx, goodBody()); err == nil {
		t.Fatal("a request whose own deadline passed was answered")
	}
	time.Sleep(400 * time.Millisecond) // the fetch finishes on its own deadline
	if _, err := r.g.Authenticate(context.Background(), goodBody()); err != nil {
		t.Fatalf("the next request: %v", err)
	}
	if n := r.idp.jwksFetches.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1", n)
	}
}
