package token_test

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/token"
)

// verifierFor is a Verifier over a JWKS holding pub under testKid.
func verifierFor(t *testing.T, pub ed25519.PublicKey) (*token.Verifier, *token.JWKSCache) {
	t.Helper()
	raw, err := token.BuildJWKS([]token.PublicKey{{Kid: testKid, Key: pub}})
	if err != nil {
		t.Fatal(err)
	}
	cache := &token.JWKSCache{}
	cache.Swap(raw)
	return &token.Verifier{Keys: cache, Issuer: testIssuer, Audience: testAudience, Leeway: gatewaySkew}, cache
}

// signClaims signs arbitrary claims with priv under kid and alg.
func signClaims(t *testing.T, method jwt.SigningMethod, key any, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func playerClaims(now time.Time) jwt.MapClaims {
	return jwt.MapClaims{
		"iss": testIssuer, "aud": []string{testAudience}, "sub": testSubject, "sid": testSession,
		"iat": now.Unix(), "nbf": now.Add(-5 * time.Second).Unix(), "exp": now.Add(15 * time.Minute).Unix(),
	}
}

// 01-auth §6: the account-scoped routes verify the bearer inside Auth, against its own
// JWKS, with the gateway's parser options: EdDSA only, iss and aud pinned, exp required,
// 30 s leeway, sub a UUID. The rejection codes are the gateway's closed set (§5.7).
func TestTheVerifierAcceptsAuthsOwnTokenAndRefusesEveryOtherShape(t *testing.T) {
	pub, priv := mustKey(t)
	_, otherPriv := mustKey(t)
	v, _ := verifierFor(t, pub)
	now := time.Now()

	signed, err := testSigner(priv).Issue(testSubject, testSession, now)
	if err != nil {
		t.Fatal(err)
	}
	claims, reason := v.Verify(signed)
	if reason != "" || claims.Subject != testSubject || claims.Sid != testSession {
		t.Fatalf("Auth's own token: %+v, %q", claims, reason)
	}

	with := func(mut func(jwt.MapClaims)) jwt.MapClaims {
		c := playerClaims(now)
		mut(c)
		return c
	}
	for name, tc := range map[string]struct {
		token string
		want  string
	}{
		"another key":            {signClaims(t, jwt.SigningMethodEdDSA, otherPriv, testKid, playerClaims(now)), "invalid_signature"},
		"an unknown kid":         {signClaims(t, jwt.SigningMethodEdDSA, priv, "nobody", playerClaims(now)), "invalid_signature"},
		"HS256":                  {signClaims(t, jwt.SigningMethodHS256, []byte("0123456789abcdef0123456789abcdef"), testKid, playerClaims(now)), "invalid_signature"},
		"the wrong issuer":       {signClaims(t, jwt.SigningMethodEdDSA, priv, testKid, with(func(c jwt.MapClaims) { c["iss"] = "https://other" })), "iss_mismatch"},
		"the wrong audience":     {signClaims(t, jwt.SigningMethodEdDSA, priv, testKid, with(func(c jwt.MapClaims) { c["aud"] = []string{"otomo:staff"} })), "aud_mismatch"},
		"expired beyond leeway":  {signClaims(t, jwt.SigningMethodEdDSA, priv, testKid, with(func(c jwt.MapClaims) { c["exp"] = now.Add(-40 * time.Second).Unix() })), "expired"},
		"no exp":                 {signClaims(t, jwt.SigningMethodEdDSA, priv, testKid, with(func(c jwt.MapClaims) { delete(c, "exp") })), "invalid_token"},
		"no sub":                 {signClaims(t, jwt.SigningMethodEdDSA, priv, testKid, with(func(c jwt.MapClaims) { delete(c, "sub") })), "invalid_token"},
		"a sub that is not UUID": {signClaims(t, jwt.SigningMethodEdDSA, priv, testKid, with(func(c jwt.MapClaims) { c["sub"] = "player-1" })), "invalid_token"},
		"not a JWT":              {"not.a.jwt", "invalid_token"},
		"nbf a minute from now":  {signClaims(t, jwt.SigningMethodEdDSA, priv, testKid, with(func(c jwt.MapClaims) { c["nbf"] = now.Add(time.Minute).Unix() })), "invalid_token"},
	} {
		if _, got := v.Verify(tc.token); got != tc.want {
			t.Errorf("%s: reason = %q, want %q", name, got, tc.want)
		}
	}

	// Inside the 30 s leeway an expired token still verifies, as at the gateway.
	within := signClaims(t, jwt.SigningMethodEdDSA, priv, testKid, with(func(c jwt.MapClaims) { c["exp"] = now.Add(-10 * time.Second).Unix() }))
	if _, reason := v.Verify(within); reason != "" {
		t.Errorf("a token 10 s past exp was refused inside the leeway: %q", reason)
	}
}

// The verifier reads the same cache the JWKS endpoint serves, so a rebuilt JWKS (SIGHUP)
// is what it trusts from the next request: a new key verifies, a removed one does not.
func TestTheVerifierFollowsARebuiltJWKS(t *testing.T) {
	oldPub, oldPriv := mustKey(t)
	newPub, newPriv := mustKey(t)
	v, cache := verifierFor(t, oldPub)
	now := time.Now()
	oldTok := signClaims(t, jwt.SigningMethodEdDSA, oldPriv, testKid, playerClaims(now))
	newTok := signClaims(t, jwt.SigningMethodEdDSA, newPriv, "auth-new", playerClaims(now))

	if _, reason := v.Verify(newTok); reason != "invalid_signature" {
		t.Fatalf("a key not yet in the JWKS: %q, want invalid_signature", reason)
	}
	raw, err := token.BuildJWKS([]token.PublicKey{{Kid: "auth-new", Key: newPub}})
	if err != nil {
		t.Fatal(err)
	}
	cache.Swap(raw)
	if _, reason := v.Verify(newTok); reason != "" {
		t.Errorf("the rotated-in key: %q, want accepted", reason)
	}
	if _, reason := v.Verify(oldTok); reason != "invalid_signature" {
		t.Errorf("the retired key: %q, want invalid_signature", reason)
	}
}
