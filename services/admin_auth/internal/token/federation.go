package token

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Console federation's tokens (design/48-console-federation-and-multi-host.md §5, §6).

// JurisdictionLookup returns a staff member's role in each other jurisdiction (the jr claim).
type JurisdictionLookup func(ctx context.Context, staffID string) (map[string]string, error)

// IssueFor is Issue with the jr claim: the staff member's roles in other jurisdictions, read through
// s.Jurisdictions when it is set. A staff member with none gets a token without the claim, exactly
// what Issue signs.
func (s *Signer) IssueFor(ctx context.Context, sub, name string, roles []string, now time.Time) (string, error) {
	var jr map[string]string
	if s.Jurisdictions != nil {
		m, err := s.Jurisdictions(ctx, sub)
		if err != nil {
			return "", fmt.Errorf("issue access token: jurisdiction roles: %w", err)
		}
		if len(m) > 0 {
			jr = m
		}
	}
	if jr == nil {
		return s.Issue(sub, name, roles, now)
	}
	if len(roles) == 0 {
		return "", errors.New("issue access token: roles must not be empty")
	}
	return s.sign(Claims{
		RegisteredClaims: s.registered(sub, s.TTL, now),
		Roles:            roles, Name: name, JR: jr,
	})
}

// FederatedTTL is a federated token's life: one console request and its retries.
const FederatedTTL = 5 * time.Minute

// FederatedToken describes a token minted for a request a console relays into this jurisdiction.
type FederatedToken struct {
	// Subject is this jurisdiction's stand-in id for the console's staff member (a UUID derived from
	// the console and the member's id there), so every audit row downstream has an id of the usual shape.
	Subject string
	Name    string
	Role    string // viewer or live_ops
	Console string // the console's jurisdiction: the fed claim
}

// IssueFederated signs a federated token: the usual staff token, with one role, the fed claim and
// FederatedTTL.
func (s *Signer) IssueFederated(t FederatedToken, now time.Time) (string, error) {
	if t.Subject == "" || t.Console == "" || (t.Role != "viewer" && t.Role != "live_ops") {
		return "", errors.New("issue federated token: subject, console and a role of viewer or live_ops are required")
	}
	return s.sign(Claims{
		RegisteredClaims: s.registered(t.Subject, FederatedTTL, now),
		Roles:            []string{t.Role}, Name: t.Name, Fed: t.Console,
	})
}

func (s *Signer) registered(sub string, ttl time.Duration, now time.Time) jwt.RegisteredClaims {
	return jwt.RegisteredClaims{
		Issuer:    s.Issuer,
		Audience:  jwt.ClaimStrings{s.Audience},
		Subject:   sub,
		ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		NotBefore: jwt.NewNumericDate(now),
		IssuedAt:  jwt.NewNumericDate(now),
	}
}

func (s *Signer) sign(c Claims) (string, error) {
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
	tok.Header["kid"] = s.Kid
	signed, err := tok.SignedString(s.PrivateKey)
	if err != nil {
		return "", fmt.Errorf("sign access token: %w", err)
	}
	return signed, nil
}
