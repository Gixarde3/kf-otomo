package identity_test

import (
	"context"
	"errors"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
)

// 01-auth §11.7 step 2: the fixture provider verifies a fixed test credential and
// returns ("fixture", "subject-1"); anything else is refused or malformed.
func TestTheFixtureProviderAcceptsOnlyItsFixedCredential(t *testing.T) {
	var p identity.Fixture
	s, err := p.Authenticate(context.Background(), body(`{"credential":"`+identity.FixtureCredential+`"}`))
	if err != nil || s != (identity.Subject{Method: "fixture", ExternalID: "subject-1"}) || p.Method() != "fixture" {
		t.Fatalf("fixed credential: %+v, %v", s, err)
	}
	var refusal *identity.Refusal
	if _, err := p.Authenticate(context.Background(), body(`{"credential":"something-else"}`)); !errors.As(err, &refusal) ||
		refusal.Status != 401 || refusal.Code != "invalid_credential" {
		t.Errorf("a wrong credential: %v, want a 401 invalid_credential refusal", err)
	}
	for _, b := range []string{`{}`, `{"credential":7}`, `null`} {
		if _, err := p.Authenticate(context.Background(), body(b)); !errors.Is(err, identity.ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", b, err)
		}
	}
}
