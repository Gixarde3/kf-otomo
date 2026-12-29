package auth

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeJWKSFile publishes pub under testKid as the file Auth would export.
func writeJWKSFile(t *testing.T, path string, pub ed25519.PublicKey) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": testKid,
		"x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestPlayerFileVerifierAcceptsTheExportedKeyOnly is 01-auth R1 at Session: a token
// verifies against the key in the file, and a key Session never read does not.
func TestPlayerFileVerifierAcceptsTheExportedKeyOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	pub, priv, _ := ed25519.GenerateKey(nil)
	_, forged, _ := ed25519.GenerateKey(nil)
	writeJWKSFile(t, path, pub)

	v := NewPlayerFileVerifier(path, playerIssuer, playerAudience, 30*time.Second, nil)
	v.Start(t.Context())
	if !v.Ready(t.Context()) || v.File() != path {
		t.Fatalf("ready %v, file %q after Start with the file present", v.Ready(t.Context()), v.File())
	}
	if id, reason := v.Verify(t.Context(), sign(t, DomainPlayer, priv, nil)); reason != "" || id.Subject != playerID {
		t.Errorf("exported key: %v %q, want the player", id, reason)
	}
	if _, reason := v.Verify(t.Context(), sign(t, DomainPlayer, forged, nil)); reason != ReasonInvalidSignature {
		t.Errorf("forged key: reason %q, want %s", reason, ReasonInvalidSignature)
	}
}

func TestPlayerFileVerifierWithNoFileRejectsEverythingAndIsNotReady(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	_, priv, _ := ed25519.GenerateKey(nil)
	v := NewPlayerFileVerifier(path, playerIssuer, playerAudience, 30*time.Second, nil)
	v.Start(t.Context())
	if v.Ready(t.Context()) {
		t.Fatal("ready with no file")
	}
	if _, reason := v.Verify(t.Context(), sign(t, DomainPlayer, priv, nil)); reason != ReasonInvalidToken {
		t.Errorf("reason %q with no key set, want %s", reason, ReasonInvalidToken)
	}
}

func TestPlayerFileVerifierKeepsTheLastGoodSetWhenTheFileGoes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	pub, priv, _ := ed25519.GenerateKey(nil)
	writeJWKSFile(t, path, pub)
	v := NewPlayerFileVerifier(path, playerIssuer, playerAudience, 30*time.Second, nil)
	v.Start(t.Context())

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	v.file.Reload(t.Context())
	if _, reason := v.Verify(t.Context(), sign(t, DomainPlayer, priv, nil)); reason != "" || !v.Ready(t.Context()) {
		t.Errorf("after the file was deleted: reason %q, ready %v; want the last good set", reason, v.Ready(t.Context()))
	}
}
