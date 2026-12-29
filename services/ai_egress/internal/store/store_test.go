package store_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ai_egress/internal/store"
	"github.com/otomo-live/otomo/services/ai_egress/internal/testdb"
)

func TestKillSwitchRoundTrips(t *testing.T) {
	db, ctx := testdb.Open(t)
	sw, err := db.Switch(ctx)
	if err != nil || sw.Killed {
		t.Fatalf("Switch = %+v, %v; want released", sw, err)
	}
	if sw, err = db.SetSwitch(ctx, true, "provider leak suspected", "ana"); err != nil || !sw.Killed || sw.ChangedBy != "ana" {
		t.Fatalf("SetSwitch = %+v, %v", sw, err)
	}
	if sw, _ = db.Switch(ctx); !sw.Killed || sw.Reason != "provider leak suspected" {
		t.Fatalf("after kill: %+v", sw)
	}
	if sw, _ = db.SetSwitch(ctx, false, "", "ana"); sw.Killed {
		t.Fatalf("after resume: %+v", sw)
	}
}

// Reserve takes one request from every budget or from none, and refuses once any is spent.
func TestReserveIsAllOrNothing(t *testing.T) {
	db, ctx := testdb.Open(t)
	day := store.Day(time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC))
	feature := store.Limit{Scope: store.Scope{Kind: "feature", Key: "localization_draft"}, Requests: 10, Tokens: 1000}
	staff := store.Limit{Scope: store.Scope{Kind: "staff", Key: "ana"}, Requests: 2, Tokens: 1000}
	for i := 0; i < 2; i++ {
		if err := db.Reserve(ctx, day, []store.Limit{feature, staff}); err != nil {
			t.Fatalf("Reserve %d: %v", i, err)
		}
	}
	err := db.Reserve(ctx, day, []store.Limit{feature, staff})
	var ex *store.Exhausted
	if !errors.As(err, &ex) || ex.Scope.Kind != "staff" || ex.What != "requests" {
		t.Fatalf("third Reserve = %v, want the staff budget exhausted", err)
	}
	spent, err := db.SpentOn(ctx, day)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range spent {
		if s.Requests != 2 {
			t.Errorf("%s/%s spent %d requests, want 2: a refused reservation must take nothing", s.Scope, s.Key, s.Requests)
		}
	}
	// Tokens: once settled past the budget, the next reservation is refused.
	if err := db.Settle(ctx, day, []store.Scope{feature.Scope}, 1000); err != nil {
		t.Fatal(err)
	}
	if err := db.Reserve(ctx, day, []store.Limit{feature}); !errors.As(err, &ex) || ex.What != "tokens" {
		t.Fatalf("Reserve after the tokens ran out = %v", err)
	}
	// The next day starts again.
	if err := db.Reserve(ctx, day.AddDate(0, 0, 1), []store.Limit{feature, staff}); err != nil {
		t.Fatalf("Reserve the next day: %v", err)
	}
}

// Many concurrent reservations never take more than the budget.
func TestReserveHoldsUnderConcurrency(t *testing.T) {
	db, ctx := testdb.Open(t)
	day := store.Day(time.Now())
	limit := store.Limit{Scope: store.Scope{Kind: "feature", Key: "chat_translation"}, Requests: 7, Tokens: 1 << 40}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if db.Reserve(ctx, day, []store.Limit{limit}) == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 7 {
		t.Fatalf("%d reservations succeeded, want exactly 7", ok)
	}
}

func TestUsageRecord(t *testing.T) {
	db, ctx := testdb.Open(t)
	for _, f := range []string{"chat_translation", "localization_draft"} {
		if err := db.Record(ctx, store.Usage{Feature: f, Owner: "team", Caller: "ana", Outcome: "ok", InputTokens: 10, OutputTokens: 5}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.Recent(ctx, "localization_draft", 10)
	if err != nil || len(rows) != 1 || rows[0].InputTokens != 10 {
		t.Fatalf("Recent = %+v, %v", rows, err)
	}
	if err := db.Record(ctx, store.Usage{Feature: "x", Owner: "team", Caller: "ana", Outcome: "made_up"}); err == nil {
		t.Fatal("an unknown outcome was stored")
	}
}
