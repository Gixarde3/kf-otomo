package store_test

// Pool policy tests: a pity target that is a set of rarities, and a per-pool ceiling on a
// free-count roll.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// policyPool is a three-entry pool (rarities c, a, b); pity and the count policy are spliced in
// as raw JSON fields.
func policyPool(id, extra string) string {
	return fmt.Sprintf(`{"pools": [{"id": %q, "cost": [{"currency": "ticket", "amount": 1}],
	  "entries": [{"item": "skin:1", "weight": 1, "rarity": "c"}, {"item": "skin:2", "weight": 1, "rarity": "a"},
	              {"item": "skin:3", "weight": 1, "rarity": "b"}],
	  "duplicates": {"policy": "ignore"}, "window": {} %s}]}`, id, extra)
}

// policyLedger returns a ledger over the pool document and a player holding 30 tickets.
func policyLedger(t *testing.T, doc string) (*store.Ledger, context.Context, uuid.UUID) {
	t.Helper()
	db, ctx := reviewDB(t)
	l := reviewLedger(t, db, map[string]string{rules.NamespaceGacha: doc}, nil)
	p := uuid.New()
	for _, k := range []string{"t1", "t2", "t3"} {
		if _, err := grantOf(ctx, l, p, "tickets", k, false); err != nil {
			t.Fatal(err)
		}
	}
	return l, ctx, p
}

func rollN(t *testing.T, l *store.Ledger, ctx context.Context, p uuid.UUID, pool, key string, n int64) ledger.RollResult {
	t.Helper()
	res, err := l.Roll(ctx, ledger.RollRequest{PlayerID: p, PoolID: pool, Count: n, Key: key})
	if err != nil {
		t.Fatalf("roll %s: %v", key, err)
	}
	return res
}

// TestPityTargetsASetOfRarities: two misses of {a, b} force the third draw into {a, b}, picked
// by weight among the union.
func TestPityTargetsASetOfRarities(t *testing.T) {
	l, ctx, p := policyLedger(t, policyPool("set", `, "pity": {"after": 2, "rarities": ["a", "b"]}`))
	// Unforced draws (total 3) take index 0, the "c" entry. The forced draw (total 2, a and b)
	// takes index 1, the "b" entry, which shows the union and not just the first label is drawn.
	l.WithDrawSource(func(total int64) int64 {
		if total == 2 {
			return 1
		}
		return 0
	})
	for i, key := range []string{"s1", "s2"} {
		res := rollN(t, l, ctx, p, "set", key, 1)
		if res.Draws[0].FromPity || res.Draws[0].Rarity != "c" {
			t.Errorf("draw %d = %+v, want an unforced miss", i+1, res.Draws[0])
		}
		if res.Pity != int64(i+1) {
			t.Errorf("counter after draw %d = %d", i+1, res.Pity)
		}
	}
	res := rollN(t, l, ctx, p, "set", "s3", 1)
	d := res.Draws[0]
	if !d.FromPity || d.Item != "skin:3" || d.Rarity != "b" {
		t.Errorf("third draw = %+v, want a pity-forced draw of the b entry", d)
	}
	if res.Pity != 0 {
		t.Errorf("counter after a forced draw = %d, want 0", res.Pity)
	}
}

// TestPitySetResetsOnAnyTarget: a drop of any label in the set resets the counter.
func TestPitySetResetsOnAnyTarget(t *testing.T) {
	l, ctx, p := policyLedger(t, policyPool("set", `, "pity": {"after": 2, "rarities": ["a", "b"]}`))
	seq := []int64{0, 2, 0, 0} // c (miss), b (natural, resets), c, c
	i := 0
	l.WithDrawSource(func(total int64) int64 {
		if total == 2 {
			return 0 // forced draw: the a entry
		}
		v := seq[i%len(seq)]
		i++
		return v
	})
	want := []struct {
		pity   int64
		forced bool
	}{{1, false}, {0, false}, {1, false}, {2, false}, {0, true}}
	for n, w := range want {
		res := rollN(t, l, ctx, p, "set", fmt.Sprintf("r%d", n), 1)
		if res.Pity != w.pity || res.Draws[0].FromPity != w.forced {
			t.Errorf("draw %d: pity %d forced %v, want pity %d forced %v", n+1, res.Pity, res.Draws[0].FromPity, w.pity, w.forced)
		}
	}
}

// TestPitySingleRarityFormUnchanged: the shorthand still targets exactly one label.
func TestPitySingleRarityFormUnchanged(t *testing.T) {
	l, ctx, p := policyLedger(t, policyPool("one", `, "pity": {"after": 2, "rarity": "a"}`))
	l.WithDrawSource(func(int64) int64 { return 0 })
	rollN(t, l, ctx, p, "one", "o1", 1)
	rollN(t, l, ctx, p, "one", "o2", 1)
	d := rollN(t, l, ctx, p, "one", "o3", 1).Draws[0]
	if !d.FromPity || d.Item != "skin:2" || d.Rarity != "a" {
		t.Errorf("third draw = %+v, want the a entry forced by pity", d)
	}
	// A natural drop of b is not a target of the shorthand form, so it does not reset.
	l2, ctx2, p2 := policyLedger(t, policyPool("one", `, "pity": {"after": 2, "rarity": "a"}`))
	seq := []int64{0, 2}
	i := 0
	l2.WithDrawSource(func(int64) int64 { v := seq[i%2]; i++; return v })
	rollN(t, l2, ctx2, p2, "one", "n1", 1)
	if res := rollN(t, l2, ctx2, p2, "one", "n2", 1); res.Pity != 2 {
		t.Errorf("counter after a miss and a non-target drop = %d, want 2", res.Pity)
	}
}

// TestMaxCountCeilings: max_count 1 sells singles and its bundle; no max_count keeps the
// default of 10; a larger declared max_count is honoured.
func TestMaxCountCeilings(t *testing.T) {
	refused := func(l *store.Ledger, ctx context.Context, p uuid.UUID, pool, key string, n int64) bool {
		_, err := l.Roll(ctx, ledger.RollRequest{PlayerID: p, PoolID: pool, Count: n, Key: key})
		return errors.Is(err, ledger.ErrInvalidRequest)
	}

	l, ctx, p := policyLedger(t, policyPool("single", `, "max_count": 1, "bundle": {"count": 5}`))
	rollN(t, l, ctx, p, "single", "a", 1)
	if !refused(l, ctx, p, "single", "b", 2) {
		t.Error("a max_count 1 pool sold 2 draws")
	}
	rollN(t, l, ctx, p, "single", "c", 5) // its declared bundle

	l, ctx, p = policyLedger(t, policyPool("plain", `, "bundle": {"count": 12}`))
	rollN(t, l, ctx, p, "plain", "a", 10)
	if !refused(l, ctx, p, "plain", "b", 11) {
		t.Error("a pool without max_count sold 11 draws")
	}
	rollN(t, l, ctx, p, "plain", "c", 12)

	l, ctx, p = policyLedger(t, policyPool("plain", ``))
	if !refused(l, ctx, p, "plain", "b", 11) {
		t.Error("a pool without max_count or bundle sold 11 draws")
	}

	l, ctx, p = policyLedger(t, policyPool("wide", `, "max_count": 20`))
	rollN(t, l, ctx, p, "wide", "a", 20)
	if !refused(l, ctx, p, "wide", "b", 21) {
		t.Error("a max_count 20 pool sold 21 draws")
	}
}
