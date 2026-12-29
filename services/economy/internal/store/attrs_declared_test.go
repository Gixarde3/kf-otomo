package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// Item attributes declared by the instance, on a real Postgres: a custom integer written, advanced
// and held to its max; a timestamp; a field refused when undeclared; a field removed from the
// declaration that is still read; and the item read showing it all.

const declaredRules = `{
  "currencies": ["coin"],
  "items": [{"id": "gear_a", "stackable": false}],
  "classes": {"c": [{"currency": "coin", "amount": 1}]},
  "item_attrs": {
    "level":          {"type": "integer", "min": 0, "max": 5},
    "durability":     {"type": "integer", "min": 0, "max": 100},
    "xp":             {"type": "integer"},
    "counter":        {"type": "integer", "min": 0},
    "cooldown_until": {"type": "timestamp"}
  }
}`

// withoutCounter is the same instance after an operator removed counter from the declaration.
const withoutCounter = `{
  "currencies": ["coin"],
  "items": [{"id": "gear_a", "stackable": false}],
  "classes": {"c": [{"currency": "coin", "amount": 1}]},
  "item_attrs": {
    "level":          {"type": "integer", "min": 0, "max": 5},
    "durability":     {"type": "integer", "min": 0, "max": 100},
    "cooldown_until": {"type": "timestamp"}
  }
}`

type declaredFixture struct {
	l      *store.Ledger
	ctx    context.Context
	db     *store.DB
	player uuid.UUID
	set    *rules.Set
}

func newDeclared(t *testing.T, doc string) *declaredFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	f := &declaredFixture{db: db, ctx: ctx, player: uuid.New()}
	f.useRules(t, doc)
	f.l = store.NewLedger(db, func() *rules.Set { return f.set }, nil)
	return f
}

