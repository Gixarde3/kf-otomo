package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/auth"
	"github.com/otomo-live/otomo/services/fleet/internal/auth/authtest"
)

func ready(t *testing.T, k *authtest.Keys) {
	t.Helper()
	for i := 0; i < 500 && !k.Verifier.Ready(context.Background()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStaffTokenAcceptedAndOtherDomainsRefused(t *testing.T) {
	k := authtest.New(t)
	ready(t, k)
	ctx := context.Background()
	id, reason := k.Verifier.Verify(ctx, k.Token(t, "acct-1", []string{"admin"}, nil))
	if reason != "" || !id.HasRoleAtLeast(auth.RoleAdmin) || id.Actor != "acct-1" {
		t.Fatalf("staff token: %+v %q", id, reason)
	}
	// Signed with the right key but issued for players: refused on issuer and audience.
	player := k.Token(t, "018f4a3e-1c2d-7abc-8def-0123456789ab", nil, map[string]any{"iss": "https://auth.otomo.internal", "aud": []string{"otomo:player"}})
	if _, reason := k.Verifier.Verify(ctx, player); reason != auth.ReasonIssuerMismatch {
		t.Fatalf("player token: %q, want %q", reason, auth.ReasonIssuerMismatch)
	}
	if _, reason := k.Verifier.Verify(ctx, k.Token(t, "a", nil, map[string]any{"aud": []string{"otomo:player"}})); reason != auth.ReasonAudienceMismatch {
		t.Fatalf("wrong audience: %q", reason)
	}
	if _, reason := k.Verifier.Verify(ctx, k.Token(t, "a", nil, map[string]any{"exp": 1})); reason != auth.ReasonExpired {
		t.Fatalf("expired: %q", reason)
	}
	if _, reason := k.Verifier.Verify(ctx, ""); reason != auth.ReasonMissingToken {
		t.Fatalf("missing: %q", reason)
	}
	other := authtest.New(t)
	if _, reason := k.Verifier.Verify(ctx, other.Token(t, "a", []string{"admin"}, nil)); reason == "" {
		t.Fatal("a token signed by another key was accepted")
	}
	if id, _ := k.Verifier.Verify(ctx, k.Token(t, "a", []string{"viewer", "superuser"}, nil)); id.HasRoleAtLeast(auth.RoleLiveOps) {
		t.Fatal("an unknown role granted something")
	}
}
