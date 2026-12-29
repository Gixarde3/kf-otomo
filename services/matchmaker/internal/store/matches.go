package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Errors the match routes answer with. They are exported so the API can map them to a status
// without reading a message, and so a test can tell one refusal from another.
var (
	// ErrMatchNotFound is returned when no match was ever registered under an id. A match is
	// only claimable if the platform registered it, so an unknown id is a refusal, not a match
	// with no roster.
	ErrMatchNotFound = errors.New("no such match")

	// ErrRosterConflict is returned when a match id is registered twice with different players.
	// The roster is the fact a payout is built from, so a caller that could extend it after the
	// match would be adding a player who was never in it.
	ErrRosterConflict = errors.New("the match is already registered with a different roster")

	// ErrInvalidMatch is wrapped into the error for a registration that could never be stored:
	// an empty id, an empty source, or no players.
	ErrInvalidMatch = errors.New("invalid match")
)

// claimRetryCap bounds how long the claim sweep waits between attempts on one match. The claim
// is never abandoned: an Economy outage, a wrong key and a bug all end in the same place — the
// row stays pending and is retried, at worst once a minute, until it is recorded.
const claimRetryCap = time.Minute

// maxClaimErrorLength bounds the error text kept on a row, so a long provider error cannot grow
// the table.
const maxClaimErrorLength = 500

// ClaimEmitter is the one thing the claim sweep needs from Economy: record that these players
// were in this match. It is an interface so this package does not know Economy's address, its key
// or its retry policy, and so a test can watch what was emitted without a second process.
//
// internal/economy.Client is the implementation that ships. The end path is deliberately the
// *only* use of it, and it is called from the roster this table holds, never from a request body.
type ClaimEmitter interface {
	Observe(ctx context.Context, matchID string, players []string, endedAt time.Time, source string) error
}

// OriginClaimEmitter also says who hosted the match: "dedicated" or "p2p_host", and the host's
// player id for the latter. *economy.Client implements it; a ClaimEmitter without it records every
// match as dedicated, as before.
type OriginClaimEmitter interface {
	ObserveOrigin(ctx context.Context, matchID string, players []string, endedAt time.Time, source, origin, hostPlayerID string) error
}

// Matches owns the two facts the matchmaker records about a match it did not form: that it was
// registered with a roster, and that it ended — plus the claim Economy is told about once.
type Matches struct {
	db     *DB
	claims ClaimEmitter
}

// NewMatches returns the store's match operations over db. claims is the Economy client; a nil
// emitter makes the claim sweep fail rather than mark a match claimed, which is the fail-closed
// direction: a matchmaker that cannot reach Economy must not record that it did.
func NewMatches(db *DB, claims ClaimEmitter) *Matches {
	return &Matches{db: db, claims: claims}
}

// RegisterResult is what a registration answered: whether this call created the match, and the
// roster the registry holds (which is the caller's on a create and the stored one on a replay).
type RegisterResult struct {
	Created bool
	Players []string
}

// EndResult is what an end answered: the roster the registry holds, when the match ended, whether
// an earlier call had already ended it, and whether Economy already holds its claim.
type EndResult struct {
	MatchID      string
	Players      []string
	EndedAt      time.Time
	AlreadyEnded bool
	Claimed      bool
}

