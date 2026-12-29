package rules

import (
	"testing"
	"time"
)

// Review tests (2026-10-28).

// The four documents exactly as services/economy/README.md prints them. The README tells an
// operator to validate a release against this loader before publishing.
const (
	readmeRules = `{
  "currencies": ["coin", "ticket", "shard"],
  "items": [
    {"id": "item:3010001", "stackable": false},
    {"id": "skin:1001", "stackable": false},
    {"id": "skin:1002", "stackable": false},
    {"id": "skin:1003", "stackable": false},
    {"id": "fragment", "stackable": true, "max_stack": 999}
  ],
  "classes": {
    "match.casual": [{"currency": "coin", "amount": 120}],
    "milestone.b": [{"currency": "coin", "amount": 500},
                 {"item": "item:3010001", "amount": 1}],
    "mission.daily.win.1": [{"currency": "coin", "amount": 150}],
    "mission.daily.win.3": [{"currency": "coin", "amount": 400}],
    "mission.lifetime.win.10": [{"currency": "ticket", "amount": 1}]
  },
  "ceilings": [
    {"faucet": "match.casual", "currency": "coin", "amount": 2000, "window": "24h"},
    {"faucet": "*", "currency": "coin", "amount": 20000, "window": "24h"}
  ]
}`
	readmeShop = `{"offers": [{
  "id": "skin.summer.1001",
  "cost": [{"currency": "coin", "amount": 900}],
  "grants": [{"item": "skin:1001", "amount": 1}],
  "limit": {"count": 1, "window": "168h"},
  "window": {"start": "", "end": ""}
}]}`
	readmeGacha = `{"pools": [{
  "id": "cosmetic.standard",
  "cost": [{"currency": "ticket", "amount": 1}],
  "entries": [
    {"item": "skin:1001", "weight": 60, "rarity": "common"},
    {"item": "skin:1002", "weight": 30, "rarity": "rare"},
    {"item": "skin:1003", "weight": 10, "rarity": "legendary"}
  ],
  "pity": {"after": 80, "rarity": "legendary"},
  "duplicates": {"policy": "currency", "currency": "shard", "amount": 5},
  "window": {}
}]}`
	readmeTasks = `{"tracks": [
  {"id": "mission.daily.win", "counter": "battle.win",
   "term": {"kind": "daily", "reset_hour": 4},
   "steps": [{"target": 1, "class": "mission.daily.win.1"},
             {"target": 3, "class": "mission.daily.win.3"}]},
  {"id": "mission.lifetime.win", "counter": "battle.win",
   "term": {"kind": "lifetime"},
   "steps": [{"target": 10, "class": "mission.lifetime.win.10"}],
   "repeat": true}
]}`
)

// TestReviewReadmeDocumentsLoad: the README's own example release, through the real validator.
func TestReviewReadmeDocumentsLoad(t *testing.T) {
	_, err := Load(map[string][]byte{
		NamespaceRules: []byte(readmeRules),
		NamespaceShop:  []byte(readmeShop),
		NamespaceGacha: []byte(readmeGacha),
		NamespaceTasks: []byte(readmeTasks),
	}, "1", "config")
	if err != nil {
		t.Errorf("the README's example release does not load:\n%v", err)
	}
	_, err = Load(map[string][]byte{NamespaceRules: []byte(readmeRules)}, "1", "config")
	t.Logf("economy.rules alone: %v", err)
}

// TestReviewWeeklyBoundaryAtResetHour: a weekly term with reset_hour 4 changes period at Monday
// 04:00 UTC, not at midnight.
func TestReviewWeeklyBoundaryAtResetHour(t *testing.T) {
	term := Term{Kind: TermWeekly, ResetHour: 4}
	mon := time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC) // a Monday
	if mon.Weekday() != time.Monday {
		t.Fatalf("%s is a %s", mon, mon.Weekday())
	}
	cases := []struct {
		at   time.Time
		want string
	}{
		{mon.Add(3*time.Hour + 59*time.Minute), "w04:2026-10-19"},
		{mon.Add(4 * time.Hour), "w04:2026-10-26"},
		{mon.AddDate(0, 0, 7).Add(3 * time.Hour), "w04:2026-10-26"},
		{mon.AddDate(0, 0, 7).Add(4 * time.Hour), "w04:2026-11-02"},
	}
	for _, c := range cases {
		if got := term.Period(c.at); got != c.want {
			t.Errorf("Period(%s) = %s, want %s", c.at.Format(time.RFC3339), got, c.want)
		}
	}
}

// TestReviewPeriodKeyIgnoresResetHour: the period string is the counter's row key, and it does not
// carry the reset hour, so two terms with different boundaries name the same row for different
// spans of time.
func TestReviewPeriodKeyIgnoresResetHour(t *testing.T) {
	at := time.Date(2026, 10, 28, 5, 0, 0, 0, time.UTC)
	a := Term{Kind: TermDaily, ResetHour: 0}.Period(at)
	b := Term{Kind: TermDaily, ResetHour: 4}.Period(at)
	earlier := Term{Kind: TermDaily, ResetHour: 0}.Period(at.Add(-4 * time.Hour)) // 01:00
	t.Logf("05:00 reset0=%s reset4=%s; 01:00 reset0=%s", a, b, earlier)
	if a == b {
		t.Errorf("daily@0 and daily@4 share period key %q although their days start four hours apart", a)
	}
}
