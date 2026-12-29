package playerauth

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
	testKid  = "k1"
	issuer   = "https://auth.otomo.internal"
	audience = "otomo:player"
	player   = "11111111-1111-4111-8111-111111111111"
)

func sign(t *testing.T, priv ed25519.PrivateKey, mutate func(jwt.MapClaims)) string {
	t.Helper()
	c := jwt.MapClaims{"iss": issuer, "aud": audience, "sub": player, "exp": time.Now().Add(time.Hour).Unix()}
	if mutate != nil {
		mutate(c)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
	tok.Header["kid"] = testKid
	s, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jwks.json")
	pub, priv, _ := ed25519.GenerateKey(nil)
	_, forged, _ := ed25519.GenerateKey(nil)
	raw, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": testKid, "use": "sig", "alg": "EdDSA",
		"x": base64.RawURLEncoding.EncodeToString(pub),
	}}})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	v := NewFileVerifier(path, issuer, audience, 0, nil)
	v.Start(t.Context())
	if !v.Ready(t.Context()) {
		t.Fatal("not ready with the file present")
	}

	for name, tc := range map[string]struct {
		token  string
		id     string
		reason string
	}{
		"valid":          {sign(t, priv, nil), player, ""},
		"none":           {"", "", ReasonMissingToken},
		"forged":         {sign(t, forged, nil), "", ReasonInvalidSignature},
		"expired":        {sign(t, priv, func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }), "", ReasonExpired},
		"wrong audience": {sign(t, priv, func(c jwt.MapClaims) { c["aud"] = "otomo:staff" }), "", ReasonAudienceMismatch},
		"wrong issuer":   {sign(t, priv, func(c jwt.MapClaims) { c["iss"] = "https://admin" }), "", ReasonIssuerMismatch},
		"sub not a uuid": {sign(t, priv, func(c jwt.MapClaims) { c["sub"] = "someone" }), "", ReasonInvalidToken},
		"no expiry":      {sign(t, priv, func(c jwt.MapClaims) { delete(c, "exp") }), "", ReasonInvalidToken},
	} {
		id, reason := v.Verify(t.Context(), tc.token)
		if id != tc.id || reason != tc.reason {
			t.Errorf("%s: id %q reason %q, want %q %q", name, id, reason, tc.id, tc.reason)
		}
	}
}

func TestNoKeysRejectsEverything(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	v := NewFileVerifier(filepath.Join(t.TempDir(), "missing.json"), issuer, audience, 0, nil)
	v.Start(t.Context())
	if v.Ready(t.Context()) {
		t.Fatal("ready with no file")
	}
	if _, reason := v.Verify(t.Context(), sign(t, priv, nil)); reason != ReasonInvalidToken {
		t.Errorf("reason %q", reason)
	}
}
