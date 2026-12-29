package store_test

// The copy_currency duplicate policy over Postgres: a duplicate grants one copy item and pays the
// currency, in the roll's transaction and under its key.

import (
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

const copyRollRules = `{
  "currencies": ["ticket", "force"],
  "items": [
    {"id": "gem:1", "stackable": false},
    {"id": "gem:2", "stackable": false},
    {"id": "gem_copy:1", "stackable": true, "max_stack": 2},
    {"id": "gem_copy:2", "stackable": true, "max_stack": 2}
  ],
  "classes": {"tickets": [{"currency": "ticket", "amount": 10}]}
}`

// One pool per disc, so a test decides what is drawn by which pool it rolls; and the same pool
// under the currency policy, to show the older policy is untouched beside the new one.
const copyRollPools = `{"pools": [
  {"id": "one", "cost": [{"currency": "ticket", "amount": 1}],
   "entries": [{"item": "gem:1", "weight": 1, "rarity": "r"}],
   "duplicates": {"policy": "copy_currency", "currency": "force", "amount": 50, "copy_item": "gem_copy:{id}"},
   "window": {}},
  {"id": "two", "cost": [{"currency": "ticket", "amount": 1}],
   "entries": [{"item": "gem:2", "weight": 1, "rarity": "r"}],
   "duplicates": {"policy": "currency", "currency": "force", "amount": 50},
   "window": {}}
]}`

func newCopyRollEnv(t *testing.T) *itemCostEnv {
	t.Helper()
	db, ctx := reviewDB(t)
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(copyRollRules),
		rules.NamespaceGacha: []byte(copyRollPools),
	}, "r", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	now := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	l := store.NewLedger(db, func() *rules.Set { return set }, nil).WithClock(func() time.Time { return now })
	e := &itemCostEnv{db: db, ctx: ctx, l: l, set: set, p: uuid.New()}
	e.grant(t, "tickets", "seed")
	return e
}

func (e *itemCostEnv) roll(t *testing.T, pool, key string, n int64) ledger.RollResult {
	t.Helper()
	res, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: pool, Count: n, Key: key})
	if err != nil {
		t.Fatalf("roll %s: %v", key, err)
	}
	return res
}

func moveOf(moves []ledger.ItemMove, item string) (ledger.ItemMove, bool) {
	for _, m := range moves {
		if m.Item == item {
			return m, true
		}
	}
	return ledger.ItemMove{}, false
}

// TestRollCopyCurrencyNonDuplicateGrantsTheItemAndPaysNothing: the first draw of a disc is the disc.
func TestRollCopyCurrencyNonDuplicateGrantsTheItemAndPaysNothing(t *testing.T) {
	e := newCopyRollEnv(t)
	res := e.roll(t, "one", "r1", 1)
	d := res.Draws[0]
	if d.Item != "gem:1" || d.Duplicate || d.CopyItem != "" || d.PaidCurrency != "" || d.PaidAmount != 0 {
		t.Errorf("draw = %+v, want a plain gem:1", d)
	}
	if got := e.held(t, "gem:1"); got != 1 {
		t.Errorf("gem:1 held = %d, want 1", got)
	}
	if got := e.held(t, "gem_copy:1"); got != 0 {
		t.Errorf("gem_copy:1 held = %d, want 0", got)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "force"); got != 0 {
		t.Errorf("force = %d, want 0", got)
	}
}

