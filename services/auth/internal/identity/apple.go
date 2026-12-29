// Sign in with Apple (design/21; docs/guide/sign-in-providers.md).
//
// The game runs Apple's sign-in on the device (or Apple's web flow) and sends the identity
// token it got back, with the raw nonce it generated for that flow. Auth verifies the token
// offline: an RS256 JWT signed by one of Apple's published keys (fetched once and cached by
// JWKSCache, never per sign-in), issued by https://appleid.apple.com, for one of this
// deployment's client ids (the app's bundle id, and a services id for the web flow), not
// expired, and carrying the SHA-256 (hex) of the raw nonce, which is how Apple's native
// flow carries it. Auth then records the token's hash as used until its expiry, so a token
// lifted from a log cannot sign in a second time.
//
// The subject is the token's sub, Apple's stable per-team user id. The email Apple may
// include (often a private relay address) is never read, stored or required.
//
// Nothing here logs or returns the token, the nonce or the subject.

package identity

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// MethodApple is identity_binding.method for an Apple identity.
const MethodApple = "apple"

// Apple's issuer and key set.
const (
	AppleIssuer   = "https://appleid.apple.com"
	AppleJWKSURL  = "https://appleid.apple.com/auth/keys"
	maxNonceLen   = 256
	appleHintTail = 4
)

// AppleSettings is the Apple provider's configuration.
type AppleSettings struct {
	// ClientIDs are the audiences accepted: the app's bundle id, and the services id of
	// the web flow if the game uses it. Empty leaves the provider off.
	ClientIDs []string
	JWKSURL   string // AppleJWKSURL unless a test points it at a fake
	Timeout   time.Duration
	// RequireNonce refuses a token without a nonce that matches the request's.
	RequireNonce bool
}

// Apple verifies Sign in with Apple identity tokens. nil and the zero value are not
// configured and answer 503 provider_not_configured.
type Apple struct {
	s        AppleSettings
	keys     *JWKSCache
	observer Observer
	log      *slog.Logger
	now      func() time.Time
}

// NewApple returns the provider for s. client may be nil.
func NewApple(s AppleSettings, client *http.Client, log *slog.Logger) *Apple {
	if log == nil {
		log = slog.Default()
	}
	if s.JWKSURL == "" {
		s.JWKSURL = AppleJWKSURL
	}
	if s.Timeout <= 0 {
		s.Timeout = 5 * time.Second
	}
	return &Apple{s: s, keys: NewJWKSCache(s.JWKSURL, client, s.Timeout), log: log, now: time.Now}
}

// Configured reports whether the provider has a client id to accept tokens for.
func (a *Apple) Configured() bool { return a != nil && a.keys != nil && len(a.s.ClientIDs) > 0 }

// SetObserver sets where the provider reports its checks. Call it before serving.
func (a *Apple) SetObserver(ob Observer) {
	if a != nil {
		a.observer = ob
	}
}

// Method is the binding method.
func (a *Apple) Method() string { return MethodApple }

// Usage describes the body.
func (a *Apple) Usage() string {
	return `body must be {"identity_token": "<the identity token Apple returned>", "nonce": "<the raw nonce the game generated for this sign-in>"}`
}

// MaxBody is this provider's request-body cap.
func (a *Apple) MaxBody() int64 { return maxProviderBody }

type appleRequest struct {
	IdentityToken *string `json:"identity_token"`
	Nonce         *string `json:"nonce"`
}

// appleClaims are the identity token claims Auth reads. email is deliberately absent.
type appleClaims struct {
	Issuer   string           `json:"iss"`
	Subject  string           `json:"sub"`
	Audience jwt.ClaimStrings `json:"aud"`
	Expiry   *jwt.NumericDate `json:"exp"`
	IssuedAt *jwt.NumericDate `json:"iat"`
	Nonce    string           `json:"nonce"`
}

func (c *appleClaims) GetExpirationTime() (*jwt.NumericDate, error) { return c.Expiry, nil }
func (c *appleClaims) GetIssuedAt() (*jwt.NumericDate, error)       { return c.IssuedAt, nil }
func (c *appleClaims) GetNotBefore() (*jwt.NumericDate, error)      { return nil, nil }
func (c *appleClaims) GetIssuer() (string, error)                   { return c.Issuer, nil }
func (c *appleClaims) GetSubject() (string, error)                  { return c.Subject, nil }
func (c *appleClaims) GetAudience() (jwt.ClaimStrings, error)       { return c.Audience, nil }

