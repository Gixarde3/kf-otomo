package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/players"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Recorder is the metric surface the ledger reports to. It is an interface rather than the
// metrics package itself so this package keeps no dependency on Prometheus, and a test can
// pass nil.
type Recorder interface {
	EntryAppended(kind string)
	Grant(result string)
	Insufficient(currency string)
	// EntitlementTrigger counts one trigger's outcome for a fact report: result is minted, skipped
	// or refused, and code is the refusal's code or the skip's reason ("" for minted). Both are
	// closed sets.
	EntitlementTrigger(result, code string)
}

type nopRecorder struct{}

func (nopRecorder) EntryAppended(string) {}
func (nopRecorder) Grant(string)         {}
func (nopRecorder) Insufficient(string)  {}

func (nopRecorder) EntitlementTrigger(string, string) {}

// The owner ids the system accounts are filed under. One id per kind is enough, because an
// account is identified by (owner_kind, owner_id, currency) and the currency is the column
// that varies: a faucet's balance in coin and its balance in another currency are two
// accounts under this one id.
var (
	faucetOwner = uuid.MustParse("00000000-0000-7000-8000-0000000000fa")
	sinkOwner   = uuid.MustParse("00000000-0000-7000-8000-0000000000f1")
)

// Ledger is the transactional ledger: grants, spends, purchases, rolls, claims, the balance
// cache they maintain and the idempotency records that make a retry free.
type Ledger struct {
	db     *DB
	rules  func() *rules.Set
	rec    Recorder
	claims MatchOracle
	// draw is the random source of a gacha roll. It is a field so a test can make a roll
	// repeatable; the shipping value is crypto/rand (see randomIndex), not math/rand: a
	// predictable draw is a free rare item.
	draw func(n int64) int64
	// now is the clock every window and period is judged against. It is a field so a test can
	// stand on a day boundary without sleeping; the shipping value is time.Now.
	now func() time.Time
	// players is asked whether a player exists before a trigger mints for them. Nil skips the
	// check, as the entitlement store does.
	players entitlement.PlayerChecker
	// newRef mints the unique_ref of a new copy of an instanced item. It is a field, apart from
	// draw, so a test that scripts the rolls does not also have to script the refs; the shipping
	// value is crypto/rand.
	newRef func() (string, error)
	// minorCaps caps what a minor may spend per currency (minorcap.go). Nil caps nothing.
	minorCaps *MinorCaps

	// hooks calls the economy.hooks bindings (design/44 §3). Nil calls none.
	hooks *hooks.Runner

	// experiments answers the conditional experiments Session enrolled a player in
	// (variants.go). Nil puts no player in a conditional experiment's variant.
	experiments players.ExperimentReader
}

// NewLedger returns a ledger over db that asks r for the current rules on every call. r is a
// function rather than a value because the rules are reloadable: a published release reaches a
// running service, and the ledger has to see it without a restart. A nil rec discards metrics;
// the shipping service never passes nil.
func NewLedger(db *DB, r func() *rules.Set, rec Recorder) *Ledger {
	if rec == nil {
		rec = nopRecorder{}
	}
	return &Ledger{db: db, rules: r, rec: rec, claims: ClaimTable{}, draw: randomIndex, now: time.Now, newRef: randomUniqueRef}
}

// cur is the rule set in force for this call. It is read once per operation, not once per
// statement, so one call cannot see two releases.
func (l *Ledger) cur() *rules.Set {
	if l.rules == nil {
		return nil
	}
	return l.rules()
}

// WithPlayers makes entitlement triggers verify the player with identity before minting.
func (l *Ledger) WithPlayers(p entitlement.PlayerChecker) *Ledger {
	l.players = p
	return l
}

// WithMatchOracle replaces the claim source, and is the seam T1 names: the shipping oracle
// reads economy's own match_claim table, and an implementation backed by whatever ends up
// creating matches (the matchmaker's match-end notification, a migration job) is a one-line
// change here with no change to the transaction or the route.
func (l *Ledger) WithMatchOracle(o MatchOracle) *Ledger {
	if o != nil {
		l.claims = o
	}
	return l
}

