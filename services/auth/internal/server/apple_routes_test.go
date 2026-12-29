package server_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/server"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

const (
	rtAppleBundle = "com.example.game"
	rtAppleNonce  = "route-test-raw-nonce-0123456789"
)

// newAppleRouteRig is the OAuth rig's server with Sign in with Apple pointed at the fake
// identity provider's key set (the same RSA key, kid rt-key), and Google left off.
func newAppleRouteRig(t *testing.T, appleOn bool) *oauthRig {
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
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mem := newMemAuth()
	settings := identity.AppleSettings{JWKSURL: srv.URL + "/certs", Timeout: 2 * time.Second, RequireNonce: true}
	if appleOn {
		settings.ClientIDs = []string{rtAppleBundle}
	}
	h := newHarnessWith(t, cfg, server.Deps{
		JWKS: jwks,
		Signer: &token.Signer{Kid: "rt", PrivateKey: priv, Issuer: "https://auth.otomo.internal",
			Audience: "otomo:player", TTL: 15 * time.Minute},
		Logins: mem, Refresh: stubRefresh{}, Identities: mem,
		Apple:  identity.NewApple(settings, nil, log),
		Pepper: testPepper(t), Logger: log,
	})
	h.logs = logs
	return &oauthRig{h: h, idp: idp, mem: mem, logs: logs}
}

func (r *oauthRig) appleToken(t *testing.T, sub string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(rtAppleNonce))
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": "https://appleid.apple.com", "aud": rtAppleBundle, "sub": sub,
		"iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(9 * time.Minute).Unix(),
		"nonce": hex.EncodeToString(sum[:]),
	})
	tok.Header["kid"] = "rt-key"
	s, err := tok.SignedString(r.idp.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func appleJSON(tok string) string {
	b, _ := json.Marshal(map[string]string{"identity_token": tok, "nonce": rtAppleNonce})
	return string(b)
}

type providersBody struct {
	SchemaVersion int `json:"schema_version"`
	Providers     []struct {
		Method     string `json:"method"`
		Kind       string `json:"kind"`
		SignIn     bool   `json:"sign_in"`
		Link       bool   `json:"link"`
		SignInPath string `json:"sign_in_path"`
		LinkPath   string `json:"link_path"`
	} `json:"providers"`
}

func (r *oauthRig) providers(t *testing.T) providersBody {
	t.Helper()
	status, _, _, raw := r.do(t, http.MethodGet, "/auth/providers", "", "")
	if status != http.StatusOK {
		t.Fatalf("GET /auth/providers = %d %s", status, raw)
	}
	var b providersBody
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	return b
}

// Sign in with Apple over the real routes: a token signs in, the same token again is a
// replay (401), a new token for the same subject finds the same account, and a device
// account links an Apple identity. GET /auth/providers lists the device login and Apple.
func TestAppleSignInLinkAndProviderList(t *testing.T) {
	r := newAppleRouteRig(t, true)
	sub := "001122.aabbccddeeff00112233445566778899.1234"
	first := r.appleToken(t, sub)
	status, _, code, raw := r.do(t, http.MethodPost, "/auth/apple", appleJSON(first), "")
	if status != http.StatusOK {
		t.Fatalf("POST /auth/apple = %d %s %s", status, code, raw)
	}
	var s session
	_ = json.Unmarshal(raw, &s)
	account := subjectOf(t, s.AccessToken)

	if status, _, code, _ := r.do(t, http.MethodPost, "/auth/apple", appleJSON(first), ""); status != http.StatusUnauthorized || code != "invalid_credential" {
		t.Errorf("the same token again = %d %s, want 401 invalid_credential", status, code)
	}
	time.Sleep(1100 * time.Millisecond) // a new iat, so a new token
	status, _, _, raw = r.do(t, http.MethodPost, "/auth/apple", appleJSON(r.appleToken(t, sub)), "")
	_ = json.Unmarshal(raw, &s)
	if status != http.StatusOK || subjectOf(t, s.AccessToken) != account {
		t.Errorf("a second token for the subject = %d, account %s, want 200 and %s", status, subjectOf(t, s.AccessToken), account)
	}
	if status, _, code, _ := r.do(t, http.MethodPost, "/auth/apple", `{"identity_token":"`+r.appleToken(t, sub)+`"}`, ""); status != http.StatusBadRequest || code != "validation_failed" {
		t.Errorf("no nonce = %d %s, want 400 validation_failed", status, code)
	}

	_, bearer := r.deviceAccount(t)
	status, _, code, raw = r.do(t, http.MethodPost, "/auth/identities/apple", appleJSON(r.appleToken(t, "009988.another.4321")), bearer)
	if status != http.StatusOK || !strings.Contains(string(raw), `"method":"apple"`) || !strings.Contains(string(raw), `"display_hint":"4321"`) {
		t.Errorf("link = %d %s %s", status, code, raw)
	}

	list := r.providers(t)
	got := map[string]string{}
	for _, p := range list.Providers {
		got[p.Method] = p.Kind + " " + p.SignInPath + " " + p.LinkPath
	}
	if list.SchemaVersion != 1 || len(list.Providers) != 2 ||
		got["device"] != "device /auth/anonymous " || got["apple"] != "identity_token /auth/apple /auth/identities/apple" {
		t.Errorf("providers = %+v", list)
	}
	if m := r.metrics(t); !strings.Contains(m, `auth_provider_checks_total{method="apple",result="ok"}`) {
		t.Error("/metrics has no apple series")
	}
	if strings.Contains(r.logs.String(), sub) || strings.Contains(r.logs.String(), first) {
		t.Error("the logs carry an Apple subject or token")
	}
}

// Off by default: with no client id both Apple routes answer 503 provider_not_configured,
// and the provider list holds the device login alone.
func TestUnconfiguredAppleAnswers503AndIsNotListed(t *testing.T) {
	r := newAppleRouteRig(t, false)
	if status, _, code, _ := r.do(t, http.MethodPost, "/auth/apple", appleJSON("x.y.z"), ""); status != http.StatusServiceUnavailable || code != "provider_not_configured" {
		t.Errorf("POST /auth/apple = %d %s", status, code)
	}
	_, bearer := r.deviceAccount(t)
	if status, _, code, _ := r.do(t, http.MethodPost, "/auth/identities/apple", appleJSON("x.y.z"), bearer); status != http.StatusServiceUnavailable || code != "provider_not_configured" {
		t.Errorf("POST /auth/identities/apple = %d %s", status, code)
	}
	if list := r.providers(t); len(list.Providers) != 1 || list.Providers[0].Method != "device" || list.Providers[0].Link {
		t.Errorf("providers = %+v, want the device login alone", list)
	}
}

// The generic providers are listed by name when configured, and an unconfigured one is not.
func TestProviderListNamesConfiguredGenericProviders(t *testing.T) {
	on := newOAuthRig(t, nil, true)
	names := []string{}
	for _, p := range on.providers(t).Providers {
		names = append(names, p.Method+":"+p.SignInPath)
	}
	if strings.Join(names, ",") != "device:/auth/anonymous,google:/auth/google,discord:/auth/oauth/discord" {
		t.Errorf("configured = %v", names)
	}
	off := newOAuthRig(t, nil, false)
	for _, p := range off.providers(t).Providers {
		if p.Method == "discord" {
			t.Error("an unconfigured generic provider is listed")
		}
	}
}
