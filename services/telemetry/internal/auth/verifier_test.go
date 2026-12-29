package auth

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testKid = "test-key"

	playerIssuer   = "https://auth.otomo.internal"
	playerAudience = "otomo:player"

	// The other identity domain, as admin-auth issues it. A token signed with the player's own
	// key but these claims is the case that matters: it proves issuer and audience are checked
	// rather than merely the signature.
	staffIssuer   = "https://admin-auth.otomo.internal"
	staffAudience = "otomo:staff"

	playerID = "018f4a3e-1c2d-7abc-8def-0123456789ab"
)

// writeJWKSFile publishes pub as the file Auth would export.
func writeJWKSFile(t *testing.T, path string, pub ed25519.PublicKey) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": testKid,
		"x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// sign mints a token with the given claims, expiring in an hour unless exp is given.
func sign(t *testing.T, priv ed25519.PrivateKey, issuer, audience, subject string, exp time.Time) string {
	t.Helper()
	if exp.IsZero() {
		exp = time.Now().Add(time.Hour)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss": issuer,
		"aud": []string{audience},
		"sub": subject,
		"iat": time.Now().Add(-time.Minute).Unix(),
		"nbf": time.Now().Add(-time.Minute).Unix(),
		"exp": exp.Unix(),
	})
	token.Header["kid"] = testKid
	signed, err := token.SignedString(priv)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed
}

// newVerifier publishes pub and returns a verifier reading that file, as a deployment does.
func newVerifier(t *testing.T, pub ed25519.PublicKey) *Verifier {
	t.Helper()
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	writeJWKSFile(t, path, pub)
	v := NewPlayerFileVerifier(path, playerIssuer, playerAudience, 30*time.Second)
	v.Start(t.Context())
	if !v.Ready(t.Context()) {
		t.Fatalf("verifier is not ready with %s present", path)
	}
	return v
}

// TestPlayerTokenAccepted checks the happy path, including that the subject comes back parsed.
func TestPlayerTokenAccepted(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	v := newVerifier(t, pub)

	id, reason := v.Verify(t.Context(), sign(t, priv, playerIssuer, playerAudience, playerID, time.Time{}))
	if reason != "" {
		t.Fatalf("reason = %q, want the token accepted", reason)
	}
	if id.Subject.String() != playerID {
		t.Errorf("subject = %s, want %s", id.Subject, playerID)
	}
}

// TestStaffTokenRefusedOnAPlayerRoute is EC-B1's acceptance criterion, and the interesting
// version of it: the token is signed with the very key this verifier trusts, so only the issuer
// and audience checks can refuse it.
func TestStaffTokenRefusedOnAPlayerRoute(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	v := newVerifier(t, pub)

	if _, reason := v.Verify(t.Context(), sign(t, priv, staffIssuer, staffAudience, playerID, time.Time{})); reason != ReasonIssuerMismatch {
		t.Errorf("staff token: reason = %q, want %s", reason, ReasonIssuerMismatch)
	}
	// Right issuer, wrong audience: the audience check is the one that catches it.
	if _, reason := v.Verify(t.Context(), sign(t, priv, playerIssuer, staffAudience, playerID, time.Time{})); reason != ReasonAudienceMismatch {
		t.Errorf("player issuer with staff audience: reason = %q, want %s", reason, ReasonAudienceMismatch)
	}
}

// TestRejections covers the rest of the closed set of reasons.
func TestRejections(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	_, forged, _ := ed25519.GenerateKey(nil)
	v := newVerifier(t, pub)

	cases := []struct {
		name   string
		token  string
		reason string
	}{
		{"no token", "", ReasonMissingToken},
		{"forged key", sign(t, forged, playerIssuer, playerAudience, playerID, time.Time{}), ReasonInvalidSignature},
		{"expired", sign(t, priv, playerIssuer, playerAudience, playerID, time.Now().Add(-time.Hour)), ReasonExpired},
		{"not a uuid", sign(t, priv, playerIssuer, playerAudience, "player-one", time.Time{}), ReasonInvalidToken},
		{"not a jwt", "not.a.token", ReasonInvalidToken},
	}
	for _, tc := range cases {
		if _, reason := v.Verify(t.Context(), tc.token); reason != tc.reason {
			t.Errorf("%s: reason = %q, want %q", tc.name, reason, tc.reason)
		}
	}
}

// TestNoFileRejectsEverything: a verifier that has not read a key set yet is not ready and admits
// nobody, which is the direction to be wrong in.
func TestNoFileRejectsEverything(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	v := NewPlayerFileVerifier(path, playerIssuer, playerAudience, 30*time.Second)
	v.Start(t.Context())

	if v.Ready(t.Context()) {
		t.Error("ready with no key file")
	}
	if _, reason := v.Verify(t.Context(), sign(t, priv, playerIssuer, playerAudience, playerID, time.Time{})); reason != ReasonInvalidToken {
		t.Errorf("reason = %q, want %s", reason, ReasonInvalidToken)
	}
	if v.Source() != path {
		t.Errorf("Source() = %q, want the file %q", v.Source(), path)
	}
}
