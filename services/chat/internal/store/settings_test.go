package store_test

import (
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/store"
	"github.com/otomo-live/otomo/services/chat/internal/testdb"
)

func TestTranslationConsentRoundTrips(t *testing.T) {
	db, ctx := testdb.OpenSchema(t, 2)
	s := store.New(db)
	const player = "018f4a3e-1c2d-7abc-8def-0123456789ab"
	if c, err := s.TranslationConsent(ctx, player); err != nil || c != nil {
		t.Fatalf("before any choice = %v, %v; want unset", c, err)
	}
	for _, on := range []bool{true, false} {
		if err := s.SetTranslationConsent(ctx, player, on); err != nil {
			t.Fatal(err)
		}
		if c, err := s.TranslationConsent(ctx, player); err != nil || c == nil || *c != on {
			t.Fatalf("after choosing %v = %v, %v", on, c, err)
		}
	}
}
