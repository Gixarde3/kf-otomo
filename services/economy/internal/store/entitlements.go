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
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Entitlements is the entitlement table's store: the closed set of kinds the instance declares,
// the cap on how many unclaimed rows of one kind a player may hold, and the claim that pays a
// row through the ledger.
//
// Two properties are worth stating here because they are the reasons this is not a table plus a
// handler:
//
//   - A claim pays through Ledger.Grant, under a key derived from the entitlement id. The
//     ledger is the only writer of value in this service, and its idempotency row is what makes
//     two concurrent claims pay once — there is no second lock and no "claimed" flag the money
//     depends on. The flag is the read-side state; the key is the money.
//   - meta is never decoded. It is passed to Postgres as bytes and read back as bytes, so the
//     service cannot grow a rule about a field a game puts in it.
type Entitlements struct {
	db      *DB
	rules   func() *rules.Set
	ledger  *Ledger
	players entitlement.PlayerChecker
	now     func() time.Time
}

// NewEntitlements returns the entitlement store over db. r decides which kinds exist and how
// many may be open at once; l is how a claim pays, and it is the ledger rather than a balance
// update for the reason in the type comment.
//
// r is a function because a published release replaces the rule set on a running service
// (internal/configsource), exactly as the ledger takes it: a create validates its kind against
// the rules in force when it runs, not the ones that were in force when the process started.
func NewEntitlements(db *DB, r func() *rules.Set, l *Ledger) *Entitlements {
	return &Entitlements{db: db, rules: r, ledger: l, now: time.Now}
}

// WithPlayers makes every mint ask identity whether the player exists before anything is
// recorded. Without it the store trusts the caller's id, which is today's behaviour.
func (e *Entitlements) WithPlayers(p entitlement.PlayerChecker) *Entitlements {
	e.players = p
	return e
}

// WithClock replaces the clock delay bounds and the ready check are judged against. Tests only.
func (e *Entitlements) WithClock(f func() time.Time) *Entitlements {
	if f != nil {
		e.now = f
	}
	return e
}

// ruleSet is the rules in force, or nil when the store was built without them.
func (e *Entitlements) ruleSet() *rules.Set {
	if e == nil || e.rules == nil {
		return nil
	}
	return e.rules()
}

// entitlementColumns is the select list every read shares, so a column added to the table is
// added in one place rather than in each query that happens to mention it.
const entitlementColumns = `id::text, player_id::text, kind, rule, source, available_at, claimed_at, meta, created_at, expires_at, campaign_id::text`

