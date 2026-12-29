package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// earlyCharge is what claiming a row at now costs under the kind's early_claim: nothing when the
// row is due, the cost once when per is unset, and cost x ceil(remaining / per) otherwise.
func earlyCharge(ec *rules.EarlyClaim, availableAt, now time.Time) ([]entitlement.Cost, error) {
	remaining := availableAt.Sub(now)
	if remaining <= 0 {
		return []entitlement.Cost{}, nil
	}
	mult := int64(1)
	if ec.Per > 0 {
		mult = int64((remaining + ec.Per - 1) / ec.Per)
	}
	out := make([]entitlement.Cost, 0, len(ec.Cost))
	for _, c := range ec.Cost {
		if c.Amount > math.MaxInt64/mult {
			// A price no balance can reach. Insufficient funds is the honest answer.
			return nil, fmt.Errorf("%w: the price of %s exceeds any balance", ledger.ErrInsufficientFunds, c.Currency)
		}
		out = append(out, entitlement.Cost{Currency: c.Currency, Amount: c.Amount * mult})
	}
	return out, nil
}

// EarlyPrice answers what claiming a row now would cost, for a game to display.
func (e *Entitlements) EarlyPrice(ctx context.Context, id, playerID uuid.UUID) (entitlement.EarlyPrice, error) {
	if id == uuid.Nil() || playerID == uuid.Nil() {
		return entitlement.EarlyPrice{}, fmt.Errorf("%w: id and player_id are required", entitlement.ErrInvalidRequest)
	}
	row, err := scanEntitlement(e.db.Pool.QueryRow(ctx,
		`SELECT `+entitlementColumns+` FROM entitlement WHERE id = $1::uuid`, id.String()))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return entitlement.EarlyPrice{}, fmt.Errorf("%w: %s", entitlement.ErrNotFound, id)
	case err != nil:
		return entitlement.EarlyPrice{}, fmt.Errorf("read entitlement: %w", err)
	}
	if row.PlayerID != playerID {
		return entitlement.EarlyPrice{}, fmt.Errorf("%w: %s", entitlement.ErrNotFound, id)
	}
	if row.ClaimedAt != nil {
		return entitlement.EarlyPrice{}, fmt.Errorf("%w: %s", entitlement.ErrClaimed, id)
	}
	price, err := e.PriceOf(row)
	if err != nil {
		return entitlement.EarlyPrice{}, err
	}
	if price == nil {
		return entitlement.EarlyPrice{}, fmt.Errorf("%w: %q", entitlement.ErrEarlyNotOffered, row.Kind)
	}
	return *price, nil
}

// PriceOf is the price of claiming an already-read row now, computed from the rules in force and
// the store's clock, with no read of its own. It answers nil for a row whose kind offers no early
// claim, so a caller listing many rows can ask each without a query apiece. EarlyPrice is this
// plus the read and the ownership and claimed checks; the two cannot disagree on an amount.
func (e *Entitlements) PriceOf(row entitlement.Entitlement) (*entitlement.EarlyPrice, error) {
	kind, _ := e.ruleSet().EntitlementKind(row.Kind)
	if kind.EarlyClaim == nil {
		return nil, nil
	}
	cost, err := earlyCharge(kind.EarlyClaim, row.AvailableAt, e.now())
	if err != nil {
		return nil, err
	}
	return &entitlement.EarlyPrice{Cost: cost, AvailableAt: row.AvailableAt}, nil
}

