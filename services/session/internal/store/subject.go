// Session's own subject: everything this service holds about one player, for an export, and
// its removal, for an erasure (design/41-player-data-rights.md §5).
//
// Each section is one table, read with the player in any column that names them, so a
// friendship shows the other player's id and a block the player made shows whom it blocked.
// Rows about other players that name this one are part of this player's data too: they are
// exported, and an erasure deletes them, because a relation with an erased player has no one
// at the other end.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"
)

// SubjectAction is what an erasure did to one table.
type SubjectAction struct {
	Table string `json:"table"`
	Rule  string `json:"rule"` // deleted | anonymised | kept
	Rows  int64  `json:"rows"`
	Note  string `json:"note,omitempty"`
}

// exportRowCap bounds one section. A player's Session tables are small (a profile, some
// relations, a few hundred rank awards); the cap is a backstop, reported when reached.
const exportRowCap = 10000

// subjectSections are the export's sections: name, query. $1 is the player id as text.
var subjectSections = []struct{ name, sql string }{
	{"profile", `SELECT player_id::text, display_name, discriminator, ext, created_at, updated_at, name_changed_at
		FROM player_profile WHERE player_id = $1::uuid`},
	{"age", `SELECT age_state, set_by, consent_granted, consent_by, consent_at, updated_at
		FROM player_age WHERE player_id = $1::uuid`},
	{"friendships", `SELECT CASE WHEN player_lo = $1::uuid THEN player_hi ELSE player_lo END::text AS other_player_id,
		state, requested_by::text, created_at FROM friendship WHERE player_lo = $1::uuid OR player_hi = $1::uuid
		ORDER BY created_at`},
	{"blocks_made", `SELECT blocked::text AS blocked_player_id, created_at FROM block WHERE blocker = $1::uuid ORDER BY created_at`},
	{"following", `SELECT followee_id::text AS player_id, created_at FROM player_follow WHERE follower_id = $1::uuid ORDER BY created_at`},
	{"followers", `SELECT follower_id::text AS player_id, created_at FROM player_follow WHERE followee_id = $1::uuid ORDER BY created_at`},
	{"party", `SELECT m.party_id::text, m.joined_at, m.ready, (p.leader_id = $1::uuid) AS leader, p.state, p.created_at
		FROM party_member m JOIN party p USING (party_id) WHERE m.player_id = $1::uuid`},
	{"party_invites", `SELECT invite_id::text, party_id::text, from_player::text, to_player::text, expires_at
		FROM party_invite WHERE from_player = $1::uuid OR to_player = $1::uuid ORDER BY expires_at`},
	{"friend_invite", `SELECT code, redemptions, created_at FROM friend_invite WHERE owner_id = $1::uuid`},
	{"loadouts", `SELECT schema_version, document, revision, updated_at FROM player_loadout WHERE player_id = $1::uuid`},
	{"ranks", `SELECT rule_type, points, tier, updated_at FROM player_rank WHERE player_id = $1::uuid ORDER BY rule_type`},
	{"rank_awards", `SELECT award_key, rule_type, delta, created_at FROM player_rank_award WHERE player_id = $1::uuid
		ORDER BY created_at DESC`},
	{"extension_writes", `SELECT write_key, created_at FROM player_ext_write WHERE player_id = $1::uuid ORDER BY created_at DESC`},
	{"display", `SELECT slot, item_id, updated_at FROM player_display WHERE player_id = $1::uuid ORDER BY slot`},
	{"experiment_exposures", `SELECT experiment, variant, day, release_id, first_seen_at FROM experiment_exposure
		WHERE player_id = $1::uuid ORDER BY first_seen_at`},
	{"staff_actions", `SELECT id, at, actor_name, action, details FROM audit_log WHERE target = $1 ORDER BY id DESC`},
	{"data_requests", `SELECT id::text, kind, origin, state, created_at, not_before, finished_at
		FROM data_request WHERE player_id = $1::uuid ORDER BY created_at DESC`},
}

// ExportSubject returns one section per table. A player with nothing stored gets every
// section, empty. truncated names a section that reached exportRowCap.
func (d *DB) ExportSubject(ctx context.Context, playerID uuid.UUID) (sections map[string][]map[string]any, truncated []string, err error) {
	sections = make(map[string][]map[string]any, len(subjectSections))
	for _, s := range subjectSections {
		rows, err := queryMaps(ctx, d.Pool, s.sql+fmt.Sprintf(" LIMIT %d", exportRowCap+1), playerID.String())
		if err != nil {
			return nil, nil, fmt.Errorf("store: export %s: %w", s.name, err)
		}
		if len(rows) > exportRowCap {
			rows = rows[:exportRowCap]
			truncated = append(truncated, s.name)
		}
		sections[s.name] = rows
	}
	return sections, truncated, nil
}

type rowQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// queryMaps reads rows as column-name maps. A uuid read without a cast comes back as 16
// bytes; every query above casts, so nothing here has to guess.
func queryMaps(ctx context.Context, q rowQuerier, sql string, args ...any) ([]map[string]any, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields := rows.FieldDescriptions()
	out := []map[string]any{}
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		m := make(map[string]any, len(vals))
		for i, v := range vals {
			if t, ok := v.(time.Time); ok {
				v = t.UTC()
			}
			m[fields[i].Name] = v
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// EraseSubject removes the player from Session in one transaction and reports each table.
// The party comes first, through the same leave a player makes, so a leader hands the party
// on and the members are told (the notices are returned for the caller to publish); a party
// that cannot be left (queued in the Matchmaker) loses the member row directly, which the
// Matchmaker's next read sees. Idempotent: a second call deletes nothing and reports zeros.
func (d *DB) EraseSubject(ctx context.Context, playerID uuid.UUID) ([]SubjectAction, []Notice, error) {
	player := playerID.String()
	var notices []Notice
	_, n, err := d.LeaveParty(ctx, player)
	switch {
	case err == nil:
		notices = n
	case errors.Is(err, ErrNotInParty), errors.Is(err, ErrPartyLocked):
	default:
		return nil, nil, fmt.Errorf("store: erase: leave party: %w", err)
	}

	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("store: erase: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	steps := []struct{ table, rule, note, sql string }{
		{"party_member", "deleted", "a party the player could not leave keeps its other members", `DELETE FROM party_member WHERE player_id = $1::uuid`},
		{"party_invite", "deleted", "invitations from and to the player", `DELETE FROM party_invite WHERE from_player = $1::uuid OR to_player = $1::uuid`},
		{"friendship", "deleted", "both sides of every friendship and request", `DELETE FROM friendship WHERE player_lo = $1::uuid OR player_hi = $1::uuid`},
		{"block", "deleted", "blocks the player made and blocks of the player", `DELETE FROM block WHERE blocker = $1::uuid OR blocked = $1::uuid`},
		{"player_follow", "deleted", "follows in both directions", `DELETE FROM player_follow WHERE follower_id = $1::uuid OR followee_id = $1::uuid`},
		{"friend_invite", "deleted", "", `DELETE FROM friend_invite WHERE owner_id = $1::uuid`},
		{"player_loadout", "deleted", "", `DELETE FROM player_loadout WHERE player_id = $1::uuid`},
		{"player_rank", "deleted", "", `DELETE FROM player_rank WHERE player_id = $1::uuid`},
		{"player_rank_award", "deleted", "", `DELETE FROM player_rank_award WHERE player_id = $1::uuid`},
		{"player_ext_write", "deleted", "", `DELETE FROM player_ext_write WHERE player_id = $1::uuid`},
		{"player_display", "deleted", "", `DELETE FROM player_display WHERE player_id = $1::uuid`},
		{"experiment_exposure", "deleted", "the experiments the player saw; the daily per-variant aggregates name no player and stay",
			`DELETE FROM experiment_exposure WHERE player_id = $1::uuid`},
		{"player_age", "deleted", "", `DELETE FROM player_age WHERE player_id = $1::uuid`},
		{"player_profile", "deleted", "the name, discriminator and extension fields", `DELETE FROM player_profile WHERE player_id = $1::uuid`},
	}
	actions := make([]SubjectAction, 0, len(steps)+2)
	for _, s := range steps {
		tag, err := tx.Exec(ctx, s.sql, player)
		if err != nil {
			return nil, nil, fmt.Errorf("store: erase %s: %w", s.table, err)
		}
		actions = append(actions, SubjectAction{Table: s.table, Rule: s.rule, Rows: tag.RowsAffected(), Note: s.note})
	}
	// Staff audit rows are the record of what staff did and are kept; the player id in them
	// is a random id that, once this transaction commits, no longer leads to anything.
	var audits int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE target = $1`, player).Scan(&audits); err != nil {
		return nil, nil, fmt.Errorf("store: erase: count audit: %w", err)
	}
	actions = append(actions,
		SubjectAction{Table: "audit_log", Rule: "kept", Rows: audits, Note: "staff actions stay on record under the player id, which no longer resolves"},
		SubjectAction{Table: "data_request", Rule: "kept", Note: "the record of this and earlier requests, kept for SESSION_RETENTION_DATA_REQUESTS"},
	)
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("store: erase: commit: %w", err)
	}
	return actions, notices, nil
}
