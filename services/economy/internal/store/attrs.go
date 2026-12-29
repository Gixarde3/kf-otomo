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

// Per-item attrs: the state a game hangs on a possession, and the journal that explains it.
//
// The column is a projection of the journal, like ledger_balance is of ledger_entry. Every write
// here moves both in one transaction, so "how did this item become level 7" is answered by reading
// inventory_attr_event rather than by trusting the row or a game's logs.
//
// Three callers write attrs: Attrs (a set), Advance (a relative move) and Consume (the upgrade:
// items and money out, a level up, all or nothing). They share applyAttrs, so there is one
// implementation of "an item's state changed" and one lock order — the possession row, under
// FOR UPDATE, after any balance locks the caller took.

// SetAttrs replaces the keys a patch names on one item the player holds.
//
// The item must be in the catalogue (422) and must be held (409 item_not_held). The second is not
// a formality: attrs describe a possession, and there is no row to describe if the player has
// none.
func (l *Ledger) SetAttrs(ctx context.Context, req ledger.AttrsRequest) (ledger.AttrsResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.AttrsResult{}, err
	}
	if _, ok := l.cur().Item(req.ItemID); !ok {
		return ledger.AttrsResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownItem, req.ItemID)
	}
	if err := req.Set.Validate(l.cur().ItemAttrs()); err != nil {
		return ledger.AttrsResult{}, err
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.AttrsResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpAttrs)
	if err != nil {
		return ledger.AttrsResult{}, err
	}
	if replay {
		var res ledger.AttrsResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.AttrsResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	after, err := applyAttrs(ctx, tx, l.cur().ItemAttrs(), req.PlayerID, req.ItemID, &req.Set, nil, req.Reason, req.Ref)
	if err != nil {
		return ledger.AttrsResult{}, err
	}
	res := ledger.AttrsResult{PlayerID: req.PlayerID, Item: req.ItemID, Attrs: after}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.AttrsResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.AttrsResult{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// AdvanceAttr moves a level or a counter on one item the player holds.
//
// It is the same transaction as SetAttrs with one statement different: the value is read under the
// row lock and written as read+by, so two concurrent advances both land and neither loses the
// other — which a read-then-write across two calls would.
func (l *Ledger) AdvanceAttr(ctx context.Context, req ledger.AdvanceRequest) (ledger.AdvanceResult, error) {
	if err := req.Validate(); err != nil {
		return ledger.AdvanceResult{}, err
	}
	if _, ok := l.cur().Item(req.ItemID); !ok {
		return ledger.AdvanceResult{}, fmt.Errorf("%w: %q", ledger.ErrUnknownItem, req.ItemID)
	}
	if err := req.Advance.Validate(l.cur().ItemAttrs()); err != nil {
		return ledger.AdvanceResult{}, err
	}

	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return ledger.AdvanceResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, replay, err := claimKey(ctx, tx, req.PlayerID, req.Key, ledger.OpAdvance)
	if err != nil {
		return ledger.AdvanceResult{}, err
	}
	if replay {
		var res ledger.AdvanceResult
		if err := unmarshalStored(stored, &res); err != nil {
			return ledger.AdvanceResult{}, err
		}
		res.Replayed = true
		return res, nil
	}

	after, err := applyAttrs(ctx, tx, l.cur().ItemAttrs(), req.PlayerID, req.ItemID, nil, &req.Advance, req.Reason, req.Ref)
	if err != nil {
		return ledger.AdvanceResult{}, err
	}
	value := after.Int(req.Advance.Field)
	res := ledger.AdvanceResult{PlayerID: req.PlayerID, Item: req.ItemID, Attrs: after, Value: value}
	if err := storeResult(ctx, tx, req.PlayerID, req.Key, res); err != nil {
		return ledger.AdvanceResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ledger.AdvanceResult{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// applyAttrs changes one possession's attrs inside the caller's transaction. A nil set or advance
// means "not asked for"; both may be given, and the advance applies to the state the set produced.
//
// It locks the row before it reads it, so the value it advances is the value no other call can
// change underneath it. Nothing is written when nothing was asked for — the caller checks that
// before it gets here, and this refuses rather than quietly doing nothing, because a consume that
// carried no change should have failed validation at the route.
func applyAttrs(ctx context.Context, tx pgx.Tx, schema *attrs.Schema, playerID uuid.UUID, itemID string, set *attrs.Patch, adv *attrs.Advance, reason, ref string) (attrs.Attrs, error) {
	if set == nil && adv == nil {
		return nil, fmt.Errorf("%w: nothing to change", ledger.ErrInvalidRequest)
	}
	id, cur, err := lockItemAttrs(ctx, tx, playerID, itemID)
	if err != nil {
		return nil, err
	}

	next := cur
	if set != nil {
		if err := set.Validate(schema); err != nil {
			return nil, err
		}
		next = set.Apply(schema, next)
	}
	if adv != nil {
		if err := adv.Validate(schema); err != nil {
			return nil, err
		}
		if next, _, err = adv.Apply(schema, next); err != nil {
			return nil, err
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE inventory_item SET attrs = $2::jsonb, updated_at = now()
		WHERE id = $1::uuid`, id, next.Stored()); err != nil {
		return nil, fmt.Errorf("write attrs for %s: %w", itemID, err)
	}
	if err := appendAttrEvent(ctx, tx, playerID, itemID, "", next, reason, ref); err != nil {
		return nil, err
	}
	// The journal and the column hold what was stored; the caller is answered as a reader would be.
	return schema.Present(next), nil
}

// lockItemAttrs reads one possession's id and attrs under a row lock. A player who holds none of
// the item has no attrs to change, which is a refusal rather than an empty row to create: a row
// with qty 0 would be a possession this schema says does not exist.
//
// It reads the plain row only (an empty unique_ref), so the attrs and advance routes cannot reach a copy
// of an instanced item: a copy's rolled attributes change through an upgrade and nothing else.
func lockItemAttrs(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, itemID string) (string, attrs.Attrs, error) {
	var id string
	var raw []byte
	err := tx.QueryRow(ctx, `
		SELECT id::text, COALESCE(attrs, '{}'::jsonb)
		FROM inventory_item
		WHERE player_id = $1::uuid AND item_id = $2 AND unique_ref = '' AND qty > 0
		FOR UPDATE`, playerID.String(), itemID).Scan(&id, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, fmt.Errorf("%w: %s (the player holds none)", ledger.ErrItemNotHeld, itemID)
	}
	if err != nil {
		return "", nil, fmt.Errorf("read attrs for %s: %w", itemID, err)
	}
	cur, err := attrs.Decode(raw)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %s: %v", ledger.ErrItemAttrsCorrupt, itemID, err)
	}
	return id, cur, nil
}

// appendAttrEvent writes one row of the attrs journal. It never updates one. uniqueRef names the
// copy for an instanced item and is "" for every plain row.
func appendAttrEvent(ctx context.Context, tx pgx.Tx, playerID uuid.UUID, itemID, uniqueRef string, next attrs.Attrs, reason, ref string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory_attr_event (id, player_id, item_id, unique_ref, attrs, reason, ref)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5::jsonb, $6, $7)`,
		uuid.New().String(), playerID.String(), itemID, uniqueRef, next.Stored(), reason, ref); err != nil {
		return fmt.Errorf("append attrs event for %s: %w", itemID, err)
	}
	return nil
}
