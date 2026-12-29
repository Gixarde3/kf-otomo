package store_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// Per-item attrs, on a real Postgres. What these prove, in the order the ticket asks for them:
//
//   - attrs round-trip: written through the route's operation, read back through the player
//     route's own read, and present in the column and the journal;
//   - an item the player does not hold is refused, and writes nothing;
//   - a replayed key applies once, and a different key applies again;
//   - the level-up is one call — copies, currency, level — and a failure in any leg rolls back
//     the money as well as the level (proved by counting the rows, not by trusting the error);
//   - attrs belong to the possession row, so they survive a partial consume and go with the row
//     when the last copy does. That is a choice, and it is this file's to state.

// i64 returns a pointer to v, which is how a patch says "set this key" rather than "leave it".
func i64(v int64) *int64 { return &v }

// attrsOf reads the stored column directly, so a test can tell what the route answered from what
// is actually on the row.
func (f *richFixture) attrsOf(t *testing.T, player uuid.UUID, item string) attrs.Attrs {
	t.Helper()
	var raw []byte
	err := f.db.Pool.QueryRow(f.ctx,
		`SELECT attrs FROM inventory_item WHERE player_id = $1::uuid AND item_id = $2`,
		player.String(), item).Scan(&raw)
	if err != nil {
		t.Fatalf("read attrs for %s: %v", item, err)
	}
	got, err := attrs.Decode(raw)
	if err != nil {
		t.Fatalf("decode attrs for %s: %v", item, err)
	}
	return got
}

// countRows counts a table's rows for one player. The table name is a literal at every call site.
func (f *richFixture) countRows(t *testing.T, table string, player uuid.UUID) int {
	t.Helper()
	var n int
	if err := f.db.Pool.QueryRow(f.ctx,
		`SELECT count(*) FROM `+table+` WHERE player_id = $1::uuid`, player.String()).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// countEntries counts the money journal's rows for one player. ledger_entry has no player_id: it
// names accounts, so the count goes through the player's own.
func (f *richFixture) countEntries(t *testing.T, player uuid.UUID) int {
	t.Helper()
	var n int
	if err := f.db.Pool.QueryRow(f.ctx, `
		SELECT count(*)
		FROM ledger_entry e JOIN ledger_account a ON a.id = e.account_id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid`, player.String()).Scan(&n); err != nil {
		t.Fatalf("count ledger entries: %v", err)
	}
	return n
}

// itemsOf finds one item in the player route's answer, or fails.
func (f *richFixture) itemsOf(t *testing.T, player uuid.UUID, item string) (int64, attrs.Attrs) {
	t.Helper()
	owned, err := f.ledger.Inventory(f.ctx, player)
	if err != nil {
		t.Fatalf("inventory: %v", err)
	}
	for _, it := range owned {
		if it.Item == item {
			return it.Qty, it.Attrs
		}
	}
	t.Fatalf("%s is not in the inventory: %+v", item, owned)
	return 0, nil
}

// TestItemAttrsRoundTrip: a set is stored, read back by the player route beside the quantity, and
// journalled — the three places a value has to be for it to be the ledger's rather than the game's.
func TestItemAttrsRoundTrip(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.grantClass(t, player, "milestone.b", "attrs-1"); err != nil {
		t.Fatalf("grant: %v", err)
	}

	available := time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC)
	res, err := f.ledger.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: player,
		ItemID:   "item:1001",
		Set:      attrs.P("level", 4, "counter", 2, "available_at", available),
		Key:      "attrs-set-1",
		Reason:   "item.upgrade",
		Ref:      "item:1001",
	})
	if err != nil {
		t.Fatalf("SetAttrs: %v", err)
	}
	if res.Attrs.Int("level") != 4 || res.Attrs.Int("counter") != 2 {
		t.Errorf("the answer reports %+v, want level 4 counter 2", res.Attrs)
	}

	qty, got := f.itemsOf(t, player, "item:1001")
	if qty != 1 {
		t.Errorf("qty = %d, want 1", qty)
	}
	if got.Int("level") != 4 || got.Int("counter") != 2 {
		t.Errorf("the player route reports %+v, want level 4 counter 2", got)
	}
	if at, ok := got.Time("available_at"); !ok || !at.Equal(available) {
		t.Errorf("available_at = %v, want %v", at, available)
	}

	if stored := f.attrsOf(t, player, "item:1001"); stored.Int("level") != 4 || stored.Int("counter") != 2 {
		t.Errorf("the column holds %+v, want level 4 counter 2", stored)
	}
	if n := f.countRows(t, "inventory_attr_event", player); n != 1 {
		t.Errorf("journal rows = %d, want 1", n)
	}

	// A second set changes only the key it names: the level stays where the first set put it.
	if _, err := f.ledger.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: player, ItemID: "item:1001",
		Set: attrs.P("counter", 3, "available_at", nil),
		Key: "attrs-set-2", Reason: "item.attempt",
	}); err != nil {
		t.Fatalf("second SetAttrs: %v", err)
	}
	stored := f.attrsOf(t, player, "item:1001")
	if stored.Int("level") != 4 || stored.Int("counter") != 3 || hasTime(stored, "available_at") {
		t.Errorf("after a partial patch the column holds %+v, want level 4 counter 3 no available_at", stored)
	}
}