// Register records a match and its roster, and reports whether this call is what created it.
//
// It is idempotent on match_id: a repeated report of the same match and the same roster writes
// nothing and answers created=false, so a caller that retries its own request changes nothing. A
// repeated match id with a *different* roster is refused with ErrRosterConflict rather than
// merged.
func (m *Matches) Register(ctx context.Context, matchID, source string, players []string) (RegisterResult, error) {
	if matchID == "" {
		return RegisterResult{}, fmt.Errorf("%w: match_id is required", ErrInvalidMatch)
	}
	if source == "" {
		return RegisterResult{}, fmt.Errorf("%w: source is required", ErrInvalidMatch)
	}
	roster := dedupe(players)
	if len(roster) == 0 {
		return RegisterResult{}, fmt.Errorf("%w: at least one player is required", ErrInvalidMatch)
	}

	tx, err := m.db.Pool.Begin(ctx)
	if err != nil {
		return RegisterResult{}, fmt.Errorf("register match: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// ON CONFLICT DO NOTHING rather than an existence check first: a concurrent registration of
	// the same match blocks on the primary key until the winner commits and then sees zero rows
	// affected, so two callers cannot both believe they created it. A loser whose winner rolled
	// back inserts its own row, so a failed registration never burns the match id.
	tag, err := tx.Exec(ctx, `
		INSERT INTO match_record (match_id, source) VALUES ($1::uuid, $2)
		ON CONFLICT (match_id) DO NOTHING`, matchID, source)
	if err != nil {
		return RegisterResult{}, fmt.Errorf("register match: %w", err)
	}

	if tag.RowsAffected() == 1 {
		for _, playerID := range roster {
			if _, err := tx.Exec(ctx, `
				INSERT INTO match_record_player (match_id, player_id) VALUES ($1::uuid, $2::uuid)
				ON CONFLICT (match_id, player_id) DO NOTHING`, matchID, playerID); err != nil {
				return RegisterResult{}, fmt.Errorf("register match: add player: %w", err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return RegisterResult{}, fmt.Errorf("register match: commit: %w", err)
		}
		return RegisterResult{Created: true, Players: roster}, nil
	}

	// The match already exists. Compare the rosters so a caller retrying its own report gets a
	// no-op and a caller trying to change one is told.
	existing, err := readRoster(ctx, tx, matchID)
	if err != nil {
		return RegisterResult{}, err
	}
	if !sameRoster(existing, roster) {
		return RegisterResult{}, ErrRosterConflict
	}
	return RegisterResult{Created: false, Players: existing}, nil
}

// End records that a match ended, once.
//
// The row is locked before it is read, so two ends of one match are ordered and the second sees
// what the first committed: the first writes ended_at, and every later call answers
// already_ended=true with the same timestamp and the same roster. The claim is *not* emitted
// here — see ClaimPending — so a crash between recording the end and telling Economy cannot lose
// it: the row is pending and the sweep retries.
func (m *Matches) End(ctx context.Context, matchID string) (EndResult, error) {
	tx, err := m.db.Pool.Begin(ctx)
	if err != nil {
		return EndResult{}, fmt.Errorf("end match: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		endedAt   *time.Time
		claimedAt *time.Time
	)
	err = tx.QueryRow(ctx, `
		SELECT ended_at, claimed_at FROM match_record WHERE match_id = $1::uuid FOR UPDATE`,
		matchID).Scan(&endedAt, &claimedAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Nobody registered it. A match this service formed has its roster already (match_player,
		// written with the match row): record it from that, so its end is claimed with the players
		// it was placed for and, for a peer-hosted match, its origin and host. A match neither
		// registered nor formed has no roster to claim and no payout to authorise.
		tag, ierr := tx.Exec(ctx, `
			INSERT INTO match_record (match_id, source)
			SELECT match_id, 'matchmaker' FROM match WHERE match_id = $1::uuid
			ON CONFLICT (match_id) DO NOTHING`, matchID)
		if ierr != nil {
			return EndResult{}, fmt.Errorf("end match: record a formed match: %w", ierr)
		}
		if tag.RowsAffected() == 0 {
			return EndResult{}, ErrMatchNotFound
		}
		if _, ierr := tx.Exec(ctx, `
			INSERT INTO match_record_player (match_id, player_id)
			SELECT match_id, player_id FROM match_player WHERE match_id = $1::uuid
			ON CONFLICT DO NOTHING`, matchID); ierr != nil {
			return EndResult{}, fmt.Errorf("end match: record the formed roster: %w", ierr)
		}
	case err != nil:
		return EndResult{}, fmt.Errorf("end match: read: %w", err)
	}

	players, err := readRoster(ctx, tx, matchID)
	if err != nil {
		return EndResult{}, err
	}

	if endedAt != nil {
		// Already ended, in an earlier call or an earlier process. The same roster and the same
		// timestamp, and no second claim: the only safe answer for a repeated request.
		return EndResult{
			MatchID:      matchID,
			Players:      players,
			EndedAt:      endedAt.UTC(),
			AlreadyEnded: true,
			Claimed:      claimedAt != nil,
		}, nil
	}

	// Microseconds, because that is what timestamptz stores: the answer is then the value a
	// reader (and the claim, later) sees, instead of a nanosecond-precision time that comes back
	// different.
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := tx.Exec(ctx, `
		UPDATE match_record SET ended_at = $2 WHERE match_id = $1::uuid AND ended_at IS NULL`,
		matchID, now); err != nil {
		return EndResult{}, fmt.Errorf("end match: record the end: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return EndResult{}, fmt.Errorf("end match: commit: %w", err)
	}
	return EndResult{MatchID: matchID, Players: players, EndedAt: now}, nil
}

// ClaimPending emits the claims that are due — matches that ended and whose claim Economy has not
// recorded — at most limit of them, earliest end first, and returns how many it emitted.
//
// # Why the claim is emitted from here and not at the end
//
// The end persists first and the claim follows from a durable pending state, which is what makes
// a crash between the two harmless: killed after the commit and before Economy answered, the
// process leaves a pending row, and the next sweep sends the same claim. The reverse order —
// tell Economy, then record the end — would answer a game server's 200 for a match the platform
// has no record of ending, and an Economy outage would be answered by a retry the game server
// owns rather than this service.
//
// The row is locked for the duration of the call (SELECT … FOR UPDATE SKIP LOCKED), so two
// sweeps — a second replica, or a test racing the worker — cannot both send the same claim. The
// lock is held across one HTTP call, bounded by the Economy client's timeout; a match ends once,
// so this is not a hot path.
//
// # Idempotency
//
// Exactly one claim leaves this service per ended match unless the process dies between
// Economy's 204 and the COMMIT below, in which case the same claim is sent again — Economy's
// write is idempotent on (match_id, player_id), so the effect there is still one row per player.
// A repeated end never reaches this function at all: End answers already_ended and the row is
// left alone.
func (m *Matches) ClaimPending(ctx context.Context, limit int) (int, error) {
	if m.claims == nil {
		return 0, errors.New("claim sweep: no claim emitter configured")
	}
	if limit < 1 {
		limit = 1
	}
	emitted := 0
	for range limit {
		sent, err := m.claimOne(ctx)
		if err != nil {
			return emitted, err
		}
		if !sent {
			break
		}
		emitted++
	}
	return emitted, nil
}

// claimOne sends at most one pending claim and reports whether it was recorded. A claim that
// could not be sent is deferred with a backoff and left pending: nothing is ever dropped.
func (m *Matches) claimOne(ctx context.Context) (bool, error) {
	tx, err := m.db.Pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("claim sweep: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		matchID  string
		source   string
		endedAt  time.Time
		attempts int
	)
	// The due filter and the lock are one statement, so a row that another sweep is holding is
	// skipped rather than waited for, and a row deferred by a failure is not due until its retry
	// time.
	err = tx.QueryRow(ctx, `
		SELECT match_id::text, source, ended_at, claim_attempts
		FROM match_record
		WHERE ended_at IS NOT NULL
		  AND claimed_at IS NULL
		  AND (claim_retry_at IS NULL OR claim_retry_at <= now())
		ORDER BY ended_at, match_id
		LIMIT 1
		FOR UPDATE SKIP LOCKED`).Scan(&matchID, &source, &endedAt, &attempts)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("claim sweep: read: %w", err)
	}

	players, err := readRoster(ctx, tx, matchID)
	if err != nil {
		return false, err
	}
	if len(players) == 0 {
		// Cannot happen through Register, which refuses an empty roster. Answering instead of
		// sending an empty claim keeps a corrupt row from failing at Economy with a 400 that
		// names nothing — and the row is deferred, not dropped, so an operator can repair it.
		err = fmt.Errorf("match %s has no registered players", matchID)
	} else if oe, ok := m.claims.(OriginClaimEmitter); ok {
		// A match this service formed knows its transport and, when peer-hosted, its host: Economy
		// pays a p2p_host match only by the developer's economy.trust p2p_host policy, and only the
		// host's outcome report. A match registered without a formation row is dedicated.
		origin, host := "dedicated", ""
		var transport, hostID string
		qerr := tx.QueryRow(ctx, `SELECT transport, COALESCE(descriptor->>'host_player_id', '') FROM match WHERE match_id = $1::uuid`,
			matchID).Scan(&transport, &hostID)
		switch {
		case qerr == nil && transport == "p2p_host":
			origin, host = "p2p_host", strings.ToLower(hostID)
		case qerr != nil && !errors.Is(qerr, pgx.ErrNoRows):
			return false, fmt.Errorf("claim sweep: read the match's transport: %w", qerr)
		}
		err = oe.ObserveOrigin(ctx, matchID, players, endedAt.UTC(), source, origin, host)
	} else {
		err = m.claims.Observe(ctx, matchID, players, endedAt.UTC(), source)
	}

	if err != nil {
		next := time.Now().UTC().Add(claimRetryDelay(attempts))
		if _, uerr := tx.Exec(ctx, `
			UPDATE match_record
			SET claim_attempts = claim_attempts + 1, claim_retry_at = $2, claim_last_error = $3
			WHERE match_id = $1::uuid`, matchID, next, truncate(err.Error(), maxClaimErrorLength)); uerr != nil {
			return false, fmt.Errorf("claim sweep: defer match %s: %w", matchID, uerr)
		}
		if cerr := tx.Commit(ctx); cerr != nil {
			return false, fmt.Errorf("claim sweep: commit the deferral of %s: %w", matchID, cerr)
		}
		return false, fmt.Errorf("claim match %s: %w", matchID, err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE match_record
		SET claimed_at = now(), claim_attempts = claim_attempts + 1, claim_retry_at = NULL,
		    claim_last_error = NULL
		WHERE match_id = $1::uuid AND claimed_at IS NULL`, matchID); err != nil {
		return false, fmt.Errorf("claim sweep: record the claim for %s: %w", matchID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("claim sweep: commit the claim for %s: %w", matchID, err)
	}
	return true, nil
}

// claimRetryDelay is the wait before the next attempt on a claim that failed, given the attempts
// already made: one second, doubling, capped at claimRetryCap. The first retry is quick because
// most failures are a blip; the cap keeps a persistent fault from writing to the log every tick.
func claimRetryDelay(attempts int) time.Duration {
	delay := time.Second
	for i := 0; i < attempts && delay < claimRetryCap; i++ {
		delay *= 2
	}
	return min(delay, claimRetryCap)
}

// rowsQuerier is the slice of a transaction the roster read needs: the pool and a pgx.Tx both
// satisfy it.
type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Players answers the players a formed match was given, read from match_player — the snapshot
// formation writes in the same transaction as the match row (see store/formation.go). It is the
// roster a chat channel's audience is decided on.
//
// ErrMatchNotFound is answered only when this service formed no such match: the table this reads
// is keyed by match id, so "" and "no rows" would otherwise be indistinguishable, and chat needs
// to tell "nobody was in it" (a 403 for the caller) from "there is no such match" (also a 403,
// but for a different reason, and worth a different log line).
//
// A match with no rows is an empty list, not an error. match_player is written after the match
// row inside one transaction, so an empty answer means a match whose roster was never
// durably stacked — a state the schema permits and the route reports rather than hides.
//
// match_record_player is deliberately not read here: that is the Allocator's registration, which
// is the roster a claim is built from. The two are different facts (00002_match_record.sql) and
// merging them would let a chat channel's audience disagree with the match formation recorded.
func (m *Matches) Players(ctx context.Context, matchID string) ([]string, error) {
	var formed bool
	if err := m.db.Pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM match WHERE match_id = $1::uuid)`, matchID).Scan(&formed); err != nil {
		return nil, fmt.Errorf("read the match: %w", err)
	}
	if !formed {
		return nil, ErrMatchNotFound
	}

	rows, err := m.db.Pool.Query(ctx,
		`SELECT player_id::text FROM match_player WHERE match_id = $1::uuid ORDER BY player_id`, matchID)
	if err != nil {
		return nil, fmt.Errorf("read the match players: %w", err)
	}
	defer rows.Close()

	players := make([]string, 0, 16)
	for rows.Next() {
		var playerID string
		if err := rows.Scan(&playerID); err != nil {
			return nil, fmt.Errorf("read the match players: %w", err)
		}
		players = append(players, playerID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the match players: %w", err)
	}
	return players, nil
}

// readRoster reads a match's registered roster in a stable order, so the claim Economy is sent is
// the same list on every retry.
func readRoster(ctx context.Context, q rowsQuerier, matchID string) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT player_id::text FROM match_record_player WHERE match_id = $1::uuid ORDER BY player_id`,
		matchID)
	if err != nil {
		return nil, fmt.Errorf("read the match roster: %w", err)
	}
	defer rows.Close()

	var players []string
	for rows.Next() {
		var playerID string
		if err := rows.Scan(&playerID); err != nil {
			return nil, fmt.Errorf("read the match roster: %w", err)
		}
		players = append(players, playerID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the match roster: %w", err)
	}
	return players, nil
}

// dedupe drops a repeated player id, keeping the first occurrence's order. A repeat is not an
// error — a caller assembling a roster from two sources can produce one — but it is one row.
func dedupe(players []string) []string {
	seen := make(map[string]struct{}, len(players))
	out := make([]string, 0, len(players))
	for _, playerID := range players {
		if playerID == "" {
			continue
		}
		if _, dup := seen[playerID]; dup {
			continue
		}
		seen[playerID] = struct{}{}
		out = append(out, playerID)
	}
	return out
}

// sameRoster reports whether two rosters hold the same players, whatever their order.
func sameRoster(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, id := range a {
		set[id] = struct{}{}
	}
	for _, id := range b {
		if _, ok := set[id]; !ok {
			return false
		}
	}
	return true
}

// truncate shortens s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// MatchRegion is the region a formed match was placed in (design/43 §3), for routing a
// call about it to that region's Allocator. false when no match row has that id: a
// formation that never wrote its match.
func (d *DB) MatchRegion(ctx context.Context, matchID string) (string, bool, error) {
	var region string
	err := d.Pool.QueryRow(ctx, `SELECT region FROM match WHERE match_id::text = $1`, matchID).Scan(&region)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the region of match %s: %w", matchID, err)
	}
	return region, true, nil
}
