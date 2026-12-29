package store_test

// Item costs, roll by payment and unlisted pools, over Postgres.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

const itemCostRules = `{
  "currencies": ["coin", "ticket", "shard"],
  "items": [
    {"id": "skin:1", "stackable": false},
    {"id": "skin:2", "stackable": false},
    {"id": "frag", "stackable": true},
    {"id": "dust", "stackable": true}
  ],
  "classes": {
    "coins": [{"currency": "coin", "amount": 10}],
    "tickets": [{"currency": "ticket", "amount": 10}],
    "shards": [{"currency": "shard", "amount": 10}],
    "frags": [{"item": "frag", "amount": 20}],
    "dust": [{"item": "dust", "amount": 5}]
  }
}`

const itemCostPools = `{"pools": [
  {"id": "frag2", "cost": [{"item": "frag", "amount": 2}], "payment_match": true,
   "entries": [{"item": "skin:1", "weight": 1}], "duplicates": {"policy": "ignore"}, "window": {}},
  {"id": "mixed", "cost": [{"currency": "ticket", "amount": 1}, {"item": "frag", "amount": 2}], "payment_match": true,
   "entries": [{"item": "skin:1", "weight": 1}], "duplicates": {"policy": "ignore"}, "window": {}},
  {"id": "dust1", "cost": [{"item": "dust", "amount": 1}], "payment_match": true,
   "entries": [{"item": "skin:2", "weight": 1}], "duplicates": {"policy": "ignore"}, "window": {}},
  {"id": "ticket1", "cost": [{"currency": "ticket", "amount": 1}], "payment_match": true,
   "entries": [{"item": "skin:2", "weight": 1}], "duplicates": {"policy": "ignore"}, "window": {}},
  {"id": "ended", "cost": [{"currency": "shard", "amount": 1}], "payment_match": true,
   "entries": [{"item": "skin:2", "weight": 1}], "duplicates": {"policy": "ignore"},
   "window": {"end": "2026-01-01T00:00:00Z"}},
  {"id": "hidden", "listed": false, "cost": [{"currency": "coin", "amount": 1}],
   "entries": [{"item": "skin:2", "weight": 1}], "duplicates": {"policy": "ignore"}, "window": {}}
]}`

type itemCostEnv struct {
	db  *store.DB
	ctx context.Context
	l   *store.Ledger
	set *rules.Set
	p   uuid.UUID
}

func newItemCostEnv(t *testing.T) *itemCostEnv {
	t.Helper()
	db, ctx := reviewDB(t)
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(itemCostRules),
		rules.NamespaceGacha: []byte(itemCostPools),
	}, "r", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	l := store.NewLedger(db, func() *rules.Set { return set }, nil).WithClock(func() time.Time { return now })
	return &itemCostEnv{db: db, ctx: ctx, l: l, set: set, p: uuid.New()}
}

func (e *itemCostEnv) grant(t *testing.T, class, key string) {
	t.Helper()
	if _, err := grantOf(e.ctx, e.l, e.p, class, key, false); err != nil {
		t.Fatalf("grant %s: %v", class, err)
	}
}

func (e *itemCostEnv) held(t *testing.T, item string) int64 {
	t.Helper()
	var n int64
	if err := e.db.Pool.QueryRow(e.ctx, `
		SELECT COALESCE(SUM(qty), 0) FROM inventory_item WHERE player_id = $1::uuid AND item_id = $2`,
		e.p.String(), item).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *itemCostEnv) rolls(t *testing.T) int {
	return count(t, e.db, e.ctx, `SELECT count(*) FROM gacha_roll WHERE player_id = $1::uuid`, e.p.String())
}

func (e *itemCostEnv) pay(entries ...ledger.PaymentEntry) ledger.RollRequest {
	return ledger.RollRequest{PlayerID: e.p, Payment: entries, Count: 1}
}