// TestItemAttrsRefusedForAnItemThePlayerDoesNotHold: attrs describe a possession, so there has to
// be one. A known item the player has none of is a 409; a name the catalogue does not have is a
// 422; neither writes a row or a journal entry.
func TestItemAttrsRefusedForAnItemThePlayerDoesNotHold(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 1)

	_, err := f.ledger.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: player, ItemID: "item:1002",
		Set: attrs.P("level", 1), Key: "not-held-1", Reason: "item.upgrade",
	})
	if !errors.Is(err, ledger.ErrItemNotHeld) {
		t.Fatalf("set attrs on an unheld item = %v, want ErrItemNotHeld", err)
	}

	_, err = f.ledger.AdvanceAttr(f.ctx, ledger.AdvanceRequest{
		PlayerID: player, ItemID: "item:1002",
		Advance: attrs.Advance{Field: "level", By: 1}, Key: "not-held-2", Reason: "item.upgrade",
	})
	if !errors.Is(err, ledger.ErrItemNotHeld) {
		t.Fatalf("advance on an unheld item = %v, want ErrItemNotHeld", err)
	}

	_, err = f.ledger.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: player, ItemID: "item:9999",
		Set: attrs.P("level", 1), Key: "not-known-1", Reason: "item.upgrade",
	})
	if !errors.Is(err, ledger.ErrUnknownItem) {
		t.Fatalf("set attrs on an unknown item = %v, want ErrUnknownItem", err)
	}

	if n := f.countRows(t, "inventory_attr_event", player); n != 0 {
		t.Errorf("journal rows = %d, want 0: a refused call writes nothing", n)
	}
	if n := f.countRows(t, "inventory_item", player); n != 0 {
		t.Errorf("inventory rows = %d, want 0: attrs may not create a possession", n)
	}
	// The refused keys were never claimed, so a corrected retry under the same key must work.
	if _, err := f.grantClass(t, player, "milestone.b", "give-item"); err != nil {
		t.Fatalf("grant item: %v", err)
	}
	if _, err := f.ledger.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: player, ItemID: "item:1001",
		Set: attrs.P("level", 1), Key: "not-held-1", Reason: "item.upgrade",
	}); err != nil {
		t.Errorf("the key of a refused call is spent: %v", err)
	}
}

// TestItemAttrsReplayAppliesOnce: the same key answers the same body and moves the level once; a
// different key moves it again, because that is a second decision rather than a retry.
func TestItemAttrsReplayAppliesOnce(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.grantClass(t, player, "milestone.b", "replay-1"); err != nil {
		t.Fatalf("grant: %v", err)
	}

	first, err := f.ledger.AdvanceAttr(f.ctx, ledger.AdvanceRequest{
		PlayerID: player, ItemID: "item:1001",
		Advance: attrs.Advance{Field: "level", By: 1, Max: 10},
		Key:     "bump-1", Reason: "item.upgrade",
	})
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if first.Value != 1 || first.Replayed {
		t.Fatalf("first advance = value %d replayed %v, want 1 false", first.Value, first.Replayed)
	}

	second, err := f.ledger.AdvanceAttr(f.ctx, ledger.AdvanceRequest{
		PlayerID: player, ItemID: "item:1001",
		Advance: attrs.Advance{Field: "level", By: 1, Max: 10},
		Key:     "bump-1", Reason: "item.upgrade",
	})
	if err != nil {
		t.Fatalf("replayed advance: %v", err)
	}
	if !second.Replayed || second.Value != 1 {
		t.Errorf("replay = value %d replayed %v, want the stored 1 and true", second.Value, second.Replayed)
	}
	if got := f.attrsOf(t, player, "item:1001"); got.Int("level") != 1 {
		t.Errorf("level = %d after a replay, want 1", got.Int("level"))
	}
	if n := f.countRows(t, "inventory_attr_event", player); n != 1 {
		t.Errorf("journal rows = %d, want 1: a replay writes no journal entry", n)
	}

	third, err := f.ledger.AdvanceAttr(f.ctx, ledger.AdvanceRequest{
		PlayerID: player, ItemID: "item:1001",
		Advance: attrs.Advance{Field: "level", By: 1, Max: 10},
		Key:     "bump-2", Reason: "item.upgrade",
	})
	if err != nil {
		t.Fatalf("third advance: %v", err)
	}
	if third.Value != 2 || third.Replayed {
		t.Errorf("a new key = value %d replayed %v, want 2 false", third.Value, third.Replayed)
	}
}

