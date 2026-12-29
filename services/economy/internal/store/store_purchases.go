// Store purchases and web payments (design/47-purchases-and-payments.md): the transactions.
//
// A store transaction is recorded once, by (store, transaction_id), whoever submits it and however
// often: the player's client, the store's notification, or a processor's webhook. The row is the
// lock, so two submissions of one transaction serialise on it and the second is a replay. The grant
// goes through the same payout as every other grant, under an idempotency key derived from the
// transaction id, so the ledger sees one keyed operation whatever happens above it.
//
// A refund or a revocation is a compensating entry: what the purchase granted moves back from the
// player to the faucet it came from, as far as the player still has it. No balance goes below zero
// (debitBalance's guard is the same one a spend has). What could not be taken back is handled by the
// purchase's refund policy (rules.RefundClawback, RefundFlag, RefundDebt) and recorded on the row.

package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/payments"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// The ops and reasons store purchases write under.
const (
	OpStorePurchase = "store_purchase"
	OpStoreRegrant  = "store_regrant"

	reasonStorePurchase = "store_purchase"
	reasonStoreRefund   = "store_refund"
	reasonStoreDebt     = "store_debt"
)

// The purchase states.
const (
	PurchaseGranted  = "granted"
	PurchaseHeld     = "held"
	PurchaseRefunded = "refunded"
	PurchaseRevoked  = "revoked"
)

// The event kinds of store_purchase_event.
const (
	EventGranted        = "granted"
	EventHeld           = "held"
	EventRefund         = "refund"
	EventRevoke         = "revoke"
	EventRefundReversed = "refund_reversed"
	EventStaffRefund    = "staff_refund"
	EventStaffRegrant   = "staff_regrant"
	EventPartialRefund  = "partial_refund"
	EventDebtCollected  = "debt_collected"
)

var (
	// ErrPurchaseOwnedByOther is a transaction another player already recorded, or one whose
	// account token names another player.
	ErrPurchaseOwnedByOther = errors.New("purchase owned by another player")
	// ErrPurchaseNotFound is a purchase id, transaction or checkout this service does not hold.
	ErrPurchaseNotFound = errors.New("purchase not found")
	// ErrUnknownStoreProduct is a product economy.store_products does not map.
	ErrUnknownStoreProduct = errors.New("unknown store product")
)

// CurrencyAmount is an amount of one currency.
type CurrencyAmount struct {
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
}

// ItemAmount is a quantity of one item; UniqueRef names a copy of an instanced item.
type ItemAmount struct {
	Item      string `json:"item"`
	Qty       int64  `json:"qty"`
	UniqueRef string `json:"unique_ref,omitempty"`
}

// PurchaseGrant is what a purchase paid.
type PurchaseGrant struct {
	Currencies []CurrencyAmount `json:"currencies"`
	Items      []ItemAmount     `json:"items"`
}

// PurchaseReversal is what a refund or revocation took back, and what it could not.
type PurchaseReversal struct {
	Policy     string           `json:"policy"`
	Taken      []CurrencyAmount `json:"taken"`
	Shortfall  []CurrencyAmount `json:"shortfall"`
	ItemsTaken []ItemAmount     `json:"items_taken"`
	ItemsShort []ItemAmount     `json:"items_short"`
	Debt       []CurrencyAmount `json:"debt"`
	At         time.Time        `json:"at"`
}

