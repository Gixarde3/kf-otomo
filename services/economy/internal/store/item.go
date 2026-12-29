// Reading one catalogue entry, and — when the caller names a player — whether that player
// holds it.
//
// # Why one read answers both
//
// The two facts live in two places: the entry is the rules document's, the possession is
// inventory_item. The caller that needs both is Session, when a player points a display slot at
// an item: it must know the item exists, which slot it fills, and that the player owns it before
// it writes a pointer. Two calls would let a release swap the rule set between them and answer
// about two different catalogues, and the second call is the one that costs a round trip on a
// path the player is waiting on. One read, one rule set, one answer.
//
// # What it is not
//
// It is a catalogue read, not a grant and not a check the economy enforces later. Ownership is
// read here because a caller asked *now*; nothing keeps a possession from being consumed a
// moment after this returns, and nothing should. The consumer of a display slot is a card that
// renders an id, not a value that moves, so an item leaving an inventory is an economy fact and
// the card is fixed the next time the slot is set.

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// ItemFacts is one catalogue entry, plus the caller's possession of it when the caller asked
// about a player.
//
// Owned is a pointer so that "nobody asked" and "asked, and the answer is no" stay different
// answers. A catalogue read is not a claim about any player, and a caller that forgot the player
// id must not read a false as a refusal it can act on.
type ItemFacts struct {
	Item        string      `json:"item"`
	Stackable   bool        `json:"stackable"`
	MaxStack    int64       `json:"max_stack"`
	DisplaySlot string      `json:"display_slot"`
	Attrs       attrs.Attrs `json:"attrs"`
	Owned       *bool       `json:"owned,omitempty"`
}

// Item reads the catalogue entry called id. With a player id it also reports whether that
// player holds it — any row with qty > 0, whatever its unique_ref — and the attrs of the plain
// row (the one with no unique_ref), which is the possession this read has always described.
//
// A player who holds an instanced item (design/33) only as copies is `owned: true` with the
// attrs of no row: the same object an unheld item answers. A copy's attrs are that copy's, and
// which copy a caller means is a question this read has no parameter for; the inventory and the
// instances read answer it per copy. Answering "the first copy's" would hand a caller one copy's
// rolled numbers as if they were the item's.
//
// An id the current rules do not declare is ledger.ErrUnknownItem, before any query runs: the
// rules are the catalogue, and a database lookup cannot make an undeclared item exist.
func (l *Ledger) Item(ctx context.Context, id string, playerID uuid.UUID) (ItemFacts, error) {
	it, ok := l.cur().Item(id)
	if !ok {
		return ItemFacts{}, ledger.ErrUnknownItem
	}
	out := ItemFacts{Item: it.ID, Stackable: it.Stackable, MaxStack: it.MaxStack, DisplaySlot: it.DisplaySlot,
		Attrs: l.cur().ItemAttrs().Present(nil)}
	if playerID == uuid.Nil() {
		return out, nil
	}

	var raw []byte
	var plain bool
	err := l.db.Pool.QueryRow(ctx, `
		SELECT COALESCE(attrs, '{}'::jsonb), unique_ref = ''
		FROM inventory_item
		WHERE player_id = $1::uuid AND item_id = $2 AND qty > 0
		ORDER BY unique_ref
		LIMIT 1`, playerID.String(), id).Scan(&raw, &plain)
	if errors.Is(err, pgx.ErrNoRows) {
		no := false
		out.Owned = &no
		return out, nil
	}
	if err != nil {
		return ItemFacts{}, fmt.Errorf("read possession of %s: %w", id, err)
	}
	yes := true
	out.Owned = &yes
	if !plain {
		// Held as copies only: owned, and no row whose attrs are "the item's".
		return out, nil
	}
	decoded, err := attrs.Decode(raw)
	if err != nil {
		return ItemFacts{}, fmt.Errorf("read attrs of %s: %w", id, err)
	}
	out.Attrs = l.cur().ItemAttrs().Present(decoded)
	return out, nil
}