// TestItemLevelUpIsOneCall: spend the copies, pay the currency and raise the level in one call —
// and every part of it lands, with the journal showing the level it produced.
func TestItemLevelUpIsOneCall(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 5)                                                             // 500 coin
	if _, err := f.grantClass(t, player, "milestone.b", "milestone-1"); err != nil { // +500 coin, the item
		t.Fatalf("grant item: %v", err)
	}
	if _, err := f.grantClass(t, player, "event.copies", "copies-1"); err != nil { // 3 duplicate copies
		t.Fatalf("grant copies: %v", err)
	}
	if got := f.itemQty(t, player, "copy:1001"); got != 3 {
		t.Fatalf("copies held = %d, want 3", got)
	}
	if got := f.balance(t, player, "coin"); got != 1000 {
		t.Fatalf("coin = %d, want 1000", got)
	}

	next := f.now.Add(30 * time.Minute)
	res, err := f.ledger.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID:   player,
		ItemID:     "item:1001",
		Items:      []ledger.ItemQty{{Item: "copy:1001", Qty: 3}},
		Currencies: []ledger.MoneyQty{{Currency: "coin", Amount: 1000}},
		Advance:    &attrs.Advance{Field: "level", By: 1, Max: 10},
		Set:        ptr(attrs.P("counter", 0, "available_at", next)),
		Key:        "buildup-1",
		Reason:     "item.upgrade",
		Ref:        "item:1001",
	})
	if err != nil {
		t.Fatalf("level-up: %v", err)
	}
	if res.Attrs == nil || res.Attrs.Int("level") != 1 || res.Attrs.Int("counter") != 0 {
		t.Fatalf("the call reports attrs %+v, want level 1 counter 0", res.Attrs)
	}
	if at, ok := res.Attrs.Time("available_at"); !ok || !at.Equal(next) {
		t.Errorf("available_at = %v, want %v", at, next)
	}
	if len(res.Items) != 1 || res.Items[0].Item != "copy:1001" || res.Items[0].Qty != 3 {
		t.Errorf("items consumed = %+v, want one copy leg of 3", res.Items)
	}
	if len(res.Entries) != 2 {
		t.Errorf("ledger entries = %d, want a debit and a credit", len(res.Entries))
	}
	if got := f.itemQty(t, player, "copy:1001"); got != 0 {
		t.Errorf("copies held = %d, want 0", got)
	}
	if got := f.balance(t, player, "coin"); got != 0 {
		t.Errorf("coin = %d, want 0", got)
	}
	stored := f.attrsOf(t, player, "item:1001")
	if stored.Int("level") != 1 || stored.Int("counter") != 0 {
		t.Errorf("the column holds %+v, want level 1 counter 0", stored)
	}
	if n := f.countRows(t, "inventory_attr_event", player); n != 1 {
		t.Errorf("journal rows = %d, want 1", n)
	}
}

