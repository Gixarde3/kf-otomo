// Verifying a player access token inside Auth, for its account-scoped routes.

package token

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Rejection reasons, the same closed set the gateway answers with (01-auth §5.7,
// services/gateway/internal/authn/middleware.go), so a client handles one vocabulary.
const (
	ReasonMissingToken     = "missing_token"
	ReasonInvalidSignature = "invalid_signature"
	ReasonExpired          = "expired"
	ReasonIssuerMismatch   = "iss_mismatch"
	ReasonAudienceMismatch = "aud_mismatch"
	ReasonInvalidToken     = "invalid_token"
)

// KeySource is the JWKS document Auth publishes. *JWKSCache satisfies it.
type KeySource interface {
	Bytes() []byte
}

// Verifier checks a player access token against Auth's own published JWKS, with the
// gateway's parser options: EdDSA only, iss and aud pinned, exp required, Leeway on the
// time claims, and sub a canonical UUID (01-auth §6). It reads the same document the
// JWKS endpoint serves and the verifiers' file holds, so it never calls another service
// and trusts exactly the keys every other verifier trusts.
type Verifier struct {
	Keys     KeySource
	Issuer   string
	Audience string
	Leeway   time.Duration

	mu     sync.Mutex
	parsed []byte                       // the document keys was built from
	keys   map[string]ed25519.PublicKey // by kid
}

// Verify returns the token's claims, or the reason it is refused.
func (v *Verifier) Verify(signed string) (*Claims, string) {
	keys := v.keySet()
	claims := &Claims{}
	tok, err := jwt.ParseWithClaims(signed, claims,
		func(t *jwt.Token) (any, error) {
			kid, _ := t.Header["kid"].(string)
			key, ok := keys[kid]
			if !ok {
				return nil, fmt.Errorf("no key with kid %q", kid)
			}
			return key, nil
		},
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithIssuer(v.Issuer),
		jwt.WithAudience(v.Audience),
		jwt.WithLeeway(v.Leeway),
		jwt.WithExpirationRequired(),
	)
	if err != nil || !tok.Valid {
		return nil, reasonFor(err)
	}
	if !canonicalUUID(claims.Subject) {
		return nil, ReasonInvalidToken
	}
	return claims, ""
}

// keySet returns the keys of the current document, parsing it again only when it has
// changed. A document that does not parse yields no keys, which refuses everything.
func (v *Verifier) keySet() map[string]ed25519.PublicKey {
	raw := v.Keys.Bytes()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.keys != nil && bytes.Equal(raw, v.parsed) {
		return v.keys
	}
	keys := map[string]ed25519.PublicKey{}
	var set JWKSet
	if err := json.Unmarshal(raw, &set); err == nil {
		for _, k := range set.Keys {
			if k.Kty != "OKP" || k.Crv != "Ed25519" || k.Alg != "EdDSA" {
				continue
			}
			x, err := base64.RawURLEncoding.DecodeString(k.X)
			if err != nil || len(x) != ed25519.PublicKeySize {
				continue
			}
			keys[k.Kid] = ed25519.PublicKey(x)
		}
	}
	v.parsed, v.keys = append([]byte(nil), raw...), keys
	return keys
}

// reasonFor maps a parse failure onto a rejection reason in the gateway's order: a
// signature or key failure first, because a forged token's other claims mean nothing;
// then expiry; then issuer before audience.
func reasonFor(err error) string {
	switch {
	case err == nil:
		return ReasonInvalidToken
	case errors.Is(err, jwt.ErrTokenSignatureInvalid), errors.Is(err, jwt.ErrTokenUnverifiable):
		return ReasonInvalidSignature
	case errors.Is(err, jwt.ErrTokenExpired):
		return ReasonExpired
	case errors.Is(err, jwt.ErrTokenInvalidIssuer):
		return ReasonIssuerMismatch
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		return ReasonAudienceMismatch
	default:
		return ReasonInvalidToken
	}
}
