package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

const trigRules = `{
  "currencies": ["gold"],
  "classes": {"small": [{"currency":"gold","amount":10}], "mid": [{"currency":"gold","amount":50}], "big": [{"currency":"gold","amount":500}]},
  "entitlements": {
    "daily.box":  {"classes": ["small","mid"], "mint_limit": {"count": 2, "window": "24h"}, "delay": {"min": "0s", "max": "48h"}},
    "event.mail": {"classes": ["big"], "delay": {"min": "1h"}},
    "single":     {"mint_limit": {"count": 1, "window": "24h"}}
  },
  "entitlement_triggers": [
    {"on": "match_end", "when": {"field": "won", "eq": true}, "kind": "daily.box", "pick": [
      {"when": {"field": "score", "gte": 1000}, "class": "mid", "delay": "1h"},
      {"when": {"field": "score", "gte": 10}, "class": "small", "delay": "2h"},
      {"class": "small"}]},
    {"on": "match_end", "when": {"field": "mode", "eq": "event"}, "kind": "event.mail", "pick": [{"class": "big", "delay": "3h"}]},
    {"on": "match_end", "kind": "single", "pick": [{"when": {"field": "score", "gte": 1}, "class": "small"}]}
  ]
}`

const trigTasks = `{
  "facts": {"match_end": {"fields": {"won": "boolean", "mode": "text", "score": "integer"}}},
  "tracks": [{"id": "plays", "on": "match_end", "measure": {"count": 1}, "term": {"kind": "lifetime"},
              "steps": [{"target": 100, "class": "small"}]}]
}`

// trigRecorder counts what the ledger reports, so the metric is tested at the seam it is emitted on.
type trigRecorder struct {
	mu   sync.Mutex
	seen map[string]int
}

func (r *trigRecorder) EntryAppended(string) {}
func (r *trigRecorder) Grant(string)         {}
func (r *trigRecorder) Insufficient(string)  {}
func (r *trigRecorder) EntitlementTrigger(result, code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]int{}
	}
	r.seen[result+"/"+code]++
}

type trigFixture struct {
	db      *store.DB
	ctx     context.Context
	ledger  *store.Ledger
	ent     *store.Entitlements
	rec     *trigRecorder
	players *fakePlayers
	now     time.Time
}

func newTrigFixture(t *testing.T) *trigFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	set, err := rules.Load(map[string][]byte{rules.NamespaceRules: []byte(trigRules), rules.NamespaceTasks: []byte(trigTasks)}, "1", "test")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	f := &trigFixture{db: db, ctx: ctx, rec: &trigRecorder{}, players: &fakePlayers{known: map[uuid.UUID]bool{}},
		now: time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)}
	f.ledger = store.NewLedger(db, func() *rules.Set { return set }, f.rec).WithClock(func() time.Time { return f.now })
	f.ent = store.NewEntitlements(db, func() *rules.Set { return set }, f.ledger).WithClock(func() time.Time { return f.now })
	return f
}

func (f *trigFixture) player() uuid.UUID {
	id := uuid.New()
	f.players.known[id] = true
	return id
}

func (f *trigFixture) report(t *testing.T, player uuid.UUID, key string, won bool, mode string, score int) (ledger.FactResult, error) {
	t.Helper()
	w, _ := json.Marshal(won)
	m, _ := json.Marshal(mode)
	s, _ := json.Marshal(score)
	return f.ledger.ReportFact(f.ctx, ledger.FactRequest{
		PlayerID: player, Fact: "match_end", Key: key, Reason: "test",
		Fields: map[string]json.RawMessage{"won": w, "mode": m, "score": s},
	})
}