// TestItemLevelUpRollsBackThePriceWhenACopyIsMissing: the money is debited before the items are
// taken, which is the order that keeps the locks consistent — so this is the case that proves the
// transaction, not just the validation: the debit succeeds and the missing copy still takes the
// whole call, money included, back to where it was.
func TestItemLevelUpRollsBackThePriceWhenACopyIsMissing(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 5)
	if _, err := f.grantClass(t, player, "milestone.b", "milestone-1"); err != nil {
		t.Fatalf("grant item: %v", err)
	}
	if _, err := f.grantClass(t, player, "event.copies", "copies-1"); err != nil { // 3 duplicate copies
		t.Fatalf("grant copies: %v", err)
	}

	before := f.countEntries(t, player)
	_, err := f.ledger.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID:   player,
		ItemID:     "item:1001",
		Items:      []ledger.ItemQty{{Item: "copy:1001", Qty: 5}}, // three held
		Currencies: []ledger.MoneyQty{{Currency: "coin", Amount: 1000}},
		Advance:    &attrs.Advance{Field: "level", By: 1, Max: 10},
		Key:        "buildup-short",
		Reason:     "item.upgrade",
		Ref:        "item:1001",
	})
	if !errors.Is(err, ledger.ErrInsufficientItems) {
		t.Fatalf("level-up short of copies = %v, want ErrInsufficientItems", err)
	}

	if got := f.balance(t, player, "coin"); got != 1000 {
		t.Errorf("coin = %d, want the 1000 the player had: the debit must roll back with the refused consume", got)
	}
	if got := f.itemQty(t, player, "copy:1001"); got != 3 {
		t.Errorf("copies held = %d, want 3", got)
	}
	if got := f.attrsOf(t, player, "item:1001"); !got.IsZero() {
		t.Errorf("attrs = %+v, want nothing: the level must not land without the price", got)
	}
	if n := f.countRows(t, "inventory_attr_event", player); n != 0 {
		t.Errorf("journal rows = %d, want 0", n)
	}
	if n := f.countEntries(t, player); n != before {
		t.Errorf("ledger entries = %d, want the %d before the call: nothing moved", n, before)
	}
	// The key was not burnt either: the caller may retry once it has the copies.
	if _, err := f.grantClass(t, player, "event.copies", "copies-2"); err != nil {
		t.Fatalf("second grant: %v", err)
	}
	if _, err := f.ledger.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID:   player,
		ItemID:     "item:1001",
		Items:      []ledger.ItemQty{{Item: "copy:1001", Qty: 5}},
		Currencies: []ledger.MoneyQty{{Currency: "coin", Amount: 1000}},
		Advance:    &attrs.Advance{Field: "level", By: 1, Max: 10},
		Key:        "buildup-short",
		Reason:     "item.upgrade",
		Ref:        "item:1001",
	}); err != nil {
		t.Errorf("the retry under the same key = %v, want it to apply once the copies are there", err)
	}
}

// TestItemLevelUpRefusedAtTheCeilingRollsBackThePrice: the max level is enforced inside the same
// transaction as the price, so a button pressed at level 10 charges nothing.
func TestItemLevelUpRefusedAtTheCeilingRollsBackThePrice(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	f.seed(t, player, 5)
	if _, err := f.grantClass(t, player, "milestone.b", "milestone-1"); err != nil {
		t.Fatalf("grant item: %v", err)
	}
	if _, err := f.grantClass(t, player, "event.copies", "copies-1"); err != nil {
		t.Fatalf("grant copies: %v", err)
	}
	if _, err := f.ledger.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: player, ItemID: "item:1001",
		Set: attrs.P("level", 10), Key: "to-max", Reason: "item.upgrade",
	}); err != nil {
		t.Fatalf("set level 10: %v", err)
	}

	_, err := f.ledger.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID:   player,
		ItemID:     "item:1001",
		Items:      []ledger.ItemQty{{Item: "copy:1001", Qty: 3}},
		Currencies: []ledger.MoneyQty{{Currency: "coin", Amount: 500}},
		Advance:    &attrs.Advance{Field: "level", By: 1, Max: 10},
		Key:        "buildup-at-max",
		Reason:     "item.upgrade",
		Ref:        "item:1001",
	})
	if !errors.Is(err, ledger.ErrAttrsAboveMax) {
		t.Fatalf("level-up at the ceiling = %v, want ErrAttrsAboveMax", err)
	}
	if got := f.balance(t, player, "coin"); got != 1000 {
		t.Errorf("coin = %d, want 1000: a refused level-up charges nothing", got)
	}
	if got := f.itemQty(t, player, "copy:1001"); got != 3 {
		t.Errorf("copies held = %d, want 3", got)
	}
	if got := f.attrsOf(t, player, "item:1001"); got.Int("level") != 10 {
		t.Errorf("level = %d, want the unchanged 10", got.Int("level"))
	}
}