// WithDrawSource replaces the random source a roll uses. Tests only.
func (l *Ledger) WithDrawSource(f func(n int64) int64) *Ledger {
	if f != nil {
		l.draw = f
	}
	return l
}

// WithRefSource replaces the source of new copies' unique_refs. Tests only.
func (l *Ledger) WithRefSource(f func() (string, error)) *Ledger {
	if f != nil {
		l.newRef = f
	}
	return l
}

// WithClock replaces the clock windows and periods are judged against. Tests only.
func (l *Ledger) WithClock(f func() time.Time) *Ledger {
	if f != nil {
		l.now = f
	}
	return l
}

// Grant pays one configured reward class to one player.
//
// The whole call is one transaction: the idempotency row, every entry, every cached balance,
// every budget row, every item movement and the stored result. A refusal anywhere rolls all of
// it back, which is what makes "a spend that would go negative is refused without a partial
// write" and "a grant over its ceiling moves nothing" the same property rather than two.
//
// The order inside the transaction is in grantTx, which the claim path shares: one payout
// implementation, so a purchase, a roll, a mission claim and a match reward cannot drift.
func (l *Ledger) Grant(ctx context.Context, req ledger.GrantRequest) (ledger.Result, error) {
	if err := req.Validate(); err != nil {
		return ledger.Result{}, err
	}
	set := l.cur()
	class, ok := set.Class(req.Class)
	if !ok {
		// T2: the class is the only place an amount comes from, so an unknown one is a
		// refused call rather than a payout of nothing.
		l.rec.Grant("refused")
		return ledger.Result{}, fmt.Errorf("%w: %q", ledger.ErrUnknownRewardClass, req.Class)
	}
	// before_grant runs outside the transaction, so no lock is held while the studio answers. What
	// it may change is the class's amounts, downwards only; the payout below still enforces every
	// ceiling against the lowered amounts.
	class, err := l.grantHooks(ctx, set, req.PlayerID, req.Key, class)
	if err != nil {
		l.rec.Grant("refused")
		return ledger.Result{}, err
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.Result{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, req.Op)
	if err != nil {
		return ledger.Result{}, err
	}
	if replay {
		var res ledger.Result
		if err := json.Unmarshal(stored, &res); err != nil {
			return ledger.Result{}, fmt.Errorf("decode stored result: %w", err)
		}
		l.rec.Grant("replayed")
		res.Replayed = true
		return res, nil
	}

	res, err := l.payout(ctx, tx, set, req, class)
	if err != nil {
		return ledger.Result{}, err
	}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.Result{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.Result{}, fmt.Errorf("commit: %w", err)
	}

	// Counted after the commit: a metric that ran ahead of the transaction would report money
	// that does not exist.
	for range res.Entries {
		l.rec.EntryAppended(req.Op)
	}
	l.rec.Grant("applied")
	return res, nil
}

// payout is the body of a grant, shared by every path that pays a class: a plain grant, a match
// reward, a purchase's grant, a gacha roll's grant and a task claim.
//
// The order is deliberate:
//
//  1. the match claim (T1), before any row is written;
//  2. resolve both accounts of every money pair and make sure their balance rows exist;
//  3. lock those balance rows in id order — one lock order for every call, so two calls sharing
//     accounts cannot deadlock, and a second grant to the same player waits here and then sees
//     the first one's budget rows;
//  4. check the faucet's rolling-window ceiling (T3);
//  5. take the copy-count lock of every instanced item the class grants, in item-id order, and
//     refuse a class that would pass the copy limit (design/33), still before any write;
//  6. append the money entries, move the cache, record the budget rows;
//  7. move the items through the item journal: plain rows in item-id order, then the new copies.
//
// The caller owns the idempotency key and the commit, so the claim path can write its own fact
// in the same transaction.
func (l *Ledger) payout(ctx context.Context, tx pgx.Tx, set *rules.Set, req ledger.GrantRequest, class rules.RewardClass) (ledger.Result, error) {
	if req.Op == ledger.OpLoot {
		observed, err := l.claims.Observed(ctx, tx, req.MatchID, req.PlayerID)
		if err != nil {
			return ledger.Result{}, fmt.Errorf("match claim: %w", err)
		}
		if !observed {
			l.rec.Grant("refused")
			return ledger.Result{}, fmt.Errorf("%w: match %s", ledger.ErrMatchNotObserved, req.MatchID)
		}
	}

	// economy.trust (design 32 R0): a payout a game server chose must be a grant_route class and
	// fit the per-player reward budget. It runs before any balance row is locked, because the
	// budget lock is taken first by every path that takes it.
	var trustUnits map[string]int64
	if req.Gated {
		var err error
		if trustUnits, err = l.gateGrant(ctx, tx, set, req, class); err != nil {
			l.rec.Grant("refused")
			return ledger.Result{}, err
		}
	}

	money, items := splitGrants(class.Grants)
	if err := checkItems(set, items); err != nil {
		return ledger.Result{}, err
	}

	legs := make([]leg, 0, len(money))
	for _, g := range money {
		player, err := ensureAccount(ctx, tx, ledger.OwnerPlayer, req.PlayerID, g.Currency)
		if err != nil {
			return ledger.Result{}, err
		}
		counter, err := ensureAccount(ctx, tx, ledger.OwnerFaucet, faucetOwner, g.Currency)
		if err != nil {
			return ledger.Result{}, err
		}
		for _, id := range []uuid.UUID{player, counter} {
			if err := ensureBalance(ctx, tx, id); err != nil {
				return ledger.Result{}, err
			}
		}
		legs = append(legs, leg{currency: g.Currency, player: player, counter: counter, amount: g.Amount})
	}

	ids := make([]uuid.UUID, 0, 2*len(legs))
	for _, lg := range legs {
		ids = append(ids, lg.player, lg.counter)
	}
	balances, err := lockBalances(ctx, tx, ids)
	if err != nil {
		return ledger.Result{}, err
	}

	// T3: the ceiling is checked here, inside the grant's transaction and after the lock, so two
	// concurrent grants to one player cannot both see room under the same ceiling.
	//
	// Every payout is checked, including what a shop sells and what a duplicate converts to.
	// There is deliberately no exemption: an exempt path is one a published document can drive,
	// and "1 coin buys 1,000,000 coin" is a mint with a step in front of it. A deployment that
	// wants shop payouts uncapped says so with a ceiling of its own for the class, which is a
	// decision an operator makes in the open rather than a hole in the code.
	for _, lg := range legs {
		// Every ceiling that applies is enforced: a class's own, and the platform's wildcard. They are
		// two promises, and the stricter of them binds — a class with a generous ceiling of its own
		// must not carry a payout past what one player may receive in a day.
		for _, ceiling := range set.CeilingsFor(req.Class, lg.currency) {
			// A wildcard ceiling is one allowance for the player and the currency, so it sums every
			// class; a class's own ceiling sums only that class.
			used, err := budgetUsed(ctx, tx, req.PlayerID, req.Class, lg.currency, ceiling.Window, ceiling.Faucet == "*")
			if err != nil {
				return ledger.Result{}, err
			}
			if used+lg.amount > ceiling.Amount {
				l.rec.Grant("refused")
				return ledger.Result{}, fmt.Errorf("%w: %s %s %d + %d > %d in %s (%s)",
					ledger.ErrBudgetExceeded, req.Class, lg.currency, used, lg.amount, ceiling.Amount, ceiling.Window,
					ceilingDescription(ceiling))
			}
		}
	}

	// design/33: the copy limit, and the count locks, before the first entry is written and
	// before the first plain row is locked. A class that cannot be granted whole is refused here
	// with nothing behind it, which is what lets a caller that pays several classes in one
	// transaction (a match report, an auto-claim) treat the refusal as an outcome.
	if err := reserveInstanceRoom(ctx, tx, set, req.PlayerID, items); err != nil {
		if errors.Is(err, ledger.ErrInstanceLimit) {
			l.rec.Grant("refused")
			l.recordInstance(rollOpGrant, "refused")
		}
		return ledger.Result{}, err
	}

	txnID := uuid.New()
	res := ledger.Result{PlayerID: req.PlayerID, Op: req.Op, Key: req.Key, Class: req.Class,
		Balances: make([]ledger.Balance, 0, len(legs)), Entries: make([]ledger.Entry, 0, 2*len(legs))}

	for _, lg := range legs {
		credit, err := appendEntry(ctx, tx, txnID, lg.player, ledger.OwnerPlayer, lg.amount, req.Reason, req.Ref, lg.currency)
		if err != nil {
			return ledger.Result{}, err
		}
		debit, err := appendEntry(ctx, tx, txnID, lg.counter, ledger.OwnerFaucet, -lg.amount, req.Reason, req.Ref, lg.currency)
		if err != nil {
			return ledger.Result{}, err
		}
		res.Entries = append(res.Entries, credit, debit)
		if err := addToBalance(ctx, tx, lg.player, lg.amount); err != nil {
			return ledger.Result{}, err
		}
		// The faucet's side is allowed to go negative: it is minus everything it has paid.
		if err := addToBalance(ctx, tx, lg.counter, -lg.amount); err != nil {
			return ledger.Result{}, err
		}
		if err := recordBudget(ctx, tx, req.PlayerID, lg.currency, req.Class, lg.amount); err != nil {
			return ledger.Result{}, err
		}
		res.Balances = append(res.Balances, ledger.Balance{Currency: lg.currency, Balance: balances[lg.player] + lg.amount})
	}

	applied, duplicates, made, err := l.grantItems(ctx, tx, req.PlayerID, items, req.Reason, req.Ref, set)
	if err != nil {
		return ledger.Result{}, err
	}
	res.Items, res.Duplicates, res.Instances = applied, duplicates, made
	if trustUnits != nil {
		if err := recordRewards(ctx, tx, set.Trust(), req.PlayerID, ledger.TierDedicated, req.Op+":"+req.Ref, trustUnits); err != nil {
			return ledger.Result{}, err
		}
	}
	return res, nil
}

// SpendDebit moves money out of a player's accounts into the sink. It is the primitive the shop
// and the gacha call with a price they have already decided from the rules.
//
// A debit that would take a player account below zero fails the whole call. The guarded UPDATE
// is what makes that atomic rather than a read-then-write: the condition is part of the
// statement, so under any interleaving the row either moved and answered 1, or did not move and
// answered 0.
func (l *Ledger) SpendDebit(ctx context.Context, req ledger.SpendRequest) (ledger.Result, error) {
	set := l.cur()
	if err := req.Validate(set.Known); err != nil {
		return ledger.Result{}, err
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.Result{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpSpend)
	if err != nil {
		return ledger.Result{}, err
	}
	if replay {
		var res ledger.Result
		if err := json.Unmarshal(stored, &res); err != nil {
			return ledger.Result{}, fmt.Errorf("decode stored result: %w", err)
		}
		res.Replayed = true
		return res, nil
	}

	res, err := l.spend(ctx, tx, req.PlayerID, req.Key, req.Reason, req.Ref, req.Costs)
	if err != nil {
		return ledger.Result{}, err
	}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.Result{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.Result{}, fmt.Errorf("commit: %w", err)
	}
	for range res.Entries {
		l.rec.EntryAppended(ledger.OpSpend)
	}
	return res, nil
}

// cost is one currency's debit, sorted and resolved into a leg.
// spend is the money-moving body shared by a spend, a purchase and a roll: resolve and lock the
// accounts of every cost, then debit each in one guarded statement. It writes no idempotency row
// and commits nothing; the caller owns both.
func (l *Ledger) spend(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, key, reason, ref string, costs []ledger.Cost) (ledger.Result, error) {
	sorted := append([]ledger.Cost(nil), costs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Currency < sorted[j].Currency })

	// Whether this player is held to the minors' caps is asked once, before any row is locked, and
	// only when a cost is in a capped currency: an uncapped deployment never asks.
	capped := false
	if l.minorCaps.active(sorted) {
		var err error
		if capped, err = l.minorCaps.capped(ctx, playerID); err != nil {
			return ledger.Result{}, err
		}
	}

	legs := make([]leg, 0, len(sorted))
	for _, c := range sorted {
		player, err := ensureAccount(ctx, tx, ledger.OwnerPlayer, playerID, c.Currency)
		if err != nil {
			return ledger.Result{}, err
		}
		counter, err := ensureAccount(ctx, tx, ledger.OwnerSink, sinkOwner, c.Currency)
		if err != nil {
			return ledger.Result{}, err
		}
		for _, id := range []uuid.UUID{player, counter} {
			if err := ensureBalance(ctx, tx, id); err != nil {
				return ledger.Result{}, err
			}
		}
		legs = append(legs, leg{currency: c.Currency, player: player, counter: counter, amount: c.Amount})
	}

	ids := make([]uuid.UUID, 0, 2*len(legs))
	for _, lg := range legs {
		ids = append(ids, lg.player, lg.counter)
	}
	balances, err := lockBalances(ctx, tx, ids)
	if err != nil {
		return ledger.Result{}, err
	}

	txnID := uuid.New()
	res := ledger.Result{PlayerID: playerID, Op: ledger.OpSpend, Key: key,
		Balances: make([]ledger.Balance, 0, len(legs)), Entries: make([]ledger.Entry, 0, 2*len(legs))}

	for _, lg := range legs {
		if capped {
			// Under the balance row lock taken above, so a concurrent spend of the same currency
			// waits and then sees this one's entry.
			if err := l.minorCaps.checkMinorCap(ctx, tx, lg.player, lg.currency, lg.amount); err != nil {
				return ledger.Result{}, err
			}
		}
		moved, err := debitBalance(ctx, tx, lg.player, lg.amount)
		if err != nil {
			return ledger.Result{}, err
		}
		if !moved {
			// Returning here rolls the transaction back, so a spend that could pay for its
			// first currency and not its second writes nothing at all.
			l.rec.Insufficient(lg.currency)
			return ledger.Result{}, fmt.Errorf("%w: %s (balance %d, cost %d)",
				ledger.ErrInsufficientFunds, lg.currency, balances[lg.player], lg.amount)
		}
		if err := addToBalance(ctx, tx, lg.counter, lg.amount); err != nil {
			return ledger.Result{}, err
		}
		debit, err := appendEntry(ctx, tx, txnID, lg.player, ledger.OwnerPlayer, -lg.amount, reason, ref, lg.currency)
		if err != nil {
			return ledger.Result{}, err
		}
		credit, err := appendEntry(ctx, tx, txnID, lg.counter, ledger.OwnerSink, lg.amount, reason, ref, lg.currency)
		if err != nil {
			return ledger.Result{}, err
		}
		res.Entries = append(res.Entries, debit, credit)
		res.Balances = append(res.Balances, ledger.Balance{Currency: lg.currency, Balance: balances[lg.player] - lg.amount})
	}
	return res, nil
}

// Wallet returns a player's balances, one row per currency that has an account, sorted by
// currency so two calls answer the same bytes.
func (l *Ledger) Wallet(ctx context.Context, playerID uuid.UUID) ([]ledger.Balance, error) {
	rows, err := l.db.Pool.Query(ctx, `
		SELECT a.currency, COALESCE(b.balance, 0)
		FROM ledger_account a
		LEFT JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid
		ORDER BY a.currency`, playerID.String())
	if err != nil {
		return nil, fmt.Errorf("read wallet: %w", err)
	}
	defer rows.Close()

	out := make([]ledger.Balance, 0, 4)
	for rows.Next() {
		var b ledger.Balance
		if err := rows.Scan(&b.Currency, &b.Balance); err != nil {
			return nil, fmt.Errorf("scan wallet: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read wallet: %w", err)
	}
	return out, nil
}

// LedgerRow is one journal entry as the staff route reports it: the movement, the account it moved
// in and when. It is deliberately not ledger.Entry — that type is a response body stored beside an
// idempotency key, and adding a timestamp to it would change what a replay of an older call decodes
// into.
type LedgerRow struct {
	ID        uuid.UUID `json:"id"`
	TxnID     uuid.UUID `json:"txn_id"`
	Currency  string    `json:"currency"`
	OwnerKind string    `json:"owner_kind"`
	Delta     int64     `json:"delta"`
	Reason    string    `json:"reason"`
	Ref       string    `json:"ref,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// History returns a player's most recent journal entries, newest first. It reads the money account
// only: an item movement belongs to the item journal, which has no operator route yet.
//
// It reads the journal partitioned by player (migration 00018, design/46 §3): e.player_id prunes the
// scan to the one partition that holds this player, and the account join keeps the player's own
// entries, not the faucet's and sink's side of the same calls that are filed beside them.
func (l *Ledger) History(ctx context.Context, playerID uuid.UUID, limit int) ([]LedgerRow, error) {
	rows, err := l.db.Pool.Query(ctx, `
		SELECT e.id::text, e.txn_id::text, a.currency, a.owner_kind, e.delta, e.reason, e.ref, e.created_at
		FROM ledger_entry_by_player e
		JOIN ledger_account a ON a.id = e.account_id
		WHERE e.player_id = $1::uuid AND a.owner_kind = 'player' AND a.owner_id = $1::uuid
		ORDER BY e.created_at DESC, e.id DESC
		LIMIT $2`, playerID.String(), limit)
	if err != nil {
		return nil, fmt.Errorf("read ledger history: %w", err)
	}
	defer rows.Close()
	out := make([]LedgerRow, 0, limit)
	for rows.Next() {
		var row LedgerRow
		var id, txn string
		if err := rows.Scan(&id, &txn, &row.Currency, &row.OwnerKind, &row.Delta, &row.Reason, &row.Ref, &row.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan ledger row: %w", err)
		}
		if row.ID, err = uuid.Parse(id); err != nil {
			return nil, fmt.Errorf("parse entry id %q: %w", id, err)
		}
		if row.TxnID, err = uuid.Parse(txn); err != nil {
			return nil, fmt.Errorf("parse txn id %q: %w", txn, err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// leg is one currency pair of a call: the account that gains, the account that gives, and the
// amount in minor units.
type leg struct {
	currency string
	player   uuid.UUID
	counter  uuid.UUID
	amount   int64
}

// splitGrants separates a class's payouts into the money legs and the item legs, keeping the
// declared order of each.
func splitGrants(grants []rules.Granted) (money []rules.Granted, items []itemLeg) {
	for _, g := range grants {
		if g.IsCurrency() {
			money = append(money, g)
			continue
		}
		items = append(items, itemLeg{item: g.Item, qty: g.Amount})
	}
	return money, items
}

// checkItems refuses a payout that names an item the catalogue does not hold, before the first
// row is written — the same rule as validating a request's ids up front.
func checkItems(set *rules.Set, legs []itemLeg) error {
	for _, it := range legs {
		if _, ok := set.Item(it.item); !ok {
			return fmt.Errorf("%w: %q", ledger.ErrUnknownItem, it.item)
		}
	}
	return nil
}

// claimKey takes the idempotency key for this call. The first result is the stored result when
// the key has been used before, and the second says whether it was.
//
// The INSERT is the lock: a concurrent call with the same key blocks on the unique index until
// the winner commits, then finds the row and returns its result. A call whose winner rolled back
// finds no row and inserts its own, which is what makes "a failure never burns the key" true.
//
// The stored body is returned as raw JSON rather than as a ledger.Result because each operation
// stores its own response type: a purchase answers a PurchaseResult, a claim a ClaimResult, and
// decoding them into the wrong struct would silently drop fields.
func claimKey(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, key, op string) ([]byte, bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO idempotency (player_id, key, op)
		VALUES ($1::uuid, $2, $3)
		ON CONFLICT (player_id, key) DO NOTHING`, playerID.String(), key, op)
	if err != nil {
		return nil, false, fmt.Errorf("claim idempotency key: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil, false, nil
	}

	var storedOp string
	var raw []byte
	if err := tx.QueryRow(ctx, `
		SELECT op, result FROM idempotency
		WHERE player_id = $1::uuid AND key = $2`, playerID.String(), key).Scan(&storedOp, &raw); err != nil {
		return nil, false, fmt.Errorf("read idempotency row: %w", err)
	}
	if storedOp != op {
		return nil, false, fmt.Errorf("%w: %q was used for %s", ledger.ErrIdempotencyReuse, key, storedOp)
	}
	return raw, true, nil
}

// storeResult records the body this call will answer, so a replay can return it rather than
// recomputing a balance that has moved since.
func storeResult(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode result: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE idempotency SET result = $3::jsonb
		WHERE player_id = $1::uuid AND key = $2`, playerID.String(), key, string(raw))
	if err != nil {
		return fmt.Errorf("store result: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("store result: the idempotency row for %q is gone", key)
	}
	return nil
}

// ensureAccount resolves the account, creating it on first use. The upsert's DO UPDATE is a
// no-op that exists so the statement always returns the row: a plain DO NOTHING would return
// nothing when another transaction inserted the same account first.
func ensureAccount(ctx context.Context, tx pgx.Tx, ownerKind string, ownerID uuid.UUID, currency string) (uuid.UUID, error) {
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO ledger_account (id, owner_kind, owner_id, currency)
		VALUES ($1::uuid, $2, $3::uuid, $4)
		ON CONFLICT (owner_kind, owner_id, currency) DO UPDATE SET currency = excluded.currency
		RETURNING id::text`, uuid.New().String(), ownerKind, ownerID.String(), currency).Scan(&id)
	if err != nil {
		return uuid.Nil(), fmt.Errorf("resolve %s account in %s: %w", ownerKind, currency, err)
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return uuid.Nil(), fmt.Errorf("parse account id %q: %w", id, err)
	}
	return parsed, nil
}

// ensureBalance makes sure the cache row exists. It starts at zero and every later change is a
// delta applied in the same transaction as the entry it mirrors.
func ensureBalance(ctx context.Context, tx pgx.Tx, accountID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_balance (account_id, balance) VALUES ($1::uuid, 0)
		ON CONFLICT (account_id) DO NOTHING`, accountID.String()); err != nil {
		return fmt.Errorf("create balance for account %s: %w", accountID, err)
	}
	return nil
}

// lockBalances takes the row lock on every account a call touches, in id order, and returns the
// balances it read. The lock is what serialises two calls that share an account; the order is
// what keeps them from deadlocking.
func lockBalances(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) (map[uuid.UUID]int64, error) {
	unique := make([]string, 0, len(ids))
	seen := map[uuid.UUID]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id.String())
	}
	if len(unique) == 0 {
		return map[uuid.UUID]int64{}, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT account_id::text, balance
		FROM ledger_balance
		WHERE account_id IN (SELECT unnest($1::text[])::uuid)
		ORDER BY account_id
		FOR UPDATE`, unique)
	if err != nil {
		return nil, fmt.Errorf("lock balances: %w", err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID]int64, len(unique))
	for rows.Next() {
		var id string
		var balance int64
		if err := rows.Scan(&id, &balance); err != nil {
			return nil, fmt.Errorf("scan balance: %w", err)
		}
		parsed, err := uuid.Parse(id)
		if err != nil {
			return nil, fmt.Errorf("parse account id %q: %w", id, err)
		}
		out[parsed] = balance
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lock balances: %w", err)
	}
	return out, nil
}

