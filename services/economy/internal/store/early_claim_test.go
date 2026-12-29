package store_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// fund puts coin in the player's wallet by the ordinary grant path (100 per call).
func (g *guardFixture) fund(t *testing.T, player uuid.UUID, key string) {
	t.Helper()
	if _, err := g.grant(t, player, key); err != nil {
		t.Fatalf("fund: %v", err)
	}
}

func (g *guardFixture) early(t *testing.T, id, player uuid.UUID, key string) (entitlement.EarlyClaimResult, error) {
	t.Helper()
	return g.ent.ClaimEarly(g.ctx, entitlement.EarlyClaimRequest{ID: id, PlayerID: player, Key: key})
}

func chargedTotal(res entitlement.EarlyClaimResult) int64 {
	var n int64
	for _, c := range res.Charged {
		n += c.Amount
	}
	return n
}

// With `per`, the price is cost x ceil(remaining / per): 90 minutes left at 40 per hour is 2 x 40.
func TestEarlyClaimChargesPerStepAndPaysInOneCommit(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	g.fund(t, player, "f1") // 100 coin
	row := g.mustCreate(t, g.req(player, "rush", "match.default", 90*time.Minute))

	price, err := g.ent.EarlyPrice(g.ctx, row.ID, player)
	if err != nil || len(price.Cost) != 1 || price.Cost[0].Amount != 80 || price.Cost[0].Currency != "coin" || !price.AvailableAt.Equal(row.AvailableAt) {
		t.Fatalf("price = %+v, %v; want 80 coin", price, err)
	}

	res, err := g.early(t, row.ID, player, "claim-1")
	if err != nil {
		t.Fatalf("early claim: %v", err)
	}
	if !res.Early || chargedTotal(res) != 80 || !res.Applied || res.Replayed {
		t.Fatalf("result = %+v", res)
	}
	// 100 funded - 80 charged + 100 paid.
	if got := g.wallet(t, player); got != 120 {
		t.Errorf("wallet = %d, want 120", got)
	}
	if open, _ := g.ent.List(g.ctx, player, false); len(open) != 0 {
		t.Errorf("%d rows still open after the claim", len(open))
	}
	// The exact step boundary: remaining of exactly 1h is one step, one second more is two.
	a := g.mustCreate(t, g.req(player, "rush", "match.default", time.Hour))
	if p, _ := g.ent.EarlyPrice(g.ctx, a.ID, player); p.Cost[0].Amount != 40 {
		t.Errorf("1h left costs %d, want 40", p.Cost[0].Amount)
	}
	b := g.mustCreate(t, g.req(player, "rush", "match.default", time.Hour+time.Second))
	if p, _ := g.ent.EarlyPrice(g.ctx, b.ID, player); p.Cost[0].Amount != 80 {
		t.Errorf("1h1s left costs %d, want 80", p.Cost[0].Amount)
	}
}

func TestEarlyClaimWithoutPerChargesOnce(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	g.fund(t, player, "f1")
	row := g.mustCreate(t, g.req(player, "rush.once", "match.default", 40*time.Hour))
	res, err := g.early(t, row.ID, player, "c")
	if err != nil || chargedTotal(res) != 70 {
		t.Fatalf("res = %+v, err = %v; want a flat 70", res, err)
	}
	if got := g.wallet(t, player); got != 130 {
		t.Errorf("wallet = %d, want 130", got)
	}
}

func TestEarlyClaimInsufficientFundsChangesNothing(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	g.fund(t, player, "f1") // 100 coin; 3 steps cost 120
	row := g.mustCreate(t, g.req(player, "rush", "match.default", 150*time.Minute))

	_, err := g.early(t, row.ID, player, "c")
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("err = %v, want ErrInsufficientFunds", err)
	}
	if got := g.wallet(t, player); got != 100 {
		t.Errorf("wallet = %d, want the untouched 100", got)
	}
	if got := g.entriesFor(t, row.ID); got != 0 {
		t.Errorf("%d journal rows for the refused claim", got)
	}
	// The key is not burnt and the row is still claimable: fund and retry under the same key.
	g.fund(t, player, "f2")
	if res, err := g.early(t, row.ID, player, "c"); err != nil || chargedTotal(res) != 120 {
		t.Fatalf("retry after funding: %+v, %v", res, err)
	}
}

