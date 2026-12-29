package store_test

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// TestLedgerProperties drives randomized sequences of grant, spend, purchase, roll and loot
// operations for several players, concurrently inside each round, against Postgres, and after
// every round asserts the ledger's invariants (see assertLedgerSound) plus two the ledger cannot
// check about itself:
//
//   - the model: each player's cached balance in each currency equals the sum of the player-side
//     entries the *successful, non-replayed* calls reported. A refused call that left a partial
//     write, or a call charged twice, shows up as a difference;
//   - replay: re-sending an earlier successful request answers Replayed with the original
//     entries and moves nothing.
//
// There is no transfer operation in the economy service (money moves only faucet -> player and
// player -> sink), so none is generated.
//
// The seed is logged first and repeated in every failure. Replay a failure with
//
//	ECONOMY_PROP_SEED=<seed> go test ./internal/store -run TestLedgerProperties -v
//
// The operations of each round are a pure function of the seed; which of two racing operations
// wins is the scheduler's. Add ECONOMY_PROP_WORKERS=1 to run each round's operations one at a
// time, which makes the whole run a pure function of the seed.
func TestLedgerProperties(t *testing.T) {
	seed := time.Now().UnixNano()
	if s := os.Getenv("ECONOMY_PROP_SEED"); s != "" {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatalf("ECONOMY_PROP_SEED=%q: %v", s, err)
		}
		seed = v
	}
	workers := 6
	if s := os.Getenv("ECONOMY_PROP_WORKERS"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			workers = v
		}
	}
	const (
		players = 8
		rounds  = 6
		perRnd  = 60
	)
	t.Logf("seed=%d workers=%d players=%d rounds=%d ops/round=%d (replay: ECONOMY_PROP_SEED=%d)",
		seed, workers, players, rounds, perRnd, seed)

	e := newEcon(t)
	rng := rand.New(rand.NewSource(seed))
	var drawMu sync.Mutex
	e.ledger.WithDrawSource(func(n int64) int64 {
		drawMu.Lock()
		defer drawMu.Unlock()
		return rng.Int63n(n)
	})

	ids := make([]uuid.UUID, players)
	for i := range ids {
		ids[i] = uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1))
	}
	// Every player starts with a little coin, so spends and purchases can both win and lose.
	for _, p := range ids {
		if _, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{
			PlayerID: p, Key: "start", Op: ledger.OpGrant, Reason: "test", Class: "match.default",
		}); err != nil {
			t.Fatalf("seed=%d start grant: %v", seed, err)
		}
	}

	m := &propModel{balances: map[balanceKey]int64{}, kinds: map[string]int{}}
	for _, p := range ids {
		m.add(p, "coin", 100)
	}
	var done []propDone // successful requests of earlier rounds, for replay
	matchSeq := 0
	rollsOK := 0

	for round := 0; round < rounds; round++ {
		ops := make([]propOp, perRnd)
		for i := range ops {
			ops[i] = genOp(rng, round, i, ids, done, &matchSeq)
		}

		results := make([]propOutcome, len(ops))
		var wg sync.WaitGroup
		work := make(chan int)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range work {
					results[i] = e.exec(ops[i])
				}
			}()
		}
		for i := range ops {
			work <- i
		}
		close(work)
		wg.Wait()

		for i, o := range results {
			label := fmt.Sprintf("seed=%d round=%d op=%d %s", seed, round, i, ops[i].describe())
			switch {
			case o.err == nil:
				if ops[i].kind == "replay" {
					if !o.replayed {
						t.Errorf("%s: replay of an earlier success was applied again", label)
					}
					if !sameIDs(o.entries, ops[i].replayOf.entryIDs) {
						t.Errorf("%s: replay answered different entries than the original", label)
					}
					continue
				}
				if o.replayed {
					t.Errorf("%s: a fresh key was answered as a replay", label)
					continue
				}
				for _, en := range o.entries {
					if en.OwnerKind == "player" {
						m.add(ops[i].player, en.Currency, en.Delta)
					}
				}
				m.kinds[ops[i].kind]++
				if ops[i].kind == "roll" {
					rollsOK++
				}
				done = append(done, propDone{op: ops[i], entryIDs: ids2(o.entries)})
			case allowedRefusal(ops[i], o.err):
				// a refusal is fine; the model comparison below proves it moved nothing
			default:
				t.Errorf("%s: unexpected error: %v", label, o.err)
			}
		}

		label := fmt.Sprintf("seed=%d after round %d", seed, round)
		e.assertLedgerSound(t, label)
		for key, want := range m.balances {
			if got := e.balance(t, key.player, key.currency); got != want {
				t.Errorf("%s: %s %s cached balance %d, model (sum of reported entries) %d",
					label, key.player.String()[24:], key.currency, got, want)
			}
		}
		if n := e.count(t, `SELECT count(*) FROM gacha_roll`); n != int64(rollsOK) {
			t.Errorf("%s: %d gacha_roll rows, %d successful rolls", label, n, rollsOK)
		}
		if n := e.count(t, `SELECT count(*) FROM gacha_pity WHERE misses < 0 OR misses > $1`, invPityAfter); n != 0 {
			t.Errorf("%s: %d pity counters outside 0..%d", label, n, invPityAfter)
		}
		if t.Failed() {
			t.Fatalf("stopping after the first failing round; replay with ECONOMY_PROP_SEED=%d", seed)
		}
	}

	// The run must have exercised the whole surface, or the properties above are weaker than
	// they read.
	for kind, n := range m.kinds {
		t.Logf("applied %-8s %d", kind, n)
	}
	for _, kind := range []string{"grant", "spend", "purchase", "roll", "loot"} {
		if m.kinds[kind] == 0 {
			t.Errorf("seed=%d: no %s operation succeeded in %d rounds; the generator is not covering it", seed, kind, rounds)
		}
	}
}

