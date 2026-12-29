package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// MatchEnded is the status of a formed match whose server the Allocator has let go: the game
// reported it over, the server died or restarted, or the reservation expired before anyone
// joined. Its entries are ended with it, which is what lets each party queue again.
const MatchEnded = "ended"

// EndPlaced ends a formed match because the Allocator ended the allocation it runs on
// (03-matchmaker §7.5), and returns the parties it freed so each member can be told.
//
// The match must be active on exactly that allocation. An end that names another allocation, an
// unknown match or one already ended changes nothing and returns no parties: the Allocator's
// outbox retries any error, and none of those is something a retry could change. That also makes
// a repeated delivery harmless, because the second one finds no active match and tells nobody.
//
// It never touches match_record. A server dying or a reservation expiring is not a match the
// players finished, and decision T1 keeps the Allocator, which registers a roster, from also
// declaring the match it is paid for over: only a game server's end makes a claim due.
func (d *DB) EndPlaced(ctx context.Context, matchID, allocationID, reason string) ([]string, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("end match %s: begin: %w", matchID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		UPDATE match SET status = 'ended', ended_at = now()
		WHERE match_id = $1::uuid AND allocation_id = $2::uuid AND status = 'active'`,
		matchID, allocationID)
	if err != nil {
		return nil, fmt.Errorf("end match %s: %w", matchID, err)
	}
	if tag.RowsAffected() == 0 {
		return nil, nil
	}

	rows, err := tx.Query(ctx, `
		UPDATE queue_entry SET status = 'ended', ended_at = now(), end_reason = $2
		WHERE match_id = $1::uuid AND status = 'matched'
		RETURNING party_id::text`, matchID, reason)
	if err != nil {
		return nil, fmt.Errorf("end match %s: end its entries: %w", matchID, err)
	}
	parties, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("end match %s: end its entries: %w", matchID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("end match %s: commit: %w", matchID, err)
	}
	return parties, nil
}

// MatchPool names the pool a match was formed in. A match this service never formed answers
// ErrNotFound.
func (d *DB) MatchPool(ctx context.Context, matchID string) (string, error) {
	var pool string
	err := d.Pool.QueryRow(ctx, `SELECT pool_id FROM match WHERE match_id = $1::uuid`, matchID).Scan(&pool)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("match %s: %w", matchID, ErrNotFound)
	case err != nil:
		return "", fmt.Errorf("read the pool of match %s: %w", matchID, err)
	}
	return pool, nil
}

// ErrMatchEnded is returned by PlayerMatch when the newest match a player was placed in is no
// longer active: it ended, or it was abandoned before it started. There is nothing to join.
var ErrMatchEnded = errors.New("the match is no longer live")

// PlayerMatch returns the newest match a player was placed in, for a player who reconnects or
// who missed match.found (03-matchmaker §7.1, POST /api/player/match/ticket). It reads the same
// match row and descriptor GET /api/player/match does, so both routes describe one placement.
//
// The player comes from match_player, the roster formation wrote, so any player who was in the
// match may ask, whichever party they are in now. ErrNotFound is a player never placed, or one
// whose newest match is still being reserved; ErrMatchEnded is a match that is over.
func (d *DB) PlayerMatch(ctx context.Context, playerID string) (MatchInfo, error) {
	var m MatchInfo
	var descriptor string
	err := d.Pool.QueryRow(ctx, `
		SELECT m.match_id::text, m.status, m.transport, m.region, COALESCE(m.descriptor::text, '')
		FROM match_player p
		JOIN match m ON m.match_id = p.match_id
		WHERE p.player_id = $1::uuid
		ORDER BY m.created_at DESC, m.match_id DESC
		LIMIT 1`, playerID).
		Scan(&m.MatchID, &m.Status, &m.Transport, &m.Region, &descriptor)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return MatchInfo{}, fmt.Errorf("player %s is in no match: %w", playerID, ErrNotFound)
	case err != nil:
		return MatchInfo{}, fmt.Errorf("read the match of player %s: %w", playerID, err)
	}
	switch m.Status {
	case MatchActive:
	case MatchReserving:
		return MatchInfo{}, fmt.Errorf("player %s's match is still being placed: %w", playerID, ErrNotFound)
	default:
		return MatchInfo{}, fmt.Errorf("player %s's match is %s: %w", playerID, m.Status, ErrMatchEnded)
	}
	if descriptor != "" {
		m.Descriptor = json.RawMessage(descriptor)
	}
	return m, nil
}

// MatchTransport is the transport a formed match was placed on ("" for a match this service did
// not form). A p2p_host match has no game server to end it: its end is the room's, reported by
// the Allocator, which is why that end also records the claim (api.allocatorEnded).
func (d *DB) MatchTransport(ctx context.Context, matchID string) (string, error) {
	var t string
	err := d.Pool.QueryRow(ctx, `SELECT transport FROM match WHERE match_id = $1::uuid`, matchID).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the match transport: %w", err)
	}
	return t, nil
}
