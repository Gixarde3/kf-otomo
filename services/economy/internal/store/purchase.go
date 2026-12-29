package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Purchase buys one shop offer: it takes the price, gives the goods, and records the purchase
// the limit is counted from — all in one transaction, so a purchase that cannot pay for its
// second currency takes nothing and grants nothing.
//
// The order inside the transaction is the ledger's order with two additions:
//
//  1. claim the idempotency key, so a retried purchase is the original purchase;
//  2. refuse an offer outside its window, before any row is written;
//  3. take the limit's advisory lock, so the check below is exact whatever the price currency is
//     and in whatever order two purchases arrive;
//  4. resolve and lock the player's accounts for the currencies it costs, then debit the price;
//  5. check the per-player limit and record the purchase;
//  6. grant what the offer sells.
//
// A limit breach at step 5 rolls back the debit at step 4. That is deliberate: the check has to
// run after the lock to be exact, and the transaction is what makes "after" safe.
func (l *Ledger) Purchase(ctx context.Context, req ledger.PurchaseRequest) (ledger.PurchaseResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.PurchaseResult{}, err
	}
	set := l.cur()
	// The price and what it buys are the player's variant's when the offer is a variant point
	// (design/37 §10.3): resolved here from the player's assignment, never taken from the client.
	offer, _, ok := set.OfferFor(req.OfferID, l.viewer(ctx, req.PlayerID, l.now()))
	if !ok {
		return ledger.PurchaseResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownOffer, req.OfferID)
	}
	if out := l.hookCall(ctx, set, hooks.Call{Point: hooks.BeforePurchase, PlayerID: req.PlayerID, Key: req.Key,
		Subject: hooks.Subject{Offer: offer.ID, Quantity: req.Quantity,
			Cost: amountsOf(offer.Cost), Grants: amountsOf(scaleGrants(offer.Grants, req.Quantity))}}); out.Err() != nil {
		return ledger.PurchaseResult{}, out.Err()
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.PurchaseResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpPurchase)
	if err != nil {
		return ledger.PurchaseResult{}, err
	}
	if replay {
		var res ledger.PurchaseResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.PurchaseResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	now := l.now()
	if !offer.Window.OpenAt(now) {
		return ledger.PurchaseResult{}, fmt.Errorf("%w: %q", ledger.ErrOfferClosed, req.OfferID)
	}

	// The limit lock comes before the money moves. Taken afterwards it held the player's balance rows
	// and the currency's sink row while waiting, which is the other order from a purchase a repricing
	// release sends down a different currency — and two orders are a deadlock. It is taken whatever
	// the limit says: a release that *adds* a limit must not let one purchase from the previous
	// release through.
	if err := lockOfferLimit(ctx, tx, req.PlayerID, req.OfferID); err != nil {
		return ledger.PurchaseResult{}, err
	}

	costs := scaleCosts(offer.Cost, req.Quantity)
	spent, err := l.spend(ctx, tx, req.PlayerID, req.Key, "purchase", req.OfferID, costs)
	if err != nil {
		return ledger.PurchaseResult{}, err
	}

	if offer.Limit.Count > 0 {
		bought, err := purchasesInWindow(ctx, tx, req.PlayerID, req.OfferID, offer.Limit.Window.Std())
		if err != nil {
			return ledger.PurchaseResult{}, err
		}
		if bought+req.Quantity > offer.Limit.Count {
			return ledger.PurchaseResult{}, fmt.Errorf("%w: %q allows %d per %s and the player has bought %d",
				ledger.ErrOfferLimitReached, req.OfferID, offer.Limit.Count, offer.Limit.Window.Std(), bought)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO offer_purchase (id, player_id, offer_id, qty, key, release)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)`,
		uuid.New().String(), req.PlayerID.String(), req.OfferID, req.Quantity, req.Key, set.Release()); err != nil {
		return ledger.PurchaseResult{}, fmt.Errorf("record purchase: %w", err)
	}

	class := rules.RewardClass{Name: "offer." + offer.ID, Grants: scaleGrants(offer.Grants, req.Quantity)}
	grantReq := ledger.GrantRequest{
		PlayerID: req.PlayerID,
		Key:      req.Key,
		Op:       ledger.OpPurchase,
		Reason:   "purchase",
		Ref:      req.OfferID,
		Class:    class.Name,
	}
	granted, err := l.payout(ctx, tx, set, grantReq, class)
	if err != nil {
		return ledger.PurchaseResult{}, err
	}

	res := ledger.PurchaseResult{
		PlayerID:   req.PlayerID,
		OfferID:    req.OfferID,
		Quantity:   req.Quantity,
		Balances:   spent.Balances,
		Entries:    append(spent.Entries, granted.Entries...),
		Items:      granted.Items,
		Duplicates: granted.Duplicates,
		Instances:  granted.Instances,
	}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.PurchaseResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.PurchaseResult{}, fmt.Errorf("commit: %w", err)
	}
	for range res.Entries {
		l.rec.EntryAppended(ledger.OpPurchase)
	}
	return res, nil
}

// purchasesInWindow sums how many of an offer a player has bought inside the rolling window that
// ends now. It reads the purchase rows themselves, so the window has no boundary a retry can
// straddle.
func purchasesInWindow(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, offerID string, window time.Duration) (int64, error) {
	var bought int64
	// now() is the database's clock, which is the clock purchased_at is written with. Measuring
	// the window against the application's clock instead would move the boundary by whatever the
	// skew between the two happens to be, in both directions.
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(qty), 0)::bigint
		FROM offer_purchase
		WHERE player_id = $1::uuid AND offer_id = $2
		  AND purchased_at > now() - ($3::bigint * interval '1 second')`,
		playerID.String(), offerID, int64(window.Seconds())).Scan(&bought)
	if err != nil {
		return 0, fmt.Errorf("read purchases: %w", err)
	}
	return bought, nil
}

// lockOfferLimit serialises the limit check for one (player, offer).
//
// The balance-row lock is not enough: it only serialises two purchases that charge the *same*
// currency, so a release that reprices an offer sends two concurrent purchases down different
// locks and both see room under the limit. The advisory lock is taken on the limit's own key, so
// the check is exact whatever the price is, and released with the transaction.
func lockOfferLimit(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, offerID string) error {
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		playerID.String()+"/"+offerID); err != nil {
		return fmt.Errorf("lock the purchase limit: %w", err)
	}
	return nil
}

// scaleCosts multiplies a price by the quantity bought.
func scaleCosts(costs []rules.Granted, quantity int64) []ledger.Cost {
	out := make([]ledger.Cost, 0, len(costs))
	for _, c := range costs {
		if c.Item != "" {
			continue // an item cost is removed from the inventory, not debited from a balance
		}
		out = append(out, ledger.Cost{Currency: c.Currency, Amount: c.Amount * quantity})
	}
	return out
}

// scaleGrants multiplies what an offer sells by the quantity bought.
func scaleGrants(grants []rules.Granted, quantity int64) []rules.Granted {
	out := make([]rules.Granted, 0, len(grants))
	for _, g := range grants {
		g.Amount *= quantity
		out = append(out, g)
	}
	return out
}