// TestRollCopyCurrencyDuplicateGrantsACopyAndPays: the second draw of a disc is one copy item and 50
// force, both reported on the draw and in the result; a replay of the key moves nothing again.
func TestRollCopyCurrencyDuplicateGrantsACopyAndPays(t *testing.T) {
	e := newCopyRollEnv(t)
	e.roll(t, "one", "r1", 1)
	res := e.roll(t, "one", "r2", 1)
	d := res.Draws[0]
	if !d.Duplicate || d.CopyItem != "gem_copy:1" || d.PaidCurrency != "force" || d.PaidAmount != 50 {
		t.Fatalf("draw = %+v, want a duplicate that granted gem_copy:1 and paid 50 force", d)
	}
	if m, ok := moveOf(res.Items, "gem_copy:1"); !ok || m.Qty != 1 || m.Total != 1 {
		t.Errorf("items = %+v, want gem_copy:1 +1 (total 1)", res.Items)
	}
	if _, ok := moveOf(res.Items, "gem:1"); ok {
		t.Errorf("items = %+v: the possession was granted a second time", res.Items)
	}
	if got := e.held(t, "gem:1"); got != 1 {
		t.Errorf("gem:1 held = %d, want 1", got)
	}
	if got := e.held(t, "gem_copy:1"); got != 1 {
		t.Errorf("gem_copy:1 held = %d, want 1", got)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "force"); got != 50 {
		t.Errorf("force = %d, want 50", got)
	}

	again := e.roll(t, "one", "r2", 1)
	if !again.Replayed || again.Draws[0].CopyItem != "gem_copy:1" || again.Draws[0].PaidAmount != 50 {
		t.Errorf("replay = %+v, want the stored result", again)
	}
	if got := e.held(t, "gem_copy:1"); got != 1 {
		t.Errorf("after the replay gem_copy:1 held = %d, want 1", got)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "force"); got != 50 {
		t.Errorf("after the replay force = %d, want 50", got)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "ticket"); got != 8 {
		t.Errorf("ticket = %d, want 8: two pulls, the replay free", got)
	}
}

// TestRollCopyCurrencyWithinOneRoll: a three-pull of a disc the player lacks is the disc and two copies.
func TestRollCopyCurrencyWithinOneRoll(t *testing.T) {
	e := newCopyRollEnv(t)
	res := e.roll(t, "one", "r1", 3)
	if res.Draws[0].Duplicate || !res.Draws[1].Duplicate || !res.Draws[2].Duplicate {
		t.Fatalf("draws = %+v, want new, duplicate, duplicate", res.Draws)
	}
	if got := e.held(t, "gem_copy:1"); got != 2 {
		t.Errorf("gem_copy:1 held = %d, want 2", got)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "force"); got != 100 {
		t.Errorf("force = %d, want 100", got)
	}
}

// TestRollCopyCurrencyFullStackStillPaysAndDoesNotRefuse: max_stack 2 takes two copies; the rest of the
// duplicates pay their currency, report no copy, and the roll commits.
func TestRollCopyCurrencyFullStackStillPaysAndDoesNotRefuse(t *testing.T) {
	e := newCopyRollEnv(t)
	res := e.roll(t, "one", "r1", 5) // the disc, then four duplicates
	granted := 0
	for _, d := range res.Draws[1:] {
		if !d.Duplicate || d.PaidAmount != 50 {
			t.Errorf("draw = %+v, want a paid duplicate", d)
		}
		if d.CopyItem != "" {
			granted++
		}
	}
	if granted != 2 {
		t.Errorf("%d draws report a copy, want 2 (max_stack)", granted)
	}
	if got := e.held(t, "gem_copy:1"); got != 2 {
		t.Errorf("gem_copy:1 held = %d, want 2", got)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "force"); got != 200 {
		t.Errorf("force = %d, want 200", got)
	}
	// A later duplicate, with the stack already full, is still a roll that commits.
	if d := e.roll(t, "one", "r2", 1).Draws[0]; d.CopyItem != "" || d.PaidAmount != 50 {
		t.Errorf("draw on a full stack = %+v, want paid with no copy", d)
	}
}

// TestRollCurrencyPolicyGrantsNoCopy: beside a copy_currency pool, the currency policy still only pays.
func TestRollCurrencyPolicyGrantsNoCopy(t *testing.T) {
	e := newCopyRollEnv(t)
	e.roll(t, "two", "r1", 1)
	res := e.roll(t, "two", "r2", 1)
	d := res.Draws[0]
	if !d.Duplicate || d.CopyItem != "" || d.PaidAmount != 50 {
		t.Errorf("draw = %+v, want a paid duplicate with no copy", d)
	}
	if len(res.Items) != 0 {
		t.Errorf("items = %+v, want none", res.Items)
	}
	if got := e.held(t, "gem_copy:2"); got != 0 {
		t.Errorf("gem_copy:2 held = %d, want 0", got)
	}
}
