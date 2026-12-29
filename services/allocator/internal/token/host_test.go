package token_test

import (
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/allocator/internal/token"
)

// TestIssueHostRoundTrip pins the host claim of design 31 §2: role host, cnf.jkt bound to
// the host's key, and the issuer's region, all surviving verification.
func TestIssueHostRoundTrip(t *testing.T) {
	pub, priv := mustKey(t)
	hostPub, _ := mustKey(t)
	jkt := token.Thumbprint(hostPub)
	issuer := testIssuerFor(priv, time.Now).WithRegion("ap-southeast-1")

	signed, _, err := issuer.IssueHost(testPlayerID, testAllocationID, "room-0123456789abcdef0123456789abcdef", token.Bind{}, jkt)
	if err != nil {
		t.Fatalf("IssueHost: %v", err)
	}
	claims, err := testVerifier(issuer.Kid(), pub, 0, time.Now).Verify(signed)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !claims.IsHost() || claims.HostJKT() != jkt || claims.Region != "ap-southeast-1" {
		t.Fatalf("claims = role %q jkt %q region %q", claims.Role, claims.HostJKT(), claims.Region)
	}
}

// TestIssueClientClaimHasNoRoleOrCnf keeps a client claim the shape an older verifier
// already accepts: no role, no cnf, region only when one is configured.
func TestIssueClientClaimHasNoRoleOrCnf(t *testing.T) {
	_, priv := mustKey(t)
	signed, _, err := testIssuerFor(priv, time.Now).Issue(testPlayerID, testAllocationID, testServerID, token.Bind{})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	parsed, _, err := jwt.NewParser().ParseUnverified(signed, &token.Claims{})
	if err != nil {
		t.Fatalf("ParseUnverified: %v", err)
	}
	c := parsed.Claims.(*token.Claims)
	if c.Role != "" || c.Cnf != nil || c.Region != "" {
		t.Fatalf("client claim carries role %q cnf %v region %q", c.Role, c.Cnf, c.Region)
	}
}

func TestIssueHostRefusesAnEmptyThumbprint(t *testing.T) {
	_, priv := mustKey(t)
	if _, _, err := testIssuerFor(priv, time.Now).IssueHost(testPlayerID, testAllocationID, testServerID, token.Bind{}, ""); err == nil {
		t.Fatal("IssueHost signed a host claim bound to no key")
	}
}

// TestVerifyRejectsInconsistentRoles signs claims the Issuer would never mint and checks
// the verifier refuses each: a host claim without a key, a client claim with one, and a
// role nobody defined.
func TestVerifyRejectsInconsistentRoles(t *testing.T) {
	pub, priv := mustKey(t)
	kid := token.Thumbprint(pub)
	cases := map[string]token.Claims{
		"host without cnf":    {Role: token.RoleHost},
		"client with cnf":     {Role: token.RoleClient, Cnf: &token.Confirmation{JKT: "x"}},
		"no role with cnf":    {Cnf: &token.Confirmation{JKT: "x"}},
		"unknown role":        {Role: "spectator"},
		"host with empty jkt": {Role: token.RoleHost, Cnf: &token.Confirmation{}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			c.RegisteredClaims = jwt.RegisteredClaims{
				Issuer: testIssuer, Audience: jwt.ClaimStrings{testAudience}, Subject: testPlayerID,
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)), ID: "jti-1",
			}
			c.Alloc, c.Srv = testAllocationID, testServerID
			tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
			tok.Header["kid"] = kid
			signed, err := tok.SignedString(ed25519.PrivateKey(priv))
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			_, err = testVerifier(kid, pub, 0, time.Now).Verify(signed)
			if !errors.Is(err, token.ErrInvalid) {
				t.Fatalf("Verify = %v, want ErrInvalid", err)
			}
			if !strings.Contains(err.Error(), "cnf") && !strings.Contains(err.Error(), "role") {
				t.Errorf("error does not say what was wrong: %v", err)
			}
		})
	}
}