// TestItemAttrsBelongToThePossession is the choice this ticket makes, stated: attrs are the state
// of one row, so they survive a partial consume and are gone with the row when the last copy is.
// A game that wants state to outlive the thing it describes is describing a different item, which
// is the row it should keep.
func TestItemAttrsBelongToThePossession(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.grantClass(t, player, "event.copies", "copies-1"); err != nil { // 3 duplicate copies
		t.Fatalf("grant copies: %v", err)
	}
	if _, err := f.ledger.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: player, ItemID: "copy:1001",
		Set: attrs.P("counter", 2), Key: "frag-counter-1", Reason: "item.attempt",
	}); err != nil {
		t.Fatalf("set counter: %v", err)
	}

	// One copy goes: the row stays, so the state it carries stays.
	if _, err := f.ledger.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID: player, ItemID: "copy:1001", Qty: 1,
		Key: "use-1", Reason: "item.use",
	}); err != nil {
		t.Fatalf("consume one: %v", err)
	}
	if got := f.attrsOf(t, player, "copy:1001"); got.Int("counter") != 2 {
		t.Errorf("counter = %d after a partial consume, want 2", got.Int("counter"))
	}

	// The last copy goes: the row is deleted, so the attrs go with it.
	if _, err := f.ledger.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID: player, ItemID: "copy:1001", Qty: 2,
		Key: "use-2", Reason: "item.use",
	}); err != nil {
		t.Fatalf("consume the rest: %v", err)
	}
	if _, err := f.ledger.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: player, ItemID: "copy:1001",
		Set: attrs.P("counter", 3), Key: "frag-counter-2", Reason: "item.attempt",
	}); !errors.Is(err, ledger.ErrItemNotHeld) {
		t.Errorf("set attrs after the last copy = %v, want ErrItemNotHeld", err)
	}

	// And a re-grant starts a fresh row with nothing set on it.
	if _, err := f.grantClass(t, player, "event.copies", "copies-2"); err != nil {
		t.Fatalf("re-grant: %v", err)
	}
	// Read from the column: the player route reports an unset integer of the default set as 0.
	got := f.attrsOf(t, player, "copy:1001")
	if !got.IsZero() {
		t.Errorf("attrs after a re-grant = %+v, want nothing", got)
	}
}

// TestItemAttrsJournalIsAppendOnly: the attrs journal is a journal, for the same reason the item
// journal is.
func TestItemAttrsJournalIsAppendOnly(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.grantClass(t, player, "milestone.b", "journal-1"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	if _, err := f.ledger.AdvanceAttr(f.ctx, ledger.AdvanceRequest{
		PlayerID: player, ItemID: "item:1001",
		Advance: attrs.Advance{Field: "level", By: 1, Max: 10}, Key: "journal-bump", Reason: "item.upgrade",
	}); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if _, err := f.db.Pool.Exec(f.ctx, `UPDATE inventory_attr_event SET reason = 'rewritten'`); err == nil {
		t.Error("an attrs event was updated")
	}
	if _, err := f.db.Pool.Exec(f.ctx, `DELETE FROM inventory_attr_event`); err == nil {
		t.Error("an attrs event was deleted")
	}
}

// TestItemAdvanceStormOnOneKey: eight callers pressing one button with one key advance once. The
// key is claimed before the row lock, so the losers wait on the idempotency row and read the
// winner's answer rather than each advancing.
func TestItemAdvanceStormOnOneKey(t *testing.T) {
	f := newRich(t)
	player := uuid.New()
	if _, err := f.grantClass(t, player, "milestone.b", "storm-1"); err != nil {
		t.Fatalf("grant: %v", err)
	}

	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = f.ledger.AdvanceAttr(f.ctx, ledger.AdvanceRequest{
				PlayerID: player, ItemID: "item:1001",
				Advance: attrs.Advance{Field: "level", By: 1, Max: 10},
				Key:     "storm-key", Reason: "item.upgrade",
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	if got := f.attrsOf(t, player, "item:1001"); got.Int("level") != 1 {
		t.Errorf("level = %d after a storm on one key, want 1", got.Int("level"))
	}
	if n := f.countRows(t, "inventory_attr_event", player); n != 1 {
		t.Errorf("journal rows = %d after a storm on one key, want 1", n)
	}
}

// ptr returns a pointer to a patch, which is how a consume says "and change these attrs".
func ptr(p attrs.Patch) *attrs.Patch { return &p }

func hasTime(a attrs.Attrs, name string) bool { _, ok := a.Time(name); return ok }