// StorePurchase is one row of store_purchase.
type StorePurchase struct {
	ID             uuid.UUID
	PlayerID       uuid.UUID
	Store          string
	TransactionID  string
	OriginalID     string
	ProductID      string
	StoreProductID string
	Quantity       int64
	State          string
	HeldReason     string
	Environment    string
	PriceMicros    int64
	PriceCurrency  string
	Value          int64
	RefundPolicy   string
	Review         bool
	Granted        PurchaseGrant
	Reversal       *PurchaseReversal
	PurchasedAt    time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// PurchaseEvent is one row of store_purchase_event.
type PurchaseEvent struct {
	ID        uuid.UUID
	Kind      string
	Actor     string
	Reason    string
	Detail    json.RawMessage
	CreatedAt time.Time
}

// StorePurchaseRequest records and grants one verified transaction.
type StorePurchaseRequest struct {
	PlayerID uuid.UUID
	Txn      payments.Transaction
	Product  rules.StoreProduct
	Policy   string
	// CheckoutID is the web checkout the purchase completes; uuid.Nil() for a store purchase.
	CheckoutID uuid.UUID
	// Actor says who submitted it: "player" for the client, "store" or "processor" for a
	// notification.
	Actor string
}

// StorePurchaseResult is what recording a purchase answers.
type StorePurchaseResult struct {
	Purchase StorePurchase
	Replayed bool
	Balances []ledger.Balance
	Items    []ledger.ItemMove
}

// StoreGrantKey is the idempotency key a transaction's grant is made under: the store and a hash of
// its transaction id, which keeps any id (a Play purchase token is longer than a key may be) inside
// the key alphabet and length.
func StoreGrantKey(store, transactionID string) string {
	sum := sha256.Sum256([]byte(store + "\x00" + transactionID))
	return "store:" + store + ":" + hex.EncodeToString(sum[:16])
}

const purchaseColumns = `id::text, player_id::text, store, transaction_id, original_id, product_id, store_product_id,
	quantity, state, held_reason, environment, price_micros, price_currency, value, refund_policy, review,
	granted, reversal, purchased_at, created_at, updated_at`

func scanPurchase(row pgx.Row) (StorePurchase, error) {
	var p StorePurchase
	var id, player string
	var granted, reversal []byte
	if err := row.Scan(&id, &player, &p.Store, &p.TransactionID, &p.OriginalID, &p.ProductID, &p.StoreProductID,
		&p.Quantity, &p.State, &p.HeldReason, &p.Environment, &p.PriceMicros, &p.PriceCurrency, &p.Value, &p.RefundPolicy,
		&p.Review, &granted, &reversal, &p.PurchasedAt, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return StorePurchase{}, err
	}
	var err error
	if p.ID, err = uuid.Parse(id); err != nil {
		return StorePurchase{}, fmt.Errorf("parse purchase id %q: %w", id, err)
	}
	if p.PlayerID, err = uuid.Parse(player); err != nil {
		return StorePurchase{}, fmt.Errorf("parse player id %q: %w", player, err)
	}
	if len(granted) > 0 {
		if err := json.Unmarshal(granted, &p.Granted); err != nil {
			return StorePurchase{}, fmt.Errorf("decode granted: %w", err)
		}
	}
	if len(reversal) > 0 && string(reversal) != "null" {
		p.Reversal = &PurchaseReversal{}
		if err := json.Unmarshal(reversal, p.Reversal); err != nil {
			return StorePurchase{}, fmt.Errorf("decode reversal: %w", err)
		}
	}
	return p, nil
}

// RecordStorePurchase records one verified transaction against a player and grants the product.
//
// The order inside the transaction:
//
//  1. insert the purchase row, or find and lock the one already there; a row of another player is
//     ErrPurchaseOwnedByOther, and a row of this player is a replay that grants nothing;
//  2. claim the grant's idempotency key;
//  3. the minors' purchase cap, under a per-player lock: over it, the purchase is held (recorded,
//     nothing granted, marked for staff) and the answer is ErrMinorSpendLimit with the result;
//  4. the payout, inside a savepoint: a refusal the configuration causes (a ceiling, a copy limit,
//     a stack limit, an item no longer in the catalogue) holds the purchase rather than losing a
//     payment the store has already taken;
//  5. any debt a refund left in a currency the purchase pays is collected from the new credit;
//  6. the row becomes granted, the event is written, and a web checkout is marked completed.
func (l *Ledger) RecordStorePurchase(ctx context.Context, req StorePurchaseRequest) (StorePurchaseResult, error) {
	t := req.Txn
	if req.PlayerID == uuid.Nil() || t.Store == "" || t.TransactionID == "" || req.Product.ID == "" {
		return StorePurchaseResult{}, fmt.Errorf("%w: a player, a store, a transaction id and a product are required", ledger.ErrInvalidRequest)
	}
	qty := max(t.Quantity, 1)
	if !validPolicy(req.Policy) {
		req.Policy = rules.RefundFlag
	}
	value := req.Product.Value * qty

	capped := false
	if l.minorCaps.purchaseActive(value) {
		var err error
		if capped, err = l.minorCaps.capped(ctx, req.PlayerID); err != nil {
			return StorePurchaseResult{}, err
		}
	}

	set := l.cur()
	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return StorePurchaseResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	purchasedAt := t.PurchasedAt
	if purchasedAt.IsZero() {
		purchasedAt = l.now()
	}
	env := t.Environment
	if env == "" {
		env = payments.EnvProduction
	}
	var newID string
	err = tx.QueryRow(ctx, `
		INSERT INTO store_purchase (id, player_id, store, transaction_id, original_id, product_id, store_product_id,
			quantity, state, environment, price_micros, price_currency, value, refund_policy, release, purchased_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, 'held', $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (store, transaction_id) DO NOTHING
		RETURNING id::text`,
		uuid.New().String(), req.PlayerID.String(), t.Store, t.TransactionID, t.OriginalID, req.Product.ID, t.StoreProductID,
		qty, env, t.PriceMicros, t.PriceCurrency, value, req.Policy, set.Release(), purchasedAt).Scan(&newID)
	if errors.Is(err, pgx.ErrNoRows) {
		existing, err := scanPurchase(tx.QueryRow(ctx, `SELECT `+purchaseColumns+` FROM store_purchase
			WHERE store = $1 AND transaction_id = $2 FOR UPDATE`, t.Store, t.TransactionID))
		if err != nil {
			return StorePurchaseResult{}, fmt.Errorf("read the recorded purchase: %w", err)
		}
		if existing.PlayerID != req.PlayerID {
			return StorePurchaseResult{}, fmt.Errorf("%w: %s transaction %s", ErrPurchaseOwnedByOther, t.Store, t.TransactionID)
		}
		if err := tx.Commit(ctx); err != nil {
			return StorePurchaseResult{}, fmt.Errorf("commit: %w", err)
		}
		return StorePurchaseResult{Purchase: existing, Replayed: true}, nil
	}
	if err != nil {
		return StorePurchaseResult{}, fmt.Errorf("record the purchase: %w", err)
	}
	purchaseID, err := uuid.Parse(newID)
	if err != nil {
		return StorePurchaseResult{}, fmt.Errorf("parse purchase id: %w", err)
	}
	key := StoreGrantKey(t.Store, t.TransactionID)
	if _, _, err := claimKey(ctx, tx, req.PlayerID, key, OpStorePurchase); err != nil {
		return StorePurchaseResult{}, err
	}

	actor := req.Actor
	if actor == "" {
		actor = "player"
	}
	held := func(reason string, cause error) (StorePurchaseResult, error) {
		if _, err := tx.Exec(ctx, `UPDATE store_purchase SET held_reason = $2, review = true, updated_at = now() WHERE id = $1::uuid`,
			purchaseID.String(), reason); err != nil {
			return StorePurchaseResult{}, fmt.Errorf("hold the purchase: %w", err)
		}
		if err := appendPurchaseEvent(ctx, tx, purchaseID, EventHeld, actor, "", map[string]any{"held_reason": reason, "detail": errText(cause)}); err != nil {
			return StorePurchaseResult{}, err
		}
		if err := completeCheckout(ctx, tx, req.CheckoutID, purchaseID); err != nil {
			return StorePurchaseResult{}, err
		}
		p, err := purchaseByID(ctx, tx, purchaseID)
		if err != nil {
			return StorePurchaseResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return StorePurchaseResult{}, fmt.Errorf("commit: %w", err)
		}
		return StorePurchaseResult{Purchase: p}, nil
	}

	if capped {
		over, err := l.minorCaps.purchaseOverCap(ctx, tx, req.PlayerID, purchaseID, value)
		if err != nil {
			return StorePurchaseResult{}, err
		}
		if over != nil {
			res, err := held("minor_spend_limit", over)
			if err != nil {
				return StorePurchaseResult{}, err
			}
			return res, over
		}
	}

	granted, res, refusal, err := l.grantProduct(ctx, tx, set, req.PlayerID, key, OpStorePurchase, purchaseID, req.Product, qty)
	if err != nil {
		return StorePurchaseResult{}, err
	}
	if refusal != "" {
		return held(refusal, errors.New(refusal))
	}
	if err := setGranted(ctx, tx, purchaseID, granted); err != nil {
		return StorePurchaseResult{}, err
	}
	if err := appendPurchaseEvent(ctx, tx, purchaseID, EventGranted, actor, "", map[string]any{"environment": env}); err != nil {
		return StorePurchaseResult{}, err
	}
	if err := completeCheckout(ctx, tx, req.CheckoutID, purchaseID); err != nil {
		return StorePurchaseResult{}, err
	}
	p, err := purchaseByID(ctx, tx, purchaseID)
	if err != nil {
		return StorePurchaseResult{}, err
	}
	out := StorePurchaseResult{Purchase: p, Balances: res.Balances, Items: res.Items}
	if err := storeResult(ctx, tx, req.PlayerID, key, out.Purchase.ID.String()); err != nil {
		return StorePurchaseResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return StorePurchaseResult{}, fmt.Errorf("commit: %w", err)
	}
	for range res.Entries {
		l.rec.EntryAppended(OpStorePurchase)
	}
	return out, nil
}

// grantProduct pays qty of a product inside a savepoint and collects any debt from it. refusal is
// the code of a payout the configuration refused ("" when it paid); err is anything else.
func (l *Ledger) grantProduct(ctx context.Context, tx pgx.Tx, set *rules.Set, playerID uuid.UUID, key, op string,
	purchaseID uuid.UUID, product rules.StoreProduct, qty int64) (PurchaseGrant, ledger.Result, string, error) {
	class := rules.RewardClass{Name: "store." + product.ID, Grants: scaleGrants(product.Grants, qty)}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return PurchaseGrant{}, ledger.Result{}, "", fmt.Errorf("savepoint: %w", err)
	}
	res, err := l.payout(ctx, sp, set, ledger.GrantRequest{
		PlayerID: playerID, Key: key, Op: op, Reason: reasonStorePurchase, Ref: product.ID, Class: class.Name,
	}, class)
	if err != nil {
		_ = sp.Rollback(ctx)
		if code := payoutRefusal(err); code != "" {
			return PurchaseGrant{}, ledger.Result{}, code, nil
		}
		return PurchaseGrant{}, ledger.Result{}, "", err
	}
	if err := sp.Commit(ctx); err != nil {
		return PurchaseGrant{}, ledger.Result{}, "", fmt.Errorf("release savepoint: %w", err)
	}

	var g PurchaseGrant
	for _, gr := range class.Grants {
		if gr.IsCurrency() {
			g.Currencies = append(g.Currencies, CurrencyAmount{Currency: gr.Currency, Amount: gr.Amount})
		}
	}
	for _, m := range res.Items {
		g.Items = append(g.Items, ItemAmount{Item: m.Item, Qty: m.Qty})
	}
	for _, inst := range res.Instances {
		g.Items = append(g.Items, ItemAmount{Item: inst.Item, Qty: 1, UniqueRef: inst.UniqueRef})
	}
	if err := l.collectDebt(ctx, tx, playerID, purchaseID, g.Currencies); err != nil {
		return PurchaseGrant{}, ledger.Result{}, "", err
	}
	return g, res, "", nil
}