// addToBalance applies a delta that may not be refused: the credit side of a pair, and the
// faucet's negative side.
func addToBalance(ctx context.Context, tx pgx.Tx, accountID uuid.UUID, delta int64) error {
	if _, err := tx.Exec(ctx, `
		UPDATE ledger_balance SET balance = balance + $2 WHERE account_id = $1::uuid`,
		accountID.String(), delta); err != nil {
		return fmt.Errorf("move balance of account %s: %w", accountID, err)
	}
	return nil
}

// debitBalance applies a negative delta only if the account stays at or above zero, and reports
// whether it moved. The condition is in the statement, so the answer is the write's own row
// count rather than a value read before it.
func debitBalance(ctx context.Context, tx pgx.Tx, accountID uuid.UUID, amount int64) (bool, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE ledger_balance SET balance = balance - $2
		WHERE account_id = $1::uuid AND balance - $2 >= 0`, accountID.String(), amount)
	if err != nil {
		return false, fmt.Errorf("debit account %s: %w", accountID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// appendEntry writes one row of the journal. It never updates one. ownerKind is not a column —
// the row's account says which kind it belongs to — so it is passed in to label the entry the
// response carries.
func appendEntry(ctx context.Context, tx pgx.Tx, txnID, accountID uuid.UUID, ownerKind string, delta int64, reason, ref, currency string) (ledger.Entry, error) {
	var id, txn, account string
	err := tx.QueryRow(ctx, `
		INSERT INTO ledger_entry (id, txn_id, account_id, delta, reason, ref)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)
		RETURNING id::text, txn_id::text, account_id::text`,
		uuid.New().String(), txnID.String(), accountID.String(), delta, reason, ref).Scan(&id, &txn, &account)
	if err != nil {
		return ledger.Entry{}, fmt.Errorf("append entry: %w", err)
	}
	entryID, err := uuid.Parse(id)
	if err != nil {
		return ledger.Entry{}, fmt.Errorf("parse entry id %q: %w", id, err)
	}
	parsedTxn, err := uuid.Parse(txn)
	if err != nil {
		return ledger.Entry{}, fmt.Errorf("parse txn id %q: %w", txn, err)
	}
	parsedAccount, err := uuid.Parse(account)
	if err != nil {
		return ledger.Entry{}, fmt.Errorf("parse account id %q: %w", account, err)
	}
	return ledger.Entry{
		ID: entryID, TxnID: parsedTxn, AccountID: parsedAccount, OwnerKind: ownerKind,
		Currency: currency, Delta: delta, Reason: reason, Ref: ref,
	}, nil
}

// ceilingDescription names a ceiling for an error message an operator can act on: which promise was
// broken is the difference between raising a class's ceiling and raising the platform's.
func ceilingDescription(c rules.Ceiling) string {
	if c.Faucet == "*" {
		return "the platform's wildcard ceiling, which applies to every payout"
	}
	return c.Faucet + "'s own ceiling"
}

// budgetUsed sums what faucet has already paid player in currency inside window. It reads the
// rows the grants themselves wrote, so the window is a real rolling one and not a counter a
// boundary can reset. The rows are read from the copy partitioned by player (migration 00018),
// which ledger_budget's trigger fills inside the writer's own transaction, so a row recordBudget
// has just written is already counted.
func budgetUsed(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, faucet, currency string, window time.Duration, wildcard bool) (int64, error) {
	const byFaucet = `
		SELECT COALESCE(SUM(amount), 0)::bigint
		FROM ledger_budget_by_player
		WHERE player_id = $1::uuid AND faucet = $2 AND currency = $3
		  AND granted_at > now() - ($4::bigint * interval '1 second')`
	const anyFaucet = `
		SELECT COALESCE(SUM(amount), 0)::bigint
		FROM ledger_budget_by_player
		WHERE player_id = $1::uuid AND currency = $2
		  AND granted_at > now() - ($3::bigint * interval '1 second')`

	var used int64
	var err error
	// Two statements rather than one with an OR: the wildcard sums every class, a class's own
	// ceiling sums one, and an `OR` keeps either from using the index once Postgres picks a generic
	// plan. The wildcard is the player's allowance in that currency whatever class paid it — summing
	// per class would let every new class in a release raise the effective cap.
	if wildcard {
		err = tx.QueryRow(ctx, anyFaucet, playerID.String(), currency, int64(window.Seconds())).Scan(&used)
	} else {
		err = tx.QueryRow(ctx, byFaucet, playerID.String(), faucet, currency, int64(window.Seconds())).Scan(&used)
	}
	if err != nil {
		return 0, fmt.Errorf("read budget: %w", err)
	}
	return used, nil
}

// recordBudget notes one payout against the faucet's window for this player.
func recordBudget(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, currency, faucet string, amount int64) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_budget (id, player_id, currency, faucet, amount)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5)`,
		uuid.New().String(), playerID.String(), currency, faucet, amount); err != nil {
		return fmt.Errorf("record budget: %w", err)
	}
	return nil
}
