// Display slots: the item a player shows in each place their card has one.
//
// Three pieces make a display slot, each in the service that owns the fact. Economy's catalogue
// says which slot an item can fill (`display_slot`); session.rules says which slots exist on this
// instance (`display.slots`); this table says which item the player chose for one of them. The
// pointer is profile state, which is why it lives here and not in economy: economy records what a
// player *has*, and what they *show* is about their card.
//
// # Ownership is checked when the slot is set, never on read
//
// The set path asks economy for the item and whether the player holds it (internal/economy), and
// refuses a slot that names something they do not own. The read path asks nobody. That is a
// deliberate asymmetry and not an oversight:
//
//   - A read is the hot path. GET /me, the party list, every player card a client draws — one call
//     to economy per read would turn one page into a fan-out, and it would fail when economy is
//     slow rather than when it is wrong.
//   - Ownership is economy's fact and it moves without this service hearing about it. An item
//     consumed during a match leaves the inventory and no event says so, so a re-check on read
//     would start refusing rows that were written correctly.
//   - A stale pointer is harmless. It is an id a client renders; the next set asks again, and a
//     client that cannot resolve the id draws the slot as empty.
//
// # Clearing
//
// A cleared slot is the absence of a row, so clearing is a delete and clearing an empty slot is a
// no-op that answers 200. The primary key (player_id, slot) is the whole idempotency rule: a second
// set of the same item updates the one row rather than adding a second pointer.
package store

import (
	"context"
	"fmt"
	"time"

	"uuid"
)

// SetDisplay points the player's slot at itemID and reports when that choice was made. Setting the
// same item again leaves updated_at alone — it is the same choice, not a new one — so the row says
// when the slot last *changed* rather than when it was last written to.
func (d *DB) SetDisplay(ctx context.Context, playerID uuid.UUID, slot, itemID string) (time.Time, error) {
	var at time.Time
	err := d.Pool.QueryRow(ctx, `
		INSERT INTO player_display (player_id, slot, item_id)
		VALUES ($1::uuid, $2, $3)
		ON CONFLICT (player_id, slot) DO UPDATE
		   SET item_id    = EXCLUDED.item_id,
		       updated_at = CASE WHEN player_display.item_id = EXCLUDED.item_id
		                         THEN player_display.updated_at
		                         ELSE now() END
		RETURNING updated_at`, playerID.String(), slot, itemID).Scan(&at)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: set display slot %q: %w", slot, err)
	}
	return at, nil
}

// ClearDisplay empties the player's slot. Clearing a slot that was never set, or that already is
// empty, is not an error: the caller asked for a state, and the state is what it gets.
func (d *DB) ClearDisplay(ctx context.Context, playerID uuid.UUID, slot string) error {
	if _, err := d.Pool.Exec(ctx,
		`DELETE FROM player_display WHERE player_id = $1::uuid AND slot = $2`,
		playerID.String(), slot); err != nil {
		return fmt.Errorf("store: clear display slot %q: %w", slot, err)
	}
	return nil
}

// DisplayMap returns every slot the player has pointed at an item, as {slot: item_id}, sorted by
// slot so two calls answer the same bytes. A player with nothing set gets an empty map, never nil:
// a reader that ranges over it does not have to tell "not loaded" from "empty".
func (d *DB) DisplayMap(ctx context.Context, playerID uuid.UUID) (map[string]string, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT slot, item_id FROM player_display
		WHERE player_id = $1::uuid
		ORDER BY slot`, playerID.String())
	if err != nil {
		return nil, fmt.Errorf("store: read display slots: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string, 4)
	for rows.Next() {
		var slot, item string
		if err := rows.Scan(&slot, &item); err != nil {
			return nil, fmt.Errorf("store: scan display slot: %w", err)
		}
		out[slot] = item
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read display slots: %w", err)
	}
	return out, nil
}