func (f *trigFixture) rows(t *testing.T, player uuid.UUID) []entitlement.Entitlement {
	t.Helper()
	rows, err := f.ent.List(f.ctx, player, true)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func outcome(t *testing.T, res ledger.FactResult, index int) ledger.TriggerOutcome {
	t.Helper()
	for _, o := range res.Triggers {
		if o.Index == index {
			return o
		}
	}
	t.Fatalf("no outcome for trigger %d in %+v", index, res.Triggers)
	return ledger.TriggerOutcome{}
}

// The first pick whose condition holds decides the class and available_at = now + delay.
func TestTriggerFirstMatchingPickDecidesClassAndTime(t *testing.T) {
	f := newTrigFixture(t)
	for _, tc := range []struct {
		key   string
		score int
		class string
		delay time.Duration
	}{
		{"hi", 5000, "mid", time.Hour},     // first pick
		{"lo", 50, "small", 2 * time.Hour}, // second pick; the first fails
		{"zero", 1, "small", 0},            // the unconditional last pick
	} {
		player := f.player()
		res, err := f.report(t, player, tc.key, true, "casual", tc.score)
		if err != nil {
			t.Fatalf("%s: %v", tc.key, err)
		}
		o := outcome(t, res, 0)
		if o.Result != ledger.TriggerMinted || o.Class != tc.class || o.EntitlementID == nil {
			t.Fatalf("%s: outcome = %+v", tc.key, o)
		}
		rows := f.rows(t, player)
		var box *entitlement.Entitlement
		for i := range rows {
			if rows[i].Kind == "daily.box" {
				box = &rows[i]
			}
		}
		if box == nil || box.ID != *o.EntitlementID || box.Rule != tc.class || !box.AvailableAt.Equal(f.now.Add(tc.delay)) {
			t.Fatalf("%s: row = %+v, want %s at now+%s", tc.key, box, tc.class, tc.delay)
		}
		if box.Source != "trigger:match_end" {
			t.Errorf("source = %q", box.Source)
		}
	}
}

func TestTriggerWhenNotMetAndNoPickAreSkippedNotMinted(t *testing.T) {
	f := newTrigFixture(t)
	player := f.player()
	res, err := f.report(t, player, "k", false, "casual", 0) // lost: trigger 0 skips; 1 skips (not event); 2 has no pick for score 0
	if err != nil {
		t.Fatal(err)
	}
	for i, code := range []string{"when_not_met", "when_not_met", "no_pick_matched"} {
		if o := outcome(t, res, i); o.Result != ledger.TriggerSkipped || o.Code != code || o.EntitlementID != nil {
			t.Errorf("trigger %d = %+v, want skipped/%s", i, o, code)
		}
	}
	if n := len(f.rows(t, player)); n != 0 {
		t.Errorf("%d rows minted by skipped triggers", n)
	}
}

// A guard refusal is an outcome of the trigger, not a failure of the report: the fact is recorded
// (its track moved, its key is stored), the sibling triggers still mint, and a metric counts it.
func TestTriggerGuardRefusalDoesNotFailTheFact(t *testing.T) {
	f := newTrigFixture(t)
	player := f.player()

	// Trigger 1 asks for delay 3h, the kind demands min 1h: fine. Trigger 2 ("single") has a limit of 1.
	first, err := f.report(t, player, "m1", true, "event", 10)
	if err != nil {
		t.Fatal(err)
	}
	if outcome(t, first, 1).Result != ledger.TriggerMinted || outcome(t, first, 2).Result != ledger.TriggerMinted {
		t.Fatalf("first report outcomes = %+v", first.Triggers)
	}
	second, err := f.report(t, player, "m2", true, "event", 10)
	if err != nil {
		t.Fatalf("a refused trigger failed the fact: %v", err)
	}
	if o := outcome(t, second, 2); o.Result != ledger.TriggerRefused || o.Code != "mint_limited" || o.EntitlementID != nil {
		t.Errorf("single = %+v, want refused/mint_limited", o)
	}
	if o := outcome(t, second, 0); o.Result != ledger.TriggerMinted {
		t.Errorf("a sibling trigger was dragged down by the refusal: %+v", o)
	}
	// The fact itself counted: two plays on the track, and the key is stored for replay.
	tasks, err := f.ledger.Tasks(f.ctx, player)
	if err != nil || len(tasks) != 1 || tasks[0].Value != 2 {
		t.Fatalf("tasks = %+v, %v; want the track at 2", tasks, err)
	}
	var stored int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*)::int FROM idempotency WHERE player_id = $1::uuid AND op = 'fact'`, player.String()).Scan(&stored); err != nil || stored != 2 {
		t.Fatalf("%d fact keys stored, %v; want 2", stored, err)
	}
	if f.rec.seen["refused/mint_limited"] != 1 || f.rec.seen["minted/"] < 3 {
		t.Errorf("metric = %v", f.rec.seen)
	}

	// A third box refused by daily.box's own limit (2 per 24h) shows the same for another guard.
	if _, err := f.report(t, player, "m3", true, "casual", 10); err != nil {
		t.Fatal(err)
	}
	res, err := f.report(t, player, "m4", true, "casual", 10)
	if err != nil {
		t.Fatal(err)
	}
	if o := outcome(t, res, 0); o.Result != ledger.TriggerRefused || o.Code != "mint_limited" {
		t.Errorf("daily.box over its limit = %+v", o)
	}
}

// Re-reporting a fact mints nothing new, by the stored fact result and by the derived key beneath it.
func TestTriggerReReportMintsNothingNew(t *testing.T) {
	f := newTrigFixture(t)
	player := f.player()
	first, err := f.report(t, player, "match-7", true, "event", 5000)
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.rows(t, player))
	again, err := f.report(t, player, "match-7", true, "event", 5000)
	if err != nil {
		t.Fatalf("re-report: %v", err)
	}
	if !again.Replayed || len(again.Triggers) != len(first.Triggers) {
		t.Fatalf("re-report = %+v", again)
	}
	for i := range first.Triggers {
		if again.Triggers[i].Result != first.Triggers[i].Result ||
			(first.Triggers[i].EntitlementID != nil && *again.Triggers[i].EntitlementID != *first.Triggers[i].EntitlementID) {
			t.Errorf("trigger %d changed on replay: %+v vs %+v", i, again.Triggers[i], first.Triggers[i])
		}
	}
	if after := len(f.rows(t, player)); after != before || before != 3 {
		t.Errorf("rows %d -> %d, want 3 and unchanged", before, after)
	}
	// The key beneath: the mint key derives from the fact key and the trigger index.
	var key string
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT idempotency FROM entitlement WHERE id = $1::uuid`, first.Triggers[1].EntitlementID.String()).Scan(&key); err != nil || key != "trg:1:match-7" {
		t.Errorf("mint key = %q, %v; want trg:1:match-7", key, err)
	}
	// Even if the fact's own record were gone, the derived key still answers the same row.
	if _, err := f.db.Pool.Exec(f.ctx, `DELETE FROM idempotency WHERE player_id = $1::uuid AND key = 'match-7'`, player.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.report(t, player, "match-7", true, "event", 5000); err != nil {
		t.Fatal(err)
	}
	if n := len(f.rows(t, player)); n != 3 {
		t.Errorf("%d rows after the fact key was lost and re-reported, want still 3", n)
	}
}