func (f *declaredFixture) useRules(t *testing.T, doc string) {
	t.Helper()
	set, err := rules.Load(map[string][]byte{rules.NamespaceRules: []byte(doc)}, "1", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	f.set = set
}

// hold inserts a possession carrying the given stored attrs.
func (f *declaredFixture) hold(t *testing.T, stored string) {
	t.Helper()
	if _, err := f.db.Pool.Exec(f.ctx, `
		INSERT INTO inventory_item (id, player_id, item_id, qty, source, attrs)
		VALUES ($1, $2::uuid, 'gear_a', 1, 'test', $3::jsonb)`,
		uuid.New().String(), f.player.String(), stored); err != nil {
		t.Fatalf("insert possession: %v", err)
	}
}

func (f *declaredFixture) stored(t *testing.T) attrs.Attrs {
	t.Helper()
	var raw []byte
	if err := f.db.Pool.QueryRow(f.ctx,
		`SELECT attrs FROM inventory_item WHERE player_id = $1::uuid AND item_id = 'gear_a'`,
		f.player.String()).Scan(&raw); err != nil {
		t.Fatalf("read attrs: %v", err)
	}
	got, err := attrs.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *declaredFixture) set1(t *testing.T, key string, p attrs.Patch) (ledger.AttrsResult, error) {
	t.Helper()
	return f.l.SetAttrs(f.ctx, ledger.AttrsRequest{
		PlayerID: f.player, ItemID: "gear_a", Set: p, Key: key, Reason: "item.test",
	})
}

func (f *declaredFixture) advance(t *testing.T, key string, a attrs.Advance) (ledger.AdvanceResult, error) {
	t.Helper()
	return f.l.AdvanceAttr(f.ctx, ledger.AdvanceRequest{
		PlayerID: f.player, ItemID: "gear_a", Advance: a, Key: key, Reason: "item.test",
	})
}

func (f *declaredFixture) events(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.db.Pool.QueryRow(f.ctx,
		`SELECT count(*) FROM inventory_attr_event WHERE player_id = $1::uuid`, f.player.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestDeclaredIntegerIsWrittenAdvancedAndHeldToItsMax: a field the platform never heard of at
// compile time takes a write, an advance, and a refusal at its declared max, and a refused call
// writes nothing.
func TestDeclaredIntegerIsWrittenAdvancedAndHeldToItsMax(t *testing.T) {
	f := newDeclared(t, declaredRules)
	f.hold(t, `{}`)

	if res, err := f.set1(t, "dur-1", attrs.P("durability", 90, "xp", 12)); err != nil || res.Attrs.Int("durability") != 90 {
		t.Fatalf("set durability: %+v, %v", res, err)
	}
	res, err := f.advance(t, "dur-2", attrs.Advance{Field: "durability", By: 5})
	if err != nil || res.Value != 95 || res.Attrs.Int("durability") != 95 || res.Attrs.Int("xp") != 12 {
		t.Fatalf("advance durability: %+v, %v", res, err)
	}
	// An advance on another declared integer moves that one only.
	if res, err := f.advance(t, "xp-1", attrs.Advance{Field: "xp", By: 30}); err != nil || res.Value != 42 || res.Attrs.Int("durability") != 95 {
		t.Fatalf("advance xp: %+v, %v", res, err)
	}

	before := f.events(t)
	for key, adv := range map[string]attrs.Advance{
		"dur-over":  {Field: "durability", By: 6},
		"dur-loose": {Field: "durability", By: 6, Max: 1000},
	} {
		if _, err := f.advance(t, key, adv); !errors.Is(err, ledger.ErrAttrsAboveMax) {
			t.Errorf("%s: err = %v, want ErrAttrsAboveMax", key, err)
		}
	}
	if got := f.stored(t).Int("durability"); got != 95 {
		t.Errorf("durability = %d after refused advances, want the unchanged 95", got)
	}
	if f.events(t) != before {
		t.Error("a refused advance wrote a journal row")
	}

	// A set is held to the same bounds, and its refusal is a schema error, not an unknown field.
	_, err = f.set1(t, "dur-bad", attrs.P("durability", 101))
	if !errors.Is(err, attrs.ErrInvalid) || errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("durability 101 = %v, want ErrInvalid and not ErrUnknown", err)
	}
	// The refused key is not burnt: the same key works with a good value.
	if _, err := f.set1(t, "dur-bad", attrs.P("durability", 100)); err != nil {
		t.Errorf("retry of a refused key: %v", err)
	}
}

// TestUndeclaredFieldIsRefusedOnEveryWritePath: set, advance and consume all stop at a name the
// declaration does not carry, naming it, and write nothing.
func TestUndeclaredFieldIsRefusedOnEveryWritePath(t *testing.T) {
	f := newDeclared(t, declaredRules)
	f.hold(t, `{"level": 1}`)
	before := f.events(t)

	if _, err := f.set1(t, "u-1", attrs.P("available_at", time.Now())); !errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("set of an undeclared field = %v, want ErrUnknown", err)
	}
	if _, err := f.set1(t, "u-2", attrs.P("level", 2, "stamina", 3)); !errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("set with one undeclared field among good ones = %v, want ErrUnknown", err)
	}
	if _, err := f.advance(t, "u-3", attrs.Advance{Field: "stamina", By: 1}); !errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("advance of an undeclared field = %v, want ErrUnknown", err)
	}
	_, err := f.advance(t, "u-4", attrs.Advance{Field: "cooldown_until", By: 1})
	if !errors.Is(err, attrs.ErrInvalid) || errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("advance of a timestamp = %v, want ErrInvalid (declared, but not an integer)", err)
	}
	patch := attrs.P("stamina", 1)
	if _, err := f.l.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID: f.player, ItemID: "gear_a", Set: &patch, Key: "u-5", Reason: "item.test",
	}); !errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("consume with an undeclared attrs patch = %v, want ErrUnknown", err)
	}
	adv := attrs.Advance{Field: "stamina", By: 1}
	if _, err := f.l.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID: f.player, ItemID: "gear_a", Advance: &adv, Key: "u-6", Reason: "item.test",
	}); !errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("consume with an undeclared advance = %v, want ErrUnknown", err)
	}

	if got := f.stored(t); got.Int("level") != 1 || len(got) != 1 || f.events(t) != before {
		t.Errorf("a refused write left %v and %d new journal rows", got, f.events(t)-before)
	}
}

// TestConsumeCarriesDeclaredAttrs: the upgrade path takes a declared field in both forms.
func TestConsumeCarriesDeclaredAttrs(t *testing.T) {
	f := newDeclared(t, declaredRules)
	f.hold(t, `{"durability": 10}`)
	patch := attrs.P("cooldown_until", time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC))
	res, err := f.l.Consume(f.ctx, ledger.ConsumeRequest{
		PlayerID: f.player, ItemID: "gear_a", Set: &patch,
		Advance: &attrs.Advance{Field: "durability", By: 15},
		Key:     "c-1", Reason: "item.test",
	})
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if res.Attrs == nil || res.Attrs.Int("durability") != 25 {
		t.Fatalf("consume attrs = %v, want durability 25", res.Attrs)
	}
	if at, ok := f.stored(t).Time("cooldown_until"); !ok || !at.Equal(time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC)) {
		t.Errorf("cooldown_until = %v (%v)", at, ok)
	}
}

