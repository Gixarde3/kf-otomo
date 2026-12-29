// Access-token issuance.

package token

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/golang-jwt/jwt/v5"
)

// ErrInvalidSubject is returned by Issue for a subject that is not a canonical,
// non-nil UUID. A caller that passes one has a bug: the subject is always an
// account_id read back from Postgres.
var ErrInvalidSubject = errors.New("subject must be a canonical non-nil UUID")

// ErrInvalidSession is returned by Issue for a sid that is not a canonical, non-nil
// UUID. Like the subject, it is always read back from Postgres: it is a family_id.
var ErrInvalidSession = errors.New("session must be a canonical non-nil UUID")

// notBeforeBackdate is how far nbf sits before iat (01-auth §5.1), so a verifier whose
// clock is a little behind Auth's does not refuse a token it has just been handed.
const notBeforeBackdate = 5 * time.Second

// Signer issues access tokens with one key. The Kid goes into the JWT header, which
// is what lets a verifier pick the right key out of the JWKS directly instead of
// trying each one — and what makes a rotation possible without a flag day.
type Signer struct {
	Kid        string
	PrivateKey ed25519.PrivateKey
	Issuer     string
	Audience   string
	TTL        time.Duration
}

// Issue signs an access token for subject sub in session sid, valid until now+TTL.
//
// sid is the family_id of the login that minted the token, and a refresh passes the
// same family again, so it is unchanged for the life of that login (01-auth R19). It
// lets a client mark its own session in GET /auth/sessions; no verifier revokes on it.
//
// now is a parameter rather than a call to time.Now inside, so a test can pin it and
// assert on exact timestamps, and so exp, nbf and iat are all derived from one instant
// and cannot disagree.
//
// sub must be an account_id in canonical form (lowercase, hyphenated). Session keys
// player_profile on it and refuses any token whose sub does not parse as a UUID, so a
// token with an empty or non-UUID subject would pass Gateway and then 401 at every
// Session route. Requiring the canonical spelling as well means one account can never
// appear under two different sub strings.
func (s *Signer) Issue(sub, sid string, now time.Time) (string, error) {
	if !canonicalUUID(sub) {
		return "", fmt.Errorf("sign access token for %q: %w", sub, ErrInvalidSubject)
	}
	if !canonicalUUID(sid) {
		return "", fmt.Errorf("sign access token for session %q: %w", sid, ErrInvalidSession)
	}

	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.Issuer,
			Audience:  jwt.ClaimStrings{s.Audience},
			Subject:   sub,
			ExpiresAt: jwt.NewNumericDate(now.Add(s.TTL)),
			NotBefore: jwt.NewNumericDate(now.Add(-notBeforeBackdate)),
			IssuedAt:  jwt.NewNumericDate(now),
		},
		Sid: sid,
	})
	tok.Header["kid"] = s.Kid

	signed, err := tok.SignedString(s.PrivateKey)
	if err != nil {
		return "", fmt.Errorf("sign access token: %w", err)
	}
	return signed, nil
}

// canonicalUUID reports whether v is a non-nil UUID in its one canonical spelling
// (lowercase, hyphenated), so one account or session never appears under two strings.
func canonicalUUID(v string) bool {
	id, err := uuid.Parse(v)
	return err == nil && id != uuid.Nil() && id.String() == v
}