func TestItemCostConsumesCostTimesCount(t *testing.T) {
	e := newItemCostEnv(t)
	e.grant(t, "frags", "g1")
	res, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: "frag2", Count: 3, Key: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Draws) != 3 {
		t.Errorf("draws = %d, want 3", len(res.Draws))
	}
	if got := e.held(t, "frag"); got != 14 {
		t.Errorf("frags held = %d, want 20 - 2*3 = 14", got)
	}
	if len(res.Consumed) != 1 || res.Consumed[0].Item != "frag" || res.Consumed[0].Qty != 6 || res.Consumed[0].Total != 14 {
		t.Errorf("consumed = %+v", res.Consumed)
	}
	// The audit trail is the one the consume route writes.
	if n := count(t, e.db, e.ctx, `SELECT count(*) FROM inventory_event WHERE player_id = $1::uuid AND item_id = 'frag' AND delta = -6 AND reason = 'gacha_roll' AND ref = 'frag2'`, e.p.String()); n != 1 {
		t.Errorf("consume events = %d, want 1", n)
	}
}

func TestInsufficientItemsRefusesAndChangesNothing(t *testing.T) {
	e := newItemCostEnv(t)
	e.grant(t, "dust", "g1") // 5 dust; a 6-pull needs 6
	_, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: "dust1", Count: 6, Key: "r1"})
	if !errors.Is(err, ledger.ErrInsufficientItems) {
		t.Fatalf("err = %v, want ErrInsufficientItems", err)
	}
	if got := e.held(t, "dust"); got != 5 {
		t.Errorf("dust = %d after a refusal, want 5", got)
	}
	if e.rolls(t) != 0 || e.held(t, "skin:2") != 0 {
		t.Error("a refused roll recorded or granted something")
	}
	if n := count(t, e.db, e.ctx, `SELECT count(*) FROM gacha_pity WHERE player_id = $1::uuid`, e.p.String()); n != 0 {
		t.Errorf("a refused roll left %d pity rows", n)
	}
	// A player holding none at all is the same refusal.
	other := ledger.RollRequest{PlayerID: uuid.New(), PoolID: "dust1", Count: 1, Key: "r1"}
	if _, err := e.l.Roll(e.ctx, other); !errors.Is(err, ledger.ErrInsufficientItems) {
		t.Errorf("holding none: err = %v, want ErrInsufficientItems", err)
	}
	// The key was not burned: the same key succeeds once the player can pay.
	e.grant(t, "dust", "g2")
	res, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: "dust1", Count: 6, Key: "r1"})
	if err != nil || res.Replayed {
		t.Fatalf("retry with the same key: %v replayed=%v", err, res.Replayed)
	}
}

func TestMixedCostIsAllOrNothing(t *testing.T) {
	// Currency short, items fine.
	e := newItemCostEnv(t)
	e.grant(t, "frags", "g1")
	if _, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: "mixed", Count: 1, Key: "r1"}); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("no tickets: err = %v, want ErrInsufficientFunds", err)
	}
	if got := e.held(t, "frag"); got != 20 {
		t.Errorf("frags = %d, want 20 untouched", got)
	}

	// Items short, currency fine.
	e = newItemCostEnv(t)
	e.grant(t, "tickets", "g1")
	if _, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: "mixed", Count: 1, Key: "r1"}); !errors.Is(err, ledger.ErrInsufficientItems) {
		t.Fatalf("no frags: err = %v, want ErrInsufficientItems", err)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "ticket"); got != 10 {
		t.Errorf("tickets = %d, want 10 untouched: the currency was charged before the items refused", got)
	}
	if n := count(t, e.db, e.ctx, `SELECT count(*) FROM ledger_entry WHERE reason = 'gacha_roll'`); n != 0 {
		t.Errorf("%d gacha_roll ledger entries survived a refused roll", n)
	}

	// Both held: both charged, 2 draws = 2 tickets and 4 frags.
	e.grant(t, "frags", "g2")
	res, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: "mixed", Count: 2, Key: "r2"})
	if err != nil {
		t.Fatal(err)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "ticket"); got != 8 {
		t.Errorf("tickets = %d, want 8", got)
	}
	if got := e.held(t, "frag"); got != 16 {
		t.Errorf("frags = %d, want 16", got)
	}
	if len(res.Balances) != 1 || len(res.Consumed) != 1 {
		t.Errorf("result balances %+v consumed %+v", res.Balances, res.Consumed)
	}
}

