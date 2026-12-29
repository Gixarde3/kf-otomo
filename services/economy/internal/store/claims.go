package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"
)

// Querier is the slice of a transaction a claim source needs. It is an interface so a claim
// source that is not Postgres — an allocator read, a cache of matches — can be plugged in
// without this package's pool.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// MatchOracle answers one question, and only one: did the platform observe this player in
// this match?
//
// It exists because of decision T1. A game server reports the end of a match and asks for
// the reward; if economy believed the report, any caller with a service key could invent a
// match and be paid for it. So the reward is paid against the platform's own record, and
// the record is what this port reads.
//
// The seam is deliberately narrow. The implementation that ships, ClaimTable, reads
// economy's match_claim table, which the matchmaker writes over the claim route (see
// ObserveMatch and RoleMatchmaker). An implementation backed by the allocator's match-end notification
// replaces it by passing a different value to Ledger.WithMatchOracle; the transaction, the
// route and the ledger are unchanged.
type MatchOracle interface {
	Observed(ctx context.Context, q Querier, matchID, playerID uuid.UUID) (bool, error)
}

// ClaimTable is the oracle that ships: one SELECT against economy's own match_claim.
type ClaimTable struct{}

// Observed reports whether a row exists for this player in this match. A match the platform
// never recorded, or one this player was not in, answers false, and both are refused the
// same way: the caller's claim cannot be corroborated.
func (ClaimTable) Observed(ctx context.Context, q Querier, matchID, playerID uuid.UUID) (bool, error) {
	var observed bool
	err := q.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM match_claim WHERE match_id = $1::uuid AND player_id = $2::uuid
		)`, matchID.String(), playerID.String()).Scan(&observed)
	if err != nil {
		return false, fmt.Errorf("read match claim: %w", err)
	}
	return observed, nil
}

// MatchClaim is one platform-observed participation: the fact that playerID was in the
// match matchID, which ended at EndedAt, as recorded by Source.
type MatchClaim struct {
	MatchID  uuid.UUID
	PlayerID uuid.UUID
	EndedAt  time.Time
	Source   string
	// Origin is who hosted the match: "dedicated" (the default when empty) or "p2p_host". R0 pays
	// only dedicated matches; the field exists so the matchmaker can already record the tier.
	Origin string
	// HostPlayer is the player the matchmaker placed as host of a p2p_host match (zero otherwise).
	// Only the host's outcome report can pay (economy.trust p2p_host).
	HostPlayer uuid.UUID
}

// ObserveMatch records a match participation. It is the write side of the T1 seam: the
// producer is whatever creates matches (the allocator, at match end, or a replay job), and
// economy exposes it only on the match-claim route, which admits RoleMatchmaker and nothing
// else: the caller that asks for a payout must not be able to author the record that
// authorises it.
//
// Re-observing the same (match, player) is a no-op, so a producer that retries its own
// notification changes nothing.
func (d *DB) ObserveMatch(ctx context.Context, c MatchClaim) error {
	if c.MatchID == uuid.Nil() || c.PlayerID == uuid.Nil() {
		return fmt.Errorf("observe match: match_id and player_id are required")
	}
	if c.Source == "" {
		return fmt.Errorf("observe match: source is required")
	}
	origin := c.Origin
	if origin == "" {
		origin = "dedicated"
	}
	if origin != "dedicated" && origin != "p2p_host" {
		return fmt.Errorf("observe match: origin %q must be dedicated or p2p_host", c.Origin)
	}
	ended := c.EndedAt
	if ended.IsZero() {
		ended = time.Now().UTC()
	}
	if _, err := d.Pool.Exec(ctx, `
		INSERT INTO match_claim (match_id, player_id, ended_at, source, origin, host_player)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, NULLIF($6, '')::uuid)
		ON CONFLICT (match_id, player_id) DO NOTHING`,
		c.MatchID.String(), c.PlayerID.String(), ended, c.Source, origin, hostText(c.HostPlayer)); err != nil {
		return fmt.Errorf("observe match: %w", err)
	}
	return nil
}

// OriginOracle is the optional second question of a match oracle: where a match was hosted. A
// match report asks it, and an oracle that cannot answer (a test fake of MatchOracle) is treated as
// observing only dedicated matches, which is what every match was before the column existed.
type OriginOracle interface {
	// Origin returns the match's origin for this player, and found=false when the platform has no
	// record of the player in the match.
	Origin(ctx context.Context, q Querier, matchID, playerID uuid.UUID) (origin string, found bool, err error)
}

// Origin reads the origin column of the player's claim row.
func (ClaimTable) Origin(ctx context.Context, q Querier, matchID, playerID uuid.UUID) (string, bool, error) {
	var origin string
	err := q.QueryRow(ctx, `
		SELECT origin FROM match_claim WHERE match_id = $1::uuid AND player_id = $2::uuid`,
		matchID.String(), playerID.String()).Scan(&origin)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read match claim origin: %w", err)
	}
	return origin, true, nil
}

// hostText is the host as SQL text, "" (NULL) when none was named.
func hostText(id uuid.UUID) string {
	if id == uuid.Nil() {
		return ""
	}
	return id.String()
}
