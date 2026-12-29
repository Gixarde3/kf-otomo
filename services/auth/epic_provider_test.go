package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/config"
)

// The issuer and paths of Epic Account Services' OIDC endpoints, as the documented
// configuration in docs/guide/sign-in-providers.md names them. The fake below serves the
// same paths, so the test exercises the documented values rather than test-only ones.
const (
	epicIssuer   = "https://api.epicgames.dev/epic/oauth/v2"
	epicClientID = "xyza7891abcdefghijklmnopqrstuvwx"
	epicSecret   = "epic-client-secret-for-the-test"
	epicAccount  = "0123456789abcdef0123456789abcdef"
	epicRedirect = "https://game.example/epic/callback"
	epicVerifier = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ0123456789"
)

// fakeEpic is Epic's token endpoint and key set. Like Epic, it accepts the client only as
// HTTP Basic, and answers an authorization code for the openid scope with an RS256 ID token.
type fakeEpic struct {
	key      *rsa.PrivateKey
	sawBasic bool
	sawBody  bool
}

func (f *fakeEpic) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/epic/oauth/v2/token":
		_ = r.ParseForm()
		id, secret, ok := r.BasicAuth()
		f.sawBasic = ok
		f.sawBody = r.PostForm.Get("client_secret") != ""
		if !ok || id != epicClientID || secret != epicSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"errorCode":"errors.com.epicgames.account.invalid_client_credentials","error":"invalid_client"}`))
			return
		}
		if r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("code") != "epic-code" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": epicIssuer, "aud": epicClientID, "sub": epicAccount, "appid": "fghi4567FNFBKFz3E4TROb0bmPS8h1GW",
			"iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		})
		tok.Header["kid"] = "epic-key"
		signed, _ := tok.SignedString(f.key)
		b, _ := json.Marshal(map[string]any{"access_token": "eg1~unused", "token_type": "bearer", "id_token": signed, "account_id": epicAccount})
		_, _ = w.Write(b)
	case "/epic/oauth/v2/.well-known/jwks.json":
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "epic-key", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes()),
		}}})
	default:
		http.NotFound(w, r)
	}
}

// Epic Account Services needs no code of its own: it is the generic OAuth 2.0 / OIDC
// provider, configured by environment alone, with TOKEN_AUTH=basic because Epic takes the
// client credentials only as HTTP Basic. This loads the documented configuration through
// config.Load and newOAuthProviders, as serve does, and signs in against a fake Epic.
func TestEpicSignsInThroughTheGenericProviderByConfigurationAlone(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	epic := &fakeEpic{key: k}
	srv := httptest.NewServer(epic)
	t.Cleanup(srv.Close)
	secretFile := t.TempDir() + "/epic.secret"
	if err := os.WriteFile(secretFile, []byte(epicSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for k, v := range map[string]string{
		"AUTH_DATABASE_URL":                  "postgres://auth:pw@postgres:5432/auth",
		"AUTH_ENV":                           "dev", // the fake is plain http
		"AUTH_OAUTH_PROVIDERS":               "epic",
		"AUTH_OAUTH_EPIC_LABEL":              "Epic Games",
		"AUTH_OAUTH_EPIC_CLIENT_ID":          epicClientID,
		"AUTH_OAUTH_EPIC_CLIENT_SECRET_FILE": secretFile,
		"AUTH_OAUTH_EPIC_TOKEN_URL":          srv.URL + "/epic/oauth/v2/token",
		"AUTH_OAUTH_EPIC_TOKEN_AUTH":         "basic",
		"AUTH_OAUTH_EPIC_JWKS_URL":           srv.URL + "/epic/oauth/v2/.well-known/jwks.json",
		"AUTH_OAUTH_EPIC_ISSUERS":            epicIssuer,
		"AUTH_OAUTH_EPIC_REDIRECT_URIS":      epicRedirect,
	} {
		t.Setenv(k, v)
	}
	cfg, err := config.Load(config.ModeReap)
	if err != nil {
		t.Fatal(err)
	}
	providers := newOAuthProviders(cfg, slog.New(slog.DiscardHandler))
	if len(providers) != 1 || !providers[0].Configured() || providers[0].Method() != "epic" || providers[0].Label() != "Epic Games" {
		t.Fatalf("providers = %+v", providers)
	}
	body, _ := json.Marshal(map[string]string{"code": "epic-code", "code_verifier": epicVerifier, "redirect_uri": epicRedirect})
	sub, err := providers[0].Authenticate(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Method != "epic" || sub.ExternalID != epicAccount || sub.DisplayHint != "cdef" {
		t.Errorf("subject = %+v", sub)
	}
	if !epic.sawBasic || epic.sawBody {
		t.Errorf("client authentication: basic %v, secret in the body %v; want basic only", epic.sawBasic, epic.sawBody)
	}

	// The default (post) sends the secret in the body, which Epic refuses: a deployment that
	// forgets TOKEN_AUTH=basic gets 503 provider_unavailable, the server's fault, not the player's.
	t.Setenv("AUTH_OAUTH_EPIC_TOKEN_AUTH", "")
	cfg, err = config.Load(config.ModeReap)
	if err != nil {
		t.Fatal(err)
	}
	_, err = newOAuthProviders(cfg, slog.New(slog.DiscardHandler))[0].Authenticate(context.Background(), body)
	if err == nil || !strings.Contains(err.Error(), "provider_unavailable") {
		t.Errorf("without TOKEN_AUTH=basic = %v, want provider_unavailable", err)
	}

	t.Setenv("AUTH_OAUTH_EPIC_TOKEN_AUTH", "header")
	if _, err := config.Load(config.ModeReap); err == nil || !strings.Contains(err.Error(), "AUTH_OAUTH_EPIC_TOKEN_AUTH") {
		t.Errorf("an unknown TOKEN_AUTH = %v, want it refused", err)
	}
}