// Create stores one reward owed to one player.
//
// The kind must be declared in the rules and the rule must name a configured reward class:
// both are refused before anything is written, because a kind nobody declared is a typo and a
// class nobody configured pays nothing (T2's rule, applied one step earlier than the ledger).
//
// A repeated key answers the row it already made. The cap is counted inside the transaction,
// under a lock scoped to (player, kind), so two creates cannot both see room under the same cap
// and both take it.
func (e *Entitlements) Create(ctx context.Context, req entitlement.CreateRequest) (entitlement.Entitlement, error) {
	if err := req.Validate(); err != nil {
		return entitlement.Entitlement{}, err
	}
	set := e.ruleSet()
	// Cheap refusals first, so a typo never costs a call to identity.
	if _, declared := set.EntitlementKind(req.Kind); !declared {
		return entitlement.Entitlement{}, fmt.Errorf("%w: %q", entitlement.ErrKindUnknown, req.Kind)
	}
	if _, known := set.Class(req.Rule); !known {
		return entitlement.Entitlement{}, fmt.Errorf("%w: %q", entitlement.ErrClassUnknown, req.Rule)
	}
	if err := e.checkPlayer(ctx, req.PlayerID); err != nil {
		return entitlement.Entitlement{}, err
	}

	tx, err := e.db.Pool.Begin(ctx)
	if err != nil {
		return entitlement.Entitlement{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row, err := mintTx(ctx, tx, set, e.now(), req)
	if err != nil {
		return entitlement.Entitlement{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return entitlement.Entitlement{}, fmt.Errorf("commit: %w", err)
	}
	return row, nil
}

// checkPlayer asks identity whether the player exists. A store built without a checker does not
// ask (tests, and a developer's run with no session); the service's start-up refuses to run
// without one, so a deployment never reaches that branch.
func (e *Entitlements) checkPlayer(ctx context.Context, id uuid.UUID) error {
	if e.players == nil {
		return nil
	}
	return e.players.CheckPlayer(ctx, id)
}

// sameCreate refuses a key that already made an entitlement with a different kind or rule.
// Answering the stored row would tell the caller it created something it did not.
//
// Only those two are compared. They are what a wrong answer would misrepresent as value; the
// availability time, the source and meta are the caller's own request, and a retry that differs
// in them is still the same reward.
func sameCreate(existing entitlement.Entitlement, req entitlement.CreateRequest) error {
	if existing.Kind != req.Kind || existing.Rule != req.Rule {
		return fmt.Errorf("%w: %q already made %s/%s", entitlement.ErrKeyReused, req.Key, existing.Kind, existing.Rule)
	}
	return nil
}

// List returns one player's entitlements, newest first. includeClaimed widens it to the claimed
// ones as well, which is what an internal caller auditing a grant needs; the player's own route
// never asks for them.
func (e *Entitlements) List(ctx context.Context, playerID uuid.UUID, includeClaimed bool) ([]entitlement.Entitlement, error) {
	if playerID == uuid.Nil() {
		return nil, fmt.Errorf("%w: player_id is required", entitlement.ErrInvalidRequest)
	}
	query := `SELECT ` + entitlementColumns + ` FROM entitlement WHERE player_id = $1::uuid`
	if !includeClaimed {
		query += ` AND claimed_at IS NULL`
	}
	query += ` ORDER BY created_at DESC, id DESC`

	rows, err := e.db.Pool.Query(ctx, query, playerID.String())
	if err != nil {
		return nil, fmt.Errorf("read entitlements: %w", err)
	}
	defer rows.Close()

	out := make([]entitlement.Entitlement, 0, 8)
	for rows.Next() {
		row, err := scanEntitlement(rows)
		if err != nil {
			return nil, fmt.Errorf("scan entitlement: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read entitlements: %w", err)
	}
	return out, nil
}

// Claim pays one entitlement's rule through the ledger and marks the row claimed.
//
// The order is deliberate, and it is the reason the money cannot be paid twice:
//
//  1. read the row and refuse a row that is not this player's, is already claimed, or is not
//     yet available — nothing is written for any of them;
//  2. grant under payoutKey(id), so the ledger's own idempotency row is what decides whether
//     this call pays. Two claims of one entitlement share that key; the second blocks on the
//     unique index, then replays the first one's stored result and answers applied=false;
//  3. stamp claimed_at, in a separate statement that cannot refuse.
//
// Step 3 is not the guard. If this process dies between 2 and 3 the row is still unclaimed and
// a retry is accepted — and it replays the ledger's stored result rather than paying again, so
// the worst case is a row that looks open until somebody claims it, never a second payout.
// That is a deliberate trade: making the two steps one transaction would mean holding the row
// across the grant, which is the second lock the ledger's key exists to make unnecessary.
//
// A claim of an already-claimed entitlement is answered with ErrClaimed rather than an
// idempotent success, so the caller's key cannot be mistaken for a second payout path. A
// caller that retries after a lost response learns from the conflict that the reward is paid.
func (e *Entitlements) Claim(ctx context.Context, id, playerID uuid.UUID) (entitlement.ClaimResult, error) {
	if id == uuid.Nil() || playerID == uuid.Nil() {
		return entitlement.ClaimResult{}, fmt.Errorf("%w: id and player_id are required", entitlement.ErrInvalidRequest)
	}

	row, err := scanEntitlement(e.db.Pool.QueryRow(ctx,
		`SELECT `+entitlementColumns+` FROM entitlement WHERE id = $1::uuid`, id.String()))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return entitlement.ClaimResult{}, fmt.Errorf("%w: %s", entitlement.ErrNotFound, id)
	case err != nil:
		return entitlement.ClaimResult{}, fmt.Errorf("read entitlement: %w", err)
	}
	if row.PlayerID != playerID {
		// Not this player's row, so from a claimer's point of view it does not exist. Saying
		// "that is somebody else's" would confirm the id.
		return entitlement.ClaimResult{}, fmt.Errorf("%w: %s", entitlement.ErrNotFound, id)
	}
	if row.ClaimedAt != nil {
		return entitlement.ClaimResult{}, fmt.Errorf("%w: %s at %s", entitlement.ErrClaimed, id,
			row.ClaimedAt.UTC().Format(time.RFC3339))
	}
	now := e.now().UTC()
	if row.Expired(now) {
		return entitlement.ClaimResult{}, fmt.Errorf("%w: %s expired at %s", entitlement.ErrExpired, id,
			row.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if now.Before(row.AvailableAt) {
		return entitlement.ClaimResult{}, fmt.Errorf("%w: %s is claimable from %s", entitlement.ErrNotReady, id,
			row.AvailableAt.Format(time.RFC3339))
	}

	res, err := e.ledger.Grant(ctx, ledger.GrantRequest{
		PlayerID: playerID,
		Key:      payoutKey(id),
		Op:       ledger.OpGrant,
		Reason:   "entitlement_claim",
		Ref:      id.String(),
		Class:    row.Rule,
	})
	if err != nil {
		// A rule that has left the rules document since the row was written is refused here
		// by the ledger, as a class unknown — the row is left unclaimed rather than paid
		// something else.
		return entitlement.ClaimResult{}, err
	}

	if _, err := e.db.Pool.Exec(ctx,
		`UPDATE entitlement SET claimed_at = now() WHERE id = $1::uuid AND claimed_at IS NULL`,
		id.String()); err != nil {
		return entitlement.ClaimResult{}, fmt.Errorf("mark entitlement claimed: %w", err)
	}

	return entitlement.ClaimResultOf(res), nil
}

// payoutKey is the ledger key a claim pays under. It is derived from the entitlement and from
// nothing else — not from the caller's key — because two callers with two keys claiming one
// entitlement must still pay once, and the ledger's unique (player, key) is what guarantees it.
func payoutKey(id uuid.UUID) string { return "entitlement:" + id.String() }

// capLockName is the advisory-lock name for one player's open entitlements of one kind.
func capLockName(playerID uuid.UUID, kind string) string {
	return "economy.entitlement:" + playerID.String() + ":" + kind
}

// entitlementByKey reads the row a caller's create key already made, if any.
func entitlementByKey(ctx context.Context, q Querier, playerID uuid.UUID, key string) (entitlement.Entitlement, bool, error) {
	row, err := scanEntitlement(q.QueryRow(ctx,
		`SELECT `+entitlementColumns+` FROM entitlement WHERE player_id = $1::uuid AND idempotency = $2`,
		playerID.String(), key))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return entitlement.Entitlement{}, false, nil
	case err != nil:
		return entitlement.Entitlement{}, false, fmt.Errorf("read entitlement by key: %w", err)
	}
	return row, true, nil
}

// scanEntitlement reads one row of the entitlement table from any row-shaped source (a pool, a
// transaction, a result set being iterated).
func scanEntitlement(row pgx.Row) (entitlement.Entitlement, error) {
	var (
		out      entitlement.Entitlement
		id       string
		player   string
		claimed  *time.Time
		meta     []byte
		expires  *time.Time
		campaign *string
	)
	if err := row.Scan(&id, &player, &out.Kind, &out.Rule, &out.Source, &out.AvailableAt,
		&claimed, &meta, &out.CreatedAt, &expires, &campaign); err != nil {
		return entitlement.Entitlement{}, err
	}
	if expires != nil {
		at := expires.UTC()
		out.ExpiresAt = &at
	}
	if campaign != nil {
		parsed, err := uuid.Parse(*campaign)
		if err != nil {
			return entitlement.Entitlement{}, fmt.Errorf("parse campaign id %q: %w", *campaign, err)
		}
		out.CampaignID = &parsed
	}
	parsedID, err := uuid.Parse(id)
	if err != nil {
		return entitlement.Entitlement{}, fmt.Errorf("parse entitlement id %q: %w", id, err)
	}
	parsedPlayer, err := uuid.Parse(player)
	if err != nil {
		return entitlement.Entitlement{}, fmt.Errorf("parse player id %q: %w", player, err)
	}
	out.ID = parsedID
	out.PlayerID = parsedPlayer
	out.ClaimedAt = claimed
	out.Meta = json.RawMessage(meta)
	out.AvailableAt = out.AvailableAt.UTC()
	out.CreatedAt = out.CreatedAt.UTC()
	if claimed != nil {
		at := claimed.UTC()
		out.ClaimedAt = &at
	}
	return out, nil
}