func TestTriggerLongFactKeysStillDeriveAValidKey(t *testing.T) {
	f := newTrigFixture(t)
	player := f.player()
	long := ""
	for len(long) < 125 {
		long += "ab"
	}
	if _, err := f.report(t, player, long, true, "casual", 50); err != nil {
		t.Fatalf("a 125-character fact key: %v", err)
	}
	if n := len(f.rows(t, player)); n == 0 {
		t.Error("nothing minted for a long key")
	}
}

func TestTriggerPlayerValidity(t *testing.T) {
	f := newTrigFixture(t)
	f.ledger.WithPlayers(f.players)

	stranger := uuid.New()
	res, err := f.report(t, stranger, "k", true, "casual", 50)
	if err != nil {
		t.Fatalf("unknown player must not fail the fact: %v", err)
	}
	if o := outcome(t, res, 0); o.Result != ledger.TriggerRefused || o.Code != "player_not_found" {
		t.Errorf("outcome = %+v", o)
	}
	if n := len(f.rows(t, stranger)); n != 0 {
		t.Errorf("%d rows for an unknown player", n)
	}

	known := f.player()
	f.players.err = errors.Join(entitlement.ErrPlayersUnavailable, errors.New("down"))
	if _, err := f.report(t, known, "k2", true, "casual", 50); !errors.Is(err, entitlement.ErrPlayersUnavailable) {
		t.Fatalf("identity down: err = %v, want ErrPlayersUnavailable", err)
	}
	var keys int
	_ = f.db.Pool.QueryRow(f.ctx, `SELECT count(*)::int FROM idempotency WHERE player_id = $1::uuid`, known.String()).Scan(&keys)
	if keys != 0 || len(f.rows(t, known)) != 0 {
		t.Errorf("identity failure recorded something: %d keys", keys)
	}
	// Retrying under the same key once identity is back works, and a replay never asks again.
	f.players.err = nil
	if _, err := f.report(t, known, "k2", true, "casual", 50); err != nil {
		t.Fatal(err)
	}
	asked := f.players.calls.Load()
	if _, err := f.report(t, known, "k2", true, "casual", 50); err != nil {
		t.Fatal(err)
	}
	if f.players.calls.Load() != asked {
		t.Error("a replayed fact asked identity again")
	}
	// A fact no trigger would mint for does not need identity at all.
	before := f.players.calls.Load()
	f.players.err = errors.New("must not be asked")
	if _, err := f.report(t, uuid.New(), "k3", false, "casual", 0); err != nil {
		t.Fatalf("fact with only skipped triggers: %v", err)
	}
	if f.players.calls.Load() != before {
		t.Error("identity was asked although no trigger would mint")
	}
}

// With no triggers declared the answer carries no triggers member: the fact route is unchanged.
func TestFactWithoutTriggersAnswersAsBefore(t *testing.T) {
	f := newFactLedger(t)
	res := f.reportFact(t, uuid.New(), "points.earned", map[string]json.RawMessage{"points": json.RawMessage(`5`)}, "p-1")
	if res.Triggers != nil {
		t.Errorf("Triggers = %+v, want nil", res.Triggers)
	}
	raw, _ := json.Marshal(res)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	if _, present := m["triggers"]; present {
		t.Errorf("answer has a triggers member: %s", raw)
	}
}