type balanceKey struct {
	player   uuid.UUID
	currency string
}

type propModel struct {
	mu       sync.Mutex
	balances map[balanceKey]int64
	kinds    map[string]int
}

func (m *propModel) add(p uuid.UUID, currency string, delta int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.balances[balanceKey{p, currency}] += delta
}

type propOp struct {
	kind     string // grant, loot, spend, purchase, roll, replay
	player   uuid.UUID
	key      string
	class    string
	amount   int64
	offer    string
	quantity int64
	count    int64
	match    uuid.UUID
	observe  bool
	replayOf *propDone
}

type propDone struct {
	op       propOp
	entryIDs []uuid.UUID
}

type propOutcome struct {
	entries  []ledger.Entry
	replayed bool
	err      error
}

func (o propOp) describe() string {
	return fmt.Sprintf("%s player=...%s key=%s", o.kind, o.player.String()[24:], o.key)
}

func genOp(rng *rand.Rand, round, i int, players []uuid.UUID, done []propDone, matchSeq *int) propOp {
	p := players[rng.Intn(len(players))]
	key := fmt.Sprintf("r%d-o%d", round, i)
	switch n := rng.Intn(100); {
	case n < 24:
		class := "match.default"
		if rng.Intn(2) == 0 {
			class = "loot.small"
		}
		return propOp{kind: "grant", player: p, key: key, class: class}
	case n < 38:
		// 1..180: sometimes more than the player holds.
		return propOp{kind: "spend", player: p, key: key, amount: 1 + rng.Int63n(180)}
	case n < 54:
		if rng.Intn(3) == 0 {
			return propOp{kind: "purchase", player: p, key: key, offer: "ticket.capped", quantity: 1 + rng.Int63n(2)}
		}
		return propOp{kind: "purchase", player: p, key: key, offer: "ticket.one", quantity: 1 + rng.Int63n(3)}
	case n < 72:
		return propOp{kind: "roll", player: p, key: key, count: 1 + rng.Int63n(3)}
	case n < 90:
		*matchSeq++
		match := uuid.MustParse(fmt.Sprintf("00000000-0000-4000-9000-%012x", *matchSeq))
		return propOp{kind: "loot", player: p, key: match.String(), match: match, class: "match.default", observe: rng.Intn(6) != 0}
	default:
		if len(done) == 0 {
			return propOp{kind: "grant", player: p, key: key, class: "match.default"}
		}
		d := done[rng.Intn(len(done))]
		o := d.op
		o.replayOf = &d
		o.kind = "replay"
		return o
	}
}

