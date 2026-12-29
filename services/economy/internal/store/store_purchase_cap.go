// The minors' purchase cap (design/41 §3, design/47 §6): the same age state, window and unknown
// switch as the spending caps, applied to the value of store and web purchases.

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// purchaseActive reports whether a purchase of value is subject to the cap at all, which is the
// only case Session is asked.
func (c *MinorCaps) purchaseActive(value int64) bool {
	return c != nil && c.PurchaseCap > 0 && c.Ages != nil && value > 0
}

// purchaseOverCap answers ErrMinorSpendLimit when value would take what the player purchased inside
// the window above the cap, and nil otherwise. It holds a per-player lock to the end of the
// transaction, so two purchases of one player cannot both pass.
func (c *MinorCaps) purchaseOverCap(ctx context.Context, tx pgx.Tx, playerID, except uuid.UUID, value int64) (error, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "store-cap/"+playerID.String()); err != nil {
		return nil, fmt.Errorf("lock the purchase cap: %w", err)
	}
	spent, err := purchasedValue(ctx, tx, playerID, except, c.Window)
	if err != nil {
		return nil, err
	}
	if spent+value > c.PurchaseCap {
		return fmt.Errorf("%w: purchases (spent %d of %d in the last %s, this purchase %d)",
			ledger.ErrMinorSpendLimit, spent, c.PurchaseCap, c.Window, value), nil
	}
	return nil, nil
}

// purchasedValue is the value of a player's granted purchases inside the window, by the database's
// clock. A refunded or revoked purchase does not count: the money went back.
func purchasedValue(ctx context.Context, q rowQuerier, playerID, except uuid.UUID, window time.Duration) (int64, error) {
	var v int64
	if err := q.QueryRow(ctx, `
		SELECT COALESCE(SUM(value), 0)::bigint FROM store_purchase
		WHERE player_id = $1::uuid AND id <> $2::uuid AND state = 'granted'
		  AND created_at > now() - make_interval(secs => $3)`, playerID.String(), except.String(), window.Seconds()).Scan(&v); err != nil {
		return 0, fmt.Errorf("read purchased value: %w", err)
	}
	return v, nil
}