// payoutRefusal names a payout refusal that holds a purchase rather than failing it.
func payoutRefusal(err error) string {
	switch {
	case errors.Is(err, ledger.ErrBudgetExceeded):
		return "budget_exceeded"
	case errors.Is(err, ledger.ErrInstanceLimit):
		return "instance_limit"
	case errors.Is(err, ledger.ErrStackOverflow):
		return "stack_overflow"
	case errors.Is(err, ledger.ErrUnknownItem), errors.Is(err, ledger.ErrUnknownCurrency):
		return "unknown_item"
	}
	return ""
}

func validPolicy(p string) bool {
	return p == rules.RefundClawback || p == rules.RefundFlag || p == rules.RefundDebt
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// collectDebt takes what a refund left owing from a credit just made in the same currencies. The
// credit is in this transaction and its balance rows are already locked, so the debit cannot fail.
func (l *Ledger) collectDebt(ctx context.Context, tx pgx.Tx, playerID, purchaseID uuid.UUID, credited []CurrencyAmount) error {
	var collected []CurrencyAmount
	for _, c := range credited {
		var owed int64
		err := tx.QueryRow(ctx, `SELECT amount FROM store_debt WHERE player_id = $1::uuid AND currency = $2 FOR UPDATE`,
			playerID.String(), c.Currency).Scan(&owed)
		if errors.Is(err, pgx.ErrNoRows) || owed == 0 {
			continue
		}
		if err != nil {
			return fmt.Errorf("read debt: %w", err)
		}
		take := min(owed, c.Amount)
		taken, err := takeBack(ctx, tx, playerID, c.Currency, take, reasonStoreDebt, purchaseID.String())
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE store_debt SET amount = amount - $3, updated_at = now() WHERE player_id = $1::uuid AND currency = $2`,
			playerID.String(), c.Currency, taken); err != nil {
			return fmt.Errorf("reduce debt: %w", err)
		}
		collected = append(collected, CurrencyAmount{Currency: c.Currency, Amount: taken})
	}
	if len(collected) > 0 {
		return appendPurchaseEvent(ctx, tx, purchaseID, EventDebtCollected, "system", "", map[string]any{"collected": collected})
	}
	return nil
}

// takeBack moves up to amount of currency from the player's account to the faucet, as far as the
// balance allows, and answers what it moved. The two balance rows are locked in id order.
func takeBack(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, currency string, amount int64, reason, ref string) (int64, error) {
	if amount <= 0 {
		return 0, nil
	}
	player, err := ensureAccount(ctx, tx, ledger.OwnerPlayer, playerID, currency)
	if err != nil {
		return 0, err
	}
	faucet, err := ensureAccount(ctx, tx, ledger.OwnerFaucet, faucetOwner, currency)
	if err != nil {
		return 0, err
	}
	for _, id := range []uuid.UUID{player, faucet} {
		if err := ensureBalance(ctx, tx, id); err != nil {
			return 0, err
		}
	}
	balances, err := lockBalances(ctx, tx, []uuid.UUID{player, faucet})
	if err != nil {
		return 0, err
	}
	take := min(amount, max(balances[player], 0))
	if take == 0 {
		return 0, nil
	}
	moved, err := debitBalance(ctx, tx, player, take)
	if err != nil {
		return 0, err
	}
	if !moved {
		return 0, fmt.Errorf("take back %s: the balance moved under the lock", currency)
	}
	if err := addToBalance(ctx, tx, faucet, take); err != nil {
		return 0, err
	}
	txnID := uuid.New()
	if _, err := appendEntry(ctx, tx, txnID, player, ledger.OwnerPlayer, -take, reason, ref, currency); err != nil {
		return 0, err
	}
	if _, err := appendEntry(ctx, tx, txnID, faucet, ledger.OwnerFaucet, take, reason, ref, currency); err != nil {
		return 0, err
	}
	return take, nil
}

func setGranted(ctx context.Context, tx pgx.Tx, id uuid.UUID, g PurchaseGrant) error {
	raw, err := json.Marshal(g)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE store_purchase SET state = 'granted', held_reason = '', granted = $2::jsonb,
		reversal = NULL, updated_at = now() WHERE id = $1::uuid`, id.String(), string(raw)); err != nil {
		return fmt.Errorf("mark the purchase granted: %w", err)
	}
	return nil
}

func appendPurchaseEvent(ctx context.Context, tx pgx.Tx, purchaseID uuid.UUID, kind, actor, reason string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO store_purchase_event (id, purchase_id, kind, actor, reason, detail)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6::jsonb)`,
		uuid.New().String(), purchaseID.String(), kind, actor, reason, string(raw)); err != nil {
		return fmt.Errorf("record the purchase event: %w", err)
	}
	return nil
}

func completeCheckout(ctx context.Context, tx pgx.Tx, checkoutID, purchaseID uuid.UUID) error {
	if checkoutID == uuid.Nil() {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_checkout SET state = 'completed', purchase_id = $2::uuid, completed_at = now()
		WHERE id = $1::uuid AND state <> 'completed'`, checkoutID.String(), purchaseID.String()); err != nil {
		return fmt.Errorf("complete the checkout: %w", err)
	}
	return nil
}

