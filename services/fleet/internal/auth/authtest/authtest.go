// Package authtest mints staff tokens for tests: an Ed25519 key, the JWKS file a file verifier reads,
// and tokens with chosen roles. It is imported only by _test.go files.
package authtest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/fleet/internal/auth"
)

const (
	Issuer   = "https://admin-auth.otomo.internal"
	Audience = "otomo:staff"
	kid      = "test-key"
)

// Keys is one signing key and the verifier that trusts it.
type Keys struct {
	priv     ed25519.PrivateKey
	Verifier *auth.Verifier
}

// New writes a JWKS file for a fresh key and returns a started file verifier over it.
func New(t testing.TB) *Keys {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": kid, "x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	path := filepath.Join(t.TempDir(), "staff_jwks.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	v := auth.NewStaffFileVerifier(path, Issuer, Audience, 30*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	v.Start(ctx)
	return &Keys{priv: priv, Verifier: v}
}

// Token signs a staff token for subject with roles; extra claims are merged in.
func (k *Keys) Token(t testing.TB, subject string, roles []string, extra map[string]any) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": Issuer, "aud": []string{Audience}, "sub": subject, "roles": roles, "name": subject,
		"iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	for key, v := range extra {
		claims[key] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(k.priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
