// The Matchmaker's half of a player's export and erasure (design/41-player-data-rights.md).
//
// Two tables name a player: match_player, the roster a formed match was built with, and
// match_record_player, the roster of a match the platform registered (the one an Economy claim
// is paid from). The queue does not: queue_entry, match_group and the Valkey ordering index are
// keyed by party and entry ids, and which player a party held is Session's, which an erasure
// clears on its own side. So the Matchmaker exports and erases the two rosters, and nothing else.
//
// An erasure deletes the player's roster rows. Nothing that remains depends on them: the match
// row keeps its player_count, the other players' rows are untouched, and a claim not yet sent to
// Economy is sent without the erased player — who has no account left to be paid into.
package store

import (
	"context"
	"fmt"
	"time"
)

// SubjectAction is what an erasure did to one table.
type SubjectAction struct {
	Table string `json:"table"`
	Rule  string `json:"rule"`
	Rows  int64  `json:"rows"`
	Note  string `json:"note,omitempty"`
}

// subjectRowCap bounds one export section; a section that reaches it is reported truncated.
const subjectRowCap = 10000

// FormedMatchRow is one match the player was formed into.
type FormedMatchRow struct {
	MatchID   string     `json:"match_id"`
	PartyID   string     `json:"party_id"`
	PoolID    string     `json:"pool_id"`
	Status    string     `json:"status"`
	Region    string     `json:"region"`
	Transport string     `json:"transport"`
	CreatedAt time.Time  `json:"created_at"`
	EndedAt   *time.Time `json:"ended_at"`
}

// RegisteredMatchRow is one registered match the player was on the roster of.
type RegisteredMatchRow struct {
	MatchID      string     `json:"match_id"`
	Source       string     `json:"source"`
	RegisteredAt time.Time  `json:"registered_at"`
	EndedAt      *time.Time `json:"ended_at"`
	ClaimedAt    *time.Time `json:"claimed_at"`
}

// SubjectExport is the player's section.
type SubjectExport struct {
	FormedMatches     []FormedMatchRow     `json:"formed_matches"`
	RegisteredMatches []RegisteredMatchRow `json:"registered_matches"`
	Truncated         map[string]bool      `json:"-"`
}

// ExportSubject reads every roster row naming playerID, newest first.
func (d *DB) ExportSubject(ctx context.Context, playerID string) (SubjectExport, error) {
	out := SubjectExport{FormedMatches: []FormedMatchRow{}, RegisteredMatches: []RegisteredMatchRow{}, Truncated: map[string]bool{}}
	rows, err := d.Pool.Query(ctx, `
		SELECT m.match_id::text, p.party_id::text, m.pool_id, m.status, m.region, m.transport, m.created_at, m.ended_at
		  FROM match_player p JOIN match m USING (match_id)
		 WHERE p.player_id = $1::uuid
		 ORDER BY m.created_at DESC LIMIT $2`, playerID, subjectRowCap+1)
	if err != nil {
		return SubjectExport{}, fmt.Errorf("export formed matches: %w", err)
	}
	for rows.Next() {
		var r FormedMatchRow
		if err := rows.Scan(&r.MatchID, &r.PartyID, &r.PoolID, &r.Status, &r.Region, &r.Transport, &r.CreatedAt, &r.EndedAt); err != nil {
			rows.Close()
			return SubjectExport{}, fmt.Errorf("export formed matches: %w", err)
		}
		r.CreatedAt = r.CreatedAt.UTC()
		r.EndedAt = utc(r.EndedAt)
		out.FormedMatches = append(out.FormedMatches, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SubjectExport{}, fmt.Errorf("export formed matches: %w", err)
	}
	if len(out.FormedMatches) > subjectRowCap {
		out.FormedMatches, out.Truncated["formed_matches"] = out.FormedMatches[:subjectRowCap], true
	}

	rows, err = d.Pool.Query(ctx, `
		SELECT r.match_id::text, r.source, r.registered_at, r.ended_at, r.claimed_at
		  FROM match_record_player p JOIN match_record r USING (match_id)
		 WHERE p.player_id = $1::uuid
		 ORDER BY r.registered_at DESC LIMIT $2`, playerID, subjectRowCap+1)
	if err != nil {
		return SubjectExport{}, fmt.Errorf("export registered matches: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r RegisteredMatchRow
		if err := rows.Scan(&r.MatchID, &r.Source, &r.RegisteredAt, &r.EndedAt, &r.ClaimedAt); err != nil {
			return SubjectExport{}, fmt.Errorf("export registered matches: %w", err)
		}
		r.RegisteredAt = r.RegisteredAt.UTC()
		r.EndedAt, r.ClaimedAt = utc(r.EndedAt), utc(r.ClaimedAt)
		out.RegisteredMatches = append(out.RegisteredMatches, r)
	}
	if err := rows.Err(); err != nil {
		return SubjectExport{}, fmt.Errorf("export registered matches: %w", err)
	}
	if len(out.RegisteredMatches) > subjectRowCap {
		out.RegisteredMatches, out.Truncated["registered_matches"] = out.RegisteredMatches[:subjectRowCap], true
	}
	return out, nil
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// EraseSubject deletes the player's roster rows in one transaction. A second call deletes
// nothing and reports zeros for the same tables.
func (d *DB) EraseSubject(ctx context.Context, playerID string) ([]SubjectAction, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("erase subject: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	steps := []struct{ table, note, sql string }{
		{"match_player", "the player leaves every formed match's roster; the match keeps its player count",
			`DELETE FROM match_player WHERE player_id = $1::uuid`},
		{"match_record_player", "the player leaves every registered match's roster; a claim not yet sent goes without them",
			`DELETE FROM match_record_player WHERE player_id = $1::uuid`},
		// A registered match whose claim is not yet sent and whose roster the erasure just
		// emptied has nobody left to pay; the claim sweep would defer it for ever, so the record
		// goes too. The statements run in order, so this one sees the roster without the player.
		{"match_record", "an unclaimed registered match left with nobody on its roster",
			`DELETE FROM match_record r WHERE r.claimed_at IS NULL
			   AND NOT EXISTS (SELECT 1 FROM match_record_player p WHERE p.match_id = r.match_id)
			   AND r.match_id = ANY($1::uuid[])`},
	}
	// The registered matches the player is on, read first: once their row is gone, nothing
	// says which empty records were theirs.
	var registered []string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(match_id::text), '{}') FROM match_record_player
		WHERE player_id = $1::uuid`, playerID).Scan(&registered); err != nil {
		return nil, fmt.Errorf("erase subject: read registered matches: %w", err)
	}
	actions := make([]SubjectAction, 0, len(steps)+1)
	for _, s := range steps {
		args := []any{playerID}
		if s.table == "match_record" {
			args = []any{registered}
		}
		tag, err := tx.Exec(ctx, s.sql, args...)
		if err != nil {
			return nil, fmt.Errorf("erase subject: %s: %w", s.table, err)
		}
		actions = append(actions, SubjectAction{Table: s.table, Rule: "deleted", Rows: tag.RowsAffected(), Note: s.note})
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("erase subject: commit: %w", err)
	}
	actions = append(actions, SubjectAction{Table: "queue_entry", Rule: "kept",
		Note: "queue entries and the Valkey ordering index name parties, not players; Session's erasure takes the player out of their party"})
	return actions, nil
}