func TestRollByPaymentFindsThePoolIgnoringOrder(t *testing.T) {
	e := newItemCostEnv(t)
	e.grant(t, "frags", "g1")
	e.grant(t, "tickets", "g2")
	res, err := e.l.Roll(e.ctx, func() ledger.RollRequest {
		r := e.pay(ledger.PaymentEntry{Item: "frag", Amount: 2}, ledger.PaymentEntry{Currency: "ticket", Amount: 1})
		r.Key = "p1"
		return r
	}())
	if err != nil {
		t.Fatal(err)
	}
	if res.PoolID != "mixed" {
		t.Errorf("pool = %q, want mixed", res.PoolID)
	}
	if e.held(t, "frag") != 18 || balanceOf(t, e.db, e.ctx, e.p, "ticket") != 9 {
		t.Error("the payment was not charged exactly once")
	}
	// The other ordering, and a different pool, with a single entry.
	r := e.pay(ledger.PaymentEntry{Currency: "ticket", Amount: 1})
	r.Key = "p2"
	if res, err = e.l.Roll(e.ctx, r); err != nil || res.PoolID != "ticket1" {
		t.Fatalf("single currency payment: %v pool %q", err, res.PoolID)
	}
}

func TestRollByPaymentRefusesWithNoMatchAndSpendsNothing(t *testing.T) {
	e := newItemCostEnv(t)
	e.grant(t, "frags", "g1")
	e.grant(t, "tickets", "g2")
	e.grant(t, "shards", "g3")
	cases := map[string][]ledger.PaymentEntry{
		"extra entry":                        {{Item: "frag", Amount: 2}, {Currency: "ticket", Amount: 1}, {Currency: "shard", Amount: 1}},
		"missing entry":                      {{Currency: "ticket", Amount: 2}},
		"different amount":                   {{Item: "frag", Amount: 3}, {Currency: "ticket", Amount: 1}},
		"repeated entry":                     {{Currency: "ticket", Amount: 1}, {Currency: "ticket", Amount: 1}},
		"item vs currency":                   {{Currency: "frag", Amount: 2}},
		"unlisted pool is not payment_match": {{Currency: "coin", Amount: 1}},
		"only match is closed":               {{Currency: "shard", Amount: 1}},
	}
	for name, pay := range cases {
		r := e.pay(pay...)
		r.Key = "k-" + strings.ReplaceAll(name, " ", "-")
		if _, err := e.l.Roll(e.ctx, r); !errors.Is(err, ledger.ErrNoMatch) {
			t.Errorf("%s: err = %v, want ErrNoMatch", name, err)
		}
	}
	if e.held(t, "frag") != 20 || balanceOf(t, e.db, e.ctx, e.p, "ticket") != 10 || balanceOf(t, e.db, e.ctx, e.p, "shard") != 10 {
		t.Error("a no_match refusal spent something")
	}
	if e.rolls(t) != 0 {
		t.Error("a no_match refusal recorded a roll")
	}
}

