package store_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

const weightTasks = `{"facts": {"match_end": {"fields": {"won": "boolean", "mode": "text", "score": "integer"}}}, "tracks": []}`

const weightRules = `{
  "currencies": ["gold"],
  "classes": {"reward.small": [{"currency":"gold","amount":10}], "reward.mid": [{"currency":"gold","amount":50}], "reward.big": [{"currency":"gold","amount":500}]},
  "entitlements": {
    "daily.box": {"classes": ["reward.small","reward.mid","reward.big"]}
  },
  "entitlement_triggers": [
    {"on": "match_end", "when": {"field": "mode", "eq": "draw"}, "kind": "daily.box", "pick": [
      {"class": "reward.small", "weight": 60}, {"class": "reward.mid", "weight": 30}, {"class": "reward.big", "weight": 10}]},
    {"on": "match_end", "when": {"field": "mode", "eq": "gated"}, "kind": "daily.box", "pick": [
      {"when": {"field": "score", "gte": 100}, "class": "reward.big", "weight": 1},
      {"when": {"field": "score", "lt": 100}, "class": "reward.small", "weight": 1},
      {"when": {"field": "score", "gte": 100}, "class": "reward.mid", "weight": 1}]},
    {"on": "match_end", "when": {"field": "mode", "eq": "meta"}, "kind": "daily.box", "meta": ["score", "won", "mode"],
     "pick": [{"class": "reward.small"}]},
    {"on": "match_end", "when": {"field": "mode", "eq": "plain"}, "kind": "daily.box", "pick": [{"class": "reward.small"}]},
    {"on": "match_end", "when": {"field": "score", "eq": 777}, "kind": "daily.box", "meta": ["mode"], "pick": [{"class": "reward.small"}]}
  ]
}`

func newWeightFixture(t *testing.T) *trigFixture {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	set, err := rules.Load(map[string][]byte{rules.NamespaceRules: []byte(weightRules), rules.NamespaceTasks: []byte(weightTasks)}, "1", "test")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	f := &trigFixture{db: db, ctx: ctx, rec: &trigRecorder{}, players: &fakePlayers{known: map[uuid.UUID]bool{}},
		now: time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)}
	f.ledger = store.NewLedger(db, func() *rules.Set { return set }, f.rec).WithClock(func() time.Time { return f.now })
	f.ent = store.NewEntitlements(db, func() *rules.Set { return set }, f.ledger).WithClock(func() time.Time { return f.now })
	return f
}

// Weighted picks follow their weights across many keys, and a replay answers the same class.
func TestTriggerWeightedPicksFollowWeightsAndReplayIsStable(t *testing.T) {
	f := newWeightFixture(t)
	player := f.player()
	const n = 3000
	counts := map[string]int{}
	first := map[string]string{}
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("m-%d", i)
		res, err := f.report(t, player, key, true, "draw", 1)
		if err != nil {
			t.Fatal(err)
		}
		o := outcome(t, res, 0)
		if o.Result != ledger.TriggerMinted {
			t.Fatalf("%s: %+v", key, o)
		}
		counts[o.Class]++
		first[key] = o.Class
	}
	for class, want := range map[string]float64{"reward.small": 0.60, "reward.mid": 0.30, "reward.big": 0.10} {
		got := float64(counts[class]) / n
		if got < want-0.04 || got > want+0.04 {
			t.Errorf("%s share = %.3f, want %.2f +- 0.04 (counts %v)", class, got, want, counts)
		}
	}
	// Replays: the same class, no new row.
	before := len(f.rows(t, player))
	for i := 0; i < 200; i++ {
		key := fmt.Sprintf("m-%d", i)
		res, err := f.report(t, player, key, true, "draw", 1)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Replayed || outcome(t, res, 0).Class != first[key] {
			t.Fatalf("%s replay = %+v, first class %s", key, res.Triggers, first[key])
		}
	}
	if after := len(f.rows(t, player)); after != before {
		t.Errorf("replays minted rows: %d -> %d", before, after)
	}
	// The minted row carries the class the report named.
	for _, r := range f.rows(t, player) {
		if r.Rule != "reward.small" && r.Rule != "reward.mid" && r.Rule != "reward.big" {
			t.Errorf("row rule %q", r.Rule)
		}
	}
}

// Only picks whose own condition holds are eligible for the draw.
func TestTriggerWeightedDrawIsAmongMatchingPicksOnly(t *testing.T) {
	f := newWeightFixture(t)
	player := f.player()
	seenBig, seenMid := false, false
	for i := 0; i < 200; i++ {
		low, err := f.report(t, player, fmt.Sprintf("lo-%d", i), true, "gated", 5)
		if err != nil {
			t.Fatal(err)
		}
		if c := outcome(t, low, 1).Class; c != "reward.small" {
			t.Fatalf("score 5 drew %s; only reward.small is eligible", c)
		}
		hi, err := f.report(t, player, fmt.Sprintf("hi-%d", i), true, "gated", 500)
		if err != nil {
			t.Fatal(err)
		}
		switch c := outcome(t, hi, 1).Class; c {
		case "reward.big":
			seenBig = true
		case "reward.mid":
			seenMid = true
		default:
			t.Fatalf("score 500 drew %s; reward.small is not eligible", c)
		}
	}
	if !seenBig || !seenMid {
		t.Errorf("both eligible picks should appear over 200 keys: big=%v mid=%v", seenBig, seenMid)
	}
}

func rowMeta(t *testing.T, f *trigFixture, player uuid.UUID) map[string]any {
	t.Helper()
	rows := f.rows(t, player)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	return metaOf(t, rows[0])
}

func metaOf(t *testing.T, r entitlement.Entitlement) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Meta, &m); err != nil {
		t.Fatalf("meta %s: %v", r.Meta, err)
	}
	return m
}

// Named fact fields are copied into meta next to fact and trigger; absent means unchanged.
func TestTriggerCopiesDeclaredFactFieldsIntoMeta(t *testing.T) {
	f := newWeightFixture(t)
	p := f.player()
	if _, err := f.report(t, p, "meta-1", true, "meta", 1234); err != nil {
		t.Fatal(err)
	}
	m := rowMeta(t, f, p)
	if m["fact"] != "match_end" || m["trigger"] != float64(2) || m["score"] != float64(1234) || m["won"] != true || m["mode"] != "meta" || len(m) != 5 {
		t.Errorf("meta = %v", m)
	}

	q := f.player()
	if _, err := f.report(t, q, "plain-1", true, "plain", 1234); err != nil {
		t.Fatal(err)
	}
	m = rowMeta(t, f, q)
	if len(m) != 2 || m["fact"] != "match_end" || m["trigger"] != float64(3) {
		t.Errorf("a trigger without meta wrote %v, want only fact and trigger", m)
	}
}

// Copied fields stay inside the meta size limit: an oversize copy is that trigger's refusal.
func TestTriggerMetaOverTheLimitIsARefusalNotAFault(t *testing.T) {
	f := newWeightFixture(t)
	p := f.player()
	res, err := f.report(t, p, "big-1", true, strings.Repeat("x", entitlement.MaxMetaBytes+1), 777)
	if err != nil {
		t.Fatalf("the report failed: %v", err)
	}
	if o := outcome(t, res, 4); o.Result != ledger.TriggerRefused || o.Code != "meta_too_large" {
		t.Errorf("outcome = %+v", o)
	}
	if rows := f.rows(t, p); len(rows) != 0 {
		t.Errorf("rows = %d, want none", len(rows))
	}
}
