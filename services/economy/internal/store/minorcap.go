// Spending caps for minors (design/41; ECONOMY_MINOR_SPEND_CAPS).
//
// A cap is per currency: the most a player whose age state is "minor" may spend of that currency
// inside a rolling window. It is checked in spend, the one body every player debit goes through
// (a purchase, a gacha roll, a consume, an early claim), after the player's
// balance row is locked — so two concurrent spends of one currency serialise on that lock and the
// second sees the first's entry. A grant or a reward is never capped.
//
// Consent does not lift a cap: consent to play is not consent to spend without limit. A player
// whose state is unknown is capped only when ECONOMY_AGE_UNKNOWN_CAPPED is set.

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/players"
)

// MinorCaps is the configured policy. The zero value, and a nil *MinorCaps, caps nothing and asks
// Session nothing, which is the behaviour of a deployment that never set the variables.
type MinorCaps struct {
	// Caps is the cap per currency, in minor units. A currency not named is not capped.
	Caps map[string]int64
	// Window is the rolling window a cap is measured over.
	Window time.Duration
	// PurchaseCap is the most value of store and web purchases (economy.store_products' value)
	// a capped player may make inside Window; 0 caps none (design/47, store_purchase_cap.go).
	PurchaseCap int64
	// UnknownCapped caps a player whose age state is unknown as well.
	UnknownCapped bool
	// Ages answers a player's age state (Session's internal read, behind a short cache).
	Ages players.AgeReader
}

// WithMinorCaps installs the spending caps. Nil, or a policy with no caps, leaves every spend as
// it was.
func (l *Ledger) WithMinorCaps(c *MinorCaps) *Ledger {
	l.minorCaps = c
	return l
}

// active reports whether any currency in costs is capped, which is the only case Session is asked.
func (c *MinorCaps) active(costs []ledger.Cost) bool {
	if c == nil || len(c.Caps) == 0 || c.Ages == nil {
		return false
	}
	for _, cost := range costs {
		if _, ok := c.Caps[cost.Currency]; ok {
			return true
		}
	}
	return false
}

// capped asks whether playerID is held to the caps. Any failure is ErrAgeStateUnavailable.
func (c *MinorCaps) capped(ctx context.Context, playerID uuid.UUID) (bool, error) {
	st, err := c.Ages.AgeState(ctx, playerID)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ledger.ErrAgeStateUnavailable, err)
	}
	switch st.State {
	case players.AgeMinor:
		return true, nil
	case players.AgeUnknown:
		return c.UnknownCapped, nil
	default:
		return false, nil
	}
}

// checkMinorCap refuses a debit of amount from the player's account in currency when it would take
// what the player spent of it inside the window above the cap. The caller holds the account's
// balance row lock.
func (c *MinorCaps) checkMinorCap(ctx context.Context, tx pgx.Tx, account uuid.UUID, currency string, amount int64) error {
	limit, ok := c.Caps[currency]
	if !ok {
		return nil
	}
	spent, err := spentInWindow(ctx, tx, account, c.Window)
	if err != nil {
		return err
	}
	if spent+amount > limit {
		return fmt.Errorf("%w: %s (spent %d of %d in the last %s, this spend %d)",
			ledger.ErrMinorSpendLimit, currency, spent, limit, c.Window, amount)
	}
	return nil
}

// spentInWindow is the sum of a player account's debits inside the window: what the player spent.
// It reads the journal, so it is the same number whichever route spent it, and it uses the
// database's clock, the one ledger_entry.created_at is written with.
func spentInWindow(ctx context.Context, tx pgx.Tx, account uuid.UUID, window time.Duration) (int64, error) {
	var spent int64
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(-SUM(delta), 0)::bigint FROM ledger_entry
		WHERE account_id = $1::uuid AND delta < 0 AND created_at > now() - make_interval(secs => $2)`, account.String(), window.Seconds()).Scan(&spent)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("read spend in window: %w", err)
	}
	return spent, nil
}
