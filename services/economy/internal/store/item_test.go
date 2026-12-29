package store_test

import (
	"errors"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// TestItemReadsTheCatalogueAndThePossession: the one read that answers both halves of a display
// slot. The catalogue half is the rules document; the possession half is inventory_item. A
// player who holds nothing gets owned: false rather than an error, and a player who holds the
// item gets its attrs — which is what makes this one call enough for a caller that must decide
// "does this player have the thing" before it writes a pointer to it.
func TestItemReadsTheCatalogueAndThePossession(t *testing.T) {
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)

	set, err := rules.LoadEnv("coin",
		`[{"id":"card_title","stackable":false,"display_slot":"title"},{"id":"coin_token","stackable":true,"max_stack":99}]`,
		`{"match.default":[{"currency":"coin","amount":100}]}`, "")
	if err != nil {
		t.Fatalf("rules.LoadEnv: %v", err)
	}
	l := store.NewLedger(db, func() *rules.Set { return set }, nil)
	owner := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789a1")
	stranger := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789a2")

	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO inventory_item (id, player_id, item_id, qty, source, attrs)
		VALUES ($1, $2::uuid, 'card_title', 1, 'test', '{"level":4}'::jsonb)`,
		uuid.New().String(), owner.String()); err != nil {
		t.Fatalf("insert possession: %v", err)
	}

	// The catalogue, asked about nobody.
	facts, err := l.Item(ctx, "card_title", uuid.Nil())
	if err != nil {
		t.Fatalf("Item(catalogue): %v", err)
	}
	if facts.Item != "card_title" || facts.DisplaySlot != "title" || facts.Stackable {
		t.Errorf("facts = %+v, want card_title in slot title, not stackable", facts)
	}
	if facts.Owned != nil {
		t.Errorf("owned = %v, want absent when no player was named", *facts.Owned)
	}

	// The owner: held, with the attrs on the possession.
	facts, err = l.Item(ctx, "card_title", owner)
	if err != nil {
		t.Fatalf("Item(owner): %v", err)
	}
	if facts.Owned == nil || !*facts.Owned {
		t.Fatalf("owned = %v for a player holding it, want true", facts.Owned)
	}
	if facts.Attrs.Int("level") != 4 {
		t.Errorf("attrs = %+v, want the level the row carries", facts.Attrs)
	}

	// A player holding nothing: an answer, not an error.
	facts, err = l.Item(ctx, "card_title", stranger)
	if err != nil {
		t.Fatalf("Item(stranger): %v", err)
	}
	if facts.Owned == nil || *facts.Owned {
		t.Fatalf("owned = %v for a player holding nothing, want false", facts.Owned)
	}

	// An id the rules do not declare: refused before any query, because the rules are the
	// catalogue and no row can make an undeclared item exist.
	if _, err := l.Item(ctx, "no_such_item", owner); !errors.Is(err, ledger.ErrUnknownItem) {
		t.Errorf("Item(undeclared) = %v, want ledger.ErrUnknownItem", err)
	}
}
