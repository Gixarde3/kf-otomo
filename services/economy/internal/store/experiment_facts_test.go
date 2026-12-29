package store_test

import (
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// TestExperimentFactsSumsSpendingAndCountsMatches: money the player paid into a sink counts,
// money granted to them does not, another player's does not, and a match counts when it ended
// inside the window.
func TestExperimentFactsSumsSpendingAndCountsMatches(t *testing.T) {
	f := newFixture(t, testCeilings)
	player, other := uuid.New(), uuid.New()
	for _, p := range []uuid.UUID{player, other} {
		if _, err := f.grant(t, p, "seed"); err != nil {
			t.Fatal(err)
		}
	}
	for i, amount := range []int64{40, 25} {
		if _, err := f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{
			PlayerID: player, Key: "spend-" + string(rune('a'+i)), Reason: "test",
			Costs: []ledger.Cost{{Currency: "coin", Amount: amount}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.ledger.SpendDebit(f.ctx, ledger.SpendRequest{
		PlayerID: other, Key: "other", Reason: "test", Costs: []ledger.Cost{{Currency: "coin", Amount: 99}},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i, ended := range []time.Time{now.Add(-time.Hour), now.Add(-10 * 24 * time.Hour)} {
		if err := f.db.ObserveMatch(f.ctx, store.MatchClaim{
			MatchID: uuid.New(), PlayerID: player, EndedAt: ended, Source: "test",
		}); err != nil {
			t.Fatalf("match %d: %v", i, err)
		}
	}

	got, err := f.db.ExperimentFacts(f.ctx, []store.FactWindow{
		{PlayerID: player, From: now.Add(-7 * 24 * time.Hour), To: now.Add(time.Minute)},
		{PlayerID: player, From: now.Add(-30 * 24 * time.Hour), To: now.Add(-7 * 24 * time.Hour)},
		{PlayerID: uuid.New(), From: now.Add(-time.Hour), To: now.Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []store.ExperimentFact{{Spent: 65, Matches: 1}, {Spent: 0, Matches: 1}, {}}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("window %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
