package token_test

import (
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

// An agent token verifies with the same keys, issuer and audience as a browser token,
// carries exactly one role, and adds only the cli, agent and jti claims.
func TestIssueCLIVerifiesLikeABrowserToken(t *testing.T) {
	v, s, _ := newVerifier(t)
	now := time.Now().Truncate(time.Second)
	signed, err := s.IssueCLI(token.CLIToken{
		ID: "0b4f6a9e-0000-4000-8000-000000000001", Subject: "user-1", Name: "Ada (agent: x)",
		Role: "live_ops", Agent: "x", TTL: 2 * time.Hour,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	claims, reason := v.Verify(signed)
	if reason != "" {
		t.Fatalf("verify: %s", reason)
	}
	if !claims.CLI || claims.Agent != "x" || claims.ID == "" || len(claims.Roles) != 1 || claims.Roles[0] != "live_ops" {
		t.Errorf("claims %+v", claims)
	}
	if got := claims.ExpiresAt.Sub(now); got != 2*time.Hour {
		t.Errorf("ttl = %s, want the caller's 2h rather than the signer's", got)
	}
	for _, bad := range []token.CLIToken{
		{ID: "", Subject: "u", Role: "viewer", Agent: "a", TTL: time.Hour},
		{ID: "i", Subject: "u", Role: "", Agent: "a", TTL: time.Hour},
		{ID: "i", Subject: "u", Role: "viewer", Agent: "", TTL: time.Hour},
		{ID: "i", Subject: "u", Role: "viewer", Agent: "a", TTL: 0},
	} {
		if _, err := s.IssueCLI(bad, now); err == nil {
			t.Errorf("IssueCLI(%+v) signed an incomplete token", bad)
		}
	}
}