// Authenticate verifies the identity token in body.
func (a *Apple) Authenticate(ctx context.Context, body json.RawMessage) (Subject, error) {
	if !a.Configured() {
		a.check(CheckNotConfigured)
		return Subject{}, NotConfigured("Apple")
	}
	var req appleRequest
	if err := json.Unmarshal(body, &req); err != nil || req.IdentityToken == nil {
		return Subject{}, ErrMalformed
	}
	raw := *req.IdentityToken
	nonce := ""
	if req.Nonce != nil {
		nonce = *req.Nonce
	}
	if raw == "" || len(raw) > maxIDTokenBytes || len(nonce) > maxNonceLen || (a.s.RequireNonce && nonce == "") {
		return Subject{}, ErrMalformed
	}
	length := len(raw)

	unverified, _, perr := jwt.NewParser().ParseUnverified(raw, &jwt.RegisteredClaims{})
	if perr != nil {
		return Subject{}, a.invalid(length, "alg")
	}
	if kid, _ := unverified.Header["kid"].(string); unverified.Method == nil || unverified.Method.Alg() != "RS256" || kid == "" {
		return Subject{}, a.invalid(length, "alg")
	}

	var keyFailure *Refusal
	claims := &appleClaims{}
	_, err := jwt.NewParser(jwt.WithValidMethods([]string{"RS256"}), jwt.WithoutClaimsValidation()).
		ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
			kid, _ := t.Header["kid"].(string)
			if kid == "" || len(kid) > 256 {
				return nil, errors.New("no kid")
			}
			key, kerr := a.keys.Key(ctx, kid)
			if errors.Is(kerr, ErrKeysUnavailable) {
				a.log.LogAttrs(ctx, slog.LevelWarn, "apple keys unavailable", slog.String("method", MethodApple))
				a.check(CheckUnavailable)
				keyFailure = Unavailable("Apple", length, "jwks")
			}
			return key, kerr
		})
	if keyFailure != nil {
		return Subject{}, keyFailure
	}
	if err != nil {
		return Subject{}, a.invalid(length, "signature")
	}

	now := a.now()
	switch {
	case subtle.ConstantTimeCompare([]byte(claims.Issuer), []byte(AppleIssuer)) != 1:
		return Subject{}, a.invalid(length, "iss")
	case !appleAudienceOK(claims.Audience, a.s.ClientIDs):
		return Subject{}, a.invalid(length, "aud")
	case claims.Expiry == nil || !claims.Expiry.Time.After(now.Add(-idTokenLeeway)) ||
		(claims.IssuedAt != nil && claims.IssuedAt.Time.After(now.Add(idTokenLeeway))):
		return Subject{}, a.invalid(length, "exp")
	case !a.nonceOK(claims.Nonce, nonce):
		return Subject{}, a.invalid(length, "nonce")
	case !validSubject(claims.Subject):
		return Subject{}, a.invalid(length, "sub")
	}

	sum := sha256.Sum256([]byte(raw))
	expires := claims.Expiry.Time.Add(idTokenLeeway)
	a.check(CheckOK)
	return Subject{
		Method: MethodApple, ExternalID: claims.Subject, DisplayHint: tail(claims.Subject, appleHintTail),
		SingleUse: &store.SingleUse{Method: MethodApple, Hash: sum[:], ExpiresAt: expires},
	}, nil
}

// nonceOK compares the token's nonce with the SHA-256 (hex) of the raw nonce the request
// sent. Without RequireNonce, a request with no nonce is accepted, but a request that sends
// one must still match it.
func (a *Apple) nonceOK(claim, raw string) bool {
	if raw == "" {
		return !a.s.RequireNonce
	}
	sum := sha256.Sum256([]byte(raw))
	want := hex.EncodeToString(sum[:])
	return claim != "" && subtle.ConstantTimeCompare([]byte(claim), []byte(want)) == 1
}

// appleAudienceOK is: one of the token's audiences is one of the configured client ids.
func appleAudienceOK(aud jwt.ClaimStrings, clientIDs []string) bool {
	found := false
	for _, a := range aud {
		if containsConstTime(clientIDs, a) {
			found = true
		}
	}
	return found
}

func (a *Apple) invalid(length int, check string) *Refusal {
	a.check(CheckInvalid)
	return invalidCredential(length, check)
}

func (a *Apple) check(result string) {
	if a != nil && a.observer != nil {
		a.observer.ProviderCheck(MethodApple, result)
	}
}
