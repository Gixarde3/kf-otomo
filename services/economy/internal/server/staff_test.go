package server

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/config"
)

// The staff guard is a security boundary, so it is pinned here rather than left to the route
// table: who may reach /api/admin/economy, and with what.

const (
	testStaffIssuer   = "https://admin-auth.otomo.internal"
	testStaffAudience = "otomo:staff"
	testPlayerIssuer  = "https://auth.otomo.internal"
	testPlayerAud     = "otomo:player"
	testStaffKid      = "staff-key"
)

// staffJWKS publishes pub as the file admin-auth would export.
func staffJWKS(t *testing.T, path string, pub ed25519.PublicKey) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": testStaffKid,
		"x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// staffToken mints a token for the given roles, the way admin-auth signs one.
func staffToken(t *testing.T, priv ed25519.PrivateKey, issuer, audience string, roles []string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss":  issuer,
		"aud":  audience,
		"sub":  "1f0a4b1e-0000-7000-8000-000000000001",
		"exp":  time.Now().Add(time.Hour).Unix(),
		"iat":  time.Now().Add(-time.Minute).Unix(),
		"name": "operator",
	}
	if len(roles) > 0 {
		claims["roles"] = roles
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = testStaffKid
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed
}

// TestGuardsStaffRoles pins guardStaff: a staff token at or above the route's minimum reaches the
// handler, one below it is 403 without running the handler, no token is 401, and a *player* token
// is 401 as well — the two identity domains are separated by key set, issuer and audience, not by a
// role check, so a player token never reaches the comparison at all.
func TestGuardsStaffRoles(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwksPath := filepath.Join(t.TempDir(), "staff_jwks.json")
	staffJWKS(t, jwksPath, pub)

	verifier := auth.NewStaffFileVerifier(jwksPath, testStaffIssuer, testStaffAudience, 0)
	verifier.Start(t.Context())
	deadline := time.Now().Add(2 * time.Second)
	for !verifier.Ready(t.Context()) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !verifier.Ready(t.Context()) {
		t.Fatal("the staff verifier never loaded its key set")
	}

	s := New(config.Config{}, Deps{StaffVerifier: verifier})

	cases := []struct {
		name  string
		token string
		min   auth.Role
		want  int
	}{
		{"viewer on a viewer route", staffToken(t, priv, testStaffIssuer, testStaffAudience, []string{"viewer"}), auth.RoleViewer, http.StatusNoContent},
		{"live_ops on a viewer route", staffToken(t, priv, testStaffIssuer, testStaffAudience, []string{"live_ops"}), auth.RoleViewer, http.StatusNoContent},
		{"admin on a live_ops route", staffToken(t, priv, testStaffIssuer, testStaffAudience, []string{"admin"}), auth.RoleLiveOps, http.StatusNoContent},
		{"viewer on a live_ops route", staffToken(t, priv, testStaffIssuer, testStaffAudience, []string{"viewer"}), auth.RoleLiveOps, http.StatusForbidden},
		{"no role at all", staffToken(t, priv, testStaffIssuer, testStaffAudience, nil), auth.RoleViewer, http.StatusForbidden},
		{"unknown role", staffToken(t, priv, testStaffIssuer, testStaffAudience, []string{"root"}), auth.RoleAdmin, http.StatusForbidden},
		{"no token", "", auth.RoleViewer, http.StatusUnauthorized},
		// The decisive case: a token this service's *player* domain would accept, presented here.
		{"player token on a staff route", staffToken(t, priv, testPlayerIssuer, testPlayerAud, []string{"admin"}), auth.RoleViewer, http.StatusUnauthorized},
		// A staff token whose audience is the player's is not a staff token either.
		{"staff issuer, player audience", staffToken(t, priv, testStaffIssuer, testPlayerAud, []string{"admin"}), auth.RoleViewer, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		ran := false
		h := s.guardStaff(tc.min, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			ran = true
			w.WriteHeader(http.StatusNoContent)
		}))
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, rec.Code, tc.want)
		}
		if ran != (tc.want == http.StatusNoContent) {
			t.Errorf("%s: handler ran = %t with status %d", tc.name, ran, rec.Code)
		}
	}
}

// TestStaffGuardWithoutAVerifier: a server built without a staff verifier refuses rather than
// admitting, which is the direction a missing dependency has to fail in.
func TestStaffGuardWithoutAVerifier(t *testing.T) {
	s := New(config.Config{}, Deps{})
	ran := false
	h := s.guardStaff(auth.RoleViewer, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran = true }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500: no verifier is a deployment fault, not an open door", rec.Code)
	}
	if ran {
		t.Error("the handler ran behind a missing verifier")
	}
}