func TestRollByPaymentReplayReturnsTheStoredResult(t *testing.T) {
	e := newItemCostEnv(t)
	e.grant(t, "tickets", "g1")
	r := e.pay(ledger.PaymentEntry{Currency: "ticket", Amount: 1})
	r.Key = "same"
	first, err := e.l.Roll(e.ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.l.Roll(e.ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed || second.PoolID != first.PoolID || len(second.Draws) != 1 || second.Draws[0] != first.Draws[0] {
		t.Errorf("replay = %+v, want the stored result of %+v", second, first)
	}
	if got := balanceOf(t, e.db, e.ctx, e.p, "ticket"); got != 9 {
		t.Errorf("tickets = %d, want 9: a replay must not charge again", got)
	}
	if e.rolls(t) != 1 {
		t.Errorf("rolls = %d, want 1", e.rolls(t))
	}
}

func TestRollRequestShapeXor(t *testing.T) {
	e := newItemCostEnv(t)
	pay := []ledger.PaymentEntry{{Currency: "ticket", Amount: 1}}
	for name, r := range map[string]ledger.RollRequest{
		"both":                  {PlayerID: e.p, PoolID: "ticket1", Payment: pay, Count: 1, Key: "a"},
		"neither":               {PlayerID: e.p, Count: 1, Key: "b"},
		"payment with count 2":  {PlayerID: e.p, Payment: pay, Count: 2, Key: "c"},
		"payment entry no name": {PlayerID: e.p, Payment: []ledger.PaymentEntry{{Amount: 1}}, Count: 1, Key: "d"},
		"payment entry both":    {PlayerID: e.p, Payment: []ledger.PaymentEntry{{Currency: "ticket", Item: "frag", Amount: 1}}, Count: 1, Key: "e"},
		"payment zero amount":   {PlayerID: e.p, Payment: []ledger.PaymentEntry{{Currency: "ticket"}}, Count: 1, Key: "f"},
	} {
		if _, err := e.l.Roll(e.ctx, r); !errors.Is(err, ledger.ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
}

// poolsView reads the player's pool list through the real handler.
func (e *itemCostEnv) poolsView(t *testing.T) map[string]map[string]any {
	t.Helper()
	h := api.PlayerPools(api.Deps{Ledger: e.l, Rules: func() *rules.Set { return e.set }})
	req := httptest.NewRequest(http.MethodGet, "/", nil).
		WithContext(auth.WithIdentity(e.ctx, &auth.Identity{Subject: e.p}))
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Pools []map[string]any `json:"pools"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, p := range body.Pools {
		out[p["id"].(string)] = p
	}
	return out
}

func TestUnlistedPoolIsHiddenUntilFirstRoll(t *testing.T) {
	e := newItemCostEnv(t)
	view := e.poolsView(t)
	if _, shown := view["hidden"]; shown {
		t.Fatal("an unlisted pool is in a new player's list")
	}
	listed := view["frag2"]
	if listed["listed"] != true || listed["discovered"] != false || listed["payment_match"] != true {
		t.Errorf("listed pool view = %v", listed)
	}
	cost, _ := listed["cost"].([]any)
	if len(cost) != 1 || cost[0].(map[string]any)["item"] != "frag" || cost[0].(map[string]any)["amount"] != float64(2) {
		t.Errorf("cost view = %v", listed["cost"])
	}

	// Unlisted is not closed: it rolls by id.
	if _, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: "hidden", Count: 1, Key: "h0"}); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("rolling an unlisted pool unfunded: err = %v, want ErrInsufficientFunds (not unknown/closed)", err)
	}
	if _, shown := e.poolsView(t)["hidden"]; shown {
		t.Error("a refused roll made the pool discovered")
	}
}

func TestUnlistedPoolAppearsDiscoveredAfterARoll(t *testing.T) {
	e := newItemCostEnv(t)
	e.grant(t, "coins", "g1")
	if _, err := e.l.Roll(e.ctx, ledger.RollRequest{PlayerID: e.p, PoolID: "hidden", Count: 1, Key: "h1"}); err != nil {
		t.Fatal(err)
	}
	view := e.poolsView(t)
	hidden, shown := view["hidden"]
	if !shown || hidden["discovered"] != true || hidden["listed"] != false {
		t.Errorf("after a roll the pool view = %v, shown %v", hidden, shown)
	}
	// Another player still does not see it.
	e.p = uuid.New()
	if _, shown := e.poolsView(t)["hidden"]; shown {
		t.Error("one player's roll made the pool visible to another")
	}
}
