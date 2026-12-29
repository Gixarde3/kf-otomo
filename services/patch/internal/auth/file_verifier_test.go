package auth

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// The player domain reads Auth's keys from the exported JWKS file rather than from a URL
// (01-auth §5.2), so the file path is a second key source on the same Verifier. These tests
// are the ones that matter for it: a key from the file verifies, a domain mismatch does not,
// and a file that disappears does not open a window in which every token is rejected.

const (
	testPlayerIssuer   = "https://auth.otomo.internal"
	testPlayerAudience = "otomo:player"
	testPlayerKid      = "test-player-key"
)

// writeJWKS writes a one-key JWKS file for pub and returns its path.
func writeJWKS(t *testing.T, dir string, pub ed25519.PublicKey) string {
	t.Helper()

	doc := map[string]any{"keys": []map[string]string{{
		"kty": "OKP",
		"crv": "Ed25519",
		"kid": testPlayerKid,
		"x":   base64.RawURLEncoding.EncodeToString(pub),
		"alg": "EdDSA",
		"use": "sig",
	}}}
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	path := filepath.Join(dir, "player_jwks.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write jwks: %v", err)
	}
	return path
}

// testLogger discards the loader's lines: a test that asserted on them would be testing the
// shared loader, which has its own tests.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// signPlayer mints a token for the player domain. mut corrupts exactly one claim.
func signPlayer(t *testing.T, priv ed25519.PrivateKey, mut func(jwt.MapClaims)) string {
	t.Helper()

	now := time.Now()
	claims := jwt.MapClaims{
		"iss": testPlayerIssuer,
		"aud": testPlayerAudience,
		"sub": "9f0b6c1e-1f2a-4c3d-8e9f-0a1b2c3d4e5f",
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	}
	if mut != nil {
		mut(claims)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = testPlayerKid
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed
}

func newFileVerifier(t *testing.T) (*Verifier, ed25519.PrivateKey, string) {
	t.Helper()
	return newFileVerifierEvery(t, time.Hour)
}

// newFileVerifierEvery is newFileVerifier with a chosen reload interval, so the
// file-disappears test can watch a real reload attempt instead of only the first load.
func newFileVerifierEvery(t *testing.T, refresh time.Duration) (*Verifier, ed25519.PrivateKey, string) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	path := writeJWKS(t, t.TempDir(), pub)

	v := NewFileVerifier(path, testPlayerIssuer, testPlayerAudience, refresh, 0, testLogger())
	v.Start(t.Context())
	if !v.Ready(t.Context()) {
		t.Fatal("the file verifier did not load its key set at start")
	}
	if v.Source() != path {
		t.Errorf("Source() = %q, want the file path %q", v.Source(), path)
	}
	return v, priv, path
}

func TestFileVerifierAcceptsAKeyFromTheFile(t *testing.T) {
	v, priv, _ := newFileVerifier(t)

	claims, reason := v.Verify(t.Context(), signPlayer(t, priv, nil))
	if reason != "" {
		t.Fatalf("Verify() rejected a token signed by the file's key with reason %q", reason)
	}
	if claims.Subject == "" {
		t.Error("Verify() accepted the token but returned no subject")
	}
}

func TestFileVerifierRefusesAnotherDomain(t *testing.T) {
	v, priv, _ := newFileVerifier(t)

	// The same key, the wrong audience: this is the check that keeps a token from another
	// domain out even if the two domains ever shared a signing key.
	_, reason := v.Verify(t.Context(), signPlayer(t, priv, func(c jwt.MapClaims) {
		c["aud"] = "otomo:staff"
	}))
	if reason != ReasonAudienceMismatch {
		t.Errorf("Verify() reason = %q, want %q", reason, ReasonAudienceMismatch)
	}
}

func TestFileVerifierRefusesAForeignKey(t *testing.T) {
	v, _, _ := newFileVerifier(t)
	_, otherPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate second key: %v", err)
	}

	if _, reason := v.Verify(t.Context(), signPlayer(t, otherPriv, nil)); reason == "" {
		t.Error("Verify() accepted a token signed by a key the file does not carry")
	}
}

func TestFileVerifierKeepsTheLastGoodSetWhenTheFileGoesAway(t *testing.T) {
	v, priv, path := newFileVerifierEvery(t, 5*time.Millisecond)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove jwks file: %v", err)
	}

	// Long enough for several reload attempts at a 5ms interval, so this is a file that has
	// actually been re-stat'ed and found missing, not just a set nobody has looked at.
	time.Sleep(60 * time.Millisecond)
	if !v.Ready(t.Context()) {
		t.Fatal("the verifier stopped being ready when the file disappeared")
	}
	if _, reason := v.Verify(t.Context(), signPlayer(t, priv, nil)); reason != "" {
		t.Errorf("Verify() after the file disappeared = %q, want acceptance", reason)
	}
}

func TestFileVerifierIsNotReadyWithoutAFile(t *testing.T) {
	v := NewFileVerifier(filepath.Join(t.TempDir(), "never-written.json"),
		testPlayerIssuer, testPlayerAudience, time.Hour, 0, testLogger())
	v.Start(t.Context())

	if v.Ready(t.Context()) {
		t.Error("Ready() is true for a verifier whose file never existed")
	}
	if _, reason := v.Verify(t.Context(), "not-a-token"); reason == "" {
		t.Error("Verify() accepted a token with no key set loaded")
	}
}