func purchaseByID(ctx context.Context, q rowQuerier, id uuid.UUID) (StorePurchase, error) {
	p, err := scanPurchase(q.QueryRow(ctx, `SELECT `+purchaseColumns+` FROM store_purchase WHERE id = $1::uuid`, id.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return StorePurchase{}, fmt.Errorf("%w: %s", ErrPurchaseNotFound, id)
	}
	return p, err
}

// ReverseRequest reverses one purchase's grant.
type ReverseRequest struct {
	PurchaseID uuid.UUID
	// Kind is EventRefund, EventRevoke or EventStaffRefund.
	Kind   string
	Actor  string
	Reason string
	Detail map[string]any
}

// ReverseStorePurchase takes back what a purchase granted, by its refund policy. changed is false
// when the purchase was not granted (already reversed), in which case nothing is written. A held
// purchase granted nothing, so reversing it only changes its state.
func (l *Ledger) ReverseStorePurchase(ctx context.Context, req ReverseRequest) (StorePurchase, bool, error) {
	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return StorePurchase{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanPurchase(tx.QueryRow(ctx, `SELECT `+purchaseColumns+` FROM store_purchase WHERE id = $1::uuid FOR UPDATE`, req.PurchaseID.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return StorePurchase{}, false, fmt.Errorf("%w: %s", ErrPurchaseNotFound, req.PurchaseID)
	}
	if err != nil {
		return StorePurchase{}, false, err
	}
	state := PurchaseRevoked
	if req.Kind == EventRefund {
		state = PurchaseRefunded
	}
	switch p.State {
	case PurchaseRefunded, PurchaseRevoked:
		return p, false, nil
	case PurchaseHeld:
		if _, err := tx.Exec(ctx, `UPDATE store_purchase SET state = $2, updated_at = now() WHERE id = $1::uuid`, p.ID.String(), state); err != nil {
			return StorePurchase{}, false, fmt.Errorf("reverse a held purchase: %w", err)
		}
		if err := appendPurchaseEvent(ctx, tx, p.ID, req.Kind, req.Actor, req.Reason, req.Detail); err != nil {
			return StorePurchase{}, false, err
		}
		out, err := purchaseByID(ctx, tx, p.ID)
		if err != nil {
			return StorePurchase{}, false, err
		}
		return out, true, tx.Commit(ctx)
	}

	set := l.cur()
	rev := PurchaseReversal{Policy: p.RefundPolicy, At: l.now().UTC(),
		Taken: []CurrencyAmount{}, Shortfall: []CurrencyAmount{}, Debt: []CurrencyAmount{}, ItemsTaken: []ItemAmount{}, ItemsShort: []ItemAmount{}}
	currencies := append([]CurrencyAmount(nil), p.Granted.Currencies...)
	sort.Slice(currencies, func(i, j int) bool { return currencies[i].Currency < currencies[j].Currency })
	for _, c := range currencies {
		taken, err := takeBack(ctx, tx, p.PlayerID, c.Currency, c.Amount, reasonStoreRefund, p.ID.String())
		if err != nil {
			return StorePurchase{}, false, err
		}
		if taken > 0 {
			rev.Taken = append(rev.Taken, CurrencyAmount{Currency: c.Currency, Amount: taken})
		}
		if short := c.Amount - taken; short > 0 {
			rev.Shortfall = append(rev.Shortfall, CurrencyAmount{Currency: c.Currency, Amount: short})
		}
	}
	for _, it := range p.Granted.Items {
		if it.UniqueRef != "" || set.Instances().Instanced(it.Item) {
			// A copy of an instanced item may have been upgraded or dismantled since; taking one back
			// is a decision about a particular copy, and that is staff's.
			rev.ItemsShort = append(rev.ItemsShort, it)
			continue
		}
		held, err := heldQty(ctx, tx, p.PlayerID, it.Item)
		if err != nil {
			return StorePurchase{}, false, err
		}
		take := min(held, it.Qty)
		if take > 0 {
			if _, err := consumeItem(ctx, tx, p.PlayerID, it.Item, take, reasonStoreRefund, p.ID.String()); err != nil {
				return StorePurchase{}, false, err
			}
			rev.ItemsTaken = append(rev.ItemsTaken, ItemAmount{Item: it.Item, Qty: take})
		}
		if short := it.Qty - take; short > 0 {
			rev.ItemsShort = append(rev.ItemsShort, ItemAmount{Item: it.Item, Qty: short})
		}
	}
	review := false
	switch p.RefundPolicy {
	case rules.RefundDebt:
		for _, s := range rev.Shortfall {
			if _, err := tx.Exec(ctx, `
				INSERT INTO store_debt (player_id, currency, amount) VALUES ($1::uuid, $2, $3)
				ON CONFLICT (player_id, currency) DO UPDATE SET amount = store_debt.amount + excluded.amount, updated_at = now()`,
				p.PlayerID.String(), s.Currency, s.Amount); err != nil {
				return StorePurchase{}, false, fmt.Errorf("record debt: %w", err)
			}
			rev.Debt = append(rev.Debt, s)
		}
		review = len(rev.ItemsShort) > 0
	case rules.RefundClawback:
		review = false
	default:
		review = len(rev.Shortfall) > 0 || len(rev.ItemsShort) > 0
	}
	raw, err := json.Marshal(rev)
	if err != nil {
		return StorePurchase{}, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE store_purchase SET state = $2, reversal = $3::jsonb, review = $4, updated_at = now() WHERE id = $1::uuid`,
		p.ID.String(), state, string(raw), review); err != nil {
		return StorePurchase{}, false, fmt.Errorf("mark the purchase reversed: %w", err)
	}
	detail := map[string]any{}
	for k, v := range req.Detail {
		detail[k] = v
	}
	detail["policy"] = p.RefundPolicy
	if err := appendPurchaseEvent(ctx, tx, p.ID, req.Kind, req.Actor, req.Reason, detail); err != nil {
		return StorePurchase{}, false, err
	}
	out, err := purchaseByID(ctx, tx, p.ID)
	if err != nil {
		return StorePurchase{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return StorePurchase{}, false, fmt.Errorf("commit: %w", err)
	}
	return out, true, nil
}

// RegrantStorePurchase grants a held, refunded or revoked purchase again, at the product's grants as
// configured now. changed is false when it is already granted. A refusal of the payout is returned
// as the payout's error and writes nothing.
func (l *Ledger) RegrantStorePurchase(ctx context.Context, purchaseID uuid.UUID, kind, actor, reason string) (StorePurchase, bool, error) {
	set := l.cur()
	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return StorePurchase{}, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanPurchase(tx.QueryRow(ctx, `SELECT `+purchaseColumns+` FROM store_purchase WHERE id = $1::uuid FOR UPDATE`, purchaseID.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return StorePurchase{}, false, fmt.Errorf("%w: %s", ErrPurchaseNotFound, purchaseID)
	}
	if err != nil {
		return StorePurchase{}, false, err
	}
	if p.State == PurchaseGranted {
		return p, false, nil
	}
	product, ok := set.StoreProducts().Product(p.ProductID)
	if !ok {
		return StorePurchase{}, false, fmt.Errorf("%w: %q is no longer in %s", ErrUnknownStoreProduct, p.ProductID, rules.NamespaceStoreProducts)
	}
	var n int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM store_purchase_event WHERE purchase_id = $1::uuid`, p.ID.String()).Scan(&n); err != nil {
		return StorePurchase{}, false, fmt.Errorf("count events: %w", err)
	}
	key := fmt.Sprintf("store-regrant:%s:%d", p.ID, n)
	if _, _, err := claimKey(ctx, tx, p.PlayerID, key, OpStoreRegrant); err != nil {
		return StorePurchase{}, false, err
	}
	class := rules.RewardClass{Name: "store." + product.ID, Grants: scaleGrants(product.Grants, p.Quantity)}
	res, err := l.payout(ctx, tx, set, ledger.GrantRequest{
		PlayerID: p.PlayerID, Key: key, Op: OpStoreRegrant, Reason: reasonStorePurchase, Ref: product.ID, Class: class.Name,
	}, class)
	if err != nil {
		return StorePurchase{}, false, err
	}
	var g PurchaseGrant
	for _, gr := range class.Grants {
		if gr.IsCurrency() {
			g.Currencies = append(g.Currencies, CurrencyAmount{Currency: gr.Currency, Amount: gr.Amount})
		}
	}
	for _, m := range res.Items {
		g.Items = append(g.Items, ItemAmount{Item: m.Item, Qty: m.Qty})
	}
	for _, inst := range res.Instances {
		g.Items = append(g.Items, ItemAmount{Item: inst.Item, Qty: 1, UniqueRef: inst.UniqueRef})
	}
	if err := l.collectDebt(ctx, tx, p.PlayerID, p.ID, g.Currencies); err != nil {
		return StorePurchase{}, false, err
	}
	if err := setGranted(ctx, tx, p.ID, g); err != nil {
		return StorePurchase{}, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE store_purchase SET review = false WHERE id = $1::uuid`, p.ID.String()); err != nil {
		return StorePurchase{}, false, err
	}
	if err := appendPurchaseEvent(ctx, tx, p.ID, kind, actor, reason, map[string]any{"previous_state": p.State}); err != nil {
		return StorePurchase{}, false, err
	}
	if err := storeResult(ctx, tx, p.PlayerID, key, p.ID.String()); err != nil {
		return StorePurchase{}, false, err
	}
	out, err := purchaseByID(ctx, tx, p.ID)
	if err != nil {
		return StorePurchase{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return StorePurchase{}, false, fmt.Errorf("commit: %w", err)
	}
	for range res.Entries {
		l.rec.EntryAppended(OpStoreRegrant)
	}
	return out, true, nil
}

// FlagStorePurchase marks a purchase for staff review with an event (a partial refund).
func (l *Ledger) FlagStorePurchase(ctx context.Context, purchaseID uuid.UUID, kind, actor string, detail map[string]any) error {
	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE store_purchase SET review = true, updated_at = now() WHERE id = $1::uuid`, purchaseID.String())
	if err != nil {
		return fmt.Errorf("flag the purchase: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", ErrPurchaseNotFound, purchaseID)
	}
	if err := appendPurchaseEvent(ctx, tx, purchaseID, kind, actor, "", detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// FindStorePurchase finds a purchase by its transaction id, or else the most recent one under the
// original id (a Play purchase token, an App Store original transaction, a checkout session).
func (l *Ledger) FindStorePurchase(ctx context.Context, store, transactionID, originalID string) (StorePurchase, error) {
	if transactionID != "" {
		p, err := scanPurchase(l.db.Pool.QueryRow(ctx, `SELECT `+purchaseColumns+` FROM store_purchase WHERE store = $1 AND transaction_id = $2`,
			store, transactionID))
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return StorePurchase{}, err
		}
	}
	if originalID != "" {
		p, err := scanPurchase(l.db.Pool.QueryRow(ctx, `SELECT `+purchaseColumns+` FROM store_purchase WHERE store = $1 AND original_id = $2
			ORDER BY (state = 'granted') DESC, created_at DESC LIMIT 1`, store, originalID))
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return StorePurchase{}, err
		}
	}
	return StorePurchase{}, fmt.Errorf("%w: %s %s", ErrPurchaseNotFound, store, firstNonEmpty(transactionID, originalID))
}

// StorePurchase reads one purchase.
func (l *Ledger) StorePurchase(ctx context.Context, id uuid.UUID) (StorePurchase, error) {
	return purchaseByID(ctx, l.db.Pool, id)
}

// StorePurchases lists a player's purchases, newest first.
func (l *Ledger) StorePurchases(ctx context.Context, playerID uuid.UUID, limit int) ([]StorePurchase, error) {
	rows, err := l.db.Pool.Query(ctx, `SELECT `+purchaseColumns+` FROM store_purchase WHERE player_id = $1::uuid
		ORDER BY created_at DESC, id LIMIT $2`, playerID.String(), limit)
	if err != nil {
		return nil, fmt.Errorf("read purchases: %w", err)
	}
	defer rows.Close()
	out := []StorePurchase{}
	for rows.Next() {
		p, err := scanPurchase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// StorePurchaseEvents reads the events of the given purchases, oldest first, by purchase.
func (l *Ledger) StorePurchaseEvents(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]PurchaseEvent, error) {
	out := map[uuid.UUID][]PurchaseEvent{}
	if len(ids) == 0 {
		return out, nil
	}
	list := make([]string, 0, len(ids))
	for _, id := range ids {
		list = append(list, id.String())
	}
	rows, err := l.db.Pool.Query(ctx, `SELECT id::text, purchase_id::text, kind, actor, reason, detail, created_at
		FROM store_purchase_event WHERE purchase_id IN (SELECT unnest($1::text[])::uuid) ORDER BY created_at, id`, list)
	if err != nil {
		return nil, fmt.Errorf("read purchase events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e PurchaseEvent
		var id, pid string
		var detail []byte
		if err := rows.Scan(&id, &pid, &e.Kind, &e.Actor, &e.Reason, &detail, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.ID, _ = uuid.Parse(id)
		e.Detail = json.RawMessage(detail)
		p, _ := uuid.Parse(pid)
		out[p] = append(out[p], e)
	}
	return out, rows.Err()
}

// StoreDebts lists what a player owes from refunds under the debt policy.
func (l *Ledger) StoreDebts(ctx context.Context, playerID uuid.UUID) ([]CurrencyAmount, error) {
	rows, err := l.db.Pool.Query(ctx, `SELECT currency, amount FROM store_debt WHERE player_id = $1::uuid AND amount > 0 ORDER BY currency`, playerID.String())
	if err != nil {
		return nil, fmt.Errorf("read debts: %w", err)
	}
	defer rows.Close()
	out := []CurrencyAmount{}
	for rows.Next() {
		var c CurrencyAmount
		if err := rows.Scan(&c.Currency, &c.Amount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PurchaseCapRemaining answers whether a purchase of value would pass the minors' purchase cap now,
// and how much of the cap is left (nil when the player is not capped). It writes nothing: the check
// at grant time is the one that binds.
func (l *Ledger) PurchaseCapRemaining(ctx context.Context, playerID uuid.UUID, value int64) (bool, *int64, error) {
	if !l.minorCaps.purchaseActive(value) {
		return true, nil, nil
	}
	capped, err := l.minorCaps.capped(ctx, playerID)
	if err != nil {
		return false, nil, err
	}
	if !capped {
		return true, nil, nil
	}
	spent, err := purchasedValue(ctx, l.db.Pool, playerID, uuid.Nil(), l.minorCaps.Window)
	if err != nil {
		return false, nil, err
	}
	left := max(l.minorCaps.PurchaseCap-spent, 0)
	return spent+value <= l.minorCaps.PurchaseCap, &left, nil
}

// Checkout is one row of payment_checkout.
type Checkout struct {
	ID          uuid.UUID
	PlayerID    uuid.UUID
	Driver      string
	ProductID   string
	ExternalID  string
	URL         string
	State       string
	PurchaseID  *uuid.UUID
	CreatedAt   time.Time
	CompletedAt *time.Time
}

// CreateCheckout records a checkout before the processor is asked for one, so the processor's
// completion event always finds it.
func (l *Ledger) CreateCheckout(ctx context.Context, playerID uuid.UUID, driver, productID string) (uuid.UUID, error) {
	id := uuid.New()
	if _, err := l.db.Pool.Exec(ctx, `INSERT INTO payment_checkout (id, player_id, driver, product_id, state) VALUES ($1::uuid, $2::uuid, $3, $4, 'open')`,
		id.String(), playerID.String(), driver, productID); err != nil {
		return uuid.Nil(), fmt.Errorf("record the checkout: %w", err)
	}
	return id, nil
}

// SetCheckoutSession stores the processor's id and url for a checkout.
func (l *Ledger) SetCheckoutSession(ctx context.Context, id uuid.UUID, externalID, url string) error {
	if _, err := l.db.Pool.Exec(ctx, `UPDATE payment_checkout SET external_id = $2, url = $3 WHERE id = $1::uuid`, id.String(), externalID, url); err != nil {
		return fmt.Errorf("store the checkout session: %w", err)
	}
	return nil
}

// CloseCheckout marks an open checkout expired.
func (l *Ledger) CloseCheckout(ctx context.Context, id uuid.UUID) error {
	if _, err := l.db.Pool.Exec(ctx, `UPDATE payment_checkout SET state = 'expired' WHERE id = $1::uuid AND state = 'open'`, id.String()); err != nil {
		return fmt.Errorf("close the checkout: %w", err)
	}
	return nil
}

// Checkout reads one checkout.
func (l *Ledger) Checkout(ctx context.Context, id uuid.UUID) (Checkout, error) {
	var c Checkout
	var cid, player string
	var purchase *string
	err := l.db.Pool.QueryRow(ctx, `SELECT id::text, player_id::text, driver, product_id, external_id, url, state, purchase_id::text, created_at, completed_at
		FROM payment_checkout WHERE id = $1::uuid`, id.String()).Scan(&cid, &player, &c.Driver, &c.ProductID, &c.ExternalID, &c.URL, &c.State, &purchase, &c.CreatedAt, &c.CompletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Checkout{}, fmt.Errorf("%w: checkout %s", ErrPurchaseNotFound, id)
	}
	if err != nil {
		return Checkout{}, fmt.Errorf("read the checkout: %w", err)
	}
	c.ID, _ = uuid.Parse(cid)
	c.PlayerID, _ = uuid.Parse(player)
	if purchase != nil {
		p, err := uuid.Parse(*purchase)
		if err == nil {
			c.PurchaseID = &p
		}
	}
	return c, nil
}

// NotificationSeen reports whether a store's or processor's notification was already processed.
func (l *Ledger) NotificationSeen(ctx context.Context, source, eventID string) (bool, error) {
	var one int
	err := l.db.Pool.QueryRow(ctx, `SELECT 1 FROM payment_notification WHERE source = $1 AND event_id = $2`, source, eventID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read notification: %w", err)
	}
	return true, nil
}

// RecordNotification records a processed notification. It is written after the notification was
// applied, so a failure part-way leaves it unrecorded and the sender's retry applies it; every
// action it takes is itself idempotent, so a redelivery that races the first is harmless.
func (l *Ledger) RecordNotification(ctx context.Context, source, eventID, kind, outcome string) error {
	if _, err := l.db.Pool.Exec(ctx, `INSERT INTO payment_notification (source, event_id, kind, outcome) VALUES ($1, $2, $3, $4)
		ON CONFLICT (source, event_id) DO NOTHING`, source, eventID, kind, outcome); err != nil {
		return fmt.Errorf("record notification: %w", err)
	}
	return nil
}

// StorePurchaseHook runs the before_purchase hooks for a store product a player is about to buy
// (design/44, design/47): allow or deny, never a change to what the product grants. The subject's
// offer is "store:<product id>" and its store the app store or driver. A deny is returned as the
// hook's refusal (hooks.ErrDenied, hooks.ErrUnavailable).
func (l *Ledger) StorePurchaseHook(ctx context.Context, playerID uuid.UUID, key, storeName string, product rules.StoreProduct) error {
	set := l.cur()
	out := l.hookCall(ctx, set, hooks.Call{Point: hooks.BeforePurchase, PlayerID: playerID, Key: key,
		Subject: hooks.Subject{Offer: rules.StoreHookPrefix + product.ID, Store: storeName, Quantity: 1, Grants: amountsOf(product.Grants)}})
	return out.Err()
}
