package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/config"
	"github.com/otomo-live/otomo/services/economy/internal/server"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

const (
	testKid        = "test-key"
	playerIssuer   = "https://auth.otomo.internal"
	playerAudience = "otomo:player"
	staffIssuer    = "https://admin-auth.otomo.internal"
	staffAudience  = "otomo:staff"
	playerID       = "018f4a3e-1c2d-7abc-8def-0123456789ab"
)

// running is one server listening on ephemeral ports, plus the keys it trusts, so a test can mint
// tokens with them. serviceKey is the game server's; keys holds one per servicekey.Roles.
type running struct {
	public, internal, metrics string
	serviceKey                string
	keys                      map[servicekey.Role]string
	priv                      ed25519.PrivateKey
}

// start brings up a server with a real JWKS file, a real key for every role and a trivial handler
// behind every route, so the tests below exercise the listeners and the guards rather than a
// handler.
func start(t *testing.T) running {
	t.Helper()
	return startWith(t, nil)
}

// startWith is start with some routes' handlers replaced, keyed by pattern, for a test that needs
// to see whether a real handler ran.
func startWith(t *testing.T, override map[string]http.Handler) running {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	jwksPath := filepath.Join(dir, "player_jwks.json")
	doc, err := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": testKid,
		"x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jwksPath, doc, 0o600); err != nil {
		t.Fatal(err)
	}

	// One key per role, as config.Load insists on in a deployment.
	paths := map[servicekey.Role]string{}
	texts := map[servicekey.Role]string{}
	for _, role := range servicekey.Roles {
		keyBytes := make([]byte, 32)
		if _, err := rand.Read(keyBytes); err != nil {
			t.Fatal(err)
		}
		paths[role] = filepath.Join(dir, "economy_"+string(role)+".key")
		texts[role] = base64.RawURLEncoding.EncodeToString(keyBytes)
		if err := os.WriteFile(paths[role], []byte(texts[role]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}

	verifier := auth.NewPlayerFileVerifier(jwksPath, playerIssuer, playerAudience, 30*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	verifier.Start(ctx)
	if !verifier.Ready(ctx) {
		t.Fatal("the verifier did not read the JWKS file")
	}

	handlers := map[string]http.Handler{}
	for _, rt := range api.Routes() {
		handlers[rt.Pattern()] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
	}
	for pattern, h := range override {
		if _, ok := handlers[pattern]; !ok {
			t.Fatalf("override for %q, which is not a route", pattern)
		}
		handlers[pattern] = h
	}

	cfg := config.Config{
		ListenAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0",
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		IdleTimeout: 30 * time.Second, ShutdownTimeout: 5 * time.Second,
	}
	srv := server.New(cfg, server.Deps{Handlers: handlers, Verifier: verifier, Keys: keys, Version: "test"})
	go func() { _ = srv.Run(ctx) }()

	select {
	case <-srv.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not bind its listeners")
	}
	srv.SetReady(true)

	return running{
		public:     "http://" + srv.PublicAddr().String(),
		internal:   "http://" + srv.InternalAddr().String(),
		metrics:    "http://" + srv.MetricsAddr().String(),
		serviceKey: texts[servicekey.RoleGameServer],
		keys:       texts,
		priv:       priv,
	}
}

// signToken mints an EdDSA token with the given issuer and audience, signed by key. The `kid` is
// the one the JWKS file publishes, so a token signed by the trusted key verifies and only the
// claim checks can refuse it.
func signToken(t *testing.T, key ed25519.PrivateKey, issuer, audience string) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss": issuer, "aud": []string{audience}, "sub": playerID,
		"iat": time.Now().Add(-time.Minute).Unix(),
		"nbf": time.Now().Add(-time.Minute).Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	token.Header["kid"] = testKid
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed
}

// do performs one request and returns the status and body.
func do(t *testing.T, method, url, authHeader string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}

// get is do for the read-only routes.
func get(t *testing.T, url, authHeader string) (int, string) {
	t.Helper()
	return do(t, http.MethodGet, url, authHeader)
}

// TestHealthReadinessAndMetrics: the metrics listener answers without authentication, the player
// listener serves nothing it does not own, and every request that reaches an API listener is
// counted.
func TestHealthReadinessAndMetrics(t *testing.T) {
	r := start(t)

	if status, body := get(t, r.metrics+"/healthz", ""); status != http.StatusOK || !strings.Contains(body, "ok") {
		t.Errorf("/healthz = %d %q, want 200 ok", status, body)
	}
	if status, _ := get(t, r.metrics+"/readyz", ""); status != http.StatusOK {
		t.Errorf("/readyz = %d, want 200 after SetReady", status)
	}

	status, body := get(t, r.public+"/api/player/economy/nope", "")
	if status != http.StatusNotFound || !strings.Contains(body, `"not_found"`) {
		t.Errorf("an unknown player path = %d %q, want the COM-5 404", status, body)
	}
	// The internal routes are not on the player listener at all.
	if status, _ := get(t, r.public+"/internal/economy/grants", ""); status != http.StatusNotFound {
		t.Errorf("the internal route answered %d on the player listener, want 404", status)
	}
	// One refusal, so the rejection counter has a series to report.
	if status, _ := get(t, r.public+"/api/player/economy/wallet", ""); status != http.StatusUnauthorized {
		t.Errorf("a tokenless wallet read = %d, want 401", status)
	}

	// Read after a request has been served: a CounterVec has no series until its first
	// increment, and /healthz is on the metrics listener, which is not counted.
	_, metricsBody := get(t, r.metrics+"/metrics", "")
	for _, want := range []string{"economy_http_requests_total", "economy_build_info", "economy_token_rejected_total"} {
		if !strings.Contains(metricsBody, want) {
			t.Errorf("/metrics does not carry %s", want)
		}
	}
}

// TestGuards is EC-B1's acceptance criterion in one table: a player token works on a player route,
// a staff token is refused there, and the internal routes take a service key and nothing else —
// including a perfectly valid player token.
//
// The staff token is signed by the very key this service trusts, so it is refused by the issuer
// check and not by the signature: the claim checks are what stand between a staff account and a
// player's wallet.
func TestGuards(t *testing.T) {
	r := start(t)
	player := signToken(t, r.priv, playerIssuer, playerAudience)
	staff := signToken(t, r.priv, staffIssuer, staffAudience)

	cases := []struct {
		name   string
		method string
		url    string
		header string
		status int
		code   string
	}{
		{"player token on a player route", http.MethodGet, r.public + "/api/player/economy/wallet", "Bearer " + player, http.StatusOK, ""},
		{"no token on a player route", http.MethodGet, r.public + "/api/player/economy/wallet", "", http.StatusUnauthorized, "missing_token"},
		{"staff token on a player route", http.MethodGet, r.public + "/api/player/economy/wallet", "Bearer " + staff, http.StatusUnauthorized, "iss_mismatch"},
		{"service key on a player route", http.MethodGet, r.public + "/api/player/economy/wallet", "Bearer " + r.serviceKey, http.StatusUnauthorized, "invalid_token"},
		{"service key on an internal route", http.MethodPost, r.internal + "/internal/economy/grants", "Bearer " + r.serviceKey, http.StatusOK, ""},
		{"no key on an internal route", http.MethodPost, r.internal + "/internal/economy/grants", "", http.StatusUnauthorized, "unauthorized"},
		{"player token on an internal route", http.MethodPost, r.internal + "/internal/economy/grants", "Bearer " + player, http.StatusUnauthorized, "unauthorized"},
		{"staff token on an internal route", http.MethodPost, r.internal + "/internal/economy/grants", "Bearer " + staff, http.StatusUnauthorized, "unauthorized"},
		{"service key on the loot route", http.MethodPost, r.internal + "/internal/economy/loot", "Bearer " + r.serviceKey, http.StatusOK, ""},
		{"no key on the loot route", http.MethodPost, r.internal + "/internal/economy/loot", "", http.StatusUnauthorized, "unauthorized"},

		// The entitlement routes: the same doors as the ledger's, and a claim whose id is a path
		// parameter reaches its handler rather than the 404 fallback — the pattern, not just the
		// prefix, is what makes it reachable.
		{"service key on the entitlement create route", http.MethodPost, r.internal + "/internal/economy/entitlements", "Bearer " + r.serviceKey, http.StatusOK, ""},
		{"no key on the entitlement create route", http.MethodPost, r.internal + "/internal/economy/entitlements", "", http.StatusUnauthorized, "unauthorized"},
		{"player token on the entitlement create route", http.MethodPost, r.internal + "/internal/economy/entitlements", "Bearer " + player, http.StatusUnauthorized, "unauthorized"},
		{"service key on the entitlement list route", http.MethodGet, r.internal + "/internal/economy/entitlements?player_id=" + playerID, "Bearer " + r.serviceKey, http.StatusOK, ""},
		{"service key on the entitlement claim route", http.MethodPost, r.internal + "/internal/economy/entitlements/018f4a3e-1c2d-7abc-8def-0123456789cd/claim", "Bearer " + r.serviceKey, http.StatusOK, ""},
		{"no key on the entitlement claim route", http.MethodPost, r.internal + "/internal/economy/entitlements/018f4a3e-1c2d-7abc-8def-0123456789cd/claim", "", http.StatusUnauthorized, "unauthorized"},
		{"player token on the player entitlements route", http.MethodGet, r.public + "/api/player/economy/entitlements", "Bearer " + player, http.StatusOK, ""},
		{"no token on the player entitlements route", http.MethodGet, r.public + "/api/player/economy/entitlements", "", http.StatusUnauthorized, "missing_token"},
		{"staff token on the player entitlements route", http.MethodGet, r.public + "/api/player/economy/entitlements", "Bearer " + staff, http.StatusUnauthorized, "iss_mismatch"},
		{"service key on the player entitlements route", http.MethodGet, r.public + "/api/player/economy/entitlements", "Bearer " + r.serviceKey, http.StatusUnauthorized, "invalid_token"},
	}
	for _, tc := range cases {
		status, body := do(t, tc.method, tc.url, tc.header)
		if status != tc.status {
			t.Errorf("%s: status = %d, want %d (%s)", tc.name, status, tc.status, body)
		}
		if tc.code != "" && !strings.Contains(body, `"`+tc.code+`"`) {
			t.Errorf("%s: body %q does not carry the code %q", tc.name, body, tc.code)
		}
	}
}

// TestRequestIDIsEchoedAndInTheBody: the request id is what ties a client's 401 to a log line, so
// it is both echoed in the header and repeated in the COM-5 body.
func TestRequestIDIsEchoedAndInTheBody(t *testing.T) {
	r := start(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, r.public+"/api/player/economy/wallet", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Request-Id", "abcdefgh-1234")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("X-Request-Id"); got != "abcdefgh-1234" {
		t.Errorf("X-Request-Id = %q, want the caller's", got)
	}

	var body struct {
		Error struct {
			Code      string `json:"code"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	raw, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	if body.Error.RequestID != "abcdefgh-1234" {
		t.Errorf("body request_id = %q, want the caller's", body.Error.RequestID)
	}
	if body.Error.Code != "missing_token" {
		t.Errorf("body code = %q, want missing_token", body.Error.Code)
	}
}