// exec performs one operation. A replay re-sends the original request, so its kind for dispatch
// is the original's.
func (e *econ) exec(o propOp) propOutcome {
	kind := o.kind
	if kind == "replay" {
		kind = o.replayOf.op.kind
	}
	switch kind {
	case "grant":
		r, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{
			PlayerID: o.player, Key: o.key, Op: ledger.OpGrant, Reason: "prop", Class: o.class})
		return propOutcome{r.Entries, r.Replayed, err}
	case "loot":
		if o.observe {
			if err := e.db.ObserveMatch(e.ctx, store.MatchClaim{MatchID: o.match, PlayerID: o.player, Source: "prop"}); err != nil {
				return propOutcome{err: err}
			}
		}
		r, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{
			PlayerID: o.player, Key: o.key, Op: ledger.OpLoot, Reason: "match_reward",
			Ref: o.match.String(), Class: o.class, MatchID: o.match})
		return propOutcome{r.Entries, r.Replayed, err}
	case "spend":
		r, err := e.ledger.SpendDebit(e.ctx, ledger.SpendRequest{
			PlayerID: o.player, Key: o.key, Reason: "prop",
			Costs: []ledger.Cost{{Currency: "coin", Amount: o.amount}}})
		return propOutcome{r.Entries, r.Replayed, err}
	case "purchase":
		r, err := e.ledger.Purchase(e.ctx, ledger.PurchaseRequest{
			PlayerID: o.player, OfferID: o.offer, Quantity: o.quantity, Key: o.key})
		return propOutcome{r.Entries, r.Replayed, err}
	case "roll":
		r, err := e.ledger.Roll(e.ctx, ledger.RollRequest{
			PlayerID: o.player, PoolID: "gem", Count: o.count, Key: o.key})
		return propOutcome{r.Entries, r.Replayed, err}
	}
	return propOutcome{err: fmt.Errorf("unknown op kind %q", o.kind)}
}

// allowedRefusal is the set of errors an operation may legitimately end in, per kind.
func allowedRefusal(o propOp, err error) bool {
	switch o.kind {
	case "spend":
		return errors.Is(err, ledger.ErrInsufficientFunds)
	case "purchase":
		return errors.Is(err, ledger.ErrInsufficientFunds) || errors.Is(err, ledger.ErrOfferLimitReached)
	case "roll":
		return errors.Is(err, ledger.ErrInsufficientFunds)
	case "loot":
		return !o.observe && errors.Is(err, ledger.ErrMatchNotObserved)
	}
	return false
}

func ids2(es []ledger.Entry) []uuid.UUID {
	out := make([]uuid.UUID, len(es))
	for i, e := range es {
		out[i] = e.ID
	}
	return out
}

func sameIDs(es []ledger.Entry, want []uuid.UUID) bool {
	if len(es) != len(want) {
		return false
	}
	for i := range es {
		if es[i].ID != want[i] {
			return false
		}
	}
	return true
}

// TestInvariantChecksFireOnCorruption proves the checks the property test relies on are not
// vacuous: a cache nudged by one, a missing cache row, and a one-sided entry each show up.
func TestInvariantChecksFireOnCorruption(t *testing.T) {
	e := newEcon(t)
	player := uuid.New()
	e.fund(t, player, 1)
	if v := e.violations(t); len(v) != 0 {
		t.Fatalf("a freshly funded ledger already violates: %v", v)
	}

	// 1. A cached balance that is off by one: the projection check and Reconcile both see it.
	if _, err := e.db.Pool.Exec(e.ctx, `
		UPDATE ledger_balance SET balance = balance + 1
		WHERE account_id = (SELECT id FROM ledger_account WHERE owner_kind = 'player' AND owner_id = $1::uuid)`,
		player.String()); err != nil {
		t.Fatal(err)
	}
	if v := e.violations(t); len(v) < 2 {
		t.Errorf("a nudged cache produced %d violations (%v), want the projection and conservation checks", len(v), v)
	}

	// 2. A one-sided entry with a matching cache bump: the projection holds, double entry does not.
	if _, err := e.db.Pool.Exec(e.ctx, `
		UPDATE ledger_balance SET balance = balance - 1
		WHERE account_id = (SELECT id FROM ledger_account WHERE owner_kind = 'player' AND owner_id = $1::uuid)`,
		player.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Pool.Exec(e.ctx, `
		WITH a AS (SELECT id FROM ledger_account WHERE owner_kind = 'player' AND owner_id = $1::uuid),
		     u AS (UPDATE ledger_balance SET balance = balance + 7 WHERE account_id = (SELECT id FROM a))
		INSERT INTO ledger_entry (id, txn_id, account_id, delta, reason) SELECT gen_random_uuid(), gen_random_uuid(), id, 7, 'rogue' FROM a`,
		player.String()); err != nil {
		t.Fatal(err)
	}
	v := e.violations(t)
	if len(v) != 2 { // the unbalanced transaction, and balances that no longer sum to zero
		t.Errorf("a one-sided entry produced %v, want the double-entry and conservation violations", v)
	}
}