// ClaimEarly claims a row, charging the kind's early_claim price first when the row is not yet
// due. The charge and the payout are one transaction recorded under the caller's key:
//
//  1. the key is claimed (a replay answers the stored result, charge and all);
//  2. the row is locked FOR UPDATE, so two claims of one row serialise;
//  3. a row not yet due is refused unless the kind offers an early claim, otherwise the wallet is
//     debited through the ledger's own spend;
//  4. the reward is paid under the same payout key a plain claim uses (entitlement:<id>), so an
//     early claim and a plain one racing for the row still pay once;
//  5. claimed_at is stamped, in the same transaction.
//
// Any refusal after step 3 (funds, a budget ceiling) rolls the charge back with everything else.
func (e *Entitlements) ClaimEarly(ctx context.Context, req entitlement.EarlyClaimRequest) (entitlement.EarlyClaimResult, error) {
	if req.ID == uuid.Nil() || req.PlayerID == uuid.Nil() {
		return entitlement.EarlyClaimResult{}, fmt.Errorf("%w: id and player_id are required", entitlement.ErrInvalidRequest)
	}
	if !ledger.ValidKey(req.Key) {
		return entitlement.EarlyClaimResult{}, fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", entitlement.ErrInvalidRequest, ledger.MaxKeyLength)
	}
	set := e.ruleSet()

	tx, err := e.db.Pool.Begin(ctx)
	if err != nil {
		return entitlement.EarlyClaimResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpEntitlementClaim)
	if err != nil {
		return entitlement.EarlyClaimResult{}, err
	}
	if replay {
		var res entitlement.EarlyClaimResult
		if err := unmarshalStored(stored, &res); err != nil {
			return entitlement.EarlyClaimResult{}, err
		}
		if res.EntitlementID != req.ID {
			return entitlement.EarlyClaimResult{}, fmt.Errorf("%w: %q already claimed %s", ledger.ErrIdempotencyReuse, req.Key, res.EntitlementID)
		}
		res.Replayed = true
		return res, nil
	}

	row, err := scanEntitlement(tx.QueryRow(ctx,
		`SELECT `+entitlementColumns+` FROM entitlement WHERE id = $1::uuid FOR UPDATE`, req.ID.String()))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return entitlement.EarlyClaimResult{}, fmt.Errorf("%w: %s", entitlement.ErrNotFound, req.ID)
	case err != nil:
		return entitlement.EarlyClaimResult{}, fmt.Errorf("read entitlement: %w", err)
	}
	if row.PlayerID != req.PlayerID {
		return entitlement.EarlyClaimResult{}, fmt.Errorf("%w: %s", entitlement.ErrNotFound, req.ID)
	}
	if row.ClaimedAt != nil {
		return entitlement.EarlyClaimResult{}, fmt.Errorf("%w: %s at %s", entitlement.ErrClaimed, req.ID,
			row.ClaimedAt.UTC().Format(time.RFC3339))
	}

	now := e.now().UTC()
	if row.Expired(now) {
		return entitlement.EarlyClaimResult{}, fmt.Errorf("%w: %s expired at %s", entitlement.ErrExpired, req.ID,
			row.ExpiresAt.UTC().Format(time.RFC3339))
	}
	charged := []entitlement.Cost{}
	if now.Before(row.AvailableAt) {
		kind, _ := set.EntitlementKind(row.Kind)
		if kind.EarlyClaim == nil {
			return entitlement.EarlyClaimResult{}, fmt.Errorf("%w: %s is claimable from %s", entitlement.ErrNotReady, req.ID,
				row.AvailableAt.Format(time.RFC3339))
		}
		if charged, err = earlyCharge(kind.EarlyClaim, row.AvailableAt, now); err != nil {
			return entitlement.EarlyClaimResult{}, err
		}
		costs := make([]ledger.Cost, 0, len(charged))
		for _, c := range charged {
			costs = append(costs, ledger.Cost{Currency: c.Currency, Amount: c.Amount})
		}
		if _, err := e.ledger.spend(ctx, tx, req.PlayerID, req.Key, "entitlement_early_claim", req.ID.String(), costs); err != nil {
			return entitlement.EarlyClaimResult{}, err
		}
	}

	paid, err := e.payTx(ctx, tx, set, row)
	if err != nil {
		return entitlement.EarlyClaimResult{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE entitlement SET claimed_at = now() WHERE id = $1::uuid AND claimed_at IS NULL`,
		req.ID.String()); err != nil {
		return entitlement.EarlyClaimResult{}, fmt.Errorf("mark entitlement claimed: %w", err)
	}

	res := entitlement.EarlyClaimResult{
		ClaimResult:   entitlement.ClaimResultOf(paid),
		EntitlementID: req.ID,
		Early:         len(charged) > 0,
		Charged:       charged,
	}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return entitlement.EarlyClaimResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return entitlement.EarlyClaimResult{}, fmt.Errorf("commit: %w", err)
	}
	for range paid.Entries {
		e.ledger.rec.EntryAppended(ledger.OpGrant)
	}
	return res, nil
}

// payTx pays a row's class under the payout key a plain claim uses, inside tx. If that key already
// holds a result (a plain claim paid and died before stamping the row) the stored result is
// returned and nothing is paid again.
func (e *Entitlements) payTx(ctx context.Context, tx pgx.Tx, set *rules.Set, row entitlement.Entitlement) (ledger.Result, error) {
	key := payoutKey(row.ID)
	stored, replay, err := claimKey(ctx, tx, row.PlayerID, key, ledger.OpGrant)
	if err != nil {
		return ledger.Result{}, err
	}
	if replay {
		var res ledger.Result
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.Result{}, err
		}
		res.Replayed = true
		return res, nil
	}
	class, ok := set.Class(row.Rule)
	if !ok {
		return ledger.Result{}, fmt.Errorf("%w: %q", ledger.ErrUnknownRewardClass, row.Rule)
	}
	res, err := e.ledger.payout(ctx, tx, set, ledger.GrantRequest{
		PlayerID: row.PlayerID, Key: key, Op: ledger.OpGrant, Reason: "entitlement_claim",
		Ref: row.ID.String(), Class: row.Rule,
	}, class)
	if err != nil {
		return ledger.Result{}, err
	}
	if err := storeResult(ctx, tx, row.PlayerID, key, res); err != nil {
		return ledger.Result{}, err
	}
	return res, nil
}