// TestTimestampFieldIsNormalisedAndCleared.
func TestTimestampFieldIsNormalisedAndCleared(t *testing.T) {
	f := newDeclared(t, declaredRules)
	f.hold(t, `{}`)

	res, err := f.set1(t, "ts-1", attrs.P("cooldown_until", time.Date(2026, 11, 5, 17, 30, 0, 0, time.FixedZone("x", 8*3600))))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.Attrs["cooldown_until"]); got != `"2026-11-05T09:30:00Z"` {
		t.Errorf("stored as %s, want the UTC form", got)
	}
	for _, bad := range []string{`"tomorrow"`, `1762000000`, `"0001-01-01T00:00:00Z"`} {
		if _, err := f.set1(t, "ts-bad", attrs.Patch{"cooldown_until": json.RawMessage(bad)}); !errors.Is(err, attrs.ErrInvalid) {
			t.Errorf("cooldown_until %s = %v, want ErrInvalid", bad, err)
		}
	}
	if _, err := f.set1(t, "ts-2", attrs.P("cooldown_until", nil)); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.stored(t)["cooldown_until"]; ok {
		t.Error("null did not clear the timestamp")
	}
}

// TestRemovedFieldIsStillReadButNotWritten: dropping a field from the declaration does not erase it
// from rows that carry it, and does not let it be written again either.
func TestRemovedFieldIsStillReadButNotWritten(t *testing.T) {
	f := newDeclared(t, declaredRules)
	f.hold(t, `{}`)
	if _, err := f.set1(t, "r-1", attrs.P("counter", 9, "level", 2)); err != nil {
		t.Fatal(err)
	}

	f.useRules(t, withoutCounter)

	facts, err := f.l.Item(f.ctx, "gear_a", f.player)
	if err != nil {
		t.Fatal(err)
	}
	if facts.Attrs.Int("counter") != 9 || facts.Attrs.Int("level") != 2 {
		t.Errorf("item read = %v, want the removed counter still shown", facts.Attrs)
	}
	owned, err := f.l.Inventory(f.ctx, f.player)
	if err != nil || len(owned) != 1 || owned[0].Attrs.Int("counter") != 9 {
		t.Errorf("inventory read = %+v (%v), want the removed counter still shown", owned, err)
	}

	if _, err := f.set1(t, "r-2", attrs.P("counter", 10)); !errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("write of a removed field = %v, want ErrUnknown", err)
	}
	if _, err := f.advance(t, "r-3", attrs.Advance{Field: "counter", By: 1}); !errors.Is(err, attrs.ErrUnknown) {
		t.Errorf("advance of a removed field = %v, want ErrUnknown", err)
	}
	// Writing something else leaves it as it was.
	res, err := f.set1(t, "r-4", attrs.P("level", 3))
	if err != nil {
		t.Fatal(err)
	}
	if res.Attrs.Int("counter") != 9 || f.stored(t).Int("counter") != 9 {
		t.Errorf("a write to level disturbed the removed field: %v", f.stored(t))
	}
}

// TestItemReadShowsDeclaredAttrs: the item read and the player's inventory report what is held, as
// an object, with no zero invented for a declared field nobody set.
func TestItemReadShowsDeclaredAttrs(t *testing.T) {
	f := newDeclared(t, declaredRules)

	// The catalogue entry, and a player holding nothing: an object, never null.
	facts, err := f.l.Item(f.ctx, "gear_a", uuid.Nil())
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(facts); !strings.Contains(string(raw), `"attrs":{}`) {
		t.Errorf("catalogue read = %s, want attrs {}", raw)
	}

	f.hold(t, `{}`)
	if _, err := f.set1(t, "v-1", attrs.P("durability", 40)); err != nil {
		t.Fatal(err)
	}
	facts, err = f.l.Item(f.ctx, "gear_a", f.player)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(facts.Attrs)
	if string(raw) != `{"durability":40}` {
		t.Errorf("item read attrs = %s, want only what is held", raw)
	}
	owned, err := f.l.Inventory(f.ctx, f.player)
	if err != nil || len(owned) != 1 {
		t.Fatalf("inventory: %+v (%v)", owned, err)
	}
	if raw, _ = json.Marshal(owned[0].Attrs); string(raw) != `{"durability":40}` {
		t.Errorf("inventory attrs = %s", raw)
	}
}