func TestEarlyClaimReplayChargesAndPaysOnce(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	g.fund(t, player, "f1")
	row := g.mustCreate(t, g.req(player, "rush", "match.default", 30*time.Minute))
	first, err := g.early(t, row.ID, player, "same-key")
	if err != nil {
		t.Fatal(err)
	}
	again, err := g.early(t, row.ID, player, "same-key")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !again.Replayed || chargedTotal(again) != chargedTotal(first) || !again.Early {
		t.Errorf("replay = %+v, first = %+v", again, first)
	}
	if got := g.wallet(t, player); got != 160 { // 100 - 40 + 100
		t.Errorf("wallet = %d after a replay, want 160", got)
	}
	// The same key for another row is a reuse, not a free claim.
	other := g.mustCreate(t, g.req(player, "rush", "match.default", 30*time.Minute))
	if _, err := g.early(t, other.ID, player, "same-key"); !errors.Is(err, ledger.ErrIdempotencyReuse) {
		t.Errorf("same key, other row: err = %v, want ErrIdempotencyReuse", err)
	}
	// A new key on the claimed row is the ordinary conflict.
	if _, err := g.early(t, row.ID, player, "new-key"); !errors.Is(err, entitlement.ErrClaimed) {
		t.Errorf("new key on a claimed row: err = %v, want ErrClaimed", err)
	}
}

func TestEarlyClaimOfADueRowChargesNothing(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	row := g.mustCreate(t, g.req(player, "rush", "match.default", -time.Minute))
	price, err := g.ent.EarlyPrice(g.ctx, row.ID, player)
	if err != nil || len(price.Cost) != 0 {
		t.Fatalf("price of a due row = %+v, %v; want none", price, err)
	}
	res, err := g.early(t, row.ID, player, "c") // an empty wallet: nothing may be charged
	if err != nil || res.Early || len(res.Charged) != 0 || res.Charged == nil {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if got := g.wallet(t, player); got != 100 {
		t.Errorf("wallet = %d, want just the 100 reward", got)
	}
}

// Absent early_claim, claiming before available_at stays refused whatever the flag says.
func TestEarlyClaimOnAKindWithoutOneStaysRefused(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	g.fund(t, player, "f1")
	row := g.mustCreate(t, g.req(player, "plain", "match.default", time.Hour))
	if _, err := g.early(t, row.ID, player, "c"); !errors.Is(err, entitlement.ErrNotReady) {
		t.Fatalf("err = %v, want ErrNotReady", err)
	}
	if _, err := g.ent.EarlyPrice(g.ctx, row.ID, player); !errors.Is(err, entitlement.ErrEarlyNotOffered) {
		t.Fatalf("price: err = %v, want ErrEarlyNotOffered", err)
	}
	// And someone else's row does not exist.
	if _, err := g.early(t, row.ID, uuid.New(), "x"); !errors.Is(err, entitlement.ErrNotFound) {
		t.Fatalf("other player: err = %v, want ErrNotFound", err)
	}
	if got := g.wallet(t, player); got != 100 {
		t.Errorf("wallet = %d, want 100", got)
	}
}

// An early claim and a plain claim racing for a due row, and several early claims under different
// keys: the reward is paid exactly once.
func TestEarlyClaimRacesPayOnce(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	g.fund(t, player, "f1")
	row := g.mustCreate(t, g.req(player, "rush", "match.default", -time.Minute))

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				_, _ = g.early(t, row.ID, player, "k"+string(rune('a'+i)))
			} else {
				_, _ = g.ent.Claim(g.ctx, row.ID, player)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if got := g.wallet(t, player); got != 200 {
		t.Errorf("wallet = %d, want 200 (100 funded + the reward once)", got)
	}
	if got := g.entriesFor(t, row.ID); got != 2 {
		t.Errorf("%d journal rows for the reward, want 2", got)
	}
}

// PriceOf (the staff list's price) and EarlyPrice (the internal read) are one computation: the same
// amount for the same row, and nothing for a kind that offers no early claim.
func TestPriceOfAgreesWithEarlyPrice(t *testing.T) {
	g := newGuardFixture(t)
	player := uuid.New()
	for _, after := range []time.Duration{-time.Minute, time.Hour, time.Hour + time.Second, 5 * time.Hour} {
		row := g.mustCreate(t, g.req(player, "rush", "match.default", after))
		want, err := g.ent.EarlyPrice(g.ctx, row.ID, player)
		if err != nil {
			t.Fatal(err)
		}
		got, err := g.ent.PriceOf(row)
		if err != nil || got == nil {
			t.Fatalf("PriceOf = %+v, %v", got, err)
		}
		if len(got.Cost) != len(want.Cost) || !got.AvailableAt.Equal(want.AvailableAt) {
			t.Fatalf("after %v: PriceOf = %+v, EarlyPrice = %+v", after, got, want)
		}
		for i := range want.Cost {
			if got.Cost[i] != want.Cost[i] {
				t.Errorf("after %v: cost %v != %v", after, got.Cost[i], want.Cost[i])
			}
		}
	}
	plain := g.mustCreate(t, g.req(player, "plain", "match.default", time.Hour))
	if p, err := g.ent.PriceOf(plain); p != nil || err != nil {
		t.Errorf("a kind without an early claim: %+v, %v; want nil, nil", p, err)
	}
}
