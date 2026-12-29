package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/players"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

type fakeAges struct {
	state string
	err   error
	calls atomic.Int64
}

func (f *fakeAges) AgeState(_ context.Context, _ uuid.UUID) (players.AgeState, error) {
	f.calls.Add(1)
	if f.err != nil {
		return players.AgeState{}, f.err
	}
	return players.AgeState{State: f.state, Restricted: f.state == players.AgeMinor}, nil
}

// TestMinorCapHoldsAMinorToTheWindow: a minor may spend up to the cap of a currency inside the
// window, a spend past it is refused with nothing moved, and other states are not held to it.
func TestMinorCapHoldsAMinorToTheWindow(t *testing.T) {
	f := newRich(t)
	ages := &fakeAges{state: players.AgeMinor}
	f.ledger.WithMinorCaps(&store.MinorCaps{Caps: map[string]int64{"coin": 250}, Window: 720 * time.Hour, Ages: ages})

	minor := uuid.New()
	f.seed(t, minor, 10)
	if err := f.buy(minor, "ticket.single", "a"); err != nil {
		t.Fatalf("first purchase (100 of 250): %v", err)
	}
	if err := f.buy(minor, "ticket.single", "b"); err != nil {
		t.Fatalf("second purchase (200 of 250): %v", err)
	}
	err := f.buy(minor, "ticket.single", "c")
	if !errors.Is(err, ledger.ErrMinorSpendLimit) {
		t.Fatalf("third purchase (300 of 250) = %v, want ErrMinorSpendLimit", err)
	}
	if got := f.balance(t, minor, "coin"); got != 1000-200 {
		t.Errorf("coin = %d after a refused spend, want %d", got, 1000-200)
	}

	// Adults, and unknown without ECONOMY_AGE_UNKNOWN_CAPPED, spend as before.
	for _, state := range []string{players.AgeVerifiedAdult, players.AgeUnknown} {
		ages.state = state
		p := uuid.New()
		f.seed(t, p, 3)
		for i, key := range []string{"x", "y"} {
			if err := f.buy(p, "ticket.single", key); err != nil {
				t.Fatalf("%s purchase %d: %v", state, i, err)
			}
		}
	}

	// Unknown is capped when the deployment says so.
	ages.state = players.AgeUnknown
	f.ledger.WithMinorCaps(&store.MinorCaps{Caps: map[string]int64{"coin": 150}, Window: 720 * time.Hour, UnknownCapped: true, Ages: ages})
	p := uuid.New()
	f.seed(t, p, 3)
	if err := f.buy(p, "ticket.single", "u1"); err != nil {
		t.Fatalf("unknown purchase 1: %v", err)
	}
	if err := f.buy(p, "ticket.single", "u2"); !errors.Is(err, ledger.ErrMinorSpendLimit) {
		t.Fatalf("unknown purchase 2 = %v, want ErrMinorSpendLimit", err)
	}
}

// TestMinorCapFailsClosedAndAsksOnlyWhenCapped: Session's failure refuses a capped spend, and a
// spend in a currency with no cap never asks.
func TestMinorCapFailsClosedAndAsksOnlyWhenCapped(t *testing.T) {
	f := newRich(t)
	ages := &fakeAges{err: errors.New("session is down")}
	f.ledger.WithMinorCaps(&store.MinorCaps{Caps: map[string]int64{"ticket": 1}, Window: time.Hour, Ages: ages})

	p := uuid.New()
	f.seed(t, p, 3)
	// ticket.single costs coin, which has no cap: no question, and it goes through.
	if err := f.buy(p, "ticket.single", "t1"); err != nil {
		t.Fatalf("uncapped purchase: %v", err)
	}
	if n := ages.calls.Load(); n != 0 {
		t.Fatalf("Session was asked %d times for a spend in an uncapped currency", n)
	}
	// A roll costs a ticket, which is capped, and Session cannot answer.
	_, err := f.ledger.Roll(f.ctx, ledger.RollRequest{PlayerID: p, PoolID: "stacking", Count: 1, Key: "r1"})
	if !errors.Is(err, ledger.ErrAgeStateUnavailable) {
		t.Fatalf("roll with Session down = %v, want ErrAgeStateUnavailable", err)
	}
	if got := f.balance(t, p, "ticket"); got != 1 {
		t.Errorf("ticket = %d, want 1: nothing may be spent when the cap cannot be checked", got)
	}
}

// TestMinorCapHoldsUnderConcurrency: two spends racing past the cap cannot both pass, because the
// check runs under the balance row lock.
func TestMinorCapHoldsUnderConcurrency(t *testing.T) {
	f := newRich(t)
	f.ledger.WithMinorCaps(&store.MinorCaps{Caps: map[string]int64{"coin": 150}, Window: time.Hour,
		Ages: &fakeAges{state: players.AgeMinor}})
	p := uuid.New()
	f.seed(t, p, 10)

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = f.buy(p, "ticket.single", "race-"+string(rune('a'+i)))
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ledger.ErrMinorSpendLimit), errors.Is(err, ledger.ErrOfferLimitReached):
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d of 4 concurrent 100-coin spends passed a 150 cap, want 1", ok)
	}
}
