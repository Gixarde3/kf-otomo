// Package token owns the allocator's join-ticket key material and the tickets signed
// with it: generating and loading the Ed25519 private key, publishing its public half
// as a JWKS, issuing join tickets, and the reference verifier the Gameplay Proxy and
// game servers can use.
//
// A join ticket is short-lived and single-use. Single-use is not enforced here — the
// proxy owns the jti replay cache — so issuance and verification stay pure functions of
// their inputs and can be tested without a store.
package token

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Issuer signs join tickets with one key. Kid goes into the JWT header, which is what
// lets a verifier pick the right key out of the JWKS directly instead of trying each
// one — and what makes a rotation possible without a flag day.
type Issuer struct {
	priv     ed25519.PrivateKey
	issuer   string
	audience string
	ttl      time.Duration
	now      func() time.Time
	kid      string
	region   string
}

// WithRegion returns the issuer stamping region into every claim it mints (design 31 §2,
// design 22 RG-3). An empty region leaves the claim without one, which is what every
// ticket minted before the field existed looks like.
func (i *Issuer) WithRegion(region string) *Issuer {
	i.region = region
	return i
}

// NewIssuer returns an Issuer for priv. now is injectable so a test can pin the clock
// and make iat and exp exact; a nil now uses time.Now.
func NewIssuer(priv ed25519.PrivateKey, issuer, audience string, ttl time.Duration, now func() time.Time) *Issuer {
	if now == nil {
		now = time.Now
	}
	return &Issuer{
		priv:     priv,
		issuer:   issuer,
		audience: audience,
		ttl:      ttl,
		now:      now,
		kid:      Thumbprint(Public(priv)),
	}
}

// Kid returns the RFC 7638 thumbprint of the issuer's public key, the value that goes
// in every ticket header and in the published JWKS.
func (i *Issuer) Kid() string { return i.kid }

// Bind is where a ticket may be presented: the proxy it is bound to (the prx claim; empty
// for a placement made without the proxy registry) and that proxy's region (the region
// claim). An empty Region stamps the issuer's own (ALLOCATOR_REGION), which is also what
// every ticket minted before the field existed carried.
//
// The region is the bound proxy's because a proxy with PROXY_REGION refuses a claim of
// another region (design/39 §3.6, design/43 §4): a ticket for a placement in region R
// must name R even when the issuer was configured with another.
type Bind struct {
	ProxyID string
	Region  string
}

// Issue signs a join ticket for one player and one allocation on one game server,
// presentable at bind.ProxyID only (the prx claim), or at any proxy that accepts unbound
// tickets when it is empty.
//
// The returned expiresAt is the exp actually written into the ticket, truncated to
// whole seconds like every JWT NumericDate, so a caller can report the same instant the
// verifier will enforce.
func (i *Issuer) Issue(playerID, allocationID, serverID string, bind Bind) (string, time.Time, error) {
	return i.issue(playerID, allocationID, serverID, bind, "")
}

// IssueHost signs a host claim for a peer-hosted room (design 31 §2): role "host" and
// cnf.jkt bound to the thumbprint of the key the host will prove at the proxy. Without
// the private half of that key the claim opens nothing, so a leaked host claim is
// useless to anyone but the player who asked for it.
func (i *Issuer) IssueHost(playerID, allocationID, serverID string, bind Bind, jkt string) (string, time.Time, error) {
	if jkt == "" {
		return "", time.Time{}, fmt.Errorf("sign host claim: no key thumbprint")
	}
	return i.issue(playerID, allocationID, serverID, bind, jkt)
}

// issue signs one claim; jkt non-empty makes it a host claim.
func (i *Issuer) issue(playerID, allocationID, serverID string, bind Bind, jkt string) (string, time.Time, error) {
	region := bind.Region
	if region == "" {
		region = i.region
	}
	now := i.now()
	issuedAt := now.Truncate(time.Second)
	expiresAt := now.Add(i.ttl).Truncate(time.Second)

	jti, err := newJTI()
	if err != nil {
		return "", time.Time{}, err
	}

	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    i.issuer,
			Audience:  jwt.ClaimStrings{i.audience},
			Subject:   playerID,
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			IssuedAt:  jwt.NewNumericDate(issuedAt),
			ID:        jti,
		},
		Alloc:  allocationID,
		Srv:    serverID,
		Region: region,
		Proxy:  bind.ProxyID,
	}
	if jkt != "" {
		claims.Role = RoleHost
		claims.Cnf = &Confirmation{JKT: jkt}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = i.kid

	signed, err := tok.SignedString(i.priv)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign join ticket: %w", err)
	}
	return signed, expiresAt, nil
}

// newJTI returns a fresh 128-bit random ID, base64url without padding. A ticket is
// single-use, and the proxy keys its replay cache on this value, so it must be
// unpredictable and must not repeat across two issues of an otherwise identical token.
func newJTI() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate jti: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// SignDetached signs payload as it is, with the same key and kid as every ticket, and returns
// the kid and the 64-byte Ed25519 signature. It is the signature of a peer-hosted match's roster
// (docs/p2p-wire-contract.md §3.4): a verifier checks it against the exact payload bytes with the
// key the JWKS publishes under kid, so no JSON canonicalisation has to agree between languages.
func (i *Issuer) SignDetached(payload []byte) (kid string, signature []byte) {
	return i.kid, ed25519.Sign(i.priv, payload)
}
