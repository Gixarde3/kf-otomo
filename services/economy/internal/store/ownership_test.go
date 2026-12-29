package store_test

import (
	"fmt"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// TestOwnsReadsTheInventoryRow: the ownership read chat asks before it accepts an attachment is
// one row's existence, and it has to answer the same thing Inventory does — a player who holds a
// stack holds it, a player who holds nothing does not, and another player's copy is not theirs.
//
// The rows are written directly: ownership is a fact about inventory_item, and a test that went
// through a grant would be proving the grant rather than this read.
func TestOwnsReadsTheInventoryRow(t *testing.T) {
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	ledger := store.NewLedger(db, nil, nil)

	holder := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0000000000a1")
	other := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0000000000b2")
	for _, row := range []struct {
		id        string
		player    uuid.UUID
		item      string
		qty       int64
		uniqueRef string
	}{
		{"018f4a3e-1c2d-7abc-8def-000000000101", holder, "item.one", 1, ""},
		{"018f4a3e-1c2d-7abc-8def-000000000102", holder, "item.stack", 3, ""},
		{"018f4a3e-1c2d-7abc-8def-000000000103", other, "item.one", 1, ""},
	} {
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO inventory_item (id, player_id, item_id, qty, unique_ref, source)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, 'test')`,
			row.id, row.player.String(), row.item, row.qty, row.uniqueRef); err != nil {
			t.Fatalf("write %s for %s: %v", row.item, row.player, err)
		}
	}

	cases := []struct {
		name   string
		player uuid.UUID
		item   string
		want   bool
	}{
		{"holds a possession", holder, "item.one", true},
		{"holds a stack", holder, "item.stack", true},
		{"holds nothing of an item another player has", holder, "item.elsewhere", false},
		{"an item id the catalogue never declared", holder, "item.undeclared", false},
		{"another player's possession is not this player's", other, "item.stack", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ledger.Owns(ctx, tc.player, tc.item)
			if err != nil {
				t.Fatalf("Owns: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Owns(%s, %s) = %t, want %t", tc.player, tc.item, got, tc.want)
			}
		})
	}

	// And it follows the write: an item granted after the question was asked is owned, which is
	// why chat asks rather than caching an answer.
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO inventory_item (id, player_id, item_id, qty, unique_ref, source)
		VALUES ('018f4a3e-1c2d-7abc-8def-000000000104', $1::uuid, 'item.later', 1, '', 'test')`,
		holder.String()); err != nil {
		t.Fatalf("write the later grant: %v", err)
	}
	owned, err := ledger.Owns(ctx, holder, "item.later")
	if err != nil {
		t.Fatalf("Owns after a grant: %v", err)
	}
	if !owned {
		t.Fatal("an item granted after the first read is not reported as owned")
	}
}

// TestOwnedItemsListsByPrefixPerPlayer: the batch read behind a peer-hosted roster. Each named
// player is present (empty when they hold nothing that matches), only items with
// the prefix count, the prefix is literal (an underscore is not a wildcard), and an unnamed
// player's items never appear.
func TestOwnedItemsListsByPrefixPerPlayer(t *testing.T) {
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	ledger := store.NewLedger(db, nil, nil)

	a := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0000000000c1")
	b := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0000000000c2")
	stranger := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0000000000c3")
	for i, row := range []struct {
		player uuid.UUID
		item   string
		qty    int64
	}{
		{a, "spell.fireball", 1},
		{a, "spell.water_slicer", 1},
		{a, "resource.water", 5},
		{a, "spellbook", 1}, // "spell" but not "spell."
		{stranger, "spell.thorn_turret", 1},
	} {
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO inventory_item (id, player_id, item_id, qty, unique_ref, source)
			VALUES ($1::uuid, $2::uuid, $3, $4, '', 'test')`,
			fmt.Sprintf("018f4a3e-1c2d-7abc-8def-0000000002%02d", i), row.player.String(), row.item, row.qty); err != nil {
			t.Fatalf("write %s: %v", row.item, err)
		}
	}

	got, err := ledger.OwnedItems(ctx, []uuid.UUID{a, b}, "spell.")
	if err != nil {
		t.Fatalf("OwnedItems: %v", err)
	}
	if fmt.Sprint(got[a.String()]) != "[spell.fireball spell.water_slicer]" {
		t.Errorf("a = %v", got[a.String()])
	}
	if l, ok := got[b.String()]; !ok || len(l) != 0 {
		t.Errorf("b = %v (present %t), want an empty list", l, ok)
	}
	if _, ok := got[stranger.String()]; ok || len(got) != 2 {
		t.Errorf("answer names %d players: %v", len(got), got)
	}
	if lit, err := ledger.OwnedItems(ctx, []uuid.UUID{a}, "spell_"); err != nil || len(lit[a.String()]) != 0 {
		t.Errorf(`prefix "spell_" matched %v (%v): the prefix must be literal`, lit[a.String()], err)
	}
}
