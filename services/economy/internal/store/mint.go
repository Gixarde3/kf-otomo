package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// mintTx records one entitlement inside the caller's transaction. It is the single place a row is
// created, shared by the create route and by an entitlement trigger, so the guards of a kind
// cannot be honoured by one path and forgotten by the other.
//
// Order, and why:
//
//  1. the declared-ness of the kind and the class, which need no database (as before);
//  2. the (player, kind) advisory lock, whenever the kind has a cap or a mint limit. Both are
//     counts, and a count is only honest under a lock;
//  3. a replayed key, answered before any guard. A retry created nothing, so it is not counted
//     again, not held to a delay window that has moved on, and not refused by a cap its own row
//     helped fill;
//  4. the guards: class, delay, max_open, mint_limit;
//  5. the insert.
//
// The player must already have been checked by the caller: that is an outbound call, and none is
// made while a transaction is open.
func mintTx(ctx context.Context, tx pgx.Tx, set *rules.Set, now time.Time, req entitlement.CreateRequest) (entitlement.Entitlement, error) {
	kind, declared := set.EntitlementKind(req.Kind)
	if !declared {
		return entitlement.Entitlement{}, fmt.Errorf("%w: %q", entitlement.ErrKindUnknown, req.Kind)
	}
	if _, known := set.Class(req.Rule); !known {
		return entitlement.Entitlement{}, fmt.Errorf("%w: %q", entitlement.ErrClassUnknown, req.Rule)
	}

	meta := req.Meta
	if len(meta) == 0 || string(meta) == "null" {
		// The column's default. A caller that sends nothing gets an empty object rather than
		// the JSON literal null, so a reader never has to treat "no meta" as a third case.
		meta = json.RawMessage(`{}`)
	}
	availableAt := req.AvailableAt
	if availableAt.IsZero() {
		availableAt = now
	}
	availableAt = availableAt.UTC()

	counted := kind.MaxOpen > 0 || kind.MintLimit != nil
	if counted {
		// The cap and the limit are counts, so they are only honest under a lock: without one two
		// mints read "one slot left" and both insert. The lock is scoped to this player and this
		// kind and released at commit, so it serialises these counts and nothing else.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0::bigint))`,
			capLockName(req.PlayerID, req.Kind)); err != nil {
			return entitlement.Entitlement{}, fmt.Errorf("lock the kind's rows: %w", err)
		}
	}

	if req.Key != "" {
		existing, found, err := entitlementByKey(ctx, tx, req.PlayerID, req.Key)
		if err != nil {
			return entitlement.Entitlement{}, err
		}
		if found {
			if err := sameCreate(existing, req); err != nil {
				return entitlement.Entitlement{}, err
			}
			return existing, nil
		}
	}

	if !kind.AllowsClass(req.Rule) {
		return entitlement.Entitlement{}, fmt.Errorf("%w: %s does not pay %q", entitlement.ErrClassNotAllowed, req.Kind, req.Rule)
	}
	if kind.Delay != nil {
		if wait := availableAt.Sub(now); !kind.Delay.Allows(wait) {
			return entitlement.Entitlement{}, fmt.Errorf("%w: %s allows %s, the request waits %s",
				entitlement.ErrOutOfRange, req.Kind, describeDelay(*kind.Delay), wait.Round(time.Second))
		}
	}
	if kind.MaxOpen > 0 {
		var open int
		if err := tx.QueryRow(ctx, `
			SELECT count(*)::int
			FROM entitlement
			WHERE player_id = $1::uuid AND kind = $2 AND claimed_at IS NULL
			  AND (expires_at IS NULL OR expires_at > now())`,
			req.PlayerID.String(), req.Kind).Scan(&open); err != nil {
			return entitlement.Entitlement{}, fmt.Errorf("count open entitlements: %w", err)
		}
		if open >= kind.MaxOpen {
			return entitlement.Entitlement{}, fmt.Errorf("%w: %s already holds %d unclaimed (max_open %d)",
				entitlement.ErrCap, req.Kind, open, kind.MaxOpen)
		}
	}
	if ml := kind.MintLimit; ml != nil {
		// Every row counts, claimed or not: the limit is about how many were handed out, not how
		// many are waiting. created_at is the database's clock, so the window is judged by the
		// same clock that stamped the rows.
		var minted int
		if err := tx.QueryRow(ctx, `
			SELECT count(*)::int
			FROM entitlement
			WHERE player_id = $1::uuid AND kind = $2
			  AND created_at > now() - make_interval(secs => $3::float8)`,
			req.PlayerID.String(), req.Kind, ml.Window.Seconds()).Scan(&minted); err != nil {
			return entitlement.Entitlement{}, fmt.Errorf("count minted entitlements: %w", err)
		}
		if minted >= ml.Count {
			return entitlement.Entitlement{}, fmt.Errorf("%w: %s gave this player %d in the last %s (mint_limit %d)",
				entitlement.ErrMintLimited, req.Kind, minted, ml.Window, ml.Count)
		}
	}

	var key *string
	if req.Key != "" {
		k := req.Key
		key = &k
	}
	var expiresAt *time.Time
	if !req.ExpiresAt.IsZero() {
		at := req.ExpiresAt.UTC()
		if !at.After(availableAt) {
			return entitlement.Entitlement{}, fmt.Errorf("%w: expires_at must be after available_at", entitlement.ErrInvalidRequest)
		}
		expiresAt = &at
	}
	var campaign *string
	if req.CampaignID != uuid.Nil() {
		c := req.CampaignID.String()
		campaign = &c
	}

	// ON CONFLICT DO NOTHING rather than always inserting: a create that raced one with the
	// same key loses here instead of at the unique index, and the re-read below answers the
	// winner's row. A keyless insert cannot conflict — the unique index excludes NULLs — so the
	// same statement serves both.
	row, err := scanEntitlement(tx.QueryRow(ctx, `
		INSERT INTO entitlement (id, player_id, kind, rule, source, available_at, meta, idempotency, expires_at, campaign_id)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7::jsonb, $8, $9, $10::uuid)
		ON CONFLICT (player_id, idempotency) WHERE idempotency IS NOT NULL DO NOTHING
		RETURNING `+entitlementColumns,
		uuid.New().String(), req.PlayerID.String(), req.Kind, req.Rule, req.Source, availableAt,
		string(meta), key, expiresAt, campaign))
	switch {
	case err == nil:
	case errors.Is(err, pgx.ErrNoRows):
		existing, found, readErr := entitlementByKey(ctx, tx, req.PlayerID, req.Key)
		if readErr != nil {
			return entitlement.Entitlement{}, readErr
		}
		if !found {
			return entitlement.Entitlement{}, fmt.Errorf("create: the key %q was taken and then vanished", req.Key)
		}
		if err := sameCreate(existing, req); err != nil {
			return entitlement.Entitlement{}, err
		}
		return existing, nil
	default:
		return entitlement.Entitlement{}, fmt.Errorf("insert entitlement: %w", err)
	}
	return row, nil
}

// describeDelay renders a kind's bounds for a refusal message.
func describeDelay(d rules.Delay) string {
	switch {
	case d.Min != nil && d.Max != nil:
		return fmt.Sprintf("%s to %s from now", *d.Min, *d.Max)
	case d.Min != nil:
		return fmt.Sprintf("at least %s from now", *d.Min)
	default:
		return fmt.Sprintf("at most %s from now", *d.Max)
	}
}
